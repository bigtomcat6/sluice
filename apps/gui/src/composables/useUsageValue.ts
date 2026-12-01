import { computed, onMounted, onUnmounted, ref, shallowRef, watch, type ComputedRef, type Ref, type ShallowRef } from "vue";
import { AuthError, HttpError, type FetchLike } from "../control/api/client";
import { DecodeError } from "../control/api/decode";
import type { Snapshot } from "../control/api/schema";
import { readUsageValue } from "../control/usage-value-client";
import type { UsageValueAccount } from "../control/usage-value-types";
import { CONTROL_URL } from "../transport/tauri-fetch";

// Estimates are retained-record reads. A visible USD tab refreshes them on the
// same cadence as the quota-value view, without ever issuing a quota POST.
export const USAGE_VALUE_POLL_MS = 5 * 60 * 1000;
export type UsageValuePhase = "idle" | "loading" | "ready" | "stale" | "unsupported" | "error";

function errorText(error: unknown): string {
  if (error instanceof AuthError) return "控制连接需要重新认证";
  if (error instanceof DecodeError) return "USD 估算响应无法识别";
  if (error instanceof HttpError) {
    if (error.status === 503) return "USD 估算暂时不可用";
    return "USD 估算读取失败";
  }
  return "USD 估算暂时不可用";
}

export interface UseUsageValueOptions {
  snapshot: Ref<Snapshot | null>;
  fetch: FetchLike;
  active: Ref<boolean>;
  connected: Ref<boolean>;
}

export interface UsageValueFlow {
  accounts: ShallowRef<UsageValueAccount[] | null>;
  phase: ComputedRef<UsageValuePhase>;
  loading: Ref<boolean>;
  unsupported: Ref<boolean>;
  error: Ref<string>;
  readAt: Ref<number | null>;
  refresh(): Promise<void>;
}

export function useUsageValue(options: UseUsageValueOptions): UsageValueFlow {
  const accounts = shallowRef<UsageValueAccount[] | null>(null);
  const loading = ref(false);
  const unsupported = ref(false);
  const error = ref("");
  const readAt = ref<number | null>(null);

  let alive = true;
  let ticket = 0;
  let abort: AbortController | null = null;
  let pollTimer: ReturnType<typeof setInterval> | undefined;

  const epoch = (): string => options.snapshot.value?.server_epoch ?? "";
  const hidden = (): boolean => typeof document !== "undefined" && document.visibilityState === "hidden";
  const phase = computed<UsageValuePhase>(() => {
    if (!options.active.value) return "idle";
    if (unsupported.value) return "unsupported";
    if (!options.connected.value) return accounts.value !== null ? "stale" : "idle";
    if (error.value) return accounts.value !== null ? "stale" : "error";
    if (loading.value && accounts.value === null) return "loading";
    if (accounts.value !== null) return "ready";
    return loading.value ? "loading" : "idle";
  });

  function abortRead(): void {
    ticket++;
    abort?.abort();
    abort = null;
    loading.value = false;
  }
  function stopPoll(): void {
    if (pollTimer !== undefined) clearInterval(pollTimer);
    pollTimer = undefined;
  }
  function startPoll(): void {
    stopPoll();
    if (!alive || !options.active.value || !options.connected.value || unsupported.value || hidden()) return;
    pollTimer = setInterval(() => { void load(); }, USAGE_VALUE_POLL_MS);
  }
  function visibility(): void {
    if (typeof document === "undefined") return;
    if (hidden()) {
      stopPoll();
      abortRead();
      return;
    }
    if (!alive || !options.active.value || !options.connected.value) return;
    startPoll();
    if (accounts.value === null && !loading.value) void load();
  }

  function current(own: number, requestEpoch: string): boolean {
    return alive && options.active.value && options.connected.value && !hidden() && own === ticket && requestEpoch === epoch();
  }

  async function load(): Promise<void> {
    if (!alive || !options.active.value || !options.connected.value || unsupported.value || loading.value || hidden()) return;
    const requestEpoch = epoch(), own = ++ticket;
    const controller = new AbortController();
    abort = controller;
    loading.value = true;
    error.value = "";
    try {
      const response = await readUsageValue({ baseUrl: CONTROL_URL, token: "", fetch: options.fetch, signal: controller.signal });
      if (!current(own, requestEpoch)) return;
      accounts.value = response.accounts.map(account => ({
        ...account,
        cumulative: { ...account.cumulative },
        last_30_days: { ...account.last_30_days },
      }));
      readAt.value = Date.now();
      unsupported.value = false;
    } catch (cause) {
      if (!current(own, requestEpoch)) return;
      if (cause instanceof HttpError && cause.status === 404) {
        unsupported.value = true;
        accounts.value = [];
        readAt.value = null;
        error.value = "";
        stopPoll();
      } else {
        error.value = errorText(cause);
      }
    } finally {
      if (own === ticket) {
        loading.value = false;
        abort = null;
      }
    }
  }

  async function refresh(): Promise<void> {
    if (!alive || !options.active.value || !options.connected.value) return;
    if (unsupported.value) {
      unsupported.value = false;
      startPoll();
    }
    await load();
  }

  watch([options.active, options.connected], ([active, connected], [wasActive, wasConnected]) => {
    if (!active || !connected) {
      stopPoll();
      abortRead();
      return;
    }
    startPoll();
    if (!wasActive || !wasConnected) void load();
  }, { flush: "sync" });
  watch(() => options.snapshot.value?.server_epoch ?? "", (next, previous) => {
    if (next === previous) return;
    stopPoll();
    abortRead();
    accounts.value = null;
    readAt.value = null;
    error.value = "";
    unsupported.value = false;
    if (options.active.value && options.connected.value) {
      startPoll();
      void load();
    }
  });

  onMounted(() => {
    alive = true;
    if (typeof document !== "undefined") document.addEventListener("visibilitychange", visibility);
    if (options.active.value && options.connected.value) {
      startPoll();
      void load();
    }
  });
  onUnmounted(() => {
    alive = false;
    stopPoll();
    abortRead();
    if (typeof document !== "undefined") document.removeEventListener("visibilitychange", visibility);
  });

  return { accounts, phase, loading, unsupported, error, readAt, refresh };
}
