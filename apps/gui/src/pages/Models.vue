<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { modelReferences, type ConfigDocument } from "../control/config-client";
import { sanitize } from "../control/display";
import { groupModelsByVendor, OTHER } from "../routing/vendors";
import { exactTokens, shortTokens } from "../models/display";
import BrandLogo from "../components/BrandLogo.vue";
import ModelPicker from "../components/ModelPicker.vue";
const props = defineProps<{ document: ConfigDocument | null; disabled: boolean }>();
const emit = defineEmits<{ edit: [id?: string, deleting?: boolean]; import: [] }>();
const query = ref(""), provider = ref(""), selected = ref("");
watch(() => props.document?.providers, list => { if (provider.value && !list?.some(p => p.id === provider.value)) provider.value = ""; });
watch(() => props.document?.models, list => { if (selected.value && !list?.some(m => m.id === selected.value)) selected.value = ""; });
const providerName = (id: string) => sanitize(props.document?.providers.find(p => p.id === id)?.name || id);
const library = computed(() => (props.document?.models ?? []).map(model => ({ ...model, references: modelReferences(props.document!, model.id) })));
const references = computed(() => new Map(library.value.map(model => [model.id, model.references])));
const models = computed(() => library.value.filter(model => `${model.id} ${model.name ?? ''}`.toLowerCase().includes(query.value.trim().toLowerCase()) && (!provider.value || model.references.providers.includes(provider.value))));
watch([query, provider], () => { if (selected.value && !models.value.some(model => model.id === selected.value)) selected.value = ""; });
const groups = computed(() => groupModelsByVendor(library.value).map(group => ({
  key: group.vendor, name: group.name, railMore: group.vendor === OTHER,
  rows: group.models.map(model => ({ id: model.id, name: sanitize(model.name || model.id), logoId: model.id, logoName: model.name })),
})));
const chosen = computed(() => library.value.find(model => model.id === selected.value) ?? null);
const modelOf = (id: string) => library.value.find(model => model.id === id);
const matchesProvider = (row: { id: string }) => !provider.value || !!references.value.get(row.id)?.providers.includes(provider.value);
const hasReferences = (id: string) => { const refs = references.value.get(id); return !!refs && (refs.providers.length > 0 || refs.links.length > 0); };
// Only the exception is marked: a model that no route uses.
const unused = (id: string) => !references.value.get(id)?.links.length;
const providersText = (id: string) => { const names = references.value.get(id)?.providers.map(providerName) ?? []; return names.length > 2 ? `${names.slice(0, 2).join(" · ")} 等 ${names.length} 个` : names.join(" · "); };
const deleteTitle = (id: string) => hasReferences(id) ? "仍被提供商或路由引用，不能删除" : undefined;
const emptyText = (text: string) => text.trim() ? `没有匹配「${text}」的模型。` : "没有匹配的模型，试试其他名称或服务。";
</script>
<template>
 <section class="library-page">
  <div class="page-heading"><div><h1>模型</h1><p>查找已配置的模型，并在流水线中选择使用。</p></div><div class="heading-actions"><button :disabled="disabled || !document?.providers.length" @click="emit('import')">从服务商获取</button><button class="primary-action" :disabled="disabled" @click="emit('edit')">新建模型</button></div></div>
  <p v-if="!document?.models.length" class="empty-state">{{ document ? '还没有模型' : '模型配置尚未加载' }}</p>
  <template v-else>
   <div class="model-toolbar"><input v-model="query" class="model-search" type="search" aria-label="搜索模型" placeholder="搜索模型名称或标识" autocomplete="off" spellcheck="false" data-model-search><select v-model="provider" aria-label="按 AI 服务筛选"><option value="">全部服务</option><option v-for="p in document.providers" :key="p.id" :value="p.id">{{ sanitize(p.name || p.id) }}</option></select><span class="model-count">{{ models.length }} 个模型</span></div>
   <ModelPicker v-model:query="query" :head="false" :groups="groups" :selected="selected" :filter="matchesProvider" :empty-text="emptyText" :hover-detail="false" :reserve-detail="!!chosen" @select="selected = $event">
    <template #row-meta="{ row }"><span class="model-providers">{{ providersText(row.id) }}</span></template>
    <template #row-end="{ row }">
     <span v-if="unused(row.id)" class="model-unused" data-model-unused>未使用</span>
     <span class="model-context" :title="`上下文 ${exactTokens(modelOf(row.id)?.context_limit)}`">{{ shortTokens(modelOf(row.id)?.context_limit ?? 0) }}</span>
    </template>
    <template #detail="{ row }">
     <template v-if="chosen && chosen.id === row.id">
      <div class="model-detail-head"><BrandLogo class="model-detail-logo" type="model" :id="chosen.id" :name="chosen.name" /><div><h2>{{ sanitize(chosen.name || chosen.id) }}</h2><code>{{ sanitize(chosen.id) }}</code></div></div>
      <dl class="model-detail-facts" data-model-facts>
       <dt>上下文</dt><dd>{{ shortTokens(chosen.context_limit) }} <span>{{ exactTokens(chosen.context_limit) }}</span></dd>
       <dt>最大输出</dt><dd>{{ shortTokens(chosen.output_limit) }} <span>{{ exactTokens(chosen.output_limit) }}</span></dd>
       <dt>提供商</dt><dd>{{ chosen.references.providers.map(providerName).join('、') || '无' }}</dd>
       <dt>路由</dt><dd>{{ chosen.references.links.map(sanitize).join('、') || '未使用' }}</dd>
      </dl>
      <div class="model-detail-foot">
       <p v-if="hasReferences(chosen.id)" class="model-detail-warning">仍被提供商或路由引用，删除前需要先移除引用。</p>
       <div class="model-detail-actions"><button type="button" :data-edit-model="chosen.id" :disabled="disabled" @click="emit('edit', chosen.id)">编辑</button><button type="button" :data-delete-model="chosen.id" :disabled="disabled || hasReferences(chosen.id)" :title="deleteTitle(chosen.id)" @click="emit('edit', chosen.id, true)">删除</button></div>
      </div>
     </template>
    </template>
   </ModelPicker>
  </template>
 </section>
</template>

<style scoped>
.heading-actions { display: flex; flex-wrap: wrap; gap: 8px; }
.model-toolbar { display: flex; align-items: center; flex-wrap: wrap; gap: 10px; margin: -12px 0 18px; --field-pad-y: 5px; }
.model-search { flex: 0 1 280px; min-width: 140px; box-sizing: border-box; height: 34px; padding: 0 14px; border: 1px solid var(--border); border-radius: 999px; background: var(--panel); color: var(--ink); font: inherit; font-size: 13px; }
.model-search:focus { outline: none; border-color: var(--accent-ink); box-shadow: 0 0 0 2px var(--accent-surface); }
.model-toolbar select { max-width: 220px; }
.model-count { font-size: 12.5px; color: var(--muted-text); white-space: nowrap; }
.model-providers { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
.model-unused { font-size: 11.5px; color: var(--muted-text); padding: 1px 7px; border-radius: 999px; background: var(--subtle); white-space: nowrap; }
.model-context { min-width: 40px; text-align: right; font-size: 12.5px; color: var(--muted-text); font-variant-numeric: tabular-nums; }
.model-detail-head { display: flex; align-items: center; gap: 10px; min-width: 0; }
.model-detail-head > div { min-width: 0; display: grid; gap: 3px; }
.brand-logo.model-detail-logo { width: 28px; height: 28px; }
.model-detail-head h2 { margin: 0; font-size: 15px; overflow-wrap: anywhere; }
.model-detail-head code { color: var(--muted-text); font-family: ui-monospace, "SF Mono", Menlo, Consolas, monospace; font-size: 11.5px; overflow-wrap: anywhere; user-select: all; }
.model-detail-facts { margin: 0; display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 7px 14px; font-size: 13px; }
.model-detail-facts dt { color: var(--muted-text); }
.model-detail-facts dd { margin: 0; min-width: 0; overflow-wrap: anywhere; }
.model-detail-facts dd span { margin-left: 4px; font-size: 11.5px; color: var(--muted-text); font-variant-numeric: tabular-nums; }
.model-detail-foot { display: grid; gap: 10px; padding-top: 12px; border-top: 1px solid var(--border); }
.model-detail-warning { margin: 0; padding: 8px 10px; border-radius: 9px; background: var(--warning-surface); color: var(--warning); font-size: 12px; }
.model-detail-actions { display: flex; gap: 8px; }
.model-detail-actions button { margin: 0; }
</style>
