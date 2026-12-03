<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, shallowRef, useId, watch } from "vue";
import type { ConfigDocument } from "../control/config-client";
import type { Snapshot } from "../control/api/schema";
import GroupsTab from "../components/routing/GroupsTab.vue";
import SchedulesTab from "../components/routing/SchedulesTab.vue";
import ProviderListItem from "../components/ProviderListItem.vue";
import SegmentedControl from "../components/SegmentedControl.vue";
import type { FetchLike } from "../control/api/client";
import type { PolicyDraft } from "../composables/usePolicyDraft";
import { useDragReorder } from "../composables/useDragReorder";
import { hasListQuota } from "../composables/useProviderQuota";
import { markProviderRefreshed, providerRefreshRemaining, PROVIDER_REFRESH_COOLDOWN_MS } from "../composables/useProviderRefresh";
import type { QuotaRefreshOutcome } from "../composables/useQuota";
import type { QuotaRank } from "../quotapure";
import { sanitize } from "../control/display";
import { browserStorage, type StorageLike } from "../targetgroups/storage";
import { arrangeProviders, manualProviderOrder, moveGroupOrder, moveProviderOrder, readProviderArrange, writeProviderArrange, type ArrangedGroup, type ProviderArrange, type ProviderSort } from "../models/provider-arrange";
import RefreshIcon from "../components/RefreshIcon.vue";
import "../services.css";

const props = defineProps<{ document: ConfigDocument | null; snapshot: Snapshot | null; disabled: boolean; connected?: boolean; fetch?: FetchLike; policy?: PolicyDraft; policyDisabled?: boolean; quotaFetch?: FetchLike; quotaOpen?: (url: string) => Promise<void>; storage?: StorageLike; now?: () => number }>();
const emit = defineEmits<{ edit: [id?: string, deleting?: boolean]; "navigate-route": [route: string] }>();
const selected = ref(""), query = ref(""), tab = ref<"providers" | "groups" | "schedules">("providers");
// A schedule names groups, never routes: the 时段 detail asks this page to show
// that group instead of asking for a route page. The request clears only once
// the group tab reports it opened the same group, or the group stops existing.
const pendingGroup = ref("");
function navigateGroup(id: string) {
  if (!id) return;
  pendingGroup.value = id;
  tab.value = "groups";
}
function groupOpened() { pendingGroup.value = ""; }
watch(() => props.document?.groups, groups => {
  if (pendingGroup.value && !groups?.some(group => group.id === pendingGroup.value)) pendingGroup.value = "";
});
// An open draft keeps its own tab in front (spec §8.6).
watch(() => props.policy?.session.value?.focus.kind, kind => { if (kind) tab.value = kind === "group" ? "groups" : "schedules"; }, { immediate: true });
let rearmOnConnect = false;
watch(tab, () => {
  cancelListRefresh();
  rearmOnConnect = false;
  selected.value = "";
  if (tab.value !== "groups") pendingGroup.value = "";
  if (tab.value === "providers") return armArrangement();
  // Rows are unmounted outside the providers tab; their old ranks must never
  // decide the next visit's order.
  ranks.value = new Map();
  frozenRanks.value = new Map();
  ready.value = false;
  clearTimer();
});
// Rearm an interrupted sort only after the rows have reported ranks for the
// new Core identity. A disconnect settles the offline view, not the next Core.
watch(() => [props.connected, props.snapshot?.server_epoch, props.snapshot?.config_revision].join("/"), () => {
  const interrupted = cancelListRefresh();
  if (tab.value !== "providers" || (!interrupted && !rearmOnConnect)) return;
  armArrangement();
  rearmOnConnect = !props.connected || !props.snapshot;
}, { flush: "post" });
const providers = computed(() => props.document?.providers ?? props.snapshot?.providers ?? []);
watch(providers, list => { if (!list.some(p => p.id === selected.value)) selected.value = ""; });
type ListedProvider = (typeof providers.value)[number];
function serviceType(item: ListedProvider) {
  return props.document?.presets.find(preset => preset.id === item.preset)?.name || item.preset || "自定义服务";
}
// Quota eligibility follows the configured endpoint, never a provider's label.
function baseURL(item: ListedProvider | undefined) {
  if (!item) return "";
  if (item.preset === null) return item.base_url ?? "";
  return props.document?.presets.find(preset => preset.id === item.preset)?.base_url ?? "";
}
const filtered = computed(() => {
  const words = query.value.trim().toLocaleLowerCase().split(/\s+/).filter(Boolean);
  return providers.value.filter(p => {
    const text = [p.id, p.name, serviceType(p), baseURL(p), ...p.models.map(m => "model" in m ? m.model : m.id)].join(" ").toLocaleLowerCase();
    return words.every(word => text.includes(word));
  });
});
const visibleIDs = computed(() => new Set(filtered.value.map(p => p.id)));
const providerIDs = computed(() => providers.value.map(p => p.id));

const storage = () => props.storage ?? browserStorage();
const arrange = ref<ProviderArrange>(readProviderArrange(storage(), providerIDs.value));
let loadedOrder = providerIDs.value.length > 0;
const sortOptions = [
  { value: "manual", label: "手动", attrs: { "data-provider-sort": "manual" } },
  { value: "quota", label: "额度优先", attrs: { "data-provider-sort": "quota" } },
  { value: "name", label: "名称", attrs: { "data-provider-sort": "name" } },
] as const;
const sortModel = computed({
  get: () => arrange.value.sort,
  set: (sort: string) => setSort(sort as ProviderSort),
});

// B5: quota priority waits once for every row's first answer (or 15 seconds),
// then the frozen order holds through passive refreshes. Manual and name never
// wait. Every allowed trigger copies the latest live ranks before rearranging.
const ranks = ref<Map<string, QuotaRank>>(new Map());
const frozenRanks = ref<Map<string, QuotaRank>>(new Map());
const ready = ref(false);
let timer: ReturnType<typeof setTimeout> | undefined;
function clearTimer() { if (timer !== undefined) { clearTimeout(timer); timer = undefined; } }
function freezeRanks() { frozenRanks.value = new Map(ranks.value); }
function allSettled() {
  return providerIDs.value.every(id => ranks.value.get(id)?.settled);
}
function armArrangement() {
  clearTimer();
  freezeRanks();
  if (arrange.value.sort !== "quota") { ready.value = true; return; }
  ready.value = providerIDs.value.length === 0 || allSettled();
  if (!ready.value) timer = setTimeout(() => { ready.value = true; freezeRanks(); }, 15000);
}
function onRank(id: string, rank: QuotaRank) {
  const next = new Map(ranks.value);
  next.set(id, rank);
  ranks.value = next;
  // A settled row no longer moves on later refreshes: rows are frozen when all
  // rows settle (or at the 15s limit) and every allowed trigger re-freezes.
  if (!ready.value && arrange.value.sort === "quota" && providerIDs.value.length > 0 && allSettled()) {
    ready.value = true;
    freezeRanks();
    clearTimer();
  }
}
function persist() { writeProviderArrange(storage(), { ...arrange.value, order: manualProviderOrder(arrange.value.order, providerIDs.value) }); }
function setSort(sort: ProviderSort) {
  if (sort === arrange.value.sort) return;
  arrange.value = { ...arrange.value, sort };
  persist();
  armArrangement();
}
function toggleGrouped() {
  arrange.value = { ...arrange.value, grouped: !arrange.value.grouped };
  persist();
  freezeRanks();
}
// A provider-set change is an allowed rearrange trigger. Rows already mounted
// stay mounted; their ranks seed the frozen snapshot until new rows settle.
watch(providerIDs, ids => {
  if (!ids.length) { loadedOrder = false; return; }
  if (!loadedOrder) {
    arrange.value = readProviderArrange(storage(), ids);
    loadedOrder = true;
  } else {
    arrange.value = { ...arrange.value, order: manualProviderOrder(arrange.value.order, ids) };
  }
  persist();
});
// A provider add/delete/edit is an allowed rearrange trigger. Rows already
// mounted stay mounted; the old ranks seed the frozen snapshot until new rows
// settle. A rename keeps a valid rank, while an endpoint, credential or model
// change drops it. A key replacement can leave every redacted field identical:
// the page's own edit action names that provider and the save's new document
// revision confirms it. A normal snapshot refresh never changes the revision.
const quotaIdentity = (provider: ListedProvider) => `${provider.preset ?? ""}\u0000${provider.preset === null ? provider.base_url ?? "" : ""}`;
const dataIdentity = (provider: ListedProvider) => "auth" in provider
  ? JSON.stringify([provider.auth, provider.models, provider.limits ?? null, provider.openrouter_quantizations ?? null, provider.thinking_style ?? null, provider.amd_daily_pts_limit ?? null])
  : JSON.stringify([provider.credential_source, provider.models.map(model => [model.id, model.upstream])]);
const layoutIdentity = (provider: ListedProvider) => [provider.id, provider.name ?? "", quotaIdentity(provider), dataIdentity(provider)].join("\u0000");
// Only a row that will read quota again can answer the new revision; rows
// without a list quota keep their deterministic rank instead of waiting.
const reReadsQuota = (provider: ListedProvider) => !!props.connected && hasListQuota(baseURL(provider));
let editTarget: string | null = null;
let seenRevision = props.document?.revision ?? "";
watch(providers, (list, oldList) => {
  if (!oldList) return;
  const revision = props.document?.revision ?? "", saved = revision !== seenRevision;
  const edited = saved ? editTarget : null;
  seenRevision = revision;
  if (saved) editTarget = null;
  const previous = new Map(oldList.map(provider => [provider.id, provider]));
  const before = new Map(oldList.map(provider => [provider.id, layoutIdentity(provider)]));
  const next = new Map(ranks.value);
  let quotaChanged = false, layoutChanged = list.length !== oldList.length;
  for (const provider of list) {
    const prior = before.get(provider.id), old = previous.get(provider.id);
    if (prior === undefined || !old) { layoutChanged = true; continue; }
    if (prior !== layoutIdentity(provider)) layoutChanged = true;
    const endpointChanged = quotaIdentity(old) !== quotaIdentity(provider);
    const dataChanged = dataIdentity(old) !== dataIdentity(provider);
    const editedHere = provider.id === edited;
    if (editedHere) layoutChanged = true;
    if (endpointChanged || ((dataChanged || editedHere) && reReadsQuota(provider))) {
      // The old rank no longer describes this provider; the row answers the
      // settle window again.
      next.delete(provider.id);
      quotaChanged = true;
    }
  }
  if (quotaChanged) ranks.value = next;
  if (layoutChanged) {
    freezeRanks();
    armArrangement();
  }
});
onBeforeUnmount(() => { clearTimer(); });

const displayRanks = computed(() => arrange.value.sort === "quota" && ready.value ? frozenRanks.value : ranks.value);
const display = computed(() => arrangeProviders({
  providers: providers.value,
  presets: props.document?.presets ?? [],
  arrange: arrange.value,
  ranks: displayRanks.value,
  countRanks: ranks.value,
  ready: ready.value,
  visible: visibleIDs.value,
}));

function headingText(group: ArrangedGroup) {
  let text = `${sanitize(group.name)} · ${group.visible} 个`;
  if (group.quotaKnown) text += ` · ${group.remaining} 个有额度`;
  if (group.exhausted) text += ` · ${group.exhausted} 个已耗尽`;
  return text;
}
const groupID = `provider-group-${useId().replace(/[^A-Za-z0-9_-]/g, "")}`;
const headingID = (index: number) => `${groupID}-${index}`;
// Each row component stays mounted once and moves between its slot in the
// grouped tree and its slot in the flat tree. The slot decides DOM order, so
// the visual, Tab and screen-reader sequences always agree. Element targets (not
// document selectors) keep the move working in detached test renders.
const rowHost = (mode: "grouped" | "flat", id: string) => `${groupID}:${mode}:${encodeURIComponent(id)}`;
const rowHosts = shallowRef(new Map<string, HTMLElement>());
const rowHostRefs = new Map<string, (element: unknown) => void>();
function hostRef(key: string) {
  let ref = rowHostRefs.get(key);
  if (!ref) {
    ref = (element: unknown) => {
      const host = element instanceof HTMLElement ? element : null;
      if ((rowHosts.value.get(key) ?? null) === host) return;
      const next = new Map(rowHosts.value);
      if (host) next.set(key, host); else next.delete(key);
      rowHosts.value = next;
    };
    rowHostRefs.set(key, ref);
  }
  return ref;
}
const activeRowHost = (id: string) => rowHosts.value.get(rowHost(arrange.value.grouped ? "grouped" : "flat", id));
// The slot decides the visual position; `order` labels the row with its
// arrangement index.
function rowOrder(id: string) {
  if (!arrange.value.grouped) return display.value.positions.get(id) ?? 0;
  const group = groupOf(id);
  if (!group) return 0;
  const index = group.members.findIndex(member => member.id === id);
  return index < 0 ? 0 : group.orders[index];
}
// A one-member group travels as its group, so the row names the group domain.
function rowDragId(id: string) {
  const group = groupOf(id);
  return arrange.value.grouped && group?.members.length === 1 ? `group:${group.key}` : undefined;
}

// Drag domains: a member stays inside its own group; a group heading moves the
// whole group; a one-member group moves as its single row.
const listRoot = ref<HTMLElement | null>(null);
const dragEnabled = computed(() => query.value.trim() === "");
function targetElements() {
  const providerRows = new Map<string, HTMLElement>(), groups = new Map<string, HTMLElement>();
  listRoot.value?.querySelectorAll<HTMLElement>("[data-drag-id]").forEach(element => {
    if (element.dataset.dragId) providerRows.set(element.dataset.dragId, element);
  });
  listRoot.value?.querySelectorAll<HTMLElement>("[data-drag-target]").forEach(element => {
    if (element.dataset.dragTarget) groups.set(element.dataset.dragTarget, element);
  });
  return { providers: providerRows, groups };
}
function groupOf(providerId: string) {
  return display.value.groups.find(group => group.members.some(member => member.id === providerId));
}
function dragTargets(sourceId: string) {
  if (!dragEnabled.value) return [];
  const elements = targetElements();
  if (!arrange.value.grouped) {
    return display.value.flat.filter(id => visibleIDs.value.has(id)).flatMap(id => {
      const element = elements.providers.get(`provider:${id}`);
      return element ? [{ id: `provider:${id}`, element }] : [];
    });
  }
  if (sourceId.startsWith("group:")) {
    // A heading or a one-member row names a group; its drag geometry is the
    // whole wrapper so every member row moves together. Pointer capture stays on
    // the heading/button that received the press.
    return display.value.groups.flatMap(item => {
      if (item.visible === 0) return [];
      const element = elements.groups.get(`group:${item.key}`);
      return element ? [{ id: `group:${item.key}`, element }] : [];
    });
  }
  const providerId = sourceId.slice("provider:".length), group = groupOf(providerId);
  if (group && group.visible >= 2) {
    return group.members.filter(member => visibleIDs.value.has(member.id)).flatMap(member => {
      const element = elements.providers.get(`provider:${member.id}`);
      return element ? [{ id: `provider:${member.id}`, element }] : [];
    });
  }
  // A one-member group's row carries its group drag id, so this branch is only
  // reached by a caller that bypassed that contract; there is no member target.
  return [];
}
function commitDrag(fromId: string, toId: string) {
  const blocks = display.value.groups.filter(group => group.visible > 0).map(group => ({ key: group.key, members: group.members.map(member => member.id) }));
  let order: string[];
  if (fromId.startsWith("group:") || (arrange.value.grouped && toId.startsWith("group:"))) {
    const fromKey = fromId.startsWith("group:") ? fromId.slice("group:".length) : groupOf(fromId.slice("provider:".length))?.key;
    if (!fromKey) return;
    order = moveGroupOrder(blocks, fromKey, toId.slice("group:".length));
  } else {
    order = moveProviderOrder(display.value.flat, fromId.slice("provider:".length), toId.slice("provider:".length));
  }
  ready.value = true;
  freezeRanks();
  arrange.value = { ...arrange.value, sort: "manual", order: manualProviderOrder(order, providerIDs.value) };
  persist();
}
// The composable measures/scales the wrapper for `group:` targets while pointer
// capture stays on the heading or one-member row that received pointerdown.
const dragged = useDragReorder({ targets: dragTargets, commit: commitDrag });
const announcement = dragged.announcement;
function dragHeading(event: PointerEvent, key: string) { if (dragEnabled.value) dragged.pointerdown(event, `group:${key}`); }
function dragHeadingKey(event: KeyboardEvent, key: string) { if (dragEnabled.value) dragged.keydown(event, `group:${key}`); }
// ProviderListItem keeps one quota owner per keyed provider row across sorting,
// grouping and search; only its emitted rank and click are wired here. Opening
// its editor here names the provider for a save whose redacted projection stays
// identical.
function editProvider(id?: string, deleting = false) {
  editTarget = id && !deleting ? id : null;
  emit("edit", id, deleting);
}
function openProvider(id: string) { selected.value = id; }
function closeProvider() { if (selected.value) selected.value = ""; }

// The toolbar refresh reads every listed provider's quota in turn, through the
// refresh function its row already owns. It never reads health: the list does
// not show it. The 10s cooldown is shared with the detail dialog.
const now = () => props.now?.() ?? Date.now();
const quotaRefreshers = ref(new Map<string, () => Promise<QuotaRefreshOutcome>>());
function onQuotaRefresh(id: string, refresh: (() => Promise<QuotaRefreshOutcome>) | null) {
  const next = new Map(quotaRefreshers.value);
  if (refresh) next.set(id, refresh); else next.delete(id);
  quotaRefreshers.value = next;
}
const listRefreshBusy = ref(false), listRefreshDone = ref(0), listRefreshTotal = ref(0), listRefreshQueued = ref(0), listRefreshSkipped = ref(0);
const listRefreshRemaining = ref(0);
let listCooldownEnd = 0, listCooldownTimer: ReturnType<typeof setInterval> | undefined, listFreezeTimer: ReturnType<typeof setTimeout> | undefined;
function tickListCooldown() {
  listRefreshRemaining.value = Math.max(0, listCooldownEnd - now());
  if (listRefreshRemaining.value === 0 && listCooldownTimer !== undefined) {
    clearInterval(listCooldownTimer);
    listCooldownTimer = undefined;
  }
}
function startListCooldown() {
  listCooldownEnd = now() + PROVIDER_REFRESH_COOLDOWN_MS;
  tickListCooldown();
  if (listCooldownTimer === undefined) listCooldownTimer = setInterval(tickListCooldown, 1000);
}
const listRefreshOutcomes = computed(() => [listRefreshQueued.value ? `排队 ${listRefreshQueued.value}` : "", listRefreshSkipped.value ? `跳过 ${listRefreshSkipped.value}` : ""].filter(Boolean).join(" · "));
const listRefreshLabel = computed(() => {
  const label = listRefreshBusy.value ? `刷新中 ${listRefreshDone.value}/${listRefreshTotal.value}`
    : listRefreshRemaining.value > 0 ? `${Math.ceil(listRefreshRemaining.value / 1000)}s` : "";
  if (!label) return "刷新";
  return listRefreshOutcomes.value ? `${label} · ${listRefreshOutcomes.value}` : label;
});
const listRefreshDisabled = computed(() => !props.connected || listRefreshBusy.value || listRefreshRemaining.value > 0);
// Freeze what is actually on screen, not the live ranks: the display may still
// be showing the previous frozen order, or configuration order while the first
// answers are pending. A synthetic rank per provider reproduces the visible
// sequence under the same quota comparator.
function freezeVisibleOrder() {
  const ordered = display.value.flat.slice(), position = new Map(ordered.map((id, index) => [id, index]));
  const pinned = new Map<string, QuotaRank>();
  providers.value.forEach((provider, configIndex) => {
    const index = position.get(provider.id) ?? ordered.length + configIndex;
    pinned.set(provider.id, { tier: 1, score: -index, recoverAt: null, settled: true });
  });
  frozenRanks.value = pinned;
  ready.value = true;
}
function clearListFreeze() {
  if (listFreezeTimer === undefined) return false;
  clearTimeout(listFreezeTimer);
  listFreezeTimer = undefined;
  return true;
}
// A run belongs to one page/tab/Core identity. Unmounting, switching tab or a
// connection identity change invalidates its token; every await re-checks it so
// a late answer cannot issue another request, start the cooldown, change the
// sort or leave timers behind.
let listRefreshToken = 0;
function cancelListRefresh() {
  listRefreshToken += 1;
  const interrupted = clearListFreeze();
  if (listRefreshBusy.value) {
    listRefreshBusy.value = false;
    listRefreshDone.value = listRefreshQueued.value = listRefreshSkipped.value = listRefreshTotal.value = 0;
  }
  return interrupted;
}
async function refreshAllProviders() {
  if (listRefreshDisabled.value) return;
  const entries = providers.value.flatMap(provider => {
    const refresh = quotaRefreshers.value.get(provider.id);
    return refresh && providerRefreshRemaining(provider.id, now()) === 0 ? [[provider.id, refresh] as const] : [];
  });
  if (!entries.length) return;
  const token = ++listRefreshToken, current = () => token === listRefreshToken;
  listRefreshBusy.value = true;
  listRefreshDone.value = listRefreshQueued.value = listRefreshSkipped.value = 0;
  listRefreshTotal.value = entries.length;
  if (arrange.value.sort === "quota") {
    clearTimer();
    freezeVisibleOrder();
    listFreezeTimer = setTimeout(() => {
      if (!current()) return;
      listFreezeTimer = undefined;
      freezeRanks();
    }, 15000);
  }
  try {
    for (const [id, refresh] of entries) {
      if (!current()) return;
      if (providerRefreshRemaining(id, now()) > 0) { listRefreshSkipped.value += 1; continue; }
      const outcome = await refresh();
      if (!current()) return;
      // A passive read already owned this row: nothing was sent. Core's queued
      // marker is not a settled answer either; its own retry will deliver one.
      if (outcome === "skipped") { listRefreshSkipped.value += 1; continue; }
      if (outcome === "queued") { listRefreshQueued.value += 1; continue; }
      markProviderRefreshed(id, now());
      listRefreshDone.value += 1;
    }
  } finally {
    if (!current()) return;
    // Let the final report's rank reach the rows before taking the one new
    // frozen order; otherwise the finish would freeze the previous answer.
    await nextTick();
    if (!current()) return;
    if (clearListFreeze()) freezeRanks();
    listRefreshBusy.value = false;
    startListCooldown();
  }
}

armArrangement();
onBeforeUnmount(() => {
  cancelListRefresh();
  if (listCooldownTimer !== undefined) clearInterval(listCooldownTimer);
});
</script>

<template>
  <section class="library-page ai-services">
    <div class="page-heading service-page-heading">
      <div><h1>AI 服务</h1><p>连接提供商，把它们组合成可复用的组和时段。</p></div>
    </div>
    <div class="service-tabs" role="tablist" aria-label="AI 服务视图">
      <button id="service-providers-tab" type="button" role="tab" :disabled="!!policy?.session.value && tab !== 'providers'" data-provider-tab="providers" aria-controls="service-providers-panel" :aria-selected="tab === 'providers'" @click="tab = 'providers'">提供商 <span>{{ providers.length }}</span></button>
      <button id="service-groups-tab" type="button" role="tab" data-provider-tab="groups" aria-controls="service-groups-panel" :aria-selected="tab === 'groups'" :disabled="!!policy?.session.value && tab !== 'groups'" @click="tab = 'groups'">组 <span>{{ document?.groups.length ?? 0 }}</span></button>
      <button id="service-schedules-tab" type="button" role="tab" data-provider-tab="schedules" aria-controls="service-schedules-panel" :aria-selected="tab === 'schedules'" :disabled="!!policy?.session.value && tab !== 'schedules'" @click="tab = 'schedules'">时段 <span>{{ document?.schedules.length ?? 0 }}</span></button>
    </div>
    <div v-if="tab !== 'providers'" :id="`service-${tab}-panel`" role="tabpanel" :aria-labelledby="`service-${tab}-tab`">
      <template v-if="policy"><GroupsTab v-if="tab === 'groups'" :document="document" :flow="policy" :disabled="policyDisabled ?? disabled" :open-group-id="pendingGroup" @opened-group="groupOpened" @navigate-route="emit('navigate-route', $event)" /><SchedulesTab v-else :document="document" :flow="policy" :disabled="policyDisabled ?? disabled" @navigate-group="navigateGroup" @navigate-route="emit('navigate-route', $event)" /></template>
      <p v-else class="supporting">组和时段的编辑器尚未就绪，请重新连接。</p>
    </div>
    <div v-else id="service-providers-panel" role="tabpanel" aria-labelledby="service-providers-tab">
      <div class="provider-directory">
        <div class="service-toolbar">
          <label class="service-search provider-search"><span class="service-sr">搜索提供商</span><input v-model="query" type="search" aria-label="搜索提供商" placeholder="搜索名称、模型或地址" maxlength="256" /></label>
          <div class="provider-arrange">
            <SegmentedControl v-model="sortModel" :options="sortOptions" label="排列提供商" size="sm" />
            <button type="button" class="provider-group-toggle" :aria-pressed="arrange.grouped" data-provider-group-toggle @click="toggleGrouped">按服务商分组</button>
          </div>
          <div class="service-toolbar-actions">
            <button type="button" class="provider-list-refresh" data-provider-list-refresh aria-label="刷新所有提供商的额度" :disabled="listRefreshDisabled" @click="refreshAllProviders"><RefreshIcon :spinning="listRefreshBusy" /><span>{{ listRefreshLabel }}</span></button>
            <span class="service-sr" role="status">{{ listRefreshRemaining > 0 ? listRefreshOutcomes : "" }}</span>
            <button class="primary-action" data-new-provider :disabled="disabled" @click="editProvider()">新建提供商</button>
          </div>
        </div>
        <p v-if="!providers.length" class="empty-state">还没有提供商。点「新建提供商」添加一个 AI 服务，再为它选择模型。</p>
        <div v-else ref="listRoot" class="provider-simple-list" aria-label="提供商列表" :aria-busy="arrange.sort === 'quota' && !ready">
          <div v-for="(group, index) in display.groups" :key="group.key" v-show="arrange.grouped" class="provider-group" :data-drag-target="arrange.grouped ? `group:${group.key}` : undefined" :role="group.heading ? 'group' : undefined" :aria-labelledby="group.heading ? headingID(index) : undefined">
            <div v-if="group.heading" :id="headingID(index)" class="provider-group-heading" :data-drag-id="dragEnabled ? `group:${group.key}` : undefined" :tabindex="dragEnabled ? 0 : undefined" @pointerdown="dragHeading($event, group.key)" @keydown="dragHeadingKey($event, group.key)">{{ headingText(group) }}</div>
            <div v-for="p in group.members" :key="p.id" :ref="hostRef(rowHost('grouped', p.id))" class="provider-row-slot"></div>
          </div>
          <div v-show="!arrange.grouped" class="provider-flat-rows">
            <div v-for="id in display.flat" :key="id" :ref="hostRef(rowHost('flat', id))" class="provider-row-slot"></div>
          </div>
          <Teleport v-for="p in providers" :key="p.id" :to="activeRowHost(p.id)" :disabled="!activeRowHost(p.id)">
            <ProviderListItem v-show="visibleIDs.has(p.id)" :style="{ order: rowOrder(p.id) }" :item="p" :document="document" :snapshot="snapshot" :connected="!!connected" :disabled="disabled" :base-url="baseURL(p)" :expanded="selected === p.id" :fetch="fetch" :quota-fetch="quotaFetch ?? fetch" :quota-open="quotaOpen" :now="props.now" :drag="dragEnabled ? dragged : undefined" :drag-id="rowDragId(p.id)" @open="openProvider(p.id)" @close="closeProvider" @rank="onRank" @quota-refresh="onQuotaRefresh" @edit="(id, deleting) => editProvider(id, deleting)" />
          </Teleport>
          <p v-if="!filtered.length" class="service-list-empty" role="status">没有匹配的提供商</p>
        </div>
        <p class="service-sr" aria-live="polite">{{ announcement }}</p>
      </div>
    </div>
  </section>
</template>
<style scoped>
/* Rows live in slots that follow the actual visual sequence: the grouped tree
   nests them in their service wrapper, the flat tree lists them in sorted order.
   The list itself is a flex column so grouped wrappers keep their DOM order. */
.provider-simple-list { display: flex; flex-direction: column; }
.provider-row-slot { display: contents; }
</style>
