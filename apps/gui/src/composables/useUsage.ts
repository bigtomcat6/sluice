import { computed, onMounted, onUnmounted, ref, shallowRef, watch, type ComputedRef, type Ref, type ShallowRef } from "vue";
import { AuthError, HttpError, type FetchLike } from "../control/api/client";
import { DecodeError } from "../control/api/decode";
import type { Snapshot } from "../control/api/schema";
import { readHistoryDetail, type HistoryDetail } from "../control/history-client";
import { localUsageTimezone, queryUsageRequests, readUsageSummary } from "../control/usage-client";
import { decodeUsageQuery } from "../control/usage-decode";
import { usageWithinDetail } from "../control/usage-display";
import { CONTROL_URL } from "../transport/tauri-fetch";
import { useUsageCache, type UsageCacheFlow } from "./useUsageCache";
import type {
  UsageBucketSize,
  UsageExportScope,
  UsagePhase,
  UsageQuery,
  UsageRequestPage,
  UsageRequestRow,
  UsageSelector,
  UsageSummary,
  UsageTimeSelection,
} from "../control/usage-types";

export const MAX_USAGE_ROWS = 500;
const SUMMARY_INTERVAL_MS = 30_000;
const FILTER_DEBOUNCE_MS = 250;
const PAGE_LIMIT = 50;
// Keep a small set of settled summary + first-page views per Core epoch so
// switching filters back does not blank the page. The day cache's cache_key is
// shared by different filters, so only the full filter query identifies a view.
const VIEW_CACHE_LIMIT = 8;
const VIEW_STALE_MS = 30_000;

interface CachedFirstPage {
  rows: UsageRequestRow[];
  resolvedQuery: UsageQuery;
  queryIdentity: string;
  nextCursor: string | null;
  readStarted: string;
  readFinished: string;
}

interface CachedView {
  key: string;
  epoch: string;
  summary: UsageSummary;
  summaryQuery: UsageQuery;
  summaryIdentity: string;
  firstPage: CachedFirstPage;
  storedAt: number;
}

// An unsettled filter still needs both reads; the preserved view is not its result.
interface PendingLoad {
  epoch: string;
  generation: number;
  key: string;
}

interface StagedSummary {
  value: UsageSummary;
  epoch: string;
  generation: number;
}

type ReadStatus = "idle" | "loading" | "ready" | "stale" | "error" | "unsupported" | "auth_error";

export interface UsageFlow {
  filters: Ref<UsageQuery>;
  cache: UsageCacheFlow;
  summary: ShallowRef<UsageSummary | null>;
  rows: ShallowRef<UsageRequestRow[]>;
  detail: ShallowRef<HistoryDetail | null>;
  detailError: Ref<string>;
  detailId: Ref<string | null>;
  // Page-owned view state lives with the flow so it survives leaving the page.
  bucketAuto: Ref<boolean>;
  drillOrigin: ShallowRef<{ time: UsageTimeSelection; bucket: UsageBucketSize } | null>;
  summaryResolvedQuery: ShallowRef<UsageQuery | null>;
  summaryQueryIdentity: Ref<string | null>;
  listResolvedQuery: ShallowRef<UsageQuery | null>;
  listQueryIdentity: Ref<string | null>;
  nextCursor: Ref<string | null>;
  listReadStarted: Ref<string | null>;
  listReadFinished: Ref<string | null>;
  phase: Ref<UsagePhase>;
  summaryLoading: ComputedRef<boolean>;
  // False while the visible view is unconfirmed or belongs to the previous filter.
  viewCurrent: Ref<boolean>;
  error: Ref<string>;
  hasMore: ComputedRef<boolean>;
  refresh(): Promise<void>;
  loadNext(): Promise<void>;
  openDetail(id: string): Promise<void>;
  closeDetail(): void;
  setFilters(query: UsageQuery, immediate?: boolean): void;
  captureExportScope(): UsageExportScope | null;
  confirmCacheTimezone(): Promise<void>;
  retryCache(): Promise<void>;
}

export function initialUsageQuery(): UsageQuery {
  return {
    time: { kind: "today", timezone: localUsageTimezone() },
    endpoint: { mode: "all" },
    provider: { mode: "all" },
    model: { mode: "all" },
    bucket: "hour",
    sort: "tokens",
  };
}

function cloneSelector(value: UsageSelector): UsageSelector {
  return {
    mode: value.mode,
    ...(value.key === undefined ? {} : { key: value.key }),
    ...(value.excluded === undefined ? {} : { excluded: [...value.excluded] }),
  };
}

function cloneQuery(value: UsageQuery): UsageQuery {
  const query: UsageQuery = {
    time: {
      kind: value.time.kind,
      timezone: value.time.timezone,
      ...(value.time.from === undefined ? {} : { from: value.time.from }),
      ...(value.time.to === undefined ? {} : { to: value.time.to }),
    },
    endpoint: cloneSelector(value.endpoint),
    provider: cloneSelector(value.provider),
    model: cloneSelector(value.model),
    bucket: value.bucket,
    sort: value.sort,
  };
  if (value.status !== undefined) query.status = value.status;
  if (value.error_code !== undefined) query.error_code = value.error_code;
  if (value.session_hash !== undefined) query.session_hash = value.session_hash;
  return query;
}

const queryKey = (value: UsageQuery): string => JSON.stringify(cloneQuery(value));

function hidden(): boolean {
  return typeof document !== "undefined" && document.hidden;
}

function isAbort(error: unknown): boolean {
  return typeof error === "object" && error !== null && (error as { name?: unknown }).name === "AbortError";
}

function readMessage(error: unknown): string {
  if (error instanceof HttpError && error.status === 409) return "用量游标已失效，请刷新";
  if (error instanceof HttpError && error.status === 400) return "用量筛选无效";
  if (error instanceof HttpError && error.status === 413) return "用量查询请求过大";
  if (error instanceof HttpError && error.status === 503) return "用量读取暂不可用";
  if (error instanceof DecodeError) return "用量响应与 Core 契约不一致";
  return "用量暂不可用";
}

export function useUsage(snapshot: Ref<Snapshot | null>, active: Ref<boolean>, fetch: FetchLike): UsageFlow {
  const filters = ref<UsageQuery>(initialUsageQuery());
  const summary = shallowRef<UsageSummary | null>(null);
  const rows = shallowRef<UsageRequestRow[]>([]);
  const detail = shallowRef<HistoryDetail | null>(null);
  const detailError = ref("");
  const detailId = ref<string | null>(null);
  const bucketAuto = ref(true);
  const drillOrigin = shallowRef<{ time: UsageTimeSelection; bucket: UsageBucketSize } | null>(null);
  const summaryResolvedQuery = shallowRef<UsageQuery | null>(null);
  const summaryQueryIdentity = ref<string | null>(null);
  const listResolvedQuery = shallowRef<UsageQuery | null>(null);
  const listQueryIdentity = ref<string | null>(null);
  const nextCursor = ref<string | null>(null);
  const listReadStarted = ref<string | null>(null);
  const listReadFinished = ref<string | null>(null);
  const phase = ref<UsagePhase>("idle");
  const viewCurrent = ref(false);
  const error = ref("");

  let alive = true;
  let summaryTicket = 0, listTicket = 0, detailTicket = 0;
  let listGeneration = 0;
  const filterGeneration = ref(0);
  let summaryBusy = false, listBusy = false;
  const terminal = ref<"auth_error" | "unsupported" | null>(null);
  let listBootstrapPending = false;
  let filterImmediate = false;
  let loadTicket = 0, loadBusy = false;
  const viewCache = new Map<string, CachedView>();
  let viewCacheEpoch: string | null = null;
  let pendingView: PendingLoad | null = null;
  // A summary for a new filter waits here until its first page is ready, so the
  // previous summary and list are replaced together and never mixed.
  const stagedSummary = shallowRef<StagedSummary | null>(null);
  // A stale cached view refreshes its first page in the background. Pagination
  // is paused until that page resolves so appended rows cannot be overwritten.
  let viewRefreshPending = false;
  // After a mismatch, only a fresh pair matching the snapshot restores the view.
  const epochMismatch = ref(false);
  const summaryStatus = ref<ReadStatus>("idle");
  let listStatus: ReadStatus = "idle";
  const summaryLoading = computed(() => summaryStatus.value === "loading");
  let summaryScopeEpoch: string | null = null, summaryScopeFilterGeneration = -1;
  let listScopeEpoch: string | null = null, listScopeFilterGeneration = -1;
  let summaryAbort: AbortController | undefined, listAbort: AbortController | undefined, detailAbort: AbortController | undefined;
  let summaryTimer: ReturnType<typeof setInterval> | undefined, filterTimer: ReturnType<typeof setTimeout> | undefined;

  const identity = (): string => snapshot.value?.server_epoch ?? "";
  const currentKey = (): string => queryKey(filters.value);
  const canRead = (): boolean => alive && active.value && !hidden() && identity() !== "" && terminal.value === null;
  const readable = (): boolean => canRead() && !epochMismatch.value;
  const cache = useUsageCache(filters, {
    fetch,
    identity,
    active: canRead,
    onAuthError: () => failAuth(),
  });

  function clearViewCache(): void {
    viewCache.clear();
    viewCacheEpoch = null;
    pendingView = null;
    stagedSummary.value = null;
    viewRefreshPending = false;
    viewCurrent.value = false;
  }
  // Only an exact filter query in the current Core epoch may be reused. Core's
  // day-cache key is shared by different filters and is never a view identity.
  function lookupView(key: string): CachedView | null {
    const epoch = identity();
    if (epoch === "" || epochMismatch.value) return null;
    if (viewCacheEpoch !== epoch) { viewCache.clear(); viewCacheEpoch = epoch; }
    const view = viewCache.get(key);
    return view !== undefined && view.epoch === epoch && view.key === key ? view : null;
  }
  function storeView(view: CachedView): void {
    if (viewCacheEpoch !== view.epoch) { viewCache.clear(); viewCacheEpoch = view.epoch; }
    viewCache.delete(view.key);
    viewCache.set(view.key, view);
    while (viewCache.size > VIEW_CACHE_LIMIT) {
      const oldest = viewCache.keys().next().value;
      if (oldest === undefined) break;
      viewCache.delete(oldest);
    }
  }
  function settlePending(epoch: string, generation: number, key: string): void {
    const pending = pendingView;
    if (pending !== null && pending.epoch === epoch && pending.generation === generation && pending.key === key) {
      pendingView = null;
    }
  }
  function commitSummary(value: UsageSummary, epoch: string, generation: number): void {
    stagedSummary.value = null;
    summary.value = value;
    summaryResolvedQuery.value = cloneQuery(value.resolved_query);
    summaryQueryIdentity.value = value.query_identity;
    summaryScopeEpoch = epoch;
    summaryScopeFilterGeneration = generation;
    summaryStatus.value = "ready";
    cache.summarySucceeded();
    error.value = "";
  }
  // A staged summary whose first page could not be read must not replace the
  // previous filter's summary. Keep the old view visible and mark it stale.
  // The staged value stays available as an export fallback: it describes the
  // current filter even though its list was not established.
  function markStagedFailed(value: UsageSummary): void {
    if (stagedSummary.value?.value !== value) return;
    summaryStatus.value = summary.value === null ? "error" : "stale";
  }
  function noteEpochMismatch(): void {
    epochMismatch.value = true;
    // Invalidate both request tickets even when the other read still names the snapshot epoch.
    cancelPending();
    clearViewCache();
    clearDetail();
    nextCursor.value = null;
    error.value = "Core 已变化，请重新连接后刷新";
  }
  function applyView(view: CachedView, generation: number): void {
    stagedSummary.value = null;
    viewRefreshPending = false;
    summary.value = view.summary;
    summaryResolvedQuery.value = cloneQuery(view.summaryQuery);
    summaryQueryIdentity.value = view.summaryIdentity;
    summaryScopeEpoch = view.epoch;
    summaryScopeFilterGeneration = generation;
    rows.value = [...view.firstPage.rows];
    listResolvedQuery.value = cloneQuery(view.firstPage.resolvedQuery);
    listQueryIdentity.value = view.firstPage.queryIdentity;
    nextCursor.value = view.firstPage.nextCursor;
    listReadStarted.value = view.firstPage.readStarted;
    listReadFinished.value = view.firstPage.readFinished;
    listScopeEpoch = view.epoch;
    listScopeFilterGeneration = generation;
    listBootstrapPending = false;
    summaryStatus.value = "ready";
    listStatus = "ready";
    viewCurrent.value = true;
    error.value = "";
    // A hit refreshes recency so the least recently used view is evicted first.
    viewCache.delete(view.key);
    viewCache.set(view.key, view);
    syncPhase();
  }

  function syncPhase(): void {
    if (!alive) return;
    if (terminal.value !== null) { phase.value = terminal.value; return; }
    if (cache.failed.value && summary.value === null) { phase.value = "error"; return; }
    if (cache.preparing.value && summary.value === null && summaryStatus.value !== "error") { phase.value = "loading"; return; }
    if (summaryStatus.value === "error" || listStatus === "error") { phase.value = "error"; return; }
    if (listStatus === "loading" || (summaryStatus.value === "loading" && (summary.value === null || listStatus !== "ready"))) {
      phase.value = "loading";
      return;
    }
    if (summaryStatus.value === "stale" || listStatus === "stale") { phase.value = "stale"; return; }
    if (summaryStatus.value === "ready" || listStatus === "ready") { phase.value = "ready"; return; }
    phase.value = "idle";
  }

  function stopSummaryTimer(): void {
    if (summaryTimer !== undefined) clearInterval(summaryTimer);
    summaryTimer = undefined;
  }
  function startSummaryTimer(): void {
    stopSummaryTimer();
    if (!canRead()) return;
    summaryTimer = setInterval(() => {
      if (!readable() || summaryBusy) return;
      void autoSummary();
    }, SUMMARY_INTERVAL_MS);
  }

  function abortSummary(): void {
    summaryAbort?.abort();
    summaryAbort = undefined;
  }
  function abortList(): void {
    listAbort?.abort();
    listAbort = undefined;
  }
  function abortDetail(): void {
    detailAbort?.abort();
    detailAbort = undefined;
  }

  function clearSummary(): void {
    summaryTicket++; abortSummary(); summaryBusy = false;
    summary.value = null; summaryResolvedQuery.value = null; summaryQueryIdentity.value = null;
    summaryScopeEpoch = null; summaryScopeFilterGeneration = -1; listBootstrapPending = false;
    stagedSummary.value = null;
    summaryStatus.value = "idle"; syncPhase();
  }
  function clearList(): void {
    listTicket++; abortList(); listBusy = false; listGeneration++; listBootstrapPending = false;
    rows.value = [];
    listResolvedQuery.value = null; listQueryIdentity.value = null;
    nextCursor.value = null; listReadStarted.value = null; listReadFinished.value = null;
    listScopeEpoch = null; listScopeFilterGeneration = -1;
    listStatus = "idle"; syncPhase();
  }
  function clearDetail(): void {
    detailTicket++; abortDetail();
    detail.value = null; detailError.value = ""; detailId.value = null;
  }

  function clearAll(): void {
    clearSummary(); clearList(); clearDetail();
    clearViewCache();
    stopSummaryTimer();
  }

  function cancelPending(): void {
    cache.cancel();
    loadTicket++; loadBusy = false;
    summaryTicket++; abortSummary(); summaryBusy = false;
    stagedSummary.value = null;
    if (summaryStatus.value === "loading") summaryStatus.value = summary.value === null ? "idle" : "ready";
    listTicket++; abortList(); listBusy = false;
    if (listStatus === "loading") listStatus = listResolvedQuery.value === null ? "idle" : "ready";
    detailTicket++; abortDetail();
    // An interrupted read cannot finish, so its expanded row must not stay loading.
    if (detail.value === null && detailError.value === "") detailId.value = null;
    syncPhase();
  }

  function failAuth(): void {
    terminal.value = "auth_error";
    cache.cancel();
    clearAll();
    summaryStatus.value = "auth_error"; listStatus = "auth_error";
    error.value = "控制连接认证失败，请重新连接";
    stopSummaryTimer();
    syncPhase();
  }

  function unsupported(): void {
    terminal.value = "unsupported";
    cancelPending();
    clearViewCache();
    summaryStatus.value = "unsupported"; listStatus = "unsupported";
    error.value = "当前 Core 不支持用量查询，请升级 Core";
    stopSummaryTimer();
    syncPhase();
  }

  function handleReadError(cause: unknown, target: "summary" | "list"): void {
    if (!alive || isAbort(cause)) return;
    if (cause instanceof AuthError) { failAuth(); return; }
    if (cause instanceof HttpError && cause.status === 404) { unsupported(); return; }
    if (cause instanceof HttpError && cause.status === 409) {
      nextCursor.value = null;
      // The rejected cursor is part of this filter's cached first page; drop
      // that entry so switching away and back cannot restore it.
      if (target === "list") viewCache.delete(currentKey());
      error.value = "用量游标已失效，请刷新";
      if (target === "summary") summaryStatus.value = summary.value === null ? "error" : "stale";
      else listStatus = listResolvedQuery.value === null ? "error" : "stale";
      syncPhase();
      return;
    }
    error.value = readMessage(cause);
    if (target === "summary") summaryStatus.value = summary.value === null ? "error" : "stale";
    else listStatus = listResolvedQuery.value === null ? "error" : "stale";
    syncPhase();
  }

  type SummaryOutcome = "ready" | "not_ready" | "failed" | "skipped";

  async function startSummary(bootstrapList: boolean): Promise<SummaryOutcome> {
    if (!canRead() || (!bootstrapList && epochMismatch.value)) return "skipped";
    const epoch = identity(), generation = filterGeneration.value, key = currentKey();
    const query = cloneQuery(filters.value);
    const op = ++summaryTicket;
    abortSummary();
    const controller = new AbortController();
    summaryAbort = controller;
    summaryBusy = true;
    summaryStatus.value = "loading";
    error.value = "";
    syncPhase();
    try {
      const result = await readUsageSummary({ baseUrl: CONTROL_URL, token: "rust-owned", fetch, signal: controller.signal }, query);
      if (!alive || op !== summaryTicket || controller.signal.aborted || epoch !== identity() ||
        generation !== filterGeneration.value || key !== currentKey()) return "skipped";
      if (result.server_epoch !== epoch) {
        noteEpochMismatch();
        summaryStatus.value = summary.value === null ? "error" : "stale";
        syncPhase();
        return "failed";
      }
      // The summary and its first page form one view. While any settled view is
      // on screen, a bootstrapping read replaces them together: the new summary
      // waits for its first page, so the refresh indicator and the old rows are
      // never mixed with new totals. Only a read with nothing to mix commits
      // immediately, and an automatic summary (no list bootstrap) still applies
      // as soon as it arrives.
      if (!bootstrapList || (summary.value === null && !epochMismatch.value)) commitSummary(result, epoch, generation);
      else stagedSummary.value = { value: result, epoch, generation };
      if (bootstrapList) {
        listBootstrapPending = true;
        return await loadFirstPage(result, epoch, generation);
      }
      syncPhase();
      return "ready";
    } catch (cause) {
      if (op !== summaryTicket || controller.signal.aborted) return "skipped";
      // Summary is never backed by a synchronous full-range scan. A 409 means
      // the day cache for this view is not ready yet; the cache owner decides
      // when to retry, while any old view stays visible.
      if (cause instanceof HttpError && cause.status === 409) {
        error.value = "用量日缓存尚未准备好，正在等待";
        summaryStatus.value = summary.value === null ? "idle" : "stale";
        syncPhase();
        return "not_ready";
      }
      handleReadError(cause, "summary");
      return "failed";
    } finally {
      if (op === summaryTicket) summaryBusy = false;
      syncPhase();
    }
  }

  async function autoSummary(recovering = false): Promise<void> {
    cache.touch();
    if (!readable() || summaryBusy || loadBusy || filterTimer !== undefined || cache.rebuilding.value) return;
    // A failed or interrupted bootstrap still owns the pair. Retry it, not just its summary.
    if (pendingView !== null || listBootstrapPending || viewRefreshPending || summary.value === null) {
      if (!listBusy) await loadInitial();
      return;
    }
    const kind = filters.value.time.kind;
    if (kind === "custom" && !cache.rangeReady(kind)) return;
    const outcome = await startSummary(false);
    if (outcome === "not_ready" && !recovering && readable()) cache.invalidate(kind);
  }

  type LoadOutcome = "ready" | "failed" | "skipped";

  async function loadFirstPage(source: UsageSummary, epoch: string, generation: number): Promise<LoadOutcome> {
    if (!canRead() || epoch !== identity() || generation !== filterGeneration.value) return "skipped";
    if (source.resolved_query.time.kind !== "custom") {
      markStagedFailed(source);
      error.value = "用量范围未固定，请刷新";
      listStatus = listResolvedQuery.value === null ? "error" : "stale";
      syncPhase();
      return "failed";
    }
    const key = currentKey(), listScopeGeneration = listGeneration;
    const op = ++listTicket;
    abortList();
    const controller = new AbortController();
    listAbort = controller;
    listBusy = true;
    listStatus = "loading";
    error.value = "";
    syncPhase();
    try {
      const result = await queryUsageRequests(
        { baseUrl: CONTROL_URL, token: "rust-owned", fetch, signal: controller.signal },
        { query: cloneQuery(source.resolved_query), limit: PAGE_LIMIT },
      );
      if (!alive || op !== listTicket || controller.signal.aborted || epoch !== identity() ||
        generation !== filterGeneration.value || key !== currentKey() || listScopeGeneration !== listGeneration) return "skipped";
      if (result.server_epoch !== epoch) {
        noteEpochMismatch();
        summaryStatus.value = summary.value === null ? "error" : "stale";
        listStatus = "error";
        syncPhase();
        return "failed";
      }
      if (result.query_identity !== source.query_identity || result.items.length > PAGE_LIMIT) {
        markStagedFailed(source);
        error.value = "用量列表已变化，请刷新";
        listStatus = listResolvedQuery.value === null ? "error" : "stale";
        syncPhase();
        return "failed";
      }
      listBootstrapPending = false;
      // The summary and its first page become the settled view together.
      commitSummary(source, epoch, generation);
      rows.value = [...result.items];
      listResolvedQuery.value = cloneQuery(result.resolved_query);
      listQueryIdentity.value = result.query_identity;
      nextCursor.value = result.next_cursor;
      listReadStarted.value = result.read_started;
      listReadFinished.value = result.read_finished;
      listScopeEpoch = epoch;
      listScopeFilterGeneration = generation;
      listStatus = "ready";
      epochMismatch.value = false;
      viewCurrent.value = true;
      storeView({
        key,
        epoch,
        summary: source,
        summaryQuery: cloneQuery(source.resolved_query),
        summaryIdentity: source.query_identity,
        firstPage: {
          rows: [...result.items],
          resolvedQuery: cloneQuery(result.resolved_query),
          queryIdentity: result.query_identity,
          nextCursor: result.next_cursor,
          readStarted: result.read_started,
          readFinished: result.read_finished,
        },
        storedAt: Date.now(),
      });
      settlePending(epoch, generation, key);
      error.value = "";
      syncPhase();
      return "ready";
    } catch (cause) {
      if (op === listTicket && !controller.signal.aborted) {
        markStagedFailed(source);
        handleReadError(cause, "list");
        return "failed";
      }
      return "skipped";
    } finally {
      if (op === listTicket) listBusy = false;
      syncPhase();
    }
  }

  function validSummaryScope(): { value: UsageSummary; epoch: string; generation: number } | null {
    if (!readable()) return null;
    const value = summary.value, resolved = summaryResolvedQuery.value, identityValue = summaryQueryIdentity.value;
    if (value === null || resolved === null || identityValue === null) return null;
    const epoch = identity(), generation = filterGeneration.value;
    if (summaryScopeEpoch !== epoch || summaryScopeFilterGeneration !== generation) return null;
    if (value.server_epoch !== epoch || value.query_identity !== identityValue) return null;
    if (resolved.time.kind !== "custom" || value.resolved_query.time.kind !== "custom") return null;
    return { value, epoch, generation };
  }

  // A first page interrupted by leaving, or skipped because the page was hidden
  // when the initial summary completed, is resumed only from a valid fixed
  // summary scope. An automatic summary never establishes the list itself.
  function resumeMissingReads(): void {
    if (!canRead() || loadBusy || summaryBusy || listBusy || filterTimer !== undefined) return;
    if (epochMismatch.value || pendingView !== null || viewRefreshPending) {
      void loadInitial();
      return;
    }
    if (listBootstrapPending) {
      const scope = validSummaryScope();
      if (scope !== null && listStatus === "idle") void loadFirstPage(scope.value, scope.epoch, scope.generation);
      else void loadInitial();
      return;
    }
    if (summary.value === null && summaryStatus.value === "idle") void loadInitial();
  }

  async function loadInitial(): Promise<void> {
    if (!canRead() || loadBusy || summaryBusy) return;
    const ticket = ++loadTicket;
    const generation = filterGeneration.value, key = currentKey();
    loadBusy = true;
    try {
      const kind = filters.value.time.kind;
      const time = filters.value.time;
      const range = kind === "custom" && time.from && time.to ? { from: time.from, to: time.to } : undefined;
      for (let attempt = 0; attempt < 4; attempt++) {
        const ready = await cache.ensure(kind, range);
        if (ticket !== loadTicket || generation !== filterGeneration.value || key !== currentKey() || !canRead()) return;
        // A first visit can find a cache built for another statistics timezone.
        // Show that preserved view; the range query is re-issued in its zone.
        const statsZone = cache.supported.value ? cache.timezone.value : "";
        if (statsZone && statsZone !== filters.value.time.timezone) {
          const next = cloneQuery(filters.value);
          next.time = { ...next.time, timezone: statsZone };
          setFilters(next, true);
          return;
        }
        if (!ready) {
          error.value = cache.error.value || "用量日缓存尚未准备好，可重试。";
          summaryStatus.value = summary.value === null ? "error" : "stale";
          syncPhase();
          return;
        }
        const outcome = await startSummary(true);
        if (ticket !== loadTicket || generation !== filterGeneration.value || key !== currentKey() || !canRead()) return;
        if (outcome !== "not_ready") return;
        cache.invalidate(kind);
      }
      error.value = "用量日缓存尚未准备好，请稍后刷新。";
      summaryStatus.value = summary.value === null ? "error" : "stale";
      syncPhase();
    } finally {
      if (ticket === loadTicket) {
        loadBusy = false;
        // Only the load that started this refresh may release pagination.
        if (generation === filterGeneration.value && key === currentKey()) viewRefreshPending = false;
      }
    }
  }

  async function refresh(): Promise<void> {
    if (!canRead()) return;
    cache.touch();
    if (filterTimer !== undefined) { clearTimeout(filterTimer); filterTimer = undefined; }
    if (epochMismatch.value) { cache.resume(); await loadInitial(); return; }
    loadTicket++;
    loadBusy = false;
    stagedSummary.value = null;
    viewRefreshPending = false;
    summaryTicket++; abortSummary(); summaryBusy = false;
    clearList(); clearDetail();
    error.value = "";
    const kind = filters.value.time.kind;
    if (cache.supported.value && cache.timezone.value !== filters.value.time.timezone) { await loadInitial(); return; }
    if (!cache.rangeReady(kind)) {
      if (kind === "custom" || summary.value === null) { await loadInitial(); return; }
      cache.resume();
      const outcome = await startSummary(true);
      if (outcome === "not_ready") cache.invalidate(kind);
      return;
    }
    const outcome = await startSummary(true);
    if (outcome === "not_ready") cache.invalidate(kind);
  }

  async function loadNext(): Promise<void> {
    if (!readable() || !viewCurrent.value || viewRefreshPending || listBusy || nextCursor.value === null || rows.value.length >= MAX_USAGE_ROWS ||
      listResolvedQuery.value === null || listQueryIdentity.value === null) return;
    const epoch = identity(), generation = filterGeneration.value, key = currentKey();
    const listScopeGeneration = listGeneration;
    const expectedIdentity = listQueryIdentity.value;
    const cursor = nextCursor.value;
    const limit = Math.min(PAGE_LIMIT, MAX_USAGE_ROWS - rows.value.length);
    const query: UsageQuery = cloneQuery(listResolvedQuery.value);
    const op = ++listTicket;
    abortList();
    const controller = new AbortController();
    listAbort = controller;
    listBusy = true;
    error.value = "";
    try {
      const result = await queryUsageRequests(
        { baseUrl: CONTROL_URL, token: "rust-owned", fetch, signal: controller.signal },
        { query, limit, cursor },
      );
      if (!alive || op !== listTicket || controller.signal.aborted || epoch !== identity() ||
        generation !== filterGeneration.value || key !== currentKey() || listScopeGeneration !== listGeneration) return;
      if (result.server_epoch !== epoch) {
        noteEpochMismatch();
        listStatus = "stale";
        syncPhase();
        return;
      }
      if (result.query_identity !== expectedIdentity || result.items.length > limit) {
        nextCursor.value = null;
        error.value = "用量列表已变化，请刷新";
        listStatus = "stale";
        syncPhase();
        return;
      }
      rows.value = [...rows.value, ...result.items];
      nextCursor.value = result.next_cursor;
      listStatus = "ready";
      error.value = "";
      syncPhase();
    } catch (cause) {
      if (op === listTicket && !controller.signal.aborted) handleReadError(cause, "list");
    } finally {
      if (op === listTicket) listBusy = false;
      syncPhase();
    }
  }

  async function openDetail(id: string): Promise<void> {
    if (!alive || !readable() || !viewCurrent.value) return;
    const epoch = identity(), generation = filterGeneration.value, key = currentKey();
    const op = ++detailTicket;
    abortDetail();
    const controller = new AbortController();
    detailAbort = controller;
    detail.value = null;
    detailError.value = "";
    detailId.value = id;
    try {
      const value = await readHistoryDetail({ baseUrl: CONTROL_URL, token: "rust-owned", fetch, signal: controller.signal }, id);
      if (!alive || op !== detailTicket || controller.signal.aborted || epoch !== identity() ||
        generation !== filterGeneration.value || key !== currentKey()) return;
      detail.value = value;
    } catch (cause) {
      if (!alive || op !== detailTicket || controller.signal.aborted || epoch !== identity() ||
        generation !== filterGeneration.value || key !== currentKey()) return;
      if (cause instanceof AuthError) { failAuth(); return; }
      detailError.value = cause instanceof HttpError && cause.status === 404 ? "记录已被清理或不存在" : "请求详情暂不可用";
    }
  }

  function closeDetail(): void {
    clearDetail();
  }

  function setFilters(query: UsageQuery, immediate = false): void {
    let next: UsageQuery;
    try {
      next = decodeUsageQuery(query);
    } catch {
      error.value = "用量筛选无效";
      if (summary.value === null && listResolvedQuery.value === null) {
        summaryStatus.value = "error"; listStatus = "error"; syncPhase();
      }
      return;
    }
    if (queryKey(next) === currentKey()) return;
    filterImmediate = immediate;
    filters.value = next;
    // The sync watch reads this flag before the assignment returns.
    filterImmediate = false;
  }

  async function applyCacheTimezone(zone: string): Promise<void> {
    if (!canRead() || !zone) return;
    if (filters.value.time.timezone === zone) {
      await loadInitial();
      return;
    }
    const next = cloneQuery(filters.value);
    next.time = { ...next.time, timezone: zone };
    setFilters(next, true);
  }

  // A timezone change is never applied silently, even when the new zone already
  // has a valid cache. The old view stays visible until the user asks for it.
  async function confirmCacheTimezone(): Promise<void> {
    const zone = await cache.rebuild();
    if (zone !== null) await applyCacheTimezone(zone);
  }

  async function retryCache(): Promise<void> {
    const zone = await cache.retry();
    if (!canRead()) return;
    if (zone !== null) await applyCacheTimezone(zone);
    else if (summary.value === null) await loadInitial();
    else await refresh();
  }

  function captureExportScope(): UsageExportScope | null {
    if (!alive || terminal.value !== null || epochMismatch.value) return null;
    const epoch = identity(), generation = filterGeneration.value;
    if (!epoch) return null;
    const listQuery = listResolvedQuery.value, listIdentity = listQueryIdentity.value;
    if (listQuery !== null && listIdentity !== null && listReadStarted.value !== null && listReadFinished.value !== null &&
      listQuery.time.kind === "custom" && listScopeEpoch === epoch && listScopeFilterGeneration === generation &&
      usageWithinDetail(Date.parse(listQuery.time.from ?? ""), Date.parse(listQuery.time.to ?? ""), summary.value?.coverage)) {
      return {
        query: cloneQuery(listQuery),
        query_identity: listIdentity,
        server_epoch: epoch,
        source: "list",
        read_started: listReadStarted.value,
        read_finished: listReadFinished.value,
      };
    }
    const value = summary.value, resolved = summaryResolvedQuery.value, identityValue = summaryQueryIdentity.value;
    if (value !== null && resolved !== null && identityValue !== null && resolved.time.kind === "custom" &&
      value.server_epoch === epoch && value.query_identity === identityValue &&
      summaryScopeEpoch === epoch && summaryScopeFilterGeneration === generation &&
      usageWithinDetail(Date.parse(resolved.time.from ?? ""), Date.parse(resolved.time.to ?? ""), value.coverage)) {
      return {
        query: cloneQuery(resolved),
        query_identity: identityValue,
        server_epoch: epoch,
        source: "summary",
        read_started: value.read_started,
        read_finished: value.read_finished,
      };
    }
    // A summary for the current filter may be ready before its first page. It
    // is not displayed yet (the previous pair stays visible), but it is still a
    // legitimate export scope: the export reads its own rows from Core.
    const staged = stagedSummary.value;
    if (staged !== null && staged.epoch === epoch && staged.generation === generation &&
      staged.value.server_epoch === epoch) {
      const stagedQuery = staged.value.resolved_query;
      if (stagedQuery.time.kind === "custom" &&
        usageWithinDetail(Date.parse(stagedQuery.time.from ?? ""), Date.parse(stagedQuery.time.to ?? ""), staged.value.coverage)) {
        return {
          query: cloneQuery(stagedQuery),
          query_identity: staged.value.query_identity,
          server_epoch: epoch,
          source: "summary",
          read_started: staged.value.read_started,
          read_finished: staged.value.read_finished,
        };
      }
    }
    return null;
  }

  const hasMore = computed(() => nextCursor.value !== null && rows.value.length < MAX_USAGE_ROWS);

  watch(filters, () => {
    const revalidating = epochMismatch.value && (loadBusy || filterTimer !== undefined);
    filterGeneration.value++;
    if (filterTimer !== undefined) clearTimeout(filterTimer);
    filterTimer = undefined;
    // Keep the previous settled view visible while the new filter is read.
    // It no longer belongs to the current generation, so export falls back to
    // nothing and drill-down is blocked until a new view is established.
    loadTicket++; loadBusy = false;
    summaryTicket++; abortSummary(); summaryBusy = false;
    listTicket++; abortList(); listBusy = false;
    listGeneration++;
    listBootstrapPending = false;
    stagedSummary.value = null;
    viewRefreshPending = false;
    summaryScopeFilterGeneration = -1;
    listScopeFilterGeneration = -1;
    viewCurrent.value = false;
    clearDetail();
    nextCursor.value = null;
    if (terminal.value === null && !epochMismatch.value) error.value = "";

    const generation = filterGeneration.value, key = currentKey();
    // Record the wanted load before any early exit. A filter changed while the
    // page cannot read must still start this view on return instead of leaving
    // the previous list on screen as if it belonged to the new filter.
    pendingView = { epoch: identity(), generation, key };
    if (!canRead() || (epochMismatch.value && !revalidating)) { syncPhase(); return; }
    const immediate = filterImmediate;
    const run = () => {
      filterTimer = undefined;
      void loadInitial();
    };
    const view = lookupView(key);
    if (view !== null) {
      pendingView = null;
      applyView(view, generation);
      if (Date.now() - view.storedAt < VIEW_STALE_MS) return;
      // A cached view older than the refresh interval is shown at once and
      // refreshed behind it; background results keep drill/export available.
      // Pagination pauses while page one may be replaced underneath it.
      viewRefreshPending = true;
      if (immediate) run();
      else filterTimer = setTimeout(run, FILTER_DEBOUNCE_MS);
      return;
    }
    summaryStatus.value = "loading";
    syncPhase();
    if (!immediate) {
      filterTimer = setTimeout(run, FILTER_DEBOUNCE_MS);
      return;
    }
    run();
  }, { deep: true, flush: "sync" });

  watch(identity, () => {
    filterGeneration.value++;
    if (filterTimer !== undefined) { clearTimeout(filterTimer); filterTimer = undefined; }
    loadTicket++;
    loadBusy = false;
    if (identity() !== "") terminal.value = null;
    clearViewCache();
    clearSummary(); clearList(); clearDetail();
    error.value = "";
    startSummaryTimer();
    if (canRead()) void loadInitial();
  }, { flush: "sync" });

  watch(active, on => {
    if (!on) { stopSummaryTimer(); cancelPending(); return; }
    cache.resume();
    startSummaryTimer();
    resumeMissingReads();
    // Returning to the page shows fresh totals; the read list keeps its fixed scope.
    if (readable() && summary.value !== null && !summaryBusy) void autoSummary();
  }, { flush: "sync" });

  watch(() => cache.failed.value, syncPhase);
  watch(() => cache.preparing.value, syncPhase);
  watch(cache.readyToken, () => {
    if (readable()) void autoSummary(true);
  });

  function visibility(): void {
    if (hidden()) { stopSummaryTimer(); cache.cancel(); return; }
    cache.resume();
    startSummaryTimer();
    resumeMissingReads();
  }

  onMounted(() => {
    if (typeof document !== "undefined") document.addEventListener("visibilitychange", visibility);
    cache.resume();
    startSummaryTimer();
    resumeMissingReads();
  });
  onUnmounted(() => {
    alive = false;
    stopSummaryTimer();
    if (filterTimer !== undefined) clearTimeout(filterTimer);
    cancelPending();
    if (typeof document !== "undefined") document.removeEventListener("visibilitychange", visibility);
  });

  return {
    filters, cache, summary, rows, detail, detailError, detailId, bucketAuto, drillOrigin,
    summaryResolvedQuery, summaryQueryIdentity,
    listResolvedQuery, listQueryIdentity, nextCursor, listReadStarted, listReadFinished,
    phase, summaryLoading, viewCurrent, error, hasMore, refresh, loadNext, openDetail, closeDetail, setFilters, captureExportScope,
    confirmCacheTimezone, retryCache,
  };
}
