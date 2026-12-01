<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref } from "vue";
import type { ConfigProviderModel } from "../control/config-client";
import type { ModelConfig } from "../control/api/schema";
import { sanitize } from "../control/display";

type CapabilityKey = "video" | "audio" | "reasoning" | "image" | "pdf" | "tools" | "text";
interface CapabilityRow {
  key: CapabilityKey;
  label: string;
  value: string;
  muted?: boolean;
  note?: string;
  details?: string[];
  icon: string;
}
const ICONS: Record<CapabilityKey | "unknown", string> = {
  video: "M2 4.2h7.2a1 1 0 0 1 1 1v5.6a1 1 0 0 1-1 1H2a1 1 0 0 1-1-1V5.2a1 1 0 0 1 1-1zM10.4 5.8l4.4-2.2v8l-4.4-2.2",
  audio: "M2.2 6.2h2.4l3-2.4v8.4l-3-2.4H2.2zM10.4 5.2c1.2.6 1.8 1.7 1.8 2.8s-.6 2.2-1.8 2.8M12.2 3.1c2.2 1.1 3.4 2.9 3.4 4.9s-1.2 3.8-3.4 4.9",
  reasoning: "M8 2.2a3.9 3.9 0 0 0-2.3 7.1c.5.4.9 1 .9 1.8h2.8c0-.8.4-1.4.9-1.8A3.9 3.9 0 0 0 8 2.2zM6.5 13.1h3M8 13.1v1.2M3.4 6.3H1.8M14.2 6.3h-1.6M4.4 2.9l-1-1M11.6 2.9l1-1",
  image: "M2 3.2h12a1 1 0 0 1 1 1v8.6a1 1 0 0 1-1 1H2a1 1 0 0 1-1-1V4.2a1 1 0 0 1 1-1zM2 10.8l3.2-3.2 3 3 3.4-3.4L14.8 11M10.4 5.2h.01",
  pdf: "M4.2 1.8h5.2l3.4 3.4v9a1 1 0 0 1-1 1H4.2a1 1 0 0 1-1-1v-11.4a1 1 0 0 1 1-1zM9.4 1.8v3.6h3.4M4.8 9.2h6.4M4.8 11.6h6.4",
  tools: "M9.8 2.2a3.4 3.4 0 0 0-4.2 4.4L2 10.4a1.8 1.8 0 0 0 2.6 2.6l3.8-3.6a3.4 3.4 0 0 0 4.4-4.2l-2 2-1.4-1.4z",
  text: "M3 3.4h10M3 6.6h10M3 9.8h7",
  unknown: "M8 2.2a5.8 5.8 0 1 0 0 11.6 5.8 5.8 0 0 0 0-11.6zM6.1 6.2a2 2 0 0 1 3.9.6c0 1.2-1.4 1.3-1.4 2.4M8 11.8h.01",
};

const props = defineProps<{ model: ConfigProviderModel; snapshotModel?: ModelConfig; runtimeRefusedAt?: string | null }>();
// Only a capability object from the same-version Core snapshot is an effective
// answer. Its absence is unknown, never a locally recomputed static guess.
const cap = computed(() => props.snapshotModel?.upstream === (props.model.upstream || props.model.model)
  ? props.snapshotModel.capabilities : undefined);
const effective = computed(() => cap.value ?? null);
const upstreamImage = computed(() => cap.value?.image_upstream ?? null);
const modalities = computed(() => new Set([...(cap.value?.input_modalities ?? []), ...(cap.value?.output_modalities ?? [])].map(modalityKind)));
const direction = (key: CapabilityKey): string => {
  const hasIn = (cap.value?.input_modalities ?? []).some(value => modalityKind(value) === key);
  const hasOut = (cap.value?.output_modalities ?? []).some(value => modalityKind(value) === key);
  return hasIn && hasOut ? "输入和输出" : hasOut ? "输出" : "输入";
};
function modalityKind(value: string): CapabilityKey | null {
  const kind = value.toLowerCase().split(";")[0]!.trim();
  if (kind === "image" || kind.startsWith("image/")) return "image";
  if (kind === "video" || kind.startsWith("video/")) return "video";
  if (kind === "audio" || kind.startsWith("audio/")) return "audio";
  if (kind === "pdf" || kind === "application/pdf") return "pdf";
  return null;
}
// A missing whole object is unknown. Its presence carries the same-version
// Core's exact effective booleans even when optional evidence was omitted.
const unknown = computed(() => !cap.value);
const userImage = computed(() => props.model.spec?.images === true ? "支持" : props.model.spec?.images === false ? "不支持" : "跟随上游");
const imageUpstreamText = computed(() => upstreamImage.value === true ? "支持" : upstreamImage.value === false ? "不支持" : "未知");
const sourceText = computed(() => {
  if (!cap.value?.refreshed_at && !cap.value?.failed_at) return "尚未刷新";
  const refreshed = cap.value.refreshed_at ? `上次成功 ${sanitize(cap.value.refreshed_at)}` : "尚未成功刷新";
  return `来源：上游模型列表 · ${refreshed}`;
});
const failureText = computed(() => {
  if (!cap.value?.failed_at) return "";
  const reason = cap.value.refresh_error ? `（${sanitize(cap.value.refresh_error)}）` : "";
  const kept = cap.value.refreshed_at && cap.value.image_upstream !== null ? "，沿用上次结果" : "";
  return `上次刷新失败 ${sanitize(cap.value.failed_at)}${reason}${kept}`;
});
const rows = computed<CapabilityRow[]>(() => {
  const out: CapabilityRow[] = [];
  if (modalities.value.has("video")) out.push({ key: "video", label: "视频", value: direction("video"), muted: true, note: "上游支持，router 暂不转发", icon: ICONS.video });
  if (modalities.value.has("audio")) out.push({ key: "audio", label: "音频", value: direction("audio"), muted: true, note: "上游支持，router 暂不转发", icon: ICONS.audio });
  if (effective.value?.reasoning) out.push({ key: "reasoning", label: "推理", value: "✓", icon: ICONS.reasoning });
  const imageDetails = [
    effective.value ? `当前图片声明：${effective.value.images ? "支持" : "不支持"}（不代表路由可转发）` : "当前图片声明：未知（当前 Core 快照未提供）",
    `你的设置：${userImage.value}`,
    `上游结果：${imageUpstreamText.value}`,
    sourceText.value,
    failureText.value,
    props.runtimeRefusedAt ? `运行时拒图：${sanitize(props.runtimeRefusedAt)}（首次，Core 本次运行）` : "运行时拒图：未知（Core 重启后不保留）",
  ].filter(Boolean);
  out.push({ key: "image", label: "图片", value: effective.value ? (effective.value.images ? "输入" : "不支持") : "未知", icon: ICONS.image, details: imageDetails });
  if (modalities.value.has("pdf")) out.push({ key: "pdf", label: "PDF", value: direction("pdf"), muted: true, note: "上游支持，router 暂不转发", icon: ICONS.pdf });
  if (effective.value?.tools) out.push({ key: "tools", label: "工具", value: "✓", icon: ICONS.tools });
  out.push({ key: "text", label: "文本", value: "输入和输出", icon: ICONS.text });
  return out;
});
const chips = computed(() => {
  if (unknown.value) return [{ key: "unknown" as const, label: "未知", muted: true, icon: ICONS.unknown }];
  return rows.value
    .filter(row => row.key !== "image" || effective.value?.images === true)
    .map(row => ({ key: row.key, label: row.label, muted: row.muted, icon: row.icon }));
});
const shownChips = computed(() => chips.value.slice(0, 2));
const overflow = computed(() => Math.max(0, chips.value.length - 2));
const open = ref(false), pinned = ref(false), trigger = ref<HTMLButtonElement | null>(null), popover = ref<HTMLElement | null>(null);
// The provider-details dialog is a native modal. A body-level portal would be
// painted outside the top layer and made inert, so it could neither cover the
// dialog nor receive focus. Hosting the panel inside the same dialog keeps it in
// the top layer; position:fixed keeps it out of the dialog's scroll clipping.
const teleportTo = ref<HTMLElement | string>("body");
const position = ref({ left: "0px", top: "0px" });
let hoverTimer: ReturnType<typeof setTimeout> | undefined;
function place() {
  const bounds = trigger.value?.getBoundingClientRect();
  if (!bounds) return;
  const width = Math.min(280, window.innerWidth - 16);
  const left = Math.max(8, Math.min(window.innerWidth - width - 8, bounds.right - width));
  const height = popover.value?.offsetHeight ?? 0;
  const top = Math.max(8, Math.min(bounds.bottom + 6, window.innerHeight - height - 8));
  position.value = { left: `${left}px`, top: `${top}px` };
}
async function show() {
  if (hoverTimer) clearTimeout(hoverTimer);
  // The provider detail dialog is the modal layer; a body portal would be
  // painted behind it and inert. Keep the panel in the same dialog so it can
  // cover the dialog content and stay focusable.
  teleportTo.value = trigger.value?.closest("dialog") ?? "body";
  place();
  open.value = true;
  await nextTick();
  place();
}
function scheduleHide() {
  if (pinned.value) return;
  if (hoverTimer) clearTimeout(hoverTimer);
  hoverTimer = setTimeout(() => { if (!pinned.value) open.value = false; }, 120);
}
function toggle() {
  pinned.value = !pinned.value;
  if (pinned.value) { void show().then(() => popover.value?.focus({ preventScroll: true })); }
  else open.value = false;
}
function onFocus() { void show(); }
function onBlur(event: FocusEvent) {
  const next = event.relatedTarget as HTMLElement | null;
  if (next && popover.value?.contains(next)) return;
  if (!pinned.value) open.value = false;
}
function onPopoverEnter() { if (hoverTimer) clearTimeout(hoverTimer); }
function onPopoverLeave() { scheduleHide(); }
function onKeydown(event: KeyboardEvent) {
  if (event.key !== "Escape" || !open.value) return;
  // Escape dismisses only this inner layer; the surrounding provider dialog owns
  // its own cancel handling and must stay open. Capture-phase prevents the
  // native dialog's close request too.
  event.preventDefault();
  event.stopPropagation();
  // Restore focus first: focusing the trigger runs its own show(), so the close
  // must be the last write or the panel would immediately reopen.
  trigger.value?.focus({ preventScroll: true });
  open.value = false;
  pinned.value = false;
}
// The provider dialog is modal, so a keydown inside it reaches the document
// through this capture listener even when focus is inside a native control. The
// listener is window-wide but acts only while this panel is open, and opening the
// panel requires interaction with this trigger.
if (typeof window !== "undefined") window.addEventListener("keydown", onKeydown, true);
onBeforeUnmount(() => {
  if (hoverTimer) clearTimeout(hoverTimer);
  if (typeof window !== "undefined") window.removeEventListener("keydown", onKeydown, true);
});
</script>
<template>
  <div class="capability-cell-wrap" @pointerenter="show" @pointerleave="scheduleHide">
    <button ref="trigger" type="button" class="capability-cell" :aria-expanded="open" aria-haspopup="dialog" :aria-label="`${model.model} 的能力详情`" data-capability-cell @focus="onFocus" @blur="onBlur" @click="toggle">
      <span v-for="chip in shownChips" :key="chip.key" class="capability-chip" :class="{ muted: chip.muted }" :data-capability-chip="chip.key">
        <svg viewBox="0 0 16 16" aria-hidden="true"><path :d="chip.icon" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round"></path></svg>
        <span>{{ chip.label }}</span>
      </span>
      <span v-if="overflow > 0" class="capability-chip more" :data-capability-more="overflow">+{{ overflow }}</span>
    </button>
    <Teleport :to="teleportTo">
      <div v-if="open" ref="popover" class="capability-popover" role="dialog" tabindex="-1" :aria-label="`${model.model} 的能力`" data-capability-popover :style="{ left: position.left, top: position.top }" @pointerenter="onPopoverEnter" @pointerleave="onPopoverLeave">
        <p class="capability-popover-title">{{ sanitize(model.upstream || model.model) }}</p>
        <p v-if="unknown" class="supporting" data-capability-unknown>当前 Core 快照未提供生效能力；下方保留你的设置与上游结果，文本始终是输入和输出。</p>
        <ul class="capability-rows">
          <li v-for="row in rows" :key="row.key" :class="{ muted: row.muted }" :data-capability-row="row.key">
            <svg viewBox="0 0 16 16" aria-hidden="true"><path :d="row.icon" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round"></path></svg>
            <span class="capability-row-name">{{ row.label }}</span>
            <span class="capability-row-value">{{ row.value }}</span>
            <span v-if="row.note" class="capability-row-note">{{ row.note }}</span>
            <ul v-if="row.details" class="capability-details">
              <li v-for="detail in row.details" :key="detail">{{ detail }}</li>
            </ul>
          </li>
        </ul>
      </div>
    </Teleport>
  </div>
</template>
<style scoped>
.capability-cell-wrap { min-width: 0; }
.capability-cell { display: inline-flex; flex-wrap: wrap; align-items: center; gap: 4px; padding: 2px 6px; border: 1px solid transparent; border-radius: 6px; background: transparent; font-size: 11px; color: var(--ink); cursor: default; }
.capability-cell:hover, .capability-cell[aria-expanded=true], .capability-cell:focus-visible { border-color: var(--border); background: var(--subtle); outline: none; }
.capability-chip { display: inline-flex; align-items: center; gap: 3px; white-space: nowrap; }
.capability-chip svg { width: 13px; height: 13px; }
.capability-chip.muted { color: var(--muted-text); opacity: .65; }
.capability-chip.more { color: var(--muted-text); font-variant-numeric: tabular-nums; }
.capability-popover { position: fixed; z-index: 90; box-sizing: border-box; width: min(280px, calc(100vw - 16px)); max-height: min(70vh, 520px); overflow: auto; padding: 12px 13px; border: 1px solid var(--border); border-radius: 8px; background: var(--panel); color: var(--ink); box-shadow: var(--shadow-dialog); font-size: 11.5px; }
.capability-popover-title { margin: 0 0 8px; font-family: ui-monospace, "SF Mono", Menlo, monospace; font-size: 10.5px; color: var(--muted-text); overflow-wrap: anywhere; }
.capability-rows { display: grid; gap: 7px; margin: 0; padding: 0; list-style: none; }
.capability-rows > li { display: grid; grid-template-columns: 15px auto minmax(0, 1fr); align-items: center; gap: 6px; }
.capability-rows > li.muted { color: var(--muted-text); }
.capability-rows li > svg { width: 15px; height: 15px; }
.capability-row-name { font-weight: 500; }
.capability-row-value { text-align: right; }
.capability-row-note { grid-column: 2 / -1; font-size: 10.5px; color: var(--muted-text); }
.capability-details { grid-column: 2 / -1; display: grid; gap: 2px; margin: 2px 0 0; padding: 0; list-style: none; color: var(--muted-text); font-size: 10.5px; }
</style>
