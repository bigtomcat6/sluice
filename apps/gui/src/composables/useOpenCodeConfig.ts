import { onUnmounted, ref, shallowRef, watch, type Ref, type ShallowRef } from "vue";
import {
  decodeConfigPreview,
  decodeConfigProjection,
  decodeConfigWriteResult,
  type AutoEdit,
  type ConfigPreview,
  type ConfigProjection,
  type EditIntent,
  type ModelEdit,
  type ModelField,
  type RouteProtocol,
  type RouteProtocolEdit,
} from "../transport/opencode-config";
import { safeCode } from "../transport/safe-code";
import type { SettingsInvoke } from "../transport/settings";
import type { useServices } from "./useServices";

type Services = ReturnType<typeof useServices>;

export interface OpenCodeConfigController {
  projection: ShallowRef<ConfigProjection | null>;
  edits: Ref<ModelEdit[]>;
  protocolEdits: Ref<RouteProtocolEdit[]>;
  autoDrafts: Ref<AutoEdit[]>;
  preview: ShallowRef<ConfigPreview | null>;
  busy: Ref<boolean>;
  message: Ref<string>;
  saved: Ref<boolean>;
  previewKind: Ref<"edit" | "undo">;
  load(): Promise<void>;
  prepare(): Promise<void>;
  prepareUndo(): Promise<void>;
  commit(): Promise<boolean>;
  discard(): void;
  hasDraft(): boolean;
  stage(field: ModelField, value: string | null): void;
  stageProtocol(route: string, protocol: RouteProtocol): void;
  clearProtocol(route: string): void;
  stageAuto(field: ModelField, router: string, fallback: string): void;
  clearAuto(field: ModelField): void;
  clearField(field: ModelField): void;
  pendingChanges(): ModelEdit[];
  previousSubscriptions(): { agent_id: string; model: string }[];
  applyAutoSwitch(projection: ConfigProjection, agentId: string): void;
  cancelPreview(): void;
  setActive(value: boolean): void;
}

function fieldKey(field: ModelField): string {
  return field.kind === "agent" ? `agent:${field.agent_id}` : field.kind;
}

function copyField(field: ModelField): ModelField {
  return field.kind === "agent" ? { kind: "agent", agent_id: field.agent_id } : { kind: field.kind };
}

function routerRefKey(value: string): string | null {
  if (!value.startsWith("sluice/") && !value.startsWith("model-router/") && !value.startsWith("local-router/")) return null;
  return value.split("#", 1)[0];
}

function routerProvider(value: string): string | null {
  if (value.startsWith("sluice/")) return "sluice";
  if (value.startsWith("model-router/")) return "model-router";
  if (value.startsWith("local-router/")) return "local-router";
  return null;
}

// One controller owns the single shared target from useServices. A draft is
// only replaced after native confirmation of a newer target; a cancelled
// chooser leaves both the draft and any preview untouched.
export function useOpenCodeConfig(services: Services, call: SettingsInvoke): OpenCodeConfigController {
  const projection = shallowRef<ConfigProjection | null>(null);
  const edits = ref<ModelEdit[]>([]);
  const protocolEdits = ref<RouteProtocolEdit[]>([]);
  const autoDrafts = ref<AutoEdit[]>([]);
  const preview = shallowRef<ConfigPreview | null>(null);
  const busy = ref(false);
  const message = ref("");
  const saved = ref(false);
  const previewKind = ref<"edit" | "undo">("edit");

  let active = false;
  let uiSerial = 0;
  let opSerial = 0;
  let pending = 0;
  let session = 0;
  let revision = 0;
  let needsLoad = false;
  let applying = false;

  function revisionToken(): string {
    return `${session}.${revision}`;
  }

  function bump(): void {
    revision += 1;
    preview.value = null;
  }

  function changedEdits(): ModelEdit[] {
    const current = projection.value;
    if (!current) return [];
    const byKey = new Map<string, ModelEdit>();
    for (const edit of edits.value) byKey.set(fieldKey(edit.field), edit);
    const changes: ModelEdit[] = [];
    for (const field of current.fields) {
      const edit = byKey.get(fieldKey(field.field));
      if (!field.editable || !edit || edit.value === field.value) continue;
      changes.push({ field: copyField(edit.field), value: edit.value });
    }
    return changes;
  }

  function hasDraft(): boolean {
    return autoDrafts.value.length > 0 || changedProtocols().length > 0 || changedEdits().length > 0;
  }

  function changedProtocols(): RouteProtocolEdit[] {
    const current = projection.value;
    if (!current) return [];
    const byRoute = new Map(current.route_protocols.map(row => [row.route, row.protocol]));
    return protocolEdits.value.filter(edit => {
      if (!byRoute.has(edit.route)) return false;
      return byRoute.get(edit.route) !== edit.protocol;
    });
  }

  function pendingChanges(): ModelEdit[] {
    return changedEdits().map(edit => ({ field: copyField(edit.field), value: edit.value }));
  }

  function previousSubscriptions(): { agent_id: string; model: string }[] {
    const current = projection.value;
    if (!current) return [];
    const changed = new Map(changedEdits().map(edit => [fieldKey(edit.field), edit.value]));
    return current.fields.flatMap(field => {
      if (field.field.kind !== "agent") return [];
      const next = changed.get(fieldKey(field.field));
      // Only a transition into the Router reference remembers the subscription
      // value as the fallback default.
      if (next === undefined || next === null || routerRefKey(next) === null) return [];
      const value = field.value;
      if (value === null || routerRefKey(value) !== null) return [];
      return [{ agent_id: field.field.agent_id, model: value }];
    });
  }

  function autoKey(field: ModelField): string {
    return fieldKey(field);
  }

  function routerDeclared(value: string): boolean {
    const declared = projection.value?.router_declared ?? [];
    const key = routerRefKey(value);
    return declared.includes(value)
      || (key !== null && declared.some(item => routerRefKey(item) === key));
  }

  function begin(): number {
    pending += 1;
    busy.value = true;
    return ++opSerial;
  }

  function end(): void {
    pending = Math.max(0, pending - 1);
    busy.value = pending > 0;
    if (!busy.value && needsLoad) {
      needsLoad = false;
      if (services.targetChosen.value && services.targetGeneration.value) void load();
    }
  }

  function activeTarget(generation: string, path: string): boolean {
    const current = services.editorTarget.value;
    return services.targetChosen.value
      && current?.path === path
      && current.generation === generation
      && services.targetGeneration.value === generation;
  }

  function stateMatches(generation: string, path: string, baseline: string): boolean {
    const current = projection.value;
    return activeTarget(generation, path)
      && current?.target.path === path
      && current.target.generation === generation
      && current.baseline_id === baseline;
  }

  function applyProjection(next: ConfigProjection): void {
    applying = true;
    projection.value = next;
    edits.value = [];
    protocolEdits.value = [];
    autoDrafts.value = [];
    applying = false;
    preview.value = null;
    revision = 0;
    session += 1;
    previewKind.value = "edit";
    saved.value = false;
  }

  function invalidateLocal(): void {
    opSerial += 1;
    applying = true;
    projection.value = null;
    edits.value = [];
    protocolEdits.value = [];
    autoDrafts.value = [];
    applying = false;
    preview.value = null;
    revision = 0;
    session += 1;
    previewKind.value = "edit";
    saved.value = false;
    message.value = "";
  }

  watch(edits, () => {
    if (!applying) bump();
  }, { deep: true, flush: "sync" });
  watch(protocolEdits, () => {
    if (!applying) bump();
  }, { deep: true, flush: "sync" });
  watch(autoDrafts, () => {
    if (!applying) bump();
  }, { deep: true, flush: "sync" });
  watch(busy, value => services.setWritePending(value), { immediate: true, flush: "sync" });
  watch([services.targetChosen, services.targetGeneration, () => services.editorTarget.value?.path], ([chosen, generation, path], previous) => {
    if (!chosen || !generation || !path) return;
    const previousChosen = previous?.[0] ?? false;
    const previousGeneration = previous?.[1] ?? null;
    const previousPath = previous?.[2] ?? null;
    if (generation === previousGeneration && path === previousPath && previousChosen) return;
    invalidateLocal();
    if (busy.value) needsLoad = true;
    else void load();
  }, { immediate: true });

  async function load(): Promise<void> {
    const generation = services.targetGeneration.value;
    const path = services.editorTarget.value?.path;
    if (!services.targetChosen.value || !generation || !path) {
      if (active) message.value = "请先显式选择配置文件";
      return;
    }
    if (services.editorTarget.value?.missing) {
      projection.value = null;
      preview.value = null;
      if (active) message.value = "文件不在了；请更换文件";
      return;
    }
    if (busy.value) return;
    const token = begin();
    const ui = uiSerial;
    try {
      const raw = await call("opencode_config_read", { generation });
      if (token !== opSerial || !activeTarget(generation, path)) return;
      const next = decodeConfigProjection(raw);
      if (!next || next.target.path !== path || next.target.generation !== generation) {
        throw new Error("config_invalid");
      }
      applyProjection(next);
      if (active && ui === uiSerial) message.value = "已读取所选文件；是否被 OpenCode 加载未确认";
    } catch (error) {
      if (token === opSerial && activeTarget(generation, path)) {
        projection.value = null;
        preview.value = null;
        if (active && ui === uiSerial) {
          const code = safeCode(error);
          message.value = code === "opencode_target_missing"
            ? "文件不在了；请更换文件"
            : `读取失败：${code}；可重新读取`;
        }
      }
    } finally {
      end();
    }
  }

  async function prepare(): Promise<void> {
    if (busy.value || services.busy.value) return;
    const current = projection.value;
    if (!current) {
      if (active) message.value = "请先选择并读取配置文件";
      return;
    }
    const generation = current.target.generation;
    const path = current.target.path;
    const baseline = current.baseline_id;
    if (!stateMatches(generation, path, baseline)) {
      message.value = "目标或文件基线已变化，请重新读取";
      return;
    }
    const changes = changedEdits();
    const protocols = changedProtocols();
    if (changes.length === 0 && autoDrafts.value.length === 0 && protocols.length === 0) {
      message.value = "没有需要保存的修改";
      return;
    }
    if (changes.length === 0 && protocols.length === 0 && autoDrafts.value.every(auto => auto.field.kind !== "agent")) {
      message.value = "自动只适用于 Agent";
      return;
    }
    const disabledRouter = changes.some(edit => {
      const provider = edit.value === null ? null : routerProvider(edit.value);
      return provider !== null && (current.router_disabled ?? []).includes(provider);
    });
    if (disabledRouter) {
      message.value = "所选 Router provider 被 enabled/disabled 策略禁用；未预览、未写入";
      return;
    }
    const undeclaredRouter = changes.some(edit =>
      edit.value !== null && routerRefKey(edit.value) !== null && !routerDeclared(edit.value));
    if (undeclaredRouter && !services.connected.value) {
      message.value = "选择文件里尚未声明的 Router 路由需要已验证的 Core 连接；已声明的路由和 OpenCode 模型仍可离线使用";
      return;
    }
    const rev = revisionToken();
    const token = begin();
    const ui = uiSerial;
    preview.value = null;
    try {
      const auto: AutoEdit[] = autoDrafts.value.map(item => ({
        field: copyField(item.field),
        router: item.router,
        fallback: item.fallback,
      }));
      const intent: EditIntent = {
        kind: "edit",
        edits: changes,
        sync_router: false,
        ...(auto.length ? { auto } : {}),
        ...(protocols.length ? { protocols } : {}),
      };
      const raw = await call("opencode_config_preview", {
        request: { generation, baseline_id: baseline, draft_revision: rev, intent },
      });
      if (token !== opSerial || revisionToken() !== rev || !stateMatches(generation, path, baseline)) return;
      const next = decodeConfigPreview(raw);
      if (!next
        || next.target.path !== path
        || next.target.generation !== generation
        || next.baseline_id !== baseline
        || next.draft_revision !== rev) {
        throw new Error("config_invalid");
      }
      if (!active || ui !== uiSerial) return;
      preview.value = next;
      previewKind.value = "edit";
      message.value = "预览已生成，请确认后写入所选文件";
    } catch (error) {
      if (token === opSerial && stateMatches(generation, path, baseline)) {
        preview.value = null;
        if (active && ui === uiSerial) {
          const code = safeCode(error);
          message.value = code === "opencode_conflict"
            ? "预览冲突：文件里的 provider 或模型声明与预期不一致；未写入、未覆盖，请重新读取后再试"
            : code === "opencode_unsupported"
              ? "预览被拒绝：该字段、自动设置或路由协议无法安全写入（纯 V1 需要同时增删 variant 时会明确拒绝）；未写入"
              : `预览失败：${code}；草稿已保留，不会自动重试`;
        }
      }
    } finally {
      end();
    }
  }

  async function prepareUndo(): Promise<void> {
    if (busy.value || services.busy.value) return;
    const current = projection.value;
    if (!current?.undo_id) {
      if (active) message.value = "没有可撤销的历史写入";
      return;
    }
    if (hasDraft()) {
      message.value = "请先放弃当前修改，再预览撤销上次写入";
      return;
    }
    const generation = current.target.generation;
    const path = current.target.path;
    const baseline = current.baseline_id;
    if (!stateMatches(generation, path, baseline)) {
      message.value = "目标或文件基线已变化，请重新读取";
      return;
    }
    const rev = revisionToken();
    const token = begin();
    const ui = uiSerial;
    preview.value = null;
    try {
      const intent: EditIntent = { kind: "undo", undo_id: current.undo_id };
      const raw = await call("opencode_config_preview", {
        request: { generation, baseline_id: baseline, draft_revision: rev, intent },
      });
      if (token !== opSerial || revisionToken() !== rev || !stateMatches(generation, path, baseline)) return;
      const next = decodeConfigPreview(raw);
      if (!next
        || next.target.path !== path
        || next.target.generation !== generation
        || next.baseline_id !== baseline
        || next.draft_revision !== rev) {
        throw new Error("config_invalid");
      }
      if (!active || ui !== uiSerial) return;
      preview.value = next;
      previewKind.value = "undo";
      message.value = "撤销预览已生成，请确认后写入所选文件";
    } catch (error) {
      if (token === opSerial && stateMatches(generation, path, baseline)) {
        preview.value = null;
        if (active && ui === uiSerial) {
          const code = safeCode(error);
          message.value = code === "opencode_token_stale"
            ? "撤销会恢复迁移前已失效的 token 路径；未写入、未覆盖。请重新预览接入，把新旧条目更新到当前 Core"
            : code === "opencode_conflict"
              ? "撤销预览冲突：文件里的 provider 或模型声明与预期不一致；未写入、未覆盖，请重新读取后再试"
              : `撤销预览失败：${code}；不会自动重试`;
        }
      }
    } finally {
      end();
    }
  }

  async function commit(): Promise<boolean> {
    if (busy.value || services.busy.value) return false;
    const current = projection.value;
    const plan = preview.value;
    if (!current || !plan) return false;
    const generation = plan.target.generation;
    const path = plan.target.path;
    if (!stateMatches(generation, path, plan.baseline_id)
      || plan.target.path !== current.target.path
      || plan.draft_revision !== revisionToken()) {
      preview.value = null;
      message.value = "预览已过期，请重新预览";
      return false;
    }
    const token = begin();
    const ui = uiSerial;
    const kind = previewKind.value;
    let committed = false;
    try {
      const raw = await call("opencode_config_write", {
        request: { generation, plan_id: plan.plan_id },
      });
      if (token !== opSerial || !activeTarget(generation, path)) return false;
      const result = decodeConfigWriteResult(raw);
      if (!result
        || result.projection.target.path !== path
        || result.projection.target.generation !== generation) {
        throw new Error("config_invalid");
      }
      if (!activeTarget(generation, path)) return false;
      if (plan.draft_revision !== revisionToken()) {
        if (active && ui === uiSerial) message.value = "写入已完成，但表单已变化；请放弃修改后重新读取并核对最新文件";
        return false;
      }
      applyProjection(result.projection);
      saved.value = true;
      committed = true;
      if (active && ui === uiSerial) {
        message.value = kind === "undo"
          ? "已撤销上次写入并保存到所选文件；保存不等于 OpenCode 已加载，运行时选模与认证仍未验证"
          : "已保存到所选文件；保存不等于 OpenCode 已加载，运行时选模与认证仍未验证";
      }
    } catch (error) {
      if (token === opSerial && activeTarget(generation, path)) {
        preview.value = null;
        if (active && ui === uiSerial) {
          const code = safeCode(error);
          const detail = code === "opencode_recovery_required"
            ? "写入结果不确定，请保留备份并重新读取核对"
            : code === "opencode_conflict"
              ? "写入冲突：文件里的 provider 或模型声明与预期不一致；未覆盖"
              : `写入失败：${code}`;
          const next = code === "opencode_conflict" ? "请重新读取后再试" : "不会自动重试";
          message.value = `${detail}；草稿已保留，${next}`;
        }
      }
    } finally {
      end();
    }
    return committed;
  }

  function discard(): void {
    if (busy.value) return;
    applying = true;
    edits.value = [];
    protocolEdits.value = [];
    autoDrafts.value = [];
    applying = false;
    preview.value = null;
    revision += 1;
    message.value = "已放弃未保存修改";
  }

  function stage(field: ModelField, value: string | null): void {
    const current = projection.value;
    if (!current) return;
    const key = fieldKey(field);
    const projected = current.fields.find(item => fieldKey(item.field) === key);
    if (!projected?.editable) return;
    const next = edits.value.filter(edit => fieldKey(edit.field) !== key);
    if (value !== projected.value) next.push({ field: copyField(field), value });
    edits.value = next;
  }

  function clearField(field: ModelField): void {
    const key = fieldKey(field);
    edits.value = edits.value.filter(edit => fieldKey(edit.field) !== key);
  }

  function stageProtocol(route: string, protocol: RouteProtocol): void {
    const current = projection.value;
    if (!current) return;
    const projected = current.route_protocols.find(row => row.route === route);
    if (!projected) return;
    const next = protocolEdits.value.filter(edit => edit.route !== route);
    if (protocol !== projected.protocol) next.push({ route, protocol });
    protocolEdits.value = next;
  }

  function clearProtocol(route: string): void {
    protocolEdits.value = protocolEdits.value.filter(edit => edit.route !== route);
  }

  function stageAuto(field: ModelField, router: string, fallback: string): void {
    if (field.kind !== "agent" || !projection.value) return;
    const key = autoKey(field);
    autoDrafts.value = autoDrafts.value.filter(item => autoKey(item.field) !== key);
    autoDrafts.value.push({ field: copyField(field), router, fallback });
    stage(field, router);
  }

  function clearAuto(field: ModelField): void {
    const key = autoKey(field);
    autoDrafts.value = autoDrafts.value.filter(item => autoKey(item.field) !== key);
  }

  function applyAutoSwitch(next: ConfigProjection, agentId: string): void {
    const key = `agent:${agentId}`;
    const previous = projection.value;
    const merged = previous?.target.path === next.target.path
      ? { ...next, router_models: [...new Set([...previous.router_models, ...next.router_models])].sort((left, right) => left.localeCompare(right)) }
      : next;
    applying = true;
    projection.value = merged;
    // Other Agents' drafts survive; only the switched Agent's draft and every
    // old preview are discarded.
    edits.value = edits.value.filter(edit => fieldKey(edit.field) !== key);
    autoDrafts.value = autoDrafts.value.filter(item => autoKey(item.field) !== key);
    applying = false;
    preview.value = null;
    revision += 1;
    previewKind.value = "edit";
    saved.value = true;
    message.value = "该 Agent 的 Router 额度已用完，已切回 OpenCode 订阅；其他字段草稿保留，旧预览已作废";
  }

  function cancelPreview(): void {
    if (!preview.value) return;
    preview.value = null;
    message.value = "已取消预览，未保存的修改仍保留";
  }

  function setActive(value: boolean): void {
    if (active === value) return;
    active = value;
    uiSerial += 1;
    if (!value) preview.value = null;
    else {
      const ui = uiSerial;
      void services.restoreEditorTarget().catch(() => {
        if (active && ui === uiSerial && !services.targetChosen.value) message.value = "无法恢复配置文件；请重新选择文件";
      });
    }
  }

  onUnmounted(() => {
    active = false;
    opSerial += 1;
    services.setWritePending(false);
  });

  return {
    projection,
    edits,
    protocolEdits,
    autoDrafts,
    preview,
    busy,
    message,
    saved,
    previewKind,
    load,
    prepare,
    prepareUndo,
    commit,
    discard,
    hasDraft,
    stage,
    stageProtocol,
    clearProtocol,
    stageAuto,
    clearAuto,
    clearField,
    pendingChanges,
    previousSubscriptions,
    applyAutoSwitch,
    cancelPreview,
    setActive,
  };
}
