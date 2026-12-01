<script setup lang="ts">
import { computed } from "vue";
import { summarizeCondition } from "../../targetgroups/summary";
import type { Condition } from "../../control/condition";

const props = withDefaults(defineProps<{ condition: Condition; disabled?: boolean; depth?: number }>(), { disabled: false, depth: 1 });
const emit = defineEmits<{ "update:condition": [condition: Condition] }>();
const kinds = [["all", "全部满足"], ["any", "任意满足"], ["weekday", "星期"], ["time", "时段"], ["date", "日期"]] as const;
const kind = computed(() => Object.hasOwn(props.condition, "all") ? "all" : Object.hasOwn(props.condition, "any") ? "any"
  : Object.hasOwn(props.condition, "weekday") ? "weekday" : Object.hasOwn(props.condition, "time") ? "time" : "date");
const group = computed(() => kind.value === "all" || kind.value === "any");
const children = computed<Condition[]>(() => kind.value === "all" ? (props.condition as { all: Condition[] }).all : kind.value === "any" ? (props.condition as { any: Condition[] }).any : []);
const weekdays = computed<number[]>(() => kind.value === "weekday" ? (props.condition as { weekday: number[] }).weekday : []);
const time = computed(() => kind.value === "time" ? (props.condition as { time: { start: string; end: string } }).time : { start: "", end: "" });
const date = computed(() => kind.value === "date" ? (props.condition as { date: { op: "in" | "not_in"; values: string[] } }).date : { op: "not_in" as const, values: [] as string[] });
const maxDepth = 8;
const canAdd = computed(() => props.depth < maxDepth && !props.disabled);

function replace(next: Condition) { emit("update:condition", next); }
function changeKind(value: string) {
  if (value === "all") replace({ all: [] });
  else if (value === "any") replace({ any: [] });
  else if (value === "weekday") replace({ weekday: [1, 2, 3, 4, 5] });
  else if (value === "time") replace({ time: { start: "09:00", end: "18:00" } });
  else replace({ date: { op: "not_in", values: [] } });
}
function child(index: number, next: Condition) {
  const values = [...children.value]; values[index] = next;
  replace(kind.value === "all" ? { all: values } : { any: values });
}
function removeChild(index: number) {
  const values = children.value.filter((_, at) => at !== index);
  replace(kind.value === "all" ? { all: values } : { any: values });
}
function add(kindToAdd: "leaf" | "group") {
  if (!canAdd.value) return;
  const value: Condition[] = [...children.value, kindToAdd === "group" ? { all: [] } : { weekday: [1, 2, 3, 4, 5] }];
  replace(kind.value === "all" ? { all: value } : { any: value });
}
function toggleDay(day: number) {
  const next = weekdays.value.includes(day) ? weekdays.value.filter(value => value !== day) : [...weekdays.value, day].sort((a, b) => a - b);
  replace({ weekday: next });
}
function setTime(field: "start" | "end", value: string) { replace({ time: { ...time.value, [field]: value } }); }
function setDateOp(op: "in" | "not_in") { replace({ date: { op, values: date.value.values } }); }
function setDates(value: string) {
  const values = [...new Set(value.split(/[\s,，]+/).map(item => item.trim()).filter(Boolean))];
  replace({ date: { op: date.value.op, values } });
}
const dateValue = computed(() => date.value.values.join("\n"));
const crossesMidnight = computed(() => kind.value === "time" && time.value.start > time.value.end);
const timeNoteID = computed(() => `tg-time-note-${props.depth}`);
</script>

<template>
  <div class="tg-condition" :data-condition-kind="kind" :data-condition-depth="depth">
    <div class="tg-condition-head">
      <label class="tg-sr" :for="`tg-kind-${depth}`">条件类型</label>
      <select :id="`tg-kind-${depth}`" data-condition-type :value="kind" :disabled="disabled" @change="changeKind(($event.target as HTMLSelectElement).value)">
        <option v-for="[value, label] in kinds" :key="value" :value="value">{{ label }}</option>
      </select>
      <span class="tg-summary">{{ summarizeCondition(condition) }}</span>
    </div>

    <template v-if="group">
      <p v-if="!children.length" class="tg-invalid" role="status">至少添加一个条件</p>
      <div class="tg-children">
        <div v-for="(childCondition, index) in children" :key="index" class="tg-child">
          <RuleConditionEditor :condition="childCondition" :disabled="disabled" :depth="depth + 1" @update:condition="child(index, $event)" />
          <button class="icon-button" type="button" data-remove-condition :disabled="disabled" :aria-label="`删除第 ${index + 1} 个条件`" @click="removeChild(index)">×</button>
        </div>
      </div>
      <div class="tg-inline">
        <button type="button" data-add-condition :disabled="!canAdd" :title="canAdd ? undefined : `最多 ${maxDepth} 层`" @click="add('leaf')">添加条件</button>
        <button type="button" data-add-group :disabled="!canAdd" :title="canAdd ? undefined : `最多 ${maxDepth} 层`" @click="add('group')">添加分组</button>
      </div>
    </template>

    <div v-else-if="kind === 'weekday'" class="tg-weekdays" role="group" aria-label="星期">
      <button v-for="(name, index) in ['周一','周二','周三','周四','周五','周六','周日']" :key="name" class="tg-day" type="button" :data-weekday-day="index + 1" :aria-pressed="weekdays.includes(index + 1)" :disabled="disabled" @click="toggleDay(index + 1)">{{ name }}</button>
      <p v-if="!weekdays.length" class="tg-invalid" role="status">至少选择一个星期</p>
    </div>

    <div v-else-if="kind === 'time'" class="tg-time">
      <label><span>开始</span><input data-time-start type="text" inputmode="numeric" maxlength="5" placeholder="09:00" :value="time.start" :disabled="disabled" :aria-describedby="crossesMidnight ? timeNoteID : undefined" @change="setTime('start', ($event.target as HTMLInputElement).value)" /></label>
      <span aria-hidden="true">–</span>
      <label><span>结束</span><input data-time-end type="text" inputmode="numeric" maxlength="5" placeholder="18:00 或 24:00" :value="time.end" :disabled="disabled" :aria-describedby="crossesMidnight ? timeNoteID : undefined" @change="setTime('end', ($event.target as HTMLInputElement).value)" /></label>
      <p v-if="crossesMidnight" :id="timeNoteID" data-cross-midnight-note class="tg-note" role="note">
        跨午夜按当前本地日期匹配：00:00–{{ time.end }} 和 {{ time.start }}–24:00 都属于同一天；“周一”表示周一凌晨和周一深夜，不包含周二凌晨。
      </p>
    </div>

    <div v-else class="tg-date">
      <label><span>日期例外</span><select data-date-op :value="date.op" :disabled="disabled" @change="setDateOp(($event.target as HTMLSelectElement).value as 'in' | 'not_in')"><option value="not_in">不在排除日期中</option><option value="in">在指定日期中</option></select></label>
      <label><span>日期（每行或逗号分隔）</span><textarea data-date-values rows="3" :value="dateValue" :disabled="disabled" placeholder="2026-10-01" @change="setDates(($event.target as HTMLTextAreaElement).value)" /></label>
      <p v-if="!date.values.length" class="tg-note">{{ date.op === 'not_in' ? '尚未填写日期例外' : '尚未填写，不会命中' }}</p>
    </div>
  </div>
</template>

<style scoped>
.icon-button { flex: none; width: 28px; height: 28px; font-size: 14px; }
</style>
