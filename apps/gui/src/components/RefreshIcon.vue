<script setup lang="ts">
withDefaults(defineProps<{ spinning?: boolean }>(), { spinning: false });
</script>

<template>
  <svg class="refresh-icon" :class="{ spinning }" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false">
    <path d="M13.4 6.5A5.5 5.5 0 1 0 14 9" />
    <path d="M13.8 2.6v4h-4" />
  </svg>
</template>

<style scoped>
.refresh-icon { width: 13px; height: 13px; flex: none; }
.refresh-icon.spinning { animation: refresh-icon-spin .9s linear infinite; transform-origin: 50% 50%; }
@keyframes refresh-icon-spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .refresh-icon.spinning { animation: none; } }
</style>
