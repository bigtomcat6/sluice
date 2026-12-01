import { authHeaders, discardBody, HttpError, readSnapshotJSON, type FetchSnapshotOptions } from "./api/client";

export const PROCESS_STATUS_PATH = "/api/v3/status/processes";
const MAX_PROCESS_STATUS_BYTES = 4 * 1024;
const MAX_SAFE_BYTES = 9007199254740991;

export interface ProcessMemory {
  running: boolean;
  rss_bytes: number | null;
}
export interface ProcessStatus {
  core: ProcessMemory;
  privacy: ProcessMemory;
}

const invalid = (): never => { throw new Error("process_status_invalid"); };
function object(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) return invalid();
  return value as Record<string, unknown>;
}
function memory(value: unknown): ProcessMemory {
  const row = object(value);
  const keys = Object.keys(row);
  if (keys.length !== 2 || !keys.includes("running") || !keys.includes("rss_bytes") || typeof row.running !== "boolean") return invalid();
  if (row.rss_bytes !== null && (typeof row.rss_bytes !== "number" || !Number.isSafeInteger(row.rss_bytes) || row.rss_bytes < 1 || row.rss_bytes > MAX_SAFE_BYTES)) return invalid();
  return { running: row.running, rss_bytes: row.rss_bytes };
}

// The endpoint is an observation with an explicit unknown. Zero, fractions and
// platform-size values that JavaScript cannot preserve are rejected rather than
// rounded or relabelled.
export function decodeProcessStatus(value: unknown): ProcessStatus {
  const row = object(value);
  const keys = Object.keys(row);
  if (keys.length !== 2 || !keys.includes("core") || !keys.includes("privacy")) return invalid();
  return { core: memory(row.core), privacy: memory(row.privacy) };
}

export function formatMemory(bytes: number | null): string {
  if (bytes === null || !Number.isSafeInteger(bytes) || bytes <= 0) return "—";
  if (bytes >= 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024 * 1024)).toFixed(1)} GB`;
  if (bytes >= 1024 * 1024) return `${Math.round(bytes / (1024 * 1024))} MB`;
  return "<1 MB";
}

export async function readProcessStatus(options: FetchSnapshotOptions): Promise<ProcessStatus> {
  const response = await options.fetch(`${options.baseUrl}${PROCESS_STATUS_PATH}`, {
    method: "GET",
    headers: authHeaders(options.token, "application/json"),
    signal: options.signal,
  });
  if (!response.ok) {
    await discardBody(response);
    throw new HttpError(response.status);
  }
  return decodeProcessStatus(await readSnapshotJSON(response, options.signal, false, MAX_PROCESS_STATUS_BYTES));
}
