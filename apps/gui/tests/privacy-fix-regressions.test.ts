// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { privacyHarness, reply, barrier } from "./privacy-harness";
import { document as doc, model, withModel, withSelection } from "./control/privacy-fixtures";
const cleanups: (() => void)[] = [];
afterEach(() => { cleanups.splice(0).forEach(f => f()); vi.useRealTimers(); });

const policy = (base: ReturnType<typeof doc>, model_id: "astrlink-guard" | "privacy-filter-q8", enabled: boolean, revision: string) =>
  ({ ...withSelection(base, model_id), revision, settings: { ...base.settings, model_id, model_enabled: enabled } });

it("a fresh removal observation that newly disables an enabled selection is published, not posted", async () => {
  const initial = doc(), fresh = policy(initial, "astrlink-guard", true, "fresh");
  let gets = 0; const posts: { path: string; body: { base_revision: string } }[] = [];
  const x = privacyHarness(async (url, i) => {
    if (i.method === "GET") { gets++; return reply(gets === 1 ? initial : fresh); }
    posts.push({ path: url.split("/").at(-1)!, body: JSON.parse(i.body!) }); return reply(model());
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.p.modelOperation("remove", "astrlink-guard"); await flushPromises();
  expect(posts).toEqual([]); expect(x.p.busy.value).toBe(false);
  expect(x.p.document.value?.revision).toBe("fresh"); expect(x.p.document.value?.settings.model_enabled).toBe(true);
  expect(x.w.text()).toContain("最新状态与点击时不同"); expect(x.w.text()).toContain("再次点击移除");
  // The shown observation now includes the enabled selection, so the next click
  // is an explicit authorization and uses the fresh revision.
  await x.p.modelOperation("remove", "astrlink-guard"); await flushPromises();
  expect(posts.map(post => post.path)).toEqual(["remove"]);
  expect(posts[0].body.base_revision).toBe("fresh");
  expect(x.p.removeOutcome.value).toBe("success"); expect(x.p.busy.value).toBe(false);
});

it("a fresh removal observation with different policy facts also requires a fresh click", async () => {
  const initial = doc(), fresh = policy(initial, "privacy-filter-q8", true, "changed");
  let gets = 0, removes = 0;
  const x = privacyHarness(async (_, i) => { if (i.method === "GET") return reply(++gets === 1 ? initial : fresh); removes++; return reply(model()); });
  cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.p.modelOperation("remove", "astrlink-guard"); await flushPromises();
  expect(removes).toBe(0); expect(x.p.document.value?.revision).toBe("changed");
  expect(x.p.document.value?.settings.model_id).toBe("privacy-filter-q8");
  expect(x.w.text()).toContain("最新状态与点击时不同");
});

it.each([true, false])("a saved main switch change to %s for the enabled selection requires another removal click", async enabled => {
  const installed = withModel(doc(), "astrlink-guard", { installed: true });
  const initial = { ...installed, settings: { ...installed.settings, enabled: !enabled, model_enabled: true } };
  const fresh = { ...initial, revision: "fresh", settings: { ...initial.settings, enabled } };
  let gets = 0; const writes: { model_id: string; base_revision: string }[] = [];
  const x = privacyHarness(async (_, i) => {
    if (i.method === "GET") return reply(++gets === 1 ? initial : fresh);
    writes.push(JSON.parse(i.body!)); return reply(model());
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  const draftSelection = x.w.get('[data-privacy-model-choice="privacy-filter-q8"]');
  await draftSelection.trigger("click");
  await x.click("移除 AstrLink Guard"); await flushPromises();
  expect(writes).toEqual([]);
  expect(x.p.document.value?.revision).toBe("fresh");
  expect(x.w.text()).toContain("再次点击移除");
  const saved = x.w.get("[data-privacy-selected-model]").text();
  expect(saved).toContain("已保存：AstrLink Guard");
  expect(saved).toContain(enabled ? "本地模型检测已启用" : "本地模型检测未启用");
  expect(draftSelection.attributes("aria-pressed")).toBe("true");
  expect(x.p.baseRevision.value).toBe("rev-1");

  await x.click("移除 AstrLink Guard"); await flushPromises();
  expect(writes).toEqual([{ model_id: "astrlink-guard", base_revision: "fresh" }]);
});

it("a pending removal reserves busy and a competing action cannot cancel its prerequisite read", async () => {
  let gets = 0, removes = 0, downloads = 0; const preRemove = barrier<Response>(); let preSignal: AbortSignal | undefined;
  const x = privacyHarness(async (url, i) => {
    if (i.method === "GET") { gets++; if (gets === 2) { preSignal = i.signal; return preRemove.promise; } return reply(doc()); }
    if (url.endsWith("/remove")) { removes++; return reply(model()); }
    downloads++; return reply({ operation_id: "synthetic-op", state: "downloading" }, 202);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  const removal = x.p.modelOperation("remove", "astrlink-guard"); await flushPromises();
  expect(gets).toBe(2); expect(x.p.busy.value).toBe(true); expect(preSignal?.aborted).toBe(false);
  expect(await x.p.modelOperation("download", "astrlink-guard")).toBeUndefined();
  await flushPromises(); expect(downloads).toBe(0); expect(x.p.busy.value).toBe(true); expect(preSignal?.aborted).toBe(false);
  preRemove.resolve(reply(doc())); await removal; await flushPromises();
  expect(removes).toBe(1); expect(downloads).toBe(0); expect(x.p.busy.value).toBe(false);
  expect(x.p.removeOutcome.value).toBe("success");
});

it("a failed prerequisite read releases the reserved slot without posting", async () => {
  let gets = 0, removes = 0;
  const x = privacyHarness(async (_, i) => { if (i.method === "GET") { gets++; if (gets > 1) throw Error("synthetic-fault"); return reply(doc()); } removes++; return reply(model()); });
  cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.p.modelOperation("remove", "astrlink-guard"); await flushPromises();
  expect(removes).toBe(0); expect(x.p.busy.value).toBe(false); expect(x.p.removeOutcome.value).toBe("none");
  expect(x.w.text()).toContain("未执行移除");
});

it("model operation refresh keeps dirty settings and their original CAS base", async () => {
  let current = doc(), gets = 0, puts = 0; const bodies: { base_revision: string }[] = [];
  const x = privacyHarness(async (_, i) => {
    if (i.method === "GET") { gets++; return reply(current); }
    if (i.method === "POST") { current = withModel({ ...current, revision: "observed" }, "astrlink-guard", { installed: true }); return reply({ operation_id: "synthetic-op", state: "downloading" }, 202); }
    const body = JSON.parse(i.body!) as { base_revision: string }; bodies.push(body);
    if (++puts === 1) return reply({ error: { code: "privacy_revision_conflict" } }, 409);
    return reply(current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.w.get('[name="privacy-words"]').setValue("synthetic-draft");
  await x.click("下载 AstrLink Guard（约 37 MB）"); await flushPromises();
  expect(current.revision).toBe("observed"); expect(x.p.document.value?.revision).toBe("observed");
  expect(x.p.baseRevision.value).toBe("rev-1"); expect(x.p.dirty.value).toBe(true);
  expect(x.p.draft.value?.words).toEqual(["synthetic-draft"]);
  expect(x.w.text()).toContain("设置已在别处更新");
  await x.click("保存"); await flushPromises();
  expect(bodies.map(body => body.base_revision)).toEqual(["rev-1"]);
  expect(x.p.draft.value?.words).toEqual([]); expect(x.w.text()).toContain("草稿已丢弃");
  expect(current.revision).toBe("observed");
});

it("polling keeps dirty settings and their original CAS base", async () => {
  vi.useFakeTimers(); let gets = 0;
  const x = privacyHarness(async (_, i) => i.method === "GET" ? reply(++gets === 1 ? withModel(doc(), "astrlink-guard", { downloading: true }) : { ...doc(), revision: "polled" }) : reply(model()));
  cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.w.get('[name="privacy-words"]').setValue("synthetic-draft");
  await vi.advanceTimersByTimeAsync(1000); await flushPromises();
  expect(gets).toBe(2); expect(x.p.document.value?.revision).toBe("polled"); expect(x.p.baseRevision.value).toBe("rev-1");
  expect(x.p.draft.value?.words).toEqual(["synthetic-draft"]); expect(x.w.text()).toContain("设置已在别处更新");
});

it("a poll started clean keeps a selection edited while the GET is in flight until explicit discard", async () => {
  vi.useFakeTimers(); let gets = 0;
  const held = barrier<Response>();
  const fresh = { ...doc(), revision: "polled" };
  const x = privacyHarness(async () => {
    if (++gets === 1) return reply(withModel(doc(), "astrlink-guard", { downloading: true }));
    return gets === 2 ? held.promise : reply(fresh);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await vi.advanceTimersByTimeAsync(1000);
  expect(gets).toBe(2); expect(x.p.dirty.value).toBe(false);
  const selection = x.w.get('[data-privacy-model-choice="privacy-filter-q8"]');
  await selection.trigger("click");
  held.resolve(reply(fresh)); await flushPromises();
  expect(x.p.document.value?.revision).toBe("polled");
  expect(selection.attributes("aria-pressed")).toBe("true");
  expect(x.p.baseRevision.value).toBe("rev-1");
  expect(x.w.text()).toContain("设置已在别处更新");

  await x.click("放弃"); await flushPromises();
  expect(selection.attributes("aria-pressed")).toBe("false");
  expect(x.p.baseRevision.value).toBe("polled");
  expect(x.p.dirty.value).toBe(false);
});
