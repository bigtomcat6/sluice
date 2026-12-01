<script setup lang="ts">
// One drawn mark per policy kind, replacing the old text badges ("转 / 分 /
// 规 / 时") in the group and schedule lists and their detail dialogs.
defineProps<{ kind: "failover" | "rule" | "sequential" | "balanced" | "schedule" }>();
</script>

<template>
  <svg class="policy-library-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false">
    <template v-if="kind === 'failover'"><path d="M4 8h7a3 3 0 0 1 3 3v5" /><path d="m11 13 3 4 3-4" /></template>
    <template v-else-if="kind === 'rule'"><path d="m12 3 6 5-6 5-6-5Z" /><path d="M12 13v7" /><path d="m9 17 3 4 3-4" /></template>
    <template v-else-if="kind === 'sequential'"><path d="M4 6h8M4 12h8M4 18h8" /><path d="m14 4 2 2-2 2M14 10l2 2-2 2M14 16l2 2-2 2" /></template>
    <template v-else-if="kind === 'balanced'"><path d="M12 4v4M12 8l-6 5M12 8l6 5M6 13v7M18 13v7" /><path d="m4 17 2 3 2-3M16 17l2 3 2-3" /></template>
    <template v-else><circle cx="12" cy="12" r="8" /><path d="M12 7v5l3 2" /></template>
  </svg>
</template>

<style scoped>
.policy-library-icon { display: block; width: 18px; height: 18px; max-width: 100%; max-height: 100%; }
</style>
