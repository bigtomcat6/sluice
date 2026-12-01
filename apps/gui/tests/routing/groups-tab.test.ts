// @vitest-environment jsdom
// Sections 1–5 of the groups/schedules redesign for the 组 tab: a searchable
// single list, a four-entry creation menu, one native detail dialog that also
// hosts editing, and a single read-only preview per detail open that only
// marks the current rules branch. The list itself never shows live state.
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { computed, defineComponent, h, nextTick, shallowRef, watch, type ShallowRef } from "vue";
import GroupsTab from "../../src/components/routing/GroupsTab.vue";
import { decodeConfig, type ConfigDocument } from "../../src/control/config-client";
import type { GroupPreview } from "../../src/control/routing-decode";
import type { AllocationPreview } from "../../src/control/allocation";
import type { PolicyDraft } from "../../src/composables/usePolicyDraft";
import { v4Capabilities, v5Capabilities } from "../capability-fixture";
import { configFixture } from "../config-fixture";
import { policyHarness } from "./policy-harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => {
  mounted.splice(0).forEach(x => x.wrapper.unmount());
  localStorage.clear(); document.body.replaceChildren();
  delete (HTMLElement.prototype as { scrollIntoView?: unknown }).scrollIntoView;
});
const q = <T extends Element = HTMLElement>(selector: string) => document.querySelector<T>(selector);
const rows = () => [...document.querySelectorAll<HTMLElement>("[data-group-select]")];
const hm = (iso: string) => {
  const t = new Date(iso);
  return `${String(t.getHours()).padStart(2, "0")}:${String(t.getMinutes()).padStart(2, "0")}`;
};
async function open(change?: (wire: any) => void, props: Record<string, unknown> = {}, options: Parameters<typeof policyHarness>[3] = {}) {
  const x = policyHarness("groups", change, props, { capabilities: v5, ...options });
  mounted.push(x);
  await flushPromises();
  return x;
}
const v4 = () => new Response(JSON.stringify(v4Capabilities));
const v5 = () => new Response(JSON.stringify(v5Capabilities));

const old: any = { id: "old", name: "旧组", kind: "failover", members: [{ provider: "a" }] };
const pair: any = { id: "pair", name: "两个", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] };
const spare: any = { id: "spare", name: "备用", kind: "failover", members: [{ provider: "c" }] };
const branch: any = { id: "branch", name: "分支", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "b" } }], else: { provider: "a" } };
const twoRules: any = { id: "two", name: "两条", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "a" } }, { id: "r2", if: "peak", then: { provider: "b" } }], else: { provider: "c" } };
const seq: any = { id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ group: "old" }, { provider: "b" }] };
const bal: any = { id: "bal", name: "均衡", kind: "allocation", mode: "balanced", members: [{ provider: "c" }] };

// A route uses pair, so its deletion guard has a route to name.
const shared = (w: any) => { w.groups = structuredClone([old, pair, spare, branch, twoRules, seq, bal]); w.links[0].model = "small"; w.links[0].route = [{ group: "pair" }]; };
const full = (w: any) => { w.groups = structuredClone([old, pair, branch, twoRules, seq, bal]); w.links[0].model = "small"; w.links[0].route = [{ group: "seq" }]; };

it("renders the provider list rows with kind icons, summaries and route usage", async () => {
  const x = await open(shared);
  expect(x.previews).toEqual([]);
  const row = q('[data-group-select="pair"]')!;
  expect(row.classList.contains("provider-simple-row")).toBe(true);
  expect(row.classList.contains("policy-library-row")).toBe(true);
  expect(row.querySelector(".provider-simple-logo .policy-library-icon")).not.toBeNull();
  expect(row.querySelector(".provider-simple-name")!.textContent).toBe("两个");
  expect(row.querySelector(".provider-simple-subtitle")!.textContent).toBe("故障转移 · a → b");
  expect(row.querySelector(".provider-simple-arrow")).not.toBeNull();
  expect(q('[data-group-select="seq"] .provider-simple-subtitle')!.textContent).toBe("顺序分配 · 2 个成员");
  expect(q('[data-group-select="bal"] .provider-simple-subtitle')!.textContent).toBe("均衡分配 · 1 个成员");
  expect(q('[data-group-select="branch"] .provider-simple-subtitle')!.textContent).toBe("规则 · 如果 高峰 → b，否则 → a");
  expect(q('[data-group-select="two"] .provider-simple-subtitle')!.textContent).toContain("等 2 条");
  expect(q('[data-group-select="pair"] [data-group-used]')!.textContent).toBe("1 条路由");
  expect(q('[data-group-select="bal"] [data-group-used]')!.textContent).toBe("未被使用");
  expect(q('[data-group-select="bal"] [data-group-used]')!.getAttribute("data-unused")).toBe("");
  expect(document.querySelector("[data-sort], [data-drag-id]")).toBeNull();
  expect(x.flow.session.value).toBeNull();
});

it("filters by group and member names without opening a dialog", async () => {
  const x = await open(full);
  await x.wrapper.get('[aria-label="搜索组"]').setValue("旧组");
  expect(rows().map(row => row.getAttribute("data-group-select"))).toEqual(["old", "seq"]);
  await x.wrapper.get('[aria-label="搜索组"]').setValue("b的");
  expect(rows()).toEqual([]);
  await x.wrapper.get('[aria-label="搜索组"]').setValue("不存在");
  expect(rows()).toEqual([]);
  expect(q(".service-list-empty")!.textContent).toBe("没有匹配的组");
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
  expect(x.flow.session.value).toBeNull();
});

it("opens the four-entry creation menu and each entry creates its own kind", async () => {
  const x = await open(full);
  q("[data-new-group-menu]")!.click();
  await flushPromises();
  const items = [...document.querySelectorAll<HTMLButtonElement>("[role=menu] button")];
  expect(items.map(item => item.textContent?.trim())).toEqual(["故障转移组", "规则组", "分配组 · 顺序分配", "分配组 · 均衡分配"]);
  expect(q('[data-new-group="failover"]')).not.toBeNull();
  expect(q('[data-new-group="rules"]')).not.toBeNull();
  expect(q('[data-new-group="allocation"][data-new-allocation-mode="sequential"]')).not.toBeNull();
  expect(q('[data-new-group="allocation"][data-new-allocation-mode="balanced"]')).not.toBeNull();

  q('[data-new-group="failover"]')!.click();
  await flushPromises();
  expect(x.flow.session.value?.groups[0]).toMatchObject({ kind: "failover" });
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(true);
  expect(q(".detail-dialog-title")!.textContent).toBe("新建故障转移组");
  expect(q("[data-group-editor]")).not.toBeNull();
  x.flow.close();
  await flushPromises();

  q("[data-new-group-menu]")!.click();
  await flushPromises();
  q('[data-new-group="rules"]')!.click();
  await flushPromises();
  expect(x.flow.session.value?.groups[0]).toMatchObject({ kind: "rules" });
  expect(q(".detail-dialog-title")!.textContent).toBe("新建规则组");
  x.flow.close();
  await flushPromises();

  for (const mode of ["sequential", "balanced"] as const) {
    q("[data-new-group-menu]")!.click();
    await flushPromises();
    q(`[data-new-group="allocation"][data-new-allocation-mode="${mode}"]`)!.click();
    await flushPromises();
    expect(x.flow.session.value?.groups[0]).toMatchObject({ name: "新的分配组", kind: "allocation", mode, members: [] });
    expect(q(".detail-dialog-title")!.textContent).toBe("新建分配组");
    x.flow.close();
    await flushPromises();
  }
  expect(x.puts).toEqual([]);
});

it("disables both allocation entries with a reason while the Core cannot save them", async () => {
  const x = await open(w => { w.groups = structuredClone([old]); w.links[0].route = [{ group: "old" }]; }, {}, { capabilities: v4 });
  q("[data-new-group-menu]")!.click();
  await flushPromises();
  expect(q<HTMLButtonElement>('[data-new-group="allocation"][data-new-allocation-mode="sequential"]')!.disabled).toBe(true);
  expect(q<HTMLButtonElement>('[data-new-group="allocation"][data-new-allocation-mode="balanced"]')!.disabled).toBe(true);
  expect(q<HTMLButtonElement>('[data-new-group="failover"]')!.disabled).toBe(false);
  expect(q("[data-allocation-capability]")!.textContent).toContain("不支持分配组");
  expect(x.flow.session.value).toBeNull();
});

it("blocks every write and explains an allocation document on an exact4 Core", async () => {
  const x = await open(w => { w.groups = structuredClone([old, seq]); w.links[0].model = "small"; w.links[0].route = [{ group: "seq" }]; }, {}, { capabilities: v4 });
  expect(q("[data-allocation-capability]")!.textContent).toContain("不能保存包含分配组");
  expect(q("[data-new-group-menu]")!.hasAttribute("disabled")).toBe(true);
  q('[data-group-select="old"]')!.click();
  await flushPromises();
  expect(q('[data-edit-group="old"]')!.hasAttribute("disabled")).toBe(true);
  expect(x.puts).toEqual([]);
});

it("shows the existing empty explanation and opens creation from it", async () => {
  const x = await open(w => { w.groups = []; w.links[0].route = []; });
  expect(q("[data-group-select]")).toBeNull();
  expect(q(".policy-library-empty")!.textContent).toContain("把常用的组合存成组");
  q("[data-new-group-empty]")!.click();
  await flushPromises();
  q('[data-new-group="failover"]')!.click();
  await flushPromises();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(true);
  expect(x.flow.session.value?.focus).toMatchObject({ kind: "group", isNew: true });
});

it("opens one detail dialog and reads the current state once at now with the whole document", async () => {
  const x = await open(full);
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  const dialog = q("[data-group-dialog]")!;
  expect(dialog.hasAttribute("open")).toBe(true);
  expect(q(".detail-dialog-title")!.textContent).toBe("分支");
  expect(q(".detail-dialog-subtitle")!.textContent).toContain("规则组 · 从上往下，第一条命中的生效");
  expect(q('[data-edit-group="branch"]')).not.toBeNull();
  expect(q(".detail-dialog-close")!.getAttribute("aria-label")).toBe("关闭组详情");
  expect(q('[data-group-select="branch"]')!.getAttribute("aria-expanded")).toBe("true");
  expect(q('[data-group-select="branch"]')!.getAttribute("aria-haspopup")).toBe("dialog");
  expect(x.previews).toHaveLength(1);
  expect(x.previews[0]).toMatchObject({ subject: { group: "branch" } });
  expect(x.previews[0].at).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$/);
  expect(Math.abs(Date.parse(x.previews[0].at) - Date.now())).toBeLessThan(60_000);
  expect(x.previews[0].draft.groups).toEqual(expect.arrayContaining([expect.objectContaining({ id: "branch" })]));
  expect(x.previews[0].draft.schedules).toEqual(expect.arrayContaining([expect.objectContaining({ id: "peak" })]));
  expect(x.previews[0].draft.links).toEqual([expect.objectContaining({ id: "build", model: "small", route: [{ group: "seq" }] })]);
  expect(q('[aria-label="组的内容"] .tg-saved-rules li')!.textContent).toContain("如果 高峰");
  expect(q(".tg-default-row")!.textContent).toContain("→ a");
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(dialog.hasAttribute("open")).toBe(false);
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  expect(x.previews).toHaveLength(2);
});

it("marks the adjacent rule or else of the opened group from the Core order", async () => {
  const at = "2026-11-05T04:00:00Z";
  const x = await open(full);
  (x.flow as any).preview = (request: any) => {
    const rule = request.subject.group === "two" ? "r2" : "r1";
    return Promise.resolve({ group: { order: [{ provider: "b", source: [{ kind: "group", id: request.subject.group, index: 0 }, { kind: "rule", id: rule, index: 0 }] }], next_change: { state: "known", at } } } satisfies { group: GroupPreview });
  };
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  expect(q("[data-rule-hit]")!.textContent).toContain("如果 高峰");
  expect(q("[data-rule-hit] [data-now-hit]")!.textContent).toBe("现在命中");
  expect(q("[data-rule-next]")!.textContent).toBe(`目标顺序下次变化 ${hm(at)}`);
  expect(q("[data-else-hit]")).toBeNull();

  q(".detail-dialog-close")!.click();
  await flushPromises();
  q('[data-group-select="two"]')!.click();
  await flushPromises();
  expect(q("[data-rule-hit]")!.textContent).toContain("如果 高峰");
  expect(q("[data-rule-hit] [data-now-hit]")!.textContent).toBe("现在命中");
  expect(q("[data-rule-next]")!.textContent).toBe(`目标顺序下次变化 ${hm(at)}`);
});

it("marks 否则 when the Core order took the else branch and never a nested rule", async () => {
  const at = "2026-11-05T04:00:00Z";
  const x = await open(full);
  (x.flow as any).preview = () => Promise.resolve({ group: { order: [{ provider: "a", source: [{ kind: "group", id: "branch", index: 0 }, { kind: "else", index: 0 }] }], next_change: { state: "known", at } } } satisfies { group: GroupPreview });
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  expect(q("[data-rule-hit]")).toBeNull();
  expect(q("[data-else-hit]")!.textContent).toContain("否则");
  expect(q("[data-else-hit] [data-now-hit]")!.textContent).toBe("现在命中");
  expect(q("[data-else-hit] [data-rule-next]")!.textContent).toBe(`目标顺序下次变化 ${hm(at)}`);

  q(".detail-dialog-close")!.click();
  await flushPromises();
  (x.flow as any).preview = () => Promise.resolve({ group: { order: [{ provider: "b", source: [{ kind: "group", id: "branch", index: 0 }, { kind: "group", id: "two", index: 0 }, { kind: "rule", id: "r1", index: 0 }] }], next_change: { state: "known", at } } } satisfies { group: GroupPreview });
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  expect(q("[data-rule-hit]")).toBeNull();
  expect(q("[data-else-hit]")).toBeNull();
  expect(q("[data-group-state]")!.textContent).toBe("无法计算当前状态");
});

it("uses the selected child of the exact group node in the allocation tree", async () => {
  const at = "2026-11-05T04:00:00Z";
  const routeStep = { kind: "route" as const, index: 0 };
  const nodeKey = "route[0]/group:two";
  const childKey = `${nodeKey}/rule[1]`;
  const tree = {
    items: [{
      key: nodeKey, kind: "rules" as const, group_id: "two", card: { group: "two" }, source: [routeStep, { kind: "group" as const, id: "two", index: 0 }], conditions: [],
      children: [{ key: childKey, kind: "provider" as const, card: { provider: "b" }, source: [routeStep, { kind: "group" as const, id: "two", index: 0 }, { kind: "rule" as const, id: "r2", index: 1 }], conditions: [], children: [] }],
    }],
    evaluated_at: "2026-11-05T03:59:00Z", has_allocation: true, errors: [],
  };
  const allocation: AllocationPreview = {
    state: "complete", as_of: "2026-11-05T03:59:00Z", tree, loads: [],
    decisions: [{ node_key: nodeKey, member_key: childKey, comparison: "bound" }], pin: null,
  };
  const requests: any[] = [];
  const x = await open(full);
  (x.flow as any).preview = (request: any) => { requests.push(request); return Promise.resolve({ group: { order: [], next_change: { state: "known", at }, allocation } } satisfies { group: GroupPreview }); };
  q('[data-group-select="two"]')!.click();
  await flushPromises();
  expect(requests[0].subject).toEqual({ group: "two" });
  expect(q("[data-rule-hit]")!.textContent).toContain("如果 高峰");
  expect(q("[data-rule-hit] [data-now-hit]")!.textContent).toBe("现在命中");
});

it("degrades to a muted unknown state and does not highlight when the preview fails", async () => {
  const x = await open(full);
  (x.flow as any).preview = () => Promise.reject(new Error("preview_unavailable"));
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  const state = q("[data-group-state]")!;
  expect(state.textContent).toBe("无法计算当前状态");
  expect(state.className).toContain("group-state-muted");
  expect(state.getAttribute("role")).toBe("status");
  expect(q("[data-rule-hit]")).toBeNull();
  expect(q("[data-else-hit]")).toBeNull();
  expect(q(".detail-dialog-title")!.textContent).toBe("分支");
});

it("ignores a stale detail preview and aborts it when editing replaces the detail", async () => {
  const x = await open(full);
  interface Pending { signal?: AbortSignal; resolve(value: any): void; reject(error: unknown): void }
  const calls: Pending[] = [];
  (x.flow as any).preview = (_request: any, signal?: AbortSignal) => new Promise((resolve, reject) => { calls.push({ signal, resolve, reject }); });
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  expect(calls).toHaveLength(1);
  q('[data-edit-group="branch"]')!.click();
  await flushPromises();
  expect(calls[0]!.signal?.aborted).toBe(true);
  calls[0]!.resolve({ group: { order: [], next_change: null } });
  await flushPromises();
  expect(q("[data-rule-hit]")).toBeNull();
});

it("switches the same dialog to editing and asks before discarding dirty work", async () => {
  const x = await open(full);
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  q('[data-edit-group="branch"]')!.click();
  await flushPromises();
  expect(q(".detail-dialog-title")!.textContent).toBe("编辑规则组");
  expect(q("[data-group-editor]")).not.toBeNull();
  expect(q("[data-policy-note]")!.textContent).toBe("生效后立即写入配置");
  expect(q(".detail-dialog-footer [data-policy-apply]")).not.toBeNull();
  expect(q(".detail-dialog-body [data-policy-apply]")).toBeNull();

  await x.wrapper.get("[data-group-name]").setValue("分支改");
  await flushPromises();
  const dialog = q("[data-group-dialog]")!;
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
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
  expect(x.puts).toEqual([]);
});

it("closes an unchanged edit directly and refuses to close while a save is busy", async () => {
  const x = await open(full);
  q('[data-group-select="old"]')!.click();
  await flushPromises();
  q('[data-edit-group="old"]')!.click();
  await flushPromises();
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-discard-confirm]")).toBeNull();
  expect(x.flow.session.value).toBeNull();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);

  q('[data-group-select="old"]')!.click();
  await flushPromises();
  q('[data-edit-group="old"]')!.click();
  await flushPromises();
  x.flow.busy.value = true;
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(true);
  const cancel = new Event("cancel", { cancelable: true });
  q("[data-group-dialog]")!.dispatchEvent(cancel);
  await flushPromises();
  expect(cancel.defaultPrevented).toBe(true);
  x.flow.busy.value = false;
  await flushPromises();
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(x.flow.session.value).toBeNull();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
});

it("closes after 生效 only once the Core state acknowledges the write", async () => {
  const x = await open(full);
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  q('[data-edit-group="branch"]')!.click();
  await flushPromises();
  await x.wrapper.get("[data-group-name]").setValue("分支改");
  await flushPromises();
  q("[data-policy-apply]")!.click();
  await flushPromises();
  expect(x.puts).toHaveLength(1);
  expect(x.puts[0].groups.find((g: any) => g.id === "branch").name).toBe("分支改");
  expect(x.flow.session.value).toBeNull();
  expect(q("[data-discard-confirm]")).toBeNull();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
  expect(q('[data-group-select="branch"] .provider-simple-name')!.textContent).toBe("分支改");
});

it("deletes an unreferenced group only after the in-dialog confirmation", async () => {
  const x = await open(shared);
  q('[data-group-select="spare"]')!.click();
  await flushPromises();
  q("[data-delete-group]")!.click();
  await flushPromises();
  expect(q("[data-delete-confirm]")!.textContent).toContain("删除组 备用");
  q("[data-delete-confirm-yes]")!.click();
  await flushPromises();
  expect(x.puts).toHaveLength(1);
  expect(x.puts[0].groups.map((g: any) => g.id)).not.toContain("spare");
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
});

it("blocks deleting a referenced group and jumps to its route from inside the dialog", async () => {
  const x = await open(shared);
  q('[data-group-select="pair"]')!.click();
  await flushPromises();
  q("[data-delete-group]")!.click();
  await flushPromises();
  expect(q("[data-delete-blocked]")!.textContent).toContain("两个 还在使用中，不能删除");
  expect(q("[data-delete-confirm-yes]")).toBeNull();
  q('[data-delete-blocked] [data-jump-route="build"]')!.click();
  await flushPromises();
  expect(x.navigated).toEqual(["build"]);
  expect(x.puts).toEqual([]);
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
});

it("navigates to a route named by the usage tags and closes the detail", async () => {
  const x = await open(shared);
  q('[data-group-select="pair"]')!.click();
  await flushPromises();
  expect(q('[data-jump-route="build"]')).not.toBeNull();
  q('[data-jump-route="build"]')!.click();
  await flushPromises();
  expect(x.navigated).toEqual(["build"]);
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
});

it("opens the group requested by another tab and acknowledges it once", async () => {
  const x = await open(full, { openGroupId: "pair" });
  const tab = x.wrapper.findComponent(GroupsTab);
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(true);
  expect(q(".detail-dialog-title")!.textContent).toBe("两个");
  expect(tab.emitted("opened-group")).toEqual([["pair"]]);
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
  expect(tab.emitted("opened-group")).toHaveLength(1);
});

it("keeps write actions disabled without blocking detail viewing", async () => {
  const x = await open(shared, { disabled: true });
  expect(q("[data-new-group-menu]")!.hasAttribute("disabled")).toBe(true);
  q('[data-group-select="pair"]')!.click();
  await flushPromises();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(true);
  expect(q('[data-edit-group="pair"]')!.hasAttribute("disabled")).toBe(true);
  expect(q("[data-delete-group]")!.hasAttribute("disabled")).toBe(true);
  expect(x.flow.session.value).toBeNull();
  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
});

// --- controlled document/flow harness for revision, pending-delete and focus
// contracts that the shared page harness cannot vary mid-flight. ---
function controlledDocument(): ConfigDocument {
  const wire: any = configFixture();
  wire.schedules = [{ id: "peak", name: "高峰", timezone: "Asia/Shanghai", when: { weekday: [1, 2, 3, 4, 5] } }];
  wire.groups = [
    { id: "pair", name: "两个", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] },
    { id: "branch", name: "分支", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "b" } }, { id: "r2", if: "peak", then: { provider: "a" } }], else: { provider: "c" } },
  ];
  wire.links[0].model = "small";
  wire.links[0].route = [{ group: "pair" }];
  return decodeConfig(wire);
}
function controlledFlow() {
  const session = shallowRef<any>(null), busy = shallowRef(false), message = shallowRef(""), changed = shallowRef(false), projected = shallowRef<any>(null);
  const capabilitiesReady = shallowRef(true), capabilityReason = shallowRef(""), allocationSupported = shallowRef(true);
  const flow = {
    session, busy, message, changed, projected, capabilitiesReady, capabilityReason, allocationSupported,
    issues: computed(() => []), applied: shallowRef(null),
    preview: () => Promise.resolve({ group: { order: [], next_change: null } }),
    openGroup: () => true, newGroup: () => true, remove: async () => true,
    close: () => { session.value = null; }, apply: async () => true,
    updateGroup: () => {}, updateLink: () => {}, confirmConversion: () => {},
    updateSchedule: () => {}, newSchedule: () => true, openSchedule: () => true, importSchedules: () => true,
  };
  return { flow: flow as unknown as PolicyDraft, session, busy, message };
}
function mountControlled(doc: ShallowRef<ConfigDocument | null>, flow: PolicyDraft) {
  const Host = defineComponent({ setup() { return () => h(GroupsTab, { document: doc.value, flow, disabled: false }); } });
  const wrapper = mount(Host, { attachTo: document.body });
  mounted.push({ wrapper });
  return wrapper;
}
const revisionB = { ...controlledDocument(), revision: "b".repeat(64) };
const previewHit = (group: string, rule: string) => ({
  group: {
    order: [{ provider: "b", source: [{ kind: "group", id: group, index: 0 }, { kind: "rule", id: rule, index: 0 }] }],
    next_change: { state: "known", at: "2026-11-05T04:00:00Z" },
  } satisfies GroupPreview,
});

it("binds a completed detail preview to the document revision and does not re-read a new definition", async () => {
  const doc = shallowRef<ConfigDocument | null>(controlledDocument());
  const c = controlledFlow();
  const requests: any[] = [];
  let resolve!: (value: any) => void;
  (c.flow as any).preview = (request: any) => { requests.push(request); return new Promise(r => { resolve = r; }); };
  mountControlled(doc, c.flow);
  await flushPromises();
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  expect(requests).toHaveLength(1);
  resolve(previewHit("branch", "r1"));
  await flushPromises();
  expect(q("[data-rule-hit]")!.textContent).toContain("如果 高峰");

  const next = structuredClone(doc.value!);
  next.revision = revisionB.revision;
  next.groups = next.groups.map(g => g.id === "branch" ? { ...g, rules: [{ id: "r2", if: "peak", then: { provider: "a" } }] } : g);
  doc.value = next;
  await flushPromises();

  expect(requests).toHaveLength(1);
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(true);
  expect(q(".detail-dialog-title")!.textContent).toBe("分支");
  expect(q("[data-rule-hit]")).toBeNull();
  expect(q("[data-group-state]")!.textContent).toBe("无法计算当前状态");
});

it("aborts and ignores an in-flight detail preview when the document revision changes", async () => {
  const doc = shallowRef<ConfigDocument | null>(controlledDocument());
  const c = controlledFlow();
  const requests: any[] = [], signals: AbortSignal[] = [];
  let resolve!: (value: any) => void;
  (c.flow as any).preview = (request: any, signal: AbortSignal) => { requests.push(request); signals.push(signal); return new Promise(r => { resolve = r; }); };
  mountControlled(doc, c.flow);
  await flushPromises();
  q('[data-group-select="branch"]')!.click();
  await flushPromises();

  const next = structuredClone(doc.value!);
  next.revision = revisionB.revision;
  next.groups = next.groups.map(g => g.id === "branch" ? { ...g, rules: [{ id: "r2", if: "peak", then: { provider: "a" } }] } : g);
  doc.value = next;
  await flushPromises();
  expect(requests).toHaveLength(1);
  expect(signals[0]!.aborted).toBe(true);

  resolve(previewHit("branch", "r1"));
  await flushPromises();
  expect(requests).toHaveLength(1);
  expect(q("[data-rule-hit]")).toBeNull();
  expect(q("[data-group-state]")!.textContent).toBe("无法计算当前状态");
});

it("keeps the old group read-only after an unconfirmed delete and clears the failure on close", async () => {
  const doc = shallowRef<ConfigDocument | null>(controlledDocument());
  const c = controlledFlow();
  const remove = c.flow.remove = vi.fn(async () => { c.busy.value = true; return false; });
  mountControlled(doc, c.flow);
  await flushPromises();
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  q("[data-delete-group]")!.click();
  await flushPromises();
  q("[data-delete-confirm-yes]")!.click();
  await flushPromises();
  expect(c.busy.value).toBe(true);

  const next = structuredClone(doc.value!);
  next.revision = revisionB.revision;
  next.groups = next.groups.filter(g => g.id !== "branch");
  doc.value = next;
  await flushPromises();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(true);
  expect(q(".detail-dialog-title")!.textContent).toBe("分支");
  expect(q('[data-group-dialog] [aria-label="组的内容"]')!.textContent).toContain("如果 高峰");

  c.message.value = "尚未收到匹配的快照，请检查配置后明确重试（不会自动重试）";
  c.busy.value = false;
  await flushPromises();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(true);
  expect(q(".detail-dialog-title")!.textContent).toBe("分支");
  expect(q("[data-policy-message]")!.textContent).toContain("尚未收到匹配的快照");

  q("[data-delete-group]")?.click();
  await flushPromises();
  const confirm = q("[data-delete-confirm-yes]");
  confirm?.click();
  await flushPromises();
  expect(remove).toHaveBeenCalledTimes(1);
  expect(confirm).toBeNull();
  expect(q("[data-edit-group]")!.hasAttribute("disabled")).toBe(true);

  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
  q('[data-group-select="pair"]')!.click();
  await flushPromises();
  expect(q("[data-policy-message]")).toBeNull();
});

it("closes a pending deletion detail only when Flow reports the authoritative completion", async () => {
  const doc = shallowRef<ConfigDocument | null>(controlledDocument());
  const c = controlledFlow();
  (c.flow as any).remove = async () => { c.busy.value = true; return false; };
  mountControlled(doc, c.flow);
  await flushPromises();
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  q("[data-delete-group]")!.click();
  await flushPromises();
  q("[data-delete-confirm-yes]")!.click();
  await flushPromises();

  const next = structuredClone(doc.value!);
  next.revision = revisionB.revision;
  next.groups = next.groups.filter(g => g.id !== "branch");
  doc.value = next;
  await flushPromises();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(true);

  c.message.value = "组已删除";
  c.busy.value = false;
  await flushPromises();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
});

it("consumes a group delete acknowledgment in Vue's flush before remove's awaiting caller resumes", async () => {
  const doc = shallowRef<ConfigDocument | null>(controlledDocument());
  const c = controlledFlow();
  let returned!: (ok: boolean) => void;
  c.flow.remove = () => {
    c.busy.value = true;
    c.message.value = "已保存，正在等待 Core 确认…";
    doc.value = { ...revisionB, groups: revisionB.groups.filter(g => g.id !== "branch") };
    return new Promise(resolve => { returned = resolve; });
  };
  mountControlled(doc, c.flow);
  q('[data-group-select="branch"]')!.click();
  await nextTick();
  q("[data-delete-group]")!.click();
  await nextTick();
  q("[data-delete-confirm-yes]")!.click();
  await flushPromises();
  expect(q("[data-group-select='branch']")).toBeNull();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(true);

  // Queue Core's notification in the scheduler before releasing the caller.
  const acknowledged = shallowRef(false);
  const stop = watch(acknowledged, () => { c.busy.value = false; c.message.value = "组已删除"; });
  acknowledged.value = true;
  returned(false);
  await flushPromises();
  stop();
  expect(q("[data-group-dialog]")!.hasAttribute("open")).toBe(false);
});

it("focuses and scrolls the dirty discard prompt, then restores editor focus when it is cancelled", async () => {
  const scroll = vi.fn();
  (HTMLElement.prototype as any).scrollIntoView = scroll;
  const x = await open(full);
  q('[data-group-select="branch"]')!.click();
  await flushPromises();
  q('[data-edit-group="branch"]')!.click();
  await flushPromises();
  const input = q<HTMLInputElement>("[data-group-name]")!;
  input.focus();
  await nextTick();
  await x.wrapper.get("[data-group-name]").setValue("分支改");
  await flushPromises();

  q(".detail-dialog-close")!.click();
  await flushPromises();
  expect(q("[data-discard-confirm]")).not.toBeNull();
  expect(document.activeElement).toBe(q("[data-discard-cancel]"));
  expect(scroll).toHaveBeenCalled();
  q("[data-discard-cancel]")!.click();
  await flushPromises();
  expect(q("[data-discard-confirm]")).toBeNull();
  expect(document.activeElement).toBe(input);
  expect(x.flow.session.value).not.toBeNull();

  // Escape dismisses the newest layer (the prompt), not the dialog.
  q(".detail-dialog-close")!.click();
  await flushPromises();
  q("[data-discard-confirm]")!.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
  await flushPromises();
  expect(q("[data-discard-confirm]")).toBeNull();
  expect(document.activeElement).toBe(input);
  expect(x.flow.session.value).not.toBeNull();

  // Native cancel takes the same path and never closes the editor directly.
  q(".detail-dialog-close")!.click();
  await flushPromises();
  const dialog = q("[data-group-dialog]")!;
  const cancel = new Event("cancel", { cancelable: true });
  dialog.dispatchEvent(cancel);
  await flushPromises();
  expect(cancel.defaultPrevented).toBe(true);
  expect(q("[data-discard-confirm]")).toBeNull();
  expect(x.flow.session.value).not.toBeNull();
});

it("reads the frozen rules branch without capacity decisions and never guesses a nested rule", async () => {
  const at = "2026-11-05T04:00:00Z";
  const routeStep = { kind: "route" as const, index: 0 };
  const groupSource = [routeStep, { kind: "group" as const, id: "two", index: 0 }];
  const childRule = { key: "route[0]/group:two/rule[1]", kind: "provider" as const, card: { provider: "b" }, source: [...groupSource, { kind: "rule" as const, id: "r2", index: 1 }], conditions: [], children: [] };
  const frozen = {
    state: "complete", as_of: at,
    tree: { items: [{ key: "route[0]/group:two", kind: "rules" as const, group_id: "two", card: { group: "two" }, source: groupSource, conditions: [], children: [childRule] }], evaluated_at: at, has_allocation: true, errors: [] },
    loads: [], decisions: [], pin: null,
  } as AllocationPreview;
  const x = await open(full);
  (x.flow as any).preview = () => Promise.resolve({ group: { order: [], next_change: { state: "known", at }, allocation: frozen } } satisfies { group: GroupPreview });
  q('[data-group-select="two"]')!.click();
  await flushPromises();
  expect(q("[data-rule-hit]")!.textContent).toContain("如果 高峰");
  expect(q("[data-rule-hit] [data-now-hit]")!.textContent).toBe("现在命中");
  mounted.pop()!.wrapper.unmount();

  // No decisions and a child branch that never adjacent-matches this exact group
  // must stay unknown rather than borrowing a nested rule.
  const nested = {
    ...frozen,
    tree: { ...frozen.tree!, items: [{ ...frozen.tree!.items[0]!, children: [{ ...childRule, source: [routeStep, { kind: "group" as const, id: "inner", index: 0 }, { kind: "rule" as const, id: "r1", index: 0 }] }] }] },
  } as AllocationPreview;
  const y = await open(full);
  (y.flow as any).preview = () => Promise.resolve({ group: { order: [], next_change: { state: "known", at }, allocation: nested } } satisfies { group: GroupPreview });
  q('[data-group-select="two"]')!.click();
  await flushPromises();
  expect(q("[data-rule-hit]")).toBeNull();
  expect(q("[data-group-state]")!.textContent).toBe("无法计算当前状态");

  // Two children with no decision is ambiguous; no member is guessed.
  mounted.pop()!.wrapper.unmount();
  const ambiguous = {
    ...frozen,
    tree: { ...frozen.tree!, items: [{ ...frozen.tree!.items[0]!, children: [childRule, { ...childRule, key: "second", card: { provider: "a" }, source: [...groupSource, { kind: "rule" as const, id: "r1", index: 0 }] }] }] },
  } as AllocationPreview;
  const z = await open(full);
  (z.flow as any).preview = () => Promise.resolve({ group: { order: [], next_change: { state: "known", at }, allocation: ambiguous } } satisfies { group: GroupPreview });
  q('[data-group-select="two"]')!.click();
  await flushPromises();
  expect(q("[data-rule-hit]")).toBeNull();
  expect(q("[data-group-state]")!.textContent).toBe("无法计算当前状态");
});
