<script setup lang="ts">
import { computed, onUnmounted, ref, shallowRef } from "vue";
import type { ConfigEditorSession } from "../composables/useConfiguration";
import { configIssues, declaredLimits, modelReferences, normalizeSystemOneProviderOutputs, providerImpact, removeUncoveredModels, systemOneOnlyModel, type ConfigDocument, type ConfigModel, type ConfigProvider, type Credential } from "../control/config-client";
import type { FetchLike } from "../control/api/client";
import type { Snapshot } from "../control/api/schema";
import ModelForm from "./ModelForm.vue";
import ProviderSetup from "./ProviderSetup.vue";
const props = defineProps<{ session: ConfigEditorSession; busy: boolean; available: boolean; message: string; snapshot?: Snapshot | null; fetch?: FetchLike }>();
const emit = defineEmits<{ save: [document: ConfigDocument, credentials: Record<string, Credential>]; close: [] }>();
const base = props.session.base, kind = props.session.kind, existing = !!props.session.id;
// The provider editor owns a live draft: it adds the new provider and the
// global models its selected rows need, so the impact/review stages always see
// what a save would write. The model editor keeps its one-model draft.
const clone = <T,>(value: T): T => JSON.parse(JSON.stringify(value)) as T;
const documentDraft = ref<ConfigDocument>(clone(base));
const model = ref<ConfigModel>(clone(base.models.find(m => m.id === props.session.id) ?? { id: "", context_limit: 0, output_limit: 0 }));
// Only a model no conversation provider references may drop the output editor:
// a shared model's Chat users still need that limit.
const modelSystemOneOnly = computed(() => kind === "model" && !!props.session.id && systemOneOnlyModel(base, props.session.id));
const initialProvider = base.providers.find(p => p.id === props.session.id);
const password = ref(""), authType = ref<"api" | "opencode" | "env">(initialProvider?.auth.type ?? "api"), reference = ref(initialProvider?.auth.ref ?? ""), authChanged = ref(false), error = ref("");
const stage = ref<"edit" | "impact" | "review">("edit");
const reviewDoc = ref<ConfigDocument | null>(null);
const newProvider = shallowRef<ConfigProvider | null>(null);
const provider = computed(() => {
  if (kind !== "provider") return null;
  if (props.session.id) return documentDraft.value.providers.find(p => p.id === props.session.id) ?? null;
  return newProvider.value;
});
const proposed = computed<ConfigDocument>(() => {
  const doc = clone(kind === "provider" ? documentDraft.value : base);
  function replace<T extends { id: string }>(xs: T[], value: T): T[] { return props.session.deleting ? xs.filter(x => x.id !== props.session.id) : existing ? xs.map(x => x.id === props.session.id ? value : x) : [...xs, value]; }
  if (kind === "provider") {
    if (props.session.deleting) doc.providers = replace(doc.providers, provider.value!);
    else {
      const target = doc.providers.find(p => p.id === provider.value?.id);
      if (target) normalizeSystemOneProviderOutputs(doc, target);
    }
  }
  if (kind === "model") {
    const next = clone(model.value);
    if (modelSystemOneOnly.value) next.output_limit = next.context_limit;
    doc.models = replace(doc.models, next);
  }
  // Empty optional text means omission, not a change to private fields.
  for (const m of doc.models) if (!m.name) delete m.name;
  for (const p of doc.providers) { if (!p.name) delete p.name; for (const m of p.models) if (!m.upstream) delete m.upstream; }
  return doc;
});
const issues = computed(() => configIssues(proposed.value));
const impact = computed(() => kind === "provider" ? providerImpact(base, proposed.value) : []);
const affectedLinks = computed(() => kind === "provider" && existing ? base.links.filter(l => l.models.some(id => base.providers.find(p => p.id === props.session.id)?.models.some(m => m.model === id))).map(l => l.id) : []);
const empties = computed(() => impact.value.filter(i => base.links.find(l => l.id === i.link)!.models.every(id => i.models.includes(id))));
const currentDocument = computed(() => stage.value === "review" && reviewDoc.value ? reviewDoc.value : proposed.value);
const effects = computed(() => base.links.flatMap(old => {
  const next = currentDocument.value.links.find(l => l.id === old.id); if (!next) return [];
  const before = declaredLimits(base, old), after = declaredLimits(currentDocument.value, next);
  return before.context === after.context && before.output === after.output ? [] : [{ id: old.id, before, after, shrink: after.context < before.context || after.output < before.output }];
}));
const credential = (): Record<string, Credential> => {
  if (kind !== "provider" || props.session.deleting || !provider.value) return {};
  if (authType.value === "api" && password.value) return { [provider.value.id]: { type: "api", key: password.value } };
  if (authType.value === "opencode" && (!existing || authChanged.value)) return { [provider.value.id]: { type: "opencode", ref: reference.value } };
  return {};
};
function submit() {
  if (props.busy || !props.available || stage.value !== "edit") return;
  error.value = "";
  if (kind === "provider" && !props.session.deleting && !provider.value) { error.value = "请先选择提供商"; return; }
  if (props.session.deleting && kind === "model") { const refs = modelReferences(base, props.session.id!); if (refs.links.length || refs.providers.length) { error.value = "模型仍被引用，不能删除"; return; } }
  if (impact.value.length) { stage.value = "impact"; return; }
  let next = proposed.value;
  if (kind === "provider") next = removeUncoveredModels(next, []);
  if (configIssues(next).length) { error.value = "请修正上方校验问题"; return; }
  if (kind === "provider" && !props.session.deleting && !existing && authType.value === "api" && !password.value) { error.value = "请填写新 key，已有凭据留空才能保留"; return; }
  if (kind === "provider" && authType.value === "opencode" && (!reference.value || /[{}\u0000-\u001f\u007f-\u009f]/.test(reference.value))) { error.value = "OpenCode 引用名无效"; return; }
  reviewDoc.value = next;
  if (effects.value.length) stage.value = "review"; else emit("save", next, credential());
}
function repair() {
  if (props.busy || empties.value.length) return;
  reviewDoc.value = removeUncoveredModels(proposed.value, impact.value); stage.value = "review";
}
function confirmSave() { if (!props.busy && props.available && reviewDoc.value && !configIssues(reviewDoc.value).length) emit("save", reviewDoc.value, credential()); }
onUnmounted(() => { password.value = ""; });
</script>
<template>
  <form :data-editor-kind="kind" :class="{ 'provider-modal-form': kind === 'provider' && !session.deleting }" @submit.prevent="submit" @keydown.enter="['INPUT', 'TEXTAREA'].includes(($event.target as HTMLElement).tagName) && $event.preventDefault()">
    <h2 v-if="kind === 'model' || session.deleting">{{ session.deleting ? '删除' : existing ? '编辑' : '新建' }}{{ kind === 'provider' ? '提供商' : '模型' }}</h2>
    <fieldset :disabled="busy || !available">
      <template v-if="stage === 'edit'">
        <p v-if="affectedLinks.length">影响路由：{{ affectedLinks.join('、') }}；将检查是否仍有提供商覆盖每个模型。</p>
        <template v-if="!session.deleting">
          <ProviderSetup v-if="kind === 'provider'" v-model:password="password" v-model:auth-type="authType" v-model:reference="reference" v-model:auth-changed="authChanged" :document="documentDraft" :base="base" :provider-id="session.id" :existing="existing" :busy="busy" :available="available" :snapshot="snapshot" :fetch="fetch" @provider="newProvider = $event" @close="emit('close')" />
          <ModelForm v-else :model="model" :existing="existing" :system-one-only="modelSystemOneOnly" :fetch="fetch" />
          <p v-for="issue in issues" :key="issue" class="warning" role="status">{{ issue }}</p>
        </template>
        <template v-else><p>确定删除 {{ session.id }}？</p><p v-if="kind === 'provider'">提供商 id 删除后不能复用。会检查所有受影响的路由。</p></template>
        <template v-for="effect in effects" :key="effect.id"><p class="warning">{{ effect.id }} 宣告上限会变化{{ effect.after.mode === 'max' ? '（max 是可选范围，不代表单个成员同时支持这些上限）' : '' }}；保存后需要重新复制接入片段，并重启一次 OpenCode。</p></template>
        <button v-if="kind !== 'provider' || session.deleting" type="submit">{{ session.deleting ? '删除' : '保存' }}</button>
      </template>
      <template v-else-if="stage === 'impact'">
        <p>以下路由将有模型无人提供：</p><p v-for="i in impact" :key="i.link">{{ i.link }}：{{ i.models.join('、') }}</p>
        <p v-if="empties.length" class="warning">{{ empties.map(i => i.link).join('、') }} 的模型列表会变空，不能保存。请取消并先添加其他提供商；不会自动删除路由。</p>
        <button type="button" :disabled="!!empties.length" @click="repair">从路由去掉无人提供的模型</button>
      </template>
      <template v-else>
        <p>确认保存整份配置？</p>
        <p v-for="effect in effects" :key="effect.id" class="warning">{{ effect.id }}：上下文 {{ effect.before.context }} → {{ effect.after.context }}；输出 {{ effect.before.output }} → {{ effect.after.output }}。保存后需要更新接入片段，并重启一次 OpenCode。</p>
        <p v-if="effects.some(e => e.shrink)" class="warning">旧会话风险：旧历史可能超过小模型上限，连压缩请求也会失败。建议把小模型放在新路由里。若仍保存，重启 OpenCode 让新上限生效后，恢复旧会话时先让路由停在大模型上发一条消息，让 OpenCode 先压缩成功，之后再切小模型。</p>
        <button type="button" @click="confirmSave">确认保存</button>
      </template>
    </fieldset>
    <p v-if="busy" role="status">正在保存…</p><p v-if="error" class="warning" role="alert">{{ error }}</p><p v-if="message" class="warning" role="status">{{ message }}</p>
    <button v-if="!(kind === 'provider' && !session.deleting && stage === 'edit')" type="button" :disabled="busy" @click="emit('close')">取消</button>
  </form>
</template>
<style scoped>
/* The provider setup needs a wider card for the three-section form and its model list. The frame
   stays the shared AppDialog card; only this editor's card grows. */
:global(.confirmation.card.provider-setup-modal) { box-sizing: border-box; width: min(1120px, calc(100vw - 32px)); height: min(880px, calc(100dvh - 56px)); max-height: none; padding: 0; overflow: hidden; display: flex; flex-direction: column; }
:global(.confirmation.card.provider-setup-modal > .provider-modal-form) { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; }
:global(.confirmation.card.provider-setup-modal > .provider-modal-form > fieldset) { flex: 1 1 auto; min-width: 0; min-height: 0; max-width: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 0; }
:global(.confirmation.card.provider-setup-modal > .provider-modal-form > fieldset > .warning) { padding: 8px 20px 0; }
:global(.confirmation.card.provider-setup-modal > .provider-modal-form > p),
:global(.confirmation.card.provider-setup-modal > .provider-modal-form > button) { margin: 8px 20px; }
@media (max-width: 760px) {
  :global(.confirmation.card.provider-setup-modal) { width: calc(100vw - 20px); height: calc(100dvh - 28px); }
}
</style>
