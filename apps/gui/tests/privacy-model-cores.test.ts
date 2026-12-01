// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { privacyHarness, reply } from "./privacy-harness";
import { coresDocument, document as doc, withCoreMode, withModel } from "./control/privacy-fixtures";
const cleanups: (() => void)[] = [];
afterEach(() => cleanups.splice(0).forEach(f => f()));

const saved = (mode: "all" | "efficiency", cores = mode === "efficiency" ? { cores: 6, efficiency_cores: 6 } : { cores: 8, efficiency_cores: 6 }) =>
  withModel(coresDocument("", "astrlink-guard", mode, cores), "astrlink-guard", { device: "cpu" });

it("shows the Guard concurrency budget and saved priority policy only from negotiated status", async () => {
  const x = privacyHarness(async () => reply(saved("all"))); cleanups.push(() => x.w.unmount()); await flushPromises();
  const all = x.w.get('[data-privacy-core-choice="all"]'), efficiency = x.w.get('[data-privacy-core-choice="efficiency"]');
  expect(all.text()).toBe("全部核");
  expect(efficiency.text()).toBe("仅用能效核（6 核）");
  expect(all.attributes("aria-pressed")).toBe("true");
  const observed = x.w.get("[data-privacy-model-cores-observed]").text();
  expect(observed).toContain("最近观察 Go 检测：共享 CPU 并发上限 8 核");
  expect(observed).toContain("已保存线程优先级策略：全部核");
  expect(x.w.text()).toContain("Go 检测 CPU · 共享 CPU 并发上限 8 核");
  expect(x.w.text()).not.toContain("这台机器没有能效核");
  const text = x.w.text();
  expect(text).toContain("全部核：不限制 Go 检测线程为后台优先级，检测最快，会和 agent、编译抢 CPU");
  expect(text).toContain("仅用能效核：把 Go 检测线程设为后台优先级，尽量把性能核留给 agent，检测会变慢");
  expect(text).toContain("只有 Go 检测在计算窗口时按此策略设置线程优先级，系统不保证线程实际落在哪些核上");
  expect(text).toContain("ORT 试验引擎使用独立进程和共享槽位预算，不保证只在能效核上运行");
});

it("keeps mode changes in the draft with an unsaved notice and sends all explicitly on reset", async () => {
  let current = saved("all");
  const bodies: { base_revision: string; settings: { model_cores: string } }[] = [];
  const x = privacyHarness(async (_, init) => {
    if (init.method === "GET") return reply(current);
    const body = JSON.parse(init.body!) as { base_revision: string; settings: { model_cores: string } };
    bodies.push(body);
    current = withCoreMode(saved(body.settings.model_cores as "all" | "efficiency"), body.settings.model_cores as "all" | "efficiency");
    return reply(current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.w.get('[data-privacy-core-choice="efficiency"]').trigger("click"); await flushPromises();
  expect(x.p.draft.value?.model_cores).toBe("efficiency");
  expect(x.p.document.value?.settings.model_cores).toBe("all");
  expect(x.w.get("[data-privacy-model-cores-draft]").text()).toContain("草稿：仅用能效核 · 未保存");
  expect(x.w.get("[data-privacy-model-cores-observed]").text()).toContain("已保存线程优先级策略：全部核");
  expect(bodies).toHaveLength(0);
  await x.click("保存"); await flushPromises();
  expect(bodies[0].settings.model_cores).toBe("efficiency");
  expect(x.p.document.value?.settings.model_cores).toBe("efficiency");
  expect(x.p.dirty.value).toBe(false);
  await x.w.get('[data-privacy-core-choice="all"]').trigger("click"); await flushPromises();
  await x.click("保存"); await flushPromises();
  expect(bodies[1].settings.model_cores).toBe("all");
  expect(x.p.document.value?.settings.model_cores).toBe("all");
});

it("disables efficiency with zero cores and presents the saved-efficiency fallback", async () => {
  const allMachine = privacyHarness(async () => reply(saved("all", { cores: 8, efficiency_cores: 0 })));
  cleanups.push(() => allMachine.w.unmount()); await flushPromises();
  expect(allMachine.w.get('[data-privacy-core-choice="efficiency"]').attributes("disabled")).toBeDefined();
  expect(allMachine.w.get("[data-privacy-model-cores-none]").text()).toContain("这台机器没有能效核");
  expect(allMachine.w.get('[data-privacy-core-choice="all"]').text()).toBe("全部核");

  const fallback = privacyHarness(async () => reply(saved("efficiency", { cores: 8, efficiency_cores: 0 })));
  cleanups.push(() => fallback.w.unmount()); await flushPromises();
  expect(fallback.w.get('[data-privacy-core-choice="efficiency"]').attributes("aria-pressed")).toBe("true");
  expect(fallback.w.get('[data-privacy-core-choice="efficiency"]').attributes("disabled")).toBeDefined();
  const observed = fallback.w.get("[data-privacy-model-cores-observed]").text();
  expect(observed).toContain("共享 CPU 并发上限 8 核");
  expect(observed).toContain("已保存线程优先级策略：仅用能效核；这台机器没有能效核，按全部核处理");
  expect(fallback.w.get('[data-privacy-core-choice="all"]').text()).toBe("全部核");
});

it("labels a saved efficiency policy without inferring a fallback from the concurrency budget", async () => {
  const x = privacyHarness(async () => reply(saved("efficiency", { cores: 8, efficiency_cores: 6 }))); cleanups.push(() => x.w.unmount()); await flushPromises();
  expect(x.w.get('[data-privacy-core-choice="efficiency"]').attributes("aria-pressed")).toBe("true");
  expect(x.w.get('[data-privacy-core-choice="efficiency"]').attributes("disabled")).toBeUndefined();
  const observed = x.w.get("[data-privacy-model-cores-observed]").text();
  expect(observed).toContain("共享 CPU 并发上限 8 核");
  expect(observed).toContain("已保存线程优先级策略：仅用能效核");
  expect(observed).not.toContain("实际");
  expect(observed).not.toContain("按全部核");
  expect(x.w.get('[data-privacy-core-choice="all"]').text()).toBe("全部核");
});

it("renders a hardware efficiency count above the current concurrency budget", async () => {
  const x = privacyHarness(async () => reply(saved("all", { cores: 1, efficiency_cores: 6 }))); cleanups.push(() => x.w.unmount()); await flushPromises();
  expect(x.p.document.value?.cores_supported).toBe(true);
  expect(x.w.get('[data-privacy-core-choice="all"]').text()).toBe("全部核");
  expect(x.w.get('[data-privacy-core-choice="efficiency"]').text()).toBe("仅用能效核（6 核）");
  expect(x.w.get('[data-privacy-core-choice="efficiency"]').attributes("disabled")).toBeUndefined();
  const observed = x.w.get("[data-privacy-model-cores-observed]").text();
  expect(observed).toContain("共享 CPU 并发上限 1 核");
  expect(observed).toContain("已保存线程优先级策略：全部核");
  expect(x.w.text()).toContain("Go 检测 CPU · 共享 CPU 并发上限 1 核");
});

it("labels the saved efficiency policy without guessing an all-core count", async () => {
  const x = privacyHarness(async () => reply(saved("efficiency"))); cleanups.push(() => x.w.unmount()); await flushPromises();
  expect(x.w.get('[data-privacy-core-choice="all"]').text()).toBe("全部核");
  expect(x.w.get('[data-privacy-core-choice="efficiency"]').text()).toBe("仅用能效核（6 核）");
  const observed = x.w.get("[data-privacy-model-cores-observed]").text();
  expect(observed).toContain("共享 CPU 并发上限 6 核");
  expect(observed).toContain("已保存线程优先级策略：仅用能效核");
  expect(x.w.text()).toContain("Go 检测 CPU · 共享 CPU 并发上限 6 核");
  expect(x.p.draft.value?.model_cores).toBe("efficiency");
});

it("hides the control on an old API and never sends model_cores back to it", async () => {
  let current: unknown = doc();
  const bodies: Record<string, unknown>[] = [];
  const x = privacyHarness(async (url, init) => {
    if (init.method === "GET") return reply(current);
    bodies.push({ url, body: JSON.parse(init.body!) });
    return reply(url.endsWith("/preview") ? { text: "", hits: [], simulation: false, truncated: false } : current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  expect(x.w.find("[data-privacy-core-choice]").exists()).toBe(false);
  expect(x.w.find("[data-privacy-model-cores-observed]").exists()).toBe(false);
  expect(x.p.document.value?.cores_supported).toBe(false);
  x.p.draft.value!.model_cores = "efficiency";
  await flushPromises();
  await x.click("保存"); await flushPromises();
  expect((bodies[0].body as { settings: Record<string, unknown> }).settings).not.toHaveProperty("model_cores");
  await x.p.preview("synthetic"); await flushPromises();
  expect((bodies[1].body as { settings: Record<string, unknown> }).settings).not.toHaveProperty("model_cores");
});

it("carries model_cores on preview only after the core capability is observed", async () => {
  const bodies: Record<string, unknown>[] = [];
  const x = privacyHarness(async (url, init) => {
    if (init.method === "GET") return reply(saved("all"));
    bodies.push(JSON.parse(init.body!) as Record<string, unknown>);
    return reply(url.endsWith("/preview") ? { text: "", hits: [], simulation: false, truncated: false } : saved("efficiency"));
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  x.p.draft.value!.model_cores = "efficiency";
  await x.p.preview("synthetic"); await flushPromises();
  expect((bodies[0].settings as Record<string, unknown>).model_cores).toBe("efficiency");
});
