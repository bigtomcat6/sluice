<script setup lang="ts">
import { computed, ref, watch } from "vue";
import StatusTag from "./StatusTag.vue";
import SegmentedControl from "./SegmentedControl.vue";
import CheckRow from "./CheckRow.vue";
import type { Snapshot } from "../control/api/schema";
import {
  catalogDisabledReason,
  isManagedHash,
  isSelectableCatalog,
  type ManagedCatalog,
  type ManagedMethod,
  type ManagedTarget,
} from "../control/api/managed";
import type { ManagedNativeService } from "../transport/managed";
import { useManagedSelection } from "../composables/useManagedSelection";

const props = defineProps<{
  snapshot: Snapshot | null;
  connected: boolean;
  disabled: boolean;
  native: ManagedNativeService;
}>();

const managed = useManagedSelection({
  native: props.native,
  snapshot: () => props.snapshot,
  connected: () => props.connected,
});
const actionsBlocked = computed(() => props.disabled || managed.busy.value || managed.nativeUnavailable.value);

const pairInstance = ref("");
const pairLocation = ref("");
const targetMode = ref<"api" | "subscription">("api");
const apiEndpoint = ref("");
const apiProvider = ref("");
const subConnection = ref("");
const subModel = ref("");
const enableConfirm = ref(false);
const undoConfirm = ref(false);
const identifyConsent = ref(false);
const revokeArmed = ref(false);

const endpoints = computed(() => props.snapshot?.endpoints.filter((entry) => entry.models.includes(entry.model)) ?? []);
const apiEndpointConfig = computed(() => endpoints.value.find((entry) => entry.id === apiEndpoint.value) ?? null);
const providers = computed(() => {
  const endpoint = apiEndpointConfig.value;
  return endpoint ? endpoint.upstreams.filter((upstream) => upstream.model === endpoint.model).map((upstream) => upstream.provider) : [];
});
const configRevision = computed(() => props.snapshot?.config_revision ?? "");
const apiReady = computed(() => props.connected && !!managed.selectedScope.value && managed.selectedScope.value.status === "active" &&
  !!apiEndpoint.value && !!apiProvider.value && isManagedHash(configRevision.value));
const catalogEntries = computed(() => managed.selectedScope.value?.catalog ?? []);
const subEntry = computed(() => catalogEntries.value.find((entry) => entry.connection_ref === subConnection.value) ?? null);
const subModels = computed(() => subEntry.value?.models ?? []);
const subReady = computed(() => props.connected && !!subEntry.value && isSelectableCatalog(subEntry.value) && !!subModel.value);
const pendingLabel = computed(() => targetLabel(managed.selectedScope.value?.pending?.target ?? null));
const currentLabel = computed(() => targetLabel(managed.selectedScope.value?.current?.target ?? null));

watch(() => managed.selectedScope.value?.scope_id, () => {
  revokeArmed.value = false;
  enableConfirm.value = false;
  undoConfirm.value = false;
  subConnection.value = "";
  subModel.value = "";
});
watch(endpoints, (values) => {
  if (!values.some((entry) => entry.id === apiEndpoint.value)) apiEndpoint.value = values[0]?.id ?? "";
}, { immediate: true });
watch(providers, (values) => {
  if (!values.includes(apiProvider.value)) apiProvider.value = values[0] ?? "";
}, { immediate: true });
watch(subModels, (values) => {
  if (!values.some((model) => model.id === subModel.value)) subModel.value = values[0]?.id ?? "";
}, { immediate: true });
watch(() => managed.preview.value, () => { enableConfirm.value = false; });
watch(() => managed.undoPreview.value, () => { undoConfirm.value = false; });
watch(() => props.connected, (connected) => { if (connected) void managed.refresh(); });

const modeOptions = [
  { value: "api", label: "API 目标", attrs: { "data-managed-mode-api": "" } },
  { value: "subscription", label: "订阅账号", attrs: { "data-managed-mode-subscription": "" } },
];
function setMode(value: string) { if (value === "api" || value === "subscription") targetMode.value = value; }
// An entry without a connection_ref can't be chosen; its own value keeps it
// from matching the empty selection and from sharing a key with another.
function catalogValue(entry: ManagedCatalog, index: number): string {
  return entry.connection_ref || `missing-ref-${index}`;
}
const catalogOptions = computed(() => catalogEntries.value.map((entry, index) => ({
  value: catalogValue(entry, index),
  label: entry.label || short(entry.connection_ref),
  disabled: !isSelectableCatalog(entry),
  attrs: { "data-managed-catalog": entry.connection_ref },
})));

function short(value: string, max = 12): string {
  return value.length > max ? `${value.slice(0, max)}…` : value;
}

function methodLabel(method: ManagedMethod): string {
  switch (method) {
    case "chatgpt-token-sharing": return "token sharing";
    case "chatgpt-browser": return "browser";
    case "chatgpt-headless": return "headless";
    default: return "未识别";
  }
}

function statusLabel(status: ManagedCatalog["status"]): string {
  switch (status) {
    case "available": return "可用";
    case "needs_auth": return "需要认证";
    case "unavailable": return "不可用";
    default: return "未知";
  }
}

function targetLabel(target: ManagedTarget | null): string {
  if (!target) return "";
  if (target.kind === "api") return `API ${target.endpoint} / ${target.provider} / ${target.model}`;
  const entry = catalogEntries.value.find((candidate) => candidate.connection_ref === target.connection_ref);
  return `订阅 ${entry?.label || short(target.connection_ref)} / ${target.model}`;
}

function disabledReason(entry: ManagedCatalog): string {
  return catalogDisabledReason(entry);
}

async function pair(): Promise<void> {
  const ok = await managed.pair({
    instance_id: pairInstance.value,
    location: pairLocation.value,
  });
  if (ok) {
    pairInstance.value = "";
    pairLocation.value = "";
  }
}

async function submitTarget(): Promise<void> {
  const scope = managed.selectedScope.value;
  if (!scope) return;
  if (targetMode.value === "api") {
    const endpoint = apiEndpointConfig.value;
    if (!endpoint || !apiProvider.value || !isManagedHash(configRevision.value)) return;
    await managed.selectTarget(scope, {
      kind: "api",
      endpoint: endpoint.id,
      provider: apiProvider.value,
      model: endpoint.model,
      config_revision: configRevision.value,
    });
    return;
  }
  const entry = subEntry.value;
  if (!entry || !subModel.value || !isSelectableCatalog(entry)) return;
  await managed.selectTarget(scope, {
    kind: "subscription",
    connection_ref: entry.connection_ref,
    model: subModel.value,
  });
}

async function revoke(): Promise<void> {
  const scope = managed.selectedScope.value;
  if (!scope) return;
  if (!revokeArmed.value) {
    revokeArmed.value = true;
    return;
  }
  revokeArmed.value = false;
  await managed.revoke(scope);
}

async function refreshManaged(): Promise<void> {
  revokeArmed.value = false;
  await managed.refresh();
}

async function identify(): Promise<void> {
  const ok = await managed.identifyAccounts(managed.identifySelection.value, identifyConsent.value);
  if (ok) identifyConsent.value = false;
}

async function enableConfig(): Promise<void> {
  const ok = await managed.enableConfig(enableConfirm.value);
  if (ok) enableConfirm.value = false;
}

async function undoConfig(): Promise<void> {
  const ok = await managed.undoConfig(undoConfirm.value);
  if (ok) undoConfirm.value = false;
}

function toggleRef(ref: string, selected: boolean): void {
  managed.toggleIdentify(ref, selected);
  identifyConsent.value = false;
}
</script>

<template>
 <article class="card managed-panel" data-managed-panel>
  <div class="section-heading">
   <div>
    <h2>OpenCode managed 切换（手动试用）</h2>
    <p>独立于旧 strict 试验；只经原生 managed 固定命令读写，不使用网页直连 Core 或旧裸 hook。</p>
   </div>
   <StatusTag :class="{ good: managed.scopes.value.length > 0 }">{{ managed.scopes.value.length ? '已配对' : '未配对' }}</StatusTag>
  </div>
  <p class="supporting" data-managed-capabilities>首版能力：无 allocation 路径、无自动重试。Core 返回 <code>managed_allocation_unsupported</code> 时会准确说明，不会删除 allocation 路径或自动换 provider。配对能力文件只由原生私有保存，不进入网页、URL 或日志。</p>
  <p class="supporting" data-managed-host-pin>兼容门为暂定 tested pin：只接受宿主版本恰好为 OpenCode 2.4.2；缺失或其他版本会在读取能力文件前拒绝。官方二进制/GUI 实机冒烟尚未作为本候选验收。</p>
  <p v-if="managed.error.value" role="status" class="inline-notice" data-managed-error>{{ managed.error.value }}</p>
  <p v-if="managed.notice.value" role="status" class="inline-notice" data-managed-notice>{{ managed.notice.value }}</p>
  <p v-if="managed.nativeUnavailable.value" class="warning" data-managed-native-unavailable>原生 managed 接口未接或不可用；配对、选择、preview/enable/identify 已禁用，不会回退旧 strict 或伪造成功。</p>

  <section class="managed-section">
   <h3>原生状态</h3>
   <p v-if="managed.nativeStatus.value?.configured && !managed.nativeStatus.value.bridge_ready && managed.nativeStatus.value.unsupported" class="warning" data-managed-unsupported role="status">上次设置尝试：{{ managed.nativeStatus.value.unsupported.message }} <code>{{ managed.nativeStatus.value.unsupported.code }}</code></p>
   <p v-if="!managed.nativeStatus.value" class="supporting" data-managed-status-unavailable>尚未取得原生状态；不会默认启用任何写配置操作。</p>
   <dl v-else class="managed-facts">
    <dt>配置目标</dt><dd><code data-managed-target-path>{{ managed.nativeStatus.value.target.path }}</code></dd>
    <dt>手动试用</dt><dd data-managed-trial>{{ managed.nativeStatus.value.configured ? '已写入所选配置（未激活、未安装）' : '关闭（默认）' }}</dd>
    <dt>原生桥</dt><dd>{{ managed.nativeStatus.value.bridge_ready ? '就绪' : '未就绪' }}；账号目录 {{ managed.nativeStatus.value.accounts_available ? '可用' : '不可用' }}；身份识别 {{ managed.nativeStatus.value.identify_supported ? '可用' : '不可用' }}</dd>
    <dt>配对</dt><dd>{{ managed.nativeStatus.value.paired ? '已配对' : '未配对' }}<template v-if="managed.nativeStatus.value.paired && managed.nativeStatus.value.instance_label"> · {{ managed.nativeStatus.value.instance_label }} — {{ managed.nativeStatus.value.location }}</template></dd>
    <dt>模型引用</dt><dd><code>{{ managed.nativeStatus.value.model }}</code></dd>
   </dl>
  </section>

  <section class="managed-section">
   <h3>配对 scope</h3>
   <form class="managed-form" @submit.prevent="pair">
    <label>OpenCode 实例<input v-model="pairInstance" data-managed-instance placeholder="例如 opencode-local" :disabled="actionsBlocked" /></label>
    <label>Location<input v-model="pairLocation" data-managed-location placeholder="/workspace/project" :disabled="actionsBlocked" /></label>
    <button class="primary-action" data-managed-pair type="submit" :disabled="actionsBlocked || !connected || !pairInstance.trim() || !pairLocation.trim()">配对</button>
   </form>
   <p class="supporting">配对 epoch 由原生生成并保存在私有配对状态中，不需要先安装或加载插件；配对成功后再预览并写入所选 OpenCode 配置。</p>
  </section>

  <section v-if="managed.scopes.value.length" class="managed-section">
   <label v-if="managed.scopes.value.length > 1">配对 scope<select data-managed-scope :value="managed.selectedScope.value?.scope_id" :disabled="actionsBlocked" @change="managed.selectScope(($event.target as HTMLSelectElement).value)"><option v-for="entry in managed.scopes.value" :key="entry.scope_id" :value="entry.scope_id">{{ entry.instance_id }} — {{ entry.location }}（{{ entry.status }}）</option></select></label>
   <template v-if="managed.selectedScope.value">
    <div class="managed-scope-head">
     <p><strong>{{ managed.selectedScope.value.instance_id }}</strong> — <code>{{ managed.selectedScope.value.location }}</code></p>
     <StatusTag :class="{ good: managed.selectedScope.value.status === 'active' }" :tone="managed.selectedScope.value.status === 'active' ? 'neutral' : 'danger'">{{ managed.selectedScope.value.status === 'active' ? '活动' : managed.selectedScope.value.status === 'expired' ? '已过期' : '已撤销' }}</StatusTag>
    </div>
    <p class="supporting">scope <code>{{ short(managed.selectedScope.value.scope_id) }}</code> · epoch {{ managed.selectedScope.value.epoch }} · selection revision {{ managed.selectedScope.value.selection_revision }} · catalog revision {{ managed.selectedScope.value.catalog_revision ?? '未发布' }}</p>
    <p v-if="managed.selectedScope.value.status !== 'active'" class="warning" data-managed-scope-inactive>该配对已{{ managed.selectedScope.value.status === 'expired' ? '过期' : '撤销' }}；不会乐观继续选择或执行，请重新配对。</p>
    <div class="managed-binding-grid">
     <div class="managed-binding"><h4>下一轮选择（待生效）</h4><p data-managed-pending>{{ pendingLabel || '尚未设置下一轮' }}</p><p class="supporting">只写下一轮；不会立即替换当前绑定。</p></div>
     <div class="managed-binding"><h4>当前绑定（本轮已冻结）</h4><p data-managed-current>{{ currentLabel || '本轮还没有冻结绑定' }}</p><p class="supporting">排队不 freeze；只有实际 claim 才 freeze。工具续跑的当前绑定不会因这里的设置而改变。</p></div>
    </div>
    <p v-if="managed.selectedScope.value.current" class="supporting">binding <code>{{ short(managed.selectedScope.value.current.binding_id) }}</code> · claimed {{ managed.selectedScope.value.current.claimed_at }} · expires {{ managed.selectedScope.value.current.expires_at }}</p>
    <p v-if="managed.pairExpiry.value" class="supporting">本次配对有效期至 {{ managed.pairExpiry.value }}；能力文件路径与内容只留在原生私有目录。</p>

    <div v-if="managed.selectedScope.value.status === 'active'" class="managed-target">
     <h4>设置下一轮</h4>
     <SegmentedControl class="managed-choice" label="下一轮目标类型" :model-value="targetMode" :options="modeOptions" :disabled="actionsBlocked" @update:model-value="setMode" />
     <div v-if="targetMode === 'api'" class="managed-form">
      <label>路由<select v-model="apiEndpoint" data-managed-api-endpoint :disabled="actionsBlocked"><option v-for="entry in endpoints" :key="entry.id" :value="entry.id">{{ entry.id }}</option></select></label>
      <label>API 账号<select v-model="apiProvider" data-managed-api-provider :disabled="actionsBlocked || !apiEndpointConfig"><option v-for="provider in providers" :key="provider" :value="provider">{{ provider }}</option></select></label>
      <button data-managed-select-api :disabled="actionsBlocked || !apiReady" @click="submitTarget">设为下一轮 API 目标</button>
     </div>
     <p v-if="targetMode === 'api'" class="supporting">模型 {{ apiEndpointConfig?.model ?? '未选择' }} · 配置 revision <code>{{ configRevision ? short(configRevision, 16) : '不可用' }}</code>。API 目标只接受 Core 的 64 位十六进制 config revision，不把 decimal managed generation 当作摘要。</p>
     <div v-else class="managed-subscription">
      <p v-if="!catalogEntries.length" class="supporting" data-managed-catalog-empty>Core 尚未发布账号目录；不会自动 resolve 或猜测账号。</p>
      <SegmentedControl v-if="catalogEntries.length" class="managed-choice" label="下一轮订阅账号" :model-value="subConnection" :options="catalogOptions" :disabled="actionsBlocked" @update:model-value="v => subConnection = v" />
      <p v-for="(entry, index) in catalogEntries" :key="catalogValue(entry, index)" class="supporting managed-account">{{ entry.label || short(entry.connection_ref) }}：method {{ methodLabel(entry.method) }} · status {{ statusLabel(entry.status) }}<template v-if="disabledReason(entry)"> · {{ disabledReason(entry) }}</template></p>
      <label v-if="subEntry">模型<select v-model="subModel" data-managed-subscription-model :disabled="actionsBlocked"><option v-for="model in subModels" :key="model.id" :value="model.id">{{ model.label || model.id }}</option></select></label>
      <button data-managed-select-subscription :disabled="actionsBlocked || !subReady" @click="submitTarget">设为下一轮订阅目标</button>
     </div>
     <p class="supporting">只影响下一次新的 OpenCode 轮次；如果本轮已有冻结绑定，本次更改不会把进行中的工具续轮切到新目标。</p>
    </div>

    <div class="action-row">
     <button data-managed-revoke :disabled="actionsBlocked" @click="revoke">{{ revokeArmed ? '确认撤销配对' : '撤销配对' }}</button>
     <button data-managed-refresh :disabled="disabled || managed.busy.value" @click="refreshManaged">刷新 managed 状态</button>
    </div>
    <p v-if="revokeArmed" class="warning" data-managed-revoke-confirm>再次点击确认撤销配对；当前绑定和许可会随 Core 撤销，不能恢复。</p>
   </template>
  </section>

  <section class="managed-section">
   <h3>原生账号目录与显式识别</h3>
   <p class="supporting">只列出账号，不 resolve。识别只针对勾选的具体 connection_ref，且必须确认“可能刷新这些账号的认证”；不会自动全量刷新。</p>
   <div class="action-row"><button data-managed-accounts-list :disabled="actionsBlocked || !managed.canListAccounts.value" @click="managed.loadAccounts()">读取账号目录</button></div>
   <div v-if="managed.accounts.value.length" class="managed-accounts">
    <CheckRow v-for="account in managed.accounts.value" :key="account.connection_ref" :data-managed-account="account.connection_ref"
     :model-value="managed.identifySelection.value.includes(account.connection_ref)" :disabled="actionsBlocked || !managed.canIdentify.value"
     :title="`${account.label || short(account.connection_ref)} · ${methodLabel(account.method)} · ${statusLabel(account.status)}`"
     @update:model-value="v => toggleRef(account.connection_ref, v)" />
    <CheckRow v-model="identifyConsent" data-managed-identify-consent :disabled="actionsBlocked || !managed.canIdentify.value" title="我理解：识别可能刷新这些账号的认证，只影响上面勾选的账号。" />
    <button data-managed-identify :disabled="actionsBlocked || !managed.canIdentify.value || !managed.identifySelection.value.length || !identifyConsent" @click="identify">识别所选账号</button>
   </div>
   <p v-else class="supporting">{{ managed.accountsLoaded.value ? '原生账号目录为空；不会自动识别。' : '尚未读取原生账号目录，或原生桥不可用；不会自动识别。' }}</p>
  </section>

  <section class="managed-section">
   <h3>手动试用配置</h3>
   <p class="supporting">默认关闭。preview 只显示目标路径和变更行；不会带 capability、凭据、原生 id 或原始 metadata。启用只写所选 OpenCode 配置文件，不自动激活、不安装、不写当前 Core 配置。</p>
   <div class="action-row"><button data-managed-preview :disabled="actionsBlocked || !managed.canPreview.value" @click="managed.previewConfig()">预览配置</button></div>
   <div v-if="managed.preview.value" class="managed-preview" data-managed-preview-result>
    <p>目标：<code>{{ managed.preview.value.path }}</code></p>
    <pre>{{ managed.preview.value.lines.join('\n') }}</pre>
    <CheckRow v-model="enableConfirm" data-managed-enable-confirm :disabled="actionsBlocked" title="我已核对以上变更，确认启用手动试用。" />
    <button class="primary-action" data-managed-enable :disabled="actionsBlocked || !enableConfirm" @click="enableConfig">确认启用</button>
   </div>
   <div v-if="managed.enabled.value" class="managed-preview" data-managed-enabled>
    <p>已写入：<code>{{ managed.enabled.value.path }}</code> · undo <code>{{ short(managed.enabled.value.undo_id) }}</code></p>
    <p class="supporting">文件已写入不等于 OpenCode 已加载或激活。</p>
    <div class="action-row"><button data-managed-undo-preview :disabled="actionsBlocked || !managed.canUndo.value" @click="managed.undoPreviewConfig()">预览撤销</button></div>
   </div>
   <p v-else-if="managed.nativeStatus.value?.configured" class="supporting" data-managed-undo-unavailable>已写入手动试用；撤销入口需要本次启用返回的 undo id。重新加载后不会伪造撤销，请使用原生恢复流程核对。</p>
   <div v-if="managed.undoPreview.value" class="managed-preview" data-managed-undo-preview-result>
    <p>撤销目标：<code>{{ managed.undoPreview.value.path }}</code></p>
    <pre>{{ managed.undoPreview.value.lines.join('\n') }}</pre>
    <CheckRow v-model="undoConfirm" data-managed-undo-confirm :disabled="actionsBlocked" title="我已核对，确认撤销本次写入。" />
    <button data-managed-undo :disabled="actionsBlocked || !undoConfirm" @click="undoConfig">确认撤销</button>
   </div>
  </section>
 </article>
</template>

<style scoped>
.managed-panel { display: grid; gap: 14px; min-width: 0; }
.managed-section { display: grid; gap: 10px; min-width: 0; border-top: 1px solid var(--border); padding-top: 14px; }
.managed-section h3, .managed-target h4 { margin: 0; font-size: 14px; }
.managed-scope-head { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 8px 14px; min-width: 0; }
.managed-scope-head p { margin: 0; min-width: 0; overflow-wrap: anywhere; }
.managed-form { display: flex; flex-wrap: wrap; gap: 8px 14px; align-items: end; }
.managed-form label { display: grid; gap: 4px; min-width: 0; }
.managed-form input, .managed-form select { min-width: 180px; max-width: 100%; }
.managed-facts { margin: 0; }
.managed-binding-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 12px; }
.managed-binding { min-width: 0; padding: 10px 12px; border: 1px solid var(--border); border-radius: 6px; }
.managed-binding h4 { margin: 0 0 6px; font-size: 13px; }
.managed-binding p { margin: 0 0 6px; overflow-wrap: anywhere; }
.managed-target { display: grid; gap: 10px; min-width: 0; }
.managed-choice { justify-self: start; }
.managed-subscription { display: grid; gap: 8px; min-width: 0; }
.managed-account { min-width: 0; margin: 0; }
.managed-preview { display: grid; gap: 8px; min-width: 0; }
.managed-preview pre { margin: 0; max-height: 240px; overflow: auto; padding: 10px; background: var(--subtle); border-radius: 6px; font-size: 12px; }
.managed-panel code { overflow-wrap: anywhere; }
@media (max-width: 700px) {
 .managed-binding-grid { grid-template-columns: 1fr; }
 .managed-form input, .managed-form select { min-width: 0; width: 100%; }
}
</style>
