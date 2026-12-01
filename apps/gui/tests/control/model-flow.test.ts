import { expect, it } from "vitest";
import { openModel, inspectModel, modelPrompt } from "../../src/control/state/model-flow";
import { applySnapshot, emptyState } from "../../src/control/state/store";
import { fixture } from "../fake-control";

function state() {
  const s = fixture(); s.endpoints[0].models.push("other");
  s.providers[1].models = [...s.providers[1].models, { id: "other", upstream: "wire/other", context_limit: 100, output_limit: 10 }];
  return { ...applySnapshot(emptyState(), s), phase: "connected" as const };
}
it("predicts keep/first/null by the chosen list order, never by provider-library order", () => {
  const s = state();
  const p = openModel(s, "deepseek", "other", ["a", "b"], null)!;
  expect(p.nextProvider).toBe("b"); expect(modelPrompt(p)).toContain("提供商将变为：b");
  expect(modelPrompt(p)).toContain("进行中的这一轮用 deepseek 跑完");
  const both = structuredClone(s); both.snapshot!.providers[0].models.push({ id: "other", upstream: "other", context_limit: 100, output_limit: 10 });
  expect(openModel(both, "deepseek", "other", ["b", "a"], null)?.nextProvider).toBe("a");
  expect(openModel(s, "deepseek", "other", [], null)?.nextProvider).toBeNull();
});
it("blocks stale/offline/current/unlisted choices and concurrent confirmation", () => {
  const s = state(), p = openModel(s, "deepseek", "other", ["b"], null)!;
  expect(openModel({ ...s, stale: true }, "deepseek", "other", ["b"], null)).toBeNull();
  expect(openModel({ ...s, phase: "disconnected" }, "deepseek", "other", ["b"], null)).toBeNull();
  expect(openModel(s, "deepseek", "deepseek", ["b"], null)).toBeNull();
  expect(openModel(s, "deepseek", "unlisted", ["b"], null)).toBeNull();
  expect(openModel(s, "deepseek", "other", ["b"], p)).toBeNull();
});
it("only waiting plus a strictly newer target-model snapshot completes, and epoch/stale invalidates", () => {
  const s = state(), p = openModel(s, "deepseek", "other", ["b"], null)!;
  const next = structuredClone(s); next.snapshot!.endpoints[0].model = "other"; next.snapshot!.config_revision = "b".repeat(64);
  expect(inspectModel({ ...p, phase: "waiting" }, next)).toBe("unchanged");
  next.snapshot!.sequence = "2";
  expect(inspectModel({ ...p, phase: "submitting" }, next)).toBe("unchanged");
  expect(inspectModel({ ...p, phase: "waiting" }, next)).toBe("completed");
  expect(inspectModel(p, next)).toBe("changed");
  next.snapshot!.server_epoch = "other"; expect(inspectModel({ ...p, phase: "waiting" }, next)).toBe("changed");
  expect(inspectModel(p, { ...s, stale: true })).toBe("changed");
});
it("invalidates a confirmation whose displayed current provider has changed before confirmation", () => {
  const s = state(), p = openModel(s, "deepseek", "other", ["b"], null)!;
  const next = structuredClone(s); next.snapshot!.selections[0].current = "b";
  expect(inspectModel(p, next)).toBe("changed");
});
it("invalidates on a new target connection generation with the same epoch and revision", () => {
  const s = state(), p = openModel(s, "deepseek", "other", ["b"], null)!;
  expect(inspectModel(p, { ...s, generation: s.generation + 1 })).toBe("changed");
});
