<script setup lang="ts">
import { computed, nextTick, ref, toRef, useId, watch } from "vue";
import type { FetchLike } from "../control/api/client";
import type { Snapshot } from "../control/api/schema";
import type { UsageBucket, UsageQuery, UsageSelector, UsageTimeKind } from "../control/usage-types";
import type { UsageFlow } from "../composables/useUsage";
import type { UsageExportController } from "../composables/useUsageExport";
import { useUsageHeatmap } from "../composables/useUsageHeatmap";
import {
  usageAutoBucket, usageClock, usageDateClock, usageDetailRetentionText, usageInstantFromLocal, usageInstantInZone,
  usageLocalInputInZone, usageOffsetFromInstant, usageOffsetOptions, usageOverlapsDetail, usageProviderName,
  usageRangeText, usageSelectorFromValue, usageSelectorLabel, usageSelectorValue, usageStorageSummary, usageWithinDetail,
} from "../control/usage-display";
import { sanitize } from "../control/display";
import SegmentedControl from "../components/SegmentedControl.vue";
import StatusTag from "../components/StatusTag.vue";
import UsageHeatmap from "../components/UsageHeatmap.vue";
import UsageOverview from "../components/UsageOverview.vue";
import QuotaValueCurrent from "../components/usage/QuotaValueCurrent.vue";
import QuotaExpiringTable from "../components/usage/QuotaExpiringTable.vue";
import QuotaValueHistory from "../components/usage/QuotaValueHistory.vue";
import UsageConcurrencyDay from "../components/usage/UsageConcurrencyDay.vue";
import UsageConcurrencyLevels from "../components/usage/UsageConcurrencyLevels.vue";
import UsageValueAccounts from "../components/usage/UsageValueAccounts.vue";
import { useQuotaValue, type QuotaValueUnit } from "../composables/useQuotaValue";
import { useQuotaExpiring } from "../composables/useQuotaExpiring";
import { routingExtensions } from "../control/routing-extensions";
import { useUsageConcurrency } from "../composables/useUsageConcurrency";
import { useUsageValue } from "../composables/useUsageValue";
import HistoryRequests from "./HistoryRequests.vue";
import type { ConfigDocument } from "../control/config-client";

const props = defineProps<{ snapshot: Snapshot | null; connected: boolean; fetch: FetchLike; flow: UsageFlow; exporter: UsageExportController; document?: ConfigDocument | null; now?: number; usdRequest?: boolean }>();
const emit = defineEmits<{ navigate: [page: "connections"]; "usd-consumed": [] }>();

const flow = props.flow;
const { filters, summary, phase, error } = flow;
const cache = flow.cache;
const heatmap = useUsageHeatmap(filters, toRef(props, "snapshot"), toRef(props, "connected"), props.fetch);

type UsageView = "detail" | "quota" | "concurrency";
type QuotaDisplayState = "idle" | "loading" | "ready" | "stale" | "disconnected" | "unsupported" | "empty" | "no-data" | "insufficient" | "error";
type ConcurrencyDisplayState = "idle" | "loading" | "ready" | "stale" | "disconnected" | "unsupported" | "empty" | "error";
const usageView = ref<UsageView>("detail");
const usageViewOptions = [{ value: "detail", label: "明细" }, { value: "quota", label: "USD" }, { value: "concurrency", label: "并行速度" }];
const quotaUnitOptions = [{ value: "money", label: "按钱" }, { value: "tokens", label: "按 token" }];
const quotaActive = computed(() => usageView.value === "quota");
const quota = useQuotaValue({
  snapshot: toRef(props, "snapshot"),
  fetch: props.fetch,
  active: quotaActive,
  connected: toRef(props, "connected"),
});
const usageValue = useUsageValue({
  snapshot: toRef(props, "snapshot"),
  fetch: props.fetch,
  active: quotaActive,
  connected: toRef(props, "connected"),
});
// The expiring-quota table is gated by the routing extensions capability and
// is a display-only read of the Core's already cached quota report. App loads
// the shared declaration on each connection identity, so this page reads it
// rather than issuing a second extensions request.
const quotaExpiringGate = toRef(routingExtensions, "quota_expiring");
const quotaExpiring = useQuotaExpiring({
  fetch: props.fetch,
  active: quotaActive,
  connected: toRef(props, "connected"),
  enabled: quotaExpiringGate,
});
const quotaExpiringEnabled = computed(() => quotaExpiringGate.value && quotaExpiring.phase.value !== "unsupported");
const quotaExpiringNow = computed(() => props.now ?? Date.now());
// A notification may arrive before this page mounts (first mount) or while it
// is already open. The intent is one-shot: consume it on either path and let
// App clear its pending flag so a later remount does not reopen USD.
watch(() => props.usdRequest === true, requested => {
  if (!requested) return;
  usageView.value = "quota";
  emit("usd-consumed");
}, { immediate: true, flush: "post" });
// The estimate list shares the tab but not the quota request/error state: an
// older Core without the additive route must leave the quota cards untouched.
const quotaTimeZone = computed(() => filters.value.time.timezone);
const quotaWindowOptions = computed(() => quota.windows.value.map(window => ({ value: window.value, label: window.label })));
const quotaState = computed<QuotaDisplayState>(() => {
  if (!props.connected) return quota.detail.value ? "stale" : "disconnected";
  switch (quota.phase.value) {
    case "unsupported": return "unsupported";
    case "error": return "error";
    case "stale": return "stale";
    case "empty": return "empty";
    case "no_data": return "no-data";
    case "loading": return "loading";
    case "idle": return quota.loading.value ? "loading" : "idle";
    default: break;
  }
  const detail = quota.detail.value;
  // The current-cycle card owns the conclusion chip when it has a cycle; this
  // page-level copy only explains a missing current cycle that B itself marked
  // insufficient, without re-judging the conclusion.
  if (detail && detail.current === null && detail.estimate.conclusion === "insufficient") return "insufficient";
  return detail ? "ready" : "idle";
});
const quotaStatusText = computed(() => {
  switch (quotaState.value) {
    case "disconnected": return "未连接";
    case "loading": return "正在加载额度价值…";
    case "unsupported": return "更新 Core 后可用";
    case "empty": return "没有支持额度查询的账号";
    case "no-data": return "开始记录后，用过一个周期才有数据";
    case "insufficient": return "数据还不够";
    case "error": return quota.error.value || "额度价值暂时不可用";
    case "stale": return props.connected ? (quota.error.value || "数据已过期，显示上次读取的结果。") : "未连接";
    case "ready": return quota.loading.value ? "正在更新额度价值…" : "";
    default: return "";
  }
});
const quotaHasFreshShape = computed(() => {
  const detail = quota.detail.value;
  return detail !== null && (detail.current !== null || detail.cycles.length > 0);
});
const quotaTimestamp = computed(() => {
  if (!quotaHasFreshShape.value) return "";
  const at = quota.asOf.value ?? quota.readAt.value;
  if (at === null) return "";
  const stamp = `${usageDateClock(at, quotaTimeZone.value)}（${sanitize(quotaTimeZone.value)}）`;
  return quotaState.value === "stale" ? `上次读取 ${stamp} · 数据已过时` : `更新于 ${stamp}`;
});
const quotaHasData = computed(() => quota.detail.value !== null && quotaHasFreshShape.value);
const quotaRefreshDisabled = computed(() => !props.connected || quota.loading.value || usageValue.loading.value);

const concurrencyActive = computed(() => usageView.value === "concurrency");
const concurrencyTimeZone = computed(() => filters.value.time.timezone);
const concurrency = useUsageConcurrency({
  snapshot: toRef(props, "snapshot"),
  fetch: props.fetch,
  active: concurrencyActive,
  connected: toRef(props, "connected"),
  timeZone: concurrencyTimeZone,
});
const concurrencyState = computed<ConcurrencyDisplayState>(() => {
  if (!props.connected) return concurrency.detail.value ? "stale" : "disconnected";
  switch (concurrency.phase.value) {
    case "unsupported": return "unsupported";
    case "error": return "error";
    case "stale": return "stale";
    case "empty": return "empty";
    case "loading": return "loading";
    case "idle": return concurrency.loading.value ? "loading" : "idle";
    default: break;
  }
  return concurrency.detail.value ? "ready" : "idle";
});
const concurrencyStatusText = computed(() => {
  switch (concurrencyState.value) {
    case "disconnected": return "未连接";
    case "loading": return "正在加载并行速度…";
    case "unsupported": return "更新 Core 后可用";
    case "empty": return "近 72 小时没有上游请求";
    case "error": return concurrency.error.value || "并行速度暂时不可用";
    case "stale": return props.connected ? (concurrency.error.value || "数据已过期，显示上次读取的结果。") : "未连接";
    case "ready": return concurrency.loading.value ? "正在更新并行速度…" : "";
    default: return "";
  }
});
const concurrencyHasData = computed(() => concurrency.detail.value !== null);
const concurrencyRefreshDisabled = computed(() => !props.connected || concurrency.discovering.value);
const concurrencyTimestamp = computed(() => {
  if (!concurrency.detail.value) return "";
  const at = concurrency.asOf.value ?? concurrency.readAt.value;
  if (at === null) return "";
  const stamp = `${usageDateClock(at, concurrencyTimeZone.value)}（${sanitize(concurrencyTimeZone.value)}）`;
  return concurrencyState.value === "stale" ? `上次读取 ${stamp} · 数据已过时` : `更新于 ${stamp}`;
});
const detailRefreshDisabled = computed(() => !props.connected || phase.value === "loading" || phase.value === "unsupported" || phase.value === "auth_error" || cache.rebuilding.value);
const refreshDisabled = computed(() => usageView.value === "quota"
  ? quotaRefreshDisabled.value
  : usageView.value === "concurrency"
    ? concurrencyRefreshDisabled.value
    : detailRefreshDisabled.value);
function setUsageView(value: string): void {
  if (value === "detail" || value === "quota" || value === "concurrency") usageView.value = value;
}
function setQuotaAccount(event: Event): void {
  quota.selectAccount((event.target as HTMLSelectElement).value);
}
function setQuotaUnit(value: string): void {
  quota.setUnit(value as QuotaValueUnit);
}
function setConcurrencyAccount(event: Event): void {
  concurrency.selectAccount((event.target as HTMLSelectElement).value);
}
function refresh(): Promise<unknown> {
  if (usageView.value === "quota") return Promise.all([quota.refresh(), usageValue.refresh()]);
  if (usageView.value === "concurrency") return concurrency.refresh();
  return Promise.all([flow.refresh(), heatmap.refresh()]);
}

const timezone = computed(() => filters.value.time.timezone);
const currentTimezone = computed(() => cache.currentTimezone.value);
const timezoneText = computed(() => currentTimezone.value === timezone.value
  ? `本机时间（${sanitize(timezone.value)}）`
  : `统计时区 ${sanitize(timezone.value)} · 当前时区 ${sanitize(currentTimezone.value)}`);

const cacheProgress = computed(() => cache.progress.value);
const cacheUpdating = computed(() => cache.preparing.value);
const cacheMismatch = computed(() => cache.mismatch.value && cache.supported.value);
const cacheFailed = computed(() => cache.failed.value && cache.supported.value);
const storageSummary = computed(() => usageStorageSummary(cache.storage.value));
const storageTooltipId = `usage-storage-${useId()}`;
const storageLabelId = `${storageTooltipId}-label`;
const storageDismissed = ref(false);
const RING_CIRCUMFERENCE = 2 * Math.PI * 6;
const ringDash = computed(() => {
  const progress = cacheProgress.value;
  return progress === null ? undefined : `${progress.ratio * RING_CIRCUMFERENCE} ${RING_CIRCUMFERENCE}`;
});
const customRangeSelected = computed(() => filters.value.time.kind === "custom" && !!filters.value.time.from && !!filters.value.time.to);
const timeOptions = computed(() => {
  const customBusy = customRangeSelected.value && cache.rangeLoading("custom");
  return [
    { value: "today", label: "今日", disabled: !cache.rangeReady("today"), busy: cache.rangeLoading("today") },
    { value: "7d", label: "7 天", disabled: !cache.rangeReady("7d"), busy: cache.rangeLoading("7d") },
    { value: "14d", label: "14 天", disabled: !cache.rangeReady("14d"), busy: cache.rangeLoading("14d") },
    // Without a concrete custom interval the tab stays usable for editing;
    // only a selected interval that is actually pending shows the busy glyph.
    { value: "custom", label: "自选", disabled: !cache.rangeReady("14d") || customBusy, busy: customBusy },
  ];
});
const timeSegment = computed(() => flow.drillOrigin.value?.time.kind ?? filters.value.time.kind);

const statusLabels: Record<string, string> = { completed: "已完成", failed: "失败", cancelled: "已取消", interrupted: "已中断", inflight: "进行中" };
const statusOptions = Object.entries(statusLabels);

const providerOptions = computed(() => selectorOptions(
  (props.snapshot?.providers ?? []).map(provider => ({ id: provider.id, label: provider.name || provider.id })),
  filters.value.provider,
));
const endpointOptions = computed(() => selectorOptions(
  (props.snapshot?.endpoints ?? []).map(endpoint => ({ id: endpoint.id, label: endpoint.id })),
  filters.value.endpoint,
));
const modelOptions = computed(() => {
  const values = new Set<string>();
  for (const endpoint of props.snapshot?.endpoints ?? []) values.add(endpoint.model);
  for (const provider of props.snapshot?.providers ?? []) for (const model of provider.models) values.add(model.id);
  return selectorOptions([...values].map(id => ({ id, label: id })), filters.value.model);
});

function selectorOptions(items: { id: string; label: string }[], current: UsageSelector): { value: string; label: string }[] {
  const options: { value: string; label: string }[] = [{ value: "all", label: "全部" }, { value: "unknown", label: "未知" }];
  const seen = new Set<string>();
  for (const item of items) {
    if (seen.has(item.id)) continue;
    seen.add(item.id);
    options.push({ value: `key:${item.id}`, label: sanitize(item.label) });
  }
  if (current.mode === "key" && current.key && !seen.has(current.key)) options.push({ value: `key:${current.key}`, label: `${sanitize(current.key)}（已不在配置中）` });
  if (current.mode === "other") options.push({ value: "other", label: usageSelectorLabel(current) });
  return options;
}

function cloneQuery(): UsageQuery {
  return JSON.parse(JSON.stringify(filters.value)) as UsageQuery;
}
function updateQuery(patch: Partial<UsageQuery>): void {
  const next = cloneQuery();
  Object.assign(next, patch);
  flow.setFilters(next, true);
}
function setSelector(dimension: "endpoint" | "provider" | "model", value: string): void {
  const next = usageSelectorFromValue(value, filters.value[dimension]);
  if (usageSelectorValue(next) === usageSelectorValue(filters.value[dimension])) return;
  updateQuery({ [dimension]: next });
}
function setStatus(value: string): void {
  const next = cloneQuery();
  if (value) next.status = value as UsageQuery["status"]; else delete next.status;
  flow.setFilters(next, true);
}
function setError(value: string, immediate = false): void {
  const next = cloneQuery();
  const text = value.trim();
  if (text) next.error_code = text; else delete next.error_code;
  flow.setFilters(next, immediate);
}
function setSession(value: string, immediate = false): void {
  const next = cloneQuery();
  const text = value.trim();
  if (text) next.session_hash = text; else delete next.session_hash;
  flow.setFilters(next, immediate);
}
const bucketChoice = computed(() => flow.bucketAuto.value ? "auto" : filters.value.bucket);
// An hour series stays bounded to fourteen days; a manual hour choice on a
// longer custom range is coerced to day instead of sending a request Core
// rejects. The span limits mirror Core's usageSpanLimit for each bucket.
const HOUR_MS = 60 * 60 * 1000;
const MAX_HOUR_BUCKET_SPAN_MS = 14 * 24 * HOUR_MS;
const MAX_DAY_BUCKET_SPAN_MS = 1000 * 24 * HOUR_MS;
function requiresDay(time: UsageQuery["time"]): boolean {
  return time.kind === "custom" && !!time.from && !!time.to &&
    Date.parse(time.to) - Date.parse(time.from) > MAX_HOUR_BUCKET_SPAN_MS;
}
function setBucket(value: string): void {
  flow.bucketAuto.value = value === "auto";
  const time = filters.value.time;
  const bucket = value === "auto" ? usageAutoBucket(time) : value === "day" || requiresDay(time) ? "day" : "hour";
  if (bucket !== filters.value.bucket) updateQuery({ bucket });
}
function setSort(value: UsageQuery["sort"]): void {
  if (value !== filters.value.sort) updateQuery({ sort: value });
}

const errorDraft = ref(filters.value.error_code ?? "");
const sessionDraft = ref(filters.value.session_hash ?? "");
watch(() => [filters.value.error_code, filters.value.session_hash] as const, ([code, session]) => {
  errorDraft.value = code ?? "";
  sessionDraft.value = session ?? "";
});

// Choosing a range ends any drill-down and returns the bucket to automatic.
function setTimeKind(kind: string): void {
  const current = filters.value.time;
  const drilled = flow.drillOrigin.value !== null;
  if (!drilled && current.kind === kind) return;
  flow.drillOrigin.value = null;
  flow.bucketAuto.value = true;
  if (kind !== "custom") {
    const time = { kind: kind as Exclude<UsageTimeKind, "custom">, timezone: current.timezone };
    updateQuery({ time, bucket: usageAutoBucket(time) });
    return;
  }
  const resolved = flow.summaryResolvedQuery.value;
  const now = Date.now();
  const time = resolved?.time.kind === "custom" ? { ...resolved.time } : {
    kind: "custom" as const, timezone: current.timezone,
    from: usageInstantInZone(now - 60 * 60 * 1000, current.timezone),
    to: usageInstantInZone(now, current.timezone),
  };
  updateQuery({ time, bucket: usageAutoBucket(time) });
}

const customFrom = ref(""), customTo = ref(""), fromOffset = ref("+00:00"), toOffset = ref("+00:00"), customError = ref("");
const fromChoicePending = ref(false), toChoicePending = ref(false);
const fromOffsetOptions = computed(() => usageOffsetOptions(customFrom.value, timezone.value));
const toOffsetOptions = computed(() => usageOffsetOptions(customTo.value, timezone.value));
// The explicit range follows the rolling 1000*24h history window, measured
// back from the moment it is edited. The start may use the whole local day
// that contains the cutoff; the end must be strictly after the cutoff.
const retentionFromMin = () => `${usageLocalInputInZone(Date.now() - MAX_DAY_BUCKET_SPAN_MS, timezone.value).slice(0, 10)}T00:00`;
const retentionToMin = () => usageLocalInputInZone(Date.now() - MAX_DAY_BUCKET_SPAN_MS + 60 * 1000, timezone.value);
function syncCustomDraft(): void {
  const time = filters.value.time;
  if (time.kind !== "custom" || !time.from || !time.to) return;
  customFrom.value = usageLocalInputInZone(Date.parse(time.from), time.timezone);
  customTo.value = usageLocalInputInZone(Date.parse(time.to), time.timezone);
  fromOffset.value = usageOffsetFromInstant(time.from);
  toOffset.value = usageOffsetFromInstant(time.to);
  if (!fromOffsetOptions.value.some(option => option.value === fromOffset.value)) fromOffset.value = fromOffsetOptions.value[0]?.value ?? fromOffset.value;
  if (!toOffsetOptions.value.some(option => option.value === toOffset.value)) toOffset.value = toOffsetOptions.value[0]?.value ?? toOffset.value;
  fromChoicePending.value = false; toChoicePending.value = false; customError.value = "";
}
watch(() => JSON.stringify(filters.value.time), syncCustomDraft, { immediate: true });

function changeFrom(event: Event): void {
  customFrom.value = (event.target as HTMLInputElement).value;
  fromChoicePending.value = fromOffsetOptions.value.length > 1;
  applyCustom();
}
function changeTo(event: Event): void {
  customTo.value = (event.target as HTMLInputElement).value;
  toChoicePending.value = toOffsetOptions.value.length > 1;
  applyCustom();
}
function changeFromOffset(): void { fromChoicePending.value = false; applyCustom(); }
function changeToOffset(): void { toChoicePending.value = false; applyCustom(); }
function applyCustom(): void {
  const fromOptions = fromOffsetOptions.value, toOptions = toOffsetOptions.value;
  if (!fromOptions.length || !toOptions.length) {
    customError.value = !fromOptions.length ? "起始时间在这个时区不存在（夏令时跳过了这一小时），请调整。" : "结束时间在这个时区不存在（夏令时跳过了这一小时），请调整。";
    return;
  }
  if (fromChoicePending.value || toChoicePending.value) {
    customError.value = "这个时间因夏令时出现了两次，请选择对应的时差。";
    return;
  }
  if (!fromOptions.some(option => option.value === fromOffset.value)) fromOffset.value = fromOptions[0]!.value;
  if (!toOptions.some(option => option.value === toOffset.value)) toOffset.value = toOptions[0]!.value;
  const from = usageInstantFromLocal(customFrom.value, fromOffset.value);
  const to = usageInstantFromLocal(customTo.value, toOffset.value);
  const fromMs = from ? Date.parse(from) : Number.NaN;
  const toMs = to ? Date.parse(to) : Number.NaN;
  if (!from || !to || fromMs >= toMs) {
    customError.value = "请填写有效的起止时间，起始要早于结束。";
    return;
  }
  if (toMs - fromMs > MAX_DAY_BUCKET_SPAN_MS) {
    customError.value = "自选范围最多 1000 天，请调整。";
    return;
  }
  const nowMs = Date.now(), cutoffMs = nowMs - MAX_DAY_BUCKET_SPAN_MS;
  const cutoffDay = usageLocalInputInZone(cutoffMs, timezone.value).slice(0, 10);
  const fromDay = usageLocalInputInZone(fromMs, timezone.value).slice(0, 10);
  if (toMs <= cutoffMs || fromDay < cutoffDay) {
    customError.value = "自选范围超出最近 1000 天的保留范围，请调整。";
    return;
  }
  if (toMs > nowMs) {
    customError.value = "结束时间不能晚于现在。";
    return;
  }
  customError.value = "";
  const timezoneValue = timezone.value;
  if (from === filters.value.time.from && to === filters.value.time.to && timezoneValue === filters.value.time.timezone) return;
  const time = { kind: "custom" as const, timezone: timezoneValue, from, to };
  // A manual hour choice is not sent for a span Core would reject; the same
  // coercion as setBucket keeps the selection usable after editing the range.
  const bucket = flow.bucketAuto.value ? usageAutoBucket(time) : requiresDay(time) ? "day" : filters.value.bucket;
  updateQuery({ time, bucket });
}

function restoreDrill(): void {
  const origin = flow.drillOrigin.value;
  if (!origin) return;
  flow.drillOrigin.value = null;
  updateQuery({ time: { ...origin.time }, bucket: origin.bucket });
}
const calendarDrillNotice=ref("");
const detailNotice = ref("");
watch(filters,()=>{calendarDrillNotice.value="";detailNotice.value=""},{flush:"sync"});
function detailAllows(fromMs: number, toMs: number): boolean {
  return summary.value === null || usageOverlapsDetail(fromMs, toMs, summary.value.coverage);
}
function drillCalendar(bucket:UsageBucket,partial=false):void {
  if (!flow.viewCurrent.value) return;
  if (!detailAllows(bucket.from_ms, bucket.to_ms)) {
    detailNotice.value = "该日期早于逐请求明细保留范围，只能查看统计。";
    return;
  }
  detailNotice.value = "";
  drillBucket(bucket);
  calendarDrillNotice.value=partial?"列表仅含尚存明细，其数量可能小于日汇总。":"";
}
function drillBucket(bucket: UsageBucket): void {
  if (!flow.viewCurrent.value) return;
  if (!detailAllows(bucket.from_ms, bucket.to_ms)) {
    detailNotice.value = "该时间桶早于逐请求明细保留范围，只能查看统计，不能下钻到请求列表。";
    return;
  }
  detailNotice.value = "";
  const current = filters.value;
  if (!flow.drillOrigin.value) flow.drillOrigin.value = { time: { ...current.time }, bucket: current.bucket };
  const zone = current.time.timezone;
  const time = { kind: "custom" as const, timezone: zone, from: usageInstantInZone(bucket.from_ms, zone), to: usageInstantInZone(bucket.to_ms, zone) };
  updateQuery({ time, bucket: flow.bucketAuto.value ? usageAutoBucket(time) : current.bucket });
}
function toggleRank(dimension: "endpoint" | "provider" | "model", selector: UsageSelector): void {
  if (!flow.viewCurrent.value) return;
  const same = JSON.stringify(filters.value[dimension]) === JSON.stringify(selector);
  updateQuery({ [dimension]: same ? { mode: "all" } : JSON.parse(JSON.stringify(selector)) as UsageSelector });
}
const listAnchor = ref<HTMLElement | null>(null);
function showFailed(): void {
  // The failed count belongs to the preserved previous view while a new
  // filter is loading; drill actions share the same gate as ranks and buckets.
  if (!flow.viewCurrent.value) return;
  setStatus("failed");
  void nextTick(() => listAnchor.value?.scrollIntoView?.({ block: "start" }));
}

type FilterChip = { key: string; label: string; clear(): void };
const selectorName = (key: "endpoint" | "provider" | "model", selector: UsageSelector) =>
  key === "provider" && selector.mode === "key" ? usageProviderName(props.snapshot?.providers, selector.key ?? "") : usageSelectorLabel(selector);
const activeChips = computed<FilterChip[]>(() => {
  const chips: FilterChip[] = [];
  const time = filters.value.time;
  if (flow.drillOrigin.value && time.from && time.to) chips.push({ key: "time", label: `时间：${usageRangeText(time.from, time.to, time.timezone, false)}`, clear: restoreDrill });
  for (const [key, label] of [["endpoint", "路由"], ["provider", "AI 服务"], ["model", "模型"]] as const) {
    const selector = filters.value[key];
    if (selector.mode === "all") continue;
    chips.push({ key, label: `${label}：${sanitize(selectorName(key, selector))}`, clear: () => updateQuery({ [key]: { mode: "all" } }) });
  }
  if (filters.value.status) chips.push({ key: "status", label: statusLabels[filters.value.status] ?? filters.value.status, clear: () => setStatus("") });
  if (filters.value.error_code) chips.push({ key: "error", label: `错误代码：${sanitize(filters.value.error_code)}`, clear: () => setError("", true) });
  if (filters.value.session_hash) chips.push({ key: "session", label: `会话：${sanitize(filters.value.session_hash.slice(0, 12))}…`, clear: () => setSession("", true) });
  return chips;
});
function clearAllFilters(): void {
  const next = cloneQuery();
  next.endpoint = { mode: "all" }; next.provider = { mode: "all" }; next.model = { mode: "all" };
  delete next.status; delete next.error_code; delete next.session_hash;
  const origin = flow.drillOrigin.value;
  if (origin) { next.time = { ...origin.time }; next.bucket = origin.bucket; flow.drillOrigin.value = null; }
  flow.setFilters(next, true);
}

const filtersOpen = ref(false);

const rangeText = computed(() => {
  const value = summary.value;
  if (!value) return "";
  const stale = phase.value === "stale";
  const zone = value.timezone;
  const open = filters.value.time.kind !== "custom" && !stale;
  const range = usageRangeText(value.resolved_from, value.resolved_to, zone, open);
  const read = usageClock(Date.parse(value.read_finished), zone);
  return `${range} · ${timezoneText.value} · ${stale ? "上次读取" : "更新于"} ${read}`;
});
const listRange = computed(() => {
  const query = flow.listResolvedQuery.value;
  if (!query?.time.from || !query.time.to) return "请求列表尚未读取";
  const started = flow.listReadStarted.value;
  return `请求列表范围：${usageRangeText(query.time.from, query.time.to, query.time.timezone, false)}${started ? `，读取于 ${usageClock(Date.parse(started), query.time.timezone)}` : ""}`;
});
// Export never pretends older history has per-request rows. The button follows
// the scope the exporter would actually capture: a preserved previous view is
// not capturable during a filter refresh, while a same-filter summary remains a
// legitimate fallback when only the list is unavailable.
const exportable = computed(() => flow.captureExportScope() !== null);
const exportNote = computed(() => summary.value === null ? "" : usageDetailRetentionText(summary.value.coverage));
const notice = computed(() => {
  if (error.value === "用量筛选无效" && filters.value.time.kind === "14d") return "当前 Core 不支持 14 天范围，请升级 Core。";
  if (detailNotice.value) return detailNotice.value;
  if (error.value) return error.value;
  if (phase.value === "stale") return "数据已过期，显示的是上次读取的结果。";
  return "";
});
</script>

<template>
  <section class="usage-page" aria-label="用量">
    <div class="usage-toolbar">
      <div class="usage-title">
        <h1>用量</h1>
        <SegmentedControl :model-value="usageView" :options="usageViewOptions" label="用量视图" @update:model-value="setUsageView" />
        <StatusTag v-if="usageView === 'quota' && quota.trial.value" data-quota-value-trial tone="warning" title="额度价值仍在试用，估算仅供参考">试用</StatusTag>
      </div>
      <div class="usage-toolbar-actions">
        <template v-if="usageView === 'detail'">
          <SegmentedControl :model-value="timeSegment" :options="timeOptions" label="时间范围" @update:model-value="setTimeKind" />
          <button type="button" data-usage-filters :aria-expanded="filtersOpen" aria-controls="usage-filter-panel" @click="filtersOpen = !filtersOpen">筛选</button>
          <button v-if="exporter.canCancel.value" type="button" data-export-cancel :disabled="exporter.stage.value === 'cancelling'" @click="exporter.cancel">取消导出</button>
          <button v-else type="button" data-export-start :disabled="!connected || exporter.busy.value || !exportable" :title="exportable ? undefined : '当前视图尚未就绪或没有逐请求明细，暂时不能导出'" @click="exporter.start">{{ exporter.busy.value ? '导出中…' : '导出' }}</button>
        </template>
        <button type="button" data-usage-refresh :disabled="refreshDisabled" @click="refresh">刷新</button>
      </div>
    </div>
    <div v-show="usageView === 'detail'" class="usage-detail-view">
    <p v-if="rangeText" class="usage-range supporting" data-usage-overview-range data-usage-timezone>{{ rangeText }}</p>
    <p v-if="cacheUpdating" class="supporting usage-cache-progress" role="status" aria-live="polite" data-usage-cache-progress
      :data-usage-cache-rebuilding="cache.rebuilding.value ? 'true' : undefined">
      <svg class="usage-cache-ring" :class="{ 'is-indeterminate': cacheProgress === null }"
        :data-progress="cacheProgress === null ? 'indeterminate' : 'determinate'" viewBox="0 0 16 16" aria-hidden="true" focusable="false">
        <circle class="usage-cache-ring-track" cx="8" cy="8" r="6"></circle>
        <circle class="usage-cache-ring-fill" cx="8" cy="8" r="6" transform="rotate(-90 8 8)" :stroke-dasharray="ringDash"></circle>
      </svg>
      <span v-if="cache.rebuilding.value">正在按 {{ sanitize(currentTimezone) }} 重算<span v-if="cacheProgress">（{{ cacheProgress.percent }}%）</span>；完成前继续显示旧统计时区结果。</span>
      <span v-else>正在更新<span v-if="cacheProgress">{{ ` ${cacheProgress.percent}%` }}</span></span>
    </p>
    <p v-if="cacheMismatch && !cache.rebuilding.value" class="warning usage-cache-mismatch" role="status" data-usage-timezone-mismatch>
      <span>统计时区 {{ sanitize(cache.timezone.value) }}，当前时区 {{ sanitize(currentTimezone) }}。页面保留旧统计时区的明确结果，不会自动切换。</span>
      <button type="button" data-usage-cache-rebuild @click="flow.confirmCacheTimezone">按当前时区重算</button>
    </p>
    <p v-if="cacheFailed && cache.error.value" class="warning usage-notice" role="alert" data-usage-cache-error>
      <span>{{ cache.error.value }}</span>
      <button type="button" data-usage-cache-retry @click="flow.retryCache">重试</button>
    </p>
    <div v-if="storageSummary" class="supporting usage-storage" data-usage-cache-storage>
      <span class="usage-storage-trigger" tabindex="0" :aria-labelledby="storageLabelId" :aria-describedby="storageTooltipId"
        :data-dismissed="storageDismissed ? 'true' : undefined"
        @keydown.escape.stop.prevent="storageDismissed = true" @blur="storageDismissed = false">
        <span :id="storageLabelId">{{ storageSummary.label }}</span>
        <span :id="storageTooltipId" class="usage-storage-tooltip" role="tooltip">
          <span v-for="row in storageSummary.rows" :key="row.key" class="usage-storage-row">
            <span class="usage-storage-swatch" :data-storage-row="row.key" aria-hidden="true"></span>
            <span class="usage-storage-row-label">{{ row.label }}</span>
            <span class="usage-storage-row-value">{{ row.text }}</span>
          </span>
          <span class="usage-storage-total" :data-over-budget="storageSummary.overBudget ? 'true' : undefined">{{ storageSummary.total }}</span>
          <span v-if="storageSummary.note" class="usage-storage-note">{{ storageSummary.note }}</span>
        </span>
      </span>
    </div>
    <p v-if="exportNote" class="supporting" data-usage-export-note>{{ exportNote }}</p>

    <p v-if="exporter.stage.value !== 'idle'" class="usage-export-state" :data-export-stage="exporter.stage.value" :role="exporter.stage.value === 'error' ? 'alert' : 'status'" aria-live="polite">
      <span>{{ exporter.resultText.value }}</span>
      <button v-if="!exporter.busy.value" type="button" aria-label="关闭导出结果" @click="exporter.dismiss">关闭</button>
    </p>

    <div v-if="filters.time.kind==='custom' && !flow.drillOrigin.value" class="usage-custom-time">
      <label>起始<input :value="customFrom" :min="retentionFromMin()" type="datetime-local" step="60" aria-label="自选起始时间" @change="changeFrom"></label>
      <label v-if="fromOffsetOptions.length>1">起始时差<select v-model="fromOffset" aria-label="起始时差" @change="changeFromOffset"><option v-for="option in fromOffsetOptions" :key="option.value" :value="option.value">{{ option.label }}</option></select></label>
      <label>结束<input :value="customTo" :min="retentionToMin()" type="datetime-local" step="60" aria-label="自选结束时间" @change="changeTo"></label>
      <label v-if="toOffsetOptions.length>1">结束时差<select v-model="toOffset" aria-label="结束时差" @change="changeToOffset"><option v-for="option in toOffsetOptions" :key="option.value" :value="option.value">{{ option.label }}</option></select></label>
      <p v-if="customError" class="warning" role="status" data-usage-custom-error>{{ customError }}</p>
    </div>

    <div v-show="filtersOpen" id="usage-filter-panel" class="usage-filter-panel" aria-label="筛选">
      <div class="usage-filters">
        <label>路由<select data-usage-filter="endpoint" :value="usageSelectorValue(filters.endpoint)" @change="setSelector('endpoint', ($event.target as HTMLSelectElement).value)"><option v-for="option in endpointOptions" :key="option.value" :value="option.value">{{ option.label }}</option></select></label>
        <label>AI 服务<select data-usage-filter="provider" :value="usageSelectorValue(filters.provider)" @change="setSelector('provider', ($event.target as HTMLSelectElement).value)"><option v-for="option in providerOptions" :key="option.value" :value="option.value">{{ option.label }}</option></select></label>
        <label>模型<select data-usage-filter="model" :value="usageSelectorValue(filters.model)" @change="setSelector('model', ($event.target as HTMLSelectElement).value)"><option v-for="option in modelOptions" :key="option.value" :value="option.value">{{ option.label }}</option></select></label>
        <label>状态<select data-usage-filter="status" :value="filters.status ?? ''" @change="setStatus(($event.target as HTMLSelectElement).value)"><option value="">全部</option><option v-for="[value, label] in statusOptions" :key="value" :value="value">{{ label }}</option></select></label>
        <label>错误代码<input :value="errorDraft" data-usage-filter="error" maxlength="64" aria-label="错误代码" @change="setError(($event.target as HTMLInputElement).value)"></label>
        <label>会话<input :value="sessionDraft" data-usage-filter="session" maxlength="64" aria-label="会话" @change="setSession(($event.target as HTMLInputElement).value)"></label>
      </div>
      <fieldset class="usage-display-options"><legend>显示</legend><div class="usage-filters">
        <label>时间桶<select data-usage-bucket :value="bucketChoice" @change="setBucket(($event.target as HTMLSelectElement).value)"><option value="auto">自动</option><option value="hour" :disabled="requiresDay(filters.time)">小时</option><option value="day">日</option></select></label>
        <label>排行依据<select data-usage-sort :value="filters.sort" @change="setSort(($event.target as HTMLSelectElement).value as UsageQuery['sort'])"><option value="tokens">Token</option><option value="dispatch">已确认派发</option></select></label>
      </div></fieldset>
    </div>

    <div v-if="activeChips.length" class="usage-chips" aria-label="当前筛选">
      <button v-for="chip in activeChips" :key="chip.key" type="button" :aria-label="`清除筛选：${chip.label}`" @click="chip.clear">{{ chip.label }} ×</button>
      <button type="button" class="usage-chip-clear" data-usage-clear-filters @click="clearAllFilters">清除筛选</button>
    </div>

    <p v-if="notice" class="warning usage-notice" role="alert" data-usage-error>{{ notice }}</p>

    <UsageOverview :summary="summary" :phase="phase" :summary-loading="flow.summaryLoading.value" :snapshot="snapshot" :filters="filters" :filtered="activeChips.length > 0" :list-range="listRange"
      @rank="toggleRank" @bucket="drillBucket" @blocked="detailNotice = $event" @failed="showFailed" @clear="clearAllFilters" @connect="emit('navigate', 'connections')">
      <template #heatmap><UsageHeatmap :calendar="heatmap.calendar.value" :legacy-calendar="heatmap.legacyCalendar.value" :legacy-failed="heatmap.legacyFailed.value" :unsupported="heatmap.unsupported.value" :failed="heatmap.failed.value" :loading="heatmap.loading.value" @select="drillCalendar" /><p v-if="calendarDrillNotice" class="supporting" role="status">{{ calendarDrillNotice }}</p></template>
      <div ref="listAnchor" class="usage-list-anchor">
        <HistoryRequests v-if="snapshot" :snapshot="snapshot" :connected="connected" :fetch="fetch" :usage-flow="flow" :document="document" />
      </div>
    </UsageOverview>
    </div>

    <section v-if="usageView === 'quota'" class="usage-quota" aria-label="USD" :aria-busy="(quota.loading.value || usageValue.loading.value || quotaExpiring.loading.value) ? 'true' : 'false'" :data-quota-value-state="quotaState">
      <QuotaExpiringTable :enabled="quotaExpiringEnabled" :items="quotaExpiring.windows.value" :now="quotaExpiringNow" />
      <UsageValueAccounts :accounts="usageValue.accounts.value" :providers="snapshot?.providers" :phase="usageValue.phase.value" :error="usageValue.error.value" />
      <div v-if="quota.accounts.value.length" class="usage-quota-controls">
        <label class="usage-quota-account">账号
          <select data-quota-value-account :value="quota.selection.value?.provider ?? ''" @change="setQuotaAccount">
            <option v-for="account in quota.accounts.value" :key="account.provider" :value="account.provider">{{ account.label }}</option>
          </select>
        </label>
        <span class="usage-quota-choice"><span class="supporting">窗口</span>
          <SegmentedControl :model-value="quota.selection.value?.window ?? ''" :options="quotaWindowOptions" label="额度窗口" @update:model-value="quota.selectWindow" />
        </span>
        <span class="usage-quota-choice"><span class="supporting">单位</span>
          <SegmentedControl :model-value="quota.unit.value" :options="quotaUnitOptions" label="额度价值单位" @update:model-value="setQuotaUnit" />
        </span>
      </div>
      <p v-if="quotaStatusText" class="usage-quota-status" :class="{ warning: quotaState === 'stale' || quotaState === 'error' || quotaState === 'unsupported' }"
        :role="quotaState === 'error' ? 'alert' : 'status'" aria-live="polite" data-quota-value-status>{{ quotaStatusText }}</p>
      <p v-if="quotaTimestamp" class="supporting" data-quota-value-updated>{{ quotaTimestamp }}</p>
      <template v-if="quotaHasData">
        <QuotaValueCurrent :detail="quota.detail.value!" :unit="quota.unit.value" :time-zone="quotaTimeZone" />
        <QuotaValueHistory :detail="quota.detail.value!" :unit="quota.unit.value" :time-zone="quotaTimeZone" />
      </template>
    </section>

    <section v-if="usageView === 'concurrency'" class="usage-concurrency" aria-label="并行速度"
      :aria-busy="concurrency.loading.value ? 'true' : 'false'" :data-usage-concurrency-state="concurrencyState">
      <div v-if="concurrency.accounts.value.length" class="usage-concurrency-controls">
        <label class="usage-concurrency-account">账号
          <select data-concurrency-account :value="concurrency.selection.value ?? ''" @change="setConcurrencyAccount">
            <option v-for="account in concurrency.accounts.value" :key="account.provider" :value="account.provider">{{ account.label }}</option>
          </select>
        </label>
      </div>
      <p v-if="concurrencyStatusText" class="usage-concurrency-status"
        :class="{ warning: concurrencyState === 'stale' || concurrencyState === 'error' || concurrencyState === 'unsupported' }"
        :role="concurrencyState === 'error' ? 'alert' : 'status'" aria-live="polite" data-concurrency-status>{{ concurrencyStatusText }}</p>
      <p v-if="concurrencyTimestamp" class="supporting" data-concurrency-updated>{{ concurrencyTimestamp }}</p>
      <template v-if="concurrencyHasData">
        <UsageConcurrencyLevels :detail="concurrency.detail.value!" />
        <UsageConcurrencyDay :detail="concurrency.detail.value!" :time-zone="concurrencyTimeZone" />
      </template>
      <p class="supporting usage-concurrency-foot" data-concurrency-footnote>并行数 = 这个账号同时在跑的上游请求数（只算经过本路由的；Core 重启时被打断的请求没有真实结束时间，不计入）。速度按输出 token（含推理）÷ 出字时长，跟明细页「速度」口径一样。总速度 = 这段时间出的 token ÷ 这段时间长度，所以会比「每条线 × 条数」低，差的是等首字的时间。「当天的变化」里每个点只算这段时间里实际在跑的部分，空闲不拉低速度；跑了不到 1 分钟的点不画。</p>
    </section>
  </section>
</template>

<style scoped>
.usage-page { display: grid; gap: 14px; min-width: 0; }
.usage-toolbar { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 10px 16px; }
.usage-toolbar h1 { margin: 0; }
.usage-title { display: flex; align-items: center; flex-wrap: wrap; gap: 10px 14px; min-width: 0; }
.usage-toolbar-actions { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; }
.usage-detail-view, .usage-quota, .usage-concurrency { display: grid; gap: 14px; min-width: 0; }
.usage-quota-controls, .usage-concurrency-controls { display: flex; align-items: center; flex-wrap: wrap; gap: 10px 16px; min-width: 0; padding: 14px; border: 1px solid var(--border); border-radius: 8px; background: var(--panel); }
.usage-quota-account, .usage-concurrency-account { display: inline-flex; align-items: center; gap: 8px; min-width: 0; font-size: 12px; color: var(--muted-text); }
.usage-quota-account select, .usage-concurrency-account select { max-width: min(100%, 320px); min-width: 0; }
.usage-quota-choice { display: inline-flex; align-items: center; flex-wrap: wrap; gap: 8px; min-width: 0; }
.usage-quota-choice > .supporting { margin: 0; }
.usage-quota-status { margin: 0; color: var(--muted-text); font-size: 13px; line-height: 1.6; }
.usage-quota-status.warning { color: var(--warning); }
.usage-concurrency-status { margin: 0; color: var(--muted-text); font-size: 13px; line-height: 1.6; }
.usage-concurrency-status.warning { color: var(--warning); }
.usage-concurrency-foot { margin: 0; }
.usage-range { margin: -8px 0 0; }
.usage-notice { margin: 0; }
.usage-cache-progress { display: inline-flex; align-items: center; gap: 7px; margin: 0; }
.usage-cache-ring { width: 14px; height: 14px; flex: none; color: var(--accent-ink); }
.usage-cache-ring-track { fill: none; stroke: var(--border); stroke-width: 2.5; }
.usage-cache-ring-fill { fill: none; stroke: currentColor; stroke-width: 2.5; stroke-linecap: round; transition: stroke-dasharray .3s ease; }
.usage-cache-ring.is-indeterminate { animation: usage-ring-spin .9s linear infinite; }
/* The moving arc keeps accent contrast while the track stays neutral; the arc
   covers roughly a quarter of the circle so its rotation is visible. */
.usage-cache-ring.is-indeterminate .usage-cache-ring-fill { stroke: var(--accent-ink); stroke-dasharray: 9 29; }
@keyframes usage-ring-spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) {
  .usage-cache-ring.is-indeterminate { animation: none; }
  .usage-cache-ring-fill { transition: none; }
}
.usage-cache-mismatch { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 12px; margin: 0; }
.usage-cache-mismatch button, .usage-notice button { padding: 3px 9px; font-size: 11px; }
.usage-storage { margin: 0; }
.usage-storage-trigger { position: relative; display: inline-block; border-radius: 5px; }
.usage-storage-trigger:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 2px; }
.usage-storage-tooltip {
  position: absolute; top: calc(100% + 6px); left: 0; z-index: 5; display: grid; gap: 5px;
  width: 1px; height: 1px; min-width: 0; max-width: min(280px, calc(100vw - 48px));
  padding: 10px 12px; border: 1px solid var(--border-strong); border-radius: 8px;
  overflow: hidden; white-space: nowrap;
  background: var(--panel); color: var(--ink); font-size: 12px; line-height: 1.5;
  box-shadow: var(--shadow-pop);
  /* Kept in the accessibility tree for aria-describedby; only clipped until shown. */
  clip-path: inset(50%);
}
/* The bridge closes the gap between the trigger text and the panel, so a
   pointer crossing into the tooltip does not dismiss it. */
.usage-storage-tooltip::before { content: ""; position: absolute; inset: auto 0 100%; height: 8px; }
.usage-storage-trigger:hover .usage-storage-tooltip,
.usage-storage-trigger:focus-visible .usage-storage-tooltip,
.usage-storage-trigger:focus-within .usage-storage-tooltip {
  width: max-content; height: auto; min-width: 190px; overflow: visible; white-space: normal;
  clip-path: none;
}
/* Escape dismisses the panel without moving focus away from the trigger. */
.usage-storage-trigger[data-dismissed="true"] .usage-storage-tooltip {
  width: 1px; height: 1px; min-width: 0; overflow: hidden; white-space: nowrap; clip-path: inset(50%);
}
.usage-storage-row { display: grid; grid-template-columns: 9px 1fr auto; align-items: center; gap: 8px; min-width: 0; }
.usage-storage-swatch { width: 9px; height: 9px; border-radius: 2px; }
.usage-storage-swatch[data-storage-row="recent"] { background: var(--accent-ink); }
.usage-storage-swatch[data-storage-row="compressed"] { background: var(--success); }
.usage-storage-swatch[data-storage-row="unknown"] { background: var(--warning); }
.usage-storage-row-label { color: var(--muted-text); font-size: 11px; }
.usage-storage-row-value { font-variant-numeric: tabular-nums; text-align: right; }
.usage-storage-total { padding-top: 5px; border-top: 1px solid var(--border); font-variant-numeric: tabular-nums; font-weight: 600; }
.usage-storage-total[data-over-budget="true"] { color: var(--warning); }
.usage-storage-note { color: var(--muted-text); font-size: 11px; line-height: 1.55; white-space: normal; }
.usage-custom-time { display: flex; align-items: end; flex-wrap: wrap; gap: 12px; padding: 14px; border: 1px solid var(--border); border-radius: 8px; }
.usage-custom-time label { display: grid; gap: 6px; font-size: 12px; color: var(--muted-text); }
.usage-custom-time p { flex-basis: 100%; margin: 0; }
.usage-filter-panel { display: grid; gap: 14px; padding: 14px; border: 1px solid var(--border); border-radius: 8px; background: var(--panel); }
.usage-filters { display: grid; grid-template-columns: repeat(auto-fit, minmax(170px, 1fr)); gap: 12px 16px; }
.usage-filters label { display: grid; gap: 6px; font-size: 12px; color: var(--muted-text); min-width: 0; }
.usage-filters select, .usage-filters input { width: 100%; min-width: 0; box-sizing: border-box; }
.usage-display-options { margin: 0; padding: 0; border: 0; min-width: 0; }
.usage-display-options legend { margin-bottom: 8px; padding: 0; color: var(--muted-text); font-size: 12px; font-weight: 600; }
.usage-chips { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; }
.usage-chips button { padding: 4px 9px; border-radius: 999px; background: var(--accent-surface); border-color: var(--accent-line); color: var(--accent-ink); font-size: 11px; overflow-wrap: anywhere; }
.usage-chips .usage-chip-clear { background: transparent; border-color: transparent; color: var(--muted-text); }
.usage-export-state { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin: 0; padding: 8px 12px; border-radius: 7px; background: var(--subtle); font-size: 12px; }
.usage-export-state button { padding: 2px 8px; font-size: 11px; }
.usage-export-state[data-export-stage="finished"] { background: var(--success-surface); color: var(--success); }
.usage-export-state[data-export-stage="error"] { background: var(--danger-surface); color: var(--danger); }
.usage-list-anchor { min-width: 0; scroll-margin-top: 12px; }
@media (max-width: 700px) { .usage-filters { grid-template-columns: 1fr 1fr; } .usage-custom-time { align-items: stretch; } }
</style>
