package channel

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/opendray/opendray-v2/internal/eventbus"
)

// SessionInputter is the seam through which the channel hub forwards
// non-command inbound messages back into a session's stdin. The
// sessionMgr satisfies it; the hub does not import sessions to keep
// the dependency graph one-way.
type SessionInputter interface {
	Input(ctx context.Context, sessionID string, data []byte) error
}

// Hub manages the lifecycle of all configured channels in this process.
type Hub struct {
	log   *slog.Logger
	bus   *eventbus.Hub
	store *store
	cmds  *CommandRegistry
	input SessionInputter // nil = inbound text not routed to sessions

	mu        sync.RWMutex
	channels  map[string]Channel
	started   bool
	cancelOut context.CancelFunc
	outDone   chan struct{}

	notifyMu    sync.Mutex
	notifyState map[string]map[string]time.Time // channelID -> "topic|sessionID" -> sent-at

	lastSessMu sync.RWMutex
	lastSess   map[string]string // channelID -> session_id of the most-recent notification

	// outboundIndex maps the channel-platform's outbound message id
	// (string) → session_id of the notification we sent. Used so a
	// user replying to a *specific* notification in their chat
	// drives that specific session — even when the channel has
	// notified about several different sessions recently.
	//
	//   outboundIndex[channelID][outboundMsgID] = sessionID
	//
	// Bounded by outboundIndexMax per channel — oldest entries get
	// evicted when the cap is exceeded, so memory stays bounded.
	outboundMu    sync.Mutex
	outboundIndex map[string]map[string]outboundEntry

	// activeSess overrides routing for a channel when the user
	// explicitly selected a target via /select. Lookup priority:
	// reply-to > activeSess > lastSess.
	activeSessMu sync.RWMutex
	activeSess   map[string]string

	// pending tracks chat messages awaiting an agent reply so we can
	// show a live "typing…" indicator and deliver the reply the moment
	// the session's turn settles (session.turn_completed). Keyed by
	// pendingKey(channelID, sessionID). See typing.go.
	pendingMu sync.Mutex
	pending   map[string]*pendingReply

	// lastDelivered records the most recent reply text sent for a
	// session (via the turn-complete fast path or an idle card), so the
	// follow-up idle card doesn't echo a reply the chat already saw.
	// Keyed by session_id.
	lastDeliveredMu sync.Mutex
	lastDelivered   map[string]string

	// senderAuthz, when set, gates ALL inbound (plain text that reaches
	// a session's stdin, slash commands, and button taps) to authorized
	// senders only — unauthorized messages are dropped at the door. nil
	// = allow all (preserves behavior for deployments that don't
	// configure an owner). See SetSenderAuthorizer.
	senderAuthz func(msg ChannelMessage) bool
}

// outboundEntry tracks a sent notification message so reply-to
// routing can find its session. ts is used for LRU eviction.
type outboundEntry struct {
	sessionID string
	ts        time.Time
}

// outboundIndexMax bounds how many outbound notifications we
// remember per channel for reply-to lookups. ~256 covers a busy
// week even on chatty channels; oldest entries evict first.
const outboundIndexMax = 256

// defaultCooldown is the per-channel cooldown applied when the
// channel's config does not explicitly set notify_cooldown_s. Keeps
// flapping CLIs (which emit periodic output between idle windows)
// from re-notifying every minute. Operators can lower or raise it
// per channel.
const defaultCooldown = 5 * time.Minute

// submitDelay is the settle window between the final typed rune
// and the carriage-return byte that fires Enter. Long enough that
// some Ink-based input handlers process the
// preceding text as keystrokes before the Enter arrives — short
// enough to feel instantaneous to the human on the other end.
// ~30 ms is the empirical sweet spot; the human-perception
// threshold for unrelated chat interactions is ~100 ms.
const submitDelay = 30 * time.Millisecond

// perRuneDelay paces the rune-by-rune typing in submitToSession.
// 5 ms is faster than any real human but slow enough that the
// Ink event loop processes each rune as its own keystroke event
// — i.e. the CLI cannot collapse the burst into a paste-mode
// classification. A 20-rune chat message ends up taking ~100 ms
// to "type", invisible against any chat round-trip.
const perRuneDelay = 5 * time.Millisecond

func NewHub(pool *pgxpool.Pool, bus *eventbus.Hub, log *slog.Logger) *Hub {
	if log == nil {
		log = slog.Default()
	}
	h := &Hub{
		log:           log.With("component", "channel"),
		bus:           bus,
		store:         newStore(pool),
		cmds:          NewCommandRegistry(),
		channels:      make(map[string]Channel),
		notifyState:   make(map[string]map[string]time.Time),
		lastSess:      make(map[string]string),
		outboundIndex: make(map[string]map[string]outboundEntry),
		activeSess:    make(map[string]string),
		pending:       make(map[string]*pendingReply),
		lastDelivered: make(map[string]string),
	}
	h.registerBuiltinCommands()
	return h
}

// SetCipher wires the at-rest cipher used to encrypt channel config
// secrets (bot tokens, app secrets, webhook keys). Called once at boot
// after the backup subsystem is available. Until set — or while the
// backup feature is unarmed — secrets are stored plaintext, the
// historical behaviour.
func (h *Hub) SetCipher(c FieldCipher) { h.store.setCipher(c) }

// SetSessionInput installs a callback the Hub uses to forward non-
// command inbound channel messages into the originating session's
// stdin. Pass the session.Manager (which satisfies SessionInputter
// via its Input method).
func (h *Hub) SetSessionInput(in SessionInputter) { h.input = in }

// SetSenderAuthorizer installs a GLOBAL fallback predicate the Hub
// consults when a channel has no per-channel owner allowlist configured.
// Per-channel `owner_user_ids` (set from the dashboard) takes
// precedence; this env-driven predicate is the deployment-wide default.
// Pass nil (or never call this) to allow all senders when no owner is
// configured anywhere.
//
// The gate sits at the inbound door (handleInbound), not per-command:
// gating only control commands would still let an unauthorized sender
// type instructions into a session, since plain text goes straight to
// the PTY.
func (h *Hub) SetSenderAuthorizer(fn func(msg ChannelMessage) bool) { h.senderAuthz = fn }

// authorizeSender reports whether msg may be processed at all, given the
// channel's chat config. Precedence: a per-channel owner allowlist (from
// the dashboard) wins; otherwise the global env predicate; otherwise
// open. When owners are configured the check is fail-closed — the sender
// must present a matching id.
func (h *Hub) authorizeSender(cc chatConfig, msg ChannelMessage) bool {
	if owners := cc.ownerSet(); len(owners) > 0 {
		id, _ := msg.Metadata["tg_user_id"].(string)
		return id != "" && owners[id]
	}
	if h.senderAuthz != nil {
		return h.senderAuthz(msg)
	}
	return true
}

// Commands returns the command registry so app code can wire additional
// session-aware commands (cancel, resume, status, ...) at startup.
func (h *Hub) Commands() *CommandRegistry { return h.cmds }

// RegisterCommand is a convenience wrapper around Commands().Register().
func (h *Hub) RegisterCommand(c Command) { h.cmds.Register(c) }

// registerBuiltinCommands wires only the channel-scoped commands
// that don't need session access. /list, /end, and /resume live in
// the app layer (internal/app) so the channel package stays free of
// the session dependency.
//
// Slash-command set (intentionally small — operators get tired of
// long /help output and unmaintained shims):
//
//	/help    — list available commands (registered by NewCommandRegistry)
//	/notify  — toggle channel notifications on/off
//	/list    — active sessions (registered by app code)
//	/end     — end a session (registered by app code)
//	/resume  — resume a stopped/ended session (registered by app code)
//
// What we DELETED and why:
//   - /status   — channel-level diagnostic ("which capabilities does
//     this channel have"). Useful exactly once, then
//     noise in the /help output. The web admin shows
//     the same info with more context.
//   - /select   — pin a chat to a specific session_id. The reply-
//     to-message routing (outboundIndex) covers the
//     multi-session case more naturally; the pin was a
//     power-user feature that nobody used.
//   - /sessions — listed sessions that had previously NOTIFIED this
//     channel, not currently-active sessions. Confused
//     operators who expected /sessions == /list.
//
// The pinned-session machinery (activeSess + lookupActiveSession +
// setActiveSession) is driven by the /select command and the "Talk
// to" buttons on /list (registered in internal/app), via the public
// SetActiveSession / ActiveSession methods below.
func (h *Hub) registerBuiltinCommands() {
	h.cmds.Register(Command{
		Name:        "notify",
		Description: "Toggle notifications: /notify on|off",
		Source:      "builtin",
		Handler: func(ctx context.Context, cc CommandContext) (string, error) {
			if len(cc.Args) == 0 {
				return "Usage: /notify on|off", nil
			}
			on := cc.Args[0] == "on"
			if !on && cc.Args[0] != "off" {
				return "Usage: /notify on|off", nil
			}
			if err := h.setMuted(ctx, cc.Channel.ID(), !on); err != nil {
				return "", err
			}
			if on {
				return "Notifications enabled.", nil
			}
			return "Notifications muted.", nil
		},
	})
	// /confirm gates the destructive control buttons (Stop/Restart) on
	// a reply card: tapping one opens this two-button confirmation
	// instead of acting immediately, so a stray tap on a phone can't
	// interrupt a live session. The Yes button carries the real command
	// (/end or /resume); Cancel just reopens the session list.
	h.cmds.Register(Command{
		Name:        "confirm",
		Description: "Confirm a session action (used by inline buttons)",
		Source:      "builtin",
		CardHandler: confirmCardHandler,
	})
}

// confirmCardHandler renders the Yes/Cancel card for a destructive
// control action. Args are [verb, sessionID]; verb is "stop",
// "restart", or "remove". Unknown input degrades to a harmless hint.
func confirmCardHandler(_ context.Context, cc CommandContext) (*Card, error) {
	if len(cc.Args) < 2 {
		return &Card{Elements: []CardElement{
			CardMarkdown{Content: "Nothing to confirm."},
		}}, nil
	}
	verb, sid := strings.ToLower(cc.Args[0]), cc.Args[1]
	var title, body, yesText, yesCmd string
	switch verb {
	case "stop":
		title = "Stop session?"
		body = fmt.Sprintf("Stop session `%s`? This interrupts the running agent.", sid)
		yesText, yesCmd = "✓ Yes, stop", "cmd:/end "+sid
	case "restart":
		title = "Restart session?"
		body = fmt.Sprintf("Restart session `%s`? It re-spawns under the same id.", sid)
		yesText, yesCmd = "✓ Yes, restart", "cmd:/resume "+sid
	case "remove":
		title = "Remove session?"
		body = fmt.Sprintf("Remove session `%s`? This stops it AND deletes it permanently — no restart.", sid)
		yesText, yesCmd = "🗑 Yes, remove", "cmd:/remove "+sid
	default:
		return &Card{Elements: []CardElement{
			CardMarkdown{Content: "Unknown action to confirm."},
		}}, nil
	}
	return &Card{
		Header: &CardHeader{Title: title, Color: "orange"},
		Elements: []CardElement{
			CardMarkdown{Content: body},
			CardActions{Buttons: [][]ButtonOption{{
				{Text: yesText, Value: yesCmd, Style: "danger"},
				{Text: "✗ Cancel", Value: "cmd:/list"},
			}}},
		},
	}, nil
}

// Start loads enabled channels from DB, instantiates each via its
// registered factory, calls Channel.Start, and subscribes to outbound
// session.* events. Caller must call Shutdown to stop.
func (h *Hub) Start(ctx context.Context) error {
	h.mu.Lock()
	if h.started {
		h.mu.Unlock()
		return nil
	}
	h.started = true
	h.mu.Unlock()

	rows, err := h.store.List(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if !r.Enabled {
			continue
		}
		if err := h.spawn(ctx, r); err != nil {
			h.log.Error("channel start failed", "id", r.ID, "kind", r.Kind, "err", err)
		}
	}

	outCtx, cancel := context.WithCancel(context.Background())
	h.cancelOut = cancel
	h.outDone = make(chan struct{})
	go h.runOutbound(outCtx)
	return nil
}

// Shutdown stops all channels and the outbound dispatcher.
func (h *Hub) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	if !h.started {
		h.mu.Unlock()
		return nil
	}
	h.started = false
	cancel := h.cancelOut
	done := h.outDone
	chs := make([]Channel, 0, len(h.channels))
	for _, c := range h.channels {
		chs = append(chs, c)
	}
	h.channels = make(map[string]Channel)
	h.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, c := range chs {
		if err := c.Stop(ctx); err != nil {
			h.log.Error("channel stop", "id", c.ID(), "err", err)
		}
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (h *Hub) spawn(ctx context.Context, r channelRow) error {
	factory := Lookup(r.Kind)
	if factory == nil {
		return fmt.Errorf("%w: %s", ErrUnknownKind, r.Kind)
	}
	ch, err := factory(r.ID, r.Config, h.log)
	if err != nil {
		return fmt.Errorf("factory: %w", err)
	}
	if err := ch.Start(ctx, h.handleInbound); err != nil {
		return fmt.Errorf("channel start: %w", err)
	}
	h.mu.Lock()
	h.channels[r.ID] = ch
	h.mu.Unlock()
	return nil
}

// handleInbound is invoked by Channel impls when a message arrives.
// The Hub persists every inbound message, then dispatches it through
// one of three paths:
//
//  1. Slash commands (`/help`, `/cancel`, ...) → CommandRegistry.
//  2. Non-command text + a known last-notified session → forward to
//     that session's stdin via SessionInputter, and reset the
//     once-mode suppression so the next idle re-notifies.
//  3. Otherwise → publish channel.message_received for any other
//     downstream consumer (no built-in routing today).
func (h *Hub) handleInbound(ctx context.Context, msg ChannelMessage) error {
	msg.Direction = DirectionInbound
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now().UTC()
	}
	// Read the channel's chat config once (owner allowlist + chat/typing
	// toggles), then reuse it for the gate and routing below.
	cc := h.chatConfigFor(ctx, msg.ChannelID)
	// Sender gate: when an owner is configured, only authorized senders
	// may interact at all. Drop silently before persisting or routing —
	// a Telegram bot receives DMs from anyone, and unauthorized text
	// would otherwise reach a session's stdin. Silent (no reply) so a
	// hostile sender gets no confirmation the bot is live; the attempt
	// is logged + published for monitoring.
	if !h.authorizeSender(cc, msg) {
		h.log.Warn("inbound from unauthorized sender dropped",
			"channel", msg.ChannelID, "author", msg.Author)
		h.bus.Publish(eventbus.Event{
			Topic: "channel.inbound_denied",
			Data: map[string]any{
				"channel_id": msg.ChannelID,
				"author":     msg.Author,
			},
		})
		return nil
	}
	id, err := h.store.InsertMessage(ctx, msg)
	if err != nil {
		h.log.Error("inbound persist failed", "channel", msg.ChannelID, "err", err)
		return err
	}
	if name, args, ok := ParseCommand(msg.Text); ok {
		h.handleCommand(ctx, msg, id, name, args)
		return nil
	}

	// Persistent control-keyboard taps arrive as the button's literal
	// label text (Telegram reply keyboards can't carry callback data),
	// so they look like ordinary messages. Translate a tapped label into
	// its command — filling the verb with the chat's current session —
	// before it falls through to stdin forwarding, which would otherwise
	// type the label into the agent.
	if name, args, hint, isButton := h.controlButtonAction(msg); isButton {
		if hint != "" {
			h.replyTextLookup(ctx, msg, hint)
		} else {
			h.handleCommand(ctx, msg, id, name, args)
		}
		return nil
	}

	// Route plain text to the right session. Priority is:
	//   1) explicit reply-to-message in the chat platform → that
	//      specific notification's session (multi-session friendly)
	//   2) /select <sid> active pin for this channel
	//   3) most-recent notified session on this channel
	//
	// Terminator note: TUIs running in raw mode (Claude Code, Codex,
	// most modern CLIs) treat CR (\r) as Enter (submit) and LF (\n)
	// as shift-Enter (insert newline). Sending \r is what xterm.js
	// itself sends when the user hits Enter, so we mirror that.
	//
	// Why two separate writes (text, brief pause, then \r):
	// Some Ink-based input handlers treat a
	// single combined "text+\r" PTY write as a paste-style burst
	// and swallow the trailing \r as part of the paste payload —
	// the text shows up at the prompt but the submit never fires.
	// xterm.js sidesteps this by issuing one PTY write per
	// keystroke; we approximate that by writing the body, briefly
	// yielding, then writing the Enter byte on its own. The pause
	// is below human-perception threshold and Claude/Codex behave
	// identically with or without it.
	if h.input != nil && msg.Text != "" && cc.chatEnabled() {
		if sid, ok := h.resolveTargetSession(msg); ok {
			if err := h.submitToSession(ctx, sid, msg.Text); err != nil {
				h.log.Warn("forward to session failed",
					"channel", msg.ChannelID, "session", sid, "err", err)
				h.replyTextLookup(ctx, msg, fmt.Sprintf("Could not deliver to %s: %s", sid, err))
				return nil
			}
			h.forgetNotifyForSession(msg.ChannelID, sid)
			// Arm turn detection (+ "typing…" when enabled) so the
			// agent's reply lands as a prompt chat message (see typing.go).
			h.mu.RLock()
			ch := h.channels[msg.ChannelID]
			h.mu.RUnlock()
			if ch != nil {
				h.beginReplyWait(ch, msg, sid, cc.typingEnabled())
			}
			h.bus.Publish(eventbus.Event{
				Topic: "channel.message_forwarded",
				Data: map[string]any{
					"channel_id":         msg.ChannelID,
					"channel_message_id": id,
					"session_id":         sid,
					"text":               msg.Text,
				},
			})
			return nil
		}
	}

	h.bus.Publish(eventbus.Event{
		Topic: "channel.message_received",
		Data: map[string]any{
			"channel_id":         msg.ChannelID,
			"channel_message_id": id,
			"conversation_id":    msg.ConversationID,
			"author":             msg.Author,
			"text":               msg.Text,
		},
	})
	return nil
}

// replyTextLookup is a defensive helper: it fetches the channel impl
// from the live map and posts a reply. Returns silently if the
// channel isn't running anymore (Stop racing with inbound).
func (h *Hub) replyTextLookup(ctx context.Context, src ChannelMessage, text string) {
	h.mu.RLock()
	ch := h.channels[src.ChannelID]
	h.mu.RUnlock()
	if ch == nil {
		return
	}
	h.replyText(ctx, ch, src, text)
}

// handleCommand dispatches a parsed command to its registered handler
// and ships the (optional) reply back through the originating channel.
// Unknown commands publish channel.command_unknown and reply with a
// hint pointing to /help.
func (h *Hub) handleCommand(ctx context.Context, msg ChannelMessage, mid int64, name string, args []string) {
	h.mu.RLock()
	ch := h.channels[msg.ChannelID]
	h.mu.RUnlock()

	cmd, ok := h.cmds.Lookup(name)
	if !ok {
		h.bus.Publish(eventbus.Event{
			Topic: "channel.command_unknown",
			Data: map[string]any{
				"channel_id":         msg.ChannelID,
				"channel_message_id": mid,
				"command":            name,
				"args":               args,
			},
		})
		if ch != nil {
			h.replyText(ctx, ch, msg, fmt.Sprintf("Unknown command /%s — try /help", name))
		}
		return
	}
	// Note: sender authorization is enforced once, at the inbound door
	// (handleInbound → authorizeSender), so every command reaching here
	// is already from an authorized sender — no per-command re-check.
	h.bus.Publish(eventbus.Event{
		Topic: "channel.command_received",
		Data: map[string]any{
			"channel_id":         msg.ChannelID,
			"channel_message_id": mid,
			"command":            name,
			"args":               args,
			"source":             cmd.Source,
		},
	})
	if ch == nil {
		return
	}
	cc := CommandContext{
		Channel: ch, Message: msg, Hub: h,
		Command: name, Args: args, Raw: msg.Text,
	}
	// CardHandler wins when both are set — structured reply
	// (buttons) is strictly more capable than plain text, and the
	// CardSender adapters degrade to Card.RenderText() on channels
	// that don't render buttons. We log the misconfig so future
	// contributors notice they accidentally provided both.
	if cmd.CardHandler != nil {
		if cmd.Handler != nil {
			h.log.Warn("command has both Handler and CardHandler; using CardHandler",
				"command", name)
		}
		card, err := cmd.CardHandler(ctx, cc)
		if err != nil {
			h.log.Error("card command handler failed", "command", name, "err", err)
			h.replyText(ctx, ch, msg,
				fmt.Sprintf("Error running /%s: %s", name, err))
			return
		}
		if card == nil {
			return
		}
		out := ChannelMessage{
			ChannelID: msg.ChannelID,
			Direction: DirectionOutbound,
			Text:      card.RenderText(),
			Timestamp: time.Now().UTC(),
			ReplyCtx:  msg.ReplyCtx,
		}
		if err := h.sendWithFallback(ctx, ch, out, card); err != nil {
			h.log.Error("send card reply", "command", name, "err", err)
		}
		return
	}
	if cmd.Handler == nil {
		h.log.Warn("command has no handler", "command", name)
		return
	}
	reply, err := cmd.Handler(ctx, cc)
	if err != nil {
		h.log.Error("command handler failed", "command", name, "err", err)
		h.replyText(ctx, ch, msg, fmt.Sprintf("Error running /%s: %s", name, err))
		return
	}
	if reply != "" {
		// Commands flagged DocksControlKeyboard refresh the persistent
		// keyboard alongside their text reply (e.g. /select, /start), so a
		// layout change shows up at a natural tap point rather than only on
		// the next agent reply. replyControlText falls back to plain text
		// on transports without a docked keyboard.
		if cmd.DocksControlKeyboard {
			h.replyControlText(ctx, ch, msg, reply)
		} else {
			h.replyText(ctx, ch, msg, reply)
		}
	}
}

// replyText posts a text reply back through the originating channel,
// preserving ReplyCtx so it threads correctly. Persisted to
// channel_messages and treated like any other outbound.
func (h *Hub) replyText(ctx context.Context, ch Channel, src ChannelMessage, text string) {
	out := ChannelMessage{
		ChannelID:      src.ChannelID,
		Direction:      DirectionOutbound,
		ConversationID: src.ConversationID,
		Text:           text,
		Timestamp:      time.Now().UTC(),
		ReplyCtx:       src.ReplyCtx,
	}
	if err := ch.Send(ctx, out); err != nil {
		h.log.Error("command reply send failed", "channel", ch.ID(), "err", err)
		return
	}
	if h.store == nil {
		return
	}
	if _, err := h.store.InsertMessage(ctx, out); err != nil {
		h.log.Warn("command reply persist failed", "err", err)
	}
}

// controlButtonAction resolves a persistent-keyboard tap (whose inbound
// text is the button's literal label) into the command to dispatch.
//
//   - isButton=false → msg.Text is not a control label; the caller falls
//     through to normal command / plain-text routing.
//   - isButton=true, hint!="" → the button targets a session but none is
//     active; the caller should post hint and stop.
//   - isButton=true, hint=="" → dispatch (name, args) as a command.
func (h *Hub) controlButtonAction(msg ChannelMessage) (name string, args []string, hint string, isButton bool) {
	btn, ok := MatchControlButton(msg.Text)
	if !ok {
		return "", nil, "", false
	}
	cmdText := btn.Command
	if btn.NeedsSession() {
		sid, ok := h.resolveTargetSession(msg)
		if !ok {
			return "", nil, "No active session — tap 🔀 Switch to pick one.", true
		}
		cmdText = btn.Resolve(sid)
	}
	n, a, _ := ParseCommand(cmdText)
	return n, a, "", true
}

// replyControlText is replyText that also flags the message for the
// persistent control keyboard, so a plain-text chat reply (e.g. the
// "no text output" acknowledgement) still establishes / refreshes the
// keyboard on transports that support it.
func (h *Hub) replyControlText(ctx context.Context, ch Channel, src ChannelMessage, text string) {
	out := ChannelMessage{
		ChannelID:      src.ChannelID,
		Direction:      DirectionOutbound,
		ConversationID: src.ConversationID,
		Text:           text,
		Timestamp:      time.Now().UTC(),
		ReplyCtx:       src.ReplyCtx,
		Metadata:       map[string]any{MetaControlKeyboard: true},
	}
	if err := ch.Send(ctx, out); err != nil {
		h.log.Error("control reply send failed", "channel", ch.ID(), "err", err)
		return
	}
	if h.store == nil {
		return
	}
	if _, err := h.store.InsertMessage(ctx, out); err != nil {
		h.log.Warn("control reply persist failed", "err", err)
	}
}

// setMuted patches the channel's config JSON to set or clear the
// muted flag. dispatch() honours this flag by skipping muted channels.
func (h *Hub) setMuted(ctx context.Context, channelID string, muted bool) error {
	row, err := h.store.Get(ctx, channelID)
	if err != nil {
		return err
	}
	var cfg map[string]any
	if len(row.Config) > 0 {
		_ = json.Unmarshal(row.Config, &cfg)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfg["muted"] = muted
	patched, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal channel config: %w", err)
	}
	return h.store.Update(ctx, channelID, patched, nil)
}

// isMuted returns true when the channel's config has muted=true.
func (h *Hub) isMuted(ctx context.Context, channelID string) bool {
	row, err := h.store.Get(ctx, channelID)
	if err != nil {
		return false
	}
	var cfg struct {
		Muted bool `json:"muted"`
	}
	_ = json.Unmarshal(row.Config, &cfg)
	return cfg.Muted
}

// NotifyMode is the per-channel suppression policy for repeat
// session.* notifications.
//
//	once     — fire once per (channel, topic, session) tuple. Stays
//	           suppressed until either the channel is updated, the
//	           session ends, or user input arrives back via the same
//	           channel (which resets the entry).
//	cooldown — time-window suppression keyed off notify_cooldown_s.
//	every    — never suppress; every event fires a notification.
//
// Default is `once`: matches user expectations ("notify me once when
// the session needs me, not every minute").
type NotifyMode string

const (
	NotifyModeOnce     NotifyMode = "once"
	NotifyModeCooldown NotifyMode = "cooldown"
	NotifyModeEvery    NotifyMode = "every"
)

// onceModeTTL bounds how long a `once`-mode suppression record sits
// in memory before GC reclaims it. Channels left running for weeks
// shouldn't leak memory. After TTL, a fresh idle event would notify
// again — usually fine, since by then the user has either responded
// or stopped caring.
const onceModeTTL = 24 * time.Hour

// notifyPolicy returns the resolved (mode, cooldown) for the channel.
// When the channel config does not set notify_mode, the legacy field
// notify_cooldown_s decides: > 0 → cooldown mode, anything else →
// once mode. This keeps existing channels saved before notify_mode
// existed working sanely (no spam).
func (h *Hub) notifyPolicy(ctx context.Context, channelID string) (NotifyMode, time.Duration) {
	row, err := h.store.Get(ctx, channelID)
	if err != nil {
		return NotifyModeOnce, 0
	}
	var cfg struct {
		Mode    string `json:"notify_mode"`
		Seconds *int   `json:"notify_cooldown_s"`
	}
	_ = json.Unmarshal(row.Config, &cfg)
	cooldown := time.Duration(0)
	if cfg.Seconds != nil && *cfg.Seconds > 0 {
		cooldown = time.Duration(*cfg.Seconds) * time.Second
	}
	switch NotifyMode(cfg.Mode) {
	case NotifyModeOnce:
		return NotifyModeOnce, 0
	case NotifyModeCooldown:
		if cooldown <= 0 {
			cooldown = defaultCooldown
		}
		return NotifyModeCooldown, cooldown
	case NotifyModeEvery:
		return NotifyModeEvery, 0
	}
	// Mode missing — infer from legacy cooldown field. Pre-feature
	// channels (no notify_cooldown_s either) get `once`.
	if cooldown > 0 {
		return NotifyModeCooldown, cooldown
	}
	return NotifyModeOnce, 0
}

// suppressByPolicy reports whether the (channel, topic, session)
// notification should be skipped under the channel's notify mode.
//   - every    → never
//   - cooldown → suppressed if last fire was within `cd` ago
//   - once     → suppressed forever after the first fire (until
//     forgetNotifyState* / TTL elapses)
//
// The state map is opportunistically GC'd: entries older than the
// effective TTL (cooldown→2×cd, once→onceModeTTL) are dropped on
// every call, so memory stays bounded under session churn.
func (h *Hub) suppressByPolicy(ctx context.Context, channelID, topic, sessionID string) bool {
	mode, cd := h.notifyPolicy(ctx, channelID)
	if mode == NotifyModeEvery {
		return false
	}
	now := time.Now()
	key := topic + "|" + sessionID

	h.notifyMu.Lock()
	defer h.notifyMu.Unlock()
	chState := h.notifyState[channelID]
	if chState == nil {
		chState = make(map[string]time.Time)
		h.notifyState[channelID] = chState
	}
	if last, ok := chState[key]; ok {
		switch mode {
		case NotifyModeOnce:
			// Suppressed forever, until forgetNotifyForSession is
			// called (user input arrives) or the entry ages out.
			if now.Sub(last) < onceModeTTL {
				return true
			}
		case NotifyModeCooldown:
			if cd > 0 && now.Sub(last) < cd {
				return true
			}
		}
	}
	chState[key] = now

	// GC. Use the larger of the two windows so we don't lose state
	// the same call just wrote.
	ttl := onceModeTTL
	if mode == NotifyModeCooldown {
		ttl = 2 * cd
	}
	if ttl > 0 {
		cutoff := now.Add(-ttl)
		for k, t := range chState {
			if t.Before(cutoff) {
				delete(chState, k)
			}
		}
	}
	return false
}

// forgetNotifyState clears the per-channel suppression record. Called
// on channel update / delete so config changes (e.g. switching modes)
// take effect immediately and deleted channels don't leak memory.
func (h *Hub) forgetNotifyState(channelID string) {
	h.notifyMu.Lock()
	defer h.notifyMu.Unlock()
	delete(h.notifyState, channelID)
}

// forgetNotifyForSession clears the suppression entry for one
// (channel, topic, session) triple. Called when the user replies
// through the channel — the next time that session goes idle we
// want to ping them again, not stay quiet forever. Topic prefix
// "session." is matched on so a single user reply clears `idle`,
// `started` and `ended` entries together.
func (h *Hub) forgetNotifyForSession(channelID, sessionID string) {
	h.notifyMu.Lock()
	defer h.notifyMu.Unlock()
	state, ok := h.notifyState[channelID]
	if !ok {
		return
	}
	suffix := "|" + sessionID
	for k := range state {
		if strings.HasSuffix(k, suffix) {
			delete(state, k)
		}
	}
}

// forgetNotifyAllForSession clears the suppression entries for a session
// across EVERY channel. Driven by the session.input signal: input may
// arrive from the web terminal / CLI with no specific channel context, so
// any channel that would notify about this session must re-arm. Topic is
// matched by the "|sessionID" suffix, so idle/started/ended all clear.
func (h *Hub) forgetNotifyAllForSession(sessionID string) {
	if sessionID == "" {
		return
	}
	h.notifyMu.Lock()
	defer h.notifyMu.Unlock()
	suffix := "|" + sessionID
	for _, chState := range h.notifyState {
		for k := range chState {
			if strings.HasSuffix(k, suffix) {
				delete(chState, k)
			}
		}
	}
}

// sessionIDFromEvent pulls the session_id field out of an event's
// data payload (best effort). Empty string when the topic doesn't
// carry one.
func sessionIDFromEvent(ev eventbus.Event) string {
	data, _ := ev.Data.(map[string]any)
	if data == nil {
		return ""
	}
	if s, ok := data["session_id"].(string); ok {
		return s
	}
	return ""
}

// skipForOrigin reports whether dispatch must not mirror ev to operator
// channels: integration sessions own their delivery, except for
// session.attention (an approval prompt only the operator can answer).
func skipForOrigin(ev eventbus.Event) bool {
	return originFromEvent(ev) == "integration" && ev.Topic != "session.attention"
}

// originFromEvent pulls the session origin out of an event's data
// payload (best effort). Empty when the topic doesn't carry one
// (e.g. backup.*), which callers treat as "not an integration".
func originFromEvent(ev eventbus.Event) string {
	data, _ := ev.Data.(map[string]any)
	if data == nil {
		return ""
	}
	if s, ok := data["origin"].(string); ok {
		return s
	}
	return ""
}

func (h *Hub) runOutbound(ctx context.Context) {
	defer close(h.outDone)
	chIdle, unsubI := h.bus.Subscribe("session.idle", 64)
	defer unsubI()
	chEnded, unsubE := h.bus.Subscribe("session.ended", 64)
	defer unsubE()
	// A session waiting on a tool-approval prompt (see
	// session.permissionPromptOnScreen). Delivered to operator channels
	// for every origin: nobody else can answer the prompt.
	chAttention, unsubA := h.bus.Subscribe("session.attention", 64)
	defer unsubA()
	// PR check-completion events come from internal/prwatcher. They
	// don't carry a session_id (the trigger is a repo's CI suite,
	// not a session lifecycle), so suppressByPolicy keys on the PR
	// URL instead — see sessionIDFromEvent.
	chPRChecks, unsubPR := h.bus.Subscribe("pr.checks_completed", 64)
	defer unsubPR()
	// Turn-complete drives the chat "reply" path (typing.go): it only
	// fires for sessions a chat message armed via ExpectTurn, so it's
	// delivered straight to the waiting chat — NOT through the
	// notify-policy dispatch used for idle/ended broadcast cards.
	chTurn, unsubT := h.bus.Subscribe("session.turn_completed", 64)
	defer unsubT()
	// Stopped/interrupted don't broadcast cards (only ended does), but
	// they must still tear down any "typing…" left waiting on a reply
	// from that session — otherwise the indicator runs until the cap.
	chStopped, unsubS := h.bus.Subscribe("session.stopped", 64)
	defer unsubS()
	chInterrupted, unsubInt := h.bus.Subscribe("session.interrupted", 64)
	defer unsubInt()
	// User input (from ANY source — web terminal, mobile, or a chat
	// channel; all flow through session.Manager.Input) re-arms the
	// notifier: clear once/cooldown suppression for that session so the
	// next idle/turn notifies again. This makes a reply typed in the web
	// UI count exactly like a Telegram reply.
	chInput, unsubIn := h.bus.Subscribe("session.input", 64)
	defer unsubIn()
	// Backup health: a failed backup, or a backup that wrote but failed
	// post-write verification, is dispatched as a card like any other
	// notification (mute + repeat-policy apply). No session_id, so
	// suppressByPolicy keys on the topic.
	chBackupFail, unsubBF := h.bus.Subscribe("backup.failed", 32)
	defer unsubBF()
	chVerifyFail, unsubVF := h.bus.Subscribe("backup.verify_failed", 32)
	defer unsubVF()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-chIdle:
			if !ok {
				return
			}
			h.dispatch(ctx, ev)
		case ev, ok := <-chEnded:
			if !ok {
				return
			}
			h.cancelReplyWait(ctx, sessionIDFromEvent(ev))
			h.dispatch(ctx, ev)
		case ev, ok := <-chAttention:
			if !ok {
				return
			}
			h.dispatch(ctx, ev)
		case ev, ok := <-chPRChecks:
			if !ok {
				return
			}
			h.dispatch(ctx, ev)
		case ev, ok := <-chTurn:
			if !ok {
				return
			}
			h.deliverTurnReply(ctx, ev)
		case ev, ok := <-chStopped:
			if !ok {
				return
			}
			h.cancelReplyWait(ctx, sessionIDFromEvent(ev))
		case ev, ok := <-chInterrupted:
			if !ok {
				return
			}
			h.cancelReplyWait(ctx, sessionIDFromEvent(ev))
		case ev, ok := <-chInput:
			if !ok {
				return
			}
			h.forgetNotifyAllForSession(sessionIDFromEvent(ev))
		case ev, ok := <-chBackupFail:
			if !ok {
				return
			}
			h.dispatch(ctx, ev)
		case ev, ok := <-chVerifyFail:
			if !ok {
				return
			}
			h.dispatch(ctx, ev)
		}
	}
}

func (h *Hub) dispatch(ctx context.Context, ev eventbus.Event) {
	h.mu.RLock()
	chs := make([]Channel, 0, len(h.channels))
	for _, c := range h.channels {
		chs = append(chs, c)
	}
	h.mu.RUnlock()

	// Third-party integration sessions are self-managed: the integration
	// owns its own delivery (e.g. its own Telegram bot), so opendray never
	// mirrors their idle/ended notification cards to operator channels.
	// Non-session events (backup.* etc.) carry no origin and fall through.
	// Literal "integration" mirrors session.OriginIntegration; kept inline
	// to avoid a channel→session import just for one constant.
	//
	// Exception: session.attention. A session stalled on an approval
	// prompt has no one else to answer it, so the operator is told
	// whatever the origin.
	if skipForOrigin(ev) {
		return
	}

	sessionID := sessionIDFromEvent(ev)

	// The repeat-policy suppression key is the session id for session
	// events. Non-session events (e.g. backup.*) carry no session_id, so
	// they'd all collapse onto the same "topic|" key — under "once" mode
	// the first one would silence every later one for 24h. Key those on
	// their own id (backup_id) so each distinct backup notifies once.
	suppressKey := sessionID
	if suppressKey == "" {
		if data, ok := ev.Data.(map[string]any); ok {
			if bid, _ := data["backup_id"].(string); bid != "" {
				suppressKey = bid
			}
		}
	}

	// Suppress an idle card that would merely echo a reply the
	// turn-complete fast path already delivered to the chat. The agent
	// went quiet, the idle watcher re-reads the same last response — no
	// need to show it twice.
	if ev.Topic == "session.idle" {
		if data, ok := ev.Data.(map[string]any); ok {
			// The session.attention card that follows covers it.
			if waiting, _ := data["needs_attention"].(bool); waiting {
				return
			}
			if out, _ := data["recent_output"].(string); h.alreadyDelivered(sessionID, strings.TrimSpace(out)) {
				return
			}
		}
	}

	for _, c := range chs {
		// A muted channel silences ALL topics, backup alerts included —
		// muting is the operator's explicit "stop messaging me here". A
		// future per-category override could exempt backup failures, but
		// that's a channel-policy decision, deliberately not taken here.
		if h.isMuted(ctx, c.ID()) {
			continue
		}
		// Notifications are controlled by enabled + muted + the repeat
		// policy. "Channel on, not muted" implies notifications on — there's
		// no per-topic notify_on filter (the picker was redundant with mute
		// and two of its three topics never fired). The hub only dispatches
		// the events that matter (session.idle / session.ended), so every
		// enabled, unmuted channel gets them, deduped by the repeat policy.
		if h.suppressByPolicy(ctx, c.ID(), ev.Topic, suppressKey) {
			continue
		}

		// Render the card per-channel — different channels can have
		// different snippet preferences (omit snippet, smaller cap…).
		snip := h.snippetPrefs(ctx, c.ID())
		card := buildNotificationCard(ev, snip)
		textFallback := card.RenderText()

		msg := ChannelMessage{
			ChannelID:      c.ID(),
			Direction:      DirectionOutbound,
			ConversationID: "default",
			Text:           textFallback,
			Timestamp:      time.Now().UTC(),
			// Initialise so channel impls (Telegram etc.) can drop
			// "outbound_msg_id" here for reply-to indexing.
			Metadata: map[string]any{},
		}
		if err := h.sendWithFallback(ctx, c, msg, card); err != nil {
			h.log.Error("channel send failed", "id", c.ID(), "err", err)
			continue
		}
		if _, err := h.store.InsertMessage(ctx, msg); err != nil {
			h.log.Warn("outbound persist failed", "id", c.ID(), "err", err)
		}
		// Record routing hints so a future Telegram-style reply lands
		// on the right session.
		if sessionID != "" {
			h.lastSessMu.Lock()
			h.lastSess[c.ID()] = sessionID
			h.lastSessMu.Unlock()
			h.recordOutbound(c.ID(), msg.Metadata, sessionID)
		}
		h.bus.Publish(eventbus.Event{
			Topic: "channel.message_sent",
			Data: map[string]any{
				"channel_id": c.ID(),
				"topic":      ev.Topic,
			},
		})
	}
}

func (h *Hub) lookupLastSession(channelID string) string {
	h.lastSessMu.RLock()
	defer h.lastSessMu.RUnlock()
	return h.lastSess[channelID]
}

// recordOutbound stashes (channelID, outboundMsgID) -> sessionID so
// the next inbound that's a reply to outboundMsgID routes to that
// specific session. Caller passes channel-supplied msg.Metadata after
// a successful send; we look for "outbound_msg_id" by convention.
func (h *Hub) recordOutbound(channelID string, meta map[string]any, sessionID string) {
	if sessionID == "" || meta == nil {
		return
	}
	mid, _ := meta["outbound_msg_id"].(string)
	if mid == "" {
		return
	}
	now := time.Now()
	h.outboundMu.Lock()
	defer h.outboundMu.Unlock()
	chMap := h.outboundIndex[channelID]
	if chMap == nil {
		chMap = make(map[string]outboundEntry)
		h.outboundIndex[channelID] = chMap
	}
	chMap[mid] = outboundEntry{sessionID: sessionID, ts: now}
	// Cheap LRU: when over the cap, drop the oldest 25% in one pass.
	if len(chMap) > outboundIndexMax {
		evictOldest(chMap, len(chMap)/4)
	}
}

func evictOldest(m map[string]outboundEntry, n int) {
	if n <= 0 || len(m) == 0 {
		return
	}
	type kv struct {
		k string
		t time.Time
	}
	all := make([]kv, 0, len(m))
	for k, v := range m {
		all = append(all, kv{k, v.ts})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	for i := 0; i < n && i < len(all); i++ {
		delete(m, all[i].k)
	}
}

// lookupOutbound returns the session_id associated with a previous
// outbound notification on this channel.
func (h *Hub) lookupOutbound(channelID, outboundMsgID string) string {
	h.outboundMu.Lock()
	defer h.outboundMu.Unlock()
	if chMap, ok := h.outboundIndex[channelID]; ok {
		return chMap[outboundMsgID].sessionID
	}
	return ""
}

func (h *Hub) lookupActiveSession(channelID string) string {
	h.activeSessMu.RLock()
	defer h.activeSessMu.RUnlock()
	return h.activeSess[channelID]
}

func (h *Hub) setActiveSession(channelID, sessionID string) {
	h.activeSessMu.Lock()
	defer h.activeSessMu.Unlock()
	if sessionID == "" {
		delete(h.activeSess, channelID)
		return
	}
	h.activeSess[channelID] = sessionID
}

// SetActiveSession pins (or clears, when sessionID is "") the session
// that non-reply inbound messages from this channel route to. This is
// the public entry point for the /select command and the "Talk to"
// buttons on /list; routing precedence stays reply-to > active > last.
func (h *Hub) SetActiveSession(channelID, sessionID string) {
	h.setActiveSession(channelID, sessionID)
}

// ActiveSession returns the session currently pinned for a channel, or
// "" when none is set.
func (h *Hub) ActiveSession(channelID string) string {
	return h.lookupActiveSession(channelID)
}

// submitToSession types `text` into a session's PTY rune-by-rune,
// mimicking what xterm.js does for keyboard input — each rune is
// its own write, with a brief inter-key pause — then sends a
// final \r on its own as the Enter keypress.
//
// Why not a single text+\r write: some Ink-based input handlers
// classify any multi-byte PTY write as a paste burst. In paste
// mode the trailing Enter is swallowed as part of the paste
// payload (multi-line paste with embedded newline) instead of
// firing the submit handler. xterm.js sidesteps this by emitting
// one PTY write per real keystroke; we mirror that exactly so the
// CLI cannot tell our input apart from a human typing.
//
// Cost: ~5 ms per rune means a 20-rune chat message takes ~100 ms
// to "type" — at or below the human-perception threshold for
// chat interactions, and trivial compared to the round-trip to a
// remote model API. Long pastes (a multi-KB blob) would degrade,
// but operators paste those into the web admin, not Telegram.
//
// Cancellable via ctx — partial sends are surfaced as errors so
// the caller can report failure back to the chat. Submitting an
// empty body is a no-op for the typing loop but still emits the
// final Enter (useful for chat platforms that surface tap-Enter
// gestures as empty submissions).
func (h *Hub) submitToSession(ctx context.Context, sid, text string) error {
	if h.input == nil {
		return errors.New("session input not configured")
	}
	for _, r := range text {
		if err := h.input.Input(ctx, sid, []byte(string(r))); err != nil {
			return err
		}
		select {
		case <-time.After(perRuneDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// A slightly larger settle window between the last keystroke
	// and the Enter byte, mirroring the natural human pause before
	// pressing Return. Empirically this is what makes such CLIs fire
	// the submit handler instead of treating Enter as part of the
	// paste payload.
	select {
	case <-time.After(submitDelay):
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := h.input.Input(ctx, sid, []byte{'\r'}); err != nil {
		return fmt.Errorf("submit: %w", err)
	}
	return nil
}

// resolveTargetSession picks the session for an inbound non-command
// message. Priority:
//
//  1. reply-to-message — the user replied to a specific notification
//  2. /select override — explicit session pin for this channel
//  3. last-notified session — the simple "most recent" fallback
//
// Returns ("", false) when no target can be determined.
func (h *Hub) resolveTargetSession(msg ChannelMessage) (string, bool) {
	if rid, _ := msg.Metadata["reply_to_outbound_msg_id"].(string); rid != "" {
		if sid := h.lookupOutbound(msg.ChannelID, rid); sid != "" {
			return sid, true
		}
	}
	if sid := h.lookupActiveSession(msg.ChannelID); sid != "" {
		return sid, true
	}
	if sid := h.lookupLastSession(msg.ChannelID); sid != "" {
		return sid, true
	}
	return "", false
}

// sendWithFallback ships a card via CardSender when supported, else
// falls back to Channel.Send with the rendered text. Centralised so
// every outbound code path observes the same degradation rule.
//
// CardSender impls that return ErrNotSupported (e.g. a bridge whose
// adapter did not claim the "card" capability) trigger the same
// fallback as channels that don't implement CardSender at all.
func (h *Hub) sendWithFallback(ctx context.Context, c Channel, msg ChannelMessage, card *Card) error {
	if cs, ok := c.(CardSender); ok && card != nil {
		err := cs.SendCard(ctx, msg, card)
		if err == nil || !errors.Is(err, ErrNotSupported) {
			return err
		}
	}
	return c.Send(ctx, msg)
}

// CreateChannel registers a new channel and starts it if enabled.
func (h *Hub) CreateChannel(ctx context.Context, kind string, config json.RawMessage, enabled bool) (string, error) {
	if Lookup(kind) == nil {
		return "", fmt.Errorf("%w: %s", ErrUnknownKind, kind)
	}
	id := newID()
	if err := h.store.Insert(ctx, id, kind, config, enabled); err != nil {
		return "", err
	}
	if enabled && h.isStarted() {
		if err := h.spawn(ctx, channelRow{ID: id, Kind: kind, Config: config, Enabled: true}); err != nil {
			return "", err
		}
	}
	return id, nil
}

// UpdateChannel persists changes and restarts the impl when running.
// Pass nil for any unchanged field.
func (h *Hub) UpdateChannel(ctx context.Context, id string, config json.RawMessage, enabled *bool) error {
	if err := h.store.Update(ctx, id, config, enabled); err != nil {
		return err
	}
	row, err := h.store.Get(ctx, id)
	if err != nil {
		return err
	}
	h.mu.Lock()
	existing, running := h.channels[id]
	delete(h.channels, id)
	h.mu.Unlock()
	if running {
		_ = existing.Stop(ctx)
	}
	// Cooldown bookkeeping is keyed by channelID — drop it on update so
	// a freshly-lowered cooldown isn't blocked by an old timestamp.
	h.forgetNotifyState(id)
	if row.Enabled && h.isStarted() {
		return h.spawn(ctx, row)
	}
	return nil
}

// DeleteChannel stops the running impl (if any) and removes the row.
func (h *Hub) DeleteChannel(ctx context.Context, id string) error {
	h.mu.Lock()
	ch, ok := h.channels[id]
	delete(h.channels, id)
	h.mu.Unlock()
	if ok {
		_ = ch.Stop(ctx)
	}
	h.forgetNotifyState(id)
	return h.store.Delete(ctx, id)
}

// LookupWebhook returns the WebhookHandler-implementing channel with
// the given id, or (nil, false) when the channel either does not exist
// or does not accept webhooks. Used by the public webhook route to
// route inbound HTTP POSTs to the right impl.
func (h *Hub) LookupWebhook(id string) (WebhookHandler, bool) {
	h.mu.RLock()
	c, ok := h.channels[id]
	h.mu.RUnlock()
	if !ok {
		return nil, false
	}
	wh, ok := c.(WebhookHandler)
	return wh, ok
}

// SendTest pushes a fixed text message via channel.Send.
func (h *Hub) SendTest(ctx context.Context, id string) error {
	h.mu.RLock()
	ch, ok := h.channels[id]
	h.mu.RUnlock()
	if !ok {
		return ErrNotFound
	}
	return ch.Send(ctx, ChannelMessage{
		ChannelID:      id,
		Direction:      DirectionOutbound,
		ConversationID: "default",
		Text:           "OpenDray channel test ✓",
		Timestamp:      time.Now().UTC(),
	})
}

// List returns the persisted channels along with a "running" flag.
func (h *Hub) List(ctx context.Context) ([]ChannelView, error) {
	rows, err := h.store.List(ctx)
	if err != nil {
		return nil, err
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]ChannelView, 0, len(rows))
	for _, r := range rows {
		ch, running := h.channels[r.ID]
		out = append(out, viewOf(r, ch, running))
	}
	return out, nil
}

// Get returns one channel view.
func (h *Hub) Get(ctx context.Context, id string) (ChannelView, error) {
	r, err := h.store.Get(ctx, id)
	if err != nil {
		return ChannelView{}, err
	}
	h.mu.RLock()
	ch, running := h.channels[id]
	h.mu.RUnlock()
	return viewOf(r, ch, running), nil
}

// viewOf renders the public REST shape for one channel row, including
// the capability list and muted flag (both read live from the running
// impl + config JSON respectively). Channels that have not been
// instantiated yet report only the text capability.
func viewOf(r channelRow, ch Channel, running bool) ChannelView {
	caps := []Capability{CapText}
	if ch != nil {
		caps = Capabilities(ch)
	}
	muted := false
	if len(r.Config) > 0 {
		var cfg struct {
			Muted bool `json:"muted"`
		}
		_ = json.Unmarshal(r.Config, &cfg)
		muted = cfg.Muted
	}
	return ChannelView{
		ID:           r.ID,
		Kind:         r.Kind,
		Config:       r.Config,
		Enabled:      r.Enabled,
		Running:      running,
		Capabilities: caps,
		Muted:        muted,
	}
}

// ChannelView is the public wire shape for REST.
type ChannelView struct {
	ID           string          `json:"id"`
	Kind         string          `json:"kind"`
	Config       json.RawMessage `json:"config"`
	Enabled      bool            `json:"enabled"`
	Running      bool            `json:"running"`
	Capabilities []Capability    `json:"capabilities"`
	Muted        bool            `json:"muted"`
}

func (h *Hub) isStarted() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.started
}

// snippetPrefs is the per-channel preference for embedding the
// terminal tail in session.* notifications.
//
// MaxChars semantics: 0 (the default) means "no cap — channel impl
// handles platform chunking". A positive value applies a hard cap
// with the "[…]" elided-prefix marker.
type snippetPrefs struct {
	Include  bool
	MaxChars int
}

// snippetPrefsFor reads notify_include_snippet (default true) and
// notify_snippet_max_chars (default 0 = no cap → multi-message
// chunking takes over) from the channel's config JSON.
func (h *Hub) snippetPrefs(ctx context.Context, channelID string) snippetPrefs {
	out := snippetPrefs{Include: true, MaxChars: 0}
	row, err := h.store.Get(ctx, channelID)
	if err != nil {
		return out
	}
	var cfg struct {
		Include  *bool `json:"notify_include_snippet"`
		MaxChars *int  `json:"notify_snippet_max_chars"`
	}
	_ = json.Unmarshal(row.Config, &cfg)
	if cfg.Include != nil {
		out.Include = *cfg.Include
	}
	if cfg.MaxChars != nil && *cfg.MaxChars >= 0 {
		out.MaxChars = *cfg.MaxChars
	}
	return out
}

// buildNotificationCard turns a dispatched event (session.*, backup.*,
// pr.checks_completed) into a structured Card.
// Cards always carry a body and (for known events) a row of inline
// action buttons. Channels without CardSender get the RenderText()
// fallback.
//
// session.idle bodies are rendered as plain text (no code-fence
// wrapper, no parse_mode-specific markdown). The reasoning:
//
//   - Wrapping a long Claude reply in ``` makes Telegram show it as
//     monospace, which is fine for shell output but wrong for
//     prose responses (the actual JSONL content).
//   - Telegram legacy parse_mode=Markdown breaks on Claude's
//     `**bold**` (GitHub-flavored) and can return 400 mid-message,
//     killing the rest of the chunked stream.
//
// Long content is left intact when MaxChars==0 (the new default) —
// channel impls (Telegram, etc.) chunk into multiple messages
// automatically. Operators who want a hard cap can still set
// notify_snippet_max_chars from the UI.
func buildNotificationCard(ev eventbus.Event, snip snippetPrefs) *Card {
	data, _ := ev.Data.(map[string]any)
	sid, _ := data["session_id"].(string)
	switch ev.Topic {
	case "backup.failed":
		bid, _ := data["backup_id"].(string)
		emsg, _ := data["error"].(string)
		return &Card{
			Header: &CardHeader{Title: "Backup failed", Color: "red"},
			Elements: []CardElement{
				CardMarkdown{Content: fmt.Sprintf(
					"Backup `%s` failed: %s", bid, trimForCardN(emsg, 300))},
				CardActions{Buttons: [][]ButtonOption{{
					{Text: "Open backups", Value: "nav:/backups"},
					{Text: "Mute", Value: "cmd:/notify off"},
				}}},
			},
		}
	case "backup.verify_failed":
		bid, _ := data["backup_id"].(string)
		emsg, _ := data["error"].(string)
		return &Card{
			Header: &CardHeader{Title: "Backup unverified", Color: "red"},
			Elements: []CardElement{
				CardMarkdown{Content: fmt.Sprintf(
					"Backup `%s` was written but failed verification: %s",
					bid, trimForCardN(emsg, 300))},
				CardActions{Buttons: [][]ButtonOption{{
					{Text: "Open backups", Value: "nav:/backups"},
					{Text: "Mute", Value: "cmd:/notify off"},
				}}},
			},
		}
	case "session.idle":
		ms := toInt64(data["idle_for_ms"])
		body := fmt.Sprintf("Session %s went idle (silent for %ds).", sid, ms/1000)
		if snip.Include {
			recent, _ := data["recent_output"].(string)
			if snip.MaxChars > 0 {
				recent = trimForCardN(recent, snip.MaxChars)
			}
			if recent = strings.TrimSpace(recent); recent != "" {
				body += "\n\n" + recent
			}
		}
		return &Card{
			Header: &CardHeader{Title: "Session idle", Color: "yellow"},
			Elements: []CardElement{
				CardMarkdown{Content: body},
				// Buttons emit slash-command payloads that the app
				// wires via session.RegisterChannelCommands. Resume
				// re-spawns a stopped/idle session; End stops a
				// running one; Mute silences the channel.
				CardActions{Buttons: [][]ButtonOption{{
					{Text: "Resume", Value: "cmd:/resume " + sid, Style: "primary"},
					{Text: "End", Value: "cmd:/end " + sid, Style: "danger"},
					{Text: "Mute", Value: "cmd:/notify off"},
				}}},
			},
		}
	case "session.attention":
		body := fmt.Sprintf("Session %s is waiting for a permission decision.", sid)
		if snip.Include {
			prompt, _ := data["prompt"].(string)
			if snip.MaxChars > 0 {
				prompt = trimForCardN(prompt, snip.MaxChars)
			}
			if prompt = strings.TrimSpace(prompt); prompt != "" {
				body += "\n\n" + prompt
			}
		}
		return &Card{
			Header: &CardHeader{Title: "Approval needed", Color: "red"},
			Elements: []CardElement{
				CardMarkdown{Content: body},
				CardActions{Buttons: [][]ButtonOption{{
					{Text: "End", Value: "cmd:/end " + sid, Style: "danger"},
					{Text: "Mute", Value: "cmd:/notify off"},
				}}},
			},
		}
	case "session.ended":
		exit := toInt64(data["exit_code"])
		color := "green"
		if exit != 0 {
			color = "red"
		}
		return &Card{
			Header: &CardHeader{Title: "Session ended", Color: color},
			Elements: []CardElement{
				CardMarkdown{Content: fmt.Sprintf("Session `%s` ended with exit_code=%d.", sid, exit)},
				// Resume re-spawns the ended session under the same
				// id. The legacy "Spawn similar" button was dropped
				// because its /spawn-like handler was never wired.
				CardActions{Buttons: [][]ButtonOption{{
					{Text: "Resume", Value: "cmd:/resume " + sid, Style: "primary"},
					{Text: "Open log", Value: "nav:/sessions/" + sid},
				}}},
			},
		}
	case "pr.checks_completed":
		// Sent by internal/prwatcher when a tracked PR's CI suite
		// finishes. Conclusion is the aggregate verdict: "success",
		// "failure", or "mixed". Card colour mirrors the verdict
		// so the operator can recognise it at a glance in chat.
		conclusion, _ := data["conclusion"].(string)
		number := toInt64(data["pr_number"])
		title, _ := data["pr_title"].(string)
		prURL, _ := data["pr_url"].(string)
		head, _ := data["pr_head"].(string)
		base, _ := data["pr_base"].(string)
		checks := toInt64(data["checks"])

		color := "green"
		verdict := "Passed"
		switch conclusion {
		case "failure":
			color = "red"
			verdict = "Failed"
		case "mixed":
			color = "yellow"
			verdict = "Mixed"
		}
		body := fmt.Sprintf(
			"PR #%d — *%s*  \n%s → %s · %s · %d checks",
			number, title, head, base, verdict, checks,
		)
		elements := []CardElement{
			CardMarkdown{Content: body},
		}
		if prURL != "" {
			elements = append(elements, CardActions{
				Buttons: [][]ButtonOption{{
					{Text: "Open PR", Value: "nav:" + prURL, Style: "primary"},
				}},
			})
		}
		return &Card{
			Header:   &CardHeader{Title: "CI checks complete", Color: color},
			Elements: elements,
		}
	}
	return &Card{
		Elements: []CardElement{
			CardMarkdown{Content: fmt.Sprintf("%s: %s", ev.Topic, sid)},
		},
	}
}

// trimForCardN hard-caps the recent_output snippet so the card stays
// within the per-channel message limit. When trimming, keeps the
// *trailing* portion (most recent / most relevant) and prepends a
// "[…]" marker so the reader knows content was elided.
func trimForCardN(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || len(s) <= max {
		return s
	}
	tail := s[len(s)-max:]
	// Avoid splitting in the middle of a UTF-8 rune.
	for i := 0; i < 4 && len(tail) > 0; i++ {
		if tail[0]&0xC0 == 0x80 {
			tail = tail[1:]
			continue
		}
		break
	}
	return "[…]\n" + tail
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

func newID() string {
	var b [9]byte
	_, _ = rand.Read(b[:])
	return "ch_" + base64.RawURLEncoding.EncodeToString(b[:])
}
