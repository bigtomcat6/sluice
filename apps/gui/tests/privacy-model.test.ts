// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { inspect } from "node:util";
import { flushPromises } from "@vue/test-utils";
import { privacyHarness, reply, barrier } from "./privacy-harness";
import { document as doc, model, withModel, withSelection } from "./control/privacy-fixtures";
const cleanups: (() => void)[] = [];
afterEach(() => { cleanups.splice(0).forEach(f => f()); vi.useRealTimers(); });
// Keep private words out of assertion diffs, including synthetic fixtures.
function expectPrivateWords(actual: unknown, expected: readonly string[], caseID: string) {
  expect(Array.isArray(actual) && actual.length === expected.length && expected.every((word, index) => actual[index] === word), caseID).toBe(true);
}
it("P15-R2 diagnostics retain only fixed IDs and boolean mismatch metadata", () => {
  const privateWords = ["synthetic-intent", "synthetic-other-intent"];
  for (const actual of [[privateWords[1], privateWords[0]], [privateWords[0]], undefined]) {
    let caught: unknown;
    try { expectPrivateWords(actual, privateWords, "P15-R2-01"); } catch (error) { caught = error; }
    expect(caught instanceof Error, "P15-R2-02").toBe(true);
    if (!(caught instanceof Error)) return;
    expect("actual" in caught && caught.actual === false && "expected" in caught && caught.expected === true, "P15-R2-03").toBe(true);
    const diagnostics = [String(caught), inspect(caught), JSON.stringify(caught)];
    expect(diagnostics.every(text => text.includes("P15-R2-01") && privateWords.every(word => !text.includes(word))), "P15-R2-04").toBe(true);
  }
});
it("pre-C timeout then old GET and later C warning never prove remove completion, even after manual GET/new serial", async () => {
  vi.useFakeTimers(); let current = doc(), posts = 0, removes = 0, gets = 0; const blocked = barrier<Response>();
  const getSignals: AbortSignal[] = []; let postSignal: AbortSignal | undefined, freshGetWasCanceled = false;
  const x = privacyHarness(async (_, i) => { if (i.method === "GET") { gets++; getSignals.push(i.signal); freshGetWasCanceled ||= i.signal.aborted; return reply(current); } posts++; if (i.method === "POST") { removes++; postSignal = i.signal; } return i.method === "PUT" ? reply(current) : blocked.promise; }); cleanups.push(() => x.w.unmount()); await flushPromises();
  const operation = x.p.modelOperation("remove", "astrlink-guard"); await vi.advanceTimersByTimeAsync(30_001); await operation; await flushPromises();
  // mount GET, the mandatory fresh pre-remove GET, then the post-request GET.
  expect(x.w.text()).toContain("移除结果未知，操作可能仍在进行"); expect(gets).toBe(3);
  expect(postSignal?.aborted).toBe(true); expect(getSignals[1]).not.toBe(postSignal); expect(freshGetWasCanceled).toBe(false);
  current = withModel({ ...doc("privacy_cleanup_pending"), revision: "committed" }, "astrlink-guard", { installed: false });
  blocked.resolve(reply(model())); await x.p.reload(); await x.p.save(); await flushPromises();
  expect(x.w.text()).toContain("移除结果未知，操作可能仍在进行"); expect(x.p.document.value?.revision).toBe("committed");
  expect(posts).toBe(2); // one remove, one explicit settings save; never retry remove
  expect(removes).toBe(1);
  expect(x.errors).toEqual([]); expect(x.successes.some(s => s.includes("移除"))).toBe(false);
  await vi.advanceTimersByTimeAsync(5000); expect(gets).toBe(4);
});
it.each([true, false])("terminal remove %s needs a NEW post-response GET; preserves error beside fresh committed facts", async ok => {
  const post = barrier<Response>(), early = barrier<Response>(); let gets = 0; const order: string[] = [];
  const x = privacyHarness(async (_, i) => {
    if (i.method !== "GET") { order.push("post"); return post.promise; }
    gets++; order.push(`get-${gets}`); if (gets === 3) return early.promise;
    return reply(gets > 3 ? withModel({ ...doc("privacy_cleanup_pending"), revision: "fresh" }, "astrlink-guard", { installed: false }) : doc());
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  const operation = x.p.modelOperation("remove", "astrlink-guard"); await flushPromises(); const reading = x.p.reload(); await flushPromises();
  order.push("terminal"); post.resolve(ok ? reply(model()) : reply({ error: { code: "privacy_model_install_failed" } }, 500));
  await operation; early.resolve(reply({ ...doc(), revision: "early" })); await reading; await flushPromises();
  // get-2 is the fresh pre-remove observation; get-3 was already in flight before the
  // terminal response and therefore cannot prove completion.
  expect(order).toEqual(["get-1", "get-2", "post", "get-3", "terminal", "get-4"]);
  expect(x.p.document.value?.revision).toBe("fresh"); expect(x.p.docSync.value).toBe("synced");
  expect(x.p.document.value?.settings.model_enabled).toBe(false); expect(x.p.document.value?.models["astrlink-guard"].installed).toBe(false);
  expect(x.p.removeOutcome.value).toBe(ok ? "success" : "error");
  expect(x.w.text()).toContain("重启可能需要显式修复"); if (!ok) expect(x.w.text()).toContain("移除操作失败");
});
it("terminal GET failure preserves pending result and gates next mutation until authoritative reload", async () => {
  let gets = 0, fail = true, posts = 0;
  const x = privacyHarness(async (_, i) => { if (i.method !== "GET") { posts++; return reply(model()); } gets++; if (gets > 2 && fail) throw Error("synthetic-fault"); return reply(doc()); }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.p.modelOperation("remove", "astrlink-guard"); await flushPromises(); expect(x.w.text()).toContain("操作已结束，状态同步未完成");
  await x.p.save(); expect(posts).toBe(1); expect(x.p.removeOutcome.value).toBe("success");
  fail = false; await x.p.reload(); expect(x.p.docSync.value).toBe("synced");
});
it.each([false, true])("save after failed terminal sync preserves edited draft and original CAS base (revision changed: %s)", async changed => {
  let current = doc(), gets = 0, posts = 0;
  const puts: { base_revision: string; settings: typeof current.settings }[] = [], order: string[] = [];
  const x = privacyHarness(async (_, i) => {
    order.push(i.method);
    if (i.method === "GET") { if (++gets === 3) throw Error("synthetic-fault"); return reply(current); }
    if (i.method === "POST") { posts++; return reply(model()); }
    const put = JSON.parse(i.body!); puts.push(put);
    if (put.base_revision !== current.revision) return reply({ error: { code: "privacy_revision_conflict" } }, 409);
    current = { ...current, revision: "saved", settings: put.settings }; return reply(current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.p.modelOperation("remove", "astrlink-guard"); await flushPromises();
  expect(x.p.docSync.value).toBe("pending"); expect(x.w.text()).toContain("操作已结束，状态同步未完成");
  await x.w.get('[name="privacy-enabled"]').setValue(true);
  await x.w.get('[name="privacy-words"]').setValue("synthetic-intent");
  current = { ...doc("privacy_cleanup_pending"), revision: changed ? "other-editor" : "rev-1" };
  await x.click("保存"); await flushPromises();
  expect(puts.length, "P15-R2-05").toBe(1);
  expect(puts[0]?.base_revision).toBe("rev-1"); expect(puts[0]?.settings.enabled).toBe(true);
  expectPrivateWords(puts[0]?.settings.words, ["synthetic-intent"], "P15-R2-06");
  expect(order).toEqual(changed ? ["GET", "GET", "POST", "GET", "GET", "PUT", "GET"] : ["GET", "GET", "POST", "GET", "GET", "PUT"]);
  expect(posts).toBe(1); expect(x.p.removeOutcome.value).toBe("success"); expect(x.p.docSync.value).toBe("synced");
  expect(x.w.text()).toContain("重启可能需要显式修复"); expect(x.w.text()).not.toContain("状态同步未完成");
  if (changed) {
    expect(x.errors).toHaveLength(1); expect(x.successes).not.toContain("隐私设置已保存");
    expect(x.p.document.value?.revision).toBe("other-editor"); expectPrivateWords(x.p.draft.value?.words, [], "P15-R2-07");
    expect(x.w.text()).toContain("草稿已丢弃");
  } else {
    expect(x.errors).toEqual([]); expect(x.successes).toContain("隐私设置已保存");
    expectPrivateWords(x.p.document.value?.settings.words, ["synthetic-intent"], "P15-R2-08"); expect(x.p.baseRevision.value).toBe("saved");
  }
});
it("model mutation still waits for fresh prerequisite facts after terminal sync failure", async () => {
  let gets = 0; const fresh = barrier<Response>(), cancel = barrier<Response>(), order: string[] = [];
  const x = privacyHarness(async (url, i) => {
    order.push(i.method === "GET" ? "GET" : url.split("/").at(-1)!);
    if (i.method !== "GET") return url.endsWith("/cancel") ? cancel.promise : reply(model());
    gets++;
    if (gets === 3) throw Error("synthetic-fault");
    return gets === 4 ? fresh.promise : reply(doc());
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.p.modelOperation("remove", "astrlink-guard");
  const operation = x.p.modelOperation("cancel", "astrlink-guard"); await flushPromises();
  expect(order).toEqual(["GET", "GET", "remove", "GET", "GET"]); expect(x.p.docSync.value).toBe("pending");
  fresh.resolve(reply({ ...doc("privacy_cleanup_pending"), revision: "fresh" })); await flushPromises();
  expect(x.p.document.value?.revision).toBe("fresh"); expect(x.p.docSync.value).toBe("synced");
  expect(x.w.text()).toContain("重启可能需要显式修复");
  cancel.resolve(reply(model())); await operation;
  expect(order).toEqual(["GET", "GET", "remove", "GET", "GET", "cancel", "GET"]);
  expect(x.p.docSync.value).toBe("synced"); expect(x.p.removeOutcome.value).toBe("success");
});
it("a failed fresh observation refuses remove rather than acting on a stale revision", async () => {
  let gets = 0, posts = 0;
  const x = privacyHarness(async (_, i) => { if (i.method === "GET") { gets++; if (gets > 1) throw Error("synthetic-fault"); return reply(doc()); } posts++; return reply(model()); });
  cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.p.modelOperation("remove", "astrlink-guard"); await flushPromises();
  expect(posts).toBe(0); expect(x.p.removeOutcome.value).toBe("none"); expect(x.p.document.value?.revision).toBe("rev-1");
  expect(x.w.text()).toContain("未执行移除");
});
it.each(["fetch", "decode"])("%s failure remains unknown after manual refresh", async fault => {
  const x = privacyHarness(async (_, i) => { if (i.method === "GET") return reply(doc()); if (fault === "fetch") throw Error("synthetic-fault"); return reply({}); }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.p.modelOperation("remove", "astrlink-guard"); await x.p.reload(); expect(x.p.removeOutcome.value).toBe("unknown"); expect(x.errors).toEqual([]);
});
it("polls only visible active downloads, no overlap, stops hidden and never auto-enables", async () => {
  vi.useFakeTimers(); let current = withModel(doc(), "astrlink-guard", { downloading: true }), gets = 0; const held = barrier<Response>();
  const x = privacyHarness(async () => { gets++; return gets === 2 ? held.promise : reply(current); }); cleanups.push(() => x.w.unmount()); await flushPromises();
  expect(x.w.text()).toContain("1.64 GB"); expect(x.w.text()).toContain("约 37 MB"); await vi.advanceTimersByTimeAsync(1000); await flushPromises(); expect(gets).toBe(2);
  await vi.advanceTimersByTimeAsync(5000); expect(gets).toBe(2);
  current = withModel(doc(), "astrlink-guard", { installed: true }); held.resolve(reply(current)); await flushPromises();
  expect(x.p.draft.value?.model_enabled).toBe(false); await vi.advanceTimersByTimeAsync(5000); expect(gets).toBe(2);
  x.visible.value = false; await flushPromises(); await vi.advanceTimersByTimeAsync(5000); expect(gets).toBe(2); expect(x.p.draft.value).toBeNull();
});
it("late model response cannot cross identity; hidden/unmounted pending reads do not revive references", async () => {
  const late = barrier<Response>(); let gets = 0;
  const x = privacyHarness(async (_, i) => { if (i.method !== "GET") return late.promise; gets++; return reply({ ...doc(), revision: `instance-${gets}` }); }); cleanups.push(() => x.w.unmount()); await flushPromises();
  const operation = x.p.modelOperation("remove", "astrlink-guard"); await flushPromises();
  x.state.value = { ...x.state.value, generation: 2, snapshot: { ...x.state.value.snapshot!, server_epoch: "other-epoch" } }; await flushPromises();
  late.resolve(reply(model())); await operation; expect(gets).toBe(3); expect(x.p.removeOutcome.value).toBe("none"); expect(x.p.document.value?.revision).toBe("instance-3");
  x.visible.value = false; await flushPromises(); expect(x.p.document.value).toBeNull(); expect(x.p.draft.value).toBeNull();
});
it("real download/cancel controls issue explicit single POSTs and wait for authority without enabling detection", async () => {
  let current = doc(); const download = barrier<Response>(), paths: string[] = [], bodies: unknown[] = [];
  const x = privacyHarness(async (url, i) => {
    if (i.method === "GET") return reply(current);
    paths.push(url.split("/").at(-1)!); bodies.push(JSON.parse(i.body!));
    if (url.endsWith("/download")) return download.promise;
    current = withModel(doc(), "astrlink-guard", { installed: true }); return reply(model());
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  expect(paths).toEqual([]); await x.click("下载 AstrLink Guard（约 37 MB）"); await flushPromises();
  expect(x.p.document.value?.models["astrlink-guard"].downloading).toBe(false); expect(x.p.busy.value).toBe(true);
  current = withModel(doc(), "astrlink-guard", { downloading: true }); download.resolve(reply({ operation_id: "synthetic-op", state: "downloading" }, 202)); await flushPromises();
  expect(x.p.document.value?.models["astrlink-guard"].downloading).toBe(true); await x.click("取消下载"); await flushPromises();
  expect(paths).toEqual(["download", "cancel"]);
  expect(bodies).toEqual([{ model_id: "astrlink-guard", base_revision: "rev-1" }, { model_id: "astrlink-guard", base_revision: "rev-1" }]);
  expect(x.p.document.value?.models["astrlink-guard"].downloading).toBe(false); expect(x.p.draft.value?.model_enabled).toBe(false);
});
it("a model selector saves through the existing CAS without enabling, downloading, or changing an installed target by itself", async () => {
  let current = withModel(doc("", "privacy-filter-q8"), "privacy-filter-q8", { installed: true }), gets = 0, calls = 0;
  const bodies: { base_revision: string; settings: typeof current.settings }[] = [];
  const x = privacyHarness(async (_, i) => {
    calls++;
    if (i.method === "GET") { gets++; return reply(current); }
    const body = JSON.parse(i.body!) as { base_revision: string; settings: typeof current.settings }; bodies.push(body);
    current = { ...withSelection(current, body.settings.model_id), revision: "saved", settings: body.settings }; return reply(current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  const radio = (id: string) => x.w.get(`[data-privacy-model-choice="${id}"]`);
  expect(radio("privacy-filter-q8").attributes("aria-pressed")).toBe("true");
  await radio("astrlink-guard").trigger("click"); await flushPromises();
  // The draft changes only: no request, no detection toggle, no download.
  expect(calls).toBe(1); expect(x.p.draft.value?.model_id).toBe("astrlink-guard"); expect(x.p.draft.value?.model_enabled).toBe(false);
  expect(x.p.document.value?.settings.model_id).toBe("privacy-filter-q8");
  await x.click("保存"); await flushPromises();
  expect(bodies).toHaveLength(1); expect(bodies[0].base_revision).toBe("rev-1"); expect(bodies[0].settings.model_id).toBe("astrlink-guard");
  expect(bodies[0].settings.model_enabled).toBe(false);
  expect(gets).toBe(1);
  expect(x.p.document.value?.settings.model_id).toBe("astrlink-guard");
  expect(x.p.document.value?.model.model_id).toBe("astrlink-guard");
  expect(x.p.document.value?.models["astrlink-guard"].installed).toBe(false);
  expect(x.p.document.value?.models["privacy-filter-q8"].installed).toBe(true);
  expect(x.errors).toEqual([]);
});
it("installs, cancels, or removes either target, including the inactive one, without changing policy", async () => {
  let current = withModel(doc("", "privacy-filter-q8"), "privacy-filter-q8", { installed: true }), posts = 0;
  const actions: { url: string; body: { model_id: string } }[] = [];
  const x = privacyHarness(async (url, i) => {
    if (i.method === "GET") return reply(current);
    posts++; actions.push({ url: url.split("/").at(-1)!, body: JSON.parse(i.body!) });
    if (url.endsWith("/remove")) current = withModel(current, "privacy-filter-q8", { installed: false, running: false });
    if (url.endsWith("/download")) current = withModel(current, "astrlink-guard", { downloading: true });
    return reply(url.endsWith("/download") ? { operation_id: "synthetic-op", state: "downloading" } : model(JSON.parse(i.body!).model_id));
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.click("下载 AstrLink Guard（约 37 MB）"); await flushPromises();
  expect(x.p.document.value?.settings.model_id).toBe("privacy-filter-q8"); expect(x.p.document.value?.settings.model_enabled).toBe(false);
  expect(x.w.get("[data-privacy-selected-model]").text()).toContain("已保存：Privacy Filter");
  await x.click("移除 Privacy Filter"); await flushPromises();
  expect(actions.map(a => [a.url, a.body.model_id])).toEqual([["download", "astrlink-guard"], ["remove", "privacy-filter-q8"]]);
  expect(actions.every(a => !("operation" in a.body))).toBe(true);
  expect(x.p.document.value?.settings.model_id).toBe("privacy-filter-q8");
  expect(x.p.document.value?.models["astrlink-guard"].downloading).toBe(true);
  expect(x.p.document.value?.models["privacy-filter-q8"].installed).toBe(false);
  expect(x.p.removeOutcome.value).toBe("success");
  expect(posts).toBe(2);
});
it("an unrelated 409 and failed reload cannot hide the unknown remove result or committed warning", async () => {
  let conflict = false;
  const x = privacyHarness(async (_, i) => {
    if (i.method === "GET") { if (conflict) throw Error("synthetic-fault"); return reply(doc("privacy_cleanup_pending")); }
    if (i.method === "PUT") { conflict = true; return reply({ error: { code: "privacy_revision_conflict" } }, 409); }
    throw Error("synthetic-fault");
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.p.modelOperation("remove", "astrlink-guard"); await x.p.save(); await flushPromises();
  expect(x.p.draft.value).toBeNull(); expect(x.w.text()).toContain("移除结果未知，操作可能仍在进行"); expect(x.w.text()).toContain("重启可能需要显式修复");
});
it("keeps both model statuses visible and never mentions Core ML or broader accuracy", async () => {
  const x = privacyHarness(async () => reply(doc())); cleanups.push(() => x.w.unmount()); await flushPromises();
  const text = x.w.text();
  for (const expected of ["AstrLink Guard", "Privacy Filter", "约 37 MB", "1.64 GB", "未安装", "CPU", "helper"]) expect(text).toContain(expected);
  expect(text).not.toContain("Core ML"); expect(text).not.toContain("CoreML"); expect(text).not.toContain("更准确"); expect(text).not.toContain("更好");
});
it("states that a model switch reuses already-read content", async () => {
  const x = privacyHarness(async (_, i) => i.method === "GET" ? reply(doc()) : reply(model()));
  cleanups.push(() => x.w.unmount());
  await flushPromises();
  expect(x.w.text()).toContain("只有当前模型没读过的内容，才沿用切换前模型的检测结果");
  expect(x.w.text()).toContain("当前模型也读过同一段内容时，按当前模型的结果重新打码");
});
