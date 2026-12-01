import { describe, expect, test } from "vitest"
import { DecodeError, decodeSnapshot } from "../../src/control/api/decode"
import { fetchSnapshot } from "../../src/control/api/client"
import { streamSnapshots } from "../../src/control/api/events"
import type { Snapshot } from "../../src/control/api/schema"
import { decisionText } from "../../src/livepure"
import { requestDiagnostics } from "../../src/control/display"
import { requestFixture, snapshot } from "./test-fixtures"

function fixture(decision: unknown) {
  return { ...snapshot(), recent_requests: [{ ...requestFixture(), decision, additive: "PRIVATE_SENTINEL" }] }
}

describe("C4 forward-compatible decision text", () => {
  test.each(["future_decision", "constructor", "__proto__", "界".repeat(85) + "a"])("roundtrips %s through REST/SSE and keeps the raw value in diagnostics", async decision => {
    const raw = fixture(decision), wire = JSON.stringify(raw)
    const options = { baseUrl: "http://127.0.0.1:8788", token: "SYNTHETIC_ONLY", signal: new AbortController().signal }
    const rest = await fetchSnapshot({ ...options, fetch: async () => new Response(wire) })
    const seen: Snapshot[] = []
    await streamSnapshots({ ...options, fetch: async () => new Response(`event: snapshot\ndata: ${wire}\n\n`), onSnapshot: s => seen.push(s) })
    expect(seen).toHaveLength(1)
    for (const decoded of [rest, seen[0]!]) {
      expect(decoded.recent_requests[0]!.decision).toBe(decision)
      expect(decisionText(decoded.recent_requests[0]!.decision, "build")).toBe("路由决策未知")
      expect(requestDiagnostics(decoded.recent_requests[0]!)).toContain(`decision=${decision}`)
      expect(JSON.stringify(decoded)).not.toContain("PRIVATE_SENTINEL")
    }
    expect(JSON.stringify(raw)).toBe(wire)
  })

  test.each([null, true, 1, [], {}, "x".repeat(257), "界".repeat(86), "\ud800", "future\nlabel", "future\u007flabel", "future\u009flabel"])("rejects malformed or oversized decision %j without echo", decision => {
    expect(() => decodeSnapshot(fixture(decision))).toThrow(DecodeError)
    try { decodeSnapshot(fixture(decision)) } catch (error) {
      expect(String(error)).toBe("DecodeError: snapshot decode failed: invalid_type")
    }
  })
})
