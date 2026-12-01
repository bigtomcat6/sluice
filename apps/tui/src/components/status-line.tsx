// Top status line. projectConnection is the pure projection; StatusLine is the
// real OpenTUI component that consumes it. Text is always present, colour is
// only an accent, so the state survives a monochrome terminal.
import type { ConnectionState } from "../state/store"
import type { Screen } from "../keymap"
import { clip, formatTimestamp, sanitize } from "../display"
import { checkCoreBuild } from "../api/decode"
import { CORE_BUILD } from "../build-info"

export interface ConnectionView {
  label: string
  detail: string
}

const SCREEN_LABEL: Record<Screen, string> = {
  overview: "Overview",
  sessions: "Sessions",
  settings: "Settings",
  providers: "Providers",
  models: "Models",
}

// projectConnection maps the T13 lifecycle to a short text label and a
// content-free detail. A retained snapshot keeps its timestamp when stale,
// disconnected or reconnecting.
export function projectConnection(state: ConnectionState): ConnectionView {
  const label = state.phase === "connected" && state.stale ? "Stale" : phaseLabel(state)
  const parts: string[] = []
  if (state.startHint !== null) parts.push(`start ${sanitize(state.startHint)}`)
  if (state.snapshot !== null) {
    parts.push(`snapshot ${formatTimestamp(state.snapshot.generated_at)}`)
  } else {
    parts.push("no snapshot yet")
  }
  if (state.stale) parts.push("retained")
  if (state.error !== null) parts.push(`error ${sanitize(state.error)}`)
  const detail = parts.join(" | ")
  return { label, detail }
}

function phaseLabel(state: ConnectionState): string {
  switch (state.phase) {
    case "connecting":
      return "Connecting"
    case "connected":
      return "Connected"
    case "reconnecting":
      return "Reconnecting"
    case "disconnected":
      return "Disconnected"
    case "authentication_required":
      return "Authentication required"
    case "incompatible":
      return "Incompatible"
  }
}

export function statusColor(state: ConnectionState): string {
  if (state.phase === "connected" && !state.stale) return "#66cc66"
  if (state.phase === "authentication_required" || state.phase === "incompatible") return "#cc6666"
  return "#cccc66"
}

export interface StatusLineProps {
  state: ConnectionState
  screen: Screen
  width: number
}

export function StatusLine(props: StatusLineProps) {
  const view = () => projectConnection(props.state)
  const head = () => {
    const status = props.state.snapshot?.status
    // Transport connectivity is not admission. Keep these observations fixed,
    // ahead of optional branding, without inferring that degraded means stopped.
    const warning = status && (status.telemetry_degraded || !status.ready)
      ? `${status.telemetry_degraded ? "degraded; " : ""}admission:${status.ready ? "yes" : "no"} | ` : ""
    return clip(sanitize(warning
      ? `${SCREEN_LABEL[props.screen]} | ${warning}Connection: ${view().label}`
      : `router-tui | ${SCREEN_LABEL[props.screen]} | Connection: ${view().label}`), props.width)
  }
  const detail = () => clip(sanitize(`${globalStatusLine(props.state)} | ${view().detail}`), props.width)
  return (
    <>
      <text fg={statusColor(props.state)}>{head()}</text>
      <text>{detail()}</text>
    </>
  )
}

// Required warnings precede timestamps and survive body scrolling/clipping.
export function globalStatusLine(state: ConnectionState): string {
  if (state.phase === "incompatible") return "incompatible: 使用同发行版 CLI/TUI/Core"
  const snapshot = state.snapshot
  if (snapshot === null) return "source unavailable; no snapshot (Core state uncertain)"
  let identity: string
  try { identity = checkCoreBuild(snapshot.core_build, CORE_BUILD) }
  catch { return "incompatible: 使用同发行版 CLI/TUI/Core" }
  const stale = state.stale || state.phase !== "connected" ? "stale " : ""
  return `${stale}loaded TOML; data ${snapshot.data_state === "unavailable" ? "N/A" : "ready"}; ${identity}`
}

export { SCREEN_LABEL }
