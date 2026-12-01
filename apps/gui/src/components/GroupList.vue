<script setup lang="ts">
import "../foundation.css";
defineProps<{ label?: string }>();
</script>

<template>
  <div class="foundation-group" role="group" :aria-label="label"><slot /></div>
</template>
