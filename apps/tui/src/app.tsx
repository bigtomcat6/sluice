// Product TUI shell. Projections/keymap own display and normal key routing;
// this view owns selection confirmation and the connection controller owns IO.
// The app never starts/stops Core or reads a database/credential
// store. Its sole write is an explicitly confirmed account selection. It supports a
// content-free ROUTER_TUI_SELFTEST=1 mode that renders one real product frame,
// reports native/render facts to stderr, then destroys the renderer and exits.
import { createSignal, onCleanup, onMount } from "solid-js"
import { onResize, render, useKeyboard, useRenderer } from "@opentui/solid"
import { createCliRenderer, resolveRenderLib, type KeyEvent } from "@opentui/core"
import { createConnectionController, type ConnectionController } from "./state/connection"
import { applySnapshot, emptyState, type ConnectionState } from "./state/store"
import { inspectSelection, openSelection, selectionPrompt, type PendingSelection } from "./state/selection-flow"
import { routeKey, type KeyAction, type Screen } from "./keymap"
import { StatusLine } from "./components/status-line"
import { Overview, overviewRows, projectOverview, type AccountChoice } from "./screens/overview"
import { Sessions, projectSessions } from "./screens/sessions"
import { Settings, projectSettings } from "./screens/settings"
import { Providers, projectProviders } from "./screens/providers"
import { Models, projectModels } from "./screens/models"
import { clip, sanitize } from "./display"
import type { Snapshot } from "./api/schema"
import type { SelectionReceipt } from "./api/client"
import { createCursorRenderer } from "./cursor-lease"
import { CORE_BUILD } from "./build-info"

// A first Ctrl+C arms an explicit confirmation; a second press inside this
// window force-tears down only the TUI. The window is short and resets.
export const CTRL_C_WINDOW_MS = 1500

// DEFAULT_CONTROL_URL is the Core default control listener (architecture A19).
// The TUI must target the same loopback port Core serves by default so an
// operator can omit ROUTER_CONTROL_URL with default ports.
export const DEFAULT_CONTROL_URL = "http://127.0.0.1:8788"
const SCREENS: Screen[] = ["overview", "sessions", "settings", "providers", "models"]

// resolveControlUrl applies the explicit ROUTER_CONTROL_URL override and falls
// back to the Core default when it is absent.
export function resolveControlUrl(env: Record<string, string | undefined> = {}): string {
  return env.ROUTER_CONTROL_URL ?? DEFAULT_CONTROL_URL
}

// The control client surface the views consume. The production adapter wraps
// the T13 controller; tests pass a synthetic source. There is no start/stop
// Core method by design.
export interface AppSource {
  state(): ConnectionState
  subscribe(listener: (state: ConnectionState) => void): () => void
  refresh(): void
  disconnect(): void
  selectAccount?(endpoint: string, accountId: string, signal: AbortSignal): Promise<SelectionReceipt>
}

export type QuitReason = "quit" | "ctrl_c_forced"

export interface AppProps {
  source: AppSource
  onQuit?: (reason: QuitReason) => void
  ctrlCWindowMs?: number
  selectionTimeoutMs?: number
}

// keyToken canonicalises an OpenTUI key event for routeKey. Printable keys keep
// their own token so search input works; Tab carries Shift explicitly.
export function keyToken(event: KeyEvent): string {
  if (event.ctrl) return `ctrl+${event.name}`
  if (event.shift && event.name === "tab") return "shift+tab"
  if (event.name === "space") return " "
  return event.name
}

function helpLine(screen: Screen, inputFocused: boolean, interruptArmed: boolean): string {
  if (interruptArmed) return "confirm: press Ctrl+C again to force TUI exit (Core keeps running)"
  if (inputFocused) return "keys: type to filter | Esc exit search | Backspace delete"
  if (screen === "sessions") return "keys: 1/2/3/4/5 | Tab search | up/down | r refresh | q quit"
  if (screen === "overview") return "keys: 1/2/3/4/5 | Tab next | arrows select/scroll | Enter switch | r refresh | q quit"
  return "keys: 1/2/3/4/5 | Tab next | up/down | r refresh | q quit"
}

function emptyOffsets(): Record<Screen, number> {
  return { overview: 0, sessions: 0, settings: 0, providers: 0, models: 0 }
}

export function App(props: AppProps) {
  const renderer = useRenderer()
  const [state, setState] = createSignal<ConnectionState>(props.source.state())
  const [screen, setScreen] = createSignal<Screen>("overview")
  const [inputFocused, setInputFocused] = createSignal(false)
  const [query, setQuery] = createSignal("")
  const [offsets, setOffsets] = createSignal<Record<Screen, number>>(emptyOffsets())
  const [interruptArmed, setInterruptArmed] = createSignal(false)
  const [size, setSize] = createSignal({ width: renderer.width, height: renderer.height })
  const [focusedAccount, setFocusedAccount] = createSignal<AccountChoice>()
  const [pending, setPending] = createSignal<PendingSelection | null>(null)
  const [selectionMessage, setSelectionMessage] = createSignal("")
  const mouseEnabled = process.env.ROUTER_TUI_MOUSE !== "0"
  let armTimer: ReturnType<typeof setTimeout> | null = null
  let selectionTimer: ReturnType<typeof setTimeout> | null = null
  let selectionAborter: AbortController | null = null

  const clearSelection = () => {
    if (selectionTimer !== null) clearTimeout(selectionTimer)
    selectionTimer = null
    selectionAborter?.abort()
    selectionAborter = null
    setPending(null)
  }
  const selectionChanged = () => {
    clearSelection()
    setSelectionMessage("选择已变化，请重新选择账号")
  }
  const inspectPendingSelection = (next: ConnectionState) => {
    const p = pending()
    const result = inspectSelection(p, next)
    if (result === "changed") { selectionChanged(); return }
    if (result !== "completed" || !p) return
    clearSelection()
    setSelectionMessage(`切换完成 ${sanitize(p.endpoint)}：${sanitize(p.accountId)}`)
  }

  onMount(() => {
    renderer.useMouse = mouseEnabled
    const unsubscribe = props.source.subscribe((next) => { setState(next); inspectPendingSelection(next) })
    onCleanup(unsubscribe)
  })
  // Neither confirmation/POST waits nor interrupt timers may outlive the view.
  onCleanup(() => {
    clearSelection()
    if (armTimer !== null) {
      clearTimeout(armTimer)
      armTimer = null
    }
  })
  onResize((width, height) => setSize({ width, height }))

  const clearArmTimer = () => {
    if (armTimer !== null) {
      clearTimeout(armTimer)
      armTimer = null
    }
  }

  // Normal quit destroys the renderer (restoring the terminal) and disconnects
  // the read-only client; it never signals Core. With an onQuit handler the
  // handler owns teardown (the production shutdown does disconnect + destroy).
  const finish = (reason: QuitReason) => {
    clearSelection()
    clearArmTimer()
    setInterruptArmed(false)
    if (props.onQuit !== undefined) {
      props.onQuit(reason)
      return
    }
    try {
      props.source.disconnect()
    } catch {
      // A read-only disconnect must never throw out of the UI.
    }
    renderer.destroy()
    if (reason === "ctrl_c_forced") process.exit(130)
  }

  // Ctrl+C never tears down on the first press: it arms a visible confirmation
  // and expires after the window. Only a second press inside the window forces
  // a TUI-only exit.
  const interrupt = () => {
    if (interruptArmed()) {
      finish("ctrl_c_forced")
      return
    }
    setInterruptArmed(true)
    clearArmTimer()
    armTimer = setTimeout(() => {
      armTimer = null
      setInterruptArmed(false)
    }, props.ctrlCWindowMs ?? CTRL_C_WINDOW_MS)
  }

  const columns = () => size().width
  const rows = () => size().height
  const resizeNeeded = () => columns() < 80 || rows() < 24
  const bodyHeight = () => Math.max(0, rows() - (resizeNeeded() ? 4 : 3))

  // The scroll offset is per screen and clamped against the current body so a
  // stale offset can never make scrolling appear stuck.
  const maxOffset = () => {
    const width = columns()
    const height = bodyHeight()
    const current = state()
    if (screen() === "overview") {
      return Math.max(0, projectOverview({ state: current, width }).length - height)
    }
    if (screen() === "settings") {
      return Math.max(0, projectSettings(current, width).length - height)
    }
    if (screen() === "providers") return Math.max(0, projectProviders(current, width).length - height)
    if (screen() === "models") return Math.max(0, projectModels(current, width).length - height)
    return projectSessions({ state: current, width, query: query(), selected: 0, height }).maxOffset
  }

  const currentOffset = () => Math.min(offsets()[screen()], maxOffset())

  const scroll = (delta: number) => {
    const target = Math.min(Math.max(currentOffset() + delta, 0), maxOffset())
    const active = screen()
    setOffsets((previous) => ({ ...previous, [active]: target }))
  }

  const resetSessionsOffset = () => {
    setOffsets((previous) => ({ ...previous, sessions: 0 }))
  }

  const accountRows = () => overviewRows({ state: state(), width: columns() }).flatMap((row, index) => row.choice ? [{ choice: row.choice, index }] : [])
  const focused = () => {
    const rows = accountRows(), selected = focusedAccount()
    return rows.find(row => row.choice.endpoint === selected?.endpoint && row.choice.accountId === selected?.accountId)?.choice ?? rows[0]?.choice
  }
  const moveAccount = (delta: number) => {
    scroll(delta)
    const rows = accountRows(), selected = focused()
    const index = rows.findIndex(row => row.choice.endpoint === selected?.endpoint && row.choice.accountId === selected?.accountId)
    const target = rows[Math.min(Math.max(index + delta, 0), rows.length - 1)]
    if (!target || !selected || target.choice.endpoint === selected.endpoint && target.choice.accountId === selected.accountId) return
    setFocusedAccount(target.choice)
    const offset = currentOffset()
    if (target.index < offset || target.index >= offset + bodyHeight()) {
      setOffsets(previous => ({ ...previous, overview: Math.max(0, target.index - bodyHeight() + 1) }))
    }
  }
  // Mouse rows and keyboard Enter dispatch this exact same selection action.
  const selectAccount = (choice: AccountChoice) => {
    if (pending()) return
    setFocusedAccount(choice)
    setSelectionMessage("")
    setPending(openSelection(state(), choice, pending(), !!props.source.selectAccount))
  }
  const confirmSelection = () => {
    // Recheck at the POST boundary, not only when the confirmation was rendered.
    inspectPendingSelection(props.source.state())
    const p = pending()
    if (!p || p.phase !== "confirm" || !props.source.selectAccount) return
    const submitting: PendingSelection = { ...p, phase: "submitting" }
    setPending(submitting)
    const aborter = new AbortController()
    selectionAborter = aborter
    selectionTimer = setTimeout(() => {
      clearSelection()
      setSelectionMessage("切换未确认，请刷新快照后重新选择（不会自动重试）")
    }, props.selectionTimeoutMs ?? 5000)
    void props.source.selectAccount(p.endpoint, p.accountId, aborter.signal).then(receipt => {
      if (pending() !== submitting) return
      setPending({ ...p, phase: "waiting", receiptGeneration: receipt.generation })
      inspectPendingSelection(state())
    }, () => {
      if (pending() !== submitting) return
      clearSelection()
      setSelectionMessage("切换失败，请刷新或重新选择（不会自动重试）")
    })
  }
  const selectionLine = () => {
    const p = pending()
    if (!p) return selectionMessage()
    return selectionPrompt(p)
  }

  const applyAction = (action: KeyAction, event: KeyEvent) => {
    switch (action) {
      case "quit_tui":
        finish("quit")
        return
      case "interrupt":
        interrupt()
        return
      case "screen_overview":
        setScreen("overview")
        setInputFocused(false)
        return
      case "screen_sessions":
        setScreen("sessions")
        setInputFocused(false)
        return
      case "screen_settings":
        setScreen("settings")
        setInputFocused(false)
        return
      case "screen_providers":
        setScreen("providers")
        setInputFocused(false)
        return
      case "screen_models":
        setScreen("models")
        setInputFocused(false)
        return
      case "focus_next":
        if (screen() === "sessions" && !inputFocused()) setInputFocused(true)
        else {
          setScreen(SCREENS[(SCREENS.indexOf(screen()) + 1) % SCREENS.length])
          setInputFocused(false)
        }
        return
      case "focus_prev":
        if (inputFocused()) setInputFocused(false)
        else {
          const previous = SCREENS[(SCREENS.indexOf(screen()) + SCREENS.length - 1) % SCREENS.length]
          setScreen(previous)
          setInputFocused(previous === "sessions")
        }
        return
      case "scroll_up":
        if (screen() === "overview") moveAccount(-1)
        else scroll(-1)
        return
      case "scroll_down":
        if (screen() === "overview") moveAccount(1)
        else scroll(1)
        return
      case "select_account": {
        const choice = focused()
        if (choice) selectAccount(choice)
        return
      }
      case "search_open":
        setQuery("")
        setInputFocused(true)
        resetSessionsOffset()
        return
      case "search_close":
        setInputFocused(false)
        setQuery("")
        resetSessionsOffset()
        return
      case "refresh":
        props.source.refresh()
        return
      case "insert_text":
        setQuery((value) => value + (event.sequence ?? ""))
        resetSessionsOffset()
        return
      case "delete_text":
        setQuery((value) => value.slice(0, -1))
        resetSessionsOffset()
        return
      case "ignore":
        return
    }
  }

  useKeyboard((event) => {
    const token = keyToken(event)
    if (pending() && token === "return") {
      confirmSelection()
      return
    }
    if (pending() && token === "escape") {
      if (pending()?.phase !== "confirm") return // a submitted mutation cannot be cancelled
      clearSelection()
      setSelectionMessage("")
      return
    }
    applyAction(routeKey({ screen: screen(), inputFocused: inputFocused() }, keyToken(event)), event)
  })

  return (
    <box flexDirection="column" width="100%" height="100%">
      <StatusLine state={state()} screen={screen()} width={columns()} />
      {resizeNeeded() ? <text>{clip(`Compact ${columns()}x${rows()} (80x24 recommended); arrows scroll`, columns())}</text> : null}
      <box flexDirection="column" height={bodyHeight()} flexShrink={0}>
      {screen() === "overview" ? (
        <Overview state={state()} width={columns()} height={bodyHeight()} offset={currentOffset()}
          focused={focused()} onSelect={selectAccount} mouseEnabled={mouseEnabled} />
      ) : null}
      {screen() === "sessions" ? (
        <Sessions
          state={state()}
          width={columns()}
          height={bodyHeight()}
          query={query()}
          selected={currentOffset()}
        />
      ) : null}
      {screen() === "settings" ? (
        <Settings state={state()} width={columns()} height={bodyHeight()} offset={currentOffset()} />
      ) : null}
      {screen() === "providers" ? <Providers state={state()} width={columns()} height={bodyHeight()} offset={currentOffset()} /> : null}
      {screen() === "models" ? <Models state={state()} width={columns()} height={bodyHeight()} offset={currentOffset()} /> : null}
      </box>
      <text>{clip(interruptArmed() ? helpLine(screen(), inputFocused(), true) : selectionLine() || helpLine(screen(), inputFocused(), false), columns())}</text>
    </box>
  )
}

// createTuiShutdown is the production teardown: idempotent disconnect + destroy,
// with an injected exit seam so the two-step Ctrl+C force-exit is testable and
// can never run twice. It never touches Core.
export type TuiShutdown = ((reason?: QuitReason) => Promise<void>) & { readonly started: boolean }

export function createTuiShutdown(
  source: AppSource,
  destroy: () => void | Promise<void>,
  exit: (code: number) => void = (code) => process.exit(code),
): TuiShutdown {
  let done: Promise<void> | undefined
  const shutdown = (reason: QuitReason = "quit") => {
    if (done) return done
    let resolve!: () => void
    let reject!: (error: unknown) => void
    done = new Promise<void>((yes, no) => { resolve = yes; reject = no })
    try {
      source.disconnect()
    } catch {
      // ignore disconnect failures during shutdown
    }
    try {
      Promise.resolve(destroy()).then(() => {
        if (reason === "ctrl_c_forced") exit(130)
      }).then(resolve, reject)
    } catch (error) { reject(error) }
    return done
  }
  // Setup must not mount after a signal already requested this same shutdown.
  return Object.defineProperty(shutdown, "started", { get: () => done !== undefined }) as TuiShutdown
}

export function reportTuiFailure(): void {
  process.exitCode = 1
  process.stderr.write("router-tui: terminal lifecycle failed\n")
}

// Signals and keyboard quit share the same shutdown promise and error policy.
export function installTuiSignals(
  shutdown: (reason?: QuitReason) => Promise<void>,
  report: () => void = reportTuiFailure,
  platform: NodeJS.Platform = process.platform,
  events: {
    on(signal: NodeJS.Signals, handler: () => void): unknown
    off(signal: NodeJS.Signals, handler: () => void): unknown
  } = process,
): () => void {
  // Preserve @opentui/core 0.5.11 defaults; SIGBREAK is Windows-only.
  const defaults: NodeJS.Signals[] = ["SIGINT", "SIGTERM", "SIGQUIT", "SIGABRT", "SIGHUP", "SIGPIPE", "SIGBREAK", "SIGBUS"]
  const signals = defaults.filter(signal => signal !== "SIGBREAK" || platform === "win32")
  const remove = () => {
    for (const signal of signals) events.off(signal, handler)
  }
  const handler = () => {
    // Keep duplicate signals handled while native teardown/restore is pending.
    void shutdown("quit").then(remove, () => { remove(); report() })
  }
  try {
    for (const signal of signals) events.on(signal, handler)
  } catch (error) {
    remove()
    throw error // never silently skip an unsupported/failed registration
  }
  return remove
}

// controllerSource adapts the T13 controller to the view's AppSource. refresh
// is a read-only reconnect: disconnect + start, which retains the last snapshot.
export function controllerSource(controller: ConnectionController): AppSource {
  return {
    state: () => controller.state(),
    subscribe: (listener) => controller.subscribe(listener),
    refresh: () => {
      controller.disconnect()
      controller.start()
    },
    disconnect: () => controller.disconnect(),
    selectAccount: (endpoint, accountId, signal) => controller.selectAccount(endpoint, accountId, signal),
  }
}

// ControlWaitReason is the stable, content-free reason a wait ended in failure.
export type ControlWaitReason = "authentication_required" | "incompatible" | "timeout"

// ControlWaitError carries only a stable phase name; it never contains the
// token, control URL, filesystem path or raw snapshot body.
export class ControlWaitError extends Error {
  readonly reason: ControlWaitReason
  constructor(reason: ControlWaitReason) {
    super(`control connection did not become ready: ${reason}`)
    this.name = "ControlWaitError"
    this.reason = reason
  }
}

// waitForConnected resolves once the read-only source reports a connected phase
// with a real snapshot. It rejects on an explicit authentication_required or
// incompatible phase, or after the bounded timeout. It always unsubscribes
// exactly once, including when subscribe emits synchronously.
export function waitForConnected(source: AppSource, timeoutMs: number): Promise<ConnectionState> {
  return new Promise<ConnectionState>((resolve, reject) => {
    let settled = false
    let timer: ReturnType<typeof setTimeout> | null = null
    let unsubscribe: () => void = () => {}

    const settle = (action: () => void) => {
      if (settled) return
      settled = true
      if (timer !== null) {
        clearTimeout(timer)
        timer = null
      }
      unsubscribe()
      action()
    }

    const inspect = (state: ConnectionState) => {
      if (state.phase === "connected" && state.snapshot !== null) {
        settle(() => resolve(state))
        return
      }
      if (state.phase === "authentication_required" || state.phase === "incompatible") {
        const reason: ControlWaitReason = state.phase
        settle(() => reject(new ControlWaitError(reason)))
      }
    }

    unsubscribe = source.subscribe(inspect)
    if (settled) {
      // subscribe emitted synchronously before the real unsubscribe existed, so
      // release the subscription now. settle already ran with the no-op default.
      unsubscribe()
      return
    }
    timer = setTimeout(() => settle(() => reject(new ControlWaitError("timeout"))), timeoutMs)
  })
}

// ControlSelftestReport is the entire content-free control self-test payload.
export interface ControlSelftestReport {
  connected: true
  phase: "connected"
  api_version: number
  data_state: string
}

// Bounded control self-test timeout policy. An absent, non-integer, non-finite,
// zero or negative value falls back to the default; a finite positive integer is
// clamped to the explicit maximum, so the wait can never become unbounded.
export const DEFAULT_CONTROL_SELFTEST_TIMEOUT_MS = 5000
export const MAX_CONTROL_SELFTEST_TIMEOUT_MS = 60000

export function resolveControlSelftestTimeout(raw: string | undefined): number {
  if (raw === undefined || !/^[0-9]+$/.test(raw)) return DEFAULT_CONTROL_SELFTEST_TIMEOUT_MS
  const value = Number(raw)
  if (!Number.isFinite(value) || value <= 0) return DEFAULT_CONTROL_SELFTEST_TIMEOUT_MS
  return Math.min(value, MAX_CONTROL_SELFTEST_TIMEOUT_MS)
}

// runControlSelftest waits for a real connection and reduces it to the four
// approved fields. It emits nothing itself; the caller owns start/disconnect.
export async function runControlSelftest(
  source: AppSource,
  timeoutMs: number,
): Promise<ControlSelftestReport> {
  const state = await waitForConnected(source, timeoutMs)
  const snapshot = state.snapshot
  if (snapshot === null) throw new Error("control is not connected")
  return {
    connected: true,
    phase: "connected",
    api_version: snapshot.api_version,
    data_state: snapshot.data_state,
  }
}

// emitControlSelftest writes the one machine-readable line to fd 2 because the
// TUI owns the screen. The writer seam exists only for tests.
export function emitControlSelftest(
  report: ControlSelftestReport,
  write: (line: string) => void = (line) => process.stderr.write(line),
): void {
  write(`ROUTER_TUI_CONTROL_SELFTEST ${JSON.stringify(report)}\n`)
}

// A fixed, synthetic connected state for the selftest. It contains no real
// configuration, credential or request content.
export function syntheticSource(): AppSource {
  const snapshot: Snapshot = {
    core_build: { ...CORE_BUILD },
    api_version: 2,
    providers: [{id:"synthetic",name:"Synthetic Provider",api:"openai-compatible",credential_source:"env",models:[{id:"synthetic/model",context_limit:32,output_limit:16}]}],
    endpoints: [{id:"synthetic",path_prefix:"/synthetic",default:"synthetic",context_limit:32,output_limit:16,upstreams:[{provider:"synthetic",model:"synthetic/model"}]}],
    selections: [{endpoint:"synthetic",current:"synthetic",default:"synthetic",generation:"1",selected_at:"2026-09-21T00:00:00Z",reset_from:null,finishing_sessions:{}}],
    server_epoch: "00000000-0000-4000-8000-000000000000",
    sequence: "0",
    generated_at: "2026-09-21T00:00:00Z",
    config_revision: "a".repeat(64),
    data_state: "ready",
    status: {
      ready: true,
      telemetry_degraded: false,
      inflight_requests: 0,
    },
    settings: {
      config_path: "/selftest/config.toml",
      data_addr: "127.0.0.1:8181",
      control_addr: "127.0.0.1:8182",
    },
    sessions: [],
    recent_requests: [],
    counts: { sessions_total: 0, requests_retained_total: 0 },
    usage_today_utc: {
      day: "2026-09-21",
      coverage: "retained_records",
      providers: [],
    },
    truncated: { sessions: false, requests: false },
  }
  const state = applySnapshot(emptyState(), snapshot, 0)
  return {
    state: () => state,
    subscribe: (listener) => {
      listener(state)
      return () => {}
    },
    refresh: () => {},
    disconnect: () => {},
  }
}

interface NativeReport {
  native_library_loaded: boolean
  native_error?: string
}

function loadNativeLibrary(): NativeReport {
  try {
    const lib = resolveRenderLib()
    if (lib && typeof lib === "object") return { native_library_loaded: true }
    return { native_library_loaded: false, native_error: `unexpected render lib: ${typeof lib}` }
  } catch (error) {
    return { native_library_loaded: false, native_error: String(error) }
  }
}

// emitSelftest writes one machine-readable, content-free line to fd 2 because
// OpenTUI owns the screen/console.
function emitSelftest(phase: string, native: NativeReport, rendered: boolean): void {
  const report = {
    phase,
    app: "router-tui",
    core_build: CORE_BUILD,
    product: true,
    platform: process.platform,
    arch: process.arch,
    bun: process.versions.bun,
    opentui_core: "0.5.11",
    opentui_solid: "0.5.11",
    solid_js: "1.9.15",
    native_library_loaded: native.native_library_loaded,
    rendered,
  }
  process.stderr.write(`ROUTER_TUI_SELFTEST ${JSON.stringify(report)}\n`)
}

export interface SelftestRenderer {
  destroy(): void
  on?(event: string, listener: (event: { error: unknown }) => void): unknown
}

export interface SelftestDeps<R extends SelftestRenderer> {
  createRenderer: (onDestroy: () => void) => Promise<R>
  captureCursor?: () => Promise<() => void>
  mount: (renderer: R, onQuit: (reason: QuitReason) => void) => Promise<void>
  wait: (ms: number) => Promise<void>
  exitMs: number
  emit: (phase: string, rendered: boolean) => void
}

// runSelftest mounts one real product frame, reports, and guarantees the
// renderer is destroyed exactly once even if mounting or reporting throws.
export async function runSelftest<R extends SelftestRenderer>(deps: SelftestDeps<R>): Promise<void> {
  const creation = createCursorRenderer(deps.createRenderer, deps.captureCursor)
  const shutdown = createTuiShutdown(syntheticSource(), async () => (await creation).destroy())
  let removeSignals = () => {}
  let lease: Awaited<typeof creation>
  try {
    removeSignals = installTuiSignals(shutdown)
    lease = await creation
    if (shutdown.started) { await shutdown(); return }
  } catch (error) {
    try { await shutdown() } catch {}
    throw error
  } finally {
    if (shutdown.started) removeSignals()
  }
  const renderer = lease.renderer
  let failed = false
  let primary: unknown
  const failure = (error: unknown) => {
    if (!failed) { failed = true; primary = error }
  }
  const renderFailure = (event: { error: unknown }) => {
    failure(event.error)
    void shutdown().catch(() => {}) // retained rejection is checked below
  }
  renderer.on?.("render:error", renderFailure)
  renderer.on?.("handler:error", renderFailure)
  try {
    deps.emit("native-resolved", false)
    await deps.mount(renderer, reason => { void shutdown(reason).catch(() => {}) })
    await deps.wait(deps.exitMs)
    if (failed) throw primary
    if (!shutdown.started) {
      deps.emit("rendered", true)
    }
  } catch (error) { failure(error) }
  try { await shutdown() } catch (error) { failure(error) }
  removeSignals()
  if (failed) throw primary
}

export async function main(): Promise<void> {
  // Content-free control self-test: build the normal production controller,
  // connect through the authenticated REST-then-SSE path, emit only the four
  // approved fields, and always disconnect. No renderer is created here; native
  // renderer loading stays covered by ROUTER_TUI_SELFTEST=1.
  if (process.env.ROUTER_TUI_CONTROL_SELFTEST === "1") {
    const timeoutMs = resolveControlSelftestTimeout(process.env.ROUTER_TUI_CONTROL_SELFTEST_TIMEOUT_MS)
    const controller = createConnectionController({
      baseUrl: resolveControlUrl(process.env),
      token: process.env.ROUTER_CONTROL_TOKEN ?? "",
    })
    const source = controllerSource(controller)
    let exitCode = 0
    try {
      controller.start()
      const report = await runControlSelftest(source, timeoutMs)
      emitControlSelftest(report)
    } catch {
      // Authentication, incompatibility, timeout and transport failure all exit
      // nonzero without ever emitting a token, URL, path or snapshot body.
      exitCode = 1
    } finally {
      controller.disconnect()
    }
    process.exit(exitCode)
  }

  if (process.env.ROUTER_TUI_SELFTEST === "1") {
    const native = loadNativeLibrary()
    const selftest = runSelftest({
      createRenderer: (onDestroy) => createCliRenderer({ exitOnCtrlC: false, exitSignals: [], onDestroy }),
      mount: (renderer, onQuit) => render(() => <App source={syntheticSource()} onQuit={onQuit} />, renderer),
      wait: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
      exitMs: Number(process.env.ROUTER_TUI_EXIT_MS ?? "400"),
      emit: (phase, rendered) => emitSelftest(phase, native, rendered),
    })
    await selftest
    process.exit(process.exitCode ? 1 : 0)
  }

  const baseUrl = resolveControlUrl(process.env)
  const token = process.env.ROUTER_CONTROL_TOKEN ?? ""
  const controller = createConnectionController({ baseUrl, token })
  const source = controllerSource(controller)
  const creation = createCursorRenderer(onDestroy => createCliRenderer({ exitOnCtrlC: false, exitSignals: [], onDestroy }))
  const teardown = createTuiShutdown(source, async () => (await creation).destroy())
  let removeSignals = () => {}
  let lease: Awaited<typeof creation>
  try {
    removeSignals = installTuiSignals(teardown)
    lease = await creation
    if (teardown.started) { await teardown(); return }
  } catch (error) {
    try { await teardown() } catch {}
    throw error
  } finally {
    if (teardown.started) removeSignals()
  }
  const renderer = lease.renderer
  const onQuit = (reason: QuitReason) => {
    void teardown(reason).then(removeSignals, () => { removeSignals(); reportTuiFailure() })
  }
  const renderFailure = () => {
    // Do not emit renderer errors/stacks, URLs, paths or request content.
    const report = () => { removeSignals(); reportTuiFailure() }
    void teardown().then(report, report)
  }
  renderer.on("render:error", renderFailure)
  renderer.on("handler:error", renderFailure)
  try {
    controller.start()
    await render(() => <App source={source} onQuit={onQuit} />, renderer)
  } catch (error) {
    // An error after the terminal was claimed must still restore it.
    try { await teardown("quit") } catch {} finally { removeSignals() }
    throw error
  }
}
