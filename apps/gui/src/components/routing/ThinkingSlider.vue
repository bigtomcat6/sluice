<script setup lang="ts">
import { computed } from "vue";
import type { Thinking } from "../../control/config-client";
import { levelNames } from "../../routepure";
// Spec §8.3: 20px gradient track with small highlights, grey right of the 22px knob, clickable labels.
const props = defineProps<{ levels: Thinking[]; value: Thinking; label: string }>();
const emit = defineEmits<{ update: [value: Thinking] }>();
const index = computed(() => Math.max(0, props.levels.indexOf(props.value)));
const at = (i: number) => `calc(11px + (100% - 22px) * ${(props.levels.length > 1 ? i / (props.levels.length - 1) : 0).toFixed(4)})`;
const dots = [[6, 36], [11, 64], [18, 30], [26, 70], [33, 42], [45, 66], [52, 30], [60, 56], [71, 38], [78, 70], [85, 30], [92, 54]]
  .map(([x, y]) => `radial-gradient(circle at ${x}% ${y}%, var(--thinking-dot) 0 .9px, transparent 1.4px)`).join(",");
const track = computed(() => ({ background: `linear-gradient(90deg, transparent 0 ${at(index.value)}, var(--border) ${at(index.value)} 100%),${dots},var(--thinking-ramp)` }));
const name = (l: Thinking) => l === "follow" ? "跟随" : levelNames[l];
function slide(event: Event) { const i = Number((event.target as HTMLInputElement).value); const v = props.levels[i]; if (v !== undefined && v !== props.value) emit("update", v); }
</script>
<template>
  <div class="thinking-slider">
    <input class="ts-range" type="range" min="0" :max="levels.length - 1" step="1" :value="index" :aria-label="label" :aria-valuetext="name(value)" :style="track" data-thinking-range @input="slide">
    <div class="ts-stops">
      <button v-for="(l, i) in levels" :key="l" type="button" class="ts-stop" :class="{ on: i === index }" :style="{ left: at(i) }" :data-stop="l" :title="l === 'follow' ? '按 agent 请求里的设置' : undefined" :aria-label="`思考强度设为${l === 'follow' ? '跟随（按 agent 请求里的设置）' : levelNames[l]}`" :aria-pressed="i === index" @click="l !== value && emit('update', l)">{{ name(l) }}</button>
    </div>
  </div>
</template>
<style scoped>
.thinking-slider { display: flex; flex-direction: column; gap: 4px; }
.ts-range { -webkit-appearance: none; appearance: none; display: block; width: 100%; height: 20px; margin: 2px 0 0; padding: 0; border-radius: 999px; cursor: pointer; outline: none; }
.ts-range::-webkit-slider-runnable-track { height: 20px; border-radius: 999px; background: transparent; }
.ts-range::-webkit-slider-thumb { -webkit-appearance: none; appearance: none; width: 22px; height: 22px; margin-top: -1px; border: 0; border-radius: 50%; background: var(--knob); box-shadow: var(--shadow-knob); transition: transform .14s cubic-bezier(.25,1,.5,1); }
.ts-range:hover::-webkit-slider-thumb { transform: scale(1.06); }
.ts-range:active::-webkit-slider-thumb { transform: scale(.94); }
.ts-range::-moz-range-track { height: 20px; border-radius: 999px; background: transparent; }
.ts-range::-moz-range-thumb { width: 22px; height: 22px; border: 0; border-radius: 50%; background: var(--knob); box-shadow: var(--shadow-knob); }
.ts-range:focus-visible { box-shadow: 0 0 0 2px var(--panel), 0 0 0 4px var(--accent-ink); }
.ts-stops { position: relative; height: 16px; }
.ts-stop { position: absolute; top: 0; transform: translateX(-50%); padding: 0 3px; border: 0; background: transparent; font-size: 11px; line-height: 16px; white-space: nowrap; color: var(--muted-text); }
.ts-stop.on { color: var(--ink); font-weight: 650; }
.ts-stop:hover { color: var(--ink); }
@media (prefers-reduced-motion: reduce) { .ts-range::-webkit-slider-thumb { transition: none; } }
</style>
