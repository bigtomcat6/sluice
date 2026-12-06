<script setup lang="ts">
import StatusTag from "../StatusTag.vue";

defineProps<{ label: string; title?: string }>();
</script>

<template>
  <StatusTag class="protocol-badge" tone="muted" :title="title" data-protocol-badge>
    <svg viewBox="0 0 16 16" aria-hidden="true"><path d="M2 5h11M10 2l3 3-3 3M14 11H3M6 8l-3 3 3 3" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/></svg>
    <span>{{ label }}</span>
  </StatusTag>
</template>

<style scoped>
.protocol-badge { gap: 3px; flex: none; white-space: nowrap; font-weight: 600; line-height: 18px; }
.protocol-badge svg { width: 10px; height: 10px; flex: none; }
</style>