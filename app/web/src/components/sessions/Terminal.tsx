import {
  forwardRef,
  useCallback,
  useEffect,
  useImperativeHandle,
  useRef,
  useState,
} from 'react'
import { Terminal as XTerm } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import { WebLinksAddon } from '@xterm/addon-web-links'
import '@xterm/xterm/css/xterm.css'
import { toast } from 'sonner'
import { useTranslation } from 'react-i18next'

import { useAuth } from '@/stores/auth'
import { useTheme } from '@/stores/theme'
import { BinaryWS, wsURL } from '@/lib/ws'
import { resizeSession, uploadSessionFile } from '@/lib/sessions'
import { terminalBufferText } from './terminal-text'
import { AttachmentTray, type AttachmentItem } from './AttachmentTray'

interface TerminalProps {
  sessionId: string
  /**
   * The session's provider (e.g. 'grok', 'opencode'). Used to work around
   * TUIs that grab the mouse but ignore wheel events — they scroll only on
   * arrow keys, so the wheel/touch handlers send arrows instead of an SGR
   * wheel report for them.
   */
  providerId?: string
}

export interface TerminalHandle {
  /**
   * Send a raw byte sequence to the PTY's stdin (e.g. ESC '\x1b',
   * Ctrl+C '\x03'). Kept on the handle so callers (header buttons,
   * inspector panels) can inject input without touching xterm.
   */
  sendInput: (data: string) => void
  /**
   * Multipart-upload `file` to the gateway and write the returned
   * server-side path into the PTY so the running CLI can attach it
   * as context. Used by the header "attach image" button.
   */
  uploadFile: (file: File) => Promise<void>
  /**
   * Return the full buffer (scrollback + viewport) as clean plain text,
   * trailing per-line padding and blank rows stripped. Feeds the
   * "Select & copy" dialog, which renders it as natively-selectable DOM
   * text so touch users can select a portion the canvas won't let them.
   */
  getBufferText: () => string
}

// iPhone/iPad detection. iPadOS 13+ reports itself as "MacIntel", so
// disambiguate a real iPad (multi-point touchscreen) from a desktop
// Mac (maxTouchPoints 0). A trackpad-equipped iPad still has the
// touchscreen, so maxTouchPoints stays >1. Used only for iOS-specific
// IME workarounds (the composition-drift CSS class and the IME text
// recovery shim), where a false negative just leaves stock behaviour.
const IS_IOS =
  typeof navigator !== 'undefined' &&
  (/iP(hone|ad|od)/.test(navigator.platform) ||
    (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1))

function readVar(name: string): string {
  return getComputedStyle(document.documentElement)
    .getPropertyValue(name)
    .trim()
}

function buildTheme(applied: 'light' | 'dark') {
  // xterm.js needs concrete colors (no css var() / oklch in canvas).
  // Read computed values from the document so the terminal follows
  // the live theme tokens. `applied` is the dep that triggers the
  // useEffect refresh in the caller; the read happens during render.
  return {
    background: readVar('--background') || (applied === 'dark' ? '#13151b' : '#fafafa'),
    foreground: readVar('--foreground') || (applied === 'dark' ? '#f5f5f5' : '#1a1a1a'),
    cursor: readVar('--accent') || '#ff7b35',
    cursorAccent: readVar('--background') || '#13151b',
    selectionBackground: readVar('--accent') || '#ff7b35',
    selectionForeground: readVar('--accent-foreground') || '#1a1a1a',
    black: applied === 'dark' ? '#0a0a0c' : '#1a1a1a',
    red: '#e85b5b',
    green: '#4ad295',
    yellow: '#e8c050',
    blue: '#5b9eff',
    magenta: '#c084fc',
    cyan: '#5be8d4',
    white: applied === 'dark' ? '#e5e5e5' : '#fafafa',
    brightBlack: applied === 'dark' ? '#3a3a3a' : '#3a3a3a',
    brightRed: '#ff7373',
    brightGreen: '#5be0a8',
    brightYellow: '#ffd270',
    brightBlue: '#7eb4ff',
    brightMagenta: '#d8a0ff',
    brightCyan: '#7af0dc',
    brightWhite: '#ffffff',
  }
}

export const Terminal = forwardRef<TerminalHandle, TerminalProps>(function Terminal(
  { sessionId, providerId },
  ref,
) {
  const containerRef = useRef<HTMLDivElement>(null)
  const xtermRef = useRef<XTerm | null>(null)
  const fitRef = useRef<FitAddon | null>(null)
  const wsRef = useRef<BinaryWS | null>(null)
  const token = useAuth((s) => s.token)
  const themeApplied = useTheme((s) => s.applied())
  const { t } = useTranslation()
  const [dragActive, setDragActive] = useState(false)
  const [pendingAttachments, setPendingAttachments] = useState<AttachmentItem[]>([])
  const rootRef = useRef<HTMLDivElement>(null)

  const sendInput = useCallback((data: string) => {
    const ws = wsRef.current
    if (!ws || !ws.isOpen()) return
    const enc = new TextEncoder().encode(data)
    ws.send(
      enc.buffer.slice(
        enc.byteOffset,
        enc.byteOffset + enc.byteLength,
      ) as ArrayBuffer,
    )
  }, [])

  // Upload an image and paste the resolved server path back into
  // the PTY so the CLI can attach it. Path-only — never the bytes —
  // because Claude / Codex / Antigravity all consume images via filename
  // references, not stdin streams.
  const uploadFile = useCallback(
    async (file: File): Promise<void> => {
      if (!file.type.startsWith('image/')) {
        toast.error(t('web.sessions.terminal.uploadInvalidTypeToast'), {
          description: file.type || file.name,
        })
        return
      }
      const toastId = `session-upload:${sessionId}`
      toast.loading(t('web.sessions.terminal.uploadingToast'), { id: toastId })
      try {
        const res = await uploadSessionFile(sessionId, file)
        setPendingAttachments((a) => [...a, { path: res.path, name: file.name }])
        toast.dismiss(toastId)
      } catch (err) {
        toast.error(t('web.sessions.terminal.uploadFailedToast'), {
          id: toastId,
          description: (err as Error).message,
        })
      }
    },
    [sessionId, t],
  )

  const insertAttachments = useCallback(() => {
    if (pendingAttachments.length === 0) return
    sendInput(pendingAttachments.map((a) => a.path).join(' ') + ' ')
    setPendingAttachments([])
  }, [pendingAttachments, sendInput])

  const removeAttachment = useCallback((index: number) => {
    setPendingAttachments((a) => a.filter((_, i) => i !== index))
  }, [])

  const clearAttachments = useCallback(() => setPendingAttachments([]), [])

  const getBufferText = useCallback(() => terminalBufferText(xtermRef.current), [])

  useImperativeHandle(
    ref,
    () => ({ sendInput, uploadFile, getBufferText }),
    [sendInput, uploadFile, getBufferText],
  )

  // Mount xterm + WS once per session id.
  useEffect(() => {
    if (!containerRef.current || !token) return

    const term = new XTerm({
      fontFamily:
        '"JetBrains Mono Variable", "JetBrains Mono", ui-monospace, Menlo, Consolas, monospace',
      fontSize: 13,
      lineHeight: 1.25,
      letterSpacing: 0,
      cursorBlink: true,
      cursorStyle: 'bar',
      cursorWidth: 2,
      theme: buildTheme(themeApplied),
      scrollback: 8_000,
      allowProposedApi: true,
      convertEol: true,
    })
    const fit = new FitAddon()
    const links = new WebLinksAddon()
    term.loadAddon(fit)
    term.loadAddon(links)
    term.open(containerRef.current)
    fit.fit()
    xtermRef.current = term
    fitRef.current = fit

    // alive flips false on cleanup so any straggler resize/onOpen
    // callbacks scheduled before unmount don't fire `/resize` against
    // a session that's just transitioned to ended — server returns
    // 404 and browser logs it red in console even though we .catch().
    let alive = true

    // Push the measured PTY size to the server, deduped. A CLI obeys
    // whatever size we send: grok in particular sizes its layout from the
    // PTY and only repaints on the SIGWINCH a resize triggers, so if the
    // server is left on a stale size the session sits at that size.
    let lastCols = 0
    let lastRows = 0
    const sendSize = (cols: number, rows: number) => {
      if (!alive || cols <= 0 || rows <= 0) return
      if (cols === lastCols && rows === lastRows) return
      lastCols = cols
      lastRows = rows
      resizeSession(sessionId, cols, rows).catch(() => {})
    }
    // Re-fit then push. fit() reads the container's rendered size, which is
    // 0/unmeasured for the first frames after mount (the terminal lives in a
    // `flex-1 min-h-0` box), so an early fit yields xterm's 80x24 default.
    const fitAndSend = () => {
      if (!alive) return
      try {
        fit.fit()
      } catch {
        /* element not measured yet */
      }
      sendSize(term.cols, term.rows)
    }
    // The container needs a few frames (and, where a webfont monospace ships,
    // its load) before its size is stable. A single post-open fit can land in
    // that window, measure 80x24, and — because nothing changes afterwards on
    // a static window — never correct, leaving grok stuck small. Re-fit on a
    // short bounded schedule so the real size always lands.
    const settleTimers: number[] = []
    const settleSize = () => {
      for (const d of [0, 60, 180, 400, 900, 1600]) {
        settleTimers.push(window.setTimeout(fitAndSend, d))
      }
    }
    // Force a clean full repaint after (re)connect. On connect opendray
    // replays its output ring buffer to the new subscriber; for a
    // full-screen (alt-screen) TUI like grok that replay can begin
    // mid-escape-sequence and corrupt the render (stray codes like a bare
    // "238m", fragmented boxes). A resize to the SAME size is a no-op (the
    // kernel only emits SIGWINCH when the size changes), so we briefly
    // shrink one column then restore: two SIGWINCHes make the TUI clear and
    // repaint over the garbage. Runs after settleSize has established the
    // real size. Harmless for non-TUI sessions (a brief reflow).
    const nudgeRepaint = () => {
      if (!alive) return
      const cols = term.cols
      const rows = term.rows
      if (cols <= 1 || rows <= 0) return
      resizeSession(sessionId, cols - 1, rows).catch(() => {})
      lastCols = cols - 1
      lastRows = rows
      settleTimers.push(
        window.setTimeout(() => {
          if (!alive) return
          resizeSession(sessionId, cols, rows).catch(() => {})
          lastCols = cols
          lastRows = rows
        }, 150),
      )
    }

    const ws = new BinaryWS(wsURL(`/api/v1/sessions/${sessionId}/stream`, token), {
      onMessage: (data) => {
        term.write(data)
      },
      onClose: () => {
        if (!alive) return
        term.writeln('')
        term.writeln('\x1b[33m[disconnected — reconnecting…]\x1b[0m')
      },
      onReconnect: () => {
        if (!alive) return
        term.writeln('\x1b[32m[reconnected]\x1b[0m')
      },
      onGiveUp: () => {
        if (!alive) return
        term.writeln(
          '\x1b[31m[connection lost — refresh the page to reconnect]\x1b[0m',
        )
      },
      onOpen: () => {
        // After (re)connect, size the PTY from a real measurement. Reading
        // term.cols/rows synchronously here would be the stale 80x24 default
        // before the flex container is measured; settleSize re-fits over the
        // next ~1.6s so the true size lands even on a static window.
        if (!alive) return
        // Reset the dedup: a reconnect may front a freshly spawned PTY (a grok
        // account switch/restart respawns at 80x24), so re-push even when the
        // browser-side size is unchanged.
        lastCols = 0
        lastRows = 0
        settleSize()
        // After the size settles, force a clean repaint so a TUI recovers
        // from any corruption in the replayed ring buffer. Two attempts
        // cover both fast- and slow-settling layouts.
        settleTimers.push(window.setTimeout(nudgeRepaint, 700))
        settleTimers.push(window.setTimeout(nudgeRepaint, 2000))
      },
    })
    wsRef.current = ws
    ws.start()

    term.onData((d) => {
      const enc = new TextEncoder().encode(d)
      ws.send(enc.buffer.slice(enc.byteOffset, enc.byteOffset + enc.byteLength) as ArrayBuffer)
    })
    term.onResize(({ cols, rows }) => {
      sendSize(cols, rows)
    })

    // iOS IME text recovery. On iOS Safari, a Chinese (or other IME)
    // keyboard inserts punctuation (，。！？), and spaces after CJK text,
    // WITHOUT composition events: the character arrives only as an
    // `input` event (inputType 'insertText') preceded by an IME-sentinel
    // keydown (keyCode 229 / key 'Unidentified'). xterm's `_inputEvent`
    // accepts an insertText only when `!ev.composed || !_keyDownSeen`;
    // on iOS the event is composed AND a keydown was seen, so these
    // characters are silently dropped — the user has to switch to the
    // English keyboard to type any punctuation. Upstream fix is still
    // unmerged (xterm.js PR #5614, issues #3070 / #4486); until it
    // ships, recover exactly the shape xterm drops and forward it
    // through the public `term.input()` path (same onData → WS route as
    // every other keystroke). Scoped to iOS because desktop IMEs deliver
    // this same event shape AND get the character sent via
    // CompositionHelper's textarea diff — forwarding there would double
    // every character.
    const ta = term.textarea
    let imeDispose: (() => void) | undefined
    if (IS_IOS && ta) {
      let composing = false
      // Mirrors CompositionHelper._isSendingComposition: compositionend
      // fired but its setTimeout(0) hasn't sent the composed text yet.
      let sendingComposition = false
      // Mirrors CoreBrowserTerminal._keyDownSeen. The keydown listener
      // is a capture listener on the terminal element, so it runs before
      // xterm's own keydown handler on the textarea. The other listeners
      // were registered after term.open(), so they run after xterm's.
      let keyDownSeen = false
      // Text xterm sent for the current key from its keydown or keypress
      // handler. On the iOS English keyboard a key such as space is sent
      // by xterm and then iOS still fires the composed insertText.
      // Forwarding that event too would type it twice. Only data emitted
      // in the keydown's own task is recorded (keydown and keypress are
      // dispatched together), so terminal replies, pastes and this
      // shim's own deferred sends, which arrive in later tasks, never
      // count as the key's text.
      let sentSinceKeyDown = ''
      // A keypress since the last keydown, mirroring xterm's
      // _keyPressHandled. Backs up sentSinceKeyDown for browsers that
      // dispatch keypress in a later task than keydown: the recording
      // window above closes after the keydown's task, so a space that
      // xterm sends from keypress in a later task would not be recorded
      // and the composed insertText would be sent a second time. IME
      // punctuation arrives with no keypress, so it is unaffected.
      let keyPressSeen = false
      let recordingKey = false
      let recordTimer = 0
      const sentSub = term.onData((d) => {
        if (recordingKey) sentSinceKeyDown += d
      })
      let compSendTimer = 0
      const onImeKeyDown = () => {
        keyDownSeen = true
        keyPressSeen = false
        sentSinceKeyDown = ''
        recordingKey = true
        window.clearTimeout(recordTimer)
        recordTimer = window.setTimeout(() => {
          recordingKey = false
        }, 0)
      }
      const onImeKeyPress = () => {
        keyPressSeen = true
      }
      const onImeKeyUp = () => {
        keyDownSeen = false
      }
      const onCompositionStart = () => {
        composing = true
      }
      // iOS ends any in-flight composition when the terminal loses focus
      // but doesn't always deliver compositionend; reset so the shim
      // isn't stuck disabled after a keyboard switch or tap-away.
      const onImeBlur = () => {
        composing = false
      }
      const onCompositionEnd = () => {
        composing = false
        // CompositionHelper sends the composed text from a setTimeout(0)
        // queued by ITS compositionend listener (which ran before this
        // one), so this timeout clears strictly after that send — a
        // post-composition insertText (iOS emoji) is never sent twice.
        sendingComposition = true
        window.clearTimeout(compSendTimer)
        compSendTimer = window.setTimeout(() => {
          sendingComposition = false
        }, 0)
      }
      const pendingSubs: { dispose: () => void }[] = []
      const pendingTimers: number[] = []
      const onImeInput = (e: Event) => {
        const ev = e as InputEvent
        if (ev.inputType !== 'insertText' || !ev.data) return
        // During (or right after) a composition, CompositionHelper owns
        // the input — forwarding here would duplicate it.
        if (composing || sendingComposition) return
        // Forward ONLY the shape xterm drops (composed event behind a
        // seen keydown). Everything else xterm already forwarded, or the
        // key event path consumed the key before any input event fired.
        if (!ev.composed || !keyDownSeen) return
        // xterm already sent this key from keydown or keypress. Skip even
        // when the text differs: iOS Smart Punctuation can report ' as ’
        // for the same keystroke.
        if (sentSinceKeyDown) return
        // xterm's keypress handler already sent this keystroke's text.
        if (keyPressSeen) return
        // xterm has a second send route this event may still take:
        // CompositionHelper._handleAnyTextareaChanges (armed by a
        // keyCode-229 keydown outside composition) diffs the textarea in
        // a setTimeout(0) queued BEFORE this input event. Whether that
        // diff actually fires for this shape varies by iOS version and
        // keyboard, so don't guess: defer our send one macrotask — after
        // the diff timer has run — and skip if xterm emitted the text in
        // the meantime.
        const text = ev.data
        const sub = term.onData((d) => {
          if (!d.includes(text)) return
          sub.dispose()
          const i = pendingSubs.indexOf(sub)
          if (i >= 0) {
            pendingSubs.splice(i, 1)
            window.clearTimeout(pendingTimers.splice(i, 1)[0])
          }
        })
        pendingSubs.push(sub)
        pendingTimers.push(
          window.setTimeout(() => {
            sub.dispose()
            const i = pendingSubs.indexOf(sub)
            if (i >= 0) {
              pendingSubs.splice(i, 1)
              pendingTimers.splice(i, 1)
            }
            term.input(text, true)
          }, 0),
        )
      }
      const keyHost = term.element ?? ta
      keyHost.addEventListener('keydown', onImeKeyDown, true)
      ta.addEventListener('keypress', onImeKeyPress)
      ta.addEventListener('keyup', onImeKeyUp)
      ta.addEventListener('blur', onImeBlur)
      ta.addEventListener('compositionstart', onCompositionStart)
      ta.addEventListener('compositionend', onCompositionEnd)
      ta.addEventListener('input', onImeInput)
      imeDispose = () => {
        window.clearTimeout(compSendTimer)
        for (const id of pendingTimers) window.clearTimeout(id)
        for (const s of pendingSubs) s.dispose()
        sentSub.dispose()
        window.clearTimeout(recordTimer)
        pendingTimers.length = 0
        pendingSubs.length = 0
        keyHost.removeEventListener('keydown', onImeKeyDown, true)
        ta.removeEventListener('keypress', onImeKeyPress)
        ta.removeEventListener('keyup', onImeKeyUp)
        ta.removeEventListener('blur', onImeBlur)
        ta.removeEventListener('compositionstart', onCompositionStart)
        ta.removeEventListener('compositionend', onCompositionEnd)
        ta.removeEventListener('input', onImeInput)
      }
    }

    // Touch-scroll forwarding. A phone has no mouse wheel, and a
    // full-screen TUI that has grabbed the mouse (Claude Code / Codex /
    // Antigravity all enable mouse tracking, so modes.mouseTrackingMode is
    // not 'none') runs in the alternate screen — which has no xterm
    // scrollback to scroll, AND xterm doesn't translate a finger swipe
    // into the wheel events the app is waiting for. The conversation is
    // scrolled by the APP itself in response to wheel input, exactly
    // like a desktop mouse wheel. So translate a one-finger vertical
    // swipe into SGR (1006) wheel events sent straight to the PTY. For
    // a plain shell (mouseTrackingMode 'none') we leave the event alone
    // so xterm's own viewport scroll / native behaviour still works.
    const SWIPE_STEP = 18 // px of finger travel per wheel tick
    const touchHost = containerRef.current
    let touchActive = false
    let lastTouchY = 0
    let touchAccum = 0
    const sendKeys = (seq: string) => {
      const enc = new TextEncoder().encode(seq)
      ws.send(
        enc.buffer.slice(enc.byteOffset, enc.byteOffset + enc.byteLength) as ArrayBuffer,
      )
    }
    // grok / opencode enable mouse tracking (so xterm hands them the wheel
    // instead of scrolling its own viewport) but their TUIs then IGNORE wheel
    // events — they scroll only on arrow keys. For those providers, send an
    // arrow instead of an SGR wheel report; every other provider keeps the
    // native wheel path. Verified live: grok sets ?1000/1002/1003/1006 at
    // startup yet does nothing on button-64/65.
    const wheelIgnorer = providerId === 'grok' || providerId === 'opencode'
    const sendWheel = (up: boolean) => {
      if (wheelIgnorer) {
        sendKeys(up ? '\x1b[A' : '\x1b[B')
        return
      }
      // SGR mouse: button 64 = wheel up, 65 = wheel down; press ('M').
      // Report the pointer at screen centre so the app treats it as a
      // scroll over its content region.
      const col = Math.max(1, Math.floor(term.cols / 2))
      const row = Math.max(1, Math.floor(term.rows / 2))
      sendKeys(`\x1b[<${up ? 64 : 65};${col};${row}M`)
    }
    const onTouchStart = (e: TouchEvent) => {
      if (e.touches.length !== 1 || term.modes.mouseTrackingMode === 'none') {
        touchActive = false
        return
      }
      touchActive = true
      lastTouchY = e.touches[0].clientY
      touchAccum = 0
    }
    const onTouchMove = (e: TouchEvent) => {
      if (!touchActive || e.touches.length !== 1) return
      if (term.modes.mouseTrackingMode === 'none') return
      e.preventDefault() // stop the page/pane from scrolling instead
      const y = e.touches[0].clientY
      touchAccum += y - lastTouchY
      lastTouchY = y
      // Finger moving DOWN (positive delta) reveals earlier content →
      // wheel up; finger up → wheel down.
      while (Math.abs(touchAccum) >= SWIPE_STEP) {
        const up = touchAccum > 0
        sendWheel(up)
        touchAccum += up ? -SWIPE_STEP : SWIPE_STEP
      }
    }
    const onTouchEnd = () => {
      touchActive = false
    }
    // Alternate-scroll — what a real terminal does, and what opendray was
    // missing. In the alternate screen there is no xterm scrollback to
    // scroll; and when the app has NOT grabbed the mouse it never receives
    // the wheel either. So the wheel silently did nothing and the
    // conversation could not be scrolled at all (grok: its TUI ignores the
    // mouse but honours PageUp/arrows). xterm/iTerm translate wheel notches
    // into cursor Up/Down keys in exactly this situation — do the same, so
    // any alt-screen TUI that honours arrows scrolls with the wheel.
    //
    // Apps that DO grab the mouse (Claude Code / Codex / Antigravity) are
    // untouched: they already receive the wheel as SGR events, and the guard
    // below leaves those alone. The normal (non-alt) buffer is untouched too
    // — xterm's own scrollback already handles it.
    const WHEEL_LINES = 3
    const onWheel = (e: WheelEvent) => {
      if (term.buffer.active.type !== 'alternate') return
      // Normally only translate when the app has NOT grabbed the mouse (apps
      // that grabbed it receive the wheel as SGR and scroll themselves). The
      // wheelIgnorer providers grabbed it but drop the wheel, so translate for
      // them too — they get a harmless duplicate SGR wheel from xterm plus the
      // arrows below, which they honour.
      if (term.modes.mouseTrackingMode !== 'none' && !wheelIgnorer) return
      if (e.deltaY === 0) return
      e.preventDefault()
      sendKeys((e.deltaY < 0 ? '\x1b[A' : '\x1b[B').repeat(WHEEL_LINES))
    }

    touchHost?.addEventListener('touchstart', onTouchStart, { passive: true })
    touchHost?.addEventListener('touchmove', onTouchMove, { passive: false })
    touchHost?.addEventListener('touchend', onTouchEnd, { passive: true })
    touchHost?.addEventListener('touchcancel', onTouchEnd, { passive: true })
    touchHost?.addEventListener('wheel', onWheel, { passive: false })

    // Coalesce resize bursts into one fit per animation frame. Calling
    // fit() synchronously inside the ResizeObserver callback mutates
    // the DOM mid-notification ("ResizeObserver loop completed with
    // undelivered notifications") and, at some widths, oscillates;
    // deferring to rAF lets the frame's layout settle first and folds
    // a window-drag storm of notifications into a single fit.
    let fitRaf = 0
    const scheduleFit = () => {
      if (!alive || fitRaf) return
      fitRaf = requestAnimationFrame(() => {
        fitRaf = 0
        fitAndSend()
      })
    }
    // Observe the in-flow root (not the absolute-positioned host).
    // WebKit's ResizeObserver fires late on absolute elements nested
    // inside `flex-1 min-h-0`, leaving the PTY a few cols too wide
    // after a sidebar/banner-driven layout shift — the user sees
    // input wrap past the visible right edge after 3-4 lines.
    const ro = new ResizeObserver(scheduleFit)
    if (rootRef.current) ro.observe(rootRef.current)

    // Safari/iOS don't surface keyboard show/hide or address-bar
    // collapse through window resize alone — the visualViewport API
    // is the only event that reliably fires. Without this, opening
    // the soft keyboard would clip xterm's bottom rows without ever
    // refitting, which reads as "chat goes below the browser window."
    const vv =
      typeof window !== 'undefined' ? window.visualViewport : null
    vv?.addEventListener('resize', scheduleFit)
    vv?.addEventListener('scroll', scheduleFit)

    // The synchronous fit() at open ran before the first post-mount
    // layout had settled (and before a webfont monospace face, on
    // deployments that ship one, has loaded) — both shift the measured
    // cell width, so re-fit once each has settled. A PTY left a few
    // columns too wide is exactly what reads as "long input doesn't
    // wrap, it runs off the right edge until I resize the window."
    scheduleFit()
    void document.fonts?.ready?.then(scheduleFit)

    return () => {
      alive = false
      imeDispose?.()
      if (fitRaf) cancelAnimationFrame(fitRaf)
      for (const id of settleTimers) clearTimeout(id)
      touchHost?.removeEventListener('touchstart', onTouchStart)
      touchHost?.removeEventListener('touchmove', onTouchMove)
      touchHost?.removeEventListener('touchend', onTouchEnd)
      touchHost?.removeEventListener('touchcancel', onTouchEnd)
      touchHost?.removeEventListener('wheel', onWheel)
      ro.disconnect()
      vv?.removeEventListener('resize', scheduleFit)
      vv?.removeEventListener('scroll', scheduleFit)
      ws.close()
      term.dispose()
      xtermRef.current = null
      fitRef.current = null
      wsRef.current = null
    }
  }, [sessionId, token, providerId])

  // Clipboard + drag-and-drop image attach. Browsers don't expose
  // clipboard images through xterm's default paste hook (which only
  // looks at text/plain), so we shadow paste at capture phase: when
  // the clipboard contains an image, we own the event and upload it;
  // otherwise we let xterm's normal text-paste flow proceed.
  useEffect(() => {
    const el = containerRef.current
    if (!el) return

    const onPaste = (e: ClipboardEvent) => {
      const dt = e.clipboardData
      if (!dt) return
      // DataTransferItemList may include both a text/plain fallback
      // (e.g. screenshot tools sometimes copy the filename too) and
      // an image/*; prefer the image entry. Files-only paste (e.g.
      // Finder → copy → ⌘V) ends up in dt.files.
      const items = Array.from(dt.items)
      const imageItem = items.find(
        (it) => it.kind === 'file' && it.type.startsWith('image/'),
      )
      const file = imageItem?.getAsFile() ?? null
      const filesImage =
        file ?? Array.from(dt.files).find((f) => f.type.startsWith('image/'))
      if (!filesImage) return // let xterm handle text paste
      e.preventDefault()
      e.stopPropagation()
      void uploadFile(filesImage)
    }

    const hasFiles = (dt: DataTransfer | null): boolean => {
      if (!dt) return false
      return Array.from(dt.types).includes('Files')
    }

    const onDragEnter = (e: DragEvent) => {
      if (!hasFiles(e.dataTransfer)) return
      e.preventDefault()
      setDragActive(true)
    }
    const onDragOver = (e: DragEvent) => {
      if (!hasFiles(e.dataTransfer)) return
      // preventDefault on dragover is required for drop to fire.
      e.preventDefault()
      if (e.dataTransfer) e.dataTransfer.dropEffect = 'copy'
    }
    const onDragLeave = (e: DragEvent) => {
      // Fires when crossing into a child element too — only reset
      // when the cursor actually leaves the container box.
      if (e.target !== el) return
      setDragActive(false)
    }
    const onDrop = (e: DragEvent) => {
      if (!hasFiles(e.dataTransfer)) return
      e.preventDefault()
      setDragActive(false)
      const files = Array.from(e.dataTransfer?.files ?? [])
      const imageFile = files.find((f) => f.type.startsWith('image/'))
      if (!imageFile) {
        toast.error(t('web.sessions.terminal.uploadInvalidTypeToast'), {
          description: files[0]?.name,
        })
        return
      }
      void uploadFile(imageFile)
    }

    // Paste at capture phase: xterm's own listener lives on its
    // internal helper textarea and runs at the target. By taking
    // the event in capture we can decide before xterm whether the
    // payload is an image (we handle it) or text (we step aside).
    el.addEventListener('paste', onPaste, true)
    el.addEventListener('dragenter', onDragEnter)
    el.addEventListener('dragover', onDragOver)
    el.addEventListener('dragleave', onDragLeave)
    el.addEventListener('drop', onDrop)
    return () => {
      el.removeEventListener('paste', onPaste, true)
      el.removeEventListener('dragenter', onDragEnter)
      el.removeEventListener('dragover', onDragOver)
      el.removeEventListener('dragleave', onDragLeave)
      el.removeEventListener('drop', onDrop)
    }
  }, [uploadFile, t])

  // Refresh xterm theme when the site theme changes.
  useEffect(() => {
    const term = xtermRef.current
    if (!term) return
    term.options.theme = buildTheme(themeApplied)
    fitRef.current?.fit()
  }, [themeApplied])

  // While attachments are staged, Esc clears them instead of reaching the
  // CLI. Capture-phase window listener wins before xterm's own key handling.
  useEffect(() => {
    if (pendingAttachments.length === 0) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return
      // Only swallow Esc when focus is inside the terminal pane. Otherwise an
      // open dialog (Radix closes on a document bubble-phase Esc) would be
      // robbed of its Escape and the staged tray cleared unexpectedly.
      const root = rootRef.current
      if (root && !root.contains(e.target as Node)) return
      e.preventDefault()
      e.stopPropagation()
      setPendingAttachments([])
    }
    window.addEventListener('keydown', onKey, true)
    return () => window.removeEventListener('keydown', onKey, true)
  }, [pendingAttachments.length])

  return (
    <div ref={rootRef} className="h-full w-full bg-background relative overflow-hidden">
      {/* `contain: layout` + `overflow-hidden` isolate xterm's inner
          viewport from the surrounding flex/scroll layout: a line
          wider than the pane can't escape up to <main>'s scrollbar
          (which would re-measure the pane and re-run fit() — the
          jitter feedback loop). We previously used `absolute inset-0`
          for the same goal, but on WebKit ResizeObserver fires late
          on absolute-positioned elements inside `flex-1 min-h-0`,
          leaving fit() reading a stale size after layout shifts.
          Staying in-flow with containment gives us the same isolation
          and reliable RO timing across Safari/Chrome. */}
      <div
        ref={containerRef}
        className={`h-full w-full p-3 overflow-hidden${IS_IOS ? ' terminal-ios' : ''}`}
        style={{ contain: 'layout paint' }}
      />
      {dragActive && (
        <div className="pointer-events-none absolute inset-2 rounded-md border-2 border-dashed border-accent/70 bg-accent/10 flex items-center justify-center">
          <div className="text-[12px] font-mono text-accent">
            {t('web.sessions.terminal.dropToAttach')}
          </div>
        </div>
      )}
      <AttachmentTray
        items={pendingAttachments}
        onRemove={removeAttachment}
        onInsert={insertAttachments}
        onClear={clearAttachments}
      />
    </div>
  )
})
