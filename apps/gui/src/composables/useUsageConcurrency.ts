import {
  computed, onMounted, onUnmounted, ref, shallowRef, watch, type ComputedRef, type Ref, type ShallowRef,
} from "vue";
import { AuthError, HttpError, type FetchLike } from "../control/api/client";
import { DecodeError } from "../control/api/decode";
import { sanitize } from "../control/display";
import type { Snapshot } from "../control/api/schema";
import { usageProviderName } from "../control/usage-display";
import { CONTROL_URL } from "../transport/tauri-fetch";
import { readUsageConcurrency } from "../control/concurrency-client";
import type { UsageConcurrencyChoice, UsageConcurrencyDetail } from "../control/concurrency-types";
import { usageConcurrencyDayStart, usageConcurrencyDayStartWire } from "../components/usage/usage-concurrency-format";
import { quotaValueVendorLabel } from "./useQuotaValue";

export type UsageConcurrencyPhase = "idle" | "loading" | "ready" | "stale" | "empty" | "unsupported" | "error";

export interface UsageConcurrencyAccountOption {
  provider: string;
  label: string;
}

export interface UseUsageConcurrencyOptions {
  snapshot: Ref<Snapshot | null>;
  fetch: FetchLike;
  active: Ref<boolean>;
  connected: Ref<boolean>;
  timeZone: Ref<string>;
}

type CachedDetail = { detail: UsageConcurrencyDetail; readAt: number };

function selectionKey(epoch: string, provider: string, dayStart: number, timeZone: string, connectionVersion: number): string {
  return `${epoch}\0${provider}\0${dayStart}\0${timeZone}\0${connectionVersion}`;
}

export interface UsageConcurrencyFlow {
  choices: ShallowRef<UsageConcurrencyChoice[]>;
  accounts: ComputedRef<UsageConcurrencyAccountOption[]>;
  selection: Ref<string | null>;
  detail: ShallowRef<UsageConcurrencyDetail | null>;
  phase: ComputedRef<UsageConcurrencyPhase>;
  loading: ComputedRef<boolean>;
  discovering: Ref<boolean>;
  detailLoading: Ref<boolean>;
  unsupported: Ref<boolean>;
  error: Ref<string>;
  asOf: ComputedRef<number | null>;
  readAt: Ref<number | null>;
  selectAccount(provider: string): void;
  refresh(): Promise<void>;
}

// Accounts and display names come only from the discovery response plus the
// snapshot's configured name, matching the quota-value account selector.
export function usageConcurrencyAccounts(
  choices: readonly UsageConcurrencyChoice[],
  providers: readonly { id: string; name: string }[] | null | undefined,
): UsageConcurrencyAccountOption[] {
  return choices.map(choice => ({
    provider: choice.provider,
    label: `${quotaValueVendorLabel(choice.vendor)} · ${sanitize(usageProviderName(providers ?? undefined, choice.provider))}`,
  }));
}

function errorText(error: unknown, scope: "discovery" | "detail"): string {
  if (error instanceof AuthError) return "控制连接需要重新认证";
  if (error instanceof DecodeError) return "并行速度响应无法识别";
  if (error instanceof HttpError) {
    if (error.status === 404) return scope === "discovery" ? "更新 Core 后可用" : "并行速度暂时不可用";
    if (error.status === 422) return "并行速度请求范围无效";
    if (error.status === 503) return "并行速度暂时不可用";
    return "并行速度读取失败";
  }
  return "并行速度暂时不可用";
}

export function useUsageConcurrency(options: UseUsageConcurrencyOptions): UsageConcurrencyFlow {
  const choices = shallowRef<UsageConcurrencyChoice[]>([]);
  const accounts = computed(() => usageConcurrencyAccounts(choices.value, options.snapshot.value?.providers));
  const selection = ref<string | null>(null);
  const detail = shallowRef<UsageConcurrencyDetail | null>(null);
  const discovering = ref(false);
  const detailLoading = ref(false);
  const unsupported = ref(false);
  const discoveryLoaded = ref(false);
  const error = ref("");
  const readAt = ref<number | null>(null);

  let alive = true;
  let discoveryTicket = 0, detailTicket = 0;
  let discoveryAbort: AbortController | null = null, detailAbort: AbortController | null = null;
  let connectionVersion = 0;
  let refreshPending = false;
  let settledRefreshDiscovery: number | null = null;
  let settledDetail: { ticket: number; key: string } | null = null;
  const remembered = new Map<string, CachedDetail>();

  const epoch = (): string => options.snapshot.value?.server_epoch ?? "";
  const cacheContext = (provider: string): { key: string; dayStart: number } => {
    const dayStart = usageConcurrencyDayStart(Date.now(), options.timeZone.value);
    return { key: selectionKey(epoch(), provider, dayStart, options.timeZone.value, connectionVersion), dayStart };
  };
  const loading = computed(() => discovering.value || detailLoading.value);
  const asOf = computed(() => {
    const value = detail.value?.as_of_ms;
    return value !== undefined && Number.isSafeInteger(value) && value > 0 ? value : null;
  });
  const phase = computed<UsageConcurrencyPhase>(() => {
    if (!options.active.value) return "idle";
    if (unsupported.value) return "unsupported";
    if (!options.connected.value) return detail.value ? "stale" : "idle";
    if (error.value) return detail.value ? "stale" : "error";
    if (loading.value && !detail.value) return "loading";
    if (discoveryLoaded.value && accounts.value.length === 0) return "empty";
    if (detail.value) return "ready";
    if (loading.value) return "loading";
    return "idle";
  });

  function abortDiscovery(): void {
    discoveryTicket++;
    discoveryAbort?.abort();
    discoveryAbort = null;
    discovering.value = false;
  }
  function abortDetail(): void {
    detailTicket++;
    detailAbort?.abort();
    detailAbort = null;
    detailLoading.value = false;
  }
  function abortReads(): void {
    abortDiscovery();
    abortDetail();
  }

  function resetUnsupported(): void {
    abortReads();
    refreshPending = false;
    unsupported.value = true;
    discoveryLoaded.value = true;
    choices.value = [];
    selection.value = null;
    detail.value = null;
    readAt.value = null;
    error.value = "";
    remembered.clear();
  }

  function applyChoices(next: readonly UsageConcurrencyChoice[]): void {
    choices.value = next.map(choice => ({ ...choice }));
    const available = choices.value.map(choice => choice.provider);
    const requested = selection.value !== null && available.includes(selection.value) ? selection.value : available[0] ?? null;
    if (requested !== selection.value) {
      // A refresh can drop the selected account while its old detail is still
      // in flight. Invalidate it before the new selection so the new account's
      // read is not blocked by detailLoading from the old request.
      abortDetail();
      selection.value = requested;
      error.value = "";
      const cached = requested === null ? undefined : remembered.get(cacheContext(requested).key);
      detail.value = cached?.detail ?? null;
      readAt.value = cached?.readAt ?? null;
    }
    if (requested === null) {
      detail.value = null;
      readAt.value = null;
    }
  }

  function discoveryCurrent(own: number, requestEpoch: string): boolean {
    return alive && options.active.value && options.connected.value && own === discoveryTicket && requestEpoch === epoch();
  }
  function detailCurrent(own: number, provider: string, requestEpoch: string): boolean {
    return alive && options.active.value && options.connected.value && own === detailTicket &&
      requestEpoch === epoch() && selection.value === provider;
  }

  async function loadDiscovery(): Promise<boolean> {
    if (!alive || !options.active.value || !options.connected.value || discovering.value || unsupported.value) return false;
    const requestEpoch = epoch(), own = ++discoveryTicket;
    const controller = new AbortController();
    discoveryAbort = controller;
    discovering.value = true;
    error.value = "";
    try {
      const response = await readUsageConcurrency({ baseUrl: CONTROL_URL, token: "", fetch: options.fetch, signal: controller.signal });
      if (!discoveryCurrent(own, requestEpoch)) return false;
      discoveryLoaded.value = true;
      unsupported.value = false;
      applyChoices(response.choices);
      return true;
    } catch (cause) {
      if (!discoveryCurrent(own, requestEpoch)) return false;
      if (cause instanceof HttpError && cause.status === 404) resetUnsupported();
      else error.value = errorText(cause, "discovery");
      return false;
    } finally {
      if (own === discoveryTicket) {
        discovering.value = false;
        discoveryAbort = null;
      }
    }
  }

  async function loadDetail(force = false): Promise<void> {
    if (!alive || !options.active.value || !options.connected.value || unsupported.value || detailLoading.value) return;
    const provider = selection.value;
    if (!provider) return;
    const context = cacheContext(provider);
    const cached = remembered.get(context.key);
    if (!force && cached) {
      detail.value = cached.detail;
      readAt.value = cached.readAt;
      error.value = "";
      return;
    }
    const requestEpoch = epoch(), own = ++detailTicket;
    const controller = new AbortController();
    detailAbort = controller;
    detailLoading.value = true;
    error.value = "";
    try {
      const response = await readUsageConcurrency({
        baseUrl: CONTROL_URL, token: "", fetch: options.fetch, signal: controller.signal,
      }, { provider, day_start: usageConcurrencyDayStartWire(context.dayStart) });
      if (!detailCurrent(own, provider, requestEpoch) || !response.detail) return;
      detail.value = response.detail;
      readAt.value = Date.now();
      remembered.set(context.key, { detail: response.detail, readAt: Date.now() });
    } catch (cause) {
      if (!detailCurrent(own, provider, requestEpoch)) return;
      error.value = errorText(cause, "detail");
    } finally {
      if (own === detailTicket) {
        detailLoading.value = false;
        detailAbort = null;
        if (detailCurrent(own, provider, requestEpoch)) {
          settledDetail = { ticket: own, key: context.key };
          // Discovery must have reconciled the selection before detail can
          // consume the refresh. Leaving invalidates both request tickets.
          if (refreshPending && settledRefreshDiscovery === discoveryTicket &&
            context.key === cacheContext(provider).key) refreshPending = false;
        }
      }
    }
  }

  // A first visit, an explicit refresh, or a re-entry after the account, day or
  // connection context changed reads discovery and the selected detail.
  // Re-entering the view with the same valid cache only restores the pair.
  async function refreshAll(force: boolean): Promise<void> {
    if (!alive || !options.active.value || !options.connected.value || unsupported.value) return;
    const reload = force || refreshPending;
    if (reload) {
      // A refresh abandons both the pending detail and any discovery that was
      // already running, then reads the pair again.
      abortDetail();
      abortDiscovery();
    } else if (loading.value) {
      return;
    }
    const provider = selection.value;
    if (!reload && provider !== null && choices.value.length && remembered.has(cacheContext(provider).key)) {
      const cached = remembered.get(cacheContext(provider).key)!;
      detail.value = cached.detail;
      readAt.value = cached.readAt;
      return;
    }
    error.value = "";
    const requestEpoch = epoch();
    const discovery = loadDiscovery();
    const own = discoveryTicket;
    const loaded = await discovery;
    if (!discoveryCurrent(own, requestEpoch)) return;
    if (refreshPending) settledRefreshDiscovery = own;
    const selected = selection.value;
    if (!loaded || selected === null) {
      // No detail follows empty or failed discovery, but an account switch
      // may already have started one while discovery was pending.
      if (!detailLoading.value) refreshPending = false;
      return;
    }
    // Switching accounts while discovery runs starts a fresh detail read for
    // that account. Reuse it if settled; loadDetail deduplicates in-flight reads.
    if (reload && settledDetail?.ticket === detailTicket && settledDetail.key === cacheContext(selected).key) {
      refreshPending = false;
      return;
    }
    await loadDetail(reload);
  }

  function selectAccount(provider: string): void {
    if (!accounts.value.some(account => account.provider === provider)) return;
    if (selection.value === provider) return;
    abortDetail();
    selection.value = provider;
    error.value = "";
    const cached = remembered.get(cacheContext(provider).key);
    detail.value = cached?.detail ?? null;
    readAt.value = cached?.readAt ?? null;
    // The account context changed, so this is a fresh read even if this
    // account was viewed earlier in the same day.
    if (options.active.value && options.connected.value) void loadDetail(true);
  }

  async function refresh(): Promise<void> {
    if (!alive || !options.active.value || !options.connected.value) return;
    if (unsupported.value) unsupported.value = false;
    refreshPending = true;
    await refreshAll(true);
  }

  watch([options.active, options.connected], ([active, connected], [wasActive, wasConnected]) => {
    if (!connected) {
      if (wasConnected) connectionVersion++;
      abortReads();
      return;
    }
    if (!active) {
      abortReads();
      return;
    }
    if (!wasActive || !wasConnected) void refreshAll(!wasConnected);
  }, { flush: "sync" });

  watch(() => options.snapshot.value?.server_epoch ?? "", (next, previous) => {
    if (next === previous) return;
    abortReads();
    remembered.clear();
    choices.value = [];
    selection.value = null;
    detail.value = null;
    readAt.value = null;
    error.value = "";
    unsupported.value = false;
    discoveryLoaded.value = false;
    if (options.active.value && options.connected.value) void refreshAll(false);
  });

  watch(options.timeZone, () => {
    if (!options.active.value || !options.connected.value || !selection.value) return;
    abortDetail();
    void loadDetail(true);
  });

  watch(selection, (next, previous) => {
    // A re-entry can restore the selection synchronously before the first
    // detail request sees it. Keep the previous view current until the next
    // context is actually resolved, then replace it through the cache.
    if (next === null) return;
    const cached = remembered.get(cacheContext(next).key);
    if (cached) {
      detail.value = cached.detail;
      readAt.value = cached.readAt;
      error.value = "";
      return;
    }
    if (previous !== null) {
      detail.value = null;
      readAt.value = null;
    }
  }, { flush: "sync" });

  onMounted(() => {
    alive = true;
    if (options.active.value && options.connected.value) void refreshAll(false);
  });
  onUnmounted(() => {
    alive = false;
    abortReads();
  });

  return {
    choices, accounts, selection, detail, phase, loading, discovering, detailLoading,
    unsupported, error, asOf, readAt, selectAccount, refresh,
  };
}
