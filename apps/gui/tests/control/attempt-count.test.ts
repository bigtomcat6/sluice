import { describe, expect, it } from "vitest"
import { decodeRoutingRequest, decodeSnapshot } from "../../src/control/api/decode"
import { decodeHistoryDetail, decodeHistoryPage } from "../../src/control/history-client"
import { decodeSelectionRouting } from "../../src/control/routing-decode"
import { hotSnapshotFixture, requestFixture } from "./test-fixtures"

// Recorded attempt_count is durable observation, not the 1-4 policy send
// budget: a route with the explicit -1 unlimited policy can record more sends.
const recordedRequest = (count: number) => ({ ...requestFixture(), attempt_count: count, ...(count ? { failover_state: "used" } : {}) })
const unknownDecision = { version: 1, state: "unavailable", source: "unknown", admitted_provider: "", selected_provider: "", config_revision: "", selected_generation: "0", group_id: null, rule_id: null, evaluated_at_ms: null, desired_provider: null, group_state: null, binding_provider: null, binding_model: null, cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [] }
const attempt = (number: number) => ({ number, provider: "a", model: "deepseek", upstream_model: "deepseek", config_revision: "b".repeat(64), reason: "initial", started_at_ms: 1793145599000 + number, finished_at_ms: null, recovered_at_ms: null, ttft_ms: null, upstream_status: null, status: "failed", error_code: null, downstream_commit_state: "unknown", prompt_tokens: null, cached_tokens: null, output_tokens: null, usage_state: null, dispatch_started: null })
const detail = (request: Record<string, unknown>, attempts: unknown[] = []) => ({ request, decision: unknownDecision, attempts, skips: [], attempt_usage: null, dispatch_started: null })
const page = (request: Record<string, unknown>) => ({ server_epoch: "a".repeat(32), as_of: "2026-10-28T00:00:00Z", items: [request], next_cursor: null, coverage: { configured_retention_days: 14, terminal_cap: 50000, live: true } })

describe("recorded attempt count", () => {
  it("roundtrips five recorded attempts through complete detail, page and snapshot responses", () => {
    const request = recordedRequest(5)
    const attempts = Array.from({ length: 5 }, (_, i) => attempt(i + 1))
    expect(decodeRoutingRequest(request).attempt_count).toBe(5)
    expect(decodeHistoryDetail(detail(request, attempts)).request.attempt_count).toBe(5)
    expect(decodeHistoryPage(page(request)).items[0]!.attempt_count).toBe(5)
    expect(decodeSnapshot({ ...hotSnapshotFixture(), recent_requests: [request] }).recent_requests[0]!.attempt_count).toBe(5)
  })

  it("bounds the recorded count at the shared 1041 durable cap", () => {
    expect(decodeRoutingRequest(recordedRequest(1041)).attempt_count).toBe(1041)
    expect(decodeRoutingRequest(recordedRequest(0)).attempt_count).toBe(0)
    for (const invalid of [-1, 1.5, 1042, 9007199254740992]) expect(() => decodeRoutingRequest(recordedRequest(invalid))).toThrow()
    expect(() => decodeSnapshot({ ...hotSnapshotFixture(), recent_requests: [recordedRequest(1042)] })).toThrow()
  })

  it("separates a real image refusal from a zero-send image skip", () => {
    const refused = { ...attempt(1), error_code: "image_refused", upstream_status: 415, dispatch_started: true }
    const switched = decodeHistoryDetail(detail(recordedRequest(2), [refused, { ...attempt(2), status: "completed" }]))
    expect(switched.attempts[0]).toMatchObject({ error_code: "image_refused", upstream_status: 415, dispatch_started: true })
    expect(switched.attempts[0]).not.toHaveProperty("upstream_error")
    expect(switched.skips).toEqual([])

    const skips = [{ provider: "a", model: "deepseek", reason: "image_refused", retry_at_ms: null }]
    const blocked = decodeHistoryDetail({ ...detail({ ...recordedRequest(0), status: "failed", error_code: "unsupported_content" }), skips, dispatch_started: false })
    expect(blocked.dispatch_started).toBe(false)
    expect(blocked.attempts).toEqual([])
    expect(blocked.skips).toEqual(skips)
  })

  it("keeps the numeric route policy budget at four with the explicit -1 sentinel", () => {
    const routing = { plan: [{ provider: "a", source: [{ kind: "route", index: 0 }] }], attempts: 2, pin: null, primary: { provider: "a", by: "plan" }, unavailable: [], next_change: null, schedule_errors: null }
    expect(decodeSelectionRouting({ ...routing, attempts: -1 }).attempts).toBe(-1)
    for (const attempts of [0, 5, 1041]) expect(() => decodeSelectionRouting({ ...routing, attempts })).toThrow()
  })
})
