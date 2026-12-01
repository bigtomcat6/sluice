<script setup lang="ts">
import { computed, ref } from "vue";
import type { Snapshot } from "../control/api/schema";
import type { UsageFlow } from "../composables/useUsage";
import type { UsageAvailability, UsageBucket, UsageMetric, UsageQuery, UsageRank, UsageSelector, UsageSummary } from "../control/usage-types";
import {
  answerThroughputMetric, answerThroughputSamples, formatAnswerThroughput,
  formatUsageCompact, formatUsageCount, formatUsageDuration, formatUsageMetric, formatUsageThroughput,
  usageApproxNote, usageAxisTicks, usageBucketLabel, usageChartBar, usageChartScale, usageClock, usageCompactMetric,
  usageDateClock, usageDetailRetentionText, usageDetailWindowText, usageHeadlines, usageMetricEligibilityText,
  usageOverlapsDetail, usageProviderName, usageSameDay, usageSelectorLabel, usageSelectorTitle, type UsageChartMetric,
} from "../control/usage-display";
import { sanitize } from "../control/display";
import BrandLogo from "./BrandLogo.vue";
import SegmentedControl from "./SegmentedControl.vue";
import StatMetric from "./StatMetric.vue";

const props = defineProps<{
  summary: UsageSummary | null;
  phase: UsageFlow["phase"]["value"];
  summaryLoading?: boolean;
  snapshot?: Snapshot | null;
  filters?: UsageQuery;
  filtered?: boolean;
  listRange?: string;
}>();
const emit = defineEmits<{
  rank: [dimension: "endpoint" | "provider" | "model", selector: UsageSelector];
  bucket: [bucket: UsageBucket];
  blocked: [reason: string];
  failed: [];
  clear: [];
  connect: [];
}>();

type RankDimension = "providers" | "models" | "endpoints";
const chartMetric = ref<UsageChartMetric>("tokens");
const chartOptions = [{ value: "tokens", label: "Token" }, { value: "requests", label: "请求" }, { value: "dispatch", label: "派发" }];
const dimensions: { key: RankDimension; label: string }[] = [
  { key: "providers", label: "AI 服务" },
  { key: "models", label: "模型" },
  { key: "endpoints", label: "路由" },
];

const summary = computed(() => props.summary);
const metrics = computed(() => props.summary?.metrics ?? null);
const timezone = computed(() => props.summary?.timezone ?? "UTC");
const query = computed(() => props.filters ?? props.summary?.resolved_query ?? null);
const count = (metric: UsageMetric | undefined) => metric ? formatUsageCount(metric.value, metric.availability) : "未知";
const value = (metric: UsageMetric | undefined, kind: Parameters<typeof formatUsageMetric>[1]) => metric ? formatUsageMetric(metric, kind) : "未知";
const samples = (metric: UsageMetric | undefined) => metric ? usageMetricEligibilityText(metric) : "样本未知";
const answerMetric = computed(() => answerThroughputMetric(metrics.value));
const answerValue = computed(() => formatAnswerThroughput(answerMetric.value));
const answerSamples = computed(() => answerThroughputSamples(answerMetric.value));

const headlines = computed(() => metrics.value ? usageHeadlines(metrics.value, !!props.summary?.resolved_query.status) : []);
const failedCount = computed(() => metrics.value?.failed.value ?? null);
const noRecords = computed(() => {
  const requests = metrics.value?.logical_requests;
  return !!requests && (requests.value === 0 || requests.availability === "empty" && requests.value === null);
});
const emptyTitle = computed(() => props.filtered ? "没有匹配的请求" : query.value?.time.kind === "today" ? "今天还没有请求" : "这段时间没有请求");
const showConnect = computed(() => !props.filtered && !(props.snapshot?.sessions.length));

function cacheRateNote(metric: UsageMetric | undefined): string {
  if (!metric) return "缓存命中的样本未知。";
  if (metric.availability === "empty") {
    if (metric.known_samples === null) return "样本数不可用，不能断定是否为零。";
    if (metric.known_samples > 0) return `有 ${Math.round(metric.known_samples)} 条记录同时报告了输入和缓存，但输入合计为 0，无法计算比例。`;
    return "没有同时报告输入和缓存的记录，比例为无样本。";
  }
  if (metric.availability === "unknown") return "有记录但没有同时报告输入和缓存，命中率未知，不按 0 处理。";
  if (metric.availability === "numeric_unavailable") return "合计超出安全范围，比例数值不可用。";
  if (metric.availability === "partial") return "部分记录没有同时报告输入和缓存，这些记录不计入分母。";
  return "缓存合计 ÷ 输入合计，不是逐条平均。";
}
const completeness = computed(() => {
  const state = summary.value?.coverage.completeness;
  return state === "complete" ? "完整" : state === "incomplete" ? "不完整" : "未知";
});
const readTime = computed(() => summary.value ? `${usageDateClock(Date.parse(summary.value.read_started), timezone.value)}（${sanitize(timezone.value)}）` : "尚未读取");

const buckets = computed(() => summary.value?.series ?? []);
const bucketSize = computed(() => summary.value?.resolved_query.bucket ?? "hour");
const spansDays = computed(() => {
  const list = buckets.value;
  return list.length > 1 && !usageSameDay(list[0]!.bucket.from_ms, list.at(-1)!.bucket.from_ms, timezone.value);
});
const bars = computed(() => buckets.value.map(item => usageChartBar(item, chartMetric.value)));
const chartMax = computed(() => usageChartScale(Math.max(0, ...bars.value.map(bar => bar.total))));
const gridLines = computed(() => [1, 0.5, 0].map(ratio => ({ ratio, label: ratio === 0 ? "0" : formatUsageCompact(chartMax.value * ratio) })));
const barHeight = (total: number) => `${Math.min(100, total / chartMax.value * 100)}%`;
const axisLabels = computed(() => usageAxisTicks(buckets.value.length).map(index => ({
  index,
  percent: buckets.value.length <= 1 ? 50 : (index + 0.5) / buckets.value.length * 100,
  edge: index === 0 && buckets.value.length > 1 ? "start" : index === buckets.value.length - 1 && buckets.value.length > 1 ? "end" : "middle",
  text: usageBucketLabel(buckets.value[index]!.bucket, bucketSize.value, timezone.value, spansDays.value),
})));
const legend = computed(() => chartMetric.value === "tokens"
  ? [{ key: "input", label: "输入" }, { key: "output", label: "输出" }]
  : chartMetric.value === "dispatch" ? [{ key: "confirmed", label: "已确认" }, { key: "unknown", label: "未知" }]
  : [{ key: "requests", label: "请求" }]);
const unknownBars = computed(() => bars.value.filter(bar => bar.unknown).length);
const approxBars = computed(() => buckets.value.filter(item => item.approx).length);
const chartState = computed(() => {
  if (!buckets.value.length) return "没有可显示的时间桶。";
  const partial = bars.value.filter(bar => bar.partial).length;
  const approx = approxBars.value ? `${approxBars.value} 个时间桶含跨边界近似分摊（按重叠时长）。` : "";
  if (unknownBars.value || partial) return `${unknownBars.value + partial} 个时间桶的数据未知或不完整，斜纹表示缺失，不按 0 绘制。${approx}`;
  return approx;
});
function bucketDrillable(bucket: UsageBucket): boolean {
  return usageOverlapsDetail(bucket.from_ms, bucket.to_ms, summary.value?.coverage);
}
function chooseBucket(bucket: UsageBucket): void {
  if (!bucketDrillable(bucket)) {
    emit("blocked", "该时间桶早于逐请求明细保留范围，只能查看统计，不能下钻到请求列表。");
    return;
  }
  emit("bucket", bucket);
}
const chartLabel = computed(() => `用量趋势：${chartOptions.find(item => item.value === chartMetric.value)?.label ?? "Token"}。${chartState.value}`);
const hovered = ref<number | null>(null);
function barLines(index: number): string[] {
  const item = buckets.value[index], bar = bars.value[index];
  if (!item || !bar) return [];
  const zone = timezone.value;
  const start = bucketSize.value === "day" ? usageBucketLabel(item.bucket, "day", zone, true) : `${usageDateClock(item.bucket.from_ms, zone)}–${usageClock(item.bucket.to_ms, zone)}`;
  const lines = [start, ...bar.segments.map(segment => `${segment.label} ${formatUsageCompact(segment.value)}`)];
  if (chartMetric.value !== "requests") lines.push(`请求 ${formatUsageCount(item.metrics.logical_requests, item.metrics.counts_availability)}`);
  if (item.approx) lines.push("含跨边界近似分摊");
  if (bar.unknown) lines.push("数据未知");
  else if (bar.partial) lines.push("部分数据未知");
  else if (bar.empty || !bar.segments.length) lines.push("没有记录");
  return lines;
}
const tip = computed(() => hovered.value === null ? null : {
  lines: barLines(hovered.value),
  percent: (hovered.value + 0.5) / Math.max(1, buckets.value.length) * 100,
});
const tableRows = computed(() => buckets.value.map((item, index) => ({
  index,
  bucket: item.bucket,
  label: `${bucketSize.value === "day" ? usageBucketLabel(item.bucket, "day", timezone.value, true) : usageDateClock(item.bucket.from_ms, timezone.value)}${item.approx ? "（近似）" : ""}`,
  drillable: bucketDrillable(item.bucket),
  requests: formatUsageCount(item.metrics.logical_requests, item.metrics.counts_availability),
  confirmed: formatUsageCount(item.metrics.dispatch_confirmed, item.metrics.counts_availability),
  unknown: formatUsageCount(item.metrics.dispatch_unknown, item.metrics.counts_availability),
  tokens: formatUsageMetric(item.metrics.known_tokens, "tokens"),
})));

const expanded = ref<Record<string, boolean>>({});
const queryKey = (dimension: RankDimension) => dimension === "providers" ? "provider" : dimension === "models" ? "model" : "endpoint";
const rankKey = (dimension: RankDimension, selector: UsageSelector) => `${dimension}:${selector.mode === "key" ? selector.key ?? "key" : selector.mode}`;
const rankCurrent = (dimension: RankDimension, selector: UsageSelector) => query.value !== null && JSON.stringify(query.value[queryKey(dimension)]) === JSON.stringify(selector);
function rankItems(dimension: RankDimension): UsageRank[] {
  const items = summary.value?.[dimension].items ?? [];
  if (expanded.value[dimension]) return items;
  return items.filter((item, index) => index < 5 || item.selector.mode !== "key");
}
const rankHidden = (dimension: RankDimension) => (summary.value?.[dimension].items.length ?? 0) - rankItems(dimension).length;
function rankName(dimension: RankDimension, selector: UsageSelector): string {
  if (selector.mode !== "key") return usageSelectorLabel(selector);
  return dimension === "providers" ? usageProviderName(props.snapshot?.providers, selector.key ?? "") : selector.key ?? "未知";
}
const rankProvider = (selector: UsageSelector) => props.snapshot?.providers.find(provider => provider.id === selector.key);
const rankRequests = (item: UsageRank) => item.metrics.logical_requests === null ? "未知" : `${formatUsageCount(item.metrics.logical_requests)} 次`;
const rankTitle = (dimension: RankDimension, item: UsageRank) => {
  const id = usageSelectorTitle(item.selector);
  const tokens = `已知 Token：${formatUsageMetric(item.metrics.known_tokens, "tokens")}`;
  return dimension === "providers" ? `${id}。${tokens}。请求数是关联请求，不可相加。` : `${id}。${tokens}。`;
};
// A share needs a known number per group. Unknown groups stay listed but are
// excluded from both the numerator and the denominator. Partial metrics still
// carry a known subtotal, so it counts; a numeric-unavailable or empty metric
// contributes nothing. This keeps one known group from showing 100% just
// because another group's known subtotal was marked partial.
function rankMetric(metric: UsageMetric | undefined): number | null {
  if (!metric || (metric.availability !== "available" && metric.availability !== "partial")) return null;
  return metric.value !== null && Number.isFinite(metric.value) ? metric.value : null;
}
function rankCount(value: number | null, availability: UsageAvailability): number | null {
  if (availability !== "available" && availability !== "partial") return null;
  return value !== null && Number.isFinite(value) ? value : null;
}
function rankBasis(item: UsageRank): number | null {
  if (summary.value?.resolved_query.sort === "dispatch") return rankCount(item.metrics.dispatch_confirmed, item.metrics.counts_availability);
  return rankMetric(item.metrics.known_tokens);
}
function rankShares(dimension: RankDimension): Map<UsageRank, number> | null {
  const ranking = summary.value?.[dimension];
  if (!ranking || (ranking.availability !== "available" && ranking.availability !== "partial")) return null;
  const known: { item: UsageRank; value: number }[] = [];
  for (const item of ranking.items) {
    const value = rankBasis(item);
    if (value !== null) known.push({ item, value });
  }
  const total = known.reduce((sum, entry) => sum + entry.value, 0);
  return Number.isFinite(total) && total > 0 ? new Map(known.map(entry => [entry.item, entry.value / total])) : null;
}
const rankShareMaps = computed<Record<RankDimension, Map<UsageRank, number> | null>>(() => ({
  providers: rankShares("providers"),
  models: rankShares("models"),
  endpoints: rankShares("endpoints"),
}));
const rankShare = (dimension: RankDimension, item: UsageRank): number | null => rankShareMaps.value[dimension]?.get(item) ?? null;
const rankPercent = (dimension: RankDimension, item: UsageRank): number =>
  Math.round((rankShare(dimension, item) ?? 0) * 100_000) / 1_000;
function rankNotice(dimension: RankDimension): string {
  const availability: UsageAvailability | undefined = summary.value?.[dimension].availability;
  if (!availability) return "排行不可用。";
  if (availability === "numeric_unavailable") return "数值超出安全范围，无法排序。";
  if (availability === "unknown") return "数据未知，无法排序。";
  if (availability === "empty" || !summary.value?.[dimension].items.length) return "当前保留记录中没有匹配项。";
  return "";
}
const rankPartial = (dimension: RankDimension) => summary.value?.[dimension].availability === "partial";
</script>

<template>
  <section class="usage-overview" aria-label="用量概览" :aria-busy="summaryLoading">
    <div v-if="!summary" class="usage-placeholder" data-usage-no-summary>
      <template v-if="phase === 'loading'"><div class="usage-skeleton" aria-hidden="true"><i v-for="n in 5" :key="n"></i></div><p class="supporting usage-loading" data-usage-loading="first" role="status" aria-live="polite"><span class="usage-spinner" aria-hidden="true"></span>正在加载用量…</p></template>
      <p v-else class="empty-state">{{ phase === 'idle' ? '连接 Core 后显示用量。' : '暂时没有可显示的用量。' }}</p>
    </div>
    <template v-else-if="noRecords">
    <p v-if="summaryLoading" class="supporting usage-loading" data-usage-loading="refresh" role="status" aria-live="polite"><span class="usage-spinner" aria-hidden="true"></span>正在刷新…</p>
    <div class="usage-empty card" data-usage-empty-state>
      <h2>{{ emptyTitle }}</h2>
      <p class="supporting">当前保留记录中没有匹配项，不代表历史上确实没有请求。</p>
      <button v-if="filtered" type="button" data-usage-empty-clear @click="emit('clear')">清除筛选</button>
      <button v-else-if="showConnect" type="button" data-usage-empty-connect @click="emit('connect')">查看应用连接</button>
    </div>
    <slot name="heatmap" />
    </template>
    <template v-else>
      <p v-if="summaryLoading" class="supporting usage-loading" data-usage-loading="refresh" role="status" aria-live="polite"><span class="usage-spinner" aria-hidden="true"></span>正在刷新…</p>
      <div class="card usage-headlines" data-usage-headlines>
        <article v-for="item in headlines" :key="item.key" class="usage-headline" :title="item.title" :data-usage-headline="item.key">
          <StatMetric :value="item.value" :label="item.label" :detail="item.key === 'requests' ? undefined : item.detail || undefined">
            <template v-if="item.key === 'requests'" #detail>
              <button v-if="failedCount !== null && failedCount > 0" type="button" class="usage-failed-link" data-usage-failed @click="emit('failed')">失败 {{ count(metrics?.failed) }} →</button>
              <template v-else>失败 {{ count(metrics?.failed) }}</template>
            </template>
          </StatMetric>
        </article>
      </div>

      <p v-if="summary.approx" class="supporting usage-approx" data-usage-approx>{{ usageApproxNote(true) }}</p>

      <section class="card usage-trend" aria-label="用量趋势">
        <div class="section-heading usage-trend-heading"><h2>趋势</h2>
          <div class="usage-chart-controls">
            <span class="usage-chart-legend"><span v-for="item in legend" :key="item.key"><i :data-segment="item.key" aria-hidden="true"></i>{{ item.label }}</span></span>
            <SegmentedControl v-model="chartMetric" :options="chartOptions" label="趋势指标" />
          </div>
        </div>
        <p v-if="chartState" class="supporting" data-usage-chart-state>{{ chartState }}</p>
        <template v-if="buckets.length">
          <div class="usage-chart" data-usage-chart role="group" :aria-label="chartLabel">
            <div class="usage-plot">
              <div v-for="line in gridLines" :key="line.ratio" class="usage-grid-line" :style="{ bottom: `${line.ratio * 100}%` }"><span>{{ line.label }}</span></div>
              <div class="usage-bars" :style="{ gridTemplateColumns: `repeat(${buckets.length}, minmax(0, 1fr))` }">
                <button v-for="(bar, index) in bars" :key="buckets[index]!.bucket.from_ms" type="button" class="usage-bar" data-usage-bar :data-unknown="bar.unknown || undefined" :data-partial="bar.partial || undefined" :data-approx="buckets[index]!.approx || undefined" :data-detail="bucketDrillable(buckets[index]!.bucket) ? undefined : 'false'" :aria-disabled="bucketDrillable(buckets[index]!.bucket) ? undefined : 'true'" :aria-label="barLines(index).join('，')" :title="bucketDrillable(buckets[index]!.bucket) ? undefined : '早于逐请求明细保留范围，只能查看统计'"
                  @click="chooseBucket(buckets[index]!.bucket)" @mouseenter="hovered = index" @mouseleave="hovered = null" @focus="hovered = index" @blur="hovered = null">
                  <span v-if="bar.unknown" class="usage-bar-stack usage-bar-unknown" aria-hidden="true"></span>
                  <span v-else class="usage-bar-stack" :style="{ height: barHeight(bar.total) }" aria-hidden="true">
                    <i v-for="segment in bar.segments" :key="segment.key" :data-segment="segment.key" :style="{ flexGrow: segment.value }"></i>
                  </span>
                </button>
              </div>
              <div v-if="tip" class="usage-tip" :data-side="tip.percent > 60 ? 'left' : 'right'" :style="{ left: `${tip.percent}%` }" aria-hidden="true" data-usage-tip><span v-for="(line, index) in tip.lines" :key="index">{{ line }}</span></div>
            </div>
            <div class="usage-axis"><span v-for="label in axisLabels" :key="label.index" :data-edge="label.edge" :style="{ left: `${label.percent}%` }">{{ label.text }}</span></div>
          </div>
          <details class="advanced usage-chart-data">
            <summary>查看数据表</summary>
            <div class="table-scroll"><table data-usage-chart-table>
              <caption>用量趋势数据；未知不显示为 0。</caption>
              <thead><tr><th>时间桶</th><th>请求</th><th>已确认派发</th><th>派发未知</th><th>已知 Token</th><th>筛选</th></tr></thead>
              <tbody><tr v-for="row in tableRows" :key="row.index">
                <td>{{ row.label }}</td><td>{{ row.requests }}</td><td>{{ row.confirmed }}</td><td>{{ row.unknown }}</td><td>{{ row.tokens }}</td>
                <td><button type="button" :data-bucket-filter="row.index" :data-detail="row.drillable ? undefined : 'false'" :disabled="!row.drillable" :title="row.drillable ? undefined : '早于逐请求明细保留范围，只能查看统计'" @click="chooseBucket(row.bucket)">只看这段时间</button></td>
              </tr></tbody>
            </table></div>
          </details>
        </template>
        <p v-else class="empty-state">没有可显示的时间桶。</p>
      </section>

      <slot name="heatmap" />

      <section class="usage-ranks" aria-label="用量排行">
        <article v-for="dimension in dimensions" :key="dimension.key" class="card usage-rank" :data-usage-rank="dimension.key">
          <h2>{{ dimension.label }}</h2>
          <p v-if="rankNotice(dimension.key)" class="supporting">{{ rankNotice(dimension.key) }}</p>
          <template v-else>
            <p v-if="rankPartial(dimension.key)" class="supporting">部分用量未知，排序只按已知值。</p>
            <ol class="usage-rank-list">
              <li v-for="item in rankItems(dimension.key)" :key="rankKey(dimension.key, item.selector)">
                <button type="button" :data-rank="rankKey(dimension.key, item.selector)" :aria-pressed="rankCurrent(dimension.key, item.selector)" :title="rankTitle(dimension.key, item)" @click="emit('rank', queryKey(dimension.key), item.selector)">
                  <BrandLogo v-if="dimension.key === 'providers' && item.selector.mode === 'key'" class="logo" type="service" :id="item.selector.key ?? ''" :name="rankProvider(item.selector)?.name" :base-url="rankProvider(item.selector)?.base_url" />
                  <BrandLogo v-else-if="dimension.key === 'models' && item.selector.mode === 'key'" class="logo" type="model" :id="item.selector.key ?? ''" />
                  <span class="usage-rank-label">{{ sanitize(rankName(dimension.key, item.selector)) }}</span>
                  <span class="usage-rank-metric">{{ usageCompactMetric(item.metrics.known_tokens) }} · {{ rankRequests(item) }}</span>
                  <span v-if="rankShare(dimension.key, item) !== null" class="usage-rank-share" aria-hidden="true"><i :style="{ width: `${rankPercent(dimension.key, item)}%` }"></i></span>
                </button>
              </li>
            </ol>
            <button v-if="rankHidden(dimension.key) > 0 || expanded[dimension.key]" type="button" class="usage-rank-more" :aria-expanded="!!expanded[dimension.key]" @click="expanded[dimension.key] = !expanded[dimension.key]">{{ expanded[dimension.key] ? '收起' : `展开全部（还有 ${rankHidden(dimension.key)} 项）` }}</button>
          </template>
        </article>
      </section>

      <slot />

      <details class="advanced usage-detail-metrics" data-usage-details>
        <summary>详细指标与数据范围</summary>
        <div class="usage-cards">
          <article class="usage-card" data-usage-card="logical">
            <h3>请求</h3><strong data-usage-value="logical_requests">{{ count(metrics?.logical_requests) }}</strong>
            <p>按整次请求（逻辑请求）计数，包括没有发到 AI 服务的请求（如本地准备失败），不是账单条目数。</p>
          </article>
          <article class="usage-card" data-usage-card="results">
            <h3>请求结果</h3>
            <dl><dt>完成</dt><dd data-usage-value="logical_completed">{{ count(metrics?.completed) }}</dd><dt>失败</dt><dd data-usage-value="logical_failed">{{ count(metrics?.failed) }}</dd><dt>取消</dt><dd data-usage-value="logical_cancelled">{{ count(metrics?.cancelled) }}</dd><dt>中断</dt><dd data-usage-value="logical_interrupted">{{ count(metrics?.interrupted) }}</dd><dt>进行中</dt><dd data-usage-value="logical_inflight">{{ count(metrics?.inflight) }}</dd></dl>
            <p>整次请求的最终状态，与下面每次尝试的结果分开统计。</p>
          </article>
          <article class="usage-card" data-usage-card="attempt-outcomes">
            <h3>尝试结果</h3>
            <dl><dt>尝试失败</dt><dd data-usage-value="attempt_failed">{{ count(metrics?.attempt_failed) }}</dd><dt>尝试取消</dt><dd data-usage-value="attempt_cancelled">{{ count(metrics?.attempt_cancelled) }}</dd><dt>尝试中断</dt><dd data-usage-value="attempt_interrupted">{{ count(metrics?.attempt_interrupted) }}</dd></dl>
            <p>尝试是向 AI 服务发出的一次调用。一次请求可能先尝试失败，重试后成功。</p>
          </article>
          <article class="usage-card" data-usage-card="retry">
            <h3>重试救回</h3><strong>{{ count(metrics?.retry_succeeded) }}</strong>
            <p>重试未知：{{ count(metrics?.retry_unknown) }}。一次请求可能涉及多个 AI 服务，不归某一个服务独占。</p>
          </article>
          <article class="usage-card" data-usage-card="dispatch">
            <h3>派发</h3>
            <dl><dt>已确认</dt><dd>{{ count(metrics?.dispatch_confirmed) }}</dd><dt>未派发</dt><dd>{{ count(metrics?.dispatch_false) }}</dd><dt>未知</dt><dd>{{ count(metrics?.dispatch_unknown) }}</dd><dt>覆盖率</dt><dd>{{ value(metrics?.dispatch_coverage, 'ratio') }}</dd></dl>
            <p>派发指请求确实发到了 AI 服务。未确认的不算已派发，未知也不是 0。</p>
          </article>
          <article class="usage-card" data-usage-card="tokens">
            <h3>Token 与覆盖</h3>
            <dl><dt>输入</dt><dd data-usage-value="input">{{ value(metrics?.input, 'tokens') }}</dd><dt>输出</dt><dd data-usage-value="output">{{ value(metrics?.output, 'tokens') }}</dd><dt>缓存</dt><dd data-usage-value="cached">{{ value(metrics?.cached, 'tokens') }}</dd><dt>已知总量</dt><dd data-usage-value="known_tokens">{{ value(metrics?.known_tokens, 'tokens') }}</dd><dt>输入和输出都已知</dt><dd data-usage-value="input_output_coverage">{{ value(metrics?.input_output_coverage, 'ratio') }}</dd></dl>
            <p data-usage-input-samples>输入样本：{{ samples(metrics?.input) }}。</p>
            <p data-usage-output-samples>输出样本：{{ samples(metrics?.output) }}。</p>
            <p>输入含缓存，缓存不重复加总；未知不补零。缓存样本：{{ samples(metrics?.cached) }}；已知总量样本：{{ samples(metrics?.known_tokens) }}。</p>
          </article>
          <article class="usage-card" data-usage-card="cache">
            <h3>缓存命中</h3><strong data-usage-value="cache_rate">{{ value(metrics?.cache_rate, 'ratio') }}</strong>
            <p data-cache-rate-note>{{ samples(metrics?.cache_rate) }}。{{ cacheRateNote(metrics?.cache_rate) }}</p>
          </article>
          <article class="usage-card" data-usage-card="logical-elapsed">
            <h3>请求耗时</h3><strong data-usage-value="logical_elapsed">{{ formatUsageDuration(metrics?.logical_elapsed.value ?? null) }}</strong>
            <p>从 Router 接受请求到结束的平均时长，包含本地准备，不是纯上游时间。{{ samples(metrics?.logical_elapsed) }}</p>
          </article>
          <article class="usage-card" data-usage-card="performance">
            <h3>首字与速度</h3>
            <dl>
              <dt>首字</dt><dd data-usage-value="attempt_ttft">{{ formatUsageDuration(metrics?.attempt_ttft.value ?? null) }}</dd>
              <dt>首字样本</dt><dd data-usage-ttft-samples>{{ samples(metrics?.attempt_ttft) }}</dd>
              <dt>速度</dt><dd data-usage-value="throughput">{{ formatUsageThroughput(metrics?.throughput.value ?? null) }}</dd>
              <dt>速度样本</dt><dd data-usage-throughput-samples>{{ samples(metrics?.throughput) }}</dd>
            </dl>
            <p>首字从发出调用开始计时，与请求耗时的起点不同。速度是输出合计 ÷ 生成时长合计（记录口径），只算已完成、用量完整、有输出且生成至少 200 毫秒的尝试；首字和速度的样本分别判定。旧速度包含推理 token。</p>
            <dl data-usage-answer>
              <dt>回答文本 TPS（试用）</dt><dd data-usage-value="answer_throughput">{{ answerValue }}</dd>
              <dt>回答文本样本</dt><dd data-usage-answer-samples>{{ answerSamples }}</dd>
            </dl>
            <p>回答文本 TPS 是交付窗口平均速率，含尾帧/转发耗时，不是纯模型 decode。它只算避开推理 token 的单个回答文本流，与上面的旧速度各自使用独立样本；工具混合、计数不完整或旧记录缺字段时显示未知，不按 0 处理。</p>
          </article>
          <article class="usage-card" data-usage-card="scope">
            <h3>数据范围</h3>
            <dl>
              <dt>读取时间</dt><dd data-usage-read-state>{{ readTime }}</dd>
              <dt>统计时区</dt><dd data-usage-cache-timezone>{{ sanitize(summary.cache.timezone) }}（stats v{{ summary.cache.stats_version }}）</dd>
              <dt>保留</dt><dd>最近 {{ summary.coverage.detail_retention_hours }} 小时逐请求明细 · {{ summary.coverage.history_retention_days }} 天历史统计</dd>
              <dt>完整度</dt><dd>{{ completeness }}</dd>
            </dl>
            <p data-usage-detail-window>{{ usageDetailWindowText(summary.coverage, timezone) }}</p>
            <p data-usage-detail-retention>{{ usageDetailRetentionText(summary.coverage) }}</p>
            <p data-usage-list-scope data-usage-list-read>{{ listRange ?? '请求列表尚未读取' }}。数据实时读取，记录可能更新或被清理。</p>
          </article>
        </div>
      </details>
    </template>
  </section>
</template>

<style scoped>
.usage-overview { display: grid; gap: 14px; min-width: 0; }
.usage-overview > * { min-width: 0; }
.usage-skeleton { display: grid; grid-template-columns: repeat(auto-fit, minmax(120px, 1fr)); gap: 12px; margin-bottom: 10px; }
.usage-skeleton i { height: 76px; border-radius: 10px; background: var(--subtle); }
.usage-loading { display: inline-flex; align-items: center; gap: 7px; margin: 0; }
.usage-spinner { width: 12px; height: 12px; box-sizing: border-box; border: 2px solid var(--border); border-top-color: var(--accent-ink); border-radius: 50%; animation: usage-spin .8s linear infinite; }
@keyframes usage-spin { to { transform: rotate(360deg); } }
.usage-empty { margin: 0; }
.usage-empty h2 { margin: 0 0 6px; }
.usage-headlines { display: grid; grid-template-columns: repeat(auto-fit, minmax(128px, 1fr)); gap: 16px; margin: 0; }
.usage-headline { min-width: 0; }
.usage-failed-link { padding: 0; border: 0; background: transparent; color: var(--danger); font-size: inherit; cursor: pointer; text-align: left; }
.usage-failed-link:hover { text-decoration: underline; }
.usage-trend { margin: 0; min-width: 0; }
.usage-trend h2, .usage-rank h2 { margin: 0; }
.usage-trend-heading { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 8px 16px; margin-bottom: 12px; }
.usage-chart-controls { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 14px; }
.usage-chart-legend { display: inline-flex; flex-wrap: wrap; gap: 6px 12px; color: var(--muted-text); font-size: 11px; }
.usage-chart-legend > span { display: inline-flex; align-items: center; gap: 5px; }
.usage-chart-legend i { width: 9px; height: 9px; border-radius: 2px; }
[data-segment="input"], [data-segment="requests"] { background: var(--accent-ink); }
[data-segment="output"], [data-segment="confirmed"] { background: var(--success); }
[data-segment="unknown"] { background: repeating-linear-gradient(135deg, var(--warning) 0 2px, transparent 2px 4px); }
.usage-chart { position: relative; padding-left: 40px; }
.usage-plot { position: relative; height: 150px; }
.usage-grid-line { position: absolute; left: 0; right: 0; border-top: 1px solid var(--border); }
.usage-grid-line span { position: absolute; right: 100%; top: -7px; margin-right: 6px; color: var(--muted-text); font-size: 10px; font-variant-numeric: tabular-nums; white-space: nowrap; }
.usage-bars { position: absolute; inset: 0; display: grid; gap: 2px; align-items: stretch; }
.usage-bar { position: relative; display: flex; align-items: flex-end; min-width: 0; height: 100%; padding: 0; border: 0; border-radius: 3px; background: transparent; cursor: pointer; }
.usage-bar:hover, .usage-bar:focus-visible { background: var(--subtle); }
.usage-bar:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 1px; }
.usage-bar-stack { display: flex; flex-direction: column-reverse; width: 100%; max-width: 44px; margin: 0 auto; min-height: 0; overflow: hidden; border-radius: 2px 2px 0 0; }
.usage-bar-stack i { display: block; min-height: 1px; flex-basis: 0; }
.usage-bar[data-partial] .usage-bar-stack { border-top: 2px dashed var(--warning); }
.usage-bar-unknown { height: 30%; background: repeating-linear-gradient(135deg, var(--muted-text) 0 1px, transparent 1px 4px); opacity: .6; }
.usage-tip { position: absolute; z-index: 2; top: 0; display: grid; gap: 2px; min-width: 110px; max-width: 220px; padding: 7px 9px; border: 1px solid var(--border); border-radius: 7px; background: var(--panel); color: var(--ink); font-size: 11px; pointer-events: none; box-shadow: var(--shadow-pop); }
.usage-tip[data-side="right"] { margin-left: 10px; }
.usage-tip[data-side="left"] { margin-left: -10px; transform: translateX(-100%); }
.usage-tip span:first-child { color: var(--muted-text); }
.usage-axis { position: relative; height: 18px; margin-top: 4px; color: var(--muted-text); font-size: 10px; }
.usage-axis span { position: absolute; transform: translateX(-50%); white-space: nowrap; font-variant-numeric: tabular-nums; }
.usage-axis span[data-edge="start"] { transform: translateX(-30%); }
.usage-axis span[data-edge="end"] { transform: translateX(-70%); }
.usage-chart-data { margin-top: 8px; }
.usage-chart-data table { min-width: 560px; }
.usage-ranks { display: grid; grid-template-columns: repeat(auto-fit, minmax(210px, 1fr)); gap: 14px; }
.usage-rank { margin: 0; min-width: 0; }
.usage-rank .supporting { margin: 8px 0 0; }
.usage-rank-list { list-style: none; padding: 0; margin: 8px 0 0; display: grid; gap: 2px; }
.usage-rank-list button { display: grid; grid-template-columns: auto minmax(0, 1fr) auto; align-items: center; column-gap: 7px; row-gap: 4px; width: 100%; padding: 6px 5px; border-color: transparent; background: transparent; text-align: left; font-size: 12px; }
.usage-rank-list button:hover { background: var(--subtle); }
.usage-rank-list button[aria-pressed="true"] { border-color: var(--control-text); background-color: var(--subtle); color: var(--ink); }
.usage-rank-list button[aria-pressed="true"] .usage-rank-share, .usage-rank-list button[aria-pressed="true"] :deep(.brand-logo.provider-initial) { background-color: var(--panel); }
.usage-rank-label { grid-column: 2; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.usage-rank-metric { grid-column: 3; color: var(--muted-text); font-size: 11px; font-variant-numeric: tabular-nums; white-space: nowrap; }
.usage-rank-share { grid-column: 1 / -1; display: block; height: 3px; border-radius: 2px; background: var(--subtle); overflow: hidden; }
.usage-rank-share i { display: block; height: 100%; background: var(--accent-ink); }
.usage-rank-more { margin-top: 6px; padding: 3px 8px; font-size: 11px; }
.usage-detail-metrics { min-width: 0; }
.usage-cards { display: grid; grid-template-columns: repeat(auto-fit, minmax(230px, 1fr)); gap: 18px; margin-top: 12px; }
.usage-card { min-width: 0; overflow-wrap: anywhere; }
.usage-card h3 { margin: 0 0 8px; font-size: 13px; color: var(--muted-text); font-weight: 600; }
.usage-card > strong { display: block; font-size: 20px; line-height: 1.3; font-variant-numeric: tabular-nums; }
.usage-card p { margin: 8px 0 0; color: var(--muted-text); font-size: 12px; line-height: 1.6; }
.usage-card dl { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 5px 14px; margin: 0; font-size: 12px; }
.usage-card dd { margin: 0; text-align: right; font-variant-numeric: tabular-nums; overflow-wrap: anywhere; }
@media (prefers-reduced-motion: reduce) { .usage-spinner { animation: none; } }
@media (max-width: 700px) { .usage-ranks { grid-template-columns: 1fr; } .usage-cards { grid-template-columns: 1fr; } }
</style>
