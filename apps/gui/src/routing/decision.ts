// Where a recorded request's first choice came from (spec §5.5, §8.8). The
// record keeps only manual / target_group, so a pin and a plain list entry
// read the same; group and schedule names come from the current document.
import type { ConfigDocument } from "../control/config-client";
import type { DecisionTrace } from "../control/history-client";

export const MANUAL_SOURCE = "名单或置顶";
export function decisionSourceText(d: Pick<DecisionTrace, "source" | "group_id" | "rule_id">, doc?: ConfigDocument | null): string {
  if (d.source === "manual") return MANUAL_SOURCE;
  if (d.source !== "target_group") return "未知";
  const group = doc?.groups.find(g => g.id === d.group_id), name = group?.name ?? d.group_id ?? "未知的组";
  if (d.rule_id === null) return `${name} › 否则`;
  const rule = group?.kind === "rules" ? group.rules.find(r => r.id === d.rule_id) : undefined;
  const schedule = rule ? doc?.schedules.find(s => s.id === rule.if)?.name ?? rule.if : `规则 ${d.rule_id}`;
  return `${name} › 如果 ${schedule}`;
}
