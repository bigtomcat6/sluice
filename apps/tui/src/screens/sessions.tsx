// Sessions screen. projectSessions is the pure projection; Sessions renders it.
// The view only ever searches the bounded loaded list and states the total and
// undisplayed count explicitly. Narrow layouts hide the secondary idle/inflight
// columns but keep session, target and last-result distinct.
import type { ConnectionState } from "../state/store"
import { clip, pad, sanitize, shortHash } from "../display"

export interface SessionsInput {
  state: ConnectionState
  width: number
  query: string
  selected: number
  height: number
}

export interface SessionsProjection {
  lines: string[]
  loaded: number
  total: number | null
  undisplayed: number | null
  maxOffset: number
}

function clamp(value: number, min: number, max: number): number {
  return Math.min(Math.max(value, min), max)
}

// cell sanitizes then bounds one column to its own width, so a long target can
// never push LAST off the row and can never carry terminal control into the
// frame. The ellipsis keeps the leading identity cue visible.
function cell(value: string, width: number): string {
  return pad(clip(sanitize(value), width), width)
}

export function projectSessions(input: SessionsInput): SessionsProjection {
  const { state, width, selected, height } = input
  const query = input.query.trim().toLowerCase()
  const snapshot = state.snapshot
  const sessions = snapshot?.sessions ?? []
  const loaded = sessions.length
  const total = snapshot?.counts.sessions_total ?? null
  const undisplayed = total === null ? null : Math.max(0, total - loaded)

  const lines: string[] = []
  lines.push(
    `Sessions | loaded ${loaded} of ${total === null ? "N/A" : total} (undisplayed ${undisplayed === null ? "N/A" : undisplayed})`,
  )
  if (snapshot === null) {
    lines.push("No snapshot yet.")
    return { lines, loaded, total, undisplayed, maxOffset: 0 }
  }
  if (snapshot.data_state === "unavailable") {
    lines.push("Data: unavailable (local records could not be read)")
  }
  if (query !== "") {
    lines.push(`Filter: "${sanitize(input.query)}"`)
  }

  const filtered =
    query === ""
      ? sessions
      : sessions.filter(
          (session) =>
            shortHash(session.session_hash).toLowerCase().includes(query) ||
            session.session_hash.toLowerCase().includes(query) ||
             sanitize(session.endpoint).toLowerCase().includes(query) ||
             sanitize(session.provider).toLowerCase().includes(query),
        )

  if (filtered.length === 0) {
    lines.push(sessions.length === 0 ? "No sessions retained." : "No loaded session matches the filter.")
    return { lines, loaded, total, undisplayed, maxOffset: 0 }
  }

  const wide = width >= 100
  const sessionW = 16
   const idleW = 0
  const inflightW = wide ? 10 : 0
  const endpointW = 16
  // Reserve the last-result column first, then give the remaining cells to the
  // target so both target and LAST stay independently bounded.
  const targetW = wide
    ? Math.max(16, Math.min(28, width - sessionW - endpointW - idleW - inflightW - 12))
    : Math.max(16, Math.min(32, width - sessionW - endpointW - 24))
  const lastW = Math.max(8, width - sessionW - targetW - endpointW - idleW - inflightW)
  lines.push(
    wide
       ? `${pad("SESSION", sessionW)}${pad("PROVIDER", targetW)}${pad("ENDPOINT", endpointW)}${pad("INFLIGHT", inflightW)}${pad("ACTIVITY", lastW)}`
       : `${pad("SESSION", sessionW)}${pad("PROVIDER", targetW)}${pad("ENDPOINT", endpointW)}${pad("ACTIVITY", lastW)}`,
  )

  const rows = Math.max(1, height - lines.length - 2)
  const maxOffset = Math.max(0, filtered.length - rows)
  const start = clamp(selected, 0, maxOffset)
  const visible = filtered.slice(start, start + rows)
  for (const session of visible) {
     const last = session.last_activity_at
     const endpoint = session.endpoint
    if (wide) {
      lines.push(
         `${cell(shortHash(session.session_hash), sessionW)}${cell(session.provider, targetW)}${cell(endpoint, endpointW)}${cell(String(session.inflight_requests), inflightW)}${cell(last, lastW)}`,
      )
    } else {
      lines.push(
         `${cell(shortHash(session.session_hash), sessionW)}${cell(session.provider, targetW)}${cell(endpoint, endpointW)}${cell(last, lastW)}`,
      )
    }
  }

  const selectedSession = filtered[start] ?? filtered[0]
   lines.push(`Detail: created ${sanitize(selectedSession.created_at)} | activity ${sanitize(selectedSession.last_activity_at)}`)
   lines.push(`Endpoint: ${sanitize(selectedSession.endpoint)} | provider ${sanitize(selectedSession.provider)} (stored binding)`)
  return { lines, loaded, total, undisplayed, maxOffset }
}

export function Sessions(props: { state: ConnectionState; width: number; height: number; query: string; selected: number }) {
  const projection = () =>
    projectSessions({
      state: props.state,
      width: props.width,
      height: props.height,
      query: props.query,
      selected: props.selected,
    })
  return (
    <>
      {projection().lines.map((line) => (
        <text>{clip(line, props.width)}</text>
      ))}
    </>
  )
}
