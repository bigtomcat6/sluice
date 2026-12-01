<script setup lang="ts">
import type {combineConnectionEvidence} from '../control/client-activity-client';
import {observedTime} from '../control/client-activity-client';
import {localDateTime} from '../control/display';
const outcome={inflight:"进行中",completed:"完成",failed:"失败",cancelled:"取消",interrupted:"中断",unknown:"未知"};
const props=defineProps<{evidence:ReturnType<typeof combineConnectionEvidence>;error:string;startedAt:string|null}>();
</script>
<template>
 <section data-connection-evidence class="connection-evidence">
  <dl>
   <dt>配置检查</dt><dd>{{evidence.config}}<span v-if="evidence.drift" class="warning">接入配置已变化，重新检查；不会自动写回。</span></dd>
   <dt>流量观察</dt><dd>{{error || evidence.traffic}}<small v-if="startedAt">本次 Core 启动后（{{localDateTime(startedAt)}}）</small></dd>
   <template v-if="evidence.request"><dt>最近带标记请求</dt><dd>{{observedTime(evidence.request.last_seen_at)}} · 路由 {{evidence.request.last_endpoint??'未知'}} · 准入 {{evidence.request.last_admission==='accepted'?'已准入':'已拒绝'}} · 结果 {{outcome[evidence.request.last_outcome]}}</dd></template>
   <template v-if="evidence.unattributed"><dt>未标记请求</dt><dd>Router 近期收到未标记请求：{{observedTime(evidence.unattributed.last_seen_at)}}。来源未知，未计入 OpenCode。</dd></template>
  </dl>
  <p class="supporting">客户端标记是应用声明，不是身份认证；配置通过且暂无流量是中性状态。失败请求也能证明到达 Router。</p>
 </section>
</template>

<style scoped>
.connection-evidence { margin-top: 18px; }
.connection-evidence dd > span, .connection-evidence dd > small { display: block; margin-top: 4px; }
.connection-evidence dd > small { color: var(--muted-text); font-size: 11px; }
</style>
