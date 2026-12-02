<script setup lang="ts">
import { onUnmounted, ref, watch } from "vue";
import type { CapabilityValues, ConfigModel } from "../control/config-client";
import { validBaseURL } from "../control/config-client";
import { CONTROL_URL } from "../transport/tauri-fetch";
import { DEFAULT_CONTEXT_LIMIT, DEFAULT_OUTPUT_LIMIT, describeModels, parseLimitInput, resolveDefaultLimits, type LimitSource } from "../control/model-catalog-client";
import { routingExtensions } from "../control/routing-extensions";
import { SYSTEM_ONE_OUTPUT_HINT } from "../models/system-one";

const props = defineProps<{ model: ConfigModel; existing: boolean; systemOneOnly?: boolean; baseUrl?: string; fetch?: (url: string, init?: any) => Promise<any> }>();

// Track whether the user has manually edited each limit field. Only untouched
// fields are eligible for auto-fill from describe or defaults. Manual edits
// (including clearing) are authoritative and never overwritten.
const contextEdited = ref(false);
const outputEdited = ref(false);
const contextText = ref<string | null>(null);
const outputText = ref<string | null>(null);
const contextSource = ref<LimitSource | null>(null);
const outputSource = ref<LimitSource | null>(null);

function sourceLabel(source: LimitSource | null): string {
  return source === "provider" ? "厂商" : source === "catalog" ? "models.dev" : source === "default" ? "默认" : "";
}
function setContext(event: Event) {
  const raw = (event.target as HTMLInputElement).value;
  contextEdited.value = true;
  contextSource.value = null;
  contextText.value = raw;
  props.model.context_limit = parseLimitInput(raw) ?? 0;
}
function setOutput(event: Event) {
  const raw = (event.target as HTMLInputElement).value;
  outputEdited.value = true;
  outputSource.value = null;
  outputText.value = raw;
  props.model.output_limit = parseLimitInput(raw) ?? 0;
}
// Restore the canonical numeric display after a valid edit; keep the raw text
// while it is still invalid so the user can correct it.
function blurContext() { if (props.model.context_limit > 0) contextText.value = null; }
function blurOutput() { if (props.model.output_limit > 0) outputText.value = null; }

// Debounced describe: when the model id changes on a new model form, query
// /api/v3/models/describe after 400ms of stability. The optional base_url is
// omitted on the global Models page. Stale responses (id changed/cleared before
// arrival or the form unmounted) are discarded. Errors and misses leave
// defaults in place.
let describeTimer: ReturnType<typeof setTimeout> | null = null;
let describeSeq = 0;
let disposed = false;

function scheduleDescribe(id: string) {
  if (props.existing || props.systemOneOnly) return;
  if (!id || !props.fetch) return;
  // Missing or blank base_url is omitted; the global Models page has no
  // provider address and still asks Core for a cross-provider match.
  const baseUrl = props.baseUrl && props.baseUrl.trim() ? props.baseUrl : undefined;
  if (baseUrl !== undefined && !validBaseURL(baseUrl)) return;
  if (describeTimer !== null) clearTimeout(describeTimer);
  const seq = ++describeSeq;
  describeTimer = setTimeout(async () => {
    try {
      const resp = await describeModels(
        { baseUrl: CONTROL_URL, token: "rust-owned", fetch: props.fetch!, signal: new AbortController().signal },
        { ...(baseUrl !== undefined ? { base_url: baseUrl } : {}), ids: [id] },
      );
      if (disposed || seq !== describeSeq) return;
      const item = resp.items.find(i => i.id === id);
      if (!item) return;
      const outputDefaulted = item.outputDefaulted ?? resp.outputDefaulted === true;
      if (!contextEdited.value) {
        props.model.context_limit = item.context_limit ?? DEFAULT_CONTEXT_LIMIT;
        contextSource.value = item.context_limit !== null ? "catalog" : "default";
        contextText.value = null;
      }
      if (!props.systemOneOnly && !outputEdited.value) {
        // min(DEFAULT_OUTPUT_LIMIT, effective chosen context), including a
        // user-edited context; a synthesized output is labelled default.
        const resolved = resolveDefaultLimits(props.model.context_limit, outputDefaulted ? null : item.output_limit);
        props.model.output_limit = resolved.output ?? DEFAULT_OUTPUT_LIMIT;
        outputSource.value = !outputDefaulted && item.output_limit !== null ? "catalog" : "default";
        outputText.value = null;
      }
    } catch {
      // Old Tauri bridge throws Error('invalid_request') for unknown routes;
      // like 404/unsupported, this leaves the current draft unchanged.
    }
  }, 400);
}

onUnmounted(() => { disposed = true; describeSeq++; if (describeTimer !== null) clearTimeout(describeTimer); });

// Seed defaults for new models so they are immediately saveable. Existing models
// keep their saved values; only new ones get pre-filled.
if (!props.existing) {
  if (!props.model.context_limit) { props.model.context_limit = DEFAULT_CONTEXT_LIMIT; contextSource.value = "default"; }
  if (!props.systemOneOnly && !props.model.output_limit) { props.model.output_limit = DEFAULT_OUTPUT_LIMIT; outputSource.value = "default"; }
}

watch(() => props.model.id, (id) => {
  // Every id change invalidates any in-flight lookup, including a cleared id.
  describeSeq++;
  if (describeTimer !== null) clearTimeout(describeTimer);
  if (props.existing || props.systemOneOnly) return;
  // Drop values tied to the previous id before the next lookup or save. A
  // source is set only for automatic values, never for a user edit.
  if (contextSource.value !== null) {
    props.model.context_limit = DEFAULT_CONTEXT_LIMIT;
    contextSource.value = "default";
  }
  if (outputSource.value !== null) {
    props.model.output_limit = resolveDefaultLimits(props.model.context_limit, null).output ?? DEFAULT_OUTPUT_LIMIT;
    outputSource.value = "default";
  }
  if (id) scheduleDescribe(id);
}, { flush: "sync" });
const capabilities = [
  { key: "tools", label: "工具调用", hint: "全局开启不能覆盖实例的明确不支持；全局关闭会关闭所有实例。" },
  { key: "images", label: "图片输入", hint: "只保存上游图片声明；能力声明受实际路由支持限制，严格实例暂不支持图片。" },
  { key: "reasoning", label: "推理能力", hint: "只用于向 OpenCode 广告；不能保证关闭内部思考，也不改变思考等级和变体。" },
] as const;
type CapabilityKey = (typeof capabilities)[number]["key"];
function choice(key: CapabilityKey): "inherit" | "on" | "off" {
  const value = props.model.capabilities?.[key];
  return value === true ? "on" : value === false ? "off" : "inherit";
}
// Toggle between "no custom price" and "explicit custom price". Unchecking
// clears the field entirely so omission means "use catalog price"; checking
// starts from an explicit all-zero declaration so task 7 can distinguish
// "unset" from "user set every component to zero". An unrelated save must
// never accidentally clear a saved custom price through field omission.
function togglePrice(event: Event) {
  if ((event.target as HTMLInputElement).checked) {
    props.model.price = { input: 0, output: 0 };
    delete props.model.clear_price;
  } else {
    delete props.model.price;
    // Restoring catalog pricing is an explicit action. Omitting price alone
    // preserves Core's saved custom price.
    props.model.clear_price = true;
  }
}
function setChoice(key: CapabilityKey, event: Event) {
  // A provided capabilities object replaces the whole saved override, so send
  // every current value alongside the one the user just changed. Undefined
  // members become null (inherit), never false.
  const next: CapabilityValues = { tools: props.model.capabilities?.tools ?? null, images: props.model.capabilities?.images ?? null, reasoning: props.model.capabilities?.reasoning ?? null };
  const value = (event.target as HTMLSelectElement).value;
  next[key] = value === "inherit" ? null : value === "on";
  props.model.capabilities = next;
}
</script>
<template>
  <label>模型 id<input v-model="model.id" name="id" :disabled="existing" maxlength="64" autocomplete="off" autocapitalize="off" autocorrect="off" spellcheck="false"></label>
  <label>名称<input v-model="model.name" name="name" maxlength="256"></label>
  <label>上下文上限<span v-if="sourceLabel(contextSource)" class="model-limit-origin" data-limit-origin="context">{{ sourceLabel(contextSource) }}</span><input :value="contextText ?? (model.context_limit > 0 ? model.context_limit : '')" name="context_limit" type="text" inputmode="numeric" @input="setContext" @blur="blurContext"></label>
  <label v-if="!systemOneOnly">输出上限<span v-if="sourceLabel(outputSource)" class="model-limit-origin" data-limit-origin="output">{{ sourceLabel(outputSource) }}</span><input :value="outputText ?? (model.output_limit > 0 ? model.output_limit : '')" name="output_limit" type="text" inputmode="numeric" @input="setOutput" @blur="blurOutput"></label>
  <p v-if="systemOneOnly" data-system-one-output>{{ SYSTEM_ONE_OUTPUT_HINT }}</p>
  <p v-else>两项都须为正整数，输出上限不能超过上下文上限。</p>
  <fieldset class="model-capabilities" data-model-capabilities>
    <legend>能力覆盖</legend>
    <p class="supporting" data-text-capability>文本输入始终开启，没有开关。这里只覆盖工具、图片、推理：全局关闭会关闭所有实例；实例明确值优先，其次全局开启，再看提供商目录声明；都没有时工具默认开启，图片和推理默认关闭。能力声明受实际路由支持限制；严格实例暂不支持图片。</p>
    <label v-for="cap in capabilities" :key="cap.key">{{ cap.label }}<select :name="`capability-${cap.key}`" :data-capability="cap.key" :value="choice(cap.key)" @change="setChoice(cap.key, $event)"><option value="inherit">继承（不覆盖）</option><option value="on">开启</option><option value="off">关闭</option></select></label>
    <p v-for="cap in capabilities" :key="`note-${cap.key}`" class="supporting">{{ cap.label }}：{{ cap.hint }}</p>
  </fieldset>
  <fieldset v-if="routingExtensions.cost" class="model-price" data-model-price>
    <legend>价格（每百万 token，美元）</legend>
    <label class="price-enabled"><input type="checkbox" :checked="model.price !== undefined" @change="togglePrice"> 使用自定义价格</label>
    <template v-if="model.price">
      <label>输入<input v-model.number="model.price.input" type="number" min="0" max="10000" step="0.001"></label>
      <label>输出<input v-model.number="model.price.output" type="number" min="0" max="10000" step="0.001"></label>
      <label>缓存读<input v-model.number="model.price.cache_read" type="number" min="0" max="10000" step="0.001" placeholder="可留空"></label>
      <label>缓存写<input v-model.number="model.price.cache_write" type="number" min="0" max="10000" step="0.001" placeholder="可留空"></label>
      <p class="supporting">保存后按这个价格显示费用；恢复标价会删掉自定义价格。</p>
    </template>
  </fieldset>
</template>
<style scoped>
.model-limit-origin { margin-left: 4px; font-size: 11px; color: var(--muted-text); font-weight: 400; }
</style>
