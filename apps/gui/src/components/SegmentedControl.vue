<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, useId, watch } from "vue";
import { calm } from "../motion";
import "../foundation.css";
type SegmentOption = {
  value: string;
  label: string;
  disabled?: boolean;
  busy?: boolean;
  // A token name painted as a dot before the label, such as "--accent-blue-ink".
  swatch?: string;
  // Extra attributes for this option's button, such as the data-* hook a
  // caller's tests select it by or a title explaining why it is disabled.
  attrs?: Readonly<Record<string, string | undefined>>;
};
const props = withDefaults(defineProps<{
  modelValue: string;
  options: readonly SegmentOption[];
  label: string;
  disabled?: boolean;
  size?: "sm" | "md";
}>(), { disabled: false, size: "md" });
const emit = defineEmits<{ "update:modelValue": [value: string] }>();
// One shared glyph definition per control keeps every busy tab on the same
// SVG resource and animation instead of embedding a copy in each button.
const busyGlyphId = `foundation-busy-${useId()}`;
const hasBusy = computed(() => props.options.some(option => option.busy));
function select(value: string) {
  if (props.disabled || value === props.modelValue) return;
  const option = props.options.find(item => item.value === value);
  if (option && !option.disabled) emit("update:modelValue", value);
}

// The thumb under the chosen option, placed from that button's measured box so
// it follows wrapped rows and changing labels. It lands in place the first time
// and after a resize; only a change of choice slides it, and not under reduced motion.
const root = ref<HTMLElement | null>(null);
const thumb = ref<{ left: number; top: number; width: number; height: number } | null>(null);
const glide = ref(false);
const GLIDE = "280ms cubic-bezier(.2,.8,.2,1)";
const thumbStyle = computed(() => thumb.value && {
  width: `${thumb.value.width}px`,
  height: `${thumb.value.height}px`,
  transform: `translate(${thumb.value.left}px, ${thumb.value.top}px)`,
  transition: glide.value ? `transform ${GLIDE}, width ${GLIDE}, height ${GLIDE}` : "none",
});
function chosenButton(): HTMLElement | undefined {
  return [...root.value?.querySelectorAll<HTMLElement>(".foundation-segment") ?? []]
    .find(button => button.dataset.segmentValue === props.modelValue);
}
function place(slide: boolean) {
  const button = chosenButton();
  // A hidden control measures zero; it is placed when it is laid out.
  if (!button || button.offsetWidth === 0) { thumb.value = null; return; }
  glide.value = slide && thumb.value !== null && !calm();
  thumb.value = { left: button.offsetLeft, top: button.offsetTop, width: button.offsetWidth, height: button.offsetHeight };
}
let observer: ResizeObserver | null = null;
function observe() {
  if (!observer || !root.value) return;
  observer.disconnect();
  observer.observe(root.value);
  root.value.querySelectorAll(".foundation-segment").forEach(button => observer!.observe(button));
}
onMounted(() => {
  if (typeof ResizeObserver === "function") observer = new ResizeObserver(() => place(false));
  observe();
  place(false);
});
onBeforeUnmount(() => observer?.disconnect());
// Callers often pass a fresh options array on every render; only a real change
// to what the buttons show needs a new measurement. One watcher keeps it to one
// placement per update, so a new choice arriving with re-rendered options slides.
const shape = computed(() => JSON.stringify([props.size, props.options.map(o => [o.value, o.label, !!o.busy, o.swatch ?? ""])]));
watch([() => props.modelValue, shape], ([value, layout], [oldValue, oldLayout]) => {
  if (layout !== oldLayout) observe();
  place(value !== oldValue);
}, { flush: "post" });
</script>

<template>
  <div ref="root" class="foundation-segmented" role="group" :aria-label="label" :data-size="size">
    <svg v-if="hasBusy" class="foundation-segment-defs" aria-hidden="true" focusable="false">
      <symbol :id="busyGlyphId" viewBox="0 0 16 16">
        <path d="M13 8a5 5 0 1 1-1.47-3.54" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" />
        <path d="M13 2.4v3.1H9.9" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" />
      </symbol>
    </svg>
    <span v-if="thumbStyle" class="foundation-segment-thumb" aria-hidden="true" :style="thumbStyle"></span>
    <button v-for="option in options" :key="option.value" v-bind="option.attrs" type="button" class="foundation-segment"
      :data-segment-value="option.value" :data-segment-busy="option.busy ? 'true' : undefined"
      :aria-pressed="modelValue === option.value" :aria-busy="option.busy ? 'true' : undefined"
      :aria-label="option.busy ? option.label : undefined" :disabled="disabled || option.disabled"
      @click="select(option.value)">
      <span v-if="option.swatch" class="foundation-segment-swatch" aria-hidden="true" :style="{ background: `var(${option.swatch})` }"></span>
      <span class="foundation-segment-label" :data-busy="option.busy ? 'true' : undefined">{{ option.label }}</span>
      <svg v-if="option.busy" class="foundation-segment-glyph" viewBox="0 0 16 16" aria-hidden="true" focusable="false">
        <use :href="`#${busyGlyphId}`" />
      </svg>
    </button>
  </div>
</template>
