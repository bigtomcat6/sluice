<script setup lang="ts">
import { computed } from "vue";
import { duration, peakNow, peakScheduleLocal, timezoneLabel, verifiedPrice, whenLocal } from "../routepure";
const props = defineProps<{ upstream: string; now: number; compact?: boolean }>();
const peak = computed(() => peakNow(props.now)), price = computed(() => verifiedPrice(props.upstream));
</script>
<template>
  <div class="now" :class="peak.peak ? 'peak' : 'off'"><strong>现在是{{ peak.peak ? '高峰' : '低峰' }}</strong><span>还有 {{ duration(peak.next - now) }} 切到{{ peak.peak ? '低峰' : '高峰' }}（{{ whenLocal(peak.next, now) }}）</span></div>
  <div class="f"><span v-if="price" class="fl">单价 · 元 / 百万 tokens</span><table v-if="price" class="price"><thead><tr><th></th><th>输入</th><th>输出</th><th>缓存命中</th></tr></thead><tbody><tr v-for="(values, period) in price" :key="period" :class="{ on: (period === 'high') === peak.peak }"><td>{{ period === 'high' ? '高峰' : '低峰' }}</td><td v-for="(value, index) in values" :key="index">{{ value }}</td></tr></tbody></table><p v-else>高峰价是低峰的 2 倍</p></div>
  <template v-if="!compact"><div class="f"><span class="fl">高峰时段 · 本机时间（{{ timezoneLabel(now) }}）</span><span>{{ peakScheduleLocal(now) }}</span><p class="small">其余时间（含周末）是低峰，价格减半。</p><p class="warnline">未计入法定节假日。</p></div><p class="small">价格以 DeepSeek 官网为准。这里只显示，不会自动切换。</p></template>
</template>
