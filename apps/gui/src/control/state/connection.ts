// Read-only control connection controller. It owns the REST-then-SSE startup
// order, the local connection generation, bounded retry backoff, staleness and
// explicit user disconnect. It injects clock/timer/random/fetch seams so it can
// be tested offline; production defaults are native APIs and no mutable module
// global is used.
import { AuthError, guardResponse, captureCompatibility, fetchSnapshot, postSelection, HttpError, type FetchLike, type SelectionReceipt } from "../api/client"
import { unpinProvider, type PinReceipt } from "../routing-client"
import { ApiVersionError, CompatibilityError, DecodeError, type CoreCompatibilityPolicy } from "../api/decode"
import { SseOverflowError, streamSnapshots } from "../api/events"
import type { CoreBuild, Snapshot } from "../api/schema"
import {
  applySnapshot,
  cloneSnapshot,
  CORE_START_COMMAND,
  emptyState,
  type ConnectionState,
} from "./store"

export type TimerHandle = ReturnType<typeof setTimeout>

// A new snapshot is expected at least once per second; more than 5s without a
// valid new one marks the retained snapshot stale (A18.2).
export const STALE_AFTER_MS = 5000

// Small bounded positive jitter added to each retry delay.
export const RETRY_JITTER_MS = 250

// 1s, 2s, 4s, then the 10s cap.
const RETRY_BASE_MS = [1000, 2000, 4000, 10000] as const

// retryDelay returns the bounded backoff for a 1-based attempt.
export function retryDelay(attempt: number, random: () => number): number {
  const index = Math.min(Math.max(attempt, 1), RETRY_BASE_MS.length) - 1
  const sample = Math.min(Math.max(random(), 0), 0.999999)
  return RETRY_BASE_MS[index] + Math.floor(sample * RETRY_JITTER_MS)
}

// safeErrorCode maps an internal failure to a short stable code. Raw messages,
// control JSON and tokens never cross this boundary.
function safeErrorCode(error: unknown): string {
  if (error instanceof AuthError) return "authentication_required"
  if (error instanceof ApiVersionError) return "incompatible_api"
  if (error instanceof HttpError) return `http_${error.status}`
  if (error instanceof DecodeError) return `decode_${error.reason}`
  if (error instanceof SseOverflowError) return "sse_frame_too_large"
  return "core_unreachable"
}

export interface ConnectionDeps {
  compatibilityPolicy?: () => CoreCompatibilityPolicy | null
  compatibilityGeneration?: () => number

  expectedBuild?: CoreBuild
  baseUrl: string
  token: string
  fetch?: FetchLike
  now?: () => number
  setTimer?: (handler: () => void, ms: number) => TimerHandle
  clearTimer?: (handle: TimerHandle) => void
  random?: () => number
}

export interface ConnectionController {
  state(): ConnectionState
  subscribe(listener: (state: ConnectionState) => void): () => void
  start(): void
  disconnect(): void
  suspend(): void
  resume(): void
  reconnectIfWanted(): void
  compatibilityChanged(): void
  businessFetch: FetchLike
  selectAccount(endpoint: string, accountId: string, signal: AbortSignal): Promise<SelectionReceipt>
  unpinAccount(endpoint: string, signal: AbortSignal): Promise<PinReceipt>
}

// createConnectionController builds one controller. start() is idempotent while
// active; disconnect() always wins and guarantees no reconnect. Every emission
// is an arbitrary synchronous callback boundary, so generation/active are
// rechecked immediately after any emit before a request or stream is opened.
export function createConnectionController(deps: ConnectionDeps): ConnectionController {
  const fetchImpl: FetchLike = deps.fetch ?? (globalThis.fetch as unknown as FetchLike)
  const now = deps.now ?? (() => Date.now())
  const setTimer = deps.setTimer ?? ((handler, ms) => setTimeout(handler, ms))
  const clearTimer = deps.clearTimer ?? ((handle) => clearTimeout(handle))
  const random = deps.random ?? Math.random

  let current = emptyState()
  let generation = 0
  let admittedCompatibilityGeneration: number | undefined
  let admittedPolicyBinding: string | undefined
  let attempt = 0
  let active = false
  let userDisconnected = false
  let suspended = false
  let aborter: AbortController | null = null
  let retryTimer: TimerHandle | null = null
  let staleTimer: TimerHandle | null = null
  const listeners = new Set<(state: ConnectionState) => void>()

  // Every exposure is an independent deep copy, so a listener or caller can
  // never mutate the stored snapshot or the internal ordering metadata.
  const expose = (state: ConnectionState): ConnectionState => ({
    ...state,
    snapshot: state.snapshot === null ? null : cloneSnapshot(state.snapshot),
  })
  const emit = () => {
    for (const listener of listeners) listener(expose(current))
  }
  const patch = (change: Partial<ConnectionState>) => {
    current = { ...current, ...change }
    emit()
  }
  const clearRetry = () => {
    if (retryTimer !== null) {
      clearTimer(retryTimer)
      retryTimer = null
    }
  }
  const clearStale = () => {
    if (staleTimer !== null) {
      clearTimer(staleTimer)
      staleTimer = null
    }
  }
  const clearTimers = () => {
    clearRetry()
    clearStale()
  }

  // A response/event is only usable if its attempt generation is still the
  // current one and the user has not disconnected.
  const isCurrent = (attemptGeneration: number, controller: AbortController) =>
    active && !suspended && !userDisconnected && attemptGeneration === generation && !controller.signal.aborted && deps.compatibilityGeneration?.() === admittedCompatibilityGeneration && JSON.stringify(deps.compatibilityPolicy?.()) === admittedPolicyBinding

  // Staleness is measured from the accepted snapshot, independent of any retry
  // generation. The check runs immediately (so a reconnect can resume tracking
  // from an existing lastSnapshotAt) and then strictly after STALE_AFTER_MS:
  // an already-older snapshot is marked stale at once, an exact-5s age waits
  // 1 ms, otherwise the remaining time plus 1 ms is scheduled.
  const scheduleStale = () => {
    clearStale()
    const check = () => {
      staleTimer = null
      if (!active || current.snapshot === null) return
      const elapsed = now() - (current.lastSnapshotAt ?? now())
      if (elapsed > STALE_AFTER_MS) {
        patch({ stale: true })
        return
      }
      staleTimer = setTimer(check, Math.max(1, STALE_AFTER_MS + 1 - elapsed))
    }
    check()
  }

  const accept = (snapshot: Snapshot) => {
    const next = applySnapshot(current, snapshot, now())
    if (next === current) return
    current = next
    attempt = 0
    scheduleStale()
    emit()
  }

  const scheduleRetry = (attemptGeneration: number) => {
    if (!active || attemptGeneration !== generation) return
    attempt += 1
    const delay = retryDelay(attempt, random)
    clearRetry()
    retryTimer = setTimer(() => {
      retryTimer = null
      if (!active || attemptGeneration !== generation) return
      void run()
    }, delay)
  }

  const handleFailure = (error: unknown, attemptGeneration: number) => {
    if (error instanceof AuthError) {
      clearTimers()
      active = false
      patch({
        phase: "authentication_required",
        error: "authentication_required",
        startHint: null,
        stale: false,
      })
      return
    }
    if (error instanceof CompatibilityError) {
      clearTimers()
      active = false
      if (aborter !== null) aborter.abort()
      patch({ phase: "incompatible", error: error instanceof ApiVersionError ? "incompatible_api" : error.reason, snapshot: null, serverEpoch: null, sequence: null, lastSnapshotAt: null, startHint: null, stale: false })
      return
    }
    const coreUnavailable =
      error instanceof HttpError
        ? error.status >= 500
        : !(error instanceof DecodeError || error instanceof SseOverflowError)
    // `stale` is left to the age timer: a disconnect does not by itself make a
    // snapshot older than the A18.2 threshold.
    patch({
      phase: "reconnecting",
      error: safeErrorCode(error),
      startHint: coreUnavailable ? CORE_START_COMMAND : current.startHint,
    })
    scheduleRetry(attemptGeneration)
  }

  const run = async (): Promise<void> => {
    if (aborter !== null) aborter.abort()
    const attemptGeneration = ++generation
    admittedCompatibilityGeneration = deps.compatibilityGeneration?.()
    admittedPolicyBinding = JSON.stringify(deps.compatibilityPolicy?.())
    const controller = new AbortController()
    aborter = controller
    patch({
      generation: attemptGeneration,
      phase: current.snapshot !== null ? "reconnecting" : "connecting",
    })
    // The connecting emission is an arbitrary callback boundary: a listener may
    // have disconnected/restarted, which makes this generation obsolete.
    if (!isCurrent(attemptGeneration, controller)) return
    try {
      let snapshot: Snapshot
      try {
        snapshot = await fetchSnapshot({
          expectedBuild: deps.expectedBuild,
          compatibilityPolicy: deps.compatibilityPolicy,
          compatibilityGeneration: deps.compatibilityGeneration,
          assertCurrent: () => { if (!isCurrent(attemptGeneration,controller)) throw new CompatibilityError("release_incompatible") },
          baseUrl: deps.baseUrl,
          token: deps.token,
          fetch: fetchImpl,
          signal: controller.signal,
        })
      } catch (error) {
        if (!isCurrent(attemptGeneration, controller)) return
        handleFailure(error, attemptGeneration)
        return
      }
      if (!isCurrent(attemptGeneration, controller)) return
      attempt = 0
      accept(snapshot)
      // Accepting emits too; recheck before opening the SSE stream.
      if (!isCurrent(attemptGeneration, controller)) return
      try {
        await streamSnapshots({
          expectedBuild: deps.expectedBuild,
          compatibilityPolicy: deps.compatibilityPolicy,
          compatibilityGeneration: deps.compatibilityGeneration,
          assertCurrent: () => { if (!isCurrent(attemptGeneration,controller)) throw new CompatibilityError("release_incompatible") },
          baseUrl: deps.baseUrl,
          token: deps.token,
          fetch: fetchImpl,
          signal: controller.signal,
          onSnapshot: (incoming) => {
            if (isCurrent(attemptGeneration, controller)) accept(incoming)
          },
        })
      } catch (error) {
        if (!isCurrent(attemptGeneration, controller)) return
        handleFailure(error, attemptGeneration)
        return
      }
      if (!isCurrent(attemptGeneration, controller)) return
      // The read-only stream ended cleanly; reconnect with backoff.
      patch({ phase: "reconnecting" })
      scheduleRetry(attemptGeneration)
    } finally {
      if (aborter === controller) aborter = null
    }
  }

  const start = () => {
    if (active || suspended) return
    userDisconnected = false
    if (deps.compatibilityPolicy && !deps.compatibilityPolicy()) {
      compatibilityChanged()
      return
    }
    active = true
    clearTimers()
    const startedAtGeneration = generation
    // Ownership of this start: any listener emission may disconnect or
    // disconnect+restart, which invalidates the captured generation.
    const ownsStart = () =>
      active && !userDisconnected && generation === startedAtGeneration
    patch({
      phase: current.snapshot !== null ? "reconnecting" : "connecting",
      error: null,
      startHint: null,
    })
    // The start emission is a callback boundary; a listener may disconnect
    // (or disconnect+restart, advancing the generation). Only the owner of the
    // unchanged generation may open the connection.
    if (!ownsStart()) return
    // A retained snapshot keeps its age: resume the stale deadline from the
    // existing lastSnapshotAt instead of clearing it. This can synchronously
    // emit `stale`, which is another callback boundary.
    if (current.snapshot !== null) scheduleStale()
    // Revalidate after that emission: a listener may have disconnected or
    // restarted. If so, return without patching/fetching/scheduling so the
    // newer generation is never overwritten or aborted.
    if (!ownsStart()) return
    void run()
  }

  const disconnect = () => {
    active = false
    userDisconnected = true
    generation += 1
    clearTimers()
    if (aborter !== null) aborter.abort()
    aborter = null
    patch({ phase: "disconnected", stale: false, error: null, startHint: null, generation })
  }

  // A draining lifecycle pauses HTTP without changing the user's intent.
  const suspend = () => {
    if (suspended) return
    suspended = true
    active = false
    generation++
    clearTimers()
    aborter?.abort(); aborter = null
    patch({phase:"disconnected",generation,stale:false,error:null,startHint:null})
  }
  const resume = () => {
    if (!suspended) return
    suspended = false
    if (userDisconnected || deps.compatibilityPolicy && !deps.compatibilityPolicy()) return
    start()
  }
  const reconnectIfWanted = () => {
    if (userDisconnected || suspended) return
    active = false
    generation++
    clearTimers()
    aborter?.abort(); aborter = null
    start()
  }

  const compatibilityChanged = () => {
    if (!deps.compatibilityPolicy || userDisconnected) return
    active = false
    generation++
    clearTimers()
    aborter?.abort(); aborter = null
    // Losing admission proves only that fresh verification is unavailable.
    // Actual wire/build mismatches still enter incompatible via handleFailure.
    patch({ generation, phase: "verifying", error: null, startHint: null, snapshot: null, serverEpoch: null, sequence: null, lastSnapshotAt: null, stale: false })
    if (!suspended && deps.compatibilityPolicy()) start()
  }
  const businessFetch: FetchLike = async (url, init) => {
    const owner = generation, session = aborter
    const check = () => { if (!active || userDisconnected || generation !== owner || current.phase !== "connected" || current.stale || deps.compatibilityGeneration?.() !== admittedCompatibilityGeneration || JSON.stringify(deps.compatibilityPolicy?.()) !== admittedPolicyBinding || deps.compatibilityPolicy && !deps.compatibilityPolicy()) throw new CompatibilityError("release_incompatible") }
    check()
    const signal = session ? AbortSignal.any([init.signal, session.signal]) : init.signal
    const response = await fetchImpl(url, {...init,signal})
    check()
    return guardResponse(response,check,signal)
  }
  return {
    compatibilityChanged,
    suspend, resume, reconnectIfWanted,
    businessFetch,
    state: () => expose(current),
    subscribe: (listener) => {
      listeners.add(listener)
      listener(expose(current))
      return () => {
        listeners.delete(listener)
      }
    },
    start,
    disconnect,
    selectAccount: (endpoint, accountId, signal) => postSelection({ ...deps, fetch: businessFetch, signal }, endpoint, accountId),
    unpinAccount: (endpoint, signal) => unpinProvider({ ...deps, fetch: businessFetch, signal }, endpoint),
  }
}
