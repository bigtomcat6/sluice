<script setup lang="ts">
import { computed, ref } from "vue";
import type { Condition } from "../../control/condition";
import type { Schedule } from "../../control/config-client";
import type { PolicyDraft } from "../../composables/usePolicyDraft";
import { resolvePreviewTime } from "../../targetgroups/preview-time";
import RuleConditionEditor from "../targetgroups/RuleConditionEditor.vue";
import TimezoneSelect from "../targetgroups/TimezoneSelect.vue";
import RulePreview from "../targetgroups/RulePreview.vue";

// Spec §8.6: a schedule is a name, an IANA zone and one condition tree.
const props = defineProps<{ schedule: Schedule; disabled: boolean; flow: Pick<PolicyDraft, "preview">; debounce?: number }>();
const emit = defineEmits<{ "update:schedule": [schedule: Schedule] }>();
const update = (patch: Partial<Schedule>) => emit("update:schedule", { ...props.schedule, ...patch });
// Empty date and time mean "now"; a picked wall clock is read in the schedule's zone.
const date = ref(""), time = ref("");
const resolved = computed(() => !date.value && !time.value ? null : resolvePreviewTime(date.value, time.value || "00:00", props.schedule.timezone));
const at = computed(() => resolved.value?.kind === "valid" ? resolved.value.instants[0]! : null);
const timeNote = computed(() => !resolved.value ? "" : resolved.value.kind === "gap" ? "这个时刻在该时区不存在（夏令时跳过了它），换一个时间。" : resolved.value.kind === "invalid" ? "日期或时间格式不对，正在按现在预览。" : resolved.value.instants.length > 1 ? "这个时刻在该时区出现两次，按第一次预览。" : "");
</script>
<template>
  <div class="schedule-editor" :data-schedule-editor="schedule.id">
    <label class="tg-field"><span>时段名称</span><input data-schedule-name maxlength="64" :value="schedule.name" :disabled="disabled" @input="update({ name: ($event.target as HTMLInputElement).value })" /></label>
    <div class="tg-field tg-zone-field"><span>时区</span><TimezoneSelect :model-value="schedule.timezone" :disabled="disabled" @update:model-value="update({ timezone: $event })" /></div>
    <div class="tg-field"><span>条件</span><RuleConditionEditor :condition="schedule.when" :disabled="disabled" @update:condition="update({ when: $event as Condition })" /></div>
    <div class="tg-inline se-at"><span class="tg-note">预览时刻（{{ schedule.timezone }}，留空表示现在）</span>
      <label><span class="tg-sr">日期</span><input data-preview-date type="date" :value="date" @change="date = ($event.target as HTMLInputElement).value" /></label>
      <label><span class="tg-sr">时间</span><input data-preview-time type="time" :value="time" @change="time = ($event.target as HTMLInputElement).value" /></label>
      <button v-if="date || time" type="button" data-preview-now @click="date = ''; time = ''">用现在</button>
    </div>
    <p v-if="timeNote" class="tg-note" role="status" data-preview-time-note>{{ timeNote }}</p>
    <RulePreview :flow="flow" :schedule="schedule" :at="at" :debounce="debounce" />
  </div>
</template>
<style scoped>
.schedule-editor { display: grid; gap: 10px; min-width: 0; }
.se-at input { width: auto; }
</style>
