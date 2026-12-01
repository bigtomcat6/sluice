<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import type { ConfigDocument, ConfigProviderModel, Thinking } from "../control/config-client";
import { effectiveCapabilities } from "../control/config-client";
import type { ModelConfig } from "../control/api/schema";
import { sanitize } from "../control/display";
import { levelNames } from "../routepure";
import { FEATURE_ICON_PATHS, type FeatureIconName } from "../models/model-feature-icons";
import ModelFeatureIcons from "./ModelFeatureIcons.vue";

type CapabilityKey = FeatureIconName;
const ICONS = FEATURE_ICON_PATHS;

const props = defineProps<{
  document: ConfigDocument;
  provider: string;
  model: ConfigProviderModel;
  snapshotModel?: ModelConfig;
  limits: { context?: number; output?: number; input?: number };
  runtimeRefusedAt?: string | null;
}>();

// The caller only passes a snapshot model after matching provider, local model,
// upstream wire model and the current config revision. Without that exact
// object, the local effective projection is still an honest answer; a stale
// snapshot never supplies one.
const exact = computed(() => props.snapshotModel?.capabilities);
const capabilities = computed(() => exact.value
  ? { tools: exact.value.tools, images: exact.value.images, reasoning: exact.value.reasoning }
  : effectiveCapabilities(props.document, props.provider, props.model.model, null));
const global = computed(() => props.document.models.find(model => model.id === props.model.model));
const declared = (key: "tools" | "images" | "reasoning") =>
  [props.model.spec?.[key], global.value?.capabilities?.[key], props.model.declared_capabilities?.[key]].some(value => typeof value === "boolean");
// The trigger distinguishes unknown declarations from effective defaults, even
// in the snapshot. A positive resolved image flag may outlive its upstream
// evidence in a size-limited snapshot; false on its own can be just a default.
const featureIcons = computed(() => ({
  reasoning: declared("reasoning") ? capabilities.value.reasoning : null,
  tools: declared("tools") ? capabilities.value.tools : null,
  images: declared("images") || exact.value?.images === true || typeof exact.value?.image_upstream === "boolean" ? capabilities.value.images : null,
}));
const imageKnown = computed(() => !!exact.value || declared("images"));
const thinkingLevels = computed(() => props.model.thinking_levels ?? global.value?.thinking_levels ?? []);
const thinkingText = computed(() => thinkingLevels.value.map(level => levelNames[level as Thinking] ?? level).join("、"));
const userImage = computed(() => props.model.spec?.images === true ? "支持" : props.model.spec?.images === false ? "不支持" : "跟随上游");
const imageUpstream = computed(() => exact.value?.image_upstream === true ? "支持" : exact.value?.image_upstream === false ? "不支持" : "未知");
const sourceText = computed(() => {
  if (!exact.value?.refreshed_at && !exact.value?.failed_at) return "尚未刷新";
  return exact.value?.refreshed_at ? `来源：上游模型列表 · 上次成功 ${sanitize(exact.value.refreshed_at)}` : "来源：上游模型列表 · 尚未成功刷新";
});
const failureText = computed(() => {
  if (!exact.value?.failed_at) return "";
  const reason = exact.value.refresh_error ? `（${sanitize(exact.value.refresh_error)}）` : "";
  return `上次刷新失败 ${sanitize(exact.value.failed_at)}${reason}`;
});

interface CapabilityRow { key: CapabilityKey; label: string; value: string; details?: string[] }
const imageDetails = computed(() => [
  `当前图片声明：${imageKnown.value ? (capabilities.value.images ? "支持" : "不支持") : "未知"}（不代表路由可转发）`,
  `你的设置：${userImage.value}`,
  `上游结果：${imageUpstream.value}`,
  sourceText.value,
  failureText.value,
  props.runtimeRefusedAt ? `运行时拒图：${sanitize(props.runtimeRefusedAt)}（首次，Core 本次运行）` : "运行时拒图：未知（Core 重启后不保留）",
].filter(Boolean));
const rows = computed<CapabilityRow[]>(() => [
  { key: "text", label: "文本", value: "输入和输出" },
  { key: "image", label: "图片", value: imageKnown.value ? (capabilities.value.images ? "输入" : "不支持") : "未知", details: imageDetails.value },
  { key: "reasoning", label: "推理", value: capabilities.value.reasoning ? `✓${thinkingText.value ? ` ${thinkingText.value}` : ""}` : "不支持" },
  { key: "tools", label: "工具", value: capabilities.value.tools ? "✓" : "不支持" },
]);
function size(value: number | undefined) {
  if (value === undefined) return "未知";
  if (value >= 1_000_000) return `${Number((value / 1_000_000).toFixed(1))}M`;
  if (value >= 1_000) return `${Number((value / 1_000).toFixed(1))}K`;
  return String(value);
}
const limitsText = computed(() => `上下文 ${size(props.limits.context)} · 最大输出 ${size(props.limits.output)}${props.limits.input === undefined ? "" : ` · 输入上限 ${size(props.limits.input)}`}`);

const trigger = ref<HTMLButtonElement | null>(null), popover = ref<HTMLElement | null>(null);
const open = ref(false), pinned = ref(false);
const teleportTo = ref<HTMLElement | string>("body");
const position = ref({ left: "0px", top: "0px" });
let hoverTimer: ReturnType<typeof setTimeout> | undefined;
function place() {
  const bounds = trigger.value?.getBoundingClientRect();
  if (!bounds) return;
  const width = Math.min(300, window.innerWidth - 16);
  const left = Math.max(8, Math.min(window.innerWidth - width - 8, bounds.right - width));
  const height = popover.value?.offsetHeight ?? 0;
  const top = Math.max(8, Math.min(bounds.bottom + 6, window.innerHeight - height - 8));
  position.value = { left: `${left}px`, top: `${top}px` };
}
async function show() {
  if (hoverTimer) clearTimeout(hoverTimer);
  // The detail dialog is the modal top layer; a body portal would be painted
  // behind it and inert. Keep the panel inside the dialog and fixed-positioned
  // so it can cover the dialog content and receive focus.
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
  if (pinned.value) void show().then(() => popover.value?.focus({ preventScroll: true }));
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
  // Escape dismisses only this capability layer; the surrounding detail dialog
  // owns its own cancel handling and must stay open.
  event.preventDefault();
  event.stopPropagation();
  trigger.value?.focus({ preventScroll: true });
  open.value = false;
  pinned.value = false;
}
function addKeyListener() { if (typeof window !== "undefined") window.addEventListener("keydown", onKeydown, true); }
function removeKeyListener() { if (typeof window !== "undefined") window.removeEventListener("keydown", onKeydown, true); }
watch(open, value => { if (value) addKeyListener(); else removeKeyListener(); });
onBeforeUnmount(() => {
  if (hoverTimer) clearTimeout(hoverTimer);
  removeKeyListener();
});
</script>

<template>
  <div class="capability-menu" @pointerenter="show" @pointerleave="scheduleHide">
    <button ref="trigger" type="button" class="capability-trigger" :aria-expanded="open" aria-haspopup="dialog" :aria-label="`${model.model} 的能力详情`" data-capability-cell @focus="onFocus" @blur="onBlur" @click="toggle">
      <ModelFeatureIcons v-bind="featureIcons" :image-refused="!!runtimeRefusedAt" />
    </button>
    <Teleport :to="teleportTo">
      <div v-if="open" ref="popover" class="capability-popover" role="dialog" tabindex="-1" :aria-label="`${model.model} 的能力`" data-capability-popover :style="{ left: position.left, top: position.top }" @pointerenter="onPopoverEnter" @pointerleave="onPopoverLeave">
        <p class="capability-popover-title">{{ sanitize(model.upstream || model.model) }}</p>
        <ul class="capability-rows">
          <li v-for="row in rows" :key="row.key" :data-capability-row="row.key">
            <svg viewBox="0 0 16 16" aria-hidden="true"><path :d="ICONS[row.key]" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round" /></svg>
            <span class="capability-row-name">{{ row.label }}</span>
            <span class="capability-row-value">{{ row.value }}</span>
            <ul v-if="row.details" class="capability-details">
              <li v-for="detail in row.details" :key="detail">{{ detail }}</li>
            </ul>
          </li>
        </ul>
        <p class="capability-limits" data-capability-limits>{{ limitsText }}</p>
      </div>
    </Teleport>
  </div>
</template>

<style scoped>
.capability-menu { display: flex; justify-content: flex-end; }
.capability-trigger { display: inline-flex; align-items: center; justify-content: flex-start; gap: 3px; min-width: 76px; min-height: 28px; padding: 2px 4px; border: 1px solid transparent; border-radius: 6px; background: transparent; color: var(--ink); cursor: default; }
.capability-trigger:hover, .capability-trigger[aria-expanded=true], .capability-trigger:focus-visible { border-color: var(--border); background: var(--subtle); outline: none; }
.capability-popover { position: fixed; z-index: 90; box-sizing: border-box; width: min(300px, calc(100vw - 16px)); max-height: min(70vh, 520px); overflow: auto; padding: 12px 13px; border: 1px solid var(--border); border-radius: 8px; background: var(--panel); color: var(--ink); box-shadow: var(--shadow-dialog); font-size: 11.5px; }
.capability-popover-title { margin: 0 0 8px; font-family: ui-monospace, "SF Mono", Menlo, monospace; font-size: 10.5px; color: var(--muted-text); overflow-wrap: anywhere; }
.capability-rows { display: grid; gap: 8px; margin: 0; padding: 0; list-style: none; }
.capability-rows > li { display: grid; grid-template-columns: 15px auto minmax(0, 1fr); align-items: center; gap: 6px; }
.capability-rows > li > svg { width: 15px; height: 15px; color: var(--muted-text); }
.capability-row-name { font-weight: 500; }
.capability-row-value { text-align: right; overflow-wrap: anywhere; }
.capability-details { grid-column: 2 / -1; display: grid; gap: 2px; margin: 2px 0 0; padding: 0; list-style: none; color: var(--muted-text); font-size: 10.5px; line-height: 1.5; }
.capability-limits { margin: 9px 0 0; padding-top: 8px; border-top: 1px solid var(--border); color: var(--muted-text); font-size: 10.5px; font-variant-numeric: tabular-nums; }
@media(pointer:coarse) { .capability-trigger { min-width: 44px; min-height: 44px; } }
</style>
