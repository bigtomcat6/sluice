import { computed, onMounted, onUnmounted, ref, shallowRef, watch, type ComputedRef, type Ref, type ShallowRef } from "vue";
import { AuthError, HttpError, type FetchLike } from "../control/api/client";
import { readUsageCache, type UsageCacheRange, type UsageCacheRangeKey, type UsageCacheRequest, type UsageCacheStatus, type UsageCacheStorage } from "../control/usage-cache-client";
import { usageCacheProgressView, usageStorageSplitKnown, type UsageCacheProgressView } from "../control/usage-display";
import { calendarFiltersOf } from "../control/usage-calendar";
import { localUsageTimezone } from "../control/usage-client";
import type { UsageQuery } from "../control/usage-types";
import { CONTROL_URL } from "../transport/tauri-fetch";

const POLL_MS = 1_000;
// The backend caches a storage attribution read (or its failure) for 30 s. A
// request after that expiry only starts the background refresh and serves the
// old result, so a second read must wait for the backend's 2 s measurement
// bound plus margin. Both retries are bounded per ready generation.
const STORAGE_DETAIL_TTL_MS = 30_000;
// The backend refresh is bounded at 2 s. Waiting this same window also leaves
// the 30 s failure cache comfortably expired before the post-expiry read.
const STORAGE_DETAIL_REFRESH_MS = 3_000;
// The initial short read plus one post-expiry read that starts the backend
// refresh and one read after that window. Nothing is retried beyond this.
const STORAGE_DETAIL_MAX_ATTEMPTS = 3;

interface UsageCacheOptions {
  fetch: FetchLike;
  identity: () => string;
  active: () => boolean;
  onAuthError: () => void;
  // Injectable only for tests; the browser zone is the current zone and a new
  // view's default. A cached day keeps the zone that produced it instead.
  currentTimezone?: () => string;
}

interface RetryTarget {
  generation: string | null;
  timezone: string;
  rebuild: boolean;
}

export interface UsageCacheFlow {
  status: ShallowRef<UsageCacheStatus | null>;
  timezone: Ref<string>;
  currentTimezone: ComputedRef<string>;
  mismatch: ComputedRef<boolean>;
  supported: Ref<boolean>;
  rebuilding: Ref<boolean>;
  failure: Ref<boolean>;
  failed: ComputedRef<boolean>;
  preparing: ComputedRef<boolean>;
  progress: ComputedRef<UsageCacheProgressView | null>;
  error: Ref<string>;
  storage: ComputedRef<UsageCacheStorage | null>;
  readyToken: Ref<number>;
  touch(): void;
  rangeState(kind: UsageCacheRangeKey): "pending" | "running" | "ready" | "failed";
  rangeReady(kind: UsageCacheRangeKey): boolean;
  rangeLoading(kind: UsageCacheRangeKey): boolean;
  ensure(kind: UsageCacheRangeKey, range?: UsageCacheRange): Promise<boolean>;
  rebuild(): Promise<string | null>;
  retry(): Promise<string | null>;
  invalidate(kind: UsageCacheRangeKey): void;
  summarySucceeded(): void;
  resume(): void;
  cancel(): void;
}

function filterKey(filters: UsageQuery): string {
  return JSON.stringify(calendarFiltersOf(filters));
}

export function useUsageCache(filters: Ref<UsageQuery>, options: UsageCacheOptions): UsageCacheFlow {
  const viewKey = computed(() => filterKey(filters.value));
  const timezone = ref(localUsageTimezone());
  const zoneTick = ref(0);
  const status = shallowRef<UsageCacheStatus | null>(null);
  const supported = ref(true);
  const rebuilding = ref(false);
  const failure = ref(false);
  const error = ref("");
  const readyToken = ref(0);
  const pendingStatus = shallowRef<UsageCacheStatus | null>(null);
  const savedStatus = new Map<string, UsageCacheStatus>();
  const savedTimezone = new Map<string, string>();
  const preparedKeys = new Set<string>();
  // Optional storage attribution may be measured after a cache becomes ready.
  // A short follow-up read fetches it. If the backend cached a miss or a
  // failure, two more bounded reads are scheduled after that cache expires and
  // after its refresh window. An older Core without details exhausts the same
  // bounded cycle; other generations never inherit these attempts.
  const detailsProbed = new Map<string, number>();
  // Returning to a view must not acknowledge a day that was never prepared.
  const preparedDays = new Map<string, string>();
  const waiters = new Set<() => void>();
  const notReady = new Set<UsageCacheRangeKey>();
  // An invalidation that arrives during another request cannot prepare yet; it
  // is flushed with the then-current selection once that request finishes.
  const queuedInvalidations = new Set<UsageCacheRangeKey>();
  const customRange = computed(() => {
    const { kind, from, to } = filters.value.time;
    return kind === "custom" && from && to ? { from, to } : undefined;
  });
  const rangeKey = (range: UsageCacheRange | undefined) => range && JSON.stringify([range.from, range.to]);
  const preparedRange = shallowRef<{ key: string; generation?: string | null; timezone: string } | null>(null);
  const matchingRange = computed(() => {
    const prepared = preparedRange.value;
    return prepared !== null && prepared.key === rangeKey(customRange.value) && prepared.timezone === timezone.value ? prepared : null;
  });
  let alive = true, ticket = 0, busy = false, abort: AbortController | undefined;
  let timer: ReturnType<typeof setTimeout> | undefined;
  // Storage attribution phases use their own timer so a pending probe can
  // never delay the normal cache range poll (and vice versa).
  let detailTimer: ReturnType<typeof setTimeout> | undefined;
  let startedKey = "", retriedFingerprint = "";
  let targetTimezone: string | null = null, targetGeneration: string | null = null, retryTarget: RetryTarget | null = null;

  const readable = (): boolean => alive && options.active() && options.identity() !== "";
  const identity = (): string => options.identity();
  const currentZone = (): string => {
    try { return options.currentTimezone?.() ?? localUsageTimezone(); } catch { return "UTC"; }
  };
  function localDay(zone: string): string {
    try {
      const parts = new Intl.DateTimeFormat("en-US", { timeZone: zone, year: "numeric", month: "2-digit", day: "2-digit" })
        .formatToParts(new Date());
      const value = (kind: string): string => parts.find(part => part.type === kind)?.value ?? "";
      const year = value("year"), month = value("month"), day = value("day");
      return year.length === 4 && month.length === 2 && day.length === 2 ? `${year}-${month}-${day}` : "";
    } catch {
      return "";
    }
  }

  function notify(): void {
    const pending = [...waiters];
    waiters.clear();
    for (const resolve of pending) resolve();
  }
  function change(): Promise<void> {
    return new Promise(resolve => waiters.add(resolve));
  }
  function clearTimer(): void {
    if (timer !== undefined) clearTimeout(timer);
    timer = undefined;
  }
  function clearDetailTimer(): void {
    if (detailTimer !== undefined) clearTimeout(detailTimer);
    detailTimer = undefined;
  }
  function abortCurrent(): void {
    abort?.abort();
    abort = undefined;
  }

  const rangeState = (kind: UsageCacheRangeKey): "pending" | "running" | "ready" | "failed" => {
    if (!supported.value) return "ready";
    const source = rebuilding.value ? pendingStatus.value : status.value;
    if (source === null) return "pending";
    if (kind === "custom" && customRange.value &&
      (matchingRange.value?.generation !== source.generation || source.cache_timezone !== timezone.value)) return "pending";
    return source.ranges[kind];
  };
  const rangeReady = (kind: UsageCacheRangeKey): boolean =>
    rangeState(kind) === "ready" && (kind !== "custom" || rangeState("14d") === "ready");
  const rangeLoading = (kind: UsageCacheRangeKey): boolean => {
    // A terminal failure is not progress. Keep unavailable ranges disabled
    // without pretending they are still being prepared.
    if (failure.value) return false;
    const source = rebuilding.value ? pendingStatus.value : status.value;
    if (source?.state === "failed") return false;
    const state = rangeState(kind);
    return state === "pending" || state === "running";
  };
  const failed = computed(() => {
    if (failure.value) return true;
    const current = status.value;
    if (current?.state === "failed") return true;
    return current !== null && Object.values(current.ranges).some(state => state === "failed");
  });
  const preparing = computed(() => {
    if (!supported.value || failure.value) return false;
    const current = rebuilding.value ? pendingStatus.value : status.value;
    if (current === null) return true;
    if (current.state === "failed") return false;
    if (rebuilding.value || current.state === "missing" || current.state === "running") return true;
    return Object.values(current.ranges).some(state => state === "pending" || state === "running");
  });
  // A rebuild owns a new generation; show its measured progress instead of the
  // previous view's completed status.
  const progress = computed(() => usageCacheProgressView(rebuilding.value ? pendingStatus.value : status.value));
  const currentTimezone = computed(() => {
    zoneTick.value;
    return currentZone();
  });
  const mismatch = computed(() => {
    const current = status.value;
    if (current === null) return false;
    if (current.state === "timezone_mismatch") return true;
    // A running first preparation is not an old view yet: its cache may still
    // be written for the requested zone. Only a ready/failed view is preserved.
    if (current.state !== "ready" && current.state !== "failed") return false;
    return current.cache_timezone != null && current.cache_timezone !== currentTimezone.value;
  });
  const storage = computed(() => status.value?.storage ?? null);

  // The details follow-up has its own timer and attempt accounting. It never
  // takes the cache poll slot, so a delayed attribution read cannot hold back
  // range preparation or the normal ready/failed polling.
  function scheduleDetailProbe(delay: number): void {
    if (detailTimer !== undefined || !readable() || !supported.value) return;
    detailTimer = setTimeout(() => {
      detailTimer = undefined;
      if (!readable()) return;
      // The normal cache poll keeps priority. When both timers are due, the
      // attribution read waits instead of taking the shared busy gate and
      // stopping the range/task progress poll for that tick.
      if (timer !== undefined) { scheduleDetailProbe(POLL_MS); return; }
      if (busy) { scheduleDetailProbe(POLL_MS); return; }
      // Record the attempt only when the probe's read actually sends. A timer
      // canceled before it fires (for example by selecting another view) must
      // not consume a bounded follow-up of this generation.
      const current = status.value;
      if (current === null || !needsStorageProbe(current)) return;
      const probe = storageProbeIdentity(current);
      const attempts = detailsProbed.get(probe) ?? 0;
      if (attempts >= STORAGE_DETAIL_MAX_ATTEMPTS) return;
      detailsProbed.set(probe, attempts + 1);
      void readStatus(true, true);
    }, delay);
  }

  function needsPoll(): boolean {
    const current = rebuilding.value ? pendingStatus.value : status.value;
    return current !== null && (current.state === "missing" || current.state === "running" ||
      Object.values(current.ranges).some(state => state === "running"));
  }

  function schedulePoll(force = false): void {
    if (timer !== undefined || !readable() || !supported.value || (!force && !needsPoll())) return;
    timer = setTimeout(() => {
      timer = undefined;
      if (!readable() || !supported.value || (!force && !needsPoll())) return;
      if (busy) {
        // Preserve force: the in-flight read may make a normal poll obsolete.
        schedulePoll(force);
        return;
      }
      void readStatus(true);
    }, POLL_MS);
  }

  function storageProbeIdentity(next: UsageCacheStatus): string {
    return `${next.server_epoch}|${next.cache_key}|${next.generation ?? ""}|${next.cache_timezone ?? ""}`;
  }
  function needsStorageProbe(next: UsageCacheStatus): boolean {
    return next.state === "ready" && next.storage.state !== "unavailable" &&
      next.storage.used_bytes !== null && !usageStorageSplitKnown(next.storage);
  }
  // Cold storage attribution can finish after the cache itself is ready. The
  // normal poll stops there, so ask once more for this exact generation. If the
  // reply still lacks the split, the backend has cached that miss for 30 s:
  // after its expiry one read starts the background refresh but serves the old
  // result, so one final read after the refresh window collects the split.
  // Attempts are bounded per ready generation; a new generation starts fresh.
  function storageProbeDelay(attempts: number): number | null {
    if (attempts >= STORAGE_DETAIL_MAX_ATTEMPTS) return null;
    return attempts === 0 ? POLL_MS : attempts === 1 ? STORAGE_DETAIL_TTL_MS + STORAGE_DETAIL_REFRESH_MS : STORAGE_DETAIL_REFRESH_MS;
  }
  function probeStorageDetails(next: UsageCacheStatus): void {
    if (!supported.value || !readable() || rebuilding.value || !needsStorageProbe(next)) return;
    const probe = storageProbeIdentity(next);
    const attempts = detailsProbed.get(probe) ?? 0;
    const delay = storageProbeDelay(attempts);
    if (delay === null) return;
    scheduleDetailProbe(delay);
  }

  function fail(message: string, target: RetryTarget | null): void {
    failure.value = true;
    error.value = message;
    retryTarget = target;
  }

  function finishRebuild(next: UsageCacheStatus, key: string): void {
    const zone = next.cache_timezone ?? targetTimezone;
    if (zone === null) {
      fail("重算完成但没有可用的统计时区，仍显示旧结果。", retryTarget);
      rebuilding.value = false;
      pendingStatus.value = null;
      return;
    }
    timezone.value = zone;
    savedTimezone.set(key, zone);
    status.value = next;
    savedStatus.set(key, next);
    preparedKeys.add(key);
    rebuilding.value = false;
    pendingStatus.value = null;
    targetTimezone = null;
    targetGeneration = null;
    retryTarget = null;
    failure.value = false;
    error.value = "";
    notReady.clear();
    queuedInvalidations.clear();
    preparedDays.set(JSON.stringify([key, zone]), localDay(zone));
    probeStorageDetails(next);
  }

  // A details-only follow-up may add measured fields, but it must not drive day
  // preparation, polling or failure state. Only a matching still-ready view is
  // accepted; an older Core's legacy reply simply changes nothing.
  function applyProbe(next: UsageCacheStatus, key: string): void {
    const current = status.value;
    if (current === null || current.state !== "ready" || next.state !== "ready" ||
      current.cache_key !== next.cache_key || current.generation !== next.generation) return;
    status.value = next;
    savedStatus.set(key, next);
    // A reply that still lacks the split (a legacy Core or a cached backend
    // miss) schedules the next bounded phase if any remain.
    probeStorageDetails(next);
  }

  function apply(next: UsageCacheStatus, key: string, epoch: string): void {
    if (next.server_epoch !== epoch) {
      failure.value = true;
      error.value = "Core 已变化，缓存状态被丢弃。";
      return;
    }
    if (rebuilding.value) {
      pendingStatus.value = next;
      if (next.generation !== null) targetGeneration = next.generation;
      if (next.state === "ready") finishRebuild(next, key);
      else if (next.state === "failed") {
        const failedGeneration = next.generation ?? status.value?.generation ?? null;
        const failedTimezone = targetTimezone ?? timezone.value;
        rebuilding.value = false;
        fail("按当前时区重算失败，仍显示旧统计时区结果；可重试。", {
          generation: failedGeneration,
          timezone: failedTimezone,
          rebuild: true,
        });
      } else if (next.state === "missing") {
        clearTimer();
        void run({ filters: calendarFiltersOf(filters.value), timezone: targetTimezone ?? timezone.value, action: "prepare" }, key, epoch);
      } else schedulePoll();
      notify();
      return;
    }
    status.value = next;
    savedStatus.set(key, next);
    // A cache that already exists for this view keeps its statistics timezone
    // as the view's timezone. It is never silently rewritten to the current
    // zone; the mismatch prompt offers an explicit rebuild instead.
    if (!savedTimezone.has(key) && next.cache_timezone !== null &&
      (next.state === "ready" || next.state === "failed" || next.state === "timezone_mismatch")) {
      timezone.value = next.cache_timezone;
      savedTimezone.set(key, next.cache_timezone);
    }
    if (next.state !== "timezone_mismatch" && next.ranges.today === "ready") {
      preparedDays.set(JSON.stringify([key, timezone.value]), localDay(timezone.value));
    }
    if (next.state === "failed") {
      fail("用量日缓存准备失败，可重试。", { generation: next.generation, timezone: timezone.value, rebuild: false });
    } else {
      failure.value = false;
      error.value = "";
      if (next.state === "ready") retryTarget = null;
    }
    if (next.state === "ready") {
      const base = `${next.cache_key}|${next.generation ?? ""}`;
      for (const kind of [...notReady]) {
        // A custom range is only released by preparing its exact interval; the
        // global custom range alone does not prove that interval is ready.
        if (!rangeReady(kind)) continue;
        const fingerprint = kind === "custom" ? `${base}|${rangeKey(customRange.value) ?? ""}` : base;
        notReady.delete(kind);
        if (retriedFingerprint !== fingerprint) {
          retriedFingerprint = fingerprint;
          readyToken.value++;
        }
      }
    }
    probeStorageDetails(next);
    schedulePoll();
    notify();
  }

  function handleError(cause: unknown, request: UsageCacheRequest): void {
    if (cause instanceof AuthError) {
      cancel();
      options.onAuthError();
      return;
    }
    if (cause instanceof HttpError && cause.status === 404) {
      // An older Core without the cache route keeps the existing direct reads.
      supported.value = false;
      status.value = null;
      pendingStatus.value = null;
      rebuilding.value = false;
      failure.value = false;
      error.value = "";
      notify();
      return;
    }
    const wasRebuilding = rebuilding.value || request.action === "rebuild";
    if (rebuilding.value) rebuilding.value = false;
    if (cause instanceof HttpError && cause.status === 409) {
      fail("缓存任务已更换，需要重新准备这个视图。", {
        generation: null,
        timezone: request.timezone,
        rebuild: wasRebuilding,
      });
      notify();
      return;
    }
    fail("用量日缓存暂不可用，可重试。", {
      generation: null,
      timezone: request.timezone,
      rebuild: wasRebuilding,
    });
    notify();
  }

  async function run(request: UsageCacheRequest, key: string, epoch: string, bestEffort = false): Promise<UsageCacheStatus | null> {
    if (!readable()) { notify(); return null; }
    const op = ++ticket;
    const wasRebuilding = rebuilding.value;
    abortCurrent();
    // An authoritative read supersedes the waiting attribution phase; a new
    // ready reply re-arms it with the attempts this generation already used.
    if (!bestEffort) clearDetailTimer();
    if (preparedRange.value?.generation === undefined) preparedRange.value = null;
    const requestedRange = rangeKey(request.range);
    const requestedGeneration = request.generation ?? null;
    const claimsPreparation = request.action === "prepare";
    if (claimsPreparation && requestedRange !== undefined) {
      preparedRange.value = { key: requestedRange, timezone: request.timezone };
    }
    const controller = new AbortController();
    abort = controller;
    busy = true;
    try {
      const result = await readUsageCache(
        { baseUrl: CONTROL_URL, token: "rust-owned", fetch: options.fetch, signal: controller.signal },
        request,
      );
      if (!alive || op !== ticket || controller.signal.aborted || key !== viewKey.value || epoch !== identity()) return null;
      if (requestedRange !== undefined) {
        if (requestedRange !== rangeKey(customRange.value)) return null;
        // A read reports the job's last prepared interval, which has no range
        // in its payload. Only apply it while the preparation that issued it is
        // still the current one; otherwise it could release another window.
        if (request.action === "read" && !wasRebuilding &&
          (matchingRange.value?.generation ?? null) !== requestedGeneration) return null;
      }
      supported.value = true;
      if (claimsPreparation && requestedRange !== undefined && result.server_epoch === epoch) {
        preparedRange.value = { key: requestedRange, generation: result.generation, timezone: request.timezone };
      }
      if (bestEffort) applyProbe(result, key);
      else apply(result, key, epoch);
      return result;
    } catch (cause) {
      if (!alive || op !== ticket || controller.signal.aborted || key !== viewKey.value || epoch !== identity()) return null;
      if (requestedRange !== undefined && requestedRange !== rangeKey(customRange.value)) return null;
      // Storage attribution is optional and measured after the fact. A failed
      // follow-up must leave the ready view, retry target and polling untouched;
      // the next bounded phase waits for the backend's failed-detail cache.
      if (bestEffort && !(cause instanceof AuthError)) {
        if (status.value !== null) probeStorageDetails(status.value);
        return null;
      }
      handleError(cause, request);
      return null;
    } finally {
      if (op === ticket) {
        busy = false;
        if (preparedRange.value?.generation === undefined) preparedRange.value = null;
        // A details probe holds the same busy gate, so a summary invalidation
        // queued behind it must still start its repair when the probe ends.
        flushInvalidations();
        // A discarded reply cannot schedule its successor through apply().
        // Probe the current selection without consulting the old status.
        if (!busy && requestedRange !== undefined && requestedRange !== rangeKey(customRange.value)) schedulePoll(true);
      }
      notify();
    }
  }

  async function readStatus(autoPrepare: boolean, bestEffort = false): Promise<void> {
    if (!readable() || busy) return;
    const key = viewKey.value, epoch = identity();
    const zone = rebuilding.value ? targetTimezone ?? timezone.value : timezone.value;
    const request: UsageCacheRequest = {
      filters: calendarFiltersOf(filters.value),
      timezone: zone,
      action: "read",
    };
    // A rebuild owns a new generation for the target zone. Poll it with that
    // identity so the old view is never compared as a timezone mismatch and a
    // replaced job is surfaced instead of polled forever.
    if (rebuilding.value && targetGeneration !== null) request.generation = targetGeneration;
    else if (customRange.value) {
      // A range-less read describes whichever interval the job prepared last.
      // Send the selected interval so a reply for a superseded selection is
      // dropped instead of releasing the new window.
      request.range = { ...customRange.value };
      if (matchingRange.value?.generation) request.generation = matchingRange.value.generation;
    }
    const op = ticket + 1;
    const result = await run(request, key, epoch, bestEffort);
    if (result === null || !alive || op !== ticket || key !== viewKey.value || epoch !== identity() || result.server_epoch !== epoch) return;
    if (bestEffort || !autoPrepare || rebuilding.value || zone !== timezone.value) return;
    const day = localDay(zone);
    const preparationKey = JSON.stringify([key, zone]);
    const needsDay = day !== "" && preparedDays.get(preparationKey) !== day &&
      result.state !== "failed" && result.state !== "timezone_mismatch";
    if ((result.state === "missing" && !preparedKeys.has(key)) || needsDay) {
      preparedKeys.add(key);
      if (day !== "") preparedDays.set(preparationKey, day);
      clearTimer();
      await run({ filters: calendarFiltersOf(filters.value), timezone: zone, action: "prepare" }, key, epoch);
    }
  }

  function startView(): void {
    ticket++;
    abortCurrent();
    clearTimer();
    clearDetailTimer();
    busy = false;
    const key = viewKey.value;
    startedKey = key;
    timezone.value = savedTimezone.get(key) ?? currentZone();
    status.value = savedStatus.get(key) ?? null;
    pendingStatus.value = null;
    rebuilding.value = false;
    targetTimezone = null;
    targetGeneration = null;
    retriedFingerprint = "";
    notReady.clear();
    queuedInvalidations.clear();
    preparedRange.value = null;
    failure.value = status.value?.state === "failed";
    error.value = failure.value ? "用量日缓存准备失败，可重试。" : "";
    retryTarget = failure.value && status.value
      ? { generation: status.value.generation, timezone: timezone.value, rebuild: false }
      : null;
    if (readable()) void readStatus(true);
    else notify();
  }

  async function ensure(kind: UsageCacheRangeKey, range?: UsageCacheRange): Promise<boolean> {
    if (!supported.value) return true;
    if (!readable()) return false;
    const key = viewKey.value, epoch = identity();
    if (status.value === null && startedKey !== key) {
      startedKey = key;
      void readStatus(true);
    }
    const expectedRange = rangeKey(range);
    while (alive && readable() && viewKey.value === key) {
      if (!supported.value) return true;
      if (rebuilding.value) return false;
      if (kind === "custom" && expectedRange !== rangeKey(customRange.value)) return false;
      const state = rangeState(kind);
      if (state === "failed" || failure.value) return false;
      if (kind === "custom" && range && rangeState("14d") === "ready" &&
        (matchingRange.value === null || (matchingRange.value.generation !== undefined && matchingRange.value.generation !== status.value?.generation))) {
        clearTimer();
        await run({
          filters: calendarFiltersOf(filters.value),
          timezone: timezone.value,
          action: "prepare",
          range,
        }, key, epoch);
        continue;
      }
      if (rangeReady(kind)) return true;
      await change();
    }
    return false;
  }

  async function rebuild(): Promise<string | null> {
    if (!supported.value || rebuilding.value) return null;
    const key = viewKey.value, epoch = identity();
    const target = currentTimezone.value;
    targetTimezone = target;
    rebuilding.value = true;
    pendingStatus.value = null;
    failure.value = false;
    error.value = "";
    retryTarget = null;
    clearTimer();
    const result = await run({
      filters: calendarFiltersOf(filters.value),
      timezone: target,
      action: "rebuild",
    }, key, epoch);
    if (result === null) return null;
    if (rebuilding.value) targetGeneration = result.generation ?? null;
    while (alive && rebuilding.value && viewKey.value === key) await change();
    if (!alive || viewKey.value !== key) return null;
    const zone = status.value?.cache_timezone ?? null;
    return zone === target ? target : null;
  }

  async function retry(): Promise<string | null> {
    const target = retryTarget;
    if (target === null) return null;
    const key = viewKey.value, epoch = identity();
    failure.value = false;
    error.value = "";
    retryTarget = null;
    if (target.rebuild) {
      rebuilding.value = true;
      pendingStatus.value = null;
      targetTimezone = target.timezone;
      clearTimer();
    }
    const request: UsageCacheRequest = target.generation === null
      ? target.rebuild
        ? { filters: calendarFiltersOf(filters.value), timezone: target.timezone, action: "rebuild" }
        : { filters: calendarFiltersOf(filters.value), timezone: target.timezone, action: "prepare" }
      : { filters: calendarFiltersOf(filters.value), timezone: target.timezone, action: "retry", generation: target.generation };
    const result = await run(request, key, epoch);
    if (result === null) return null;
    if (target.rebuild && rebuilding.value) targetGeneration = result.generation ?? null;
    if (!target.rebuild) return null;
    while (alive && rebuilding.value && viewKey.value === key) await change();
    if (!alive || viewKey.value !== key) return null;
    return status.value?.cache_timezone === target.timezone ? target.timezone : null;
  }

  function prepareInvalidated(kind: UsageCacheRangeKey): Promise<UsageCacheStatus | null> {
    const key = viewKey.value, epoch = identity();
    const request: UsageCacheRequest = { filters: calendarFiltersOf(filters.value), timezone: timezone.value, action: "prepare" };
    if (kind === "custom" && customRange.value) request.range = { ...customRange.value };
    clearTimer();
    return run(request, key, epoch);
  }

  function flushInvalidations(): void {
    while (queuedInvalidations.size > 0 && readable() && !busy && !rebuilding.value) {
      const kind = queuedInvalidations.values().next().value as UsageCacheRangeKey;
      queuedInvalidations.delete(kind);
      if (!notReady.has(kind)) continue;
      if (kind === "custom" && customRange.value === undefined) {
        notReady.delete(kind);
        continue;
      }
      // The prepare uses the selection current at flush time, not the one that
      // was current when the summary reported the cache not ready.
      void prepareInvalidated(kind);
    }
  }

  function invalidate(kind: UsageCacheRangeKey): void {
    if (kind === "custom" && customRange.value === undefined) {
      notReady.delete(kind);
      return;
    }
    notReady.add(kind);
    if (kind === "custom") preparedRange.value = null;
    if (!readable() || busy || rebuilding.value) {
      queuedInvalidations.add(kind);
      return;
    }
    void prepareInvalidated(kind);
  }

  function summarySucceeded(): void {
    retriedFingerprint = "";
    notReady.clear();
    queuedInvalidations.clear();
  }

  function touch(): void {
    zoneTick.value++;
    // Cache identities follow the confirmed statistics timezone, never the
    // browser's unconfirmed zone.
    const day = localDay(timezone.value);
    const preparationKey = JSON.stringify([viewKey.value, timezone.value]);
    const preparedDay = preparedDays.get(preparationKey);
    if (day === "" || preparedDay === undefined || day === preparedDay ||
      !readable() || busy || rebuilding.value || !supported.value) return;
    // A new local day adds a cache identity even though the previous status
    // still says ready. Prepare it before the next 409 or stale readiness.
    preparedDays.set(preparationKey, day);
    clearTimer();
    void run({ filters: calendarFiltersOf(filters.value), timezone: timezone.value, action: "prepare" }, viewKey.value, identity());
  }

  function resume(): void {
    touch();
    if (!alive || !readable() || busy) return;
    void readStatus(true);
    schedulePoll();
  }

  function cancel(): void {
    ticket++;
    abortCurrent();
    clearTimer();
    clearDetailTimer();
    busy = false;
    if (preparedRange.value?.generation === undefined) preparedRange.value = null;
    notify();
  }

  watch(viewKey, () => startView(), { flush: "sync" });
  watch(() => filters.value.time, () => {
    retriedFingerprint = "";
    notify();
  }, { deep: true, flush: "sync" });
  watch(() => options.identity(), (next, previous) => {
    if (next === previous) return;
    savedStatus.clear();
    savedTimezone.clear();
    preparedKeys.clear();
    preparedDays.clear();
    detailsProbed.clear();
    startView();
  }, { flush: "sync" });
  watch(() => options.active(), on => {
    if (!on) { cancel(); return; }
    resume();
  }, { flush: "sync" });

  onMounted(() => startView());
  onUnmounted(() => {
    alive = false;
    cancel();
  });

  return {
    status, timezone, currentTimezone, mismatch, supported,
    rebuilding, failure, failed, preparing, progress, error, storage, readyToken, touch,
    rangeState, rangeReady, rangeLoading, ensure, rebuild, retry, invalidate, summarySucceeded, resume, cancel,
  };
}
