<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, useId, watch } from "vue";
import type { QuotaValueResult } from "../../control/quota-value-types";
import SegmentedControl from "../SegmentedControl.vue";
import {
  historyAxisTicks,
  historyAxisValue,
  historyAvailability,
  historyFoot,
  historyLabelPlacements,
  historyLegend,
  historyRows,
  historySummary,
  historyTitle,
  type QuotaHistoryPriceBasis,
  type QuotaHistoryRow,
} from "./quota-value-history";

const props = defineProps<{
  detail: QuotaValueResult;
  unit: "money" | "tokens";
  timeZone: string;
}>();

const titleId = `quota-history-title-${useId()}`;
const plot = ref<HTMLElement | null>(null);
const width = ref(640);
const basis = ref<string>("deepseek");
const basisValue = computed<QuotaHistoryPriceBasis>(() => basis.value === "provider" ? "provider" : "deepseek");
const availability = computed(() => historyAvailability(props.detail, width.value));
const priceOptions = computed(() => [
  {
    value: "deepseek",
    label: "DeepSeek 官方价",
    disabled: !availability.value.deepseek,
    attrs: {
      "data-history-price": "deepseek",
      title: availability.value.deepseek ? undefined : "这个窗口没有完整的 DeepSeek 官方价数据",
    },
  },
  {
    value: "provider",
    label: "提供商价",
    disabled: !availability.value.provider,
    attrs: {
      "data-history-price": "provider",
      title: availability.value.provider ? undefined : "这个窗口没有完整的提供商价格",
    },
  },
]);

// DeepSeek official price remains the default even when its evidence is
// partial. A partial provider basis is never offered, so leave provider for
// DeepSeek if a refresh removes that complete basis.
watch(
  [() => props.detail, () => props.unit, availability],
  () => {
    if (props.unit !== "money") return;
    if (basis.value === "provider" && !availability.value.provider) basis.value = "deepseek";
  },
  { immediate: true },
);

let observer: ResizeObserver | null = null;
function measure(): void {
  const measured = Math.round(plot.value?.clientWidth ?? 0);
  if (measured > 0) width.value = Math.max(240, measured);
}
function observePlot(): void {
  observer?.disconnect();
  if (!plot.value) return;
  measure();
  if (observer) observer.observe(plot.value);
}
onMounted(() => {
  if (typeof ResizeObserver === "function") {
    observer = new ResizeObserver(entries => {
      const measured = Math.round(entries[0]?.contentRect.width ?? 0);
      if (measured > 0) width.value = Math.max(240, measured);
    });
  }
  observePlot();
});
watch(plot, () => observePlot(), { flush: "post" });
onBeforeUnmount(() => observer?.disconnect());

const view = computed(() => historyRows(props.detail, props.unit, basisValue.value, width.value, props.timeZone));
const title = computed(() => historyTitle(props.unit));
const summary = computed(() => historySummary(view.value));
const foot = computed(() => historyFoot(props.unit, basisValue.value));
const legend = computed(() => historyLegend(props.unit, basisValue.value));
const chartWidth = computed(() => Math.max(240, Math.round(width.value)));
const chartHeight = 210;
const margin = { left: 64, right: 8, top: 10, bottom: 28 };
const plotWidth = computed(() => Math.max(1, chartWidth.value - margin.left - margin.right));
const ticks = computed(() => historyAxisTicks(Math.max(0, ...view.value.rows.map(row => row.used === null ? 0 : row.used + (row.unused ?? 0)))));
const axisMax = computed(() => Math.max(1, ticks.value[ticks.value.length - 1] ?? 1));
const y = (value: number) => margin.top + (1 - value / axisMax.value) * (chartHeight - margin.top - margin.bottom);
const bars = computed(() => {
  const rows = view.value.rows;
  if (!rows.length) return [];
  const band = plotWidth.value / rows.length;
  const barWidth = Math.min(34, band * 0.6);
  return rows.map((row, index) => {
    const center = margin.left + band * (index + 0.5);
    const x = center - barWidth / 2;
    const usedSegments = row.used === null ? [] : row.segments.filter(segment => segment.value > 0).map(segment => {
      const bottom = row.segments
        .slice(0, row.segments.indexOf(segment))
        .reduce((total, item) => total + item.value, 0);
      return {
        key: segment.key,
        x,
        y: y(bottom + segment.value),
        height: Math.max(0, y(bottom) - y(bottom + segment.value)),
      };
    });
    const used = row.used ?? 0;
    const unused = row.used === null ? null : row.unused;
    return {
      row,
      x,
      center,
      width: barWidth,
      usedSegments,
      unused: unused === null || unused <= 0 ? null : {
        x,
        y: y(used + unused),
        height: Math.max(0, y(used) - y(used + unused)),
      },
      partial: row.partial && row.used !== null,
    };
  });
});
const labels = computed(() => historyLabelPlacements(view.value.rows, margin.left, plotWidth.value));
const active = ref<number | null>(null);
const pinned = ref<number | null>(null);
const shown = computed(() => active.value ?? pinned.value);
const activeRow = computed<QuotaHistoryRow | null>(() => shown.value === null ? null : view.value.rows[shown.value] ?? null);
const TIP_HALF = 120;
const tipLeft = computed(() => {
  const row = activeRow.value;
  const slot = row ? bars.value[row.index] : undefined;
  if (!slot) return "0";
  const left = Math.min(Math.max(slot.center, TIP_HALF + 4), chartWidth.value - TIP_HALF - 4);
  return `${left / chartWidth.value * 100}%`;
});
const hitsStyle = computed(() => ({
  left: `${margin.left / chartWidth.value * 100}%`,
  right: `${margin.right / chartWidth.value * 100}%`,
  top: `${margin.top / chartHeight * 100}%`,
  bottom: `${margin.bottom / chartHeight * 100}%`,
  gridTemplateColumns: `repeat(${Math.max(1, view.value.rows.length)}, minmax(0, 1fr))`,
}));
watch(() => view.value.rows, () => {
  active.value = null;
  pinned.value = null;
});
function hover(index: number): void {
  active.value = index;
}
function unpin(): void {
  active.value = null;
}
function toggle(index: number): void {
  pinned.value = pinned.value === index ? null : index;
  active.value = index;
}
function moveFocus(event: KeyboardEvent, index: number, step: number): void {
  const target = index + step;
  if (target < 0 || target >= view.value.rows.length) return;
  const buttons = (event.currentTarget as HTMLElement).parentElement?.querySelectorAll<HTMLElement>("[data-history-bar]");
  buttons?.[target]?.focus();
}
</script>

<template>
  <section class="quota-history-card" :aria-labelledby="titleId">
    <div class="quota-history-head">
      <h2 :id="titleId">{{ title }}</h2>
      <SegmentedControl v-if="unit === 'money' && view.rows.length" v-model="basis" :options="priceOptions" label="价格依据" size="sm" />
    </div>
    <template v-if="view.rows.length">
      <p class="quota-history-summary" data-history-summary>{{ summary }}</p>
      <div class="quota-history-legend" role="list" aria-label="图例">
        <span v-for="item in legend" :key="item.key" role="listitem">
          <i class="quota-history-swatch" :data-swatch="item.key" aria-hidden="true"></i>{{ item.label }}
        </span>
      </div>
      <div ref="plot" class="quota-history-plot">
        <svg class="quota-history-svg" :viewBox="`0 0 ${chartWidth} ${chartHeight}`" role="img" :aria-label="`${title}，${view.rows.length} 个周期`">
          <g aria-hidden="true">
            <line v-for="tick in ticks" :key="`grid-${tick}`" :x1="margin.left" :x2="chartWidth - margin.right"
              :y1="y(tick)" :y2="y(tick)" class="quota-history-grid" />
            <text v-for="tick in ticks" :key="`label-${tick}`" :x="margin.left - 6" :y="y(tick) + 3.5"
              text-anchor="end" class="quota-history-axis-text">{{ historyAxisValue(tick, unit, view.currency) }}</text>
            <g v-for="bar in bars" :key="`bar-${bar.row.index}`">
              <rect v-for="segment in bar.usedSegments" :key="segment.key" :x="segment.x" :y="segment.y"
                :width="bar.width" :height="segment.height" :class="`quota-history-segment quota-history-${segment.key}`" />
              <rect v-if="bar.unused" :x="bar.unused.x" :y="bar.unused.y" :width="bar.width"
                :height="bar.unused.height" class="quota-history-segment quota-history-unused" />
              <rect v-if="bar.partial" :x="bar.x - 1" :y="margin.top" :width="bar.width + 2"
                :height="Math.max(0, chartHeight - margin.top - margin.bottom)" class="quota-history-partial" />
            </g>
            <g>
              <text v-for="label in labels" v-show="label.visible" :key="`tick-${label.index}`" :x="label.x"
                :y="chartHeight - 8" text-anchor="middle" class="quota-history-bar-label"
                :class="{ 'quota-history-bar-label-current': label.current }">{{ label.text }}</text>
            </g>
          </g>
        </svg>
        <div class="quota-history-hits" :style="hitsStyle" role="group" aria-label="每个周期的用量，使用左右方向键查看">
          <button v-for="(row, index) in view.rows" :key="`hit-${row.index}`" type="button" class="quota-history-hit"
            :data-history-bar="index" :data-partial="row.partial ? 'true' : undefined" :aria-label="row.aria"
            :aria-pressed="pinned === index ? 'true' : 'false'" @pointerenter="hover(index)" @pointerdown="hover(index)"
            @pointerleave="unpin" @focus="hover(index)" @blur="unpin" @click="toggle(index)"
            @keydown.left.prevent="moveFocus($event, index, -1)" @keydown.right.prevent="moveFocus($event, index, 1)"
            @keydown.enter.prevent="toggle(index)" @keydown.space.prevent="toggle(index)"
            @keydown.home.prevent="moveFocus($event, index, -index)"
            @keydown.end.prevent="moveFocus($event, index, view.rows.length - 1 - index)" />
        </div>
        <div v-if="activeRow" class="quota-history-tip" :style="{ left: tipLeft }" role="tooltip">
          <span class="quota-history-tip-time">{{ activeRow.range }}</span>
          <span v-for="line in activeRow.lines" :key="line.label" class="quota-history-tip-line">
            <span>{{ line.label }}</span><span>{{ line.value }}</span>
          </span>
          <span v-if="activeRow.partial" class="quota-history-tip-note">部分数据未知</span>
        </div>
      </div>
      <p class="quota-history-foot">{{ foot }}</p>
    </template>
    <p v-else class="quota-history-empty" data-history-empty>开始记录后，用过一个周期才有数据</p>
  </section>
</template>

<style scoped>
.quota-history-card {
  min-width: 0;
  display: grid;
  gap: 10px;
  padding: 18px 18px 14px;
  border: 1px solid var(--border);
  border-radius: 12px;
  background: var(--panel);
  color: var(--ink);
}
.quota-history-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px 12px;
  min-width: 0;
}
.quota-history-head h2 {
  min-width: 0;
  margin: 0;
  font-size: 15px;
  font-weight: 650;
  overflow-wrap: anywhere;
}
.quota-history-summary {
  margin: 0;
  font-size: 13.5px;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
}
.quota-history-legend {
  display: flex;
  flex-wrap: wrap;
  gap: 6px 18px;
  color: var(--muted-text);
  font-size: 12.5px;
}
.quota-history-legend > span {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
}
.quota-history-swatch {
  display: inline-block;
  flex: none;
  width: 12px;
  height: 12px;
  border-radius: 2px;
}
.quota-history-swatch[data-swatch="used"],
.quota-history-swatch[data-swatch="offpeak"] {
  background: var(--series-0);
}
.quota-history-swatch[data-swatch="peak"] {
  background: var(--series-2);
}
.quota-history-swatch[data-swatch="unused"] {
  box-sizing: border-box;
  border: 1px dashed var(--border-strong);
  background: var(--panel);
}
.quota-history-plot {
  position: relative;
  min-width: 0;
}
.quota-history-svg {
  display: block;
  width: 100%;
  height: auto;
  overflow: hidden;
  touch-action: pan-y;
}
.quota-history-grid {
  stroke: var(--border);
  stroke-width: 1;
}
.quota-history-axis-text {
  fill: var(--muted-text);
  font-size: 10px;
  font-variant-numeric: tabular-nums;
}
.quota-history-segment {
  pointer-events: none;
}
.quota-history-offpeak,
.quota-history-used {
  fill: var(--series-0);
}
.quota-history-peak {
  fill: var(--series-2);
}
.quota-history-unused {
  fill: var(--panel);
  stroke: var(--border-strong);
  stroke-width: 1;
  stroke-dasharray: 3 2;
}
.quota-history-partial {
  fill: none;
  stroke: var(--warning);
  stroke-width: 1;
  stroke-dasharray: 2 2;
  pointer-events: none;
}
.quota-history-bar-label {
  fill: var(--muted-text);
  font-size: 10.5px;
  font-variant-numeric: tabular-nums;
}
.quota-history-bar-label-current {
  fill: var(--ink);
  font-weight: 650;
}
.quota-history-hits {
  position: absolute;
  display: grid;
  align-items: stretch;
  touch-action: pan-y;
}
.quota-history-hit {
  min-width: 0;
  padding: 0;
  border: 0;
  border-radius: 3px;
  background: transparent;
  cursor: pointer;
}
.quota-history-hit:focus-visible {
  outline: 2px solid var(--accent-ink);
  outline-offset: -2px;
}
.quota-history-tip {
  position: absolute;
  top: 0;
  z-index: 2;
  display: grid;
  gap: 2px;
  min-width: 116px;
  max-width: min(240px, calc(100% - 8px));
  padding: 8px 10px;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--panel);
  color: var(--ink);
  box-shadow: var(--shadow-pop);
  font-size: 11.5px;
  line-height: 1.5;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
  pointer-events: none;
  transform: translateX(-50%);
}
.quota-history-tip-time {
  color: var(--muted-text);
  font-size: 11px;
}
.quota-history-tip-line {
  display: flex;
  justify-content: space-between;
  gap: 16px;
  min-width: 0;
}
.quota-history-tip-line > span {
  min-width: 0;
  overflow-wrap: anywhere;
}
.quota-history-tip-line > span:first-child {
  color: var(--muted-text);
}
.quota-history-tip-note {
  color: var(--warning);
}
.quota-history-foot,
.quota-history-empty {
  margin: 0;
  color: var(--muted-text);
  font-size: 12px;
  overflow-wrap: anywhere;
}
</style>
