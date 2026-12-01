// Pure selection decisions shared by TUI and GUI; callers own IO and timers.
import type { ConnectionState } from "./store"
import { sanitize } from "../display"

export interface PendingSelection {
  endpoint: string
  accountId: string
  previous: string
  generation: string
  epoch: string
  revision: string
  sequence: string
  receiptGeneration?: string
  phase: "confirm" | "submitting" | "waiting"
}

export function openSelection(
  state: ConnectionState,
  choice: Pick<PendingSelection, "endpoint" | "accountId">,
  pending: PendingSelection | null,
  canSelect: boolean,
): PendingSelection | null {
  if (pending) return null
  const s = state.snapshot, v = s?.selections.find(v => v.endpoint === choice.endpoint)
  if (!canSelect || state.phase !== "connected" || state.stale || !s || !v ||
    !s.endpoints.find(e => e.id === choice.endpoint)?.upstreams.some(u => u.provider === choice.accountId) || v.current === choice.accountId) return null
  return { ...choice, previous: v.current, generation: v.generation, epoch: s.server_epoch,
    revision: s.config_revision, sequence: s.sequence, phase: "confirm" }
}

export function inspectSelection(p: PendingSelection | null, next: ConnectionState): "unchanged" | "changed" | "completed" {
  if (!p) return "unchanged"
  const s = next.snapshot, selection = s?.selections.find(v => v.endpoint === p.endpoint)
  const available = next.phase === "connected" && !next.stale && s && selection &&
    s.server_epoch === p.epoch && s.config_revision === p.revision &&
    s.endpoints.find(e => e.id === p.endpoint)?.upstreams.some(u => u.provider === p.accountId)
  if (!available) return "changed"
  if (p.phase === "confirm") {
    return selection.current !== p.previous || selection.generation !== p.generation ? "changed" : "unchanged"
  }
  if (p.phase !== "waiting") return "unchanged"
  // No intermediate/buffered generation can confirm this POST. Both int64
  // sources retain their decimal digits and are compared without JS rounding.
  if (BigInt(s.sequence) <= BigInt(p.sequence) || BigInt(selection.generation) <= BigInt(p.generation)) return "unchanged"
  if (!p.receiptGeneration || BigInt(selection.generation) < BigInt(p.receiptGeneration)) return "unchanged"
  return selection.current !== p.accountId ? "changed" : "completed"
}

export function selectionPrompt(p: PendingSelection): string {
  if (p.phase === "confirm") return `切换 ${sanitize(p.endpoint)}：${sanitize(p.previous)} → ${sanitize(p.accountId)}？进行中的轮在原账号跑完  [Enter 确认] [Esc 取消]`
  return p.phase === "submitting" ? "正在提交切换，等待快照确认…" : "等待快照确认切换…"
}
