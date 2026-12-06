<script setup lang="ts">
import { computed } from "vue";
import type { AllocationNodeWire, AllocationObservation, AllocationPreview, AllocationReason, AllocationScopeLoad, AllocationState } from "../../control/allocation";
import type { ConditionTrace } from "../../control/condition";
import type { ConfigDocument } from "../../control/config-client";
import { compactDecimalString, compactIntegerString, compactNumber } from "../../control/compact-number";
import { localDateTime } from "../../control/display";
import { allocationModeText, instanceName, providerName } from "../../routepure";
import { candidateProtocol, protocolBadgeTitle, protocolLabel } from "../../routing/protocol";
import { sourceText } from "../../routing/order";
import type { RouteProtocol } from "../../transport/opencode-config";
import ProtocolBadge from "./ProtocolBadge.vue";
import StatusTag from "../StatusTag.vue";

// T32: this is only a read-only projection of the decoded C5 preview and
// observation. Boundaries, declared backups, conditions, the Core comparison
// and its reference entry come from the wire. It never re-ranks or flattens
// members, turns unknown loads into zeros, or presents a preview or
// finalize_pending as a confirmed binding.
// `doc` is only a name lookup for the saved configuration; a running-session
// observation has no config document at hand, so ids stay verbatim there.
const props = defineProps<{ doc?: ConfigDocument; preview?: AllocationPreview; observation?: AllocationObservation; compact?: boolean; routeProtocol?: RouteProtocol | null; routeModel?: string }>();

const groupName = (id: string) => props.doc?.groups.find(group => group.id === id)?.name ?? id;
const scheduleName = (id: string) => props.doc?.schedules.find(schedule => schedule.id === id)?.name ?? id;
const kindText = (node: AllocationNodeWire) => {
  switch (node.kind) {
    case "provider": return "提供商";
    case "failover": return "故障转移组";
    case "rules": return "规则组";
    case "allocation": return `分配组 · ${allocationModeText(node.mode)}`;
  }
};
const cardNameOf = (card: { provider: string; model?: string } | { group: string }) => "provider" in card
  ? (props.doc ? card.model === undefined ? providerName(props.doc, card.provider) : instanceName(props.doc, card.provider, card.model) : card.model === undefined ? card.provider : `${card.provider} · ${card.model}`)
  : groupName(card.group);
// The declared card name. A provider node's card is the provider; a group
// node's card is the same group its group_id names.
const nodeName = (node: AllocationNodeWire) => cardNameOf(node.card);
function nodeProtocol(node: AllocationNodeWire) {
  if (!props.routeProtocol || !props.doc || node.kind !== "provider" || !("provider" in node.card)) return null;
  const candidate = candidateProtocol(props.doc, { provider: node.card.provider, ...(node.card.model === undefined ? {} : { model: node.card.model }) }, props.routeModel ?? "", props.routeProtocol);
  if (!candidate || candidate.supported) return null;
  return { label: protocolLabel(candidate.protocol), title: protocolBadgeTitle(nodeName(node), candidate.protocol, props.routeProtocol) };
}
const comparisonText = { ratio: "按并发占用比例比较", count: "按占用数量比较", ordered: "按声明顺序参考", bound: "按已确认分支参考" } as const;
const conditionText = { matched: "命中", not_matched: "未命中", unavailable: "时段不可用" } as const;
const flatTrace = (trace: ConditionTrace): ConditionTrace[] => [trace, ...(trace.children ?? []).flatMap(flatTrace)];
const compactOn = () => props.compact === true;
const countText = (value: number) => compactOn() ? compactNumber(value) : `${value}`;
const loadValue = (value: string | null) => value === null ? "未知" : compactOn() ? compactDecimalString(value) : value;
const loadText = (load: AllocationScopeLoad) => `占用 ${loadValue(load.effective)} / ${load.concurrency === null ? "未设并发上限" : `上限 ${loadValue(load.concurrency)}`}`;

const loadOf = (key: string) => props.preview?.loads.find(load => load.node_key === key);
const decisionOf = (key: string) => props.preview?.decisions.find(decision => decision.node_key === key);
interface Row { node: AllocationNodeWire; depth: number; parent: string | null; backup: boolean; entry: boolean }
// One row per declared node, indented by nesting depth. Rows keep the Core
// order; nothing here is sorted or promoted between boundaries. A node stays a
// direct member of its own group, so an inner failover's declared backups never
// become members of the outer balanced node.
const rows = computed<Row[]>(() => {
  const all = new Map<string, AllocationNodeWire>();
  const indexTree = (node: AllocationNodeWire) => { all.set(node.key, node); node.children.forEach(indexTree); };
  props.preview?.tree?.items.forEach(indexTree);
  const out: Row[] = [];
  // The selector wraps multiple route items (or a route pin) in a synthetic
  // "route" node, so a top-level entry arrives as that node's decision. Match
  // its member_key verbatim against the declared top occurrence; never infer a
  // winner from list order, a selected index, or provider uniqueness.
  const topChosen = decisionOf("route")?.member_key;
  const visit = (node: AllocationNodeWire, depth: number, parent: string | null) => {
    const chosen = parent === null ? topChosen : decisionOf(parent)?.member_key;
    const parentNode = parent === null ? undefined : all.get(parent);
    // A failover, and a sequential allocation, declare a follow-on order:
    // members after the reference entry (or after the first member when Core
    // published no entry) are the declared backup/continuation paths. A
    // balanced node has no such order, so its other members are not backups.
    const ordered = parentNode?.kind === "failover" || parentNode?.kind === "allocation" && parentNode.mode === "sequential";
    const siblings = parentNode?.children ?? [];
    const at = siblings.findIndex(candidate => candidate.key === node.key);
    const chosenIndex = ordered ? (chosen === undefined ? 0 : siblings.findIndex(candidate => candidate.key === chosen)) : -1;
    const backup = chosenIndex >= 0 && at > chosenIndex;
    out.push({ node, depth, parent, backup, entry: chosen === node.key });
    node.children.forEach(child => visit(child, depth + 1, node.key));
  };
  props.preview?.tree?.items.forEach(item => visit(item, 0, null));
  return out;
});
const asOf = computed(() => props.preview ? localDateTime(props.preview.as_of) : "");
const evaluatedAt = computed(() => props.preview?.tree ? localDateTime(props.preview.tree.evaluated_at) : "");
// The selector's synthetic "route" decision chooses between top-level items.
// Its member_key is the exact frozen occurrence key, so the marker comes from
// the wire key and never from list order or a provider's first appearance.
// A pin decision names "route/pin", which is not a declared tree occurrence;
// the separate pin reference already shows it, so no row is marked and no
// other item is substituted.
const routeDecision = computed(() => props.preview?.tree ? decisionOf("route") : undefined);
const routeEntry = computed(() => {
  const key = routeDecision.value?.member_key;
  if (!key) return undefined;
  return props.preview?.tree?.items.find(item => item.key === key);
});
const pinText = computed(() => {
  const provider = props.preview?.pin?.provider;
  if (!provider) return "";
  return `置顶参考：${props.doc ? providerName(props.doc, provider) : provider}（预览，不是绑定）`;
});
const stateText = (state: AllocationState): string => ({
  unassigned: "尚未分配", bound: "已绑定", waiting_capacity: "本地容量等待",
  waiting_429: "上游 429 等待", finalize_pending: "终态确认中", invalidated: "已失效",
})[state];
const reasonText = (reason: AllocationReason): string => ({
  initial: "首次选择", http_failover: "HTTP 故障转移", target_removed: "路由目标已移除",
  model_incompatible: "不再支持当前模型", member_removed: "所选成员已移除",
  rules_changed: "分配规则已实质修改", record_reclaimed: "分配记录已清理",
})[reason];
// Only a Core-confirmed bound state renders as effective; finalize_pending
// keeps the previous confirmed path visible while the barrier is incomplete.
const confirmed = computed(() => props.observation?.state === "bound");
// A wait can start from an already confirmed node path (the request sent and
// is waiting to send again) or before any binding exists. Only a null wire
// path may claim no confirmed path; waiting never becomes success or binding.
const pathHeading = computed(() => {
  const observation = props.observation;
  if (!observation) return "尚未分配：没有确认的节点路径";
  const hasPath = observation.path !== null;
  switch (observation.state) {
    case "bound": return "已确认路径";
    case "finalize_pending": return "当前已确认路径（终态尚未确认）";
    case "invalidated": return "失效前路径（路径不再生效）";
    case "waiting_capacity": return hasPath ? "当前已有确认路径（仍在等待本地容量）" : "尚未分配：没有确认的节点路径";
    case "waiting_429": return hasPath ? "当前已有确认路径（仍在等待上游 429）" : "尚未分配：没有确认的节点路径";
    // Only a null wire path may claim no confirmed path. Unassigned normally
    // has none, but a path present means Core still carries a confirmed node
    // path and the heading must not deny it.
    default: return hasPath ? "当前已有确认路径" : "尚未分配：没有确认的节点路径";
  }
});
const waitKind = (kind: "capacity" | "upstream_429") => kind === "capacity" ? "本地容量等待" : "上游 429 等待";
const elapsedText = (ms: string | null) => ms === null ? "时长未知" : `${compactOn() ? compactIntegerString(ms) : ms} 毫秒`;
// Display names come from the saved document; an unknown member id is echoed
// verbatim instead of being dropped or attributed to another provider.
const memberText = (member: { kind: "provider" | "group"; id: string }) => {
  if (member.kind === "group") return `组成员 ${groupName(member.id)}`;
  const id = member.id;
  return `提供商成员 ${props.doc ? providerName(props.doc, id) : id}`;
};
</script>
<template>
  <div class="allocation-tree" data-allocation-tree>
    <div v-if="preview" class="at-preview">
      <p class="at-meta" data-allocation-asof>观察时点 {{ asOf }}<template v-if="evaluatedAt"> · 条件求值 {{ evaluatedAt }}</template></p>
      <p v-if="preview.state === 'truncated'" class="at-state" role="status" data-allocation-truncated>分配树已截断：只保留有界内的结构，不用未列出的部分补齐。</p>
      <p v-else-if="preview.state === 'unavailable'" class="at-state" role="status" data-allocation-unavailable>分配树暂时不可用，没有参考胜者或当前入口。</p>
      <p v-if="pinText" class="at-pin" data-allocation-pin>{{ pinText }}</p>
      <p v-if="preview.tree?.errors.length" class="at-state" data-allocation-errors>有 {{ countText(preview.tree.errors.length) }} 个时段求值不可用；对应分支保持未知。</p>
      <p v-if="routeDecision" class="at-route-decision" data-route-decision :data-route-comparison="routeDecision.comparison">
        路线层{{ comparisonText[routeDecision.comparison] }}<template v-if="routeEntry">：{{ nodeName(routeEntry) }} 是参考当前入口</template>
      </p>
      <ol v-if="rows.length" class="at-rows" data-at-rows aria-label="分配边界、直接成员与后备">
        <li v-for="row in rows" :key="row.node.key" class="at-node" :data-at-node="row.node.key" :data-kind="row.node.kind"
          :data-mode="'mode' in row.node ? row.node.mode : undefined" :data-depth="row.depth" :data-parent="row.parent ?? ''"
          :data-backup-row="row.backup ? '' : undefined" :data-entry-row="row.entry ? '' : undefined"
          :data-route-entry="row.parent === null && routeEntry?.key === row.node.key ? '' : undefined"
          :data-node-comparison="decisionOf(row.node.key)?.comparison ?? ''"
          :class="`at-depth-${Math.min(row.depth, 6)}`">
          <div class="at-head"><span class="at-name">{{ nodeName(row.node) }}</span><ProtocolBadge v-if="nodeProtocol(row.node)" :label="nodeProtocol(row.node)!.label" :title="nodeProtocol(row.node)!.title" /><StatusTag class="at-kind">{{ kindText(row.node) }}</StatusTag>
            <StatusTag v-if="row.backup" class="at-backup" tone="warning" data-backup>后备路径</StatusTag>
            <StatusTag v-if="row.entry" class="at-entry" data-entry>参考当前入口</StatusTag>
            <StatusTag v-if="decisionOf(row.node.key)" class="at-entry" :data-comparison="decisionOf(row.node.key)!.comparison">本节点{{ comparisonText[decisionOf(row.node.key)!.comparison] }}</StatusTag>
            <StatusTag v-else-if="row.node.children.length" class="at-entry unknown" tone="muted" data-entry-unknown>参考当前入口未知</StatusTag>
          </div>
          <p class="at-src">{{ doc ? sourceText(doc, row.node.source) : row.node.key }}</p>
          <p v-if="decisionOf(row.node.key)?.comparison === 'count'" class="at-count" data-count-note>存在未设并发上限的入口，本节点本次按占用数量比较。</p>
          <details v-for="condition in row.node.conditions" :key="condition.rule_id" class="at-condition" data-condition :data-condition-state="condition.state">
            <summary>条件判断 · 如果 {{ scheduleName(condition.schedule_id) }} · {{ conditionText[condition.state] }}</summary>
            <ul v-if="condition.trace" class="at-trace"><li v-for="(step, index) in flatTrace(condition.trace)" :key="index"><code>{{ step.path }}</code>{{ step.matched ? "满足" : "不满足" }}</li></ul>
            <p v-else class="at-unknown">条件求值不可用，不当作未命中。</p>
          </details>
          <p v-if="loadOf(row.node.key)" class="at-load" data-load :data-load-known="String(loadOf(row.node.key)!.known)">
            <template v-if="!loadOf(row.node.key)!.known">负载未知（观察不可用），不当作 0</template>
            <template v-else>提供商：{{ loadText(loadOf(row.node.key)!.provider) }} · 模型：{{ loadText(loadOf(row.node.key)!.model) }}</template>
          </p>
          <p v-else-if="row.node.kind === 'provider'" class="at-load unknown" data-load :data-load-known="false">负载未知（本次预览没有这个入口的观察），不当作 0</p>
        </li>
      </ol>
      <p class="at-note" data-allocation-note>只读预览参考：边界、当前入口、负载和比较方式只对应上面的观察时点，不保证下一个请求仍选同一项，也不是预订或绑定。</p>
    </div>

    <div v-if="observation" class="at-observation" data-allocation-observation :data-observation-state="observation.state"
      :data-observation-confirmed="String(confirmed)" :data-observation-revision="observation.revision" :data-observation-generation="observation.generation">
      <div class="at-head"><span class="at-name">分配观察</span><StatusTag class="at-kind">{{ stateText(observation.state) }}</StatusTag><StatusTag class="at-state-tag" tone="neutral">{{ reasonText(observation.reason) }}</StatusTag></div>
      <p class="at-meta">修订 {{ observation.revision }} · 代次 {{ observation.generation }} · {{ observation.scope === "allocation" ? "分配路径" : "旧路径" }}</p>
      <section class="at-block" data-observation-path :data-observation-has-path="String(!!observation.path)">
        <h4>{{ pathHeading }}</h4>
        <ol v-if="observation.path" class="at-rows at-flat" data-observation-path-nodes><li v-for="step in observation.path.nodes" :key="step.node_key">{{ groupName(step.group_id) }} · {{ memberText(step.member) }}<small>规则修订 {{ step.rule_epoch }} · 绑定修订 {{ step.binding_revision }}</small></li></ol>
        <p v-else class="at-unknown" data-observation-unassigned>尚未分配：没有确认的节点路径。</p>
      </section>
      <section class="at-block">
        <h4>尝试</h4>
        <p v-if="!observation.attempts.length" class="at-unknown">还没有已持久化的尝试。</p>
        <ol v-else class="at-rows at-flat"><li v-for="attempt in observation.attempts" :key="attempt.number">第 {{ attempt.number }} 次尝试 · {{ attempt.scope === "legacy" ? "旧路径" : "分配路径" }}<template v-if="attempt.path"> · {{ countText(attempt.path.nodes.length) }} 个节点</template></li></ol>
      </section>
      <section class="at-block">
        <h4>等待</h4>
        <p v-if="!observation.waits.length" class="at-unknown">还没有已结束的等待区间。</p>
        <ol v-else class="at-rows at-flat">
          <li v-for="wait in observation.waits" :key="`${wait.attempt}/${wait.kind}`" :data-wait="wait.kind" :data-wait-elapsed="wait.elapsed_ms === null ? 'unknown' : 'known'">第 {{ wait.attempt }} 次尝试 · {{ waitKind(wait.kind) }} · <span :data-wait-zero="wait.elapsed_ms === '0' ? '' : undefined">{{ elapsedText(wait.elapsed_ms) }}</span></li>
        </ol>
        <p class="at-note">只列已结束的真实等待区间；正在等待的区间不补 0，本地容量等待和上游 429 等待不合并。</p>
      </section>
    </div>
  </div>
</template>
<style scoped>
.allocation-tree { display: flex; flex-direction: column; gap: 10px; min-width: 0; font-size: 12.5px; }
.at-preview, .at-observation { display: flex; flex-direction: column; gap: 8px; min-width: 0; }
.at-meta, .at-note, .at-src, .at-unknown { margin: 0; color: var(--muted-text); font-size: 11.5px; overflow-wrap: anywhere; }
.at-head { display: flex; align-items: baseline; flex-wrap: wrap; gap: 4px 8px; min-width: 0; }
.at-name { font-weight: 650; overflow-wrap: anywhere; }
.at-kind, .at-state-tag, .at-entry, .at-backup { flex: none; font-size: 11px; line-height: 18px; }
.at-state { margin: 0; padding: 6px 9px; border-radius: 8px; background: var(--warning-surface); color: var(--warning); font-size: 12px; overflow-wrap: anywhere; }
.at-pin { margin: 0; color: var(--ink); font-size: 12px; overflow-wrap: anywhere; }
.at-route-decision { margin: 0; padding: 5px 8px; border-radius: 8px; background: var(--subtle); color: var(--ink); font-size: 11.5px; overflow-wrap: anywhere; }
.at-count { margin: 0; padding: 5px 8px; border-radius: 8px; background: var(--subtle); color: var(--ink); font-size: 11.5px; overflow-wrap: anywhere; }
.at-rows, .at-trace { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.at-rows > .at-node, .at-rows.at-flat > li { padding: 7px 9px; border: 1px solid var(--border); border-radius: 9px; background: var(--panel); min-width: 0; overflow-wrap: anywhere; }
.at-depth-1 { margin-left: 14px; border-left: 2px solid var(--border-strong); }
.at-depth-2 { margin-left: 28px; border-left: 2px solid var(--border-strong); }
.at-depth-3 { margin-left: 42px; border-left: 2px solid var(--border-strong); }
.at-depth-4, .at-depth-5, .at-depth-6 { margin-left: 52px; border-left: 2px solid var(--border-strong); }
.at-load { margin: 0; color: var(--ink); font-size: 11.5px; overflow-wrap: anywhere; }
.at-load.unknown { color: var(--muted-text); }
.at-condition summary { cursor: pointer; color: var(--muted-text); font-size: 11.5px; overflow-wrap: anywhere; }
.at-condition summary:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 2px; }
.at-trace { margin-top: 5px; color: var(--muted-text); font-size: 11px; }
.at-trace code { overflow-wrap: anywhere; }
.at-block { display: flex; flex-direction: column; gap: 4px; min-width: 0; }
.at-block h4 { margin: 0; font-size: 12px; font-weight: 650; }
.at-rows.at-flat > li small { display: block; color: var(--muted-text); font-size: 10.5px; }
.at-rows.at-flat > li[data-wait] { font-size: 11.5px; }
@media (max-width: 700px) { .at-depth-1 { margin-left: 8px; } .at-depth-2 { margin-left: 14px; } .at-depth-3 { margin-left: 20px; } .at-depth-4, .at-depth-5, .at-depth-6 { margin-left: 24px; } }
@media (prefers-reduced-motion: reduce) { .allocation-tree { scroll-behavior: auto; } }
</style>
