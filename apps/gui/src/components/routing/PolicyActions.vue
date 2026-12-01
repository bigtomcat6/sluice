<script setup lang="ts">
import type { PolicyDraft } from "../../composables/usePolicyDraft";
// Footer shared by the 组 and 时段 editors: only 生效 writes the configuration.
const props = defineProps<{ flow: PolicyDraft; disabled: boolean }>();
const { busy, issues, changed, message } = props.flow;
</script>
<template>
  <div class="policy-actions" role="group" aria-label="草稿操作">
    <ul v-if="issues.length" class="tg-list policy-issues" tabindex="0" aria-label="草稿问题" data-policy-issues><li v-for="i in issues" :key="i" class="tg-invalid" data-policy-issue>{{ i }}</li></ul>
    <p v-if="message" class="tg-note" role="status" data-policy-message>{{ message }}</p>
    <div class="tg-inline">
      <button type="button" data-policy-discard :disabled="busy" @click="flow.close()">{{ changed ? '放弃' : '关闭' }}</button>
      <button type="button" class="primary-action" data-policy-apply :disabled="disabled || busy || !changed || !!issues.length" :title="issues.length ? issues[0] : !changed ? '还没有修改' : undefined" @click="flow.apply()">生效</button>
    </div>
  </div>
</template>
<style scoped>
.policy-actions { display: grid; gap: 6px; padding-top: 14px; margin-top: 10px; border-top: 1px solid var(--border); }
.policy-actions .tg-inline { justify-content: flex-end; }
</style>
