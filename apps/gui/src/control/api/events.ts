// Server-sent-events reader for the read-only control stream. The native
// EventSource cannot set an Authorization header, so this uses an
// authenticated fetch with a streaming body. Frames are parsed incrementally
// with a hard byte bound; cancellation uses the fetch AbortSignal. Raw frames
// and the token are never logged or persisted.
import { authHeaders, AuthError, discardBody, HttpError, MAX_SNAPSHOT_BYTES, captureCompatibility, type FetchLike } from "./client"
import { CompatibilityError, DecodeError, decodeSnapshot, type CoreCompatibilityPolicy } from "./decode"
import type { CoreBuild, Snapshot } from "./schema"
import { CORE_BUILD } from "../build-info"

// Default frame bound. T12 caps a snapshot at 512 KiB, so 1 MiB leaves headroom
// while still refusing an unbounded server frame.
export const DEFAULT_MAX_FRAME_BYTES = 1 << 20

export interface SseFrame {
  event: string
  data: string
}

const utf8Encoder = new TextEncoder()

function utf8Length(value: string): number {
  return utf8Encoder.encode(value).length
}

// SseOverflowError means the server sent a frame larger than the configured
// bound before terminating it with a blank line.
export class SseOverflowError extends Error {
  constructor() {
    super("sse_frame_too_large")
    this.name = "SseOverflowError"
  }
}

// SseFrameParser incrementally parses text/event-stream frames. It handles LF,
// CRLF and lone CR line endings (including a CRLF split across chunks), joins
// multiline data with LF, ignores comment lines and defaults the event name to
// "message". The byte budget covers the whole pending frame (every consumed
// field line plus the un-terminated remainder), so many short data lines and
// multibyte characters overflow before a join or unbounded allocation.
export class SseFrameParser {
  private buffer = ""
  private eventName = ""
  private data: string[] = []
  private pendingBytes = 0

  constructor(private readonly maxFrameBytes: number = DEFAULT_MAX_FRAME_BYTES) {}

  feed(chunk: string): SseFrame[] {
    this.buffer += chunk
    const frames: SseFrame[] = []
    for (;;) {
      const index = this.indexOfLineEnd(this.buffer)
      if (index < 0) break
      // A trailing lone CR may be the first half of a CRLF split across chunks;
      // wait for the next chunk before deciding the line ended.
      if (index === this.buffer.length - 1 && this.buffer[index] === "\r") break
      let line: string
      let terminatorBytes: number
      if (this.buffer[index] === "\r" && this.buffer[index + 1] === "\n") {
        line = this.buffer.slice(0, index)
        this.buffer = this.buffer.slice(index + 2)
        terminatorBytes = 2
      } else {
        line = this.buffer.slice(0, index)
        this.buffer = this.buffer.slice(index + 1)
        terminatorBytes = 1
      }
      if (line === "") {
        // The terminating blank line's delimiter is part of the frame's wire
        // bytes and must be charged before the budget resets.
        this.pendingBytes += terminatorBytes
        if (this.pendingBytes > this.maxFrameBytes) throw new SseOverflowError()
        const frame = this.consumeLine("")
        this.pendingBytes = 0
        if (frame !== null) frames.push(frame)
        continue
      }
      this.pendingBytes += utf8Length(line) + terminatorBytes
      this.consumeLine(line)
      if (this.pendingBytes > this.maxFrameBytes) throw new SseOverflowError()
    }
    if (this.pendingBytes + utf8Length(this.buffer) > this.maxFrameBytes) {
      throw new SseOverflowError()
    }
    return frames
  }

  private indexOfLineEnd(value: string): number {
    const lf = value.indexOf("\n")
    const cr = value.indexOf("\r")
    if (lf < 0) return cr
    if (cr < 0) return lf
    return Math.min(lf, cr)
  }

  private consumeLine(line: string): SseFrame | null {
    if (line === "") {
      const frame =
        this.data.length > 0 ? { event: this.eventName || "message", data: this.data.join("\n") } : null
      this.eventName = ""
      this.data = []
      return frame
    }
    if (line.startsWith(":")) return null
    const colon = line.indexOf(":")
    const field = colon < 0 ? line : line.slice(0, colon)
    let value = colon < 0 ? "" : line.slice(colon + 1)
    if (value.startsWith(" ")) value = value.slice(1)
    if (field === "event") this.eventName = value
    else if (field === "data") this.data.push(value)
    return null
  }
}

export interface PumpSseOptions {
  signal?: AbortSignal
  maxFrameBytes?: number
  onFrame: (frame: SseFrame) => void
}

// pumpSse reads a byte stream to completion, honouring cancellation. Cancelling
// the signal cancels the underlying reader and resolves the pending read.
export async function pumpSse(
  body: ReadableStream<Uint8Array>,
  options: PumpSseOptions,
): Promise<void> {
  const reader = body.getReader()
  const decoder = new TextDecoder("utf-8", { fatal: true })
  const parser = new SseFrameParser(options.maxFrameBytes ?? DEFAULT_MAX_FRAME_BYTES)
  const signal = options.signal
  let aborted = false
  const onAbort = () => {
    aborted = true
    void reader.cancel().catch(() => {})
  }
  if (signal) {
    if (signal.aborted) {
      await reader.cancel().catch(() => {})
      try {
        reader.releaseLock()
      } catch {
        /* already released */
      }
      return
    }
    signal.addEventListener("abort", onAbort)
  }
  try {
    for (;;) {
      if (aborted) break
      const { done, value } = await reader.read()
      if (done) break
      if (value) {
        // A transport chunk need not coincide with an event or respect its
        // bound. Decode small slices so feed never allocates an unbounded text
        // chunk/frame array before it can enforce the 1MiB frame budget.
        for (let offset = 0; offset < value.byteLength; offset += 65536) {
          for (const frame of parser.feed(decoder.decode(value.subarray(offset, offset + 65536), { stream: true }))) options.onFrame(frame)
        }
      }
    }
    if (!aborted) {
      const tail = decoder.decode()
      if (tail) for (const frame of parser.feed(tail)) options.onFrame(frame)
    }
  } catch (error) {
    void reader.cancel().catch(() => {})
    if (error instanceof TypeError) throw new DecodeError("invalid_json")
    throw error
  } finally {
    if (signal) signal.removeEventListener("abort", onAbort)
    try {
      reader.releaseLock()
    } catch {
      /* already released */
    }
  }
}

export interface StreamSnapshotsOptions {
  compatibilityPolicy?: () => CoreCompatibilityPolicy | null
  compatibilityGeneration?: () => number
  assertCurrent?: () => void

  expectedBuild?: CoreBuild
  baseUrl: string
  token: string
  fetch: FetchLike
  signal: AbortSignal
  onSnapshot: (snapshot: Snapshot) => void
  maxFrameBytes?: number
}

// streamSnapshots opens the authenticated SSE endpoint, ignores unknown events
// and decodes each `event: snapshot` frame in full before handing it to the
// caller. An invalid frame throws instead of surfacing raw payload.
export async function streamSnapshots(options: StreamSnapshotsOptions): Promise<void> {
  const admission = captureCompatibility(options)
  const response = await options.fetch(`${options.baseUrl}/api/v3/events`, {
    method: "GET",
    headers: authHeaders(options.token, "text/event-stream"),
    signal: options.signal,
  })
  if (response.status === 401 || response.status === 403) {
    await discardBody(response)
    throw new AuthError(response.status)
  }
  if (!response.ok) {
    await discardBody(response)
    if (response.status === 404 || response.status === 405) throw new CompatibilityError("api_version_incompatible")
    throw new HttpError(response.status)
  }
  if (!response.body) throw new HttpError(response.status)
  await pumpSse(response.body, {
    signal: options.signal,
    maxFrameBytes: options.maxFrameBytes,
    onFrame: (frame) => {
      if (frame.event !== "snapshot") return
      if (utf8Length(frame.data) > MAX_SNAPSHOT_BYTES) throw new DecodeError("invalid_json")
      let raw: unknown
      try {
        raw = JSON.parse(frame.data)
      } catch {
        throw new DecodeError("invalid_json")
      }
      const decoded = decodeSnapshot(raw, options.expectedBuild ?? CORE_BUILD, admission())
      admission()
      options.onSnapshot(decoded)
    },
  })
}
