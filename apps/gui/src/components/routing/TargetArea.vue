<script setup lang="ts">
import { computed, nextTick, onUnmounted, ref, shallowRef } from "vue";
import { listRowKey, MAX_ROUTE, reachableGroups, reachableProviders, reachesLegacyAllocation, specModeOf, type Card, type ConfigDocument, type PolicyGroup, type SpecMode } from "../../control/config-client";
import type { RoutePreview } from "../../control/routing-decode";
import { routingExtensions } from "../../control/routing-extensions";
import type { useRouteDraft } from "../../composables/useRouteDraft";
import { cardName, INSTANCE_TRIAL_NOTE, instanceSpecLabel, modelName, nameError, offers, providerName } from "../../routepure";
import { addCard, cardKey, modelsFor, moveCard, notParticipating, pinChoices, removeCard } from "../../routing/list-edit";
import { firstTry, groupTargetFor, markOrder, orderName, sourceText, whenLabel } from "../../routing/order";
import { candidateProtocol, groupProtocolSummary, protocolBadgeTitle, protocolLabel, resolveRouteProtocol, routeProtocolLabel } from "../../routing/protocol";
import type { RouteProtocolProjection } from "../../transport/opencode-config";
import BrandLogo from "../BrandLogo.vue";
import ActualOrder from "./ActualOrder.vue";
import ProtocolBadge from "./ProtocolBadge.vue";
import SegmentedControl from "../SegmentedControl.vue";
import StatusTag from "../StatusTag.vue";

const props = defineProps<{ flow: ReturnType<typeof useRouteDraft>; document: ConfigDocument; routeId: string; debounce?: number; routeProtocols?: readonly RouteProtocolProjection[] | null }>();
const emit = defineEmits<{ incompatible: [providers: string[]] }>();
const { edit, busy, projected, capabilitiesReady, capabilityReason, unlimitedAttemptsSupported } = props.flow;
const isNew = computed(() => edit.value?.region === "new");
const base = computed(() => isNew.value ? undefined : props.document.links.find(l => l.id === props.routeId));
const doc = computed(() => projected.value?.document ?? props.document);
const link = computed(() => projected.value?.route ?? base.value);
const list = computed<Card[]>(() => link.value?.route ?? []);
const attempts = computed(() => link.value?.attempts ?? 2);
const savedTimeout = computed(() => link.value?.first_token_timeout ?? { mode: "inherit" as const });
const globalTimeout = computed(() => props.document.first_token_timeout ?? { enabled: false, seconds: 45, large_request_tokens: 200000 });
const timeout = computed(() => edit.value?.intent.first_token_timeout === undefined ? savedTimeout.value : edit.value.intent.first_token_timeout ?? { mode: "inherit" as const });
const timeoutSeconds = computed(() => {
  const value = timeout.value;
  if (value.mode === "custom") return value.seconds;
  if (savedTimeout.value.mode === "custom") return savedTimeout.value.seconds;
  return globalTimeout.value.seconds;
});
function setTimeoutMode(value: string) {
  const e = edit.value; if (!e || busy.value) return;
  if (value === "inherit") e.intent.first_token_timeout = null;
  else if (value === "off") e.intent.first_token_timeout = { mode: "off" };
  else if (value === "custom") e.intent.first_token_timeout = { mode: "custom", seconds: timeoutSeconds.value };
}
function setTimeoutSeconds(value: string) {
  const e = edit.value; if (!e || busy.value) return;
  const seconds = Number(value);
  if (Number.isSafeInteger(seconds) && seconds >= 5 && seconds <= 600) e.intent.first_token_timeout = { mode: "custom", seconds };
  else e.intent.first_token_timeout = { mode: "custom", seconds: Number.NaN as unknown as number };
}
const model = computed(() => link.value?.model ?? edit.value?.intent.model ?? "");
// A create draft has no saved route yet, so it must not borrow a projection
// that happens to use the same placeholder id.
const routeProtocol = computed(() => isNew.value ? null : resolveRouteProtocol(doc.value, link.value, props.routeProtocols));
const routeProtocolName = computed(() => routeProtocol.value ? routeProtocolLabel(routeProtocol.value) : "");
// A new route starts on the explicit min instance plane. An existing link
// keeps its saved spec_mode; undefined means the un-converted legacy plane.
// Allocation routes keep their separate scheduler mode and are not touched here.
const specMode = computed<SpecMode | undefined>(() => {
  if (!isNew.value) return link.value?.spec_mode;
  const chosen = edit.value?.intent.spec_mode;
  return chosen === null ? undefined : chosen ?? "min";
});
const instanceMode = computed(() => specMode.value !== undefined);
const pin = computed(() => isNew.value || instanceMode.value ? null : projected.value?.pin ?? null);
const livePin = computed(() => isNew.value || instanceMode.value ? null : props.flow.pinned(props.routeId));
const name = computed(() => isNew.value ? edit.value?.intent.name || "新路由" : props.routeId);
// A new route previews under a stand-in id until its name is valid.
const previewId = computed(() => !isNew.value ? props.routeId : !nameError(edit.value?.intent.name ?? "", props.document) ? edit.value!.intent.name! : "new-route");
const preview = shallowRef<RoutePreview | null>(null);
const picker = ref(false), query = ref("");
const mn = computed(() => modelName(doc.value, model.value));
const pn = (p: string) => providerName(doc.value, p);

// Reordering (or adding an instance card to) a legacy list prepares the explicit
// conversion draft. Nothing is written until 生效; cancelling keeps the saved
// legacy declaration. Provider-only cards stay unresolved until the user picks
// a model for each of them.
function setList(next: Card[], convert = false) {
  const e = edit.value; if (!e || busy.value) return;
  if (convert && base.value && base.value.spec_mode === undefined && e.intent.spec_mode === undefined && !reachesLegacyAllocation(doc.value, next)) e.intent.spec_mode = "min";
  if (base.value && next.map(cardKey).join("|") === base.value.route.map(cardKey).join("|")) delete e.intent.route; else e.intent.route = next.map(c => ({ ...c }));
}
const attemptsAllowed = computed(() => capabilitiesReady.value);
const attemptOptions = computed(() => {
  const options = [1, 2, 3, 4].map(n => ({
    value: String(n), label: `${n} 个`, disabled: !attemptsAllowed.value,
    attrs: { "data-attempts": String(n), title: attemptsAllowed.value ? undefined : capabilityReason.value },
  }));
  if (unlimitedAttemptsSupported.value) options.push({
    value: "-1", label: "无限制", disabled: !attemptsAllowed.value,
    attrs: { "data-attempts": "-1", title: attemptsAllowed.value ? undefined : capabilityReason.value },
  });
  return options;
});
function setAttempts(n: number) { const e = edit.value; if (!e || busy.value || !attemptsAllowed.value || n === -1 && !unlimitedAttemptsSupported.value) return; if (base.value?.attempts === n) delete e.intent.attempts; else e.intent.attempts = n; }
// Once prepared, a legacy list cannot be switched back inside the draft;
// close/discard is the explicit cancel. This keeps a reorder from silently
// reverting to legacy semantics.
function setSpecMode(value: string) {
  const e = edit.value; if (!e || busy.value) return;
  // New lists default to min; legacy stays an explicit authoring choice so a
  // new route can still target main's allocation groups.
  if (isNew.value) { if (value === "legacy") e.intent.spec_mode = null; else if (value === "min" || value === "max") { if (value === "min") delete e.intent.spec_mode; else e.intent.spec_mode = value; } return; }
  if (value !== "min" && value !== "max") return;
  if (base.value?.spec_mode === value) delete e.intent.spec_mode; else e.intent.spec_mode = value;
}
function assignModel(i: number, value: string) {
  const c = list.value[i]; if (!c || !("provider" in c) || !value) return;
  setList(list.value.map((card, at) => at === i ? { ...c, model: value } : card));
}
function setPin(p: string | null) { const e = edit.value; if (!e || busy.value || instanceMode.value) return; if (p === livePin.value) delete e.intent.pin; else e.intent.pin = p; picker.value = false; }

const marks = computed(() => preview.value ? markOrder(preview.value, null, "now") : []);
const head = computed(() => {
  if (pin.value) return { name: pn(pin.value), source: preview.value?.next_change?.state === "known" ? `${whenLabel(preview.value.next_change.at!)} 名单变化时自动恢复` : "一直保持，直到你恢复" };
  const first = firstTry(marks.value);
  if (first) return { name: orderName(doc.value, first), source: sourceText(doc.value, first.source) };
  const card = list.value[0];
  return { name: card ? cardName(doc.value, card) : "名单为空", source: card ? "名单第 1 项 · 顺序即尝试优先级" : "加入实例后才能用" };
});
const staged = computed(() => edit.value?.intent.pin !== undefined && edit.value.intent.pin !== livePin.value);
const choices = computed(() => { const inList = new Set(reachableProviders(doc.value, list.value)); return pinChoices(doc.value, model.value).map(p => ({ id: p, outside: !inList.has(p) })); });
const pickerHint = computed(() => `临时改用哪个？只影响 ${name.value}，名单不变；名单外的也可以选。${preview.value?.next_change?.state === "known" ? `${whenLabel(preview.value.next_change.at!)} 名单变化时自动恢复。` : "会一直保持，直到你恢复。"}`);
const cooling = computed(() => instanceMode.value ? [] : (preview.value?.cooling_now ?? []).filter(c => reachableProviders(doc.value, list.value).includes(c.provider)));

const groupOf = (c: Card) => "group" in c ? doc.value.groups.find(g => g.id === c.group) : undefined;
// Any branch, including a nested rule/default branch, can reach an allocation
// group. Static reachability keeps the order wording honest even when the
// current schedule does not select that branch.
const hasAllocationGroup = computed(() => {
  const reachable = new Set(reachableGroups(doc.value, list.value));
  return doc.value.groups.some(group => group.kind === "allocation" && reachable.has(group.id));
});
const kindText = (g: PolicyGroup) => g.kind === "failover" ? "故障转移组" : g.kind === "allocation" ? specModeOf(g) === undefined ? "分配组" : "实例分配组" : "规则组";
const groupKind = (c: Card) => { const g = groupOf(c); return g ? kindText(g) : ""; };
const serviceOf = (c: Card) => "provider" in c ? doc.value.providers.find(p => p.id === c.provider) : undefined;
// A group card keeps its group row and controls; the live plan only supplies
// the actual target logo and the group corner that the row pill already shows.
const routing = computed(() => props.flow.selection(props.routeId)?.routing);
const targetOf = (c: Card) => "group" in c ? groupTargetFor(doc.value, routing.value?.plan, c.group) : null;
// The group keeps the row's identity and controls; the name is its actual
// target, in the same format as the pipeline target pill.
const nameOf = (c: Card) => { const t = targetOf(c); return t ? orderName(doc.value, { provider: t.provider.id, model: t.model }) : cardName(doc.value, c); };
// The route protocol comes only from the OpenCode projection. A candidate keeps
// the wire it actually sends; a group badge summarizes only unsupported members.
function rowProtocol(c: Card) {
  if (!routeProtocol.value || !("provider" in c)) return null;
  const candidate = candidateProtocol(doc.value, c, link.value?.model ?? model.value, routeProtocol.value);
  if (!candidate || candidate.supported) return null;
  return { label: protocolLabel(candidate.protocol), title: protocolBadgeTitle(nameOf(c), candidate.protocol, routeProtocol.value) };
}
function groupBadge(c: Card) {
  const group = groupOf(c);
  if (!group || !routeProtocol.value) return null;
  return groupProtocolSummary(doc.value, group, link.value?.model ?? model.value, routeProtocol.value);
}
const unsupported = (c: Card) => reachableProviders(doc.value, [c]).filter(p => doc.value.providers.some(x => x.id === p) && !offers(doc.value, p, model.value));
const specOf = (c: Card) => "provider" in c && c.model !== undefined ? instanceSpecLabel(doc.value, c.provider, c.model) : null;
function summary(c: Card) {
  const g = groupOf(c); if (!g) return "";
  if (g.kind === "failover" || g.kind === "allocation") return g.members.map(m => cardName(doc.value, m)).join(" → ");
  return [...g.rules.map(r => `如果 ${doc.value.schedules.find(s => s.id === r.if)?.name ?? r.if} → ${cardName(doc.value, r.then)}`), `否则 → ${cardName(doc.value, g.else)}`].join("；");
}
function nowLine(i: number) { const ps = (preview.value?.order ?? []).filter(it => it.source[0]?.kind === "route" && it.source[0].index === i).map(it => orderName(doc.value, it)); return ps.length ? `现在 → ${ps.join(" → ")}` : ""; }
function badText(c: Card) {
  if ("provider" in c) {
    const service = serviceOf(c);
    if (!service) return "提供商已不存在";
    if (instanceMode.value && !c.model) return "还没选具体模型，选好后才能保存";
    if (c.model !== undefined && !offers(doc.value, c.provider, c.model)) return "这个提供商没有声明该模型";
    if (!instanceMode.value && c.model !== undefined) return "legacy 名单不能直接放实例成员";
    if (instanceMode.value) return "";
    const bad = unsupported(c); return bad.length ? `不支持 ${mn.value}，移出或换掉后才能生效` : "";
  }
  const g = groupOf(c);
  if (!g) return "已不存在";
  if (instanceMode.value && specModeOf(g) === undefined) return g.kind === "allocation" ? "这是旧分配组，不能放进实例名单；要在新名单里使用它，请先把它改为实例分配组" : "这是未转换的 legacy 组，不能放进实例名单";
  if (!instanceMode.value && specModeOf(g) !== undefined) return g.kind === "allocation" ? "这是实例分配组，不能放进 legacy 名单" : "这是实例组，不能放进 legacy 名单";
  if (instanceMode.value) return "";
  const bad = unsupported(c);
  return bad.length ? `组里 ${bad.map(pn).join("、")} 不支持 ${mn.value}` : "";
}
const modelOptions = (c: Card, i: number) => "provider" in c ? modelsFor(doc.value, c.provider).map(id => ({ id, taken: list.value.some((other, at) => at !== i && "provider" in other && other.provider === c.provider && other.model === id) })) : [];
const modeNote = computed(() => specMode.value === undefined
  ? "legacy：未转换的旧名单，仍按公共模型解析。拖动排序或选 min/max 会准备转换；保存后才生效，取消不转换。"
  : specMode.value === "max"
    ? "max：公布各成员逐项上限的可选范围，不代表某一个成员同时支持这些上限的组合；请求仍由当前命中的同一个实例完整承接。"
    : "min：公布各成员逐项下限（能力取交集），从上到下尝试。");
const pool = computed(() => notParticipating(doc.value, list.value, query.value, specMode.value).map(c => ({ card: c, ok: !badText(c), note: "group" in c ? groupKind(c) : "" }))
  .sort((a, b) => Number(b.ok) - Number(a.ok)));
const full = computed(() => list.value.length >= MAX_ROUTE);

// Keyboard: Alt+↑/↓ moves the focused card, Delete removes it, ↑/↓ moves focus.
const listEl = ref<HTMLElement>();
function focusRow(i: number) { void nextTick(() => listEl.value?.querySelectorAll<HTMLElement>("[data-list-row]")[i]?.focus()); }
function move(i: number, to: number) {
  if (i === to || to < 0 || to >= list.value.length) return;
  setList(moveCard(list.value, i, to), true); focusRow(to);
}
function remove(i: number) { setList(removeCard(list.value, i)); if (list.value.length) focusRow(Math.min(i, list.value.length - 1)); }
function rowKey(event: KeyboardEvent, i: number) {
  if (event.target !== event.currentTarget) return;
  if (event.key === "ArrowUp" || event.key === "ArrowDown") {
    event.preventDefault();
    const to = i + (event.key === "ArrowUp" ? -1 : 1);
    if (event.altKey) move(i, to); else focusRow(to);
  } else if (event.key === "Delete" || event.key === "Backspace") { event.preventDefault(); remove(i); }
}

// Pointer dragging without a library (spec §8.5): reorder rows or drop a pool card in.
const drag = ref<{ from: number | null; card: Card; over: number | null } | null>(null);
function overIndex(y: number, x: number): number | null {
  const box = listEl.value?.getBoundingClientRect();
  if (!box || y < box.top - 24 || y > box.bottom + 24 || x < box.left || x > box.right) return null;
  return Array.from(listEl.value!.querySelectorAll<HTMLElement>("[data-list-row]")).filter(r => { const b = r.getBoundingClientRect(); return b.top + b.height / 2 < y; }).length;
}
function onMove(e: PointerEvent) { if (drag.value) drag.value = { ...drag.value, over: overIndex(e.clientY, e.clientX) }; }
function onUp() {
  const d = drag.value; stop();
  if (!d || d.over === null) return;
  if (d.from === null) { if (!full.value) setList(addCard(list.value, d.card, d.over), "provider" in d.card && d.card.model !== undefined); return; }
  move(d.from, d.over > d.from ? d.over - 1 : d.over);
}
function stop() { drag.value = null; removeEventListener("pointermove", onMove); removeEventListener("pointerup", onUp); removeEventListener("pointercancel", stop); }
function start(e: PointerEvent, from: number | null, card: Card) {
  if (e.button !== 0 || busy.value) return;
  e.preventDefault(); drag.value = { from, card, over: from };
  addEventListener("pointermove", onMove); addEventListener("pointerup", onUp); addEventListener("pointercancel", stop);
}
onUnmounted(stop);
function onPreview(r: RoutePreview | null) { preview.value = r; }
</script>
<template>
  <div class="target-area" :class="{ dragging: !!drag }">
    <div class="ta-head">
      <div class="ta-title"><h2>目标</h2>
        <p class="ta-now" data-target-now><svg v-if="pin" class="ta-pin" viewBox="0 0 16 16" aria-hidden="true"><path d="M5.5 2h5M6.5 2l-.5 4.5L3.5 9h9L10 6.5 9.5 2M8 9v5" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></svg><span class="muted">{{ pin ? '置顶' : '现在走' }}</span> <b>{{ head.name }}</b> <span class="muted">· {{ head.source }}</span><StatusTag v-if="staged" class="ta-staged">待生效</StatusTag></p>
      </div>
      <div v-if="!isNew && !instanceMode" class="ta-actions">
        <button v-if="pin" type="button" data-restore-order @click="setPin(null)">恢复名单顺序</button>
        <button type="button" :aria-expanded="picker" data-temp-switch @click="picker = !picker">临时改用…</button>
      </div>
    </div>
    <p v-if="instanceMode" class="ta-mode-note" data-instance-note>{{ hasAllocationGroup ? "实例名单包含分配组：分配组内入口按组自身的调度和实时负载决定，不保证按名单顺序；置顶不可用，也不会删除已保存的旧置顶。" : "实例名单按成员顺序尝试；置顶不可用，也不会删除已保存的旧置顶。要优先某个成员，请把它移到前面。" }}</p>
    <p v-if="cooling.length" class="ta-cool">{{ cooling.map(c => pn(c.provider)).join('、') }} 冷却中{{ cooling[0].retry_at ? `（${whenLabel(cooling[0].retry_at)} 恢复）` : "" }}：新请求先跳过，不算尝试次数。</p>
    <div v-if="picker && !isNew && !instanceMode" class="ta-picker">
      <span class="muted">{{ pickerHint }}</span>
      <div role="group" :aria-label="`临时改用：支持 ${mn} 的提供商`" class="ta-chips">
        <button v-for="o in choices" :key="o.id" type="button" class="ta-chip" :aria-pressed="pin === o.id" :data-pin-choice="o.id" @click="setPin(o.id)"><BrandLogo class="ta-clogo" type="service" :id="o.id" :name="doc.providers.find(p => p.id === o.id)?.name" :preset="doc.providers.find(p => p.id === o.id)?.preset" :base-url="doc.providers.find(p => p.id === o.id)?.base_url" /><span>{{ pn(o.id) }}</span><span v-if="o.outside" class="muted">名单外</span></button>
      </div>
      <p v-if="!choices.length" class="muted">没有提供商支持 {{ mn }}。</p>
    </div>
    <div class="ta-cols">
      <div class="ta-main">
        <div class="ta-sub"><h3>名单</h3><span v-if="routeProtocol" class="ta-protocol" data-route-protocol>路由协议 <StatusTag tone="muted" class="ta-protocol-value">{{ routeProtocolName }}</StatusTag><span class="muted">· 来自 opencode 配置</span></span><label class="ta-mode"><span>聚合</span><select data-route-mode :value="specMode ?? 'legacy'" :aria-label="`${name} 的聚合模式`" :disabled="busy" @change="setSpecMode(($event.target as HTMLSelectElement).value)"><option value="legacy" :disabled="instanceMode && !isNew">legacy（未转换）</option><option value="min">min</option><option value="max">max</option></select></label><span class="muted">从上到下依次尝试 · 拖动或用按钮排序 · 选中后 Alt+↑/↓ 也能移动</span></div>
        <p class="ta-mode-note" data-mode-note>{{ modeNote }}</p>
        <p class="ta-mode-note" data-trial-note>{{ INSTANCE_TRIAL_NOTE }}</p>
        <ol ref="listEl" class="ta-list" :aria-label="`${name} 的名单`" data-route-list>
          <li v-for="(c, i) in list" :key="cardKey(c)" class="ta-row" :class="{ bad: !!badText(c), 'drop-before': drag && drag.over === i && drag.from !== i && drag.from !== i - 1, moving: drag?.from === i }" tabindex="0" :aria-label="`第 ${i + 1} 项：${cardName(doc, c)}${badText(c) ? `，${badText(c)}` : ''}`" :data-list-row="listRowKey(c)" @keydown="rowKey($event, i)">
            <span class="ta-grip" aria-hidden="true" data-grip @pointerdown="start($event, i, c)"><svg viewBox="0 0 10 16"><circle cx="2.5" cy="3" r="1.3"/><circle cx="7.5" cy="3" r="1.3"/><circle cx="2.5" cy="8" r="1.3"/><circle cx="7.5" cy="8" r="1.3"/><circle cx="2.5" cy="13" r="1.3"/><circle cx="7.5" cy="13" r="1.3"/></svg></span>
            <span class="ta-n">{{ i + 1 }}</span>
            <span v-if="targetOf(c)" class="ta-logowrap">
              <BrandLogo class="ta-logo" type="service" :id="targetOf(c)!.provider.id" :name="targetOf(c)!.provider.name" :preset="targetOf(c)!.provider.preset" :base-url="targetOf(c)!.provider.base_url" />
              <span class="ta-group-corner" :data-group-corner="targetOf(c)!.group.id" aria-hidden="true"><svg viewBox="0 0 20 20"><rect x="3" y="5" width="10" height="10" rx="2" fill="none" stroke="currentColor" stroke-width="1.6"/><path d="M7 3h8a2 2 0 0 1 2 2v8" fill="none" stroke="currentColor" stroke-width="1.6"/></svg></span>
            </span>
            <span v-else-if="groupOf(c) || 'group' in c" class="ta-gicon" aria-hidden="true"><svg viewBox="0 0 20 20"><rect x="3" y="5" width="10" height="10" rx="2" fill="none" stroke="currentColor" stroke-width="1.6"/><path d="M7 3h8a2 2 0 0 1 2 2v8" fill="none" stroke="currentColor" stroke-width="1.6"/></svg></span>
            <BrandLogo v-else class="ta-logo" type="service" :id="serviceOf(c)?.id ?? ''" :name="serviceOf(c)?.name" :preset="serviceOf(c)?.preset" :base-url="serviceOf(c)?.base_url" />
            <div class="ta-txt"><span class="ta-nm"><span>{{ nameOf(c) }}</span><StatusTag v-if="groupOf(c)" class="ta-kind">{{ groupKind(c) }}<template v-if="groupOf(c)!.kind !== 'allocation'"> · {{ specModeOf(groupOf(c)!) ?? 'legacy' }}</template></StatusTag><StatusTag v-else-if="'group' in c" class="ta-kind bad" tone="danger">已不存在</StatusTag><StatusTag v-if="instanceMode && 'provider' in c && c.model !== undefined" class="ta-kind" data-instance-tag>实例</StatusTag><ProtocolBadge v-if="rowProtocol(c)" :label="rowProtocol(c)!.label" :title="rowProtocol(c)!.title" /><ProtocolBadge v-if="groupBadge(c)" :label="groupBadge(c)!.text" :title="groupBadge(c)!.title" /></span>
              <label v-if="instanceMode && 'provider' in c && !c.model" class="ta-assign"><span>选具体模型</span><select :value="''" :aria-label="`为 ${pn(c.provider)} 选择具体模型`" :disabled="busy" data-pick-model @change="assignModel(i, ($event.target as HTMLSelectElement).value)"><option value="" disabled>请选择…</option><option v-for="m in modelOptions(c, i)" :key="m.id" :value="m.id" :disabled="m.taken">{{ modelName(doc, m.id) }}{{ m.taken ? '（已在名单）' : '' }}</option></select></label>
              <span v-else-if="specOf(c)" class="ta-spec" data-instance-spec>{{ specOf(c)!.explicit ? '独立规格' : '未实体化 · 当前生效' }} · {{ specOf(c)!.text }}</span>
              <span v-if="groupOf(c)" class="muted">{{ summary(c) }}</span><span v-if="groupOf(c) && nowLine(i)" class="ta-nowline">{{ nowLine(i) }}</span>
              <span v-if="badText(c)" class="ta-bad" data-bad-text>{{ badText(c) }}</span></div>
            <div class="ta-btns">
              <button type="button" class="icon-button ta-ico" :aria-label="`把 ${cardName(doc, c)} 上移`" :disabled="i === 0 || busy" data-up @click="move(i, i - 1)"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M8 13V3M4 7l4-4 4 4" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round"/></svg></button>
              <button type="button" class="icon-button ta-ico" :aria-label="`把 ${cardName(doc, c)} 下移`" :disabled="i === list.length - 1 || busy" data-down @click="move(i, i + 1)"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M8 3v10M4 9l4 4 4-4" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round"/></svg></button>
              <button type="button" class="icon-button ta-ico x" data-tone="danger" :aria-label="`把 ${cardName(doc, c)} 移出名单`" :disabled="busy" data-remove @click="remove(i)"><svg viewBox="0 0 12 12" aria-hidden="true"><path d="M2.5 2.5l7 7M9.5 2.5l-7 7" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round"/></svg></button>
            </div>
          </li>
          <li v-if="drag && drag.over === list.length && drag.from !== list.length - 1" class="ta-drop-end" aria-hidden="true"></li>
          <li v-if="!list.length" class="ta-empty muted">名单为空：从下面“不参与”里点 + 或拖进来。</li>
        </ol>
        <div class="ta-pool">
          <div class="ta-sub"><h3>不参与</h3><input v-model="query" class="ta-search" type="search" aria-label="在“不参与”里搜索实例、提供商或组" placeholder="搜索实例、提供商或组" autocomplete="off" spellcheck="false" data-pool-search></div>
          <span class="muted">拖到上面或点 +；放在这里的不会被用到{{ full ? `（名单最多 ${MAX_ROUTE} 项）` : '' }}</span>
          <div class="ta-poolcards">
            <div v-for="p in pool" :key="cardKey(p.card)" class="ta-card" :class="{ off: !p.ok }" :data-pool="listRowKey(p.card)" @pointerdown="p.ok && !full && start($event, null, p.card)">
              <span v-if="'group' in p.card" class="ta-gicon" aria-hidden="true"><svg viewBox="0 0 20 20"><rect x="3" y="5" width="10" height="10" rx="2" fill="none" stroke="currentColor" stroke-width="1.6"/><path d="M7 3h8a2 2 0 0 1 2 2v8" fill="none" stroke="currentColor" stroke-width="1.6"/></svg></span>
              <BrandLogo v-else class="ta-logo" type="service" :id="p.card.provider" :name="serviceOf(p.card)?.name" :preset="serviceOf(p.card)?.preset" :base-url="serviceOf(p.card)?.base_url" />
              <span class="ta-pname">{{ cardName(doc, p.card) }}</span><span class="muted ta-pnote">{{ p.ok ? p.note : badText(p.card) }}</span>
              <button v-if="p.ok" type="button" class="icon-button ta-add" :aria-label="`把 ${cardName(doc, p.card)} 加入名单`" :disabled="full || busy" data-add @pointerdown.stop @click="setList(addCard(list, p.card), 'provider' in p.card && p.card.model !== undefined)"><svg viewBox="0 0 12 12" aria-hidden="true"><path d="M6 2v8M2 6h8" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/></svg></button>
            </div>
          </div>
          <p v-if="!pool.length" class="muted">{{ query.trim() ? `没有匹配「${query}」的提供商或组。` : '所有提供商和组都已经在名单里。' }}</p>
        </div>
      </div>
      <div class="ta-side">
        <div v-if="routingExtensions.first_token_timeout" class="ta-attempts" data-route-timeout>
          <h3>首字超时</h3>
          <select :value="timeout.mode" :disabled="busy" aria-label="这条路由的首字超时" @change="setTimeoutMode(($event.target as HTMLSelectElement).value)">
            <option value="inherit">跟随全局（{{ globalTimeout.enabled ? `${globalTimeout.seconds} 秒` : "关闭" }}）</option>
            <option value="custom">自定义…</option>
            <option value="off">这条路由不启用</option>
          </select>
          <p v-if="timeout.mode === 'custom'" class="ta-mode-note">等首字最多 <input :value="timeoutSeconds" type="number" min="5" max="600" step="1" :disabled="busy" aria-label="这条路由的首字超时（秒）" @input="setTimeoutSeconds(($event.target as HTMLInputElement).value)"> 秒</p>
          <p class="ta-mode-note">名单里的最后一个候选不计时，一直等；超时不冷却。</p>
        </div>
        <div class="ta-attempts"><h3>最多尝试</h3>
          <SegmentedControl class="ta-attempt-choice" size="sm" label="最多尝试几个提供商" :model-value="String(attempts)" :options="attemptOptions" @update:model-value="v => setAttempts(Number(v))" />
          <p class="muted">{{ attempts === 1 ? '只发一次。冷却中的提供商仍会跳过，不算次数。' : attempts === -1 ? '尝试直到名单用尽或遇到不可重试的结果；冷却中的直接跳过，不算次数。' : `最多真正发出 ${attempts} 次；冷却中的直接跳过，不算次数。` }}</p>
        </div>
        <ActualOrder :flow="flow" :doc="doc" :route-id="previewId" :link="link" :pin="pin" :debounce="debounce" :route-protocol="routeProtocol" @result="onPreview" @incompatible="emit('incompatible', $event)" />
      </div>
    </div>
  </div>
</template>
<style scoped>
.target-area { display: flex; flex-direction: column; gap: 14px; }
.target-area.dragging { user-select: none; cursor: grabbing; }
.muted { color: var(--muted-text); font-size: 12px; }
.ta-head { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 8px 12px; }
.ta-title { min-width: 0; } .ta-title h2 { margin: 0; font-size: 15px; }
.ta-now { margin: 2px 0 0; font-size: 13px; overflow-wrap: anywhere; display: flex; align-items: center; flex-wrap: wrap; gap: 4px 6px; } .ta-now b { font-weight: 650; } .ta-now .muted { font-size: 13px; }
.ta-pin { width: 14px; height: 14px; color: var(--ink); }
.ta-staged, .ta-kind { font-size: 11px; font-weight: 600; line-height: 18px; }
.ta-actions { display: flex; flex-wrap: wrap; gap: 6px; }
.ta-cool { margin: 0; padding: 8px 12px; border-radius: 9px; background: var(--warning-surface); color: var(--warning); font-size: 12.5px; }
.ta-picker { display: flex; flex-direction: column; gap: 8px; padding: 10px 12px; border-radius: 12px; background: var(--surface); }
.ta-chips { display: flex; flex-wrap: wrap; gap: 6px; }
.ta-chip { display: inline-flex; align-items: center; gap: 6px; padding: 4px 10px; border: 1px solid var(--border-strong); border-radius: 999px; background: var(--panel); color: var(--ink); font: inherit; font-size: 12.5px; } .ta-chip[aria-pressed="true"] { border-color: var(--control-text); background-color: var(--subtle); color: var(--ink); }
.ta-chip[aria-pressed="true"] :deep(.brand-logo.provider-initial) { background-color: var(--panel); }
.ta-clogo { width: 18px; height: 18px; }
.ta-cols { display: flex; flex-wrap: wrap; gap: 16px 20px; align-items: flex-start; }
.ta-main { flex: 999 1 380px; min-width: 0; display: flex; flex-direction: column; gap: 10px; }
.ta-side { flex: 1 1 250px; min-width: 0; display: flex; flex-direction: column; gap: 14px; }
.ta-sub { display: flex; align-items: baseline; justify-content: space-between; flex-wrap: wrap; gap: 4px 12px; } .ta-sub h3, .ta-attempts h3 { margin: 0; font-size: 13px; font-weight: 650; }
.ta-protocol { display: inline-flex; align-items: center; flex-wrap: wrap; gap: 4px; font-size: 12px; color: var(--muted-text); }
.ta-protocol-value { font-size: 11px; font-weight: 600; line-height: 18px; }
.ta-mode { display: inline-flex; align-items: center; gap: 6px; min-width: 0; font-size: 12px; color: var(--muted-text); } .ta-mode select { min-width: 0; font: inherit; font-size: 12px; }
.ta-mode-note { margin: 0; font-size: 12px; color: var(--muted-text); overflow-wrap: anywhere; }
.ta-assign { display: inline-flex; align-items: center; gap: 6px; font-size: 12px; color: var(--danger); } .ta-assign select { min-width: 0; font: inherit; font-size: 12px; }
.ta-spec { font-size: 11.5px; color: var(--muted-text); overflow-wrap: anywhere; }
.ta-list { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 8px; }
.ta-row { position: relative; display: flex; align-items: center; gap: 10px; padding: 8px 10px; border: 1px solid var(--border); border-radius: 12px; background: var(--panel); }
.ta-row:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 2px; }
.ta-row.bad { border-color: var(--danger); background: var(--danger-surface); } .ta-row.moving { opacity: .5; }
.ta-row.drop-before::before, .ta-drop-end { content: ""; display: block; height: 3px; border-radius: 2px; background: var(--accent-ink); }
.ta-row.drop-before::before { position: absolute; left: 0; right: 0; top: -6px; }
.ta-grip { flex: none; display: flex; color: var(--muted-text); cursor: grab; touch-action: none; padding: 4px 2px; } .ta-grip svg { width: 10px; height: 16px; fill: currentColor; }
.ta-n { flex: none; width: 20px; height: 20px; border-radius: 50%; display: inline-grid; place-items: center; background: var(--accent-surface); color: var(--accent-ink); font-size: 11px; font-weight: 700; }
.ta-gicon { flex: none; width: 26px; height: 26px; border-radius: 7px; display: inline-grid; place-items: center; background: var(--accent-surface); color: var(--accent-ink); } .ta-gicon svg { width: 14px; height: 14px; }
.ta-logowrap { position: relative; flex: none; display: inline-grid; width: 22px; height: 22px; }
.ta-logo { width: 22px; height: 22px; }
.ta-group-corner { position: absolute; right: -4px; bottom: -4px; width: 11px; height: 11px; display: grid; place-items: center; border-radius: 3px; background: var(--accent-surface); color: var(--accent-ink); box-shadow: 0 0 0 1px var(--panel); } .ta-group-corner svg { width: 8px; height: 8px; display: block; }
.ta-txt { flex: 1 1 140px; min-width: 0; display: flex; flex-direction: column; } .ta-nm { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 6px; font-weight: 600; }
.ta-nowline { font-size: 12px; color: var(--ink); overflow-wrap: anywhere; } .ta-bad { font-size: 12px; color: var(--danger); overflow-wrap: anywhere; }
.ta-btns { flex: none; display: flex; gap: 4px; margin-left: auto; }
.ta-ico { width: 28px; height: 28px; } .ta-ico svg { width: 14px; height: 14px; } .ta-ico.x svg { width: 12px; height: 12px; }
.ta-empty { padding: 10px 12px; border: 1px dashed var(--border-strong); border-radius: 12px; }
.ta-pool { display: flex; flex-direction: column; gap: 8px; margin-top: 4px; padding-top: 12px; border-top: 1px dashed var(--border-strong); }
.ta-search { flex: 1 1 160px; max-width: 220px; min-width: 0; box-sizing: border-box; height: 30px; padding: 0 12px; border: 1px solid var(--border); border-radius: 999px; background: var(--panel); color: var(--ink); font: inherit; font-size: 12.5px; } .ta-search:focus { outline: none; border-color: var(--accent-ink); box-shadow: 0 0 0 2px var(--accent-surface); }
.ta-poolcards { display: flex; flex-wrap: wrap; gap: 6px; }
.ta-card { display: inline-flex; align-items: center; gap: 6px; padding: 4px 4px 4px 8px; border: 1px solid var(--border); border-radius: 999px; background: var(--panel); cursor: grab; touch-action: none; } .ta-card.off { cursor: default; opacity: .7; border-style: dashed; padding-right: 10px; }
.ta-card .ta-logo, .ta-card .ta-gicon { width: 20px; height: 20px; } .ta-pname { font-weight: 500; font-size: 12.5px; } .ta-pnote { font-size: 11px; }
.ta-add { width: 24px; height: 24px; } .ta-add svg { width: 12px; height: 12px; }
.ta-attempts { display: flex; flex-direction: column; gap: 8px; } .ta-attempts p { margin: 0; } .ta-attempt-choice { align-self: flex-start; }
</style>
