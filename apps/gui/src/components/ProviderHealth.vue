<script setup lang="ts">
import { computed } from 'vue'
import { useProviderHealth } from '../composables/useProviderHealth'
import type { FetchLike } from '../control/api/client'
import { sanitize } from '../control/display'
const props = defineProps<{ provider: string; epoch: string; revision: string; connected: boolean; fetch: FetchLike }>()
const identity = computed(() => ({ provider: props.provider, epoch: props.epoch, revision: props.revision, connected: props.connected }))
const health = useProviderHealth(identity, props.fetch)
const names = { unknown: '未知', healthy: '最近成功', cooling: '冷却中', auth_error: '认证错误', degraded: '最近失败' }
</script>
<template>
 <section aria-label="被动健康"><h3>最近一次派发观察</h3><p>只来自真实请求；无主动探测，不保证当前权限或额度。15 分钟内未观察到的模型状态为未知。</p><p v-if="health.error.value" role="status">{{ health.error.value }}</p><p v-else-if="!health.report.value?.observations.length">未知：尚无有效观察</p><ul v-else><li v-for="o in health.report.value.observations" :key="o.model">{{ sanitize(o.model) }}：{{ names[o.state] }} · {{ o.observed_at ?? '尚未完成' }} · 窗口派发 {{ o.requests }} / 失败 {{ o.errors }} · TTFT {{ o.ttft_ms === null ? '未知' : `${o.ttft_ms}ms` }}<span v-if="o.retry_at"> · 冷却至 {{ o.retry_at }}</span></li></ul><p v-if="health.report.value?.truncated">观察列表已截断</p></section>
</template>
