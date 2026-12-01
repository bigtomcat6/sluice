<script setup lang="ts">
import { computed, ref, watch } from 'vue';
import ResponseModelObservation from './ResponseModelObservation.vue';
import type { HistoryAttempt, HistoryDetail, HistoryDiagnostic } from '../control/history-client';
import type { AllocationMemberWire, AllocationObservation, AllocationPathWire, AllocationReason, AllocationState, AllocationWaitWire } from '../control/allocation';
import type { SourceStep } from '../control/routing-decode';
import { commitStateText, localDateTime, sanitize } from '../control/display';
import { compactDuration, compactNumber } from '../control/compact-number';
import { dispatchWaitText, answerFacts, answerFirstTextText, answerFactsText, answerReasoningText, answerWindowText, attemptAnswerFacts, requestMetrics } from '../livepure';
import { decisionSourceText } from '../routing/decision';
import type { ConfigDocument } from '../control/config-client';
import type { UsageAvailability, UsageMetrics, UsageUnitView } from '../control/usage-types';
import { formatUsageCompact, formatUsageDuration, formatUsageMetric, usageAvailabilityShort, usageMetricEligibilityText, usageMetricSampleText } from '../control/usage-display';
const props = defineProps<{
  detail: HistoryDetail;
  matchingUnits?: UsageUnitView[];
  matchingMetrics?: UsageMetrics;
  logicalElapsedMs?: number | null;
  logicalElapsedAvailability?: UsageAvailability;
  usageTimezone?: string;
  document?: ConfigDocument | null;
  // The live routing drawer compacts every quantitative display; history pages
  // keep their existing formatting and only this caller opts in.
  compact?: boolean;
}>();
const sourceTextValue = computed(() => decisionSourceText(props.detail.decision, props.document));
const clientSession = computed(() => props.detail.request.client_session ?? null);
const clientSessionCopied = ref('');
let clientSessionCopyTicket = 0;
// The full logical id is the only thing copied; a late clipboard result must not
// overwrite a newer detail.
watch(() => props.detail.request.request_id, () => {
  clientSessionCopied.value = '';
  clientSessionCopyTicket += 1;
});
async function copyClientSession() {
  const id = clientSession.value?.id;
  if (!id) return;
  const ticket = ++clientSessionCopyTicket;
  try {
    await navigator.clipboard.writeText(id);
    if (ticket === clientSessionCopyTicket) clientSessionCopied.value = '已复制完整 ID';
  } catch {
    if (ticket === clientSessionCopyTicket) clientSessionCopied.value = '复制失败，请手动复制';
  }
}
const dispatchWait = computed(() => dispatchWaitText(props.detail.request, props.detail.dispatch_started, compactOn()));
const unitObservation = (unit: UsageUnitView) => unit.dispatch_started === true ? '确认派发' : unit.dispatch_started === false ? '未派发' : '派发未知';
const unitEvidence = (unit: UsageUnitView) => unit.evidence_source === 'observed' ? '证据来源：直接观测' : unit.evidence_source === 'response' ? '证据来源：响应' : unit.evidence_source === 'usage' ? '证据来源：用量' : '证据来源：未知';
const compactOn = () => props.compact === true;
const tokenText = (value: number | null | undefined) => value === null || value === undefined ? '未知' : compactOn() ? compactNumber(value) : formatUsageCompact(value);
const numberText = (value: number | null | undefined) => value === null || value === undefined ? '未知' : compactOn() ? compactNumber(value) : `${value}`;
const durationMsText = (value: number | null) => value === null ? '未知' : compactOn() ? compactDuration(value) : formatUsageDuration(value);
const answer = computed(() => answerFacts(props.detail.request));
const summaryLine = computed(() => {
  const request = props.detail.request, m = requestMetrics([request]);
  return [
    `输入 ${tokenText(request.usage.prompt_tokens)} · 缓存 ${tokenText(request.usage.cached_tokens)} · 输出 ${tokenText(request.usage.output_tokens)}`,
    `首字 ${durationMsText(request.ttft_ms)}`,
    `速度 ${m.tps === null ? '未知' : compactOn() ? `${compactNumber(m.tps)} tok/s` : `${Math.round(m.tps)} tok/s`}`,
    `回答文本 TPS（试用） ${answerFactsText(answer.value, compactOn())}`,
  ].join(' · ');
});
const bindingTime = (ms: number | null) => ms === null ? '无' : localDateTime(new Date(ms).toISOString());
// Capacity skips are local limit decisions, not upstream cooling. Any other
// reason stays the cooling wording so an old row is never relabelled.
const skipText = (reason: string) => reason === 'capacity_skip' ? '满额跳过' : reason === 'image_unsupported' ? '未声明图片输入，已跳过（未派发）' : reason === 'image_refused' ? '运行时曾拒绝图片，已跳过（未派发）' : '冷却中，已跳过（未派发）';

// Failure diagnostics are optional on the detail response. An older Core has
// no object at all; an available object with no records has nothing applicable
// to show. Partial/unavailable is only shown for a request that actually has a
// failed attempt or a non-completed request, never as noise on a clean success.
const hasFailedAttempt = computed(() => props.detail.attempts.some(attempt => attempt.status !== 'completed'));
const diagnosticsView = computed(() => {
  const diagnostics = props.detail.diagnostics;
  if (!diagnostics) return null;
  if (diagnostics.records.length) return diagnostics;
  return diagnostics.state !== 'available' && (props.detail.request.status !== 'completed' || hasFailedAttempt.value) ? diagnostics : null;
});
const DIAGNOSTIC_STAGE_TEXT: Record<HistoryDiagnostic['stage'], string> = {
  prehistory: '准入前', privacy_prepare: '隐私准备', dispatch: '派发',
  response: '上游响应', stream: '回答流', recovery: '恢复',
};
const DIAGNOSTIC_REASON_TEXT: Record<HistoryDiagnostic['reason'], string> = {
  unknown: '未知原因',
  privacy_prepare: '隐私准备失败',
  privacy_policy_unavailable: '隐私策略不可用',
  privacy_service_not_ready: '隐私服务未就绪',
  privacy_repository_unavailable: '隐私配置不可用',
  privacy_detector_unavailable: '隐私检测器不可用',
  upstream_stream: '上游回答流冲突',
  tool_identity_id_conflict: '工具调用标识冲突',
  dns: '域名解析失败',
  connect: '连接服务失败',
  tls: 'TLS 握手失败',
  timeout: '等待服务回答超时',
  http: '服务返回 HTTP 错误',
  stream: '回答在传输完成前中断',
  cancel: '请求已取消',
  recovery: '恢复失败',
};
const DIAGNOSTIC_SOURCE_TEXT: Record<HistoryDiagnostic['source'], string> = { router: 'Core', upstream: '上游' };
// Maps keep the closed enums exhaustive at compile time while a future spelling
// cannot break rendering an old record.
const diagnosticStageMap = new Map<string, string>(Object.entries(DIAGNOSTIC_STAGE_TEXT));
const diagnosticReasonMap = new Map<string, string>(Object.entries(DIAGNOSTIC_REASON_TEXT));
const diagnosticStageText = (stage: string) => diagnosticStageMap.get(stage) ?? '未知阶段';
const diagnosticReasonText = (reason: string) => diagnosticReasonMap.get(reason) ?? '未知原因';
const diagnosticSourceText = (source: string) => source === 'router' ? DIAGNOSTIC_SOURCE_TEXT.router : source === 'upstream' ? DIAGNOSTIC_SOURCE_TEXT.upstream : '未知来源';
const diagnosticAttemptText = (attempt: number) => attempt === 0 ? '请求级' : `第 ${attempt} 次尝试`;
const diagnosticObservedText = (ms: number) => localDateTime(new Date(ms).toISOString());
const diagnosticStatusText = (record: HistoryDiagnostic) => {
  const parts: string[] = [];
  if (record.upstream_http !== undefined) parts.push(`上游 HTTP ${record.upstream_http}`);
  if (record.downstream_http !== undefined) parts.push(`下游 HTTP ${record.downstream_http}`);
  return parts.length ? parts.join(' · ') : 'HTTP 状态未记录';
};
const diagnosticDispatchText = (value: boolean) => value ? '已派发' : '未派发';
const diagnosticCommitText = (value: boolean) => commitStateText(value ? 'yes' : 'no');

// T33: the allocation section is driven only by the durable Core observation.
// An absent member is an old row or a legacy route, so those rows keep the old
// view. The loaded document only annotates recorded ids with their current
// names; it never fills a member, mode or binding the record does not carry.
const allocation = computed<AllocationObservation | null>(() => props.detail.request.allocation ?? null);
const STATE_TEXT: Record<AllocationState, string> = {
  unassigned: '尚未分配', bound: '已绑定直接成员', waiting_capacity: '本地容量等待',
  waiting_429: '上游 429 等待', finalize_pending: '成功换员待确认', invalidated: '已失效',
};
const REASON_TEXT: Record<AllocationReason, string> = {
  initial: '首次选择', http_failover: 'HTTP 故障转移', target_removed: '目标已删除',
  model_incompatible: '模型不兼容', member_removed: '成员已移除', rules_changed: '规则已变化', record_reclaimed: '记录已清理',
};
// Maps keep the closed enums exhaustive at compile time while an unexpected
// spelling (a record from a future Core) reads as unknown instead of throwing.
const stateMap = new Map<string, string>(Object.entries(STATE_TEXT));
const reasonMap = new Map<string, string>(Object.entries(REASON_TEXT));
const stateText = (state: string) => stateMap.get(state) ?? '未知状态';
const reasonText = (reason: string) => reasonMap.get(reason) ?? '未知原因';
const stateLine = computed(() => {
  const a = allocation.value; if (!a) return '';
  return a.state === 'invalidated' ? `${stateText(a.state)} / ${reasonText(a.reason)}` : stateText(a.state);
});
// The stable recorded group id leads the label. A loaded document can only
// append its current name, so a rename or a reused id cannot read as the old
// binding, and an unloaded/removed group stays an explicit absent state.
const groupAnnotation = (id: string): string => {
  const doc = props.document;
  if (!doc) return '';
  const group = doc.groups.find(g => g.id === id);
  if (!group) return '（当前配置中不存在）';
  const name = sanitize(group.name);
  return name === id ? '' : `（当前名称：${name}）`;
};
const groupLabel = (id: string) => `${id}${groupAnnotation(id)}`;
// The recorded kind/id is the historical identity. A current name is only a
// provenance-labelled hint, so a rename or a reused id cannot read as a
// different member than the one the Core actually recorded. Existence is
// decided by the provider id itself: an absent id in a loaded document is an
// explicit missing state, while an unloaded document is only unknown. A
// provider whose display name happens to equal its id is still present.
const providerLabel = (id: string) => {
  const doc = props.document;
  if (!doc) return `提供商 ${id}`;
  const provider = doc.providers.find(p => p.id === id);
  if (!provider) return `提供商 ${id}（当前配置中不存在）`;
  const name = sanitize(provider.name ?? id);
  return name === id ? `提供商 ${id}` : `提供商 ${id}（当前名称：${name}）`;
};
const memberLabel = (member: AllocationMemberWire) => member.kind === 'group'
  ? `成员组 ${member.id}${groupAnnotation(member.id)}` : providerLabel(member.id);
// The recorded source is durable history: kind, id and index are shown as
// recorded. A loaded document may add its current name or an absence marker,
// but the rule's current condition/schedule is never substituted for the
// branch that actually admitted the request.
const sourceStepLabel = (step: SourceStep): string => {
  if (step.kind === 'route') return `名单第 ${step.index + 1} 项`;
  if (step.kind === 'group') return groupLabel(step.id ?? '');
  if (step.kind === 'rule') return `规则 ${step.id ?? '未知'}（第 ${step.index + 1} 项）`;
  if (step.kind === 'member') return `成员第 ${step.index + 1} 项`;
  return '否则';
};
const allocationSourceText = (steps: SourceStep[]): string => {
  const lead: string[] = [], parts: string[] = [];
  for (const step of steps) {
    if (step.kind === 'route') lead.push(sourceStepLabel(step)); else parts.push(sourceStepLabel(step));
  }
  return [lead.join(' '), parts.join(' › ')].filter(Boolean).join(' · ');
};
// Each recorded node is "the allocation group it belongs to › the member it
// chose". A member group is the next node's own group, so its label is not
// repeated; every element still comes from the Core path, never the current doc.
type PathRow = { index: number; parts: string[] };
function pathRows(path: AllocationPathWire | null): PathRow[] {
  if (path === null) return [];
  const rows: PathRow[] = [];
  let lastGroup: string | null = null;
  for (const [index, node] of path.nodes.entries()) {
    const parts = node.group_id === lastGroup ? [] : [groupLabel(node.group_id)];
    parts.push(memberLabel(node.member));
    rows.push({ index, parts });
    lastGroup = node.member.kind === 'group' ? node.member.id : null;
  }
  return rows;
}
const pathText = (path: AllocationPathWire | null) => path === null ? '无有效分配绑定' : pathRows(path).map(row => row.parts.join(' › ')).join(' › ');
const rootRows = computed(() => pathRows(allocation.value?.path ?? null));
const pathSourceText = (path: AllocationPathWire) => allocationSourceText(path.source);
const confirmedText = computed(() => {
  const a = allocation.value; if (!a) return '';
  const path = pathText(a.path);
  return a.state === 'finalize_pending'
    ? `待确认：以下仍是上次确认的绑定，成功换员尚未由 Core 确认 · ${path}`
    : path;
});
const attemptPathText = (path: AllocationPathWire | null) => path === null
  ? '旧路径（该次发送没有分配绑定）'
  : `${pathText(path)}（来源：${pathSourceText(path)}）`;
const attemptOf = (number: number) => allocation.value?.attempts.find(attempt => attempt.number === number) ?? null;
const attemptScopeText = (attempt: { number: number; scope: string; path: AllocationPathWire | null }) =>
  `#${attempt.number} · ${attempt.scope === 'allocation' ? '分配范围' : '旧路径（无分配绑定）'} · ${attemptPathText(attempt.path)}`;
const WAIT_TEXT: Record<string, string> = { capacity: '本地容量等待', upstream_429: '上游 429 等待' };
// Wait elapsed values are exact non-negative decimal strings on the wire. Use
// the shared duration formatter only while the value is a safe integer; a
// larger int64 keeps its exact spelling instead of being rounded to a fake 0.
const SAFE_MAX = BigInt(Number.MAX_SAFE_INTEGER);
const durationText = (raw: string | null): string => {
  if (raw === null) return '未知';
  const exact = BigInt(raw);
  if (exact > SAFE_MAX) return `${raw} ms`;
  return compactOn() ? compactDuration(Number(exact)) : formatUsageDuration(Number(exact));
};
const waitsOf = (number: number) => allocation.value?.waits.filter(wait => wait.attempt === number) ?? [];
const waitsText = (waits: AllocationWaitWire[]) => waits.map(wait => `${WAIT_TEXT[wait.kind] ?? '未知等待'} ${durationText(wait.elapsed_ms)}`).join(' · ');
// Render sanitized upstream evidence as text only, never markup or diagnostics.
const upstreamText = (attempt: HistoryAttempt) => attempt.upstream_error
  ? `上游错误（已脱敏）：${attempt.upstream_error.message.split(/\r?\n/).map(sanitize).join('\n')}${attempt.upstream_error.truncated ? '（已截断）' : ''}`
  : '无可用上游错误：可能未采集、安全过滤或已失效';
const sendFact = (attempt: HistoryAttempt) => attempt.dispatch_started === true ? '已发送'
  : attempt.dispatch_started === false ? '未发送（仅有元数据，不计真实发送次数）' : '未知（派发未记录）';
// Only closed intervals reach the durable record. Each kind is its own ledger:
// the subtotal covers just that kind and any unknown member makes it
// explicitly unknown (a recorded zero stays 0 ms). The open interval behind a
// waiting state is never closed client-side, so it is stated as unmeasured.
function waitSubtotal(kind: 'capacity' | 'upstream_429'): string {
  const waits = allocation.value?.waits.filter(wait => wait.kind === kind) ?? [];
  const label = kind === 'capacity' ? '已结算等待小计（本地容量）' : '已结算等待小计（上游 429）';
  const ledger = kind === 'capacity' ? '容量等待单独记账，不并入 429 的 60 秒' : '同一逻辑请求累计上限 60 秒';
  if (waits.some(wait => wait.elapsed_ms === null)) return `${label}：未知（至少一次等待时长未记录；${ledger}）`;
  const total = waits.reduce((sum, wait) => sum + BigInt(wait.elapsed_ms!), 0n);
  const text = total <= SAFE_MAX ? (compactOn() ? compactDuration(Number(total)) : formatUsageDuration(Number(total))) : `${total} ms`;
  return `${label}：${text}（${ledger}）`;
}
const capacityTotal = computed(() => allocation.value?.waits.some(wait => wait.kind === 'capacity') ? waitSubtotal('capacity') : null);
const upstream429Total = computed(() => allocation.value?.waits.some(wait => wait.kind === 'upstream_429') ? waitSubtotal('upstream_429') : null);
const openWaitText = computed(() => {
  const state = allocation.value?.state;
  if (state === 'waiting_capacity') return '当前本地容量等待区间尚未结算，耗时未知；不按已结算小计补算。';
  if (state === 'waiting_429') return '当前上游 429 等待区间尚未结算，耗时未知；不按已结算小计补算。';
  return '';
});
const waitNoneText = computed(() => openWaitText.value
  ? '还没有已结算的等待区间（当前等待区间未关闭，不计入小计；不按 0 处理）。'
  : '没有已记录的等待区间（可能未发生，或记录已缺失；不按 0 处理）。');
</script>
<template>
 <article class="card request-decision" data-request-decision aria-label="请求详情">
 <p class="request-decision-summary" data-request-summary>{{ summaryLine }}</p>
 <p class="request-decision-session" data-client-session>
  <span class="request-session-label">客户端会话</span>
  <template v-if="clientSession"><span>OpenCode</span> <code data-client-session-id>{{ clientSession.id }}</code> <button type="button" data-size="sm" data-client-session-copy @click="copyClientSession">复制完整 ID</button> <span role="status" data-client-session-copy-status>{{ clientSessionCopied }}</span></template>
  <template v-else>未识别会话</template>
 </p>
 <section aria-label="路由决策"><h3>路由决策</h3>
 <p v-if="detail.decision.state==='unavailable'">这条记录没有路由解释，不会按当前规则推测。</p>
 <template v-else>
  <p v-if="detail.decision.state==='truncated'">条件解释已截断，基础选择仍可用。</p>
  <dl><dt>当时选择 / 接受请求的 AI 服务</dt><dd>{{sanitize(detail.decision.selected_provider)}} / {{sanitize(detail.request.provider)}}</dd>
   <dt>选择来源</dt><dd data-decision-source>{{sanitize(sourceTextValue)}}</dd>
   <dt>决定</dt><dd>{{sanitize(detail.request.decision)}}</dd>
   <template v-if="detail.decision.source==='target_group'"><dt>当时期望 / 状态</dt><dd>{{sanitize(detail.decision.desired_provider??'未知')}} / {{sanitize(detail.decision.group_state??'未知')}}</dd></template>
   <dt>此前会话的 AI 服务 / 模型</dt><dd>{{sanitize(detail.decision.binding_provider??'无')}} / {{sanitize(detail.decision.binding_model??'无')}}</dd>
   <dt>此前会话活动时间 / 缓存时长</dt><dd>{{bindingTime(detail.decision.binding_last_activity_ms)}} / {{detail.decision.cache_ttl_seconds===null?'未知':`${numberText(detail.decision.cache_ttl_seconds)} 秒`}}</dd>
   <dt>当时的配置版本</dt><dd><code>{{sanitize(detail.decision.config_revision)}}</code></dd>
  </dl>
  <details v-if="detail.decision.conditions.length"><summary>查看条件判断</summary><ul><li v-for="(c,i) in detail.decision.conditions" :key="i"><code>{{sanitize(c.path)}}</code>：{{c.matched?'满足':'不满足'}}</li></ul></details>
 </template>
 </section>
 <section v-if="allocation" aria-label="分配路径" data-allocation>
  <h3>分配路径与等待</h3>
  <p class="supporting" data-allocation-state>{{ stateLine }}</p>
  <p class="supporting" data-allocation-reason>记录原因：{{ reasonText(allocation.reason) }}</p>
  <dl><dt>分配记录版本 / 生成</dt><dd data-allocation-version>Core 记录版本 {{ sanitize(allocation.revision) }} · 生成 {{ sanitize(allocation.generation) }}</dd>
   <dt>已确认路径</dt><dd data-confirmed-path>{{ confirmedText }}</dd></dl>
  <ol v-if="allocation.path" class="allocation-path" aria-label="已确认的分配节点"><li v-for="row in rootRows" :key="row.index" :data-path-node="row.index">{{ sanitize(row.parts.join(' › ')) }}</li></ol>
  <p v-if="allocation.attempts.length" class="supporting">Core 已持久化的尝试元数据（是否真实发出见下方“全部尝试”）：</p>
  <ol v-if="allocation.attempts.length" class="allocation-attempts" aria-label="已持久化的分配尝试"><li v-for="attempt in allocation.attempts" :key="attempt.number" data-allocation-attempt>{{ attemptScopeText(attempt) }}</li></ol>
  <p v-else class="supporting" data-allocation-attempt-none>没有已持久化的尝试元数据（零次发送，或尚未写入）。</p>
  <p v-if="openWaitText" class="supporting" data-wait-current-unknown>{{ openWaitText }}</p>
  <p v-if="!allocation.waits.length" class="supporting" data-wait-none>{{ waitNoneText }}</p>
  <p v-if="capacityTotal" class="supporting" data-wait-total-capacity>{{ capacityTotal }}</p>
  <p v-if="upstream429Total" class="supporting" data-wait-total-429>{{ upstream429Total }}</p>
  <p class="supporting" data-budget-note>已持久化尝试 {{ numberText(allocation.attempts.length) }} 条元数据。发送预算 N 是 1–4 或无限，历史记录不保存当时的路由 N，不按当前配置补算，也不把编号或条数当成厂商计费保证。</p>
  <p class="supporting">尝试编号不是真实发送次数；每次是否真正发出以各自的“真实发送”记录为准。本地容量等待与上游 429 等待分别记账，不合成一个总计，但都与同一次请求共享总时限、取消和 drain。</p>
 </section>
<section v-if="matchingMetrics" aria-label="筛选内用量" data-matching-usage><h3>筛选内用量</h3>
  <p>只统计符合当前筛选的那部分调用。</p>
  <dl><dt>输入 / 输出 / 缓存</dt><dd>{{ formatUsageMetric(matchingMetrics.input, 'tokens') }} / {{ formatUsageMetric(matchingMetrics.output, 'tokens') }} / {{ formatUsageMetric(matchingMetrics.cached, 'tokens') }}</dd>
    <dt>输入样本</dt><dd data-matching-input-samples>{{ usageMetricEligibilityText(matchingMetrics.input) }}</dd>
    <dt>输出样本</dt><dd data-matching-output-samples>{{ usageMetricEligibilityText(matchingMetrics.output) }}</dd>
    <dt>已知 Token（输入 + 输出）</dt><dd>{{ formatUsageMetric(matchingMetrics.known_tokens, 'tokens') }}（{{ usageMetricSampleText(matchingMetrics.known_tokens) }}）</dd></dl>
  <p>输入含缓存，缓存不重复加总。</p>
  <ul v-if="matchingUnits?.length" aria-label="符合筛选的调用"><li v-for="(unit, index) in matchingUnits" :key="index">#{{ unit.number ?? '未知' }} · {{ sanitize(unit.provider ?? '未知 AI 服务') }} / {{ sanitize(unit.model ?? '未知模型') }}{{ unit.upstream_model ? ` / ${sanitize(unit.upstream_model)}` : '' }} · {{ unitObservation(unit) }} · {{ unitEvidence(unit) }}</li></ul>
  <p v-else>没有符合筛选的调用。</p>
  <p v-if="logicalElapsedMs !== undefined">请求耗时（接受至结束）：{{ logicalElapsedMs === null ? usageAvailabilityShort(logicalElapsedAvailability) : `${durationMsText(logicalElapsedMs)}${logicalElapsedAvailability === 'partial' ? '（部分）' : ''}` }}</p>
</section>
<section aria-label="最终响应" data-final-response><h3>最终响应</h3>
  <ResponseModelObservation :observation="detail.response_model" :sent-model="detail.attempts.at(-1)?.upstream_model ?? detail.request.upstream_model" />
  <p>最后一次调用的用量：输入 {{ numberText(detail.request.usage.prompt_tokens) }} / 缓存 {{ numberText(detail.request.usage.cached_tokens) }} / 输出 {{ numberText(detail.request.usage.output_tokens) }}。不包含筛选内用量或其他尝试。</p>
  <p v-if="detail.request.duration_ms !== null">历史记录耗时：{{ durationMsText(detail.request.duration_ms) }}</p>
  <p data-dispatch-wait>{{ dispatchWait }}</p>
  <dl data-request-answer>
    <dt>推理 token / 首正文 / 交付窗口</dt>
    <dd><span data-request-reasoning>推理 {{ answerReasoningText(answer, compactOn()) }}</span> · <span data-request-first-text>首正文 {{ answerFirstTextText(answer) }}</span> · <span data-request-window>交付窗口 {{ answerWindowText(answer, compactOn()) }}</span></dd>
    <dt>回答文本 TPS（试用）</dt><dd>{{ answerFactsText(answer, compactOn()) }}</dd>
  </dl>
  <p>回答文本 TPS 是交付窗口平均速率，含尾帧/转发耗时，不是纯模型 decode，也不是旧速度（旧速度含推理 token）。工具混合、计数不完整或首正文缺失时未知，不显示 0。</p>
</section>
<section v-if="detail.attempts.length||detail.skips.length" aria-label="全部尝试"><h3>全部尝试</h3><p>每次尝试都是向 AI 服务发出的一次调用。最终成功的 AI 服务：{{sanitize(detail.request.effective_provider??'无')}}。</p><ul><li v-for="s in detail.skips" :key="s.provider + (s.model ? '/' + s.model : '')">{{sanitize(s.provider)}}{{s.model ? ' / ' + sanitize(s.model) : ''}}：{{skipText(s.reason)}}</li></ul><ol><li v-for="a in detail.attempts" :key="a.number">{{sanitize(a.provider)}} / {{sanitize(a.upstream_model)}} · {{sanitize(a.reason)}} · {{sanitize(a.error_code??a.status)}} · HTTP {{a.upstream_status??'未知'}} · 首字 {{numberText(a.ttft_ms)}}<br>用量：输入 {{numberText(a.prompt_tokens)}} / 缓存 {{numberText(a.cached_tokens)}} / 输出 {{numberText(a.output_tokens)}} · {{a.usage_state??'未知'}} · 推理 {{answerReasoningText(attemptAnswerFacts(a), compactOn())}} · 回答 {{answerFactsText(attemptAnswerFacts(a), compactOn())}}<br><span data-upstream-error>{{upstreamText(a)}}</span><span v-if="allocation" class="allocation-attempt" :data-attempt-allocation="a.number">本次路径：{{ attemptOf(a.number) ? attemptPathText(attemptOf(a.number)!.path) : '该次尝试没有分配元数据（不推断）' }}</span><span v-if="allocation && waitsOf(a.number).length" class="allocation-wait" :data-attempt-waits="a.number">{{ waitsText(waitsOf(a.number)) }}</span><span v-if="allocation" class="allocation-send" :data-attempt-send="a.number">真实发送：{{ sendFact(a) }}</span><ResponseModelObservation :observation="a.response_model" :sent-model="a.upstream_model" /></li></ol><p>全部尝试合计：{{detail.attempt_usage?.known?`输入 ${numberText(detail.attempt_usage.prompt_tokens)} / 缓存 ${numberText(detail.attempt_usage.cached_tokens)} / 输出 ${numberText(detail.attempt_usage.output_tokens)}`:'未知（至少一次用量不完整）'}}</p></section>
 <section v-if="diagnosticsView" aria-label="失败诊断" data-diagnostics :data-diagnostics-state="diagnosticsView.state"><h3>失败诊断</h3>
  <p v-if="diagnosticsView.state==='partial'" data-diagnostics-partial class="supporting">部分失败诊断不可用；记录可能不完整。</p>
  <p v-else-if="diagnosticsView.state==='unavailable'" data-diagnostics-unavailable class="supporting">失败诊断不可用；可能已被清理或读取失败。</p>
  <p v-if="detail.request.status==='completed'&&hasFailedAttempt" data-diagnostics-after-success class="supporting">最终请求已完成；失败尝试的诊断仍会保留。</p>
  <p v-if="detail.attempts.length>4" data-diagnostics-bound class="supporting">失败诊断最多覆盖前 4 次尝试；更多尝试仍完整记录在“全部尝试”中。</p>
  <ul v-if="diagnosticsView.records.length" aria-label="失败诊断记录"><li v-for="record in diagnosticsView.records" :key="record.attempt_no" :data-diagnostic-attempt="record.attempt_no"><strong>{{ diagnosticAttemptText(record.attempt_no) }}</strong> · {{ diagnosticStageText(record.stage) }} · {{ diagnosticReasonText(record.reason) }} · 来源：{{ diagnosticSourceText(record.source) }}<br>{{ diagnosticStatusText(record) }} · 观测 {{ diagnosticObservedText(record.observed_at_ms) }}<span v-if="record.dispatch_started!==undefined"> · {{ diagnosticDispatchText(record.dispatch_started) }}</span><span v-if="record.downstream_committed!==undefined"> · {{ diagnosticCommitText(record.downstream_committed) }}</span></li></ul>
  <p v-else class="supporting" data-diagnostics-none>没有可读取的失败诊断记录。</p>
  <p class="supporting" data-diagnostics-note>诊断只含固定阶段、原因、状态码和派发/提交事实，不含请求正文、凭据或上游原文。</p>
 </section>
  </article>
</template>
<style scoped>
/* Original text wraps inside the drawer without becoming HTML. */
[data-upstream-error] { display: block; white-space: pre-wrap; overflow-wrap: anywhere; }
[data-diagnostics] li { overflow-wrap: anywhere; }
/* A full session id has no spaces, so it must break rather than widen the drawer. */
.request-decision-session code { overflow-wrap: anywhere; }
.request-session-label { color: var(--muted-text); margin-right: 6px; }
.allocation-attempt, .allocation-wait, .allocation-send, .allocation-path li, .allocation-attempts li { display: block; margin-top: 2px; font-size: 12px; color: var(--muted-text); overflow-wrap: anywhere; }
.allocation-path, .allocation-attempts { margin: 4px 0 0; padding-left: 18px; }
</style>
