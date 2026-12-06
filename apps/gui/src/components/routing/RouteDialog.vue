<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, shallowRef, watch } from "vue";
import { cardKey, listRowKey, specModeOf, type Card, type ConfigDocument } from "../../control/config-client";
import type { useRouteDraft } from "../../composables/useRouteDraft";
import { cardName, effThink, modelName } from "../../routepure";
import { flip, prefersReducedMotion } from "../../routing/flip";
import { groupTargetFor, orderName } from "../../routing/order";
import RoutePill from "../RoutePill.vue";
import BrandLogo from "../BrandLogo.vue";
import ModelArea from "./ModelArea.vue";
import TargetArea from "./TargetArea.vue";
import type { ProviderRecency } from "../../control/routing-decode";
import type { RouteProtocolProjection } from "../../transport/opencode-config";
import "./route-dialog.css";

export type DialogArea = "model" | "target";
export type CloseKind = "apply" | "discard" | "stash";
const props = defineProps<{ routeId: string; area: DialogArea; origin: DOMRect; flow: ReturnType<typeof useRouteDraft>; document: ConfigDocument; disabled: boolean; leaving?: DOMRect | null; extraIncompatible?: string[]; routeProtocols?: readonly RouteProtocolProjection[] | null }>();
const emit = defineEmits<{ close: [kind: CloseKind]; closed: [] }>();
const { edit, busy, message, changes, projected } = props.flow;
const reduced = prefersReducedMotion();
const recency = shallowRef<ProviderRecency | null>(null), reads = new AbortController();
void props.flow.recency(reads.signal).then(r => { if (!reads.signal.aborted) recency.value = r; });
const active = ref<DialogArea>(props.area), closing = ref(false);
const root = ref<HTMLElement>(), fly = ref<HTMLElement>();
const isNew = computed(() => edit.value?.region === "new");
const doc = computed(() => projected.value?.document ?? props.document);
const route = computed(() => projected.value?.route ?? props.document.links.find(l => l.id === props.routeId));
const modelID = computed(() => route.value?.model ?? edit.value?.intent.model ?? "");
const model = computed(() => doc.value.models.find(m => m.id === modelID.value));
const thinking = computed(() => effThink(doc.value, route.value, modelID.value));
const list = computed<Card[]>(() => route.value?.route ?? []);
const pin = computed(() => route.value?.spec_mode === undefined ? projected.value?.pin ?? null : null);
// Spec §8.2: the draft's incompatible providers block 生效. Task 16's preview adds its own.
const previewIncompatible = ref<string[]>([]);
const incompatible = computed(() => [...new Set([...(changes.value?.incompatible ?? []), ...previewIncompatible.value, ...(props.extraIncompatible ?? [])])]);
const head = computed<Card | null>(() => pin.value ? { provider: pin.value } : list.value[0] ?? null);
const routing = computed(() => props.flow.selection(props.routeId)?.routing);
const headTarget = computed(() => head.value && "group" in head.value ? groupTargetFor(doc.value, routing.value?.plan, head.value.group) : null);
// The group stays the card's identity; its name follows the pipeline target pill.
const headName = computed(() => head.value ? (headTarget.value ? orderName(doc.value, { provider: headTarget.value.provider.id, model: headTarget.value.model }) : cardName(doc.value, head.value)) : "名单为空");
const headLabel = computed(() => headTarget.value ? `${headName.value}，来自组 ${headTarget.value.group.name || headTarget.value.group.id}` : headName.value);
const headService = computed(() => head.value && "provider" in head.value ? doc.value.providers.find(p => p.id === (head.value as { provider: string }).provider) : headTarget.value?.provider);
const title = computed(() => isNew.value ? edit.value?.intent.name || "新路由" : props.routeId);
const hasChanges = computed(() => !!changes.value?.items.length);
const items = computed(() => { const all = changes.value?.items ?? []; return all.length > 3 ? [...all.slice(0, 3), `还有 ${all.length - 3} 项`] : all; });
const blockText = computed(() => changes.value?.block || (incompatible.value.length ? `名单里 ${incompatible.value.map(p => cardName(doc.value, { provider: p })).join("、")} 不支持 ${modelName(doc.value, modelID.value)}：在目标区域移出或换掉后才能生效。` : ""));
const applyDisabled = computed(() => busy.value || props.disabled || !!blockText.value);
const ordered = computed(() => {
  const cards = pin.value && !list.value.some(c => "provider" in c && c.provider === pin.value) ? [{ provider: pin.value } as Card, ...list.value] : list.value;
  return pin.value ? [...cards].sort((a, b) => Number("provider" in b && b.provider === pin.value) - Number("provider" in a && a.provider === pin.value)) : cards;
});
// The collapsed model strip shows the route's models; the selected one is lit (spec §8.2).
const stripModels = computed(() => (route.value?.models ?? (modelID.value ? [modelID.value] : [])).slice(0, 7).map(id => doc.value.models.find(m => m.id === id)).filter(m => !!m));
function badCard(c: Card) {
  if (route.value?.spec_mode !== undefined) {
    if ("provider" in c) return c.model === undefined;
    const group = doc.value.groups.find(g => g.id === c.group);
    return !group || specModeOf(group) === undefined;
  }
  return "provider" in c && incompatible.value.includes(c.provider);
}
function service(c: Card) { return "provider" in c ? doc.value.providers.find(p => p.id === c.provider) : undefined; }

function setArea(area: DialogArea) { if (!closing.value) active.value = area; }
function request(kind: CloseKind) { if (!busy.value && !closing.value) emit("close", kind); }
function keydown(event: KeyboardEvent) {
  if (event.key === "Escape") { event.preventDefault(); event.stopPropagation(); request("stash"); return; }
  if (event.key !== "Tab" || !root.value) return;
  const els = Array.from(root.value.querySelectorAll<HTMLElement>("button:not(:disabled),input:not(:disabled),select:not(:disabled),[tabindex='0']")).filter(el => !el.closest("[inert]"));
  if (!els.length) return;
  const i = els.indexOf(globalThis.document.activeElement as HTMLElement);
  const next = i < 0 ? event.shiftKey ? els.length - 1 : 0 : (i + (event.shiftKey ? -1 : 1) + els.length) % els.length;
  event.preventDefault(); els[next]?.focus();
}
let fallback: ReturnType<typeof setTimeout> | undefined;
function leave(to: DOMRect) {
  closing.value = true;
  const animation = fly.value ? flip(fly.value, to, reduced, true) : null;
  if (!animation) { emit("closed"); return; }
  const done = () => { clearTimeout(fallback); fallback = undefined; if (closing.value) { closing.value = false; emit("closed"); } };
  fallback = setTimeout(done, 400);
  animation.finished.then(done, done);
}
watch(() => props.leaving, to => { if (to && !closing.value) leave(to); });
onMounted(() => {
  void nextTick(() => {
    if (fly.value) flip(fly.value, props.origin, reduced);
    root.value?.querySelector<HTMLElement>(`[data-dialog-tab="${active.value}"] button`)?.focus({ preventScroll: true });
  });
});
onUnmounted(() => { clearTimeout(fallback); reads.abort(); });
</script>
<template>
  <div class="route-dialog" :class="{ closing, reduced }" :data-route-dialog="routeId" :data-area="active">
    <div class="rd-backdrop" data-dialog-backdrop aria-hidden="true" @click="request('stash')"></div>
    <div ref="root" class="rd-shell" role="dialog" aria-modal="true" :aria-label="`${title} 的模型和目标`" :inert="busy || undefined" @keydown="keydown">
      <div class="rd-bg" aria-hidden="true"></div>
      <div class="rd-head">
        <div class="rd-fade rd-name"><span class="rd-route mono">{{ title }}</span><span class="rd-arr" aria-hidden="true"><svg viewBox="0 0 28 12"><path d="M1 6h24M20 1.5l5 4.5-5 4.5" fill="none" stroke="currentColor" stroke-width="1.6"/></svg></span></div>
        <div ref="fly" class="rd-fly" role="tablist" aria-label="切换编辑区域" :style="{ width: `${Math.round(origin.width)}px` }">
          <RoutePill data-dialog-tab="model" :route="routeId" kind="model" tab :selected="active === 'model' && !closing" :title="model ? modelName(doc, modelID) : '选择模型'" :label="`模型：${model ? modelName(doc, modelID) : '还没选'}`" :tip="model ? modelName(doc, modelID) : '选择模型'" :model="model" :thinking="model ? thinking : undefined" :empty="!model" :disabled="false" @main="setArea('model')" />
          <div class="rd-arr" aria-hidden="true"><svg viewBox="0 0 28 12"><path d="M1 6h24M20 1.5l5 4.5-5 4.5" fill="none" stroke="currentColor" stroke-width="1.6"/></svg></div>
          <RoutePill data-dialog-tab="target" :route="routeId" kind="target" tab :selected="active === 'target' && !closing" :title="headName" :label="`目标：${headLabel}`" :tip="headLabel" :service="headService" :group="!!head && 'group' in head && !headTarget" :group-badge="headTarget?.group" :empty="!head" :bad="!!head && badCard(head)" :badges="{ pin: !!pin, bad: incompatible.length, count: list.length }" :disabled="false" @main="setArea('target')" />
        </div>
        <button class="icon-button rd-x rd-fade" type="button" aria-label="关闭（有修改会暂存）" data-dialog-x @click="request('stash')"><svg viewBox="0 0 12 12" aria-hidden="true"><path d="M2.5 2.5l7 7M9.5 2.5l-7 7" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round"/></svg></button>
      </div>
      <div class="rd-body rd-fade">
        <section class="rd-area" :class="{ on: active === 'model' }" data-area-section="model" aria-label="模型">
          <div class="rd-full left" :inert="active !== 'model' || undefined"><slot name="model" :active="active === 'model'"><ModelArea :flow="flow" :document="document" :route-id="routeId" :recency="recency" /></slot></div>
          <button class="rd-strip" type="button" data-strip="model" :tabindex="active === 'model' ? -1 : 0" :aria-hidden="active === 'model' || undefined" aria-label="展开模型区域" @click="setArea('model')">
            <span class="rd-cap">模型</span>
            <span v-for="m in stripModels" :key="m.id" class="rd-slot model" :class="{ on: m.id === modelID }" :data-strip-model="m.id"><BrandLogo class="rd-logo" type="model" :id="m.id" :name="m.name" /></span>
            <span v-if="!stripModels.length" class="rd-dot" aria-hidden="true">?</span>
          </button>
        </section>
        <section class="rd-area" :class="{ on: active === 'target' }" data-area-section="target" aria-label="目标">
          <div class="rd-full right" :inert="active !== 'target' || undefined"><slot name="target" :active="active === 'target'"><TargetArea :flow="flow" :document="document" :route-id="routeId" :route-protocols="routeProtocols" @incompatible="previewIncompatible = $event" /></slot></div>
          <button class="rd-strip" type="button" data-strip="target" :tabindex="active === 'target' ? -1 : 0" :aria-hidden="active === 'target' || undefined" aria-label="展开目标区域" @click="setArea('target')">
            <span v-for="(c, i) in ordered" :key="cardKey(c)" class="rd-slot" :class="{ bad: badCard(c), pin: 'provider' in c && c.provider === pin }" :data-strip-item="listRowKey(c)">
              <BrandLogo v-if="service(c)" class="rd-logo" type="service" :id="service(c)!.id" :name="service(c)!.name" :preset="service(c)!.preset" :base-url="service(c)!.base_url" /><span v-else class="rd-dot" aria-hidden="true">组</span><span class="rd-n">{{ i + 1 }}</span>
            </span>
            <span class="rd-tries">{{ route?.attempts === -1 ? "无限制" : `试 ${route?.attempts ?? 2} 个` }}</span>
          </button>
        </section>
      </div>
      <div class="rd-foot rd-fade" role="group" :aria-label="`${title} · 模型和目标`">
        <div class="rd-sum" aria-live="polite"><b>{{ isNew ? '新建路由' : `${title} · 模型和目标` }}</b><span class="muted"> · {{ hasChanges ? '待生效' : '没有修改' }}</span>
          <ul v-if="items.length" class="chg"><li v-for="item in items" :key="item">{{ item }}</li></ul>
          <p v-for="w in changes?.warnings" :key="w" class="w">{{ w }}</p>
          <p v-if="blockText" class="blk" data-block-reason>{{ blockText }}</p>
          <p v-for="n in changes?.notes" :key="n" class="n">{{ n }}</p>
          <p v-if="message" class="bar-hint" role="status">{{ message }}</p>
        </div>
        <div class="rd-btns">
          <button v-if="isNew" class="primary-action" type="button" data-dialog-done @click="request('stash')">完成</button>
          <template v-else-if="hasChanges"><button type="button" :disabled="busy" data-dialog-discard @click="request('discard')">丢弃</button><button type="button" :disabled="busy" data-dialog-stash @click="request('stash')">暂存</button><button class="primary-action" type="button" :data-tone="changes?.warnings.length ? 'danger' : undefined" :disabled="applyDisabled" data-dialog-apply @click="request('apply')">生效</button></template>
          <button v-else type="button" :disabled="busy" data-dialog-close @click="request('stash')">关闭</button>
        </div>
      </div>
    </div>
  </div>
</template>
