<script setup lang="ts">
import { computed, ref } from "vue";
import { MAX_AMD_DAILY_PTS, PROTOCOLS, PROTOCOL_META, amdDailyPtsActive, isProtocol, type ConfigDocument, type ConfigProvider, type ThinkingStyle } from "../control/config-client";
import { DECISION_PROTOCOL_CATALOG_NOTE, DECISION_PROTOCOL_PRIVACY_NOTE, decisionProtocolDescription } from "../models/decision-protocols";
import LimitsEditor from "./LimitsEditor.vue";
import { routingExtensions } from "../control/routing-extensions";

const props = defineProps<{ provider: ConfigProvider; document: ConfigDocument; existing: boolean; custom: boolean }>();
const protocolNote = ref("");
const protocolInfo = computed(() => PROTOCOL_META[props.provider.protocol]);
const decisionDescription = computed(() => decisionProtocolDescription(props.provider.protocol));
const staleChatFields = computed(() => props.provider.protocol !== "openai-chat" && (props.provider.thinking_style !== undefined || props.provider.openrouter_quantizations !== undefined));
function chooseProtocol(event: Event) {
  const select = event.target as HTMLSelectElement, next = select.value;
  // A preset carries a Chat service identity and template; other protocols
  // require an explicit custom base instead of silently inheriting it.
  if (!isProtocol(next) || next !== "openai-chat" && props.provider.preset !== null) {
    select.value = props.provider.protocol;
    protocolNote.value = "预设仅用于 OpenAI Chat；请先把预设改为自定义";
    return;
  }
  // A saved System One envelope may survive a round-trip protocol switch in
  // the draft; the writer only submits it when the final protocol still is
  // System One, so switching away cannot erase it.
  props.provider.protocol = next;
  protocolNote.value = "";
}
function setBillingKind(value: string) {
  if (value !== "auto" && value !== "metered" && value !== "subscription") return;
  props.provider.billing = { kind: value, ...(props.provider.billing?.price_multiplier === undefined ? {} : { price_multiplier: props.provider.billing.price_multiplier }) };
}
function setBillingMultiplier(value: string) {
  const text = value.trim();
  if (!text) {
    if (props.provider.billing) props.provider.billing = { kind: props.provider.billing.kind };
    return;
  }
  const multiplier = Number(text);
  props.provider.billing = { kind: props.provider.billing?.kind ?? "auto", ...(Number.isFinite(multiplier) ? { price_multiplier: multiplier } : { price_multiplier: Number.NaN as unknown as number }) };
}
function clearChatFields() {
  delete props.provider.thinking_style;
  delete props.provider.openrouter_quantizations;
}
// An empty choice removes the field so Core keeps the preset or DeepSeek default.
const thinkingStyle = computed({
  get: () => props.provider.thinking_style ?? "",
  set: (v: ThinkingStyle | "") => { if (v === "") delete props.provider.thinking_style; else props.provider.thinking_style = v; },
});
// The local AMD cap only styles this machine's quota window. It is shown
// against the effective base URL (preset or custom) so switching away from an
// official AMD endpoint hides the field; the saved value is preserved.
const amdRadeon = computed(() => amdDailyPtsActive(props.document, props.provider));
// Capture the saved value before editing: blank means clear only when there
// was something to clear, while an untouched blank stays an omitted PUT field.
const savedAmdLimit = props.provider.amd_daily_pts_limit;
const amdLimitText = ref(savedAmdLimit === undefined || savedAmdLimit === 0 ? "" : String(savedAmdLimit));
function setAmdLimit(event: Event) {
  // Keep the raw text on screen. Only a blank is the clear spelling; a typed
  // out-of-range value stays an invalid draft instead of becoming that clear.
  const raw = (event.target as HTMLInputElement).value;
  amdLimitText.value = raw;
  if (!raw.trim()) {
    if (savedAmdLimit === undefined) delete props.provider.amd_daily_pts_limit;
    else props.provider.amd_daily_pts_limit = 0;
    return;
  }
  const value = /^[0-9]+$/.test(raw.trim()) ? Number(raw.trim()) : Number.NaN;
  props.provider.amd_daily_pts_limit = value >= 1 && value <= MAX_AMD_DAILY_PTS ? value : Number.NaN;
}
</script>
<template>
  <details class="provider-setup-advanced" data-provider-advanced>
    <summary><span>高级</span><span class="setup-muted">ID、缓存保留时间、限额、思考参数</span></summary>
    <div class="setup-advanced-body">
      <label>ID<input v-model="provider.id" name="id" :disabled="existing" maxlength="64" autocomplete="off" autocapitalize="off" autocorrect="off" spellcheck="false"></label>
      <label>缓存保留时间（秒）<input v-model.number="provider.cache_ttl_seconds" name="cache_ttl_seconds" type="number" min="0" max="86400" step="1"></label>
      <p v-if="provider.protocol === 'system-one'">缓存保留时间仍随配置保存；System One 不提供 conversation continuation，该值不用于续接请求。</p>
      <p v-else-if="decisionDescription">缓存保留时间仍随配置保存；该 decision 协议不提供 conversation continuation，该值不用于续接请求。</p>
      <p v-else>0–86400 的整数，默认 300。续请求距离上一次请求超过这个时间，就不再留在这个提供商上；0 表示立即跟随。</p>
      <div class="provider-limits" data-provider-limits>
        <LimitsEditor v-model="provider.limits" title="限额" />
      </div>
      <div v-if="routingExtensions.first_token_timeout" class="setup-ext-block" data-provider-first-token>
        <label class="setup-ext-check"><input type="checkbox" :checked="provider.first_token_timeout_exempt === true" @change="provider.first_token_timeout_exempt = ($event.target as HTMLInputElement).checked"> 首字超时不计时（排除）</label>
        <p class="supporting">这个账号的请求一直等首字，也不会因为它慢被换掉。</p>
      </div>
      <div v-if="routingExtensions.whole_upstream" class="setup-ext-block" data-provider-stream>
        <label>向上游的请求方式<select :value="provider.upstream_stream ?? 'follow'" @change="provider.upstream_stream = ($event.target as HTMLSelectElement).value as 'follow' | 'whole'"><option value="follow">跟随客户端</option><option value="whole">整段请求</option></select></label>
        <p class="supporting">整段请求：上游不走流式，Core 收到完整回复后再按流式发给客户端；这个提供商不参与首字超时，最长等待 600 秒。</p>
      </div>
      <div v-if="routingExtensions.cost" class="setup-ext-block" data-provider-billing>
        <label>计费方式<select :value="provider.billing?.kind ?? 'auto'" @change="setBillingKind(($event.target as HTMLSelectElement).value)"><option value="auto">自动</option><option value="metered">按量付费</option><option value="subscription">订阅额度</option></select></label>
        <label>价格倍率<input :value="provider.billing?.price_multiplier ?? 1" type="number" min="0.01" max="10" step="0.05" @input="setBillingMultiplier(($event.target as HTMLInputElement).value)"></label>
        <p class="supporting">中转站按标价打折时填，比如 0.5。</p>
      </div>
      <label v-if="custom">协议<select :value="provider.protocol" name="protocol" @change="chooseProtocol"><option v-for="id in PROTOCOLS" :key="id" :value="id" :disabled="id !== 'openai-chat' && provider.preset !== null">{{ PROTOCOL_META[id].label }}（{{ id }}）</option></select></label>
      <p v-if="custom" class="supporting">base 示例：<code>{{ protocolInfo.base }}</code> → <code>{{ protocolInfo.path }}</code><template v-if="provider.protocol === 'gemini'">（流式：<code>/models/{wire}:streamGenerateContent?alt=sse</code>）</template></p>
      <p v-else class="supporting">预设提供方固定为 OpenAI Chat；协议不可改。</p>
      <p v-if="protocolNote" class="warning" role="status">{{ protocolNote }}</p>
      <label v-if="custom && provider.protocol === 'openai-chat'">思考参数写法<select v-model="thinkingStyle" name="thinking_style"><option value="">默认（DeepSeek 官方 thinking 字段）</option><option value="chat_template_kwargs">chat_template_kwargs（vLLM / SGLang，如 AMD Radeon Cloud）</option></select></label>
      <p v-if="staleChatFields" class="warning" role="status">当前草稿还保留 Chat 专属参数，无法保存。<button type="button" @click="clearChatFields">清除 Chat 专属参数</button></p>
      <template v-if="amdRadeon">
        <label>每日 pts 上限<input :value="amdLimitText" name="amd_daily_pts_limit" type="text" inputmode="numeric" autocomplete="off" autocapitalize="off" autocorrect="off" spellcheck="false" placeholder="留空使用 AMD 返回的额度" @input="setAmdLimit"></label>
        <p class="supporting">1–{{ MAX_AMD_DAILY_PTS.toLocaleString() }} 的整数。仅用于本机额度窗口显示，不改变路由、请求上限或 AMD 返回的用量；留空并保存表示恢复自动显示。</p>
      </template>
      <template v-if="provider.protocol === 'system-one'">
        <p class="supporting" data-system-one-note>System One · 原生 decision · 非流式 · 不与对话协议互转。</p>
        <p class="supporting">尚不支持 masking：隐私策略启用且该提供商不属于既有本地豁免时，请求会以 400 <code>privacy_blocked</code> 阻断；不会自动关闭策略。</p>
        <p class="supporting">Session header 可选；不带 header 时每个请求使用独立身份，并占用共享 binding 配额（上限 10000、保留 14 天），不提供聊天 continuation。header 和 nonce 不是新的鉴权方式。</p>
        <p class="supporting">System One 不接受 Chat 生成参数或非 follow 思考参数；草稿不会被自动清除，保存会被 Core 拒绝。已有 Chat 专属参数可先用上方按钮显式清理，不会自动修改路由、模型或地址。模型目录不支持 System One，不会发起探测，也不会填入默认模型。</p>
        <p class="supporting">旧 Core 即使报告 router_version 6 也不一定支持该协议；PUT 被拒绝时不会乐观生效，成功保存也要等匹配的 revision / snapshot 才显示已生效。</p>
      </template>
      <template v-else-if="decisionDescription">
        <p class="supporting" data-decision-note>{{ decisionDescription }}</p>
        <p class="supporting" data-decision-privacy>{{ DECISION_PROTOCOL_PRIVACY_NOTE }}</p>
        <p class="supporting" data-decision-catalog>{{ DECISION_PROTOCOL_CATALOG_NOTE }}</p>
      </template>
    </div>
  </details>
</template>
<style scoped>
.provider-setup-advanced { min-width: 0; border-top: 1px solid var(--border); padding-top: 12px; }
.provider-setup-advanced > summary { display: flex; flex-wrap: wrap; align-items: baseline; gap: 8px; cursor: pointer; font-weight: 600; }
.provider-setup-advanced > summary::marker { color: var(--muted-text); }
.provider-setup-advanced[open] > summary { margin-bottom: 12px; }
.setup-advanced-body { display: grid; gap: 12px; min-width: 0; }
.setup-muted { color: var(--muted-text); font-size: 12px; font-weight: 400; }
.provider-limits { min-width: 0; }
.setup-ext-block { display: grid; gap: 6px; }
.setup-ext-check { display: inline-flex; align-items: center; gap: 6px; }
</style>
