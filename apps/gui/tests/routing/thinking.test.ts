import { expect, it } from "vitest";
import { applyThinking, thinkingWrite } from "../../src/routing/thinking";
import { project, type Intent } from "../../src/routepure";
import { configFixture } from "../config-fixture";

const doc = () => { const d: any = configFixture(); d.links[0].thinking = { big: "low", small: "high" }; return d; };

it("following deletes only this model's route value", () => {
  expect(thinkingWrite(doc(), "build", "big", { follow: true, level: "max", scope: "local" })).toEqual({ linkThinking: { small: "high" } });
});
it("local writes the route value and may store follow", () => {
  expect(thinkingWrite(doc(), "build", "big", { follow: false, level: "follow", scope: "local" })).toEqual({ linkThinking: { big: "follow", small: "high" } });
});
it("global writes the model value and drops the route value", () => {
  expect(thinkingWrite(doc(), "build", "big", { follow: false, level: "max", scope: "global" })).toEqual({ linkThinking: { small: "high" }, modelThinking: "max" });
});
it("global follow writes an empty value", () => {
  expect(thinkingWrite(doc(), "build", "big", { follow: false, level: "follow", scope: "global" })).toEqual({ linkThinking: { small: "high" }, modelThinking: "" });
});
it("applies each write to the draft the way project() reads it", () => {
  const base = doc(); base.models[0].thinking = "high";
  const intent: Intent = {};
  applyThinking(intent, "big", thinkingWrite(base, "build", "big", { follow: false, level: "follow", scope: "global" }));
  let p = project(base, "build", intent, null);
  expect(p.document.models[0].thinking).toBeUndefined();
  expect(p.route!.thinking).toEqual({ small: "high" });
  applyThinking(intent, "big", thinkingWrite(base, "build", "big", { follow: true, level: "low", scope: "local" }));
  p = project(base, "build", intent, null);
  expect(p.document.models[0].thinking).toBe("high");
  expect(intent.global).toEqual({});
});
