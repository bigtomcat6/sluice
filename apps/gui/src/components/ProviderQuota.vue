<script setup lang="ts">
import { computed, ref, useId } from "vue";
import type { FetchLike } from "../control/api/client";
import type { QuotaWindow } from "../control/quota-client";
import { useProviderQuota, type ProviderQuotaModel } from "../composables/useProviderQuota";
import { commandCodeMonthlyEstimate } from "../control/quota-display";
import { currencyAmount, currencyNote, mistralQuotaState, monthlyEstimateRemaining, paygLabel, ptsAmount, quotaRemaining, usdAmount } from "../quotapure";
import { createTauriFetch } from "../transport/tauri-fetch";
import OpenDesignQuotaAuth from "./OpenDesignQuotaAuth.vue";
import StatusTag from "./StatusTag.vue";

const props = defineProps<{ provider: string; revision: string; epoch: string; connected: boolean; baseURL?: string; fetch?: FetchLike; open?: (url: string) => Promise<void>; model?: ProviderQuotaModel }>();
const model = props.model ?? useProviderQuota(computed(() => ({ provider: props.provider, revision: props.revision, epoch: props.epoch, connected: props.connected, baseURL: props.baseURL })), props.fetch ?? createTauriFetch().fetch, props.open ?? (async () => { throw new Error("open_unavailable"); }));
const { auth, openDesign, loading, warning, status, visible, openDesignVisible } = model;
const windowName: Record<string, string> = { rolling: "5 小时额度", weekly: "每周额度", monthly: "每月额度", daily: "每日", free: "免费额度", plan: "套餐额度", "monthly-vibe": "Vibe 月度额度", "monthly-studio": "API 月度额度（Included API usage）" };
const balanceName: Record<string, string> = { monthly: "每月余额", purchased: "购买余额", free: "免费余额" };
// An unknown OpenDesign window keeps its bounded server ID as the visible label
// instead of rendering an empty or invented category.
const windowLabel = (id: string) => windowName[id] ?? id;
const balanceLabel = (id: string) => balanceName[id] ?? id;
const monthlyEstimate = computed(() => commandCodeMonthlyEstimate(visible.value));
const mistralState = (window: QuotaWindow) => visible.value ? mistralQuotaState(window, visible.value) : null;
const monthlyRemaining = computed(() => monthlyEstimateRemaining(monthlyEstimate.value));
const estimateRemainingPercent = computed(() => monthlyRemaining.value?.value ?? null);
const estimateRemainingText = computed(() => monthlyRemaining.value?.text ?? "");
// AMD's model breakdown is carried on the single allowance window, but its
// reporting period is vendor-defined and undocumented; render it separately
// instead of implying it shares the daily window's range.
const amdWindow = computed(() => {
  const current = visible.value;
  return current?.vendor === "amd-radeon-cloud" ? current.windows[0] : undefined;
});
const balances = computed(() => {
  const current = visible.value;
  if (!current) return [];
  // The estimate replaces the raw monthly balance row; purchased and free
  // balances remain separate and are never mixed into the provisional total.
  return monthlyEstimate.value ? current.balances.filter(balance => balance.id !== "monthly") : current.balances;
});
const stale = computed(() => visible.value?.status === "stale");
// The ready confirmation duplicates the updated time in the heading. Any other
// status text (load, queue, failure, stale) still needs its live line.
const showStatusLine = computed(() => status.value !== "额度已更新");
const notesOpen = ref(false);
const notesID = `quota-notes-${useId().replace(/[^A-Za-z0-9_-]/g, "")}`;
const updatedLabel = computed(() => {
  const value = visible.value?.updated_at;
  if (!value) return "";
  const at = new Date(value);
  return Number.isNaN(at.getTime()) ? "" : `${at.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit", hourCycle: "h23" })} 更新`;
});
const localLimit = computed(() => visible.value?.windows.some(window => window.limit_source === "local") ?? false);
const estimateDanger = computed(() => monthlyEstimate.value?.remaining === 0 || monthlyRemaining.value?.value === 0);
function time(value: string | null) { return value ? new Date(value).toLocaleString() : "未知"; }
function clock(value: string) {
  const at = new Date(value);
  return Number.isNaN(at.getTime()) ? "" : at.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" });
}
// Reset timestamps keep the existing host-local date format and add an explicit
// HH:mm:ss clock, including the 00 seconds of a whole-minute reset.
function resetTime(value: string | null) {
  if (!value) return "未知";
  const at = new Date(value);
  // Explicit date and time fields keep the existing locale date shape while
  // forcing a zero-padded 24-hour clock, so a whole-minute reset still shows
  // its 00 seconds.
  return Number.isNaN(at.getTime()) ? "未知" : at.toLocaleString(undefined, { year: "numeric", month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" });
}
// The compact reset row stays relative to now; the full timestamp remains under
// 数据说明 so the exact value is still available when it matters. Both branches
// keep their existing local date shape and spell out HH:mm:ss, including the 00
// seconds of a whole-minute reset.
function resetText(value: string | null) {
  if (!value) return "重置时间未知";
  const at = new Date(value);
  if (Number.isNaN(at.getTime())) return "重置时间未知";
  const now = new Date(), diff = at.getTime() - now.getTime();
  const when = at.toDateString() === now.toDateString() ? clock(value) : `${at.getMonth() + 1}月${at.getDate()}日 ${clock(value)}`;
  let relative = "已过";
  if (diff > 0) {
    const minutes = diff / 60000;
    if (minutes < 60) relative = `${Math.ceil(minutes)} 分钟后`;
    else if (minutes < 1440) relative = `约 ${Number((minutes / 60).toFixed(1))} 小时后`;
    else relative = `${Math.ceil(minutes / 1440)} 天后`;
  }
  return `${when} 重置 · ${relative}`;
}
function amount(value: number | null) { return value === null ? "未知" : value.toLocaleString(undefined, { maximumFractionDigits: 4 }); }
// Budget cards keep the vendor's currency and show exactly two fractional
// digits in the leading line. The unrounded values remain in 数据说明.
function amount2(value: number, currency?: string) {
  const shown = value.toLocaleString(undefined, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  const zero = (0).toLocaleString(undefined, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  const unit = currency ? ` ${currency}` : "";
  return value > 0 && shown === zero ? `<0.01${unit}` : `${shown}${unit}`;
}
function budgetLine(window: QuotaWindow) {
  if (window.unit !== "currency") return "";
  const figures = [
    window.remaining === null ? "" : `剩余 ${amount2(window.remaining, window.currency)}`,
    window.limit === null ? "" : `共 ${amount2(window.limit, window.currency)}`,
  ].filter(Boolean).join(" / ");
  return [figures, resetText(window.resets_at)].filter(Boolean).join(" · ");
}
// Exact server credits are rendered verbatim; a missing exact value falls back
// to the numeric projection, and only a genuinely unknown count stays 未知.
function credit(value: number | null, exact?: string) { return exact !== undefined ? exact : value === null ? "未知" : String(value); }
function money(value: number | null) {
  if (value === null) return "未知";
  const shown = usdAmount(value);
  return shown === "未知" ? shown : `$${shown.replace(/ USD$/, "")}`;
}
function duration(seconds?: number) {
  if (seconds === undefined) return "未知";
  if (seconds % 86400 === 0 && seconds >= 86400) return `${seconds / 86400} 天`;
  if (seconds % 3600 === 0 && seconds >= 3600) return `${seconds / 3600} 小时`;
  if (seconds % 60 === 0 && seconds >= 60) return `${seconds / 60} 分钟`;
  return `${seconds} 秒`;
}
function amdKnownCap(window: QuotaWindow) { return window.limit !== null && window.limit > 0 && window.remaining !== null; }
function exactZero(value?: string) { return value !== undefined && /^0+$/.test(value); }
function windowDanger(window: QuotaWindow) {
  if (window.unit === "currency") return mistralState(window)?.hardStop === true;
  // A zero or absent AMD cap is not an exhausted allowance; only the reported
  // spend is known, so neither the value nor the bar may claim a red zero.
  if (window.unit === "pts" && !amdKnownCap(window)) return false;
  if (window.remaining !== null) return window.remaining === 0;
  if (window.used_percent !== null) return window.used_percent >= 100;
  return exactZero(window.remaining_exact);
}
function showLimited(window: QuotaWindow) {
  if (window.unit === "currency") return mistralState(window)?.hardStop === true;
  if (window.limited !== true) return false;
  return window.unit !== "pts" || amdKnownCap(window);
}
function meterPercent(window: QuotaWindow) {
  if (window.unit === "percent" || window.unit === "currency") return quotaRemaining(window)?.value ?? null;
  if (window.unit === "pts" && amdKnownCap(window)) return quotaRemaining(window)?.value ?? null;
  return null;
}
function barPercent(window: QuotaWindow) {
  if (window.unit === "percent" || window.unit === "pts" || window.unit === "currency") return null;
  return quotaRemaining(window)?.value ?? null;
}
// Every card leads with the remaining amount. A zero-cap AMD window has no
// remaining value to show, so it keeps the reported spend alone. A currency
// budget leads with its percentage, never the amount, so the card stays aligned
// with every other vendor; the amount line below keeps two decimal places.
function valueText(window: QuotaWindow) {
  if (window.unit === "currency") {
    const left = quotaRemaining(window);
    if (left) return `剩余 ${left.text}`;
    if (window.remaining !== null) return `剩余 ${amount2(window.remaining, window.currency)}`;
    return "剩余 未知";
  }
  if (window.unit === "pts") {
    if (!amdKnownCap(window)) return `已用 ${ptsAmount(window.used)}`;
    return `剩余 ${ptsAmount(window.remaining)}`;
  }
  if (window.unit === "units") return window.remaining === null ? "剩余 未知" : `剩余 ${money(window.remaining)}`;
  if (window.unit === "credits") {
    const left = window.remaining_exact !== undefined ? window.remaining_exact : window.remaining === null ? null : amount(window.remaining);
    return left === null ? "剩余 未知" : `剩余 ${left} credits`;
  }
  const left = quotaRemaining(window);
  return left ? `剩余 ${left.text}` : "剩余 未知";
}
// The old per-window figures remain in 数据说明; only the card's leading value
// changes from used to remaining.
function detailLine(window: QuotaWindow) {
  if (window.unit === "currency") {
    const { used, limit, remaining, currency, used_percent } = window;
    const note = used !== null || limit !== null || remaining !== null ? currencyNote(currency) : "";
    const percent = used_percent === null ? "" : ` · 已用 ${amount(used_percent)}%`;
    return `已用 ${currencyAmount(used, currency)} / 上限 ${currencyAmount(limit, currency)} · 剩余 ${currencyAmount(remaining, currency)}${note}${percent}`;
  }
  if (window.unit === "pts") {
    const local = window.limit_source === "local" ? "（本地上限）" : "";
    const percent = window.used_percent === null ? "" : ` · 已用 ${amount(window.used_percent)}%`;
    return amdKnownCap(window)
      ? `已用 ${ptsAmount(window.used)} / 上限 ${ptsAmount(window.limit)}${local} · 剩余 ${ptsAmount(window.remaining)}${percent}`
      : `已用 ${ptsAmount(window.used)}`;
  }
  if (window.unit === "units") return `已用 ${window.used === null ? "未知" : usdAmount(window.used)} / 上限 ${window.limit === null ? "未知" : usdAmount(window.limit)} · 剩余 ${window.remaining === null ? "未知" : usdAmount(window.remaining)}`;
  if (window.unit === "credits") return `已用 ${credit(window.used, window.used_exact)} / 上限 ${credit(window.limit, window.limit_exact)} credits · 剩余 ${credit(window.remaining, window.remaining_exact)} credits`;
  return `已用 ${window.used_percent === null ? "未知" : `${amount(window.used_percent)}%`} · 剩余 ${quotaRemaining(window)?.text ?? "未知"}`;
}
function estimateValue() {
  const current = monthlyEstimate.value;
  if (!current) return "";
  if (monthlyRemaining.value) return `剩余约 ${monthlyRemaining.value.text}`;
  if (current.remaining !== null) return `剩余 ${amount(current.remaining)} credits`;
  return "剩余未知";
}
</script>
<template>
 <section class="provider-quota" aria-label="订阅额度" :aria-busy="loading">
  <div class="quota-heading">
   <h3>额度</h3>
   <span class="quota-heading-actions">
    <span v-if="stale" class="quota-stale">上次额度 · 已过时</span>
    <span v-else-if="updatedLabel" class="quota-updated">{{ updatedLabel }}</span>
    <button type="button" class="icon-button quota-notes-toggle" data-quota-notes-toggle :aria-expanded="notesOpen" :aria-controls="notesID" aria-label="额度数据说明" @click="notesOpen = !notesOpen">
     <svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="8" cy="8" r="6.2" fill="none" stroke="currentColor" stroke-width="1.4" /><path d="M8 7.1v4M8 4.9h.01" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" /></svg>
    </button>
   </span>
  </div>
  <div v-show="notesOpen" :id="notesID" class="quota-notes quota-data-notes" data-quota-notes>
   <p v-if="visible?.status === 'stale'" class="supporting">当前显示上次额度，数据已过时。</p>
   <p v-if="visible?.status === 'partial' && openDesign" class="supporting">部分额度暂不可用；以下为各侧最近成功更新时间。</p>
   <p v-else-if="visible?.status === 'partial'" class="supporting">部分额度暂不可用。</p>
   <p v-if="visible?.plan?.resets_at" class="supporting">套餐重置：{{ resetTime(visible.plan.resets_at) }}</p>
   <p v-for="w in visible?.windows" :key="`${w.id}-detail`" class="supporting">
    {{ windowLabel(w.id) }}：{{ detailLine(w) }}<span v-if="showLimited(w)"> · 已达限额</span> · 重置时间：{{ resetTime(w.resets_at) }}<template v-if="openDesign"> · 时长 {{ duration(w.duration_seconds) }}<span v-if="w.duration_seconds !== undefined">（{{ w.duration_seconds }} 秒）</span> · 重置方式 {{ w.reset_mode ?? '未知' }} · 窗口更新于 {{ time(w.updated_at ?? null) }}</template>
   </p>
   <p v-if="visible" class="supporting">更新于 {{ time(visible.updated_at) }} · 检查于 {{ time(visible.checked_at) }}</p>
   <template v-if="openDesign && visible">
    <p v-for="b in visible.balances" :key="`${b.id}-time`" class="supporting">钱包更新于 {{ time(b.updated_at ?? null) }}</p>
    <p class="supporting">窗口额度与钱包余额分别来自不同端点；钱包始终按服务端精确十进制显示 USD，不与 credits 相加或换算。</p>
   </template>
   <p v-if="visible?.vendor === 'zro'" class="supporting">免费额度按百分比，套餐额度与用量包按 USD 显示；三者分属不同账户范围，请勿相加。</p>
   <p v-if="visible?.vendor === 'mistral'" class="supporting">月度预算按服务端报告的金额、币种和百分比显示，不按美元换算；Vibe 与 API 分属不同密钥类型，请勿相加。</p>
   <p v-if="visible?.vendor === 'amd-radeon-cloud'" class="supporting">每日额度以 pts 显示；模型行是独立的可选观测明细（也以 pts 显示），统计周期由 AMD 决定，不与账户余额相加。</p>
   <p v-if="localLimit" class="supporting" data-local-limit-note>本地上限来自本机设置，只用于按该上限显示已用比例和剩余；不改变路由、请求上限或 AMD 返回的用量。留空该设置可恢复 AMD 返回的额度。</p>
   <p class="quota-shared-note supporting">多个 key 可能共享账户额度，不要相加。</p>
  </div>
  <p v-if="showStatusLine" role="status" aria-live="polite" data-quota-status class="quota-status">{{ status }}</p>
  <p v-if="warning" class="warning" role="status">{{ warning }}</p>
  <OpenDesignQuotaAuth v-if="openDesign" :state="auth.state.value" :binding="auth.binding.value" :loading="auth.loading.value" :failure="auth.failure.value" :disabled="!connected" @start="auth.start" @open="auth.openActivation" @confirm="auth.confirm" @cancel="auth.cancel" @remove="auth.remove" />
  <template v-if="openDesignVisible">
   <p v-if="openDesignVisible.plan" class="quota-plan">套餐：{{ openDesignVisible.plan.id }}<span v-if="openDesignVisible.plan.resets_at"> · 重置 {{ resetTime(openDesignVisible.plan.resets_at) }}</span></p>
   <div class="quota-windows">
    <div v-for="w in openDesignVisible.windows" :key="w.id" class="quota-window">
     <div class="quota-line"><b>{{ windowLabel(w.id) }}</b></div>
     <p class="quota-window-value" :class="{ danger: windowDanger(w) }">{{ valueText(w) }}<span v-if="showLimited(w)" class="quota-limited"> · 已达限额</span></p>
     <span v-if="barPercent(w) !== null" class="quota-bar-track" :class="{ danger: windowDanger(w) }" role="meter" aria-valuemin="0" aria-valuemax="100" :aria-valuenow="barPercent(w) ?? 0" :aria-label="`${windowLabel(w.id)}剩余百分比`"><span class="quota-bar-fill" :class="{ danger: windowDanger(w) }" :style="{ width: `${barPercent(w)}%` }"></span></span>
     <span v-else class="quota-bar-track" aria-hidden="true"></span>
     <p class="quota-window-reset">{{ resetText(w.resets_at) }}</p>
    </div>
   </div>
   <dl v-if="openDesignVisible.balances.length" class="quota-wallet"><template v-for="b in openDesignVisible.balances" :key="b.id"><dt>钱包余额</dt><dd>{{ b.exact_decimal ?? amount(b.remaining) }} <small>USD</small></dd></template></dl>
  </template>
  <template v-else-if="visible && visible.vendor === 'zro'">
   <p v-if="visible.plan" class="quota-plan">套餐：{{ visible.plan.id }}</p>
   <div class="quota-windows">
    <div v-for="w in visible.windows" :key="w.id" class="quota-window">
     <div class="quota-line"><b>{{ windowLabel(w.id) }}</b></div>
     <p class="quota-window-value" :class="{ danger: windowDanger(w) }">{{ valueText(w) }}<span v-if="showLimited(w)" class="quota-limited"> · 已达限额</span></p>
     <meter v-if="meterPercent(w) !== null" class="quota-meter" :class="{ 'quota-meter-danger': windowDanger(w) }" min="0" max="100" :value="meterPercent(w) ?? 0" :aria-label="`${windowLabel(w.id)}剩余百分比`">{{ quotaRemaining(w)?.text }}</meter>
     <span v-else-if="barPercent(w) !== null" class="quota-bar-track" :class="{ danger: windowDanger(w) }" role="meter" aria-valuemin="0" aria-valuemax="100" :aria-valuenow="barPercent(w) ?? 0" :aria-label="`${windowLabel(w.id)}剩余百分比`"><span class="quota-bar-fill" :class="{ danger: windowDanger(w) }" :style="{ width: `${barPercent(w)}%` }"></span></span>
     <span v-else class="quota-bar-track" aria-hidden="true"></span>
     <p class="quota-window-reset">{{ resetText(w.resets_at) }}</p>
    </div>
   </div>
   <dl v-if="visible.balances.length" class="quota-wallet"><template v-for="b in visible.balances" :key="b.id"><dt>用量包</dt><dd>{{ b.remaining === null ? '未知' : usdAmount(b.remaining) }}</dd></template></dl>
  </template>
  <template v-else-if="visible && visible.vendor === 'amd-radeon-cloud'">
   <div class="quota-windows">
    <div v-for="w in visible.windows" :key="w.id" class="quota-window">
     <div class="quota-line"><b>{{ windowLabel(w.id) }}额度</b><StatusTag v-if="w.limit_source === 'local'" class="quota-local-limit" data-limit-source="local">本地上限</StatusTag></div>
     <p class="quota-window-value" :class="{ danger: windowDanger(w) }">{{ valueText(w) }}<span v-if="showLimited(w)" class="quota-limited"> · 已达限额</span></p>
     <meter v-if="meterPercent(w) !== null" class="quota-meter" :class="{ 'quota-meter-danger': windowDanger(w) }" min="0" max="100" :value="meterPercent(w) ?? 0" :aria-label="`${windowLabel(w.id)}额度剩余百分比`">{{ quotaRemaining(w)?.text }}</meter>
     <span v-else class="quota-bar-track" aria-hidden="true"></span>
     <p class="quota-window-reset">{{ resetText(w.resets_at) }}</p>
    </div>
   </div>
   <section v-if="amdWindow" class="quota-models" aria-label="模型用量">
    <details class="quota-models-detail">
     <summary>模型用量</summary>
     <p class="supporting">统计周期由 AMD 决定（未标明），与额度窗口不一定是同一区间。</p>
     <p v-if="amdWindow.by_model === undefined" class="supporting">模型用量明细未知：服务端本次未报告。</p>
     <p v-else-if="amdWindow.by_model.length === 0" class="supporting">未报告模型用量明细。</p>
     <table v-else>
      <thead><tr><th scope="col">模型</th><th scope="col">请求</th><th scope="col">tokens</th><th scope="col">pts</th></tr></thead>
      <tbody><tr v-for="(row, index) in amdWindow.by_model" :key="`${row.model}-${index}`"><td>{{ row.model }}</td><td>{{ row.requests }}</td><td>{{ row.total_tokens }}</td><td>{{ ptsAmount(row.cost) }}</td></tr></tbody>
     </table>
    </details>
   </section>
  </template>
  <template v-else-if="!openDesign && visible">
   <p v-if="visible.vendor === 'commandcode' && visible.status === 'ready' && visible.plan === null && visible.balances.length">无有效订阅，以下为账户余额</p>
   <p v-if="visible.vendor === 'mistral' && !visible.windows.length" class="supporting">本次未报告月度额度。</p>
   <div class="quota-windows">
    <div v-for="w in visible.windows" :key="w.id" class="quota-window">
     <div class="quota-line"><b>{{ windowLabel(w.id) }}</b></div>
     <p class="quota-window-value" :class="{ danger: windowDanger(w) }">{{ valueText(w) }}<span v-if="showLimited(w)" class="quota-limited"> · 已达限额</span></p>
     <meter v-if="meterPercent(w) !== null" class="quota-meter" :class="{ 'quota-meter-danger': windowDanger(w) }" min="0" max="100" :value="meterPercent(w) ?? 0" :aria-label="`${windowLabel(w.id)}剩余百分比`">{{ quotaRemaining(w)?.text }}</meter>
     <span v-else-if="barPercent(w) !== null" class="quota-bar-track" :class="{ danger: windowDanger(w) }" role="meter" aria-valuemin="0" aria-valuemax="100" :aria-valuenow="barPercent(w) ?? 0" :aria-label="`${windowLabel(w.id)}剩余百分比`"><span class="quota-bar-fill" :class="{ danger: windowDanger(w) }" :style="{ width: `${barPercent(w)}%` }"></span></span>
     <span v-else class="quota-bar-track" aria-hidden="true"></span>
     <p v-if="w.unit === 'currency' && budgetLine(w)" class="quota-window-reset" data-mistral-budget>{{ budgetLine(w) }}</p>
     <p v-else class="quota-window-reset">{{ resetText(w.resets_at) }}</p>
     <p v-if="w.informational" class="supporting" data-informational-note>这个 key 不消耗这份额度</p>
     <template v-if="w.unit === 'currency'">
      <p v-if="mistralState(w)?.reached && w.payg_enabled !== false" class="quota-budget-notice">{{ w.payg_enabled ? '已达预算，继续按量付费' : '已达预算，按量付费未知' }}</p>
      <p class="supporting" data-mistral-payg>按量付费：{{ paygLabel(w) }}</p>
     </template>
    </div>
    <div v-if="monthlyEstimate" class="quota-window quota-estimate">
     <div class="quota-line"><b>每月额度</b></div>
     <p class="quota-window-value" :class="{ danger: estimateDanger }">{{ estimateValue() }}</p>
     <meter v-if="estimateRemainingPercent !== null" class="quota-meter" :class="{ 'quota-meter-danger': estimateDanger }" min="0" max="100" :value="estimateRemainingPercent" aria-label="每月额度剩余百分比（估算）">{{ estimateRemainingText }}</meter>
     <span v-else class="quota-bar-track" :class="{ danger: estimateDanger }" aria-hidden="true"></span>
     <p v-if="monthlyEstimate.periodEnd" class="quota-window-reset">{{ resetText(monthlyEstimate.periodEnd) }}</p>
     <details class="quota-window-meta quota-estimate-meta">
      <summary>估算说明</summary>
      <p v-if="monthlyEstimate.usedPercent !== null">已用约 {{ amount(monthlyEstimate.usedPercent) }}%</p>
      <p v-else-if="monthlyEstimate.remaining === null">已用未知</p>
      <p v-else>已用未估算</p>
      <p v-if="monthlyEstimate.remaining !== null">剩余 {{ amount(monthlyEstimate.remaining) }} credits</p>
      <p v-else>剩余未知</p>
      <p v-if="monthlyEstimate.used !== null">已用估算 {{ amount(monthlyEstimate.used) }} credits</p>
      <p v-else-if="monthlyEstimate.aboveBaseline">暂无法计算月度使用量。</p>
      <p>账期结束：{{ resetTime(monthlyEstimate.periodEnd) }}</p>
     </details>
    </div>
   </div>
   <dl v-if="balances.length" class="quota-wallet"><template v-for="b in balances" :key="b.id"><dt>{{ balanceLabel(b.id) }}</dt><dd>{{ amount(b.remaining) }} credits</dd></template></dl>
  </template>
 </section>
</template>
<style scoped>
.provider-quota{border-top:1px solid var(--border);padding:20px 0;min-width:0;overflow-wrap:anywhere}
.quota-heading{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px 16px;margin-bottom:12px}
.quota-heading h3{margin:0;font-size:13px;font-weight:500}
.quota-heading-actions{display:flex;align-items:center;gap:8px;min-width:0}
.quota-notes-toggle{width:22px;height:22px;flex:none}
.quota-notes-toggle svg{width:13px;height:13px}
.quota-notes{display:grid;gap:2px;margin:0 0 10px}
.quota-notes p{margin:4px 0}
.quota-updated,.quota-stale{font-size:11px;color:var(--muted-text)}
.quota-stale{color:var(--warning)}
.quota-status{font-size:11px;color:var(--muted-text);margin:0 0 6px}
.provider-quota>.warning{font-size:11px;color:var(--warning)}
.quota-plan{font-size:11px;color:var(--muted-text);margin:0 0 8px}
.quota-windows{display:grid;grid-template-columns:repeat(auto-fit,minmax(150px,1fr));gap:18px;margin-top:12px}
.quota-window{padding:12px;border:1px solid var(--border);border-radius:8px;min-width:0}
.quota-line{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:6px;min-width:0}
.quota-line b{font-size:11px;font-weight:500;color:var(--muted-text)}
.quota-window-value{font-size:17px;font-weight:500;line-height:1.4;font-variant-numeric:tabular-nums;color:var(--ink);margin:4px 0 0;overflow-wrap:anywhere}
.quota-window-value.danger{color:var(--danger)}
.quota-limited{font-size:11px;font-weight:400;color:var(--danger)}
.quota-budget-notice{font-size:11px;color:var(--warning);margin:6px 0 0}
.quota-window-reset{font-size:11px;color:var(--muted-text);margin:6px 0 0}
.quota-window meter,.quota-meter{display:block;appearance:none;width:100%;height:4px;margin:8px 0 0;border:0;border-radius:2px;background:var(--seg-track);accent-color:var(--accent-ink)}
.quota-window meter::-webkit-meter-bar,.quota-meter::-webkit-meter-bar{height:4px;border:0;border-radius:2px;background:var(--seg-track);box-shadow:none}
.quota-window meter::-webkit-meter-optimum-value,.quota-meter::-webkit-meter-optimum-value{border-radius:2px;background:var(--accent-ink)}
.quota-window meter::-moz-meter-bar,.quota-meter::-moz-meter-bar{border-radius:2px;background:var(--accent-ink)}
/* A used-up window keeps only a light red track; no fill is drawn on it. */
.quota-window meter.quota-meter-danger,.quota-meter.quota-meter-danger{background:var(--danger-surface);accent-color:var(--danger-surface)}
.quota-window meter.quota-meter-danger::-webkit-meter-bar,.quota-meter.quota-meter-danger::-webkit-meter-bar{background:var(--danger-surface)}
.quota-window meter.quota-meter-danger::-webkit-meter-optimum-value,.quota-meter.quota-meter-danger::-webkit-meter-optimum-value{background:transparent}
.quota-window meter.quota-meter-danger::-moz-meter-bar,.quota-meter.quota-meter-danger::-moz-meter-bar{background:transparent}
.quota-bar-track{display:block;height:4px;margin-top:8px;border-radius:2px;background:var(--seg-track);overflow:hidden}
.quota-bar-track.danger{background:var(--danger-surface)}
.quota-bar-fill{display:block;height:100%;border-radius:2px;background:var(--accent-ink)}
.quota-bar-fill.danger{display:none}
.quota-wallet{display:flex;flex-wrap:wrap;align-items:baseline;gap:4px 12px;margin:14px 0 0;font-size:11px;color:var(--muted-text)}
.quota-wallet dd{margin:0;font-size:11px;font-weight:500;font-variant-numeric:tabular-nums;color:var(--muted-text)}
.quota-wallet small{font-size:11px;color:var(--muted-text);font-weight:400}
.quota-window-meta{font-size:11px;color:var(--muted-text);margin-top:8px}
.quota-window-meta>summary{cursor:pointer}
.quota-window-meta p{margin:6px 0}
.quota-data-notes{margin-top:0}
.quota-estimate-meta{margin-top:8px}
.supporting{font-size:11px;line-height:1.6;color:var(--muted-text)}
.quota-models{margin-top:12px;font-size:11px}.quota-models-detail{color:var(--muted-text)}.quota-models-detail>summary{cursor:pointer}.quota-models-detail p{margin:6px 0}.quota-models table{width:100%;border-collapse:collapse;margin-top:6px;font-variant-numeric:tabular-nums}.quota-models th,.quota-models td{padding:4px 6px;border-bottom:1px solid var(--border);text-align:right;vertical-align:top}.quota-models th:first-child,.quota-models td:first-child{text-align:left;overflow-wrap:anywhere}.quota-models th{color:var(--muted-text);font-weight:500}
.quota-shared-note{font-size:11px;line-height:1.6;color:var(--muted-text);margin:8px 0 0}
@media(pointer:coarse){.quota-notes,.quota-notes-toggle,.quota-shared-note,.quota-window-reset,.quota-window-meta{font-size:13px}.quota-notes-toggle{min-width:44px;min-height:44px}.quota-bar-track{height:6px}.quota-window meter,.quota-meter{height:6px}.provider-quota :deep(.od-auth) button{min-height:44px}}
@media(max-width:480px){.quota-windows{grid-template-columns:minmax(0,1fr);gap:12px}.quota-window{padding:10px}}
</style>
