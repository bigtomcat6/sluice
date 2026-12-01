// GUI-owned pure selection decisions; callers own IO and timers.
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
  phase: "confirm" | "submitting" | "waiting"
  // Set only from a success receipt; the snapshot remains the live authority.
  receiptGeneration?: string
  // Validated control warnings from a successful receipt. They stay pending
  // until the authoritative snapshot for this operation can interpret them.
  receiptWarnings?: string[]
}

export function openSelection(
  state: ConnectionState,
  choice: Pick<PendingSelection, "endpoint" | "accountId">,
  pending: PendingSelection | null,
  canSelect: boolean,
): PendingSelection | null {
  if (pending) return null
  const s = state.snapshot, v = s?.selections.find(v => v.endpoint === choice.endpoint)
  if (!canSelect || state.phase !== "connected" || state.stale || !s || !v || v.current===null ||
    !s.endpoints.find(e => e.id === choice.endpoint)?.upstreams.some(u => u.provider === choice.accountId) ||
    v.current === choice.accountId) return null
  return { ...choice, previous: v.current, generation: v.generation, epoch: s.server_epoch,
    revision: s.config_revision, sequence: s.sequence, phase: "confirm" }
}

export function inspectSelection(p: PendingSelection | null, next: ConnectionState): "unchanged" | "changed" | "completed" {
  if (!p) return "unchanged"
  const s = next.snapshot, selection = s?.selections.find(v => v.endpoint === p.endpoint)
  const base = next.phase === "connected" && !next.stale && s && selection &&
    s.server_epoch === p.epoch && s.endpoints.find(e => e.id === p.endpoint)?.upstreams.some(u => u.provider === p.accountId)
  if (!base) return "changed"
  if (p.phase === "confirm") {
    return s.config_revision !== p.revision || selection.current !== p.previous || selection.generation !== p.generation ? "changed" : "unchanged"
  }
  if (p.phase === "submitting") return s.config_revision === p.revision ? "unchanged" : "changed"
  if (p.phase !== "waiting") return "unchanged"
  if (s.config_revision !== p.revision) return "changed"
  // No intermediate/buffered generation can confirm this POST. Both int64
  // sources retain their decimal digits and are compared without JS rounding.
  if (BigInt(s.sequence) <= BigInt(p.sequence) || BigInt(selection.generation) <= BigInt(p.generation)) return "unchanged"
  if (!p.receiptGeneration || BigInt(selection.generation) < BigInt(p.receiptGeneration)) return "unchanged"
  return selection.current !== p.accountId ? "changed" : "completed"
}


// Correlate optional warning facts only with the snapshot that actually follows
// this operation and carries the receipt's committed configuration revision.
export function correlatedSelectionCurrent(
  next: ConnectionState,
  pending: Pick<PendingSelection, "epoch" | "sequence">,
  committedRevision: string,
): ((route: string) => string | null | undefined) | undefined {
  const s = next.snapshot
  if (next.phase !== "connected" || next.stale || !s || s.server_epoch !== pending.epoch ||
    s.config_revision !== committedRevision || BigInt(s.sequence) <= BigInt(pending.sequence)) return undefined
  return route => s.selections.find(selection => selection.endpoint === route)?.current
}

// A menu-bar or overview choice pins the provider (spec §8.7); the list stays.
export function selectionPrompt(p: PendingSelection): string {
  if (p.phase === "confirm") {
    const change = p.previous === p.accountId ? `继续使用 ${sanitize(p.accountId)}` : `${sanitize(p.previous)} → ${sanitize(p.accountId)}`
    return `置顶 ${sanitize(p.endpoint)}：${change}？名单不变，进行中的轮在原账号跑完  [Enter 确认] [Esc 取消]`
  }
  return p.phase === "submitting" ? "正在提交置顶，等待快照确认…" : "等待快照确认置顶…"
}
