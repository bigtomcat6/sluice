// OpenDesign device-authorization client. It mirrors the public Core AuthState
// projection exactly: no control key, device secret, runtime key, raw identifier
// or activation URL beyond the one Core verified. The native transport attaches
// the control credential; the WebView never holds or forwards it.
import { AuthError, discardBody, hasDuplicateJSONKeys, HttpError, type FetchSnapshotOptions, type HttpResponse } from "./api/client";
import { decodePreviewAt } from "./api/decode";

export type QuotaAuthStatus = "none" | "pending" | "awaiting_binding" | "bound" | "expired" | "error";

export interface QuotaAuthAttempt {
  id: string;
  user_code: string;
  activation_url: string;
  expires_at: string;
  poll_after_seconds: number;
  account_label: string;
  workspace_label: string;
}

export interface QuotaAuthState {
  provider: string;
  config_revision: string;
  status: QuotaAuthStatus;
  binding_revision: string;
  account_label: string;
  workspace_label: string;
  attempt: QuotaAuthAttempt | null;
  error_code: string;
  warnings: string[];
}

const MAX_RESPONSE_BYTES = 64 * 1024;
const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const REVISION = /^[0-9a-f]{64}$/;
const SELECTOR = /^[0-9a-f]{32}$/;
const SAFE_ERROR_CODE = /^[a-z0-9_]{1,80}$/;
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;
const encoder = new TextEncoder();

const fail = (): never => { throw new Error("invalid_quota_auth"); };
function object(v: unknown): Record<string, unknown> {
  if (!v || typeof v !== "object" || Array.isArray(v)) return fail();
  return v as Record<string, unknown>;
}

// text decodes one bounded, well-formed, control-free string. Empty is allowed
// only where the wire allows it.
function text(v: unknown, max: number, allowEmpty = true): string {
  if (typeof v !== "string" || !v.isWellFormed() || CONTROL.test(v) || encoder.encode(v).length > max) return fail();
  if (!allowEmpty && !v) return fail();
  return v;
}

function choice<T extends string>(v: unknown, values: readonly T[]): T {
  if (typeof v !== "string" || !values.includes(v as T)) return fail();
  return v as T;
}

// activationURL re-checks the official link. Native re-validates independently;
// here it keeps a foreign or ambiguous URL out of retained UI state. The
// ORIGINAL spelling is checked before any URL parser runs, because WHATWG
// normalization would otherwise repair an absent authority, collapse a `..`
// segment or accept a malformed percent escape.
function activationURL(v: unknown): string {
  const raw = text(v, 2048, false);
  if (raw.includes("#") || raw.includes("\\")) return fail();
  const parts = /^https:\/\/([^/?#]+)(\/[^?#]*)\?([^#]*)$/i.exec(raw);
  if (!parts) return fail();
  const authority = parts[1].toLowerCase();
  if (authority !== "open-design.ai" && authority !== "open-design.ai:443") return fail();
  // The literal reviewed path: `/cloud/cli/x/../activate`, `/cloud/cli/./activate`,
  // `//activate` and `%61ctivate` all differ from it and are rejected.
  if (parts[2] !== "/cloud/cli/activate") return fail();
  const values = queryPairs(parts[3]);
  if (values === null) return fail();
  const device = values.filter(([name]) => name === "deviceId");
  const user = values.filter(([name]) => name === "userCode");
  if (device.length !== 1 || user.length !== 1 || values.length !== 2) return fail();
  if (!boundedField(device[0][1], 512) || !boundedField(user[0][1], 256)) return fail();
  return raw;
}

// queryPairs splits and percent-decodes one query as Go's url.ParseQuery does:
// empty pairs are ignored, a raw `;` in a segment is an error, a name and value
// are cut at the first `=` (a missing `=` means an empty value), `+` is a space,
// and every escape must be two hex digits decoding to well-formed UTF-8.
function queryPairs(query: string): Array<[string, string]> | null {
  const pairs: Array<[string, string]> = [];
  for (const segment of query.split("&")) {
    if (!segment) continue;
    if (segment.includes(";")) return null;
    const eq = segment.indexOf("=");
    const name = decodeComponent(eq < 0 ? segment : segment.slice(0, eq));
    const value = decodeComponent(eq < 0 ? "" : segment.slice(eq + 1));
    if (name === null || value === null) return null;
    pairs.push([name, value]);
  }
  return pairs;
}

function decodeComponent(raw: string): string | null {
  const bytes: number[] = [];
  for (let i = 0; i < raw.length; i++) {
    const ch = raw[i];
    if (ch === "+") { bytes.push(0x20); continue; }
    if (ch === "%") {
      const hex = raw.slice(i + 1, i + 3);
      if (!/^[0-9a-fA-F]{2}$/.test(hex)) return null;
      bytes.push(parseInt(hex, 16));
      i += 2;
      continue;
    }
    const code = raw.codePointAt(i) as number;
    if (code > 0xffff) i++;
    if (code < 0x80) bytes.push(code);
    else if (code < 0x800) bytes.push(0xc0 | (code >> 6), 0x80 | (code & 0x3f));
    else if (code < 0x10000) bytes.push(0xe0 | (code >> 12), 0x80 | ((code >> 6) & 0x3f), 0x80 | (code & 0x3f));
    else bytes.push(0xf0 | (code >> 18), 0x80 | ((code >> 12) & 0x3f), 0x80 | ((code >> 6) & 0x3f), 0x80 | (code & 0x3f));
  }
  try { return new TextDecoder("utf-8", { fatal: true }).decode(new Uint8Array(bytes)); } catch { return null; }
}

function boundedField(value: string, max: number): boolean {
  return value !== "" && encoder.encode(value).length <= max && !/[\u0000-\u001f\u007f-\u009f]/.test(value);
}

function instant(v: unknown): string {
  try { return decodePreviewAt(v); } catch { return fail(); }
}

function required(o: Record<string, unknown>, fields: readonly string[]): void {
  if (fields.some(field => !Object.hasOwn(o, field))) return fail();
}

function attempt(raw: unknown): QuotaAuthAttempt {
  const a = object(raw);
  required(a, ["id", "user_code", "activation_url", "expires_at", "poll_after_seconds", "account_label", "workspace_label"]);
  const id = text(a.id, 32, false);
  if (!SELECTOR.test(id)) return fail();
  const pollAfter = a.poll_after_seconds;
  if (typeof pollAfter !== "number" || !Number.isSafeInteger(pollAfter) || pollAfter < 0) return fail();
  return {
    id,
    user_code: text(a.user_code, 256, false),
    activation_url: activationURL(a.activation_url),
    expires_at: instant(a.expires_at),
    poll_after_seconds: pollAfter,
    account_label: text(a.account_label, 256),
    workspace_label: text(a.workspace_label, 128),
  };
}

// decodeQuotaAuthState accepts exactly the nine public fields and re-validates
// the identity the request was issued for. Unknown properties are dropped.
export function decodeQuotaAuthState(raw: unknown, provider: string, revision: string): QuotaAuthState {
  if (!SLUG.test(provider) || !REVISION.test(revision)) return fail();
  const state = object(raw);
  required(state, ["provider", "config_revision", "status", "binding_revision", "account_label", "workspace_label", "attempt", "error_code", "warnings"]);
  if (state.provider !== provider || state.config_revision !== revision) return fail();
  const status = choice(state.status, ["none", "pending", "awaiting_binding", "bound", "expired", "error"] as const);
  // A re-authorization keeps the previous binding usable, so a non-empty
  // binding_revision can accompany a pending/expired/error re-login projection.
  const binding = text(state.binding_revision, 32);
  if (binding !== "" && !SELECTOR.test(binding)) return fail();
  const errorCode = text(state.error_code, 80);
  if (errorCode !== "" && !SAFE_ERROR_CODE.test(errorCode)) return fail();
  if (!Array.isArray(state.warnings) || state.warnings.length > 64) return fail();
  const warnings = state.warnings.map(warning => text(warning, 1024, false));
  const pending = state.attempt === null ? null : attempt(state.attempt);
  if (pending !== null && status !== "pending" && status !== "awaiting_binding") return fail();
  return {
    provider,
    config_revision: revision,
    status,
    binding_revision: binding,
    account_label: text(state.account_label, 256),
    workspace_label: text(state.workspace_label, 128),
    attempt: pending,
    error_code: errorCode,
    warnings,
  };
}

async function readBody(response: HttpResponse, signal: AbortSignal): Promise<unknown> {
  if (response.body === null) return fail();
  const reader = response.body.getReader(), decoder = new TextDecoder("utf-8", { fatal: true });
  const abort = () => { void reader.cancel().catch(() => {}); };
  signal.addEventListener("abort", abort);
  let bytes = 0, body = "";
  try {
    for (;;) {
      if (signal.aborted) throw new DOMException("Aborted", "AbortError");
      const { value, done } = await reader.read();
      if (done) break;
      bytes += value.byteLength;
      if (bytes > MAX_RESPONSE_BYTES) return fail();
      body += decoder.decode(value, { stream: true });
    }
    if (signal.aborted) throw new DOMException("Aborted", "AbortError");
    const text = body + decoder.decode();
    // Duplicate keys would let one name silently keep only its last value.
    if (hasDuplicateJSONKeys(text)) return fail();
    try {
      return JSON.parse(text);
    } catch {
      return fail();
    }
  } catch {
    if (signal.aborted) throw new DOMException("Aborted", "AbortError");
    return fail();
  } finally {
    signal.removeEventListener("abort", abort);
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

async function call(
  options: FetchSnapshotOptions,
  provider: string,
  revision: string,
  path: string,
  method: string,
  payload?: Record<string, string>,
): Promise<QuotaAuthState> {
  if (!SLUG.test(provider) || !REVISION.test(revision) || options.signal.aborted) return fail();
  const headers: Record<string, string> = { authorization: `Bearer ${options.token}`, accept: "application/json" };
  let body: string | undefined;
  if (payload !== undefined) {
    body = JSON.stringify(payload);
    if (encoder.encode(body).byteLength > 4 * 1024) return fail();
    headers["content-type"] = "application/json";
  }
  const response = await options.fetch(`${options.baseUrl}/api/v3/providers/${provider}/quota-auth${path}`, { method, headers, signal: options.signal, ...(body === undefined ? {} : { body }) });
  if (!response.ok) {
    await discardBody(response);
    if (response.status === 401 || response.status === 403) throw new AuthError(response.status);
    throw new HttpError(response.status);
  }
  try {
    return decodeQuotaAuthState(await readBody(response, options.signal), provider, revision);
  } catch (error) {
    if (options.signal.aborted) throw new DOMException("Aborted", "AbortError");
    throw error;
  }
}

export async function getQuotaAuth(options: FetchSnapshotOptions, provider: string, revision: string): Promise<QuotaAuthState> {
  return call(options, provider, revision, "", "GET");
}

export async function startQuotaAuth(options: FetchSnapshotOptions, provider: string, revision: string): Promise<QuotaAuthState> {
  return call(options, provider, revision, "/start", "POST", { config_revision: revision });
}

export async function pollQuotaAuth(options: FetchSnapshotOptions, provider: string, revision: string, attemptID: string): Promise<QuotaAuthState> {
  if (!SELECTOR.test(attemptID)) return fail();
  return call(options, provider, revision, "/poll", "POST", { attempt_id: attemptID });
}

export async function confirmQuotaAuth(options: FetchSnapshotOptions, provider: string, revision: string, attemptID: string): Promise<QuotaAuthState> {
  if (!SELECTOR.test(attemptID)) return fail();
  return call(options, provider, revision, "/confirm", "POST", { attempt_id: attemptID, config_revision: revision });
}

export async function cancelQuotaAuth(options: FetchSnapshotOptions, provider: string, revision: string, attemptID: string): Promise<QuotaAuthState> {
  if (!SELECTOR.test(attemptID)) return fail();
  return call(options, provider, revision, "/cancel", "POST", { attempt_id: attemptID });
}

export async function removeQuotaAuth(options: FetchSnapshotOptions, provider: string, revision: string, bindingRevision: string): Promise<QuotaAuthState> {
  if (!SELECTOR.test(bindingRevision)) return fail();
  return call(options, provider, revision, "", "DELETE", { binding_revision: bindingRevision });
}
