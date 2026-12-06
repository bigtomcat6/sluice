import { describe, expect, it } from "vitest"
import { DecodeError, decodeSnapshot } from "../src/control/api/decode"
import { hotSnapshotFixture } from "./control/test-fixtures"

const ACCEPTED = ["openai-compatible", "openai-responses", "anthropic-messages", "gemini", "ollama", "system-one", "openai-decisions", "gemini-decisions", "openrouter-decisions"] as const

function wire(): Record<string, any> {
  return JSON.parse(JSON.stringify(hotSnapshotFixture()))
}

describe("protocol snapshot api mapping", () => {
  it("accepts exactly the nine compiled read-only api values", () => {
    for (const api of ACCEPTED) {
      const s = wire()
      s.providers[0].api = api
      const decoded = decodeSnapshot(s)
      expect(decoded.providers[0].api).toBe(api)
      expect(Object.keys(decoded.providers[0]).sort()).toEqual(
        ["api", "base_url", "cache_ttl_seconds", "credential_source", "credential_state", "id", "models", "name", "preset"].sort(),
      )
    }
  })

  it("rejects unknown, empty, and internal protocol spellings without a Chat fallback", () => {
    for (const api of ["", "openai-chat", "openai-compatible ", "OpenAI-Chat", "unsupported", "systemone", "System-One", "system-one "]) {
      const s = wire()
      s.providers[0].api = api
      expect(() => decodeSnapshot(s)).toThrow(DecodeError)
    }
    const missing = wire()
    delete missing.providers[0].api
    expect(() => decodeSnapshot(missing)).toThrow(DecodeError)
    const nonString = wire()
    nonString.providers[0].api = 1
    expect(() => decodeSnapshot(nonString)).toThrow(DecodeError)
  })

  it("tolerates the additive endpoint open_code_limit without replacing its context", () => {
    const s = wire()
    const before = decodeSnapshot(s).endpoints[0]
    s.endpoints[0].open_code_limit = { context: 64000, input: 32000, output: 8000 }
    const decoded = decodeSnapshot(s)
    expect(decoded.endpoints[0]).toEqual(before)
    expect(decoded.endpoints[0].context_limit).toBe(8192)
  })

  it("keeps the whole-snapshot 512 KiB boundary", () => {    const s = wire()
    s.providers[0].name = "x".repeat(256)
    s.sessions = Array.from({ length: 100 }, (_, i) => ({
      model: "deepseek", session_hash: i.toString(16).padStart(64, "0"), endpoint: "deepseek", provider: "a",
      created_at: "2026-10-07T08:00:00Z", last_activity_at: "2026-10-07T08:00:01Z", inflight_requests: 0,
    }))
    s.recent_requests = Array.from({ length: 50 }, (_, i) => ({
      model: "deepseek", request_id: i.toString(16).padStart(32, "0"), session_hash: "a".repeat(64), endpoint: "deepseek", provider: "a",
      upstream_model: "deepseek", turn: "new_turn", decision: "new_session", selection_generation: "1",
      started_at: "2026-10-07T08:00:00Z", dispatch_at: null, finished_at: null, first_byte_at: null,
      duration_ms: null, ttft_ms: null, upstream_status: null, status: "inflight", commit_state: "no", error_code: null,
      usage: { prompt_tokens: null, cached_tokens: null, output_tokens: null, state: null },
    }))
    expect(decodeSnapshot(s).sessions).toHaveLength(100)
    expect(() => decodeSnapshot(" ".repeat(512 * 1024 + 1))).toThrow(DecodeError)
  })
})
