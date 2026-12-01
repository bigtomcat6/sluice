import { computed, onUnmounted, ref, shallowRef, toRaw, watch, type ShallowRef } from "vue";
import type { ConnectionState } from "../control/state/store";
import { HttpError, type FetchLike } from "../control/api/client";
import { getPrivacy, putPrivacy, previewPrivacy, privacyModelOperation, PrivacyUnsupportedError, type PrivacyDocument, type PrivacySettings, type ModelOperation, type PrivacyModelID } from "../control/privacy-client";
import { CONTROL_URL } from "../transport/tauri-fetch";
import type { ResultSink } from "./useOperationNotice";

export const PRIVACY_CLEANUP_WARNING = "设置已保存，但事务清理尚未确认完成；当前进程可继续使用，重启可能需要显式修复。";
export function usePrivacy(state: ShallowRef<ConnectionState>, fetch: FetchLike, results?: ResultSink) {
  const document = shallowRef<PrivacyDocument | null>(null), draft = ref<PrivacySettings | null>(null);
  const baseRevision = shallowRef("");
  const busy = shallowRef(false), loading = shallowRef(false), unsupported = shallowRef(false), message = shallowRef("");
  const previewResult = shallowRef<Awaited<ReturnType<typeof previewPrivacy>> | null>(null);
  const previewBusy = shallowRef(false);
  // A document observation is NOT evidence that a remove has terminated.
  const removeOutcome = shallowRef<"none" | "running" | "unknown" | "success" | "error">("none");
  const docSync = shallowRef<"none" | "pending" | "synced">("none");
  const modelMessage = shallowRef("");
  const connected = computed(() => state.value.phase === "connected" && !state.value.stale && !!state.value.snapshot);
  const identity = computed(() => connected.value ? `${state.value.generation}/${state.value.snapshot!.server_epoch}` : "");
  const available = computed(() => connected.value && !unsupported.value && document.value?.available === true);
  const dirty = computed(() => !!draft.value && JSON.stringify(draft.value) !== JSON.stringify(document.value?.settings));
  let active = true, visible = false, serial = 0, readSerial = 0, terminal = 0;
  let read: AbortController | undefined, operation: AbortController | undefined;
  let poll: ReturnType<typeof setTimeout> | undefined;
  const options = (signal: AbortSignal) => ({ fetch, signal, baseUrl: CONTROL_URL, token: "rust-owned" });
  const valid = (target: string, ticket: number) => active && visible && !!target && target === identity.value && ticket === serial;
  function stopRead() { readSerial++; read?.abort(); read = undefined; loading.value = false; clearTimeout(poll); }
  function clearPreview() { previewResult.value = null; }
  function clearSensitive() {
    serial++; stopRead(); operation?.abort(); operation = undefined;
    document.value = null; draft.value = null; baseRevision.value = ""; clearPreview(); busy.value = false; previewBusy.value = false; message.value = "";
    if (removeOutcome.value === "running") removeOutcome.value = "unknown";
  }
  function adopt(next: PrivacyDocument, discardDraft: boolean) {
    // Check against the previous observation, including edits made during the read.
    const replaceDraft = discardDraft || !dirty.value;
    document.value = next; unsupported.value = false;
    if (replaceDraft) { draft.value = structuredClone(next.settings); baseRevision.value = next.revision; }
  }
  // Observation refresh keeps dirty settings and their original CAS base.
  // A clean draft follows the fresh observation; conflicts stay explicit.
  function refreshObserved() { return reload(false); }
  function schedulePoll() {
    clearTimeout(poll);
    if (active && visible && connected.value && !busy.value && !loading.value && Object.values(document.value?.models ?? {}).some(model => model.downloading || model.loading)) {
      poll = setTimeout(() => { void refreshObserved(); }, 1000);
    }
  }
  async function reload(discardDraft = true): Promise<boolean> {
    if (!active || !visible || !identity.value) return false;
    stopRead(); const controller = new AbortController(); read = controller;
    const target = identity.value, ticket = serial, readTicket = readSerial, afterTerminal = terminal;
    loading.value = true;
    try {
      const next = await getPrivacy(options(controller.signal));
      if (!valid(target, ticket) || readTicket !== readSerial || controller.signal.aborted) return false;
      adopt(next, discardDraft);
      if (docSync.value === "pending" && afterTerminal > 0 && afterTerminal === terminal) docSync.value = "synced";
      return true;
    } catch (error) {
      if (valid(target, ticket) && readTicket === readSerial && !controller.signal.aborted) {
        unsupported.value = error instanceof PrivacyUnsupportedError;
        message.value = unsupported.value ? "需要升级 Core 才能使用隐私脱敏" : "读取隐私设置失败，请手动刷新（不会自动重试）";
      }
      return false;
    } finally {
      if (valid(target, ticket) && readTicket === readSerial) { read = undefined; loading.value = false; schedulePoll(); }
    }
  }
  function setVisible(value: boolean) {
    if (visible === value) return;
    visible = value;
    if (!value) clearSensitive(); else if (identity.value) void reload();
  }
  watch(identity, () => {
    clearSensitive(); unsupported.value = false; removeOutcome.value = "none"; docSync.value = "none"; modelMessage.value = ""; terminal = 0;
    if (visible && identity.value) void reload();
  }, { flush: "sync" });
  async function ready(reserved = false) {
    const target = identity.value, ticket = serial;
    if ((!reserved && busy.value) || !active || !visible || !identity.value || !document.value || !draft.value || unsupported.value) return false;
    // Reconcile facts without discarding user intent or rebasing its original CAS revision.
    if (docSync.value === "pending" && !await refreshObserved()) return false;
    return valid(target, ticket) && (reserved || !busy.value) && !!document.value && !!draft.value;
  }
  // The removal effect is the observed policy and the target's artifacts. A
  // fresh observation that changes it (including a target that now becomes the
  // enabled selection, which Core closes before deleting) must be shown and
  // clicked again, never authorized silently.
  function removalMeaningChanged(before: PrivacyDocument | null, after: PrivacyDocument, modelID: PrivacyModelID) {
    if (!before) return true;
    const meaning = ({ settings, models }: PrivacyDocument) => {
      const status = models[modelID];
      const effective = settings.enabled && settings.model_enabled && settings.model_id === modelID;
      return `${settings.model_id}/${settings.model_enabled}/${effective}/${status.installed}/${status.downloading}/${status.loading}/${status.running}`;
    };
    return meaning(before) !== meaning(after);
  }
  async function save(repairKey = false) {
    const intendedIdentity = identity.value, intendedSerial = serial;
    if (!await ready() || busy.value || !valid(intendedIdentity, intendedSerial)) return;
    const base = baseRevision.value, settings = structuredClone(toRaw(draft.value!));
    // The opt-ins are bound to the document observation this draft was saved
    // against, not to remembered flags: a legacy Core omits the ack or the
    // paired core counts and each request is pruned back to the legacy shape.
    const privacy_wire = document.value?.privacy_wire_version === 1;
    const privacy_cores = document.value?.cores_supported === true;
    const target = identity.value, ticket = ++serial, controller = new AbortController();
    stopRead(); operation = controller; busy.value = true; message.value = "";
    const result = results?.begin({ retainError: true });
    try {
      const next = await putPrivacy(options(controller.signal), { base_revision: base, settings, ...(repairKey ? { repair_key: true } : {}), privacy_wire, privacy_cores });
      if (!valid(target, ticket)) return;
      stopRead();
      adopt(next, true); clearPreview(); message.value = "隐私设置已保存"; result?.success(message.value);
    } catch (error) {
      if (!valid(target, ticket)) return;
      if (error instanceof HttpError && error.status === 409) {
        stopRead();
        draft.value = null; clearPreview(); message.value = "隐私设置已在别处修改，草稿已丢弃；请检查重新加载的设置";
        result?.error(message.value); await reload();
      } else { message.value = "隐私设置保存失败，请检查表单后明确重试（不会自动重试）"; result?.error(message.value); }
    } finally { if (valid(target, ticket)) { busy.value = false; operation = undefined; schedulePoll(); } }
  }
  async function preview(text: string) {
    const intendedIdentity = identity.value, intendedSerial = serial;
    if (!available.value || !await ready() || busy.value || !valid(intendedIdentity, intendedSerial)) return;
    const target = identity.value, ticket = ++serial, controller = new AbortController();
    stopRead(); operation = controller; busy.value = true; previewBusy.value = true; clearPreview(); message.value = "";
    try {
      const next = await previewPrivacy(options(controller.signal), { base_revision: baseRevision.value, text, settings: structuredClone(toRaw(draft.value!)), privacy_wire: document.value?.privacy_wire_version === 1, privacy_cores: document.value?.cores_supported === true });
      if (valid(target, ticket)) previewResult.value = next;
    } catch { if (valid(target, ticket)) message.value = "预览失败；模型不可用时会阻止发送，不会自动下载模型"; }
    finally { if (valid(target, ticket)) { busy.value = false; previewBusy.value = false; operation = undefined; schedulePoll(); } }
  }
  function cancelPreview() { if (previewBusy.value) { serial++; stopRead(); operation?.abort(); operation = undefined; busy.value = false; previewBusy.value = false; } clearPreview(); schedulePoll(); }
  async function modelOperation(kind: ModelOperation, modelID: PrivacyModelID) {
    const intendedIdentity = identity.value, intendedSerial = serial;
    if (!available.value || busy.value || !valid(intendedIdentity, intendedSerial) || (kind === "remove" && removeOutcome.value === "unknown")) return;
    // Reserve the mutation slot before any await. Competing actions then cannot
    // abort the prerequisite GET or start a second operation.
    const target = identity.value, ticket = ++serial, shown = document.value;
    stopRead(); busy.value = true; modelMessage.value = "";
    let posted = false;
    try {
      if (!await ready(true) || !valid(target, ticket)) return;
      // Removal uses the current observed revision, not the older draft CAS base.
      // A successful GET is still not evidence that an earlier removal ended.
      if (kind === "remove" && (!await refreshObserved() || !valid(target, ticket))) {
        if (valid(target, ticket)) modelMessage.value = "无法取得最新状态，未执行移除；请重新读取后再试。";
        return;
      }
      const fresh = document.value, base = fresh?.revision;
      if (!fresh || !base) return;
      if (kind === "remove" && removalMeaningChanged(shown, fresh, modelID)) {
        modelMessage.value = "移除目标的最新状态与点击时不同；已更新观察但未执行移除，请确认最新状态后再次点击移除。";
        return;
      }
      const controller = new AbortController();
      stopRead(); operation = controller;
      const resultTicket = results?.begin({ retainError: true });
      if (kind === "remove") { removeOutcome.value = "running"; docSync.value = "none"; }
      posted = true;
      const result = await privacyModelOperation(options(controller.signal), { operation: kind, model_id: modelID, base_revision: base });
      if (!valid(target, ticket)) return;
      if (kind === "remove") {
        if (result.completion === "terminal") {
          removeOutcome.value = result.ok ? "success" : "error";
          terminal++; docSync.value = "pending";
          if (result.ok) resultTicket?.success("移除操作已结束，正在同步状态");
          else resultTicket?.error("移除操作失败（服务器已确定返回）；正在同步最新状态，不表示回滚");
        } else removeOutcome.value = "unknown";
      } else {
        modelMessage.value = result.completion === "unknown" ? "模型操作结果未知，请手动检查状态；不会自动重试" : result.ok ? "模型操作已返回，请检查最新状态；安装完成不会自动开启检测" : "模型操作失败，请检查状态后明确重试";
        if (result.completion === "terminal") { if (result.ok) resultTicket?.success(modelMessage.value); else resultTicket?.error(modelMessage.value); }
      }
    } finally {
      if (valid(target, ticket)) {
        // Sole refresh owner. New GET and NEW child signal, issued only after POST settles.
        // Invalidates any early/in-flight GET; its success cannot satisfy docSync.
        // A dirty draft keeps its settings and original CAS base: conflicts stay explicit.
        if (posted) await refreshObserved();
        if (valid(target, ticket)) { busy.value = false; operation = undefined; schedulePoll(); }
      }
    }
  }
  onUnmounted(() => { active = false; visible = false; clearSensitive(); removeOutcome.value = "none"; docSync.value = "none"; });
  return { document, draft, baseRevision, busy, available, connected, unsupported, loading, dirty, message, previewResult, removeOutcome, docSync, modelMessage, reload, save, preview, modelOperation, clearSensitive, clearPreview, cancelPreview, setVisible };
}
export type PrivacyController = ReturnType<typeof usePrivacy>;
