import { computed, onMounted, onUnmounted, ref, shallowRef, watch, type Ref } from "vue";
import { AuthError, HttpError, type FetchLike } from "../control/api/client";
import { DecodeError } from "../control/api/decode";
import { readQuotaExpiring } from "../control/quota-expiring-client";
import { QUOTA_EXPIRING_WITHIN_HOURS, type QuotaExpiringWindow } from "../control/quota-expiring-types";
import { CONTROL_URL } from "../transport/tauri-fetch";

export const QUOTA_EXPIRING_POLL_MS = 5 * 60 * 1000;
export type QuotaExpiringPhase = "idle" | "loading" | "ready" | "stale" | "unsupported" | "error";

export interface QuotaExpiringFlow {
  windows: Readonly<Ref<QuotaExpiringWindow[]>>;
  phase: Readonly<Ref<QuotaExpiringPhase>>;
  loading: Readonly<Ref<boolean>>;
  error: Readonly<Ref<string>>;
  readAt: Readonly<Ref<number | null>>;
  refresh(): Promise<void>;
}

// The table is a display-only projection of Core's cached quota report. It
// never triggers a quota refresh; a 404 hides the whole block for an older
// Core or a disabled capability.
export function useQuotaExpiring(options: {
  fetch: FetchLike;
  active: Ref<boolean>;
  connected: Ref<boolean>;
  enabled: Ref<boolean>;
}): QuotaExpiringFlow {
  const windows = shallowRef<QuotaExpiringWindow[]>([]);
  const loading = ref(false);
  const unsupported = ref(false);
  const error = ref("");
  const readAt = ref<number | null>(null);
  let alive = true;
  let ticket = 0;
  let controller: AbortController | null = null;
  let timer: ReturnType<typeof setInterval> | undefined;

  const hidden = (): boolean => typeof document !== "undefined" && document.visibilityState === "hidden";
  const phase = computed<QuotaExpiringPhase>(() => {
    if (!options.enabled.value || !options.active.value) return "idle";
    if (unsupported.value) return "unsupported";
    if (!options.connected.value) return windows.value.length ? "stale" : "idle";
    if (loading.value && windows.value.length === 0) return "loading";
    if (error.value) return windows.value.length ? "stale" : "error";
    return windows.value.length ? "ready" : "idle";
  });

  function stopPoll(): void {
    if (timer !== undefined) clearInterval(timer);
    timer = undefined;
  }
  function startPoll(): void {
    stopPoll();
    if (!alive || !options.enabled.value || !options.active.value || !options.connected.value || unsupported.value || hidden()) return;
    timer = setInterval(() => { void load(); }, QUOTA_EXPIRING_POLL_MS);
  }
  function reset(): void {
    ticket++;
    controller?.abort();
    controller = null;
    windows.value = [];
    readAt.value = null;
    error.value = "";
    loading.value = false;
    stopPoll();
  }
  async function load(): Promise<void> {
    if (!alive || !options.enabled.value || !options.active.value || !options.connected.value || hidden() || loading.value || unsupported.value) return;
    const own = ++ticket;
    const next = new AbortController();
    controller = next;
    loading.value = true;
    error.value = "";
    try {
      const rows = await readQuotaExpiring({ baseUrl: CONTROL_URL, token: "", fetch: options.fetch, signal: next.signal }, QUOTA_EXPIRING_WITHIN_HOURS);
      if (!alive || own !== ticket || next.signal.aborted) return;
      windows.value = rows;
      readAt.value = Date.now();
    } catch (cause) {
      if (!alive || own !== ticket || next.signal.aborted) return;
      if (cause instanceof HttpError && cause.status === 404) {
        unsupported.value = true;
        windows.value = [];
        return;
      }
      error.value = cause instanceof AuthError ? "控制连接需要重新认证"
        : cause instanceof DecodeError ? "额度到期列表无法识别"
        : "额度到期列表暂时不可用";
    } finally {
      if (own === ticket) {
        loading.value = false;
        controller = null;
      }
    }
  }
  function visibility(): void {
    if (typeof document === "undefined") return;
    if (hidden()) {
      stopPoll();
      controller?.abort();
      return;
    }
    startPoll();
    if (options.enabled.value && options.active.value && options.connected.value) void load();
  }

  watch([() => options.enabled.value, () => options.active.value, () => options.connected.value], () => {
    if (!options.enabled.value || !options.active.value) reset();
    else if (options.connected.value) {
      startPoll();
      void load();
    }
  }, { flush: "post" });
  onMounted(() => {
    document.addEventListener("visibilitychange", visibility);
    if (options.enabled.value && options.active.value && options.connected.value) {
      startPoll();
      void load();
    }
  });
  onUnmounted(() => {
    alive = false;
    document.removeEventListener("visibilitychange", visibility);
    stopPoll();
    controller?.abort();
  });
  return { windows, phase, loading, error, readAt, refresh: load };
}
