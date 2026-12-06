<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from "vue";
import type { ConfigDocument, ConfigLink } from "../control/config-client";
import { declaredLimits } from "../control/config-client";
import type { useRouteDraft } from "../composables/useRouteDraft";
import type { RouteProtocolProjection } from "../transport/opencode-config";
import { ago, brandName, cardName, effThink, fmtK, instanceName, levelNames, modelName, nameError, peakNow, placePanel, providerName, upstream, type Kind } from "../routepure";
import { contentRect } from "../routing/flip";
import RoutePill, { type PillBadges } from "./RoutePill.vue";
import StatusTag from "./StatusTag.vue";
import RouteDialog, { type CloseKind } from "./routing/RouteDialog.vue";
import type { SpotlightRect, SpotlightTarget } from "./RouteSpotlight.vue";

const props = defineProps<{ route?: ConfigLink; document: ConfigDocument; flow: ReturnType<typeof useRouteDraft>; disabled: boolean; now: number; routeProtocols?: readonly RouteProtocolProjection[] | null }>();
const emit = defineEmits<{ 'peak-visible': [visible: boolean]; spotlight: [target: SpotlightTarget] }>();
const { edit, busy, message, local, changes, projected } = props.flow;
const root = ref<HTMLElement>(), panel = ref<"route" | null>(null), confirmDelete = ref(false);
const panelElement = ref<HTMLElement>(), reviewBar = ref<HTMLElement>();
const position = ref<ReturnType<typeof placePanel>>(null), reviewSpace = ref(0);
const dialog = ref<{ area: Kind; origin: DOMRect; leaving: DOMRect | null } | null>(null);
let observer: ResizeObserver | undefined;
const id = computed(() => props.route?.id ?? "new"), isNew = computed(() => !props.route);
const active = computed(() => !!edit.value && (isNew.value ? edit.value.region === "new" : edit.value.region !== "new" && edit.value.id === id.value));
const routeEditing = computed(() => active.value && edit.value?.region === "route"), switchEditing = computed(() => active.value && edit.value?.region === "switch");
const document = computed(() => active.value && projected.value ? projected.value.document : props.document);
const route = computed(() => active.value && projected.value?.route ? projected.value.route : props.route);
const modelID = computed(() => isNew.value ? edit.value?.intent.model ?? "" : route.value?.model ?? "");
const nameValidation = computed(() => nameError(edit.value?.intent.name ?? "", props.document));
const model = computed(() => document.value.models.find(m => m.id === modelID.value));
const thinking = computed(() => effThink(document.value, route.value, modelID.value));
const routing = computed(() => isNew.value ? undefined : props.flow.selection(id.value)?.routing);
// An instance route's primary is the first concrete {provider, model} row, not
// just the provider id; a saved legacy pin is ignored there.
const instanceMode = computed(() => route.value?.spec_mode !== undefined);
// The row shows what Core reports (spec §8.1); a new route shows its draft list head.
const primary = computed(() => isNew.value
  ? (route.value?.route[0] && "provider" in route.value.route[0] ? route.value.route[0].provider : null)
  : instanceMode.value
    ? routing.value?.plan[0]?.provider ?? (route.value?.route[0] && "provider" in route.value.route[0] ? route.value.route[0].provider : null)
    : routing.value?.primary?.provider ?? props.flow.current(id.value));
const provider = computed(() => document.value.providers.find(p => p.id === primary.value));
const headGroup = computed(() => isNew.value && route.value?.route[0] && "group" in route.value.route[0] ? route.value.route[0] : null);
// Same provider with two models must not collapse into one provider-only label.
const primaryModel = computed(() => (instanceMode.value ? routing.value?.plan[0]?.model : undefined)
  ?? routing.value?.plan.find(i => i.provider === primary.value && i.model !== undefined)?.model
  ?? (() => {
    const card = route.value?.route.find(c => "provider" in c && c.provider === primary.value && c.model !== undefined);
    return card && "provider" in card ? card.model : undefined;
  })());
// The actual target keeps its own logo; the plan path says which group it belongs to.
const primaryGroup = computed(() => {
  const r = routing.value;
  if (!r || !primary.value) return null;
  const item = r.plan.find(i => i.provider === primary.value && (primaryModel.value === undefined ? i.model === undefined : i.model === primaryModel.value));
  const id = item ? [...item.source].reverse().find(s => s.kind === "group")?.id : undefined;
  return id ? document.value.groups.find(g => g.id === id) ?? null : null;
});
const groupLabel = computed(() => primaryGroup.value ? primaryGroup.value.name || primaryGroup.value.id : "");
const targetTitle = computed(() => headGroup.value ? cardName(document.value, headGroup.value) : provider.value ? primaryModel.value ? instanceName(document.value, primary.value!, primaryModel.value) : pn(primary.value) : !model.value ? "先选模型" : route.value?.route.length ? pn(primary.value) : "名单为空");
const badges = computed<PillBadges>(() => ({
  pin: !instanceMode.value && !!routing.value?.pin,
  cooling: !!routing.value?.unavailable.some(u => u.reason === "cooling"),
  unavailable: !!routing.value?.unavailable.some(u => u.reason !== "cooling"),
  count: route.value?.route.length ?? 0,
}));
const declared = computed(() => route.value ? declaredLimits(document.value, route.value) : null), oldDeclared = computed(() => props.route ? declaredLimits(props.document, props.route) : null);
const declarationChanged = computed(() => declared.value?.context !== oldDeclared.value?.context || declared.value?.output !== oldDeclared.value?.output);
const limitText = (l: ReturnType<typeof declaredLimits> | null) => l ? `${l.mode === "max" ? "max 可选范围：" : ""}上下文 ${fmtK(l.context)}，由 ${l.contextModels.join('、')} 决定；输出 ${fmtK(l.output)}，由 ${l.outputModels.join('、')} 决定` : "";
const bad = (pid: string | null) => pid && Object.hasOwn(props.flow.unavailable.value, pid) ? props.flow.unavailable.value[pid] : "";
const mn = (mid: string) => modelName(document.value, mid), pn = (pid: string | null) => providerName(document.value, pid);
const pricing = computed(() => provider.value?.preset === "deepseek"), peak = computed(() => peakNow(props.now).peak);
const modelTip = computed(() => model.value ? `${mn(modelID.value)} · 上下文 ${fmtK(model.value.context_limit)} · 输出 ${fmtK(model.value.output_limit)} · 思考程度 ${levelNames[thinking.value.level]}（${thinking.value.source}）` : "选择模型");
const targetTip = computed(() => primary.value ? `${!instanceMode.value && routing.value?.pin ? "置顶 " : "首选 "}${primaryModel.value ? instanceName(document.value, primary.value, primaryModel.value) : pn(primary.value)} · 上游模型名 ${upstream(document.value, primary.value, primaryModel.value ?? modelID.value)}${bad(primary.value) ? ` · 读不到凭据：${bad(primary.value)}` : ""}` : "编辑名单");
let previousFocus: HTMLElement | null = null, lastOpener: HTMLElement | null = null;
function focusCard(kind: string) { void nextTick(() => root.value?.querySelector<HTMLElement>(`[data-card="${kind}"]`)?.focus({ preventScroll: true })); }
function enter(region: "switch" | "route") {
  if (props.disabled && !active.value || busy.value || active.value && edit.value?.region !== region && !isNew.value) return false;
  if (!active.value) { previousFocus = globalThis.document.activeElement as HTMLElement; if (!props.flow.open(id.value, region)) return false; }
  return true;
}
const regionRect = () => { const region = root.value?.querySelector<HTMLElement>(".region"); return region ? contentRect(region) : new DOMRect(); };
function openDialog(area: Kind) {
  if (dialog.value || (isNew.value ? !active.value : !enter("switch"))) return;
  lastOpener = globalThis.document.activeElement as HTMLElement;
  dialog.value = { area, origin: regionRect(), leaving: null };
}
function closeDialog() { if (dialog.value && !dialog.value.leaving) dialog.value = { ...dialog.value, leaving: regionRect() }; }
function dialogClose(kind: CloseKind) {
  if (isNew.value) { closeDialog(); return; }
  if (kind === "apply") void props.flow.apply(); else props.flow.exit(kind === "discard");
}
function dialogClosed() {
  dialog.value = null;
  void nextTick(() => { const back = active.value ? lastOpener : previousFocus ?? lastOpener; if (back?.isConnected && !back.closest("[inert]")) back.focus({ preventScroll: true }); else lastOpener?.focus({ preventScroll: true }); });
}
function openPanel() {
  if (!enter("route")) return;
  if (panel.value) { closePanel(); return; }
  lastOpener = globalThis.document.activeElement as HTMLElement; panel.value = "route"; confirmDelete.value = false;
  void nextTick(() => { panelElement.value?.querySelector<HTMLElement>(".x")?.focus(); layout(); });
}
function closePanel() { panel.value = null; confirmDelete.value = false; focusCard("route"); }
function remove(value: string) {
  if (!edit.value || busy.value || value === props.route?.model) return;
  const values = edit.value.intent.removeModels ?? [];
  edit.value.intent.removeModels = values.includes(value) ? values.filter(x => x !== value) : [...values, value];
}
function resume(region: "route" | "switch") { if (region === "route") { if (enter("route")) openPanel(); } else openDialog("target"); }
function stashLabel(region: "route" | "switch") {
  const st = local.value.stash[`${id.value}:${region}`]; if (!st) return "";
  const d = st.intent, removed = d.removeModels?.length ?? 0, thinking = Object.keys(d.local ?? {}).length + Object.keys(d.global ?? {}).length;
  const parts = [d.model ? `改用 ${mn(d.model)}` : "", d.spec_mode ? `转换为 ${d.spec_mode} 实例语义` : "", d.route ? "改名单" : "", d.attempts !== undefined ? `最多尝试 ${d.attempts === -1 ? "无限制" : `${d.attempts} 次`}` : "", d.pin !== undefined ? d.pin ? `置顶 ${pn(d.pin)}` : "恢复名单顺序" : "", removed ? `移除 ${removed} 项` : "", thinking ? `思考程度 ${thinking} 处` : ""].filter(Boolean);
  return `暂存 · 未生效：${parts.join("，")} · ${ago(st.at)}`;
}
async function copyModel() { await props.flow.copy(`sluice/${id.value}`); }
function frameKey(event: KeyboardEvent) {
  if (!active.value || dialog.value) return;
  if (event.key === "Escape") {
    event.preventDefault(); event.stopPropagation(); if (busy.value) return;
    if (panel.value) closePanel(); else props.flow.exit();
  }
  if (event.key === "Tab") {
    const elements = Array.from(root.value?.querySelectorAll<HTMLElement>("button:not(:disabled),input:not(:disabled),select:not(:disabled),[tabindex='0']") ?? []).filter(el => !el.closest("[inert]"));
    if (!elements.length) return;
    const index = elements.indexOf(globalThis.document.activeElement as HTMLElement), target = index < 0 ? event.shiftKey ? elements.length - 1 : 0 : (index + (event.shiftKey ? -1 : 1) + elements.length) % elements.length;
    event.preventDefault(); elements[target]?.focus();
  }
}
function borderSize(element: HTMLElement) {
  // Used border-box sizes exclude absolute overflow and entrance-animation transforms.
  const css = getComputedStyle(element);
  return { width: Math.ceil(parseFloat(css.width)) || element.offsetWidth, height: Math.ceil(parseFloat(css.height)) || element.offsetHeight };
}
function publishSpotlight(focus?: SpotlightRect, instant = false) {
  if (!active.value || !root.value || switchEditing.value) return;
  const element = isNew.value ? root.value : root.value.querySelector<HTMLElement>(".rcell");
  if (!element) return;
  const rect = element.getBoundingClientRect();
  const group = { x: rect.left - 2, y: rect.top - 2, width: rect.width + 4, height: rect.height + 4, radius: 16 };
  if (isNew.value) {
    const review = reviewBar.value?.getBoundingClientRect();
    const left = Math.min(group.x, review?.left ?? group.x) - 6, top = Math.min(group.y, review?.top ?? group.y) - 6;
    const right = Math.max(group.x + group.width, review?.right ?? 0) + 6, bottom = Math.max(group.y + group.height, review?.bottom ?? 0) + 6;
    const frame = { x: left, y: top, width: right - left, height: bottom - top, radius: 20 };
    emit("spotlight", { group: frame, focus: focus ?? frame, frame, instant });
  } else emit("spotlight", { group, focus: focus ?? group, instant });
}
function layout(event?: Event) {
  if (!active.value) return;
  const space = reviewBar.value?.offsetHeight ?? 0;
  if (space !== reviewSpace.value) { reviewSpace.value = space; void nextTick(layout); return; }
  publishSpotlight(undefined, !!event);
  if (!panelElement.value || !panel.value) return;
  const anchor = root.value?.querySelector<HTMLElement>(`[data-card="route"]`); if (!anchor) return;
  position.value = placePanel(anchor.getBoundingClientRect(), borderSize(panelElement.value), { width: innerWidth, height: innerHeight }, "right");
}
function panelStyle(p: ReturnType<typeof placePanel>) { return p ? { left: `${p.left}px`, top: `${p.top}px`, width: `${p.width}px`, "--caret": `${p.caret}px` } : {}; }
watch([panel, confirmDelete, () => changes.value?.items.join("|")], () => { void nextTick(layout); });
watch(active, value => {
  if (!value) { panel.value = null; closeDialog(); if (!dialog.value) void nextTick(() => { if (previousFocus?.isConnected) previousFocus.focus(); else lastOpener?.focus(); }); }
  else void nextTick(() => { if (isNew.value) root.value?.querySelector<HTMLInputElement>("[data-route-name]")?.focus(); layout(); });
});
watch(dialog, value => emit("peak-visible", !!value && pricing.value));
onMounted(() => { addEventListener("resize", layout); addEventListener("scroll", layout, true); if (typeof ResizeObserver !== "undefined") { observer = new ResizeObserver(() => layout()); if (root.value) observer.observe(root.value); } if (isNew.value) void nextTick(() => { root.value?.querySelector<HTMLInputElement>("[data-route-name]")?.focus(); layout(); }); });
onUnmounted(() => { removeEventListener("resize", layout); removeEventListener("scroll", layout, true); observer?.disconnect(); });
</script>
<template>
  <div ref="root" class="row" :class="{ 'new-row': isNew, framed: isNew && active, 'dialog-open': !!dialog }" :data-row="id" :data-model-id="modelID" :data-provider-id="primary" :inert="!!edit && !active || undefined" :style="isNew && active ? { marginTop: `${reviewSpace + 12}px` } : undefined" :data-route-frame="isNew && active ? '' : undefined" @keydown="frameKey">
    <div class="rcell" :class="{ framed: routeEditing, stashed: local.stash[`${id}:route`] && !routeEditing }" :inert="switchEditing || undefined" :data-route-frame="routeEditing ? '' : undefined">
      <button v-if="!active && local.stash[`${id}:route`]" class="legend" :data-resume="`${id}:route`" @click="resume('route')">{{ stashLabel('route') }}</button>
      <div v-if="isNew && edit" class="cell">
        <div class="pill name-card"><input v-model="edit.intent.name" data-route-name name="id" aria-label="路由名字" aria-describedby="route-name-error route-name-preview" placeholder="路由名字，比如 tester" maxlength="40" autocomplete="off" autocapitalize="off" autocorrect="off" spellcheck="false" :disabled="busy"></div>
        <p id="route-name-preview" class="addr">OpenCode 里的模型：sluice/{{ edit.intent.name || '名字' }}</p><p id="route-name-error" class="err" aria-live="polite">{{ nameValidation }}</p><p v-if="local.deleted.includes(edit.intent.name ?? '')" class="small">这个名字删除过。重建后，绑着它的旧 OpenCode 会话会直接恢复。</p>
      </div>
      <RoutePill v-else :route="id" kind="route" :title="id" :label="`${id}：查看路由设置`" :tip="`OpenCode 里的模型：sluice/${id}`" :disabled="disabled || busy" :changed="routeEditing && !!changes?.items.length" @main="openPanel" />
      <div v-if="routeEditing" class="bar-anchor"><slot name="bar" /></div>
    </div>
    <div class="arr" aria-hidden="true"><svg viewBox="0 0 28 12"><path d="M1 6h24M20 1.5l5 4.5-5 4.5" fill="none" stroke="currentColor" stroke-width="1.6"/></svg></div>
    <div class="region" :class="{ stashed: local.stash[`${id}:switch`] && !switchEditing }" :inert="routeEditing || undefined">
      <button v-if="!active && local.stash[`${id}:switch`]" class="legend" :data-resume="`${id}:switch`" @click="resume('switch')">{{ stashLabel('switch') }}</button>
      <RoutePill :route="id" kind="model" :title="model ? mn(modelID) : '选择模型'" :label="`${isNew ? '新路由' : id} 的模型：${model ? mn(modelID) : '选择模型'}，思考程度 ${levelNames[thinking.level]}，点击编辑模型和目标`" :model="model" :thinking="model ? thinking : undefined" :tip="modelTip" :disabled="disabled || busy" :empty="!model" @main="openDialog('model')" />
      <div class="arr" aria-hidden="true"><svg viewBox="0 0 28 12"><path d="M1 6h24M20 1.5l5 4.5-5 4.5" fill="none" stroke="currentColor" stroke-width="1.6"/></svg></div>
      <RoutePill :route="id" kind="target" :group="!!headGroup" :group-badge="primaryGroup ?? undefined" :service="provider" :title="targetTitle" :label="`${id} 的目标：${targetTitle}${groupLabel ? `，来自组 ${groupLabel}` : ''}，点击编辑名单`" :tip="targetTip" :disabled="disabled || busy || !model" :peak="pricing && peak" :empty="!primary && !headGroup" :bad="!!bad(primary)" :badges="badges" @main="openDialog('target')" />
    </div>
    <div v-if="active && !switchEditing" ref="reviewBar" class="bar" :class="{ 'route-bar': routeEditing }" :style="{ bottom: '100%' }" role="group" :aria-label="`${id} · ${routeEditing ? '路由设置' : '新建路由'}`">
      <div class="bar-text"><b>{{ isNew ? '新建路由' : `${id} · 路由设置` }}</b><span class="muted"> · {{ changes?.items.length || isNew ? '待生效' : '没有修改' }}</span><ul v-if="changes?.items.length" class="chg"><li v-for="item in changes.items" :key="item">{{ item }}</li></ul><p v-for="warning in changes?.warnings" :key="warning" class="w">{{ warning }}</p><p v-for="note in changes?.notes" :key="note" class="n">{{ note }}</p><p v-if="changes?.block" class="blk">{{ changes.block }}</p><p v-if="message" class="bar-hint" role="status">{{ message }}</p></div>
      <div class="bar-btns"><template v-if="isNew || changes?.items.length"><button :disabled="busy" @click="flow.exit(true)">丢弃</button><button :disabled="busy" @click="flow.exit()">暂存</button><button class="primary-action" :data-tone="changes?.warnings.length ? 'danger' : undefined" :disabled="busy || disabled || !!changes?.block" @click="flow.apply()">{{ isNew ? '创建' : '生效' }}</button></template><button v-else :disabled="busy" @click="flow.exit()">关闭</button></div>
    </div>
    <div v-if="active && panel" ref="panelElement" class="dpanel in" :inert="busy || undefined" data-kind="route" :data-place="position?.side ?? 'right'" :style="panelStyle(position)" role="dialog" :aria-label="`${id} 的路由设置`">
      <div class="dp-scroll"><div class="dh"><div class="dh-t"><h2>{{ id }}</h2></div><button class="icon-button x" aria-label="收起详细配置" :disabled="busy" @click="closePanel">×</button></div>
        <template v-if="props.route"><div class="f"><span class="fl">OpenCode 里的模型</span><span class="copyrow"><code>sluice/{{ id }}</code><button data-size="sm" @click="copyModel">复制</button></span></div><div class="f"><span class="fl">宣告的上限 {{ declarationChanged ? '（生效后）' : '' }}</span>{{ limitText(declared) }}</div><div class="f"><span class="fl">模型列表</span><ul class="mini"><li v-for="value in props.route.models" :key="value" :class="{ gone: edit?.intent.removeModels?.includes(value) }"><span class="nm">{{ brandName(document.models.find(m => m.id === value) ?? { id: value, name: value }).short }}</span><StatusTag v-if="value === props.route.model">当前</StatusTag><button v-else class="icon-button rm" data-tone="danger" :disabled="busy" :aria-label="`把 ${mn(value)} 移出列表`" @click="remove(value)">{{ edit?.intent.removeModels?.includes(value) ? '撤销' : '×' }}</button></li></ul></div><p class="small">要添加模型，点流水线上的模型卡，在浮窗里选。</p><div class="f"><template v-if="confirmDelete"><p>删除后，绑在 {{ id }} 上的 OpenCode 会话再发消息会报错；新建同名路由即可恢复。</p><div class="btnrow"><button data-size="sm" :disabled="busy" @click="confirmDelete = false">取消</button><button class="primary-action" data-tone="danger" data-size="sm" :disabled="busy || disabled" data-delete-confirm @click="flow.apply(true)">删除 {{ id }}</button></div></template><template v-else><button class="danger-outline" data-size="sm" data-delete-route :disabled="busy" @click="confirmDelete = true">删除路由…</button><p class="small">删除马上生效，不经过框上的生效按钮。</p></template></div></template>
      </div>
    </div>
    <RouteDialog v-if="dialog" :route-id="id" :area="dialog.area" :origin="dialog.origin" :leaving="dialog.leaving" :flow="flow" :document="props.document" :disabled="disabled" :route-protocols="routeProtocols" @close="dialogClose" @closed="dialogClosed" />
  </div>
</template>
