<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from "vue";
import { invoke } from "@tauri-apps/api/core";
import { listen, type UnlistenFn } from "@tauri-apps/api/event";
import CheckRow from "./CheckRow.vue";
import { decodeReminderSettings, type ReminderPeriod, type ReminderSettings, type ReminderSettingsView } from "../transport/reminders";
import type { SettingsInvoke } from "../transport/settings";

const props = defineProps<{ invoke?: SettingsInvoke; disabled?: boolean }>();
const call = props.invoke ?? invoke;
const view = ref<ReminderSettingsView | null>(null);
const hours = ref(12), minimum = ref(30);
const busy = ref(false), loading = ref(true), error = ref("");
const periodOptions: { value: ReminderPeriod; label: string }[] = [
  { value: "week", label: "周" },
  { value: "month", label: "月" },
  { value: "short", label: "5 小时" },
  { value: "day", label: "天" },
];
const ready = computed(() => view.value !== null && !loading.value);
const permission = ref<ReminderSettingsView["permission"]>();
const denied = computed(() => (permission.value ?? view.value?.permission) === "denied");

function apply(next: ReminderSettingsView): void {
  view.value = next;
  hours.value = next.hours_before;
  minimum.value = next.min_remaining_percent;
}
async function load(): Promise<void> {
  loading.value = true;
  try {
    apply(decodeReminderSettings(await call("reminders_get")));
    error.value = "";
  } catch {
    error.value = "通知设置暂时不可用";
  } finally {
    loading.value = false;
  }
}
async function save(next: ReminderSettings): Promise<void> {
  if (props.disabled || busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    apply(decodeReminderSettings(await call("reminders_set", { settings: next })));
  } catch {
    error.value = "通知设置没有保存";
    if (view.value) apply(view.value);
    else { hours.value = 12; minimum.value = 30; }
  } finally {
    busy.value = false;
  }
}
function current(): ReminderSettings | null {
  const value = view.value;
  if (!value) return null;
  return { enabled: value.enabled, hours_before: value.hours_before, min_remaining_percent: value.min_remaining_percent, periods: [...value.periods] };
}
function setEnabled(enabled: boolean): void {
  const value = current();
  if (value) void save({ ...value, enabled });
}
function setHours(event: Event): void {
  const value = current();
  if (!value) return;
  const raw = (event.target as HTMLInputElement).value;
  const next = Number(raw);
  if (!Number.isInteger(next) || next < 1 || next > 72) {
    error.value = "提前小时数需要是 1–72 的整数";
    hours.value = value.hours_before;
    return;
  }
  void save({ ...value, hours_before: next });
}
function setMinimum(event: Event): void {
  const value = current();
  if (!value) return;
  const raw = (event.target as HTMLInputElement).value;
  const next = Number(raw);
  if (!Number.isInteger(next) || next < 5 || next > 95) {
    error.value = "剩余比例需要是 5–95 的整数";
    minimum.value = value.min_remaining_percent;
    return;
  }
  void save({ ...value, min_remaining_percent: next });
}
function togglePeriod(period: ReminderPeriod, checked: boolean): void {
  const value = current();
  if (!value) return;
  const periods = checked
    ? [...value.periods.filter(item => item !== period), period]
    : value.periods.filter(item => item !== period);
  void save({ ...value, periods });
}
watch(() => props.disabled, disabled => { if (disabled) busy.value = false; }, { flush: "sync" });
let active = true;
let unlisten: UnlistenFn | undefined;
onMounted(async () => {
  try {
    const off = await listen<unknown>("quota-reminder-permission", ({ payload }) => {
      if (payload === "denied" || payload === "granted" || payload === "unknown") permission.value = payload;
    });
    if (active) unlisten = off;
    else off();
  } catch { /* Browser preview has no native event transport. */ }
  if (active) void load();
});
onUnmounted(() => { active = false; unlisten?.(); });
</script>

<template>
  <section class="settings-group" aria-labelledby="reminder-settings-title" data-reminder-settings>
    <h2 id="reminder-settings-title">通知</h2>
    <p v-if="loading" class="supporting">正在读取通知设置…</p>
    <template v-else-if="ready">
      <CheckRow
        name="quota_reminder_enabled"
        data-reminder-enabled
        :model-value="view?.enabled ?? false"
        :disabled="disabled || busy"
        title="额度快重置还剩很多时提醒"
        description="额度快到期、还剩不少时发系统通知；同一个账号的同一个窗口每个周期只提醒一次。"
        @update:model-value="setEnabled"
      />
      <div class="setting-row"><span>提前<small>1–72 小时</small></span>
        <span class="setting-control"><input data-reminder-hours type="number" min="1" max="72" step="1" v-model="hours" :disabled="disabled || busy || !view!.enabled" aria-label="提前小时数" @change="setHours"> 小时</span>
      </div>
      <div class="setting-row"><span>还剩至少<small>5–95%</small></span>
        <span class="setting-control"><input data-reminder-min type="number" min="5" max="95" step="1" v-model="minimum" :disabled="disabled || busy || !view!.enabled" aria-label="剩余比例阈值" @change="setMinimum"> %</span>
      </div>
      <div class="setting-row setting-row-stack"><span>提醒哪些窗口<small>默认只提醒周和月</small></span>
        <div class="reminder-periods">
          <CheckRow
            v-for="option in periodOptions"
            :key="option.value"
            :name="`quota_reminder_${option.value}`"
            :data-reminder-period="option.value"
            :model-value="(view?.periods ?? []).includes(option.value)"
            :disabled="disabled || busy || !view!.enabled"
            :title="option.label"
            @update:model-value="checked => togglePeriod(option.value, checked)"
          />
        </div>
      </div>
      <p v-if="denied" class="warning" role="status" data-reminder-permission>系统通知权限未开</p>
    </template>
    <p v-if="error" class="warning" role="status" data-reminder-error>{{ error }}</p>
  </section>
</template>

<style scoped>
.reminder-periods { display: flex; flex-wrap: wrap; gap: 2px 18px; }
.setting-control { display: inline-flex; align-items: center; gap: 6px; }
input[type="number"] { width: 84px; text-align: right; font-variant-numeric: tabular-nums; }
</style>
