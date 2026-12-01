import { describe, expect, it } from "vitest";
import { buildConfigPut, decodeConfig, configIssues, declaredLimits, providerImpact, removeUncoveredModels, modelReferences, getConfig, putConfig, postModel, validBaseURL, reachableProviders, policyReferences, ConfigUpgradeRequiredError } from "../../src/control/config-client";
import type { FetchLike } from "../../src/control/api/client";

import { configFixture } from "../config-fixture";
describe("redacted configuration boundary", () => {
  it.each(["9223372036854775807", "0.123456789123456789"])("GET with opaque number %s can save another field without sending body back", async number => {
    const rawBody = `{"${number.includes(".") ? "temperature" : "seed"}":${number},"extension":{"__proto__":{"polluted":true},"constructor":{"prototype":{"polluted":true}},"array":[null,[${number}]]}}`;
    const wire = JSON.stringify(configFixture()).replace(JSON.stringify(configFixture().links[0].body), rawBody);
    let written = "";
    const options = { baseUrl: "http://fake", token: "mock", signal: new AbortController().signal, fetch: async (_url: string, init: Parameters<FetchLike>[1]) => {
      if (init.method === "GET") return new Response(wire);
      written = init.body!; return new Response(JSON.stringify({ revision: "b".repeat(64), warnings: [], selections: {} }));
    } };
    const base = await getConfig(options), draft = structuredClone(base); draft.models[0].name = "renamed";
    await putConfig(options, buildConfigPut(base, draft));
    expect(JSON.parse(written).models[0].name).toBe("renamed");
    expect(JSON.parse(written).links[0]).not.toHaveProperty("body");
    expect(({} as any).polluted).toBeUndefined();
  });
  it("roundtrips ordered whole document, keeps every saved credential and opaque fields, without mutating the base", () => {
    const base = decodeConfig(configFixture()); const draft = structuredClone(base);
    draft.links[0].attempts = 3;
    const put = buildConfigPut(base, draft);
    expect(put.links[0]).toEqual({ id: "build", models: ["big", "small"], model: "big", route: [{ provider: "a" }], attempts: 3 });
    expect(put.router_version).toBe(6);
    expect(put.base_revision).toBe(base.revision);
    expect(put.providers.map(p => p.protocol)).toEqual(["openai-chat", "openai-chat", "openai-chat"]);
    expect(put.providers.map(p => p.auth)).toEqual([{ type: "keep" }, { type: "keep" }, { type: "keep" }]);
    expect(put.links[0]).not.toHaveProperty("body");
    expect(put.providers[0]).not.toHaveProperty("openrouter_quantizations");
    expect(put.links[0]).not.toHaveProperty("providers"); expect(base.links[0].attempts).toBe(2);
    expect(JSON.stringify(put)).not.toMatch(/has_key|key_hint|presets|revision.*revision/);
  });
  it("only accepts a new key through the explicit ephemeral credential argument", () => {
    const base = decodeConfig(configFixture());
    expect(buildConfigPut(base, base, { a: { type: "api", key: "ephemeral-secret" } }).providers[0].auth).toEqual({ type: "api", key: "ephemeral-secret" });
    expect(JSON.stringify(base)).not.toContain("ephemeral-secret");
    expect(buildConfigPut(base, base, { c: { type: "opencode", ref: "other" } }).providers[2].auth).toEqual({ type: "opencode", ref: "other" });
  });
  it.each([
    (x: any) => x.providers[0].auth.key = "PRIVATE",
    (x: any) => x.models[0].context_limit = "200000",
    (x: any) => x.providers[0].auth.has_key = "yes",
    (x: any) => x.providers[0].auth.type = ["api"],
    (x: any) => x.links[0].body = [],
    (x: any) => x.models[0].context_limit = Number.MAX_SAFE_INTEGER + 1,
    (x: any) => x.revision = "bad",
  ])("rejects malformed GET without reflecting values", change => {
    const x = configFixture(); change(x); expect(() => decodeConfig(x)).toThrow("配置数据无效");
  });
  it("validates ids, limits, references, coverage, URL, TTL and nonempty lists using safe fixed errors", () => {
    for (const change of [
      (x: any) => x.links[0].id = "Control", (x: any) => x.links[0].models = [],
      (x: any) => x.links[0].model = "missing",
      (x: any) => x.providers[1].base_url = "http://evil.invalid", (x: any) => x.providers[1].cache_ttl_seconds = 1.5,
      (x: any) => x.models[0].output_limit = 300000, (x: any) => x.models.push(x.models[0]),
    ]) { const x = decodeConfig(configFixture()); change(x); expect(configIssues(x).length).toBeGreaterThan(0); expect(() => buildConfigPut(decodeConfig(configFixture()), x)).toThrow(); }
    const base = decodeConfig(configFixture());
    expect(() => buildConfigPut(base, base, { a: { type: "opencode", ref: "{PRIVATE}" } })).toThrow();
    expect(() => buildConfigPut(base, base, { a: { type: "env", env: "BAD-NAME" } })).toThrow();
    const changed = structuredClone(base); changed.models.push(...Array.from({ length: 1100 }, (_, i) => ({ id: `m${i}`, name: "x".repeat(256), context_limit: 10, output_limit: 1 }))); expect(() => buildConfigPut(base, changed)).toThrow();
  });
  it("computes determining models, references and provider-removal consequences without inventing link deletion", () => {
    const base = decodeConfig(configFixture());
    expect(declaredLimits(base, base.links[0])).toMatchObject({ context: 50000, output: 5000, contextModels: ["small"], outputModels: ["small"] });
    expect(modelReferences(base, "big")).toEqual({ providers: ["a"], links: ["build"] });
    const next = structuredClone(base); next.providers = next.providers.filter(p => p.id !== "a");
    const impact = providerImpact(base, next); expect(impact).toEqual([{ link: "build", models: ["big"] }]);
    const fixed = removeUncoveredModels(next, impact); expect(fixed.links[0]).toMatchObject({ models: ["small"], model: "small" });
    next.providers = []; expect(() => removeUncoveredModels(next, providerImpact(base, next))).toThrow("模型列表会变空");
  });
  it("rejects credential extra fields rather than forwarding accidental saved/private fields", () => {
    const base = decodeConfig(configFixture());
    expect(() => buildConfigPut(base, base, { a: { type: "opencode", ref: "valid", key: "PRIVATE" } as any })).toThrow("配置数据无效");
  });
  it("builds an explicitly shaped private request without forwarding uneditable body", () => {
    const base = decodeConfig(configFixture()), draft = structuredClone(base);
    (draft.providers[0] as any).unexpected = "PRIVATE";
    expect(JSON.stringify(buildConfigPut(base, draft))).not.toContain("PRIVATE");
    (draft.links[0] as any).body = { temperature: 0.5 }; expect(buildConfigPut(base, draft).links[0]).not.toHaveProperty("body");
  });
  it("uses exact v3 GET/PUT/model routes and validates safe typed success receipts", async () => {
    const calls: { url: string; method: string; body?: string }[] = [];
    const fetch: FetchLike = async (url, init) => {
      calls.push({ url, method: init.method, body: init.body });
      return new Response(JSON.stringify(init.method === "GET" ? configFixture() : init.method === "PUT" ? { revision: "b".repeat(64), warnings: ["build 的当前提供商已变化"], selections: {} } : { endpoint: "build", previous_model: "big", model: "small", changed: true, provider: null, generation: null, revision: "b".repeat(64) }));
    };
    const options = { fetch, baseUrl: "http://fake", token: "not-a-real-token", signal: new AbortController().signal };
    const base = await getConfig(options);
    expect(await putConfig(options, buildConfigPut(base, base))).toEqual({ revision: "b".repeat(64), warnings: ["build 的当前提供商已变化"], selections: {} });
    await postModel(options, "build", "small");
    expect(calls.map(c => [c.url, c.method])).toEqual([["http://fake/api/v3/config", "GET"], ["http://fake/api/v3/config", "PUT"], ["http://fake/api/v3/endpoints/build/model", "POST"]]);
    expect(JSON.parse(calls[2].body!)).toEqual({ model: "small" });
    await expect(putConfig({ ...options, fetch: async () => new Response('{"revision":"b","warnings":[],"key":"PRIVATE"}') }, buildConfigPut(base, base))).rejects.toThrow("配置数据无效");
  });
  it.each([400, 409, 500])("discards HTTP %i bodies without decoding or reflecting private error text", async status => {
    const body = new ReadableStream<Uint8Array>({ start(c) { c.enqueue(new TextEncoder().encode("PRIVATE_KEY_ECHO")); } });
    const options = { fetch: async () => ({ status, ok: false, body }), baseUrl: "http://fake", token: "mock", signal: new AbortController().signal };
    const base = decodeConfig(configFixture());
    await expect(putConfig(options, buildConfigPut(base, base))).rejects.toThrow(`http_${status}`);
    expect(await body.getReader().read()).toMatchObject({ done: true });
  });
  it("does not normalize unsafe lookalike local addresses or invalid API paths into accepted URLs", () => {
    for (const url of ["http://127.1/v1", "http://2130706433/v1", "http://127.0.0.1\\@evil.invalid", "https://example.invalid/v1?", "https://example.invalid/a/../v1", "https://example.invalid/a%2fv1", " https://example.invalid", "https://example.invalid/\n", "http://localhost:0/v1"]) expect(validBaseURL(url), url).toBe(false);
    for (const url of ["https://example.invalid/v1", "http://127.0.0.1:1234/v1", "http://localhost:1234/v1"]) expect(validBaseURL(url)).toBe(true);
  });
  it("treats credential map entries as own properties even for a valid provider id named constructor", () => {
    const raw = configFixture(); raw.providers[0].id = "constructor"; raw.links[0].route[0] = { provider: "constructor" };
    const base = decodeConfig(raw); expect(buildConfigPut(base, base).providers[0].auth).toEqual({ type: "keep" });
  });
});

describe("provider and model limits", () => {
  it("decodes the required effective global maximum and optional limits at both provider scopes", () => {
    const raw: any = configFixture();
    raw.max_concurrent_requests = 64;
    raw.providers[0].limits = { concurrency: 2, rates: [{ unit: "requests", per: "minute", limit: 60 }, { unit: "tokens", per: "minute", limit: 4_000_000 }] };
    raw.providers[0].models[0].limits = { concurrency: 1 };
    raw.providers[0].models[1].limits = { rates: [{ unit: "tokens", per: "second", limit: 1_000 }] };
    const doc = decodeConfig(raw);
    expect(doc.max_concurrent_requests).toBe(64);
    expect(doc.providers[0].limits).toEqual(raw.providers[0].limits);
    expect(doc.providers[0].models[0].limits).toEqual({ concurrency: 1 });
    expect(doc.providers[0].models[1].limits).toEqual({ rates: [{ unit: "tokens", per: "second", limit: 1_000 }] });
    expect(doc.providers[1]).not.toHaveProperty("limits");
    expect(doc.providers[1].models[0]).not.toHaveProperty("limits");
  });
  it.each([
    ["missing global maximum", (x: any) => delete x.max_concurrent_requests],
    ["global maximum 0", (x: any) => x.max_concurrent_requests = 0],
    ["global maximum 129", (x: any) => x.max_concurrent_requests = 129],
    ["fractional global maximum", (x: any) => x.max_concurrent_requests = 32.5],
    ["null limits", (x: any) => x.providers[0].limits = null],
    ["empty limits sentinel on GET", (x: any) => x.providers[0].limits = {}],
    ["empty rates sentinel on GET", (x: any) => x.providers[0].limits = { rates: [] }],
    ["unknown limits field", (x: any) => x.providers[0].limits = { concurrency: 2, extra: true }],
    ["concurrency 0", (x: any) => x.providers[0].limits = { concurrency: 0 }],
    ["concurrency 1025", (x: any) => x.providers[0].limits = { concurrency: 1025 }],
    ["fractional concurrency", (x: any) => x.providers[0].limits = { concurrency: 1.5 }],
    ["five rates", (x: any) => x.providers[0].limits = { rates: Array.from({ length: 5 }, (_, i) => ({ unit: "requests", per: "second", limit: i + 1 })) }],
    ["unknown unit", (x: any) => x.providers[0].limits = { rates: [{ unit: "images", per: "minute", limit: 1 }] }],
    ["unknown window", (x: any) => x.providers[0].limits = { rates: [{ unit: "requests", per: "hour", limit: 1 }] }],
    ["zero rate limit", (x: any) => x.providers[0].limits = { rates: [{ unit: "requests", per: "minute", limit: 0 }] }],
    ["requests rate over 1,000,000", (x: any) => x.providers[0].limits = { rates: [{ unit: "requests", per: "minute", limit: 1_000_001 }] }],
    ["tokens rate over 1,000,000,000", (x: any) => x.providers[0].limits = { rates: [{ unit: "tokens", per: "minute", limit: 1_000_000_001 }] }],
    ["duplicate unit/window pair", (x: any) => x.providers[0].limits = { rates: [
      { unit: "requests", per: "minute", limit: 60 },
      { unit: "requests", per: "minute", limit: 60 },
    ] }],
    ["unknown rate field", (x: any) => x.providers[0].limits = { rates: [{ unit: "requests", per: "minute", limit: 60, extra: true }] }],
    ["missing rate limit", (x: any) => x.providers[0].limits = { rates: [{ unit: "requests", per: "minute" }] }],
    ["model limits on an unknown field", (x: any) => x.providers[0].models[0].limits = { concurrency: 1, extra: true }],
  ])("rejects malformed limits: %s", (_name, change) => {
    const raw = configFixture(); change(raw);
    expect(() => decodeConfig(raw)).toThrow("配置数据无效");
  });
  it("always sends explicit limits at both levels, keeps them across a rename, and clears with empty objects", () => {
    const base = decodeConfig(configFixture());
    const draft = structuredClone(base);
    draft.providers[0].name = "改名后的提供商";
    draft.providers[0].models[0].upstream = "renamed-upstream";
    draft.providers[0].limits = { concurrency: 3, rates: [{ unit: "requests", per: "second", limit: 2 }] };
    draft.providers[0].models[0].limits = { concurrency: 1 };
    const put = buildConfigPut(base, draft);
    expect(put.max_concurrent_requests).toBe(32);
    expect(put.providers[0]).toMatchObject({
      name: "改名后的提供商",
      limits: { concurrency: 3, rates: [{ unit: "requests", per: "second", limit: 2 }] },
      models: [{ model: "big", upstream: "renamed-upstream", limits: { concurrency: 1 } }, { model: "small", limits: {} }],
    });
    expect(put.providers[1].limits).toEqual({});
    expect(put.providers[1].models[0].limits).toEqual({});
    expect(put.providers[2].models[0].limits).toEqual({});

    draft.providers[0].limits = {};
    draft.providers[0].models[0].limits = { rates: [] };
    const cleared = buildConfigPut(base, draft);
    expect(cleared.providers[0].limits).toEqual({});
    expect(cleared.providers[0].models[0].limits).toEqual({});
  });
  it("carries the global maximum from the draft, defaults an absent value to 32, and rejects an invalid draft", () => {
    const base = decodeConfig(configFixture());
    const raised = structuredClone(base); raised.max_concurrent_requests = 128;
    expect(buildConfigPut(base, raised).max_concurrent_requests).toBe(128);
    const absent = structuredClone(base) as any; delete absent.max_concurrent_requests;
    expect(buildConfigPut(base, absent).max_concurrent_requests).toBe(32);
    for (const value of [0, 129, 1.5]) {
      const invalid = structuredClone(base); invalid.max_concurrent_requests = value;
      expect(() => buildConfigPut(base, invalid)).toThrow("配置数据无效");
    }
    const badLimits = structuredClone(base);
    badLimits.providers[0].limits = { concurrency: 0 };
    expect(() => buildConfigPut(base, badLimits)).toThrow("配置数据无效");
    const duplicate = structuredClone(base);
    duplicate.providers[0].limits = { rates: [
      { unit: "tokens", per: "second", limit: 100 },
      { unit: "tokens", per: "second", limit: 200 },
    ] };
    expect(() => buildConfigPut(base, duplicate)).toThrow("配置数据无效");
  });
});

const policyFixture = () => {
  const raw: any = configFixture();
  raw.providers[1].models.push({ model: "big" });
  raw.schedules = [{ id: "dp-peak", name: "DeepSeek 高峰", timezone: "Asia/Shanghai", when: { all: [{ weekday: [1, 2, 3, 4, 5] }, { time: { start: "09:00", end: "12:00" } }] } }];
  raw.groups = [
    { id: "peak", name: "高峰改道", kind: "rules", rules: [{ id: "r1", if: "dp-peak", then: { provider: "b" } }], else: { provider: "a" } },
    { id: "pair", name: "两个都试", kind: "failover", members: [{ provider: "a" }, { group: "peak" }] },
  ];
  raw.links[0].route = [{ group: "pair" }, { provider: "b" }];
  raw.links[0].attempts = 3;
  return raw;
};
describe("router document version 5", () => {
  it("roundtrips schedules, groups, route and attempts exactly and never sends selections", () => {
    const raw = policyFixture(), base = decodeConfig(raw), put = buildConfigPut(base, base);
    expect(put.schedules).toEqual(raw.schedules);
    expect(put.groups).toEqual(raw.groups);
    expect(put.links[0]).toMatchObject({ route: raw.links[0].route, attempts: 3 });
    expect(put).not.toHaveProperty("selections");
    expect(put).not.toHaveProperty("target_groups");
    expect(put.links[0]).not.toHaveProperty("failover");
  });
  it("roundtrips the unlimited policy value and still rejects numeric zero and five", () => {
    const raw: any = configFixture();
    raw.links[0].attempts = -1;
    const base = decodeConfig(raw);
    expect(base.links[0]!.attempts).toBe(-1);
    expect(configIssues(base)).toEqual([]);
    expect(buildConfigPut(base, base).links[0]!.attempts).toBe(-1);
    for (const attempts of [0, 5]) {
      const bad: any = configFixture();
      bad.links[0].attempts = attempts;
      expect(() => decodeConfig(bad)).toThrow("配置数据无效");
    }
  });
  it("preserves Core's empty group and schedule display names verbatim", () => {
    const raw = policyFixture();
    raw.schedules[0].name = "";
    raw.groups.push({ id: "alloc", name: "", kind: "allocation", mode: "balanced", members: [{ provider: "a" }, { provider: "b" }] });
    for (const group of raw.groups) group.name = "";
    const base = decodeConfig(raw);
    expect(base.schedules.map(s => s.name)).toEqual([""]);
    expect(base.groups.map(g => [g.kind, g.name])).toEqual([["rules", ""], ["failover", ""], ["allocation", ""]]);
    const put = buildConfigPut(base, base);
    expect(put.schedules.map(s => s.name)).toEqual([""]);
    expect(put.groups.map(g => g.name)).toEqual(["", "", ""]);
  });
  it.each([
    ["missing schedule name", (x: any) => delete x.schedules[0].name],
    ["null schedule name", (x: any) => x.schedules[0].name = null],
    ["non-string group name", (x: any) => x.groups[0].name = 7],
    ["control character group name", (x: any) => x.groups[0].name = "a\u0000b"],
    ["overlong schedule name", (x: any) => x.schedules[0].name = "x".repeat(257)],
    ["overlong group name", (x: any) => x.groups[0].name = "x".repeat(257)],
    ["unknown schedule field", (x: any) => x.schedules[0].extra = true],
    ["unknown group field", (x: any) => x.groups[0].extra = true],
    ["invalid schedule id", (x: any) => x.schedules[0].id = "Day"],
    ["invalid group id", (x: any) => x.groups[0].id = "peak!"],
  ])("still rejects malformed policy display names and fields: %s", (_name, change) => {
    const raw = policyFixture(); change(raw);
    expect(() => decodeConfig(raw)).toThrow("配置数据无效");
  });
  it("treats an omitted route as empty and keeps the conversion report text", () => {
    const raw: any = configFixture(); delete raw.links[0].route;
    raw.conversion = { from_version: 4, converted_at: "2026-11-05T01:00:00Z", dropped_members: { "group-1": ["c"] }, unused_failover: null, merged_schedules: {}, routes: { build: { route: [{ provider: "a" }], attempts: 2 } } };
    const doc = decodeConfig(raw);
    expect(doc.links[0].route).toEqual([]);
    expect(doc.conversion).toMatchObject({ from_version: 4, dropped_members: { "group-1": ["c"] }, unused_failover: {} });
    expect(doc.conversionText).toBe(JSON.stringify(raw.conversion));
  });
  it.each([
    ["target_groups", (x: any) => x.target_groups = []],
    ["links[].failover", (x: any) => x.links[0].failover = { enabled: true, providers: ["a", "b"] }],
    ["links[].target_group", (x: any) => x.links[0].target_group = "auto"],
    ["links[].providers", (x: any) => x.links[0].providers = ["a"]],
    ["missing schedules", (x: any) => delete x.schedules],
  ])("reports an older Core for legacy key %s", (_name, change) => {
    const raw = configFixture(); change(raw);
    expect(() => decodeConfig(raw)).toThrow(ConfigUpgradeRequiredError);
  });
  it.each([
    ["two keys on one card", (x: any) => x.links[0].route = [{ provider: "a", group: "pair" }]],
    ["duplicate card", (x: any) => x.links[0].route = [{ provider: "b" }, { provider: "b" }]],
    ["17 route items", (x: any) => x.links[0].route = Array.from({ length: 17 }, (_, i) => ({ provider: `p${i}` }))],
    ["attempts 5", (x: any) => x.links[0].attempts = 5],
    ["attempts 0", (x: any) => x.links[0].attempts = 0],
    ["rules group without else", (x: any) => delete x.groups[0].else],
    ["empty failover group", (x: any) => x.groups[1].members = []],
    ["rule and else share a card", (x: any) => x.groups[0].else = { provider: "b" }],
    ["missing schedule", (x: any) => x.groups[0].rules[0].if = "nope"],
    ["missing group", (x: any) => x.links[0].route = [{ group: "nope" }]],
    ["cycle", (x: any) => x.groups[0].else = { group: "pair" }],
    ["unknown group kind", (x: any) => x.groups[0].kind = "balance"],
    ["bad timezone", (x: any) => x.schedules[0].timezone = "Local"],
  ])("rejects %s", (_name, change) => {
    const raw = policyFixture(); change(raw);
    expect(() => decodeConfig(raw)).toThrow("配置数据无效");
  });
  it("walks every branch for compatibility and blocks a list member without the route model", () => {
    const base = decodeConfig(policyFixture());
    expect(reachableProviders(base, base.links[0].route)).toEqual(["a", "b"]);
    const draft = structuredClone(base); draft.links[0].route = [{ provider: "c" }];
    expect(configIssues(draft).join()).toContain("不支持当前模型的提供商：c");
    expect(() => buildConfigPut(base, draft)).toThrow();
  });
  it("finds the routes behind a nested group or schedule", () => {
    const base = decodeConfig(policyFixture());
    expect(policyReferences(base, { group: "peak" })).toEqual({ groups: ["pair"], links: ["build"] });
    expect(policyReferences(base, { schedule: "dp-peak" })).toEqual({ groups: ["peak"], links: ["build"] });
    expect(policyReferences(base, { provider: "c" })).toEqual({ groups: [], links: [] });
  });
  it("drops a deleted provider from route lists in the same save", () => {
    const base = decodeConfig(policyFixture()), next = structuredClone(base);
    next.groups = []; next.links[0].route = [{ provider: "a" }, { provider: "b" }];
    next.providers = next.providers.filter(p => p.id !== "b");
    expect(removeUncoveredModels(next, []).links[0].route).toEqual([{ provider: "a" }]);
  });
  it("accepts the published primary of every route in the PUT receipt", async () => {
    const base = decodeConfig(configFixture());
    const options = { baseUrl: "http://fake", token: "mock", signal: new AbortController().signal, fetch: async () => new Response('{"revision":"' + "b".repeat(64) + '","warnings":[],"selections":{"build":{"provider":"a","generation":7,"changed":true},"other":{"provider":null,"generation":null,"changed":false}}}') };
    expect((await putConfig(options, buildConfigPut(base, base))).selections).toEqual({ build: { provider: "a", generation: "7", changed: true }, other: { provider: null, generation: null, changed: false } });
  });
  it("maps a route-list validation path to a readable field", async () => {
    const base = decodeConfig(policyFixture());
    const options = { baseUrl: "http://fake", token: "mock", signal: new AbortController().signal, fetch: async () => new Response('{"error":{"code":"config_invalid","path":"links[0].route[1]","message":"PRIVATE"}}', { status: 400 }) };
    await expect(putConfig(options, buildConfigPut(base, base))).rejects.toMatchObject({ field: "build 的名单" });
  });
});

describe("upstream account exclusivity", () => {
  it("decodes the effective boolean and keeps an absent field absent", () => {
    const raw: any = configFixture();
    raw.upstream_account_exclusive = true;
    expect(decodeConfig(raw).upstream_account_exclusive).toBe(true);
    raw.upstream_account_exclusive = false;
    expect(decodeConfig(raw).upstream_account_exclusive).toBe(false);
    delete raw.upstream_account_exclusive;
    const base = decodeConfig(raw);
    expect(base).not.toHaveProperty("upstream_account_exclusive");
    expect(buildConfigPut(base, base)).not.toHaveProperty("upstream_account_exclusive");
  });
  it("preserves the switch across an unrelated whole-document save and sends explicit false", () => {
    const raw: any = configFixture();
    raw.upstream_account_exclusive = true;
    const base = decodeConfig(raw), draft = structuredClone(base);
    draft.links[0].attempts = 3;
    expect(buildConfigPut(base, draft).upstream_account_exclusive).toBe(true);
    const off = structuredClone(base);
    off.upstream_account_exclusive = false; off.models[0].name = "renamed";
    expect(buildConfigPut(base, off).upstream_account_exclusive).toBe(false);
    expect(base.upstream_account_exclusive).toBe(true);
  });
  it("rejects non-boolean GET and draft values", () => {
    const raw: any = configFixture();
    raw.upstream_account_exclusive = "yes";
    expect(() => decodeConfig(raw)).toThrow("配置数据无效");
    const base = decodeConfig(configFixture()), draft: any = structuredClone(base);
    draft.upstream_account_exclusive = 1;
    expect(() => buildConfigPut(base, draft)).toThrow("配置数据无效");
  });
});
