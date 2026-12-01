import { AuthError, HttpError, authHeaders, discardBody, type FetchSnapshotOptions, type HttpResponse } from "./api/client";
import { clearPrivacyJSON, decodePrivacy, decodePrivacySettings, decodePrivacyModel, decodePrivacyDownload, decodePrivacyPreview, decodePrivacyError, decodeMaskingSummary, decodeMaskingPage, decodeMaskingRecord, decodeMaskingPayload, decodeMaskingReveal, parsePrivacyJSON, privacyInvalid, privacyObject, privacyString, privacyID, privacyModelID, utf8Bytes, type PrivacySettings, type PrivacyErrorCode, type PrivacyModelID } from "./privacy-decode";

export type { PrivacyDocument, PrivacyModelStatus, PrivacySettings, PrivacyModelID } from "./privacy-decode";
export type ModelOperation = "download" | "cancel" | "remove";
export interface PrivacyModelAction { operation: ModelOperation; model_id: PrivacyModelID; base_revision: string }
// privacy_wire is the ack of the document observation this draft is bound to.
// Only an explicit per-Core ack may carry the newer engine settings; a legacy
// Core rejects them as unknown fields.
export interface PrivacyPut { base_revision: string; settings: PrivacySettings; repair_key?: boolean; privacy_wire?: boolean; privacy_cores?: boolean }
export interface PrivacyPreview { base_revision: string; text: string; settings?: PrivacySettings; privacy_wire?: boolean; privacy_cores?: boolean }
export interface MaskingQuery { cursor?: string; limit?: number; days?: number; provider?: string; model?: string; link?: string; kind?: string; by?: "rule" | "yours" | "word" | "model" | "known"; action?: "mask" | "warn" | "block" }
export class PrivacyUnsupportedError extends HttpError { constructor() { super(404); this.message = "privacy_unsupported"; } }
export class PrivacyOperationError extends HttpError { constructor(status: number, readonly code: PrivacyErrorCode) { super(status); this.message = code; } }
const abortError = () => new DOMException("Aborted", "AbortError");
const canceled = (signal: AbortSignal) => { if (signal.aborted) throw abortError(); };
const small = 256 * 1024;
const documentResponse = 264192;

// A request-wide deadline includes fetch/TTFB and response reads. The race is
// local as well as signal-based: a broken FetchLike cannot deliver late data.
async function bounded<T>(options: FetchSnapshotOptions, seconds: number, work: (signal: AbortSignal) => Promise<T>): Promise<T> {
  const controller = new AbortController();
  let reject!: (error: Error) => void;
  const stopped = new Promise<never>((_, r) => { reject = r; });
  const stop = (error: Error) => { controller.abort(); reject(error); };
  const abort = () => stop(abortError());
  options.signal.addEventListener("abort", abort, { once: true });
  const timer = setTimeout(() => stop(new Error("privacy_timeout")), seconds * 1000);
  try {
    canceled(options.signal);
    return await Promise.race([work(controller.signal), stopped]);
  } finally { clearTimeout(timer); options.signal.removeEventListener("abort", abort); controller.abort(); }
}

// Independent reader: never increase readSnapshotJSON's 512 KiB allowance.
export async function readPrivacyJSON(response: HttpResponse, signal: AbortSignal, limit: number): Promise<unknown> {
  canceled(signal);
  if (response.body === null) return privacyInvalid();
  let reader: ReadableStreamDefaultReader<Uint8Array>;
  try { reader = response.body.getReader(); } catch { return privacyInvalid(); }
  const decoder = new TextDecoder("utf-8", { fatal: true });
  const cancel = () => { void reader.cancel().catch(() => {}); };
  signal.addEventListener("abort", cancel, { once: true });
  let bytes = 0, text = "";
  try {
    canceled(signal);
    for (;;) {
      const { done, value } = await reader.read(); canceled(signal); if (done) break;
      bytes += value.byteLength; if (bytes > limit) return privacyInvalid();
      text += decoder.decode(value, { stream: true });
    }
    text += decoder.decode(); canceled(signal); return parsePrivacyJSON(text);
  } catch { canceled(signal); return privacyInvalid(); }
  finally { signal.removeEventListener("abort", cancel); cancel(); reader.releaseLock(); }
}

async function send(options: FetchSnapshotOptions, signal: AbortSignal, method: string, path: string, body?: string) {
  canceled(signal);
  let response: HttpResponse;
  try {
    response = await options.fetch(`${options.baseUrl}/api/v3/privacy${path}`, { method, headers: { ...authHeaders(options.token, "application/json"), ...(body === undefined ? {} : { "content-type": "application/json" }) }, signal, ...(body === undefined ? {} : { body }) });
  } catch { canceled(signal); throw new Error("privacy_transport_failed"); }
  if (signal.aborted) { void discardBody(response); throw abortError(); }
  return response;
}
async function decodeResponse<T>(response: HttpResponse, signal: AbortSignal, limit: number, decode: (v: unknown) => T): Promise<T> {
  if (response.status === 401 || response.status === 403) { void discardBody(response); throw new AuthError(response.status); }
  if (response.status === 404 || response.status === 405) { void discardBody(response); throw new PrivacyUnsupportedError(); }
  const raw = await readPrivacyJSON(response, signal, response.ok ? limit : small);
  if (!response.ok) throw new PrivacyOperationError(response.status, decodePrivacyError(raw));
  canceled(signal); const value = decode(raw); canceled(signal); return value;
}
function request<T>(o: FetchSnapshotOptions, method: string, path: string, decode: (v: unknown) => T, body?: string, limit = small, seconds = 30): Promise<T> {
  return bounded(o, seconds, async signal => decodeResponse(await send(o, signal, method, path, body), signal, limit, decode));
}
function jsonBody(v: unknown, limit = small): string { const text = JSON.stringify(v); if (utf8Bytes(text) > limit) return privacyInvalid(); return text; }
const revision = (v: unknown) => privacyString(v, small, 1);
const privacyOptIn = (v: unknown) => v === undefined || v === false ? false : v === true ? true : privacyInvalid();
// Cores are a separate per-Core negotiation from the engine wire ack. Only a
// document that actually carried the paired status fields may receive the
// setting; an older Core must keep its legacy settings body. On an observed
// Core "all" is sent explicitly so resetting from efficiency cannot retain it.
function privacySettingsBody(settings: PrivacySettings, wire: boolean, cores: boolean) {
  const base = wire ? settings : clearPrivacyJSON(settings);
  if (cores) return { ...base, model_cores: settings.model_cores };
  if (!Object.hasOwn(base, "model_cores")) return base;
  const { model_cores: _modelCores, ...legacy } = base as typeof base & { model_cores: unknown };
  return legacy;
}
export async function getPrivacy(o: FetchSnapshotOptions) { return request(o, "GET", "", decodePrivacy, undefined, documentResponse); }
export async function putPrivacy(o: FetchSnapshotOptions, put: PrivacyPut) {
  const r = privacyObject(put, ["base_revision", "settings"], ["repair_key", "privacy_wire", "privacy_cores"]);
  const base_revision = revision(r.base_revision), settings = decodePrivacySettings(r.settings);
  if (r.repair_key !== undefined && typeof r.repair_key !== "boolean") return privacyInvalid();
  const wire = privacyOptIn(r.privacy_wire), cores = privacyOptIn(r.privacy_cores);
  const body = { base_revision, settings: privacySettingsBody(settings, wire, cores), ...(r.repair_key === true ? { repair_key: true } : {}) };
  return request(o, "PUT", "", decodePrivacy, jsonBody(body), documentResponse);
}
export async function previewPrivacy(o: FetchSnapshotOptions, preview: PrivacyPreview) {
  const r = privacyObject(preview, ["base_revision", "text"], ["settings", "privacy_wire", "privacy_cores"]);
  const base_revision = revision(r.base_revision), text = privacyString(r.text, 16 * 1024), wire = privacyOptIn(r.privacy_wire), cores = privacyOptIn(r.privacy_cores);
  const settings = Object.hasOwn(r, "settings") ? decodePrivacySettings(r.settings) : undefined;
  const body = { base_revision, text, ...(settings === undefined ? {} : { settings: privacySettingsBody(settings, wire, cores) }) };
  return request(o, "POST", "/preview", decodePrivacyPreview, jsonBody(body, 384 * 1024), 1024 * 1024, 125);
}
export type PrivacyModelResult =
  | { completion: "terminal"; ok: true; value: ReturnType<typeof decodePrivacyModel> | ReturnType<typeof decodePrivacyDownload> }
  | { completion: "terminal"; ok: false; code: PrivacyErrorCode; status: number }
  | { completion: "unknown"; ok: false; code: "privacy_result_unknown" };

// No automatic GET/retry here. Task 15 owns a fresh, identity-valid observation.
// In particular, an observation cannot turn unknown POST completion into proof.
export async function privacyModelOperation(o: FetchSnapshotOptions, action: PrivacyModelAction): Promise<PrivacyModelResult> {
  const a = privacyObject(action, ["operation", "model_id", "base_revision"]);
  const operation = a.operation;
  if (!["download", "cancel", "remove"].includes(operation as ModelOperation)) return privacyInvalid();
  const modelID = privacyModelID(a.model_id); revision(a.base_revision);
  const body = jsonBody({ model_id: modelID, base_revision: a.base_revision });
  try {
    const value = await bounded(o, 30, async signal => {
      const response = await send(o, signal, "POST", `/model/${operation}`, body);
      if (response.ok && response.status !== (operation === "download" ? 202 : 200)) { void discardBody(response); return privacyInvalid(); }
      return decodeResponse(response, signal, small, raw => operation === "download" ? decodePrivacyDownload(raw) : decodePrivacyModel(raw, modelID));
    });
    return { completion: "terminal", ok: true, value };
  } catch (error) {
    if (!o.signal.aborted && error instanceof PrivacyOperationError) return { completion: "terminal", ok: false, code: error.code, status: error.status };
    return { completion: "unknown", ok: false, code: "privacy_result_unknown" };
  }
}
function integer(v: unknown, max: number): number { return typeof v === "number" && Number.isInteger(v) && v >= 1 && v <= max ? v : privacyInvalid(); }
export async function getMaskingSummary(o: FetchSnapshotOptions, days = 30) { return request(o, "GET", `/masking/summary?days=${integer(days, 30)}`, decodeMaskingSummary); }
export function maskingQuery(query: MaskingQuery = {}): string {
  const q = privacyObject(query, [], ["cursor", "limit", "days", "provider", "model", "link", "kind", "by", "action"]);
  const pairs = [`limit=${integer(q.limit === undefined ? 50 : q.limit, 200)}`];
  if (Object.hasOwn(q, "days")) pairs.push(`days=${integer(q.days, 30)}`);
  for (const key of ["cursor", "provider", "model", "link", "kind", "by", "action"]) if (Object.hasOwn(q, key)) {
    const v = privacyID(q[key], key === "cursor" ? 256 : 128);
    if (key === "by" && !["rule", "yours", "word", "model", "known"].includes(v) || key === "action" && !["mask", "warn", "block"].includes(v)) return privacyInvalid();
    pairs.push(`${key}=${v}`);
  }
  return pairs.join("&");
}
export async function listMaskingRecords(o: FetchSnapshotOptions, query: MaskingQuery = {}) { return request(o, "GET", `/masking/records?${maskingQuery(query)}`, decodeMaskingPage); }
export async function getMaskingRecord(o: FetchSnapshotOptions, id: string) { return request(o, "GET", `/masking/records/${privacyID(id)}`, decodeMaskingRecord); }
export async function getMaskingPayload(o: FetchSnapshotOptions, id: string) { return request(o, "GET", `/masking/records/${privacyID(id)}/payload`, decodeMaskingPayload, undefined, 8 * 1024 * 1024); }
export async function revealMaskingHit(o: FetchSnapshotOptions, id: string, hitID: string) { return request(o, "POST", `/masking/records/${privacyID(id)}/reveal`, decodeMaskingReveal, jsonBody({ hit_id: privacyID(hitID) }), 8 * 1024 * 1024); }
export async function clearMaskingRecords(o: FetchSnapshotOptions) { return request(o, "POST", "/masking/clear", decodeMaskingSummary, "{}"); }
