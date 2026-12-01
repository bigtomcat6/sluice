<script setup lang="ts">
import { computed } from "vue";
import { brandName } from "../routepure";
import { sanitize } from "../control/display";
import { MONOCHROME_BRANDS, serviceBrand } from "../models/provider-groups";

const props = defineProps<{ type: "model" | "service"; id: string; name?: string; preset?: string | null; baseUrl?: string }>();
// The packaged Tauri CSP forbids data: images, so emit these as local asset
// URLs. Vector marks ship as .svg; Rate Cloud only publishes a raster mark,
// so .png artwork is globbed too and never inlined as a data URI.
const logos = import.meta.glob(["../assets/brands/*.svg", "../assets/brands/*.png"], { query: "?url&no-inline", import: "default", eager: true }) as Record<string, string>;
const brand = computed(() => {
  if (props.type === "model") return brandName({ id: props.id, name: props.name }).brand;
  return serviceBrand(props.preset, props.baseUrl);
});
const source = computed(() => {
  const brandID = brand.value;
  if (!brandID) return undefined;
  return logos[`../assets/brands/${brandID}.svg`] ?? logos[`../assets/brands/${brandID}.png`];
});
const initial = computed(() => {
  const label = sanitize(props.name ?? "").trim() || sanitize(props.id).trim();
  return Array.from(label)[0]?.toUpperCase() ?? "?";
});
</script>
<template>
  <span class="brand-logo" :class="{ 'provider-initial': !source, 'brand-logo--monochrome': source && brand && MONOCHROME_BRANDS.has(brand) }" :data-brand="source ? brand : undefined" aria-hidden="true">
    <img v-if="source" :src="source" alt="" draggable="false"><template v-else>{{ initial }}</template>
  </span>
</template>
<style scoped>
.brand-logo { display: inline-grid; place-items: center; flex: none; width: 34px; height: 34px; vertical-align: middle; }
.brand-logo.logo { width: 16px; height: 16px; }
.brand-logo.logo.provider-initial { border-radius: 4px; font-size: 10px; }
.brand-logo img { display: block; width: 100%; height: 100%; object-fit: contain; }
:root[data-theme="dark"] .brand-logo--monochrome img { filter: invert(1); }
@media (prefers-color-scheme: dark) {
  :root:not([data-theme="light"]):not([data-theme="dark"]) .brand-logo--monochrome img { filter: invert(1); }
}
</style>
