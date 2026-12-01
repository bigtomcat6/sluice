// Drafts for the 组 / 时段 tabs (spec §8.6). A session keeps only the items it
// touched and is projected onto the latest saved document, so a conflict
// reload rebases the draft instead of discarding it. Only 生效 writes.
import { computed, onUnmounted, shallowRef, watch, type ShallowRef } from "vue";
import type { ConnectionState } from "../control/state/store";
import { HttpError, type FetchLike } from "../control/api/client";
import {
  buildConfigPut, configIssues, ConfigConflictError, ConfigUpgradeRequiredError, ConfigValidationError, groupCards, putConfig, specModeOf,
  type Card, type ConfigDocument, type ConfigLink, type PolicyGroup, type Schedule, type SpecMode,
} from "../control/config-client";
import { previewRouting, type RoutingPreviewRequest } from "../control/routing-client";
import { isAllocationMode, type AllocationMode } from "../control/allocation";
import type { ConditionTemplate } from "../targetgroups/templates";
import type { Condition } from "../control/condition";
import { decodeCondition } from "../control/api/decode";
import { CONTROL_URL } from "../transport/tauri-fetch";
import type { ResultSink, ResultTicket } from "./useOperationNotice";
import type { useConfiguration } from "./useConfiguration";

export type PolicyFocus = { kind: "group" | "schedule"; id: string; isNew: boolean } | { kind: "import"; ids: string[] };
// A policy session may also carry the connected legacy routes that must switch
// planes together, plus the explicit confirmation that gates the write.
export interface PolicySession { focus: PolicyFocus; base: ConfigDocument; groups: PolicyGroup[]; schedules: Schedule[]; links?: ConfigLink[]; conversionConfirmed?: boolean }
type Config = Pick<ReturnType<typeof useConfiguration>, "document" | "currentDocument" | "reload" | "allocationSupported" | "instanceAllocationSupported" | "saveGate" | "confirmSaved" | "routingCapabilitiesReady" | "routingCapabilityReason" | "ensureRoutingCapabilities">;
type Confirmation = ReturnType<Config["confirmSaved"]>;

export const ELSE_MISSING = "“否则”必须选一张卡片";
export const ELSE_MODEL_MISSING = "“否则”必须选择具体模型";
export function uniqueID(prefix: string, taken: string[]): string {
  for (let n = 1; ; n++) if (!taken.includes(`${prefix}-${n}`)) return `${prefix}-${n}`;
}
// Only the touched groups/schedules and, for an associated conversion, the
// connected routes' mode and cards are projected onto the latest document.
export function projectPolicy(doc: ConfigDocument, s: Pick<PolicySession, "groups" | "schedules" | "links">): ConfigDocument {
  const next = structuredClone(doc);
  for (const g of s.groups) { const i = next.groups.findIndex(x => x.id === g.id); if (i < 0) next.groups.push(structuredClone(g)); else next.groups[i] = structuredClone(g); }
  for (const t of s.schedules) { const i = next.schedules.findIndex(x => x.id === t.id); if (i < 0) next.schedules.push(structuredClone(t)); else next.schedules[i] = structuredClone(t); }
  for (const l of s.links ?? []) {
    const i = next.links.findIndex(x => x.id === l.id);
    if (i >= 0) next.links[i] = { ...next.links[i]!, spec_mode: l.spec_mode, route: structuredClone(l.route) };
  }
  return next;
}
// A shared group cannot change planes alone. Prepare its connected legacy
// scopes together, with unresolved model choices; nothing is saved or guessed.
// Allocation groups never take part: this GUI only authors the chosen variant
// at creation time and leaves an existing allocation group intact, so a legacy
// allocation reference cannot drag unrelated routes into the instance plane.
export function associatedConversion(doc: ConfigDocument, groups: PolicyGroup[]) {
  const next = projectPolicy(doc, { groups, schedules: [] });
  const ids = new Set(groups.filter(g => g.kind !== "allocation" && specModeOf(g) !== undefined && doc.groups.some(old => old.id === g.id && specModeOf(old) === undefined)).map(g => g.id));
  const links = new Set<string>();
  const cards = (g: PolicyGroup) => groupCards(g);
  const references = (list: Card[]) => list.flatMap(c => "group" in c ? [c.group] : [])
    .filter(id => next.groups.some(g => g.id === id && g.kind !== "allocation"));
  let size = -1;
  while (size !== ids.size + links.size) {
    size = ids.size + links.size;
    for (const g of next.groups) {
      if (g.kind === "allocation") continue;
      const children = references(cards(g));
      if (ids.has(g.id) || children.some(id => ids.has(id))) { ids.add(g.id); children.forEach(id => ids.add(id)); }
    }
    for (const l of next.links) {
      const children = references(l.route);
      if (children.some(id => ids.has(id))) { links.add(l.id); children.forEach(id => ids.add(id)); }
    }
  }
  return {
    groups: next.groups.filter(g => ids.has(g.id) && g.kind !== "allocation").map(g => ({ ...g, spec_mode: specModeOf(g) ?? "min" as const } as PolicyGroup)),
    links: next.links.filter(l => links.has(l.id)).map(l => ({ ...l, spec_mode: l.spec_mode ?? "min" as const })),
  };
}
// Issues the draft introduces; problems already in the saved document are not blamed on it.
const dateCount = (c: Condition): number => "all" in c ? c.all.reduce((n, x) => n + dateCount(x), 0) : "any" in c ? c.any.reduce((n, x) => n + dateCount(x), 0) : "date" in c ? c.date.values.length : 0;
// Spec §3.3 condition limits, shown before Core rejects them.
export function scheduleIssues(s: Schedule): string[] {
  const dates = dateCount(s.when);
  if (dates > 512) return [`时段 ${s.name} 的日期值合计最多 512 个（当前 ${dates} 个）`];
  try { decodeCondition(s.when); return []; } catch { return [`时段 ${s.name} 的条件不完整或超出上限（最多 128 个节点、8 层）`]; }
}
export function policyDraftIssues(base: ConfigDocument, next: ConfigDocument, groups: PolicyGroup[], schedules: Schedule[] = []): string[] {
  const before = new Set(configIssues(base));
  const own = [...(groups.some(g => g.kind === "rules" && "provider" in g.else && !g.else.provider) ? [ELSE_MISSING] : []), ...schedules.flatMap(scheduleIssues)];
  return [...own, ...configIssues(next).filter(i => !before.has(i) && !(own.includes(ELSE_MISSING) && i.includes("引用了不存在的")))];
}
export function localZone(): string {
  try { return Intl.DateTimeFormat().resolvedOptions().timeZone || "Asia/Shanghai"; } catch { return "Asia/Shanghai"; }
}

export function usePolicyDraft(state: ShallowRef<ConnectionState>, config: Config, fetch: FetchLike, results?: ResultSink) {
  config.ensureRoutingCapabilities();
  const session = shallowRef<PolicySession | null>(null), busy = shallowRef(false), message = shallowRef("");
  // The last draft that 生效 wrote, so a tab can react after its editor is gone.
  const applied = shallowRef<PolicyFocus | null>(null);
  let active = true, request: AbortController | undefined;
  interface PendingWrite { revision: string; scope: string; done: string; ticket?: ResultTicket; onConfirmed?: () => void; handle?: Confirmation }
  let waiting: PendingWrite | undefined;
  const scope = () => state.value.phase === "connected" && !state.value.stale && state.value.snapshot ? `${state.value.generation}/${state.value.snapshot.server_epoch}/${state.value.snapshot.settings.config_path}` : "";
  const options = (signal?: AbortSignal) => ({ fetch, signal: signal ?? new AbortController().signal, baseUrl: CONTROL_URL, token: "rust-owned" });
  const base = computed(() => session.value ? config.currentDocument.value ?? session.value.base : config.currentDocument.value);
  const projected = computed(() => session.value && base.value ? projectPolicy(base.value, session.value) : null);
  const issues = computed(() => session.value && base.value && projected.value ? [...policyDraftIssues(base.value, projected.value, session.value.groups, session.value.schedules), ...(session.value.conversionConfirmed === false ? ["请确认关联组和路由将一起转换为实例语义"] : [])] : []);
  const changed = computed(() => {
    const s = session.value, b = base.value, p = projected.value;
    if (!s || !b || !p) return false;
    return s.focus.kind === "import" || "isNew" in s.focus && s.focus.isNew || JSON.stringify([p.groups, p.schedules, p.links]) !== JSON.stringify([b.groups, b.schedules, b.links]);
  });
  function start(focus: PolicyFocus, groups: PolicyGroup[], schedules: Schedule[]) {
    if (busy.value || session.value) return false;
    if (!config.routingCapabilitiesReady.value) { message.value = config.routingCapabilityReason.value; return false; }
    const doc = config.currentDocument.value;
    if (!doc) return false;
    const gate = config.saveGate(doc);
    if (!gate.ok) { message.value = gate.reason; return false; }
    message.value = ""; results?.begin();
    session.value = { focus, base: structuredClone(doc), groups: structuredClone(groups), schedules: structuredClone(schedules) };
    return true;
  }
  function openGroup(id: string) { const g = config.currentDocument.value?.groups.find(x => x.id === id); return !!g && start({ kind: "group", id, isNew: false }, [g], []); }
  function openSchedule(id: string) { const t = config.currentDocument.value?.schedules.find(x => x.id === id); return !!t && start({ kind: "schedule", id, isNew: false }, [], [t]); }
  // The allocation kind is a separate overload: its mode is supplied by the
  // creation control, never defaulted from a missing or unknown value. A
  // spec_mode explicitly creates the instance allocation variant; absent keeps
  // the legacy variant unchanged.
  function newGroup(kind: "failover" | "rules"): boolean;
  function newGroup(kind: "allocation", mode: AllocationMode, spec_mode?: SpecMode): boolean;
  function newGroup(kind: "failover" | "rules" | "allocation", mode?: AllocationMode, spec_mode?: SpecMode) {
    const doc = config.currentDocument.value; if (!doc) return false;
    if (kind === "allocation" && !isAllocationMode(mode)) {
      message.value = "分配组必须明确选择分配模式";
      return false;
    }
    if (kind === "allocation" && !config.allocationSupported.value) {
      message.value = config.routingCapabilitiesReady.value
        ? "当前 Core 的功能版本不支持分配组；请升级 Core"
        : config.routingCapabilityReason.value;
      return false;
    }
    if (kind === "allocation" && spec_mode !== undefined && spec_mode !== "min" && spec_mode !== "max") {
      message.value = "实例分配组必须明确选择 min 或 max";
      return false;
    }
    if (kind === "allocation" && spec_mode !== undefined && !config.instanceAllocationSupported.value) {
      message.value = "当前 Core 的功能版本不支持实例分配组；故障转移组、规则组和旧分配组仍可编辑，请升级 Core";
      return false;
    }
    const id = uniqueID("group", doc.groups.map(g => g.id));
    let group: PolicyGroup;
    if (kind === "failover") group = { id, name: "新的故障转移组", kind, spec_mode: "min", members: [] };
    else if (kind === "rules") group = { id, name: "新的规则组", kind, spec_mode: "min", rules: [], else: { provider: "" } };
    else {
      if (!isAllocationMode(mode)) return false;
      group = { id, name: spec_mode === undefined ? "新的分配组" : "新的实例分配组", kind, mode, ...(spec_mode === undefined ? {} : { spec_mode }), members: [] };
    }
    return start({ kind: "group", id, isNew: true }, [group], []);
  }
  function newSchedule() {
    const doc = config.currentDocument.value; if (!doc) return false;
    const id = uniqueID("schedule", doc.schedules.map(s => s.id));
    return start({ kind: "schedule", id, isNew: true }, [], [{ id, name: "新的时段", timezone: localZone(), when: { all: [{ weekday: [1, 2, 3, 4, 5] }, { time: { start: "09:00", end: "18:00" } }] } }]);
  }
  // Spec §8.6: importing old local templates only creates schedule drafts.
  function importSchedules(templates: ConditionTemplate[], zone = localZone()) {
    const doc = config.currentDocument.value; if (!doc || !templates.length) return false;
    const taken = doc.schedules.map(s => s.id), schedules: Schedule[] = [];
    for (const t of templates) { const id = uniqueID("schedule", taken); taken.push(id); schedules.push({ id, name: t.name, timezone: zone, when: t.when }); }
    return start({ kind: "import", ids: schedules.map(s => s.id) }, [], schedules);
  }
  function updateGroup(group: PolicyGroup) {
    const s = session.value; if (!s || busy.value) return;
    const groups = s.groups.map(g => g.id === group.id ? structuredClone(group) : g);
    const doc = base.value;
    // Allocation groups are not converted from this GUI: the variant is chosen
    // at creation, so an allocation edit never starts an associated conversion.
    const converting = group.kind !== "allocation" && !!doc?.groups.some(g => g.id === group.id && specModeOf(g) === undefined) && specModeOf(group) !== undefined;
    if (doc && converting && s.conversionConfirmed === undefined) {
      const related = associatedConversion(doc, groups);
      session.value = { ...s, ...related, groups: [...groups, ...related.groups.filter(g => !groups.some(x => x.id === g.id))], conversionConfirmed: false };
    } else session.value = { ...s, groups };
  }
  function updateLink(link: ConfigLink) {
    const s = session.value; if (!s || busy.value) return;
    const known = s.links ?? (config.currentDocument.value?.links ?? []).filter(l => l.spec_mode !== undefined);
    session.value = { ...s, links: known.map(l => l.id === link.id ? structuredClone(link) : l) };
  }
  function confirmConversion(confirmed: boolean) {
    const s = session.value; if (!s || busy.value || s.conversionConfirmed === undefined) return;
    session.value = { ...s, conversionConfirmed: confirmed };
  }
  function updateSchedule(schedule: Schedule) {
    const s = session.value; if (!s || busy.value) return;
    session.value = { ...s, schedules: s.schedules.map(t => t.id === schedule.id ? structuredClone(schedule) : t) };
  }
  function close() { if (!busy.value) { session.value = null; message.value = ""; } }
  async function write(next: (doc: ConfigDocument) => ConfigDocument, done: string, onConfirmed?: () => void): Promise<boolean> {
    if (busy.value || state.value.phase !== "connected") return false;
    const target = scope();
    if (!target) return false;
    if (!config.routingCapabilitiesReady.value) {
      message.value = config.routingCapabilityReason.value;
      results?.begin({ retainError: true })?.error(message.value);
      return false;
    }
    const doc = config.currentDocument.value;
    if (!doc) return false;
    const projected = next(doc), gate = config.saveGate(doc, projected);
    if (!gate.ok) {
      message.value = gate.reason;
      results?.begin({ retainError: true })?.error(gate.reason);
      return false;
    }
    const ticket = results?.begin({ retainError: true }), mutation = new AbortController();
    request?.abort(); request = mutation; busy.value = true; message.value = "正在保存…";
    try {
      const receipt = await putConfig(options(mutation.signal), buildConfigPut(doc, projected));
      if (!active || mutation.signal.aborted) return false;
      if (target !== scope()) { message.value = "连接已变化，未确认保存结果，请检查最新配置"; return false; }
      await config.reload(ticket);
      if (!active || mutation.signal.aborted) return false;
      if (target !== scope()) { message.value = "连接已变化，未确认保存结果，请检查最新配置"; return false; }
      if (config.currentDocument.value?.revision === receipt.revision) {
        message.value = done; ticket?.success(done); onConfirmed?.();
        return true;
      }
      // The receipt and GET alone are not a confirmation: keep the draft and
      // busy state until the same scope's snapshot publishes the revision.
      message.value = "已保存，正在等待 Core 确认…";
      const entry: PendingWrite = { revision: receipt.revision, scope: target, done, ticket, onConfirmed };
      waiting = entry;
      entry.handle = config.confirmSaved(receipt.revision, target, outcome => {
        if (waiting !== entry) return;
        waiting = undefined;
        if (!active || request !== mutation) return;
        request = undefined; busy.value = false;
        if (!outcome.ok) { message.value = outcome.message; ticket?.error(message.value); return; }
        if (target !== scope()) { message.value = "连接已变化，未确认保存结果，请检查最新配置"; ticket?.error(message.value); return; }
        message.value = done; ticket?.success(done); onConfirmed?.();
      });
      return false;
    } catch (error) {
      if (!active || mutation.signal.aborted || target !== scope()) return false;
      if (error instanceof ConfigUpgradeRequiredError) message.value = "当前 Core 还不认识组和时段，需要升级 Core；草稿已保留";
      else if (error instanceof ConfigConflictError || error instanceof HttpError && error.status === 409) { message.value = "配置刚在别处改过，已按最新配置重新整理草稿，请确认后再点生效"; await config.reload(ticket); }
      else if (error instanceof ConfigValidationError) message.value = `保存没有通过 Core 的校验：${error.field}`;
      else message.value = "保存失败，请检查后明确重试（不会自动重试）";
      ticket?.error(message.value);
      return false;
    } finally { if (request === mutation && !waiting) { request = undefined; busy.value = false; } }
  }
  async function apply(): Promise<boolean> {
    const s = session.value;
    if (!s || issues.value.length || s.conversionConfirmed === false || !changed.value) return false;
    let confirmed = false;
    const complete = () => {
      confirmed = true;
      if (session.value === s) { applied.value = s.focus; session.value = null; }
    };
    const ok = await write(doc => projectPolicy(doc, s), "组和时段已生效", complete);
    return ok && confirmed;
  }
  // Callers block deletion while anything references the item (spec §3.3).
  function remove(kind: "group" | "schedule", id: string) {
    if (session.value) return Promise.resolve(false);
    return write(doc => ({ ...structuredClone(doc), groups: kind === "group" ? doc.groups.filter(g => g.id !== id) : doc.groups, schedules: kind === "schedule" ? doc.schedules.filter(s => s.id !== id) : doc.schedules }), kind === "group" ? "组已删除" : "时段已删除");
  }
  function preview(req: RoutingPreviewRequest, signal?: AbortSignal) { return previewRouting(options(signal), req); }
  watch(config.routingCapabilityReason, (reason, previous) => {
    if (!session.value || busy.value) return;
    if (reason) message.value = reason;
    else if (message.value === previous) message.value = "";
  });
  onUnmounted(() => { active = false; waiting?.handle?.cancel(); waiting = undefined; request?.abort(); });
  return { session, busy, message, applied, projected, issues, changed, openGroup, openSchedule, newGroup, newSchedule, importSchedules, updateGroup, updateLink, confirmConversion, updateSchedule, close, apply, remove, preview, allocationSupported: config.allocationSupported, instanceAllocationSupported: config.instanceAllocationSupported, capabilitiesReady: config.routingCapabilitiesReady, capabilityReason: config.routingCapabilityReason };
}
export type PolicyDraft = ReturnType<typeof usePolicyDraft>;
