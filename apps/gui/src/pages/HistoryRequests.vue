<script setup lang="ts">
import { computed, toRef } from 'vue';
import type { Snapshot } from '../control/api/schema';
import type { FetchLike } from '../control/api/client';
import { useRequestHistory } from '../composables/useRequestHistory';
import type { UsageFlow } from '../composables/useUsage';
import type { UsageQuery } from '../control/usage-types';
import { fromLocalInput, localDateTime, sanitize, toLocalInput } from '../control/display';
import { usageSameDay } from '../control/usage-display';
import SegmentedControl from '../components/SegmentedControl.vue';
import Requests from './Requests.vue';
import RequestDecision from '../components/RequestDecision.vue';
import type { ConfigDocument } from '../control/config-client';
const props=defineProps<{snapshot:Snapshot;connected:boolean;fetch:FetchLike;usageFlow?:UsageFlow;document?:ConfigDocument|null}>();
// The Usage root owns its single flow. Injecting it here must not also start
// the old history poller; the legacy no-flow mode keeps its existing behavior.
const legacy=props.usageFlow?null:useRequestHistory(toRef(props,'snapshot'),toRef(props,'connected'),props.fetch);
const old=legacy as ReturnType<typeof useRequestHistory>;
const view=computed(()=>({...props.snapshot,recent_requests:legacy?.rows.value??[],truncated:{...props.snapshot.truncated,requests:!!legacy?.nextCursor.value}}));
const oldStatus=computed({get:()=>old.filters.value.status??'',set:v=>{old.filters.value.status=v||undefined}});
// The query keeps UTC instants; the inputs edit host-local wall time.
const oldLocalFrom=computed({get:()=>toLocalInput(old.filters.value.from),set:v=>{old.filters.value.from=fromLocalInput(v)}});
const oldLocalTo=computed({get:()=>toLocalInput(old.filters.value.to),set:v=>{old.filters.value.to=fromLocalInput(v)}});
const usageRows=computed(()=>props.usageFlow?.rows.value??[]);
const usagePhase=computed(()=>props.usageFlow?.phase.value??'idle');
const usageListQuery=computed(()=>props.usageFlow?.listResolvedQuery.value??null);
// The established list keeps its own resolved scope. Current filters or an
// advancing overview summary must not relabel rows that were already read.
const usageTimezone=computed(()=>usageListQuery.value?.time.timezone??'未建立');
const usageHasMore=computed(()=>props.usageFlow?.hasMore.value??false);
const usageDetail=computed(()=>props.usageFlow?.detail.value??null);
const usageDetailError=computed(()=>props.usageFlow?.detailError.value??'');
const usageMultiDay=computed(()=>{const time=usageListQuery.value?.time;return !!time?.from&&!!time.to&&!usageSameDay(Date.parse(time.from),Date.parse(time.to),time.timezone);});
const usageStatus=computed(()=>props.usageFlow?.filters.value.status==='failed'?'failed':'all');
const usageStatusOptions=computed(()=>{const failed=props.usageFlow?.summary.value?.metrics.failed.value;return [{value:'all',label:'全部'},{value:'failed',label:failed===null||failed===undefined?'失败':`失败 ${failed}`}];});
function setUsageStatus(value:string){const flow=props.usageFlow;if(!flow||!flow.viewCurrent.value)return;const next=JSON.parse(JSON.stringify(flow.filters.value)) as UsageQuery;if(value==='failed')next.status='failed';else delete next.status;flow.setFilters(next,true);}
function toggleUsageDetail(id:string){const flow=props.usageFlow;if(!flow)return;if(flow.detailId.value===id)flow.closeDetail();else void flow.openDetail(id);}
</script>
<template>
 <section v-if="usageFlow" class="history-query usage-history" aria-label="请求列表">
  <div class="section-heading usage-list-heading"><h2>请求</h2><SegmentedControl :model-value="usageStatus" :options="usageStatusOptions" label="请求结果" @update:model-value="setUsageStatus" /></div>
  <p v-if="usagePhase==='loading'" role="status" class="supporting">正在读取…</p>
  <Requests :snapshot="snapshot" :usage-rows="usageRows" :usage-timezone="usageTimezone" :usage-multi-day="usageMultiDay" :usage-expanded="usageFlow.detailId.value" @detail="toggleUsageDetail">
   <template #detail="{ row }">
    <p v-if="usageDetailError" role="status" class="inline-notice">{{usageDetailError}}</p>
    <RequestDecision v-else-if="usageDetail" :detail="usageDetail" :document="document" :matching-units="row.matching_units" :matching-metrics="row.metrics" :logical-elapsed-ms="row.logical_elapsed_ms" :logical-elapsed-availability="row.logical_elapsed_availability" :usage-timezone="usageTimezone" />
    <p v-else role="status" class="supporting">正在读取详情…</p>
   </template>
  </Requests>
  <button v-if="usageHasMore&&usageRows.length<500" type="button" data-usage-next :disabled="usagePhase==='loading'||!connected" @click="usageFlow.loadNext">加载更多</button>
  <p v-if="usageRows.length>=500" class="supporting">已显示 500 条。缩小范围可以看到更多，导出不受这个限制。</p>
 </section>
 <section v-else class="history-query" aria-label="保留请求历史">
  <div class="section-heading"><div><h2>查询历史请求</h2><p>保留窗口内最多 14 天、50,000 条已结束的请求。分页读取实时数据，记录可能更新或被清理。</p></div><button :disabled="!connected||old.busy.value||old.authBlocked.value" @click="old.refresh">刷新历史</button></div>
  <div class="history-filters"><label>路由<input v-model="old.filters.value.endpoint" aria-label="历史路由" placeholder="全部"></label><label>提供商<input v-model="old.filters.value.provider" aria-label="历史提供商" placeholder="全部"></label><label>模型<input v-model="old.filters.value.model" aria-label="历史模型" placeholder="全部"></label>
   <label>状态<select v-model="oldStatus"><option value="">全部</option><option value="completed">已完成</option><option value="failed">失败</option><option value="cancelled">已取消</option><option value="interrupted">已中断</option><option value="inflight">进行中</option></select></label>
  </div>
  <details class="advanced history-more"><summary>时间、会话与错误筛选</summary><div class="history-filters"><label>起始时间（本机）<input v-model="oldLocalFrom" type="datetime-local" aria-label="起始时间"></label><label>结束时间（本机）<input v-model="oldLocalTo" type="datetime-local" aria-label="结束时间"></label><label>会话 HMAC<input v-model="old.filters.value.session_hash" maxlength="64"></label><label>错误代码<input v-model="old.filters.value.error_code"></label></div></details>
  <p v-if="old.error.value" role="status" class="inline-notice">{{old.error.value}}</p><p v-if="old.busy.value" role="status" class="supporting">正在读取历史…</p>
  <p v-if="old.asOf.value" class="supporting">首次查询时间：{{localDateTime(old.asOf.value)}}。下表搜索只筛选已加载页；上方条件用于查询全部保留记录。</p>
  <Requests :snapshot="view" @detail="old.openDetail" />
  <button v-if="old.nextCursor.value&&old.rows.value.length<500" :disabled="old.busy.value||!connected||old.authBlocked.value" @click="old.loadNext">加载下一页</button>
  <p v-if="old.rows.value.length>=500&&old.nextCursor.value" class="supporting">本页已加载 500 条，请缩小筛选范围后刷新。</p>
  <p v-if="old.detailError.value" role="status" class="inline-notice">{{old.detailError.value}}</p><RequestDecision v-if="old.detail.value" :detail="old.detail.value" :document="document" />
 </section>
</template>

<style scoped>
.history-query { margin-top: 34px; }
.history-filters { display: grid; grid-template-columns: repeat(auto-fill, minmax(180px, 1fr)); gap: 12px 16px; }
.history-filters label { display: grid; gap: 6px; font-size: 12px; color: var(--muted-text); min-width: 0; }
.history-filters input, .history-filters select { width: 100%; box-sizing: border-box; color: var(--ink); font-size: 13px; }
.history-more { margin-top: 14px; }
.history-more > .history-filters { margin-top: 12px; }
.usage-history { margin-top: 0; }
.usage-list-heading { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 8px; margin-bottom: 8px; }
.usage-list-heading h2 { margin: 0; }
</style>
