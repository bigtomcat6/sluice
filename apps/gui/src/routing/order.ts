import type { ConfigDocument, ConfigProvider, PolicyGroup } from "../control/config-client";
import { planKey, type PlanItem, type RoutePreview, type SourceStep } from "../control/routing-decode";
import { instanceName, providerName } from "../routepure";

export type OrderView = "now" | "next";
export type MarkKind = "try" | "skip" | "bad" | "beyond";
export interface OrderMark { key: string; provider: string; model?: string; kind: MarkKind; n: number; cutBefore: boolean; pinned: boolean; source: SourceStep[] }
// Number the expanded order the way the attempt loop walks it (spec §2.3, §8.4):
// a pin goes first on the legacy plane; cooling (now view only) and unsupported
// providers are skipped without counting; after `cut` real attempts everything
// else is not tried. A -1 unlimited budget never cuts the order. Rows keep
// instance identity, so two models on one provider stay distinct.
export function markOrder(r: RoutePreview, pin: string | null, view: OrderView): OrderMark[] {
  const next = view === "next", plan: PlanItem[] = next ? r.next_order : r.order;
  const pinned = !next && pin !== null && r.spec_mode === undefined;
  const items = pinned ? [{ provider: pin, source: [] as SourceStep[], pinned: true, model: undefined }, ...plan.filter(i => i.provider !== pin).map(i => ({ ...i, pinned: false }))] : plan.map(i => ({ ...i, pinned: false }));
  const cooling = new Set(next || r.spec_mode !== undefined ? [] : r.cooling_now.map(c => c.provider)), bad = new Set(r.incompatible);
  const unlimited = r.cut === -1;
  let tried = 0, cut = false;
  return items.map(item => {
    const kind: MarkKind = !unlimited && tried >= r.cut ? "beyond" : bad.has(item.provider) ? "bad" : cooling.has(item.provider) ? "skip" : "try";
    if (kind === "try") tried++;
    const cutBefore = kind === "beyond" && !cut;
    if (cutBefore) cut = true;
    const key = item.pinned ? `pin\0${item.provider}` : planKey(item);
    return { key, provider: item.provider, ...(item.model === undefined ? {} : { model: item.model }), kind, n: kind === "try" ? tried : 0, cutBefore, pinned: item.pinned, source: item.source };
  });
}
export const firstTry = (marks: OrderMark[]) => marks.find(m => m.kind === "try") ?? null;
export const orderName = (doc: ConfigDocument, item: { provider: string; model?: string }) => item.model === undefined ? providerName(doc, item.provider) : instanceName(doc, item.provider, item.model);

// A plan path resolves a group to a real target while the group itself stays the
// card's identity. The innermost group is the corner badge, matching the row.
export interface GroupTarget { provider: ConfigProvider; group: PolicyGroup; model?: string }
function targetBehind(doc: ConfigDocument, item: PlanItem | undefined): GroupTarget | null {
  if (!item) return null;
  const groupID = [...item.source].reverse().find(s => s.kind === "group")?.id;
  const provider = doc.providers.find(p => p.id === item.provider);
  const group = groupID ? doc.groups.find(g => g.id === groupID) : undefined;
  return provider && group ? { provider, group, ...(item.model === undefined ? {} : { model: item.model }) } : null;
}
// Match a group card in the target dialog to the first target it resolves to.
export function groupTargetFor(doc: ConfigDocument, plan: PlanItem[] | undefined, group: string): GroupTarget | null {
  return targetBehind(doc, plan?.find(i => i.source.some(s => s.kind === "group" && s.id === group)));
}

// "名单第 2 项 · 夜间组 › 如果 白天" from a source path.
export function sourceText(doc: ConfigDocument, steps: SourceStep[], pinned = false) {
  if (pinned) return "手动置顶";
  const parts: string[] = [];
  let lead = "", group: string | undefined;
  for (const s of steps) {
    if (s.kind === "route") lead = `名单第 ${s.index + 1} 项`;
    else if (s.kind === "group") { group = s.id; parts.push(doc.groups.find(g => g.id === s.id)?.name ?? s.id ?? ""); }
    else if (s.kind === "rule") {
      const g = doc.groups.find(x => x.id === group), rule = g?.kind === "rules" ? g.rules.find(r => r.id === s.id) : undefined;
      parts.push(`如果 ${rule ? doc.schedules.find(x => x.id === rule.if)?.name ?? rule.if : s.id}`);
    } else if (s.kind === "else") parts.push("否则");
  }
  return [lead, parts.join(" › ")].filter(Boolean).join(" · ");
}

export function whenLabel(iso: string, now = new Date()): string {
  const t = new Date(iso), hm = `${String(t.getHours()).padStart(2, "0")}:${String(t.getMinutes()).padStart(2, "0")}`;
  return t.toDateString() === now.toDateString() ? hm : `${t.getMonth() + 1}月${t.getDate()}日 ${hm}`;
}
export const names = (doc: ConfigDocument, items: PlanItem[]) => items.map(i => orderName(doc, i)).join(" → ");
// Spec §7.2 wants an offset instant; drop milliseconds for a compact request.
export const nowInstant = (d = new Date()) => d.toISOString().replace(/\.\d{3}Z$/, "Z");
