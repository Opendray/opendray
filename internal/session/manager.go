package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
	"github.com/hinshun/vt10x"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/opendray/opendray-v2/internal/eventbus"
	"github.com/opendray/opendray-v2/internal/workspace"
)

const (
	// DefaultRingSize is the per-session stdout ring buffer capacity.
	DefaultRingSize = 1 << 20 // 1 MiB
	fanoutBuffer    = 64
	pumpBufSize     = 4096
	terminateGrace  = 3 * time.Second

	// defaultIdleThreshold is deliberately generous: "idle" is only a
	// soft notification/label — the session process keeps running and
	// flips back to running on the next output — so a short value just
	// makes healthy sessions look idle during normal think/tool pauses.
	// Override per-deploy via [session] idle_threshold or the
	// OPENDRAY_SESSION_IDLE_THRESHOLD env var.
	defaultIdleThreshold = 5 * time.Minute
	defaultIdleInterval  = 5 * time.Second

	// defaultTurnThreshold / defaultTurnInterval drive turn-complete
	// detection: a short quiescence after observed output that means
	// "the agent likely finished replying". Distinct from idle (which
	// is a much longer "nobody's home" window) — a turn fires in
	// seconds so a chat channel can stop its "typing…" indicator and
	// deliver the reply promptly. Only armed sessions (ExpectTurn) are
	// watched, so the bus stays quiet during ordinary work.
	defaultTurnThreshold = 3 * time.Second
	defaultTurnInterval  = 1 * time.Second

	// autoResumeConcurrency bounds how many interrupted sessions are
	// re-spawned in parallel at startup. Each resume runs a provider
	// Prepare (token reads, MCP config) + pty.Start, so we throttle to
	// avoid a thundering herd on a box that just (re)booted. The total
	// count is unbounded by default — the throttle, not a cap, keeps the
	// spike bounded; OPENDRAY_AUTO_RESUME_MAX adds an optional hard cap.
	autoResumeConcurrency = 4

	// defaultVTCols / defaultVTRows seed the virtual terminal we keep
	// for screen snapshots. Most modern CLIs query the real PTY size on
	// startup and re-render to fit, so the actual width arrives via the
	// first /resize call — these defaults just give a sane initial
	// canvas. Cards rendering wider than this get clipped.
	defaultVTCols = 120
	defaultVTRows = 40
)

// ManagerOption mutates Manager defaults; pass to NewManager.
type ManagerOption func(*Manager)

// WithIdleThreshold sets how long a session must be silent before
// session.idle fires. Pass 0 to disable idle detection.
// ClaudeAccountResolver is the minimum cliacct surface the manager needs
// for rate-limit auto-failover (marking/checking throttled accounts and
// picking the next account to switch a throttled session to) and for
// carrying the conversation transcript across an account switch. Wiring it as
// a small interface keeps session free of the cliacct ↔ session
// cyclic-dep risk and lets tests inject a fake. Nil disables failover.
type ClaudeAccountResolver interface {
	// MarkClaudeAccountThrottled records that an account is rate-
	// limited until the given time. Called by the rate-limit scanner
	// hooked into pumpStdout when a session's PTY surfaces the
	// "session limit · resets HH:MM" banner.
	MarkClaudeAccountThrottled(accountID string, until time.Time)
	// IsClaudeAccountThrottled reports whether an account is in the
	// throttle map right now. Used to short-circuit repeat scans on
	// the same banner so failover only fires once per rate-limit hit.
	IsClaudeAccountThrottled(accountID string) bool
	// PickFailoverClaudeAccount picks the next account to switch a
	// throttled session to. Returns "" + nil when no non-throttled
	// enabled account is available.
	PickFailoverClaudeAccount(ctx context.Context, currentAccountID string) (string, error)
	// ResolveClaudeConfigDir returns the CLAUDE_CONFIG_DIR an account's
	// transcripts live under ("" id → the CLI default ~/.claude), so
	// SwitchClaudeAccount can move the conversation into the new
	// account's projects tree and --resume it there.
	ResolveClaudeConfigDir(ctx context.Context, accountID string) (string, error)
}

// WithClaudeAccountResolver injects the cliacct resolver the manager uses
// for rate-limit auto-failover (throttle tracking + next-account
// selection). Defaults to nil (failover disabled) so existing callers
// keep working unchanged.
func WithClaudeAccountResolver(r ClaudeAccountResolver) ManagerOption {
	return func(m *Manager) { m.claudeAccounts = r }
}

// AntigravityAccountResolver is the minimum agyacct surface the manager
// needs to keep an antigravity session's conversation across a restart or
// an account switch. agy stores conversations as portable per-HOME SQLite
// dbs, so: resolve an account's HOME, find the conversation for a cwd, and
// (on switch) copy it into the new account's HOME. Wired as an interface
// to keep session free of an agyacct import. Nil disables resume/carry
// (antigravity sessions then start fresh on restart/switch).
type AntigravityAccountResolver interface {
	// AccountHome returns the HOME dir for an account id ("" → the
	// gateway user's default ~/.gemini login).
	AccountHome(ctx context.Context, id string) (string, error)
	// ConversationIDForCwd returns the most-recent agy conversation id
	// for cwd under home, or "" if none.
	ConversationIDForCwd(home, cwd string) string
	// CopyConversation copies conversation convID from srcHome into
	// dstHome and records cwd->convID there, so it resumes under the new
	// account. No-op when src == dst.
	CopyConversation(srcHome, dstHome, convID, cwd string) error
}

// CodexAccountResolver is the minimum codexacct surface the manager needs
// to carry a codex conversation across an account switch: the credential
// CODEX_HOME (where durable rollouts live) for an account id ("" → the
// gateway default ~/.codex). Wired as an interface to keep session free of
// a codexacct import. Nil → switches start a fresh conversation.
type CodexAccountResolver interface {
	AccountHome(ctx context.Context, id string) (string, error)
}

// WithCodexAccountResolver injects the codexacct resolver SwitchCodexAccount
// uses to move the conversation rollout into the new account's home.
func WithCodexAccountResolver(r CodexAccountResolver) ManagerOption {
	return func(m *Manager) { m.codexAccounts = r }
}

// WithAntigravityAccountResolver injects the agyacct resolver used to
// resume/carry antigravity conversations across restart + account switch.
// Defaults to nil (sessions start fresh).
func WithAntigravityAccountResolver(r AntigravityAccountResolver) ManagerOption {
	return func(m *Manager) { m.antigravityAccounts = r }
}

// GrokAccountResolver is the minimum grokacct surface the manager needs to
// carry a grok conversation across an account switch: each account is its
// own GROK_HOME, and grok keeps sessions under <GROK_HOME>/sessions, so
// the switch copies the session dir from the old home into the new one
// and resumes it there. Nil → the switch falls back to a recap.
type GrokAccountResolver interface {
	// AccountHome returns the GROK_HOME for an account id ("" → the
	// gateway user's default grok home).
	AccountHome(ctx context.Context, id string) (string, error)
}

// WithGrokAccountResolver injects the grokacct resolver SwitchGrokAccount
// uses to carry the conversation into the new account's GROK_HOME.
func WithGrokAccountResolver(r GrokAccountResolver) ManagerOption {
	return func(m *Manager) { m.grokAccounts = r }
}

// WithAutoFailoverEnabled flips on the rate-limit-aware auto-failover
// behavior: pumpStdout scans each Claude session's PTY output for the
// "session limit · resets HH:MM" banner and, on a match, marks the
// current account throttled and switches the session to the next
// non-throttled enabled account (via SwitchClaudeAccount with full
// transcript migration). Requires WithClaudeAccountResolver to also
// be wired. Default false so existing operators aren't surprised by
// silent account switches.
func WithAutoFailoverEnabled(enabled bool) ManagerOption {
	return func(m *Manager) { m.autoFailoverEnabled = enabled }
}

// WithIntegrationSpawnProfiles wires the resolver the manager uses to
// look up the provider-agnostic spawn profile (MCP servers + system
// prompt + auto-approve) an integration declares, and apply it to every
// session that integration creates. Defaults to nil (injection disabled)
// so existing callers keep working unchanged.
func WithIntegrationSpawnProfiles(p IntegrationSpawnProfiles) ManagerOption {
	return func(m *Manager) { m.spawnProfiles = p }
}

// WithWorkspaces wires worktree isolation: wm creates/reclaims managed
// worktrees, r keeps the work_dir → cwd canonicalization map that the
// memory/dbtool/projectdoc services consult. Both must be non-nil.
func WithWorkspaces(wm *workspace.Manager, r *workspace.Resolver) ManagerOption {
	return func(m *Manager) {
		m.workspaces = wm
		m.wsResolver = r
	}
}

func WithIdleThreshold(d time.Duration) ManagerOption {
	return func(m *Manager) { m.idleThreshold = d }
}

// WithIdleInterval sets the idle-detector poll cadence. Lower values
// improve latency; higher values reduce wakeups.
func WithIdleInterval(d time.Duration) ManagerOption {
	return func(m *Manager) { m.idleInterval = d }
}

// WithTurnThreshold sets how long a session must be silent (after
// producing output) before session.turn_completed fires for an armed
// (ExpectTurn) session. Pass 0 to disable turn detection. Keep this
// well below the idle threshold — it's a "reply settled" signal, not
// an "abandoned" one.
func WithTurnThreshold(d time.Duration) ManagerOption {
	return func(m *Manager) { m.turnThreshold = d }
}

// WithClaudeHistoryConfig overrides the Claude transcript discovery
// paths used by Manager.History. Empty config = built-in HOME defaults.
func WithClaudeHistoryConfig(cfg ClaudeHistoryConfig) ManagerOption {
	return func(m *Manager) { m.claudeHistoryCfg = cfg }
}

// WithCodexHistoryConfig overrides the Codex sessions root used by
// Manager.History. Empty config = built-in ~/.codex/sessions default.
func WithCodexHistoryConfig(cfg CodexHistoryConfig) ManagerOption {
	return func(m *Manager) { m.codexHistoryCfg = cfg }
}

// WithAntigravityHistoryConfig overrides the agy conversations root used
// by Manager.Transcript. Empty config = ~/.gemini/antigravity-cli/
// conversations default.
func WithAntigravityHistoryConfig(cfg AntigravityHistoryConfig) ManagerOption {
	return func(m *Manager) { m.antigravityHistoryCfg = cfg }
}

// WithGrokHistoryConfig overrides the grok session-transcript discovery
// paths used by SwitchGrokAccount's carry-context recap. Empty config =
// built-in <GROK_HOME or ~/.grok>/sessions + ~/.grok-accounts/*/sessions.
func WithGrokHistoryConfig(cfg GrokHistoryConfig) ManagerOption {
	return func(m *Manager) { m.grokHistoryCfg = cfg }
}

// WithSessionEnv injects extra environment variables into every spawned
// session, beneath provider-specific env (so a provider can still
// override a key deliberately). Used for gateway-level tool credentials
// like the Jev API key, so any provider's agent can call the tool with no
// per-provider setup. Empty map = no-op.
func WithSessionEnv(env map[string]string) ManagerOption {
	return func(m *Manager) { m.sessionEnv = env }
}

// Manager owns the lifecycle of all live sessions in this process.
// Sessions are persisted in postgres for visibility / audit, but the
// authoritative state for a running session is the in-memory map here.
type Manager struct {
	log                 *slog.Logger
	bus                 *eventbus.Hub
	store               *sessionStore
	providers           ProviderResolver
	opencodeSessions    OpenCodeSessionLocator     // optional; nil disables opencode resume
	claudeAccounts      ClaudeAccountResolver      // optional; nil disables transcript migration + failover
	antigravityAccounts AntigravityAccountResolver // optional; nil disables antigravity conversation resume/carry
	codexAccounts       CodexAccountResolver       // optional; nil disables codex conversation carry on account switch
	autoFailoverEnabled bool                       // when true + claudeAccounts != nil, rate-limit scanner is hot
	spawnProfiles       IntegrationSpawnProfiles   // optional; nil disables integration spawn-profile injection

	idleThreshold time.Duration
	idleInterval  time.Duration
	turnThreshold time.Duration
	turnInterval  time.Duration

	claudeHistoryCfg      ClaudeHistoryConfig
	codexHistoryCfg       CodexHistoryConfig
	antigravityHistoryCfg AntigravityHistoryConfig
	grokHistoryCfg        GrokHistoryConfig
	grokAccounts          GrokAccountResolver // optional; nil → grok switch carries a recap only
	sessionEnv            map[string]string   // gateway-level env injected into every session (e.g. Jev key)

	// workspaces + wsResolver enable worktree isolation. Both nil →
	// isolation requests are rejected and every session runs in cwd,
	// exactly the pre-worktree behaviour.
	workspaces *workspace.Manager
	wsResolver *workspace.Resolver
	// wtMu guards the reclaim-vs-create race on worktree roots:
	// wtPending counts creates in flight that will reference a root
	// (reclaim skips a root with pending refs), wtReclaiming marks
	// roots whose git teardown is running (creates refuse to inherit
	// them). See holdWorktree / reclaimWorktree.
	wtMu         sync.Mutex
	wtPending    map[string]int
	wtReclaiming map[string]struct{}

	mu       sync.RWMutex
	closed   bool
	sessions map[string]*runningSession
	// starting holds the ids with a (re)spawn currently in flight,
	// guarded by mu. It closes the check-then-spawn TOCTOU in Start: the
	// in-memory state guard is released before spawn (which re-locks mu to
	// insert into sessions), so without this reservation two concurrent
	// resumes of the same terminal row would both pass the guard and spawn
	// duplicate processes against the same cwd. Reserve under mu before
	// spawning; release when spawn completes.
	starting map[string]struct{}
	wg       sync.WaitGroup

	// stopRequested tracks session ids the user has explicitly asked
	// to stop. waitExit consumes this to decide between StateStopped
	// (user) vs StateEnded (process exited on its own). Mirrors v1
	// hub.go's stopRequested map.
	stopMu        sync.Mutex
	stopRequested map[string]bool
}

// markStopRequested records that the user asked for a stop. Idempotent.
func (m *Manager) markStopRequested(id string) {
	m.stopMu.Lock()
	if m.stopRequested == nil {
		m.stopRequested = make(map[string]bool)
	}
	m.stopRequested[id] = true
	m.stopMu.Unlock()
}

// consumeStopRequest returns true (and clears) if the session was
// stopped by an explicit user request.
func (m *Manager) consumeStopRequest(id string) bool {
	m.stopMu.Lock()
	defer m.stopMu.Unlock()
	if m.stopRequested == nil {
		return false
	}
	v := m.stopRequested[id]
	delete(m.stopRequested, id)
	return v
}

// isClosing reports whether Shutdown has begun. waitExit uses it to
// record a daemon-driven exit as 'interrupted' (resume on next start)
// rather than 'ended' (a real, agent-initiated exit).
func (m *Manager) isClosing() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.closed
}

// runningSession holds the runtime state for one active PTY-backed
// session. The exported view (Manager.Get returns Session) snapshots
// `sess` under sessMu.
type runningSession struct {
	sessMu sync.RWMutex
	sess   Session

	cmd  *exec.Cmd
	pty  *os.File
	ring *RingBuffer
	// vt is a virtual-terminal emulator fed in lockstep with `ring`.
	// ring keeps the byte-stream history for client replay; vt keeps
	// the *current screen* (post-redraw) for snapshots used by
	// notifications / previews. Without vt, snapshotting the ring
	// just yields raw TUI redraw frames.
	vt vt10x.Terminal

	tempDir string // per-session scratch dir, removed on session.ended
	// onExit is the provider's PrepareOutput.OnExit hook, run by the pump
	// before tempDir is removed. Nil for providers without one.
	onExit func() string

	subsMu sync.Mutex
	subs   map[chan []byte]struct{}

	activityMu   sync.Mutex
	lastActivity time.Time
	isIdle       bool
	// expectTurn arms turn-complete detection: set by ExpectTurn when a
	// channel forwards a message into this session and wants to know
	// when the agent's reply settles. expectAt is the arming instant —
	// a turn only fires once we've seen output at or after it, so a
	// no-op submit can't trip an instant false "turn done".
	expectTurn bool
	expectAt   time.Time

	// rlMu protects rlWindow + rlLastScan. The window is a small
	// rolling buffer (≤rateLimitWindowBytes) populated from the same
	// chunk stream pumpStdout writes to the ring + fanout. Used by
	// the rate-limit scanner to detect the Claude "session limit"
	// banner without re-reading the full 1 MiB ring.
	rlMu       sync.Mutex
	rlWindow   []byte
	rlLastScan time.Time

	endOnce sync.Once
	endedCh chan struct{}
}

const (
	// rateLimitWindowBytes is the rolling buffer size the rate-limit
	// scanner sees. The banner is ≤80 bytes; 4 KiB gives plenty of
	// room for it to remain visible across several ANSI redraws.
	rateLimitWindowBytes = 4 * 1024
	// rateLimitScanCooldown bounds how often a single session re-runs
	// the regex. Without this, a banner that persists in PTY output
	// would drive the scanner on every chunk; with it, we scan at
	// most once per 5 seconds per session.
	rateLimitScanCooldown = 5 * time.Second
)

// appendRateLimitWindow appends chunk to the rolling rate-limit
// window, truncating from the front when the size exceeds the cap.
// Returns true if enough time has elapsed since the last scan that
// the caller should now run ScanForRateLimitBanner against rlWindow.
func (rs *runningSession) appendRateLimitWindow(chunk []byte, now time.Time) bool {
	rs.rlMu.Lock()
	defer rs.rlMu.Unlock()
	rs.rlWindow = append(rs.rlWindow, chunk...)
	if len(rs.rlWindow) > rateLimitWindowBytes {
		// Slide: keep the most recent rateLimitWindowBytes.
		rs.rlWindow = rs.rlWindow[len(rs.rlWindow)-rateLimitWindowBytes:]
	}
	if now.Sub(rs.rlLastScan) < rateLimitScanCooldown {
		return false
	}
	rs.rlLastScan = now
	return true
}

// rateLimitWindow returns a copy of the current rolling window so the
// scanner can run without holding rlMu during regex evaluation.
func (rs *runningSession) rateLimitWindow() []byte {
	rs.rlMu.Lock()
	defer rs.rlMu.Unlock()
	cp := make([]byte, len(rs.rlWindow))
	copy(cp, rs.rlWindow)
	return cp
}

// clearRateLimitWindow drops the rolling buffer — called after a
// successful failover so the same banner can't be matched twice from
// the bytes that were already in the window before the switch.
func (rs *runningSession) clearRateLimitWindow() {
	rs.rlMu.Lock()
	defer rs.rlMu.Unlock()
	rs.rlWindow = nil
}

// markActive records new activity and reports whether the session was
// previously idle (so the caller can flip state back to running).
func (rs *runningSession) markActive(t time.Time) bool {
	rs.activityMu.Lock()
	defer rs.activityMu.Unlock()
	rs.lastActivity = t
	wasIdle := rs.isIdle
	rs.isIdle = false
	return wasIdle
}

// arm marks the session as awaiting a reply turn as of t. The next
// active→quiet transition (see checkTurnComplete) fires exactly one
// session.turn_completed. Idempotent re-arming just moves the marker.
func (rs *runningSession) arm(t time.Time) {
	rs.activityMu.Lock()
	defer rs.activityMu.Unlock()
	rs.expectTurn = true
	rs.expectAt = t
}

// checkTurnComplete reports whether an armed session has just settled
// into a completed reply turn: it's armed, has produced output at or
// after the arming instant, and has now been quiet for >= threshold.
// Returns true exactly once per arming (it disarms on fire) so the
// caller emits a single session.turn_completed.
func (rs *runningSession) checkTurnComplete(now time.Time, threshold time.Duration) bool {
	rs.activityMu.Lock()
	defer rs.activityMu.Unlock()
	if !rs.expectTurn {
		return false
	}
	// No output seen since we armed → the agent hasn't started
	// replying yet; keep waiting (the channel layer's own cap stops a
	// never-answering session from showing "typing…" forever).
	if rs.lastActivity.Before(rs.expectAt) {
		return false
	}
	if now.Sub(rs.lastActivity) >= threshold {
		rs.expectTurn = false
		return true
	}
	return false
}

// checkIdle returns true if the session has just transitioned from
// active to idle (silent for >= threshold). Returns false if already
// idle (so callers fire session.idle once per idle window) or still
// active.
func (rs *runningSession) checkIdle(now time.Time, threshold time.Duration) bool {
	rs.activityMu.Lock()
	defer rs.activityMu.Unlock()
	if rs.isIdle {
		return false
	}
	if now.Sub(rs.lastActivity) >= threshold {
		rs.isIdle = true
		return true
	}
	return false
}

func NewManager(pool *pgxpool.Pool, bus *eventbus.Hub, providers ProviderResolver, log *slog.Logger, opts ...ManagerOption) *Manager {
	if log == nil {
		log = slog.Default()
	}
	m := &Manager{
		log:           log.With("component", "session"),
		bus:           bus,
		store:         newStore(pool),
		providers:     providers,
		sessions:      make(map[string]*runningSession),
		starting:      make(map[string]struct{}),
		idleThreshold: defaultIdleThreshold,
		idleInterval:  defaultIdleInterval,
		turnThreshold: defaultTurnThreshold,
		turnInterval:  defaultTurnInterval,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// ReconcileStartup reconciles DB rows left non-terminal by a prior
// gateway process (their PTYs died with it). Each such row is marked
// 'interrupted', then — unless OPENDRAY_NO_AUTO_RESUME is set — the
// session is re-spawned via Start, which for claude resumes the
// original transcript (--resume <claude_session_id>) so a daemon
// restart (e.g. a self-update) no longer destroys live work. Call once
// after NewManager and before serving traffic; failures to resume a
// single session are logged and skipped, never fatal.
func (m *Manager) ReconcileStartup(ctx context.Context) error {
	// Rebuild the worktree canonicalization registry from persisted
	// rows so scope keys reported from inside worktrees (antigravity /
	// dbtool Getwd derivation) map back to their project immediately —
	// including for terminal rows, which can be restarted into the
	// same worktree later.
	if m.wsResolver != nil && m.workspaces != nil {
		if rows, err := m.store.List(ctx); err == nil {
			for _, s := range rows {
				if s.WorkDir == "" {
					continue
				}
				if root := m.workspaces.RootOf(s.WorkDir); root != "" {
					m.wsResolver.Register(root, s.WorkDir, s.Cwd)
				}
			}
		} else {
			m.log.Warn("worktree registry rebuild failed; scope-key canonicalization degraded", "err", err)
		}
	}

	// Crash path: a daemon that was SIGKILLed (or died hard) never ran
	// waitExit, so its sessions are still 'running'/'idle'/'pending'.
	// Flip them to 'interrupted'. A clean shutdown already marked its
	// sessions 'interrupted' from waitExit, so nothing to flip there.
	if _, err := m.store.MarkRunningAsInterrupted(ctx); err != nil {
		return err
	}
	// Resume everything left in 'interrupted' — both the rows just
	// flipped above (crash) and those recorded by waitExit during a
	// graceful restart. This is the set that must come back live.
	ids, err := m.store.ListInterrupted(ctx)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	if os.Getenv("OPENDRAY_NO_AUTO_RESUME") != "" {
		m.log.Info("interrupted sessions present on startup; auto-resume disabled",
			"count", len(ids), "reason", "OPENDRAY_NO_AUTO_RESUME set")
		return nil
	}

	// Optional hard cap. ids are newest-first, so a cap keeps the most
	// recent and leaves the rest 'interrupted' (recoverable via an
	// explicit Start). 0 / unset = no cap.
	var skipped int
	if max := autoResumeMaxFromEnv(); max > 0 && len(ids) > max {
		skipped = len(ids) - max
		ids = ids[:max]
	}

	// Resume in the background with bounded concurrency: startup must
	// not block on N PTY spawns, and we must not fan out an unbounded
	// burst at boot. Per-session failures are logged and leave the row
	// 'interrupted' for a later manual / next-boot resume.
	m.log.Info("auto-resuming interrupted sessions in background",
		"count", len(ids), "skipped_over_cap", skipped,
		"concurrency", autoResumeConcurrency)
	go m.resumeInterrupted(ctx, ids)
	return nil
}

// resumeInterrupted re-spawns the given sessions, at most
// autoResumeConcurrency at a time, stopping early if ctx is cancelled
// (gateway shutting down). Runs in its own goroutine off ReconcileStartup.
func (m *Manager) resumeInterrupted(ctx context.Context, ids []string) {
	sem := make(chan struct{}, autoResumeConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var resumed, failed int
	for _, id := range ids {
		if ctx.Err() != nil {
			break // shutting down — stop launching more resumes
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := m.Start(ctx, id); err != nil {
				m.log.Warn("startup auto-resume failed; session left interrupted",
					"session_id", id, "err", err)
				mu.Lock()
				failed++
				mu.Unlock()
				return
			}
			mu.Lock()
			resumed++
			mu.Unlock()
		}(id)
	}
	wg.Wait()
	m.log.Info("startup auto-resume complete", "resumed", resumed, "failed", failed)
}

// autoResumeMaxFromEnv reads OPENDRAY_AUTO_RESUME_MAX; 0/unset/invalid
// means no cap.
func autoResumeMaxFromEnv() int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("OPENDRAY_AUTO_RESUME_MAX")))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// defaultSessionName derives a friendly label for sessions created
// without an explicit name, so channel surfaces (/list, idle cards)
// show something operators recognise instead of a bare nano id. The
// working-directory basename is the most meaningful default; we fall
// back to the provider id when the cwd has no usable basename (root,
// empty, ".").
func defaultSessionName(providerID, cwd string) string {
	base := filepath.Base(strings.TrimRight(cwd, string(filepath.Separator)))
	switch base {
	case "", ".", string(filepath.Separator):
		return providerID
	}
	return base
}

// Create resolves the provider, spawns a PTY, persists the row, and
// starts the stdout pump + exit detector goroutines. Returns the
// persisted Session view.
func (m *Manager) Create(ctx context.Context, req CreateRequest) (Session, error) {
	if err := req.Validate(); err != nil {
		return Session{}, err
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return Session{}, errors.New("session manager closed")
	}
	m.mu.RUnlock()

	sessID := newID()
	name := req.Name
	if name == "" {
		name = defaultSessionName(req.ProviderID, req.Cwd)
	}
	origin := req.origin
	if origin == "" {
		// Callers that bypass the HTTP handler (tests, internal spawns)
		// default to operator — matching the DB default and the truth
		// for every pre-0044 row.
		origin = OriginOperator
	}
	logicalCwd, workDir, wtBranch, wtRelease, err := m.resolveWorkspace(ctx, req, sessID)
	if err != nil {
		return Session{}, err
	}
	defer wtRelease()

	sess := Session{
		ID:                   sessID,
		Name:                 name,
		ProviderID:           req.ProviderID,
		Model:                req.Model,
		Cwd:                  logicalCwd,
		WorkDir:              workDir,
		WorktreeBranch:       wtBranch,
		Args:                 req.Args,
		Theme:                req.Theme,
		State:                StateRunning,
		ClaudeAccountID:      req.ClaudeAccountID,
		AntigravityAccountID: req.AntigravityAccountID,
		GrokAccountID:        req.GrokAccountID,
		CodexAccountID:       req.CodexAccountID,
		OpenCodeAccountID:    req.OpenCodeAccountID,
		ParentSessionID:      req.ParentSessionID,
		Origin:               origin,
		IntegrationID:        req.integrationID,
		Owner:                req.owner,
		KBAdmin:              req.kbAdmin,
		StartedAt:            time.Now().UTC(),
	}
	if sess.Args == nil {
		sess.Args = []string{}
	}

	rs, err := m.spawn(ctx, sess, false)
	if err != nil {
		// A worktree created for this spawn must not leak when the
		// spawn itself failed; it is untouched, so reclaim removes it.
		if wtBranch != "" && m.workspaces != nil {
			if _, rerr := m.workspaces.Reclaim(ctx, sess.Cwd, m.workspaces.RootOf(workDir), wtBranch); rerr != nil {
				m.log.Warn("reclaim worktree after failed spawn", "session", sessID, "err", rerr)
			}
			if m.wsResolver != nil {
				m.wsResolver.Unregister(m.workspaces.RootOf(workDir))
			}
		}
		return Session{}, err
	}

	m.bus.Publish(eventbus.Event{
		Topic: "session.started",
		Data: map[string]any{
			"session_id":  rs.sess.ID,
			"provider_id": rs.sess.ProviderID,
			"name":        rs.sess.Name,
		},
	})
	return rs.sess, nil
}

// resolveWorkspace decides the session's logical identity and physical
// execution path. Returns cwd == req.Cwd, workDir == "" for the default
// case (run in cwd).
//
// A child session (ParentSessionID set) of an ISOLATED parent inherits
// BOTH halves of the parent's workspace — parent.Cwd as the logical
// identity and parent.WorkDir as the execution dir. Forcing the logical
// side too is deliberate: a client-supplied cwd that differs from the
// parent's would file the child's memory/Cortex/journal output under
// one project while it physically edits another project's worktree.
// The child's own Isolation flag is ignored — one worktree per family,
// created only by the top-level session.
//
// A top-level request with isolation=worktree gets a fresh managed
// worktree and owns its branch.
//
// The returned release func (never nil) drops the pending-reference
// that guards the worktree against a concurrent reclaim between this
// decision and the session row landing in the store; the caller MUST
// invoke it once the row is persisted (or the spawn failed).
func (m *Manager) resolveWorkspace(ctx context.Context, req CreateRequest, sessID string) (cwd, workDir, branch string, release func(), err error) {
	release = func() {}
	if req.ParentSessionID != "" {
		parent, perr := m.store.Get(ctx, req.ParentSessionID)
		if perr != nil {
			// Parent linkage is best-effort UI grouping today; a missing
			// parent shouldn't block the child spawn, and a parent
			// without a work dir means nothing to inherit.
			if !errors.Is(perr, ErrNotFound) {
				return "", "", "", release, perr
			}
			return req.Cwd, "", "", release, nil
		}
		if parent.WorkDir == "" {
			return req.Cwd, "", "", release, nil
		}
		root := ""
		if m.workspaces != nil {
			root = m.workspaces.RootOf(parent.WorkDir)
		}
		rel, ok := m.holdWorktree(root)
		if !ok {
			return "", "", "", release, fmt.Errorf("%w: parent worktree is being reclaimed", ErrIsolationUnavailable)
		}
		return parent.Cwd, parent.WorkDir, "", rel, nil
	}
	if req.Isolation != IsolationWorktree {
		return req.Cwd, "", "", release, nil
	}
	if m.workspaces == nil {
		return "", "", "", release, fmt.Errorf("%w: no workspace manager on this gateway", ErrIsolationUnavailable)
	}
	info, werr := m.workspaces.Create(ctx, req.Cwd, sessID)
	if werr != nil {
		return "", "", "", release, werr
	}
	if m.wsResolver != nil {
		m.wsResolver.Register(info.Root, info.WorkDir, req.Cwd)
	}
	rel, _ := m.holdWorktree(info.Root) // fresh root cannot be mid-reclaim
	return req.Cwd, info.WorkDir, info.Branch, rel, nil
}

// holdWorktree takes a pending reference on a worktree root, blocking
// reclaim while a create that will reference it is in flight. Returns
// ok=false when the root is currently being reclaimed. The returned
// release is idempotent-enough for a single deferred call.
func (m *Manager) holdWorktree(root string) (release func(), ok bool) {
	if root == "" {
		return func() {}, true
	}
	m.wtMu.Lock()
	defer m.wtMu.Unlock()
	if m.wtReclaiming == nil {
		m.wtReclaiming = make(map[string]struct{})
	}
	if _, busy := m.wtReclaiming[root]; busy {
		return func() {}, false
	}
	if m.wtPending == nil {
		m.wtPending = make(map[string]int)
	}
	m.wtPending[root]++
	return func() {
		m.wtMu.Lock()
		if m.wtPending[root] > 0 {
			m.wtPending[root]--
			if m.wtPending[root] == 0 {
				delete(m.wtPending, root)
			}
		}
		m.wtMu.Unlock()
	}, true
}

// Start re-spawns a previously-stopped/ended session row. The row
// must exist and be in a terminal state. The new process inherits
// the original provider/cwd/args/claude_account_id; only the PID
// and started_at change in the DB.
func (m *Manager) Start(ctx context.Context, id string) (Session, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return Session{}, errors.New("session manager closed")
	}
	m.mu.RUnlock()

	// Atomically reject a resume of a live/already-resuming session and
	// reserve the id for this spawn, so two concurrent Starts can't both
	// spawn a duplicate process against the same cwd (the check-then-spawn
	// TOCTOU the bare matrix guard can't close on its own).
	release, blockedState, ok := m.tryReserveStart(id)
	if !ok {
		out, _ := m.snapshot(id)
		return out, fmt.Errorf("session %s is %s: %w", id, blockedState, ErrAlreadyRunning)
	}
	defer release()

	sess, err := m.store.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}
	// If sess.State is non-terminal at this point, the row says
	// running but it's not in our in-memory map — likely a stale
	// row surviving a gateway restart. Fall through and respawn
	// regardless of state.
	sess.State = StateRunning
	sess.EndedAt = nil
	sess.ExitCode = nil
	sess.StartedAt = time.Now().UTC()

	rs, err := m.spawn(ctx, sess, true)
	if err != nil {
		return Session{}, err
	}

	m.bus.Publish(eventbus.Event{
		Topic: "session.restarted",
		Data: map[string]any{
			"session_id":  rs.sess.ID,
			"provider_id": rs.sess.ProviderID,
		},
	})
	return rs.sess, nil
}

// defaultPTY{Cols,Rows} is the initial window size a session's PTY is
// created with, before the connected client sends its real dimensions.
// A nonzero floor (the classic 80x24) keeps CLIs that gate their first
// render on terminal size — e.g. grok's --minimal mode — from coming up
// blank when no client has resized yet.
const (
	defaultPTYCols uint16 = 80
	defaultPTYRows uint16 = 24
	// Upper sanity bounds for a remembered terminal size. A persisted
	// value outside (0, max] is treated as bogus and falls back to the
	// default, so a corrupt row can never spawn a giant/degenerate PTY.
	maxPTYCols uint16 = 500
	maxPTYRows uint16 = 300
)

// spawnWinsize picks the PTY window size to start a session at. It uses a
// remembered size (persisted from the last client resize) when both
// dimensions are valid, so a session — grok especially — comes up already
// matching the last window instead of the 80x24 floor and only correcting
// once the browser's fit lands. Anything unset or out of bounds falls back
// to the default floor.
func spawnWinsize(cols, rows uint16) pty.Winsize {
	if cols > 0 && rows > 0 && cols <= maxPTYCols && rows <= maxPTYRows {
		return pty.Winsize{Cols: cols, Rows: rows}
	}
	return pty.Winsize{Cols: defaultPTYCols, Rows: defaultPTYRows}
}

// spawn does the shared "PTY launch + bookkeeping" work for both
// Create (insert row) and Start (reactivate row). When reactivate is
// true, the session row is expected to already exist and is updated
// via Reactivate; otherwise a fresh row is inserted.
func (m *Manager) spawn(ctx context.Context, sess Session, reactivate bool) (*runningSession, error) {
	// workDir is where the process actually runs — the managed
	// worktree for isolated sessions, cwd otherwise. Project-identity
	// consumers below keep using sess.Cwd.
	workDir := sess.EffectiveWorkDir()
	if info, err := os.Stat(workDir); err != nil {
		if sess.WorkDir != "" && os.IsNotExist(err) {
			return nil, fmt.Errorf("session worktree is gone from disk (%s); remove the session — its branch, if it still exists, is preserved", workDir)
		}
		return nil, fmt.Errorf("cwd: %w", err)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("cwd is not a directory: %s", workDir)
	}

	// Account selection is provider-specific: claude isolates accounts
	// via CLAUDE_CONFIG_DIR (ClaudeAccountID), antigravity via HOME
	// (AntigravityAccountID). WithAccountID carries whichever applies so
	// the resolver/adapter looks up the right credential dir.
	accountID := sess.ClaudeAccountID
	if sess.ProviderID == "antigravity" {
		accountID = sess.AntigravityAccountID
	}
	if sess.ProviderID == "grok" {
		accountID = sess.GrokAccountID
	}
	if sess.ProviderID == "codex" {
		accountID = sess.CodexAccountID
	}
	if sess.ProviderID == "opencode" {
		accountID = sess.OpenCodeAccountID
	}
	resolveCtx := WithKBAdmin(WithModel(WithOrigin(WithAccountID(ctx, accountID), sess.Origin), sess.Model), sess.KBAdmin)
	// Integration spawn profile: provider-agnostic MCP servers + system
	// prompt + auto-approve declared on the creating integration, applied
	// to every session it spawns (create AND reactivate). Best-effort: a
	// lookup error logs and falls through (the session still spawns).
	var spawnProfile IntegrationSpawnProfile
	if m.spawnProfiles != nil && sess.Origin == OriginIntegration && sess.IntegrationID != "" {
		if pr, err := m.spawnProfiles.SpawnProfileFor(ctx, sess.IntegrationID); err != nil {
			m.log.Warn("integration spawn profile lookup failed", "integration", sess.IntegrationID, "err", err)
		} else {
			spawnProfile = pr
		}
	}
	resolveCtx = WithPermissionMode(WithIntegrationMCPServers(resolveCtx, spawnProfile.MCPServersJSON), spawnProfile.PermissionMode)
	p, err := m.providers.Resolve(resolveCtx, sess.ProviderID)
	if err != nil {
		return nil, err
	}

	tempDir := filepath.Join(os.TempDir(), "opendray-sess-"+sess.ID)
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return nil, fmt.Errorf("session tempdir: %w", err)
	}

	var (
		extraArgs   []string
		leadingArgs []string
		extraEnv    map[string]string
		notices     []string
		onExit      func() string
	)
	var preparedClaudeSessionID string
	if p.Prepare != nil {
		// On reactivation (Start/resume) carry the existing agent-side
		// UUID into Prepare so the provider emits `--resume <id>` and
		// the prior transcript continues, instead of minting a fresh
		// session and orphaning history.
		prepareCtx := WithIntegrationSystemPrompt(WithSessionID(WithWorkDir(WithCwd(ctx, sess.Cwd), workDir), sess.ID), spawnProfile.SystemPrompt)
		if reactivate {
			if sess.ProviderID == "claude" {
				m.verifyClaudeResumeID(ctx, &sess, workDir)
			}
			prepareCtx = WithResumeClaudeSessionID(prepareCtx, sess.ClaudeSessionID)
			// Antigravity: resume the cwd's conversation so a restart (or a
			// switch, which pre-sets the id after copying the db) continues
			// the same chat instead of starting blank. The switch path sets
			// the id on ctx already; for a plain restart we look it up from
			// the session's account HOME.
			if sess.ProviderID == "antigravity" {
				convID := AntigravityResumeConversationFromContext(ctx)
				if convID == "" && m.antigravityAccounts != nil {
					if home, herr := m.antigravityAccounts.AccountHome(ctx, sess.AntigravityAccountID); herr == nil {
						// agy records conversations under its ACTUAL
						// working directory — the worktree for isolated
						// sessions — so resume must look up by workDir.
						convID = m.antigravityAccounts.ConversationIDForCwd(home, workDir)
					}
				}
				if convID != "" {
					prepareCtx = WithAntigravityResumeConversation(prepareCtx, convID)
				}
			}
			// Grok: on a same-account restart, resume the cwd's most recent
			// session (--continue) so stop/start keeps the conversation
			// instead of starting blank. Suppressed on an account switch,
			// where the target home has no such session and the switch
			// carries a recap instead.
			if sess.ProviderID == "grok" && !GrokAccountSwitchFromContext(ctx) {
				prepareCtx = WithGrokContinue(prepareCtx)
			}
			// Muse: on restart, resume the work dir's most recent prompted
			// session by its exact UUID so stop/start keeps the
			// conversation. Muse records sessions per workspace root, which
			// is the physical work dir the session spawns in. muse refuses
			// to resume a session that was opened but never prompted, so
			// museResumableSession only returns one with at least one turn;
			// otherwise the restart starts fresh.
			if sess.ProviderID == "muse" {
				if id := museResumableSession(ctx, p.Executable, workDir); id != "" {
					prepareCtx = WithMuseResumeSession(prepareCtx, id)
				}
			}
			// OpenCode: resume the working dir's conversation with
			// --session so a restart keeps the chat. The switch path
			// pre-sets the id (or deliberately omits it when the operator
			// declined to carry context); a plain restart looks it up.
			if sess.ProviderID == "opencode" {
				ocID := OpenCodeResumeSessionFromContext(ctx)
				if ocID == "" && !openCodeSwitchFromContext(ctx) && m.opencodeSessions != nil {
					ocID = m.opencodeSessions.LatestSessionID(ctx, workDir, time.Time{})
				}
				if ocID != "" {
					prepareCtx = WithOpenCodeResumeSession(prepareCtx, ocID)
				}
			}
		}
		out, err := p.Prepare(prepareCtx, sess.ID, tempDir)
		if err != nil {
			_ = os.RemoveAll(tempDir)
			return nil, fmt.Errorf("provider prepare: %w", err)
		}
		extraArgs = out.Args
		leadingArgs = out.LeadingArgs
		extraEnv = out.Env
		notices = out.Notices
		onExit = out.OnExit
		// Capture the agent-side session UUID so the M18 transcript
		// reader can anchor the right *.jsonl file. For fresh spawns
		// this lands in the Insert below via sess.ClaudeSessionID;
		// for Reactivate we issue a follow-up UPDATE since that path
		// preserves the original row's columns.
		if out.ClaudeSessionID != "" {
			sess.ClaudeSessionID = out.ClaudeSessionID
			preparedClaudeSessionID = out.ClaudeSessionID
		}
	}

	// For integration-origin sessions the spawn profile is the SINGLE
	// source of MCP / system-prompt / permission injection. Strip those
	// per-CLI flags from the request args so an integration can't ALSO
	// hand-build them imperatively — that declarative-vs-imperative dual
	// path is the real redundancy: two sources of the same effect, no
	// dedup between them, and a provider-locked end run around the
	// profile. Injection intent must live on the integration row, never
	// per request. Operator / CLI sessions keep full args control.
	userArgs := sess.Args
	if sess.Origin == OriginIntegration {
		userArgs = stripInjectionFlags(userArgs)
		if sess.ProviderID == "muse" {
			userArgs = stripMuseInjectionArgs(userArgs)
		}
	}

	// User-supplied spawn args take precedence over provider-config-derived
	// args: drop any flag from p.Args that the user is re-specifying, plus
	// any provider-side flag that the catalog declares mutually exclusive
	// with a user-supplied flag. Without this, CLIs that reject duplicate
	// flags (codex's clap rejects a second --ask-for-approval) or
	// ArgGroup conflicts (codex's --dangerously-bypass-approvals-and-sandbox
	// vs --ask-for-approval) fail to spawn.
	providerArgs := dropOverriddenFlags(p.Args, userArgs)
	providerArgs = dropConflictingFlags(providerArgs, userArgs, p.Conflicts)
	args := finalizeSpawnArgs(p.ID, providerArgs, extraArgs, userArgs)
	if len(leadingArgs) > 0 {
		args = append(append([]string(nil), leadingArgs...), args...)
	}

	cmd := exec.Command(p.Executable, args...)
	cmd.Dir = workDir
	// Layer env: base (gateway) < sessionEnv (gateway-level tool creds like
	// the Jev key, injected into every session) < extraEnv (provider/account
	// specific, wins deliberately).
	baseEnv := mergeEnv(ensureThemeEnv(ensureColorTerm(os.Environ()), sess.Theme), m.sessionEnv)
	cmd.Env = mergeEnv(baseEnv, extraEnv)

	// Start the PTY with a sane initial window size instead of the 0x0
	// that pty.Start leaves it at until the first client resize. Some
	// CLIs won't render (or exit) until they know the terminal
	// dimensions: grok's scrollback-native ("--minimal") mode blocks its
	// first paint at 0x0, which surfaced as a black session (and could
	// wedge or exit before any client resize arrived). The connected
	// client's fit() sends the real size moments later; this is just a
	// floor so the very first frame renders regardless of client timing.
	initialWinsize := spawnWinsize(sess.TermCols, sess.TermRows)
	ptmx, err := pty.StartWithSize(cmd, &initialWinsize)
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return nil, fmt.Errorf("pty.Start: %w", err)
	}

	sess.PID = cmd.Process.Pid
	sess.State = StateRunning

	if reactivate {
		if err := m.store.Reactivate(ctx, sess.ID, sess.PID); err != nil {
			_ = cmd.Process.Kill()
			_ = ptmx.Close()
			_ = os.RemoveAll(tempDir)
			return nil, err
		}
		// Reactivate preserves the original row's columns, so we
		// have to issue a follow-up UPDATE when the provider picked
		// a fresh agent-side UUID for this respawn.
		if preparedClaudeSessionID != "" {
			if err := m.store.SetClaudeSessionID(ctx, sess.ID, preparedClaudeSessionID); err != nil {
				m.log.Warn("persist claude_session_id failed; M18 transcript matching may fall back to mtime",
					"session_id", sess.ID, "err", err)
			}
		}
	} else {
		if err := m.store.Insert(ctx, sess); err != nil {
			_ = cmd.Process.Kill()
			_ = ptmx.Close()
			_ = os.RemoveAll(tempDir)
			return nil, err
		}
	}

	rs := &runningSession{
		sess:         sess,
		cmd:          cmd,
		pty:          ptmx,
		ring:         NewRing(DefaultRingSize),
		vt:           vt10x.New(vt10x.WithSize(defaultVTCols, defaultVTRows)),
		tempDir:      tempDir,
		onExit:       onExit,
		subs:         make(map[chan []byte]struct{}),
		lastActivity: sess.StartedAt,
		endedCh:      make(chan struct{}),
	}

	// Provider prepare-time notices render once at the top of the
	// terminal stream, before any CLI output. Seeded straight into the
	// ring + virtual terminal (pumpStdout hasn't started yet, so order
	// is deterministic); every attached client replays the ring.
	for _, n := range notices {
		line := "\x1b[33m⚠ " + n + "\x1b[0m\r\n\r\n"
		_, _ = rs.ring.Write([]byte(line))
		if rs.vt != nil {
			_, _ = rs.vt.Write([]byte(line))
		}
	}

	m.mu.Lock()
	m.sessions[sess.ID] = rs
	m.mu.Unlock()

	m.wg.Add(2)
	go m.pumpStdout(rs)
	go m.waitExit(rs)
	if m.idleThreshold > 0 {
		m.wg.Add(1)
		go m.idleWatcher(rs)
	}
	if m.turnThreshold > 0 {
		m.wg.Add(1)
		go m.turnWatcher(rs)
	}

	return rs, nil
}

func (m *Manager) lookup(id string) *runningSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[id]
}

// snapshot returns the in-memory Session view for id, or the zero Session
// and false when no live session is tracked. Used to build the error
// payload when a resume is rejected.
func (m *Manager) snapshot(id string) (Session, bool) {
	rs := m.lookup(id)
	if rs == nil {
		return Session{}, false
	}
	rs.sessMu.RLock()
	defer rs.sessMu.RUnlock()
	return rs.sess, true
}

// tryReserveStart atomically decides whether a (re)spawn of id may proceed
// and, if so, reserves the id so a concurrent Start cannot also spawn. It
// returns ok=false — with blockedState describing why — when the session
// is already live (EventStart illegal from its state) or another spawn is
// already in flight. On ok=true the caller MUST call release exactly once
// (defer) after the spawn attempt completes, success or failure.
//
// This is the concurrency-safe form of the ErrAlreadyRunning guard: it
// holds mu across both the state check and the reservation, closing the
// window between "guard passed" and "sessions[id] inserted" during which
// two resumes could otherwise both proceed and race the same cwd.
func (m *Manager) tryReserveStart(id string) (release func(), blockedState State, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rs := m.sessions[id]; rs != nil {
		rs.sessMu.RLock()
		state := rs.sess.State
		rs.sessMu.RUnlock()
		if !CanTransition(state, EventStart) {
			return nil, state, false
		}
	}
	if _, inFlight := m.starting[id]; inFlight {
		// A spawn is mid-flight; report it as pending (spawn in flight).
		return nil, StatePending, false
	}
	m.starting[id] = struct{}{}
	return func() {
		m.mu.Lock()
		delete(m.starting, id)
		m.mu.Unlock()
	}, "", true
}

// RecentScreen returns the current visible screen of the session's
// virtual terminal, with blank trailing rows trimmed. This is the
// preferred preview source for notifications and inbox cards — it
// reflects what the user sees in the live web terminal *right now*,
// not the raw byte-stream history of the PTY (which is full of TUI
// redraw frames).
//
// Returns "" when the session is not currently running.
func (m *Manager) RecentScreen(id string) string {
	rs := m.lookup(id)
	if rs == nil || rs.vt == nil {
		return ""
	}
	return ScreenSnapshot(rs.vt)
}

// RecentSnippet returns the notification-grade preview of a running
// session's latest output — the same content the idle / turn cards
// carry. Unlike RecentScreen it is provider-aware: claude
// prefers its JSONL recent-response (clean assistant text), and
// anything else falls back to the chrome-stripped visible screen.
// This is what an on-demand "show me the current output" affordance
// (e.g. the Telegram /peek command) should surface so it matches what
// a notification would have pushed.
//
// Returns "" when the session is not currently running.
func (m *Manager) RecentSnippet(id string) string {
	rs := m.lookup(id)
	if rs == nil {
		return ""
	}
	return m.recentResponseSnippet(rs)
}

// mergeEnv overlays `overrides` onto a base "K=V" slice. Keys present
// in both win for `overrides`. Used so PrepareFunc can inject env vars
// like CODEX_HOME without losing the inherited environment.
// ensureColorTerm guarantees child CLIs see a color-capable terminal.
// opendray always allocates a real PTY (pty.Start), so the CLIs'
// isatty() check passes — but systemd starts the daemon with no TERM,
// and Node/ink-based CLIs (claude, codex, antigravity) fall back to
// monochrome output when TERM is unset. We inject xterm-256color +
// truecolor as defaults only; an explicit TERM/COLORTERM already in
// the environment (or set later by provider config, which mergeEnv
// applies as an override) still wins, and we never touch NO_COLOR so
// an operator who opted out stays opted out.
func ensureColorTerm(env []string) []string {
	var hasTERM, hasCOLORTERM bool
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "TERM="):
			hasTERM = true
		case strings.HasPrefix(kv, "COLORTERM="):
			hasCOLORTERM = true
		}
	}
	if !hasTERM {
		env = append(env, "TERM=xterm-256color")
	}
	if !hasCOLORTERM {
		env = append(env, "COLORTERM=truecolor")
	}
	return env
}

// ensureThemeEnv advertises the client terminal's background brightness so
// a TUI can pick a matching light/dark palette.
//
// TUIs auto-detect this two ways: the OSC 11 background query (xterm.js
// answers that for us already) and the COLORFGBG environment variable.
// opendray only ever set TERM/COLORTERM, so a CLI that reads the env —
// grok's `theme = "auto"`, vim, tmux, … — had no way to know the operator
// was in light mode and fell back to dark. This closes that gap for every
// provider, not just one.
//
// theme is the operator's applied opendray theme ("light"/"dark"); anything
// else (including empty, e.g. an older client or an API caller that didn't
// send one) sets nothing and leaves the CLI to its own default. An explicit
// COLORFGBG already in the environment always wins.
func ensureThemeEnv(env []string, theme string) []string {
	if theme != "light" && theme != "dark" {
		return env
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "COLORFGBG=") {
			return env
		}
	}
	// COLORFGBG is "<fg>;<bg>" as colour indices. Readers key off the
	// trailing background field: 0 reads as a dark background, 15 as light.
	if theme == "light" {
		return append(env, "COLORFGBG=0;15")
	}
	return append(env, "COLORFGBG=15;0")
}

func mergeEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	seen := make(map[string]bool, len(overrides))
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			key := kv[:eq]
			if v, ok := overrides[key]; ok {
				out = append(out, key+"="+v)
				seen[key] = true
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		if !seen[k] {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func (m *Manager) Get(ctx context.Context, id string) (Session, error) {
	if rs := m.lookup(id); rs != nil {
		rs.sessMu.RLock()
		defer rs.sessMu.RUnlock()
		return rs.sess, nil
	}
	return m.store.Get(ctx, id)
}

// List returns persisted sessions overlaid with in-memory state for
// any session still managed in this process. Useful so /sessions
// reports `idle` even though we don't write that to the DB on every
// transition.
func (m *Manager) List(ctx context.Context) ([]Session, error) {
	list, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	inflight := make(map[string]State, len(m.sessions))
	for id, rs := range m.sessions {
		rs.sessMu.RLock()
		inflight[id] = rs.sess.State
		rs.sessMu.RUnlock()
	}
	m.mu.RUnlock()
	for i, s := range list {
		if state, ok := inflight[s.ID]; ok {
			list[i].State = state
		}
	}
	return list, nil
}

// ActiveCountByProvider returns the number of currently non-terminal
// sessions backed by providerID. Iterates the in-memory live map only,
// so it's O(live sessions) and lock-cheap — designed for the catalog
// update-check path that surfaces "N session(s) running on claude" so
// the operator can confirm before swapping the CLI binary underneath
// them.
func (m *Manager) ActiveCountByProvider(providerID string) int {
	if providerID == "" {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := 0
	for _, rs := range m.sessions {
		rs.sessMu.RLock()
		if rs.sess.ProviderID == providerID && !rs.sess.State.IsTerminal() {
			n++
		}
		rs.sessMu.RUnlock()
	}
	return n
}

// AnyMidTurn reports whether any live session is currently producing
// output (state running, before the idle detector flips it). This is
// the keep-awake activity signal that stops the host sleeping out from
// under a CLI that is mid-task with no client attached — a turn started
// from a phone must survive the phone locking. Iterates the in-memory
// map only, so it's lock-cheap and safe to poll.
func (m *Manager) AnyMidTurn() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, rs := range m.sessions {
		rs.sessMu.RLock()
		running := rs.sess.State == StateRunning
		rs.sessMu.RUnlock()
		if running {
			return true
		}
	}
	return false
}

// Stop terminates the running process for a session but preserves
// the DB row. The user can subsequently call Start to re-spawn.
// For an already-terminal session it succeeds as a no-op.
func (m *Manager) Stop(ctx context.Context, id string) error {
	rs := m.lookup(id)
	if rs == nil {
		sess, err := m.store.Get(ctx, id)
		if err != nil {
			return err
		}
		if sess.State.IsTerminal() {
			return nil
		}
		// Row says running but not in our map — likely a stale row
		// surviving a gateway restart. Mark it stopped directly.
		return m.store.MarkTerminal(ctx, id, StateStopped, 0)
	}

	rs.sessMu.RLock()
	state := rs.sess.State
	pid := rs.sess.PID
	rs.sessMu.RUnlock()
	if state.IsTerminal() {
		return nil
	}

	m.markStopRequested(id)
	if err := termProcess(pid); err != nil {
		return fmt.Errorf("sigterm: %w", err)
	}

	select {
	case <-rs.endedCh:
		return nil
	case <-time.After(terminateGrace):
		killProcess(pid)
	case <-ctx.Done():
		return ctx.Err()
	}

	select {
	case <-rs.endedCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SwitchClaudeAccount terminates the running CLI process and respawns
// it under a different Claude account binding, reusing the same row id
// (so the UI tab and history stay intact). The conversation transcript
// is carried into the new account's config dir and resumed, so the
// chat continues where it left off; only when there's no transcript to
// carry does it start fresh. newAccountID == "" clears the binding
// (CLI uses its system-keychain default).
//
// Rollback: if the respawn fails the row is left in 'stopped' state
// with the *original* account_id preserved, so the user can manually
// Restart with the previous credential.
func (m *Manager) SwitchClaudeAccount(ctx context.Context, id, newAccountID string, carryContext bool) (Session, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return Session{}, errors.New("session manager closed")
	}
	m.mu.RUnlock()

	current, err := m.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}
	if current.ProviderID != "claude" {
		return Session{}, ErrAccountSwitchUnsupported
	}
	if current.ClaudeAccountID == newAccountID {
		// No-op: caller picked the binding already in place. Return
		// the current view so the UI can refresh idempotently.
		return current, nil
	}

	if err := m.Stop(ctx, id); err != nil {
		return Session{}, fmt.Errorf("stop before switch: %w", err)
	}

	sess, err := m.store.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}

	// Keep the conversation: Claude stores it per config dir at
	// <CLAUDE_CONFIG_DIR>/projects/<workspace>/<uuid>.jsonl, and
	// `claude --resume <uuid>` under the new account only needs that
	// file present in the new account's tree. So link/copy it across and
	// keep ClaudeSessionID — spawn(reactivate=true) then emits --resume
	// and the session continues with its full history, as if nothing
	// happened. Gated on carryContext: it's the operator's consent to
	// send the prior conversation to the provider under the new account
	// (off → fresh start, nothing carried). Read the old account from
	// `current` before the binding is overwritten below.
	resumable := false
	if carryContext && m.claudeAccounts != nil && sess.ClaudeSessionID != "" {
		oldCfg, errOld := m.claudeAccounts.ResolveClaudeConfigDir(ctx, current.ClaudeAccountID)
		newCfg, errNew := m.claudeAccounts.ResolveClaudeConfigDir(ctx, newAccountID)
		if errOld == nil && errNew == nil {
			// Carry the conversation the session is actually writing,
			// which after a /clear is not the file named by the stored id.
			if rid := resolveClaudeResumeID(oldCfg, sess.EffectiveWorkDir(), sess.ClaudeSessionID); rid != "" {
				sess.ClaudeSessionID = rid
			}
			ok, err := migrateClaudeTranscript(oldCfg, newCfg, sess.ClaudeSessionID)
			if err != nil {
				m.log.Warn("claude transcript migration failed; switch starts a fresh conversation",
					"session", id, "old_cfg", oldCfg, "new_cfg", newCfg, "err", err)
			}
			resumable = ok
		}
	}

	// Fallback when the transcript couldn't be carried (none persisted
	// yet, no resolver, migration error): start a FRESH conversation.
	// Resuming a UUID whose transcript isn't in the new account's tree
	// fails with "No conversation found" and the CLI exits — and every
	// restart would retry the same doomed --resume (#331). Clearing
	// ClaudeSessionID makes the respawn mint a new --session-id instead.
	// If the operator opted into carry-context, a recap of the old
	// transcript is injected into the new session's system prompt.
	var carryover string
	if !resumable {
		if carryContext && sess.ClaudeSessionID != "" {
			carryover = BuildClaudeCarryover(m.claudeHistoryCfg, sess.EffectiveWorkDir(), sess.ClaudeSessionID, 0)
			if carryover == "" {
				m.log.Debug("carry-context requested but no transcript recap built",
					"session_id", id, "old_claude_session_id", sess.ClaudeSessionID)
			}
		}
		sess.ClaudeSessionID = ""
	}
	sess.ClaudeAccountID = newAccountID
	sess.State = StateRunning
	sess.EndedAt = nil
	sess.ExitCode = nil
	sess.StartedAt = time.Now().UTC()

	// Thread the recap (if any) into the respawn only. spawn() derives
	// its Prepare context from this ctx, so the carryover key flows to
	// the adapter's --append-system-prompt injection. One-shot: absent
	// from later restarts, which --resume the new account's own UUID.
	spawnCtx := WithCarryoverContext(ctx, carryover)
	rs, err := m.spawn(spawnCtx, sess, true)
	if err != nil {
		// spawn failed; row is still 'stopped' with the original
		// claude_account_id (we never persisted the new value), so
		// the user can Restart back to the previous credential.
		return Session{}, fmt.Errorf("respawn under new account: %w", err)
	}

	if err := m.store.UpdateClaudeAccount(ctx, id, newAccountID); err != nil {
		// In-memory state is correct but the DB row still has the old
		// account_id. Log and continue rather than killing the freshly
		// spawned process — gateway restarts are rare and the user can
		// re-issue the switch if necessary.
		m.log.Error("persist new claude account failed",
			"session", id, "account", newAccountID, "err", err)
	}

	m.bus.Publish(eventbus.Event{
		Topic: "session.account_switched",
		Data: map[string]any{
			"session_id":  rs.sess.ID,
			"provider_id": rs.sess.ProviderID,
			"account_id":  newAccountID,
		},
	})
	return rs.sess, nil
}

// SwitchAntigravityAccount terminates the running `agy` process and
// respawns it under a different antigravity account binding (a different
// HOME), reusing the same row id. The conversation is CARRIED across: agy
// stores each conversation as a portable per-HOME SQLite db, so we copy
// the cwd's conversation into the new account's HOME and resume it there
// (`--conversation <id>`) — the switch keeps the session, only the
// credential/quota changes. Requires an AntigravityAccountResolver (via
// WithAntigravityAccountResolver); without one it falls back to a clean
// spawn. newAccountID == "" clears the binding (default ~/.gemini HOME).
//
// Rollback: if the respawn fails the row is left 'stopped' with the
// *original* account_id preserved, so the user can Restart on it.
func (m *Manager) SwitchAntigravityAccount(ctx context.Context, id, newAccountID string) (Session, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return Session{}, errors.New("session manager closed")
	}
	m.mu.RUnlock()

	current, err := m.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}
	if current.ProviderID != "antigravity" {
		return Session{}, ErrAccountSwitchUnsupported
	}
	if current.AntigravityAccountID == newAccountID {
		// No-op: caller picked the binding already in place.
		return current, nil
	}

	if err := m.Stop(ctx, id); err != nil {
		return Session{}, fmt.Errorf("stop before switch: %w", err)
	}

	sess, err := m.store.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}

	sess.AntigravityAccountID = newAccountID
	sess.State = StateRunning
	sess.EndedAt = nil
	sess.ExitCode = nil
	sess.StartedAt = time.Now().UTC()

	// Carry the running conversation onto the new account so the switch
	// KEEPS the session rather than losing it. agy stores conversations as
	// portable per-HOME SQLite dbs; the process is already stopped (above),
	// so we copy the cwd's conversation from the old account's HOME into
	// the new account's HOME and resume it there. Best-effort: any failure
	// falls back to a clean spawn instead of blocking the switch.
	spawnCtx := ctx
	if m.antigravityAccounts != nil {
		oldHome, oerr := m.antigravityAccounts.AccountHome(ctx, current.AntigravityAccountID)
		newHome, nerr := m.antigravityAccounts.AccountHome(ctx, newAccountID)
		if oerr == nil && nerr == nil {
			if convID := m.antigravityAccounts.ConversationIDForCwd(oldHome, sess.EffectiveWorkDir()); convID != "" {
				if cerr := m.antigravityAccounts.CopyConversation(oldHome, newHome, convID, sess.EffectiveWorkDir()); cerr != nil {
					m.log.Warn("carry antigravity conversation across switch failed; new account starts fresh",
						"session", id, "conversation", convID, "err", cerr)
				} else {
					spawnCtx = WithAntigravityResumeConversation(ctx, convID)
				}
			}
		}
	}

	rs, err := m.spawn(spawnCtx, sess, true)
	if err != nil {
		// Row is still 'stopped' with the original account_id (never
		// persisted the new value), so the user can Restart on it.
		return Session{}, fmt.Errorf("respawn under new account: %w", err)
	}

	if err := m.store.UpdateAntigravityAccount(ctx, id, newAccountID); err != nil {
		m.log.Error("persist new antigravity account failed",
			"session", id, "account", newAccountID, "err", err)
	}

	m.bus.Publish(eventbus.Event{
		Topic: "session.account_switched",
		Data: map[string]any{
			"session_id":  rs.sess.ID,
			"provider_id": rs.sess.ProviderID,
			"account_id":  newAccountID,
		},
	})
	return rs.sess, nil
}

// Remove tears down a session permanently — running processes are
// stopped first, then the DB row is deleted. This is the destructive
// counterpart to Stop (which leaves the row behind for restart).

// SwitchGrokAccount terminates the running `grok` process and respawns it
// under a different grok account binding (a different GROK_HOME). The
// session row, cwd, args and slot are preserved — only the account moves,
// so the session survives the switch. On respawn failure the row stays
// 'stopped' with the ORIGINAL account (never persisted the new value) so
// the user can Restart on it.
//
// When carryContext is set (the operator's consent to send the prior
// conversation to the provider under the new account), the session's
// directory is copied into the new account's GROK_HOME and resumed there
// with --resume <id>, so the conversation continues with full history —
// parity with SwitchClaudeAccount. Only when that copy isn't possible is
// a recap of the old transcript injected via grok --rules instead.
func (m *Manager) SwitchGrokAccount(ctx context.Context, id, newAccountID string, carryContext bool) (Session, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return Session{}, errors.New("session manager closed")
	}
	m.mu.RUnlock()

	current, err := m.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}
	if current.ProviderID != "grok" {
		return Session{}, ErrAccountSwitchUnsupported
	}
	if current.GrokAccountID == newAccountID {
		// No-op: caller picked the binding already in place.
		return current, nil
	}

	if err := m.Stop(ctx, id); err != nil {
		return Session{}, fmt.Errorf("stop before switch: %w", err)
	}

	sess, err := m.store.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}

	// Carry the OLD conversation before rebinding. The grok process is
	// stopped (above) but its session dir persists under the old
	// account's GROK_HOME; the just-used session is the freshest one for
	// this cwd there (Q1). Scope the lookup to the old home when we know
	// it, so a newer session of the same cwd under another account can't
	// be picked. Best-effort: any miss degrades to a recap, then to a
	// clean slate — never blocks the switch.
	var (
		carryover string
		oldSID    string
		resumeSID string
	)
	if carryContext {
		histCfg := m.grokHistoryCfg
		var oldHome, newHome string
		if m.grokAccounts != nil {
			oh, oerr := m.grokAccounts.AccountHome(ctx, current.GrokAccountID)
			nh, nerr := m.grokAccounts.AccountHome(ctx, newAccountID)
			if oerr == nil && nerr == nil && oh != "" && nh != "" {
				oldHome, newHome = oh, nh
				histCfg = GrokHistoryConfig{SessionsRoots: []string{filepath.Join(oldHome, "sessions")}}
			}
		}
		oldSID = LatestGrokSessionID(histCfg, sess.EffectiveWorkDir())
		if oldSID != "" && oldHome != "" {
			ok, err := migrateGrokSession(oldHome, newHome, sess.EffectiveWorkDir(), oldSID)
			if err != nil {
				m.log.Warn("grok session migration failed; switch carries a recap instead",
					"session", id, "grok_session", oldSID, "err", err)
			}
			if ok {
				resumeSID = oldSID
			}
		}
		if resumeSID == "" && oldSID != "" {
			carryover = BuildGrokCarryover(histCfg, sess.EffectiveWorkDir(), oldSID, 0)
		}
		if resumeSID == "" && carryover == "" {
			m.log.Debug("grok carry-context requested but no transcript recap built",
				"session_id", id, "cwd", sess.EffectiveWorkDir())
		}
	}

	sess.GrokAccountID = newAccountID
	sess.State = StateRunning
	sess.EndedAt = nil
	sess.ExitCode = nil
	sess.StartedAt = time.Now().UTC()

	// Resume the carried session by id, or thread the recap (if any) into
	// the respawn only — one-shot, absent from later restarts, which
	// --continue the new home's freshest session (the resumed one). The
	// adapter's grok arm injects a recap as a coalesced --rules fragment
	// (see injectCarryoverFor / injectAmbientMemoryFor). Marked as an
	// account switch so spawn() does NOT add a blind --continue.
	spawnCtx := WithGrokResumeSession(WithCarryoverContext(WithGrokAccountSwitch(ctx), carryover), resumeSID)
	rs, err := m.spawn(spawnCtx, sess, true)
	if err != nil {
		// Rollback: the new account failed to spawn. Restore the previous
		// account and bring the session back up on it, so a bad switch
		// never leaves the session dead — it keeps working on whatever
		// account was already working.
		m.log.Warn("grok switch respawn failed; rolling back to previous account",
			"session", id, "new_account", newAccountID, "old_account", current.GrokAccountID, "err", err)
		sess.GrokAccountID = current.GrokAccountID
		sess.State = StateRunning
		sess.EndedAt = nil
		sess.ExitCode = nil
		sess.StartedAt = time.Now().UTC()
		// The old session is still in the old home: resume it so the
		// rollback keeps the conversation too.
		if _, rbErr := m.spawn(WithGrokResumeSession(WithGrokAccountSwitch(ctx), oldSID), sess, true); rbErr != nil {
			m.log.Error("grok switch rollback respawn also failed",
				"session", id, "old_account", current.GrokAccountID, "err", rbErr)
		}
		return Session{}, fmt.Errorf("switch to grok account %q failed (session restored to previous account): %w", newAccountID, err)
	}

	if err := m.store.UpdateGrokAccount(ctx, id, newAccountID); err != nil {
		m.log.Error("persist new grok account failed",
			"session", id, "account", newAccountID, "err", err)
	}

	m.bus.Publish(eventbus.Event{
		Topic: "session.account_switched",
		Data: map[string]any{
			"session_id":  rs.sess.ID,
			"provider_id": rs.sess.ProviderID,
			"account_id":  newAccountID,
		},
	})
	return rs.sess, nil
}

// SwitchCodexAccount terminates the running `codex` process and respawns
// it under a different codex account binding (a different credential
// CODEX_HOME). The session row, cwd, args and slot are preserved.
//
// With carryContext the conversation continues: Stop runs the codex exit
// hook, which syncs the scratch home's rollouts into the OLD account's
// home and records the thread id on the row (ClaudeSessionID); the rollout
// is then copied into the NEW account's home and the respawn resumes it
// (`codex resume <thread-id>`), so the chat keeps its full history.
// carryContext is the operator's consent to send the prior conversation to
// the provider under the new account — off (or no rollout to carry) starts
// fresh, never a resume that would exit with "no rollout found".
//
// On respawn failure the previous account (and thread) is restored and
// brought back up, so a bad switch never leaves the session dead.
func (m *Manager) SwitchCodexAccount(ctx context.Context, id, newAccountID string, carryContext bool) (Session, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return Session{}, errors.New("session manager closed")
	}
	m.mu.RUnlock()

	current, err := m.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}
	if current.ProviderID != "codex" {
		return Session{}, ErrAccountSwitchUnsupported
	}
	if current.CodexAccountID == newAccountID {
		// No-op: caller picked the binding already in place.
		return current, nil
	}

	if err := m.Stop(ctx, id); err != nil {
		return Session{}, fmt.Errorf("stop before switch: %w", err)
	}

	// Re-read after Stop: the exit hook persisted the thread id.
	sess, err := m.store.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}
	prevThread := sess.ClaudeSessionID

	resumable := false
	if carryContext && sess.ClaudeSessionID != "" && m.codexAccounts != nil {
		oldHome, errOld := m.codexAccounts.AccountHome(ctx, current.CodexAccountID)
		newHome, errNew := m.codexAccounts.AccountHome(ctx, newAccountID)
		if errOld == nil && errNew == nil {
			ok, err := MigrateCodexRollout(oldHome, newHome, sess.ClaudeSessionID)
			if err != nil {
				m.log.Warn("codex rollout migration failed; switch starts a fresh conversation",
					"session", id, "old_home", oldHome, "new_home", newHome, "err", err)
			}
			resumable = ok
		}
	}
	if !resumable {
		sess.ClaudeSessionID = ""
	}

	sess.CodexAccountID = newAccountID
	sess.State = StateRunning
	sess.EndedAt = nil
	sess.ExitCode = nil
	sess.StartedAt = time.Now().UTC()

	rs, err := m.spawn(ctx, sess, true)
	if err != nil {
		m.log.Warn("codex switch respawn failed; rolling back to previous account",
			"session", id, "new_account", newAccountID, "old_account", current.CodexAccountID, "err", err)
		sess.CodexAccountID = current.CodexAccountID
		sess.ClaudeSessionID = prevThread
		sess.State = StateRunning
		sess.EndedAt = nil
		sess.ExitCode = nil
		sess.StartedAt = time.Now().UTC()
		if _, rbErr := m.spawn(ctx, sess, true); rbErr != nil {
			m.log.Error("codex switch rollback respawn also failed",
				"session", id, "old_account", current.CodexAccountID, "err", rbErr)
		}
		return Session{}, fmt.Errorf("switch to codex account %q failed (session restored to previous account): %w", newAccountID, err)
	}

	if err := m.store.UpdateCodexAccount(ctx, id, newAccountID); err != nil {
		m.log.Error("persist new codex account failed",
			"session", id, "account", newAccountID, "err", err)
	}
	if !resumable && prevThread != "" {
		// The new account starts a fresh thread; drop the old id so a later
		// restart doesn't look for it (the exit hook records the new one).
		if err := m.store.SetClaudeSessionID(ctx, id, ""); err != nil {
			m.log.Warn("clear codex thread id after fresh switch failed", "session", id, "err", err)
		}
	}

	m.bus.Publish(eventbus.Event{
		Topic: "session.account_switched",
		Data: map[string]any{
			"session_id":  rs.sess.ID,
			"provider_id": rs.sess.ProviderID,
			"account_id":  newAccountID,
		},
	})
	return rs.sess, nil
}

func (m *Manager) Remove(ctx context.Context, id string) error {
	// Snapshot the row first — reclaim needs cwd/work_dir/branch after
	// the delete.
	sess, err := m.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if err := m.Stop(ctx, id); err != nil {
		return err
	}
	if err := m.store.Delete(ctx, id); err != nil {
		return err
	}
	if sess.WorktreeBranch != "" {
		m.reclaimWorktree(ctx, sess)
	}
	return nil
}

// reclaimWorktree disposes of a removed session's worktree when that
// loses nothing (clean + merged/never-committed); otherwise the tree
// is kept on disk and the operator is told where it is. Skipped
// entirely while any other session row still references the worktree
// (children spawned into it).
func (m *Manager) reclaimWorktree(ctx context.Context, sess Session) {
	if m.workspaces == nil {
		return
	}
	root := m.workspaces.RootOf(sess.WorkDir)
	if root == "" {
		return
	}
	// Reserve the root against concurrent creates: a create that would
	// reference it either already holds a pending ref (we skip) or will
	// see wtReclaiming and refuse to inherit. Closes the check-then-
	// remove window without holding a lock across the git teardown.
	m.wtMu.Lock()
	if m.wtPending[root] > 0 {
		m.wtMu.Unlock()
		m.log.Info("worktree has a create in flight; not reclaimed", "root", root)
		return
	}
	if m.wtReclaiming == nil {
		m.wtReclaiming = make(map[string]struct{})
	}
	m.wtReclaiming[root] = struct{}{}
	m.wtMu.Unlock()
	defer func() {
		m.wtMu.Lock()
		delete(m.wtReclaiming, root)
		m.wtMu.Unlock()
	}()
	if others, err := m.store.List(ctx); err == nil {
		for _, o := range others {
			if o.ID != sess.ID && o.WorkDir != "" && m.workspaces.RootOf(o.WorkDir) == root {
				m.log.Info("worktree still referenced by another session; not reclaimed",
					"root", root, "other_session", o.ID)
				return
			}
		}
	}
	res, err := m.workspaces.Reclaim(ctx, sess.Cwd, root, sess.WorktreeBranch)
	if err != nil {
		m.log.Warn("worktree reclaim failed", "session", sess.ID, "root", root, "err", err)
		return
	}
	if m.wsResolver != nil {
		m.wsResolver.Unregister(root)
	}
	m.bus.Publish(eventbus.Event{
		Topic: "session.worktree_reclaimed",
		Data: map[string]any{
			"session_id": sess.ID,
			"result":     res.String(),
			"root":       root,
			"branch":     sess.WorktreeBranch,
		},
	})
	switch res {
	case workspace.KeptDirty, workspace.KeptUnmerged:
		m.log.Info("worktree kept (unmerged or dirty work present)",
			"session", sess.ID, "root", root, "branch", sess.WorktreeBranch, "result", res.String())
	}
}

// ExpectTurn arms turn-complete detection for a live session: after
// the caller has submitted a message into the session's stdin, the
// next time the agent produces output and then falls quiet for
// turnThreshold, the manager publishes session.turn_completed. This is
// the seam the channel hub uses to drive a chat "typing…" indicator
// and deliver the reply promptly (rather than waiting for the long
// idle window). No-op on an unknown / terminal session, or when turn
// detection is disabled.
func (m *Manager) ExpectTurn(id string) {
	if m.turnThreshold <= 0 {
		return
	}
	rs := m.lookup(id)
	if rs == nil {
		return
	}
	rs.sessMu.RLock()
	terminal := rs.sess.State.IsTerminal()
	rs.sessMu.RUnlock()
	if terminal {
		return
	}
	rs.arm(time.Now())
}

func (m *Manager) Input(_ context.Context, id string, data []byte) error {
	rs := m.lookup(id)
	if rs == nil {
		return ErrNotFound
	}
	rs.sessMu.RLock()
	terminal := rs.sess.State.IsTerminal()
	rs.sessMu.RUnlock()
	if terminal {
		return ErrAlreadyEnded
	}
	// Strip terminal-emulator capability answers (Primary DA, CPR,
	// Status Report) before they reach the CLI's stdin. These are
	// auto-emitted by xterm.js and our Dart xterm fork when the CLI
	// queries terminal state — they're protocol-level back-channel
	// responses, not user input. Most TUIs absorb them as escape
	// sequences and discard them silently, but some Ink-based input
	// parser leaks the trailing `1;2c` into the visible prompt and
	// enters a broken state that swallows the next Enter. Filtering
	// here is harmless for Claude/Codex (they fall back to defaults
	// when no DA response arrives) and fixes the affected CLIs cleanly.
	data = stripTerminalCapabilityResponses(data)
	if len(data) == 0 {
		return nil
	}
	if _, err := rs.pty.Write(data); err != nil {
		return fmt.Errorf("pty write: %w", err)
	}
	if rs.markActive(time.Now()) {
		m.flipBackToRunning(rs)
	}
	// A submitted line (Enter) re-arms the channel notifier: the hub
	// clears its once/cooldown suppression for this session so the next
	// idle/turn notifies again. Every input source — web terminal,
	// mobile, or a chat channel — flows through Input, so a reply typed
	// in the web UI counts exactly like a Telegram reply (previously only
	// channel-side replies re-armed, which silenced web/CLI-driven
	// sessions after their first notification).
	if strings.ContainsAny(string(data), "\r\n") {
		m.bus.Publish(eventbus.Event{
			Topic: "session.input",
			Data:  map[string]any{"session_id": id},
		})
	}
	return nil
}

func (m *Manager) Resize(_ context.Context, id string, cols, rows uint16) error {
	rs := m.lookup(id)
	if rs == nil {
		return ErrNotFound
	}
	if rs.vt != nil && cols > 0 && rows > 0 {
		rs.vt.Resize(int(cols), int(rows))
	}
	// Remember a valid size so the next (re)spawn starts the PTY at it
	// instead of the 80x24 floor. Deduped (only on change) to avoid a DB
	// write per window-drag frame, and best-effort (a failed persist must
	// not fail the live resize).
	if cols > 0 && rows > 0 {
		rs.sessMu.Lock()
		changed := rs.sess.TermCols != cols || rs.sess.TermRows != rows
		if changed {
			rs.sess.TermCols = cols
			rs.sess.TermRows = rows
		}
		rs.sessMu.Unlock()
		if changed && m.store != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if err := m.store.UpdateTermSize(ctx, id, cols, rows); err != nil {
				m.log.Debug("persist term size failed", "session", id, "err", err)
			}
			cancel()
		}
	}
	return pty.Setsize(rs.pty, &pty.Winsize{Cols: cols, Rows: rows})
}

// Subscribe registers a channel that receives every chunk of stdout
// written after registration. The unsub function is idempotent.
//
// Returns ErrAlreadyEnded if the session has already exited — the
// pump goroutine is gone, so a fresh subscriber would never receive
// data. Callers should fall back to Buffer() to read the ring
// snapshot instead of opening a stream.
func (m *Manager) Subscribe(_ context.Context, id string) (<-chan []byte, func(), error) {
	rs := m.lookup(id)
	if rs == nil {
		return nil, nil, ErrNotFound
	}
	select {
	case <-rs.endedCh:
		return nil, nil, ErrAlreadyEnded
	default:
	}
	rs.sessMu.RLock()
	if rs.sess.State.IsTerminal() {
		rs.sessMu.RUnlock()
		return nil, nil, ErrAlreadyEnded
	}
	rs.sessMu.RUnlock()

	ch := make(chan []byte, fanoutBuffer)
	rs.subsMu.Lock()
	rs.subs[ch] = struct{}{}
	rs.subsMu.Unlock()
	unsub := func() {
		rs.subsMu.Lock()
		if _, ok := rs.subs[ch]; ok {
			delete(rs.subs, ch)
			close(ch)
		}
		rs.subsMu.Unlock()
	}
	return ch, unsub, nil
}

// Buffer returns ring-buffer bytes since the caller's cursor. Pass
// since=0 to receive whatever is currently in the ring.
func (m *Manager) Buffer(_ context.Context, id string, since int64) (Replay, error) {
	rs := m.lookup(id)
	if rs == nil {
		return Replay{}, ErrNotFound
	}
	return rs.ring.SnapshotSince(since), nil
}

// History returns the user prompts found in the agent's on-disk
// transcripts under this session's project (cwd). Each provider
// has its own storage shape:
//
//   - claude → ~/.claude/projects/<encoded-cwd>/*.jsonl
//   - codex  → ~/.codex/sessions/.../rollout-*.jsonl filtered by session_meta.cwd
//
// Providers without a transcript on disk (shell, etc.) return
// UnsupportedProvider=true with empty entries so the UI can render
// a friendly empty state.
//
// Reads from the persisted Session row so an ended session still
// returns its history.
func (m *Manager) History(ctx context.Context, id string, limit int) (HistoryResponse, error) {
	sess, err := m.Get(ctx, id)
	if err != nil {
		return HistoryResponse{}, err
	}
	var entries []ProjectInput
	switch sess.ProviderID {
	case "claude":
		entries = ProjectInputHistory(m.claudeHistoryCfg, sess.EffectiveWorkDir(), limit)
	case "codex":
		entries = CodexInputHistory(m.codexHistoryCfg, sess.EffectiveWorkDir(), limit)
	default:
		return HistoryResponse{Entries: []ProjectInput{}, UnsupportedProvider: true}, nil
	}
	if entries == nil {
		entries = []ProjectInput{}
	}
	return HistoryResponse{Entries: entries}, nil
}

// Shutdown signals SIGTERM to all live sessions, waits up to 5s, then
// SIGKILL stragglers. Idempotent.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	rss := make([]*runningSession, 0, len(m.sessions))
	for _, rs := range m.sessions {
		rss = append(rss, rs)
	}
	m.mu.Unlock()

	for _, rs := range rss {
		rs.sessMu.RLock()
		pid := rs.sess.PID
		terminal := rs.sess.State.IsTerminal()
		rs.sessMu.RUnlock()
		if !terminal {
			_ = termProcess(pid)
		}
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-time.After(5 * time.Second):
		m.log.Warn("session shutdown timed out, sending SIGKILL")
		for _, rs := range rss {
			rs.sessMu.RLock()
			pid := rs.sess.PID
			ended := rs.sess.State == StateEnded
			rs.sessMu.RUnlock()
			if !ended {
				killProcess(pid)
			}
		}
		select {
		case <-done:
		case <-ctx.Done():
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// dropOverriddenFlags returns providerArgs with any flag (and its value)
// removed when the same flag is also present in userArgs. Lets per-session
// spawn args override saved provider config without producing duplicates
// that CLI parsers reject (e.g. codex's clap rejects repeated
// --ask-for-approval).
//
// Value-flag detection is a peek heuristic: a flag is treated as taking a
// value when the following token does not itself start with "-". This
// matches every flag opendray's bundled providers actually emit (codex,
// claude, antigravity). It does NOT support flag values that start with "-"
// (e.g. negative numbers); none of our providers use such values.
// injectionValueFlags / injectionBoolFlags are the per-CLI flags the
// integration spawn profile owns (MCP config, system prompt, permission
// bypass). stripInjectionFlags removes them from an integration session's
// request args so the profile is the single source — see the call site.
var injectionValueFlags = map[string]bool{
	"--mcp-config":           true, // claude
	"--append-system-prompt": true, // claude
	"--permission-mode":      true, // claude
	"--rules":                true, // grok
}
var injectionBoolFlags = map[string]bool{
	"--dangerously-skip-permissions":             true, // claude / antigravity
	"--dangerously-bypass-approvals-and-sandbox": true, // codex
}

// finalizeSpawnArgs assembles the final exec arg list: provider-config
// args, then the Prepare output's injection args, then the caller's raw
// args. For grok the merged list gets one last CoalesceRulesArgs pass —
// grok permits --rules at most once per invocation, and the Prepare-level
// coalesce cannot see userArgs (they are appended after Prepare runs), so
// a caller-supplied --rules would otherwise reintroduce the duplicate and
// fail the spawn. Muse gets the same pass for its single
// `-c run.developer_prompt` slot (CoalesceMuseDeveloperPrompt). Both passes
// are no-ops for well-formed arg lists of other providers.
func finalizeSpawnArgs(providerID string, providerArgs, extraArgs, userArgs []string) []string {
	args := append([]string(nil), providerArgs...)
	args = append(args, extraArgs...)
	args = append(args, userArgs...)
	switch providerID {
	case "grok":
		args = CoalesceRulesArgs(args)
	case "muse":
		args = CoalesceMuseDeveloperPrompt(args)
		args = dropMuseResumeWithoutSessionLog(args)
	}
	return args
}

// stripInjectionFlags returns args with the spawn-profile-owned injection
// flags removed (both "--flag=v" and "--flag v" forms). Returns a new
// slice; the input is not mutated.
func stripInjectionFlags(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		name := a
		if idx := strings.IndexByte(a, '='); idx >= 0 {
			name = a[:idx]
		}
		if injectionBoolFlags[name] {
			continue
		}
		if injectionValueFlags[name] {
			// "--flag value" (no '=') also consumes the following token.
			if !strings.Contains(a, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
			continue
		}
		out = append(out, a)
	}
	return out
}

func dropOverriddenFlags(providerArgs, userArgs []string) []string {
	if len(providerArgs) == 0 || len(userArgs) == 0 {
		return providerArgs
	}
	override := map[string]struct{}{}
	for _, a := range userArgs {
		if name, ok := flagName(a); ok {
			override[name] = struct{}{}
		}
	}
	if len(override) == 0 {
		return providerArgs
	}
	out := make([]string, 0, len(providerArgs))
	for i := 0; i < len(providerArgs); i++ {
		tok := providerArgs[i]
		name, isFlag := flagName(tok)
		if !isFlag {
			out = append(out, tok)
			continue
		}
		if _, drop := override[name]; !drop {
			out = append(out, tok)
			continue
		}
		// Drop this flag. If it's the "--key=value" form the value is
		// already attached; otherwise peek the next token and drop it
		// too when it looks like a value (not another flag).
		if strings.Contains(tok, "=") {
			continue
		}
		if i+1 < len(providerArgs) {
			next := providerArgs[i+1]
			if _, nextIsFlag := flagName(next); !nextIsFlag {
				i++
			}
		}
	}
	return out
}

// dropConflictingFlags strips from providerArgs every flag in the
// conflict set triggered by any user spawn arg. Used for CLI parsers
// where two distinct flags can't appear together (clap ArgGroup); the
// catalog declares the rules per provider in ProviderInfo.Conflicts.
//
// Example for codex: when userArgs contains
// --dangerously-bypass-approvals-and-sandbox, every occurrence of
// --ask-for-approval, -a, --sandbox, -s (plus their values) is removed
// from providerArgs.
func dropConflictingFlags(providerArgs, userArgs []string, conflicts map[string][]string) []string {
	if len(providerArgs) == 0 || len(userArgs) == 0 || len(conflicts) == 0 {
		return providerArgs
	}
	drop := map[string]struct{}{}
	for _, a := range userArgs {
		name, ok := flagName(a)
		if !ok {
			continue
		}
		for _, victim := range conflicts[name] {
			drop[victim] = struct{}{}
		}
	}
	if len(drop) == 0 {
		return providerArgs
	}
	out := make([]string, 0, len(providerArgs))
	for i := 0; i < len(providerArgs); i++ {
		tok := providerArgs[i]
		name, isFlag := flagName(tok)
		if !isFlag {
			out = append(out, tok)
			continue
		}
		if _, victim := drop[name]; !victim {
			out = append(out, tok)
			continue
		}
		if strings.Contains(tok, "=") {
			continue
		}
		if i+1 < len(providerArgs) {
			next := providerArgs[i+1]
			if _, nextIsFlag := flagName(next); !nextIsFlag {
				i++
			}
		}
	}
	return out
}

// flagName returns the canonical name of a CLI flag token ("--ask-for-approval"
// for "--ask-for-approval=never" or "--ask-for-approval"), with ok=false for
// non-flag tokens (positional args, values).
func flagName(tok string) (string, bool) {
	if len(tok) < 2 || tok[0] != '-' {
		return "", false
	}
	if eq := strings.IndexByte(tok, '='); eq > 0 {
		return tok[:eq], true
	}
	return tok, true
}

// SwitchOpenCodeAccount terminates the running `opencode` process and
// respawns it under a different opencode credential bundle (injected via
// OPENCODE_AUTH_CONTENT). The session row, cwd, args and tab are preserved.
//
// Every opencode account shares the one session DB, so nothing needs
// copying: when carryContext is set (the operator's consent to send the
// prior conversation to the provider under the new account), the working
// dir's opencode conversation is looked up and resumed with
// `--session <id>` — the chat continues with its full history. Without
// consent, or when no conversation is found, the new account starts
// fresh. On respawn failure the session is rolled back onto the previous
// account (never persisted the new value), like SwitchGrokAccount.
func (m *Manager) SwitchOpenCodeAccount(ctx context.Context, id, newAccountID string, carryContext bool) (Session, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return Session{}, errors.New("session manager closed")
	}
	m.mu.RUnlock()

	current, err := m.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}
	if current.ProviderID != "opencode" {
		return Session{}, ErrAccountSwitchUnsupported
	}
	if current.OpenCodeAccountID == newAccountID {
		// No-op: caller picked the binding already in place.
		return current, nil
	}

	if err := m.Stop(ctx, id); err != nil {
		return Session{}, fmt.Errorf("stop before switch: %w", err)
	}

	sess, err := m.store.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}

	// Find the conversation to carry BEFORE StartedAt is reset: prefer the
	// opencode session active since this run began, so a concurrent
	// opencode session in the same directory doesn't win.
	var resumeID string
	if carryContext && m.opencodeSessions != nil {
		resumeID = m.opencodeSessions.LatestSessionID(ctx, sess.EffectiveWorkDir(), current.StartedAt)
		if resumeID == "" {
			m.log.Debug("opencode carry-context requested but no conversation found; switch starts fresh",
				"session_id", id, "cwd", sess.EffectiveWorkDir())
		}
	}

	sess.OpenCodeAccountID = newAccountID
	sess.State = StateRunning
	sess.EndedAt = nil
	sess.ExitCode = nil
	sess.StartedAt = time.Now().UTC()

	spawnCtx := WithOpenCodeResumeSession(withOpenCodeSwitch(ctx), resumeID)
	rs, err := m.spawn(spawnCtx, sess, true)
	if err != nil {
		// Rollback: bring the session back up on the account that was
		// working, resuming the same conversation, so a bad switch never
		// leaves the session dead.
		m.log.Warn("opencode switch respawn failed; rolling back to previous account",
			"session", id, "new_account", newAccountID, "old_account", current.OpenCodeAccountID, "err", err)
		sess.OpenCodeAccountID = current.OpenCodeAccountID
		sess.State = StateRunning
		sess.EndedAt = nil
		sess.ExitCode = nil
		sess.StartedAt = time.Now().UTC()
		if _, rbErr := m.spawn(WithOpenCodeResumeSession(withOpenCodeSwitch(ctx), resumeID), sess, true); rbErr != nil {
			m.log.Error("opencode switch rollback respawn also failed",
				"session", id, "old_account", current.OpenCodeAccountID, "err", rbErr)
		}
		return Session{}, fmt.Errorf("switch to opencode account %q failed (session restored to previous account): %w", newAccountID, err)
	}

	if err := m.store.UpdateOpenCodeAccount(ctx, id, newAccountID); err != nil {
		m.log.Error("persist new opencode account failed",
			"session", id, "account", newAccountID, "err", err)
	}

	m.bus.Publish(eventbus.Event{
		Topic: "session.account_switched",
		Data: map[string]any{
			"session_id":  rs.sess.ID,
			"provider_id": rs.sess.ProviderID,
			"account_id":  newAccountID,
		},
	})
	return rs.sess, nil
}

// OpenCodeSessionLocator finds the opencode conversation (session id) for
// a working directory, so a restart or account switch can `--session` it
// instead of starting blank. Implemented by opencodeacct.SessionLocator;
// an interface keeps session free of that import. Nil disables resume
// (opencode sessions then start fresh on restart/switch).
type OpenCodeSessionLocator interface {
	// LatestSessionID returns the most recently updated opencode session
	// for workDir, preferring ones active at/after since; "" if none.
	LatestSessionID(ctx context.Context, workDir string, since time.Time) string
}

// WithOpenCodeSessionLocator injects the locator used to resume opencode
// conversations across restart + account switch.
func WithOpenCodeSessionLocator(l OpenCodeSessionLocator) ManagerOption {
	return func(m *Manager) { m.opencodeSessions = l }
}
