import { Channel, invoke } from "@tauri-apps/api/core";
import { decodeUsageQuery } from "../control/usage-decode";
import type { UsageExportScope, UsageQuery } from "../control/usage-types";
import { safeCode } from "./safe-code";
import type { TransportDeps } from "./tauri-fetch";

export type ExportEvent =
  | { kind: "reserved"; id: string }
  | { kind: "progress"; rows: number; bytes: number }
  | { kind: "finished"; rows: number; bytes: number }
  | { kind: "cancelled" }
  | { kind: "error"; code: string };

export interface UsageExportHandle {
  id: string;
  cancel(): Promise<void>;
}

export type UsageExportDeps = TransportDeps<ExportEvent>;

const EXPORT_ID = /^[a-f0-9]{32}$/;
const QUERY_IDENTITY = /^[a-f0-9]{64}$/;
const INSTANT = /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z$/;
const defaultDeps: UsageExportDeps = { invoke, channel: handler => new Channel<ExportEvent>(handler) };

function oneOf(value: unknown, keys: readonly string[]): value is Record<string, unknown> {
  if (value === null || typeof value !== "object" || Array.isArray(value)) return false;
  const record = value as Record<string, unknown>;
  return Object.keys(record).length === keys.length && keys.every(key => Object.hasOwn(record, key));
}

function count(value: unknown): number | null {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : null;
}

// Native events are already a strict safe-code union. Re-check the shape here
// so a malformed callback can never become UI success or leak arbitrary text.
export function decodeExportEvent(raw: unknown): ExportEvent {
  if (oneOf(raw, ["kind", "id"]) && raw.kind === "reserved" && typeof raw.id === "string" && EXPORT_ID.test(raw.id)) {
    return { kind: "reserved", id: raw.id };
  }
  if (oneOf(raw, ["kind", "rows", "bytes"]) && (raw.kind === "progress" || raw.kind === "finished")) {
    const rows = count(raw.rows), bytes = count(raw.bytes);
    if (rows !== null && bytes !== null) return { kind: raw.kind, rows, bytes };
  }
  if (oneOf(raw, ["kind"]) && raw.kind === "cancelled") return { kind: "cancelled" };
  if (oneOf(raw, ["kind", "code"]) && raw.kind === "error" && typeof raw.code === "string") {
    return { kind: "error", code: safeCode(raw.code) };
  }
  return { kind: "error", code: "io" };
}

function decodeScope(scope: UsageExportScope): UsageExportScope {
  if (!scope || typeof scope !== "object") throw new Error("io");
  const query = decodeUsageQuery(scope.query);
  if (query.time.kind !== "custom" || !query.time.from || !query.time.to) throw new Error("io");
  if (typeof scope.query_identity !== "string" || !QUERY_IDENTITY.test(scope.query_identity)) throw new Error("io");
  if (typeof scope.server_epoch !== "string" || !scope.server_epoch || scope.server_epoch.length > 64) throw new Error("io");
  if (scope.source !== "list" && scope.source !== "summary") throw new Error("io");
  if (typeof scope.read_started !== "string" || !INSTANT.test(scope.read_started) ||
    typeof scope.read_finished !== "string" || !INSTANT.test(scope.read_finished)) throw new Error("io");
  return {
    query: query as UsageQuery,
    query_identity: scope.query_identity,
    server_epoch: scope.server_epoch,
    source: scope.source,
    read_started: scope.read_started,
    read_finished: scope.read_finished,
  };
}

function decodeStart(raw: unknown): { kind: "started"; id: string } | { kind: "cancelled" } {
  if (oneOf(raw, ["kind"]) && raw.kind === "cancelled") return { kind: "cancelled" };
  if (oneOf(raw, ["kind", "id"]) && raw.kind === "started" && typeof raw.id === "string" && EXPORT_ID.test(raw.id)) {
    return { kind: "started", id: raw.id };
  }
  throw new Error("io");
}

function failed(error: unknown): Error {
  const code = typeof error === "string" ? error : error instanceof Error ? error.message : "io";
  return new Error(safeCode(code));
}

// The scope is copied into a new typed object before IPC and is never read from
// a reactive Ref. A native reservation may emit `reserved` before this promise
// resolves; the caller can use usage_export_cancel with that opaque id.
export async function startUsageExport(
  scope: UsageExportScope,
  onEvent: (event: ExportEvent) => void,
  deps: UsageExportDeps = defaultDeps,
): Promise<UsageExportHandle | null> {
  const fixed = decodeScope(scope);
  const channel = deps.channel(event => onEvent(decodeExportEvent(event)));
  let raw: unknown;
  try {
    raw = await deps.invoke("usage_export_start", { scope: fixed, channel });
  } catch (error) {
    throw failed(error);
  }
  const started = decodeStart(raw);
  if (started.kind === "cancelled") return null;
  return { id: started.id, cancel: () => cancelUsageExport(started.id, deps) };
}

export async function cancelUsageExport(id: string, deps: UsageExportDeps = defaultDeps): Promise<void> {
  if (!EXPORT_ID.test(id)) throw new Error("io");
  try {
    await deps.invoke("usage_export_cancel", { id });
  } catch (error) {
    throw failed(error);
  }
}
