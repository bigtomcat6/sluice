import { describe, expect, it } from "vitest";
import { decodeSnapshot } from "../../src/control/api/decode";
import type { Capacity, CapacityHold, CapacityScope } from "../../src/control/api/schema";
import { hotSnapshotFixture } from "./test-fixtures";

const hold = (): CapacityHold => ({
  session_hash: "c".repeat(64), endpoint: "deepseek", provider: "a", model: "deepseek", strength: "strong", expires_at: "2026-11-12T02:00:00Z",
});
const scope = (): CapacityScope => ({
  provider: "a", model: null,
  concurrency: { limit: 3, in_flight: 2, strong_holds: 1, weak_holds: 0 },
  rates: [
    { unit: "requests", per: "minute", limit: 60, used: 12 },
    { unit: "tokens", per: "second", limit: 1_000_000, used: null, estimated_used: 800_000 },
  ],
  waiting: 1, retry_at: "2026-11-12T01:00:05Z",
});
const withCapacity = () => {
  const snapshot = hotSnapshotFixture();
  snapshot.capacity = { scopes: [scope()], holds: [hold()], holds_total: 1 };
  return snapshot as typeof snapshot & { capacity: Capacity };
};

describe("snapshot capacity", () => {
  it("decodes the exact wire contract with nullable model, concurrency, usage and retry", () => {
    const raw = withCapacity();
    expect(decodeSnapshot(raw).capacity).toEqual(raw.capacity);
  });
  it("accepts a rate-only scope and absent capacity", () => {
    const raw = withCapacity();
    raw.capacity.scopes = [{ provider: "a", model: "deepseek", concurrency: null, rates: [{ unit: "tokens", per: "minute", limit: 4_000_000, used: 0 }], waiting: 0, retry_at: null }];
    raw.capacity.holds = []; raw.capacity.holds_total = 0;
    expect(decodeSnapshot(raw).capacity).toEqual(raw.capacity);
    const absent = hotSnapshotFixture();
    expect(decodeSnapshot(absent)).not.toHaveProperty("capacity");
  });
  it("keeps a pending token estimate only while usage is unknown", () => {
    const raw = withCapacity();
    expect(decodeSnapshot(raw).capacity?.scopes[0]?.rates[1]).toEqual({
      unit: "tokens", per: "second", limit: 1_000_000, used: null, estimated_used: 800_000,
    });
    const settled = withCapacity();
    settled.capacity.scopes[0]!.rates[1] = { unit: "tokens", per: "second", limit: 1_000_000, used: 800_000 };
    expect(decodeSnapshot(settled).capacity?.scopes[0]?.rates[1]).toEqual({
      unit: "tokens", per: "second", limit: 1_000_000, used: 800_000,
    });
  });
  it.each([
    ["unknown capacity field", (x: any) => x.capacity.extra = true],
    ["null scopes", (x: any) => x.capacity.scopes = null],
    ["null holds", (x: any) => x.capacity.holds = null],
    ["missing holds total", (x: any) => delete x.capacity.holds_total],
    ["holds total below rows", (x: any) => x.capacity.holds_total = 0],
    ["unknown scope field", (x: any) => x.capacity.scopes[0].extra = true],
    ["unknown provider", (x: any) => x.capacity.scopes[0].provider = "missing"],
    ["unknown model", (x: any) => x.capacity.scopes[0].model = "missing"],
    ["duplicate scope", (x: any) => x.capacity.scopes.push({ ...x.capacity.scopes[0] })],
    ["null scope", (x: any) => x.capacity.scopes[0] = null],
    ["negative waiting", (x: any) => x.capacity.scopes[0].waiting = -1],
    ["bad retry date", (x: any) => x.capacity.scopes[0].retry_at = "2026-02-30T00:00:00Z"],
    ["missing concurrency", (x: any) => delete x.capacity.scopes[0].concurrency],
    ["concurrency limit 0", (x: any) => x.capacity.scopes[0].concurrency.limit = 0],
    ["concurrency limit 1025", (x: any) => x.capacity.scopes[0].concurrency.limit = 1025],
    ["negative in flight", (x: any) => x.capacity.scopes[0].concurrency.in_flight = -1],
    ["five rates", (x: any) => x.capacity.scopes[0].rates = Array.from({ length: 5 }, (_, i) => ({ unit: "requests", per: "second", limit: i + 1, used: 0 }))],
    ["unknown rate unit", (x: any) => x.capacity.scopes[0].rates[0].unit = "images"],
    ["unknown rate window", (x: any) => x.capacity.scopes[0].rates[0].per = "hour"],
    ["rate over wire bound", (x: any) => x.capacity.scopes[0].rates[0].limit = 1_000_000_001],
    ["offset retry timestamp", (x: any) => x.capacity.scopes[0].retry_at = "2026-11-12T09:00:05+08:00"],
    ["negative used", (x: any) => x.capacity.scopes[0].rates[0].used = -1],
    ["missing used", (x: any) => delete x.capacity.scopes[0].rates[0].used],
    ["null estimated usage", (x: any) => x.capacity.scopes[0].rates[1].estimated_used = null],
    ["negative estimated usage", (x: any) => x.capacity.scopes[0].rates[1].estimated_used = -1],
    ["unsafe estimated usage", (x: any) => x.capacity.scopes[0].rates[1].estimated_used = 9007199254740992],
    ["estimate with exact usage", (x: any) => x.capacity.scopes[0].rates[0].estimated_used = 1],
    ["estimate on request usage", (x: any) => { x.capacity.scopes[0].rates[0].used = null; x.capacity.scopes[0].rates[0].estimated_used = 1; }],
    ["too many holds", (x: any) => x.capacity.holds = Array.from({ length: 257 }, () => hold())],
    ["truncated total without the full cap", (x: any) => { x.capacity.holds = [hold()]; x.capacity.holds_total = 2; }],
    ["duplicate hold identity", (x: any) => { x.capacity.holds = [hold(), hold()]; x.capacity.holds_total = 2; }],
    ["unknown hold field", (x: any) => x.capacity.holds[0].extra = true],
    ["bad session hash", (x: any) => x.capacity.holds[0].session_hash = "short"],
    ["unknown hold provider", (x: any) => x.capacity.holds[0].provider = "missing"],
    ["bad hold provider spelling", (x: any) => x.capacity.holds[0].provider = "BAD"],
    ["bad strength", (x: any) => x.capacity.holds[0].strength = "medium"],
    ["bad expiry", (x: any) => x.capacity.holds[0].expires_at = "soon"],
    ["offset expiry", (x: any) => x.capacity.holds[0].expires_at = "2026-11-12T10:00:00+08:00"],
  ])("rejects strict capacity input: %s", (_name, change) => {
    const raw = withCapacity(); change(raw);
    expect(() => decodeSnapshot(raw)).toThrow();
  });
});
