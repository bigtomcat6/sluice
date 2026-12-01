<script setup lang="ts">
import { computed } from 'vue';
import type { HistoryResponseModel } from '../control/history-client';
import { sanitize } from '../control/display';
const props = defineProps<{ observation?: HistoryResponseModel | null; sentModel: string }>();
const labels = {
  match: '与发送型号一致', different: '与发送型号不同', missing: '上游未返回型号',
  conflict: '流中返回了多个型号', invalid: '返回型号字段无效',
} as const;
const warning = computed(() => !!props.observation && ['different', 'conflict', 'invalid'].includes(props.observation.state));
</script>

<template>
  <section class="response-model" aria-label="上游返回型号">
    <dl>
      <dt>发送型号</dt><dd><code>{{ sanitize(sentModel) }}</code></dd>
      <dt>上游返回型号</dt><dd><code v-if="observation?.returned_model">{{ sanitize(observation.returned_model) }}</code><span v-else>{{ observation ? '未提供' : '未知' }}</span></dd>
      <template v-if="observation?.conflicting_model"><dt>流中另一型号</dt><dd><code>{{ sanitize(observation.conflicting_model) }}</code></dd></template>
    </dl>
    <p :class="{ warning }">{{ observation ? labels[observation.state] : '未记录返回型号' }}<span v-if="observation?.state === 'different'">，可能是别名或版本差异。</span></p>
    <p class="supporting">型号来自上游声明，不能据此验证实际运行的模型。</p>
  </section>
</template>

<style scoped>
.response-model { min-width: 0; margin-block: 12px; overflow-wrap: anywhere; }
.response-model dl { display: grid; grid-template-columns: minmax(0, 110px) minmax(0, 1fr); gap: 6px 12px; }
.response-model dt { color: var(--muted-text); }
.response-model dd { min-width: 0; margin: 0; }
.response-model p { margin-block: 6px; }
.response-model .warning { color: var(--warning); }
@media (max-width: 480px) { .response-model dl { grid-template-columns: minmax(0, 1fr); gap: 4px; } }
</style>
