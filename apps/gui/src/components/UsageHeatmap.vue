<script setup lang="ts">
import { computed, nextTick, ref, watch } from "vue";
import type { UsageBucket, UsageSummary } from "../control/usage-types";
import {
  formatUsageCompact, usageHeatmap, usageHeatmapDayText, usageLegacyCalendarNote,
  type UsageHeatDay, type UsageHeatMetric,
} from "../control/usage-display";
import {calendarSeries,type UsageCalendar} from "../control/usage-calendar";
import SegmentedControl from "./SegmentedControl.vue";

const props = defineProps<{
  summary?: UsageSummary | null; calendar?:UsageCalendar|null; legacyCalendar?:UsageCalendar|null;
  unsupported?:boolean; failed: boolean; legacyFailed?: boolean; loading: boolean;
}>();
const emit = defineEmits<{ select: [bucket: UsageBucket,partial?:boolean] }>();

const metric = ref<UsageHeatMetric>("tokens");
const metricOptions = [{ value: "tokens", label: "Token" }, { value: "requests", label: "请求" }];
const timezone = computed(() => props.calendar ? "UTC" : props.summary?.resolved_query.time.timezone ?? "UTC");
const grid = computed(() => props.calendar ? usageHeatmap(calendarSeries(props.calendar),metric.value,"UTC",true) : props.summary ? usageHeatmap(props.summary.series, metric.value, timezone.value) : null);
// Legacy days keep their archived local date. UTC is only a layout coordinate
// here, so they never share a cell or a scale with the rebuilt UTC calendar.
const legacyGrid = computed(() => props.legacyCalendar ? usageHeatmap(calendarSeries(props.legacyCalendar), metric.value, "UTC", true) : null);
const legacyRange = computed(() => {
  const days = props.legacyCalendar?.days ?? [];
  return days.length ? `${days[0]!.date} – ${days.at(-1)!.date}` : "没有旧日期归档";
});
const unit = computed(() => metric.value === "tokens" ? "Token" : "请求");
const levels = [0, 1, 2, 3, 4];

const root = ref<HTMLElement | null>(null), scroller = ref<HTMLElement | null>(null);
// One tab stop for the whole calendar, on the newest day until moved with the arrow keys.
const roving = ref<{ row: number; column: number } | null>(null);
const focusCell = computed(() => {
  const rows = grid.value?.rows ?? [];
  const wanted = roving.value;
  if (wanted && rows[wanted.row]?.days[wanted.column]?.cell) return wanted;
  for (let column = (rows[0]?.days.length ?? 0) - 1; column >= 0; column--) {
    for (let row = rows.length - 1; row >= 0; row--) if (rows[row]!.days[column]?.cell) return { row, column };
  }
  return null;
});
const tip = ref<{ text: string; left: number; top: number } | null>(null);
const tipStyle = computed(() => tip.value ? { left: `${tip.value.left}px`, top: `${tip.value.top}px` } : {});

function calendarDay(day:UsageHeatDay,calendar:UsageCalendar|null|undefined){return calendar?.days.find(item=>item.date===day.cell?.bucket.label)}
function dayTextFor(day:UsageHeatDay,calendar:UsageCalendar|null|undefined,legacy:boolean):string{
  const info=calendarDay(day,calendar);
  const base=metric.value==="tokens"&&info?.known_tokens.availability==="empty"&&info.filter_coverage!=="pruned"?`${day.label} · Token 无样本`:metric.value==="tokens"&&info?.known_tokens.availability==="numeric_unavailable"?`${day.label} · Token 数值不可用`:usageHeatmapDayText(day,metric.value);
  return base+(info?.approx?" · 近似分摊":"")+(legacy?" · 原时区未知":"")+(info?.filter_coverage==="pruned"?" · 筛选统计不完整":"")+(info?.coverage==="partial"?" · 历史不完整":"")+(info?.detail_state==="summary_only"?" · 明细已清理":info?.detail_state==="unknown"&&!info.drill?" · 明细日期范围不可用":"");
}
const dayText=(day:UsageHeatDay)=>dayTextFor(day,props.calendar,false);
function showTip(day: UsageHeatDay, event: Event): void {
  const box = root.value?.getBoundingClientRect(), target = (event.currentTarget as HTMLElement).getBoundingClientRect();
  if (!box) return;
  tip.value = { text: dayText(day), left: Math.min(Math.max(100, target.left - box.left + target.width / 2), box.width - 100), top: target.top - box.top };
}
function choose(day: UsageHeatDay): void {
  if(props.calendar){const info=calendarDay(day,props.calendar);if(info?.drill)emit("select",{...info.drill,label:info.date},info.detail_state!=="retained");return}
 if (day.cell && (day.cell.level > 0 || day.cell.unknown)) emit("select", day.cell.bucket);
}
async function move(event: KeyboardEvent, row: number, column: number): Promise<void> {
  const rows = grid.value?.rows ?? [];
  const step = { ArrowLeft: [0, -1], ArrowRight: [0, 1], ArrowUp: [-1, 0], ArrowDown: [1, 0] }[event.key];
  if (!step) return;
  event.preventDefault();
  // Days without retained data are not stops, so step over them.
  for (let r = row + step[0]!, c = column + step[1]!; rows[r]?.days[c] !== undefined; r += step[0]!, c += step[1]!) {
    if (!rows[r]!.days[c]?.cell) continue;
    roving.value = { row: r, column: c };
    await nextTick();
    root.value?.querySelector<HTMLElement>(`[data-heat-row="${r}"][data-heat-column="${c}"]`)?.focus();
    return;
  }
}
// A narrow window scrolls the year inside its card with the newest week in sight.
watch(() => props.calendar?.today ?? !!grid.value?.hasData, async shown => {
  if (!shown) return;
  await nextTick();
  if (scroller.value) scroller.value.scrollLeft = scroller.value.scrollWidth;
}, { immediate: true });
</script>
<template>
  <div class="usage-heat-stack">
    <section v-if="failed || calendar || grid?.hasData" ref="root" class="card usage-heat" aria-label="使用热点" data-usage-heatmap :aria-busy="loading">
      <div class="usage-heat-heading">
        <h2>使用热点</h2>
        <span v-if="grid?.peak && !failed" class="usage-heat-peak" data-usage-heat-peak>最高 {{ grid.peak.label }} · {{ formatUsageCompact(grid.peak.value) }} {{ unit }}</span>
        <span v-if="!failed" class="usage-heat-legend" aria-hidden="true"><i class="usage-heat-cell" data-missing="true"></i>无数据<span class="usage-heat-scale">少<i v-for="level in levels" :key="level" class="usage-heat-cell" :data-level="level"></i>多</span><i class="usage-heat-cell" data-unknown="true"></i>未知</span>
        <SegmentedControl v-if="!failed" v-model="metric" :options="metricOptions" label="热点指标" />
      </div>
      <p v-if="failed" class="supporting" role="status" data-usage-heat-error>{{ unsupported ? "全年统计需要升级 Core，其余用量不受影响。" : "热点图暂不可用，其余用量不受影响。" }}</p>
      <div v-else-if="grid" ref="scroller" class="usage-heat-scroll">
        <div class="usage-heat-grid" role="grid" :aria-label="`最近一年每天${unit}`" @mouseleave="tip = null">
          <div v-for="(row, rowIndex) in grid.rows" :key="row.label" class="usage-heat-row" role="row">
            <span class="visually-hidden" role="rowheader">{{ row.label }}</span>
            <template v-for="(day, column) in row.days" :key="column">
              <button v-if="day?.cell" type="button" class="usage-heat-cell" role="gridcell" data-usage-heat-cell :data-heat-row="rowIndex" :data-heat-column="column" :data-level="day.cell.level" :data-unknown="day.cell.unknown || undefined" :data-partial="day.cell.partial || undefined"
                :tabindex="focusCell?.row === rowIndex && focusCell?.column === column ? 0 : -1" :aria-label="dayText(day)"
                @click="choose(day)" @keydown="move($event, rowIndex, column)" @mouseenter="showTip(day, $event)" @focus="roving = { row: rowIndex, column }; showTip(day, $event)" @blur="tip = null"></button>
              <span v-else-if="day" class="usage-heat-cell" role="gridcell" data-missing="true" :aria-label="dayText(day)" @mouseenter="showTip(day, $event)"></span>
              <span v-else class="usage-heat-gap" role="gridcell"></span>
            </template>
          </div>
          <div class="usage-heat-axis" aria-hidden="true" data-usage-heat-axis>
            <span v-for="month in grid.months" :key="month.column" :style="{ gridColumn: `${month.column + 1} / span ${month.span}` }">{{ month.label }}</span>
          </div>
        </div>
      </div>
      <div v-if="tip" class="usage-heat-tip" :style="tipStyle" aria-hidden="true">{{ tip.text }}</div>
    </section>

    <section v-if="legacyCalendar || (legacyFailed && !unsupported)" class="card usage-heat usage-heat-legacy" aria-label="旧本地日期归档" data-usage-heat-legacy>
      <div class="usage-heat-heading">
        <h2>旧本地日期归档</h2>
        <span class="usage-heat-peak" data-usage-legacy-range>{{ legacyRange }}</span>
      </div>
      <p class="supporting" data-usage-legacy-note>{{ usageLegacyCalendarNote() }}</p>
      <p v-if="legacyFailed && !legacyCalendar" class="supporting" role="status" data-usage-legacy-error>旧本地日期归档暂不可用；上面的 UTC 统计不受影响。</p>
      <div v-else-if="legacyGrid" class="usage-heat-scroll">
        <div class="usage-heat-grid" role="grid" :aria-label="`旧本地日期归档每天${unit}；原时区未知`">
          <div v-for="row in legacyGrid.rows" :key="row.label" class="usage-heat-row" role="row">
            <span class="visually-hidden" role="rowheader">{{ row.label }}</span>
            <template v-for="(day, column) in row.days" :key="column">
              <span v-if="day?.cell" class="usage-heat-cell" role="gridcell" data-legacy-cell :data-level="day.cell.level" :data-unknown="day.cell.unknown || undefined" :data-partial="day.cell.partial || undefined" :aria-label="dayTextFor(day, legacyCalendar, true)" :title="dayTextFor(day, legacyCalendar, true)"></span>
              <span v-else-if="day" class="usage-heat-cell" role="gridcell" data-missing="true" :aria-label="`${day.label} · 没有旧归档数据`"></span>
              <span v-else class="usage-heat-gap" role="gridcell"></span>
            </template>
          </div>
          <div class="usage-heat-axis" aria-hidden="true">
            <span v-for="month in legacyGrid.months" :key="month.column" :style="{ gridColumn: `${month.column + 1} / span ${month.span}` }">{{ month.label }}</span>
          </div>
        </div>
      </div>
    </section>
  </div>
</template>
<style scoped>
.usage-heat-stack { display: grid; gap: 14px; min-width: 0; }
.usage-heat { position: relative; min-width: 0; padding-block: 14px; }
.usage-heat-legacy { border-style: dashed; }
.usage-heat-legacy .usage-heat-grid { opacity: .9; }
.usage-heat-heading { display: flex; align-items: center; flex-wrap: wrap; gap: 6px 14px; margin-bottom: 10px; }
.usage-heat-heading h2 { margin: 0; font-size: 14px; }
.usage-heat-peak { flex: 1 1 auto; min-width: 0; color: var(--muted-text); font-size: 12px; }
.usage-heat[aria-busy="true"] .usage-heat-grid { opacity: .7; }
.usage-heat-scroll { overflow-x: auto; padding-bottom: 2px; }
.usage-heat-grid { display: grid; gap: 3px; min-width: 580px; max-width: 900px; margin-inline: auto; }
.usage-heat-row, .usage-heat-axis { display: grid; grid-template-columns: repeat(53, minmax(0, 1fr)); column-gap: 3px; align-items: center; }
.usage-heat-axis { margin-top: 4px; color: var(--muted-text); font-size: 11px; line-height: 1.3; }
.usage-heat-axis > span { min-width: 0; overflow: hidden; white-space: nowrap; }
.usage-heat-cell, .usage-heat-gap { display: block; aspect-ratio: 1; min-width: 0; padding: 0; border: 0; border-radius: 3px; }
.usage-heat-cell { background: var(--subtle); }
/* A day with no retained data is an outline, so it never reads as a quiet day. */
.usage-heat-cell[data-missing] { background: transparent; box-shadow: inset 0 0 0 1px var(--border); }
button.usage-heat-cell:hover { background: var(--subtle); outline: 1px solid var(--border-strong); outline-offset: -1px; }
button.usage-heat-cell:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 1px; }
.usage-heat-cell[data-level="1"], button.usage-heat-cell[data-level="1"]:hover { background: color-mix(in srgb, var(--accent-ink) 22%, var(--subtle)); }
.usage-heat-cell[data-level="2"], button.usage-heat-cell[data-level="2"]:hover { background: color-mix(in srgb, var(--accent-ink) 45%, var(--subtle)); }
.usage-heat-cell[data-level="3"], button.usage-heat-cell[data-level="3"]:hover { background: color-mix(in srgb, var(--accent-ink) 70%, var(--subtle)); }
.usage-heat-cell[data-level="4"], button.usage-heat-cell[data-level="4"]:hover { background: var(--accent-ink); }
.usage-heat-cell[data-unknown], button.usage-heat-cell[data-unknown]:hover { background: repeating-linear-gradient(135deg, var(--muted-text) 0 1px, var(--subtle) 1px 4px); }
.usage-heat-cell[data-partial]:not([data-unknown]) { box-shadow: inset 0 0 0 1px var(--warning); }
.usage-heat-tip { position: absolute; z-index: 3; transform: translate(-50%, calc(-100% - 6px)); padding: 4px 8px; border: 1px solid var(--border); border-radius: 6px; background: var(--panel); font-size: 11px; white-space: nowrap; pointer-events: none; box-shadow: 0 2px 8px var(--overlay); }
.usage-heat-legend { display: inline-flex; align-items: center; gap: 3px; color: var(--muted-text); font-size: 11px; }
.usage-heat-legend i { width: 11px; flex: none; }
.usage-heat-scale { display: inline-flex; align-items: center; gap: 3px; margin-inline: 8px; }
</style>
