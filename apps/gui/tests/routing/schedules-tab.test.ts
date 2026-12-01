// @vitest-environment jsdom
// Section 2 and 3 of the groups/schedules redesign: the 时段 tab is a single
// searchable list whose detail opens the shared native dialog. Current state
// is read once per open from the existing routing preview; failures stay muted.
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { defineComponent, h, nextTick, shallowRef } from "vue";
import SchedulesTab from "../../src/components/routing/SchedulesTab.vue";
import { decodeConfig, type ConfigDocument } from "../../src/control/config-client";
import type { PolicyDraft } from "../../src/composables/usePolicyDraft";
import { configFixture } from "../config-fixture";
import { peak, policyHarness } from "./policy-harness";
import { whenLabel } from "../../src/routing/order";
import { TEMPLATE_STORAGE_KEY } from "../../src/targetgroups/templates";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); document.body.replaceChildren(); });
const q = (s: string) => document.querySelector<HTMLElement>(s);
const rows = () => [...document.querySelectorAll<HTMLElement>("[data-schedule-select]")];
const templates = () => localStorage.setItem(TEMPLATE_STORAGE_KEY, JSON.stringify({ version: 1, templates: [{ name: "工作日", when: { weekday: [1, 2, 3, 4, 5] } }, { name: "周末", when: { weekday: [6, 7] } }] }));
async function open(change?: (w: any) => void, props: Record<string, unknown> = {}, options: Parameters<typeof policyHarness>[3] = {}) {
  const x = policyHarness("schedules", change, props, options);
  mounted.push(x);
  await flushPromises();
  return x;
}
const peakUsed = (w: any) => { w.groups = [{ id: "g", name: "规则", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "a" } }], else: { provider: "b" } }]; w.links[0].model = "small"; w.links[0].route = [{ group: "g" }]; };
const night = { id: "night", name: "夜间", timezone: "Asia/Shanghai", when: { weekday: [6, 7] } };
const twoSchedules = (w: any) => { w.schedules.push(structuredClone(night)); };

const REV_A = "a".repeat(64), REV_B = "b".repeat(64);
function scheduleDoc(revision = REV_A, schedules: unknown[] = [structuredClone(peak)]): ConfigDocument {
  const raw: any = configFixture();
  raw.revision = revision;
  raw.schedules = structuredClone(schedules);
  return decodeConfig(raw);
}
// A local contract for the three timing cases below. The real tab receives a
// raw document prop and the policy flow separately; these fakes let a test hold
// the GET/document and the flow acknowledgement at different moments.
function fakeFlow() {
  const flow: any = {
    session: shallowRef(null), busy: shallowRef(false), projected: shallowRef(null), applied: shallowRef(null),
    message: shallowRef(""), capabilitiesReady: shallowRef(true), capabilityReason: shallowRef(""), changed: shallowRef(false),
    preview: vi.fn(async () => ({ schedule: { active: true, trace: { path: "when", kind: "all", matched: true }, next_change: null } })),
    remove: vi.fn(async () => false),
    newSchedule: vi.fn(() => false), openSchedule: vi.fn(() => false), importSchedules: vi.fn(() => false),
    updateSchedule: vi.fn(), close: vi.fn(() => { flow.session.value = null; }), apply: vi.fn(async () => false),
  };
  return flow as {
    session: any; busy: any; projected: any; applied: any; message: any; capabilitiesReady: any; capabilityReason: any; changed: any;
    preview: ReturnType<typeof vi.fn>; remove: ReturnType<typeof vi.fn>; newSchedule: ReturnType<typeof vi.fn>; openSchedule: ReturnType<typeof vi.fn>;
    importSchedules: ReturnType<typeof vi.fn>; updateSchedule: ReturnType<typeof vi.fn>; close: ReturnType<typeof vi.fn>; apply: ReturnType<typeof vi.fn>;
  };
}
function mountFake(initial: ConfigDocument, flow: ReturnType<typeof fakeFlow>) {
  const doc = shallowRef<ConfigDocument | null>(initial);
  const Host = defineComponent({ setup: () => () => h(SchedulesTab, { document: doc.value, flow: flow as unknown as PolicyDraft, disabled: false, debounce: 0 }) });
  const wrapper = mount(Host, { attachTo: document.body });
  mounted.push({ wrapper });
  return { wrapper, document: doc, flow };
}
interface PendingPreview { request: any; signal?: AbortSignal; resolve(value: any): void; reject(error: unknown): void }
function pendingPreview(flow: ReturnType<typeof fakeFlow>) {
  const calls: PendingPreview[] = [];
  flow.preview.mockImplementation((request: any, signal?: AbortSignal) => new Promise((resolve, reject) => calls.push({ request, signal, resolve, reject })));
  return calls;
}
async function openDetail(x: ReturnType<typeof mountFake>) {
  await x.wrapper.get('[data-schedule-select="peak"]').trigger("click");
  await flushPromises();
}

it("imports old templates as schedule drafts and writes them only on 生效", async () => {
  templates();
  const x = await open();
  expect(q("[data-import-banner]")!.textContent).toContain("本机有 2 个旧的条件模板");
  expect(q("[data-import-banner]")!.querySelectorAll("button")).toHaveLength(2);
  q("[data-import-templates]")!.click();
  await flushPromises();
  expect(x.puts).toEqual([]);
  expect(x.flow.session.value?.focus).toEqual({ kind: "import", ids: ["schedule-1", "schedule-2"] });
  expect(document.querySelectorAll("[data-import-item]")).toHaveLength(2);
  expect(q(".detail-dialog-title")!.textContent).toBe("导入为时段（草稿）");
  q("[data-policy-apply]")!.click();
  await flushPromises();
  expect(x.puts).toHaveLength(1);
  expect(x.puts[0].schedules.map((s: any) => [s.id, s.name, s.when])).toEqual([["peak", "高峰", expect.anything()], ["schedule-1", "工作日", { weekday: [1, 2, 3, 4, 5] }], ["schedule-2", "周末", { weekday: [6, 7] }]]);
  expect(q("[data-import-banner]")).toBeNull();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
  mounted.pop()!.wrapper.unmount();
  await open();
  expect(q("[data-import-banner]")).toBeNull();
});

it("keeps the prompt after a discarded import, and hides it for good once dismissed", async () => {
  templates();
  await open();
  q("[data-import-templates]")!.click();
  await flushPromises();
  q("[data-policy-discard]")!.click();
  await flushPromises();
  expect(q("[data-import-banner]")).not.toBeNull();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
  q("[data-dismiss-import]")!.click();
  await flushPromises();
  expect(q("[data-import-banner]")).toBeNull();
  mounted.pop()!.wrapper.unmount();
  await open();
  expect(q("[data-import-banner]")).toBeNull();
});

it("lists schedules with a condition summary and how many groups use them", async () => {
  const x = await open(peakUsed);
  expect(x.previews).toEqual([]);
  expect(q("[data-schedule-select='peak']")!.classList.contains("provider-simple-row")).toBe(true);
  expect(q("[data-schedule-select='peak']")!.classList.contains("policy-library-row")).toBe(true);
  expect(q("[data-schedule-select='peak'] .provider-simple-logo")).not.toBeNull();
  expect(q("[data-schedule-select='peak'] .provider-simple-name")).not.toBeNull();
  expect(q("[data-schedule-select='peak'] .provider-simple-subtitle")).not.toBeNull();
  expect(q("[data-schedule-select='peak'] .provider-simple-arrow")).not.toBeNull();
  expect(q("[data-schedule-select='peak'] .policy-library-usage")).not.toBeNull();
  expect(q("[data-schedule-select='peak'] .provider-simple-logo .policy-library-icon")).not.toBeNull();
  expect(q('[data-schedule-select="peak"] [data-schedule-used]')!.textContent).toBe("1 个组");
  expect(q('[data-schedule-select="peak"]')!.textContent).toContain("周一至周五 且 09:00–12:00 · Asia/Shanghai");
  expect(q('[data-schedule-select="peak"] [data-schedule-used]')!.getAttribute("data-unused")).toBeNull();
  expect(x.flow.session.value).toBeNull();
});

it("marks an unused schedule muted instead of showing a zero", async () => {
  const x = await open();
  expect(q('[data-schedule-select="peak"] [data-schedule-used]')!.textContent).toBe("未被使用");
  expect(q('[data-schedule-select="peak"] [data-schedule-used]')!.getAttribute("data-unused")).toBe("");
  expect(x.flow.session.value).toBeNull();
});

it("filters the list by name and condition summary without sorting or dragging controls", async () => {
  const x = await open(twoSchedules);
  expect(q(".service-toolbar")).not.toBeNull();
  expect(q(".service-toolbar .service-toolbar-actions")).not.toBeNull();
  expect(q("[data-schedules-tab] .provider-simple-list")).not.toBeNull();
  expect(rows().map(e => e.getAttribute("data-schedule-select"))).toEqual(["peak", "night"]);
  expect(document.querySelector("[data-drag-id], [data-schedule-sort]")).toBeNull();
  await x.wrapper.get('[aria-label="搜索时段"]').setValue("周六");
  expect(rows().map(e => e.getAttribute("data-schedule-select"))).toEqual(["night"]);
  await x.wrapper.get('[aria-label="搜索时段"]').setValue("09:00");
  expect(rows().map(e => e.getAttribute("data-schedule-select"))).toEqual(["peak"]);
  await x.wrapper.get('[aria-label="搜索时段"]').setValue("不存在");
  expect(rows()).toEqual([]);
  expect(q(".service-list-empty")!.textContent).toBe("没有匹配的时段");
});

it("shows the existing empty explanation and creates from either new button", async () => {
  const x = await open(w => { w.schedules = []; });
  expect(q("[data-schedule-select]")).toBeNull();
  expect(q(".policy-library-empty")!.textContent).toContain("先定义“什么时候”");
  q("[data-new-schedule-empty]")!.click();
  await flushPromises();
  expect(q(".detail-dialog-title")!.textContent).toBe("新建时段");
  expect(q("[data-schedule-editor]")).not.toBeNull();
  expect(x.flow.session.value?.focus).toMatchObject({ kind: "schedule", isNew: true });
});

it("opens one detail dialog, previews once at now with the current document and shows the exact next change", async () => {
  const x = await open(peakUsed);
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  const dialog = q("[data-schedule-dialog]")!;
  expect(dialog.hasAttribute("open")).toBe(true);
  expect(q(".detail-dialog-title")!.textContent).toBe("高峰");
  expect(q(".detail-dialog-subtitle")!.textContent).toContain("时段 · Asia/Shanghai");
  expect(q('[data-edit-schedule="peak"]')).not.toBeNull();
  expect(q(".detail-dialog-close")!.getAttribute("aria-label")).toBe("关闭时段详情");
  expect(q('[data-schedule-select="peak"]')!.getAttribute("aria-expanded")).toBe("true");
  expect(q('[data-schedule-select="peak"]')!.getAttribute("aria-haspopup")).toBe("dialog");
  expect(x.previews).toHaveLength(1);
  expect(x.previews[0]).toMatchObject({ subject: { schedule: "peak" } });
  expect(x.previews[0].at).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$/);
  expect(Math.abs(Date.parse(x.previews[0].at) - Date.now())).toBeLessThan(60_000);
  expect(x.previews[0].draft.groups).toEqual(expect.arrayContaining([expect.objectContaining({ id: "g" })]));
  expect(x.previews[0].draft.schedules).toEqual(expect.arrayContaining([expect.objectContaining({ id: "peak" })]));
  expect(x.previews[0].draft.links).toEqual([expect.objectContaining({ id: "build", model: "small", route: [{ group: "g" }] })]);
  expect(q("[data-schedule-now]")!.textContent).toContain("现在在时段内");
  expect(q("[data-schedule-now]")!.textContent).toBe(`现在在时段内 · 下一次变化 ${whenLabel("2026-11-05T04:00:00Z")}`);
  expect(q('[data-jump-group="g"]')!.textContent).toBe("规则");
  expect(q('[data-jump-route="build"]')).not.toBeNull();
  // Closing and opening again is a new open, so it reads exactly once more.
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(dialog.hasAttribute("open")).toBe(false);
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  expect(x.previews).toHaveLength(2);
});

it("degrades to a muted line when the current-state preview fails", async () => {
  const x = await open(peakUsed);
  (x.flow as any).preview = () => Promise.reject(new Error("preview_unavailable"));
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  const state = q("[data-schedule-now]")!;
  expect(state.textContent).toBe("无法计算当前状态");
  expect(state.className).toContain("schedule-state-muted");
  expect(state.getAttribute("role")).toBe("status");
  expect(q(".detail-dialog-title")!.textContent).toBe("高峰");
  expect(document.querySelectorAll("[data-schedule-now][data-tone], .schedule-state-highlight")).toHaveLength(0);
});

it("ignores a stale preview answer and aborts it when the dialog closes", async () => {
  const x = await open(twoSchedules);
  interface Pending { request: any; signal?: AbortSignal; resolve(value: any): void; reject(error: unknown): void }
  const calls: Pending[] = [];
  (x.flow as any).preview = (request: any, signal?: AbortSignal) => new Promise((resolve, reject) => { calls.push({ request, signal, resolve, reject }); });
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  expect(calls).toHaveLength(1);
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(calls[0]!.signal?.aborted).toBe(true);
  q('[data-schedule-select="night"]')!.click();
  await flushPromises();
  expect(calls).toHaveLength(2);
  calls[0]!.resolve({ schedule: { active: true, trace: { path: "when", kind: "all", matched: true }, next_change: { state: "known", at: "2026-11-05T04:00:00Z" } } });
  await flushPromises();
  expect(q("[data-schedule-now]")!.textContent).toContain("正在计算当前状态");
  calls[1]!.resolve({ schedule: { active: false, trace: { path: "when", kind: "all", matched: false }, next_change: { state: "none_until", checked_until: "2026-11-05T06:00:00Z" } } });
  await flushPromises();
  expect(q("[data-schedule-now]")!.textContent).toContain("不在时段内");
  expect(q("[data-schedule-now]")!.textContent).toContain("前不会变化");
});

it("navigates from a usage group after closing the dialog and never passes the group as a route", async () => {
  const groups: string[] = [];
  const x = await open(peakUsed, { onNavigateGroup: (id: string) => groups.push(id) });
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  q('[data-jump-group="g"]')!.click();
  await flushPromises();
  expect(groups).toEqual(["g"]);
  expect(x.navigated).toEqual([]);
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);

  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  q('[data-jump-route="build"]')!.click();
  await flushPromises();
  expect(x.navigated).toEqual(["build"]);
  expect(groups).toEqual(["g"]);
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
});

it("deletes an unreferenced schedule only after the in-dialog confirmation", async () => {
  const x = await open();
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  q("[data-delete-schedule]")!.click();
  await flushPromises();
  expect(q("[data-delete-confirm]")!.textContent).toContain("删除时段 高峰");
  q("[data-delete-confirm-yes]")!.click();
  await flushPromises();
  expect(x.puts).toHaveLength(1);
  expect(x.puts[0].schedules).toEqual([]);
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
});

it("blocks deleting a used schedule and jumps to its route inside the dialog", async () => {
  const x = await open(peakUsed);
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  q("[data-delete-schedule]")!.click();
  await flushPromises();
  expect(q("[data-delete-blocked]")!.textContent).toContain("高峰 还在使用中，不能删除");
  expect(q("[data-delete-confirm-yes]")).toBeNull();
  expect(q("[data-blocked-groups]")!.textContent).toBe("也被这些组引用：规则");
  q('[data-delete-blocked] [data-jump-route="build"]')!.click();
  await flushPromises();
  expect(x.navigated).toEqual(["build"]);
  expect(x.puts).toEqual([]);
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
});

it("switches the open dialog to editing and asks before discarding through ×, Esc and backdrop", async () => {
  const x = await open();
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  q('[data-edit-schedule="peak"]')!.click();
  await new Promise(r => setTimeout(r, 0));
  await flushPromises();
  expect(q(".detail-dialog-title")!.textContent).toBe("编辑时段");
  expect(q("[data-schedule-editor]")).not.toBeNull();
  expect(q("[data-policy-apply]")).not.toBeNull();
  expect(q("[data-policy-note]")!.textContent).toBe("生效后立即写入配置");
  expect(q(".detail-dialog-footer [data-policy-apply]")).not.toBeNull();
  expect(q(".detail-dialog-body [data-policy-apply]")).toBeNull();
  // The editor keeps its own debounced draft preview: one schedule, at now.
  expect(x.previews.at(-1)).toMatchObject({ subject: { schedule: "peak" }, draft: { schedules: [{ id: "peak" }] } });
  expect(q("[data-preview-active]")!.textContent).toBe("在时段内");

  await x.wrapper.get("[data-schedule-name]").setValue("高峰改");
  await flushPromises();
  const dialog = q("[data-schedule-dialog]")!;

  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-discard-confirm]")!.textContent).toContain("放弃修改？");
  expect(x.flow.session.value).not.toBeNull();
  q("[data-discard-cancel]")!.click();
  await flushPromises();
  expect(q("[data-discard-confirm]")).toBeNull();

  const cancel = new Event("cancel", { cancelable: true });
  dialog.dispatchEvent(cancel);
  await flushPromises();
  expect(cancel.defaultPrevented).toBe(true);
  expect(q("[data-discard-confirm]")).not.toBeNull();
  q("[data-discard-cancel]")!.click();
  await flushPromises();

  dialog.dispatchEvent(new MouseEvent("pointerdown", { bubbles: true, button: 0 }));
  dialog.dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 1 }));
  await flushPromises();
  expect(q("[data-discard-confirm]")).not.toBeNull();
  q("[data-discard-confirm-yes]")!.click();
  await flushPromises();
  expect(x.flow.session.value).toBeNull();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
  expect(x.puts).toEqual([]);
});

it("closes an unchanged edit directly and asks only after a new unsaved schedule", async () => {
  const x = await open();
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  q('[data-edit-schedule="peak"]')!.click();
  await flushPromises();
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-discard-confirm]")).toBeNull();
  expect(x.flow.session.value).toBeNull();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);

  q("[data-new-schedule]")!.click();
  await flushPromises();
  expect(q(".detail-dialog-title")!.textContent).toBe("新建时段");
  expect(x.flow.session.value?.focus).toMatchObject({ kind: "schedule", isNew: true });
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-discard-confirm]")).not.toBeNull();
  q("[data-discard-confirm-yes]")!.click();
  await flushPromises();
  expect(x.flow.session.value).toBeNull();
  expect(x.puts).toEqual([]);
});

it("closes after 生效 only once the Core state acknowledges the write", async () => {
  const x = await open();
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  q('[data-edit-schedule="peak"]')!.click();
  await flushPromises();
  await x.wrapper.get("[data-schedule-name]").setValue("高峰改");
  await flushPromises();
  q("[data-policy-apply]")!.click();
  await flushPromises();
  expect(x.puts).toHaveLength(1);
  expect(x.puts[0].schedules.find((s: any) => s.id === "peak").name).toBe("高峰改");
  expect(x.flow.session.value).toBeNull();
  expect(q("[data-discard-confirm]")).toBeNull();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
  // The list reflects the acknowledged document, not the draft.
  expect(q('[data-schedule-select="peak"] .provider-simple-name')!.textContent).toBe("高峰改");
});

// The disabled hook covers the pre-session case and must not block detail reads.
it("keeps write actions disabled without blocking detail viewing", async () => {
  const x = await open(peakUsed, { disabled: true });
  expect(q("[data-new-schedule]")!.hasAttribute("disabled")).toBe(true);
  expect(q("[data-import-templates]")).toBeNull();
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(true);
  expect(q("[data-edit-schedule='peak']")!.hasAttribute("disabled")).toBe(true);
  expect(q("[data-delete-schedule]")!.hasAttribute("disabled")).toBe(true);
  expect(x.flow.session.value).toBeNull();
  // The dialog's × still closes a read-only detail without a discard prompt.
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
});

// The native × and Esc call the same gate. A pending save (busy) must keep the
// dialog open and must not be mistaken for a discardable draft.
it("refuses to close while a save is busy and closes once it settles", async () => {
  const x = await open();
  q('[data-schedule-select="peak"]')!.click();
  await flushPromises();
  x.flow.busy.value = true;
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-discard-confirm]")).toBeNull();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(true);
  const cancel = new Event("cancel", { cancelable: true });
  q("[data-schedule-dialog]")!.dispatchEvent(cancel);
  await flushPromises();
  expect(cancel.defaultPrevented).toBe(true);
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(true);
  x.flow.busy.value = false;
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
  expect(x.flow.session.value).toBeNull();
});

it("invalidates a completed detail preview when the document revision changes, without reading again", async () => {
  const flow = fakeFlow(), calls = pendingPreview(flow), x = mountFake(scheduleDoc(REV_A), flow);
  await openDetail(x);
  expect(calls).toHaveLength(1);
  calls[0]!.resolve({ schedule: { active: true, trace: { path: "when", kind: "all", matched: true }, next_change: null } });
  await flushPromises();
  expect(q("[data-schedule-now]")!.textContent).toContain("现在在时段内");

  x.document.value = scheduleDoc(REV_B);
  await nextTick();
  await flushPromises();
  expect(q("[data-schedule-now]")!.textContent).toBe("无法计算当前状态");
  expect(calls).toHaveLength(1);
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(true);

  // A new open is a new read; it binds to the revision current at that open.
  q(".detail-dialog-close")!.click();
  await flushPromises();
  await openDetail(x);
  expect(calls).toHaveLength(2);
  expect(calls[1]!.request.at).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$/);
});

it("aborts an in-flight detail preview on a revision change and ignores its late answer", async () => {
  const flow = fakeFlow(), calls = pendingPreview(flow), x = mountFake(scheduleDoc(REV_A), flow);
  await openDetail(x);
  expect(calls).toHaveLength(1);

  x.document.value = scheduleDoc(REV_B);
  await nextTick();
  await flushPromises();
  expect(calls[0]!.signal?.aborted).toBe(true);
  expect(q("[data-schedule-now]")!.textContent).toBe("无法计算当前状态");

  calls[0]!.resolve({ schedule: { active: true, trace: { path: "when", kind: "all", matched: true }, next_change: null } });
  await flushPromises();
  expect(q("[data-schedule-now]")!.textContent).toBe("无法计算当前状态");
  expect(calls).toHaveLength(1);
});

it("keeps the last known detail open while its own deletion waits for the state acknowledgement", async () => {
  const flow = fakeFlow(), x = mountFake(scheduleDoc(REV_A), flow);
  await openDetail(x);
  q("[data-delete-schedule]")!.click();
  await flushPromises();
  flow.remove.mockImplementation(async () => {
    // The GET already omits the row; the snapshot/state confirmation has not
    // arrived yet, so the flow is still waiting and remove() returns false.
    x.document.value = scheduleDoc(REV_B, []);
    flow.busy.value = true;
    flow.message.value = "已保存，正在等待 Core 确认…";
    return false;
  });
  q("[data-delete-confirm-yes]")!.click();
  await flushPromises();
  await flushPromises();
  expect(q("[data-schedule-select]")).toBeNull();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(true);
  expect(q(".detail-dialog-title")!.textContent).toBe("高峰");
  expect(q("[data-schedule-dialog]")!.textContent).toContain("周一至周五 且 09:00–12:00");
  expect(document.body.textContent).toContain("已保存，正在等待 Core 确认");

  // Only the flow's own acknowledgement closes the dialog.
  flow.message.value = "时段已删除";
  flow.busy.value = false;
  await nextTick();
  await flushPromises();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
});

it("keeps the old schedule read-only after an unconfirmed delete and ignores other flow messages", async () => {
  const flow = fakeFlow(), x = mountFake(scheduleDoc(REV_A, [peak, night]), flow);
  await openDetail(x);
  q("[data-delete-schedule]")!.click();
  await flushPromises();
  flow.remove.mockImplementation(async () => {
    flow.busy.value = true;
    flow.message.value = "已保存，正在等待 Core 确认…";
    x.document.value = scheduleDoc(REV_B, [night]);
    return false;
  });
  q("[data-delete-confirm-yes]")!.click();
  await flushPromises();
  flow.busy.value = false;
  flow.message.value = "尚未收到匹配的快照，请检查配置后明确重试（不会自动重试）";
  await flushPromises();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(true);
  expect(q(".detail-dialog-title")!.textContent).toBe("高峰");
  expect(document.body.textContent).toContain("尚未收到匹配的快照");
  expect(q("[data-schedule-now]")!.textContent).toBe("无法计算当前状态");

  q("[data-delete-schedule]")?.click();
  await flushPromises();
  const confirm = q("[data-delete-confirm-yes]");
  confirm?.click();
  await flushPromises();
  expect(flow.remove).toHaveBeenCalledTimes(1);
  expect(confirm).toBeNull();
  expect(q("[data-edit-schedule]")!.hasAttribute("disabled")).toBe(true);

  // The failure settled this delete. Another write's success is not its ack.
  flow.message.value = "时段已删除";
  await flushPromises();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(true);
  expect(q("[data-schedule-dialog]")!.textContent).toContain("尚未收到匹配的快照");
  q('[data-schedule-select="night"]')!.click();
  await flushPromises();
  expect(q(".detail-dialog-title")!.textContent).toBe("夜间");
  expect(q("[data-schedule-dialog]")!.textContent).not.toContain("尚未收到匹配的快照");
  x.document.value = scheduleDoc(REV_A, []);
  await flushPromises();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
});

it("closes a live schedule detail on external removal after cancelling a failed delete", async () => {
  const flow = fakeFlow(), x = mountFake(scheduleDoc(REV_A), flow);
  await openDetail(x);
  q("[data-delete-schedule]")!.click();
  await flushPromises();
  flow.remove.mockImplementation(async () => {
    flow.busy.value = true;
    flow.message.value = "已保存，正在等待 Core 确认…";
    return false;
  });
  q("[data-delete-confirm-yes]")!.click();
  await flushPromises();
  flow.busy.value = false;
  flow.message.value = "尚未收到匹配的快照，请检查配置后明确重试（不会自动重试）";
  await flushPromises();
  expect(q("[data-schedule-dialog]")!.textContent).toContain("尚未收到匹配的快照");
  const cancel = q("[data-delete-confirm] button:not([data-delete-confirm-yes])")!;
  cancel.click();
  await flushPromises();
  expect(q("[data-delete-confirm]")).toBeNull();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(true);
  x.document.value = scheduleDoc(REV_B, []);
  await flushPromises();
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(false);
  expect(flow.remove).toHaveBeenCalledTimes(1);
});

it("still says a silent deletion did not finish", async () => {
  const flow = fakeFlow(), x = mountFake(scheduleDoc(REV_A), flow);
  await openDetail(x);
  q("[data-delete-schedule]")!.click();
  await flushPromises();
  // A disconnected flow can return false without writing a message.
  flow.remove.mockImplementation(async () => false);
  q("[data-delete-confirm-yes]")!.click();
  await flushPromises();
  expect(q("[data-delete-error]")!.textContent).toBe("删除没有完成，请检查连接后重试");
  expect(q("[data-schedule-dialog]")!.hasAttribute("open")).toBe(true);
});

it("focuses Cancel, scrolls the dirty-discard prompt into view, and restores editor focus on cancel", async () => {
  const scroll = vi.fn();
  const descriptor = Object.getOwnPropertyDescriptor(Element.prototype, "scrollIntoView");
  Object.defineProperty(Element.prototype, "scrollIntoView", { configurable: true, value: scroll });
  try {
    const x = await open();
    q('[data-schedule-select="peak"]')!.click();
    await flushPromises();
    q('[data-edit-schedule="peak"]')!.click();
    await new Promise(r => setTimeout(r, 0));
    await flushPromises();
    await x.wrapper.get("[data-schedule-name]").setValue("高峰改");
    await flushPromises();
    const name = q("[data-schedule-name]") as HTMLInputElement;
    name.focus();
    const closeButton = q(".detail-dialog-close") as HTMLButtonElement;
    closeButton.focus();
    closeButton.click();
    await nextTick();
    await flushPromises();
    expect(q("[data-discard-confirm]")).not.toBeNull();
    expect(document.activeElement).toBe(q("[data-discard-cancel]"));
    expect(scroll).toHaveBeenCalledWith({ block: "nearest" });

    q("[data-discard-cancel]")!.click();
    await nextTick();
    await flushPromises();
    expect(q("[data-discard-confirm]")).toBeNull();
    // Even though × had focus, Cancel returns to the last editor control.
    expect(document.activeElement).toBe(name);

    // Esc keeps the native close guard: first Esc opens the prompt, and while
    // the prompt is up it stays focused instead of closing the dialog behind it.
    name.focus();
    const dialog = q("[data-schedule-dialog]")!;
    dialog.dispatchEvent(new Event("cancel", { cancelable: true }));
    await flushPromises();
    expect(document.activeElement).toBe(q("[data-discard-cancel]"));
    const again = new Event("cancel", { cancelable: true });
    dialog.dispatchEvent(again);
    await flushPromises();
    expect(again.defaultPrevented).toBe(true);
    expect(q("[data-discard-confirm]")).not.toBeNull();
    expect(dialog.hasAttribute("open")).toBe(true);
    expect(x.flow.session.value).not.toBeNull();
  } finally {
    if (descriptor) Object.defineProperty(Element.prototype, "scrollIntoView", descriptor);
    else delete (Element.prototype as { scrollIntoView?: unknown }).scrollIntoView;
  }
});
