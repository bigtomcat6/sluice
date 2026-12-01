<script setup lang="ts">
import { computed, nextTick, ref, shallowRef, useId, watch } from "vue";
import type { Snapshot } from "../control/api/schema";
import type { FetchLike } from "../control/api/client";
import type { ConfigModel } from "../control/config-client";
import type { QuotaReport } from "../control/quota-client";
import { localClock, localDateTime, requestDiagnostics, sanitize } from "../control/display";
import { useLiveRouting } from "../composables/useLiveRouting";
import AllocationTree from "../components/routing/AllocationTree.vue";
import BrandLogo from "../components/BrandLogo.vue";
import LiveIcon from "../components/LiveIcon.vue";
import LiveQuotaSource from "../components/LiveQuotaSource.vue";
import RecentFailures from "../components/RecentFailures.vue";
import SegmentedControl from "../components/SegmentedControl.vue";
import { hasListQuota } from "../composables/useProviderQuota";
import { quotaDisplay } from "../quotapure";
import { brandName } from "../routepure";
import { MAX_DOTS } from "../livemotion";
import { compactDecimalString, compactIntegerString, compactNumber } from "../control/compact-number";
import { CARD_HEIGHT, LINK_WIDTH, ROW_HEIGHT, ANSWER_TPS_NOTE, answerTpsText, decisionText, liveCountText, liveSentence, metricText, percent, requestResult, stateText, turnText, type Edge, type LiveLink, type LiveRoute, type LiveSession, type Metrics } from "../livepure";
const props = defineProps<{ snapshot: Snapshot; connected?: boolean; models?: ConfigModel[]; quotaFetch?: FetchLike; quotaOpen?: (url: string) => Promise<void>; historyFetch?: FetchLike; historyConnected?: boolean }>();
const panel = ref<HTMLElement | null>(null), drawer = ref<HTMLElement | null>(null);
const { view, links, routes, edges, width, filter, reduced, flashes, bumps, shakes, dots, flowing } = useLiveRouting(() => props.snapshot, panel, () => props.connected);
const selected = ref<string | null>(null), tooltip = ref<Edge | null>(null), tooltipId = useId();
const detail = computed(() => view.value.sessions.find(s => s.key === selected.value));
const completeSessions = computed(() => view.value.sessionScope === "complete"), partialSessions = computed(() => view.value.sessionScope === "observed");
// The optional pre-owner collection is read-only and separate from sessions.
// Absent means an old/unavailable producer; present with `items: []` is the
// known "no wait" state. Nothing here is merged into sessions or requests.
const waiting = computed(() => props.snapshot.allocation_waiting);
const waitingItems = computed(() => waiting.value?.items ?? []);
const hasColdWait = computed(() => waitingItems.value.length > 0);
let previousFocus: HTMLElement | null = null;
async function open(s: LiveSession) { previousFocus = document.activeElement as HTMLElement; selected.value = s.key; await nextTick(); drawer.value?.focus(); }
function dropSession() { selected.value = null; previousFocus = null; }
async function close() { selected.value = null; const target = previousFocus; previousFocus = null; await nextTick(); if (target?.isConnected) target.focus(); }
watch(detail, value => { if (!value) selected.value = null; });
watch(filter, () => { tooltip.value = null; });
watch(() => view.value.edges, edges => { if (tooltip.value) tooltip.value = edges.find(e => e.key === tooltip.value?.key) ?? null; });
const routeText = (s: LiveSession) => { const r = view.value.allRoutes.find(r => r.key === s.route); return `${r?.name ?? sanitize(s.provider)} · ${r?.wireModel ?? sanitize(s.model)}`; };
const providerOf = (id: string) => props.snapshot.providers.find(p => p.id === id);
const providerName = (id: string) => sanitize(providerOf(id)?.name || id);
const liveState = computed(() => props.connected === false ? "disconnected" : props.snapshot.status.ready ? "ready" : "not-ready");
const liveLabel = { ready: "每秒更新", "not-ready": "Core 未就绪", disconnected: "未连接，显示的是最后一份快照" };
const sentence = computed(() => liveSentence(view.value, true));
const windowMinutes = computed(() => props.snapshot.route_stats_window_seconds / 60);
const dotHint = `动画含完成回程，最多同时绘制 ${MAX_DOTS} 个圆点，重叠处每种颜色和状态各留一个，移动中和刚到 1 秒内的圆点始终保留`;
const countHint = `数字为当前在途请求；${dotHint}`;
const requestPairHint = `斜杠前为当前在途请求数，斜杠后为在途加缓存未过期的请求数；${dotHint}`;
const activeHint = "近 30 分钟有活动，或当前仍有在途请求";
const stageHeight = computed(() => view.value.height - (ROW_HEIGHT - CARD_HEIGHT));
// Role (current, earlier, candidate) already shows as border and line style; only problems get words.
const failed = (r: LiveRoute) => r.status.startsWith("出错");
const problem = (r: LiveRoute) => !!r.credential || r.retired || failed(r);
const modelOf = (id: string): Pick<ConfigModel, "id" | "name"> => props.models?.find(m => m.id === id) ?? { id };
const quotas = shallowRef(new Map<string, QuotaReport>());
function setQuota(provider: string, report: QuotaReport | null) { const next = new Map(quotas.value); if (report) next.set(provider, report); else next.delete(provider); quotas.value = next; }
// The live page renders whole percents in its card text and hover title; the
// bar width and warning tone keep the exact value.
const wholePercent = (text: string) => text.replace(/<?\d+(?:\.\d+)?%/g, match => {
  const value = Number(match.replace(/[<%]/g, "")), whole = Math.round(value);
  return `${match.startsWith("<") || (value > 0 && whole === 0) ? "<1" : whole}%`;
});
// Quota amounts are quantitative only after a labelled amount ("剩余 12.3",
// "余 1234.5678"); percentages, timestamps and identifiers keep their wording.
const compactQuotaText = (text: string): string => text
  .replace(/((?:剩余|已用|上限|余额|用量包|钱包|套餐)[：:]?\s*)(\d[\d,]*(?:\.\d+)?)/g, (_, lead: string, value: string) => `${lead}${compactDecimalString(value.replace(/,/g, ""))}`)
  .replace(/((?:余|剩)\s+)(\d[\d,]*(?:\.\d+)?)/g, (_, lead: string, value: string) => `${lead}${compactDecimalString(value.replace(/,/g, ""))}`);
const quotaViews = computed(() => new Map([...quotas.value].map(([id, report]) => {
  const view = quotaDisplay(report);
  return [id, view ? { ...view, text: compactQuotaText(wholePercent(view.text)), title: compactQuotaText(wholePercent(view.title)) } : null];
})));
const quotaSources = computed(() => props.quotaFetch ? [...new Set(view.value.allRoutes.map(r => r.provider))].flatMap(id => { const p = providerOf(id); return p && hasListQuota(p.base_url) ? [p] : []; }) : []);
const noOpen = async () => { throw new Error("open_unavailable"); };
const holdsTotalText = computed(() => props.snapshot.capacity ? compactNumber(props.snapshot.capacity.holds_total) : "未知");
// Configured limits show the capacity engine's request-time values; every
// other target falls back to the in-flight requests observed for it.
const targetStatus = (r: LiveRoute) => r.capacityStatus ?? r.requestStatus;
const targetStatusTitle = (r: LiveRoute): string | undefined => targetStatus(r)?.title;
const targetStatusGroups = (r: LiveRoute) => targetStatus(r)?.groups ?? [];
const routeTitle = (r: LiveRoute) => [`${r.name} · ${r.status}`, `上游模型 ${r.wireModel}`, r.from, targetStatus(r)?.title, r.capacity?.title, quotaViews.value.get(r.provider)?.title].filter(Boolean).join("\n");
const holdDetail = (s: LiveSession) => s.hold ? s.hold.title : "快照未提供保留信息";
const speed = (m: Metrics) => `${m.tps === null ? "—" : compactNumber(m.tps)} tok/s`;
const liveCount = (value: number): string => compactNumber(value);
// The request pair is current in-flight requests over current plus unexpired
// cache requests. The cache side never repeats an in-flight request.
const requestPairTotal = (l: LiveLink): number | null => l.counts.inflightRequests === null || l.counts.warmRequests === null ? null : l.counts.inflightRequests + l.counts.warmRequests;
// The grouped counts pair in-flight sessions with the 30-minute active sessions;
// the route-coloured request mark stays a separate in-flight/cache request pair.
const requestTitle = (l: LiveLink): string => {
  const total = requestPairTotal(l);
  return [
    l.counts.inflightRequests === null ? "在途请求数未知" : `在途 ${liveCount(l.counts.inflightRequests)} 个请求`,
    l.counts.warmRequests === null ? "缓存未过期请求数未知" : `缓存未过期 ${liveCount(l.counts.warmRequests)} 个请求（不含在途）`,
    total === null ? "在途加缓存未过期合计未知" : `在途加缓存未过期共 ${liveCount(total)} 个请求`,
    requestPairHint,
  ].join(" · ");
};
const countTitle = (l: LiveLink): string => [
  l.counts.inflightSessions === null ? "在途会话数未知" : `在途 ${liveCount(l.counts.inflightSessions)} 会话`,
  l.counts.activeSessions === null ? "近 30 分钟活跃会话数未知" : `近 30 分钟活跃 ${liveCount(l.counts.activeSessions)} 会话`,
  requestTitle(l),
].join(" · ");
// Every icon+value carries the same full reading in its hover title and aria label.
const outputTpsTitle = (value: string): string => `输出速度（含推理 token） · 近 ${windowMinutes.value} 分钟 · ${value}`;
const hitRateTitle = (value: string): string => `缓存命中率 · 近 ${windowMinutes.value} 分钟 · ${value}`;
// Trial answer value stays value-only; its hover title keeps the window and caveat.
const answerValueTitle = (value: string): string => `回答文本 TPS（试用） · 近 ${windowMinutes.value} 分钟 · ${ANSWER_TPS_NOTE} · ${value}`;
const quotaTitle = (r: LiveRoute): string | undefined => quotaViews.value.get(r.provider)?.title;
</script>
<template>
  <section class="live-routing" :class="{ reduced }" :data-live-sequence="snapshot.sequence" :data-live-inflight="snapshot.status.inflight_requests" :style="{ '--live-card-h': `${CARD_HEIGHT}px` }">
    <div class="live-top"><div><h1>实时路由</h1><p :data-live-state="liveState"><span class="live-pulse" :class="{ off: liveState !== 'ready', active: liveState === 'ready' && (snapshot.status.inflight_requests ?? 0) > 0 }" aria-hidden="true"></span>{{ liveLabel[liveState] }}</p></div>
      <SegmentedControl v-if="view.allLinks.length > 1 || filter" v-model="filter" label="按路由筛选" :options="[{ value: '', label: '全部路由' }, ...view.allLinks.map(l => ({ value: l.id, label: sanitize(l.id) }))]" />
    </div>
    <p v-for="warning in view.warnings" :key="warning" class="live-warning">{{ warning }}</p>
    <p v-if="completeSessions && snapshot.counts.sessions_total === 0 && snapshot.sessions.length === 0 && !hasColdWait" data-live-empty class="live-empty">还没有会话。在 OpenCode 里发一条消息，这里就会出现。</p>
    <div class="live-panel live-flow">
      <div ref="panel" data-live-stage class="live-stage" :class="{ tight: width <= 450 }" :data-fit="view.fit" :style="{ height: `${stageHeight}px` }">
        <svg class="live-wires" :viewBox="`0 0 ${width} ${stageHeight}`" :width="width" :height="stageHeight" aria-label="路由与目标连线">
          <g>
            <g v-for="e in edges" :key="e.key" :data-edge="e.key" class="live-edge" :class="[e.kind, e.state, { leaving: e.leaving, flowing: flowing.has(e.key) }]" :data-leaving="e.leaving ? '' : undefined" :aria-hidden="e.leaving ? 'true' : undefined" :tabindex="e.leaving ? -1 : 0" role="img" :aria-label="e.tooltip" :aria-describedby="tooltip?.key === e.key ? tooltipId : undefined" @mouseenter="tooltip = e" @mouseleave="tooltip = null" @focus="tooltip = e" @blur="tooltip = null" @keydown.esc="tooltip = null">
              <title>{{ e.tooltip }}</title><path :d="e.path" :stroke="e.state === 'idle' ? 'var(--border)' : e.color" :stroke-dasharray="e.kind === 'old' ? '2 6' : undefined" /><path class="live-edge-halo" :d="e.path" />
            </g>
          </g>
        </svg>
        <svg class="live-flows" :viewBox="`0 0 ${width} ${stageHeight}`" :width="width" :height="stageHeight" aria-hidden="true"><path v-for="e in edges.filter(e => flowing.has(e.key))" :key="e.key" :data-flow="e.key" :d="e.path" :stroke="e.color" /></svg>
        <svg class="live-dots" :viewBox="`0 0 ${width} ${stageHeight}`" :width="width" :height="stageHeight" aria-hidden="true"><circle v-for="d in dots" :key="d.key" :data-dot="d.phase" :data-dot-key="d.key" :data-edge="d.edge" class="live-request" :r="d.phase === 'out' || d.phase === 'held' ? 4.5 : 4" :style="{ '--dot-color': d.color }" /></svg>
        <p v-if="!view.links.length && !view.routes.length && view.allLinks.length" data-live-idle class="live-idle">{{ filter ? '这条路由最近 5 分钟没有动态' : '最近 5 分钟没有动态' }}</p>
        <div class="live-links"><article v-for="l in links" :key="l.id" :data-link="l.id" class="live-link" :class="{ faded: l.faded, leaving: l.leaving, bump: bumps.has(l.id) }" :data-leaving="l.leaving ? '' : undefined" :aria-hidden="l.leaving ? 'true' : undefined" :style="{ '--route-color': l.color, width: `${LINK_WIDTH}px` }">
          <h2 class="live-link-name">{{ sanitize(l.id) }}</h2>
          <span class="live-metric" data-metric="tps" role="img" :title="outputTpsTitle(speed(l.metrics))" :aria-label="outputTpsTitle(speed(l.metrics))"><LiveIcon name="bolt" class="live-metric-icon" /><span class="live-metric-value">{{ speed(l.metrics) }}</span></span>
          <span class="live-metric" data-metric="hit" role="img" :title="hitRateTitle(percent(l.metrics.hit))" :aria-label="hitRateTitle(percent(l.metrics.hit))"><LiveIcon name="database" class="live-metric-icon" /><span class="live-metric-value">{{ percent(l.metrics.hit) }}</span></span>
          <span class="live-link-counts" data-link-stat="inflight" :title="countTitle(l)">
            <span class="live-link-count-value" role="img" :title="countTitle(l)" :aria-label="countTitle(l)"><LiveIcon name="messages" class="live-metric-icon" /><span class="live-link-count-text"><b class="live-link-count-main">{{ liveCountText(l.counts.inflightSessions) }}</b><span class="live-link-count-sep">/</span><span class="live-link-count-active">{{ liveCountText(l.counts.activeSessions) }}</span></span></span>
          </span>
          <span class="live-metric live-link-answer" data-link-answer role="img" :title="answerValueTitle(answerTpsText(l.metrics, true))" :aria-label="answerValueTitle(answerTpsText(l.metrics, true))"><LiveIcon name="align-left" class="live-metric-icon" /><span class="live-metric-value">{{ answerTpsText(l.metrics, true) }}</span></span>
          <span class="live-link-requests" data-link-requests role="img" :title="requestTitle(l)" :aria-label="requestTitle(l)"><LiveIcon name="player-play" class="live-link-count-request-icon" /><span class="live-link-count-requests">{{ liveCountText(l.counts.inflightRequests) }}</span><span class="live-link-count-sep">/</span><span class="live-link-count-total">{{ liveCountText(requestPairTotal(l)) }}</span></span>
        </article></div>
        <div class="live-routes"><article v-for="r in routes" :key="r.key" :data-route="r.key" class="live-route" :class="{ current: r.current, problem: problem(r), faded: r.faded, leaving: r.leaving, flash: flashes.has(r.key), shake: shakes.has(r.key) }" :data-leaving="r.leaving ? '' : undefined" :aria-hidden="r.leaving ? 'true' : undefined" :title="routeTitle(r)" :aria-label="routeTitle(r)" :style="{ left: `${view.routeX}px`, width: `${view.routeWidth}px` }">
          <BrandLogo class="live-logo" type="service" :id="r.provider" :name="r.name" :preset="providerOf(r.provider)?.preset" :base-url="providerOf(r.provider)?.base_url" />
          <span class="live-model-line"><span class="live-model"><BrandLogo class="live-model-logo" type="model" :id="r.model" :name="modelOf(r.model).name" /><span class="live-model-name" :title="sanitize(brandName(modelOf(r.model)).short)" :aria-label="sanitize(brandName(modelOf(r.model)).short)">{{ sanitize(brandName(modelOf(r.model)).short) }}</span></span><span v-if="targetStatus(r)" class="live-capacity-status" data-capacity-status role="group" :title="targetStatusTitle(r)" :aria-label="targetStatusTitle(r)"><span v-for="group in targetStatusGroups(r)" :key="group.key" class="live-capacity-group" :data-status-group="group.key"><span v-for="part in group.parts" :key="part.kind" class="live-capacity-part" :data-status-part="part.kind" role="img" :title="part.title" :aria-label="part.title"><LiveIcon v-if="part.icon" :name="part.icon" class="live-capacity-icon" /><span v-if="part.text" class="live-capacity-value">{{ part.text }}</span></span></span></span></span>
          <span class="live-metric" data-metric="tps" role="img" :title="outputTpsTitle(speed(r.metrics))" :aria-label="outputTpsTitle(speed(r.metrics))"><LiveIcon name="bolt" class="live-metric-icon" /><span class="live-metric-value">{{ speed(r.metrics) }}</span></span>
          <span class="live-metric" data-metric="hit" role="img" :title="hitRateTitle(percent(r.metrics.hit))" :aria-label="hitRateTitle(percent(r.metrics.hit))"><LiveIcon name="database" class="live-metric-icon" /><span class="live-metric-value">{{ percent(r.metrics.hit) }}</span></span>
          <span v-if="problem(r)" class="live-badge live-route-status" :class="{ bad: r.credential || failed(r) }" :data-credential="r.credential ? '' : undefined" :title="r.credential || r.status" :aria-label="r.credential || r.status">{{ r.status }}</span>
          <span v-else-if="r.capacity" class="live-capacity" data-capacity role="group" :title="r.capacity.title" :aria-label="r.capacity.title"><span v-for="group in r.capacity.groups" :key="group.key" class="live-capacity-group" :data-capacity-group="group.key"><span v-for="part in group.parts" :key="part.kind" class="live-capacity-part" :data-capacity-part="part.kind" role="img" :title="part.title" :aria-label="part.title"><LiveIcon v-if="part.icon" :name="part.icon" class="live-capacity-icon" /><span v-if="part.text" class="live-capacity-value">{{ part.text }}</span></span></span></span>
          <span class="live-answer-badge live-metric" data-answer-metric="tps" role="img" :title="answerValueTitle(answerTpsText(r.metrics, true))" :aria-label="answerValueTitle(answerTpsText(r.metrics, true))"><LiveIcon name="align-left" class="live-metric-icon" /><span class="live-metric-value">{{ answerTpsText(r.metrics, true) }}</span></span>
          <span v-if="quotaViews.get(r.provider)" class="live-quota-text" data-metric="quota" role="img" :class="quotaViews.get(r.provider)?.tone" :style="{ opacity: quotaViews.get(r.provider)?.stale ? .5 : undefined }" :title="quotaTitle(r)" :aria-label="quotaTitle(r)">{{ quotaViews.get(r.provider)?.text }}</span>
          <span v-else class="live-quota-text" data-quota-slot aria-hidden="true"></span>
          <div v-if="quotaViews.get(r.provider)?.fill != null" class="live-quota-line" aria-hidden="true">
            <i class="live-quota-bar" :class="[quotaViews.get(r.provider)?.tone, { stale: quotaViews.get(r.provider)?.stale }]" aria-hidden="true"><i :style="{ width: `${quotaViews.get(r.provider)?.fill}%` }"></i></i>
          </div>
        </article></div>
        <div v-if="tooltip" :id="tooltipId" role="tooltip" class="live-tooltip" :style="{ left: `${tooltip.label.x}px`, top: `${tooltip.label.y}px` }">{{ tooltip.tooltip }}</div>
      </div>
      <div class="live-foot"><p class="live-sentence">{{ sentence }}</p>
        <div data-summary class="live-nums"><span data-stat="sessions" :title="activeHint"><b>{{ view.counts.activeSessions === null ? '未知' : liveCount(view.counts.activeSessions) }}</b>{{ view.countScope === 'observed' ? '已观测会话' : '会话' }}</span><span data-stat="reroutes" title="最近 50 个请求"><b>{{ view.reroutes === null ? '未知' : liveCount(view.reroutes) }}</b>改道</span><span data-stat="errors" title="最近 50 个请求"><b>{{ view.errors === null ? '未知' : liveCount(view.errors) }}</b>出错</span><span data-stat="hit" :title="`近 ${windowMinutes} 分钟`"><b>{{ percent(view.metrics.hit) }}</b>缓存命中</span></div>
      </div>
      <section data-latest class="live-latest" aria-live="polite"><h2>最近一次请求</h2><ul v-if="view.latest"><li data-step="来源">{{ sanitize(view.latest.endpoint) }} 的会话 {{ view.latest.session_hash.slice(0, 6) }} 发来{{ turnText(view.latest) }}</li><li data-step="决策">{{ decisionText(view.latest.decision, view.latest.endpoint) }}：{{ providerName(view.latest.provider) }} · {{ sanitize(view.latest.upstream_model || view.latest.model) }}</li><li data-step="结果" :class="{ bad: view.latest.status === 'failed' }">{{ requestResult(view.latest, true) }}</li></ul><p v-else-if="snapshot.data_state !== 'ready'" class="supporting">本地请求记录不可用，最近一次请求未知。</p><p v-else-if="hasColdWait && snapshot.counts.requests_retained_total === 0 && !snapshot.truncated.requests" class="supporting" data-latest-cold-wait>当前有请求在本地容量等待、尚未分配；请求记录还没有完成项。</p><p v-else-if="snapshot.counts.requests_retained_total === 0 && !snapshot.truncated.requests" class="supporting">还没有请求。</p><p v-else class="supporting">最近 50 个请求中没有{{ filter ? '这条路由的' : '' }}记录；更早的请求未知。</p></section>
    </div>
    <details v-if="view.capacityScopes.length || view.holdsTruncated" class="live-panel live-capacity-panel">
      <summary>限额与排队 <span class="live-trial" data-capacity-trial>试用</span></summary>
      <div class="table-scroll"><table aria-label="提供商和模型限额">
        <thead><tr><th>范围</th><th>并发</th><th>保留</th><th>速率用量</th><th>排队</th><th>预计额度</th></tr></thead>
        <tbody><tr v-for="scope in view.capacityScopes" :key="scope.key" :data-capacity-scope="scope.key">
          <td>{{ scope.label }}</td>
          <td data-capacity-concurrency>{{ scope.concurrency ?? '仅速率限制' }}</td>
          <td data-capacity-holds>{{ scope.holds ?? '—' }}</td>
          <td data-capacity-rates>{{ scope.rates ?? '—' }}</td>
          <td data-capacity-waiting>{{ scope.waitingText }}</td>
          <td data-capacity-retry :title="scope.retryTitle ?? undefined">{{ scope.retry ?? '—' }}</td>
        </tr></tbody>
      </table></div>
      <p class="supporting live-capacity-note">预计额度按该限额范围的自然回补估计，不是单个请求的预计等待。未知用量不当作 0。</p>
      <p v-if="view.holdsTruncated" data-holds-truncated class="supporting live-capacity-note">保留列表只显示前 256 条（共 {{ holdsTotalText }} 条）；未列出的会话保留状态未知。</p>
    </details>
    <LiveQuotaSource v-for="p in quotaSources" :key="p.id" :provider="p.id" :revision="snapshot.config_revision" :epoch="snapshot.server_epoch" :connected="connected !== false && !!snapshot" :base-url="p.base_url" :fetch="quotaFetch!" :open="quotaOpen ?? noOpen" @report="setQuota" />
    <section v-if="waiting" class="live-panel live-waiting" data-allocation-waiting :data-waiting-truncated="String(waiting.truncated)" aria-label="本地容量等待／尚未分配">
      <div class="live-waiting-head"><h2>本地容量等待／尚未分配</h2><span class="live-count-chip">{{ liveCount(waitingItems.length) }} 个请求</span><span v-if="waiting.truncated" class="live-trial" data-waiting-truncated-chip>已截断</span></div>
      <p v-if="waitingItems.length" class="supporting live-waiting-note">这些请求已到达 Core，但还在等本地容量，尚未分配提供商；不是已绑定会话，也不计入会话统计。</p>
      <div v-if="waitingItems.length" class="table-scroll"><table class="live-waiting-table" aria-label="本地容量等待的请求">
        <thead><tr><th>路由</th><th>会话</th><th>公共模型</th><th>收到时间</th><th>等待</th><th>修订 / 代次</th></tr></thead>
        <tbody><tr v-for="(item, index) in waitingItems" :key="item.request_id" :data-wait-row="index + 1">
          <td>{{ sanitize(item.endpoint) }}</td>
          <td><code>{{ sanitize(item.session_hash.slice(0, 6)) }}</code></td>
          <td>{{ sanitize(item.model) }}</td>
          <td :title="item.received_at">{{ localDateTime(item.received_at) }}</td>
          <td data-wait-metadata><span v-if="!item.allocation.waits.length">还没有已结束的等待区间</span><span v-for="wait in item.allocation.waits" :key="`${wait.attempt}/${wait.kind}`" class="live-wait-chip">{{ wait.kind === 'capacity' ? '本地容量' : '上游 429' }} · 第 {{ wait.attempt }} 次 · {{ wait.elapsed_ms === null ? '时长未知' : `${compactIntegerString(wait.elapsed_ms)} 毫秒` }}</span></td>
          <td><code>{{ item.allocation.revision }}</code> / <code>{{ item.allocation.generation }}</code></td>
        </tr></tbody>
      </table></div>
      <p v-if="waiting.truncated" class="supporting live-waiting-note" data-waiting-truncated-note>只列出前 50 个等待请求；未列出的等待未知，不能当作没有等待。</p>
      <p v-if="!waitingItems.length" class="supporting live-waiting-note" data-waiting-empty>当前没有在本地容量等待的请求。</p>
      <p class="supporting live-waiting-note">只读观察：不推断提供商绑定、缓存剩余时间或用量，也不提供请求历史详情。</p>
    </section>
    <details class="live-panel live-sessions"><summary>会话列表<span class="live-count-chip">{{ partialSessions ? `已观测 ${liveCount(view.sessions.length)} 个` : completeSessions ? liveCount(view.sessions.length) : '未知' }}</span></summary><div v-if="view.sessions.length" class="table-scroll"><table :aria-label="partialSessions ? '当前快照中的活跃会话列表' : '活跃会话列表'"><thead><tr><th>路由</th><th>会话</th><th>目标</th><th>状态</th><th>保留</th><th>最近活动</th><th>缓存剩余</th></tr></thead><tbody><tr v-for="s in view.sessions" :key="s.key" :data-row-link="s.endpoint" :data-row-route="s.route" :data-row-state="s.state"><td>{{ sanitize(s.endpoint) }}</td><td><button class="live-session-id" :data-session="s.shortId" @click="open(s)">{{ s.shortId }}</button></td><td>{{ routeText(s) }}{{ s.old ? '（上一个目标）' : '' }}</td><td><span class="live-state"><i class="live-dot" :class="s.state" :style="{ '--dot-color': s.color }" aria-hidden="true"></i>{{ stateText(s.state) }}</span><span v-if="s.inflight" class="live-badge live-session-inflight" data-session-inflight :title="countHint">在途 {{ liveCount(s.inflight) }} 请求</span></td><td><span v-if="s.hold && s.hold.state !== 'none'" class="live-hold" :class="s.hold.state" :data-hold="s.hold.state" :title="s.hold.title">{{ s.hold.text }}</span><span v-else class="supporting" :title="s.hold?.title">—</span></td><td :title="localDateTime(s.last_activity_at)">{{ localClock(s.last_activity_at) }}</td><td>{{ s.cache }}</td></tr></tbody></table></div><p v-else class="supporting live-sessions-empty">{{ view.unrecordedSessions ? '当前快照没有可展开的会话记录；在途请求统计仍包含只在最近 50 个请求中的会话。' : completeSessions ? '当前没有活跃会话。' : partialSessions ? '当前快照中没有活跃会话。' : '会话列表未知。' }}</p><p v-if="view.unrecordedSessions" class="supporting live-sessions-missing" data-live-unrecorded>另有 {{ liveCount(view.unrecordedSessions) }} 个在途会话只有请求记录、没有会话记录，未列入上表；在途统计仍包含它们。</p></details>
    <div v-if="detail" ref="drawer" data-live-drawer class="live-drawer" role="dialog" aria-label="会话详情" tabindex="-1" @keydown.esc.stop="close"><div class="live-drawer-head"><h2>会话 {{ detail.shortId }}</h2><button @click="close">关闭</button></div><dl><dt>路由</dt><dd>{{ sanitize(detail.endpoint) }}</dd><dt>目标</dt><dd>{{ routeText(detail) }}{{ detail.old ? '（上一个目标）' : '' }}</dd><dt>在途</dt><dd data-session-inflight :title="countHint">{{ liveCount(detail.inflight) }} 请求</dd><dt>创建时间</dt><dd>{{ localDateTime(detail.created_at) }}</dd><dt>最近活动</dt><dd>{{ localDateTime(detail.last_activity_at) }}</dd><dt>缓存剩余</dt><dd data-cache-left>{{ detail.cache }}</dd><dt>保留</dt><dd data-session-hold>{{ holdDetail(detail) }}</dd><dt>最近 50 个请求合计</dt><dd>{{ metricText(detail.metrics, true) }} · 回答文本 TPS（试用） {{ answerTpsText(detail.metrics, true) }}</dd></dl><AllocationTree v-if="detail.allocation" :observation="detail.allocation" compact /><p v-if="view.countScope === 'observed'" class="supporting" data-live-scope>统计为已观测范围：当前快照的最近 100 个会话与最近 50 个请求。</p><ol><li v-for="r in detail.requests" :key="r.request_id"><time :datetime="sanitize(r.started_at)">{{ localClock(r.started_at) }}</time> · {{ turnText(r) }} · {{ decisionText(r.decision, r.endpoint) }} · {{ requestResult(r, true) }}<p class="supporting"><small><code>{{ requestDiagnostics(r) }}</code></small></p></li></ol><p v-if="!detail.requests.length" class="supporting">快照里没有这个会话的请求</p></div>
    <RecentFailures v-if="historyFetch" :snapshot="snapshot" :connected="connected" :active="historyConnected" :fetch="historyFetch" :session-open="!!detail" compact @open="dropSession" />
  </section>
</template>

<style scoped>
.live-routing { --live-mono: ui-monospace, "SF Mono", Menlo, monospace; }
/* Header */
.live-top { display: flex; flex-wrap: wrap; align-items: flex-end; justify-content: space-between; gap: 12px 20px; margin-bottom: 18px; }
.live-top h1 { margin: 0 0 6px; }
.live-top p { display: flex; align-items: center; gap: 8px; margin: 0; color: var(--muted-text); font-size: 13px; }
/* Pulses only while requests are in flight: an idle page draws no frames. */
.live-pulse { width: 8px; height: 8px; border-radius: 50%; flex: none; background: var(--success); }
.live-pulse.active { animation: pulse 2s ease-out infinite; }
.live-pulse.off { background: var(--border); animation: none; }
.live-warning { margin: 0 0 10px; padding: 9px 12px; border-radius: 8px; background: var(--warning-surface); color: var(--warning); font-size: 12px; }
.live-empty { margin: 0 0 14px; padding: 12px 14px; border: 1px dashed var(--border); border-radius: 10px; color: var(--muted-text); font-size: 13px; }
/* One panel holds the stage, the sentence with its numbers, and the latest request. */
.live-panel { background: var(--panel); border: 1px solid var(--border); border-radius: 14px; }
.live-flow { padding: 20px 20px 18px; }
/* min-width only matters below the 640px window limit; the panel then scrolls sideways. */
.live-stage { position: relative; min-width: 450px; }.live-flow:has(> .live-stage.tight) { overflow-x: auto; }.live-wires { position: absolute; inset: 0; overflow: visible; }
.live-link, .live-route { position: absolute; top: 0; box-sizing: border-box; height: var(--live-card-h); background: var(--panel); border: 1px solid var(--border); border-radius: 10px; transition: opacity .15s, border-color .25s; }
.live-link.faded, .live-route.faded { opacity: .45; transition: opacity .6s, border-color .25s; }.live-link.faded:hover, .live-route.faded:hover, .live-link.faded:focus-within, .live-route.faded:focus-within { opacity: 1; transition: opacity .15s, border-color .25s; }
.leaving { pointer-events: none; }
.live-idle { position: absolute; inset: 0; display: flex; align-items: center; justify-content: center; margin: 0; color: var(--muted-text); font-size: 13px; }
/* Both cards are the same three-row grid: name/model, counts/capacity, and an
   empty or bar-only third row. The left card's route colour is its border. */
.live-link { display: grid; grid-template-columns: minmax(0, 1fr) max-content max-content; grid-template-rows: 26px 18px 3px; column-gap: 4px; row-gap: 5px; align-content: center; padding: 0 12px; border-color: var(--route-color); overflow: hidden; }
.live-link-name { grid-column: 1; grid-row: 1; align-self: center; min-width: 0; margin: 0; font: 600 13px/1.3 var(--live-mono); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
/* Caps keep a long compact value from pushing the name out of the 210px card;
   the value ellipsizes and its title/aria keeps the full reading. */
.live-link [data-metric] { grid-row: 1; align-self: center; justify-self: start; max-width: 88px; font-size: 11px; line-height: 16px; }
.live-link [data-metric="tps"] { grid-column: 2; }.live-link [data-metric="hit"] { grid-column: 3; max-width: 44px; }
.live-link-counts { grid-column: 1; grid-row: 2; display: flex; align-items: center; gap: 4px; min-width: 0; font-size: 11px; line-height: 18px; color: var(--muted-text); white-space: nowrap; overflow: hidden; }
/* The counts text truncates in its own box. */
.live-link-count-value { display: flex; flex: 1 1 auto; align-items: center; gap: 2px; min-width: 0; overflow: hidden; }
.live-link-count-text { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-variant-numeric: tabular-nums; }
.live-link-count-main { color: var(--ink); font-weight: 600; font-variant-numeric: tabular-nums; }
.live-link-count-sep, .live-link-count-active, .live-link-count-requests, .live-link-count-total { color: var(--muted-text); font-variant-numeric: tabular-nums; }
/* The route-coloured play mark keeps the request count distinct from the answer metric. */
.live-link-count-request-icon { display: inline-block; flex: none; width: 11px; height: 11px; margin: 0 2px 0 3px; vertical-align: -2px; color: var(--route-color); }
.live-link-answer { grid-column: 2; grid-row: 2; align-self: center; justify-self: start; max-width: 64px; color: var(--ink); font-size: 10.5px; }
.live-link-requests { grid-column: 3; grid-row: 2; align-self: center; justify-self: start; display: inline-flex; align-items: center; min-width: 0; color: var(--muted-text); font-size: 11px; line-height: 18px; font-variant-numeric: tabular-nums; white-space: nowrap; }
/* Value-only badges: the label lives in the hover title and aria label. */
.live-badge { flex: none; padding: 0 7px; border-radius: 999px; background: var(--subtle); color: var(--ink); font-size: 11.5px; line-height: 18px; font-variant-numeric: tabular-nums; white-space: nowrap; }
.live-route { container-type: inline-size; display: grid; grid-template-columns: 20px minmax(0, 1fr) 88px minmax(48px, max-content); grid-template-rows: 26px 18px 3px; column-gap: 8px; row-gap: 5px; align-content: center; padding: 0 12px; font-size: 13px; overflow: hidden; }
.live-logo { grid-column: 1; grid-row: 1; align-self: center; width: 20px; height: 20px; }.live-logo.provider-initial { border-radius: 4px; font-size: 10px; }
/* Row 1 keeps the model pill and its request-status pill attached as one
   shrinkable group; the status keeps its own text and never reflows below. */
.live-model-line { grid-column: 2; grid-row: 1; align-self: center; justify-self: start; display: inline-flex; align-items: center; gap: 5px; max-width: 100%; min-width: 0; height: 26px; overflow: hidden; }
.live-model { flex: 0 1 auto; min-width: 0; max-width: 100%; display: inline-flex; align-items: center; gap: 5px; height: 26px; padding: 0 9px; border-radius: 7px; background: var(--subtle); font-size: 15px; font-weight: 600; overflow: hidden; }
.live-model-logo { flex: none; width: 16px; height: 16px; }.live-model-logo.provider-initial { border-radius: 3px; font-size: 10px; }
.live-model-name { flex: 0 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
/* Request-time values ride beside the model name; limits keep their row-2 pill. */
.live-capacity-status { display: inline-block; flex: none; min-width: 0; max-width: 100%; padding: 0 7px; border-radius: 999px; background: var(--subtle); color: var(--ink); font-size: 11px; line-height: 18px; font-variant-numeric: tabular-nums; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.live-metric { display: inline-flex; align-items: center; gap: 3px; min-width: 0; font-variant-numeric: tabular-nums; white-space: nowrap; }
.live-metric-icon { flex: none; width: 13px; height: 13px; color: var(--muted-text); }
.live-metric-value { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
/* Row 1's speed and hit, and row 2's answer and quota, share their left-aligned
   columns so each icon+value pair keeps one starting edge at any text length. */
.live-route [data-metric="tps"], .live-route [data-metric="hit"], .live-route [data-answer-metric="tps"], .live-route .live-quota-text { justify-self: stretch; justify-content: flex-start; text-align: left; }
.live-route [data-metric="tps"] { grid-column: 3; grid-row: 1; align-self: center; font-size: 11.5px; line-height: 18px; }
.live-route [data-metric="hit"] { grid-column: 4; grid-row: 1; align-self: center; font-size: 11.5px; line-height: 18px; }
.live-answer-badge { grid-column: 3; grid-row: 2; align-self: center; justify-self: stretch; display: inline-flex; align-items: center; justify-content: flex-start; gap: 3px; min-width: 0; color: var(--muted-text); font-size: 10.5px; white-space: nowrap; overflow: hidden; }
/* The 48px minimum only aligns short shares; longer text (月约…, 余 1234.5678) grows instead of truncating. */
.live-route .live-quota-text { grid-column: 4; grid-row: 2; align-self: center; justify-self: stretch; min-width: 0; color: var(--muted-text); font-size: 12px; line-height: 13px; font-variant-numeric: tabular-nums; text-align: left; white-space: nowrap; text-overflow: ellipsis; overflow: hidden; }
/* The reported quota text alone ends flush with the card's right padding. */
.live-route [data-metric="quota"] { text-align: right; }
.live-quota-text.warning { color: var(--warning); }.live-quota-text.danger { color: var(--danger); }
/* The bar alone owns the third row, from the model pill's left edge to the right padding. */
.live-quota-line { grid-column: 2 / -1; grid-row: 3; height: 3px; }
.live-quota-bar { display: block; width: 100%; height: 3px; border-radius: 2px; background: var(--subtle); overflow: hidden; }
.live-quota-bar > i { display: block; height: 100%; border-radius: 2px; background: var(--muted-text); }
.live-route.current .live-quota-bar > i { background: var(--ink); }.live-quota-bar.warning > i, .live-route.current .live-quota-bar.warning > i { background: var(--warning); }
.live-quota-bar.stale { opacity: .5; }
/* A used-up quota keeps only a light red track; no fill is drawn on it. */
.live-quota-bar.danger { background: var(--danger-surface); }.live-quota-bar.danger > i { display: none; }
/* Row 2's left slot is either the capacity summary or the problem, never both.
   Capacity fragments keep their original labels in per-fragment titles. */
.live-capacity, .live-route-status { grid-column: 2; grid-row: 2; align-self: center; justify-self: start; box-sizing: border-box; flex: 0 1 auto; min-width: 0; max-width: 100%; padding: 0 7px; border-radius: 999px; background: var(--subtle); color: var(--ink); font-size: 11px; line-height: 18px; font-variant-numeric: tabular-nums; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
/* Atomic icon+number fragments inside a nowrap ellipsis container: a narrow
   main column clips at the container edge instead of wrapping or reordering. */
.live-capacity { display: inline-block; }
.live-capacity-group { display: inline-flex; align-items: center; gap: 3px; max-width: 100%; vertical-align: middle; }
.live-capacity-group + .live-capacity-group { margin-left: 5px; padding-left: 5px; border-left: 1px solid var(--border); }
.live-capacity-part { display: inline-flex; flex: none; align-items: center; gap: 1px; max-width: 100%; vertical-align: middle; font-variant-numeric: tabular-nums; white-space: nowrap; }
.live-capacity-icon { flex: none; width: 13px; height: 13px; color: var(--muted-text); }
/* On narrow cards the queue takes priority over the clock and activity counts.
   The hidden values are still in the status and card titles/labels. */
@container (max-width: 380px) {
  .live-model-line { gap: 4px; }
  .live-model { padding: 0 6px; gap: 4px; }
  .live-model-name { min-width: 3ch; }
  .live-capacity-status { display: inline-flex; align-items: center; padding: 0 5px; }
  .live-capacity-status .live-capacity-group { margin-left: 0; padding-left: 0; border-left: 0; }
  .live-capacity-status [data-status-group="service"], .live-capacity-status [data-status-group="model"],
  .live-capacity-status:has([data-status-group="queue"]) [data-status-group="retry"],
  .live-capacity-status:not(:has([data-status-group="queue"], [data-status-group="retry"])):not(:has([data-status-group="request"])) { display: none; }
}
.live-route-status { color: var(--muted-text); }.live-route-status.bad { color: var(--danger); background: var(--danger-surface); }
.live-route.current { border-color: var(--ink); }
.live-route.problem { border-style: dashed; }
/* Fit tiers: hidden with display only, so textContent readers keep working.
   Row 1 gives up tok/s first, then the hit rate; the answer goes with tok/s.
   The hidden tok/s track collapses to 0 and the two gutters around it collapse
   too; main-cell margins recreate the two real gaps without moving any cell.
   From fit 2 the model alone explicitly spans the now-empty hit cell. */
.live-stage:is([data-fit="1"], [data-fit="2"], [data-fit="3"], [data-fit="4"], [data-fit="5"]) .live-route { grid-template-columns: 20px minmax(0, 1fr) 0 minmax(48px, max-content); column-gap: 0; }
.live-stage:is([data-fit="1"], [data-fit="2"], [data-fit="3"], [data-fit="4"], [data-fit="5"]) .live-route > .live-model-line,
.live-stage:is([data-fit="1"], [data-fit="2"], [data-fit="3"], [data-fit="4"], [data-fit="5"]) .live-route > .live-capacity,
.live-stage:is([data-fit="1"], [data-fit="2"], [data-fit="3"], [data-fit="4"], [data-fit="5"]) .live-route > .live-route-status { margin-left: 8px; margin-right: 8px; max-width: calc(100% - 16px); }
.live-stage:is([data-fit="1"], [data-fit="2"], [data-fit="3"], [data-fit="4"], [data-fit="5"]) .live-route > .live-quota-line { margin-left: 8px; }
.live-stage:is([data-fit="2"], [data-fit="3"], [data-fit="4"], [data-fit="5"]) .live-route > .live-model-line { grid-column: 2 / -1; }
.live-stage[data-fit="1"] .live-route [data-metric="tps"], .live-stage[data-fit="2"] .live-route [data-metric="tps"],
.live-stage[data-fit="3"] .live-route [data-metric="tps"], .live-stage[data-fit="4"] .live-route [data-metric="tps"],
.live-stage[data-fit="5"] .live-route [data-metric="tps"],
.live-stage[data-fit="1"] .live-route [data-answer-metric="tps"], .live-stage[data-fit="2"] .live-route [data-answer-metric="tps"],
.live-stage[data-fit="3"] .live-route [data-answer-metric="tps"], .live-stage[data-fit="4"] .live-route [data-answer-metric="tps"],
.live-stage[data-fit="5"] .live-route [data-answer-metric="tps"],
.live-stage[data-fit="2"] .live-route [data-metric="hit"], .live-stage[data-fit="3"] .live-route [data-metric="hit"],
.live-stage[data-fit="4"] .live-route [data-metric="hit"], .live-stage[data-fit="5"] .live-route [data-metric="hit"] { display: none; }
.live-edge { outline: none; }.live-edge path { fill: none; stroke-width: 1.5; stroke-linecap: round; pointer-events: stroke; }
.live-edge path.live-edge-halo { stroke: transparent; stroke-width: 11; }
.live-edge path { transition: opacity .15s; }.live-edge.idle path:not(.live-edge-halo) { opacity: .45; transition: opacity .6s; }.live-edge.leaving path { pointer-events: none; }
.live-edge:focus path:not(.live-edge-halo), .live-edge:hover path:not(.live-edge-halo) { opacity: 1; filter: drop-shadow(0 0 3px color-mix(in srgb, var(--ink) 35%, transparent)); }
.live-edge.flowing path:not(.live-edge-halo) { visibility: hidden; }
/* Moving dashes get their own layer so unmoving wires do not repaint every frame. */
.live-flows, .live-dots { position: absolute; inset: 0; overflow: visible; pointer-events: none; }.live-flows { will-change: transform; }
.live-flows path { fill: none; stroke-width: 1.5; stroke-linecap: round; stroke-dasharray: 3 5; animation: flow .7s linear infinite; }
.live-request { fill: var(--dot-color); }
.live-request[data-dot="held"] { animation: waiting 1.2s ease-in-out infinite; }
.live-request[data-dot="back"] { fill: var(--panel); stroke: var(--dot-color); stroke-width: 2.25; }
.live-request[data-dot="error"] { stroke: var(--danger); stroke-width: 2.25; }
.live-link.bump { animation: rttick .3s ease-out; }.live-route.shake { animation: rthit .45s; }.live-route.flash.shake { animation: arrival .7s ease-out, rthit .45s; }
.live-dot { display: inline-block; box-sizing: border-box; width: 9px; height: 9px; border: 1.5px solid var(--dot-color); background: var(--dot-color); border-radius: 50%; flex: none; }
.live-dot.busy { animation: breathe 1.2s ease-in-out infinite; }.live-dot.warm { opacity: .55; }.live-dot.cold, .live-dot.unknown { background: transparent; }.live-dot.unknown { border-style: dashed; }
.flash { animation: arrival .7s ease-out; }
.live-tooltip { position: absolute; transform: translate(-30%, calc(-100% - 8px)); z-index: 3; max-width: 320px; padding: 8px 10px; border: 1px solid var(--border); background: var(--panel); border-radius: 8px; box-shadow: var(--shadow-pop); pointer-events: none; font-size: 12px; }
/* Foot: the sentence replaces the legend; four numbers replace the old strip. */
.live-foot { display: flex; align-items: center; gap: 16px 28px; flex-wrap: wrap; margin-top: 20px; padding-top: 16px; border-top: 1px solid var(--subtle); }
.live-sentence { flex: 1 1 320px; margin: 0; font-size: 13px; line-height: 1.6; color: var(--ink); }
.live-nums { display: flex; gap: 26px; }
.live-nums > span { display: flex; flex-direction: column; align-items: center; font-size: 11.5px; color: var(--muted-text); white-space: nowrap; }
.live-nums b { font-size: 22px; line-height: 1.25; font-weight: 600; color: var(--ink); font-variant-numeric: tabular-nums; }
.live-latest { margin-top: 16px; padding-top: 14px; border-top: 1px solid var(--subtle); }
.live-latest h2 { margin: 0 0 8px; font-size: 13px; font-weight: 600; }
.live-latest ul { display: grid; gap: 6px; margin: 0; padding: 0; list-style: none; }
.live-latest li { display: flex; align-items: baseline; gap: 10px; font-size: 13px; line-height: 1.5; }
.live-latest li::before { content: ""; flex: none; width: 7px; height: 7px; border-radius: 50%; transform: translateY(-1px); background: var(--border); }
.live-latest li[data-step="决策"]::before { background: var(--ink); }
.live-latest li[data-step="结果"]::before { background: var(--success); }
.live-latest li.bad { color: var(--danger); }.live-latest li.bad::before { background: var(--danger); }
.live-latest .supporting { margin: 0; }
/* Sessions stay one click away; the drawer still opens from dots and rows. */
.live-sessions, .live-capacity-panel, .live-waiting { margin-top: 16px; padding: 0 20px; }
.live-sessions summary, .live-capacity-panel summary { display: flex; align-items: center; gap: 8px; padding: 14px 0; font-size: 13px; font-weight: 600; cursor: pointer; }
.live-sessions[open] summary, .live-capacity-panel[open] summary { border-bottom: 1px solid var(--subtle); }
.live-capacity-panel .table-scroll { margin: 8px 0 10px; }
.live-capacity-panel table { font-size: 12px; }.live-capacity-panel td { font-variant-numeric: tabular-nums; }
.live-capacity-note { margin: 0 0 14px; }
.live-trial { padding: 0 6px; border-radius: 999px; background: var(--subtle); color: var(--muted-text); font-size: 11px; font-weight: 500; }
.live-hold { padding: 0 6px; border-radius: 999px; background: var(--subtle); font-size: 11px; white-space: nowrap; }
.live-hold.strong { color: var(--ink); box-shadow: inset 0 0 0 1px var(--ink); }
.live-hold.weak { color: var(--muted-text); }
.live-hold.unknown { color: var(--warning); background: var(--warning-surface); }
.live-sessions .table-scroll, .live-sessions-empty { margin: 8px 0 16px; }
.live-waiting-head { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; padding: 14px 0 10px; }
.live-waiting-head h2 { margin: 0; font-size: 13px; font-weight: 600; }
.live-waiting-note { margin: 6px 0 12px; }
.live-waiting-table { margin: 8px 0 12px; font-size: 12px; }
.live-waiting-table td { font-variant-numeric: tabular-nums; vertical-align: top; }
.live-wait-chip { display: inline-block; margin: 0 6px 4px 0; padding: 0 6px; border-radius: 9px; background: var(--subtle); color: var(--ink); font-size: 11px; line-height: 18px; white-space: nowrap; }
.live-count-chip { padding: 0 7px; border-radius: 9px; background: var(--subtle); color: var(--muted-text); font-size: 11.5px; font-weight: 500; }
.live-sessions table { font-size: 12px; }
.live-session-id { padding: 2px 7px; border: 0; border-radius: 5px; background: var(--subtle); font: 12px var(--live-mono); cursor: pointer; }
.live-state { display: inline-flex; align-items: center; gap: 6px; white-space: nowrap; }
.live-session-inflight { margin-left: 6px; font-size: 11px; }
.live-sessions-missing { margin: 0 0 16px; }
.live-sessions-empty { padding: 18px; border-radius: 10px; background: var(--subtle); text-align: center; }
.live-drawer { position: fixed; z-index: 4; right: 16px; bottom: 16px; width: min(480px, calc(100vw - 32px)); max-height: 85vh; overflow: auto; box-sizing: border-box; background: var(--panel); border: 1px solid var(--border); border-radius: 14px; padding: 18px 20px; box-shadow: var(--shadow-dialog); }
.live-drawer-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 12px; }.live-drawer-head h2 { margin: 0; font: 600 15px var(--live-mono); }
.live-drawer dl { font-size: 12px; grid-template-columns: auto minmax(0, 1fr); gap: 8px 16px; }.live-drawer ol { padding-left: 18px; }.live-drawer li { font-size: 12px; margin: 12px 0; }
.reduced *, .reduced *::before { animation: none !important; transition: none !important; }
@keyframes flow { to { stroke-dashoffset: -8; } }@keyframes waiting { 50% { opacity: .45; } }@keyframes rttick { 40% { scale: 1.04; } }@keyframes rthit { 20% { translate: -5px; } 40% { translate: 4px; } 60% { translate: -2px; } 80% { translate: 1px; } }@keyframes breathe { 50% { transform: scale(1.3); } }@keyframes arrival { from { box-shadow: 0 0 0 4px color-mix(in srgb, var(--accent-ink) 25%, transparent); } to { box-shadow: none; } }
@keyframes pulse { 0% { box-shadow: 0 0 0 0 color-mix(in srgb, var(--success) 45%, transparent); } 100% { box-shadow: 0 0 0 7px transparent; } }
@media (max-width: 700px) { .live-flow { padding: 14px; } .live-sessions, .live-capacity-panel, .live-waiting { padding: 0 14px; } .live-nums { gap: 18px; } }
@media (prefers-reduced-motion: reduce) { *, *::before { animation: none !important; transition: none !important; } }
</style>
