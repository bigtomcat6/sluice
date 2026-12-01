<script setup lang="ts">
import { computed } from "vue";
import { FEATURE_ICON_PATHS, type FeatureIconName } from "../models/model-feature-icons";

const props = withDefaults(defineProps<{ reasoning?: boolean | null; tools?: boolean | null; images?: boolean | null; imageRefused?: boolean }>(), { reasoning: null, tools: null, images: null, imageRefused: false });
type ShownFeature = Extract<FeatureIconName, "reasoning" | "tools" | "image">;
// Fixed order and only declared support. A missing value is unknown; all three
// unknown is the same honest question block as before. Explicit false renders
// nothing but keeps the column footprint. A runtime image refusal is shown even
// when the declaration is false: that is the one negative state with evidence.
const unknownValue = (value: boolean | null | undefined) => value !== true && value !== false;
const unknown = computed(() => unknownValue(props.reasoning) && unknownValue(props.tools) && unknownValue(props.images));
const shown = computed<ShownFeature[]>(() => {
  const keys: ShownFeature[] = [];
  if (props.reasoning === true) keys.push("reasoning");
  if (props.tools === true) keys.push("tools");
  if (props.images === true || props.imageRefused === true) keys.push("image");
  return keys;
});
</script>

<template>
  <span class="model-features" :data-capability-icons="shown.length ? shown.join(' ') : unknown ? 'unknown' : 'none'">
    <template v-if="shown.length">
      <span v-for="key in shown" :key="key" class="model-feature" :class="{ refused: key === 'image' && imageRefused }" :data-capability-icon="key">
        <svg viewBox="0 0 16 16" aria-hidden="true"><path :d="FEATURE_ICON_PATHS[key]" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round" /></svg>
      </span>
    </template>
    <span v-else-if="unknown" class="model-feature model-feature-unknown" data-capability-icon="unknown">
      <svg viewBox="0 0 16 16" aria-hidden="true"><path :d="FEATURE_ICON_PATHS.unknown" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round" /></svg>
    </span>
  </span>
</template>

<style scoped>
.model-features { display: flex; align-items: center; gap: 3px; min-width: calc(20px * 3 + 3px * 2); }
.model-feature { display: grid; place-items: center; flex: none; width: 20px; height: 20px; box-sizing: border-box; border: 1px solid var(--border); border-radius: 5px; background: var(--panel); color: var(--muted-text); }
.model-feature svg { width: 13px; height: 13px; }
.model-feature.refused { color: var(--danger); border-color: var(--danger); }
.model-feature-unknown { color: var(--border-strong); background: var(--subtle); }
</style>
