// Pure read-only connection state. No rendering, no terminal, no OpenTUI.
// Snapshot epoch/sequence ordering lives here so it can be tested without any
// network, timer or DOM seam.
import type { Snapshot } from "../api/schema"

// ConnectionPhase is the explicit read-only control connection lifecycle from
// architecture A18.2. "disconnected" is a user action; "reconnecting" is a
// retryable transport failure. "verifying" waits for fresh native Core facts
// without treating their temporary absence as a protocol/build mismatch.
export type ConnectionPhase =
  | "connecting"
  | "verifying"
  | "connected"
  | "reconnecting"
  | "disconnected"
  | "authentication_required"
  | "incompatible"

// ConnectionState is the entire client-side read-only state. It holds the last
// valid snapshot and its ordering metadata; error/startHint are short safe
// codes, never raw control JSON or a token.
export interface ConnectionState {
  phase: ConnectionPhase
  snapshot: Snapshot | null
  serverEpoch: string | null
  sequence: string | null
  generation: number
  lastSnapshotAt: number | null
  stale: boolean
  error: string | null
  startHint: string | null
}

// CORE_START_COMMAND is the only start hint T13 emits. T13 never starts a
// process; it just tells the operator what to run.
export const CORE_START_COMMAND = "router serve"

// emptyState is the startup state: Connecting with no snapshot.
export function emptyState(): ConnectionState {
  return {
    phase: "connecting",
    snapshot: null,
    serverEpoch: null,
    sequence: null,
    generation: 0,
    lastSnapshotAt: null,
    stale: false,
    error: null,
    startHint: null,
  }
}

// cloneSnapshot builds a fresh, fully independent typed copy of the generated
// DTO. It is used both on ingestion and on every exposure (state()/listeners),
// so a caller can never mutate the controller's stored snapshot.
export function cloneSnapshot(value: Snapshot): Snapshot {
  // The decoder has already selected exact known fields into a plain generated
  // DTO. Native cloning preserves decimal strings/nulls without shared refs.
  const copy = structuredClone(value)
  for (const selection of copy.selections) selection.finishing_sessions = Object.assign(Object.create(null), selection.finishing_sessions)
  return copy
}

// freezeSnapshot deep-freezes a snapshot (and every nested object/array) so the
// stored copy cannot be mutated even by internal mistakes.
function freezeSnapshot(value: Snapshot): Snapshot {
  function freeze(node: unknown): void { if (node === null || typeof node !== "object") return; for (const child of Object.values(node)) freeze(child); Object.freeze(node) }
  freeze(value)
  return value
}

// isNewerSnapshot implements the A17.3 ordering rule: a different server epoch
// always resets tracking; the same epoch only accepts a strictly greater
// sequence. Sequences are arbitrary nonnegative decimal integers, so they are
// compared as BigInt (never as Number).
export function isNewerSnapshot(state: ConnectionState, snapshot: Snapshot): boolean {
  if (state.serverEpoch !== snapshot.server_epoch) return true
  if (state.sequence === null) return true
  return BigInt(snapshot.sequence) > BigInt(state.sequence)
}

// applySnapshot is the pure reducer. A stale/duplicate/older snapshot returns
// the same state object unchanged so callers can detect the rejection by
// identity. The accepted snapshot is cloned and deep-frozen before it becomes
// internal state.
export function applySnapshot(state: ConnectionState, snapshot: Snapshot, now = 0): ConnectionState {
  if (!isNewerSnapshot(state, snapshot)) return state
  return {
    ...state,
    phase: "connected",
    snapshot: freezeSnapshot(cloneSnapshot(snapshot)),
    serverEpoch: snapshot.server_epoch,
    sequence: snapshot.sequence,
    lastSnapshotAt: now,
    stale: false,
    error: null,
    startHint: null,
  }
}
