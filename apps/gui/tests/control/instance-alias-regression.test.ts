// R5 regression on the merged main: declared limits aggregate the first
// provider+wire representative of every statically reachable real leaf, by the
// list's own min/max, across direct, nested and unreached-rule-branch shapes.
// A different wire, or the same wire on another provider, is not an alias.
import { expect, it } from "vitest";
import { configIssues, decodeConfig, declaredLimits, type Card } from "../../src/control/config-client";
import { configFixture } from "../config-fixture";

for (const mode of ["min", "max"] as const) for (const shape of ["flat", "nested", "branches"]) {
  it(`${mode}/${shape} aggregates first provider+wire representative, not local aliases`, () => {
    const doc = decodeConfig(configFixture());
    doc.router_version = 7;
    const first = mode === "min" ? { context_limit: 10000, output_limit: 500 } : { context_limit: 4000, output_limit: 100 };
    const later = mode === "min" ? { context_limit: 4000, output_limit: 100 } : { context_limit: 10000, output_limit: 500 };
    doc.providers[0]!.models = [{ model: "big", spec: first }, { model: "small", upstream: "big", spec: later }];
    const cards: Card[] = [{ provider: "a", model: "big" }, { provider: "a", model: "small" }];
    doc.schedules = [{ id: "peak", name: "peak", timezone: "Asia/Shanghai", when: { weekday: [1] } }];
    doc.groups = shape === "branches"
      ? [{ id: "child", name: "child", kind: "rules", spec_mode: mode, rules: [{ id: "r1", if: "peak", then: cards[0]! }], else: cards[1]! }]
      : [{ id: "child", name: "child", kind: "failover", spec_mode: mode, members: cards }];
    doc.groups.push({ id: "parent", name: "parent", kind: "failover", spec_mode: mode, members: [{ group: "child" }] });
    const link = doc.links[0]!;
    link.spec_mode = mode;
    link.route = shape === "flat" ? cards : [{ group: "parent" }];
    expect(configIssues(doc)).toEqual([]);
    // Only one real wire is reachable, so both modes publish the first
    // representative's own value rather than the deduped alias's.
    expect(declaredLimits(doc, link)).toMatchObject({ context: first.context_limit, output: first.output_limit, contextModels: ["a/big"], outputModels: ["a/big"] });
    // A different wire, or the same wire on another provider, is not an alias.
    doc.providers[0]!.models[1]!.upstream = "other-wire";
    expect(declaredLimits(doc, link).context).toBe(mode === "min" ? 4000 : 10000);
    doc.providers[0]!.models[1]!.upstream = "big";
    doc.providers[1]!.models[0] = { model: "small", upstream: "big", spec: later };
    link.route.push({ provider: "b", model: "small" });
    expect(declaredLimits(doc, link).context).toBe(mode === "min" ? 4000 : 10000);
  });
}
