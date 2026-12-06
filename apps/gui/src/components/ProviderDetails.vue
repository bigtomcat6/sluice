<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import type { ConfigDocument, ConfigProvider, ConfigProviderModel } from "../control/config-client";
import { PROTOCOL_META, reachableProviders } from "../control/config-client";
import { DECISION_PROTOCOL_CATALOG_NOTE, DECISION_PROTOCOL_PRIVACY_NOTE, decisionProtocolDescription, isDecisionProtocol } from "../models/decision-protocols";
import type { Snapshot } from "../control/api/schema";
import type { FetchLike } from "../control/api/client";
import type { ProviderQuotaModel } from "../composables/useProviderQuota";
import { credentialExplanation, credentialObservation, credentialText, localClock, sanitize } from "../control/display";
import type { HealthObservation } from "../control/routing-client";
import { readRuntimeImageRefusals } from "../control/image-refusals-client";
import { listCatalog } from "../control/model-catalog-client";
import { isFreeListPrice } from "../models/model-price";
import { CONTROL_URL } from "../transport/tauri-fetch";
import { useProviderHealth } from "../composables/useProviderHealth";
import { useProviderRefresh } from "../composables/useProviderRefresh";
import BrandLogo from "./BrandLogo.vue";
import DetailDialog from "./DetailDialog.vue";
import ProviderQuota from "./ProviderQuota.vue";
import ProviderModelCapabilitiesMenu from "./ProviderModelCapabilitiesMenu.vue";
import RefreshIcon from "./RefreshIcon.vue";
import StatusTag from "./StatusTag.vue";

const props = defineProps<{ provider: ConfigProvider; document: ConfigDocument; snapshot: Snapshot | null; connected: boolean; disabled: boolean; fetch?: FetchLike; quota: ProviderQuotaModel; opener?: HTMLElement | null }>();
const emit = defineEmits<{ edit: [id?: string, deleting?: boolean]; close: [] }>();

function serviceType(item: ConfigProvider) { return props.document.presets.find(p => p.id === item.preset)?.name || item.preset || "自定义服务"; }
function baseURL(item: ConfigProvider) { return item.preset === null ? item.base_url ?? "" : props.document.presets.find(p => p.id === item.preset)?.base_url ?? ""; }
function credentialSource(item: ConfigProvider) {
  if (item.auth.type === "api") return item.auth.has_key ? `••••${sanitize(item.auth.key_hint)}` : "未保存 key";
  if (item.auth.type === "opencode") return `OpenCode 引用 ${sanitize(item.auth.ref || "")}`;
  return `环境变量 ${sanitize(item.auth.env || "")}`;
}
const credentialState = computed(() => props.connected ? props.snapshot?.providers.find(p => p.id === props.provider.id)?.credential_state : undefined);
const credentialStatus = computed(() => props.connected ? credentialText(credentialState.value) : "凭据状态未知");
const credentialTone = computed<"success" | "danger" | "muted">(() => credentialState.value === "locally_available" ? "success" : credentialState.value === "unavailable" ? "danger" : "muted");
const credentialTitle = computed(() => props.connected ? `${credentialObservation(credentialState.value)} ${credentialExplanation}` : `凭据状态未知。${credentialExplanation}`);
const planID = computed(() => props.quota.report.value?.plan?.id ?? props.quota.visible.value?.plan?.id ?? null);
const hostLabel = computed(() => {
  const base = baseURL(props.provider);
  try { return new URL(base).host || sanitize(base) || "未知"; } catch { return sanitize(base) || "未知"; }
});
const connectionSummary = computed(() => `${hostLabel.value} · ${PROTOCOL_META[props.provider.protocol].label} · ${credentialSource(props.provider)}`);
const decisionDescription = computed(() => decisionProtocolDescription(props.provider.protocol));

const currentRouteIDs = computed(() => props.connected ? props.snapshot?.selections.filter(selection => selection.current === props.provider.id).map(selection => sanitize(selection.endpoint)) ?? [] : null);
const memberGroups = computed(() => props.document.groups.filter(group => reachableProviders(props.document, [{ group: group.id }]).includes(props.provider.id)));
// A compatible route needs the provider's local model to equal the route's
// public model. A provider whose instance binds a different wire model still
// exposes the same local key, exactly as the previous detail did.
const compatibleRoutes = computed(() => props.document.links.filter(link => props.provider.models.some(model => model.model === link.model)).map(link => link.id));

const healthIdentity = computed(() => ({ provider: props.provider.id, epoch: props.snapshot?.server_epoch ?? "", revision: props.snapshot?.config_revision ?? "", connected: !!props.connected && !!props.fetch && !!props.snapshot }));
const health = useProviderHealth(healthIdentity, props.fetch ?? (async () => { throw new Error("fetch_unavailable"); }), { auto: false });
const quotaRefreshAllowed = computed(() => !!props.connected && !(props.quota.openDesign.value && !props.quota.boundRevision.value));
// The explicit refresh posts a quota refresh too, and the quota owner drops that
// POST while its own passive GET is in flight. Waiting for that read keeps the
// button from refreshing only health and restarting the cooldown.
const quotaReading = computed(() => quotaRefreshAllowed.value && props.quota.loading.value);
const refreshEnabled = computed(() => !!props.connected && !!props.fetch && !!props.snapshot);
async function runRefresh() {
  // Explicit toolbar refresh is the only path that posts a quota refresh. The
  // passive list/detail read stays on the existing cadence; an unbound OpenDesign
  // account still refreshes health but never the quota.
  const pending: Promise<unknown>[] = [health.read()];
  if (quotaRefreshAllowed.value) pending.push(props.quota.refresh());
  await Promise.all(pending);
}
const refresh = useProviderRefresh({ provider: computed(() => props.provider.id), read: () => health.read(), run: runRefresh, enabled: () => refreshEnabled.value, blocked: () => quotaReading.value });
const refreshTitle = computed(() => refresh.remaining.value > 0 ? "10 秒内只能刷新一次" : quotaReading.value ? "额度正在读取，暂时无法刷新" : undefined);
onMounted(() => refresh.opened());

const snapshotCurrent = computed(() => !!props.snapshot && props.snapshot.config_revision === props.document.revision);
function currentSnapshotModel(model: ConfigProviderModel) {
  if (!snapshotCurrent.value || !props.snapshot) return undefined;
  return props.snapshot.providers.find(item => item.id === props.provider.id)?.models.find(item => item.id === model.model && item.upstream === (model.upstream || model.model));
}
function globalModel(model: string) { return props.document.models.find(item => item.id === model); }
function modelLimits(model: ConfigProviderModel) {
  const global = globalModel(model.model), spec = model.spec;
  return { context: spec?.context_limit ?? global?.context_limit, output: spec?.output_limit ?? global?.output_limit, ...(spec?.input_limit === undefined ? {} : { input: spec.input_limit }) };
}
function size(value: number | undefined) {
  if (value === undefined) return "未知";
  if (value >= 1_000_000) return `${Number((value / 1_000_000).toFixed(1))}M`;
  if (value >= 1_000) return `${Number((value / 1_000).toFixed(1))}K`;
  return String(value);
}
function observation(model: string): HealthObservation | undefined { return health.report.value?.observations.find(item => item.model === model); }
const healthSummary = computed(() => health.error.value ? "健康观察暂不可用" : props.connected ? "状态来自最近 15 分钟的真实请求" : "健康状态未知");
function healthTone(model: string) {
  const item = observation(model);
  if (!item || item.state === "unknown") return "unknown";
  return item.state === "healthy" ? "healthy" : "danger";
}
function healthText(model: string) {
  if (!props.connected) return "未知";
  if (health.error.value) return "未知";
  if (!health.report.value) return health.loading.value ? "读取中" : "尚未读取";
  const item = observation(model);
  if (!item || item.state === "unknown") return "15 分钟内没有请求";
  if (item.state === "healthy") return `正常${item.ttft_ms === null ? "" : ` · 首字 ${item.ttft_ms}ms`}`;
  if (item.state === "cooling") return `失败 ${item.errors}/${item.requests}${item.retry_at ? ` · 冷却到 ${localClock(item.retry_at).slice(0, 5)}` : " · 冷却中"}`;
  if (item.state === "auth_error") return `认证错误${item.errors ? ` · ${item.errors}/${item.requests}` : ""}`;
  return `失败 ${item.errors}/${item.requests}`;
}
const runtimeImageRefusals = ref(new Map<string, string>());
let refusalRequest: AbortController | undefined;
// A refusal is bound to provider + local model + upstream wire model. Rebinding
// the local model to a different wire target must not show the old instant.
function refusalKey(provider: string, model: string, upstream: string) { return `${provider}\u0000${model}\u0000${upstream}`; }
function runtimeRefusedAt(model: ConfigProviderModel) {
  return runtimeImageRefusals.value.get(refusalKey(props.provider.id, model.model, model.upstream || model.model)) ?? null;
}
async function loadRuntimeImageRefusals() {
  refusalRequest?.abort();
  runtimeImageRefusals.value = new Map();
  if (!props.connected || !props.fetch || !props.snapshot) return;
  const request = new AbortController();
  refusalRequest = request;
  try {
    const report = await readRuntimeImageRefusals({ baseUrl: CONTROL_URL, token: "rust-owned", fetch: props.fetch, signal: request.signal });
    if (request.signal.aborted) return;
    const next = new Map<string, string>();
    for (const row of report.refusals) next.set(refusalKey(row.provider, row.model, row.upstream_model), row.first_refused_at);
    runtimeImageRefusals.value = next;
  } catch {
    // An older Core has no endpoint and restart-unknown is the honest state.
    if (!request.signal.aborted) runtimeImageRefusals.value = new Map();
  }
}
watch(() => [props.connected, props.snapshot?.server_epoch, props.snapshot?.config_revision].join("/"), () => { void loadRuntimeImageRefusals(); }, { immediate: true });

// The Free badge reads the provider's local catalog cache once when the dialog
// opens. It never refreshes the catalog; reference listings and failed reads
// simply show no badge.
const freeModels = ref(new Set<string>());
let catalogRequest: AbortController | undefined;
const upstreamID = (model: ConfigProviderModel) => model.upstream || model.model;
function isFreeModel(model: ConfigProviderModel) { return freeModels.value.has(upstreamID(model)); }
async function loadFreeModels() {
  catalogRequest?.abort();
  freeModels.value = new Set();
  if (!props.connected || !props.fetch || !props.snapshot) return;
  if (isDecisionProtocol(props.provider.protocol)) return;
  const wanted = new Set(props.provider.models.map(upstreamID));
  if (!wanted.size) return;
  const request = new AbortController();
  catalogRequest = request;
  const found = new Set<string>(), matched = new Set<string>();
  try {
    let cursor: string | undefined;
    for (let page = 0; page < 5 && matched.size < wanted.size; page++) {
      const result = await listCatalog({ baseUrl: CONTROL_URL, token: "rust-owned", fetch: props.fetch, signal: request.signal }, props.provider.id, cursor, undefined, 100);
      if (request.signal.aborted) return;
      // A reference list carries no provider price, and an unloaded cache has
      // nothing to read; neither is an error.
      if (result.status === "not_loaded" || result.list_source !== "provider") return;
      for (const item of result.items) {
        if (!wanted.has(item.upstream_id)) continue;
        matched.add(item.upstream_id);
        if (isFreeListPrice(item.list_price)) found.add(item.upstream_id);
      }
      if (!result.next_cursor) break;
      cursor = result.next_cursor;
    }
    if (!request.signal.aborted) freeModels.value = found;
  } catch {
    if (!request.signal.aborted) freeModels.value = new Set();
  }
}
watch(() => [props.connected, props.snapshot?.server_epoch, props.snapshot?.config_revision, props.provider.id, props.provider.models.map(upstreamID).join("\u0000")].join("/"), () => { void loadFreeModels(); }, { immediate: true });
onBeforeUnmount(() => { refusalRequest?.abort(); catalogRequest?.abort(); });
</script>

<template>
  <div class="provider-details" data-provider-detail>
    <DetailDialog :open="true" :title="sanitize(provider.name || provider.id)" :opener="opener" close-label="关闭提供商详情" @close="emit('close')">
      <template #icon><span class="detail-header-logo"><BrandLogo type="service" :id="provider.id" :name="provider.name" :preset="provider.preset" :base-url="provider.base_url" /></span></template>
      <template #subtitle>
        <span>{{ sanitize(serviceType(provider)) }}</span>
        <span v-if="planID">· {{ sanitize(planID) }}</span>
        <span>·</span>
        <StatusTag :tone="credentialTone" :title="credentialTitle">{{ credentialStatus }}</StatusTag>
      </template>
      <template #actions>
        <button type="button" class="icon-button detail-action detail-refresh" data-detail-refresh :disabled="refresh.disabled.value" :title="refreshTitle" aria-label="刷新额度和健康" @click="refresh.refresh()"><RefreshIcon :spinning="refresh.busy.value" /><span v-if="refresh.remaining.value > 0" class="detail-refresh-seconds">{{ Math.ceil(refresh.remaining.value / 1000) }}s</span></button>
        <button type="button" class="text-button detail-action" :data-edit-provider="provider.id" :disabled="disabled" @click="emit('edit', provider.id)">编辑</button>
      </template>

      <div class="provider-detail-body">
        <ProviderQuota v-if="snapshot" :provider="provider.id" :revision="snapshot.config_revision" :epoch="snapshot.server_epoch" :connected="!!connected" :baseURL="baseURL(provider)" :model="quota" />

        <section class="detail-section model-section" aria-label="模型">
          <div class="detail-section-heading">
            <h3>模型 {{ provider.models.length }} 个</h3>
            <div class="detail-section-tools">
              <span class="detail-meta" :class="{ warning: health.error.value }" data-health-summary>{{ healthSummary }}</span>
              <button type="button" class="text-button" data-add-models :disabled="disabled" @click="emit('edit', provider.id)">＋ 添加模型</button>
            </div>
          </div>
          <ul v-if="provider.models.length" class="model-list">
            <li v-for="m in provider.models" :key="m.model" class="model-row">
              <div class="model-copy">
                <div class="model-name-line"><span class="health-dot" :class="`health-${healthTone(m.model)}`" aria-hidden="true"></span><span class="model-name">{{ sanitize(document.models.find(model => model.id === m.model)?.name || m.model) }}</span><StatusTag v-if="isFreeModel(m)" tone="muted" class="model-free" data-model-free title="models.dev 标价：输入 $0、输出 $0（每百万 token）">Free</StatusTag></div>
                <p class="model-meta"><code>{{ sanitize(m.model) }}</code><span v-if="(m.upstream || m.model) !== m.model"> → <code>{{ sanitize(m.upstream || '') }}</code></span><span> · {{ healthText(m.model) }}</span></p>
              </div>
              <div class="model-limits"><span>{{ size(modelLimits(m).context) }} 上下文</span><span>{{ size(modelLimits(m).output) }} 输出</span></div>
              <ProviderModelCapabilitiesMenu :document="document" :provider="provider.id" :model="m" :snapshot-model="currentSnapshotModel(m)" :limits="modelLimits(m)" :runtime-refused-at="runtimeRefusedAt(m)" />
            </li>
          </ul>
          <p v-else class="supporting">尚未配置模型</p>
          <p v-if="health.loading.value && !health.report.value" class="supporting" data-health-loading>正在读取健康观察…</p>
          <p v-if="health.report.value?.truncated" class="supporting" data-health-truncated>观察列表已截断</p>
        </section>

        <section class="detail-section usage-section" aria-label="使用">
          <div class="detail-section-heading"><h3>使用</h3></div>
          <div class="usage-grid">
            <div class="usage-group"><span class="usage-label">正在服务</span><div class="usage-values" data-provider-current-routes>
              <template v-if="currentRouteIDs === null">未知</template>
              <template v-else-if="currentRouteIDs.length"><span v-for="id in currentRouteIDs" :key="id" class="detail-chip">{{ id }}</span></template>
              <template v-else>暂无</template>
            </div></div>
            <div class="usage-group"><span class="usage-label">可用于路由</span><div class="usage-values" data-provider-references>
              <template v-if="compatibleRoutes.length"><span v-for="id in compatibleRoutes" :key="id" class="detail-chip">{{ sanitize(id) }}</span></template>
              <template v-else>暂无</template>
            </div></div>
            <div class="usage-group"><span class="usage-label">所属组</span><div class="usage-values" data-provider-groups>
              <template v-if="memberGroups.length"><span v-for="group in memberGroups" :key="group.id" class="detail-chip">{{ sanitize(group.name || group.id) }}</span></template>
              <template v-else>暂无</template>
            </div></div>
          </div>
        </section>

        <details class="detail-section detail-disclosure connection-section">
          <summary><span>连接</span><span class="detail-meta">{{ connectionSummary }}</span></summary>
          <div class="connection-body">
            <dl class="service-facts"><dt>服务地址</dt><dd class="service-endpoint">{{ sanitize(baseURL(provider)) || "未知" }}</dd><dt>协议</dt><dd data-provider-protocol>{{ PROTOCOL_META[provider.protocol].label }}（{{ provider.protocol }}）</dd><dt>推理凭据</dt><dd>{{ credentialSource(provider) }}</dd><dt>提供商 ID</dt><dd><code>{{ sanitize(provider.id) }}</code></dd><dt>缓存保留时间</dt><dd>{{ provider.cache_ttl_seconds }} 秒<template v-if="provider.protocol === 'system-one'">（System One 不提供 conversation continuation）</template><template v-else-if="decisionDescription">（该 decision 协议不提供 conversation continuation）</template></dd></dl>
            <details class="detail-subdisclosure"><summary>凭据状态说明</summary><p class="supporting">{{ credentialObservation(credentialState) }}。{{ credentialExplanation }}</p></details>
            <details v-if="provider.protocol === 'system-one'" class="detail-subdisclosure" data-system-one-detail><summary>System One 说明</summary><p class="supporting">原生 decision · 非流式 · 不与对话协议互转；目标路径 <code>{{ PROTOCOL_META[provider.protocol].path }}</code>。尚不支持 masking：隐私策略启用且该提供商不属于既有本地豁免时，请求会以 <code>privacy_blocked</code> 阻断；不会自动关闭策略。Session header 可选；不带 header 时每个请求使用独立身份，并占用共享 binding 配额（上限 10000、保留 14 天），不提供聊天 continuation；header 和 nonce 不是新的鉴权方式。模型目录不支持 System One，不会发起探测。</p></details>
            <details v-else-if="decisionDescription" class="detail-subdisclosure" data-decision-detail><summary>{{ PROTOCOL_META[provider.protocol].label }} 说明</summary><p class="supporting" data-decision-note>{{ decisionDescription }}</p><p class="supporting" data-decision-privacy>{{ DECISION_PROTOCOL_PRIVACY_NOTE }}</p><p class="supporting" data-decision-catalog>{{ DECISION_PROTOCOL_CATALOG_NOTE }}</p></details>
          </div>
        </details>
      </div>

      <template #footer><button type="button" class="text-button detail-delete" data-tone="danger" :data-delete-provider="provider.id" :disabled="disabled" @click="emit('edit', provider.id, true)">删除提供商…</button></template>
    </DetailDialog>
  </div>
</template>

<style scoped>
.provider-details { display: contents; }
.detail-header-logo { display: grid; place-items: center; }
.detail-header-logo .brand-logo { width: 28px; height: 28px; }
.provider-detail-body { padding: 0 26px; overflow-wrap: anywhere; }
.provider-detail-body :deep(.provider-quota) { border-top: 0; padding-top: 0; }
.detail-section { padding: 20px 0; border-top: 1px solid var(--border); }
.detail-section-heading { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 8px 16px; margin-bottom: 12px; }
.detail-section-heading h3 { margin: 0; font-size: 13px; font-weight: 500; }
.detail-section-tools { display: flex; flex-wrap: wrap; align-items: center; justify-content: flex-end; gap: 4px 12px; min-width: 0; }
.detail-refresh { display: inline-flex; align-items: center; gap: 4px; width: auto; height: 32px; min-width: 32px; padding: 0 6px; }
.detail-refresh-seconds { color: var(--muted-text); font-size: 11px; font-variant-numeric: tabular-nums; }
.model-free { flex: none; }
.detail-meta { color: var(--muted-text); font-size: 11px; }
.model-list { margin: 0; padding: 0; list-style: none; }
.model-row { display: grid; grid-template-columns: minmax(0, 1fr) 96px auto; align-items: center; gap: 10px 16px; padding: 10px 0; }
.model-row + .model-row { border-top: 1px solid var(--border); }
.model-copy { display: grid; gap: 3px; min-width: 0; }
.model-name-line { display: flex; align-items: center; gap: 7px; min-width: 0; }
.model-name { font-size: 14px; font-weight: 500; overflow-wrap: anywhere; }
.health-dot { flex: none; width: 7px; height: 7px; border-radius: 50%; background: var(--border-strong); }
.health-dot.health-healthy { background: var(--success); }
.health-dot.health-danger { background: var(--danger); }
.model-meta { margin: 0; color: var(--muted-text); font-size: 11px; line-height: 1.5; overflow-wrap: anywhere; }
.model-meta code { font-family: ui-monospace, "SF Mono", Menlo, monospace; font-size: 10.5px; }
.model-limits { display: grid; gap: 2px; color: var(--muted-text); font-size: 11px; font-variant-numeric: tabular-nums; text-align: right; }
.usage-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(150px, 1fr)); gap: 14px 18px; }
.usage-group { display: grid; gap: 6px; min-width: 0; }
.usage-label { color: var(--muted-text); font-size: 11px; }
.usage-values { display: flex; flex-wrap: wrap; align-items: center; gap: 4px; min-width: 0; font-size: 12px; }
.detail-chip { display: inline-block; padding: 1px 6px; border-radius: 4px; background: var(--subtle); font-size: 11px; overflow-wrap: anywhere; }
.detail-disclosure { font-size: 12px; }
.detail-disclosure > summary { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 6px 16px; cursor: pointer; }
.detail-disclosure > summary > span:first-child { font-size: 13px; font-weight: 500; color: var(--ink); }
.detail-disclosure[open] > summary { margin-bottom: 14px; }
.connection-body { display: grid; gap: 12px; }
.detail-subdisclosure { color: var(--muted-text); font-size: 11px; }
.detail-subdisclosure > summary { cursor: pointer; }
.detail-subdisclosure[open] > summary { margin-bottom: 8px; }
.detail-subdisclosure .supporting { color: var(--muted-text); line-height: 1.6; }
.warning { color: var(--warning); font-size: 11px; }
.supporting { color: var(--muted-text); font-size: 11px; line-height: 1.6; }
@media(max-width:560px) { .model-row { grid-template-columns: minmax(0, 1fr) auto; } .model-limits { grid-column: 1; grid-row: 2; text-align: left; grid-auto-flow: column; justify-content: start; gap: 8px; } .model-row > .capability-menu { grid-column: 2; grid-row: 1 / span 2; } }
@media(max-width:480px) { .provider-detail-body { padding: 0 18px; } }
:root[data-density=compact] .detail-section { padding-top: 15px; padding-bottom: 15px; }
@media(pointer:coarse) { .detail-action, .detail-delete, [data-add-models] { min-height: 44px; } }
</style>
