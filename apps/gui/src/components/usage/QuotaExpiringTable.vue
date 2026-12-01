<script setup lang="ts">
import { computed } from "vue";
import type { QuotaExpiringWindow } from "../../control/quota-expiring-types";
import {
  quotaExpiringPeriodLabel, quotaExpiringProviderText, quotaExpiringRemainingPercent,
  quotaExpiringResetText, quotaExpiringRows, quotaExpiringValueText,
} from "./quota-expiring-format";

const props = withDefaults(defineProps<{ items: readonly QuotaExpiringWindow[]; now?: number; enabled?: boolean }>(), { enabled: true });
const clock = computed(() => props.now ?? Date.now());
const rows = computed(() => quotaExpiringRows(props.items));
</script>

<template>
  <section v-if="enabled !== false && rows.length" class="quota-expiring" aria-label="7 天内会重置的额度" data-quota-expiring>
    <h3>7 天内会重置的额度</h3>
    <div class="quota-expiring-table">
      <table>
        <thead><tr><th>账号</th><th>窗口</th><th class="r">还剩</th><th>重置</th><th class="r">约值</th></tr></thead>
        <tbody>
          <tr v-for="item in rows" :key="`${item.provider}\u0000${item.window_id}\u0000${item.resets_at}`" :class="{ stale: item.stale }" :data-quota-expiring-stale="item.stale ? 'true' : undefined">
            <td>{{ quotaExpiringProviderText(item) }}</td>
            <td>{{ quotaExpiringPeriodLabel(item.period) }}</td>
            <td class="r">
              {{ quotaExpiringRemainingPercent(item) }}%
              <span v-if="item.stale" class="stale-tag">数据较旧</span>
            </td>
            <td>{{ quotaExpiringResetText(item, clock) }}</td>
            <td class="r" :data-quota-expiring-value="item.remaining_value_usd === null ? 'null' : 'value'">{{ quotaExpiringValueText(item.remaining_value_usd) }}</td>
          </tr>
        </tbody>
      </table>
    </div>
  </section>
</template>

<style scoped>
.quota-expiring { display: grid; gap: 8px; min-width: 0; }
.quota-expiring h3 { margin: 0; font-size: 13px; font-weight: 600; color: var(--muted); }
.quota-expiring-table { overflow-x: auto; }
table { border-collapse: collapse; width: 100%; font-size: 13px; font-variant-numeric: tabular-nums; }
th { font-size: 12px; font-weight: 500; color: var(--muted); text-align: left; padding: 6px 8px; border-bottom: 1px solid var(--border); white-space: nowrap; }
td { padding: 7px 8px; border-bottom: 1px solid var(--border); vertical-align: top; }
th.r, td.r { text-align: right; }
tr.stale td { color: var(--muted); }
.stale-tag { margin-left: 6px; font-size: 11px; color: var(--warning); white-space: nowrap; }
</style>
