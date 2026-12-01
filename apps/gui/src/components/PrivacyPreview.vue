<script setup lang="ts">
import { onUnmounted, ref, watch } from "vue";
import type { PrivacyController } from "../composables/usePrivacy";
const props = defineProps<{ controller: PrivacyController; visible: boolean; disabled?: boolean }>();
const { previewResult, busy, available } = props.controller;
const text = ref("");
function clear() { text.value = ""; props.controller.cancelPreview(); }
watch(() => props.visible, value => { if (!value) clear(); });
onUnmounted(() => { text.value = ""; props.controller.clearPreview(); });
const actions = { mask: "替换 mask", warn: "警告 warn（原样发送）", block: "阻止 block（不发送）" };
</script>
<template>
  <section v-if="visible" class="advanced privacy-preview" aria-label="隐私预览"><h3>试一试</h3>
    <p class="supporting">只使用当前草稿在本机预览，不发送上游、不保存请求记录、不自动下载模型。输入与结果只留内存；关闭或取消预览即清除。总开关关闭时仍可模拟检测，不代表实际请求已开启保护。</p>
    <label>待检测文本（最多 16 KiB UTF-8）<textarea v-model="text" name="privacy-preview" rows="4" maxlength="16384" autocapitalize="off" autocorrect="off" :spellcheck="false" :disabled="disabled || busy" /></label>
    <div class="action-row"><button :disabled="disabled || busy || !available || !text" @click="!disabled && controller.preview(text)">运行预览</button><button @click="clear">清除预览</button></div>
    <div v-if="previewResult" aria-live="polite">
      <p v-if="previewResult.simulation" class="inline-notice">模拟预览：总开关未开启，实际请求不执行检测。</p>
      <p v-if="previewResult.truncated" class="warning">预览结果已截断。</p>
      <h3>替换结果</h3><pre>{{ previewResult.text }}</pre>
      <ul><li v-for="hit in previewResult.hits" :key="hit.id" :class="['privacy-hit', hit.action]">{{ actions[hit.action] }} · {{ hit.kind }} · 来源 {{ hit.by }} · {{ hit.count }} 次 · {{ hit.placeholder }}</li></ul>
    </div>
  </section>
</template>
