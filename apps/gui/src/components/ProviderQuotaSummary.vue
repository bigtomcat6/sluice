<script setup lang="ts">
import { computed } from "vue";
import { currencyAmount, freePercentNeedsName, localQuotaPositive, mistralQuotaState, monthlyEstimateRemaining, ptsAmount, quotaRemaining, quotaWindowLabel, usdAmount } from "../quotapure";
import type { ProviderQuotaModel } from "../composables/useProviderQuota";
import { commandCodeMonthlyEstimate } from "../control/quota-display";

const props = defineProps<{ model: ProviderQuotaModel }>();
const { visible, loading, status, warning, queued } = props.model;
const windows = computed(() => visible.value?.windows.slice(0, 3) ?? []);
const monthlyEstimate = computed(() => commandCodeMonthlyEstimate(visible.value));
const monthlyRemaining = computed(() => monthlyEstimateRemaining(monthlyEstimate.value));
const monthlyText = computed(() => monthlyEstimate.value?.remaining === null ? "剩余未知" : monthlyRemaining.value ? `剩余约 ${monthlyRemaining.value.text}` : "剩余未估算");
const balances = computed(() => monthlyEstimate.value ? visible.value?.balances.filter(balance => balance.id !== "monthly") : visible.value?.balances);
const rows = computed(() => {
  const freeNamed = freePercentNeedsName(windows.value);
  return windows.value.map(window => {
    const remaining = quotaRemaining(window), free = window.id === "free";
    if (window.unit === "currency") {
      // The compact value stays a percentage like every other vendor. The
      // amount and reset live in the row title and the screen-reader copy, so a
      // narrow column never pushes the label one character per line. PAYG true
      // at zero keeps the row visibly usable instead of an exhausted claim.
      const state = visible.value ? mistralQuotaState(window, visible.value) : null;
      const payg = state?.reached === true && window.payg_enabled === true;
      const amount = window.currency !== undefined && window.remaining !== null ? `剩余 ${currencyAmount(window.remaining, window.currency)}` : "";
      const reset = window.resets_at ? `重置 ${new Date(window.resets_at).toLocaleString()}` : "";
      const detail = [amount, reset].filter(Boolean).join(" · ");
      const text = payg ? "按量付费中" : remaining ? `剩余 ${remaining.text}` : amount || "剩余未知";
      return { id: window.id, label: quotaWindowLabel(window), remaining, meterText: `${remaining?.text ?? ""}${payg ? "（按量付费继续）" : ""}`, text, title: detail, reset: detail, showLabel: true, empty: state?.hardStop === true };
    }
    // AMD Radeon reports daily points, never a currency or a percentage claim for
    // an unknown cap. A zero cap shows the reported spend only.
    if (window.unit === "pts") {
      // The reset time is a row tooltip; the visually hidden copy keeps it in the
      // row's text for assistive technology without crowding the compact meter.
      const reset = window.resets_at ? `重置 ${new Date(window.resets_at).toLocaleString()}` : "", local = window.limit_source === "local" ? "（本地上限）" : "";
      // Core omits limit/remaining for a zero cap; an explicit zero is the same
      // unknown allowance. Suppress the meter even if a malformed peer includes a
      // percentage, so only the reported spend stands. A local cap uses its raw
      // remainder for emptiness because a tiny positive points amount may round
      // the displayed percentage to 0 without being a hard zero.
      const knownCap = window.limit !== null && window.limit > 0 && window.remaining !== null;
      return { id: window.id, label: quotaWindowLabel(window), remaining: knownCap ? remaining : null,
        meterText: `剩余 ${ptsAmount(window.remaining)}${local}`,
        text: knownCap ? `剩余 ${ptsAmount(window.remaining)}${local}` : `已用 ${ptsAmount(window.used)}`,
        showLabel: true, title: reset, reset, empty: knownCap && !localQuotaPositive(window) && remaining?.value === 0 };
    }
    // A usable denominator shows the same remaining percentage as its meter. A
    // units window without one keeps its honest USD remainder instead of a fake 0%.
    // A free percentage hides its name while it is the only percentage, and drops
    // the redundant 剩余; its meter stays labelled for assistive technology.
    const text = !remaining ? window.unit === "units" && window.remaining !== null ? `剩余 ${usdAmount(window.remaining)}` : "剩余未知"
      : free ? remaining.text : `剩余 ${remaining.text}`;
    // A units window without a denominator has no meter but can still show a
    // real zero remainder; it keeps the same danger treatment as a 0% window.
    const empty = remaining?.value === 0 || (!remaining && window.unit === "units" && window.remaining === 0);
    return { id: window.id, label: quotaWindowLabel(window), remaining, meterText: remaining?.text ?? "", text,
      showLabel: !free || remaining === null || freeNamed, title: "", reset: "", empty };
  });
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
      <span v-if="row.showLabel" class="provider-quota-label">{{ row.label }}</span>
      <meter v-if="row.remaining !== null" min="0" max="100" :value="row.remaining.value" :aria-valuetext="row.meterText" :aria-label="`${row.label}额度剩余百分比`">{{ row.remaining.text }}</meter>
      <span v-else class="provider-quota-unknown" aria-hidden="true"></span>
      <span class="provider-quota-left">{{ row.text }}</span>
      <span v-if="row.reset" class="service-sr">{{ row.reset }}</span>
    </span>
    <span v-if="monthlyEstimate" class="provider-quota-bar" :class="{ 'provider-quota-empty': monthlyRemaining?.value === 0 }">
      <span class="provider-quota-label">每月</span>
      <meter v-if="monthlyRemaining" min="0" max="100" :value="monthlyRemaining.value" :aria-valuetext="monthlyRemaining.text" aria-label="每月额度剩余百分比（估算）">{{ monthlyRemaining.text }}</meter>
      <span v-else class="provider-quota-unknown" aria-hidden="true"></span>
      <span class="provider-quota-left">{{ monthlyText }}</span>
    </span>
    <span v-if="visible && visible.windows.length > 3" class="provider-quota-summary-note">另有 {{ visible.windows.length - 3 }} 个额度窗口</span>
    <span v-for="balance in balances" :key="balance.id" class="provider-quota-balance"><template v-if="balance.unit === 'units'">用量包 {{ usdAmount(balance.remaining) }}</template><template v-else>{{ balance.unit === 'USD' ? '钱包' : '余额' }} {{ balance.exact_decimal ?? balance.remaining ?? '未知' }} {{ balance.unit }}</template></span>
    <span v-if="note" class="provider-quota-summary-note">{{ note }}</span>
    <span v-if="showStatus" class="provider-quota-summary-note">{{ status }}</span>
  </span>
</template>
