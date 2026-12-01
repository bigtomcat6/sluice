// Model compatibility under v5 (spec §3.3): every provider a route can reach,
// including each rule branch and 否则, must serve the route's current model.
import { expect, it } from "vitest";
import { configIssues, decodeConfig } from "../src/control/config-client";
import { review } from "../src/routepure";
import { configFixture } from "./config-fixture";
import { peak } from "./routing/policy-harness";

it("checks every provider a route can reach, including rule branches and 否则", () => {
  const w: any = configFixture();
  w.schedules = [peak];
  w.groups = [{ id: "g", name: "G", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "a" } }], else: { provider: "b" } }];
  w.links[0].route = [{ group: "g" }]; w.links[0].model = "small";
  const doc = decodeConfig(w);
  expect(configIssues(doc)).toEqual([]);
  doc.links[0].model = "big";
  expect(configIssues(doc)).toContain("路由 build 的名单里有不支持当前模型的提供商：b");
});

it("blocks a model switch while the list still holds providers without that model", () => {
  const doc = decodeConfig(configFixture());
  doc.links[0].model = "small";
  doc.links[0].route = [{ provider: "a" }, { provider: "b" }];
  const r = review(doc, "build", { model: "big" }, null);
  expect(r.incompatible).toEqual(["b"]);
  expect(r.block).toContain("不支持");
  expect(review(doc, "build", { model: "big", route: [{ provider: "a" }] }, null).block).toBe("");
});
