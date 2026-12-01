import { expect, test } from "vitest"
import { decodeSnapshot } from "../../src/control/api/decode"
import { hotSnapshotFixture } from "./test-fixtures"

test.each(["not_checked", "locally_available", "unavailable", undefined])("C4 projects last-observed state %s and defaults old v3", state => {
  const raw = hotSnapshotFixture()
  const provider = raw.providers[0] as unknown as Record<string, unknown>
  delete provider.credential_state
  if (state !== undefined) provider.credential_state = state
  provider.credential_key = "C4_PRIVATE_KEY"
  provider.credential_ref = "C4_PRIVATE_REF"
  const got = decodeSnapshot(raw)
  expect((got.providers[0] as unknown as Record<string, unknown>).credential_state).toBe(state ?? "not_checked")
  expect(JSON.stringify(got)).not.toContain("C4_PRIVATE")
  provider.credential_state = "unavailable"
  expect((got.providers[0] as unknown as Record<string, unknown>).credential_state).toBe(state ?? "not_checked")
})

test.each(["", "not_required", "C4_PRIVATE_STATE", null, true, 1, [], {}].map(state => ({ state })))("C4 rejects malformed known state $state without echo", ({ state }) => {
  const raw = hotSnapshotFixture()
  Object.assign(raw.providers[0], { credential_state: state })
  expect(() => decodeSnapshot(raw)).toThrow()
  try { decodeSnapshot(raw) } catch (error) { expect(String(error)).not.toContain("C4_PRIVATE") }
})
