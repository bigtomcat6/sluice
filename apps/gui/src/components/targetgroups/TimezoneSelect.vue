<script setup lang="ts">
import { computed, nextTick, onMounted, ref, useId, watch } from "vue";
import {
  filterTimezoneCatalog, formatZoneOffset, orderTimezoneZones, readRecentTimezones,
  timezoneCatalog, usableZone, zoneOffsetMinutes,
} from "../../targetgroups/timezones";
import { browserStorage } from "../../targetgroups/storage";

const props = withDefaults(defineProps<{ modelValue: string; disabled?: boolean }>(), { disabled: false });
const emit = defineEmits<{ "update:modelValue": [zone: string] }>();

const storage = browserStorage();
const uid = useId().replace(/[^A-Za-z0-9_-]/g, "");
const labelId = `tg-zone-label-${uid}`, listId = `tg-zone-list-${uid}`, hintId = `tg-zone-hint-${uid}`;
const input = ref<HTMLInputElement | null>(null);
const open = ref(false), query = ref(""), active = ref(-1), now = ref(Date.now());
const recent = ref<string[]>([]);
const catalog = ref(timezoneCatalog([props.modelValue]));

function localZone(): string {
  try {
    const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
    return typeof zone === "string" ? zone : "";
  } catch { return ""; }
}
function canonicalZone(zone: string): string {
  try { return new Intl.DateTimeFormat("en-US", { timeZone: zone }).resolvedOptions().timeZone || zone; }
  catch { return zone; }
}
function refresh() {
  recent.value = readRecentTimezones(storage);
  catalog.value = timezoneCatalog([props.modelValue, localZone(), ...recent.value]);
}
function refreshIfNeeded() {
  if (!catalog.value.zones.includes(props.modelValue) && usableZone(props.modelValue)) refresh();
}
onMounted(refresh);
watch(() => props.modelValue, refreshIfNeeded);
watch(() => props.disabled, value => { if (value) close(); });

const ordered = computed(() => orderTimezoneZones(catalog.value.zones, recent.value));
const entries = computed(() => ordered.value.map(zone => ({
  zone,
  offset: zoneOffsetMinutes(zone, now.value),
  recent: recent.value.includes(zone),
})));
const filtered = computed(() => {
  const matches = new Set(filterTimezoneCatalog(ordered.value, query.value, now.value));
  const result = entries.value.filter(entry => matches.has(entry.zone));
  const rawTyped = query.value.trim();
  const typed = rawTyped ? canonicalZone(rawTyped) : "";
  // Older WebViews may not expose a full directory. An exactly typed, valid
  // IANA name is still an explicit list choice and is never saved as an offset.
  if (typed && usableZone(typed) && !result.some(entry => entry.zone === typed)) {
    result.unshift({ zone: typed, offset: zoneOffsetMinutes(typed, now.value), recent: false });
  }
  return result;
});
const selectedOffset = computed(() => formatZoneOffset(zoneOffsetMinutes(props.modelValue, now.value)));
const activeDescendant = computed(() => open.value && active.value >= 0 && active.value < filtered.value.length ? optionID(active.value) : undefined);
const displayValue = computed(() => open.value ? query.value : props.modelValue);

function optionID(index: number) { return `${listId}-option-${index}`; }
function optionLabel(entry: { zone: string; offset: number | null; recent: boolean }) {
  return `${entry.zone}，当前偏移 ${formatZoneOffset(entry.offset)}${entry.recent ? "，最近使用" : ""}`;
}
function scrollActive() {
  void nextTick(() => {
    const element = typeof document === "undefined" ? null : document.getElementById(optionID(active.value));
    (element as (HTMLElement & { scrollIntoView?: (options?: ScrollIntoViewOptions) => void }) | null)?.scrollIntoView?.({ block: "nearest" });
  });
}
function openList() {
  if (props.disabled || open.value) return;
  now.value = Date.now();
  refresh();
  query.value = "";
  active.value = filtered.value.findIndex(entry => entry.zone === props.modelValue);
  open.value = true;
  if (active.value >= 0) scrollActive();
}
function close() {
  open.value = false; query.value = ""; active.value = -1;
}
function select(zone: string) {
  if (props.disabled || !usableZone(zone)) return;
  if (zone !== props.modelValue) emit("update:modelValue", zone);
  close();
  void nextTick(() => input.value?.focus());
}
function onInput(event: Event) {
  if (props.disabled) return;
  if (!open.value) { now.value = Date.now(); refresh(); open.value = true; }
  query.value = (event.target as HTMLInputElement).value;
  active.value = -1;
}
function onKeydown(event: KeyboardEvent) {
  if (props.disabled) return;
  if (event.key === "ArrowDown" || event.key === "ArrowUp") {
    event.preventDefault();
    if (!open.value) openList();
    const length = filtered.value.length;
    if (!length) return;
    active.value = event.key === "ArrowDown"
      ? (active.value < 0 ? 0 : (active.value + 1) % length)
      : (active.value < 0 ? length - 1 : (active.value - 1 + length) % length);
    scrollActive();
    return;
  }
  if (event.key === "Enter") {
    if (!open.value) { event.preventDefault(); openList(); return; }
    if (!filtered.value.length) return;
    event.preventDefault();
    select(filtered.value[active.value >= 0 && active.value < filtered.value.length ? active.value : 0].zone);
    return;
  }
  if (event.key === "Escape") {
    if (open.value) { event.preventDefault(); close(); }
    return;
  }
  if (event.key === "Tab") close();
}
</script>

<template>
  <div class="tg-field tg-zone-field">
    <span :id="labelId">时区（IANA）</span>
    <div class="tg-zone">
      <input
        ref="input"
        data-group-timezone
        type="text"
        role="combobox"
        autocomplete="off"
        autocapitalize="off"
        autocorrect="off"
        spellcheck="false"
        maxlength="128"
        :value="displayValue"
        :disabled="disabled"
        :placeholder="'搜索 IANA 时区，如 Shanghai 或 +08:00'"
        :aria-labelledby="labelId"
        :aria-expanded="open"
        aria-autocomplete="list"
        aria-haspopup="listbox"
        :aria-controls="open && filtered.length ? listId : undefined"
        :aria-activedescendant="activeDescendant"
        :aria-describedby="hintId"
        @focus="openList"
        @input="onInput"
        @keydown="onKeydown"
        @blur="close"
      />
      <p :id="hintId" class="tg-note" data-zone-offset-note>
        当前偏移：{{ selectedOffset }}，可能随夏令时变化。保存的是 IANA 时区名，不是偏移。
      </p>
      <p v-if="!catalog.full" class="tg-note" data-zone-limited>当前环境不提供完整 IANA 时区列表；仍可使用已保存、最近或本机时区。</p>
      <ul v-if="open && filtered.length" :id="listId" class="tg-zone-list" role="listbox" :aria-labelledby="labelId" data-zone-list>
        <li
          v-for="(entry, index) in filtered"
          :id="optionID(index)"
          :key="entry.zone"
          class="tg-zone-option"
          role="option"
          :aria-selected="entry.zone === modelValue"
          :aria-label="optionLabel(entry)"
          :data-zone-option="entry.zone"
          :data-recent="entry.recent || undefined"
          :data-current="entry.zone === modelValue || undefined"
          :data-active="index === active || undefined"
          @mousedown.prevent
          @click="select(entry.zone)"
        >
          <span>{{ entry.zone }}</span>
          <small>{{ formatZoneOffset(entry.offset) }}</small>
          <span v-if="entry.recent" class="tg-zone-tag">最近</span>
        </li>
      </ul>
      <p v-else-if="open" class="tg-zone-empty" role="status" data-zone-empty>没有匹配的时区</p>
    </div>
  </div>
</template>
