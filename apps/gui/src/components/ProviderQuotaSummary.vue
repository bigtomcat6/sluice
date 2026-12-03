<script setup lang="ts">
import { computed } from "vue";
import { currencyAmount, localQuotaPositive, mistralQuotaState, monthlyEstimateRemaining, ptsAmount, quotaRemaining, quotaWindowLabel, usdAmount } from "../quotapure";
import type { ProviderQuotaModel } from "../composables/useProviderQuota";
import { useMinuteClock } from "../composables/useMinuteClock";
import { commandCodeMonthlyEstimate } from "../control/quota-display";
import type { QuotaWindow } from "../control/quota-client";
import { quotaMonthlyResetDisplay, quotaResetDisplay, resetTimestamp, type QuotaResetDisplay } from "./provider-quota-reset";
import StatusTag from "./StatusTag.vue";

const props = defineProps<{ model: ProviderQuotaModel; now?: number }>();
const { visible, loading, status, warning, queued } = props.model;
const clock = useMinuteClock();
const now = computed(() => props.now ?? clock.value);
const windows = computed(() => visible.value?.windows.slice(0, 3) ?? []);
const monthlyEstimate = computed(() => commandCodeMonthlyEstimate(visible.value));
const monthlyRemaining = computed(() => monthlyEstimateRemaining(monthlyEstimate.value));
const monthlyText = computed(() => monthlyEstimate.value?.remaining === null ? "剩余未知" : "剩余未估算");
const monthlyTime = computed(() => quotaMonthlyResetDisplay(monthlyEstimate.value?.periodEnd ?? null, visible.value?.plan?.auto_renew, now.value));
const monthlyEmpty = computed(() => monthlyRemaining.value?.value === 0 && !monthlyTime.value.expired);
const balances = computed(() => monthlyEstimate.value ? visible.value?.balances.filter(balance => balance.id !== "monthly") : visible.value?.balances);

interface SummaryRow {
  id: string;
  label: string;
  remaining: { value: number; text: string } | null;
  metered: boolean;
  text: string;
  meterText: string;
  title: string;
  sr: string;
  empty: boolean;
  time: QuotaResetDisplay;
}
// A passed reset hides every stale value, including a merged amount that had no
// meter. Only the reset timestamp remains in the tooltip and the hidden copy.
const resetTitle = (reset: string | null) => reset ? `重置 ${resetTimestamp(reset)}` : "";
const expiredRow = (row: SummaryRow, reset: string | null): SummaryRow => {
  if (!row.time.expired) return row;
  const stamp = resetTitle(reset);
  return { ...row, text: "", title: stamp, sr: stamp, empty: false };
};
// A window that has never run starts its clock on first use; a used window with
// no reset instant says so instead of inventing a time.
const unused = (window: QuotaWindow) => window.used_percent === 0 || window.used === 0;
const rows = computed<SummaryRow[]>(() => windows.value.map(window => {
  const reset = window.resets_at, used = !unused(window);
  if (window.unit === "currency") {
    // The compact value stays a percentage like every other vendor. The amount
    // and reset live in the row title and the screen-reader copy, so a narrow
    // column never pushes the label one character per line. PAYG true at zero
    // keeps the row visibly usable instead of an exhausted claim.
    const state = visible.value ? mistralQuotaState(window, visible.value, now.value) : null;
    const remaining = quotaRemaining(window), payg = state?.reached === true && window.payg_enabled === true;
    // A PAYG row never had a meter. A stale report whose reset just passed still
    // must not add one just because PAYG reached no longer applies.
    const paygStyle = payg || (state?.resetPassed === true && window.payg_enabled === true && remaining?.value === 0);
    const time = quotaResetDisplay(reset, now.value, state?.hardStop === true ? "恢复" : "重置", used);
    const amount = window.currency !== undefined && window.remaining !== null ? `剩余 ${currencyAmount(window.remaining, window.currency)}` : "";
    const detail = [amount, reset ? `重置 ${resetTimestamp(reset)}` : ""].filter(Boolean).join(" · ");
    const text = payg ? "按量付费中" : remaining ? `剩余 ${remaining.text}` : amount || "剩余未知";
    return expiredRow({ id: window.id, label: quotaWindowLabel(window), remaining: time.expired ? remaining : payg ? null : remaining,
      metered: !paygStyle && remaining !== null,
      meterText: `${remaining?.text ?? ""}${payg ? "（按量付费继续）" : ""}`, text,
      title: detail, sr: detail, empty: !time.expired && state?.hardStop === true, time }, reset);
  }
  // AMD Radeon reports daily points, never a currency or a percentage claim for
  // an unknown cap. A zero cap shows the reported spend only. A local cap uses
  // its raw remainder for emptiness because a tiny positive points amount may
  // round the displayed percentage to 0 without being a hard zero.
  if (window.unit === "pts") {
    const local = window.limit_source === "local" ? "（本地上限）" : "";
    const knownCap = window.limit !== null && window.limit > 0 && window.remaining !== null;
    const remaining = knownCap ? quotaRemaining(window) : null, exhausted = knownCap && !localQuotaPositive(window) && remaining?.value === 0;
    const time = quotaResetDisplay(reset, now.value, exhausted ? "恢复" : "重置", used);
    const amount = `剩余 ${ptsAmount(window.remaining)}${local}`, spend = `已用 ${ptsAmount(window.used)}`;
    return expiredRow({ id: window.id, label: quotaWindowLabel(window), remaining, metered: remaining !== null,
      meterText: amount, text: spend, title: knownCap ? amount : "",
      sr: reset ? `重置 ${resetTimestamp(reset)}` : "", empty: !time.expired && exhausted, time }, reset);
  }
  // A usable denominator shows the same remaining percentage as its meter. A
  // units window without one keeps its honest USD remainder instead of a fake 0%.
  const remaining = quotaRemaining(window);
  // A units window without a denominator has no meter but can still show a
  // real zero remainder; it keeps the same danger treatment as a 0% window.
  const exhausted = remaining?.value === 0 || (!remaining && window.unit === "units" && window.remaining === 0);
  const time = quotaResetDisplay(reset, now.value, exhausted ? "恢复" : "重置", used);
  const text = !remaining ? window.unit === "units" && window.remaining !== null ? `剩余 ${usdAmount(window.remaining)}` : "剩余未知" : "";
  return expiredRow({ id: window.id, label: quotaWindowLabel(window), remaining, metered: remaining !== null, meterText: remaining?.text ?? "", text,
    title: "", sr: "", empty: !time.expired && exhausted, time }, reset);
}));
const subscription = computed(() => {
  const plan = visible.value?.plan;
  if (!plan?.resets_at) return null;
  const autoRenew = plan.auto_renew;
  const verb = autoRenew === true ? "续费" : autoRenew === false ? "到期" : "本期结束";
  const time = quotaResetDisplay(plan.resets_at, now.value, verb);
  return { time, badge: autoRenew === true && !time.expired ? "自动续费" : "" };
});
const note = computed(() => warning.value || (visible.value?.status === "partial" ? "部分额度暂不可用" : visible.value?.status === "stale" ? "上次额度，已过时" : ""));
// The status note is normally only the empty-row fallback. A queued answer is a
// live wait, so it stays visible beside retained meters and balances instead of
// being hidden by them.
const showStatus = computed(() => queued.value || (!visible.value?.windows.length && !visible.value?.balances.length && !monthlyEstimate.value));
</script>

<template>
  <span class="provider-quota-summary" :aria-busy="loading">
    <span v-for="row in rows" :key="row.id" class="provider-quota-bar" :class="{ 'provider-quota-empty': row.empty }" :title="row.title || undefined">
      <span class="provider-quota-label">{{ row.label }}</span>
      <template v-if="row.time.expired">
        <template v-if="row.metered">
          <span class="provider-quota-unknown" aria-hidden="true"></span>
          <span class="provider-quota-left">—</span>
        </template>
        <span v-else class="provider-quota-left" data-merged>—</span>
      </template>
      <template v-else-if="row.remaining !== null">
        <meter min="0" max="100" :value="row.remaining.value" :aria-valuetext="row.meterText" :aria-label="`${row.label}额度剩余百分比`">{{ row.remaining.text }}</meter>
        <span class="provider-quota-left">{{ row.remaining.text }}</span>
      </template>
      <span v-else class="provider-quota-left" data-merged>{{ row.text }}</span>
      <span class="provider-quota-time" :data-tone="row.time.tone" :title="row.time.title"><b v-if="row.time.strong">{{ row.time.strong }}</b>{{ row.time.rest }}</span>
      <span v-if="row.sr" class="service-sr">{{ row.sr }}</span>
    </span>
    <span v-if="monthlyEstimate" class="provider-quota-bar provider-quota-estimate" :class="{ 'provider-quota-empty': monthlyEmpty }">
      <span class="provider-quota-label">每月</span>
      <template v-if="monthlyTime.expired">
        <template v-if="monthlyRemaining">
          <span class="provider-quota-unknown" aria-hidden="true"></span>
          <span class="provider-quota-left">—</span>
        </template>
        <span v-else class="provider-quota-left" data-merged>—</span>
      </template>
      <template v-else-if="monthlyRemaining">
        <meter min="0" max="100" :value="monthlyRemaining.value" :aria-valuetext="monthlyRemaining.text" aria-label="每月额度剩余百分比（估算）">{{ monthlyRemaining.text }}</meter>
        <span class="provider-quota-left">{{ monthlyRemaining.text }}</span>
      </template>
      <span v-else class="provider-quota-left" data-merged>{{ monthlyText }}</span>
      <span class="provider-quota-time" :data-tone="monthlyTime.tone" :title="monthlyTime.title"><b v-if="monthlyTime.strong">{{ monthlyTime.strong }}</b>{{ monthlyTime.rest }}</span>
    </span>
    <span v-if="visible && visible.windows.length > 3" class="provider-quota-summary-note">另有 {{ visible.windows.length - 3 }} 个额度窗口</span>
    <span v-if="subscription" class="provider-quota-bar provider-quota-subscription">
      <span class="provider-quota-label">订阅</span>
      <StatusTag v-if="subscription.badge" class="provider-quota-plan-tag" tone="neutral">{{ subscription.badge }}</StatusTag>
      <span class="provider-quota-time" :data-tone="subscription.time.tone" :title="subscription.time.title"><b v-if="subscription.time.strong">{{ subscription.time.strong }}</b>{{ subscription.time.rest }}</span>
    </span>
    <span v-for="balance in balances" :key="balance.id" class="provider-quota-balance"><template v-if="balance.unit === 'units'">用量包 {{ usdAmount(balance.remaining) }}</template><template v-else>{{ balance.unit === 'USD' ? '钱包' : '余额' }} {{ balance.exact_decimal ?? balance.remaining ?? '未知' }} {{ balance.unit }}</template></span>
    <span v-if="note" class="provider-quota-summary-note">{{ note }}</span>
    <span v-if="showStatus" class="provider-quota-summary-note">{{ status }}</span>
  </span>
</template>
