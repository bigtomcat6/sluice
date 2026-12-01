<script setup lang="ts">
import { computed } from "vue";
import "../foundation.css";
const props = defineProps<{ value?: number | string | null; label: string; detail?: string }>();
const displayValue = computed(() => {
  const value = props.value;
  if (value === null || value === undefined || typeof value === "number" && !Number.isFinite(value) || typeof value === "string" && !value.trim()) return "未知";
  return value;
});
</script>

<template>
  <div class="foundation-metric">
    <span class="foundation-metric-value">{{ displayValue }}</span>
    <span class="foundation-metric-label">{{ label }}</span>
    <span v-if="detail || $slots.detail" class="foundation-metric-detail"><slot name="detail">{{ detail }}</slot></span>
  </div>
</template>
