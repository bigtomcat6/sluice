<script setup lang="ts">
import { nextTick, onMounted, onUnmounted, ref, watch } from "vue";
import { fitBadges, type Badge } from "../routepure";
const props = defineProps<{ badges: Badge[] }>();
const root = ref<HTMLElement>(), visible = ref<boolean[]>([]);
let observer: ResizeObserver | undefined;
function measure() {
  if (!root.value) return;
  visible.value = fitBadges(root.value.clientWidth, Array.from(root.value.children).map(node => (node as HTMLElement).offsetWidth));
}
watch(() => props.badges, () => { void nextTick(measure); }, { deep: true });
onMounted(() => { if (typeof ResizeObserver !== 'undefined') { observer = new ResizeObserver(measure); if (root.value) observer.observe(root.value); } measure(); });
onUnmounted(() => observer?.disconnect());
</script>
<template><span ref="root" class="tags badge-strip" aria-hidden="true"><span v-for="(badge, index) in badges" :key="index" class="bdg" :class="[badge.kind, { bad: badge.bad, 'does-not-fit': visible[index] === false }]">{{ badge.text }}</span></span></template>
