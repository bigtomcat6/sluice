import type { Condition } from "../control/condition";

const weekdayNames = ["周一", "周二", "周三", "周四", "周五", "周六", "周日"] as const;

function weekdayText(days: number[]): string {
  const sorted = [...new Set(days)].sort((a, b) => a - b);
  if (!sorted.length) return "（未选择星期）";
  const ranges: { start: number; end: number }[] = [];
  for (const day of sorted) {
    const last = ranges.at(-1);
    if (last && day === last.end + 1) last.end = day;
    else ranges.push({ start: day, end: day });
  }
  return ranges.map(range => range.start === range.end
    ? weekdayNames[range.start - 1]
    : `${weekdayNames[range.start - 1]}至${weekdayNames[range.end - 1]}`).join("、");
}

function dateText(op: "in" | "not_in", values: string[]): string {
  const prefix = op === "in" ? "在指定日期中" : "不在排除日期中";
  if (values.length) return `${prefix}（${values.join("、")}）`;
  return op === "in" ? `${prefix}（尚未填写，不会命中）` : `${prefix}（尚未填写）`;
}

function timeText(start: string, end: string): string {
  // Core treats a start later than the end as two intervals on the current
  // local date, evaluated with that date's weekday. "次日" would incorrectly
  // claim the following date even when the rule is ANDed with Monday.
  return start > end ? `（${start}–24:00 或 00:00–${end}，均为当前本地日期）` : `${start}–${end}`;
}

function childText(condition: Condition): string {
  if ("all" in condition) return condition.all.length > 1 ? `（${summarizeCondition(condition)}）` : summarizeCondition(condition);
  if ("any" in condition) return condition.any.length > 1 ? `（${summarizeCondition(condition)}）` : summarizeCondition(condition);
  return summarizeCondition(condition);
}

function joinConditions(children: Condition[], operator: "且" | "或"): string {
  if (!children.length) return "（空条件）";
  let out = "";
  for (const child of children) {
    if (out) out += childText(child).startsWith("（") ? ` ${operator}` : ` ${operator} `;
    out += childText(child);
  }
  return out;
}

// summarizeCondition is presentation only: it preserves the authored AND/OR
// hierarchy and never evaluates whether a branch is true.
export function summarizeCondition(condition: Condition): string {
  if ("all" in condition) return joinConditions(condition.all, "且");
  if ("any" in condition) return joinConditions(condition.any, "或");
  if ("weekday" in condition) return weekdayText(condition.weekday);
  if ("time" in condition) return timeText(condition.time.start, condition.time.end);
  return dateText(condition.date.op, condition.date.values);
}

