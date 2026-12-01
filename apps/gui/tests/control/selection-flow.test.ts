// Copied from apps/tui/src/state/selection-flow.test.ts at 0152f99.
import { describe, expect, test } from "vitest"
import { correlatedSelectionCurrent, inspectSelection, openSelection, selectionPrompt, type PendingSelection } from "../../src/control/state/selection-flow"
import { applySnapshot, emptyState, type ConnectionState } from "../../src/control/state/store"
import { FIXTURE_EPOCH, hotSnapshotFixture } from "./test-fixtures"
import type { Snapshot } from "../../src/control/api/schema"

const choice = { endpoint: "deepseek", accountId: "b" }
const confirmation: PendingSelection = {
  ...choice, previous: "a", generation: "9007199254740992", epoch: FIXTURE_EPOCH,
  revision: "a".repeat(64), sequence: "9007199254740992", phase: "confirm",
}

function connected(patch: Partial<Snapshot> = {}): ConnectionState {
  const s = hotSnapshotFixture()
  s.providers.push({ ...s.providers[0], id: "b", name: "B" })
  s.endpoints[0].upstreams.push({ provider: "b", model: "deepseek" })
  s.sequence = "9007199254740992"
  s.selections[0].generation = "9007199254740992"
  return applySnapshot(emptyState(), { ...s, ...patch })
}

function selected(current: string, generation: string, sequence = "9007199254740993"): ConnectionState {
  const s = connected().snapshot!
  return connected({ sequence, selections: [{ ...s.selections[0], current, generation }] })
}

describe("openSelection", () => {
  test("captures confirmation from the snapshot without changing current selection", () => {
    const state = connected(), before = structuredClone(state)
    const pending = openSelection(state, choice, null, true)
    expect(pending).toEqual(confirmation)
    expect(state).toEqual(before)
    expect(state.snapshot!.selections[0].current).toBe("a")
  })

  for (const phase of ["connecting", "reconnecting", "disconnected", "authentication_required", "incompatible"] as const) {
    test(`does not open while ${phase}, even with a retained snapshot`, () => {
      expect(openSelection({ ...connected(), phase }, choice, null, true)).toBeNull()
    })
  }
  test("requires fresh snapshot, write capability, endpoint selection and an allowed non-current account", () => {
    for (const state of [
      { ...connected(), stale: true }, { ...connected(), snapshot: null },
      connected({ selections: [] }), connected({ endpoints: [] }),
      connected({ endpoints: hotSnapshotFixture().endpoints }),
    ]) expect(openSelection(state, choice, null, true)).toBeNull()
    expect(openSelection(connected(), choice, null, false)).toBeNull()
    expect(openSelection(connected(), { ...choice, accountId: "a" }, null, true)).toBeNull()
    expect(openSelection(connected(), { ...choice, endpoint: "missing" }, null, true)).toBeNull()
  })
  for (const phase of ["confirm", "submitting", "waiting"] as const) {
    test(`does not replace a ${phase} selection`, () => {
      expect(openSelection(connected(), choice, { ...confirmation, phase }, true)).toBeNull()
    })
  }
})

describe("inspectSelection", () => {
  test("no pending selection is unchanged", () => {
    expect(inspectSelection(null, emptyState())).toBe("unchanged")
  })

  for (const phase of ["confirm", "submitting", "waiting"] as const) {
    test(`${phase} invalidates on connection, epoch, revision or account availability changes`, () => {
      const state = connected(), pending: PendingSelection = { ...confirmation, phase }
      const before = structuredClone(pending)
      for (const next of [
        ...(["connecting", "reconnecting", "disconnected", "authentication_required", "incompatible"] as const).map(phase => ({ ...state, phase })),
        { ...state, stale: true }, { ...state, snapshot: null },
        connected({ selections: [] }), connected({ endpoints: [] }),
        connected({ endpoints: hotSnapshotFixture().endpoints }),
        connected({ server_epoch: "11111111-1111-4111-8111-111111111111" }),
        connected({ config_revision: "b".repeat(64) }),
      ]) expect(inspectSelection(pending, next)).toBe("changed")
      expect(pending).toEqual(before)
    })
  }

  test("confirmation rechecks both previous account and generation at the POST boundary", () => {
    expect(inspectSelection(confirmation, connected())).toBe("unchanged")
    expect(inspectSelection(confirmation, selected("b", "9007199254740992"))).toBe("changed")
    expect(inspectSelection(confirmation, selected("a", "9007199254740993"))).toBe("changed")
    expect(inspectSelection(confirmation, connected({ sequence: "9007199254740993" }))).toBe("unchanged")
  })

  test("a target snapshot before the receipt cannot finish a submitting selection", () => {
    expect(inspectSelection({ ...confirmation, phase: "submitting" }, selected("b", "9007199254740993"))).toBe("unchanged")
  })

  const waiting: PendingSelection = { ...confirmation, phase: "waiting", receiptGeneration: "9007199254740995" }
  for (const [current, generation, sequence, expected] of [
    ["b", "9007199254740995", "9007199254740991", "unchanged"],
    ["b", "9007199254740995", "9007199254740992", "unchanged"],
    ["b", "9007199254740991", "9007199254740993", "unchanged"],
    ["b", "9007199254740992", "9007199254740993", "unchanged"],
    ["b", "9007199254740993", "9007199254740993", "unchanged"],
    ["a", "9007199254740994", "9007199254740994", "unchanged"],
    ["b", "9007199254740995", "9007199254740995", "completed"],
    ["b", "9223372036854775807", "9007199254740995", "completed"],
    ["a", "9007199254740995", "9007199254740995", "changed"],
  ] as const) {
    test(`waiting ${current}/${generation}/${sequence} is ${expected} without int64 rounding`, () => {
      const next = selected(current, generation, sequence), before = structuredClone(next)
      expect(inspectSelection(waiting, next)).toBe(expected)
      expect(next).toEqual(before)
    })
  }
  test("waiting without a receipt generation never confirms", () => {
    expect(inspectSelection({ ...confirmation, phase: "waiting" }, selected("b", "9007199254740995"))).toBe("unchanged")
  })
})


describe("correlatedSelectionCurrent", () => {
  const pending = { epoch: FIXTURE_EPOCH, sequence: "9007199254740992" }
  test("requires fresh connected ownership, the exact committed revision and a newer sequence", () => {
    const revision = "b".repeat(64)
    const matching = connected({ sequence: "9007199254740993", config_revision: revision })
    expect(correlatedSelectionCurrent(matching, pending, revision)?.("deepseek")).toBe("a")
    expect(correlatedSelectionCurrent(matching, pending, revision)?.("missing")).toBeUndefined()
    for (const next of [
      connected({ sequence: "9007199254740993", config_revision: "c".repeat(64) }),
      connected({ sequence: "9007199254740992", config_revision: revision }),
      connected({ sequence: "9007199254740993", config_revision: revision, server_epoch: "11111111-1111-4111-8111-111111111111" }),
      { ...connected({ sequence: "9007199254740993", config_revision: revision }), stale: true },
      { ...connected({ sequence: "9007199254740993", config_revision: revision }), phase: "disconnected" as const },
    ]) expect(correlatedSelectionCurrent(next, pending, revision)).toBeUndefined()
  })
  test("reports an existing null selection as cleared but a missing row as unknown", () => {
    const revision = "b".repeat(64)
    const cleared = connected({ sequence: "9007199254740993", config_revision: revision, selections: [{ ...connected().snapshot!.selections[0], current: null, generation: "", selected_at: "", finishing_sessions: {} }] })
    expect(correlatedSelectionCurrent(cleared, pending, revision)?.("deepseek")).toBeNull()
    expect(correlatedSelectionCurrent(cleared, pending, revision)?.("missing")).toBeUndefined()
  })
})

describe("selectionPrompt", () => {
  for (const [phase, expected] of [
    ["confirm", "置顶 deepseek：a → b？名单不变，进行中的轮在原账号跑完  [Enter 确认] [Esc 取消]"],
    ["submitting", "正在提交置顶，等待快照确认…"],
    ["waiting", "等待快照确认置顶…"],
  ] as const) {
    test(`${phase} keeps the original TUI prompt`, () => {
      expect(selectionPrompt({ ...confirmation, phase })).toBe(expected)
    })
  }
  test("confirmation sanitizes every control-plane label", () => {
    expect(selectionPrompt({ ...confirmation, endpoint: "\x1b[31mdeepseek", previous: "a\x07", accountId: "b\u200b" }))
      .toBe("置顶 deepseek：a → b？名单不变，进行中的轮在原账号跑完  [Enter 确认] [Esc 取消]")
  })
})
