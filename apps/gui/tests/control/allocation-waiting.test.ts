// T29 cold consumer: the optional Snapshot.allocation_waiting collection is
// decoded through the real snapshot entry, preserving Core order/truncation and
// the frozen pre-admission waiting constraints. Nothing here renders the waits
// (T32), filters rows, or re-sorts them.
import { describe, expect, it } from "vitest";
import type { AllocationObservation, AllocationPathWire } from "../../src/control/allocation";
import { decodeSnapshot } from "../../src/control/api/decode";
import { hotSnapshotFixture } from "./test-fixtures";

const NANOS = "2026-11-12T10:00:00.000000001Z";

const waitingObservation = (revision = "5"): AllocationObservation => ({
  state: "waiting_capacity",
  scope: "allocation",
  reason: "initial",
  path: null,
  attempts: [],
  waits: [{ attempt: 1, kind: "capacity", elapsed_ms: "12" }],
  revision,
  generation: "9",
});

const path = (): AllocationPathWire => ({
  source: [{ kind: "route", index: 0 }],
  nodes: [{
    node_key: "route[0]/group:alloc",
    group_id: "alloc",
    member: { kind: "provider", id: "a" },
    rule_epoch: "3",
    binding_revision: "7",
  }],
});

const requestID = (i: number): string => i.toString(16).padStart(32, "0");
const sessionHash = (i: number): string => i.toString(16).padStart(64, "0");

function item(i = 1, overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    request_id: requestID(i),
    session_hash: sessionHash(i),
    endpoint: "deepseek",
    model: "deepseek",
    received_at: NANOS,
    allocation: waitingObservation(String(i)),
    ...overrides,
  };
}

function collection(items: unknown[], truncated = false): Record<string, unknown> {
  return { items, truncated };
}

function withWaiting(value: unknown): Record<string, unknown> {
  return { ...hotSnapshotFixture(), allocation_waiting: value };
}

function assertInvalid(raw: unknown): void {
  expect(() => decodeSnapshot(raw)).toThrow();
}

describe("allocation waiting strict decode", () => {
  it("keeps a known empty collection distinct from an absent older snapshot", () => {
    const old = hotSnapshotFixture();
    const decodedOld = decodeSnapshot(old);
    expect(decodedOld).toEqual(old);
    expect(Object.hasOwn(decodedOld, "allocation_waiting")).toBe(false);

    const empty = withWaiting(collection([]));
    const decodedEmpty = decodeSnapshot(empty);
    expect(decodedEmpty).toEqual(empty);
    expect(Object.hasOwn(decodedEmpty, "allocation_waiting")).toBe(true);
    expect(decodedEmpty.allocation_waiting).toEqual({ items: [], truncated: false });
  });

  it("round trips one waiting item without provider, usage or TTL fields", () => {
    const raw = withWaiting(collection([item()]));
    const decoded = decodeSnapshot(raw);
    expect(decoded).toEqual(raw);
    expect(decoded.allocation_waiting!.items).toHaveLength(1);
    const first = decoded.allocation_waiting!.items[0]!;
    expect(first).toEqual({
      request_id: requestID(1),
      session_hash: sessionHash(1),
      endpoint: "deepseek",
      model: "deepseek",
      received_at: NANOS,
      allocation: waitingObservation("1"),
    });
    expect(first.allocation.path).toBeNull();
    expect(first.allocation.attempts).toEqual([]);
    expect(first.allocation.waits[0]!.elapsed_ms).toBe("12");
    expect(first.allocation.revision).toBe("1");
    expect(first.allocation.generation).toBe("9");
    expect(Object.keys(first).sort()).toEqual(["allocation", "endpoint", "model", "received_at", "request_id", "session_hash"]);
  });

  it("keeps Core order and truncation for the 50-item bound", () => {
    const items = Array.from({ length: 50 }, (_, i) => item(i + 1));
    const raw = withWaiting(collection(items, true));
    const decoded = decodeSnapshot(raw);
    expect(decoded).toEqual(raw);
    expect(decoded.allocation_waiting!.truncated).toBe(true);
    expect(decoded.allocation_waiting!.items.map(row => row.request_id)).toEqual(items.map((_, i) => requestID(i + 1)));
    expect(new TextEncoder().encode(JSON.stringify(raw)).length).toBeLessThanOrEqual(512 * 1024);
  });

  it("keeps a descending snapshot unfiltered and unsorted", () => {
    const descending = collection([
      item(6, { received_at: "2026-11-12T10:00:03Z" }),
      item(5, { received_at: "2026-11-12T10:00:02Z" }),
      item(4, { received_at: "2026-11-12T10:00:01Z" }),
    ]);
    const decoded = decodeSnapshot(withWaiting(descending));
    expect(decoded).toEqual(withWaiting(descending));
    expect(decoded.allocation_waiting!.items.map(row => row.request_id)).toEqual([requestID(6), requestID(5), requestID(4)]);
  });

  it("does not invent a client-side request_id uniqueness rule", () => {
    // The frozen C5 contract states ordering only; producer-side dedupe against
    // durable rows belongs to Core. Two rows at the same instant with the same
    // request_id still satisfy descending received_at plus ascending
    // request_id, so the decoder keeps both verbatim instead of filtering one.
    const repeated = collection([item(1), item(1)]);
    const decoded = decodeSnapshot(withWaiting(repeated));
    expect(decoded).toEqual(withWaiting(repeated));
    expect(decoded.allocation_waiting!.items.map(row => row.request_id)).toEqual([requestID(1), requestID(1)]);
    expect(decoded.allocation_waiting!.items.map(row => row.received_at)).toEqual([NANOS, NANOS]);
  });

  it("rejects 51 items and rows that Core's frozen ordering cannot produce", () => {
    assertInvalid(withWaiting(collection(Array.from({ length: 51 }, (_, i) => item(i + 1)))));
    // Later instant first, even across offset spellings of the same wall clock.
    const offsetOrder = collection([
      item(1, { received_at: "2026-11-12T18:00:00.000000002+08:00" }),
      item(2, { received_at: NANOS }),
    ]);
    const offsetDecoded = decodeSnapshot(withWaiting(offsetOrder));
    expect(offsetDecoded.allocation_waiting!.items.map(row => row.request_id)).toEqual([requestID(1), requestID(2)]);
    expect(offsetDecoded.allocation_waiting!.items.map(row => row.received_at)).toEqual([
      "2026-11-12T18:00:00.000000002+08:00",
      NANOS,
    ]);
    // Only the frozen ordering rule is enforced: descending received_at, and
    // ascending request_id at one instant. A repeated request_id is not a
    // client-side uniqueness rule; the producer dedupes against durable
    // records. An offset spelling that lands after its predecessor refuses the
    // whole snapshot instead of being re-sorted.
    for (const rows of [
      [item(1, { received_at: "2026-11-12T10:00:00Z" }), item(2, { received_at: NANOS })],
      [item(2), item(1)],
      [item(1), item(2, { received_at: "2026-11-12T10:00:00.000000002Z" })],
      [item(1, { received_at: "2026-11-12T10:00:00.000000001Z" }), item(2, { received_at: "2026-11-12T18:00:00.000000002+08:00" })],
    ]) assertInvalid(withWaiting(collection(rows)));
    // A same-instant tie ordered by ascending request_id stays valid.
    expect(decodeSnapshot(withWaiting(collection([item(1), item(2)]))).allocation_waiting!.items[0]!.request_id)
      .toBe(requestID(1));
    // The tie rule compares the real instant, not the offset spelling: the
    // same moment written with +08:00 ties against the Z form.
    const offsetTie = collection([
      item(1, { received_at: NANOS }),
      item(2, { received_at: "2026-11-12T18:00:00.000000001+08:00" }),
    ]);
    expect(decodeSnapshot(withWaiting(offsetTie)).allocation_waiting!.items.map(row => row.request_id))
      .toEqual([requestID(1), requestID(2)]);
    assertInvalid(withWaiting(collection([
      item(2, { received_at: NANOS }),
      item(1, { received_at: "2026-11-12T18:00:00.000000001+08:00" }),
    ])));
  });

  it("rejects null, missing, alias, extra and unsafe fields at every layer", () => {
    assertInvalid(withWaiting(null));
    for (const value of [
      { items: null, truncated: false },
      { items: [null], truncated: false },
      { truncated: false },
      { items: [] },
      { items: [], truncated: "false" },
      { items: [], truncated: 0 },
      { items: {}, truncated: false },
      { items: [], truncated: false, extra: true },
      { Items: [], truncated: false },
      { items: [], Truncated: false },
    ]) assertInvalid(withWaiting(value));

    const alias = { ...hotSnapshotFixture(), Allocation_Waiting: collection([]) };
    assertInvalid(alias);
    assertInvalid({ ...withWaiting(collection([])), Allocation_Waiting: collection([]) });

    const base = item();
    for (const key of ["request_id", "session_hash", "endpoint", "model", "received_at", "allocation"]) {
      const missing = structuredClone(base);
      delete missing[key];
      assertInvalid(withWaiting(collection([missing])));
      assertInvalid(withWaiting(collection([{ ...base, [key]: null }])));
    }
    for (const extra of ["provider", "upstream_model", "ttl", "activity", "usage", "requestId", "receivedAt", "revision", "generation"]) {
      assertInvalid(withWaiting(collection([{ ...base, [extra]: extra === "usage" ? {} : "x" }])));
    }
    assertInvalid(withWaiting(collection([{ ...base, allocation: { ...waitingObservation(), extra: true } }])));
    for (const bad of [
      { request_id: "A".repeat(32) },
      { request_id: "0".repeat(31) },
      { request_id: Number.MAX_SAFE_INTEGER },
      { session_hash: "A".repeat(64) },
      { session_hash: "0".repeat(63) },
      { endpoint: "" },
      { endpoint: "DeepSeek" },
      { model: "" },
      { model: "DeepSeek" },
    ]) assertInvalid(withWaiting(collection([{ ...base, ...bad }])));
  });

  it("requires waiting_capacity with a null path, no attempts and real closed waits", () => {
    const observationBase = waitingObservation();
    assertInvalid(withWaiting(collection([{ ...item(), allocation: { ...observationBase, state: "bound" } }])));
    assertInvalid(withWaiting(collection([{ ...item(), allocation: { ...observationBase, state: "waiting_429" } }])));
    assertInvalid(withWaiting(collection([{ ...item(), allocation: { ...observationBase, scope: "legacy" } }])));
    assertInvalid(withWaiting(collection([{ ...item(), allocation: { ...observationBase, path: path() } }])));
    assertInvalid(withWaiting(collection([{
      ...item(),
      allocation: { ...observationBase, attempts: [{ number: 1, scope: "allocation", path: path() }] },
    }])));
    for (const waits of [
      [{ attempt: 1, kind: "capacity", elapsed_ms: "-1" }],
      [{ attempt: 1, kind: "capacity", elapsed_ms: "9223372036854775808" }],
      [{ attempt: 1, kind: "capacity", elapsed_ms: null, extra: true }],
    ]) assertInvalid(withWaiting(collection([{ ...item(), allocation: { ...observationBase, waits } }])));
    // The empty wait list stays legal: no interval has closed yet, so the
    // collection never fabricates a zero-duration interval.
    expect(decodeSnapshot(withWaiting(collection([{
      ...item(), allocation: { ...observationBase, waits: [] },
    }]))).allocation_waiting!.items[0]!.allocation.waits).toEqual([]);
    assertInvalid(withWaiting(collection([{ ...item(), allocation: { ...observationBase, revision: "0" } }])));
    assertInvalid(withWaiting(collection([{
      ...item(), allocation: { ...observationBase, generation: "9223372036854775808" },
    }])));

    // A genuine closed zero and an explicit unknown stay distinct, never filled in.
    const zero = decodeSnapshot(withWaiting(collection([{
      ...item(),
      allocation: { ...observationBase, waits: [{ attempt: 1, kind: "capacity", elapsed_ms: "0" }] },
    }])));
    expect(zero.allocation_waiting!.items[0]!.allocation.waits[0]!.elapsed_ms).toBe("0");
    const unknown = decodeSnapshot(withWaiting(collection([{
      ...item(),
      allocation: { ...observationBase, waits: [{ attempt: 1, kind: "capacity", elapsed_ms: null }] },
    }])));
    expect(unknown.allocation_waiting!.items[0]!.allocation.waits[0]!.elapsed_ms).toBeNull();
  });

  it("keeps nanoseconds and rejects the Go zero instant or malformed receipts", () => {
    for (const zero of [
      "0001-01-01T00:00:00Z",
      "0001-01-01T00:00:00.000000000Z",
      "0001-01-01T00:00:00+00:00",
      "0001-01-01T08:00:00+08:00",
      "0000-12-31T16:00:00-08:00",
    ]) assertInvalid(withWaiting(collection([{ ...item(), received_at: zero }])));
    for (const malformed of [
      "2026-02-30T10:00:00Z",
      "2026-11-12T10:00:00",
      "2026-11-12T10:00:00.1234567890Z",
      "2026-11-12T24:00:00Z",
      "not a time",
    ]) assertInvalid(withWaiting(collection([{ ...item(), received_at: malformed }])));

    const nonzero = decodeSnapshot(withWaiting(collection([
      item(1, { received_at: "0001-01-01T00:00:00.000000002Z" }),
      item(2, { received_at: "0001-01-01T00:00:00.000000001Z" }),
    ])));
    expect(nonzero.allocation_waiting!.items.map(row => row.received_at)).toEqual([
      "0001-01-01T00:00:00.000000002Z",
      "0001-01-01T00:00:00.000000001Z",
    ]);
  });
});
