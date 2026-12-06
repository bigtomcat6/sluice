<script setup lang="ts">
import { computed, onUnmounted, ref, shallowRef, watch } from "vue";
import { configIssues, reachableProviders, ConfigValidationError, type ConfigDocument, type ConfigLink } from "../../control/config-client";
import type { RoutePreview } from "../../control/routing-decode";
import type { RoutingPreviewRequest } from "../../control/routing-client";
import type { useRouteDraft } from "../../composables/useRouteDraft";
import { modelName } from "../../routepure";
import { markOrder, names, nowInstant, orderName, sourceText, whenLabel, type OrderView } from "../../routing/order";
import { candidateProtocol, protocolBadgeTitle, protocolLabel } from "../../routing/protocol";
import type { RouteProtocol } from "../../transport/opencode-config";
import AllocationTree from "./AllocationTree.vue";
import ProtocolBadge from "./ProtocolBadge.vue";
import SegmentedControl from "../SegmentedControl.vue";

// Spec §8.4 "实际顺序": a debounced read-only preview of the draft; only the
// newest request's answer is shown, a late older one is dropped.
const props = defineProps<{ flow: Pick<ReturnType<typeof useRouteDraft>, "preview">; doc: ConfigDocument; routeId: string; link: ConfigLink | undefined; pin: string | null; debounce?: number; clock?: () => Date; routeProtocol?: RouteProtocol | null }>();
const emit = defineEmits<{ result: [preview: RoutePreview | null]; incompatible: [providers: string[]] }>();
const result = shallowRef<RoutePreview | null>(null), error = ref(""), stale = ref(true), view = ref<OrderView>("now");
const now = () => props.clock?.() ?? new Date();
// An instance route never uses a pin: the saved member order is the attempt
// order. A stale pin from before conversion is deliberately ignored, not sent.
const effectivePin = computed(() => props.link?.spec_mode === undefined ? props.pin : null);
const instanceMode = computed(() => props.link?.spec_mode !== undefined);
const request = computed<RoutingPreviewRequest | null>(() => {
  const l = props.link; if (!l) return null;
  const link = { id: props.routeId, models: l.models, model: l.model, ...(l.spec_mode === undefined ? {} : { spec_mode: l.spec_mode }), route: l.route, attempts: l.attempts, ...(l.thinking ? { thinking: l.thinking } : {}) };
  return { at: "", draft: { links: [link], groups: props.doc.groups, schedules: props.doc.schedules }, subject: effectivePin.value ? { route: props.routeId, pin: effectivePin.value } : { route: props.routeId } };
});
const key = computed(() => JSON.stringify(request.value));
let timer: ReturnType<typeof setTimeout> | undefined, seq = 0, ctl: AbortController | undefined;
// Preview is read-only, but a statically impossible draft (allocation and
// instance planes nested on any branch, or a known-unsupported System One
// instance mix) is refused locally with Core's own wording instead of a
// generic transport failure. The save gate and Core remain authoritative.
function localBlock(): string {
  const l = props.link; if (!l) return "";
  // Only issues on this route's own static graph are reported; unrelated
  // problems elsewhere in the document are Core's to flag at save time.
  const relevant = configIssues(props.doc).filter(i =>
    i.includes(`路由 ${props.routeId}`) || i.includes("互嵌") || l.spec_mode !== undefined && i.includes("System One 提供商"));
  return relevant.length ? `实际顺序算不出来：${relevant.join("；")}。` : "";
}
async function run() {
  const req = request.value, mine = ++seq;
  ctl?.abort(); ctl = new AbortController();
  if (!req) { result.value = null; stale.value = false; emit("result", null); return; }
  const blocked = localBlock();
  if (blocked) { result.value = null; stale.value = false; emit("result", null); emit("incompatible", []); error.value = blocked; return; }
  try {
    const r = await props.flow.preview({ ...req, at: nowInstant(now()) }, ctl.signal);
    if (mine !== seq) return;
    if (!("route" in r)) throw new Error("mismatched preview");
    result.value = r.route; error.value = ""; stale.value = false;
    if (view.value === "next" && r.route.next_change?.state !== "known") view.value = "now";
    emit("result", r.route); emit("incompatible", r.route.incompatible);
  } catch (e) {
    if (mine !== seq || (e as Error)?.name === "AbortError") return;
    stale.value = false; result.value = null; emit("result", null);
    error.value = e instanceof ConfigValidationError ? `实际顺序算不出来：${e.field} 有问题，先改好再看。` : "实际顺序暂时算不出来（预览没有成功），不影响编辑和生效。";
  }
}
watch(key, () => { stale.value = true; emit("incompatible", []); clearTimeout(timer); timer = setTimeout(() => void run(), props.debounce ?? 200); }, { immediate: true });
onUnmounted(() => { clearTimeout(timer); ctl?.abort(); seq++; });

const marks = computed(() => result.value && !result.value.allocation ? markOrder(result.value, effectivePin.value, view.value) : []);
const allocation = computed(() => result.value?.allocation ?? null);
const known = computed(() => result.value?.next_change?.state === "known" ? result.value.next_change.at! : null);
const nextAt = computed(() => known.value ? whenLabel(known.value, now()) : "");
const viewOptions = computed(() => [
  { value: "now", label: "现在", attrs: { "data-view": "now" } },
  { value: "next", label: `${nextAt.value} 起`, attrs: { "data-view": "next" } },
]);
function setView(value: string) { if (value === "now" || value === "next") view.value = value; }
const cooling = (p: string) => result.value?.cooling_now.find(c => c.provider === p);
const rowKey = (m: { provider: string; model?: string }) => m.model === undefined ? m.provider : `${m.provider}/${m.model}`;
const oname = (m: { provider: string; model?: string }) => orderName(props.doc, m);
const pinOutside = computed(() => !allocation.value && !!effectivePin.value && !!props.link && !reachableProviders(props.doc, props.link.route).includes(effectivePin.value));
const staticNote = computed(() => instanceMode.value && !result.value?.allocation ? "这是声明顺序：实际请求先按本次请求的容量/能力过滤，再按这个顺序尝试；这里不冒充某个请求的筛选结果，也不叠加提供商冷却。" : "");
// An allocation preview has no planar order to walk: the tree, its Core
// comparison and the observation instant are the whole reference. It is not a
// booking and never promises the next request.
const whenText = computed(() => allocation.value
  ? "只读预览参考 · 入口和负载只对应下面这个观察时点，不保证下一个请求仍选同一项"
  : view.value === "next" ? `${nextAt.value} 起${effectivePin.value ? "，置顶同时取消" : ""}` : `现在 · ${whenLabel(nowInstant(now()), now())}${effectivePin.value ? " · 置顶中" : ""}`);
const footText = computed(() => {
  const r = result.value; if (!r) return "";
  if (r.allocation) {
    if (r.allocation.state === "unavailable") return "分配预览不可用，没有参考胜者；预览不会预订或改变下一次发送。";
    if (r.allocation.state === "truncated") return "分配树已截断，不能用未列出的部分推断；预览不会预订或改变下一次发送。";
    if (!r.next_change) return "分配组的当前入口按实时观察给出，预览不会预订下一次发送。";
    if (r.next_change.state === "known") return `下次变化：${nextAt.value} 起；预览只对应当前观察时点，不保证下一个请求仍选同一项。`;
    if (r.next_change.state === "none_until") return `${whenLabel(r.next_change.checked_until!, now())} 前名单不会变化；当前入口仍由每次请求重新观察。`;
    return "下次变化的时间暂时算不出来；当前入口仍由每次请求重新观察。";
  }
  if (!r.next_change) return effectivePin.value ? "名单里没有随时间变化的规则组，置顶会一直保持。" : "名单里没有随时间变化的规则组，顺序固定。";
  if (r.next_change.state === "known") return `下次变化：${nextAt.value} 起变为 ${names(props.doc, r.next_order) || "空"}${effectivePin.value ? "；置顶同时取消" : ""}`;
  if (r.next_change.state === "none_until") return `${whenLabel(r.next_change.checked_until!, now())} 前顺序都不会变。`;
  return "下次变化的时间暂时算不出来。";
});
function note(m: (typeof marks.value)[number]) {
  if (m.kind === "skip") { const c = cooling(m.provider); return `冷却中 · 跳过，不算次数${c?.retry_at ? `（${whenLabel(c.retry_at, now())} 恢复）` : ""}`; }
  if (m.kind === "bad") return instanceMode.value ? "本次请求不满足这个实例的规格 · 跳过" : `不支持 ${modelName(props.doc, props.link?.model ?? "")} · 跳过`;
  return sourceText(props.doc, m.source, m.pinned);
}
function orderProtocol(m: (typeof marks.value)[number]) {
  if (!props.routeProtocol) return null;
  const candidate = candidateProtocol(props.doc, { provider: m.provider, ...(m.model === undefined ? {} : { model: m.model }) }, props.link?.model ?? "", props.routeProtocol);
  if (!candidate || candidate.supported) return null;
  return { label: protocolLabel(candidate.protocol), title: protocolBadgeTitle(oname(m), candidate.protocol, props.routeProtocol) };
}
</script>
<template>
  <div class="actual-order" :class="{ stale }" data-actual-order>
    <div class="ao-head"><h3>实际顺序</h3>
      <SegmentedControl v-if="known && !allocation" size="sm" label="看哪个时间的顺序" :model-value="view" :options="viewOptions" @update:model-value="setView" />
    </div>
    <p class="ao-when" data-when>{{ whenText }}</p>
    <p v-if="staticNote" class="ao-note" data-order-static>{{ staticNote }}</p>
    <p v-if="error" class="ao-err" role="status" data-order-error>{{ error }}</p>
    <p v-else-if="!result && stale" class="ao-when">正在计算实际顺序…</p>
    <AllocationTree v-if="allocation" :doc="doc" :preview="allocation" :route-protocol="routeProtocol" :route-model="link?.model" />
    <ol v-else-if="marks.length" class="ao-list">
      <template v-for="m in marks" :key="m.key">
        <li v-if="m.cutBefore" class="ao-cut" data-cut>只试到这里</li>
        <li class="ao-item" :class="m.kind" :data-order-item="rowKey(m)" :data-kind="m.kind"><span class="ao-n" :class="{ first: m.n === 1 }">{{ m.n || '–' }}</span><div class="ao-txt"><span class="ao-name">{{ oname(m) }}<ProtocolBadge v-if="orderProtocol(m)" :label="orderProtocol(m)!.label" :title="orderProtocol(m)!.title" /><span v-if="m.kind === 'skip'" class="ao-tag">冷却中 · 跳过</span></span><span class="ao-src">{{ note(m) }}</span></div></li>
      </template>
    </ol>
    <p v-else-if="result && !allocation" class="ao-when">名单为空：请求会报“没有可用提供商”。</p>
    <p v-if="pinOutside && view === 'now'" class="ao-note" data-pin-outside>置顶期间它排在最前，后面接名单。</p>
    <p v-if="footText" class="ao-foot" data-order-foot>{{ footText }}</p>
  </div>
</template>
<style scoped>
.actual-order { display: flex; flex-direction: column; gap: 8px; padding: 12px; border-radius: 12px; background: var(--surface); transition: opacity .15s; }
.actual-order.stale { opacity: .72; }
.ao-head { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 6px; } .ao-head h3 { margin: 0; font-size: 13px; font-weight: 650; }
.ao-when, .ao-note { margin: 0; font-size: 12px; color: var(--muted-text); }
.ao-err { margin: 0; padding: 8px 10px; border-radius: 9px; background: var(--warning-surface); color: var(--warning); font-size: 12px; }
.ao-list { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 6px; }
.ao-item { display: flex; align-items: center; gap: 10px; padding: 7px 10px; border: 1px solid var(--border); border-radius: 12px; background: var(--panel); }
.ao-item.skip, .ao-item.beyond, .ao-item.bad { border-style: dashed; border-color: var(--border-strong); background: transparent; } .ao-item.bad { border-color: var(--danger); }
.ao-n { flex: none; width: 22px; height: 22px; border-radius: 50%; display: inline-grid; place-items: center; font-size: 11.5px; font-weight: 700; background: var(--accent-surface); color: var(--accent-ink); } .ao-n.first { background: var(--accent-ink); color: var(--accent-on); }
.ao-item:not(.try) .ao-n { background: var(--border); color: var(--ink); }
.ao-txt { min-width: 0; display: flex; flex-direction: column; } .ao-name { font-weight: 600; display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.ao-item.skip .ao-name, .ao-item.bad .ao-name { color: var(--muted-text); font-weight: 500; text-decoration: line-through; } .ao-item.beyond .ao-name { color: var(--muted-text); font-weight: 500; }
.ao-tag { text-decoration: none; display: inline-block; height: 18px; padding: 0 6px; border-radius: 9px; background: var(--warning-surface); color: var(--warning); font-size: 11px; line-height: 18px; }
.ao-src { font-size: 11.5px; color: var(--muted-text); overflow-wrap: anywhere; }
.ao-cut { padding: 5px 10px; border-radius: 8px; background: var(--warning-surface); color: var(--warning); font-size: 12px; }
.ao-foot { margin: 0; padding-top: 8px; border-top: 1px solid var(--border); font-size: 12px; color: var(--ink); }
@media (prefers-reduced-motion: reduce) { .actual-order { transition: none; } }
</style>
