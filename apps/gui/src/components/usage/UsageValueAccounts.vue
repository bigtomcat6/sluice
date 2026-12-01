<script setup lang="ts">
import { computed } from "vue";
import type { UsageValueAccount } from "../../control/usage-value-types";
import type { UsageValuePhase } from "../../composables/useUsageValue";
import { usageValueAccountName, usageValueAmountView } from "./usage-value-format";

const props = defineProps<{
  accounts: UsageValueAccount[] | null;
  providers?: readonly { id: string; name: string }[] | null;
  phase: UsageValuePhase;
  error: string;
}>();

const rows = computed(() => (props.accounts ?? []).map(account => ({
  ...account,
  name: usageValueAccountName(account.provider_id, props.providers),
  cumulativeView: usageValueAmountView(account.cumulative),
  recentView: usageValueAmountView(account.last_30_days),
})));
// An unsupported older Core has no estimates to add; hide the additive card
// entirely rather than presenting it as an error on an otherwise usable tab.
const visible = computed(() => props.phase !== "unsupported" && (rows.value.length > 0 || props.phase === "error"));
const statusText = computed(() => {
  if (props.phase === "stale") return props.error || "数据已过期，显示上次读取的 USD 估算。";
  if (props.phase === "error") return props.error || "USD 估算暂时不可用";
  return "";
});
</script>

<template>
  <section v-if="visible" class="card usage-value-accounts" data-usage-value-list
    :data-usage-value-state="phase" aria-label="无额度账号 USD 估算">
    <div v-if="rows.length" class="uva-head">
      <h2>无额度账号估算</h2>
      <span class="supporting">USD</span>
    </div>
    <p v-if="statusText" class="uva-status" :class="{ warning: phase === 'stale' || phase === 'error' }"
      :role="phase === 'error' ? 'alert' : 'status'" aria-live="polite" data-usage-value-status>{{ statusText }}</p>
    <p v-if="rows.length" class="supporting uva-note" data-usage-value-note>按当前模型映射和 USD 标价估算，仅含保留记录，不代表历史账单。</p>
    <ul v-if="rows.length" class="uva-list">
      <li v-for="row in rows" :key="row.provider_id" class="uva-account" :data-usage-value-account="row.provider_id">
        <span class="uva-name">{{ row.name }}</span>
        <span class="uva-metric">
          <span class="uva-label">累计（保留记录）</span>
          <strong class="uva-amount" data-usage-value-cumulative>{{ row.cumulativeView.text }}</strong>
          <span v-if="row.cumulativeView.partial" class="uva-partial" data-usage-value-partial="cumulative">部分</span>
          <span v-else-if="row.cumulativeView.unavailable" class="visually-hidden">暂不可估算</span>
        </span>
        <span class="uva-metric">
          <span class="uva-label">近 30 天</span>
          <strong class="uva-amount" data-usage-value-30d>{{ row.recentView.text }}</strong>
          <span v-if="row.recentView.partial" class="uva-partial" data-usage-value-partial="last_30_days">部分</span>
          <span v-else-if="row.recentView.unavailable" class="visually-hidden">暂不可估算</span>
        </span>
      </li>
    </ul>
  </section>
</template>

<style scoped>
.usage-value-accounts { display: grid; gap: 8px; min-width: 0; }
.uva-head { display: flex; align-items: baseline; justify-content: space-between; gap: 12px; min-width: 0; }
.uva-head h2 { margin: 0; font-size: 14px; }
.uva-head .supporting { margin: 0; }
.uva-status { margin: 0; color: var(--muted-text); font-size: 12px; line-height: 1.55; }
.uva-status.warning { color: var(--warning); }
.uva-note { margin: 0; }
.uva-list { display: grid; gap: 0; margin: 0; padding: 0; list-style: none; }
.uva-account { display: flex; align-items: baseline; flex-wrap: wrap; gap: 6px 18px; padding: 10px 0; border-top: 1px solid var(--border); }
.uva-account:first-child { border-top: 0; padding-top: 2px; }
.uva-name { flex: 1 1 150px; min-width: 0; color: var(--ink); font-size: 13px; overflow-wrap: anywhere; }
.uva-metric { display: inline-flex; align-items: baseline; flex-wrap: wrap; gap: 5px; min-width: 0; font-variant-numeric: tabular-nums; }
.uva-label { color: var(--muted-text); font-size: 11.5px; }
.uva-amount { color: var(--ink); font-size: 13px; }
.uva-partial { padding: 1px 6px; border-radius: 999px; background: var(--warning-surface); color: var(--warning); font-size: 11px; line-height: 1.5; }
</style>
