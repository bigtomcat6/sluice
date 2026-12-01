<script setup lang="ts">
import { computed, nextTick, ref, useId, watch } from "vue";
import { MAX_MEMBERS, MAX_RULES, cardKey, groupCards, reachesLegacyAllocation, specModeOf, type Card, type ConfigDocument, type PolicyGroup, type PolicyRule } from "../../control/config-client";
import { allocationModeText, cardName, instanceSpecLabel, INSTANCE_TRIAL_NOTE, modelName } from "../../routepure";
import { addCard, cardChoices, cardFromKey, modelsFor, moveCard, notParticipating, removeCard, rowKey as cardRow } from "../../routing/list-edit";
import { providerDisplayGroups } from "../../models/provider-groups";
import { isAllocationMode } from "../../control/allocation";
import { routingExtensions } from "../../control/routing-extensions";
import { useDragReorder } from "../../composables/useDragReorder";
import { ELSE_MISSING, ELSE_MODEL_MISSING } from "../../composables/usePolicyDraft";
import SegmentedControl from "../SegmentedControl.vue";

// Spec §8.6: failover and allocation groups edit direct member cards in order;
// an allocation mode is explicit and never inferred. A rules group reads
// "如果 [时段] → [卡片]" with 否则 fixed and required last.
// spec_mode absent is the un-converted legacy plane; a converted group mixes
// concrete provider+model instances in user order. An allocation group keeps
// its scheduler mode and may opt into the instance plane separately; that
// variant accepts only direct provider/model members.
const props = defineProps<{ group: PolicyGroup; document: ConfigDocument; disabled: boolean }>();
const emit = defineEmits<{ "update:group": [group: PolicyGroup] }>();
const query = ref(""), root = ref<HTMLElement>(), pickerOpen = ref(false);
const editorID = useId().replace(/[^A-Za-z0-9_-]/g, "");
const infoID = `group-info-${editorID}`, pickerID = `group-picker-${editorID}`;
const update = (patch: Partial<PolicyGroup>) => emit("update:group", { ...props.group, ...patch } as PolicyGroup);
// spec_mode is absent on the legacy plane; convert() adds it explicitly when a
// legacy failover/rules group is prepared for the instance plane. Allocation
// groups instead choose their variant at creation and are never converted here.
const convert = (g: PolicyGroup, mode: "min" | "max"): PolicyGroup => ({ ...g, spec_mode: mode } as PolicyGroup);
const name = (c: Card) => cardName(props.document, c);
const mode = computed(() => specModeOf(props.group));
const allocation = computed(() => props.group.kind === "allocation");
const savedAllocationMode = computed(() => props.group.kind === "allocation" ? props.group.mode : undefined);
const instanceMode = computed(() => mode.value !== undefined);
const instanceAllocation = computed(() => allocation.value && instanceMode.value);
// `routingExtensions.allocation_modes` lists the modes this Core actually
// implements. Every other accepted mode is preserved as a saved declaration
// but executes through the sequential fallback.
const allocationModeImplemented = (mode: string) => mode === "sequential" || mode === "balanced" || routingExtensions.allocation_modes.includes(mode as never);
const allocationModeFallback = computed(() => savedAllocationMode.value !== undefined && !allocationModeImplemented(savedAllocationMode.value));
const choices = computed(() => cardChoices(props.document, mode.value, props.group.id, allocation.value).map(c => ({ value: cardKey(c), label: "group" in c ? `组 · ${props.document.groups.find(g => g.id === c.group)?.name ?? c.group}` : name(c) })));
const parse = cardFromKey;
const members = computed(() => props.group.kind === "rules" ? [] : props.group.members);
const kindNote = computed(() => {
  switch (props.group.kind) {
    case "failover": return "故障转移组：按顺序展开每个成员，前面不可用时往后试。";
    case "allocation": {
      const fallback = allocationModeFallback.value ? "当前 Core 暂按顺序执行该已保存模式。" : "";
      return instanceAllocation.value
        ? `实例分配组（${allocationModeText(savedAllocationMode.value ?? "sequential")} · ${mode.value}）：只包含具体的提供商/模型实例，按所选分配模式使用；顺序分配按成员顺序，均衡分配参考实时负载。${fallback}`
        : `分配组（${allocationModeText(savedAllocationMode.value ?? "sequential")}）：直接成员按所选模式使用；顺序分配按成员顺序，均衡分配参考实时负载。组内后备仍留在组内。${fallback}`;
    }
    case "rules": return "规则组：从上往下找第一个此刻在时段内的“如果”，都不在时走“否则”。";
  }
});
const pool = computed(() => notParticipating(props.document, members.value, query.value, mode.value, allocation.value).filter(c => !("group" in c && c.group === props.group.id)));
const rules = computed<PolicyRule[]>(() => props.group.kind === "rules" ? props.group.rules : []);
const elseCard = computed(() => props.group.kind === "rules" ? props.group.else : null);
const elseMissing = computed(() => !!elseCard.value && "provider" in elseCard.value && !elseCard.value.provider);
const elseNeedsModel = computed(() => instanceMode.value && !!elseCard.value && "provider" in elseCard.value && !!elseCard.value.provider && !elseCard.value.model);
const needsModel = (c: Card) => instanceMode.value && "provider" in c && !!c.provider && c.model === undefined;
const pending = computed(() => {
  if (props.group.kind === "rules") return props.group.rules.some(r => needsModel(r.then)) || !!elseNeedsModel.value;
  return props.group.members.some(needsModel);
});
const groupRefs = computed(() => instanceAllocation.value ? members.value.filter(c => "group" in c).map(name) : []);
const scheduleName = (id: string) => props.document.schedules.find(s => s.id === id)?.name ?? id;
const modelOptions = (c: Card) => "provider" in c ? modelsFor(props.document, c.provider).map(id => ({ id, taken: (props.group.kind === "rules" ? [] : props.group.members).some(x => "provider" in x && x.provider === c.provider && x.model === id) })) : [];
const specOf = (c: Card) => "provider" in c && c.model !== undefined ? instanceSpecLabel(props.document, c.provider, c.model) : null;
const modeNote = computed(() => allocation.value
  ? instanceAllocation.value
    ? `实例分配组：只包含直接的提供商/模型实例，不能引用组。分配模式决定组内调度，spec_mode 决定 min/max 聚合；两者互相独立。修改不会自动删除成员。${allocationModeFallback.value ? "该扩展模式只是已保存声明，当前 Core 暂按顺序执行。" : ""}`
    : `旧分配组按所选模式调度，仍可包含旧卡片和组；创建时确定变体，已有旧分配组不会在编辑器中跨平面转换。${allocationModeFallback.value ? "该扩展模式只是已保存声明，当前 Core 暂按顺序执行。" : ""}`
  : mode.value === undefined
    ? "legacy：未转换的旧组，仍按公共模型解析。修改排序或模式会准备转换为实例语义；保存后才生效，取消不改配置。"
    : mode.value === "max"
      ? "max：公布各成员逐项上限的可选范围（能力取并集），不代表某一个成员同时支持这些上限的组合；请求仍由当前命中的同一实例完整承接。点“生效”后才写入；放弃/关闭不改保存的配置。"
      : "min：公布各成员逐项下限（能力取交集），按下面的顺序尝试。点“生效”后才写入；放弃/关闭不改保存的配置。");
// Legacy is only a way out of the un-converted plane: it stays the current
// choice until min/max is picked, and a converted group never offers it again.
const modeOptions = computed(() => [
  ...(instanceMode.value ? [] : [{ value: "legacy", label: allocation.value ? "旧分配（legacy）" : "legacy（未转换）" }]),
  { value: "min", label: "min" },
  { value: "max", label: "max" },
]);
const allocationOptions = computed(() => {
  const base = [{ value: "sequential", label: "顺序分配" }, { value: "balanced", label: "均衡分配" }];
  const extra = [
    { value: "quota_first", label: "额度优先" }, { value: "pace", label: "按节奏" },
    { value: "fastest", label: "速度优先" }, { value: "weighted", label: "按权重" },
  ];
  return [...base, ...extra]
    .filter(option => allocationModeImplemented(option.value) || option.value === savedAllocationMode.value)
    .map(option => allocationModeImplemented(option.value) ? option : { ...option, label: `${option.label}（已保存 · 当前按顺序执行）` });
});
const weighted = computed(() => props.group.kind === "allocation" && props.group.mode === "weighted" && routingExtensions.allocation_modes.includes("weighted"));
const maxed = computed(() => members.value.length >= MAX_MEMBERS);
// Member choices keep exactly notParticipating's eligibility; the display
// grouping only arranges those cards under the provider identities already used
// by the provider list. Groups stay a separate section.
const instanceSections = computed(() => {
  const groups = providerDisplayGroups(props.document.providers, props.document.presets);
  return groups.flatMap(group => {
    const cards = pool.value.filter(c => "provider" in c && group.providers.some(p => p.id === c.provider));
    return cards.length ? [{ key: group.key, name: group.name, cards }] : [];
  });
});
const groupSection = computed(() => pool.value.filter(c => "group" in c));

function setMembers(list: Card[], prepare = false) {
  const next = { ...props.group, members: list } as PolicyGroup;
  const prepared = prepare && specModeOf(props.group) === undefined && props.group.kind !== "allocation" && !reachesLegacyAllocation(props.document, groupCards(next));
  update(prepared ? convert(next, "min") : next);
}
function setRules(list: PolicyRule[], prepare = false) {
  const next = { ...props.group, rules: list } as PolicyGroup;
  const prepared = prepare && specModeOf(props.group) === undefined && props.group.kind === "rules" && !reachesLegacyAllocation(props.document, groupCards(next));
  update(prepared ? convert(next, "min") : next);
}
// The allocation mode control is unchanged; a converted instance group gets a
// separate spec_mode choice, and legacy can only be left, never re-selected.
function setAllocationMode(value: string) {
  if (!isAllocationMode(value) || props.group.kind !== "allocation") return;
  if (value !== "weighted") {
    const cleared = members.value.map(card => "provider" in card && card.weight !== undefined ? { ...card, weight: undefined } : card);
    update({ mode: value, members: cleared } as Partial<PolicyGroup>);
    return;
  }
  update({ mode: value } as Partial<PolicyGroup>);
}
function setWeight(i: number, value: string) {
  const card = members.value[i]; if (!card || !("provider" in card) || !weighted.value) return;
  const weight = Number(value);
  setMembers(members.value.map((item, at) => at === i ? { ...item, weight: Number.isSafeInteger(weight) && weight >= 1 && weight <= 100 ? weight : Number.NaN } : item));
}
function setSpecMode(value: string) {
  // The allocation variant is fixed at creation. Only an existing instance
  // allocation group may switch between min and max here; never convert a
  // legacy allocation group (or its connected routes) from this editor.
  if (allocation.value && mode.value === undefined) return;
  if (value === "min" || value === "max") update({ spec_mode: value } as Partial<PolicyGroup>);
}
function assignMember(i: number, value: string) {
  const c = members.value[i]; if (!c || !("provider" in c) || !value) return;
  setMembers(members.value.map((card, at) => at === i ? { ...c, model: value } : card));
}
function assignThen(i: number, value: string) {
  const r = rules.value[i]; if (!r || !("provider" in r.then) || !value) return;
  setRule(i, { then: { ...r.then, model: value } });
}
function assignElse(value: string) {
  const c = elseCard.value; if (!c || !("provider" in c) || !value) return;
  update({ else: { ...c, model: value } } as Partial<PolicyGroup>);
}
function focusRow(selector: string) { void nextTick(() => root.value?.querySelector<HTMLElement>(selector)?.focus()); }
function moveMember(i: number, to: number) { if (to < 0 || to >= members.value.length) return; setMembers(moveCard(members.value, i, to), true); focusRow(`[data-member="${cardRow(members.value[i]!)}"]`); }
function moveRule(i: number, to: number) {
  if (to < 0 || to >= rules.value.length) return;
  const list = [...rules.value], [rule] = list.splice(i, 1); list.splice(to, 0, rule!);
  setRules(list, true); focusRow(`[data-rule="${rule!.id}"]`);
}
// The whole row drags; the composable owns the 4px / long-press gesture, the
// committed order, the click it swallows and the live announcement.
function dragRows(selector: string, attribute: "member" | "rule") {
  return [...(root.value?.querySelectorAll<HTMLElement>(selector) ?? [])].flatMap(element => {
    const id = element.getAttribute(`data-${attribute}`);
    return id ? [{ id, element }] : [];
  });
}
function dragTargets(sourceId: string) {
  if (props.disabled) return [];
  const memberRows = dragRows("[data-member]", "member");
  return memberRows.some(row => row.id === sourceId) ? memberRows : dragRows("[data-rule]", "rule");
}
function commitDrag(fromId: string, toId: string) {
  const memberIDs = members.value.map(cardRow);
  if (memberIDs.includes(fromId)) {
    const to = memberIDs.indexOf(toId);
    if (to >= 0) moveMember(memberIDs.indexOf(fromId), to);
    return;
  }
  const ids = rules.value.map(rule => rule.id), from = ids.indexOf(fromId), to = ids.indexOf(toId);
  if (from >= 0 && to >= 0) moveRule(from, to);
}
const dragged = useDragReorder({ targets: dragTargets, commit: commitDrag });
const announcement = dragged.announcement;
// Buttons, links and the selects inside a row keep their own gestures; the rest
// of the row starts a drag.
function nestedControl(target: EventTarget | null): boolean {
  return target instanceof Element && !!target.closest("button, a, label, select, input, textarea, option, [contenteditable=''], [contenteditable='true']");
}
function dragPointer(event: PointerEvent, id: string) { if (!nestedControl(event.target)) dragged.pointerdown(event, id); }
function dragKey(event: KeyboardEvent, id: string) { if (!nestedControl(event.target)) dragged.keydown(event, id); }

function togglePicker() {
  if (props.disabled || maxed.value) return;
  pickerOpen.value = !pickerOpen.value;
  if (!pickerOpen.value) { query.value = ""; return; }
  void nextTick(() => root.value?.querySelector<HTMLElement>("[data-member-search]")?.focus());
}
function addFromPicker(c: Card) {
  if (props.disabled || maxed.value) return;
  setMembers(addCard(members.value, c), "provider" in c && c.model !== undefined);
}
watch(() => members.value.length, length => { if (length >= MAX_MEMBERS) { pickerOpen.value = false; query.value = ""; } }, { immediate: true });
watch(() => props.group.id, () => { pickerOpen.value = false; query.value = ""; });

function addRule() {
  const first = props.document.schedules[0]; if (!first || rules.value.length >= MAX_RULES) return;
  let n = rules.value.length + 1; while (rules.value.some(r => r.id === `r${n}`)) n++;
  const id = `r${n}`;
  setRules([...rules.value, { id, if: first.id, then: props.document.providers[0] ? { provider: props.document.providers[0].id } : { provider: "" } }]);
}
function setRule(i: number, patch: Partial<PolicyRule>) { setRules(rules.value.map((r, at) => at === i ? { ...r, ...patch } : r)); }
</script>
<template>
  <div ref="root" class="group-editor" :data-group-editor="group.id" :data-kind="group.kind">
    <div class="ge-name-row">
      <label class="tg-field ge-name"><span>组名</span><input data-group-name maxlength="64" :value="group.name" :disabled="disabled" @input="update({ name: ($event.target as HTMLInputElement).value })" /></label>
      <span class="ge-info-wrap">
        <button type="button" class="icon-button ge-info" data-group-info aria-label="组说明" :aria-describedby="infoID"><span aria-hidden="true">ⓘ</span></button>
        <span :id="infoID" class="ge-tip" role="tooltip">
          <span>{{ kindNote }}</span>
          <span>ID：<code>{{ group.id }}</code></span>
          <span data-group-trial>一个组内的成员可以各自使用不同模型；{{ INSTANCE_TRIAL_NOTE }}</span>
          <span data-group-mode-note>{{ modeNote }}</span>
        </span>
      </span>
    </div>

    <div v-if="allocation" class="ge-mode">
      <span class="ge-mode-label">分配模式</span>
      <SegmentedControl data-allocation-mode size="sm" label="分配模式" :model-value="(group as Extract<PolicyGroup, { kind: 'allocation' }>).mode" :options="allocationOptions" :disabled="disabled" @update:model-value="setAllocationMode" />
    </div>
    <div v-if="!allocation || instanceAllocation" class="ge-mode">
      <span class="ge-mode-label">{{ allocation ? '实例聚合' : '聚合模式' }}</span>
      <SegmentedControl data-group-mode size="sm" :label="allocation ? '实例聚合模式' : '聚合模式'" :model-value="mode ?? 'legacy'" :options="modeOptions" :disabled="disabled" @update:model-value="setSpecMode" />
    </div>
    <p v-if="pending || groupRefs.length" class="tg-invalid" role="status" data-group-pending>
      <template v-if="groupRefs.length">实例分配组只能包含直接的提供商/模型实例；请先移出组 {{ groupRefs.join('、') }}。</template>
      <template v-if="pending">已准备转换为实例语义，但还有成员没有选择具体模型；保存前请为每个成员选好模型。</template>
    </p>

    <template v-if="group.kind === 'failover' || allocation">
      <div class="ge-sub">
        <h3 class="ge-h">{{ allocation ? '直接成员' : '成员' }} <small>{{ members.length }} / {{ MAX_MEMBERS }}</small></h3>
        <button type="button" class="ge-open" data-open-member-picker :disabled="disabled || maxed" :title="maxed ? `成员最多 ${MAX_MEMBERS} 个，先移出一个再添加` : undefined" :aria-expanded="pickerOpen" :aria-controls="pickerOpen ? pickerID : undefined" @click="togglePicker">＋ 添加成员</button>
      </div>
      <ol class="ge-list" data-member-list>
        <li v-for="(c, i) in members" :key="cardKey(c)" class="ge-row" :class="{ 'ge-draggable': !disabled }" tabindex="0" :data-member="cardRow(c)" @pointerdown="dragPointer($event, cardRow(c))" @keydown="dragKey($event, cardRow(c))" @click="dragged.consumeClick($event)">
          <span class="ge-n">{{ i + 1 }}</span><span class="ge-name">{{ name(c) }}<small v-if="'group' in c"> · 组</small></span>
          <label v-if="needsModel(c)" class="ge-assign"><span class="tg-sr">具体模型</span><select :value="''" :disabled="disabled" :aria-label="`为 ${name(c)} 选择具体模型`" data-member-model @change="assignMember(i, ($event.target as HTMLSelectElement).value)"><option value="" disabled>选具体模型…</option><option v-for="m in modelOptions(c)" :key="m.id" :value="m.id" :disabled="m.taken">{{ modelName(document, m.id) }}{{ m.taken ? '（已在组里）' : '' }}</option></select></label>
          <span v-else-if="specOf(c)" class="ge-spec" data-member-spec>{{ specOf(c)!.explicit ? '独立规格' : '未实体化 · 当前生效' }} · {{ specOf(c)!.text }}</span>
          <label v-if="weighted && 'provider' in c" class="ge-weight"><span>权重</span><input :value="c.weight ?? 1" type="number" min="1" max="100" step="1" :disabled="disabled" :aria-label="`${name(c)} 的权重`" @input="setWeight(i, ($event.target as HTMLInputElement).value)"></label>
          <span class="ge-btns"><button type="button" class="icon-button" data-member-remove :disabled="disabled" :aria-label="`移出 ${name(c)}`" @click="setMembers(removeCard(members, i))">×</button></span>
        </li>
      </ol>
      <p v-if="!members.length" class="tg-invalid" role="status">至少放一个成员</p>
      <div v-if="pickerOpen && !maxed" :id="pickerID" class="ge-picker" data-member-picker role="group" aria-label="添加组成员">
        <label class="tg-field ge-search"><span>搜索</span><input v-model="query" type="search" data-member-search :placeholder="allocation ? '搜索名称' : '搜索实例、提供商或组'" maxlength="64" :disabled="disabled" /></label>
        <div class="ge-sections">
          <section v-for="(section, index) in instanceSections" :key="section.key" class="ge-group" :data-member-group="section.key" :aria-labelledby="`${pickerID}-instance-${index}`">
            <h4 :id="`${pickerID}-instance-${index}`">{{ section.name }}</h4>
            <div class="ge-items"><button v-for="c in section.cards" :key="cardKey(c)" type="button" :data-member-add="cardRow(c)" :disabled="disabled" @click="addFromPicker(c)">＋ {{ name(c) }}</button></div>
          </section>
          <section v-if="groupSection.length" class="ge-group" data-member-groups :aria-labelledby="`${pickerID}-groups`">
            <h4 :id="`${pickerID}-groups`">组</h4>
            <div class="ge-items"><button v-for="c in groupSection" :key="cardKey(c)" type="button" :data-member-add="cardRow(c)" :disabled="disabled" @click="addFromPicker(c)">＋ {{ name(c) }}</button></div>
          </section>
          <p v-if="!pool.length" class="tg-note">没有可加入的了</p>
        </div>
      </div>
    </template>

    <template v-else-if="group.kind === 'rules'">
      <h3 class="ge-h">规则 <small>从上往下，第一条命中的生效</small></h3>
      <ol class="ge-list" data-rule-list>
        <li v-for="(r, i) in rules" :key="r.id" class="ge-row ge-rule" :class="{ 'ge-draggable': !disabled }" tabindex="0" :data-rule="r.id" @pointerdown="dragPointer($event, r.id)" @keydown="dragKey($event, r.id)" @click="dragged.consumeClick($event)">
          <span class="ge-n">{{ i + 1 }}</span>
          <label class="ge-sel"><span>如果</span><select data-rule-if :value="r.if" :disabled="disabled" :aria-label="`第 ${i + 1} 条规则的时段`" @change="setRule(i, { if: ($event.target as HTMLSelectElement).value })"><option v-for="s in document.schedules" :key="s.id" :value="s.id">{{ s.name }}</option><option v-if="!document.schedules.some(s => s.id === r.if)" :value="r.if">{{ scheduleName(r.if) }}（不存在）</option></select></label>
          <span aria-hidden="true">→</span>
          <label class="ge-sel"><span class="tg-sr">走向</span><select data-rule-then :value="cardKey(r.then)" :disabled="disabled" :aria-label="`第 ${i + 1} 条规则走向`" @change="setRule(i, { then: parse(($event.target as HTMLSelectElement).value) })"><option v-if="needsModel(r.then)" :value="cardKey(r.then)">{{ name(r.then) }}（还没选模型）</option><option v-for="c in choices" :key="c.value" :value="c.value">{{ c.label }}</option></select></label>
          <label v-if="needsModel(r.then)" class="ge-sel ge-assign"><span>模型</span><select :value="''" :disabled="disabled" :aria-label="`第 ${i + 1} 条规则走向的具体模型`" data-rule-model @change="assignThen(i, ($event.target as HTMLSelectElement).value)"><option value="" disabled>请选择…</option><option v-for="m in modelOptions(r.then)" :key="m.id" :value="m.id">{{ modelName(document, m.id) }}</option></select></label>
          <span v-else-if="specOf(r.then)" class="ge-spec" data-rule-spec>{{ specOf(r.then)!.explicit ? '独立规格' : '未实体化 · 当前生效' }} · {{ specOf(r.then)!.text }}</span>
          <span class="ge-btns"><button type="button" class="icon-button" data-rule-remove :disabled="disabled" :aria-label="`删除第 ${i + 1} 条规则`" @click="setRules(rules.filter((_, at) => at !== i))">×</button></span>
        </li>
      </ol>
      <button type="button" data-add-rule :disabled="disabled || !document.schedules.length || rules.length >= MAX_RULES" @click="addRule">添加“如果”</button>
      <p v-if="!document.schedules.length" class="tg-note">先在“时段”标签页建一个时段，才能添加“如果”。</p>
      <div class="ge-row ge-rule ge-else" data-else>
        <span class="ge-n">否</span>
        <label class="ge-sel"><span>否则</span><select data-else-card :value="elseMissing ? '' : cardKey(elseCard!)" :disabled="disabled" @change="update({ else: parse(($event.target as HTMLSelectElement).value) } as Partial<PolicyGroup>)"><option v-if="elseMissing" value="" disabled>请选择…</option><option v-if="!elseMissing && elseNeedsModel" :value="cardKey(elseCard!)">{{ name(elseCard!) }}（还没选模型）</option><option v-for="c in choices" :key="c.value" :value="c.value">{{ c.label }}</option></select></label>
        <label v-if="elseNeedsModel" class="ge-sel ge-assign"><span>模型</span><select :value="''" :disabled="disabled" data-else-model @change="assignElse(($event.target as HTMLSelectElement).value)"><option value="" disabled>请选择…</option><option v-for="m in modelOptions(elseCard!)" :key="m.id" :value="m.id">{{ modelName(document, m.id) }}</option></select></label>
        <span v-else-if="specOf(elseCard!)" class="ge-spec" data-else-spec>{{ specOf(elseCard!)!.explicit ? '独立规格' : '未实体化 · 当前生效' }} · {{ specOf(elseCard!)!.text }}</span>
        <span class="tg-note">固定在最后</span>
      </div>
      <p v-if="elseMissing" class="tg-invalid" role="status" data-else-missing>{{ ELSE_MISSING }}</p>
      <p v-else-if="elseNeedsModel" class="tg-invalid" role="status" data-else-model-missing>{{ ELSE_MODEL_MISSING }}</p>
    </template>
    <p class="ge-sr" aria-live="polite">{{ announcement }}</p>
  </div>
</template>
<style scoped>
.group-editor { display: grid; gap: 8px; min-width: 0; }
.ge-name-row { display: flex; align-items: flex-end; gap: 8px; min-width: 0; }
.ge-name { flex: 1 1 auto; min-width: 0; }
.ge-info-wrap { position: relative; flex: none; padding-bottom: 8px; }
.ge-info { width: 24px; height: 24px; font-size: 13px; font-weight: 600; }
.ge-tip {
  position: absolute; top: calc(100% + 6px); right: 0; z-index: 5; display: grid; gap: 5px;
  width: 1px; height: 1px; min-width: 0; max-width: min(320px, calc(100vw - 48px));
  padding: 10px 12px; border: 1px solid var(--border-strong); border-radius: 8px;
  overflow: hidden; white-space: nowrap; pointer-events: none;
  background: var(--panel); color: var(--ink); font-size: 12px; line-height: 1.5;
  box-shadow: var(--shadow-pop);
  /* Kept in the accessibility tree for aria-describedby; only clipped until shown. */
  clip-path: inset(50%);
}
/* The bridge closes the gap between the button and the panel, so a pointer
   crossing into the tooltip does not dismiss it. */
.ge-tip::before { content: ""; position: absolute; inset: auto 0 100%; height: 8px; }
.ge-info-wrap:hover .ge-tip, .ge-info-wrap:focus-within .ge-tip {
  width: max-content; height: auto; min-width: 220px; overflow: visible; white-space: normal;
  clip-path: none; pointer-events: auto;
}
.ge-mode { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; max-width: 520px; }
.ge-mode-label { color: var(--muted-text); font-size: 12px; }
.ge-weight { display: inline-flex; align-items: center; gap: 4px; font-size: 12px; color: var(--muted-text); }
.ge-weight input { width: 64px; }
.ge-h { margin: 0; font-size: 13px; font-weight: 500; } .ge-h small { color: var(--muted-text); font-weight: 400; margin-left: 6px; }
.ge-sub { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 8px; margin-top: 8px; }
.ge-list { list-style: none; margin: 0; padding: 0; display: grid; gap: 6px; }
.ge-row { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; padding: 7px 9px; border: 1px solid var(--border); border-radius: 8px; background: var(--panel); min-width: 0; }
.ge-draggable { cursor: grab; }
.ge-row:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 1px; }
.ge-else { border-style: dashed; background: var(--surface); }
.ge-n { flex: none; width: 22px; height: 22px; display: inline-grid; place-items: center; border-radius: 50%; background: var(--subtle); font-size: 11px; font-weight: 600; }
.ge-name { flex: 1 1 120px; min-width: 0; overflow-wrap: anywhere; } .ge-name small { color: var(--muted-text); }
.ge-sel { display: inline-flex; align-items: center; gap: 6px; flex: 1 1 150px; min-width: 0; font-size: 12px; color: var(--muted-text); } .ge-sel select { flex: 1; min-width: 0; }
.ge-btns { display: inline-flex; gap: 2px; margin-left: auto; }
.ge-btns .icon-button { flex: none; width: 28px; height: 28px; font-size: 14px; }
.ge-assign { flex: 0 1 240px; color: var(--muted-text); }
.ge-spec { font-size: 11.5px; color: var(--muted-text); overflow-wrap: anywhere; }
.ge-picker { display: grid; gap: 10px; padding: 10px 12px; border: 1px solid var(--border); border-radius: 8px; background: var(--surface); }
.ge-search { margin: 0; }
.ge-sections { display: grid; gap: 10px; }
.ge-group h4 { margin: 0 0 6px; color: var(--muted-text); font-size: 11.5px; font-weight: 500; }
.ge-items { display: flex; flex-wrap: wrap; gap: 6px; }
.ge-items button { white-space: nowrap; }
.ge-sr { position: absolute; width: 1px; height: 1px; padding: 0; margin: -1px; overflow: hidden; clip: rect(0 0 0 0); white-space: nowrap; border: 0; }
@media (pointer: coarse) {
  .ge-info, .ge-open, .ge-btns .icon-button, .ge-items button { min-height: 44px; }
  .ge-btns .icon-button { min-width: 44px; }
  .ge-mode :deep(.foundation-segment) { min-height: 44px; }
}
@media (max-width: 480px) {
  .ge-name-row { flex-wrap: wrap; }
  .ge-info-wrap { align-self: center; padding-bottom: 0; }
  .ge-tip { right: auto; left: 0; }
}
</style>
