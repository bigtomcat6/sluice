<script setup lang="ts">
import { computed, ref } from "vue";
import { MAX_INSTANCE_LIMIT, resolveCapabilities, type ConfigDocument, type ConfigProvider, type ConfigProviderModel, type RouterInstanceSpec } from "../control/config-client";
import type { Snapshot } from "../control/api/schema";
import { SYSTEM_ONE_OUTPUT_NOTE } from "../models/system-one";
import CheckRow from "./CheckRow.vue";
import StatusTag from "./StatusTag.vue";

const props = defineProps<{ wire: ConfigProviderModel; provider: ConfigProvider; document: ConfigDocument; snapshot?: Snapshot | null }>();
const systemOne = computed(() => props.provider.protocol === "system-one");

// Instance specs default to the global model only as an editing starting point.
// Typing a value materializes an independent spec; there is no wire "clear"
// spelling, so an existing spec is never silently removed here.
const specErrors = ref<Record<string, string>>({});
const globalModel = (id: string) => props.document.models.find(m => m.id === id);
const specDraft = (wire: ConfigProviderModel): RouterInstanceSpec => {
  if (wire.spec) return { context_limit: wire.spec.context_limit, output_limit: wire.spec.output_limit, ...(wire.spec.input_limit === undefined ? {} : { input_limit: wire.spec.input_limit }), tools: wire.spec.tools ?? false, ...(wire.spec.images === undefined ? {} : { images: wire.spec.images }), ...(wire.spec.reasoning === undefined ? {} : { reasoning: wire.spec.reasoning }) };
  const global = globalModel(wire.model);
  // A first materialization starts from the current effective numeric/tools
  // answer so editing one field cannot flip those to fixed defaults. Images and
  // reasoning stay unset: a missing member follows the refreshed upstream list
  // and is never filled from the imported catalog or a previous inference.
  const caps = resolveCapabilities(global?.capabilities, wire.spec, wire.declared_capabilities);
  return { context_limit: global?.context_limit ?? 1, output_limit: global?.output_limit ?? 1, tools: caps.tools };
};
function writeSpec(wire: ConfigProviderModel, patch: Partial<RouterInstanceSpec>) {
  const next = { ...specDraft(wire), ...patch }, input = next.input_limit;
  // Keep the independent draft output for switching back to Chat. It only
  // needs validation here if it will be used as-is.
  if (!Number.isSafeInteger(next.context_limit) || next.context_limit < 1 || next.context_limit > MAX_INSTANCE_LIMIT ||
    !systemOne.value && (!Number.isSafeInteger(next.output_limit) || next.output_limit < 1 || next.output_limit > MAX_INSTANCE_LIMIT || next.output_limit > next.context_limit) ||
    input !== undefined && (!Number.isSafeInteger(input) || input < 1 || input > MAX_INSTANCE_LIMIT || input > next.context_limit)) {
    specErrors.value = { ...specErrors.value, [wire.model]: systemOne.value
      ? "上下文和输入必须是 1–9007199254740991 的整数，且输入不能超过上下文"
      : "上下文、输入和输出必须是 1–9007199254740991 的整数，且输入不能超过上下文，输出不能超过上下文" };
    return;
  }
  const rest = { ...specErrors.value }; delete rest[wire.model];
  specErrors.value = rest;
  wire.spec = next;
}
function setSpecNumber(wire: ConfigProviderModel, field: "context_limit" | "output_limit", event: Event) {
  const value = (event.target as HTMLInputElement).value;
  if (!value.trim() || !Number.isSafeInteger(Number(value))) { specErrors.value = { ...specErrors.value, [wire.model]: "请输入整数" }; return; }
  writeSpec(wire, { [field]: Number(value) });
}
// The input cap is optional and separate from the total context. An empty field
// removes only that optional declaration; the required spec stays materialized.
function setSpecInput(wire: ConfigProviderModel, event: Event) {
  const value = (event.target as HTMLInputElement).value;
  if (!value.trim()) {
    if (!wire.spec) return;
    const next = { ...wire.spec }; delete next.input_limit;
    wire.spec = next;
    const rest = { ...specErrors.value }; delete rest[wire.model];
    specErrors.value = rest;
    return;
  }
  if (!Number.isSafeInteger(Number(value))) { specErrors.value = { ...specErrors.value, [wire.model]: "请输入整数" }; return; }
  writeSpec(wire, { input_limit: Number(value) });
}
function setSpecFlag(wire: ConfigProviderModel, field: "tools", event: Event) { writeSpec(wire, { [field]: (event.target as HTMLInputElement).checked }); }
const specImages = (wire: ConfigProviderModel): "inherit" | "on" | "off" => {
  const value = wire.spec?.images;
  return value === true ? "on" : value === false ? "off" : "inherit";
};
function setSpecImages(wire: ConfigProviderModel, event: Event) {
  const value = (event.target as HTMLSelectElement).value;
  // Choosing inherit on a legacy wire already is the saved state; do not
  // materialize an independent spec just to repeat it.
  if (!wire.spec && value === "inherit") return;
  writeSpec(wire, { images: value === "inherit" ? null : value === "on" });
}
const specReasoning = (wire: ConfigProviderModel): "inherit" | "on" | "off" => {
  const value = wire.spec?.reasoning;
  return value === true ? "on" : value === false ? "off" : "inherit";
};
// null is the explicit inherit spelling for reasoning; older tools/images
// fields keep their boolean-only saved semantics.
function setSpecReasoning(wire: ConfigProviderModel, event: Event) {
  const value = (event.target as HTMLSelectElement).value;
  // Choosing inherit on a legacy wire already is the saved state; do not
  // materialize an independent spec just to repeat it.
  if (!wire.spec && value === "inherit") return;
  writeSpec(wire, { reasoning: value === "inherit" ? null : value === "on" });
}
const capabilityState = (value: boolean | null | undefined) => value === true ? "开" : value === false ? "关" : "未知";
const declaredText = (wire: ConfigProviderModel) => {
  const declared = wire.declared_capabilities;
  if (!declared) return "目录快照：尚未导入";
  return `目录快照：工具 ${capabilityState(declared.tools)} · 图片 ${capabilityState(declared.images)} · 推理 ${capabilityState(declared.reasoning)}`;
};
// Only the current Core snapshot may label a value as "effective". A missing
// capability object, a stale config revision or a different upstream wire id is
// unknown, never a locally recomputed static guess.
const currentSnapshotCapabilities = (wire: ConfigProviderModel) => {
  const snapshot = props.snapshot;
  if (!snapshot || snapshot.config_revision !== props.document.revision) return null;
  const upstream = wire.upstream || wire.model;
  const model = snapshot.providers.find(provider => provider.id === props.provider.id)?.models.find(item => item.id === wire.model && item.upstream === upstream);
  return model?.capabilities ?? null;
};
const effectiveText = (wire: ConfigProviderModel) => {
  const caps = currentSnapshotCapabilities(wire);
  if (!caps) return "当前生效：未知（当前 Core 快照未提供）";
  return `当前生效：工具 ${capabilityState(caps.tools)} · 图片 ${capabilityState(caps.images)} · 推理 ${capabilityState(caps.reasoning)}`;
};
const specConfigured = (wire: ConfigProviderModel) => wire.spec !== undefined;
</script>
<template>
  <div class="provider-model-spec-body">
    <p class="supporting">独立于「模型」页的全局规格。保存后这个提供商端点按此规格参与路由，之后修改全局模型不再影响它。数值和工具/图片/推理能力分开声明；已实体化后不能清空，未填写会保留已保存的规格。</p>
    <div class="provider-spec-grid">
      <label>上下文上限<input type="number" :value="specDraft(wire).context_limit" min="1" :max="MAX_INSTANCE_LIMIT" step="1" :aria-invalid="!!specErrors[wire.model]" :name="`spec-context-${wire.model}`" data-spec-context @input="setSpecNumber(wire, 'context_limit', $event)"></label>
      <label v-if="!systemOne">输出上限<input type="number" :value="specDraft(wire).output_limit" min="1" :max="MAX_INSTANCE_LIMIT" step="1" :aria-invalid="!!specErrors[wire.model]" :name="`spec-output-${wire.model}`" data-spec-output @input="setSpecNumber(wire, 'output_limit', $event)"></label>
      <label>最大输入（可选）<input type="number" :value="specDraft(wire).input_limit ?? ''" min="1" :max="MAX_INSTANCE_LIMIT" step="1" :aria-invalid="!!specErrors[wire.model]" :name="`spec-input-${wire.model}`" placeholder="未声明（不从上下文推断）" data-spec-input @input="setSpecInput(wire, $event)"></label>
    </div>
    <p v-if="systemOne" class="supporting" data-spec-system-one-output>{{ SYSTEM_ONE_OUTPUT_NOTE }}</p>
    <CheckRow :name="`spec-tools-${wire.model}`" :model-value="specDraft(wire).tools === true" data-spec-tools title="支持工具调用" @change="setSpecFlag(wire, 'tools', $event)" />
    <label>图片输入<select :name="`spec-images-${wire.model}`" data-spec-images :value="specImages(wire)" @change="setSpecImages(wire, $event)"><option value="inherit">跟随上游（未验证时按默认不支持）</option><option value="on">支持</option><option value="off">不支持</option></select></label>
    <label>推理能力<select :name="`spec-reasoning-${wire.model}`" data-spec-reasoning :value="specReasoning(wire)" @change="setSpecReasoning(wire, $event)"><option value="inherit">继承（全局 / 目录 / 默认）</option><option value="on">开启</option><option value="off">关闭</option></select></label>
    <p class="supporting" data-spec-effective>{{ declaredText(wire) }} · {{ effectiveText(wire) }}</p>
    <p class="supporting" data-spec-images-note>提供商详情中的图片输入默认跟随上游模型列表；未知时按默认不支持，不改变路由转发规则。文本输入始终开启，没有开关。全局关闭会关闭所有实例；全局开启不能推翻实例明确的不支持。推理只用于向 OpenCode 广告，不能保证关闭内部思考，也不改变思考等级和变体。max 模式下能力取并集，只表示可选范围。</p>
    <p v-if="specErrors[wire.model]" class="warning" role="status" :data-spec-error="wire.model">{{ specErrors[wire.model] }}</p>
  </div>
</template>
<style scoped>
.provider-model-spec-body { display: grid; gap: 8px; min-width: 0; }
.provider-spec-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(160px, 1fr)); gap: 8px; }
.provider-model-spec-body .check-row { margin: 0; }
</style>
