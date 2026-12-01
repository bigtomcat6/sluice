import { authHeaders, discardBody, HttpError, readSnapshotJSON, type FetchSnapshotOptions } from "./api/client";

// The bounded read-only Core-memory view of instance image refusals. It is not
// part of the snapshot and restart clears it; no durable state or credential is
// read by this client.
export const RUNTIME_IMAGE_REFUSALS_PATH = "/api/v3/runtime/image-refusals";
const MAX_RUNTIME_IMAGE_REFUSALS_BYTES = 64 * 1024;
const MAX_RUNTIME_IMAGE_REFUSALS = 1024;
const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/;

export interface RuntimeImageRefusal {
  provider: string;
  model: string;
  upstream_model: string;
  first_refused_at: string;
}
export interface RuntimeImageRefusals {
  refusals: RuntimeImageRefusal[];
}

const invalid = (): never => { throw new Error("image_refusals_invalid"); };
function object(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) return invalid();
  return value as Record<string, unknown>;
}
function exact(row: Record<string, unknown>, keys: readonly string[]): void {
  const actual = Object.keys(row);
  if (actual.length !== keys.length || actual.some(key => !keys.includes(key))) invalid();
}
function text(value: unknown, limit: number): string {
  if (typeof value !== "string") return invalid();
  if (value.length < 1 || value.length > limit || !value.isWellFormed()) return invalid();
  for (const char of value) {
    const code = char.codePointAt(0)!;
    if (code < 0x20 || (code >= 0x7f && code <= 0x9f)) return invalid();
  }
  return value;
}
function stamp(value: unknown): string {
  const valueText = text(value, 35);
  if (!valueText.endsWith("Z") || !Number.isFinite(Date.parse(valueText))) invalid();
  return valueText;
}

// decodeRuntimeImageRefusals is the only WebView boundary for this projection.
// The Core emits at most 1024 rows and 64 KiB; every identifier is re-checked
// here so a producer bug or tampered payload cannot carry arbitrary provider
// text or an unbounded list into the WebView.
export function decodeRuntimeImageRefusals(value: unknown): RuntimeImageRefusals {
  const root = object(value);
  exact(root, ["refusals"]);
  const rawRows = root.refusals;
  if (!Array.isArray(rawRows) || rawRows.length > MAX_RUNTIME_IMAGE_REFUSALS) invalid();
  const rows = rawRows as unknown[];
  const seen = new Set<string>();
  const refusals = rows.map(raw => {
    const row = object(raw);
    exact(row, ["provider", "model", "upstream_model", "first_refused_at"]);
    const provider = text(row.provider, 64), model = text(row.model, 64);
    if (!SLUG.test(provider) || !SLUG.test(model)) invalid();
    const key = `${provider}\u0000${model}`;
    if (seen.has(key)) invalid();
    seen.add(key);
    return { provider, model, upstream_model: text(row.upstream_model, 256), first_refused_at: stamp(row.first_refused_at) };
  });
  return { refusals };
}

export async function readRuntimeImageRefusals(options: FetchSnapshotOptions): Promise<RuntimeImageRefusals> {
  const response = await options.fetch(`${options.baseUrl}${RUNTIME_IMAGE_REFUSALS_PATH}`, {
    method: "GET",
    headers: authHeaders(options.token, "application/json"),
    signal: options.signal,
  });
  if (!response.ok) {
    await discardBody(response);
    throw new HttpError(response.status);
  }
  return decodeRuntimeImageRefusals(await readSnapshotJSON(response, options.signal, false, MAX_RUNTIME_IMAGE_REFUSALS_BYTES));
}
