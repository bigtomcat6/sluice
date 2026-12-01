import { shallowRef, type ShallowRef } from "vue";
import { decodeCondition } from "../control/api/decode";
import type { Condition } from "../control/condition";
import {
  MAX_TEMPLATES, TEMPLATE_STORAGE_KEY, readTemplateState, validTemplateName, writeTemplateState,
  type TemplateState,
} from "../targetgroups/templates";
import { browserStorage, type StorageLike } from "../targetgroups/storage";

export interface ConditionTemplateStore {
  state: ShallowRef<TemplateState>;
  save(name: string, when: Condition): { ok: boolean; message: string };
  remove(name: string): { ok: boolean; message: string };
  resetCorrupt(): { ok: boolean; message: string };
}

export function useConditionTemplates(storage: StorageLike | undefined = browserStorage()): ConditionTemplateStore {
  const state = shallowRef<TemplateState>(readTemplateState(storage));

  function failed(message: string) { return { ok: false as const, message }; }
  function blockedState() {
    const current = state.value;
    if (current.kind === "ready") return null;
    return failed(current.message);
  }

  function save(name: string, when: Condition) {
    const blocked = blockedState();
    if (blocked) return blocked;
    const templates = state.value.kind === "ready" ? state.value.templates : [];
    const normalized = validTemplateName(name);
    if (!normalized.ok) return failed(normalized.message);
    let condition: Condition;
    try { condition = decodeCondition(when); }
    catch { return failed("条件不完整或无效，模板未保存。"); }
    if (templates.length >= MAX_TEMPLATES) return failed(`最多保存 ${MAX_TEMPLATES} 个本机模板；模板未保存。`);
    if (templates.some(template => template.name === normalized.name)) return failed(`已有同名模板“${normalized.name}”；未覆盖，请换一个名称。`);
    const next = [...templates, { name: normalized.name, when: condition }];
    const written = writeTemplateState(storage, next);
    if (!written.ok) return failed(written.message);
    state.value = { kind: "ready", templates: next };
    return { ok: true, message: `已保存模板“${normalized.name}”（仅本机）。` };
  }

  function remove(name: string) {
    const blocked = blockedState();
    if (blocked) return blocked;
    const templates = state.value.kind === "ready" ? state.value.templates : [];
    if (!templates.some(template => template.name === name)) return failed("这个模板已经不存在。");
    const next = templates.filter(template => template.name !== name);
    const written = writeTemplateState(storage, next);
    if (!written.ok) return failed(written.message);
    state.value = { kind: "ready", templates: next };
    return { ok: true, message: `已删除本机模板“${name}”。` };
  }

  function resetCorrupt() {
    if (state.value.kind !== "corrupt") return failed("当前没有损坏的模板数据。");
    if (!storage?.removeItem) return failed("本机存储不可用，无法清除模板数据。");
    try { storage.removeItem(TEMPLATE_STORAGE_KEY); }
    catch { return failed("无法清除本机模板数据，请检查浏览器存储权限。"); }
    state.value = { kind: "ready", templates: [] };
    return { ok: true, message: "已清除损坏的本机模板数据。" };
  }

  return { state, save, remove, resetCorrupt };
}
