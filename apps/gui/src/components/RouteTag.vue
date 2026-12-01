<script setup lang="ts">
import "../foundation.css";
defineProps<{ text?: string }>();
</script>

<template>
  <span class="foundation-tag foundation-route-tag"><slot>{{ text }}</slot></span>
</template>
