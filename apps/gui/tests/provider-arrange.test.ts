import { describe, expect, it } from "vitest";
import type { ConfigProvider } from "../src/control/config-client";
import type { QuotaTier } from "../src/quotapure";
import type { StorageLike } from "../src/targetgroups/storage";
import { arrangeProviders, compareProviderRank, defaultProviderArrange, manualProviderOrder, moveGroupOrder, moveProviderOrder, PROVIDER_ARRANGE_KEY, readProviderArrange, writeProviderArrange, type ProviderArrange, type ProviderRankLike } from "../src/models/provider-arrange";

const provider = (id: string, over: Partial<ConfigProvider> = {}): ConfigProvider => ({
  protocol: "openai-chat", id, preset: null, base_url: `https://${id}.example/v1`, cache_ttl_seconds: 0,
  auth: { type: "env", env: "TEST_KEY", has_key: false, key_hint: "" }, models: [], ...over,
});
const rank = (tier: QuotaTier, score = 0, recoverAt: number | null = null, settled = true): ProviderRankLike => ({ tier, score, recoverAt, settled });
const ranks = (...rows: [string, ProviderRankLike][]) => new Map(rows);
const arrange = (over: Partial<{ sort: "quota" | "name" | "manual"; grouped: boolean; order: string[] }> = {}) => ({ sort: "quota" as const, grouped: false, order: [] as string[], ...over });

function storage(initial?: string) {
  const values = new Map<string, string>();
  if (initial !== undefined) values.set(PROVIDER_ARRANGE_KEY, initial);
  const store: StorageLike & { values: Map<string, string> } = {
    values,
    getItem: key => values.get(key) ?? null,
    setItem: (key, value) => { values.set(key, value); },
  };
  return store;
}

describe("provider arrangement storage", () => {
  it("defaults to quota priority with grouping when storage is absent or unreadable", () => {
    const expected: ProviderArrange = { sort: "quota", grouped: true, order: ["a", "b"] };
    expect(defaultProviderArrange(["a", "b"])).toEqual(expected);
    expect(readProviderArrange(undefined, ["a", "b"])).toEqual(expected);
    expect(readProviderArrange(storage("not json"), ["a", "b"])).toEqual(expected);
    expect(readProviderArrange(storage(JSON.stringify({ sort: "size", grouped: true, order: [] })), ["a", "b"])).toEqual(expected);
    expect(readProviderArrange(storage(JSON.stringify({ sort: "name", grouped: "yes", order: [] })), ["a", "b"])).toEqual(expected);
    expect(readProviderArrange(storage(JSON.stringify({ sort: "name", grouped: false, order: ["a", 2] })), ["a", "b"])).toEqual(expected);
    const throwing = { getItem: () => { throw new Error("blocked"); }, setItem: () => {} } satisfies StorageLike;
    expect(readProviderArrange(throwing, ["a", "b"])).toEqual(expected);
    expect(() => writeProviderArrange(throwing, expected)).not.toThrow();
  });

  it("keeps a valid choice, drops removed providers and appends new ones in configuration order", () => {
    expect(readProviderArrange(storage(JSON.stringify({ sort: "manual", grouped: false, order: ["b", "gone", "b"] })), ["a", "b", "c"]))
      .toEqual({ sort: "manual", grouped: false, order: ["b", "a", "c"] });
    expect(manualProviderOrder([], ["a", "b"])).toEqual(["a", "b"]);
    expect(manualProviderOrder(["b", "a"], ["a", "b", "c"])).toEqual(["b", "a", "c"]);
  });

  it("round-trips the saved choice", () => {
    const store = storage();
    writeProviderArrange(store, { sort: "name", grouped: false, order: ["c", "a", "b"] });
    expect(JSON.parse(store.values.get(PROVIDER_ARRANGE_KEY)!)).toEqual({ sort: "name", grouped: false, order: ["c", "a", "b"] });
    expect(readProviderArrange(store, ["a", "b", "c"])).toEqual({ sort: "name", grouped: false, order: ["c", "a", "b"] });
  });
});

describe("arrangement moves", () => {
  it("moves one row to the target position in either direction", () => {
    expect(moveProviderOrder(["a", "b", "c"], "a", "b")).toEqual(["b", "a", "c"]);
    expect(moveProviderOrder(["a", "b", "c"], "b", "c")).toEqual(["a", "c", "b"]);
    expect(moveProviderOrder(["a", "b", "c"], "c", "b")).toEqual(["a", "c", "b"]);
    expect(moveProviderOrder(["a", "b", "c"], "b", "b")).toEqual(["a", "b", "c"]);
    expect(moveProviderOrder(["a", "b", "c"], "a", "missing")).toEqual(["a", "b", "c"]);
  });

  it("moves a whole group block while keeping member order", () => {
    const groups = [
      { key: "A", members: ["a1", "a2"] },
      { key: "B", members: ["b1"] },
      { key: "C", members: ["c1", "c2"] },
    ];
    expect(moveGroupOrder(groups, "A", "C")).toEqual(["b1", "c1", "c2", "a1", "a2"]);
    expect(moveGroupOrder(groups, "C", "A")).toEqual(["c1", "c2", "a1", "a2", "b1"]);
    expect(moveGroupOrder(groups, "A", "A")).toEqual(["a1", "a2", "b1", "c1", "c2"]);
  });
});

describe("quota priority", () => {
  it("sorts the stable tiers by quota score and exhausted recovery", () => {
    const list = [provider("a"), provider("b"), provider("c"), provider("d")];
    const map = ranks(["a", rank(1, 40)], ["b", rank(1, 80)], ["c", rank(5, 0, 2000)], ["d", rank(5, 0, 1000)]);
    const order = arrangeProviders({ providers: list, presets: [], arrange: arrange(), ranks: map, ready: true }).flat;
    expect(order).toEqual(["b", "a", "d", "c"]);
    expect(compareProviderRank(list[0], list[1], map, new Map([["a", 0], ["b", 1], ["c", 2], ["d", 3]]))).toBeGreaterThan(0);
  });

  it("keeps configuration order until the rows settle or the page waits out its limit", () => {
    const list = [provider("a"), provider("b")];
    const map = ranks(["a", rank(1, 10)], ["b", rank(1, 90)]);
    expect(arrangeProviders({ providers: list, presets: [], arrange: arrange(), ranks: map, ready: false }).flat).toEqual(["a", "b"]);
    expect(arrangeProviders({ providers: list, presets: [], arrange: arrange(), ranks: map, ready: true }).flat).toEqual(["b", "a"]);
  });

  it("orders groups by their best member and exposes counts for the heading", () => {
    const list = [provider("a", { preset: "svc" }), provider("b", { preset: "svc" }), provider("c", { preset: "svc" })];
    const group = { id: "svc", name: "服务" };
    const map = ranks(["a", rank(1, 10)], ["b", rank(1, 90)], ["c", rank(5)]);
    const shown = arrangeProviders({ providers: list, presets: [group], arrange: arrange({ grouped: true, order: ["a", "b", "c"] }), ranks: map, ready: true });
    expect(shown.groups).toHaveLength(1);
    expect(shown.groups[0]).toMatchObject({ heading: true, visible: 3, quotaKnown: true, remaining: 2, exhausted: 1 });
    expect(shown.groups[0].members.map(member => member.id)).toEqual(["b", "a", "c"]);
    expect(shown.groups[0].orders).toEqual([1, 2, 3]);
    expect(shown.groups[0].headingOrder).toBe(0);
    expect(shown.flat).toEqual(["b", "a", "c"]);
  });

  it("orders service groups by their best visible member", () => {
    const list = [
      provider("a", { base_url: "https://first.example/v1" }),
      provider("b", { base_url: "https://second.example/v1" }),
    ];
    const map = ranks(["a", rank(1, 20)], ["b", rank(1, 70)]);
    const shown = arrangeProviders({ providers: list, presets: [], arrange: arrange({ grouped: true }), ranks: map, ready: true });
    expect(shown.groups.map(group => group.name)).toEqual(["second.example", "first.example"]);
    expect(shown.flat).toEqual(["b", "a"]);
  });
});

describe("name and manual order", () => {
  const list = [provider("a", { name: "AA Service" }), provider("b", { name: "BB Service" }), provider("c", { name: "CC Service" })];
  it("sorts by the visible name with zh collation and a configuration tie-break", () => {
    expect(arrangeProviders({ providers: list, presets: [], arrange: arrange({ sort: "name" }), ranks: new Map(), ready: false }).flat).toEqual(["a", "b", "c"]);
    const tie = [provider("a", { name: "Same" }), provider("b", { name: "Same" })];
    expect(arrangeProviders({ providers: tie, presets: [], arrange: arrange({ sort: "name" }), ranks: new Map(), ready: false }).flat).toEqual(["a", "b"]);
  });

  it("uses the saved manual order and ignores quota data", () => {
    const map = ranks(["a", rank(1, 90)], ["b", rank(5)], ["c", rank(3)]);
    const shown = arrangeProviders({ providers: list, presets: [], arrange: arrange({ sort: "manual", order: ["c", "a", "b"] }), ranks: map, ready: true });
    expect(shown.flat).toEqual(["c", "a", "b"]);
    expect(shown.positions.get("c")).toBe(0);
    expect(shown.positions.get("a")).toBe(1);
    expect(shown.positions.get("b")).toBe(2);
  });

  it("keeps a configured multi-member heading through filtering, counts visible members, and hides a true one-member group heading", () => {
    const list2 = [provider("a", { preset: "svc" }), provider("b", { preset: "svc" }), provider("c", { preset: "svc" })];
    const map = ranks(["a", rank(1, 20)], ["b", rank(1, 70)]);
    const shown = arrangeProviders({ providers: list2, presets: [{ id: "svc", name: "服务" }], arrange: arrange({ grouped: true, sort: "name" }), ranks: map, ready: false, visible: new Set(["a", "c"]) });
    expect(shown.groups[0]).toMatchObject({ heading: true, visible: 2, quotaKnown: true, remaining: 1 });
    expect(shown.groups[0].members.map(member => member.id)).toEqual(["a", "b", "c"]);
    expect(shown.groups[0].orders[0]).toBe(1);
    const narrowed = arrangeProviders({ providers: list2, presets: [{ id: "svc", name: "服务" }], arrange: arrange({ grouped: true }), ranks: map, ready: false, visible: new Set(["a"]) });
    expect(narrowed.groups[0]).toMatchObject({ heading: true, visible: 1, quotaKnown: true, remaining: 1 });
    const one = arrangeProviders({ providers: [provider("a", { preset: "svc" })], presets: [{ id: "svc", name: "服务" }], arrange: arrange({ grouped: true }), ranks: map, ready: false });
    expect(one.groups[0].heading).toBe(false);
    expect(one.groups[0].visible).toBe(1);
    expect(one.groups[0].orders).toEqual([0]);
  });
});
