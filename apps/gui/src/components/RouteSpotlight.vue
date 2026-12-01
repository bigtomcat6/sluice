<script lang="ts">
export interface SpotlightRect { x: number; y: number; width: number; height: number; radius: number }
export interface SpotlightTarget { group: SpotlightRect; focus: SpotlightRect; instant?: boolean; frame?: SpotlightRect }
</script>
<script setup lang="ts">
import { onUnmounted, ref, useId, watch } from "vue";
import { calm } from "../motion";
const props = defineProps<{ target: SpotlightTarget }>();
const maskID = `route-spotlight-${useId()}`;
const aperture = ref<SpotlightRect>({ ...props.target.group });
let animation = 0;
watch(() => props.target, (target, previous) => {
  // Repeated layout/observer notifications must not restart a transition to the same opening.
  if (previous && Object.keys(target.focus).every(key => target.focus[key as keyof SpotlightRect] === previous.focus[key as keyof SpotlightRect])) return;
  if (animation) cancelAnimationFrame(animation);
  const reduced = calm();
  if (target.instant || reduced || typeof requestAnimationFrame !== "function") {
    aperture.value = { ...target.focus }; return;
  }
  const from = { ...aperture.value }, to = { ...target.focus }, started = performance.now();
  function tick(now: number) {
    const progress = Math.min(1, Math.max(0, (now - started) / 280));
    const ease = 1 - (1 - progress) ** 3;
    const lerp = (key: keyof SpotlightRect) => from[key] + (to[key] - from[key]) * ease;
    aperture.value = { x: lerp("x"), y: lerp("y"), width: lerp("width"), height: lerp("height"), radius: lerp("radius") };
    animation = progress < 1 ? requestAnimationFrame(tick) : 0;
  }
  animation = requestAnimationFrame(tick);
}, { immediate: true, deep: true });
onUnmounted(() => { if (animation) cancelAnimationFrame(animation); });
</script>
<template>
  <svg class="route-spotlight" aria-hidden="true" focusable="false">
    <defs><mask :id="maskID" maskUnits="userSpaceOnUse" x="0" y="0" width="100%" height="100%">
      <rect width="100%" height="100%" fill="white" />
      <rect data-spotlight-aperture :x="aperture.x" :y="aperture.y" :width="aperture.width" :height="aperture.height" :rx="aperture.radius" fill="black" />
    </mask></defs>
    <rect width="100%" height="100%" class="spotlight-shade" :mask="`url(#${maskID})`" />
    <rect v-if="target.frame" data-editing-outline :x="target.frame.x" :y="target.frame.y" :width="target.frame.width" :height="target.frame.height" :rx="target.frame.radius" fill="none" stroke="var(--muted-text)" stroke-width="2" stroke-dasharray="5 5" stroke-linecap="round" />
  </svg>
</template>
