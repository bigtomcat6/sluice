import { computed, onMounted, onUnmounted, ref, shallowRef, watch, type ComputedRef, type Ref, type ShallowRef } from "vue";
import { AuthError, HttpError, type FetchLike } from "../control/api/client";
import { DecodeError } from "../control/api/decode";
import type { Snapshot } from "../control/api/schema";
import { sanitize } from "../control/display";
import { readQuotaValue } from "../control/quota-value-client";
import type { QuotaValueChoice, QuotaValueResult } from "../control/quota-value-types";
import { CONTROL_URL } from "../transport/tauri-fetch";
import { hasListQuota } from "./useProviderQuota";

// The quota-value view is read-only. A five-minute poll keeps a visible view
// current without ever issuing the provider quota refresh POST.
export const QUOTA_VALUE_POLL_MS = 5 * 60 * 1000;
export type QuotaValueUnit = "money" | "tokens";
export type QuotaValuePhase = "idle" | "loading" | "ready" | "stale" | "empty" | "no_data" | "unsupported" | "error";

// Only the windows whose period a shipped reader proves are ranked. Unknown
// vendor window ids stay selectable after the recognized ones rather than being
// silently dropped, and the longest recognized window is the default.
const WINDOW_META: Record<string, { label: string; rank: number }> = {
  rolling: { label: "5 小时", rank: 0 },
  daily: { label: "每日", rank: 1 },
  weekly: { label: "每周", rank: 2 },
  monthly: { label: "每月", rank: 3 },
  "monthly-vibe": { label: "Vibe 月", rank: 3 },
  "monthly-studio": { label: "API 月", rank: 3 },
  free: { label: "免费额度", rank: -1 },
  plan: { label: "套餐额度", rank: -1 },
};
const UNKNOWN_WINDOW_RANK = -2;
const VENDOR_LABELS: Record<string, string> = {
  "opencode-go": "OpenCode Go",
  commandcode: "Command Code",
  clinepass: "ClinePass",
  opendesign: "OpenDesign",
  zro: "Zro",
  "amd-radeon-cloud": "AMD Radeon Cloud",
  mistral: "Mistral",
  deepseek: "DeepSeek",
};

export interface QuotaValueWindowOption {
  value: string;
  label: string;
  recognized: boolean;
  rank: number;
}
export interface QuotaValueAccountOption {
  provider: string;
  vendor: string;
  label: string;
  windows: QuotaValueWindowOption[];
}
export interface QuotaValueSelection {
  provider: string;
  window: string;
}

type ProviderName = { id: string; name?: string | null };
type CachedDetail = { detail: QuotaValueResult; readAt: number };

export function quotaValueVendorLabel(vendor: string): string {
  const key = vendor.trim();
  return sanitize(VENDOR_LABELS[key] ?? (key || "未知厂商"));
}

export function quotaValueWindowOption(window: string): QuotaValueWindowOption {
  const meta = WINDOW_META[window];
  return {
    value: window,
    label: meta?.label ?? (sanitize(window) || "未知窗口"),
    recognized: meta !== undefined && meta.rank >= 0,
    rank: meta?.rank ?? UNKNOWN_WINDOW_RANK,
  };
}

// Accounts and windows come only from the discovery response; the snapshot
// contributes display names, never additional selectable accounts.
export function quotaValueAccounts(
  choices: readonly QuotaValueChoice[],
  providers: readonly ProviderName[] | null | undefined,
): QuotaValueAccountOption[] {
  const grouped = new Map<string, { vendor: string; windows: QuotaValueWindowOption[]; seen: Set<string> }>();
  for (const choice of choices) {
    const account = grouped.get(choice.provider) ?? { vendor: choice.vendor, windows: [], seen: new Set<string>() };
    if (!account.vendor && choice.vendor) account.vendor = choice.vendor;
    if (!account.seen.has(choice.window)) {
      account.seen.add(choice.window);
      account.windows.push(quotaValueWindowOption(choice.window));
    }
    grouped.set(choice.provider, account);
  }
  return [...grouped].map(([provider, account]) => {
    const configured = providers?.find(item => item.id === provider)?.name?.trim();
    const name = sanitize(configured || provider);
    account.windows.sort((left, right) => left.rank - right.rank);
    return {
      provider,
      vendor: account.vendor,
      label: `${quotaValueVendorLabel(account.vendor)} · ${name}`,
      windows: account.windows,
    };
  });
}

// A recognized longest window wins; two monthly ids remain distinct and the
// discovery order breaks that tie. Only an account with no recognized window
// falls back to its first unknown window.
export function quotaValueDefaultWindow(account: QuotaValueAccountOption | null): string | null {
  if (!account || account.windows.length === 0) return null;
  const recognized = account.windows.filter(window => window.recognized);
  const pool = recognized.length ? recognized : account.windows;
  let selected = pool[0]!;
  for (const window of pool) if (window.rank > selected.rank) selected = window;
  return selected.value;
}

function selectionKey(epoch: string, selection: QuotaValueSelection): string {
  return `${epoch}\0${selection.provider}\0${selection.window}`;
}

function errorText(error: unknown, scope: "discovery" | "detail"): string {
  if (error instanceof AuthError) return "控制连接需要重新认证";
  if (error instanceof DecodeError) return "额度价值响应无法识别";
  if (error instanceof HttpError) {
    if (error.status === 404) return scope === "discovery" ? "更新 Core 后可用" : "额度窗口暂时不可用";
    if (error.status === 422) return "额度价值请求范围无效";
    if (error.status === 503) return "额度价值暂时不可用";
    return "额度价值读取失败";
  }
  return "额度价值暂时不可用";
}

export interface UseQuotaValueOptions {
  snapshot: Ref<Snapshot | null>;
  fetch: FetchLike;
  active: Ref<boolean>;
  connected: Ref<boolean>;
}

export interface QuotaValueFlow {
  choices: ShallowRef<QuotaValueChoice[]>;
  accounts: ComputedRef<QuotaValueAccountOption[]>;
  windows: ComputedRef<QuotaValueWindowOption[]>;
  selection: Ref<QuotaValueSelection | null>;
  unit: Ref<QuotaValueUnit>;
  detail: ShallowRef<QuotaValueResult | null>;
  phase: ComputedRef<QuotaValuePhase>;
  loading: ComputedRef<boolean>;
  discovering: Ref<boolean>;
  detailLoading: Ref<boolean>;
  unsupported: Ref<boolean>;
  error: Ref<string>;
  asOf: ComputedRef<number | null>;
  readAt: Ref<number | null>;
  trial: Ref<boolean>;
  confirmedSupport: ComputedRef<boolean>;
  selectAccount(provider: string): void;
  selectWindow(window: string): void;
  setUnit(unit: QuotaValueUnit): void;
  refresh(): Promise<void>;
}

export function useQuotaValue(options: UseQuotaValueOptions): QuotaValueFlow {
  const choices = shallowRef<QuotaValueChoice[]>([]);
  const accounts = computed(() => quotaValueAccounts(choices.value, options.snapshot.value?.providers));
  const selection = ref<QuotaValueSelection | null>(null);
  const windows = computed(() => accounts.value.find(account => account.provider === selection.value?.provider)?.windows ?? []);
  const unit = ref<QuotaValueUnit>("money");
  const detail = shallowRef<QuotaValueResult | null>(null);
  const discovering = ref(false);
  const detailLoading = ref(false);
  const unsupported = ref(false);
  const discoveryLoaded = ref(false);
  const error = ref("");
  const readAt = ref<number | null>(null);
  const trial = ref(false);

  let alive = true;
  let discoveryTicket = 0, detailTicket = 0;
  let discoveryAbort: AbortController | null = null, detailAbort: AbortController | null = null;
  let pollTimer: ReturnType<typeof setInterval> | undefined;
  let notFoundHold = false;
  const cache = new Map<string, CachedDetail>();

  const epoch = (): string => options.snapshot.value?.server_epoch ?? "";
  const hidden = (): boolean => typeof document !== "undefined" && document.visibilityState === "hidden";
  const cacheKey = (value: QuotaValueSelection): string => selectionKey(epoch(), value);
  const sameSelection = (left: QuotaValueSelection | null, right: QuotaValueSelection | null): boolean =>
    left !== null && right !== null && left.provider === right.provider && left.window === right.window;

  const confirmedSupport = computed(() => (options.snapshot.value?.providers ?? []).some(provider => hasListQuota(provider.base_url ?? "")));
  const asOf = computed(() => {
    const value = detail.value?.as_of_ms;
    return value !== undefined && Number.isSafeInteger(value) && value > 0 ? value : null;
  });
  const loading = computed(() => discovering.value || detailLoading.value);
  const phase = computed<QuotaValuePhase>(() => {
    if (!options.active.value) return "idle";
    if (unsupported.value) return "unsupported";
    if (!options.connected.value) return detail.value ? "stale" : "idle";
    if (error.value) return detail.value ? "stale" : "error";
    if (loading.value && !detail.value) return "loading";
    if (discoveryLoaded.value && accounts.value.length === 0) return confirmedSupport.value ? "no_data" : "empty";
    if (detail.value) {
      if (detail.value.cycles.length === 0 && detail.value.current === null) return "no_data";
      return "ready";
    }
    if (loading.value) return "loading";
    return "idle";
  });

  // The unit selection never creates a second read; it only projects the same
  // result in tokens. A cached detail keeps its identity tag through a visible
  // account/window change while the new read is in flight.
  function rememberDetail(value: QuotaValueResult, at: number): void {
    const selected = selection.value;
    if (!selected || value.provider !== selected.provider || value.window !== selected.window) return;
    detail.value = value;
    readAt.value = at;
    cache.set(cacheKey(selected), { detail: value, readAt: at });
  }

  function setSelection(next: QuotaValueSelection | null): void {
    if (sameSelection(selection.value, next)) {
      if (!next) { detail.value = null; readAt.value = null; }
      return;
    }
    abortDetail();
    selection.value = next;
    error.value = "";
    if (!next) {
      detail.value = null;
      readAt.value = null;
      return;
    }
    const cached = cache.get(cacheKey(next));
    detail.value = cached?.detail ?? null;
    readAt.value = cached?.readAt ?? null;
  }

  function selectDefault(account: QuotaValueAccountOption | null, previous: QuotaValueSelection | null): QuotaValueSelection | null {
    if (!account) return null;
    const requested = previous?.provider === account.provider && account.windows.some(window => window.value === previous.window)
      ? previous.window
      : quotaValueDefaultWindow(account);
    return requested === null ? null : { provider: account.provider, window: requested };
  }

  function applyChoices(next: readonly QuotaValueChoice[]): void {
    choices.value = next.map(choice => ({ ...choice }));
    const grouped = quotaValueAccounts(choices.value, options.snapshot.value?.providers);
    let account = selection.value ? grouped.find(item => item.provider === selection.value!.provider) ?? null : null;
    if (!account) account = grouped[0] ?? null;
    setSelection(selectDefault(account, selection.value));
  }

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

  function stopPoll(): void {
    if (pollTimer !== undefined) clearInterval(pollTimer);
    pollTimer = undefined;
  }
  function startPoll(): void {
    stopPoll();
    if (!alive || !options.active.value || !options.connected.value || unsupported.value || hidden()) return;
    pollTimer = setInterval(() => { void refreshAll(true); }, QUOTA_VALUE_POLL_MS);
  }
  function visibility(): void {
    if (typeof document === "undefined") return;
    if (hidden()) {
      stopPoll();
      abortReads();
      return;
    }
    if (!alive || !options.active.value || !options.connected.value) return;
    startPoll();
    if (!detail.value && !loading.value) void refreshAll(false);
  }

  function resetUnsupported(): void {
    abortDetail();
    unsupported.value = true;
    discoveryLoaded.value = true;
    choices.value = [];
    selection.value = null;
    detail.value = null;
    readAt.value = null;
    trial.value = false;
    error.value = "";
    notFoundHold = false;
    cache.clear();
    stopPoll();
  }

  function discoveryCurrent(own: number, requestEpoch: string): boolean {
    return alive && options.active.value && options.connected.value && !hidden() && own === discoveryTicket && requestEpoch === epoch();
  }
  function detailCurrent(own: number, requested: QuotaValueSelection, requestEpoch: string): boolean {
    return alive && options.active.value && options.connected.value && !hidden() && own === detailTicket &&
      requestEpoch === epoch() && sameSelection(selection.value, requested);
  }

  async function loadDiscovery(): Promise<boolean> {
    if (!alive || !options.active.value || !options.connected.value || hidden() || discovering.value || unsupported.value) return false;
    const requestEpoch = epoch(), own = ++discoveryTicket;
    const controller = new AbortController();
    discoveryAbort = controller;
    discovering.value = true;
    error.value = "";
    try {
      const response = await readQuotaValue({ baseUrl: CONTROL_URL, token: "", fetch: options.fetch, signal: controller.signal });
      if (!discoveryCurrent(own, requestEpoch)) return false;
      discoveryLoaded.value = true;
      trial.value = response.trial === true;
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

  // A detail 404 means this exact window has no current sequence. Rediscovery
  // runs once per refresh; if the choice vanished it may select and read a
  // fresh account, otherwise it reports the window. The hold only debounces
  // retries inside this refresh; the next timer tick reads fresh, which lets a
  // credential rotation recover instead of inheriting the old 404 forever.
  async function rediscoverAfterDetailNotFound(requested: QuotaValueSelection, ticket: number): Promise<void> {
    const loaded = await loadDiscovery();
    if (!loaded || !alive || !options.active.value || !options.connected.value) return;
    const current = selection.value;
    if (!current) return;
    if (!sameSelection(current, requested)) {
      await loadDetail(false);
      return;
    }
    // A newer selection/read took over while rediscovery was in flight; its
    // result owns the error state.
    if (detailTicket !== ticket) return;
    error.value = "额度窗口暂时不可用";
  }

  async function loadDetail(auto: boolean): Promise<void> {
    if (!alive || !options.active.value || !options.connected.value || hidden() || unsupported.value || detailLoading.value) return;
    const requested = selection.value;
    if (!requested || (auto && notFoundHold)) return;
    const requestEpoch = epoch(), own = ++detailTicket;
    const controller = new AbortController();
    detailAbort = controller;
    detailLoading.value = true;
    error.value = "";
    let rediscover = false;
    try {
      const response = await readQuotaValue({
        baseUrl: CONTROL_URL, token: "", fetch: options.fetch, signal: controller.signal,
      }, { provider: requested.provider, window: requested.window });
      if (!detailCurrent(own, requested, requestEpoch) || !response.detail) return;
      rememberDetail(response.detail, Date.now());
      trial.value = response.trial === true || response.detail.trial === true;
      notFoundHold = false;
    } catch (cause) {
      if (!detailCurrent(own, requested, requestEpoch)) return;
      if (cause instanceof HttpError && cause.status === 404 && !notFoundHold) {
        notFoundHold = true;
        // An in-flight discovery cannot report this detail ticket's failure.
        rediscover = !discovering.value;
      }
      if (!rediscover) error.value = errorText(cause, "detail");
    } finally {
      if (own === detailTicket) {
        detailLoading.value = false;
        detailAbort = null;
      }
    }
    if (rediscover) await rediscoverAfterDetailNotFound(requested, own);
  }

  async function refreshAll(auto: boolean): Promise<void> {
    if (!alive || !options.active.value || !options.connected.value || unsupported.value || loading.value) return;
    if (auto && hidden()) return;
    // Each refresh owns one rediscovery budget: a detail 404 must not stop the
    // next five-minute tick from reading fresh after a credential rotation.
    notFoundHold = false;
    const loaded = await loadDiscovery();
    if (!loaded || !alive || !options.active.value || !options.connected.value) return;
    if (!selection.value) return;
    await loadDetail(auto);
  }

  function selectAccount(provider: string): void {
    const account = accounts.value.find(item => item.provider === provider) ?? null;
    if (!account) return;
    const next = selectDefault(account, null);
    if (!next) return;
    notFoundHold = false;
    setSelection(next);
    if (options.active.value && options.connected.value) void loadDetail(false);
  }

  function selectWindow(window: string): void {
    const account = accounts.value.find(item => item.provider === selection.value?.provider);
    if (!account || !account.windows.some(item => item.value === window)) return;
    if (selection.value?.window === window) return;
    notFoundHold = false;
    setSelection({ provider: account.provider, window });
    if (options.active.value && options.connected.value) void loadDetail(false);
  }

  function setUnit(next: QuotaValueUnit): void {
    if (next === "money" || next === "tokens") unit.value = next;
  }

  async function refresh(): Promise<void> {
    if (!alive || !options.active.value || !options.connected.value) return;
    notFoundHold = false;
    error.value = "";
    if (unsupported.value) {
      unsupported.value = false;
      startPoll();
    }
    await refreshAll(false);
  }

  watch([options.active, options.connected], ([active, connected], [wasActive, wasConnected]) => {
    if (!active || !connected) {
      stopPoll();
      abortReads();
      return;
    }
    startPoll();
    if (!wasActive || !wasConnected) void refreshAll(false);
  }, { flush: "sync" });
  watch(unsupported, value => {
    if (value) stopPoll();
    else if (options.active.value && options.connected.value) startPoll();
  });
  watch(() => options.snapshot.value?.server_epoch ?? "", (next, previous) => {
    if (next === previous) return;
    abortReads();
    stopPoll();
    cache.clear();
    choices.value = [];
    selection.value = null;
    detail.value = null;
    readAt.value = null;
    error.value = "";
    unsupported.value = false;
    discoveryLoaded.value = false;
    trial.value = false;
    notFoundHold = false;
    if (options.active.value && options.connected.value) {
      startPoll();
      void refreshAll(false);
    }
  });

  onMounted(() => {
    alive = true;
    if (typeof document !== "undefined") document.addEventListener("visibilitychange", visibility);
    if (options.active.value && options.connected.value) {
      startPoll();
      void refreshAll(false);
    }
  });
  onUnmounted(() => {
    alive = false;
    stopPoll();
    abortReads();
    if (typeof document !== "undefined") document.removeEventListener("visibilitychange", visibility);
  });

  return {
    choices, accounts, windows, selection, unit, detail, phase, loading, discovering, detailLoading,
    unsupported, error, asOf, readAt, trial, confirmedSupport,
    selectAccount, selectWindow, setUnit, refresh,
  };
}
