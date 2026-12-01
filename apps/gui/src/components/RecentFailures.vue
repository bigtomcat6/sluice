<script setup lang="ts">
import { computed, nextTick, onUnmounted, ref, toRef, watch } from "vue";
import type { FetchLike } from "../control/api/client";
import type { RoutingRequest, Snapshot } from "../control/api/schema";
import { localClock, localDateTime, requestStatusText, sanitize } from "../control/display";
import { useRequestHistory } from "../composables/useRequestHistory";
import RequestDecision from "./RequestDecision.vue";

const props = defineProps<{ snapshot: Snapshot; connected?: boolean; active?: boolean; fetch: FetchLike; sessionOpen?: boolean; compact?: boolean }>();
const emit = defineEmits<{ open: [] }>();
// Reads need a fresh connection; a stale or dropped stream pauses them but
// keeps the rows and any selected detail already loaded. Only a real
// disconnect claims the data may be stale; a stale snapshot already has the
// page-level status banner.
const live = computed(() => props.active === true);
const offline = computed(() => props.connected === false);
// A failure list covers every issued route, not the live-stage filter. The fixed
// status also keeps failures visible after successful requests push them out
// of the snapshot's recent-50 window.
const flow = useRequestHistory(toRef(props, "snapshot"), live, props.fetch, { fixed: { status: "failed", limit: 50 }, retainOnInactive: true });
const selected = ref<RoutingRequest | null>(null), drawer = ref<HTMLElement | null>(null);
let previousFocus: HTMLElement | null = null;
const providerName = (id: string) => sanitize(props.snapshot.providers.find(provider => provider.id === id)?.name || id);
const serviceOf = (request: RoutingRequest) => providerName(request.effective_provider ?? request.active_provider ?? request.provider);
const upstreamStatus = (request: RoutingRequest) => request.upstream_status === null ? "" : `HTTP ${request.upstream_status}`;
async function open(request: RoutingRequest) {
  if (!live.value || flow.authBlocked.value) return;
  previousFocus = document.activeElement as HTMLElement;
  selected.value = request;
  emit("open");
  await nextTick();
  drawer.value?.focus();
  await flow.openDetail(request.request_id);
}
async function close() {
  flow.closeDetail();
  selected.value = null;
  const target = previousFocus;
  previousFocus = null;
  await nextTick();
  if (target?.isConnected) target.focus();
}
// The live session drawer owns the same screen position. Whichever opens
// second closes the other without stealing focus back.
function closeQuiet() { flow.closeDetail(); selected.value = null; previousFocus = null; }
watch(() => props.sessionOpen, on => { if (on) closeQuiet(); }, { flush: "sync" });
// A different Core epoch invalidates both the rows and any selected detail;
// never show one epoch's detail beside another epoch's list.
watch(() => props.snapshot.server_epoch, () => { if (selected.value) closeQuiet(); }, { flush: "sync" });

// The snapshot stream already carries live updates. Fold them into at most one
// history read per five seconds, and never start one while disconnected.
const AUTO_REFRESH_MS = 5000;
const unsupported = computed(() => flow.unsupported.value);
let lastRead = Date.now(), autoTimer: ReturnType<typeof setTimeout> | undefined;
function clearAuto() { if (autoTimer !== undefined) { clearTimeout(autoTimer); autoTimer = undefined; } }
function autoRefresh() {
  if (!live.value || flow.authBlocked.value || flow.busy.value || unsupported.value) return;
  const due = lastRead + AUTO_REFRESH_MS - Date.now();
  if (due <= 0) { lastRead = Date.now(); void flow.refreshQuiet(); return; }
  if (autoTimer === undefined) autoTimer = setTimeout(() => {
    autoTimer = undefined;
    if (!live.value || flow.authBlocked.value || unsupported.value) return;
    lastRead = Date.now();
    void flow.refreshQuiet();
  }, due);
}
function manualRefresh() {
  if (!live.value || flow.authBlocked.value) return;
  clearAuto();
  lastRead = Date.now();
  void flow.refreshQuiet();
}
// Entering the mounted page already reads once. A reconnect reads at once too;
// its read replaces the retained rows only when a matching epoch result arrives.
watch(() => props.snapshot.sequence, autoRefresh, { flush: "sync" });
// Becoming inactive pauses reads; an already-loaded detail stays visible, only
// a pending one closes. Becoming active reads at once.
watch(live, on => { clearAuto(); if (on) lastRead = Date.now(); else if (selected.value && !flow.detail.value) closeQuiet(); }, { flush: "sync" });
// A rejected credential stops refreshes in the composable; the drawer must not
// stay on an interrupted detail while the list reports the connection error.
watch(() => flow.authBlocked.value, blocked => { if (!blocked) return; clearAuto(); if (selected.value && !flow.detail.value) closeQuiet(); });
onUnmounted(clearAuto);
// A failed read and an unsupported Core already explain the empty table.
const showEmpty = computed(() => live.value && !flow.rows.value.length && !flow.busy.value && !flow.error.value);
</script>
<template>
  <section data-recent-failures class="recent-failures" aria-labelledby="recent-failures-title">
    <div class="recent-list-head">
      <div><h2 id="recent-failures-title">最近失败</h2><p class="supporting">全部路由（不随上方路由筛选变化）· 失败请求 · 最近 50 条</p></div>
      <button type="button" data-recent-refresh :disabled="!live || flow.authBlocked.value || flow.busy.value || unsupported" @click="manualRefresh">刷新最近失败</button>
    </div>
    <p class="supporting recent-retention-note">上游错误仅本次运行留存，可能提前淘汰；重启后清空。错误摘要用于分类，不是上游原文。</p>
    <p v-if="offline" data-recent-offline class="recent-offline">连接中断，数据可能过期。</p>
    <p v-if="flow.error.value" role="status" data-recent-error class="inline-notice recent-error">{{ flow.error.value }}</p>
    <p v-if="flow.busy.value" role="status" class="supporting">正在更新最近失败…</p>
    <p v-if="showEmpty" data-recent-empty class="empty-state">没有最近失败记录。</p>
    <div v-if="flow.rows.value.length" class="table-scroll">
      <table aria-label="最近失败列表"><thead><tr><th>时间</th><th>路由</th><th>服务</th><th>错误摘要</th></tr></thead>
        <tbody><tr v-for="r in flow.rows.value" :key="r.request_id" data-recent-row :data-recent-id="r.request_id" :tabindex="live ? 0 : -1" :aria-disabled="live ? undefined : 'true'" :aria-expanded="selected?.request_id === r.request_id" @click="open(r)" @keydown.enter.prevent="open(r)" @keydown.space.prevent="open(r)">
          <td :title="localDateTime(r.started_at)">{{ localClock(r.started_at) }}</td>
          <td>{{ sanitize(r.endpoint) }}</td>
          <td>{{ serviceOf(r) }}<small v-if="upstreamStatus(r)"> · {{ upstreamStatus(r) }}</small></td>
          <td>{{ requestStatusText(r.status, r.error_code) }}</td>
        </tr></tbody>
      </table>
    </div>
    <div v-if="selected" ref="drawer" data-recent-failure-drawer class="recent-drawer" role="dialog" aria-label="最近失败详情" tabindex="-1" @keydown.esc.stop="close">
      <div class="recent-drawer-head"><div><h2>失败请求</h2><p class="supporting">{{ localClock(selected.started_at) }} · {{ sanitize(selected.endpoint) }} · {{ serviceOf(selected) }}</p></div><button type="button" @click="close">关闭</button></div>
      <p v-if="flow.detailError.value" role="status" class="inline-notice">{{ flow.detailError.value }}</p>
      <RequestDecision v-else-if="flow.detail.value" :detail="flow.detail.value" :compact="compact" />
      <p v-else role="status" class="supporting">正在读取详情…</p>
    </div>
  </section>
</template>

<style scoped>
.recent-failures { margin-top: 16px; padding: 0 20px; background: var(--panel); border: 1px solid var(--border); border-radius: 14px; }
.recent-list-head { display: flex; align-items: flex-end; justify-content: space-between; flex-wrap: wrap; gap: 10px 18px; padding: 16px 0 10px; }
.recent-list-head h2 { margin: 0 0 4px; font-size: 15px; }
.recent-list-head p { margin: 0; }
.recent-retention-note { margin: 0 0 10px; }
.recent-offline { margin: 0 0 10px; padding: 9px 12px; border-radius: 8px; background: var(--warning-surface); color: var(--warning); font-size: 12px; }
.recent-error { margin: 0 0 10px; }
.recent-failures .table-scroll { margin: 8px 0 16px; }
.recent-failures table { font-size: 12px; }
.recent-failures [data-recent-row] { cursor: pointer; }
.recent-failures [data-recent-row]:hover { background: var(--subtle); }
.recent-failures [data-recent-row][aria-expanded="true"] { background: var(--subtle); }
.recent-failures .empty-state { margin: 8px 0 16px; padding: 18px; border-radius: 10px; background: var(--subtle); }
.recent-drawer { position: fixed; z-index: 4; right: 16px; bottom: 16px; width: min(480px, calc(100vw - 32px)); max-height: 85vh; overflow: auto; box-sizing: border-box; background: var(--panel); border: 1px solid var(--border); border-radius: 14px; padding: 18px 20px; box-shadow: var(--shadow-dialog); }
.recent-drawer-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; margin-bottom: 12px; }
.recent-drawer-head h2 { margin: 0 0 4px; font-size: 15px; }
.recent-drawer-head p { margin: 0; }
@media (max-width: 700px) { .recent-failures { padding: 0 14px; } }
</style>
