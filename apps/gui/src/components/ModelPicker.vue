<script lang="ts">
import type { VNodeChild } from "vue";

export interface PickerRow { id: string; name?: string; logoId?: string; logoName?: string }
export interface PickerGroup { key: string; name: string; rows: PickerRow[]; railMore?: boolean }
</script>
<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from "vue";
import BrandLogo from "./BrandLogo.vue";

type DetailMode = "selected" | "hover";
const props = withDefaults(defineProps<{
  groups: PickerGroup[];
  selected?: string | null;
  filter?: (row: PickerRow) => boolean;
  emptyText?: string | ((query: string) => string);
  title?: string;
  hint?: string;
  head?: boolean;
  groupHeads?: boolean;
  placeholder?: string;
  search?: boolean;
  rail?: boolean;
  detail?: boolean;
  hoverDetail?: boolean;
  reserveDetail?: boolean;
  railLabel?: string;
  listLabel?: string;
  searchLabel?: string;
  searchPlaceholder?: string;
  disabled?: boolean;
}>(), {
  selected: null, head: true, groupHeads: true, search: true, rail: true, detail: true, hoverDetail: true, reserveDetail: true,
  railLabel: "按厂商筛选", listLabel: "选择模型", searchLabel: "搜索模型", searchPlaceholder: "搜索模型", disabled: false,
});
const emit = defineEmits<{ select: [id: string] }>();
defineSlots<{
  lead?: () => VNodeChild;
  toolbar?: () => VNodeChild;
  rail?: (props: { group: PickerGroup; active: boolean; select: () => void }) => VNodeChild;
  group?: (props: { group: PickerGroup }) => VNodeChild;
  list?: (props: { groups: PickerGroup[]; rows: PickerRow[]; selected: string | null; hovered: string | null; select: (row: PickerRow) => void; enter: (row: PickerRow) => void; leave: () => void }) => VNodeChild;
  row?: (props: { row: PickerRow; selected: boolean; select: () => void }) => VNodeChild;
  "row-leading"?: (props: { row: PickerRow }) => VNodeChild;
  "row-meta"?: (props: { row: PickerRow }) => VNodeChild;
  "row-end"?: (props: { row: PickerRow }) => VNodeChild;
  "row-trailing"?: (props: { row: PickerRow }) => VNodeChild;
  detail?: (props: { row: PickerRow; mode: DetailMode }) => VNodeChild;
  empty?: (props: { query: string }) => VNodeChild;
}>();
const query = defineModel<string>("query", { default: "" });
const railKey = ref("all"), hovered = ref<string | null>(null);
let leaveTimer: ReturnType<typeof setTimeout> | undefined;

const allRows = computed(() => props.groups.flatMap(group => group.rows));
const visibleGroups = computed(() => props.groups.map(group => ({
  ...group,
  rows: group.rows.filter(row => {
    const q = query.value.trim().toLowerCase();
    return (!q || row.id.toLowerCase().includes(q) || (row.name ?? "").toLowerCase().includes(q)) && (props.filter?.(row) ?? true);
  }),
})));
type Line = { head: true; key: string; group: PickerGroup } | { head: false; key: string; row: PickerRow };
const lines = computed<Line[]>(() => {
  if (railKey.value !== "all") {
    const group = visibleGroups.value.find(g => g.key === railKey.value);
    return group ? group.rows.map(row => ({ head: false, key: `m:${row.id}`, row })) : [];
  }
  return visibleGroups.value.filter(group => group.rows.length).flatMap(group => [
    ...(props.groupHeads ? [{ head: true, key: `h:${group.key}`, group }] : []),
    ...group.rows.map(row => ({ head: false, key: `m:${row.id}`, row })),
  ]) as Line[];
});
const hasRows = computed(() => lines.value.some(line => !line.head));
const visibleRows = computed(() => visibleGroups.value.flatMap(group => group.rows));
const railIndex = computed(() => props.groups.findIndex(group => group.key === railKey.value));
const thumb = computed(() => railIndex.value < 0 ? 0 : 45 + railIndex.value * 40);
const selectedRow = computed(() => allRows.value.find(row => row.id === props.selected) ?? null);
const hoverRow = computed(() => hovered.value === null ? null : allRows.value.find(row => row.id === hovered.value) ?? null);
const emptyMessage = computed(() => {
  const custom = props.emptyText;
  if (typeof custom === "function") return custom(query.value);
  if (custom !== undefined) return custom;
  const q = query.value.trim();
  return q ? `没有匹配「${q}」的模型。` : "这个厂商下没有已添加的模型。";
});
watch(() => props.groups.map(group => group.key).join("/"), () => {
  if (railKey.value !== "all" && !props.groups.some(group => group.key === railKey.value)) railKey.value = "all";
});
watch(allRows, rows => { if (hovered.value !== null && !rows.some(row => row.id === hovered.value)) hovered.value = null; });
function choose(row: PickerRow) { if (props.disabled) return; hovered.value = null; emit("select", row.id); }
function enter(id: string) { clearTimeout(leaveTimer); hovered.value = id === props.selected ? null : id; }
function leave() { clearTimeout(leaveTimer); leaveTimer = setTimeout(() => { hovered.value = null; }, 80); }
function setRail(key: string) { railKey.value = key; hovered.value = null; }
function resetHover() { hovered.value = null; }
onUnmounted(() => clearTimeout(leaveTimer));
</script>
<template>
  <div class="model-picker">
    <div v-if="head" class="ma-head" :class="{ bare: !title && !hint }">
      <div v-if="title || hint" class="ma-title"><h2 v-if="title">{{ title }}</h2><p v-if="hint">{{ hint }}</p></div>
      <div class="ma-tools">
        <slot name="lead" />
        <input v-if="search" v-model="query" class="ma-search" type="search" :aria-label="searchLabel" :placeholder="searchPlaceholder" autocomplete="off" spellcheck="false" data-model-search @input="resetHover">
        <slot name="toolbar" />
      </div>
    </div>
    <div class="ma-cols">
      <nav v-if="rail" class="ma-rail" :aria-label="railLabel">
        <span class="ma-thumb" aria-hidden="true" :style="{ transform: `translateY(${thumb}px)` }"></span>
        <button type="button" class="ma-rb" data-tip="全部模型" aria-label="全部模型" :aria-pressed="railKey === 'all'" data-rail="all" @click="setRail('all')"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M2.5 2.5h4v4h-4zM9.5 2.5h4v4h-4zM2.5 9.5h4v4h-4zM9.5 9.5h4v4h-4z" fill="none" stroke="currentColor" stroke-width="1.2"/></svg></button>
        <span class="ma-sep" aria-hidden="true"></span>
        <button v-for="group in groups" :key="group.key" type="button" class="ma-rb" :data-tip="group.name" :aria-label="group.name" :aria-pressed="railKey === group.key" :data-rail="group.key" @click="setRail(group.key)">
          <slot name="rail" :group="group" :active="railKey === group.key" :select="() => setRail(group.key)">
            <BrandLogo v-if="!group.railMore" class="ma-vlogo" type="model" :id="group.rows[0]?.logoId ?? group.rows[0]?.id ?? group.key" :name="group.rows[0]?.logoName ?? group.rows[0]?.name" /><span v-else class="ma-other" aria-hidden="true">···</span>
          </slot>
        </button>
      </nav>
      <div class="ma-list" role="group" :aria-label="listLabel" @mouseleave="leave">
        <slot v-if="$slots.list" name="list" :groups="visibleGroups" :rows="visibleRows" :selected="selected" :hovered="hovered" :select="choose" :enter="row => enter(row.id)" :leave="leave" />
        <template v-else>
          <template v-for="line in lines" :key="line.key">
            <div v-if="line.head" class="ma-group" data-vendor-head><slot name="group" :group="line.group">{{ line.group.name }}</slot></div>
            <article v-else class="ma-rowline" :class="{ on: line.row.id === selected }">
              <slot name="row" :row="line.row" :selected="line.row.id === selected" :select="() => choose(line.row)">
                <button type="button" class="ma-row" :aria-pressed="line.row.id === selected" :aria-label="`${line.row.name || line.row.id}，${line.row.id}${line.row.id === selected ? '，已选' : ''}`" :data-model-row="line.row.id" @click="choose(line.row)" @mouseenter="enter(line.row.id)" @focus="enter(line.row.id)" @blur="leave">
                  <slot name="row-leading" :row="line.row"><BrandLogo class="ma-mlogo" type="model" :id="line.row.logoId ?? line.row.id" :name="line.row.logoName ?? line.row.name" /></slot>
                  <span class="ma-name">{{ line.row.name || line.row.id }}</span>
                  <span v-if="$slots['row-meta']" class="ma-meta"><slot name="row-meta" :row="line.row" /></span>
                  <span v-if="$slots['row-end']" class="ma-end"><slot name="row-end" :row="line.row" /></span>
                </button>
              </slot>
              <div v-if="$slots['row-trailing']" class="ma-rowtail"><slot name="row-trailing" :row="line.row" /></div>
            </article>
          </template>
          <p v-if="!hasRows" class="ma-empty">{{ emptyMessage }}</p>
          <slot v-if="!hasRows" name="empty" :query="query" />
        </template>
      </div>
      <div v-if="detail && (reserveDetail || selectedRow || (hoverDetail && hoverRow))" class="ma-side">
        <section v-if="placeholder && !selectedRow && !(hoverDetail && hoverRow)" class="ma-panel ma-placeholder" data-panel="empty"><p>{{ placeholder }}</p></section>
        <section v-if="selectedRow" class="ma-panel" :class="{ hidden: !!hoverRow && hoverDetail }" :aria-label="`${selectedRow.name || selectedRow.id} 的详情`" data-panel="selected" :inert="!!hoverRow && hoverDetail || undefined">
          <slot name="detail" :row="selectedRow" :mode="'selected'">
            <div class="mp-default-detail"><BrandLogo type="model" :id="selectedRow.logoId ?? selectedRow.id" :name="selectedRow.logoName ?? selectedRow.name" /><div><b>{{ selectedRow.name || selectedRow.id }}</b><code>{{ selectedRow.id }}</code></div></div>
          </slot>
        </section>
        <section v-if="hoverRow && hoverDetail" class="ma-panel peek" role="tooltip" :aria-label="`${hoverRow.name || hoverRow.id} 的详情`" data-panel="hover">
          <slot name="detail" :row="hoverRow" :mode="'hover'">
            <div class="mp-default-detail"><BrandLogo type="model" :id="hoverRow.logoId ?? hoverRow.id" :name="hoverRow.logoName ?? hoverRow.name" /><div><b>{{ hoverRow.name || hoverRow.id }}</b><code>{{ hoverRow.id }}</code></div></div>
          </slot>
        </section>
      </div>
    </div>
  </div>
</template>
<style scoped>
.model-picker {
  --ma-mono: var(--mono, ui-monospace, "SF Mono", Menlo, Consolas, monospace);
  min-height: 100%; box-sizing: border-box; display: flex; flex-direction: column; gap: 12px;
}
.ma-head { display: flex; align-items: flex-end; justify-content: space-between; flex-wrap: wrap; gap: 8px 16px; }
.ma-title { min-width: 0; } .ma-title h2 { margin: 0; font-size: 15px; } .ma-title p { margin: 2px 0 0; font-size: 12px; color: var(--muted-text); }
.ma-tools { flex: 1 1 180px; max-width: 420px; min-width: 0; display: flex; align-items: center; justify-content: flex-end; gap: 8px; }
.ma-head.bare .ma-tools { flex: 1 1 auto; max-width: none; justify-content: flex-start; }
.ma-search { flex: 1 1 180px; max-width: 300px; min-width: 0; box-sizing: border-box; height: 34px; padding: 0 14px; border: 1px solid var(--border); border-radius: 999px; background: var(--panel); color: var(--ink); font: inherit; }
.ma-search:focus { outline: none; border-color: var(--accent-ink); box-shadow: 0 0 0 2px var(--accent-surface); }
.ma-cols { flex: 1 1 auto; display: flex; gap: 12px; align-items: flex-start; flex-wrap: wrap; }
.ma-rail { position: relative; flex: none; width: 48px; box-sizing: border-box; padding: 6px; border-radius: 12px; background: var(--surface); display: flex; flex-direction: column; align-items: center; gap: 4px; }
.ma-thumb { position: absolute; z-index: 0; left: 6px; top: 6px; width: 36px; height: 36px; border-radius: 9px; background: var(--panel); box-shadow: inset 0 0 0 1px var(--border), var(--shadow-raised); transition: transform .26s cubic-bezier(.22,1,.36,1); pointer-events: none; }
.ma-rb { position: relative; z-index: 1; flex: none; width: 36px; height: 36px; margin: 0; padding: 0; border: 0; border-radius: 9px; background: transparent; color: var(--muted-text); display: inline-grid; place-items: center; }
.ma-rb svg { width: 16px; height: 16px; } .ma-rb[aria-pressed="true"] { color: var(--ink); } .ma-rb > * { opacity: .72; transition: opacity .15s; } .ma-rb[aria-pressed="true"] > *, .ma-rb:hover > * { opacity: 1; }
.ma-rb[data-tip]:hover::after { content: attr(data-tip); position: absolute; z-index: 6; left: calc(100% + 10px); top: 50%; transform: translateY(-50%); padding: 3px 8px; border-radius: 6px; background: var(--ink); color: var(--panel); font-size: 11.5px; font-weight: 500; line-height: 16px; white-space: nowrap; pointer-events: none; opacity: 1; }
/* BrandLogo's own scoped 34px has the same specificity as a plain class, so qualify every size. */
.brand-logo.ma-vlogo { width: 18px; height: 18px; } .ma-other { font-weight: 700; letter-spacing: -1px; }
.ma-sep { flex: none; width: 22px; height: 1px; background: var(--border); }
.ma-list { flex: 1 1 240px; min-width: 0; display: flex; flex-direction: column; gap: 2px; }
.ma-group { height: 24px; box-sizing: border-box; padding: 6px 12px 0; font-size: 11px; font-weight: 600; letter-spacing: .06em; color: var(--muted-text); }
.ma-rowline { display: flex; align-items: center; gap: 6px; min-width: 0; overflow: hidden; border: 1px solid transparent; border-radius: 12px; background: transparent; }
.ma-rowline:hover { background: var(--surface); } .ma-rowline.on { border-color: var(--control-text); background-color: var(--subtle); color: var(--ink); }
.ma-rowline.on :deep(.ma-more), .ma-rowline.on :deep(.model-unused), .ma-rowline.on :deep(.brand-logo.provider-initial) { background-color: var(--panel); }
.ma-row { flex: 1 1 auto; display: flex; align-items: center; gap: 10px; min-width: 0; height: 40px; margin: 0; padding: 0 12px; border: 0; border-radius: 12px; background: transparent; color: var(--ink); font: inherit; text-align: left; }
.ma-row:hover { background: transparent; }
.ma-row:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 2px; }
.brand-logo.ma-mlogo { width: 20px; height: 20px; }
/* One row: logo, name, at most one grey secondary item, then one right-hand slot. The secondary item yields space first. */
.ma-name { flex: 0 1 auto; min-width: 48px; font-weight: 600; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.ma-meta { flex: 0 1000 auto; min-width: 0; display: flex; align-items: center; font-size: 12px; color: var(--muted-text); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.ma-end { flex: none; margin-left: auto; display: inline-flex; align-items: center; gap: 8px; }
.ma-rowtail { flex: none; display: flex; align-items: center; gap: 6px; padding-right: 8px; }
.ma-empty { margin: 0; padding: 8px 12px; font-size: 12px; color: var(--muted-text); }
.ma-side { position: relative; flex: 0 0 300px; max-width: 100%; align-self: stretch; min-height: 360px; }
.ma-panel { position: absolute; inset: 0; z-index: 1; box-sizing: border-box; overflow-y: auto; display: flex; flex-direction: column; gap: 12px; padding: 14px 16px; border: 1px solid var(--border); border-radius: 16px; background: var(--panel); transition: opacity .16s ease, transform .22s cubic-bezier(.22,1,.36,1); }
.ma-placeholder { display: grid; place-items: center; } .ma-placeholder p { margin: 0; font-size: 13px; color: var(--muted-text); }
.ma-panel.hidden { opacity: 0; transform: translateY(4px); pointer-events: none; }
.ma-panel.peek { z-index: 2; box-shadow: var(--shadow-pop); animation: mp-in .16s ease; }
.mp-default-detail { display: flex; align-items: center; gap: 10px; min-width: 0; } .mp-default-detail .brand-logo { width: 28px; height: 28px; } .mp-default-detail > div { min-width: 0; display: grid; gap: 3px; } .mp-default-detail b { font-weight: 650; overflow-wrap: anywhere; } .mp-default-detail code { font-family: var(--ma-mono); font-size: 11.5px; color: var(--muted-text); overflow-wrap: anywhere; }
@keyframes mp-in { from { opacity: 0; } }
@container (max-width: 620px) { .ma-side { flex-basis: 100%; min-height: 320px; } }
@media (prefers-reduced-motion: reduce) { .ma-thumb, .ma-panel { transition: none; } .ma-panel.peek { animation: none; } }
</style>
