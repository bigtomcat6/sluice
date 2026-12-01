// Global request concurrency (spec §3.5) and the exclusive upstream-account
// switch are edited in 设置 → 通用 → 请求. Both controls are only drafts: they
// become effective when the configuration PUT receipt and the identity-matched
// reloaded configuration both confirm them.
import { computed, onUnmounted, ref, shallowRef, watch, type ShallowRef } from "vue";
import type { ConnectionState } from "../control/state/store";
import type { FetchLike } from "../control/api/client";
import { buildConfigPut, ConfigConflictError, putConfig, type ConfigDocument } from "../control/config-client";
import { CONTROL_URL } from "../transport/tauri-fetch";
import type { ResultSink, ResultTicket } from "./useOperationNotice";
import type { useConfiguration } from "./useConfiguration";

export const REQUEST_LIMIT_DEFAULT = 32, REQUEST_LIMIT_MIN = 1, REQUEST_LIMIT_MAX = 128;
export type RequestLimitConfig = Pick<ReturnType<typeof useConfiguration>, "available" | "currentDocument" | "reload" | "saveGate">;

const integer = (value: unknown, min: number, max: number): value is number => typeof value === "number" && Number.isSafeInteger(value) && value >= min && value <= max;
export function parseRequestLimit(raw: string): number | null {
  const text = raw.trim();
  if (!/^[0-9]{1,3}$/.test(text)) return null;
  const value = Number(text);
  return integer(value, REQUEST_LIMIT_MIN, REQUEST_LIMIT_MAX) ? value : null;
}
// GET always returns the effective value on a current Core; an absent field is
// the documented default. A present but unusable value is explicit, never 32.
function effectiveLimit(document: ConfigDocument | null): number | null {
  if (!document) return null;
  const limit = (document as unknown as { max_concurrent_requests?: unknown }).max_concurrent_requests;
  if (limit === undefined) return REQUEST_LIMIT_DEFAULT;
  return integer(limit, REQUEST_LIMIT_MIN, REQUEST_LIMIT_MAX) ? limit : null;
}
// An older Core omits the switch and behaves as off. The UI never invents a
// different saved value; it only shows the authoritative default.
function exclusiveValue(document: ConfigDocument | null): boolean {
  return document?.upstream_account_exclusive === true;
}
// Only provider-level concurrency limits bound how much of the global limit the
// providers can use. A provider without one is unbounded and never triggers the
// "may not be fully used" hint.
function providerConcurrencySum(document: ConfigDocument | null): number {
  if (!document) return 0;
  const providers = (document as unknown as { providers?: unknown }).providers;
  if (!Array.isArray(providers)) return 0;
  let sum = 0;
  for (const provider of providers) {
    const limits = provider && typeof provider === "object" ? (provider as { limits?: unknown }).limits : undefined;
    const concurrency = limits && typeof limits === "object" ? (limits as { concurrency?: unknown }).concurrency : undefined;
    if (integer(concurrency, 1, 1024)) sum += concurrency;
  }
  return sum;
}

export function useRequestLimit(state: ShallowRef<ConnectionState>, config: RequestLimitConfig, fetch: FetchLike, results?: ResultSink) {
  const input = ref(""), exclusive = ref(false), status = ref(""), statusError = ref(false), busy = shallowRef(false);
  const awaiting = shallowRef<{ revision: string; limit: number; exclusive: boolean; scope: string; ticket?: ResultTicket } | null>(null);
  let active = true, operation: AbortController | undefined;
  const scope = computed(() => state.value.phase === "connected" && !state.value.stale && state.value.snapshot ? `${state.value.generation}/${state.value.snapshot.server_epoch}/${state.value.snapshot.settings.config_path}` : "");
  const document = computed(() => config.currentDocument.value);
  const available = computed(() => config.available.value);
  const effective = computed(() => effectiveLimit(document.value));
  const effectiveExclusive = computed(() => exclusiveValue(document.value));
  const providerSum = computed(() => providerConcurrencySum(document.value));
  const saveGate = computed(() => document.value ? config.saveGate(document.value) : null);
  const hint = computed(() => !available.value ? "连接 Core 后可修改" : !document.value ? "配置尚未加载，暂时不能修改" : effective.value === null ? "配置里的请求上限无法识别，请检查 Core 配置" : saveGate.value && !saveGate.value.ok ? saveGate.value.reason : "");
  const parsed = computed(() => parseRequestLimit(input.value));
  const validation = computed(() => document.value && parsed.value === null ? "请输入 1–128 的整数" : "");
  const limitDirty = computed(() => {
    if (document.value === null || effective.value === null || parsed.value === null) return false;
    // A just-published value is pending confirmation, not an unsaved draft.
    if (awaiting.value && awaiting.value.limit === parsed.value && awaiting.value.scope === scope.value) return false;
    return parsed.value !== effective.value;
  });
  const exclusiveDirty = computed(() => {
    if (document.value === null) return false;
    if (awaiting.value && awaiting.value.exclusive === exclusive.value && awaiting.value.scope === scope.value) return false;
    return exclusive.value !== effectiveExclusive.value;
  });
  const dirty = computed(() => limitDirty.value || exclusiveDirty.value);
  const sumWarning = computed(() => limitDirty.value && providerSum.value > 0 && parsed.value !== null && parsed.value < providerSum.value
    ? `当前值比各提供商并发上限之和（${providerSum.value}）还小，提供商的并发上限可能用不满` : "");
  function setStatus(text: string, error = false) { status.value = text; statusError.value = error; }
  // Both controls follow the same authoritative document so a reload never
  // leaves one row on the old value while the other adopts the new one.
  function adoptInput() { const value = effective.value; input.value = value === null ? "" : String(value); exclusive.value = effectiveExclusive.value; }
  function setInput(value: string) { if (!busy.value) input.value = value; }
  function setExclusive(value: boolean) { if (!busy.value) exclusive.value = value; }
  function discard() { if (busy.value || awaiting.value) return; setStatus(""); adoptInput(); }
  // The receipt alone is not enough: the identity-matched configuration must
  // show the same revision and both values before the drafts become effective.
  function confirmPending(target: NonNullable<typeof awaiting.value>): boolean {
    if (scope.value !== target.scope || document.value?.revision !== target.revision || effective.value !== target.limit || effectiveExclusive.value !== target.exclusive) return false;
    awaiting.value = null;
    setStatus("请求设置已保存，立即生效");
    target.ticket?.success(status.value);
    return true;
  }

  // A new connection identity invalidates every in-flight response and draft.
  watch(scope, () => {
    const interrupted = busy.value;
    operation?.abort(); operation = undefined;
    busy.value = false; awaiting.value = null;
    setStatus(interrupted ? "连接已变化，保存结果未确认" : "", interrupted);
    adoptInput();
  }, { immediate: true, flush: "sync" });
  // Confirmation requires the same identity, the receipt revision and the
  // submitted values. Until then the previous effective values stay displayed.
  watch([() => document.value?.revision, effective, effectiveExclusive], () => {
    const target = awaiting.value;
    if (target) {
      if (confirmPending(target)) return;
      // Another publication replaced the values before confirmation: adopt them
      // and say so instead of waiting forever for the original receipt.
      if (scope.value === target.scope && document.value && document.value.revision !== target.revision) {
        awaiting.value = null;
        setStatus("配置已被其他地方修改，已刷新", true);
        target.ticket?.error(status.value);
        adoptInput();
      }
      return;
    }
    // A temporary loss of the authoritative document must not erase the
    // user's draft; only a real document (or a connection change) adopts.
    if (!document.value) { if (!statusError.value) setStatus(""); return; }
    if (!statusError.value) setStatus("");
    adoptInput();
  }, { flush: "sync" });

  async function save(): Promise<boolean> {
    const doc = document.value, target = scope.value, limit = parsed.value, wantExclusive = exclusive.value;
    if (busy.value || !available.value || !doc || !target || limit === null || (limit === effective.value && wantExclusive === effectiveExclusive.value)) return false;
    const gate = config.saveGate(doc);
    if (!gate.ok) { setStatus(gate.reason, true); results?.begin({ retainError: true })?.error(gate.reason); return false; }
    const ticket = results?.begin({ retainError: true }), mutation = new AbortController();
    busy.value = true; awaiting.value = null; operation = mutation; setStatus("");
    try {
      // The shared whole-document builder carries the field only when it is
      // already saved or this save changes it; an older Core never receives an
      // invented value from an unrelated request-limit edit.
      const draft: ConfigDocument = { ...doc, max_concurrent_requests: limit };
      if (doc.upstream_account_exclusive !== undefined || wantExclusive !== effectiveExclusive.value) draft.upstream_account_exclusive = wantExclusive;
      const receipt = await putConfig({ fetch, signal: mutation.signal, baseUrl: CONTROL_URL, token: "rust-owned" }, buildConfigPut(doc, draft));
      if (!active || mutation.signal.aborted || target !== scope.value) return false;
      const next = { revision: receipt.revision, limit, exclusive: wantExclusive, scope: target, ticket };
      awaiting.value = next;
      setStatus("已保存，等待 Core 确认…");
      confirmPending(next);
      const reloaded = await config.reload(ticket);
      if (!active || mutation.signal.aborted || target !== scope.value) return false;
      // The watcher may have confirmed or replaced this receipt already.
      if (awaiting.value === null) return true;
      if (!reloaded) {
        // The PUT was accepted. A newer snapshot-driven reload may have
        // superseded this read; keep waiting for the matching document rather
        // than claiming either success or failure.
        setStatus("已保存，正在等待 Core 确认…");
      }
      return true;
    } catch (error) {
      if (!active || mutation.signal.aborted || target !== scope.value) return false;
      if (error instanceof ConfigConflictError) {
        awaiting.value = null;
        const reloaded = await config.reload(ticket);
        if (!active || target !== scope.value) return false;
        setStatus(reloaded ? "配置已被其他地方修改，已刷新" : "配置已被其他地方修改；重新加载失败，请重新连接后重试", true);
        ticket?.error(status.value);
        return false;
      }
      setStatus("保存请求设置失败，请明确重试（不会自动重试）", true);
      ticket?.error(status.value);
      return false;
    } finally {
      if (active && operation === mutation) { operation = undefined; busy.value = false; }
    }
  }

  onUnmounted(() => { active = false; operation?.abort(); operation = undefined; awaiting.value = null; });
  return {
    input, exclusive, setInput, setExclusive, discard, busy, available, document, effective, effectiveExclusive, providerSum, validation, dirty, sumWarning, hint, status, statusError, save,
  };
}
export type RequestLimitController = ReturnType<typeof useRequestLimit>;
