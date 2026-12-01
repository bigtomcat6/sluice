<script setup lang="ts">
import "../foundation.css";
// Keep clickable false when the slots contain buttons, links, or form controls.
const props = withDefaults(defineProps<{
  title?: string;
  sentence?: string;
  clickable?: boolean;
  expanded?: boolean;
  disabled?: boolean;
  leadingSize?: "logo" | "icon";
}>(), { clickable: false, expanded: false, disabled: false, leadingSize: "icon" });
const emit = defineEmits<{ activate: [] }>();
function activate() {
  if (props.clickable && !props.disabled) emit("activate");
}
</script>

<template>
  <component :is="clickable ? 'button' : 'div'" class="foundation-row"
    :type="clickable ? 'button' : undefined" :disabled="clickable ? disabled : undefined"
    :aria-expanded="clickable ? expanded : undefined" :aria-disabled="disabled || undefined"
    :inert="!clickable && disabled || undefined" @click="activate">
    <span v-if="$slots.leading" class="foundation-row-leading" :data-size="leadingSize"><slot name="leading" /></span>
    <span class="foundation-row-content">
      <span class="foundation-row-title"><slot name="title">{{ title }}</slot></span>
      <span v-if="$slots.sentence || sentence" class="foundation-row-sentence"><slot name="sentence">{{ sentence }}</slot></span>
    </span>
    <span v-if="$slots.trailing" class="foundation-row-trailing"><slot name="trailing" /></span>
  </component>
</template>
