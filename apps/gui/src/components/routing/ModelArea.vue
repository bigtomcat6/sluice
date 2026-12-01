<script setup lang="ts">
import { computed, ref } from "vue";
import type { ConfigDocument, Thinking } from "../../control/config-client";
import { instanceThinkingModels, reachableProviders, routeThinkingLevels } from "../../control/config-client";
import type { ProviderRecency } from "../../control/routing-decode";
import type { useRouteDraft } from "../../composables/useRouteDraft";
import { fmtK, incompatibleProviders, levelNames, modelName, offers, providerName } from "../../routepure";
import { groupModelsByVendor, OTHER, recentProviders, vendorName, vendorOf } from "../../routing/vendors";
import { applyThinking, thinkingWrite, type ThinkingScope, type ThinkingState } from "../../routing/thinking";
import BrandLogo from "../BrandLogo.vue";
import ModelPicker, { type PickerGroup, type PickerRow } from "../ModelPicker.vue";
import ThinkingSlider from "./ThinkingSlider.vue";
import SegmentedControl from "../SegmentedControl.vue";
import StatusTag from "../StatusTag.vue";

const props = defineProps<{ flow: ReturnType<typeof useRouteDraft>; document: ConfigDocument; routeId: string; recency: ProviderRecency | null; now?: number }>();
const emit = defineEmits<{ incompatible: [providers: string[]] }>();
const { edit, busy, projected } = props.flow;
const isNew = computed(() => edit.value?.region === "new");
const routeName = computed(() => isNew.value ? edit.value?.intent.name || "新路由" : props.routeId);
const baseLink = computed(() => isNew.value ? undefined : props.document.links.find(l => l.id === props.routeId));
const doc = computed(() => projected.value?.document ?? props.document);
const selected = computed(() => projected.value?.route?.model ?? edit.value?.intent.model ?? baseLink.value?.model ?? "");
const list = computed(() => projected.value?.route?.route ?? baseLink.value?.route ?? []);
const specMode = computed(() => projected.value?.route?.spec_mode ?? baseLink.value?.spec_mode);
const inList = computed(() => new Set(reachableProviders(doc.value, list.value)));
const leafModels = computed(() => specMode.value === undefined ? [] : instanceThinkingModels(doc.value, list.value));
const chosenLeaf = ref("");
const thinkingModel = computed(() => specMode.value === undefined ? selected.value
  : leafModels.value.includes(chosenLeaf.value) ? chosenLeaf.value : leafModels.value[0] ?? "");
const groups = computed<PickerGroup[]>(() => groupModelsByVendor(props.document.models).map(group => ({
  key: group.vendor, name: group.name, railMore: group.vendor === OTHER,
  rows: group.models.map(model => ({ id: model.id, name: modelName(props.document, model.id), logoId: model.id, logoName: model.name })),
})));
const providerOf = (id: string) => props.document.providers.find(p => p.id === id);
const icons = (m: string) => recentProviders(m, props.document.providers, props.recency, props.now);

function pick(id: string) {
  const e = edit.value; if (!e || busy.value) return;
  if (!isNew.value && id === baseLink.value?.model) delete e.intent.model; else e.intent.model = id;
  // A pin that cannot serve the new model would block 生效 (spec §7.3); drop it with the model change.
  const pin = specMode.value === undefined ? projected.value?.pin ?? null : null;
  if (pin && !offers(props.document, pin, id)) e.intent.pin = null;
  emit("incompatible", incompatibleProviders(doc.value, list.value, id, specMode.value));
}

function detail(id: string) {
  const m = props.document.models.find(x => x.id === id);
  if (!m) return null;
  const bad = incompatibleProviders(doc.value, list.value, id, specMode.value), names = bad.map(p => providerName(doc.value, p)).join("、");
  const levels = routeThinkingLevels(doc.value, list.value, specMode.value === undefined ? id : thinkingModel.value).map(l => l === "follow" ? "跟随" : levelNames[l]).join(" · ");
  const fit = !list.value.length ? "名单为空：选好模型后，在目标区域加入实例。"
    : specMode.value !== undefined ? "这是实例名单：成员各用自己的模型和规格，这里只改客户端看到的模型 ID。"
    : bad.length ? `名单里 ${names} 不支持它：${id === selected.value ? "在目标区域移出或换掉后才能生效。" : "选了以后要在目标区域移出或换掉。"}`
    : `${routeName.value} 的名单都支持它。`;
  const badge = id === baseLink.value?.model ? "当前" : !isNew.value && !baseLink.value?.models.includes(id) ? "选后加入" : "";
  const recent = icons(id);
  return { model: m, name: modelName(props.document, id), badge, vendor: vendorName(vendorOf(m)), ctx: fmtK(m.context_limit), out: fmtK(m.output_limit), levels, known: m.thinking_known !== false, rows: recent.rows, provTitle: `提供商 ${recent.rows.length} 个 · ${props.recency ? "按最近使用排序" : "按名称排序"}`, fit, bad: bad.length > 0 };
}
const detailOf = (row: PickerRow) => detail(row.id);
const current = computed(() => detail(selected.value));

// Thinking (spec §8.3) is derived from the draft so a stash restores it exactly.
const model = computed(() => props.document.models.find(m => m.id === thinkingModel.value));
const localLevels = computed(() => routeThinkingLevels(doc.value, list.value, thinkingModel.value));
const levels = computed<Thinking[]>(() => !following.value && scope.value === "global" ? model.value?.thinking_levels ?? ["follow"] : localLevels.value);
const baseGlobal = computed<Thinking>(() => model.value?.thinking ?? "follow");
const own = <T,>(r: Record<string, T> | undefined, k: string) => r && Object.hasOwn(r, k) ? r[k] : undefined;
const localValue = computed(() => { const i = own(edit.value?.intent.local, thinkingModel.value); return i === undefined ? own(baseLink.value?.thinking, thinkingModel.value) : i === "inherit" ? undefined : i; });
const globalDraft = computed(() => own(edit.value?.intent.global, thinkingModel.value));
const following = computed(() => localValue.value === undefined && globalDraft.value === undefined);
const scope = computed<ThinkingScope>(() => globalDraft.value !== undefined ? "global" : "local");
const level = computed<Thinking>(() => following.value ? baseGlobal.value : globalDraft.value ?? localValue.value ?? "follow");
const others = computed(() => props.document.links.filter(l => l.id !== props.routeId && (l.spec_mode === undefined ? l.models : instanceThinkingModels(props.document, l.route)).includes(thinkingModel.value) && own(l.thinking, thinkingModel.value) === undefined).map(l => l.id));
const note = computed(() => {
  const text = following.value ? `拖动滑块会改成只对 ${routeName.value} 生效。` : scope.value === "global" ? `改全局：所有跟随全局设置的路由都会变${others.value.length ? `（${others.value.join("、")}）` : "，现在没有别的路由跟随"}。` : `只对 ${routeName.value} 生效。`;
  return model.value?.thinking_known === false ? `${text}这个模型还没收录，先用默认档位。` : text;
});
function write(state: ThinkingState) { const e = edit.value; if (!e || busy.value || !thinkingModel.value) return; applyThinking(e.intent, thinkingModel.value, thinkingWrite(props.document, isNew.value ? "" : props.routeId, thinkingModel.value, state)); }
function setLevel(v: Thinking) { write({ follow: false, level: v, scope: following.value ? "local" : scope.value }); }
function toggleFollow() { write(following.value ? { follow: false, level: localLevels.value.includes(baseGlobal.value) ? baseGlobal.value : "follow", scope: "local" } : { follow: true, level: level.value, scope: scope.value }); }
const scopeOptions = computed(() => [
  { value: "local", label: `只改 ${routeName.value}`, attrs: { "data-scope": "local" } },
  { value: "global", label: "改全局", attrs: { "data-scope": "global" } },
]);
function setScope(s: string) { if (s === "local" || s === "global") write({ follow: false, level: (s === "local" ? localLevels.value : model.value?.thinking_levels)?.includes(level.value) ? level.value : "follow", scope: s }); }
</script>
<template>
  <ModelPicker :groups="groups" :selected="selected" title="模型" hint="左边按厂商筛选；鼠标停在模型上，右边显示详情。" @select="pick">
    <template #row-end="{ row }">
      <span class="ma-provs" aria-hidden="true"><BrandLogo v-for="p in icons(row.id).shown" :key="p" class="ma-plogo" type="service" :id="p" :name="providerOf(p)?.name" :preset="providerOf(p)?.preset" :base-url="providerOf(p)?.base_url" /><span v-if="icons(row.id).more" class="ma-more" data-more><svg viewBox="0 0 12 12"><circle cx="2.4" cy="6" r="1.15"/><circle cx="6" cy="6" r="1.15"/><circle cx="9.6" cy="6" r="1.15"/></svg></span></span>
    </template>
    <template #detail="{ row, mode }">
      <template v-if="mode === 'selected' && current">
        <div class="ma-id"><BrandLogo class="ma-big" type="model" :id="current.model.id" :name="current.model.name" /><div><span class="ma-nm"><b>{{ current.name }}</b><span v-if="current.badge" class="ma-badge" :class="{ cur: current.badge === '当前' }">{{ current.badge }}</span></span><span class="ma-mono">{{ current.model.id }}</span></div></div>
        <div v-if="thinkingModel" class="ma-think" data-thinking-box>
          <label v-if="specMode !== undefined">实例模型
            <select :value="thinkingModel" @change="chosenLeaf = ($event.target as HTMLSelectElement).value" data-thinking-model><option v-for="id in leafModels" :key="id" :value="id">{{ modelName(document, id) }}</option></select>
          </label>
          <div class="ma-tt"><span>思考强度</span><b data-thinking-value>{{ levelNames[level] }}</b></div>
          <ThinkingSlider :levels="levels" :value="level" :label="`${modelName(document, thinkingModel)} 的思考强度`" @update="setLevel" />
          <button type="button" class="ma-switch" role="switch" :aria-checked="following" data-follow-global @click="toggleFollow"><span class="ma-track" :class="{ on: following }" aria-hidden="true"><span class="ma-knob"></span></span><span>跟随全局设置（现在是{{ levelNames[baseGlobal] }}）</span></button>
          <SegmentedControl v-if="!following" class="ma-scope" size="sm" label="改动范围" :model-value="scope" :options="scopeOptions" @update:model-value="setScope" />
          <p class="ma-note" data-thinking-note>{{ note }}</p>
        </div>
        <dl class="ma-dl"><dt>厂商</dt><dd>{{ current.vendor }}</dd><dt>上下文</dt><dd>{{ current.ctx }}</dd><dt>最大输出</dt><dd>{{ current.out }}</dd><dt>思考档位</dt><dd>{{ current.levels }}<template v-if="!current.known">（这个模型还没收录）</template></dd></dl>
        <div class="ma-provlist"><span class="ma-sub">{{ current.provTitle }}</span><div v-for="r in current.rows" :key="r.provider" class="ma-prov"><BrandLogo class="ma-plogo" type="service" :id="r.provider" :name="providerOf(r.provider)?.name" :preset="providerOf(r.provider)?.preset" :base-url="providerOf(r.provider)?.base_url" /><span class="ma-pn">{{ providerName(document, r.provider) }}</span><StatusTag v-if="inList.has(r.provider)" class="ma-in">在名单里</StatusTag><span class="ma-used">{{ r.label }}</span></div></div>
        <p class="ma-fit" :class="{ bad: current.bad }" data-fit>{{ current.fit }}</p>
      </template>
      <template v-else-if="mode === 'hover'">
        <template v-for="peek in [detailOf(row)]" :key="row.id">
          <template v-if="peek">
            <div class="ma-id"><BrandLogo class="ma-big" type="model" :id="peek.model.id" :name="peek.model.name" /><div><span class="ma-nm"><b>{{ peek.name }}</b><span v-if="peek.badge" class="ma-badge" :class="{ cur: peek.badge === '当前' }">{{ peek.badge }}</span></span><span class="ma-mono">{{ peek.model.id }}</span></div></div>
            <dl class="ma-dl"><dt>厂商</dt><dd>{{ peek.vendor }}</dd><dt>上下文</dt><dd>{{ peek.ctx }}</dd><dt>最大输出</dt><dd>{{ peek.out }}</dd><dt>思考档位</dt><dd>{{ peek.levels }}<template v-if="!peek.known">（这个模型还没收录）</template></dd></dl>
            <div class="ma-provlist"><span class="ma-sub">{{ peek.provTitle }}</span><div v-for="r in peek.rows" :key="r.provider" class="ma-prov"><BrandLogo class="ma-plogo" type="service" :id="r.provider" :name="providerOf(r.provider)?.name" :preset="providerOf(r.provider)?.preset" :base-url="providerOf(r.provider)?.base_url" /><span class="ma-pn">{{ providerName(document, r.provider) }}</span><StatusTag v-if="inList.has(r.provider)" class="ma-in">在名单里</StatusTag><span class="ma-used">{{ r.label }}</span></div></div>
            <p class="ma-fit" :class="{ bad: peek.bad }">{{ peek.fit }}</p>
            <p class="ma-foot">点左边这一行即可选用；思考强度在选用后设置。</p>
          </template>
        </template>
      </template>
    </template>
  </ModelPicker>
</template>
<style scoped>
.ma-id { display: flex; align-items: center; gap: 10px; min-width: 0; } .ma-id > div { min-width: 0; display: flex; flex-direction: column; }
.brand-logo.ma-big { width: 28px; height: 28px; } .ma-nm { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 6px; } .ma-nm b { font-weight: 650; }
.ma-mono { font-family: var(--mono); font-size: 11.5px; color: var(--muted-text); overflow-wrap: anywhere; }
.ma-badge { flex: none; height: 18px; padding: 0 6px; border-radius: 9px; font-size: 11px; font-weight: 600; line-height: 18px; background: var(--subtle); color: var(--ink); } .ma-badge.cur { background-color: var(--subtle); color: var(--ink); box-shadow: var(--selected-ring); }
.ma-think { display: flex; flex-direction: column; gap: 6px; padding: 10px 12px 12px; border-radius: 12px; background: var(--surface); }
.ma-tt { display: flex; align-items: baseline; gap: 8px; min-width: 0; } .ma-tt span { flex: none; font-size: 12.5px; color: var(--muted-text); } .ma-tt b { font-size: 14px; font-weight: 650; }
.ma-switch { display: inline-flex; align-items: center; gap: 8px; min-height: 28px; margin-top: 2px; padding: 0; border: 0; background: transparent; color: var(--ink); font: inherit; font-size: 12.5px; text-align: left; }
.ma-track { flex: none; position: relative; width: 32px; height: 18px; border-radius: 9px; background: var(--border-strong); transition: background-color .2s ease; } .ma-track.on { background-color: var(--ink); }
.ma-knob { position: absolute; top: 2px; left: 2px; width: 14px; height: 14px; border-radius: 50%; background: var(--knob); box-shadow: var(--shadow-knob); transition: left .2s cubic-bezier(.22,1,.36,1); } .ma-track.on .ma-knob { left: 16px; background-color: var(--panel); }
.ma-switch:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 2px; border-radius: 6px; }
.ma-scope { align-self: flex-start; }
.ma-note { margin: 0; font-size: 12px; color: var(--muted-text); }
.ma-dl { margin: 0; display: grid; grid-template-columns: auto minmax(0,1fr); gap: 4px 12px; font-size: 12.5px; } .ma-dl dt { color: var(--muted-text); } .ma-dl dd { margin: 0; }
.ma-provs { flex: none; display: inline-flex; align-items: center; gap: 4px; } .brand-logo.ma-plogo { width: 16px; height: 16px; }
.ma-more { flex: none; width: 16px; height: 16px; border-radius: 50%; background: var(--subtle); color: var(--muted-text); display: inline-grid; place-items: center; } .ma-more svg { width: 10px; height: 10px; fill: currentColor; }
.ma-provlist { display: flex; flex-direction: column; gap: 6px; padding-top: 10px; border-top: 1px solid var(--subtle); } .ma-sub { font-size: 12px; color: var(--muted-text); }
.ma-prov { display: flex; align-items: center; gap: 8px; font-size: 12.5px; min-width: 0; } .ma-pn { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.ma-in { flex: none; font-size: 11px; font-weight: 600; line-height: 18px; } .ma-used { flex: none; font-size: 11.5px; color: var(--muted-text); white-space: nowrap; }
.ma-fit { margin: 0; padding: 8px 10px; border-radius: 9px; font-size: 12px; background: var(--success-surface); color: var(--success); } .ma-fit.bad { background: var(--danger-surface); color: var(--danger); }
.ma-foot { margin: auto 0 0; font-size: 12px; color: var(--muted-text); }
@media (prefers-reduced-motion: reduce) { .ma-track, .ma-knob { transition: none; } }
</style>
