<script setup lang="ts">
// Sections 1–5 of the 组 half of the groups/schedules redesign: one searchable
// list in the provider directory's row shape, a four-entry creation menu, and
// one native dialog that owns both the detail and the editor. The detail reads
// the current rules branch once per open from the read-only preview; the list
// never shows live state.
import { computed, nextTick, onBeforeUnmount, ref, shallowRef, watch } from "vue";
import { MAX_MEMBERS, policyReferences, specModeOf, type Card, type ConfigDocument, type ConfigLink, type PolicyGroup } from "../../control/config-client";
import type { AllocationMode, AllocationNodeWire, AllocationPreview } from "../../control/allocation";
import { routingExtensions } from "../../control/routing-extensions";
import type { GroupPreview } from "../../control/routing-decode";
import type { PolicyDraft } from "../../composables/usePolicyDraft";
import { modelsFor } from "../../routing/list-edit";
import { nowInstant } from "../../routing/order";
import { allocationModeText, cardName, instanceName, providerName } from "../../routepure";
import BrandLogo from "../BrandLogo.vue";
import CheckRow from "../CheckRow.vue";
import DetailDialog from "../DetailDialog.vue";
import GroupEditor from "./GroupEditor.vue";
import PolicyActions from "./PolicyActions.vue";
import PolicyBlocked from "./PolicyBlocked.vue";
import PolicyLibraryIcon from "./PolicyLibraryIcon.vue";
import "../../targetgroups/target-groups.css";

const props = defineProps<{ document: ConfigDocument | null; flow: PolicyDraft; disabled: boolean; openGroupId?: string }>();
const emit = defineEmits<{ "navigate-route": [route: string]; "opened-group": [group?: string] }>();
const { session, busy, projected } = props.flow;
const capabilityReason = computed(() => props.flow.capabilitiesReady.value ? "" : props.flow.capabilityReason.value);
const query = ref(""), selected = ref(""), deleting = ref<"" | "confirm" | "blocked">(""), discardOpen = ref(false);
const menuOpen = ref(false), menuRoot = ref<HTMLElement | null>(null), menuTrigger = ref<HTMLButtonElement | null>(null);
const opener = ref<HTMLElement | null>(null);
// The GET can omit this row before Core acknowledges the write. The old
// definition is display-only, and may outlive the write to show its failure.
const deleteSnapshot = shallowRef<PolicyGroup | null>(null);
const deleteWrite = shallowRef<symbol>();
const detailIssue = ref("");
const dialogBody = ref<HTMLElement | null>(null), discardPrompt = ref<HTMLElement | null>(null), discardCancel = ref<HTMLButtonElement | null>(null);
const discardReturnFocus = ref<HTMLElement | null>(null);
const groups = computed(() => props.document?.groups ?? []);
const shown = computed(() => groups.value.find(g => g.id === selected.value) ?? null);
const draft = computed(() => session.value?.focus.kind === "group" ? session.value.groups[0] ?? null : null);
watch(() => draft.value?.id, id => { if (id) selected.value = id; });
watch(selected, () => { deleting.value = ""; });
watch(shown, row => {
  if (row && !deleteWrite.value) deleteSnapshot.value = null;
  if (!row && selected.value && !session.value && deleteSnapshot.value?.id !== selected.value) clearDialog();
});
// The dialog is the only surface for detail and edit. A successful write clears
// the session only after Core's state acknowledgement; that transition owns the
// close, while a close request owns the discard path.
watch(session, (next, previous) => { if (previous && !next) clearDialog(); });
// remove() can resolve false while waiting for Core, whose completion message
// can arrive even before the caller resumes. Watch only our unsettled write.
watch([busy, props.flow.message], ([saving, text]) => {
  if (deleteWrite.value && !saving) settleDelete(text === "组已删除", text);
}, { flush: "post" });

const hasAllocation = computed(() => groups.value.some(group => group.kind === "allocation"));
const hasInstanceAllocation = computed(() => groups.value.some(group => group.kind === "allocation" && specModeOf(group) !== undefined));
const allocationBlocked = computed(() => hasAllocation.value && props.flow.capabilitiesReady.value && !props.flow.allocationSupported.value);
const instanceAllocationBlocked = computed(() => hasInstanceAllocation.value && props.flow.capabilitiesReady.value && props.flow.allocationSupported.value && !props.flow.instanceAllocationSupported.value);
const allocationReason = computed(() => {
  if (!props.flow.capabilitiesReady.value) return "";
  if (allocationBlocked.value) return "当前 Core 的功能版本不支持分配组，不能保存包含分配组的配置；请升级 Core（现有配置不会被改写）";
  if (instanceAllocationBlocked.value) return "当前 Core 的功能版本不支持实例分配组，不能保存包含实例分配组的配置；请升级 Core（现有配置不会被改写）";
  if (!props.flow.allocationSupported.value) return "当前 Core 的功能版本不支持分配组；故障转移组和规则组仍可编辑。";
  return "";
});
const editDisabled = computed(() => props.disabled || busy.value || !!session.value || !props.flow.capabilitiesReady.value || allocationBlocked.value || instanceAllocationBlocked.value);
const detailDisabled = computed(() => editDisabled.value || !shown.value || !!deleteWrite.value);
const newDisabled = computed(() => editDisabled.value || !props.document);
const allocationChoicesDisabled = computed(() => newDisabled.value || !props.flow.allocationSupported.value);
const instanceAllocationChoiceDisabled = computed(() => allocationChoicesDisabled.value || !props.flow.instanceAllocationSupported.value);

const allocationKindText = (g: Extract<PolicyGroup, { kind: "allocation" }>) => specModeOf(g) === undefined ? "分配组" : "实例分配组";
const allocationModeLabel = (mode: AllocationMode) => allocationModeText(mode) + (
  mode === "sequential" || mode === "balanced" || routingExtensions.allocation_modes.includes(mode) ? "" : "（当前按顺序执行）"
);
const kindText = (g: PolicyGroup) => g.kind === "failover" ? "故障转移组" : g.kind === "rules" ? "规则组" : allocationKindText(g);
const iconKind = (g: PolicyGroup) => g.kind === "failover" ? "failover" as const : g.kind === "rules" ? "rule" as const : g.mode === "sequential" ? "sequential" as const : "balanced" as const;
const kindSubtitle = (g: PolicyGroup) => g.kind === "failover"
  ? "故障转移组 · 按顺序往后试"
  : g.kind === "rules" ? "规则组 · 从上往下，第一条命中的生效" : `${allocationKindText(g)} · ${allocationModeLabel(g.mode)}${specModeOf(g) === undefined ? "" : ` · ${specModeOf(g)}`}`;
const name = (c: Card) => props.document ? cardName(props.document, c) : "provider" in c ? c.provider : c.group;
const groupName = (id: string) => groups.value.find(g => g.id === id)?.name ?? id;
const scheduleName = (id: string) => props.document?.schedules.find(s => s.id === id)?.name ?? id;
const subtitle = (g: PolicyGroup) => {
  if (g.kind === "failover") {
    const labels = g.members.map(name);
    return `故障转移 · ${labels.slice(0, 2).join(" → ")}${labels.length > 2 ? ` → +${labels.length - 2}` : ""}`;
  }
  if (g.kind === "allocation") return specModeOf(g) === undefined
    ? `${allocationModeLabel(g.mode)} · ${g.members.length} 个成员`
    : `${allocationKindText(g)} · ${allocationModeLabel(g.mode)} · ${specModeOf(g)} · ${g.members.length} 个成员`;
  const first = g.rules[0];
  if (!first) return `规则 · 否则 → ${name(g.else)}`;
  const head = `规则 · 如果 ${scheduleName(first.if)} → ${name(first.then)}`;
  return g.rules.length > 1 ? `${head}，等 ${g.rules.length} 条` : `${head}，否则 → ${name(g.else)}`;
};
const haystack = (g: PolicyGroup) => [
  g.name,
  ...(g.kind === "rules" ? g.rules.map(r => name(r.then)).concat(name(g.else)) : g.members.map(name)),
  ...(g.kind === "rules" ? g.rules.map(r => scheduleName(r.if)) : []),
].join(" ").toLocaleLowerCase();
const filtered = computed(() => {
  const words = query.value.trim().toLocaleLowerCase().split(/\s+/).filter(Boolean);
  return groups.value.filter(g => words.every(word => haystack(g).includes(word)));
});
const refsByID = computed(() => new Map(groups.value.map(g => [g.id, props.document ? policyReferences(props.document, { group: g.id }) : { groups: [], links: [] }])));
const refs = (id: string) => refsByID.value.get(id) ?? { groups: [], links: [] };
const usedBy = (id: string) => refs(id).links.length;
const usageText = (id: string) => { const count = usedBy(id); return count ? `${count} 条路由` : "未被使用"; };
const providerOf = (id: string) => props.document?.providers.find(p => p.id === id);
const memberIcon = (c: Card) => "group" in c ? groups.value.find(g => g.id === c.group) ?? null : null;
const memberName = (c: Card) => "provider" in c && c.model !== undefined && props.document
  ? instanceName(props.document, c.provider, c.model)
  : name(c);

function resetDelete() {
  deleting.value = "";
  deleteWrite.value = undefined;
  deleteSnapshot.value = null;
  detailIssue.value = "";
}
function clearDialog() {
  previewedID = "";
  selected.value = "";
  discardOpen.value = false;
  discardReturnFocus.value = null;
  resetDelete();
}
function closeDialog() { if (!busy.value) clearDialog(); }
function choose(id: string, event?: MouseEvent) {
  if (session.value) return;
  opener.value = event?.currentTarget instanceof HTMLElement ? event.currentTarget : null;
  selected.value = id;
  discardOpen.value = false;
  resetDelete();
}
function openEdit() {
  if (detailDisabled.value || !shown.value) return;
  discardOpen.value = false;
  if (props.flow.openGroup(shown.value.id)) resetDelete();
  else detailIssue.value = props.flow.message.value;
}
function askDelete(id: string) {
  if (detailDisabled.value || shown.value?.id !== id) return;
  detailIssue.value = "";
  deleting.value = refs(id).links.length || refs(id).groups.length ? "blocked" : "confirm";
}
function settleDelete(ok: boolean, text: string) {
  deleteWrite.value = undefined;
  if (ok) { clearDialog(); return; }
  if (shown.value) deleteSnapshot.value = null;
  detailIssue.value = text && text !== "正在保存…" ? text : "删除没有完成，请检查连接后重试";
}
async function confirmDelete(id: string) {
  const group = shown.value;
  if (detailDisabled.value || deleting.value !== "confirm" || group?.id !== id) return;
  const attempt = Symbol(), previousMessage = props.flow.message.value;
  deleteWrite.value = attempt;
  deleteSnapshot.value = group;
  deleting.value = "";
  detailIssue.value = "";
  const ok = await props.flow.remove("group", id).catch(() => false);
  if (deleteWrite.value !== attempt || (!ok && busy.value)) return;
  const text = props.flow.message.value;
  settleDelete(ok, text === previousMessage ? "" : text);
}
function navigateRoute(id: string) {
  clearDialog();
  emit("navigate-route", id);
}

function toggleMenu() {
  if (newDisabled.value) return;
  menuOpen.value = !menuOpen.value;
  if (menuOpen.value) void nextTick(() => menuRoot.value?.querySelector<HTMLElement>("[role=menu] button:not(:disabled)")?.focus());
  else menuTrigger.value?.focus();
}
function closeMenu() {
  if (!menuOpen.value) return;
  menuOpen.value = false;
  menuTrigger.value?.focus();
}
function outsidePress(event: MouseEvent) {
  if (!menuRoot.value?.contains(event.target as Node)) menuOpen.value = false;
}
watch(menuOpen, open => {
  if (open) document.addEventListener("click", outsidePress);
  else document.removeEventListener("click", outsidePress);
});
watch(newDisabled, disabled => { if (disabled) menuOpen.value = false; });
function startNew(kind: "failover" | "rules") {
  if (newDisabled.value) return;
  opener.value = menuTrigger.value;
  menuOpen.value = false;
  clearDialog();
  if (props.flow.newGroup(kind)) return;
  opener.value = null;
}
function startAllocation(mode: "sequential" | "balanced", spec_mode?: "min" | "max") {
  if (spec_mode === undefined ? allocationChoicesDisabled.value : instanceAllocationChoiceDisabled.value) return;
  opener.value = menuTrigger.value;
  menuOpen.value = false;
  clearDialog();
  if (props.flow.newGroup("allocation", mode, spec_mode)) return;
  opener.value = null;
}
function openMenuOnly() {
  if (newDisabled.value) return;
  menuOpen.value = true;
  void nextTick(() => menuRoot.value?.querySelector<HTMLElement>("[role=menu] button")?.focus());
}

function rememberEditorFocus(event: FocusEvent) {
  if (discardOpen.value) return;
  const target = event.target;
  if (target instanceof HTMLElement && !target.closest("[data-discard-confirm]")) discardReturnFocus.value = target;
}
function showDiscardPrompt() {
  const active = document.activeElement;
  const fallback = active instanceof HTMLElement && dialogBody.value?.contains(active) && !active.closest("[data-discard-confirm]") ? active : null;
  if (!discardReturnFocus.value?.isConnected) discardReturnFocus.value = fallback;
  discardOpen.value = true;
  void nextTick(() => {
    const prompt = discardPrompt.value;
    if (prompt && typeof prompt.scrollIntoView === "function") prompt.scrollIntoView({ block: "nearest" });
    discardCancel.value?.focus({ preventScroll: true });
  });
}
function cancelDiscard() {
  if (busy.value) return;
  discardOpen.value = false;
  const target = discardReturnFocus.value;
  discardReturnFocus.value = null;
  void nextTick(() => { if (target?.isConnected) target.focus({ preventScroll: true }); });
}
function beforeClose(): boolean {
  if (busy.value) return false;
  // Esc, the native cancel event and a backdrop click dismiss the newest
  // layer first: the discard prompt, not the whole dialog.
  if (discardOpen.value) { cancelDiscard(); return false; }
  if (session.value) {
    if (!props.flow.changed.value) {
      props.flow.close();
      clearDialog();
      return true;
    }
    showDiscardPrompt();
    return false;
  }
  clearDialog();
  return true;
}
function confirmDiscard() {
  if (busy.value) return;
  discardOpen.value = false;
  discardReturnFocus.value = null;
  props.flow.close();
  clearDialog();
}

const liveDetail = computed(() => session.value ? null : shown.value);
const detail = computed(() => liveDetail.value ?? (!session.value && deleteSnapshot.value?.id === selected.value ? deleteSnapshot.value : null));
const detailMessage = computed(() => deleteWrite.value ? props.flow.message.value : detailIssue.value);
const dialogOpen = computed(() => !!(session.value && draft.value && projected.value) || !!detail.value);
const activeGroup = computed<PolicyGroup | null>(() => draft.value ?? detail.value);
const dialogTitle = computed(() => {
  const g = activeGroup.value;
  if (!g) return "";
  if (draft.value) return `${session.value?.focus.kind === "group" && session.value.focus.isNew ? "新建" : "编辑"}${kindText(g)}`;
  return g.name;
});
const dialogSubtitle = computed(() => activeGroup.value ? kindSubtitle(activeGroup.value) : "");

const currentNow = () => new Date();
const pad = (n: number) => String(n).padStart(2, "0");
const hhmm = (iso: string) => { const d = new Date(iso); return Number.isNaN(d.getTime()) ? "" : `${pad(d.getHours())}:${pad(d.getMinutes())}`; };
function nextText(preview: GroupPreview): string {
  const next = preview.next_change;
  if (!next) return "看不到之后的变化";
  if (next.state === "known") return `目标顺序下次变化 ${hhmm(next.at!)}`;
  if (next.state === "none_until") return `${hhmm(next.checked_until!)} 前不会变化`;
  return "下次变化的时间暂时算不出来";
}

// A branch is the step directly after this exact group's step; a nested group
// or rule belongs to its own group and is never attributed to this one.
function branchOf(id: string, source: { kind: string; id?: string }[]): { rule?: string; otherwise?: boolean } | null {
  for (let i = 0; i < source.length - 1; i++) {
    const step = source[i]!;
    if (step.kind !== "group" || step.id !== id) continue;
    const nextStep = source[i + 1]!;
    if (nextStep.kind === "rule" && nextStep.id) return { rule: nextStep.id };
    if (nextStep.kind === "else") return { otherwise: true };
    return null;
  }
  return null;
}
function treeNode(items: AllocationNodeWire[], nodeKey: string): AllocationNodeWire | null {
  for (const item of items) {
    if (item.key === nodeKey) return item;
    const child = treeNode(item.children, nodeKey);
    if (child) return child;
  }
  return null;
}
function allocationBranch(allocation: AllocationPreview, id: string): { rule?: string; otherwise?: boolean } | null {
  const tree = allocation.tree?.items;
  if (!tree) return null;
  const matches: AllocationNodeWire[] = [];
  const walk = (items: AllocationNodeWire[]) => {
    for (const item of items) {
      if (item.kind !== "provider" && item.group_id === id) matches.push(item);
      walk(item.children);
    }
  };
  walk(tree);
  for (const node of matches) {
    const decision = allocation.decisions.find(d => d.node_key === node.key);
    // A rules execution node freezes exactly its selected branch child. Full
    // capacity can leave decisions empty without changing that frozen branch;
    // still, only the exact group's own child source is read, never a nested
    // rule, and more than one child is never guessed between.
    const child = decision ? treeNode(node.children, decision.member_key)
      : node.kind === "rules" && node.children.length === 1 ? node.children[0] : null;
    const branch = child ? branchOf(id, child.source) : null;
    if (branch) return branch;
  }
  return null;
}

interface PreviewState { status: "idle" | "loading" | "ready" | "failed"; preview?: GroupPreview }
const previewState = shallowRef<PreviewState>({ status: "idle" });
let previewSeq = 0, previewRequest: AbortController | undefined, previewRevision = "", previewedID = "";
function stopPreview() {
  previewSeq += 1;
  previewRequest?.abort();
  previewRequest = undefined;
  previewRevision = "";
}
// One preview belongs to one document definition. A newer definition makes the
// answer invalid rather than stale-but-usable; the open dialog is not re-read.
watch(() => props.document?.revision, revision => {
  if (!previewRevision || revision === previewRevision) return;
  previewRevision = "";
  stopPreview();
  previewState.value = { status: "failed" };
}, { flush: "sync" });
async function loadPreview(id: string) {
  const mine = ++previewSeq;
  previewRequest?.abort();
  const request = new AbortController();
  previewRequest = request;
  previewState.value = { status: "loading" };
  const doc = props.document;
  if (!doc) { previewState.value = { status: "failed" }; return; }
  const revision = doc.revision;
  previewRevision = revision;
  try {
    const result = await props.flow.preview({
      at: nowInstant(currentNow()),
      // The current document, in the preview's overlays: schedules and groups
      // verbatim; links without their read-only body-key projection.
      draft: {
        schedules: doc.schedules,
        groups: doc.groups,
        links: doc.links.map(link => ({
          id: link.id, models: link.models, model: link.model,
          ...(link.spec_mode === undefined ? {} : { spec_mode: link.spec_mode }),
          route: link.route, attempts: link.attempts,
          ...(link.thinking === undefined ? {} : { thinking: link.thinking }),
        })),
      },
      subject: { group: id },
    }, request.signal);
    if (mine !== previewSeq || request.signal.aborted) return;
    // A result computed against another revision is not evidence for the
    // current definition; ignore it without issuing another request.
    if (props.document?.revision !== revision) { previewState.value = { status: "failed" }; return; }
    if (!("group" in result)) throw new Error("mismatched preview");
    previewState.value = { status: "ready", preview: result.group };
  } catch (error) {
    if (mine !== previewSeq || request.signal.aborted || (error as Error)?.name === "AbortError") return;
    previewState.value = { status: "failed" };
  }
}
// One request per detail open: editing replaces the detail, so the pending read
// is cancelled and never rendered later.
watch(() => liveDetail.value?.id, id => {
  if (!id) { stopPreview(); previewState.value = { status: "idle" }; return; }
  // One read per detail open. A definition that disappears and reappears under
  // the same pending dialog (for example while a delete waits) is not re-read.
  if (id === previewedID) return;
  previewedID = id;
  stopPreview();
  previewState.value = { status: "idle" };
  void loadPreview(id);
});
onBeforeUnmount(() => {
  stopPreview();
  document.removeEventListener("click", outsidePress);
});

const hit = computed(() => {
  const p = previewState.value.preview, g = liveDetail.value;
  if (!p || !g || g.kind !== "rules") return null;
  if (p.allocation) return allocationBranch(p.allocation, g.id);
  for (const item of p.order) {
    const branch = branchOf(g.id, item.source);
    if (branch) return branch;
  }
  return null;
});
const stateText = computed(() => {
  if (!liveDetail.value) return "";
  if (previewState.value.status === "loading" || previewState.value.status === "idle") return "正在计算当前状态";
  if (previewState.value.status === "failed" || !previewState.value.preview) return "无法计算当前状态";
  const preview = previewState.value.preview, g = liveDetail.value;
  if (g.kind === "rules") return hit.value ? "" : "无法计算当前状态";
  return nextText(preview);
});
const hitNext = computed(() => previewState.value.preview ? nextText(previewState.value.preview) : "无法计算当前状态");

// A request from the 时段 tab names one group. This tab normally mounts fresh
// for the visit but may render before the configuration arrives, so the request
// waits for the document and is handled once per id; a missing id acknowledges
// emptiness so the page can clear it.
let handledRequest = "";
watch([() => props.openGroupId, () => props.document], ([id, doc]) => {
  if (!id || !doc || handledRequest === id) return;
  handledRequest = id;
  if (!doc.groups.some(g => g.id === id) || session.value) { emit("opened-group", ""); return; }
  choose(id);
  emit("opened-group", id);
}, { immediate: true });

function assignLinkModel(link: ConfigLink, index: number, model: string) {
  const card = link.route[index];
  if (!card || !("provider" in card) || !model) return;
  props.flow.updateLink({ ...link, route: link.route.map((c, i) => i === index ? { ...card, model } : c) });
}
const elseName = computed(() => detail.value?.kind === "rules" ? name(detail.value.else) : "");
const ruleHit = (id: string) => hit.value?.rule === id;
const elseHit = computed(() => !!hit.value?.otherwise);
</script>
<template>
  <section class="target-groups policy-tab" aria-label="组" data-groups-tab>
    <div class="service-toolbar">
      <label class="service-search provider-search"><span class="service-sr">搜索组</span><input v-model="query" type="search" aria-label="搜索组" placeholder="搜索组或成员" maxlength="256" /></label>
      <div class="service-toolbar-actions">
        <div ref="menuRoot" class="group-new">
          <button ref="menuTrigger" type="button" class="primary-action" data-new-group-menu aria-haspopup="menu" :aria-expanded="menuOpen" :disabled="newDisabled" @click="toggleMenu">新建组 ▾</button>
          <div v-if="menuOpen" class="group-new-pop" role="menu" aria-label="新建组" @keydown.esc.stop.prevent="closeMenu">
            <button type="button" role="menuitem" data-new-group="failover" :disabled="newDisabled" @click="startNew('failover')">故障转移组</button>
            <button type="button" role="menuitem" data-new-group="rules" :disabled="newDisabled" @click="startNew('rules')">规则组</button>
            <button type="button" role="menuitem" data-new-group="allocation" data-new-allocation-mode="sequential" data-new-allocation-choice="sequential" :disabled="allocationChoicesDisabled" @click="startAllocation('sequential')">分配组 · 顺序分配</button>
            <button type="button" role="menuitem" data-new-group="allocation" data-new-allocation-mode="balanced" data-new-allocation-choice="balanced" :disabled="allocationChoicesDisabled" @click="startAllocation('balanced')">分配组 · 均衡分配</button>
            <button v-if="flow.instanceAllocationSupported.value" type="button" role="menuitem" data-new-group="allocation" data-new-allocation-mode="sequential" data-new-allocation-spec="min" :disabled="instanceAllocationChoiceDisabled" @click="startAllocation('sequential', 'min')">实例分配组 · min</button>
            <p v-if="allocationReason" class="group-new-reason">{{ allocationReason }}</p>
          </div>
        </div>
      </div>
    </div>
    <p v-if="capabilityReason" class="policy-library-notice" role="status" data-policy-capability>{{ capabilityReason }}</p>
    <p v-if="allocationReason" class="policy-library-notice" role="status" data-allocation-capability>{{ allocationReason }}</p>

    <div v-if="groups.length" class="provider-simple-list" aria-label="组列表">
      <button v-for="g in filtered" :key="g.id" type="button" class="provider-simple-row policy-library-row" :data-group-select="g.id" aria-haspopup="dialog" :aria-expanded="selected === g.id && dialogOpen" :disabled="!!session" @click="choose(g.id, $event)">
        <span class="provider-simple-logo"><PolicyLibraryIcon :kind="iconKind(g)" /></span>
        <span class="provider-simple-copy"><b class="provider-simple-name">{{ g.name }}</b><small class="provider-simple-subtitle">{{ subtitle(g) }}</small></span>
        <span class="policy-library-usage" :data-unused="usedBy(g.id) ? undefined : ''" data-group-used>{{ usageText(g.id) }}</span>
        <span class="provider-simple-arrow" aria-hidden="true">›</span>
      </button>
      <p v-if="!filtered.length" class="service-list-empty" role="status">没有匹配的组</p>
    </div>
    <div v-else class="policy-library-empty">
      <h2>把常用的组合存成组</h2>
      <p>例如“两个 Open Design 轮着用”，或“高峰时走 A，否则走 B”。路由名单里可以直接放组。</p>
      <button type="button" class="primary-action" data-new-group-empty :disabled="newDisabled" @click="openMenuOnly">新建组</button>
    </div>

    <DetailDialog :open="dialogOpen" :title="dialogTitle" :opener="opener" :before-close="beforeClose" close-label="关闭组详情" data-group-dialog @close="closeDialog">
      <template #icon><PolicyLibraryIcon v-if="activeGroup" :kind="iconKind(activeGroup)" /></template>
      <template #subtitle><span class="group-dialog-subtitle service-object-title">{{ dialogSubtitle }}</span></template>
      <template #actions><button v-if="detail" type="button" class="text-button" :data-edit-group="detail.id" :disabled="detailDisabled" @click="openEdit">编辑</button></template>

      <div ref="dialogBody" class="group-dialog-body" @focusin="rememberEditorFocus">
        <div v-if="discardOpen" ref="discardPrompt" class="tg-detail tg-delete" role="alertdialog" aria-label="放弃修改？" data-discard-confirm @keydown.esc.stop.prevent="cancelDiscard">
          <p>放弃修改？</p>
          <div class="tg-inline"><button ref="discardCancel" type="button" data-discard-cancel :disabled="busy" @click="cancelDiscard">取消</button><button type="button" class="danger-outline" data-discard-confirm-yes :disabled="busy" @click="confirmDiscard">放弃修改</button></div>
        </div>

        <template v-if="draft && projected">
          <GroupEditor :group="draft" :document="projected" :disabled="disabled || busy" @update:group="flow.updateGroup" />
          <section v-if="session?.conversionConfirmed !== undefined" class="tg-detail" data-associated-conversion aria-label="关联转换草稿">
            <h3>关联转换草稿</h3>
            <p class="tg-note">以下组和路由必须一起转换为实例有序语义；请逐项选择具体模型。生效时 Core 将实体化独立规格；取消不改旧配置，也不删除旧置顶。</p>
            <p data-conversion-scopes>组：{{ session.groups.map(g => g.name).join('、') }}；路由：{{ session.links?.map(l => l.id).join('、') || '无' }}</p>
            <template v-for="related in session.groups.filter(g => g.id !== draft?.id && g.kind !== 'allocation')" :key="related.id">
              <h4>{{ related.name }}（{{ specModeOf(related) ?? 'legacy' }}）</h4>
              <GroupEditor :group="related" :document="projected" :disabled="disabled || busy" @update:group="flow.updateGroup" />
            </template>
            <div v-for="link in session.links" :key="link.id" :data-conversion-route="link.id">
              <h4>路由 {{ link.id }}（{{ link.spec_mode ?? 'legacy' }}）</h4>
              <ol><li v-for="(card, index) in link.route" :key="index">
                {{ cardName(projected, card) }}
                <label v-if="'provider' in card && card.model === undefined" class="tg-field">具体模型
                  <select data-conversion-model :disabled="disabled || busy" :value="''" @change="assignLinkModel(link, index, ($event.target as HTMLSelectElement).value)">
                    <option value="" disabled>选具体模型…</option><option v-for="model in modelsFor(projected, card.provider)" :key="model" :value="model">{{ model }}</option>
                  </select>
                </label>
              </li></ol>
            </div>
            <CheckRow data-confirm-conversion :model-value="session.conversionConfirmed" :disabled="disabled || busy" title="确认以上组和路由一起转换" @update:model-value="flow.confirmConversion" />
          </section>
        </template>

        <template v-else-if="detail">
          <section class="service-section group-content" aria-label="组的内容">
            <div class="group-members" v-if="detail.kind === 'failover' || detail.kind === 'allocation'">
              <h3>{{ detail.kind === 'allocation' ? '直接成员' : '成员' }} <small>{{ detail.members.length }} / {{ MAX_MEMBERS }}</small></h3>
              <ol class="tg-saved-rules">
                <li v-for="(c, i) in detail.members" :key="i">
                  <span class="tg-read-order">{{ i + 1 }}</span>
                  <div class="group-member">
                    <span class="group-member-logo">
                      <PolicyLibraryIcon v-if="memberIcon(c)" :kind="iconKind(memberIcon(c)!)" />
                      <BrandLogo v-else-if="'provider' in c && document" type="service" :id="c.provider" :name="providerName(document, c.provider)" :preset="providerOf(c.provider)?.preset ?? null" :base-url="providerOf(c.provider)?.base_url" />
                    </span>
                    <b>{{ memberName(c) }}</b><span v-if="'group' in c"> · 组</span>
                  </div>
                </li>
              </ol>
            </div>
            <div v-else class="group-rules">
              <h3>规则 <small>从上往下，第一条命中的生效</small></h3>
              <ol class="tg-saved-rules">
                <li v-for="(r, i) in detail.rules" :key="r.id" :data-rule-hit="ruleHit(r.id) ? '' : undefined">
                  <span class="tg-read-order">{{ i + 1 }}</span>
                  <div><b>如果 {{ scheduleName(r.if) }}</b></div>
                  <span class="tg-read-target">→ {{ name(r.then) }}<span v-if="ruleHit(r.id)" class="group-hit-tag" data-now-hit>现在命中</span></span>
                  <span v-if="ruleHit(r.id)" class="group-hit-next" data-rule-next>{{ hitNext }}</span>
                </li>
              </ol>
              <div class="tg-default-row group-else" :data-else-hit="elseHit ? '' : undefined">
                <span>否则</span><b>→ {{ elseName }}</b>
                <span v-if="elseHit" class="group-hit-tag" data-now-hit>现在命中</span>
                <span v-if="elseHit" class="group-hit-next group-else-next" data-rule-next>{{ hitNext }}</span>
              </div>
            </div>
            <p v-if="stateText" class="group-state" :class="{ 'group-state-muted': !hit }" role="status" data-group-state>{{ stateText }}</p>
          </section>

          <section class="service-section" aria-label="使用它的路由">
            <div class="service-section-heading"><h3>使用它的路由</h3></div>
            <div class="group-tags">
              <button v-for="r in refs(detail.id).links" :key="r" type="button" class="group-tag" :data-jump-route="r" :disabled="busy" @click="navigateRoute(r)">{{ r }}</button>
              <span v-if="!refs(detail.id).links.length" class="tg-note">还没有路由用它</span>
            </div>
          </section>

          <PolicyBlocked v-if="deleting === 'blocked'" :title="`${detail.name} 还在使用中，不能删除`" :routes="refs(detail.id).links" :groups="refs(detail.id).groups.map(groupName)" @jump="navigateRoute" @close="deleting = ''" />
          <div v-else-if="deleting === 'confirm' && shown" class="tg-detail tg-delete" data-delete-confirm><p>删除组 {{ detail.name }}？会立即写入配置。</p><div class="tg-inline"><button type="button" :disabled="busy" @click="resetDelete">取消</button><button type="button" class="danger-outline" data-delete-confirm-yes :disabled="detailDisabled" @click="confirmDelete(shown.id)">删除</button></div></div>
          <p v-if="detailMessage" class="tg-note" role="status" data-policy-message>{{ detailMessage }}</p>
        </template>
      </div>

      <template #footer>
        <div class="policy-dialog-actions">
          <template v-if="session">
            <span class="tg-note" data-policy-note>生效后立即写入配置</span>
            <PolicyActions class="group-policy-actions" :flow="flow" :disabled="disabled" />
          </template>
          <button v-else-if="detail" type="button" class="text-button" data-tone="danger" :data-delete-group="detail.id" :disabled="detailDisabled" @click="askDelete(detail.id)">删除组…</button>
        </div>
      </template>
    </DetailDialog>
  </section>
</template>
<style scoped>
/* Rows, toolbar and notices come from the shared services vocabulary; this
   file owns the creation menu, the dialog's content layout and hit marks. */
.group-new { position: relative; }
.group-new-pop {
  position: absolute; z-index: 8; right: 0; top: calc(100% + 6px);
  display: grid; min-width: 220px; max-width: min(300px, calc(100vw - 32px));
  padding: 6px; border: 1px solid var(--border-strong); border-radius: 10px;
  background: var(--panel); box-shadow: var(--shadow-pop);
}
.group-new-pop button { width: 100%; padding: 7px 10px; border: 0; border-radius: 7px; background: transparent; color: var(--ink); font: inherit; font-size: 12.5px; text-align: left; white-space: nowrap; }
.group-new-pop button:hover:not(:disabled) { background: var(--subtle); }
.group-new-reason { margin: 4px 6px 2px; color: var(--muted-text); font-size: 11.5px; line-height: 1.5; white-space: normal; }
.group-dialog-body { padding: 18px 26px 20px; display: grid; gap: 14px; min-width: 0; }
.group-dialog-subtitle { margin: 0; color: var(--muted-text); font-size: 12px; }
.service-section { padding: 16px 0; }
.service-section:first-child { padding-top: 0; border-top: 0; }
.group-members h3, .group-rules h3 { margin: 0 0 8px; font-size: 13px; font-weight: 500; }
.group-members h3 small, .group-rules h3 small { color: var(--muted-text); font-weight: 400; margin-left: 6px; }
.group-member { display: flex; align-items: center; gap: 6px; min-width: 0; }
.group-member-logo { display: inline-grid; place-items: center; flex: none; width: 18px; height: 18px; color: var(--muted-text); }
.group-member-logo :deep(.brand-logo) { width: 18px; height: 18px; }
.group-hit-tag { margin-left: 6px; padding: 1px 7px; border-radius: 999px; background: var(--accent-surface); color: var(--accent-ink); font-size: 11px; }
.group-hit-next { grid-column: 2 / -1; color: var(--muted-text); font-size: 11.5px; }
.tg-saved-rules li[data-rule-hit] { background: var(--accent-surface); border-radius: 6px; padding-left: 6px; padding-right: 6px; }
.group-else[data-else-hit] { background: var(--accent-surface); border-radius: 6px; padding-left: 6px; padding-right: 6px; }
.group-else-next { flex: 1 0 100%; }
.group-state { margin: 8px 0 0; color: var(--ink); font-size: 12px; line-height: 1.6; }
.group-state-muted { color: var(--muted-text); }
.group-tags { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; min-width: 0; }
.group-tag { padding: 1px 7px; border: 1px solid transparent; border-radius: 4px; background: var(--subtle); color: var(--ink); font-size: 11px; line-height: 1.6; }
.group-tag:hover:not(:disabled) { border-color: var(--border-strong); }
.group-policy-actions { margin: 0; padding: 0; border: 0; }
.group-rules .tg-default-row { border: 1px dashed var(--border-strong); border-radius: 8px; padding: 10px 8px; margin-top: 8px; }
@media (max-width: 480px) { .group-dialog-body { padding: 16px 18px 18px; } }
@media (pointer: coarse) {
  .group-new-pop button, .group-tag { min-height: 44px; }
  .group-new-pop button { white-space: normal; }
}
</style>
