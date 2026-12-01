import { computed, onUnmounted, shallowRef, watch, type ShallowRef } from "vue";
import type { ConnectionState } from "../control/state/store";
import type { ConnectionController } from "../control/state/connection";
import { correlatedSelectionCurrent, openSelection, inspectSelection, selectionPrompt, type PendingSelection } from "../control/state/selection-flow";
import { configWarningSentences, sanitize } from "../control/display";
import type { ResultSink, ResultTicket } from "./useOperationNotice";
import type { useConfiguration } from "./useConfiguration";

interface PendingUnpin {
  endpoint: string;
  epoch: string;
  revision: string;
  generation: number;
}
export function useSelection(state: ShallowRef<ConnectionState>, controller: ConnectionController, config: ReturnType<typeof useConfiguration>, results?: ResultSink) {
  config.ensureRoutingCapabilities();
  const pending = shallowRef<PendingSelection | null>(null), unpinning = shallowRef(false), message = shallowRef(""), failure = shallowRef("");
  let timer: ReturnType<typeof setTimeout> | null = null, aborter: AbortController | null = null;
  let result: ResultTicket | undefined;
  let unpin: PendingUnpin | null = null, unpinTimer: ReturnType<typeof setTimeout> | null = null, unpinAborter: AbortController | null = null;
  let unpinTicket: ResultTicket | undefined, unpinSerial = 0, active = true;
  function finishWith(ticket: ResultTicket | undefined, text: string, error = true) {
    message.value = text;
    if (error) failure.value = text; else failure.value = "";
    if (error) ticket?.error(text); else ticket?.success(text);
  }
  function finish(text: string, error = true) { finishWith(result, text, error); }
  const clear = () => {
    if (timer !== null) clearTimeout(timer);
    timer = null; aborter?.abort(); aborter = null; pending.value = null;
  };
  const identity = () => {
    const s = state.value.snapshot;
    return state.value.phase === "connected" && !state.value.stale && s
      ? `${state.value.generation}/${s.server_epoch}/${s.config_revision}` : "";
  };
  const stopUnpin = () => {
    if (unpinTimer !== null) clearTimeout(unpinTimer);
    unpinTimer = null; unpinAborter?.abort(); unpinAborter = null; unpin = null; unpinTicket = undefined; unpinning.value = false;
  };
  const inspect = (next: ConnectionState) => {
    const p = pending.value, result = inspectSelection(p, next);
    if (result === "changed") { clear(); finish("选择已变化，请重新选择账号"); }
    if (result === "completed" && p) {
      clear();
      const base = `置顶完成 ${sanitize(p.endpoint)}：${sanitize(p.accountId)}`;
      const committedRevision = p.revision;
      const warnings = p.receiptWarnings?.length
        ? configWarningSentences(p.receiptWarnings, correlatedSelectionCurrent(next, p, committedRevision) ?? (() => undefined))
        : [];
      finish(warnings.length ? `${base}；${warnings.join("；")}` : base, false);
    }
  };
  const inspectUnpin = (next: ConnectionState) => {
    const p = unpin;
    if (!p) return;
    const s = next.snapshot;
    if (next.phase !== "connected" || next.stale || !s || s.server_epoch !== p.epoch ||
        s.config_revision !== p.revision || next.generation !== p.generation) stopUnpin();
  };
  watch(state, inspect, { flush: "sync" });
  watch(state, inspectUnpin, { flush: "sync" });
  watch(config.routingCapabilitiesReady, ready => {
    if (!ready && pending.value) { clear(); finish(config.routingCapabilityReason.value); }
    if (!ready && unpin) stopUnpin();
  }, { flush: "sync" });
  onUnmounted(() => { active = false; clear(); stopUnpin(); });
  const open = (choice: { endpoint: string; accountId: string }) => {
    if (pending.value || unpinning.value) return;
    if (!config.routingCapabilitiesReady.value) { finish(config.routingCapabilityReason.value); return; }
    message.value = ""; failure.value = ""; pending.value = openSelection(state.value, choice, pending.value, true);
    if (pending.value) result = results?.begin();
  };
  // Unpin is idempotent and has no confirmation. Its receipt is authoritative for this
  // mutation; refresh afterwards and drop late answers once the connection identity moves.
  const unpinSelection = (endpoint: string) => {
    if (pending.value || unpinning.value) return;
    if (!config.routingCapabilitiesReady.value) { finish(config.routingCapabilityReason.value); return; }
    const s = state.value.snapshot, selection = s?.selections.find(value => value.endpoint === endpoint);
    if (state.value.phase !== "connected" || state.value.stale || !s || !selection?.routing?.pin ||
        !s.endpoints.some(value => value.id === endpoint)) return;
    message.value = ""; failure.value = "";
    const target = identity(), p: PendingUnpin = { endpoint, epoch: s.server_epoch, revision: s.config_revision, generation: state.value.generation };
    const request = new AbortController(), serial = ++unpinSerial;
    unpin = p; unpinAborter = request; unpinning.value = true; unpinTicket = results?.begin();
    const ticket = unpinTicket;
    unpinTimer = setTimeout(() => {
      if (serial !== unpinSerial || unpin !== p) return;
      stopUnpin(); finishWith(ticket, "恢复名单顺序未确认，请刷新快照后重试（不会自动重试）");
    }, 5000);
    void controller.unpinAccount(endpoint, request.signal).then(() => {
      if (!active || serial !== unpinSerial || unpin !== p || request.signal.aborted) return;
      if (identity() !== target) { stopUnpin(); return; }
      stopUnpin();
      finishWith(ticket, `恢复名单顺序完成 ${sanitize(endpoint)}`, false);
      controller.reconnectIfWanted();
    }, () => {
      if (!active || serial !== unpinSerial || unpin !== p || request.signal.aborted) return;
      if (identity() !== target) { stopUnpin(); return; }
      stopUnpin();
      finishWith(ticket, "恢复名单顺序失败，请刷新快照后重试（不会自动重试）");
    });
  };
  const confirm = () => {
    inspect(controller.state());
    if (!config.routingCapabilitiesReady.value) { clear(); finish(config.routingCapabilityReason.value); return; }
    const p = pending.value;
    if (!p || p.phase !== "confirm") return;
    const submitting: PendingSelection = { ...p, phase: "submitting" };
    pending.value = submitting;
    const request = new AbortController(); aborter = request;
    timer = setTimeout(() => { clear(); finish("置顶未确认，请刷新快照后重新选择（不会自动重试）"); }, 5000);
    void controller.selectAccount(p.endpoint, p.accountId, request.signal).then(receipt => {
      if (pending.value !== submitting) return;
      pending.value = { ...p, phase: "waiting", receiptGeneration: receipt.generation,
        ...(receipt.warnings?.length ? { receiptWarnings: [...receipt.warnings] } : {}) };
      inspect(state.value);
    }, error => {
      if (pending.value !== submitting) return;
      clear(); finish("置顶失败，请刷新或重新选择（不会自动重试）");
    });
  };
  const prompt = computed(() => pending.value ? selectionPrompt(pending.value) : message.value);
  const blockedReason = computed(() => pending.value ? "置顶正在进行" : unpinning.value ? "正在恢复名单顺序" : state.value.stale ? "数据陈旧，无法置顶" :
    state.value.phase !== "connected" ? "连接不可用，无法置顶" : "");
  const cancel = () => { if (pending.value?.phase === "confirm") clear(); };
  return { pending, unpinning, message, failure, prompt, blockedReason, open, unpin: unpinSelection, confirm, cancel };
}
