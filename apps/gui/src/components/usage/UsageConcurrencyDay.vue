<script setup lang="ts">
import { computed, ref, watch } from "vue";
import type { UsageConcurrencyDetail } from "../../control/concurrency-types";
import {
  usageConcurrencyDayChart,
  usageConcurrencyDayTip,
  usageConcurrencyDayVerdict,
} from "./usage-concurrency-day";
import { usageConcurrencyDecimal } from "./usage-concurrency-format";

const props = defineProps<{ detail: UsageConcurrencyDetail; timeZone: string }>();

const chart = computed(() => usageConcurrencyDayChart(props.detail, props.timeZone, 760));
const verdict = computed(() => usageConcurrencyDayVerdict(props.detail));
const active = ref<number | null>(null);
const pinned = ref<number | null>(null);
const inspected = computed(() => active.value ?? pinned.value);
const tip = computed(() => inspected.value === null ? null : usageConcurrencyDayTip(props.detail, inspected.value, props.timeZone));
watch(() => props.detail, () => { active.value = null; pinned.value = null; });

const COLOR: Record<"total" | "line", string> = {
  total: "var(--series-2)",
  line: "var(--series-0)",
};
const crossX = computed(() => {
  const index = inspected.value;
  return index === null ? 0 : chart.value.total.points[index]?.x ?? 0;
});
const ariaValueText = computed(() => tip.value ? [tip.value.title, ...tip.value.rows.map(row => `${row.label} ${row.value}`)].join("，") : "没有选中的时间段");
function inspect(index: number): void {
  active.value = index;
}
function clear(): void {
  active.value = null;
}
function toggle(index: number): void {
  const next = pinned.value === index ? null : index;
  pinned.value = next;
  active.value = next;
}
function focusChart(): void {
  if (inspected.value === null && chart.value.total.points.length) active.value = 0;
}
function step(delta: number): void {
  const length = chart.value.total.points.length;
  if (!length) return;
  const current = inspected.value ?? 0;
  active.value = Math.min(length - 1, Math.max(0, current + delta));
}
function hit(index: number): { x: number; width: number } {
  return chart.value.hits[index] ?? { x: chart.value.plotLeft, width: chart.value.bucketWidth };
}
const tipStyle = computed(() => {
  if (inspected.value === null) return {};
  const ratio = Math.min(1, Math.max(0, crossX.value / chart.value.width));
  return ratio > 0.62
    ? { right: `${Math.max(0, (1 - ratio) * 100)}%` }
    : { left: `${Math.max(0, ratio * 100)}%` };
});
</script>

<template>
  <section class="card concurrency-day" aria-label="当天的变化" data-usage-concurrency-day>
    <div class="concurrency-day-head">
      <h2>当天的变化</h2>
      <span class="supporting">每个点代表 30 分钟</span>
    </div>
    <p class="concurrency-verdict" data-concurrency-day-verdict>{{ verdict }}</p>

    <div class="concurrency-legend" aria-label="图例">
      <span><i class="concurrency-swatch" data-swatch="total"></i>总速度</span>
      <span><i class="concurrency-swatch" data-swatch="line"></i>每条线的平均速度</span>
      <span><i class="concurrency-swatch" data-swatch="bar"></i>同时在跑的请求数（下方小图）</span>
      <span><i class="concurrency-swatch" data-swatch="average"></i>虚线 = 当天平均</span>
    </div>

    <div class="concurrency-chart">
      <svg class="concurrency-svg" :viewBox="`0 0 ${chart.width} ${chart.height}`" role="slider" tabindex="0"
        aria-label="当天速度和并行数随时间的变化" aria-valuemin="0" :aria-valuemax="Math.max(0, chart.total.points.length - 1)"
        :aria-valuenow="inspected ?? 0" :aria-valuetext="ariaValueText" data-concurrency-day-chart
        @focus="focusChart" @blur="clear" @pointerleave="clear"
        @keydown.left.prevent="step(-1)" @keydown.right.prevent="step(1)"
        @keydown.home.prevent="active = 0" @keydown.end.prevent="active = Math.max(0, chart.total.points.length - 1)"
        @keydown.escape.prevent="clear">
        <g aria-hidden="true">
          <line v-for="tick in chart.yTicks" :key="`grid-${tick.value}`" :x1="chart.plotLeft" :x2="chart.plotRight"
            :y1="tick.y" :y2="tick.y" stroke="var(--border)" stroke-width="1" />
          <text v-for="tick in chart.yTicks" :key="`y-${tick.value}`" :x="chart.plotLeft - 8" :y="tick.y + 4"
            text-anchor="end">{{ tick.label }}</text>
          <text :x="chart.plotLeft - 8" :y="chart.plotTop - 12">tok/s</text>

          <line v-for="tick in chart.xTicks" :key="`xgrid-${tick.hour}`" :x1="tick.x" :x2="tick.x"
            :y1="chart.plotTop" :y2="chart.concBottom" stroke="var(--border)" stroke-width="1" />
          <text v-for="tick in chart.xTicks" :key="`x-${tick.hour}`" :x="tick.x" :y="chart.concBottom + 18"
            text-anchor="middle">{{ tick.label }}</text>

          <template v-for="average in chart.averages" :key="`average-${average.key}`">
            <line :x1="chart.plotLeft" :x2="chart.plotRight" :y1="average.y" :y2="average.y"
              :stroke="COLOR[average.key]" stroke-width="1.5" stroke-dasharray="5 4" opacity=".8"
              :data-concurrency-day-average="average.key" :data-value="String(average.value)" />
            <text :x="average.labelX" :y="average.labelY" class="concurrency-label"
              :data-concurrency-day-average-label="average.key">{{ average.label }}</text>
          </template>

          <path v-for="(path, index) in chart.total.paths" :key="`total-${index}`" :d="path.d" fill="none"
            :stroke="COLOR.total" stroke-width="2" stroke-linejoin="round" stroke-linecap="round" data-concurrency-day-path="total" />
          <path v-for="(path, index) in chart.line.paths" :key="`line-${index}`" :d="path.d" fill="none"
            :stroke="COLOR.line" stroke-width="2" stroke-linejoin="round" stroke-linecap="round" data-concurrency-day-path="line" />
          <circle v-for="point in chart.total.isolated" :key="`isolated-total-${point.index}`" :cx="point.x" :cy="point.y"
            r="3" :fill="COLOR.total" data-concurrency-day-isolated="total" :data-index="point.index" />
          <circle v-for="point in chart.line.isolated" :key="`isolated-line-${point.index}`" :cx="point.x" :cy="point.y"
            r="3" :fill="COLOR.line" data-concurrency-day-isolated="line" :data-index="point.index" />

          <text :x="chart.plotLeft" :y="chart.concTop - 8">同时在跑的请求数</text>
          <text :x="chart.plotLeft - 8" :y="chart.concTop + 4" text-anchor="end">{{ chart.concMax }}</text>
          <text :x="chart.plotLeft - 8" :y="chart.concBottom + 4" text-anchor="end">0</text>
          <rect v-for="bar in chart.bars" :key="`bar-${bar.index}`" :x="bar.x" :y="bar.y" :width="bar.width"
            :height="bar.height" :rx="bar.width > 8 ? 2 : 0" fill="var(--subtle)" stroke="var(--muted-text)"
            stroke-width=".5" :data-concurrency-day-bar="bar.index" />
          <template v-if="chart.concurrencyAverage">
            <line :x1="chart.plotLeft" :x2="chart.plotRight" :y1="chart.concurrencyAverage.y" :y2="chart.concurrencyAverage.y"
              stroke="var(--muted-text)" stroke-dasharray="5 4" data-concurrency-day-concurrency-average-line />
            <text :x="chart.plotRight + 8" :y="chart.concurrencyAverage.y + 4" class="concurrency-label"
              data-concurrency-day-concurrency-average>{{ chart.concurrencyAverage.label }}</text>
          </template>
          <template v-if="chart.limit">
            <line :x1="chart.plotLeft" :x2="chart.plotRight" :y1="chart.limit.y" :y2="chart.limit.y"
              stroke="var(--warning)" stroke-dasharray="3 3" data-concurrency-day-limit :data-value="String(chart.limit.value)" />
            <text :x="chart.plotRight + 8" :y="chart.limit.y + 4" class="concurrency-label">{{ chart.limit.label }}</text>
          </template>

          <line :x1="crossX" :x2="crossX" :y1="chart.plotTop" :y2="chart.concBottom" stroke="var(--border-strong)"
            :opacity="inspected === null ? 0 : 1" data-concurrency-day-crosshair />
        </g>

        <rect v-for="(point, index) in chart.total.points" :key="`hit-${index}`" :x="hit(index).x" :y="chart.plotTop"
          :width="hit(index).width" :height="chart.concBottom - chart.plotTop" fill="transparent"
          :data-concurrency-day-hit="index" @pointerenter="inspect(index)" @pointerdown="inspect(index)"
          @pointerup="inspect(index)" @pointerleave="clear" @click="toggle(index)" />
      </svg>

      <div v-if="tip" class="concurrency-tip" data-concurrency-day-tip :style="tipStyle" role="tooltip">
        <strong>{{ tip.title }}</strong>
        <div v-for="row in tip.rows" :key="row.label" class="concurrency-tip-line">
          <span>{{ row.label }}</span><span>{{ row.value }}</span>
        </div>
      </div>
    </div>
  </section>
</template>

<style scoped>
.concurrency-day { min-width: 0; display: grid; gap: 10px; }
.concurrency-day-head { display: flex; align-items: baseline; justify-content: space-between; flex-wrap: wrap; gap: 8px; }
.concurrency-day-head h2 { margin: 0; font-size: 13px; font-weight: 600; color: var(--muted-text); }
.concurrency-day-head .supporting { margin: 0; }
.concurrency-verdict { margin: 0; font-size: 17px; font-weight: 600; line-height: 1.45; }
.concurrency-legend { display: flex; flex-wrap: wrap; gap: 6px 16px; color: var(--muted-text); font-size: 12px; }
.concurrency-legend span { display: inline-flex; align-items: center; gap: 6px; white-space: nowrap; }
.concurrency-swatch { display: inline-block; width: 22px; height: 0; border-top: 2px solid var(--series-2); }
.concurrency-swatch[data-swatch="line"] { border-top-color: var(--series-0); }
.concurrency-swatch[data-swatch="bar"] { width: 22px; height: 8px; border: 1px solid var(--muted-text); background: var(--subtle); }
.concurrency-swatch[data-swatch="average"] { border-top: 1.5px dashed var(--muted-text); }
.concurrency-chart { position: relative; min-width: 0; }
.concurrency-svg { display: block; width: 100%; height: auto; overflow: visible; touch-action: pan-y; }
.concurrency-svg:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 2px; }
.concurrency-svg text { font-size: 11px; fill: var(--muted-text); }
.concurrency-svg .concurrency-label { fill: var(--ink); font-size: 12px; font-weight: 600; }
.concurrency-tip {
  position: absolute; top: 8px; z-index: 2; display: grid; gap: 3px; min-width: 150px;
  max-width: min(260px, calc(100% - 16px)); padding: 8px 10px; border: 1px solid var(--border);
  border-radius: 8px; background: var(--panel); box-shadow: var(--shadow-pop); font-size: 11.5px;
  line-height: 1.55; pointer-events: none;
}
.concurrency-tip-line { display: flex; justify-content: space-between; gap: 12px; color: var(--ink); }
.concurrency-tip-line > span:first-child { color: var(--muted-text); }
</style>
