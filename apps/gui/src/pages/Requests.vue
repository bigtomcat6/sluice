<script setup lang="ts">
import { computed, ref } from "vue";
import SegmentedControl from "../components/SegmentedControl.vue";
import type { AllocationMemberWire, AllocationPathWire, AllocationReason, AllocationState } from "../control/allocation";
import type { RoutingRequest, Snapshot } from "../control/api/schema";
import { clientSessionLabel, commitStateText, localClock, localDateTime, requestDiagnostics, requestStatusText, sanitize, shortHash, usageStateText } from "../control/display";
import { answerFacts, answerFactsText, answerFirstTextText, answerReasoningText, answerWindowText, decisionText, requestMetrics, turnText } from "../livepure";
import type { UsageRequestRow } from "../control/usage-types";
import { formatUsageDuration, formatUsageMetric, usageAvailabilityShort, usageClock, usageCompactMetric, usageDateClock, usageMetricEligibilityText, usageProviderName } from "../control/usage-display";
const props = defineProps<{ snapshot: Snapshot; usageRows?: UsageRequestRow[]; usageTimezone?: string; usageMultiDay?: boolean; usageExpanded?: string | null }>();
const emit = defineEmits<{ detail: [id: string] }>();
const query = ref(""), filter = ref("all");
const usageMode = computed(() => props.usageRows !== undefined);
const rows = computed(() => props.usageRows ?? []);
const legacyFiltered = computed(() => props.snapshot.recent_requests.filter(r => (filter.value === 'all' || (filter.value === 'failed' ? !!r.error_code || r.status === 'failed' : r.status === 'completed' && !r.error_code)) && `${r.endpoint} ${r.provider} ${r.active_provider ?? ''} ${r.effective_provider ?? ''} ${r.model} ${r.request_id} ${r.error_code ?? ''}`.toLowerCase().includes(query.value.trim().toLowerCase())));
const filtered = computed(() => usageMode.value ? [] : legacyFiltered.value);
const expanded = ref<string | null>(null);
const toggle = (id: string) => { expanded.value = expanded.value === id ? null : id; if (expanded.value) emit("detail", id); };
const usageDetail = (id: string) => emit("detail", id);
const timing = (value: number | null, pending: string) => value === null ? pending : `${value}ms`;
const token = (value: number | null, r: RoutingRequest) => value ?? (r.status === "inflight" ? "待返回" : "未提供");
const speed = (r: RoutingRequest) => {
  const tps = requestMetrics([r]).tps;
  return tps === null ? r.status === "inflight" ? "待完成" : "无法计算" : `${Math.round(tps)} tok/s`;
};
// Trial answer speed: unknown stays unknown, an in-flight request stays pending.
const answerSpeed = (r: RoutingRequest) => {
  const facts = answerFacts(r);
  if (facts.tps === null) return r.status === "inflight" ? "待完成" : "—";
  return answerFactsText(facts);
};
const usageZone = computed(() => props.usageTimezone || "UTC");
const usageTime = (row: UsageRequestRow) => {
  const at = Date.parse(row.request.started_at);
  return props.usageMultiDay ? usageDateClock(at, usageZone.value) : usageClock(at, usageZone.value);
};
const usageRoute = (row: UsageRequestRow) => `${sanitize(row.request.endpoint)} → ${sanitize(usageProviderName(props.snapshot.providers, row.request.effective_provider ?? row.request.provider))}`;
const usageTokens = (row: UsageRequestRow) => {
  const known = row.metrics.known_tokens;
  return known.availability === "partial" && known.value !== null ? `已知 ${usageCompactMetric(known)}` : usageCompactMetric(known);
};
const usageTokenTitle = (row: UsageRequestRow) => `输入 ${formatUsageMetric(row.metrics.input, "tokens")}（${usageMetricEligibilityText(row.metrics.input)}）；输出 ${formatUsageMetric(row.metrics.output, "tokens")}（${usageMetricEligibilityText(row.metrics.output)}）；缓存 ${formatUsageMetric(row.metrics.cached, "tokens")}`;
const usageTone = (row: UsageRequestRow) => row.request.status === "failed" || row.request.status === "interrupted" || row.request.error_code ? "danger" : undefined;
const logicalElapsed = (row: UsageRequestRow) => row.logical_elapsed_ms === null
  ? usageAvailabilityShort(row.logical_elapsed_availability)
  : `${formatUsageDuration(row.logical_elapsed_ms)}${row.logical_elapsed_availability === "partial" ? "（部分）" : ""}`;

// T33: the durable allocation observation, when the Core recorded one. Absent
// means an old row or a plain legacy request, and those rows keep the old list
// exactly. Names come from the loaded snapshot providers; the group identity
// stays the stable recorded id because the snapshot carries no group list and
// this page must not infer a member from the current configuration.
const STATE_TEXT: Record<AllocationState, string> = {
  unassigned: "尚未分配", bound: "已绑定直接成员", waiting_capacity: "本地容量等待",
  waiting_429: "上游 429 等待", finalize_pending: "成功换员待确认", invalidated: "已失效",
};
const REASON_TEXT: Record<AllocationReason, string> = {
  initial: "首次选择", http_failover: "HTTP 故障转移", target_removed: "目标已删除",
  model_incompatible: "模型不兼容", member_removed: "成员已移除", rules_changed: "规则已变化", record_reclaimed: "记录已清理",
};
// Closed enums stay exhaustive at compile time; an unexpected spelling from a
// future Core reads as unknown rather than throwing in the row list.
const stateMap = new Map<string, string>(Object.entries(STATE_TEXT));
const reasonMap = new Map<string, string>(Object.entries(REASON_TEXT));
const stateText = (state: string) => stateMap.get(state) ?? "未知状态";
const reasonText = (reason: string) => reasonMap.get(reason) ?? "未知原因";
const allocationStateText = (request: RoutingRequest) => {
  const allocation = request.allocation; if (!allocation) return "";
  return allocation.state === "invalidated" ? `${stateText(allocation.state)}（${reasonText(allocation.reason)}）` : stateText(allocation.state);
};
// Stable recorded member id first; the loaded snapshot can only append a
// current display name, never a different member identity. Existence is
// decided by the provider id itself, so a name that happens to equal the id
// is still a present provider, while an absent id in the loaded snapshot is
// an explicit missing state rather than a silent bare id.
const memberLabel = (member: AllocationMemberWire) => {
  if (member.kind === "group") return `成员组 ${member.id}`;
  const name = sanitize(usageProviderName(props.snapshot.providers, member.id));
  const present = props.snapshot.providers.some(provider => provider.id === member.id);
  if (!present) return `提供商 ${member.id}（当前配置中不存在）`;
  return name === member.id ? `提供商 ${member.id}` : `提供商 ${member.id}（当前名称：${name}）`;
};
// Same reading as the detail view: the node's group, then its chosen member.
// A member group is the next node's own group, so its label is not repeated.
const pathText = (path: AllocationPathWire | null) => {
  if (path === null) return "无有效分配绑定";
  const parts: string[] = [];
  let lastGroup: string | null = null;
  for (const node of path.nodes) {
    if (node.group_id !== lastGroup) parts.push(node.group_id);
    parts.push(memberLabel(node.member));
    lastGroup = node.member.kind === "group" ? node.member.id : null;
  }
  return parts.join(" › ");
};
const confirmedText = (request: RoutingRequest) => {
  const allocation = request.allocation; if (!allocation) return "";
  const path = pathText(allocation.path);
  return allocation.state === "finalize_pending"
    ? `待确认：以下仍是上次确认的绑定，成功换员尚未由 Core 确认 · ${path}`
    : path;
};
const attemptText = (request: RoutingRequest) => (request.allocation?.attempts ?? [])
  .map(attempt => `#${attempt.number} ${attempt.scope === "allocation" ? "分配范围" : "旧路径"}${attempt.path ? `：${pathText(attempt.path)}` : ""}`);
// The two wait kinds stay distinct; exact elapsed values and the separate
// totals live in the request detail, so this list only names what was recorded.
const waitText = (request: RoutingRequest) => {
  const waits = request.allocation?.waits ?? [];
  if (!waits.length) return "";
  const capacity = waits.filter(wait => wait.kind === "capacity").length;
  const upstream = waits.filter(wait => wait.kind === "upstream_429").length;
  const parts: string[] = [];
  if (capacity) parts.push(`本地容量等待 ${capacity} 次`);
  if (upstream) parts.push(`上游 429 等待 ${upstream} 次`);
  return `${parts.join("；")}（时长与合计见请求详情，两类不合并）`;
};
</script>
<template>
  <section class="requests-section usage-requests-section" :data-usage-mode="usageMode ? '' : undefined">
    <template v-if="!usageMode">
      <div class="section-heading"><h2>请求记录</h2><span class="supporting">{{ filtered.length }} 条匹配</span></div>
      <p>已加载 {{ snapshot.recent_requests.length }} / 保留 {{ snapshot.counts.requests_retained_total ?? '未知' }} <span v-if="snapshot.truncated.requests">（已截断）</span>；tokens：缓存 / 提示 / 输出。用量与首 token 时间在请求结束后更新；未提供不等于 0。</p>
      <div class="filter-row"><SegmentedControl v-model="filter" :options="[{value:'all',label:'全部记录'},{value:'failed',label:'需要关注'},{value:'completed',label:'已完成'}]" label="请求状态筛选" /><input v-model="query" type="search" aria-label="搜索请求记录" placeholder="搜索路由、服务或错误"></div>
      <p v-if="!filtered.length" class="empty-state">{{ snapshot.recent_requests.length ? '当前筛选没有匹配的记录。' : snapshot.data_state === 'ready' ? '当前快照没有请求记录。' : '本地请求记录不可用。' }}</p>
      <div v-else class="table-scroll"><table><thead><tr><th>时间</th><th title="会话亲和性 HMAC，不是客户端逻辑会话 ID">会话 HMAC</th><th>客户端会话</th><th>入口</th><th>服务</th><th>决策</th><th>状态</th><th title="从分发到首次成功交付正文、推理或工具调用输出">首 token</th><th>耗时</th><th title="输出 token ÷ 生成阶段耗时（旧速度，含推理 token）；需已完成、有输出用量和首 token 时间，且生成阶段至少 200ms">输出速度</th><th title="回答文本 TPS（试用）：交付窗口平均，含尾帧/转发耗时，不是纯模型 decode；需计数同源、单回答文本流和冻结窗口，未知时不显示 0">回答文本 TPS（试用）</th><th>tokens</th></tr></thead>
        <tbody><template v-for="r in filtered" :key="r.request_id">
          <tr data-request tabindex="0" :aria-expanded="expanded === r.request_id" @click="toggle(r.request_id)" @keydown.enter.prevent="toggle(r.request_id)" @keydown.space.prevent="toggle(r.request_id)">
            <td :title="localDateTime(r.started_at)">{{ localClock(r.started_at) }}</td><td>{{ shortHash(r.session_hash) }}</td><td data-client-session>{{ clientSessionLabel(r) }}</td><td>{{ sanitize(r.endpoint) }}</td><td>{{ sanitize(r.status==='inflight'?(r.active_provider??r.provider):(r.effective_provider??r.active_provider??r.provider)) }}<small v-if="r.attempt_count"> · {{r.attempt_count}} 次派发</small></td><td>{{ decisionText(r.decision, r.endpoint) }}</td><td>{{ requestStatusText(r.status, r.error_code) }}<small v-if="r.allocation" class="allocation-badge">分配：<span :data-allocation-state="r.allocation.state">{{ allocationStateText(r) }}</span></small></td><td>{{ timing(r.ttft_ms, r.status === 'inflight' ? '待完成' : '未采集') }}</td><td>{{ timing(r.duration_ms, r.status === 'inflight' ? '进行中' : '未采集') }}</td><td>{{ speed(r) }}</td><td data-answer-speed :title="`回答文本 TPS（试用）；推理 ${answerReasoningText(answerFacts(r))} · 首正文 ${answerFirstTextText(answerFacts(r))} · 交付窗口 ${answerWindowText(answerFacts(r))}`">{{ answerSpeed(r) }}</td><td>{{ token(r.usage.cached_tokens, r) }} / {{ token(r.usage.prompt_tokens, r) }} / {{ token(r.usage.output_tokens, r) }}</td>
          </tr>
          <tr v-if="expanded === r.request_id" data-detail><td colspan="12"><dl>
            <dt>上游模型</dt><dd>{{ sanitize(r.upstream_model) }}</dd>
            <dt>轮 / generation</dt><dd>{{ turnText(r) }} / {{ sanitize(r.selection_generation) }}</dd><dt>提交状态</dt><dd>{{ commitStateText(r.commit_state) }}</dd>
            <dt>开始 / 分发 / 首字节 / 结束</dt><dd>{{ localDateTime(r.started_at) }} / {{ r.dispatch_at ? localClock(r.dispatch_at) : r.status === 'inflight' ? '待完成' : '未分发' }} / {{ r.first_byte_at ? localClock(r.first_byte_at) : r.status === 'inflight' ? '待完成' : '未采集' }} / {{ r.finished_at ? localClock(r.finished_at) : r.status === 'inflight' ? '进行中' : '未采集' }}</dd>
            <dt>用量状态</dt><dd>{{ usageStateText(r.usage.state, r.status === 'inflight') }}</dd>
            <template v-if="r.allocation"><dt>分配</dt><dd data-allocation-detail>分配：{{ allocationStateText(r) }}。已确认路径：{{ confirmedText(r) }}<span v-if="attemptText(r).length" class="allocation-attempts">；已持久化尝试：{{ attemptText(r).join("；") }}</span><span v-if="waitText(r)" class="allocation-waits" data-allocation-waits>；等待：{{ waitText(r) }}</span><span class="supporting">（尝试编号不是真实发送次数；容量与 429 等待分别记账。）</span></dd></template>
            <dt>推理 token / 首正文 / 交付窗口</dt><dd data-answer-detail>{{ answerReasoningText(answerFacts(r)) }} / {{ answerFirstTextText(answerFacts(r)) }} / {{ answerWindowText(answerFacts(r)) }}</dd>
            <dt>回答文本 TPS（试用）</dt><dd>交付窗口平均，含尾帧/转发耗时，不是纯模型 decode：{{ answerSpeed(r) }}</dd>
          </dl><p class="supporting"><small><code>{{ requestDiagnostics(r) }}</code></small></p></td></tr>
        </template></tbody></table></div>
    </template>

    <template v-if="usageMode">
      <p v-if="!rows.length" class="empty-state" data-usage-empty>当前保留记录中没有匹配的请求。</p>
      <table v-else class="usage-requests-table">
        <thead><tr><th>时间</th><th>结果</th><th>客户端会话</th><th>路由 → 实际 AI 服务</th><th>Token</th><th title="从 Router 接受请求到结束的时长">耗时</th></tr></thead>
        <tbody><template v-for="r in rows" :key="r.request.request_id">
          <tr data-usage-row tabindex="0" :aria-expanded="usageExpanded === r.request.request_id" @click="emit('detail', r.request.request_id)" @keydown.enter.prevent="emit('detail', r.request.request_id)" @keydown.space.prevent="emit('detail', r.request.request_id)">
            <td class="usage-cell-time" :title="localDateTime(r.request.started_at)">{{ usageTime(r) }}</td>
            <td class="usage-cell-status" :data-tone="usageTone(r)">{{ requestStatusText(r.request.status, r.request.error_code) }}<small v-if="r.request.allocation" class="allocation-badge">分配：<span :data-allocation-state="r.request.allocation.state">{{ allocationStateText(r.request) }}</span></small></td>
            <td class="usage-cell-session" data-client-session>{{ clientSessionLabel(r.request) }}</td>
            <td class="usage-cell-route">{{ usageRoute(r) }}</td>
            <td class="usage-cell-tokens" :title="usageTokenTitle(r)">{{ usageTokens(r) }}</td>
            <td class="usage-cell-elapsed">{{ logicalElapsed(r) }}</td>
          </tr>
          <tr v-if="usageExpanded === r.request.request_id" data-usage-detail><td colspan="6"><slot name="detail" :row="r" /></td></tr>
        </template></tbody>
      </table>
    </template>
  </section>
</template>

<style scoped>
.usage-requests-section { margin-top: 0; }
.usage-requests-section table.usage-requests-table { width: 100%; min-width: 0; table-layout: auto; }
.usage-requests-table [data-usage-row] { cursor: pointer; }
.usage-requests-table [data-usage-row]:hover { background: var(--subtle); }
.usage-requests-table [data-usage-row]:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: -2px; }
.usage-requests-table [data-usage-row][aria-expanded="true"] { background: var(--subtle); }
.usage-cell-time, .usage-cell-tokens, .usage-cell-elapsed { white-space: nowrap; font-variant-numeric: tabular-nums; }
.usage-cell-session { white-space: nowrap; }
.usage-cell-status[data-tone="danger"] { color: var(--danger); }
.usage-cell-route { overflow-wrap: anywhere; }
[data-usage-detail] > td { padding: 4px 0 14px; white-space: normal; }
.allocation-badge { display: block; margin-top: 2px; font-size: 11.5px; color: var(--muted-text); }
.allocation-attempts { overflow-wrap: anywhere; }
@media (max-width: 760px) {
  .usage-requests-table, .usage-requests-table tbody { display: block; }
  .usage-requests-table thead { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); }
  .usage-requests-table [data-usage-row] { display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 2px 10px; padding: 8px 4px; border-bottom: 1px solid var(--border); }
  .usage-requests-table [data-usage-row] > td { padding: 0; border: 0; min-width: 0; }
  .usage-cell-route { grid-column: 1 / -1; }
  .usage-requests-table [data-usage-detail], .usage-requests-table [data-usage-detail] > td { display: block; }
}
</style>
