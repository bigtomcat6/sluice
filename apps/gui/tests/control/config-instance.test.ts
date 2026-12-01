// Instance specs, explicit min/max spec_mode and instance cards are one v7
// wire contract, kept orthogonal to main's allocation `mode`. These are pure
// decoder/PUT/view tests; no network or real config.
import { expect, it } from "vitest";
import {
  buildConfigPut, cardKey, configIssues, decodeConfig, declaredLimits, instanceSpec, reachableInstances,
  usesInstances, type ConfigDocument,
} from "../../src/control/config-client";
import { decodeRoutingPreview, decodeSelectionRouting, planKey } from "../../src/control/routing-decode";
import { instanceSpecLabel, project, review } from "../../src/routepure";
import { configFixture } from "../config-fixture";

function instanceWire(mode: "min" | "max" = "min") {
  const raw: any = configFixture();
  raw.router_version = 7;
  raw.providers[0].models[0] = { model: "big", upstream: "big-upstream", spec: { context_limit: 100000, output_limit: 10000, tools: true } };
  raw.providers.push({ protocol: "openai-chat", id: "eco", preset: null, base_url: "https://example.invalid/v1", cache_ttl_seconds: 0, auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" }, models: [{ model: "big", spec: { context_limit: 60000, output_limit: 6000, tools: false, images: true } }] });
  raw.groups = [{ id: "mix", name: "混合", kind: "failover", spec_mode: mode, members: [{ provider: "a", model: "big" }, { provider: "b", model: "small" }] }];
  raw.links[0].spec_mode = mode;
  raw.links[0].route = [{ provider: "a", model: "big" }, { group: "mix" }];
  return raw;
}
function instanceDoc(mode: "min" | "max" = "min") { return decodeConfig(instanceWire(mode)); }

const legacyCard = { provider: "a" } as const;

it("strictly decodes v7 specs, spec_mode and instance cards", () => {
  const doc = instanceDoc();
  expect(doc.router_version).toBe(7);
  expect(doc.providers[0]!.models[0]!.spec).toEqual({ context_limit: 100000, output_limit: 10000, tools: true });
  expect(doc.groups[0]).toMatchObject({ spec_mode: "min", members: [{ provider: "a", model: "big" }, { provider: "b", model: "small" }] });
  expect(doc.links[0]).toMatchObject({ spec_mode: "min", route: [{ provider: "a", model: "big" }, { group: "mix" }] });
  expect(usesInstances(doc)).toBe(true);
  expect(cardKey({ provider: "a", model: "big" })).not.toBe(cardKey({ provider: "a", model: "small" }));
  expect(cardKey({ provider: "a" })).toBe("provider:a");
  expect(reachableInstances(doc, doc.links[0]!.route)).toEqual([{ provider: "a", model: "big" }, { provider: "b", model: "small" }]);
});

it("keeps an optional per-instance input limit exact through GET and PUT", () => {
  const raw: any = instanceWire();
  raw.providers[0].models[0].spec = { context_limit: 100000, output_limit: 10000, input_limit: 64000, tools: true };
  const doc = decodeConfig(raw);
  expect(doc.providers[0]!.models[0]!.spec).toEqual({ context_limit: 100000, output_limit: 10000, input_limit: 64000, tools: true });
  expect(instanceSpec(doc, "a", "big")).toEqual({ context_limit: 100000, output_limit: 10000, input_limit: 64000, tools: true });
  expect(instanceSpecLabel(doc, "a", "big")).toEqual({ text: "上下文 98K / 最大输入 63K / 输出 10K · 工具、无图片", explicit: true });
  expect(buildConfigPut(doc, doc).providers[0]!.models[0]!.spec).toEqual({ context_limit: 100000, output_limit: 10000, input_limit: 64000, tools: true });
  // An absent saved input limit stays absent on both planes; it is never
  // inferred from the context or from a global model.
  const absent = instanceDoc();
  expect(absent.providers[0]!.models[0]!.spec).not.toHaveProperty("input_limit");
  expect(instanceSpec(absent, "a", "big")).not.toHaveProperty("input_limit");
  expect(buildConfigPut(absent, absent).providers[0]!.models[0]!.spec).not.toHaveProperty("input_limit");
  // The legacy projection has no input declaration either.
  expect(instanceSpec(absent, "b", "small")).not.toHaveProperty("input_limit");
  // The cap may equal the context but never exceed it.
  raw.providers[0].models[0].spec.input_limit = 100000;
  expect(decodeConfig(raw).providers[0]!.models[0]!.spec!.input_limit).toBe(100000);
});

it("rejects an invalid draft input limit through configIssues before any PUT", () => {
  const doc = instanceDoc();
  doc.providers[0]!.models[0]!.spec = { context_limit: 10, output_limit: 5, input_limit: 11 };
  expect(configIssues(doc).join()).toContain("实例规格无效");
  expect(configIssues(doc).join()).toContain("输入");
  expect(() => buildConfigPut(doc, doc)).toThrow();
});

it("decodes legal empty group names for legacy, allocation and instance groups", () => {
  const raw: any = configFixture();
  raw.router_version = 7;
  raw.groups = [
    { id: "legacy", name: "", kind: "failover", members: [{ provider: "a" }] },
    { id: "alloc", name: "", kind: "allocation", mode: "sequential", members: [{ provider: "a" }] },
    { id: "instances", name: "", kind: "failover", spec_mode: "min", members: [{ provider: "a", model: "big" }] },
  ];
  raw.links[0].route = [{ group: "legacy" }];
  const doc = decodeConfig(raw);
  expect(doc.groups.map(g => g.name)).toEqual(["", "", ""]);
  // The server emits the key; an omitted name is not interchangeable with "".
  const missing = structuredClone(raw);
  delete missing.groups[0].name;
  expect(() => decodeConfig(missing)).toThrow("配置数据无效");
});

it("keeps allocation mode and instance spec_mode independent and requires direct instance members", () => {
  const raw: any = configFixture();
  raw.router_version = 7;
  raw.groups = [{ id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ provider: "a" }] }];
  raw.links[0].route = [{ group: "seq" }];
  const doc = decodeConfig(raw);
  expect(doc.groups[0]).toMatchObject({ kind: "allocation", mode: "sequential" });
  expect(doc.groups[0]).not.toHaveProperty("spec_mode");
  // The same scheduler mode can opt into the instance plane only with direct
  // provider/model members; the legacy string spelling is never accepted.
  const withSpecMode = structuredClone(raw);
  withSpecMode.links[0].spec_mode = "min";
  withSpecMode.groups[0].spec_mode = "min";
  withSpecMode.groups[0].members = [{ provider: "a", model: "big" }];
  expect(decodeConfig(withSpecMode).groups[0]).toMatchObject({ kind: "allocation", mode: "sequential", spec_mode: "min", members: [{ provider: "a", model: "big" }] });
  const unresolved = structuredClone(withSpecMode);
  unresolved.groups[0].members = [{ provider: "a" }];
  expect(() => decodeConfig(unresolved)).toThrow("配置数据无效");
  const legacyString = structuredClone(raw);
  legacyString.groups = [{ id: "g", name: "g", kind: "failover", spec_mode: "legacy", members: [{ provider: "a" }] }];
  legacyString.links[0].route = [{ group: "g" }];
  expect(() => decodeConfig(legacyString)).toThrow("配置数据无效");
});

it("rejects unknown/malformed spec_mode, spec bounds and legacy spellings instead of guessing", () => {
  const cases: ((x: any) => void)[] = [
    x => x.links[0].spec_mode = "legacy",
    x => x.links[0].spec_mode = null,
    x => { x.groups = [{ id: "g", name: "g", kind: "failover", spec_mode: "min", members: [{ provider: "a", model: "big" }] }]; x.groups[0].spec_mode = "MIN"; },
    x => x.providers[0].models[0].spec = { context_limit: 10, output_limit: 11 },
    x => x.providers[0].models[0].spec = { context_limit: 0, output_limit: 1 },
    x => x.providers[0].models[0].spec = { context_limit: 1, output_limit: 1, tools: "yes" },
    x => x.providers[0].models[0].spec = { context_limit: Number.MAX_SAFE_INTEGER + 1, output_limit: 1 },
    x => x.providers[0].models[0].spec = { context_limit: 10, output_limit: 5, input_limit: 11 },
    x => x.providers[0].models[0].spec = { context_limit: 10, output_limit: 5, input_limit: 0 },
    x => x.providers[0].models[0].spec = { context_limit: 10, output_limit: 5, input_limit: 1.5 },
    x => x.providers[0].models[0].spec = { context_limit: 10, output_limit: 5, input_limit: "5" },
    x => x.providers[0].models[0].spec = { context_limit: 10, output_limit: 5, input_limit: null },
    x => x.providers[0].models[0].spec = { context_limit: 10, output_limit: 5, unknown: true },
    x => x.links[0].route = [{ model: "big" }],
    x => x.links[0].route = [{ provider: "a", group: "mix" }],
  ];
  for (const change of cases) { const raw: any = configFixture(); raw.router_version = 7; change(raw); expect(() => decodeConfig(raw)).toThrow("配置数据无效"); }
});

it("unrelated edits keep independent specs, spec_mode and order and save as v7", () => {
  const base = instanceDoc(), draft = structuredClone(base);
  draft.links[0]!.attempts = 3; draft.providers[0]!.name = "改名";
  const put = buildConfigPut(base, draft);
  expect(put.router_version).toBe(7);
  expect(put.providers[0]!.models[0]!.spec).toEqual({ context_limit: 100000, output_limit: 10000, tools: true });
  expect(put.providers.find(p => p.id === "eco")!.models[0]!.spec).toEqual({ context_limit: 60000, output_limit: 6000, tools: false, images: true });
  expect(put.groups[0]).toMatchObject({ spec_mode: "min", members: [{ provider: "a", model: "big" }, { provider: "b", model: "small" }] });
  expect(put.links[0]).toMatchObject({ spec_mode: "min", attempts: 3, route: [{ provider: "a", model: "big" }, { group: "mix" }] });
  expect(base.providers[0]!.name).toBeUndefined();
  // Omitting spec keeps the saved value; there is no clear-to-legacy spelling.
  const cleared = structuredClone(base); delete cleared.providers[0]!.models[0]!.spec;
  const omitted = buildConfigPut(base, cleared);
  expect(omitted.providers[0]!.models[0]).not.toHaveProperty("spec");
  expect(omitted.router_version).toBe(7);
  // An omitted spec_mode is never an implicit conversion: the draft keeps the
  // saved min/max field, and dropping it would turn an instance group into a
  // legacy group holding instance cards, which configIssues rejects.
  const modeOmitted = structuredClone(base); delete (modeOmitted.groups[0] as { spec_mode?: string }).spec_mode;
  expect(configIssues(modeOmitted).join()).toContain("还是 legacy");
  expect(() => buildConfigPut(base, modeOmitted)).toThrow();
});

it("keeps the v6 legacy gate and main's allocation document untouched", () => {
  const base = decodeConfig(configFixture());
  expect(buildConfigPut(base, base).router_version).toBe(6);
  expect(buildConfigPut(base, base).links[0]).not.toHaveProperty("spec_mode");
  const raw: any = configFixture(); raw.links[0].spec_mode = "min";
  expect(() => decodeConfig(raw)).toThrow("配置数据无效");
  const alloc: any = configFixture();
  alloc.groups = [{ id: "seq", name: "顺序", kind: "allocation", mode: "balanced", members: [{ provider: "a" }] }];
  alloc.links[0].route = [{ group: "seq" }];
  const doc = decodeConfig(alloc);
  expect(doc.router_version).toBe(6);
  const put = buildConfigPut(doc, doc);
  expect(put.router_version).toBe(6);
  expect(put.groups[0]).toEqual({ id: "seq", name: "顺序", kind: "allocation", mode: "balanced", members: [{ provider: "a" }] });
  expect(put.links[0]).not.toHaveProperty("spec_mode");
});

it("keeps two planes in one document and refuses allocation/strict nesting on any branch", () => {
  // Two separate routes may coexist: main's allocation route and a strict
  // instance route in the same v7 document.
  const raw: any = configFixture();
  raw.router_version = 7;
  raw.providers[0].models[0] = { model: "big", spec: { context_limit: 100000, output_limit: 10000, tools: true } };
  raw.groups = [
    { id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ provider: "a" }] },
    { id: "mix", name: "混合", kind: "failover", spec_mode: "min", members: [{ provider: "b", model: "small" }] },
  ];
  raw.links[0].spec_mode = "min";
  raw.links[0].route = [{ group: "mix" }];
  raw.links.push({ id: "alloc", models: ["big", "small"], model: "big", route: [{ group: "seq" }], attempts: 2 });
  const doc = decodeConfig(raw);
  expect(configIssues(doc)).toEqual([]);
  const put = buildConfigPut(doc, doc);
  expect(put.router_version).toBe(7);
  expect(put.groups.find((g: any) => g.id === "seq")).toEqual({ id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ provider: "a" }] });
  expect(put.links.find((l: any) => l.id === "alloc")).not.toHaveProperty("spec_mode");
  // Mixing them on one static graph is rejected even when the conflicting
  // branch is not selected at preview time.
  const nested = structuredClone(doc);
  nested.links[0]!.route.push({ group: "seq" });
  expect(configIssues(nested).join()).toContain("同时包含分配组和实例模式");
  const inside = structuredClone(doc);
  inside.groups.push({ id: "outer", name: "外层", kind: "failover", spec_mode: "min", members: [{ group: "seq" }] });
  expect(configIssues(inside).join()).toContain("实例语义");
  expect(() => decodeConfig((() => { const r = structuredClone(raw); r.links[0].route.push({ group: "seq" }); return r; })())).toThrow("配置数据无效");
});

it("aggregates real leaves by the list's own mode, not a child summary", () => {
  const min = instanceDoc("min"), max = instanceDoc("max");
  expect(declaredLimits(min, min.links[0]!)).toMatchObject({ context: 50000, output: 5000, mode: "min" });
  expect(declaredLimits(max, max.links[0]!)).toMatchObject({ context: 100000, output: 10000, mode: "max" });
  const a = instanceSpec(min, "a", "big")!, b = instanceSpec(min, "eco", "big")!;
  expect(a).toMatchObject({ tools: true });
  expect(a).not.toHaveProperty("images");
  expect(b).toMatchObject({ tools: false, images: true });
  expect(instanceSpecLabel(min, "a", "big")).toEqual({ text: "上下文 98K / 输出 10K · 工具、无图片", explicit: true });
  expect(instanceSpecLabel(min, "b", "small")).toMatchObject({ explicit: false });
});

it("does not require a shared model on an instance list but keeps the legacy rule", () => {
  const doc = instanceDoc();
  expect(configIssues(doc)).toEqual([]);
  const mixed = instanceDoc();
  mixed.links[0]!.model = "small";
  mixed.links[0]!.route = [{ provider: "eco", model: "big" }, { provider: "b", model: "small" }];
  expect(configIssues(mixed)).toEqual([]);
  const legacy = decodeConfig(configFixture());
  legacy.links[0]!.model = "big";
  legacy.links[0]!.route = [{ provider: "a" }, { provider: "b" }];
  expect(configIssues(legacy).join()).toContain("不支持当前模型的提供商：b");
});

it("flags unresolved conversion members and cross-plane cards in drafts", () => {
  const doc = instanceDoc();
  doc.links[0]!.route = [{ provider: "a" }, { provider: "b", model: "small" }];
  expect(configIssues(doc).join()).toContain("还有成员没有选择具体模型");
  const legacy = decodeConfig(configFixture());
  legacy.links[0]!.route = [{ provider: "a", model: "big" }];
  expect(configIssues(legacy).join()).toContain("还是 legacy");
  const nested = instanceDoc();
  nested.groups.push({ id: "old", name: "旧组", kind: "failover", members: [legacyCard] });
  nested.links[0]!.route = [{ group: "old" }];
  expect(configIssues(nested).join()).toContain("未转换的 legacy 组");
});

it("reviews conversion, unresolved models, max-range wording and instance pin limits", () => {
  const base = decodeConfig(configFixture());
  const converted = review(base, "build", { spec_mode: "min", route: [{ provider: "a", model: "big" }, { provider: "b", model: "small" }] }, null);
  expect(converted.items.join()).toContain("从 legacy 转换为 min 实例语义");
  expect(converted.notes.join()).toContain("实体化独立规格");
  expect(converted.notes.join()).toContain("UTF-8 字节数 + 1024");
  expect(converted.block).toBe("");
  const pending = review(base, "build", { spec_mode: "min", route: [{ provider: "a" }, { provider: "b", model: "small" }] }, null);
  expect(pending.block).toContain("还没有选择具体模型");
  const max = review(base, "build", { spec_mode: "max", route: [{ provider: "a", model: "big" }] }, "a");
  expect(max.notes.join()).toContain("可选范围");
  expect(max.warnings.join()).toContain("草稿里的置顶不会提交");
  expect(max.items.join()).not.toContain("恢复名单顺序");
});

it("decodes same-provider instances as distinct plan rows and rejects a real duplicate", () => {
  const order = [
    { provider: "a", model: "big", source: [{ kind: "route", index: 0 }] },
    { provider: "a", model: "small", source: [{ kind: "route", index: 1 }] },
  ];
  const decoded = decodeRoutingPreview({ route: { spec_mode: "min", order, cut: 2, incompatible: [], reasons: [], next_change: null, next_order: order, pin_expires_at: null, cooling_now: [] } }, "route");
  if (!("route" in decoded)) throw new Error("route expected");
  expect(decoded.route.spec_mode).toBe("min");
  expect(new Set(decoded.route.order.map(planKey)).size).toBe(2);
  const snapshot = decodeSelectionRouting({ plan: order, attempts: 2, pin: null, primary: { provider: "a", by: "plan" }, unavailable: [], next_change: null, schedule_errors: [] });
  expect(snapshot.plan.map(i => i.model)).toEqual(["big", "small"]);
  expect(() => decodeRoutingPreview({ route: { order: [order[0], { ...order[1], model: "big" }], cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [] } }, "route")).toThrow();
  // An instance route never carries a requested pin; Core rejects it outright.
  expect(() => decodeRoutingPreview({ route: { spec_mode: "min", order, cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [] } }, "route", "a")).toThrow();
});

it("blocks known-unsupported System One on a static instance graph but keeps main's legacy path", () => {
  // Strict instance routing admits text conversation + tools only, so any
  // static branch reaching a System One provider is a known-unsupported mix.
  const raw: any = configFixture();
  raw.router_version = 7;
  raw.providers[2].protocol = "system-one";
  raw.groups = [{ id: "sys", name: "sys", kind: "failover", spec_mode: "min", members: [{ provider: "c", model: "small" }] }];
  raw.links[0].spec_mode = "min";
  raw.links[0].route = [{ group: "sys" }];
  expect(() => decodeConfig(raw)).toThrow("配置数据无效");
  // A legacy route that references System One stays on main's path.
  const legacy: any = configFixture();
  legacy.providers[2].protocol = "system-one";
  legacy.links[0].model = "small";
  legacy.links[0].route = [{ provider: "c" }];
  expect(configIssues(decodeConfig(legacy))).toEqual([]);
  // images:true is only a declaration and does not imply media support.
  const declared = instanceDoc();
  declared.providers[0]!.models[0]!.spec = { context_limit: 100000, output_limit: 10000, tools: true, images: true };
  expect(configIssues(declared)).toEqual([]);
});

it("defaults a new list to min but lets the author explicitly keep legacy for allocation", () => {
  const doc = instanceDoc();
  doc.groups.push({ id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ provider: "a" }] });
  const min = project(doc, "", { name: "fresh", model: "small", route: [{ provider: "b", model: "small" }] }, null).document.links.find(l => l.id === "fresh")!;
  expect(min.spec_mode).toBe("min");
  const legacy = project(doc, "", { name: "fresh", model: "small", spec_mode: null, route: [{ group: "seq" }] }, null).document.links.find(l => l.id === "fresh")!;
  expect(legacy).not.toHaveProperty("spec_mode");
  expect(configIssues(doc)).toEqual([]);
  const converted = project(doc, "build", { spec_mode: "min", route: [{ group: "seq" }] }, null);
  expect(review(doc, "build", { spec_mode: "min", route: [{ group: "seq" }] }, null).block).toContain("未转换的 legacy 组");
  expect(review(doc, "", { name: "fresh", model: "small", spec_mode: null, route: [{ group: "seq" }] }, null).block).toBe("");
});

it("round-trips a user-sorted instance list through PUT and GET without reordering", () => {
  const base = instanceDoc("min");
  const draft = structuredClone(base);
  // Reorder the direct list and one group: order is the user's, never sorted
  // by name, price or capacity.
  draft.links[0]!.route = [{ group: "mix" }, { provider: "eco", model: "big" }, { provider: "a", model: "big" }];
  draft.groups[0] = { id: "mix", name: "混合", kind: "failover", spec_mode: "min", members: [{ provider: "b", model: "small" }, { provider: "a", model: "big" }] };
  const put = buildConfigPut(base, draft);
  // The PUT carries the exact user order and spec_mode.
  expect(put.links[0]).toMatchObject({ spec_mode: "min", route: [{ group: "mix" }, { provider: "eco", model: "big" }, { provider: "a", model: "big" }] });
  expect(put.groups[0]).toMatchObject({ kind: "failover", spec_mode: "min", members: [{ provider: "b", model: "small" }, { provider: "a", model: "big" }] });
  // A GET of the committed document decodes the same ordered cards and mode.
  const wire = instanceWire("min");
  wire.links = put.links.map((l: any) => ({ ...structuredClone(wire.links[0]), ...l, body: wire.links[0].body }));
  wire.groups = put.groups;
  const reread = decodeConfig(wire);
  expect(reread.links[0]!.spec_mode).toBe("min");
  expect(reread.links[0]!.route.map(cardKey)).toEqual([cardKey({ group: "mix" }), cardKey({ provider: "eco", model: "big" }), cardKey({ provider: "a", model: "big" })]);
  expect(reread.groups[0]!.kind === "failover" ? reread.groups[0]!.members.map(cardKey) : []).toEqual([cardKey({ provider: "b", model: "small" }), cardKey({ provider: "a", model: "big" })]);
  expect(declaredLimits(reread, reread.links[0]!)).toMatchObject({ mode: "min" });
  // A second unrelated edit (attempts) keeps the saved order and spec_mode.
  const again = structuredClone(reread); again.links[0]!.attempts = 4;
  const second = decodeConfig((() => { const w = instanceWire("min"); w.links = buildConfigPut(reread, again).links.map((l: any) => ({ ...structuredClone(w.links[0]), ...l, body: w.links[0].body })); w.groups = buildConfigPut(reread, again).groups; return w; })());
  expect(second.links[0]!.attempts).toBe(4);
  expect(second.links[0]!.route.map(cardKey)).toEqual(reread.links[0]!.route.map(cardKey));
  expect(second.links[0]!.spec_mode).toBe("min");
});

it("rejects invalid draft specs through configIssues before any PUT", () => {
  const doc: ConfigDocument = instanceDoc();
  doc.providers[0]!.models[0]!.spec = { context_limit: 10, output_limit: 11 };
  expect(configIssues(doc).join()).toContain("实例规格无效");
  expect(() => buildConfigPut(doc, doc)).toThrow();
});
