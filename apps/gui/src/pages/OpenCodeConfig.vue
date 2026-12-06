<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, watch } from "vue";
import StatusTag from "../components/StatusTag.vue";
import { displayPath, localDateTime, sanitize } from "../control/display";
import type { OpenCodeConfigController } from "../composables/useOpenCodeConfig";
import type { OpenCodeQuotaController } from "../composables/useOpenCodeQuota";
import type { useServices } from "../composables/useServices";
import type { ModelEdit, ModelField, ModelProjection, RouteProtocol } from "../transport/opencode-config";
import type { QuotaAgent } from "../transport/opencode-quota";

const props = defineProps<{
  editor: OpenCodeConfigController;
  quota: OpenCodeQuotaController;
  services: ReturnType<typeof useServices>;
}>();

onMounted(() => props.editor.setActive(true));
onUnmounted(() => props.editor.setActive(false));

const targetBlocked = computed(() => props.services.targetSelectBlocked.value || props.editor.busy.value);
const fields = computed(() => props.editor.projection.value?.fields ?? []);
const projection = computed(() => props.editor.projection.value);
const routeProtocols = computed(() => projection.value?.route_protocols ?? []);
const missing = computed(() => props.services.editorTarget.value?.missing === true);
const sessionWarning = "写入只对新开的会话和新的子 Agent 调用生效";
const extraWarnings = computed(() =>
  (projection.value?.warnings ?? []).filter(warning => warning !== sessionWarning));

function keyOf(field: ModelField): string {
  return field.kind === "agent" ? `agent:${field.agent_id}` : field.kind;
}

function editFor(field: ModelField): ModelEdit | undefined {
  const key = keyOf(field);
  return props.editor.edits.value.find(edit => keyOf(edit.field) === key);
}

function valueFor(field: ModelField): string | null {
  const edit = editFor(field);
  if (edit) return edit.value;
  return fields.value.find(item => keyOf(item.field) === keyOf(field))?.value ?? null;
}

function hasEdit(field: ModelField): boolean {
  return editFor(field) !== undefined;
}

function labelFor(field: ModelField, scope: ModelProjection["scope"]): string {
  if (field.kind === "root") return "根级默认模型";
  if (field.kind === "small_model") return "根级小模型";
  if (scope === "subagent") return `子 Agent：${field.agent_id}`;
  if (scope === "all") return `主 / 子 Agent：${field.agent_id}`;
  if (scope === "primary") return `主 Agent：${field.agent_id}`;
  return `Agent：${field.agent_id}`;
}

function scopeText(scope: ModelProjection["scope"]): string | null {
  if (scope === "subagent") return "子 Agent";
  if (scope === "all") return "主 Agent / 子 Agent";
  if (scope === "primary") return "主 Agent";
  return null;
}

function currentText(field: ModelProjection): string {
  if (field.value !== null) return field.value;
  if (field.inherited) return "继承根级";
  if (field.editable) return "未设置";
  return "原值未知（只读）";
}

function limitText(value: number | null): string {
  if (value === null) return "未声明";
  return value % 1000 === 0 ? `${value / 1000}k` : String(value);
}

function isFirstAgent(field: ModelField): boolean {
  if (field.kind !== "agent") return false;
  return fields.value.findIndex(item => item.field.kind === "agent") === fields.value.findIndex(item => keyOf(item.field) === keyOf(field));
}

const ROUTER_PREFIXES = ["sluice/", "model-router/", "local-router/"] as const;

function routerPrefix(value: string): string | null {
  return ROUTER_PREFIXES.find(prefix => value.startsWith(prefix)) ?? null;
}

function routerRefKey(value: string): string | null {
  const prefix = routerPrefix(value);
  if (!prefix) return null;
  return value.split("#", 1)[0];
}

function routerValue(field: ModelField): string {
  const value = valueFor(field);
  return value && routerPrefix(value) ? value : "";
}

function opencodeValue(field: ModelField): string {
  const value = valueFor(field);
  return value && !routerPrefix(value) ? value : "";
}

function opencodeOptions(field: ModelField): string[] {
  const options = new Set(projection.value?.opencode_models ?? []);
  const current = valueFor(field);
  if (current && !routerPrefix(current)) options.add(current);
  return [...options].sort((left, right) => left.localeCompare(right));
}

interface RouterOption {
  value: string;
  declared: boolean;
  enabled: boolean;
}

function routerProvider(value: string): string | null {
  const prefix = routerPrefix(value);
  return prefix ? prefix.slice(0, -1) : null;
}

function routerEnabled(value: string): boolean {
  const provider = routerProvider(value);
  return provider !== null && !(projection.value?.router_disabled ?? []).includes(provider);
}

function routerOptions(field: ModelField): RouterOption[] {
  const declared = projection.value?.router_declared ?? [];
  const options = new Map<string, RouterOption>();
  for (const value of projection.value?.router_models ?? []) {
    options.set(value, {
      value,
      declared: routerDeclared(declared, value),
      enabled: true,
    });
  }
  const current = valueFor(field);
  if (current && routerPrefix(current)) {
    options.set(current, {
      value: current,
      declared: routerDeclared(declared, current),
      enabled: routerEnabled(current),
    });
  }
  return [...options.values()].sort((left, right) => left.value.localeCompare(right.value));
}

function routerDeclared(declared: readonly string[], value: string): boolean {
  const key = routerRefKey(value);
  return declared.includes(value)
    || (key !== null && declared.some(item => routerRefKey(item) === key));
}

function routerWillDeclare(field: ModelField): boolean {
  const current = editFor(field)?.value ?? null;
  return props.services.connected.value
    && current !== null
    && routerPrefix(current) !== null
    && routerEnabled(current)
    && !routerDeclared(projection.value?.router_declared ?? [], current);
}

function currentUndeclaredRouter(field: ModelField): boolean {
  const current = valueFor(field);
  return current !== null
    && routerPrefix(current) !== null
    && routerEnabled(current)
    && !routerDeclared(projection.value?.router_declared ?? [], current);
}

function currentDisabledRouter(field: ModelField): boolean {
  const current = valueFor(field);
  return current !== null && routerPrefix(current) !== null && !routerEnabled(current);
}

function stageOpenCode(field: ModelField, event: Event): void {
  const raw = (event.target as HTMLInputElement).value.trim();
  if (!raw) {
    props.editor.clearField(field);
    return;
  }
  const value = raw.includes("/") ? raw : `openai/${raw}`;
  props.editor.stage(field, value);
}

function stageRouter(field: ModelField, event: Event): void {
  const value = (event.target as HTMLSelectElement).value;
  if (value) props.editor.stage(field, value);
  else props.editor.clearField(field);
}

function protocolValue(route: string): RouteProtocol | null {
  const edit = props.editor.protocolEdits.value.find(item => item.route === route);
  if (edit) return edit.protocol;
  return routeProtocols.value.find(item => item.route === route)?.protocol ?? null;
}

function protocolLabel(value: RouteProtocol | null): string {
  if (value === "chat") return "Chat";
  if (value === "responses") return "Responses";
  return "未知";
}

function stageProtocol(route: string, event: Event): void {
  const value = (event.target as HTMLSelectElement).value;
  if (value === "chat" || value === "responses") props.editor.stageProtocol(route, value);
}

function protocolChanged(route: string): boolean {
  return props.editor.protocolEdits.value.some(item => item.route === route);
}

const autoFallbacks = reactive<Record<string, string>>({});
watch(() => props.services.editorTarget.value?.path, () => {
  for (const key of Object.keys(autoFallbacks)) delete autoFallbacks[key];
});

function autoRow(field: ModelField): QuotaAgent | null {
  if (field.kind !== "agent") return null;
  const projection = props.editor.projection.value;
  const quota = props.quota.state.value;
  if (!projection || !quota || quota.target.path !== projection.target.path) return null;
  return props.quota.agent(field.agent_id);
}

function savedValue(field: ModelField): string | null {
  return fields.value.find(item => keyOf(item.field) === keyOf(field))?.value ?? null;
}

function autoFallback(field: ModelField): string {
  if (field.kind !== "agent") return "";
  const saved = autoFallbacks[field.agent_id];
  if (saved !== undefined) return saved;
  const row = autoRow(field);
  if (row?.fallback_model) return row.fallback_model;
  if (row?.last_subscription) return row.last_subscription;
  // Preserve the pre-switch subscription default even after the user selected
  // a Router route in the draft above.
  for (const value of [valueFor(field), savedValue(field)]) {
    if (value && routerPrefix(value) === null) return value;
  }
  return "";
}

function setAutoFallback(field: ModelField, event: Event): void {
  if (field.kind !== "agent") return;
  autoFallbacks[field.agent_id] = (event.target as HTMLInputElement).value.trim();
}

function autoDraft(field: ModelField) {
  const key = keyOf(field);
  return props.editor.autoDrafts.value.find(item => keyOf(item.field) === key) ?? null;
}

function autoStatus(field: ModelField): "unknown" | "frozen" | "available" | null {
  if (field.kind !== "agent") return null;
  const row = autoRow(field);
  if (!row?.armed) return null;
  return row.verdict;
}

function switchedAt(row: QuotaAgent | null): string {
  return row?.switched_at === null || row?.switched_at === undefined ? "" : localDateTime(new Date(row.switched_at).toISOString());
}

function canArm(field: ModelField): boolean {
  const router = valueFor(field);
  const projected = props.editor.projection.value?.fields.find(item => keyOf(item.field) === keyOf(field));
  if (field.kind !== "agent" || !projected || !projected.editable || (projected.inherited && !hasEdit(field))) return false;
  if (router === null || !routerPrefix(router) || !routerEnabled(router)) return false;
  return true;
}

async function enableAuto(field: ModelField): Promise<void> {
  if (field.kind !== "agent") return;
  const row = autoRow(field);
  if (row?.armed) {
    props.quota.message.value = "该 Agent 已设为自动；如需修改备用模型或路由，先取消自动再重新设置";
    return;
  }
  const router = valueFor(field);
  const fallback = autoFallback(field).trim();
  if (router === null || !routerPrefix(router)) {
    props.quota.message.value = "请先用上方“Sluice 路由”选择并预览保存一条 Router 路由，再设为自动";
    return;
  }
  if (!fallback) {
    props.quota.message.value = "请填写备用 OpenCode 模型";
    return;
  }
  props.editor.stageAuto(field, router, fallback);
  await props.editor.prepare();
  if (props.editor.preview.value) {
    props.quota.message.value = "预览已生成；确认写入后会同时保存自动设置";
  } else {
    props.editor.clearAuto(field);
  }
}

async function disableAuto(field: ModelField): Promise<void> {
  if (field.kind === "agent") await props.quota.disarm(field.agent_id);
}

async function switchBack(field: ModelField): Promise<void> {
  const row = autoRow(field);
  if (field.kind !== "agent" || !row?.router_model) return;
  props.editor.stage(field, row.router_model);
  await props.editor.prepare();
  if (props.editor.preview.value) props.quota.message.value = "切回 Router 的预览已生成，请确认后写入";
}

async function reloadAll(): Promise<void> {
  await props.editor.load();
  await props.quota.load();
}

function canDelete(field: ModelProjection): boolean {
  return field.field.kind === "agent" && field.editable && field.value !== null;
}
</script>

<template>
  <section class="opencode-config-page" data-opencode-config-page>
    <div class="page-heading">
      <div>
        <h1>OpenCode 配置</h1>
        <p>编辑所选 JSON/JSONC 的根模型和全部 Agent。每个 Agent 可选择 OpenCode 模型或 Sluice 路由；改动经预览确认后写入。</p>
      </div>
      <StatusTag>OpenCode V2</StatusTag>
    </div>

    <article class="card" data-opencode-target-card>
      <div class="section-heading">
        <div><h2>目标文件</h2><p>记住上次选择的文件，重启后自动读取。</p></div>
        <StatusTag :class="{ good: services.targetChosen.value }">{{ services.targetChosen.value ? '已记住' : '尚未选择' }}</StatusTag>
      </div>
      <p>当前文件：<code class="opencode-path" data-opencode-editor-target>{{ displayPath(services.editorTargetPath.value) }}</code></p>
      <p v-if="missing" class="warning" data-opencode-missing>文件不在了。请更换文件；不会改用默认文件。</p>
      <p v-else-if="!services.targetChosen.value" class="warning" data-opencode-choice-required>
        尚未选择配置文件。默认文件不会被读取或编辑；请先选择文件。
      </p>
      <div class="action-row">
        <button class="primary-action" data-opencode-target-choose :disabled="targetBlocked" @click="services.chooseTarget()">更换文件…</button>
        <button data-opencode-target-new :disabled="targetBlocked" @click="services.chooseTarget(false, 'choose')">新建文件…</button>
        <button v-if="!services.targetChosen.value || !services.editorTarget.value?.is_default" data-opencode-target-default :disabled="targetBlocked" @click="services.chooseTarget(true)">使用默认文件</button>
        <button data-opencode-config-read :disabled="targetBlocked || !services.targetChosen.value || editor.hasDraft() || missing" @click="reloadAll">重新读取</button>
      </div>
      <p class="supporting">支持 .json 与 .jsonc。取消选择会保留原文件、草稿和预览。JSONC 注释、字段顺序和未修改字段保持原样。</p>
      <p role="status" aria-live="polite" data-opencode-message>{{ sanitize(editor.message.value) }}</p>
      <p role="status" aria-live="polite" data-opencode-quota-message>{{ sanitize(quota.message.value) }}</p>
    </article>

    <template v-if="projection">
      <article v-if="routeProtocols.length" class="card" data-opencode-route-protocols>
        <div class="section-heading">
          <div><h2>路由协议</h2><p>每个已声明的 <code>sluice</code> 路由选择 OpenCode 实际使用的 Chat 或 Responses 运行时；只改该模型的 <code>package</code>，不改 Agent 引用。</p></div>
          <StatusTag>OpenCode V2</StatusTag>
        </div>
        <p class="supporting" data-opencode-protocol-note>
          Messages 运行时总会携带本网关拒绝的 <code>anthropic-beta</code> 头，因此不作为选项；Gemini 尚未实测通过，也不列出。切回与 provider 级包相同的协议会删除该模型的覆盖，恢复继承。
        </p>
        <div class="opencode-protocols">
          <label v-for="row in routeProtocols" :key="row.route" class="opencode-protocol" :data-opencode-protocol="row.route">
            <span><code>sluice/{{ sanitize(row.route) }}</code><small>当前：{{ protocolLabel(row.protocol) }}</small></span>
            <select
              :value="protocolValue(row.route) ?? ''"
              :disabled="editor.busy.value || row.protocol === null"
              :aria-label="`${row.route} 的路由协议`"
              @change="stageProtocol(row.route, $event)"
            >
              <option v-if="row.protocol === null" value="" disabled>未知（保持原值）</option>
              <option value="chat">Chat</option>
              <option value="responses">Responses</option>
            </select>
            <small v-if="protocolChanged(row.route)" class="warning" :data-opencode-protocol-pending="row.route">
              将改为：{{ protocolLabel(protocolValue(row.route)) }}
              <button type="button" :disabled="editor.busy.value" @click="editor.clearProtocol(row.route)">清除</button>
            </small>
          </label>
        </div>
      </article>

      <article class="card" data-opencode-editor>
        <div class="section-heading">
          <div><h2>模型与 Agent</h2><p>只提交明确修改的字段。Router 路由缺失时会在预览中自动加入声明。</p></div>
          <StatusTag>{{ projection.exists ? '文件存在' : '保存时创建' }}</StatusTag>
        </div>

        <p class="supporting" data-opencode-session-note>{{ sessionWarning }}。</p>
        <p v-if="!services.connected.value" class="supporting" data-opencode-offline-note>
          Core 未连接：只列出文件里已声明的 Router 路由；新增路由需要连接 Core。
        </p>
        <p v-if="!projection.router_ready" class="warning" data-opencode-router-unready>
          文件里的 Router provider 声明不完整或已被禁用；不能写入 Router 路由。
        </p>
        <ul v-if="extraWarnings.length" class="plain-list" data-opencode-warnings>
          <li v-for="warning in extraWarnings" :key="warning">{{ sanitize(warning) }}</li>
        </ul>

        <datalist id="opencode-model-options">
          <option v-for="model in projection.opencode_models" :key="model" :value="model" />
        </datalist>

        <div class="opencode-fields">
          <template v-for="field in fields" :key="keyOf(field.field)">
            <h2 v-if="field.field.kind === 'root'" class="opencode-section-title">根级</h2>
            <h2 v-else-if="field.field.kind === 'small_model'" class="opencode-section-title">根级小模型</h2>
            <h2 v-else-if="isFirstAgent(field.field)" class="opencode-section-title">Agent</h2>
            <div class="opencode-field" :data-opencode-field="keyOf(field.field)">
              <div class="opencode-field-head">
                <div>
                  <h3>{{ labelFor(field.field, field.scope) }}</h3>
                  <p class="supporting">当前值：<code v-if="field.value !== null" class="opencode-path">{{ sanitize(field.value) }}</code><span v-else>{{ currentText(field) }}</span></p>
                  <p v-if="field.scope" class="supporting" data-opencode-agent-scope>{{ scopeText(field.scope) }}</p>
                  <p class="supporting" data-opencode-input-limit>输入上限：{{ limitText(field.input_limit) }}</p>
                  <p v-if="field.reason" class="warning">{{ sanitize(field.reason) }}</p>
                  <p v-if="hasEdit(field.field)" class="warning" data-opencode-edit-note>
                    {{ editFor(field.field)?.value === null ? '将删除此字段的显式值（恢复继承）' : `将改为：${sanitize(editFor(field.field)?.value ?? '')}` }}
                  </p>
                </div>
                <div v-if="field.editable" class="opencode-controls">
                  <label>
                    OpenCode 模型（可从列表选择或手填）
                    <input
                      type="text"
                      data-opencode-openai-input
                      list="opencode-model-options"
                      :value="opencodeValue(field.field)"
                      placeholder="provider/model 或 model-id"
                      autocomplete="off"
                      autocorrect="off"
                      autocapitalize="off"
                      spellcheck="false"
                      :disabled="editor.busy.value"
                      @input="stageOpenCode(field.field, $event)"
                    >
                  </label>
                  <label>
                    Sluice 路由
                    <select
                      data-opencode-router-select
                      :value="routerValue(field.field)"
                      :disabled="editor.busy.value || !projection.router_ready"
                      @change="stageRouter(field.field, $event)"
                    >
                      <option value="">保持当前</option>
                      <option
                        v-for="option in routerOptions(field.field)"
                        :key="option.value"
                        :value="option.value"
                        :disabled="!option.enabled"
                      >
                        {{ !option.enabled ? `${option.value}（provider 已禁用）` : option.declared ? option.value : `${option.value}（保存时自动声明）` }}
                      </option>
                    </select>
                    <span v-if="routerWillDeclare(field.field)" class="supporting" data-opencode-route-will-sync>
                      所选路由尚未声明：预览会自动加入声明，输入上限取 Core 的 open_code_limit。
                    </span>
                    <span v-else-if="currentDisabledRouter(field.field)" class="warning" data-opencode-route-disabled>
                      当前 Router provider 被 enabled/disabled 策略禁用；不能保存该路由。
                    </span>
                    <span v-else-if="currentUndeclaredRouter(field.field)" class="warning" data-opencode-undeclared-route>
                      当前 Router 引用尚未在文件里声明；保存前需要连接 Core 自动补上声明。
                    </span>
                  </label>
                  <div class="opencode-control-actions">
                    <button v-if="field.field.kind === 'agent'" data-opencode-delete-override :disabled="editor.busy.value || !canDelete(field)" @click="editor.stage(field.field, null)">删除显式值（恢复继承）</button>
                    <button v-if="hasEdit(field.field)" data-opencode-clear-field :disabled="editor.busy.value" @click="editor.clearField(field.field)">清除此字段修改</button>
                  </div>
                </div>
                <p v-else class="supporting" data-opencode-readonly>只读：此字段无法安全识别。</p>
              </div>
              <div v-if="field.field.kind === 'agent'" class="opencode-auto" :data-opencode-auto="keyOf(field.field)">
                <div class="opencode-auto-head">
                  <h4>自动：Router 额度用完时切回 OpenCode 订阅</h4>
                  <StatusTag :class="{ good: autoRow(field.field)?.armed, warning: autoStatus(field.field) === 'unknown' }">
                    {{ autoRow(field.field)?.armed ? (autoRow(field.field)?.switched_to ? '已切回订阅' : '已设为自动') : '未启用' }}
                  </StatusTag>
                </div>
                <p class="supporting">只改这一个 Agent 的 model 字段；不自动切回。保存文件不等于 OpenCode 已即时重载，新调用可能短暂仍用旧模型。</p>
                <template v-if="autoRow(field.field)?.armed">
                  <p>平时用 Router：<code>{{ sanitize(autoRow(field.field)?.router_model ?? '') }}</code></p>
                  <p>备用 OpenCode 模型：<code>{{ sanitize(autoRow(field.field)?.fallback_model ?? '') }}</code></p>
                  <p v-if="autoRow(field.field)?.needs_check" class="warning" data-opencode-auto-blocked>
                    待提交记录或文件状态需要检查；自动切换已停用，请核对文件后取消自动以清除待提交记录。
                  </p>
                  <p v-else-if="autoRow(field.field)?.switched_to" class="warning" data-opencode-auto-switched>
                    额度用完，已切回 OpenCode 订阅<template v-if="autoRow(field.field)?.switched_at">（{{ switchedAt(autoRow(field.field)) }}）</template>。
                  </p>
                  <p v-if="!autoRow(field.field)?.needs_check && autoRow(field.field)?.switched_to && autoRow(field.field)?.recovery === 'confirmed'" class="good" data-opencode-auto-recovered>
                    Router 额度已恢复。只提示，不自动切回。
                  </p>
                  <p v-else-if="autoRow(field.field)?.switched_to && autoRow(field.field)?.recovery === 'unconfirmed'" class="warning" data-opencode-auto-unconfirmed>
                    无法确认 Router 额度是否恢复。托管本地 API 密钥（managed_local）不支持验证恢复；仍可手动预览切回，但不会重新启用自动切换。
                  </p>
                  <p v-else-if="autoRow(field.field)?.switched_to && autoStatus(field.field) === 'unknown'" class="warning" data-opencode-auto-unknown>
                    无法判断额度：Core 未连接或快照不完整；不会写入。
                  </p>
                  <p v-else-if="!autoRow(field.field)?.switched_to && autoRow(field.field)?.recovery === 'confirmed'" class="good" data-opencode-auto-recovered>
                    Router 额度已恢复。只提示，不自动切回。
                  </p>
                  <p v-else-if="!autoRow(field.field)?.switched_to && autoRow(field.field)?.recovery === 'unconfirmed'" class="warning" data-opencode-auto-unconfirmed>
                    无法确认 Router 额度是否恢复。托管本地 API 密钥（managed_local）不支持验证恢复。
                  </p>
                  <p v-else-if="!autoRow(field.field)?.switched_to && autoRow(field.field)?.latched" class="warning" data-opencode-auto-latched>
                    同一次冻结已处理；需确认恢复后才会再次自动切换。
                  </p>
                  <p v-else-if="!autoRow(field.field)?.switched_to && autoStatus(field.field) === 'unknown'" class="warning" data-opencode-auto-unknown>
                    无法判断额度：Core 未连接或快照不完整；不会写入。
                  </p>
                  <p v-else-if="!autoRow(field.field)?.switched_to && autoRow(field.field)?.current_model !== autoRow(field.field)?.router_model" class="supporting" data-opencode-auto-mismatch>
                    文件里这个 Agent 的当前值不是自动设置的 Router 路由；不会自动切换。
                  </p>
                  <p v-else-if="!autoRow(field.field)?.switched_to && autoStatus(field.field) === 'frozen'" class="warning" data-opencode-auto-frozen>
                    当前 Router 路由的候选已全部冻结，正在准备切回备用模型…
                  </p>
                  <div class="opencode-control-actions">
                    <button
                      v-if="autoRow(field.field)?.switched_to"
                      data-opencode-auto-switch-back
                      :disabled="editor.busy.value || quota.busy.value"
                      @click="switchBack(field.field)"
                    >切回 Router（预览确认）</button>
                    <button data-opencode-auto-disable :disabled="editor.busy.value || quota.busy.value" @click="disableAuto(field.field)">取消自动</button>
                  </div>
                </template>
                <template v-else>
                  <p v-if="autoRow(field.field)?.needs_check" class="warning" data-opencode-auto-blocked>
                    待提交记录或文件状态需要检查；自动切换已停用，请核对文件后清除待提交记录。
                  </p>
                  <button v-if="autoRow(field.field)?.needs_check" data-opencode-auto-disable :disabled="editor.busy.value || quota.busy.value" @click="disableAuto(field.field)">清除待提交记录</button>
                  <label>
                    备用 OpenCode 模型
                    <input
                      type="text"
                      data-opencode-auto-fallback
                      :value="autoFallback(field.field)"
                      placeholder="例如 openai/gpt-6.2-sol#xhigh-low"
                      autocomplete="off"
                      autocorrect="off"
                      autocapitalize="off"
                      spellcheck="false"
                      :disabled="editor.busy.value || quota.busy.value"
                      @input="setAutoFallback(field.field, $event)"
                    >
                  </label>
                  <p class="supporting" data-opencode-auto-hint>
                    自动绑定要求文件里当前值就是上方选中的 Router 路由。若尚未保存，点“设为自动”会先走预览确认，写入后再保存备用模型。
                  </p>
                  <p v-if="autoStatus(field.field) === 'frozen'" class="warning" data-opencode-auto-frozen>
                    Router 额度已用完；启用后会在确认条件满足时补切一次。
                  </p>
                  <p v-else-if="autoStatus(field.field) === 'unknown'" class="warning" data-opencode-auto-unknown>
                    无法判断额度：Core 未连接或快照不完整；不会切换。
                  </p>
                  <button
                    class="primary-action"
                    data-opencode-auto-enable
                    :disabled="editor.busy.value || quota.busy.value || !canArm(field.field) || !!autoDraft(field.field) || autoRow(field.field)?.needs_check"
                    @click="enableAuto(field.field)"
                  >设为自动</button>
                  <button v-if="autoDraft(field.field)" data-opencode-auto-clear :disabled="editor.busy.value" @click="editor.clearAuto(field.field)">清除待预览的自动设置</button>
                  <p v-if="autoDraft(field.field)" class="supporting" data-opencode-auto-pending>
                    自动设置已放入本次预览，确认写入后生效。
                  </p>
                </template>
              </div>
            </div>
          </template>
        </div>

        <div class="action-row">
          <button class="primary-action" data-opencode-preview :disabled="editor.busy.value || !editor.hasDraft()" @click="editor.prepare">预览并确认</button>
          <button data-opencode-discard :disabled="editor.busy.value || !editor.hasDraft()" @click="editor.discard">放弃修改</button>
          <button data-opencode-undo :disabled="editor.busy.value || !projection.undo_id || editor.hasDraft()" @click="editor.prepareUndo">预览撤销上次写入</button>
        </div>
        <p class="supporting">写入只在原生预览确认后发生；失败保留草稿且不会自动重试。撤销上次写入与切换模型是不同操作。</p>
      </article>
    </template>
    <article v-else-if="services.targetChosen.value" class="card" data-opencode-no-projection>
      <h2>{{ missing ? "文件不在了" : "尚未读取" }}</h2>
      <p v-if="missing">请使用上方“更换文件…”重新选择；不会静默改用默认文件。</p>
      <p v-else>{{ editor.busy.value ? '正在读取所选文件…' : '尚未读取所选文件。失败时不会保留旧基线；请使用上方“重新读取”明确重试。' }}</p>
    </article>
  </section>
</template>

<style scoped>
.opencode-config-page { max-width: 1000px; }
.opencode-path { display: block; overflow-wrap: anywhere; white-space: pre-wrap; }
.opencode-protocols { display: grid; gap: 10px; margin-top: 14px; }
.opencode-protocol { display: grid; grid-template-columns: minmax(0, 1fr) minmax(140px, 0.35fr); gap: 10px 16px; align-items: center; padding: 12px 0; border-bottom: 1px solid var(--border); }
.opencode-protocol span { display: grid; gap: 4px; min-width: 0; }
.opencode-protocol small { color: var(--muted-text); font-size: 12px; }
.opencode-protocol button { margin-left: 8px; }
.opencode-fields { margin-top: 18px; }
.opencode-section-title { margin: 26px 0 4px; padding-top: 18px; border-top: 1px solid var(--border); }
.opencode-field { padding: 18px 0; border-bottom: 1px solid var(--border); }
.opencode-field-head { display: grid; grid-template-columns: minmax(0, 1fr) minmax(240px, 0.9fr); gap: 20px; align-items: start; }
.opencode-field h3 { margin: 0 0 8px; font-size: 14px; }
.opencode-field p { margin: 6px 0; }
.opencode-controls { display: grid; gap: 10px; min-width: 0; }
.opencode-controls label { display: grid; gap: 6px; font-size: 12px; color: var(--muted-text); }
.opencode-controls input, .opencode-controls select { width: 100%; min-width: 0; }
.opencode-control-actions { display: flex; flex-wrap: wrap; gap: 8px; }
.opencode-control-actions button { margin: 0; }
.opencode-auto { margin-top: 16px; padding: 14px 16px; border: 1px solid var(--border); border-radius: 10px; background: var(--surface-2); }
.opencode-auto-head { display: flex; flex-wrap: wrap; gap: 8px 12px; align-items: center; justify-content: space-between; }
.opencode-auto h4 { margin: 0; font-size: 13px; }
.opencode-auto label { display: grid; gap: 6px; font-size: 12px; color: var(--muted-text); margin-top: 10px; }
.opencode-auto input { width: 100%; min-width: 0; }
.opencode-auto button { margin-top: 8px; }
@media (max-width: 640px) {
  .opencode-field-head { grid-template-columns: minmax(0, 1fr); gap: 14px; }
  .opencode-protocol { grid-template-columns: minmax(0, 1fr); }
  .opencode-config-page .action-row { align-items: stretch; }
  .opencode-config-page .action-row button { width: 100%; }
}
@media (prefers-reduced-motion: reduce) {
  .opencode-config-page button { transition: none; }
}
</style>
