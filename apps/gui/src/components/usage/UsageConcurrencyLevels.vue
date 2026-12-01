<script setup lang="ts">
import { computed, ref, watch } from "vue";
import type { UsageConcurrencyDetail } from "../../control/concurrency-types";
import {
  usageConcurrencyLevelAria,
  usageConcurrencyLevelChart,
  usageConcurrencyLevelSubtitle,
  usageConcurrencyLevelTable,
  usageConcurrencyLevelTip,
  usageConcurrencyLevelVerdict,
} from "./usage-concurrency-levels";

const props = defineProps<{ detail: UsageConcurrencyDetail }>();

const chart = computed(() => usageConcurrencyLevelChart(props.detail, 760));
const verdict = computed(() => usageConcurrencyLevelVerdict(props.detail));
const subtitle = computed(() => usageConcurrencyLevelSubtitle(props.detail));
const table = computed(() => usageConcurrencyLevelTable(props.detail));
const active = ref<number | null>(null);
const pinned = ref<number | null>(null);
const inspected = computed(() => active.value ?? pinned.value);
const tip = computed(() => inspected.value === null ? null : usageConcurrencyLevelTip(props.detail, inspected.value));
watch(() => props.detail, () => { active.value = null; pinned.value = null; });

const COLOR: Record<"total" | "line", string> = {
  total: "var(--series-2)",
  line: "var(--series-0)",
};

function inspect(concurrency: number): void {
  active.value = concurrency;
}
function clear(): void {
  active.value = null;
}
function toggle(concurrency: number): void {
  const next = pinned.value === concurrency ? null : concurrency;
  pinned.value = next;
  active.value = next;
}
const hitsStyle = computed(() => ({
  left: `${chart.value.plotLeft / chart.value.width * 100}%`,
  right: `${(1 - chart.value.plotRight / chart.value.width) * 100}%`,
  top: `${chart.value.plotTop / chart.value.height * 100}%`,
  bottom: `${(1 - chart.value.sampleBottom / chart.value.height) * 100}%`,
}));
function hitStyle(hit: { x: number; width: number }): Record<string, string> {
  return {
    left: `${(hit.x - chart.value.plotLeft) / (chart.value.plotRight - chart.value.plotLeft) * 100}%`,
    width: `${hit.width / (chart.value.plotRight - chart.value.plotLeft) * 100}%`,
  };
}
function moveFocus(event: KeyboardEvent, concurrency: number, step: number): void {
  const svg = (event.currentTarget as HTMLElement | null)?.parentElement;
  const hits = svg ? [...svg.querySelectorAll<HTMLElement>("[data-concurrency-hit]")] : [];
  const index = hits.findIndex(hit => Number(hit.getAttribute("data-concurrency-hit")) === concurrency);
  if (index < 0) return;
  let target = index + step;
  if (event.key === "Home") target = 0;
  else if (event.key === "End") target = hits.length - 1;
  if (target < 0 || target >= hits.length) return;
  hits[target]?.focus();
}
const tipStyle = computed(() => {
  const value = chart.value, current = inspected.value, hit = current === null ? undefined : value.hits.find(item => item.concurrency === current);
  if (!hit) return {};
  const ratio = Math.min(1, Math.max(0, (hit.x + hit.width / 2) / value.width));
  return ratio > 0.62
    ? { right: `${Math.max(0, (1 - ratio) * 100)}%` }
    : { left: `${Math.max(0, ratio * 100)}%` };
});

const sampleLabel = computed(() => chart.value.series.find(series => series.set === "avg72" && series.key === "total")?.points ?? []);
</script>

<template>
  <section class="card concurrency-levels" aria-label="开几条最快" data-usage-concurrency-levels>
    <h2>开几条最快</h2>
    <p class="concurrency-verdict" data-concurrency-verdict>{{ verdict }}</p>
    <p class="concurrency-sub" data-concurrency-subtitle>{{ subtitle }}</p>

    <div class="concurrency-legend" aria-label="图例">
      <span><i class="concurrency-swatch" data-swatch="total"></i>总速度（所有线加起来）</span>
      <span><i class="concurrency-swatch" data-swatch="line"></i>每条线的平均速度</span>
      <span><i class="concurrency-swatch" data-swatch="today"></i>实线 = 当天</span>
      <span><i class="concurrency-swatch" data-swatch="avg72"></i>虚线 = 72 小时平均</span>
      <span><i class="concurrency-swatch" data-swatch="hollow"></i>空心 = 样本不到 10 分钟</span>
    </div>

    <div class="concurrency-chart">
      <svg class="concurrency-svg" :viewBox="`0 0 ${chart.width} ${chart.height}`" role="img"
        :aria-label="chart.ariaLabel" data-concurrency-chart>
        <g aria-hidden="true">
          <line v-for="tick in chart.yTicks" :key="`grid-${tick.value}`" :x1="chart.plotLeft" :x2="chart.plotRight"
            :y1="tick.y" :y2="tick.y" stroke="var(--border)" stroke-width="1" />
          <text v-for="tick in chart.yTicks" :key="`y-${tick.value}`" :x="chart.plotLeft - 8" :y="tick.y + 4"
            text-anchor="end">{{ tick.label }}</text>
          <text :x="chart.plotLeft - 8" :y="chart.plotTop - 12">tok/s</text>

          <text v-for="tick in chart.xTicks" :key="`x-${tick.concurrency}`" :x="tick.x" :y="chart.plotBottom + 18"
            text-anchor="middle" :data-concurrency-xtick="tick.concurrency">{{ tick.label }}</text>
          <text :x="(chart.plotLeft + chart.plotRight) / 2" :y="chart.plotBottom + 38" text-anchor="middle">同时在跑的请求数（条）</text>

          <template v-for="series in chart.series" :key="`${series.set}-${series.key}`">
            <path v-for="segment in series.segments" :key="`${series.set}-${series.key}-${segment.fromK}-${segment.toK}`"
              :d="segment.d" fill="none" :stroke="COLOR[series.key]" :stroke-width="series.set === 'avg72' ? 1.5 : 2"
              :stroke-dasharray="series.set === 'avg72' ? '5 4' : undefined" :opacity="segment.faded ? 0.45 : 1"
              stroke-linecap="round" stroke-linejoin="round"
              :data-concurrency-segment="`${series.set}-${series.key}`" :data-from="segment.fromK" :data-to="segment.toK"
              :data-faded="segment.faded ? 'true' : 'false'" />
            <template v-for="point in series.points" :key="`${series.set}-${series.key}-${point.concurrency}`">
              <circle v-if="point.value !== null && point.y !== null" :cx="point.x" :cy="point.y"
                :r="series.set === 'avg72' ? 3.2 : 4.5"
                :fill="point.hollow ? 'var(--panel)' : COLOR[series.key]"
                :stroke="point.hollow ? COLOR[series.key] : 'var(--panel)'" :stroke-width="point.hollow ? 2 : 1"
                :data-concurrency-point="`${series.set}-${series.key}`" :data-set="series.set" :data-key="series.key"
                :data-level="point.concurrency" :data-hollow="point.hollow ? 'true' : 'false'" />
            </template>
          </template>

          <g v-if="chart.best" data-concurrency-best>
            <circle :cx="chart.best.x" :cy="chart.best.y" r="8" fill="none" stroke="var(--series-2)" stroke-width="1.5" />
            <text :x="chart.best.labelX" :y="chart.best.labelY" text-anchor="middle" class="concurrency-label" data-concurrency-best-label>{{ chart.best.label }}</text>
          </g>

          <g v-if="chart.limit">
            <line :x1="chart.limit.x" :x2="chart.limit.x" :y1="chart.plotTop" :y2="chart.sampleBottom"
              stroke="var(--muted-text)" stroke-width="1.2" stroke-dasharray="5 4" data-concurrency-limit />
            <text :x="chart.limit.labelX" :y="chart.limit.labelY" :text-anchor="chart.limit.anchor"
              class="concurrency-label" data-concurrency-limit-label>{{ chart.limit.label }}</text>
          </g>

          <text :x="chart.plotLeft - 8" :y="chart.sampleTop + (chart.sampleBottom - chart.sampleTop) / 2 + 4"
            text-anchor="end">样本</text>
          <rect v-for="bar in chart.bars" :key="`sample-${bar.concurrency}`" :x="bar.x" :y="bar.y" :width="bar.width"
            :height="bar.height" rx="3" fill="var(--muted-text)" :opacity="bar.opacity"
            :data-concurrency-sample="bar.concurrency" />
          <text :x="chart.plotRight + 8" :y="chart.sampleBottom - 2">72 小时里观察了多久</text>
        </g>
      </svg>

      <div class="concurrency-hits" :style="hitsStyle" role="group" aria-label="每个并行数的速度，使用左右方向键查看">
        <button v-for="hit in chart.hits" :key="`hit-${hit.concurrency}`" type="button" class="concurrency-hit"
          :style="{ left: hitStyle(hit).left, width: hitStyle(hit).width }"
          :data-concurrency-hit="hit.concurrency" :aria-label="usageConcurrencyLevelAria(detail, hit.concurrency)"
          :aria-pressed="pinned === hit.concurrency ? 'true' : 'false'"
          @pointerenter="inspect(hit.concurrency)" @pointerdown="inspect(hit.concurrency)"
          @pointerup="inspect(hit.concurrency)" @pointerleave="clear"
          @focus="inspect(hit.concurrency)" @blur="clear" @click="toggle(hit.concurrency)"
          @keydown.left.prevent="moveFocus($event, hit.concurrency, -1)"
          @keydown.right.prevent="moveFocus($event, hit.concurrency, 1)"
          @keydown.home.prevent="moveFocus($event, hit.concurrency, -1000)"
          @keydown.end.prevent="moveFocus($event, hit.concurrency, 1000)"
          @keydown.escape.prevent="clear" />
      </div>

      <div v-if="tip" class="concurrency-tip" data-concurrency-tip :style="tipStyle" role="tooltip">
        <strong>{{ tip.title }}</strong>
        <div class="concurrency-tip-row" data-concurrency-tip-row="today">
          <b>当天</b>
          <template v-if="tip.today">
            <span>总速度 {{ tip.today.total }} · 每条线 {{ tip.today.line }}</span>
            <span class="supporting">样本 {{ tip.today.sample }}{{ tip.today.enough ? "" : "，太少，仅供参考" }}</span>
          </template>
          <span v-else class="supporting">没有这个并行数</span>
        </div>
        <div class="concurrency-tip-row" data-concurrency-tip-row="avg72">
          <b>72 小时平均</b>
          <template v-if="tip.avg72">
            <span>总速度 {{ tip.avg72.total }} · 每条线 {{ tip.avg72.line }}</span>
            <span class="supporting">样本 {{ tip.avg72.sample }}{{ tip.avg72.enough ? "" : "，太少，仅供参考" }}</span>
          </template>
          <span v-else class="supporting">没有这个并行数</span>
        </div>
      </div>
    </div>

    <p v-if="!sampleLabel.length" class="supporting">近 72 小时还没有可用的并行速度样本。</p>

    <details class="concurrency-table" data-concurrency-table>
      <summary>查看数据表</summary>
      <table>
        <thead>
          <tr><th scope="col">并行数</th><th scope="col">当天 总</th><th scope="col">当天 每条</th><th scope="col">当天 样本</th><th scope="col">72h 总</th><th scope="col">72h 每条</th><th scope="col">72h 样本</th></tr>
        </thead>
        <tbody>
          <tr v-for="row in table.rows" :key="row.concurrency" :data-concurrency-table-row="row.concurrency">
            <td>{{ row.concurrency === 16 ? "16+" : row.concurrency }}</td>
            <td>{{ row.todayTotal }}</td><td>{{ row.todayLine }}</td><td>{{ row.todaySample }}</td>
            <td>{{ row.avgTotal }}</td><td>{{ row.avgLine }}</td><td>{{ row.avgSample }}</td>
          </tr>
        </tbody>
      </table>
    </details>
  </section>
</template>

<style scoped>
.concurrency-levels { min-width: 0; display: grid; gap: 10px; }
.concurrency-levels h2 { margin: 0; font-size: 13px; font-weight: 600; color: var(--muted-text); }
.concurrency-verdict { margin: 0; font-size: 17px; font-weight: 600; line-height: 1.45; }
.concurrency-sub { margin: -4px 0 0; font-size: 13px; color: var(--muted-text); line-height: 1.55; }
.concurrency-legend { display: flex; flex-wrap: wrap; gap: 6px 16px; color: var(--muted-text); font-size: 12px; }
.concurrency-legend span { display: inline-flex; align-items: center; gap: 6px; white-space: nowrap; }
.concurrency-swatch { display: inline-block; width: 22px; height: 0; border-top: 2px solid var(--series-2); }
.concurrency-swatch[data-swatch="line"] { border-top-color: var(--series-0); }
.concurrency-swatch[data-swatch="today"] { border-top-color: var(--muted-text); }
.concurrency-swatch[data-swatch="avg72"] { border-top: 1.5px dashed var(--muted-text); }
.concurrency-swatch[data-swatch="hollow"] { width: 10px; height: 10px; border: 1.5px solid var(--muted-text); border-radius: 50%; }
.concurrency-chart { position: relative; min-width: 0; }
.concurrency-svg { display: block; width: 100%; height: auto; overflow: visible; touch-action: pan-y; }
.concurrency-svg text { font-size: 11px; fill: var(--muted-text); }
.concurrency-svg .concurrency-label { fill: var(--ink); font-size: 12px; font-weight: 600; }
.concurrency-hits { position: absolute; display: block; touch-action: pan-y; }
.concurrency-hit {
  position: absolute; top: 0; bottom: 0; min-width: 0; padding: 0;
  border: 0; border-radius: 3px; background: transparent; cursor: pointer;
}
.concurrency-hit:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: -2px; }
.concurrency-tip {
  position: absolute; top: 8px; z-index: 2; display: grid; gap: 6px; min-width: 170px;
  max-width: min(290px, calc(100% - 16px)); padding: 8px 10px; border: 1px solid var(--border);
  border-radius: 8px; background: var(--panel); box-shadow: var(--shadow-pop); font-size: 11.5px;
  line-height: 1.55; pointer-events: none;
}
.concurrency-tip-row { display: grid; gap: 1px; }
.concurrency-tip-row b { color: var(--ink); }
.concurrency-tip-row span { color: var(--ink); }
.concurrency-tip-row .supporting { color: var(--muted-text); }
.concurrency-table { font-size: 12px; color: var(--muted-text); }
.concurrency-table table { border-collapse: collapse; margin-top: 8px; color: var(--ink); font-variant-numeric: tabular-nums; }
.concurrency-table th, .concurrency-table td { padding: 3px 10px; border-bottom: 1px solid var(--border); text-align: right; white-space: nowrap; }
.concurrency-table th:first-child, .concurrency-table td:first-child { text-align: left; }
@media (prefers-reduced-motion: reduce) { .concurrency-tip { transition: none; } }
</style>
