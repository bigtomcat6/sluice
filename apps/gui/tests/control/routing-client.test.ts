import { describe, expect, it } from "vitest";
import type { FetchLike } from "../../src/control/api/client";
import { ConfigConflictError } from "../../src/control/config-client";
import { decodeSnapshot } from "../../src/control/api/decode";
import { getProviderRecency, pinProvider, previewRouting, readCapabilities, unpinProvider } from "../../src/control/routing-client";
import { decodeCapabilities, decodeRoutingPreview, decodeSelectionRouting } from "../../src/control/routing-decode";
import { hotSnapshotFixture } from "./test-fixtures";
import { v1Capabilities, v2Capabilities, v2Statuses, v3Capabilities, v4Capabilities, v5Capabilities, v6Capabilities } from "../capability-fixture";
import { previewRoutingResponse } from "../workspace-preview-data";

const REV = "b".repeat(64);
function client(respond: (url: string, init: Parameters<FetchLike>[1]) => Response) {
  const calls: { url: string; method: string; body?: string }[] = [];
  const fetch: FetchLike = async (url, init) => { calls.push({ url, method: init.method, body: init.body }); return respond(url, init); };
  return { calls, options: { fetch, baseUrl: "http://fake", token: "mock", signal: new AbortController().signal } };
}
const routePreview = () => ({
  order: [
    { provider: "opendesign2", source: [{ kind: "route", index: 0 }, { kind: "group", id: "group-1", index: 0 }, { kind: "rule", id: "r1", index: 0 }] },
    { provider: "commandcode", source: [{ kind: "route", index: 1 }] },
    { provider: "opencode-go", source: [{ kind: "route", index: 2 }] },
  ],
  cut: 2, incompatible: [], reasons: [{ code: "else_branch", path: "groups[0].else" }],
  next_change: { state: "known", at: "2026-11-05T12:00:00+08:00" },
  next_order: [{ provider: "commandcode", source: [{ kind: "route", index: 0 }, { kind: "group", id: "group-1", index: 0 }, { kind: "else", index: 0 }] }],
  pin_expires_at: null,
  cooling_now: [{ provider: "commandcode", retry_at: "2026-11-05T01:00:30Z" }],
});
const deepSource = () => [
  { kind: "route", index: 0 },
  ...Array.from({ length: 4 }, (_, i) => [{ kind: "group", id: `g${i}`, index: 0 }, { kind: "member", index: 0 }]).flat(),
];

describe("routing preview", () => {
  it("posts one bounded read-only request and decodes the route answer", async () => {
    const x = client(() => new Response(JSON.stringify({ route: routePreview() })));
    const result = await previewRouting(x.options, { at: "2026-11-05T10:00:00+08:00", draft: { links: [{ id: "implementer", models: ["m"], model: "m", route: [{ group: "group-1" }], attempts: 2 }] }, subject: { route: "implementer" } });
    expect(x.calls).toEqual([{ url: "http://fake/api/v3/routing/preview", method: "POST", body: JSON.stringify({ at: "2026-11-05T10:00:00+08:00", draft: { links: [{ id: "implementer", models: ["m"], model: "m", route: [{ group: "group-1" }], attempts: 2 }] }, subject: { route: "implementer" } }) }]);
    expect("route" in result && result.route.order.map(i => i.provider)).toEqual(["opendesign2", "commandcode", "opencode-go"]);
    expect("route" in result && result.route.next_change).toEqual({ state: "known", at: "2026-11-05T12:00:00+08:00" });
  });
  it("accepts Go null slices, a fixed order and a null pin expiry", () => {
    const raw = { ...routePreview(), order: null, next_order: null, incompatible: null, reasons: null, cooling_now: null, next_change: null };
    expect(decodeRoutingPreview({ route: raw }, "route")).toEqual({ route: { order: [], next_order: [], incompatible: [], reasons: [], cooling_now: [], next_change: null, pin_expires_at: null, cut: 2 } });
  });
  it("accepts an unlimited cut and rejects a zero or numeric overflow", () => {
    expect(decodeRoutingPreview({ route: { ...routePreview(), cut: -1 } }, "route")).toMatchObject({ route: { cut: -1 } });
    expect(() => decodeRoutingPreview({ route: { ...routePreview(), cut: 0 } }, "route")).toThrow();
    expect(() => decodeRoutingPreview({ route: { ...routePreview(), cut: 5 } }, "route")).toThrow();
  });
  it("accepts the pin provenance only for the requested pin", () => {
    const base = routePreview();
    const pinned = { ...base, order: [{ provider: "commandcode", source: [] }, ...base.order.filter(i => i.provider !== "commandcode")], pin_expires_at: "2026-11-05T12:00:00Z", cooling_now: [{ provider: "commandcode", retry_at: null }] };
    const result = decodeRoutingPreview({ route: pinned }, "route", "commandcode");
    expect("route" in result && result.route.order.map(i => i.provider)).toEqual(["commandcode", "opendesign2", "opencode-go"]);
    expect("route" in result && result.route.pin_expires_at).toBe("2026-11-05T12:00:00Z");
    expect("route" in result && result.route.cooling_now[0].retry_at).toBeNull();
    expect(() => decodeRoutingPreview({ route: pinned }, "route")).toThrow("配置数据无效");
    expect(() => decodeRoutingPreview({ route: pinned }, "route", "opendesign2")).toThrow("配置数据无效");
    const later = { ...base, order: [base.order[0], { provider: "commandcode", source: [] }, base.order[2]] };
    expect(() => decodeRoutingPreview({ route: later }, "route", "commandcode")).toThrow("配置数据无效");
    const notPinnedFirst = { ...base, order: [{ provider: "opendesign2", source: [{ kind: "route", index: 0 }] }, { provider: "commandcode", source: [{ kind: "route", index: 1 }] }] };
    expect(() => decodeRoutingPreview({ route: notPinnedFirst }, "route", "commandcode")).toThrow("配置数据无效");
  });
  it("accepts the nine-step source bound", () => {
    const raw = routePreview();
    raw.order[1] = { provider: "commandcode", source: deepSource() };
    expect(decodeRoutingPreview({ route: raw }, "route")).toMatchObject({ route: { order: [{}, { source: deepSource() }, {}] } });
  });
  it.each([
    ["unknown field", (x: any) => x.extra = 1],
    ["cut 5", (x: any) => x.cut = 5],
    ["duplicate provider", (x: any) => x.order.push(x.order[0])],
    ["source not starting at route", (x: any) => x.order[1].source = [{ kind: "member", index: 0 }]],
    ["group step without id", (x: any) => x.order[0].source[1] = { kind: "group", index: 0 }],
    ["known without at", (x: any) => x.next_change = { state: "known" }],
    ["unknown next change reason", (x: any) => x.next_change = { state: "unavailable", reason: "search_failed" }],
    ["bad provider", (x: any) => x.incompatible = ["Bad Provider"]],
    ["control text in path", (x: any) => x.reasons = [{ code: "else_branch", path: "a\u0007" }]],
    ["unknown preview reason", (x: any) => x.reasons = [{ code: "schedule_error", path: "groups[0].else" }]],
    ["impossible date", (x: any) => x.cooling_now[0].retry_at = "2026-02-30T00:00:00Z"],
    ["missing pin expiry", (x: any) => { delete x.pin_expires_at }],
    ["impossible pin expiry", (x: any) => x.pin_expires_at = "2026-02-30T00:00:00Z"],
    ["missing cooling retry", (x: any) => { delete x.cooling_now[0].retry_at }],
    ["source over nine steps", (x: any) => x.order[1].source = [...deepSource(), { kind: "member", index: 0 }]],
    ["step index over 31", (x: any) => x.order[1].source = [{ kind: "route", index: 0 }, { kind: "member", index: 32 }]],
    ["empty source without a pin", (x: any) => x.order[1].source = []],
  ])("rejects %s", (_name, change) => {
    const raw = routePreview(); change(raw);
    expect(() => decodeRoutingPreview({ route: raw }, "route")).toThrow("配置数据无效");
  });
  it("passes the requested pin into the decoder", async () => {
    const base = routePreview();
    const raw = { ...base, order: [{ provider: "commandcode", source: [] }, ...base.order.filter(i => i.provider !== "commandcode")] };
    const x = client(() => new Response(JSON.stringify({ route: raw })));
    const result = await previewRouting(x.options, { at: "2026-11-05T10:00:00+08:00", draft: {}, subject: { route: "implementer", pin: "commandcode" } });
    expect("route" in result && result.route.order[0]).toEqual({ provider: "commandcode", source: [] });
  });
  it("decodes group and schedule subjects and rejects a mismatched answer", () => {
    expect(decodeRoutingPreview({ group: { order: [], next_change: { state: "none_until", checked_until: "2027-11-05T00:00:00Z" } } }, "group")).toEqual({ group: { order: [], next_change: { state: "none_until", checked_until: "2027-11-05T00:00:00Z" } } });
    const groupOrder = [{ provider: "a", source: [{ kind: "group", id: "group-1", index: 0 }, { kind: "member", index: 0 }] }];
    expect(decodeRoutingPreview({ group: { order: groupOrder, next_change: null } }, "group")).toEqual({ group: { order: groupOrder, next_change: null } });
    const schedule = { active: true, trace: { path: "when", kind: "all", matched: true, children: [{ path: "when.all[0]", kind: "weekday", matched: true }] }, next_change: { state: "unavailable", reason: "search_limit" } };
    expect(decodeRoutingPreview({ schedule }, "schedule")).toEqual({ schedule });
    expect(decodeRoutingPreview({ schedule: { ...schedule, next_change: null } }, "schedule")).toEqual({ schedule: { ...schedule, next_change: null } });
    expect(() => decodeRoutingPreview({ route: routePreview() }, "group")).toThrow();
    expect(() => decodeRoutingPreview({ group: { order: groupOrder, next_change: null, next_order: [], reasons: [] } }, "group")).toThrow();
    expect(() => decodeRoutingPreview({ group: { order: [{ provider: "a", source: [{ kind: "route", index: 0 }] }], next_change: null } }, "group")).toThrow();
    expect(() => decodeRoutingPreview({ group: { order: [{ provider: "a", source: [] }], next_change: null } }, "group")).toThrow();
  });
  it("accepts the browser preview group response with its real group first step", () => {
    const response = previewRoutingResponse({ group: "auto" }, { state: "known", at: "2026-10-26T12:00:00+08:00" });
    const decoded = decodeRoutingPreview(response, "group");
    expect("group" in decoded && decoded.group.order).toEqual([
      { provider: "a", source: [{ kind: "group", id: "auto", index: 0 }, { kind: "rule", id: "peak", index: 0 }] },
    ]);
  });
  it("refuses an invalid subject or an oversized draft before any request", async () => {
    const x = client(() => new Response("{}"));
    await expect(previewRouting(x.options, { at: "now", draft: {}, subject: { route: "implementer" } })).rejects.toThrow();
    await expect(previewRouting(x.options, { at: "2026-11-05T10:00:00Z", draft: {}, subject: { group: "g", schedule: "s" } as any })).rejects.toThrow();
    await expect(previewRouting(x.options, { at: "2026-11-05T10:00:00Z", draft: { schedules: Array.from({ length: 3000 }, (_, i) => ({ id: `s${i}`, name: "x".repeat(100), timezone: "UTC", when: { weekday: [1] } })) }, subject: { schedule: "s1" } })).rejects.toThrow();
    expect(x.calls).toHaveLength(0);
  });
});

describe("pin and unpin", () => {
  // The literal keeps digits a JS number would round away.
  const receipt = (pin: unknown, current = "commandcode") => JSON.stringify({ endpoint: "implementer", previous: "opendesign2", current, changed: true, generation: 0, selected_at: "2026-11-05T01:00:00Z", finishing_sessions: { opendesign2: 1 }, pin }).replace('"generation":0', '"generation":9007199254740993');
  it("pins with the published revision and keeps int64 generation digits", async () => {
    const x = client(() => new Response(receipt({ provider: "commandcode", pinned_at: "2026-11-05T01:00:00Z", expires_at: "2026-11-05T04:00:00Z" })));
    const r = await pinProvider(x.options, "implementer", "commandcode", REV);
    expect(x.calls).toEqual([{ url: "http://fake/api/v3/endpoints/implementer/selection", method: "POST", body: JSON.stringify({ provider: "commandcode", config_revision: REV }) }]);
    expect(r).toMatchObject({ generation: "9007199254740993", pin: { provider: "commandcode", expires_at: "2026-11-05T04:00:00Z" } });
  });
  it("unpins with DELETE and an empty body", async () => {
    const x = client(() => new Response(receipt(null, "opendesign2")));
    expect((await unpinProvider(x.options, "implementer")).pin).toBeNull();
    expect(x.calls).toEqual([{ url: "http://fake/api/v3/endpoints/implementer/selection", method: "DELETE", body: undefined }]);
  });
  it("surfaces a stale revision as a config conflict and rejects a receipt for another provider", async () => {
    const stale = client(() => new Response('{"error":{"code":"config_revision_conflict","message":"PRIVATE"}}', { status: 409 }));
    await expect(pinProvider(stale.options, "implementer", "commandcode", REV)).rejects.toBeInstanceOf(ConfigConflictError);
    const other = client(() => new Response(receipt({ provider: "opencode-go", pinned_at: "2026-11-05T01:00:00Z", expires_at: null })));
    await expect(pinProvider(other.options, "implementer", "commandcode", REV)).rejects.toThrow("配置数据无效");
    const extra = client(() => new Response(receipt(null, "opendesign2").replace("{", '{"future":true,')));
    await expect(unpinProvider(extra.options, "implementer")).rejects.toThrow("配置数据无效");
  });
});

describe("provider recency and capabilities", () => {
  it("reads recency and keeps unknown explicit", async () => {
    const x = client(() => new Response(JSON.stringify({ oldest_record_at: "2026-10-22T00:00:00Z", items: [{ model: "m", provider: "a", last_used_at: "2026-11-05T00:00:00Z" }], truncated: false })));
    expect(await getProviderRecency(x.options)).toEqual({ oldest_record_at: "2026-10-22T00:00:00Z", items: [{ model: "m", provider: "a", last_used_at: "2026-11-05T00:00:00Z" }], truncated: false });
    expect(x.calls).toEqual([{ url: "http://fake/api/v3/usage/provider-recency", method: "GET", body: undefined }]);
    const empty = client(() => new Response('{"oldest_record_at":null,"items":[],"truncated":false}'));
    expect((await getProviderRecency(empty.options)).oldest_record_at).toBeNull();
  });
  it.each([
    ["duplicate pair", { oldest_record_at: "2026-10-22T00:00:00Z", items: [{ model: "m", provider: "a", last_used_at: "2026-11-05T00:00:00Z" }, { model: "m", provider: "a", last_used_at: "2026-11-04T00:00:00Z" }], truncated: false }],
    ["items without oldest", { oldest_record_at: null, items: [{ model: "m", provider: "a", last_used_at: "2026-11-05T00:00:00Z" }], truncated: false }],
    ["too many items", { oldest_record_at: "2026-10-22T00:00:00Z", items: Array.from({ length: 4097 }, (_, i) => ({ model: "m", provider: `p${i}`, last_used_at: "2026-11-05T00:00:00Z" })), truncated: true }],
  ])("rejects recency with %s", async (_name, body) => {
    const x = client(() => new Response(JSON.stringify(body)));
    await expect(getProviderRecency({ ...x.options })).rejects.toThrow();
  });
  it("accepts only exact v4 capabilities", async () => {
    const v4 = client(() => new Response(JSON.stringify(v4Capabilities)));
    expect(await readCapabilities(v4.options)).toEqual(v4Capabilities);
    for (const older of [v1Capabilities, v2Capabilities, v3Capabilities]) {
      const clientFor = client(() => new Response(JSON.stringify(older)));
      await expect(readCapabilities(clientFor.options)).rejects.toThrow();
    }
    const future = client(() => new Response(JSON.stringify({ ...v4Capabilities, version: 5 })));
    await expect(readCapabilities(future.options)).rejects.toThrow();
  });
  it("requires the exact v4 fields, status set and capacity declaration", () => {
    const swapped = [...v2Statuses]; [swapped[6], swapped[7]] = [swapped[7], swapped[6]];
    const duplicate500 = [...v2Statuses]; duplicate500[9] = 500;
    const cases: unknown[] = [
      v1Capabilities,
      v2Capabilities,
      v3Capabilities,
      { ...v4Capabilities, version: 5 },
      { ...v4Capabilities, max_attempts: 2 },
      { ...v4Capabilities, default_attempts: 3 },
      { ...v4Capabilities, retryable_statuses: v2Statuses.slice(0, -1) },
      { ...v4Capabilities, retryable_statuses: [...v2Statuses.slice(0, 6), 409, ...v2Statuses.slice(6)] },
      { ...v4Capabilities, retryable_statuses: [...v2Statuses.slice(0, 8), 499, ...v2Statuses.slice(8)] },
      { ...v4Capabilities, retryable_statuses: swapped },
      { ...v4Capabilities, retryable_statuses: duplicate500 },
      { ...v4Capabilities, retryable_statuses: v2Statuses.filter(status => status !== 404) },
      { ...v4Capabilities, extra: true },
      { ...v4Capabilities, limits: null },
      { ...v4Capabilities, limits: {} },
      { ...v4Capabilities, limits: { ...v4Capabilities.limits, units: ["tokens", "requests"] } },
      { ...v4Capabilities, limits: { ...v4Capabilities.limits, windows: ["minute", "second"] } },
      { ...v4Capabilities, limits: { ...v4Capabilities.limits, max_rates: 5 } },
      { ...v4Capabilities, limits: { ...v4Capabilities.limits, max_concurrency: 2048 } },
      { ...v4Capabilities, limits: { ...v4Capabilities.limits, max_global_concurrency: 129 } },
      { ...v4Capabilities, limits: { ...v4Capabilities.limits, extra: true } },
      { version: 4, max_attempts: 4, default_attempts: 2, retryable_statuses: v2Statuses },
    ];
    for (const value of cases) expect(() => decodeCapabilities(value)).toThrow();
    const decoded = decodeCapabilities(v4Capabilities);
    expect(Object.keys(decoded).sort()).toEqual(["default_attempts", "limits", "max_attempts", "retryable_statuses", "version"]);
    expect(decoded).toEqual(v4Capabilities);
  });
  it("accepts exact v6 with the required unlimited policy value and keeps v5 unlimited-free", () => {
    const decoded = decodeCapabilities(v6Capabilities);
    expect(decoded).toEqual(v6Capabilities);
    expect(Object.keys(decoded).sort()).toEqual(["allocation", "default_attempts", "limits", "max_attempts", "retryable_statuses", "unlimited_attempts", "version"]);
    expect(decodeCapabilities(v5Capabilities)).toEqual(v5Capabilities);
    const missing = { ...v6Capabilities } as Record<string, unknown>;
    delete missing.unlimited_attempts;
    for (const value of [
      missing,
      { ...v6Capabilities, unlimited_attempts: 0 },
      { ...v6Capabilities, unlimited_attempts: -2 },
      { ...v5Capabilities, unlimited_attempts: -1 },
      { ...v6Capabilities, version: 5 },
      { ...v6Capabilities, allocation: undefined },
    ]) expect(() => decodeCapabilities(value)).toThrow();
  });
});

describe("snapshot routing object", () => {
  const routing = () => ({
    plan: [{ provider: "a", source: [{ kind: "route", index: 0 }] }], attempts: 2,
    pin: { provider: "b", pinned_at: "2026-11-05T01:00:00Z", expires_at: null }, primary: { provider: "b", by: "pin" },
    unavailable: [], next_change: null, schedule_errors: null,
  });
  it("decodes pin, primary and a fixed order", () => {
    expect(decodeSelectionRouting(routing())).toMatchObject({ attempts: 2, pin: { provider: "b", expires_at: null }, primary: { by: "pin" }, schedule_errors: [] });
  });
  it("requires a primary object and accepts an absent selection", () => {
    expect(decodeSelectionRouting({ ...routing(), pin: null, attempts: 4, primary: { provider: "", by: "plan" }, unavailable: [{ provider: "a", reason: "credential_unavailable" }] })).toMatchObject({ pin: null, attempts: 4, primary: { provider: "", by: "plan" }, unavailable: [{ provider: "a", reason: "credential_unavailable" }] });
    expect(decodeSelectionRouting({ ...routing(), attempts: 1 })).toMatchObject({ attempts: 1 });
    expect(decodeSelectionRouting({ ...routing(), attempts: -1 })).toMatchObject({ attempts: -1 });
    expect(() => decodeSelectionRouting({ ...routing(), attempts: 0 })).toThrow();
    expect(() => decodeSelectionRouting({ ...routing(), attempts: 5 })).toThrow();
    expect(() => decodeSelectionRouting({ ...routing(), primary: null })).toThrow();
    const raw = routing(); delete (raw as any).primary;
    expect(() => decodeSelectionRouting(raw)).toThrow();
  });
  it("bounds plan provenance and schedule error codes", () => {
    const deep = deepSource();
    const raw = { ...routing(), plan: [{ provider: "a", source: deep }], schedule_errors: [{ schedule: "s", group: "g", reason: "schedule_unavailable" }] };
    expect(decodeSelectionRouting(raw)).toMatchObject({ plan: [{ source: deep }], schedule_errors: [{ reason: "schedule_unavailable" }] });
    expect(() => decodeSelectionRouting({ ...raw, plan: [{ provider: "a", source: [] }] })).toThrow();
    expect(() => decodeSelectionRouting({ ...raw, plan: [{ provider: "a", source: [{ kind: "group", id: "g", index: 0 }] }] })).toThrow();
    expect(() => decodeSelectionRouting({ ...raw, schedule_errors: [{ schedule: "s", group: "g", reason: "schedule_failed" }] })).toThrow();
  });
  it("accepts contract-valid expanded arrays beyond the configured group count", () => {
    // Five failover groups with 16+16+16+16+1 members expand to 65 providers.
    const expanded = [16, 16, 16, 16, 1].flatMap((size, group) => Array.from({ length: size }, (_, member) => ({
      provider: `p${[16, 16, 16, 16, 1].slice(0, group).reduce((n, s) => n + s, 0) + member}`,
      source: [{ kind: "route", index: 0 }, { kind: "group", id: `g${group}`, index: 0 }, { kind: "member", index: member }],
    })));
    expect(expanded).toHaveLength(65);
    const preview = {
      order: expanded, cut: 4,
      incompatible: Array.from({ length: 65 }, (_, i) => `p${i}`),
      reasons: Array.from({ length: 65 }, (_, i) => ({ code: "else_branch", path: `groups[${i}].else` })),
      next_change: null, next_order: expanded, pin_expires_at: null,
      cooling_now: Array.from({ length: 65 }, (_, i) => ({ provider: `p${i}`, retry_at: null })),
    };
    const decoded = decodeRoutingPreview({ route: preview }, "route");
    expect("route" in decoded && decoded.route.order).toHaveLength(65);
    expect("route" in decoded && decoded.route.next_order).toHaveLength(65);
    expect("route" in decoded && decoded.route.incompatible).toHaveLength(65);
    expect("route" in decoded && decoded.route.reasons).toHaveLength(65);
    expect("route" in decoded && decoded.route.cooling_now).toHaveLength(65);

    const selection = {
      ...routing(), plan: expanded,
      unavailable: Array.from({ length: 65 }, (_, i) => ({ provider: `p${i}`, reason: "credential_unavailable" })),
      schedule_errors: Array.from({ length: 160 }, (_, i) => ({ schedule: `s${i % 5}`, group: `g${Math.floor(i / 5)}`, reason: "schedule_unavailable" })),
    };
    const routed = decodeSelectionRouting(selection);
    expect(routed.plan).toHaveLength(65);
    expect(routed.unavailable).toHaveLength(65);
    expect(routed.schedule_errors).toHaveLength(160);

    const snapshot = hotSnapshotFixture() as unknown as { selections: { routing?: unknown }[] };
    snapshot.selections[0].routing = selection;
    const whole = decodeSnapshot(snapshot);
    expect(whole.selections[0].routing?.plan).toHaveLength(65);
    expect(whole.selections[0].routing?.unavailable).toHaveLength(65);
    expect(whole.selections[0].routing?.schedule_errors).toHaveLength(160);
  });
  it.each([
    ["attempts 5", (x: any) => x.attempts = 5],
    ["unknown by", (x: any) => x.primary.by = "manual"],
    ["legacy target_group", (x: any) => x.target_group = { id: "g" }],
    ["unknown next change reason", (x: any) => x.next_change = { state: "unavailable", reason: "search_failed" }],
    ["missing pin", (x: any) => { delete x.pin }],
  ])("rejects %s", (_name, change) => {
    const raw = routing(); change(raw);
    expect(() => decodeSelectionRouting(raw)).toThrow();
  });
});
