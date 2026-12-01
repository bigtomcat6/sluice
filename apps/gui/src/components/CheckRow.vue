<script setup lang="ts">
import { computed, useAttrs } from "vue";
import "../foundation.css";
// The one way to write a checkbox with its title and an optional sentence.
// class and style dress the row; every other attribute and listener (name,
// id, data-* hooks, aria-*, disabled, a native @change) belongs to the input.
defineOptions({ inheritAttrs: false });
defineProps<{ modelValue: boolean; title?: string; description?: string; hint?: string }>();
const emit = defineEmits<{ "update:modelValue": [value: boolean] }>();
const attrs = useAttrs();
const inputAttrs = computed(() => {
  const { class: _class, style: _style, ...rest } = attrs;
  return rest;
});
function changed(event: Event) {
  if (event.target instanceof HTMLInputElement) emit("update:modelValue", event.target.checked);
}
</script>

<template>
  <label class="check-row" :class="attrs.class" :style="attrs.style">
    <input v-bind="inputAttrs" type="checkbox" :checked="modelValue" :title="hint" @change="changed">
    <span class="check-row-text">
      <span class="check-row-title"><slot>{{ title }}</slot></span>
      <small v-if="description || $slots.description" class="check-row-description"><slot name="description">{{ description }}</slot></small>
    </span>
  </label>
</template>
