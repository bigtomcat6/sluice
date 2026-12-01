import type { ConnectionState } from "./store";
import { sanitize } from "../display";

export interface PendingModel {
  endpoint: string; previous: string; target: string; provider: string | null; nextProvider: string | null;
  sequence: string; epoch: string; revision: string; generation: number; phase: "confirm" | "submitting" | "waiting";
}
export function openModel(state: ConnectionState, endpoint: string, target: string, chosenProviders: string[], pending: PendingModel | null): PendingModel | null {
  const s = state.snapshot, e = s?.endpoints.find(e => e.id === endpoint);
  if (pending || state.phase !== "connected" || state.stale || !s || !e || !e.models.includes(target) || e.model === target) return null;
  const provider = s.selections.find(v => v.endpoint === endpoint)?.current ?? null;
  const eligible = chosenProviders.filter(id => s.providers.find(p => p.id === id)?.models.some(m => m.id === target));
  return { endpoint, previous: e.model, target, provider, nextProvider: provider && eligible.includes(provider) ? provider : eligible[0] ?? null, sequence: s.sequence, epoch: s.server_epoch, revision: s.config_revision, generation: state.generation, phase: "confirm" };
}
export function inspectModel(p: PendingModel | null, state: ConnectionState): "unchanged" | "changed" | "completed" {
  if (!p) return "unchanged";
  const s = state.snapshot;
  if (state.phase !== "connected" || state.stale || state.generation !== p.generation || !s || s.server_epoch !== p.epoch || !s.endpoints.some(e => e.id === p.endpoint && e.models.includes(p.target))) return "changed";
  const model = s.endpoints.find(e => e.id === p.endpoint)!.model;
  if (p.phase === "confirm" && (s.config_revision !== p.revision || model !== p.previous || (s.selections.find(v => v.endpoint === p.endpoint)?.current ?? null) !== p.provider)) return "changed";
  if (p.phase === "waiting" && BigInt(s.sequence) > BigInt(p.sequence) && s.config_revision !== p.revision && model === p.target) return "completed";
  return "unchanged";
}
export function modelPrompt(p: PendingModel): string {
  if (p.phase !== "confirm") return p.phase === "submitting" ? "正在提交模型切换…" : "等待快照确认切换模型…";
  return `切换 ${sanitize(p.endpoint)} 的模型：${sanitize(p.previous)} → ${sanitize(p.target)}？进行中的这一轮用 ${sanitize(p.previous)} 跑完，下一轮用户消息起使用新模型。提供商将变为：${p.nextProvider === p.provider ? "不变" : sanitize(p.nextProvider ?? "无可用提供商")}。`;
}
