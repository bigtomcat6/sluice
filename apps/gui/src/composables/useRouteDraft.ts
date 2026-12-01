import { computed, onUnmounted, ref, shallowRef, watch, type ShallowRef } from "vue";
import { buildConfigPut, putConfig, ConfigConflictError, ConfigUpgradeRequiredError, ConfigValidationError, type ConfigDocument, type ConfigPut } from "../control/config-client";
import { getProviderRecency, pinProvider, previewRouting, unpinProvider, type ProviderRecency, type RoutingPreviewRequest, type RoutingPreviewResult } from "../control/routing-client";
import { HttpError, type FetchLike } from "../control/api/client";
import type { ConnectionState } from "../control/state/store";
import { CONTROL_URL } from "../transport/tauri-fetch";
import { configWarningSentences } from "../control/display";
import { ago, cleanLocal, providerName, project, pruneIntent, readLocal, review, writeLocal, type Intent, type LocalState, type Region } from "../routepure";
import { applyRouteDraft, pinFailureText, type ApplyResult } from "../routing/apply";
import type { ResultSink, ResultTicket } from "./useOperationNotice";
import type { useConfiguration } from "./useConfiguration";

export interface RouteEdit { id: string; region: Region; intent: Intent; path: string }
export const LEGACY_STASH_TEXT = "路由设置已升级到新版，旧版本暂存的修改无法沿用，已丢弃，请重新修改。";
export function useRouteDraft(state: ShallowRef<ConnectionState>, config: ReturnType<typeof useConfiguration>, fetch: FetchLike, results: ResultSink) {
  config.ensureRoutingCapabilities();
  const edit = ref<RouteEdit | null>(null), busy = ref(false), message = ref(""), created = ref(""), notice = ref("");
  const local = ref<LocalState>({ stash: {}, recent: {}, deleted: [] });
  const path = computed(() => state.value.snapshot?.settings.config_path ?? ""), identity = () => `${state.value.generation}/${state.value.snapshot?.server_epoch}/${path.value}`;
  const latest = config.document, retained = shallowRef<ConfigDocument | null>(null);
  const doc = computed(() => latest.value ?? retained.value), current = (id: string) => state.value.snapshot?.selections.find(s => s.endpoint === id)?.current ?? null;
  const selection = (id: string) => state.value.snapshot?.selections.find(s => s.endpoint === id) ?? null;
  const pinned = (id: string) => selection(id)?.routing?.pin?.provider ?? null;
  const unavailable = computed(() => Object.fromEntries((state.value.snapshot?.providers ?? []).filter(p => p.credential_state === "unavailable").map(p => [p.id, "最近一次本地观察：读不到凭据，请在提供商页检查凭据或重新登录。上游认证状态未知。"])));
  const projected = computed(() => doc.value && edit.value ? project(doc.value, edit.value.region === "new" ? "" : edit.value.id, edit.value.intent, pinned(edit.value.id)) : null);
  const changes = computed(() => doc.value && edit.value ? review(doc.value, edit.value.region === "new" ? "" : edit.value.id, edit.value.intent, pinned(edit.value.id), unavailable.value) : null);
  const key = (e: RouteEdit) => e.region === "new" ? "new" : `${e.id}:${e.region}`;
  let storage: Storage | undefined; try { storage = globalThis.localStorage; } catch { /* WebView can deny storage access. */ }
  let loadedPath: string | undefined, active = true, request: AbortController | undefined, timer: ReturnType<typeof setTimeout> | undefined;
  const discardedStashes = new Set<string>(), discardedText = "部分暂存的路由、模型或目标已经不存在，或已是当前模型/目标，已丢掉引用它们的修改。";
  function discarded(key: string) { discardedStashes.add(key); message.value = discardedText; }
  // Review Focus 3: a pre-v5 stash would only ever earn 409; drop it and say so once.
  function legacy() { notice.value = LEGACY_STASH_TEXT; }
  let waiting: { identity: string; sequence: string; revision: string; warnings: string[]; id: string; model: string; pin: string | null | undefined; result: ApplyResult; deleting: boolean; region: Region; shrink: boolean; ticket: ResultTicket } | undefined;
  let conflict: { mutation: AbortController; identity: string; edit: RouteEdit; ticket: ResultTicket } | undefined;
  function persist() { if (doc.value && loadedPath) writeLocal(storage, loadedPath, local.value, doc.value); }
  watch(latest, () => {
    const document = latest.value;
    if (!document || !path.value) return;
    retained.value = document;
    if (loadedPath !== path.value) { discardedStashes.clear(); local.value = readLocal(storage, path.value, document, discarded, legacy); loadedPath = path.value; }
    else { const before = JSON.stringify(local.value); local.value = cleanLocal(local.value, document, discarded, legacy); if (JSON.stringify(local.value) !== before) persist(); }
    reconcileEdit();
  }, { immediate: true });
  function reconcileEdit() {
    const e = edit.value, document = doc.value;
    if (!e || busy.value || !document || e.path !== path.value) return;
    if (e.region !== "new" && !document.links.some(l => l.id === e.id)) { edit.value = null; message.value = "这条路由已经不存在，已丢弃它的修改；未确认的保存请检查最新配置"; }
    else {
      const pruned = pruneIntent(e.intent, document, e.region, e.id);
      if (JSON.stringify(pruned) !== JSON.stringify(e.intent)) { e.intent = pruned; message.value = discardedText; }
      const k = key(e), st = local.value.stash[k];
      if (st) {
        const intent = pruneIntent(st.intent, document, e.region, e.id);
        if (JSON.stringify(intent) !== JSON.stringify(st.intent)) { if (Object.keys(intent).length) local.value.stash[k] = { ...st, intent }; else delete local.value.stash[k]; persist(); }
      }
    }
  }
  watch(() => state.value.snapshot?.selections, reconcileEdit);
  watch(busy, reconcileEdit);
  watch(config.loading, loading => {
    const c = conflict;
    if (loading || !c) return;
    conflict = undefined;
    if (!active || request !== c.mutation || c.mutation.signal.aborted || identity() !== c.identity || edit.value !== c.edit) return;
    clearTimeout(timer); busy.value = false; reconcileEdit();
    if (edit.value) message.value = latest.value ? `配置刚在别处改过，已按最新配置重新整理你的修改，请再看一眼再点生效${message.value === discardedText ? `。${discardedText}` : ""}` : "配置刚在别处改过，重新加载失败，请重新连接后重试";
    c.ticket.error(message.value);
  });
  watch(path, next => {
    if (edit.value && next !== edit.value.path) {
      conflict?.ticket.error("配置已切换，未确认保存结果，请检查原配置"); conflict = undefined;
      request?.abort(); request = undefined; clearTimeout(timer); waiting = undefined; busy.value = false;
      edit.value = null; created.value = ""; message.value = "配置已切换，已关闭原配置的修改；未确认的保存请回原配置检查";
    }
  }, { flush: "sync" });
  function open(id: string, region: Region) {
    if (edit.value || busy.value) return false;
    if (!config.routingCapabilitiesReady.value) { message.value = config.routingCapabilityReason.value; return false; }
    if (!config.currentDocument.value) return false;
    const st = local.value.stash[region === "new" ? "new" : `${id}:${region}`];
    const intent = st ? pruneIntent(st.intent, config.currentDocument.value, region, id) : {};
    edit.value = { id, region, path: path.value, intent };
    const pruned = !!st && JSON.stringify(intent) !== JSON.stringify(st.intent), k = key(edit.value);
    if (pruned) { if (Object.keys(intent).length) local.value.stash[k] = { ...st, intent }; else delete local.value.stash[k]; persist(); }
    message.value = (st ? `接着改 ${region === "new" ? "新路由" : id} 暂存的修改（${ago(st.at)}暂存）` : "") + (discardedStashes.delete(k) || pruned ? discardedText : ""); results.begin(); return true;
  }
  function exit(discard = false) {
    if (!edit.value || busy.value) return;
    const e = edit.value, k = key(e);
    const changed = e.region === "new" ? !!(e.intent.name || e.intent.model) : !!changes.value?.items.length;
    if (!discard && changed && doc.value) local.value.stash[k] = { at: Date.now(), intent: pruneIntent(e.intent, doc.value, e.region, e.id) };
    else delete local.value.stash[k];
    if (changed || discard) persist(); edit.value = null; message.value = "";
  }
  // Read-only helpers for the route dialog. Recency failures stay explicit as `null` (spec §8.3).
  const readOptions = (signal: AbortSignal) => ({ fetch, signal, baseUrl: CONTROL_URL, token: "rust-owned" });
  async function recency(signal: AbortSignal): Promise<ProviderRecency | null> { try { return await getProviderRecency(readOptions(signal)); } catch { return null; } }
  function preview(req: RoutingPreviewRequest, signal: AbortSignal): Promise<RoutingPreviewResult> { return previewRouting(readOptions(signal), req); }
  async function copy(text: string) { const ticket = results.begin(); try { await navigator.clipboard.writeText(text); ticket.success("已复制"); } catch { ticket.error("复制失败，请手动复制"); } }
  function finishWaiting() {
    const w = waiting, s = state.value.snapshot;
    if (!w || !s || state.value.phase !== "connected" || state.value.stale || identity() !== w.identity || s.config_revision !== w.revision || BigInt(s.sequence) <= BigInt(w.sequence)) return;
    const endpoint = s.endpoints.find(e => e.id === w.id), selection = s.selections.find(x => x.endpoint === w.id);
    if (w.deleting ? !!endpoint : !endpoint || endpoint.model !== w.model) return;
    if (!w.deleting && w.result.pin === "applied" && w.pin !== undefined) {
      // Core publishes `routing.pin`; older snapshots only show the primary.
      const live = selection?.routing ? selection.routing.pin?.provider ?? null : w.pin === null ? null : selection?.current ?? null;
      if (live !== w.pin) return;
    }
    clearTimeout(timer); waiting = undefined; busy.value = false;
    if (edit.value) delete local.value.stash[key(edit.value)];
    if (w.deleting) {
      delete local.value.stash[`${w.id}:route`]; delete local.value.stash[`${w.id}:switch`]; delete local.value.recent[w.id];
      local.value.deleted = [w.id, ...local.value.deleted.filter(x => x !== w.id)].slice(0, 128); if (created.value === w.id) created.value = "";
    } else if (w.region === "new") { created.value = w.id; local.value.deleted = local.value.deleted.filter(x => x !== w.id); }
    persist(); edit.value = null;
    const restart = w.shrink ? "记得重新复制接入片段并重启 OpenCode。" : "";
    const pn = (p: string) => doc.value ? providerName(doc.value, p) : p;
    const pinText = w.result.pin !== "applied" || w.pin === undefined ? "" : w.pin ? `已置顶 ${pn(w.pin)}，新的一轮对话从现在起走它。` : "已恢复名单顺序。";
    let text = w.deleting ? `已删除 ${w.id}。绑在它上的 OpenCode 会话再发消息会报错；新建同名路由即可恢复。请重新复制接入片段并重启 OpenCode。`
      : w.region === "new" ? `已创建 ${w.id}。`
      : w.result.config === "unchanged" ? `${w.id} ${pinText}` : `${w.id} 的修改已生效。${pinText}${restart}`;
    for (const sentence of configWarningSentences(w.warnings, id => s.selections.find(v => v.endpoint === id)?.current ?? null)) text += `${sentence}。`;
    message.value = "";
    const failure = pinFailureText(w.result);
    if (failure) w.ticket.error(`${failure}。${text}`); else w.ticket.success(text);
  }
  watch(state, () => {
    if (conflict && identity() !== conflict.identity) { clearTimeout(timer); conflict.ticket.error("连接已变化，未确认保存结果，请检查最新配置"); conflict = undefined; request?.abort(); request = undefined; busy.value = false; }
    if (waiting && identity() !== waiting.identity) { clearTimeout(timer); waiting.ticket.error("连接已变化，未确认生效结果，请检查最新配置后明确重试"); waiting = undefined; busy.value = false; request?.abort(); }
    finishWaiting();
  }, { flush: "sync" });
  async function apply(deleting = false) {
    reconcileEdit();
    const e = edit.value, base = config.currentDocument.value, s = state.value.snapshot;
    if (!e || e.path !== path.value || !base || !s || busy.value || !deleting && (changes.value?.block || e.region !== "new" && !changes.value?.items.length)) return;
    if (!config.routingCapabilitiesReady.value) {
      message.value = config.routingCapabilityReason.value;
      results.begin().error(message.value);
      return;
    }
    const target = identity(), ticket = results.begin({ retainError: true }), pinBefore = pinned(e.id);
    const intent = pruneIntent(e.intent, base, e.region, e.id), p = project(base, e.region === "new" ? "" : e.id, intent, pinBefore), next = p.document;
    const id = e.region === "new" ? intent.name! : e.id, model = p.route?.model ?? intent.model ?? "";
    if (deleting) next.links = next.links.filter(l => l.id !== id);
    const pin = deleting || e.region === "new" || p.route?.spec_mode !== undefined || p.pin === pinBefore ? undefined : p.pin;
    // A pin-only change publishes no document. Anything that does is checked
    // against the same verified capability and allocation gate as 组/时段.
    const links = (d: ConfigDocument) => d.links.map(l => ({ ...l, thinking: Object.keys(l.thinking ?? {}).length ? l.thinking : undefined }));
    const configChanged = deleting || e.region === "new" || JSON.stringify(links(next)) !== JSON.stringify(links(base)) || JSON.stringify(next.models) !== JSON.stringify(base.models);
    let put: ConfigPut | null = null;
    if (configChanged) {
      try { put = buildConfigPut(base, next); }
      catch { busy.value = false; message.value = "保存失败，请检查后明确重试（不会自动重试）"; ticket.error(message.value); return; }
      const gate = config.saveGate(base, next);
      if (!gate.ok) { message.value = gate.reason; ticket.error(message.value); return; }
    }
    busy.value = true; message.value = "正在保存…"; const mutation = new AbortController(); request = mutation;
    timer = setTimeout(() => { if (request === mutation && !mutation.signal.aborted) { mutation.abort(); busy.value = false; message.value = "保存结果未确认，请检查最新配置后明确重试（不会自动重试）"; ticket.error(message.value); } }, 5000);
    const options = { fetch, signal: mutation.signal, baseUrl: CONTROL_URL, token: "rust-owned" };
    try {
      const result = await applyRouteDraft({ put: put => putConfig(options, put), pin: (endpoint, provider, revision) => pinProvider(options, endpoint, provider, revision), unpin: endpoint => unpinProvider(options, endpoint) },
        { endpoint: id, baseRevision: base.revision, put, pin });
      if (!active || target !== identity() || mutation.signal.aborted || request !== mutation) return;
      clearTimeout(timer);
      waiting = { identity: target, sequence: s.sequence, revision: result.revision, warnings: result.receipt?.warnings ?? [], id, model, pin, result, region: e.region, deleting, shrink: !!changes.value?.shrink, ticket };
      message.value = pin === undefined ? "等待快照确认新的配置…" : "等待快照确认配置和置顶…";
      timer = setTimeout(() => { if (waiting?.ticket === ticket) { waiting = undefined; busy.value = false; message.value = "尚未收到匹配的快照，请检查配置后明确重试（不会自动重试）"; ticket.error(message.value); } }, 5000);
      finishWaiting(); if (result.config === "applied") await config.reload(ticket);
    } catch (error) {
      if (!active || target !== identity() || mutation.signal.aborted || request !== mutation) return;
      clearTimeout(timer);
      if (error instanceof ConfigUpgradeRequiredError) {
        busy.value = false;
        message.value = "当前 Core 还不认识新的路由设置，需要升级 Core；草稿已保留，请升级后明确重试";
        ticket.error(message.value);
      } else if (error instanceof ConfigConflictError || error instanceof HttpError && error.status === 409) {
        message.value = "配置刚在别处改过，正在按最新配置重新整理你的修改"; ticket.error(message.value);
        conflict = { mutation, identity: target, edit: e, ticket };
        timer = setTimeout(() => { if (conflict?.mutation === mutation) { conflict = undefined; mutation.abort(); busy.value = false; message.value = "重新加载未确认，请检查配置后明确重试（不会自动重试）"; ticket.error(message.value); } }, 5000);
        await config.reload(ticket);
        // Only the effective GET's loading transition may finish the rebase.
      } else { busy.value = false; message.value = error instanceof ConfigValidationError ? `保存没有通过 Core 的校验：${error.field}` : "保存失败，请检查后明确重试（不会自动重试）"; ticket.error(message.value); }
    } finally { if (active && request === mutation && edit.value === e && target !== identity()) { busy.value = false; message.value = "连接已变化，未确认保存结果，请检查最新配置"; ticket.error(message.value); } }
  }
  watch(config.routingCapabilityReason, (reason, previous) => {
    if (!edit.value || busy.value) return;
    if (reason) message.value = reason;
    else if (message.value === previous) message.value = "";
  });
  onUnmounted(() => { if (!busy.value) exit(); active = false; request?.abort(); clearTimeout(timer); });
  return { edit, busy, message, notice, created, local, projected, changes, current, pinned, selection, unavailable, document: doc, open, exit, apply, copy, recency, preview, capabilitiesReady: config.routingCapabilitiesReady, capabilityReason: config.routingCapabilityReason, unlimitedAttemptsSupported: config.unlimitedAttemptsSupported };
}
