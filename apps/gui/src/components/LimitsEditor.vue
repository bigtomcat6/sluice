<script setup lang="ts">
import { computed, useId } from "vue";
import {
  MAX_LIMIT_CONCURRENCY, MAX_LIMIT_RATES, MAX_REQUEST_RATE, MAX_TOKEN_RATE,
  type LimitUnit, type LimitWindow, type RouterLimits, type RouterRate,
} from "../control/config-client";
import StatusTag from "./StatusTag.vue";

const props = withDefaults(defineProps<{ title?: string }>(), { title: "限额" });
const limits = defineModel<RouterLimits | undefined>();
const uid = `limits-${useId().replace(/[^A-Za-z0-9_-]/g, "")}`;
const fieldID = (suffix: string) => `${uid}-${suffix}`;
const rates = computed(() => limits.value?.rates ?? []);
const RATE_COMBINATIONS: readonly Pick<RouterRate, "unit" | "per">[] = [
  { unit: "requests", per: "second" },
  { unit: "requests", per: "minute" },
  { unit: "tokens", per: "second" },
  { unit: "tokens", per: "minute" },
];
const RATE_LABELS: Record<LimitUnit, Record<LimitWindow, string>> = {
  requests: { second: "RPS", minute: "RPM" },
  tokens: { second: "TPS", minute: "TPM" },
};
const rateLabel = (rate: Pick<RouterRate, "unit" | "per">) => RATE_LABELS[rate.unit][rate.per];
const duplicateRows = computed(() => {
  const seen = new Set<string>(), duplicate = new Set<number>();
  rates.value.forEach((rate, index) => {
    const key = `${rate.unit}\0${rate.per}`;
    if (seen.has(key)) duplicate.add(index); else seen.add(key);
  });
  return duplicate;
});
const concurrencyValue = computed(() => limits.value?.concurrency ?? "");
const amountBounds = (unit: LimitUnit) => unit === "tokens"
  ? { min: 1, max: MAX_TOKEN_RATE, hint: `${MAX_TOKEN_RATE.toLocaleString("en-US")}` }
  : { min: 1, max: MAX_REQUEST_RATE, hint: `${MAX_REQUEST_RATE.toLocaleString("en-US")}` };

// The editable draft may be temporarily invalid; config-client remains the
// single authority that rejects it before a save is sent.
function commit(next: RouterLimits) {
  const nextRates = next.rates?.length ? next.rates : undefined;
  if (next.concurrency === undefined && !nextRates) { limits.value = undefined; return; }
  limits.value = {
    ...(next.concurrency === undefined ? {} : { concurrency: next.concurrency }),
    ...(nextRates === undefined ? {} : { rates: nextRates }),
  };
}
function setConcurrency(event: Event) {
  const raw = (event.target as HTMLInputElement).value.trim();
  const next = { ...(limits.value ?? {}) };
  if (raw === "") delete next.concurrency; else next.concurrency = Number(raw);
  commit(next);
}
function setRate(index: number, patch: Partial<RouterRate>) {
  const next = rates.value.map((rate, i) => i === index ? { ...rate, ...patch } : rate);
  commit({ ...(limits.value ?? {}), rates: next });
}
function setRateLimit(index: number, event: Event) {
  const raw = (event.target as HTMLInputElement).value.trim();
  setRate(index, { limit: raw === "" ? 0 : Number(raw) });
}
function addRate() {
  if (rates.value.length >= MAX_LIMIT_RATES) return;
  const used = new Set(rates.value.map(rate => `${rate.unit}\0${rate.per}`));
  const combination = RATE_COMBINATIONS.find(candidate => !used.has(`${candidate.unit}\0${candidate.per}`))
    ?? RATE_COMBINATIONS[RATE_COMBINATIONS.length - 1]!;
  commit({ ...(limits.value ?? {}), rates: [...rates.value, { ...combination, limit: 1 }] });
}
function removeRate(index: number) {
  commit({ ...(limits.value ?? {}), rates: rates.value.filter((_, i) => i !== index) });
}
</script>
<template>
  <section class="limits-editor" :aria-label="props.title" data-limits-editor>
    <div class="limits-heading">
      <h4 :id="fieldID('title')">{{ props.title }}</h4>
      <StatusTag class="limits-trial" data-limits-trial>试用</StatusTag>
    </div>
    <label class="limits-concurrency" :for="fieldID('concurrency')">并发上限
      <input :id="fieldID('concurrency')" data-limit-concurrency name="limits_concurrency" type="number" inputmode="numeric"
        min="1" :max="MAX_LIMIT_CONCURRENCY" step="1" placeholder="不限" :value="concurrencyValue" @input="setConcurrency">
    </label>
    <p class="limits-hint">留空表示不限（1–{{ MAX_LIMIT_CONCURRENCY }}）。</p>
    <div class="limits-rates" role="group" :aria-labelledby="fieldID('rates')">
      <div class="limits-rates-heading"><span :id="fieldID('rates')">速率规则</span><span>最多 {{ MAX_LIMIT_RATES }} 条</span></div>
      <p v-if="!rates.length" class="limits-hint" data-limits-no-rates>没有速率规则。</p>
      <div v-for="(rate, index) in rates" :key="index" class="limits-rate" :data-limit-rate="index">
        <StatusTag class="limits-rate-badge" data-rate-badge :aria-label="rateLabel(rate)">{{ rateLabel(rate) }}</StatusTag>
        <input data-rate-limit name="limits_rate_limit" type="number" inputmode="numeric"
          :aria-label="`第 ${index + 1} 条速率规则的数量`" :aria-invalid="duplicateRows.has(index) ? 'true' : undefined"
          :min="amountBounds(rate.unit).min" :max="amountBounds(rate.unit).max" step="1"
          :value="rate.limit" @input="setRateLimit(index, $event)">
        <select data-rate-unit name="limits_rate_unit" :aria-label="`第 ${index + 1} 条速率规则的单位`" :value="rate.unit" @change="setRate(index, { unit: ($event.target as HTMLSelectElement).value as LimitUnit })">
          <option value="requests">请求</option>
          <option value="tokens">token</option>
        </select>
        <select data-rate-per name="limits_rate_window" :aria-label="`第 ${index + 1} 条速率规则的窗口`" :value="rate.per" @change="setRate(index, { per: ($event.target as HTMLSelectElement).value as LimitWindow })">
          <option value="second">每秒</option>
          <option value="minute">每分钟</option>
        </select>
        <button type="button" data-remove-rate :aria-label="`删除第 ${index + 1} 条速率规则`" @click="removeRate(index)">删除</button>
      </div>
      <p class="limits-hint" data-limits-rate-bounds>请求数 1–{{ amountBounds("requests").hint }}；token 1–{{ amountBounds("tokens").hint }}。</p>
      <p v-if="duplicateRows.size" class="warning" role="status" data-limit-duplicate>同一范围里，单位和窗口相同的速率规则只能有一条。</p>
      <button type="button" data-add-rate :disabled="rates.length >= MAX_LIMIT_RATES" @click="addRate">添加速率规则</button>
    </div>
  </section>
</template>
<style scoped>
.limits-editor { display: grid; gap: 10px; min-width: 0; padding: 12px; border: 1px solid var(--border); border-radius: 8px; background: var(--subtle); }
.limits-heading { display: flex; align-items: center; gap: 8px; min-width: 0; }
.limits-heading h4 { margin: 0; font-size: 13px; font-weight: 600; overflow-wrap: anywhere; }
.limits-trial { white-space: nowrap; }
.limits-concurrency { display: grid; gap: 6px; max-width: 220px; font-size: 12px; }
.limits-concurrency input { padding: 7px 9px; }
.limits-hint { margin: 0; color: var(--muted-text); font-size: 12px; line-height: 1.55; overflow-wrap: anywhere; }
.limits-rates { display: grid; gap: 8px; min-width: 0; }
.limits-rates-heading { display: flex; align-items: baseline; justify-content: space-between; gap: 8px; font-size: 12px; }
.limits-rates-heading span:last-child { color: var(--muted-text); }
.limits-rate { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; min-width: 0; --field-pad-y: 6px; --field-pad-x: 8px; }
.limits-rate input { width: 130px; }
.limits-rate button { padding: 5px 9px; }
.limits-rate-badge { min-width: 38px; font-weight: 600; justify-content: center; }
.limits-editor > button { justify-self: start; }
@media (max-width: 600px) {
  .limits-rate input { flex: 1 1 100px; width: auto; }
  .limits-rate select { flex: 1 1 90px; }
}
</style>
