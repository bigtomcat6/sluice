<!--
  Outline icon paths from Tabler Icons v3.52.0.
  Source: https://github.com/tabler/tabler-icons
  License: MIT (see THIRD_PARTY_NOTICES.md)
-->
<script setup lang="ts">
const names = new Set([
  "bolt", "align-left", "database", "messages", "eye", "player-play",
  "player-pause", "arrow-bar-to-up", "box", "hourglass", "clock",
]);
defineProps<{ name: string }>();
</script>

<template>
  <svg v-if="names.has(name)" class="live-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false">
    <path v-if="name === 'bolt'" d="M13 3l0 7l6 0l-8 11l0 -7l-6 0l8 -11" />
    <template v-else-if="name === 'align-left'"><path d="M4 6l16 0" /><path d="M4 12l10 0" /><path d="M4 18l14 0" /></template>
    <template v-else-if="name === 'database'"><path d="M4 6a8 3 0 1 0 16 0a8 3 0 1 0 -16 0" /><path d="M4 6v6a8 3 0 0 0 16 0v-6" /><path d="M4 12v6a8 3 0 0 0 16 0v-6" /></template>
    <template v-else-if="name === 'messages'"><path d="M21 14l-3 -3h-7a1 1 0 0 1 -1 -1v-6a1 1 0 0 1 1 -1h9a1 1 0 0 1 1 1v10" /><path d="M14 15v2a1 1 0 0 1 -1 1h-7l-3 3v-10a1 1 0 0 1 1 -1h2" /></template>
    <template v-else-if="name === 'eye'"><path d="M10 12a2 2 0 1 0 4 0a2 2 0 0 0 -4 0" /><path d="M21 12c-2.4 4 -5.4 6 -9 6c-3.6 0 -6.6 -2 -9 -6c2.4 -4 5.4 -6 9 -6c3.6 0 6.6 2 9 6" /></template>
    <path v-else-if="name === 'player-play'" d="M7 4v16l13 -8l-13 -8" />
    <template v-else-if="name === 'player-pause'"><path d="M6 6a1 1 0 0 1 1 -1h2a1 1 0 0 1 1 1v12a1 1 0 0 1 -1 1h-2a1 1 0 0 1 -1 -1l0 -12" /><path d="M14 6a1 1 0 0 1 1 -1h2a1 1 0 0 1 1 1v12a1 1 0 0 1 -1 1h-2a1 1 0 0 1 -1 -1l0 -12" /></template>
    <template v-else-if="name === 'arrow-bar-to-up'"><path d="M12 10l0 10" /><path d="M12 10l4 4" /><path d="M12 10l-4 4" /><path d="M4 4l16 0" /></template>
    <template v-else-if="name === 'box'"><path d="M12 3l8 4.5l0 9l-8 4.5l-8 -4.5l0 -9l8 -4.5" /><path d="M12 12l8 -4.5" /><path d="M12 12l0 9" /><path d="M12 12l-8 -4.5" /></template>
    <template v-else-if="name === 'hourglass'"><path d="M6.5 7h11" /><path d="M6.5 17h11" /><path d="M6 20v-2a6 6 0 1 1 12 0v2a1 1 0 0 1 -1 1h-10a1 1 0 0 1 -1 -1" /><path d="M6 4v2a6 6 0 1 0 12 0v-2a1 1 0 0 0 -1 -1h-10a1 1 0 0 0 -1 1" /></template>
    <template v-else-if="name === 'clock'"><path d="M3 12a9 9 0 1 0 18 0a9 9 0 0 0 -18 0" /><path d="M12 7v5l3 3" /></template>
  </svg>
</template>
