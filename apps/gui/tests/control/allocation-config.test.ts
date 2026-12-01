import { describe, expect, it } from "vitest";
import { decodeAllocationCapabilities, supportsAllocation } from "../../src/control/allocation";
import { buildConfigPut, configIssues, decodeConfig, policyReferences, reachableGroups, reachableProviders, removeUncoveredModels } from "../../src/control/config-client";
import { decodeCapabilities } from "../../src/control/routing-decode";
import { configFixture } from "../config-fixture";
import { v3Capabilities, v4Capabilities, v5Capabilities } from "../capability-fixture";

const invalid = "配置数据无效";
const exact4 = () => structuredClone(v4Capabilities) as unknown as Record<string, any>;
const exact5 = () => structuredClone(v5Capabilities) as unknown as Record<string, any>;

describe("allocation capability matrix", () => {
  it("accepts exact4 without allocation and exact5 with the closed allocation declaration", () => {
    expect(v4Capabilities).not.toHaveProperty("allocation");
    const four = decodeCapabilities(v4Capabilities);
    expect(four).toEqual(v4Capabilities);
    expect(Object.keys(four).sort()).toEqual(["default_attempts", "limits", "max_attempts", "retryable_statuses", "version"]);
    expect(supportsAllocation(four)).toBe(false);

    const five = decodeCapabilities(v5Capabilities);
    expect(five).toEqual(v5Capabilities);
    expect(Object.keys(five).sort()).toEqual(["allocation", "default_attempts", "limits", "max_attempts", "retryable_statuses", "version"]);
    expect(supportsAllocation(five)).toBe(true);
    if (!supportsAllocation(five)) throw new Error("exact5 did not support allocation");
    expect(decodeAllocationCapabilities(five.allocation)).toEqual({
      modes: ["sequential", "balanced"], scope: "actual_path", retry_429: "shared_attempts",
    });
  });

  it.each([
    ["historical v3 golden", v3Capabilities],
    ["unknown version", (() => { const value = exact5(); value.version = 6; return value })()],
    ["string version", (() => { const value = exact5(); value.version = "5"; return value })()],
    ["missing limits", (() => { const value = exact5(); delete value.limits; return value })()],
    ["null limits", (() => { const value = exact5(); value.limits = null; return value })()],
    ["array limits", (() => { const value = exact5(); value.limits = []; return value })()],
    ["missing allocation", (() => { const value = exact5(); delete value.allocation; return value })()],
    ["null allocation", (() => { const value = exact5(); value.allocation = null; return value })()],
    ["array allocation", (() => { const value = exact5(); value.allocation = []; return value })()],
    ["unknown root field", (() => { const value = exact5(); value.future = true; return value })()],
    ["uppercase root alias", (() => { const value = exact5(); value.VERSION = value.version; delete value.version; return value })()],
    ["unicode casefold root alias", (() => { const value = exact5(); value["ver\u017fion"] = value.version; delete value.version; return value })()],
    ["fake max_rates", (() => { const value = exact5(); value.limits.max_rates = 3; return value })()],
    ["string max_rates", (() => { const value = exact5(); value.limits.max_rates = "4"; return value })()],
    ["fake units", (() => { const value = exact5(); value.limits.units = ["tokens", "requests"]; return value })()],
    ["missing units", (() => { const value = exact5(); delete value.limits.units; return value })()],
    ["fake max_concurrency", (() => { const value = exact5(); value.limits.max_concurrency = 2048; return value })()],
    ["unknown limits field", (() => { const value = exact5(); value.limits.future = true; return value })()],
    ["allocation on exact4", (() => { const value = exact4(); value.allocation = { modes: ["sequential", "balanced"], scope: "actual_path", retry_429: "shared_attempts" }; return value })()],
    ["null allocation on exact4", (() => { const value = exact4(); value.allocation = null; return value })()],
    ["missing modes", (() => { const value = exact5(); delete value.allocation.modes; return value })()],
    ["reordered modes", (() => { const value = exact5(); value.allocation.modes = ["balanced", "sequential"]; return value })()],
    ["duplicate modes", (() => { const value = exact5(); value.allocation.modes = ["sequential", "sequential"]; return value })()],
    ["extra mode", (() => { const value = exact5(); value.allocation.modes = ["sequential", "balanced", "weighted"]; return value })()],
    ["null modes", (() => { const value = exact5(); value.allocation.modes = null; return value })()],
    ["fake scope", (() => { const value = exact5(); value.allocation.scope = "global"; return value })()],
    ["fake retry budget", (() => { const value = exact5(); value.allocation.retry_429 = "per_provider"; return value })()],
    ["unknown allocation field", (() => { const value = exact5(); value.allocation.future = true; return value })()],
    ["uppercase allocation alias", (() => { const value = exact5(); value.allocation.SCOPE = value.allocation.scope; delete value.allocation.scope; return value })()],
    ["null status entry", (() => { const value = exact5(); value.retryable_statuses[0] = null; return value })()],
  ])("rejects malformed capabilities: %s", (_name, value) => {
    expect(() => decodeCapabilities(value)).toThrow(invalid);
  });

  it("strictly decodes only the exact allocation declaration itself", () => {
    expect(decodeAllocationCapabilities(v5Capabilities.allocation)).toEqual(v5Capabilities.allocation);
    for (const value of [
      null, [], {}, { modes: ["sequential", "balanced"], scope: "actual_path" },
      { modes: ["sequential", "balanced"], scope: "actual_path", retry_429: "shared_attempts", future: true },
      { modes: ["sequential", "balanced"], scope: "actual_path", retry_429: null },
      { modes: ["balanced", "sequential"], scope: "actual_path", retry_429: "shared_attempts" },
      { modes: ["sequential", "balanced", "balanced"], scope: "actual_path", retry_429: "shared_attempts" },
    ]) expect(() => decodeAllocationCapabilities(value)).toThrow(invalid);
  });
});

const allocationConfig = () => {
  const raw: any = configFixture();
  raw.providers[1].models.push({ model: "big" });
  raw.providers[2].models.push({ model: "big" });
  raw.schedules = [{ id: "peak", name: "高峰", timezone: "Asia/Shanghai", when: { all: [{ weekday: [1, 2, 3, 4, 5] }, { time: { start: "09:00", end: "12:00" } }] } }];
  raw.groups = [
    { id: "old", name: "旧组", kind: "failover", members: [{ provider: "a" }] },
    { id: "branch", name: "分支", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "b" } }], else: { provider: "a" } },
    { id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ group: "old" }, { provider: "b" }] },
    { id: "bal", name: "均衡", kind: "allocation", mode: "balanced", members: [{ group: "branch" }, { provider: "c" }] },
  ];
  raw.links[0].route = [{ group: "seq" }, { group: "bal" }];
  raw.links[0].attempts = 3;
  return raw;
};

describe("allocation config round trip", () => {
  it("preserves mode and direct members without flattening or adding defaults", () => {
    const raw = allocationConfig(), base = decodeConfig(raw), put = buildConfigPut(base, base);
    expect(base.groups).toEqual(raw.groups);
    expect(put.groups).toEqual(raw.groups);
    expect(put.groups.find(g => g.id === "seq")).toEqual({ id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ group: "old" }, { provider: "b" }] });
    expect(put.groups.find(g => g.id === "bal")).toEqual({ id: "bal", name: "均衡", kind: "allocation", mode: "balanced", members: [{ group: "branch" }, { provider: "c" }] });
    expect(put.groups.find(g => g.id === "old")).not.toHaveProperty("mode");
    expect(put.groups.find(g => g.id === "branch")).not.toHaveProperty("mode");
    expect(put.links[0].route).toEqual([{ group: "seq" }, { group: "bal" }]);
    expect(put.links[0].attempts).toBe(3);
  });

  it("roundtrips an explicit mode change and keeps every nested group", () => {
    const base = decodeConfig(allocationConfig()), draft = structuredClone(base);
    const seq = draft.groups.find(g => g.id === "seq");
    if (!seq || seq.kind !== "allocation") throw new Error("fixture is not allocation");
    seq.mode = "balanced";
    const put = buildConfigPut(base, draft);
    expect(put.groups.find(g => g.id === "seq")).toMatchObject({ kind: "allocation", mode: "balanced", members: [{ group: "old" }, { provider: "b" }] });
    expect(put.groups).toHaveLength(4);
    expect(put.groups.find(g => g.id === "bal")).toEqual(base.groups.find(g => g.id === "bal"));
  });

  it("walks every allocation member for providers, groups, references, schedules and depth", () => {
    const base = decodeConfig(allocationConfig());
    expect(reachableProviders(base, base.links[0].route)).toEqual(["a", "b", "c"]);
    expect(reachableGroups(base, base.links[0].route)).toEqual(["seq", "old", "bal", "branch"]);
    expect(policyReferences(base, { provider: "c" })).toEqual({ groups: ["bal"], links: ["build"] });
    expect(policyReferences(base, { provider: "b" })).toEqual({ groups: ["branch", "seq"], links: ["build"] });
    expect(policyReferences(base, { group: "old" })).toEqual({ groups: ["seq"], links: ["build"] });
    expect(policyReferences(base, { group: "branch" })).toEqual({ groups: ["bal"], links: ["build"] });
    expect(policyReferences(base, { schedule: "peak" })).toEqual({ groups: ["branch"], links: ["build"] });
    expect(configIssues(base)).toEqual([]);
  });

  it("keeps allocation nodes in cycle, duplicate, missing, model and depth validation", () => {
    const cyclic = decodeConfig(allocationConfig());
    const seq = cyclic.groups.find(g => g.id === "seq"), bal = cyclic.groups.find(g => g.id === "bal");
    if (!seq || seq.kind !== "allocation" || !bal || bal.kind !== "allocation") throw new Error("fixture is not allocation");
    seq.members.push({ group: "bal" }); bal.members.push({ group: "seq" });
    expect(configIssues(cyclic).join()).toContain("组不能循环引用");

    const duplicate = decodeConfig(allocationConfig());
    const balanced = duplicate.groups.find(g => g.id === "bal");
    if (!balanced || balanced.kind !== "allocation") throw new Error("fixture is not allocation");
    balanced.members = [{ provider: "c" }, { provider: "c" }];
    expect(configIssues(duplicate).join()).toContain("不能有两张相同的卡片");

    const missing = decodeConfig(allocationConfig());
    missing.groups = missing.groups.filter(g => g.id !== "old");
    expect(configIssues(missing).join()).toContain("引用了不存在的提供商或组");

    const unsupported = decodeConfig(allocationConfig());
    const providerA = unsupported.providers.find(p => p.id === "a");
    if (!providerA) throw new Error("fixture has no provider a");
    providerA.models = providerA.models.filter(m => m.model !== "big");
    expect(configIssues(unsupported).join()).toContain("不支持当前模型的提供商");

    const deleted = decodeConfig(allocationConfig()), next = structuredClone(deleted);
    next.providers = next.providers.filter(p => p.id !== "c");
    const fixed = removeUncoveredModels(next, []);
    expect(fixed.groups.find(g => g.id === "bal")).toEqual(deleted.groups.find(g => g.id === "bal"));
    expect(() => buildConfigPut(deleted, next)).toThrow(invalid);
  });

  it.each([
    ["missing mode", (raw: any) => delete raw.groups[2].mode],
    ["null mode", (raw: any) => raw.groups[2].mode = null],
    ["unknown mode", (raw: any) => raw.groups[2].mode = "mystery"],
    ["case alias mode", (raw: any) => raw.groups[2].mode = "Sequential"],
    ["array mode", (raw: any) => raw.groups[2].mode = ["sequential"]],
    ["unknown kind", (raw: any) => raw.groups[2].kind = "balance"],
    ["missing kind", (raw: any) => delete raw.groups[2].kind],
    ["null kind", (raw: any) => raw.groups[2].kind = null],
    ["null group", (raw: any) => raw.groups[2] = null],
    ["array group", (raw: any) => raw.groups[2] = []],
    ["allocation rules field", (raw: any) => raw.groups[2].rules = []],
    ["allocation else field", (raw: any) => raw.groups[2].else = { provider: "a" }],
    ["failover mode field", (raw: any) => raw.groups[0].mode = "sequential"],
    ["rules mode field", (raw: any) => raw.groups[1].mode = "balanced"],
    ["null members", (raw: any) => raw.groups[2].members = null],
    ["empty members", (raw: any) => raw.groups[2].members = []],
    ["17 members", (raw: any) => raw.groups[2].members = Array.from({ length: 17 }, (_, i) => ({ provider: `p${i}` }))],
    ["duplicate members", (raw: any) => raw.groups[2].members = [{ provider: "b" }, { provider: "b" }]],
    ["unknown allocation field", (raw: any) => raw.groups[2].future = true],
    ["uppercase mode alias", (raw: any) => { delete raw.groups[2].mode; raw.groups[2].Mode = "sequential" }],
    ["unicode mode alias", (raw: any) => { delete raw.groups[2].mode; raw.groups[2]["mod\u0435"] = "sequential" }],
    ["card with both keys", (raw: any) => raw.groups[2].members = [{ provider: "a", group: "old" }]],
    ["null card", (raw: any) => raw.groups[2].members = [null]],
    ["unknown member group", (raw: any) => raw.groups[2].members = [{ group: "missing" }]],
    ["duplicate group id", (raw: any) => raw.groups.push({ ...raw.groups[2] })],
  ])("rejects malformed allocation config: %s", (_name, change) => {
    const raw = allocationConfig(); change(raw);
    expect(() => decodeConfig(raw)).toThrow(invalid);
  });
});
