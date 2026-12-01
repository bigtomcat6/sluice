<script setup lang="ts">
import "../foundation.css";
withDefaults(defineProps<{ text?: string; tone?: "neutral" | "muted" | "success" | "warning" | "accent" | "danger" }>(), { tone: "neutral" });
</script>

<template>
  <span class="foundation-tag foundation-status-tag" :data-tone="tone"><slot>{{ text }}</slot></span>
</template>
