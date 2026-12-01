import { computed, onUnmounted, shallowRef, watch, type ShallowRef } from "vue";
import type { ConnectionState } from "../control/state/store";
import { buildConfigPut, getConfig, putConfig, type ConfigDocument, type Credential } from "../control/config-client";
import { HttpError, type FetchLike } from "../control/api/client";
import { readCapabilities } from "../control/routing-client";
import { supportsAllocation } from "../control/allocation";
import { routingExtensionVerification, routingExtensions } from "../control/routing-extensions";
import type { Capabilities } from "../control/routing-decode";
import { CONTROL_URL } from "../transport/tauri-fetch";
import { configWarningSentences } from "../control/display";
import type { ResultSink, ResultTicket } from "./useOperationNotice";

export interface ConfigEditorSession { kind: "provider" | "model"; id?: string; deleting: boolean; base: ConfigDocument }
export interface ConfigImportSession {kind:"import";base:ConfigDocument}
export interface ConfigSaveGate { ok: boolean; reason: string }
export interface SaveConfirmation { cancel(): void }
export interface SaveConfirmationOutcome { ok: boolean; message: string }
const hasAllocation = (document: ConfigDocument) => document.groups.some(group => group.kind === "allocation");
const hasInstanceAllocation = (document: ConfigDocument) => document.groups.some(group => group.kind === "allocation" && group.spec_mode !== undefined);
const SAVE_CONFIRM_TIMEOUT = 5000;
export function useConfiguration(state: ShallowRef<ConnectionState>, fetch: FetchLike, results?: ResultSink) {
  const document = shallowRef<ConfigDocument | null>(null), editor = shallowRef<ConfigEditorSession | ConfigImportSession | null>(null), busy = shallowRef(false), message = shallowRef(""), loading = shallowRef(false);
  const available = computed(() => state.value.phase === "connected" && !state.value.stale);
  const identity = computed(() => available.value && state.value.snapshot ? `${state.value.generation}/${state.value.snapshot.server_epoch}` : "");
  const coreScope = computed(() => state.value.snapshot ? `${state.value.snapshot.server_epoch}/${state.value.snapshot.settings.config_path}` : "");
  const loadedIdentity = shallowRef("");
  const routingCapabilities = shallowRef<Capabilities | null>(null), routingCapabilityIdentity = shallowRef(""), routingCapabilityState = shallowRef<"idle" | "loading" | "ready" | "failed">("idle"), routingFailure = shallowRef("");
  const routingCapabilityScope = computed(() => identity.value && state.value.snapshot ? `${identity.value}/${state.value.snapshot.settings.config_path}` : "");
  const routingCapabilitiesReady = computed(() => available.value && routingCapabilityState.value === "ready" && routingCapabilityIdentity.value === routingCapabilityScope.value && routingCapabilities.value !== null);
  const allocationSupported = computed(() => routingCapabilitiesReady.value && routingCapabilities.value !== null && supportsAllocation(routingCapabilities.value));
  // The additive flag is independent of the legacy feature-5 allocation
  // capability: both are required before the instance variant may be written.
  // The declaration itself is valid only for the exact scope that produced it.
  const instanceAllocationSupported = computed(() => allocationSupported.value &&
    routingExtensionVerification.verified && routingExtensionVerification.scope === routingCapabilityScope.value &&
    routingExtensions.instance_allocation_groups);
  // Unlimited attempts are offered only by an exact, fully verified feature
  // version 6 response; v4 and v5 stay numeric-only.
  const unlimitedAttemptsSupported = computed(() => {
    const capabilities = routingCapabilities.value;
    return routingCapabilitiesReady.value && capabilities !== null && capabilities.version === 6 && capabilities.unlimited_attempts === -1;
  });
  // Every whole-document mutation uses this one gate. A document that already
  // contains an allocation group cannot be re-published by a feature-4 Core:
  // filtering it would silently delete configuration, so the draft stays local.
  function saveGate(...documents: (ConfigDocument | null | undefined)[]): ConfigSaveGate {
    if (!available.value) return { ok: false, reason: "连接 Core 后才能保存配置" };
    if (!routingCapabilitiesReady.value) return { ok: false, reason: routingCapabilityReason.value || "正在等待当前 Core 的路由策略能力验证…" };
    const capabilities = routingCapabilities.value;
    if (!capabilities) return { ok: false, reason: "正在等待当前 Core 的路由策略能力验证…" };
    // The editor's base is only safe while the current connection still has an
    // authoritative document for the same snapshot. A failed decode or a newer
    // revision must not be bypassed with a retained form's old base.
    if (!currentDocument.value) return { ok: false, reason: "配置已变化或尚未加载，暂时不能保存；请检查最新配置（草稿已保留）" };
    if (!supportsAllocation(capabilities) && documents.some(document => document && hasAllocation(document))) {
      return { ok: false, reason: "当前 Core 的功能版本不支持分配组，不能保存包含分配组的配置；请升级 Core（草稿已保留）" };
    }
    if (!instanceAllocationSupported.value && documents.some(document => document && hasInstanceAllocation(document))) {
      return { ok: false, reason: "当前 Core 的功能版本不支持实例分配组，不能保存包含实例分配组的配置；请升级 Core（草稿已保留）" };
    }
    if (capabilities.version !== 6 && documents.some(document => document && document.links.some(link => link.attempts === -1))) {
      return { ok: false, reason: "当前 Core 的功能版本不支持无限制尝试次数，不能保存这样的路由；请升级 Core（草稿已保留）" };
    }
    return { ok: true, reason: "" };
  }
  const routingCapabilityReason = computed(() => {
    if (!available.value) return "启动 Core 后才能修改路由、组和时段";
    if (routingCapabilitiesReady.value) return "";
    if (routingCapabilityState.value === "loading") return "正在验证当前 Core 的路由策略能力…";
    if (routingCapabilityState.value === "failed") return routingFailure.value;
    return "正在等待当前 Core 的路由策略能力验证…";
  });
  let warningResult: { scope: string; revision: string; base: string; warnings: string[]; ticket?: ResultTicket } | undefined;
  let resolvedWarning: { scope: string; revision: string; text: string } | undefined;
  function warningText(warnings: string[], matched: boolean) {
    return configWarningSentences(warnings, id => matched ? state.value.snapshot?.selections.find(s => s.endpoint === id)?.current ?? null : undefined).join("；");
  }
  function resolveWarnings() {
    const w = warningResult;
    if (!w || routingCapabilityScope.value !== w.scope || state.value.snapshot?.config_revision !== w.revision) return;
    // Consume before publishing: later pin-only snapshots do not belong to this save.
    warningResult = undefined;
    const text = `${w.base}；${warningText(w.warnings, true)}`;
    message.value = text;
    resolvedWarning = { scope: w.scope, revision: w.revision, text };
    w.ticket?.update(text);
  }
  watch(state, resolveWarnings, { flush: "sync" });
  const currentDocument = computed(() => identity.value && loadedIdentity.value === identity.value && document.value?.revision === state.value.snapshot?.config_revision ? document.value : null);
  // A PUT receipt (and even a GET with its revision) is not enough: the same
  // connection's snapshot must publish that revision before a whole-document
  // save is confirmed. This reuses the existing snapshot -> reload flow rather
  // than polling; the bounded wait matches the route draft's 5 s budget.
  const confirmations = new Set<SaveConfirmation>();
  function confirmSaved(revision: string, scope: string, settle: (outcome: SaveConfirmationOutcome) => void): SaveConfirmation {
    let stopped = false, stop: (() => void) | undefined, timer: ReturnType<typeof setTimeout> | undefined;
    const handle: SaveConfirmation = { cancel() { if (stopped) return; stopped = true; stop?.(); if (timer !== undefined) clearTimeout(timer); confirmations.delete(handle); } };
    const finish = (outcome: SaveConfirmationOutcome) => { if (stopped) return; handle.cancel(); settle(outcome); };
    if (available.value && scope && routingCapabilityScope.value === scope && currentDocument.value?.revision === revision) { finish({ ok: true, message: "" }); return handle; }
    stop = watch([currentDocument, routingCapabilityScope, available], () => {
      if (!available.value || !scope || routingCapabilityScope.value !== scope) finish({ ok: false, message: "连接已变化，未确认保存结果，请检查最新配置" });
      else if (currentDocument.value?.revision === revision) finish({ ok: true, message: "" });
    }, { flush: "sync" });
    confirmations.add(handle);
    timer = setTimeout(() => finish({ ok: false, message: "尚未收到匹配的快照，请检查配置后明确重试（不会自动重试）" }), SAVE_CONFIRM_TIMEOUT);
    return handle;
  }
  let read: AbortController | undefined, mutation: AbortController | undefined, active = true, serial = 0;
  let refreshResult: { identity: string; ticket?: ResultTicket; conflict: boolean } | undefined;
  let editorConfirmation: SaveConfirmation | undefined;
  let editorScope = "", unconfirmedEditor: typeof editor.value = null;
  const options = (signal: AbortSignal) => ({ fetch, signal, baseUrl: CONTROL_URL, token: "rust-owned" });
  // The routing-policy screen opens write paths only for the connection identity
  // whose exact v4 capability contract was verified. Loading, failure and an old
  // identity are all closed; a late answer cannot certify a newer connection.
  let capabilitiesWanted = false, capabilityRead: AbortController | undefined, capabilitySerial = 0;
  async function loadRoutingCapabilities(target: string) {
    capabilityRead?.abort(); const request = new AbortController(), ticket = ++capabilitySerial; capabilityRead = request;
    routingCapabilities.value = null; routingCapabilityIdentity.value = ""; routingCapabilityState.value = "loading"; routingFailure.value = "";
    try {
      const next = await readCapabilities(options(request.signal));
      if (!active || ticket !== capabilitySerial || request.signal.aborted || target !== routingCapabilityScope.value) return;
      routingCapabilities.value = next; routingCapabilityIdentity.value = target; routingCapabilityState.value = "ready";
    } catch (error) {
      if (!active || ticket !== capabilitySerial || request.signal.aborted || target !== routingCapabilityScope.value) return;
      routingCapabilities.value = null; routingCapabilityIdentity.value = ""; routingCapabilityState.value = "failed";
      const unsupported = error instanceof HttpError ? error.status === 400 || error.status === 404 : !(error instanceof TypeError);
      routingFailure.value = unsupported
        ? "当前 Core 不支持路由策略能力 v4，不能修改路由、组和时段；请升级 Core"
        : "无法验证当前 Core 的路由策略能力，请重新连接后明确重试";
    } finally { if (ticket === capabilitySerial) capabilityRead = undefined; }
  }
  function ensureRoutingCapabilities() {
    capabilitiesWanted = true;
    if (!available.value || !routingCapabilityScope.value || routingCapabilityState.value !== "idle") return;
    void loadRoutingCapabilities(routingCapabilityScope.value);
  }
  watch(routingCapabilityScope, key => {
    capabilitySerial++; capabilityRead?.abort(); capabilityRead = undefined;
    routingCapabilities.value = null; routingCapabilityIdentity.value = ""; routingCapabilityState.value = "idle"; routingFailure.value = "";
    if (key && capabilitiesWanted) void loadRoutingCapabilities(key);
  }, { immediate: true, flush: "sync" });
  async function reload(resultTicket?: ResultTicket, conflict = false): Promise<boolean> {
    if (!available.value) return false;
    read?.abort(); const request = new AbortController(), ticket = ++serial, target = identity.value; read = request;
    loading.value = true;
    if (resultTicket || conflict) refreshResult = { identity: target, ticket: resultTicket, conflict };
    else if (refreshResult?.identity !== target) refreshResult = undefined;
    // SSE may replace this GET; retain the operation's ticket until the effective read settles.
    const refresh = refreshResult, result = refresh?.ticket ?? (!busy.value && !editor.value ? results?.begin({ background: true }) : undefined);
    try {
      const next = await getConfig(options(request.signal));
      if (active && ticket === serial && !request.signal.aborted && target === identity.value) {
        loadedIdentity.value = target; document.value = next;
        if (refresh?.conflict) { message.value = "配置已在别处修改，已重新加载"; result?.error(message.value); }
        return true;
      }
    }
    catch { if (active && ticket === serial && !request.signal.aborted && target === identity.value) { document.value = null; message.value = refresh?.conflict ? "配置已在别处修改，草稿已丢弃；重新加载失败，请重新连接后重试" : "读取配置失败，请重新连接后重试"; result?.error(message.value); } }
    finally { if (ticket === serial) { refreshResult = undefined; loading.value = false; } }
    return false;
  }
  watch(() => available.value ? `${state.value.generation}/${state.value.snapshot?.server_epoch}/${state.value.snapshot?.config_revision}` : "", key => {
    if (key) void reload(); else { serial++; read?.abort(); mutation?.abort(); refreshResult = undefined; document.value = null; loading.value = false; }
  }, { immediate: true });
  function discardEditor() {
    editorConfirmation?.cancel(); editorConfirmation = undefined;
    mutation?.abort(); mutation = undefined; unconfirmedEditor = null;
    warningResult = undefined; resolvedWarning = undefined;
    editor.value = null; busy.value = false;
  }
  watch([available, busy, coreScope, () => state.value.phase], () => {
    if (!editor.value) return;
    // Only an unconfirmed save survives retryable disconnects, in this Core's memory.
    if (editorScope === coreScope.value && (available.value || busy.value || state.value.phase === "reconnecting" && unconfirmedEditor === editor.value)) return;
    discardEditor();
  }, { flush: "sync" });
  function open(kind: ConfigEditorSession["kind"] | "import", id?: string, deleting = false) {
    if (!currentDocument.value || busy.value || editor.value) return;
    ensureRoutingCapabilities();
    message.value = "";
    warningResult = undefined; results?.begin();
    editorScope = coreScope.value; unconfirmedEditor = null;
    editor.value = kind==="import" ? {kind,base:structuredClone(currentDocument.value)} : { kind, id, deleting, base: structuredClone(currentDocument.value) };
  }
  function close() { if (!busy.value) discardEditor(); }
  async function save(draft: ConfigDocument, credentials: Record<string, Credential>) {
    const session = editor.value;
    if (!session || !available.value || busy.value) return;
    const resultTicket = results?.begin({ retainError: true }), target = routingCapabilityScope.value;
    warningResult = undefined; resolvedWarning = undefined; message.value = "";
    const gate = saveGate(session.base, draft);
    if (!gate.ok) { message.value = gate.reason; resultTicket?.error(message.value); return; }
    unconfirmedEditor = null;
    busy.value = true; const request = new AbortController(); mutation = request;
    const ownsEditor = () => active && mutation === request && editor.value === session;
    const currentSave = () => ownsEditor() && !!target && target === routingCapabilityScope.value && !request.signal.aborted;
    try {
      const result = await putConfig(options(request.signal), buildConfigPut(session.base, draft, credentials));
      if (!currentSave()) return;
      const base = "配置已保存", matched = state.value.snapshot?.config_revision === result.revision;
      // A selection warning says Core could not persist that selection. Its
      // provider name is only safe from a matching snapshot published after the
      // receipt, so the first confirmation says it is still waiting.
      const selectionWarning = result.warnings.some(w => w.startsWith("selection_changed:"));
      const warningPart = warningText(result.warnings, !selectionWarning && matched);
      const successText = warningPart ? `${base}；${warningPart}` : base;
      if (selectionWarning) warningResult = { scope: target, revision: result.revision, base, warnings: result.warnings, ticket: resultTicket };
      message.value = "已保存，正在等待 Core 确认…";
      await reload(resultTicket);
      if (!currentSave()) return;
      const finish = () => {
        editorConfirmation?.cancel(); editorConfirmation = undefined;
        if (!currentSave()) return;
        resolveWarnings();
        const resolved = resolvedWarning?.scope === target && resolvedWarning.revision === result.revision ? resolvedWarning.text : undefined;
        resolvedWarning = undefined;
        unconfirmedEditor = null; editor.value = null; message.value = resolved ?? successText;
        resultTicket?.success(message.value); busy.value = false;
      };
      if (currentDocument.value?.revision === result.revision) { finish(); return; }
      unconfirmedEditor = session;
      editorConfirmation = confirmSaved(result.revision, target, outcome => {
        if (!ownsEditor()) return;
        if (outcome.ok) { finish(); return; }
        editorConfirmation = undefined; warningResult = undefined; resolvedWarning = undefined;
        message.value = outcome.message; resultTicket?.error(message.value); busy.value = false;
      });
    } catch (error) {
      if (!currentSave()) return;
      if (error instanceof HttpError && error.status === 409) {
        unconfirmedEditor = null; editor.value = null;
        message.value = "配置已在别处修改，草稿已丢弃；正在重新加载";
        resultTicket?.error(message.value);
        await reload(resultTicket, true);
      } else { message.value = "保存失败，请检查表单后明确重试（不会自动重试）"; resultTicket?.error(message.value); }
    } finally { if (active && mutation === request && !editorConfirmation) busy.value = false; }
  }
  onUnmounted(() => { active = false; warningResult = undefined; resolvedWarning = undefined; editorConfirmation?.cancel(); editorConfirmation = undefined; for (const c of confirmations) c.cancel(); confirmations.clear(); read?.abort(); mutation?.abort(); capabilitySerial++; capabilityRead?.abort(); });
  return { document, currentDocument, editor, busy, message, loading, available, allocationSupported, instanceAllocationSupported, unlimitedAttemptsSupported, saveGate, confirmSaved, routingCapabilitiesReady, routingCapabilityReason, ensureRoutingCapabilities, reload, open, close, save };
}
