<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, useId, watch } from "vue";
import type { QuotaValueResult } from "../../control/quota-value-types";
import {
  quotaValueAmount, quotaValueAverage, quotaValueChart, quotaValueChartReading, quotaValueConclusion,
  quotaValueHeadline, quotaValueMeta, quotaValuePace, quotaValuePercent, quotaValueTokenMix, quotaValueWhen,
  type QuotaValueChart,
} from "./quota-value-current";

const props = defineProps<{
  detail: QuotaValueResult;
  unit: "money" | "tokens";
  timeZone: string;
}>();

const chartBox = ref<HTMLElement | null>(null);
const measuredWidth = ref(720);
let observer: ResizeObserver | null = null;
onMounted(() => {
  if (typeof ResizeObserver !== "function") return;
  observer = new ResizeObserver(entries => {
    const width = Math.floor(entries[0]?.contentRect.width ?? 0);
    if (width > 0) measuredWidth.value = width;
  });
  if (chartBox.value) observer.observe(chartBox.value);
});
watch(chartBox, box => {
  if (!observer || !box) return;
  observer.disconnect();
  observer.observe(box);
  const width = Math.floor(box.getBoundingClientRect().width);
  if (width > 0) measuredWidth.value = width;
});
onBeforeUnmount(() => observer?.disconnect());

const chart = computed<QuotaValueChart | null>(() => quotaValueChart(props.detail, props.unit, props.timeZone, measuredWidth.value));
const headline = computed(() => quotaValueHeadline(props.detail, props.unit));
const meta = computed(() => quotaValueMeta(props.detail, props.timeZone));
const pace = computed(() => quotaValuePace(props.detail, props.unit, props.timeZone));
const conclusion = computed(() => quotaValueConclusion(props.detail));
const average = computed(() => quotaValueAverage(props.detail, props.unit));
const mix = computed(() => quotaValueTokenMix(props.detail));
const speedUnit = computed(() => props.detail.current?.forecast.speed.unit === "hour" ? "每小时" : "每天");

const inspectedAt = ref<number | null>(null);
const dragging = ref(false);
watch([() => props.detail, () => props.unit, () => props.timeZone], () => { inspectedAt.value = null; });

const reading = computed(() => chart.value && inspectedAt.value !== null
  ? quotaValueChartReading(chart.value, inspectedAt.value)
  : null);
const tipTitle = computed(() => reading.value
  ? `${quotaValueWhen(reading.value.at_ms, props.detail.as_of_ms, props.timeZone, true)} · ${reading.value.kind === "forecast" ? "预测" : "已用"}`
  : "");
const tipStyle = computed(() => {
  const value = chart.value, point = reading.value;
  if (!value || !point) return {};
  const scale = Math.min(1, (measuredWidth.value || value.width) / value.width);
  const renderedWidth = value.width * scale;
  const renderedY = point.y * scale;
  const half = Math.min(240, Math.max(80, renderedWidth - 16)) / 2;
  const left = Math.min(Math.max(point.x * scale, half + 8), Math.max(half + 8, renderedWidth - half - 8));
  const above = renderedY > 92;
  return {
    left: `${left}px`,
    top: `${above ? renderedY - 10 : renderedY + 12}px`,
    transform: above ? "translate(-50%, -100%)" : "translate(-50%, 0)",
  };
});
const tipSpeed = computed(() => {
  const point = reading.value;
  if (!point?.speed) return "";
  return point.speed.amount === null ? "未知" : `+${quotaValueAmount(point.speed.amount, props.unit, props.detail.currency, true)}`;
});
const valueNow = computed(() => {
  const value = chart.value;
  if (!value || inspectedAt.value === null) return 0;
  return Math.round((inspectedAt.value - value.domainStart) / Math.max(1, value.domainEnd - value.domainStart) * 100);
});
const valueText = computed(() => {
  const point = reading.value;
  if (!point) return "没有可检查的时间点";
  const kind = point.kind === "forecast" ? "预测" : "已用";
  return `${quotaValueWhen(point.at_ms, props.detail.as_of_ms, props.timeZone, true)}，${kind}，${quotaValueAmount(point.value, props.unit, props.detail.currency, true)}，占额度 ${quotaValuePercent(point.percent)}`;
});

const hatchId = `quota-value-hatch-${useId().replace(/:/g, "")}`;
const captionId = `quota-value-caption-${useId().replace(/:/g, "")}`;
const headingId = `quota-value-heading-${useId().replace(/:/g, "")}`;

function clampX(value: number): number {
  const box = chart.value;
  if (!box) return 0;
  return Math.min(box.plotRight, Math.max(box.plotLeft, value));
}
function xAt(ms: number): number {
  const box = chart.value;
  if (!box) return 0;
  return box.plotLeft + (Math.min(box.domainEnd, Math.max(box.domainStart, ms)) - box.domainStart) / Math.max(1, box.domainEnd - box.domainStart) * (box.plotRight - box.plotLeft);
}
function yAt(value: number): number {
  const box = chart.value;
  if (!box) return 0;
  return box.plotTop + (1 - Math.min(box.yMax, Math.max(0, value)) / box.yMax) * (box.plotBottom - box.plotTop);
}
function inspectX(x: number): void {
  const box = chart.value;
  if (!box) return;
  const px = clampX(x);
  const at = box.domainStart + (px - box.plotLeft) / Math.max(1, box.plotRight - box.plotLeft) * (box.domainEnd - box.domainStart);
  inspectedAt.value = quotaValueChartReading(box, at) ? at : null;
}
function svgX(event: PointerEvent): number | null {
  const box = chart.value;
  const svg = event.currentTarget as SVGSVGElement | null;
  if (!box || !svg) return null;
  const rect = svg.getBoundingClientRect();
  const width = rect.width > 0 ? rect.width : box.width;
  return (event.clientX - (rect.left || 0)) / width * box.width;
}
function pointerDown(event: PointerEvent): void {
  dragging.value = true;
  const svg = event.currentTarget as SVGSVGElement | null;
  if (svg?.setPointerCapture) {
    try { svg.setPointerCapture(event.pointerId); } catch { /* not capturable in this environment */ }
  }
  try { svg?.focus({ preventScroll: true }); } catch { /* focus is optional */ }
  const x = svgX(event);
  if (x !== null) inspectX(x);
}
function pointerMove(event: PointerEvent): void {
  if (event.pointerType === "touch" && !dragging.value) return;
  const x = svgX(event);
  if (x !== null) inspectX(x);
}
function pointerUp(event: PointerEvent): void {
  dragging.value = false;
  const svg = event.currentTarget as SVGSVGElement | null;
  if (svg?.releasePointerCapture) {
    try { svg.releasePointerCapture(event.pointerId); } catch { /* already released */ }
  }
}
function pointerLeave(event: PointerEvent): void {
  if (event.pointerType === "touch") return;
  inspectedAt.value = null;
}
function focusChart(): void {
  if (inspectedAt.value !== null) return;
  const at = chart.value?.defaultAtMS;
  if (at !== null && at !== undefined) inspectedAt.value = at;
}
function keydown(event: KeyboardEvent): void {
  const box = chart.value;
  if (!box) return;
  if (event.key === "Escape") {
    inspectedAt.value = null;
    return;
  }
  const stops = box.inspectionStops;
  if (!stops.length) return;
  const current = inspectedAt.value === null
    ? -1
    : stops.reduce((best, at, index) => Math.abs(at - inspectedAt.value!) < Math.abs(stops[best]! - inspectedAt.value!) ? index : best, 0);
  let index: number | null = null;
  if (event.key === "ArrowRight") index = current < 0 ? 0 : Math.min(stops.length - 1, current + 1);
  else if (event.key === "ArrowLeft") index = current < 0 ? stops.length - 1 : Math.max(0, current - 1);
  else if (event.key === "Home") index = 0;
  else if (event.key === "End") index = stops.length - 1;
  if (index === null) return;
  event.preventDefault();
  inspectedAt.value = stops[index]!;
}
</script>

<template>
  <section class="card quota-value-current" data-qvc :aria-labelledby="headingId">
    <h2 :id="headingId" class="visually-hidden">本周期额度价值</h2>
    <template v-if="detail.current">
      <div class="qvc-top">
        <div class="qvc-head">
          <p class="qvc-big">
            已用 <strong data-qvc-used>{{ headline.used }}</strong><span class="qvc-of"> / 用满约 <span data-qvc-full>{{ headline.full }}</span></span>
          </p>
          <p class="qvc-meta" data-qvc-meta>{{ meta }}</p>
          <p class="qvc-pace" data-qvc-pace :data-tone="pace.tone">{{ pace.text }}</p>
        </div>
        <span class="qvc-chip" data-qvc-conclusion :data-tone="conclusion.tone">{{ conclusion.text }}</span>
      </div>

      <div ref="chartBox" class="qvc-chart">
        <template v-if="chart && chart.hasValues">
          <p :id="captionId" class="visually-hidden">{{ chart.ariaLabel }}</p>
          <svg class="qvc-svg" :viewBox="`0 0 ${chart.width} ${chart.height}`" preserveAspectRatio="xMidYMid meet"
            role="slider" tabindex="0" aria-label="本周期已用和预测时间图" :aria-describedby="captionId"
            aria-valuemin="0" aria-valuemax="100" :aria-valuenow="valueNow" :aria-valuetext="valueText"
            data-qvc-chart :data-qvc-width="chart.width" :data-qvc-now-ms="chart.nowMS"
            :data-qvc-forecast-start-ms="chart.forecast?.start.at_ms"
            @pointerdown="pointerDown" @pointermove="pointerMove" @pointerup="pointerUp"
            @pointercancel="pointerUp" @pointerleave="pointerLeave" @focus="focusChart" @blur="inspectedAt = null"
            @keydown="keydown">
            <defs>
              <pattern :id="hatchId" width="7" height="7" patternUnits="userSpaceOnUse" patternTransform="rotate(45)">
                <line x1="0" y1="0" x2="0" y2="7" stroke="var(--series-2)" stroke-width="1.5" opacity=".22" />
              </pattern>
            </defs>
            <rect x="0" y="0" :width="chart.width" :height="chart.height" fill="transparent" />

            <g aria-hidden="true">
              <template v-for="tick in chart.yTicks" :key="tick.value">
                <line :x1="chart.plotLeft" :x2="chart.plotRight" :y1="tick.y" :y2="tick.y" stroke="var(--border)" stroke-width="1" />
                <text :x="chart.plotLeft - 6" :y="tick.y + 4" text-anchor="end" font-size="11" fill="var(--muted-text)">{{ tick.label }}</text>
              </template>

              <line :x1="chart.nowX" :x2="chart.nowX" :y1="chart.plotTop - 6" :y2="chart.plotBottom"
                stroke="var(--border-strong)" stroke-width="1" stroke-dasharray="2 3" data-qvc-now />

              <template v-if="chart.official">
                <line :x1="chart.plotLeft" :x2="chart.plotRight" :y1="chart.official.y" :y2="chart.official.y"
                  stroke="var(--border-strong)" stroke-width="1.5" stroke-dasharray="1 4" stroke-linecap="round" data-qvc-official-line />
                <text :x="chart.plotRight" :y="chart.official.y - 6" text-anchor="end" font-size="11.5" fill="var(--muted-text)">{{ chart.official.label }}</text>
              </template>

              <template v-if="chart.full">
                <line :x1="chart.plotLeft" :x2="chart.plotRight" :y1="chart.full.y" :y2="chart.full.y"
                  :stroke="chart.full.danger ? 'var(--danger)' : 'var(--muted-text)'"
                  stroke-width="1.5" stroke-dasharray="6 5" data-qvc-full-line />
                <text :x="chart.plotLeft + 6" :y="chart.full.y - 6" font-size="11.5" font-weight="600"
                  :fill="chart.full.danger ? 'var(--danger)' : 'var(--muted-text)'">{{ chart.full.label }}</text>
              </template>

              <template v-if="chart.forecast">
                <path :d="chart.forecast.areaPath" :fill="`url(#${hatchId})`" data-qvc-forecast-area />
                <line :x1="xAt(chart.forecast.start.at_ms)" :y1="yAt(chart.forecast.start.value)"
                  :x2="xAt(chart.forecast.end.at_ms)" :y2="yAt(chart.forecast.end.value)"
                  stroke="var(--series-2)" stroke-width="2.5" stroke-linecap="round"
                  data-qvc-forecast :data-start-ms="chart.forecast.start.at_ms" :data-end-ms="chart.forecast.end.at_ms"
                  :data-end-value="chart.forecast.end.value" />
                <text :x="chart.forecast.label.x" :y="chart.forecast.label.y" :text-anchor="chart.forecast.label.anchor"
                  font-size="12" font-weight="600" fill="var(--ink)">{{ chart.forecast.label.text }}</text>
                <circle :cx="xAt(chart.forecast.end.at_ms)" :cy="yAt(chart.forecast.end.value)" r="4.5"
                  fill="var(--panel)" stroke="var(--series-2)" stroke-width="2" />
              </template>

              <path v-for="(path, index) in chart.usedPaths" :key="index" :d="path" fill="none"
                stroke="var(--series-1)" stroke-width="2.5" stroke-linejoin="round" stroke-linecap="round" data-qvc-used-path />
              <circle v-if="chart.origin && chart.origin.value !== null" :cx="xAt(chart.origin.at_ms)"
                :cy="yAt(chart.origin.value)" r="4.5" fill="var(--panel)" stroke="var(--series-1)" stroke-width="2" data-qvc-origin />

              <template v-if="reading">
                <line :x1="reading.x" :x2="reading.x" :y1="chart.plotTop - 6" :y2="chart.plotBottom" stroke="var(--muted-text)" stroke-width="1" />
                <circle :cx="reading.x" :cy="reading.y" r="4.5" fill="var(--panel)" stroke="var(--ink)" stroke-width="2" />
              </template>

              <text v-for="tick in chart.xTicks" :key="`${tick.label}-${tick.x}`" :x="tick.left" :y="chart.height - 9"
                text-anchor="start" font-size="11.5" :font-weight="tick.bold ? 650 : 400"
                :fill="tick.bold ? 'var(--ink)' : 'var(--muted-text)'" data-qvc-x-tick :data-label="tick.label">{{ tick.label }}</text>
            </g>
          </svg>
          <div v-if="reading" class="qvc-tip" data-qvc-tip :style="tipStyle" aria-hidden="true">
            <div class="qvc-tip-title">{{ tipTitle }}</div>
            <div class="qvc-tip-row"><span>{{ reading.kind === "forecast" ? "预测已用" : "已用" }}</span><strong>{{ quotaValueAmount(reading.value, unit, detail.currency, true) }}</strong></div>
            <div class="qvc-tip-row"><span>占额度</span><span>{{ quotaValuePercent(reading.percent) }}</span></div>
            <div v-if="reading.kind === 'forecast'" class="qvc-tip-row qvc-tip-speed"><span>平均{{ speedUnit }}</span><span>{{ tipSpeed }}</span></div>
          </div>
        </template>
        <p v-else class="qvc-empty" data-qvc-chart-empty>{{ unit === "money" ? "没有可用的固定价格，金额时间图暂时画不出来。" : "本周期还没有可用的 token 时间序列。" }}</p>
      </div>

      <p class="qvc-average" data-qvc-average>{{ average.text }}</p>
      <p v-if="unit === 'tokens'" class="qvc-mix" data-qvc-mix>{{ mix }}</p>
      <div v-if="chart?.legend.length" class="qvc-legend" data-qvc-legend>
        <span v-for="item in chart.legend" :key="item.kind" class="qvc-key">
          <i class="qvc-swatch" :data-kind="item.kind"
            :data-danger="item.kind === 'full' && chart.full?.danger ? 'true' : undefined"></i>{{ item.label }}
        </span>
      </div>
      <p v-if="unit === 'tokens'" class="qvc-foot" data-qvc-token-note>右上角的判断按钱算。缓存命中的 token 比普通输入便宜几十倍，只看 token 数会被使用方式带偏。</p>

      <table v-if="chart" class="visually-hidden" data-qvc-table>
        <caption>本周期时间图数据{{ chart.rowsOmitted ? `（另有 ${chart.rowsOmitted} 个采样点未逐条列出）` : "" }}</caption>
        <thead><tr><th scope="col">时间</th><th scope="col">类型</th><th scope="col">用量</th><th scope="col">占额度</th></tr></thead>
        <tbody>
          <tr v-for="(row, index) in chart.rows" :key="index" :data-qvc-row="row.kind">
            <td>{{ row.time }}</td><td>{{ row.kind === "forecast" ? "预测" : "已用" }}</td><td>{{ row.used }}</td><td>{{ row.percent }}</td>
          </tr>
        </tbody>
      </table>
    </template>
    <p v-else class="qvc-meta" data-qvc-empty>本周期还没有可展示的数据。</p>
  </section>
</template>

<style scoped>
.quota-value-current { min-width: 0; }
.qvc-top { display: flex; align-items: flex-start; gap: 12px 18px; }
.qvc-head { flex: 1 1 320px; min-width: 0; }
.qvc-big { margin: 0; color: var(--ink); font-size: clamp(20px, 2.4vw, 29px); line-height: 1.25; font-weight: 650; letter-spacing: -.4px; font-variant-numeric: tabular-nums; overflow-wrap: anywhere; }
.qvc-of { color: var(--muted-text); font-size: .68em; font-weight: 500; }
.qvc-meta { margin: 6px 0 0; color: var(--muted-text); font-size: 12px; line-height: 1.5; }
.qvc-pace { margin: 6px 0 0; font-size: 13px; line-height: 1.5; }
.qvc-pace[data-tone="hit"] { color: var(--warning); font-weight: 600; }
.qvc-pace[data-tone="slow"] { color: var(--ink); }
.qvc-pace[data-tone="info"] { color: var(--muted-text); }
.qvc-chip { flex: none; margin-left: auto; padding: 4px 10px; border-radius: 999px; font-size: 12px; font-weight: 600; line-height: 1.5; white-space: nowrap; }
.qvc-chip[data-tone="ok"] { color: var(--success); background: var(--success-surface); }
.qvc-chip[data-tone="bad"] { color: var(--danger); background: var(--danger-surface); }
.qvc-chip[data-tone="info"] { color: var(--muted-text); background: var(--subtle); }
.qvc-chart { position: relative; min-width: 0; margin-top: 14px; }
.qvc-svg { display: block; width: 100%; height: auto; border-radius: 6px; touch-action: pan-y; }
.qvc-svg:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 2px; }
.qvc-tip { position: absolute; z-index: 2; min-width: 148px; max-width: min(240px, calc(100% - 16px)); padding: 7px 9px; border: 1px solid var(--border); border-radius: 7px; background: var(--panel); box-shadow: var(--shadow-pop); font-size: 11.5px; line-height: 1.6; pointer-events: none; transition: opacity .12s ease; }
.qvc-tip-title { color: var(--muted-text); font-size: 11px; }
.qvc-tip-row { display: flex; justify-content: space-between; gap: 12px; color: var(--ink); }
.qvc-tip-row > span:first-child { color: var(--muted-text); }
.qvc-tip-speed { border-top: 1px solid var(--border); margin-top: 3px; padding-top: 3px; }
.qvc-empty { margin: 0; padding: 26px 0; color: var(--muted-text); font-size: 12px; }
.qvc-average { margin: 10px 0 0; color: var(--ink); font-size: 12px; line-height: 1.6; }
.qvc-mix { margin: 4px 0 0; color: var(--ink); font-size: 12px; line-height: 1.6; }
.qvc-legend { display: flex; flex-wrap: wrap; gap: 4px 16px; margin-top: 8px; color: var(--muted-text); font-size: 11.5px; }
.qvc-key { display: inline-flex; align-items: center; gap: 5px; }
.qvc-swatch { display: inline-block; width: 22px; height: 0; border-top: 2.5px solid var(--series-1); }
.qvc-swatch[data-kind="forecast"] { border-top-color: var(--series-2); }
.qvc-swatch[data-kind="full"] { border-top-style: dashed; border-top-width: 1.5px; border-top-color: var(--muted-text); }
.qvc-swatch[data-kind="full"][data-danger="true"] { border-top-color: var(--danger); }
.qvc-swatch[data-kind="official"] { border-top-style: dotted; border-top-width: 1.5px; border-top-color: var(--border-strong); }
.qvc-foot { margin: 8px 0 0; color: var(--muted-text); font-size: 11px; line-height: 1.6; }
@media (prefers-reduced-motion: reduce) {
  .qvc-tip { transition: none; }
}
</style>
