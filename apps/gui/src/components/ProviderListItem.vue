<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import type { ConfigDocument, ConfigProvider } from "../control/config-client";
import type { ProviderConfig, Snapshot } from "../control/api/schema";
import type { FetchLike } from "../control/api/client";
import { credentialText, sanitize } from "../control/display";
import { hasListQuota, useProviderQuota } from "../composables/useProviderQuota";
import { useMinuteClock } from "../composables/useMinuteClock";
import type { DragReorder } from "../composables/useDragReorder";
import type { QuotaRefreshOutcome } from "../composables/useQuota";
import { activeQuotaExhaustion, mistralQuotaState, quotaRank, type QuotaRank } from "../quotapure";
import { createTauriFetch } from "../transport/tauri-fetch";
import BrandLogo from "./BrandLogo.vue";
import DetailDialog from "./DetailDialog.vue";
import ProviderDetails from "./ProviderDetails.vue";
import ProviderQuotaSummary from "./ProviderQuotaSummary.vue";
import StatusTag from "./StatusTag.vue";

const props = defineProps<{ item: ConfigProvider | ProviderConfig; document: ConfigDocument | null; snapshot: Snapshot | null; connected: boolean; disabled: boolean; baseUrl: string; expanded: boolean; fetch?: FetchLike; quotaFetch?: FetchLike; quotaOpen?: (url: string) => Promise<void>; now?: () => number; drag?: DragReorder; dragId?: string }>();
const emit = defineEmits<{ open: []; close: []; edit: [id?: string, deleting?: boolean]; rank: [id: string, rank: QuotaRank]; "quota-refresh": [id: string, refresh: (() => Promise<QuotaRefreshOutcome>) | null] }>();
const known = computed(() => hasListQuota(props.baseUrl));
// One shared minute clock drives every countdown. A test may inject its own
// clock through the existing now prop; production reads the shared tick.
const minute = useMinuteClock();
const clockNow = computed(() => {
  // Always read the shared tick so an injected clock (for example
  // () => Date.now()) resamples on minute ticks and visibility changes, not
  // only when the row happens to recompute for another reason.
  const tick = minute.value;
  return props.now?.() ?? tick;
});
const quota = useProviderQuota(computed(() => ({ provider: props.item.id, revision: props.snapshot?.config_revision ?? "", epoch: props.snapshot?.server_epoch ?? "", connected: props.connected && !!props.snapshot && (known.value || props.expanded), baseURL: props.baseUrl })), props.quotaFetch ?? createTauriFetch().fetch, props.quotaOpen ?? (async () => { throw new Error("open_unavailable"); }), computed(() => props.expanded));
// The Core's confirmed runtime quota freeze is authoritative account state: it
// also covers explicit errors on providers without a quota reader, where no
// report or exhaustion projection can exist. It never rewrites the report's
// percentages; it only raises the same badge and ordering the frozen account
// already has in dispatch.
const runtimeFreeze = computed(() => {
  if (!props.connected) return null;
  const frozen = props.snapshot?.providers.find(provider => provider.id === props.item.id)?.quota_frozen_until;
  return frozen ?? null;
});
// Mistral's badge comes only from the Core exhaustion projection, after PAYG
// and reset checks: a rounded 0% or a passed reset is not a hard stop. AMD also
// needs the projection's known reset: a retained report must not keep its badge
// after the allowance refills. Reading the read state invalidates this computed
// when a poll starts or settles, so a failed refresh still rechecks the clock.
const exhaustion = computed(() => {
  if (runtimeFreeze.value) return { windows: ["monthly"], resets_at: runtimeFreeze.value };
  const current = quota.visible.value;
  if (!current) return null;
  void quota.loading.value;
  void quota.queued.value;
  if (current.vendor === "mistral") return current.windows.some(window => mistralQuotaState(window, current).hardStop) ? current.exhaustion : null;
  if (current.vendor === "amd-radeon-cloud") return activeQuotaExhaustion(current, props.now?.() ?? Date.now());
  return current.exhaustion ?? null;
});
const provider = computed(() => props.document?.providers.find(p => p.id === props.item.id));
const credential = computed(() => props.connected ? credentialText(props.snapshot?.providers.find(p => p.id === props.item.id)?.credential_state) : "凭据状态未知");
// The list only reads ranks through the row's existing quota owner. The quota
// owner starts its first read on mount; before that, "not loading and no report"
// is not evidence that this row settled.
const started = ref(false);
onMounted(() => { started.value = true; });
const failed = computed(() => {
  // A connected, quota-capable owner that is not reading and holds no report is
  // in a terminal state: no binding, no subscription, or a stopped read. It must
  // not keep the first page arrangement waiting for its 15s limit.
  return known.value && props.connected && started.value && !quota.loading.value && !quota.queued.value && !quota.report.value;
});
const rank = computed(() => quotaRank({ hasListQuota: known.value, connected: props.connected, report: quota.report.value, loading: !started.value || quota.loading.value || quota.queued.value, failed: failed.value, frozenUntil: runtimeFreeze.value }, props.now?.() ?? Date.now()));
watch(rank, value => emit("rank", props.item.id, value), { immediate: true });
// The toolbar asks each row for the one quota refresh it already owns. An
// unbound OpenDesign account has no quota to read, while every list-capable
// legacy vendor does.
const canRefreshQuota = computed(() => props.connected && !!props.snapshot && known.value && (!quota.openDesign.value || !!quota.boundRevision.value));
watch(canRefreshQuota, allowed => emit("quota-refresh", props.item.id, allowed ? quota.refresh : null), { immediate: true });

const opener = ref<HTMLButtonElement | null>(null);
function close() { emit("close"); }
function edit(id?: string, deleting?: boolean) { close(); emit("edit", id, deleting); }
function activate(event: MouseEvent) {
  // A completed drag owns the click that follows its pointerup.
  if (props.drag?.consumeClick(event)) return;
  emit("open");
}
function dragPointer(event: PointerEvent) { props.drag?.pointerdown(event, props.dragId ?? `provider:${props.item.id}`); }
function dragKey(event: KeyboardEvent) { props.drag?.keydown(event, props.dragId ?? `provider:${props.item.id}`); }
</script>

<template>
  <div class="provider-simple-entry" :data-drag-id="drag ? `provider:${item.id}` : undefined">
    <button ref="opener" type="button" class="provider-simple-row" :data-provider-select="item.id" aria-haspopup="dialog" :aria-expanded="expanded" @pointerdown="dragPointer" @keydown="dragKey" @click="activate">
      <BrandLogo type="service" :id="item.id" :name="item.name" :preset="item.preset" :base-url="baseUrl" />
      <span class="provider-simple-copy"><b>{{ sanitize(item.name || item.id) }}</b><StatusTag v-if="exhaustion" tone="danger">额度已耗尽</StatusTag><small>{{ item.models.length }} 个模型 · {{ credential }}</small></span>
      <ProviderQuotaSummary v-if="known" :model="quota" :now="clockNow" />
      <span v-else class="provider-no-quota"></span>
      <span class="provider-open-mark" aria-hidden="true">›</span>
    </button>
    <ProviderDetails v-if="expanded && provider && document" :provider="provider" :document="document" :snapshot="snapshot" :connected="connected" :disabled="disabled" :fetch="fetch" :quota="quota" :opener="opener" @edit="edit" @close="close" />
    <DetailDialog v-else-if="expanded" :open="true" :title="sanitize(item.name || item.id)" :opener="opener" close-label="关闭提供商详情" @close="close">
      <article class="service-inspector" data-provider-detail><p>{{ credential }}</p><p class="supporting">配置尚未加载，连接后可以编辑。</p></article>
    </DetailDialog>
  </div>
</template>
