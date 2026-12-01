import { expect, test } from "bun:test"
import { hotSnapshotFixture } from "../src/state/test-fixtures"
import { decodeSnapshot } from "../src/api/decode"
import { applySnapshot, emptyState } from "../src/state/store"
import { projectOverview } from "../src/screens/overview"

test("final snapshot shows degraded without closing admission", () => {
  const raw = hotSnapshotFixture()
  raw.status = { ready: true, telemetry_degraded: true, inflight_requests: 1 }
  raw.providers.push({ id: "b", name: "B", api: "openai-compatible", credential_source: "env", models: [{ id: "deepseek", context_limit: 8192, output_limit: 4096 }] })
  raw.endpoints[0].upstreams.push({ provider: "b", model: "deepseek" })
  raw.selections[0] = { ...raw.selections[0], current: "b", generation: "2", finishing_sessions: { a: 1 } }
  const state = applySnapshot(emptyState(), decodeSnapshot(raw), 1000)
  const text = projectOverview({ state, width: 100 }).join("\n")
  expect(text).toContain("degraded")
  expect(text).toContain("Ready: yes")
  expect(text).toContain("current b")
  expect(text).toContain("finishing")
})
