// @vitest-environment jsdom
import { expect, it, vi } from "vitest";
import { defineComponent, h, shallowRef } from "vue";
import { mount, flushPromises } from "@vue/test-utils";
import { useMasking } from "../src/composables/useMasking";
import Masking from "../src/pages/Masking.vue";
import { emptyState } from "../src/control/state/store";
import { fixture } from "./fake-control";
import { record, summary } from "./control/privacy-fixtures";
import { reply, barrier } from "./privacy-harness";
import type { FetchLike } from "../src/control/api/client";
const hit = { id: "h1", kind: "TOKEN", by: "rule", action: "mask", placeholder: "[TOKEN]", length: 12, count: 1 };
function setup(fetch: FetchLike) {
  const state = shallowRef({ ...emptyState(), phase: "connected" as const, snapshot: fixture(), generation: 1 });
  let p!: ReturnType<typeof useMasking>;
  const w = mount(defineComponent({ setup() { p = useMasking(state, fetch); return () => h(Masking, { controller: p }); } }));
  const click = async (label: string) => { const b = w.findAll("button").find(b => b.text() === label); if (!b) throw Error("missing safe control"); await b.trigger("click"); await flushPromises(); };
  return { w, state, get p() { return p; }, click };
}
it("masking reveal requires user and record scope", async () => {
  let payloads = 0, reveals = 0, scoped = false;
  const copy = vi.fn().mockResolvedValue(undefined); Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: copy } });
  const spies = [vi.spyOn(Storage.prototype, "setItem"), vi.spyOn(console, "log"), vi.spyOn(console, "error")];
  const x = setup(async (url, i) => {
    if (url.endsWith("/payload")) { payloads++; return reply({ body: "synthetic-body", snips: [{ hit_id: "h1", text: "synthetic-snip" }] }); }
    if (url.endsWith("/reveal")) { reveals++; scoped = url.endsWith("/r1/reveal") && i.body === JSON.stringify({ hit_id: "h1" }); return reply({ value: "synthetic-original" }); }
    return reply(url.endsWith("/r1") ? { ...record(), payload_available: true, values: [hit], dispatch_attempted: true } : url.includes("/summary") ? summary() : { records: [record()], coverage: "partial", truncated: false, next_cursor: "" });
  });
  try {
    await flushPromises(); await x.p.open("r1"); await flushPromises(); expect(payloads === 0 && reveals === 0 && copy.mock.calls.length === 0).toBe(true);
    await x.p.reveal("not-owned"); expect(reveals).toBe(0);
    await x.click("展开正文与片段"); await x.click("查看原值"); expect(payloads === 1 && reveals === 1 && scoped && copy.mock.calls.length === 0).toBe(true);
    await x.click("复制原值"); expect(copy.mock.calls.length).toBe(1);
    expect(spies.every(s => s.mock.calls.length === 0)).toBe(true);
    await x.click("关闭详情"); expect(x.p.detail.value === null && !x.w.text().includes("synthetic-original")).toBe(true);
  } finally { x.w.unmount(); spies.forEach(s => s.mockRestore()); }
});
it("410 and late payload never invent or revive original on identity/page change", async () => {
  const pending = barrier<Response>(); let late = false;
  const x = setup(async url => url.endsWith("/payload") ? pending.promise : url.endsWith("/reveal") ? reply({ error: { code: "privacy_journal_unavailable" } }, 410) : reply(url.endsWith("/r1") ? { ...record(), values: [hit] } : url.includes("/summary") ? summary() : { records: [], coverage: "partial", truncated: false, next_cursor: "" }));
  try {
    await flushPromises(); await x.p.open("r1"); await x.p.reveal("h1"); await flushPromises(); expect(x.w.text().includes("原文已不可用")).toBe(true);
    const loading = x.p.loadPayload(); await flushPromises(); x.state.value = { ...x.state.value, snapshot: { ...fixture(), server_epoch: "new-epoch" } }; await flushPromises(); pending.resolve(reply({ body: "synthetic-late", snips: [] })); await loading; late = x.w.text().includes("synthetic-late"); expect(!late && x.p.detail.value === null).toBe(true);
  } finally { x.w.unmount(); }
  expect(x.p.detail.value === null).toBe(true);
});
it("large body uses bounded replaceable Unicode windows and discards iteration", async () => {
  const body = JSON.stringify({ text: ('\\\"中文😀\n').repeat(190000) });
  const x = setup(async url => reply(url.endsWith("/payload") ? { body, snips: [] } : url.endsWith("/r1") ? record() : url.includes("/summary") ? summary() : { records: [], coverage: "partial", truncated: false, next_cursor: "" }));
  try {
    await flushPromises(); await x.p.open("r1"); await x.click("展开正文与片段");
    let reconstructed = "", windows = 0;
    do {
      const rows = x.w.findAll("[data-body-row]"); expect(rows.length > 0 && rows.length <= 200).toBe(true);
      expect(rows.every(r => r.text().length <= 512 && !/[\uD800-\uDBFF]$|^[\uDC00-\uDFFF]/u.test(r.text()))).toBe(true);
      reconstructed += rows.map(r => r.element.textContent).join(""); windows++;
      const b = x.w.find('[data-body-next]'); if (!b.exists()) break; await b.trigger("click");
    } while (windows < 5000);
    expect(reconstructed === body && windows > 1).toBe(true);
    await x.click("关闭详情"); expect(x.w.findAll("[data-body-row]").length === 0 && x.p.detail.value === null).toBe(true);
  } finally { x.w.unmount(); }
});
it("page unmount aborts pending scoped requests even when fetch ignores abort", async () => {
  const pending = barrier<Response>(); let signal: AbortSignal | undefined;
  const x = setup(async (url, i) => {
    if (url.endsWith("/reveal")) { signal = i.signal; return pending.promise; }
    return reply(url.endsWith("/r1") ? { ...record(), values: [hit] } : url.includes("/summary") ? summary() : { records: [], coverage: "partial", truncated: false, next_cursor: "" });
  });
  await flushPromises(); await x.p.open("r1"); const revealing = x.p.reveal("h1"); await flushPromises(); x.w.unmount();
  expect(signal?.aborted === true && x.p.detail.value === null).toBe(true);
  pending.resolve(reply({ value: "synthetic-late-original" })); await revealing;
  expect(x.p.detail.value === null && !x.p.busy.value).toBe(true);
});
it("new detail wins an older record response and clear releases payload and revealed strings before POST", async () => {
  const old = barrier<Response>(), clearing = barrier<Response>(); let signal: AbortSignal | undefined;
  const x = setup(async (url, i) => {
    if (url.endsWith("/records/old")) { signal = i.signal; return old.promise; }
    if (url.endsWith("/clear")) return clearing.promise;
    if (url.endsWith("/payload")) return reply({ body: "synthetic-body", snips: [] });
    if (url.endsWith("/reveal")) return reply({ value: "synthetic-original" });
    return reply(url.endsWith("/r1") ? { ...record(), values: [hit] } : url.includes("/summary") ? summary() : { records: [], coverage: "partial", truncated: false, next_cursor: "" });
  });
  try {
    await flushPromises(); const opening = x.p.open("old"); await flushPromises(); await x.p.open("r1");
    old.resolve(reply({ ...record(), id: "old" })); await opening; expect(signal?.aborted && x.p.detail.value?.record.id === "r1").toBe(true);
    await x.p.loadPayload(); await x.p.reveal("h1"); await flushPromises(); expect(x.w.text().includes("synthetic-original")).toBe(true);
    const cleared = x.p.clear(); await flushPromises(); expect(x.p.detail.value === null && !x.w.text().includes("synthetic-original") && x.w.findAll('[data-body-row]').length === 0).toBe(true);
    clearing.resolve(reply(summary())); await cleared; expect(x.p.detail.value === null).toBe(true);
  } finally { x.w.unmount(); }
});
it("literal newline body windows preserve all text without unbounded rows", async () => {
  const body = ('中😀\\\"\n').repeat(300);
  const x = setup(async url => reply(url.endsWith("/payload") ? { body, snips: [] } : url.endsWith("/r1") ? record() : url.includes("/summary") ? summary() : { records: [], coverage: "partial", truncated: false, next_cursor: "" }));
  try {
    await flushPromises(); await x.p.open("r1"); await x.click("展开正文与片段");
    const first = x.w.findAll('[data-body-row]'); expect(first.length === 200).toBe(true); let joined = first.map(r => r.element.textContent).join('');
    await x.w.get('[data-body-next]').trigger('click'); const last = x.w.findAll('[data-body-row]'); joined += last.map(r => r.element.textContent).join('');
    expect(last.length === 100 && joined === body).toBe(true);
  } finally { x.w.unmount(); }
});
it("exact 4 MiB minified body stays bounded at first and subsequent DOM windows", async () => {
  const body = '"' + 'x'.repeat(4 * 1024 * 1024 - 2) + '"';
  const x = setup(async url => reply(url.endsWith("/payload") ? { body, snips: [] } : url.endsWith("/r1") ? record() : url.includes("/summary") ? summary() : { records: [], coverage: "partial", truncated: false, next_cursor: "" }));
  try {
    await flushPromises(); await x.p.open("r1"); expect(x.w.findAll('[data-body-row]').length === 0).toBe(true);
    await x.click("展开正文与片段"); const first = x.w.findAll('[data-body-row]'); expect(first.length === 200 && first.every(r => (r.element.textContent?.length ?? 0) <= 512)).toBe(true);
    await x.w.get('[data-body-next]').trigger('click'); expect(x.w.findAll('[data-body-row]').length === 200).toBe(true);
    x.p.close(); await flushPromises(); expect(x.p.detail.value === null && x.w.findAll('[data-body-row]').length === 0).toBe(true);
  } finally { x.w.unmount(); }
});
