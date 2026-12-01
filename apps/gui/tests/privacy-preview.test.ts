// @vitest-environment jsdom
import { expect, it, vi } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { privacyHarness, reply, barrier } from "./privacy-harness";
import { document as doc } from "./control/privacy-fixtures";
it("privacy preview has no persistent side effects and distinguishes simulation, sources and actions", async () => {
  const stores = [vi.spyOn(Storage.prototype, "setItem"), vi.spyOn(console, "log"), vi.spyOn(console, "error")];
  const bodies: unknown[] = [];
  const x = privacyHarness(async (url, i) => {
    if (!url.endsWith("/preview")) return reply(doc()); bodies.push(JSON.parse(i.body!));
    return reply({ text: "synthetic-output", simulation: true, truncated: false, hits: ["mask", "warn", "block"].map((action, j) => ({ id: `hit-${j}`, kind: "TOKEN", by: "rule", action, placeholder: "[TOKEN]", length: 12, count: 1 })) });
  });
  try {
    await flushPromises(); await x.w.get('[name="privacy-preview"]').setValue("synthetic-input"); await x.click("运行预览"); await flushPromises();
    expect(bodies).toMatchObject([{ base_revision: "rev-1", text: "synthetic-input", settings: { enabled: false } }]);
    expect(x.w.text()).toContain("模拟"); for (const s of ["替换 mask", "警告 warn", "阻止 block", "rule"]) expect(x.w.text()).toContain(s);
    await x.click("清除预览"); expect(x.p.previewResult.value).toBeNull();
    expect((x.w.get('[name="privacy-preview"]').element as HTMLTextAreaElement).value.length).toBe(0);
    expect(stores.every(s => s.mock.calls.length === 0)).toBe(true);
  } finally { x.w.unmount(); stores.forEach(s => s.mockRestore()); }
});
it("cancel clears originals and aborts pending preview and early read without leaving loading stuck", async () => {
  const pendingPreview = barrier<Response>(), earlyRead = barrier<Response>(); let gets = 0; let previewSignal: AbortSignal | undefined;
  const x = privacyHarness(async (url, i) => {
    if (url.endsWith("/preview")) { previewSignal = i.signal; return pendingPreview.promise; }
    return ++gets === 1 ? reply(doc()) : earlyRead.promise;
  });
  try {
    await flushPromises(); await x.w.get('[name="privacy-preview"]').setValue("synthetic-input"); await x.click("运行预览"); await flushPromises();
    const reading = x.p.reload(); await flushPromises(); await x.click("清除预览"); await flushPromises();
    expect(previewSignal?.aborted).toBe(true); expect(x.p.busy.value).toBe(false); expect(x.p.loading.value).toBe(false);
    earlyRead.resolve(reply(doc())); pendingPreview.resolve(reply({ text: "synthetic-output", simulation: true, hits: [], truncated: false })); await reading; await flushPromises();
    expect(x.p.previewResult.value).toBeNull();
    x.visible.value = false; await flushPromises(); expect(x.p.document.value).toBeNull();
  } finally { x.w.unmount(); }
});
