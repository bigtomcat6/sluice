// Dedicated privacy boundary. Never interpolate untrusted data in failures.
export const privacyInvalid = (): never => { throw new Error("privacy_invalid_data"); };
export const utf8Bytes = (text: string) => new TextEncoder().encode(text).length;
export function privacyObject(value: unknown, required: string[], optional: string[] = []): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) return privacyInvalid();
  const r = value as Record<string, unknown>;
  if (required.some(k => !Object.hasOwn(r, k)) || Object.keys(r).some(k => !required.includes(k) && !optional.includes(k))) return privacyInvalid();
  return r;
}
function object(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) return privacyInvalid();
  return value as Record<string, unknown>;
}
export function privacyString(v: unknown, max = 8 * 1024 * 1024, min = 0): string {
  return typeof v === "string" && !/[\ud800-\udfff]/u.test(v) && utf8Bytes(v) >= min && utf8Bytes(v) <= max ? v : privacyInvalid();
}
const bool = (v: unknown): boolean => typeof v === "boolean" ? v : privacyInvalid();
const num = (v: unknown, min = 0, max = Number.MAX_SAFE_INTEGER): number => typeof v === "number" && Number.isSafeInteger(v) && v >= min && v <= max ? v : privacyInvalid();
function choice<const T extends readonly string[]>(v: unknown, values: T): T[number] { return typeof v === "string" && values.includes(v) ? v : privacyInvalid(); }
function array<T>(v: unknown, decode: (v: unknown) => T, max: number): T[] { return Array.isArray(v) && v.length <= max ? v.map(decode) : privacyInvalid(); }
function map<T>(v: unknown, decode: (v: unknown) => T, key: (k: string) => unknown, max = 200): Record<string, T> {
  const r = object(v); if (Object.keys(r).length > max) return privacyInvalid();
  return Object.fromEntries(Object.entries(r).map(([k, v]) => { key(k); return [k, decode(v)]; }));
}
export function privacyID(v: unknown, max = 128): string {
  const s = privacyString(v, max, 1); return /^[A-Za-z0-9_.-]+$/.test(s) && s !== "." && !s.includes("..") ? s : privacyInvalid();
}
const kind = (v: unknown) => { const s = privacyString(v, 24, 1); return /^[A-Z][A-Z0-9_]*$/.test(s) ? s : privacyInvalid(); };
const categories = ["ssn", "passport", "iban", "birthday", "mac", "serial", "home", "userhost", "ip", "bucket"] as const;
export const PRIVACY_MODEL_IDS = ["astrlink-guard", "privacy-filter-q8"] as const;
export type PrivacyModelID = typeof PRIVACY_MODEL_IDS[number];
export const privacyModelID = (v: unknown): PrivacyModelID => choice(v, PRIVACY_MODEL_IDS);
export const PRIVACY_MODEL_ENGINES = ["go", "ort"] as const;
export type PrivacyModelEngine = typeof PRIVACY_MODEL_ENGINES[number];
export const PRIVACY_DEFAULT_MODEL_ENGINE_THREADS = 2;
export const PRIVACY_MAX_MODEL_ENGINE_THREADS = 4;
const modelEngine = (v: unknown): PrivacyModelEngine => choice(v, PRIVACY_MODEL_ENGINES);
const modelEngineThreads = (v: unknown) => { const n = num(v, 0, PRIVACY_MAX_MODEL_ENGINE_THREADS); return n === 0 ? PRIVACY_DEFAULT_MODEL_ENGINE_THREADS : n; };
export const PRIVACY_MODEL_CORE_MODES = ["all", "efficiency"] as const;
export type PrivacyModelCoreMode = typeof PRIVACY_MODEL_CORE_MODES[number];
const modelCoreMode = (v: unknown): PrivacyModelCoreMode => choice(v, PRIVACY_MODEL_CORE_MODES);
// The baseline (legacy) serializer shape: an older Core rejects these keys in a
// save or preview, and a newer Core reads their omission as go/2 and all cores.
// Only the matching per-Core optimisations may carry them.
export const clearPrivacyJSON = <T extends { model_engine: unknown; model_engine_threads: unknown; model_cores: unknown }>(settings: T) => {
  const { model_engine, model_engine_threads, model_cores, ...legacy } = settings;
  return legacy;
};
const action = (v: unknown) => choice(v, ["mask", "warn", "block"]);
const source = (v: unknown) => choice(v, ["rule", "yours", "word", "model", "known"]);
const coverage = (v: unknown) => choice(v, ["complete", "partial", "unavailable"]);
export const PRIVACY_ERROR_CODES = ["privacy_invalid_request", "privacy_revision_conflict", "privacy_configuration_unavailable", "privacy_repair_key_not_allowed", "privacy_repair_key_required", "privacy_canceled", "privacy_invalid_key_purpose", "privacy_invalid_assembly", "privacy_blocked", "privacy_payload_too_large", "privacy_timeout", "privacy_model_unsupported", "privacy_model_download_failed", "privacy_model_download_corrupt", "privacy_disk_full", "privacy_model_not_installed", "privacy_model_verification_failed", "privacy_model_credential_invalid", "privacy_model_busy", "privacy_model_install_failed", "privacy_model_helper_failed", "privacy_journal_invalid_request", "privacy_journal_unavailable", "privacy_journal_not_found", "privacy_journal_payload_too_large", "router_draining"] as const;
export type PrivacyErrorCode = typeof PRIVACY_ERROR_CODES[number];
const errorCode = (v: unknown) => choice(v, ["", ...PRIVACY_ERROR_CODES]);
const recordError = (v: unknown) => choice(v, ["", "unknown", ...PRIVACY_ERROR_CODES, "privacy_cleanup_pending", "invalid_request_id", "sse_event_too_large", "nonstream_response_too_large", "stream_truncated", "stream_failed", "upstream_auth_failed", "upstream_rate_limited", "upstream_rejected", "context_length_exceeded", "upstream_unavailable", "upstream_read_failed", "upstream_timeout", "downstream_write_failed", "cancelled", "transform_failed", "upstream_protocol_mismatch", "unsupported_feature", "unsupported_content", "invalid_tool_history", "link_not_found", "inbound_rejected"]);
export function decodePrivacyError(v: unknown): PrivacyErrorCode {
  const r = privacyObject(v, ["error"]), e = privacyObject(r.error, ["code"]); return choice(e.code, PRIVACY_ERROR_CODES);
}
function rule(v: unknown) {
  const r = privacyObject(v, ["kind"], ["prefix", "regex"]);
  const prefix = r.prefix === undefined ? undefined : privacyString(r.prefix, 64, 3), regex = r.regex === undefined ? undefined : privacyString(r.regex, 300, 1);
  if ((prefix === undefined) === (regex === undefined)) return privacyInvalid();
  return { kind: kind(r.kind), ...(prefix === undefined ? {} : { prefix }), ...(regex === undefined ? {} : { regex }) };
}
export function decodePrivacySettings(v: unknown) {
  const r = privacyObject(v, ["enabled", "secrets", "personal", "categories", "words", "words_any_case", "rules", "actions", "allow", "preserve_format", "model_enabled", "model_id", "unmasked_providers"], ["allow_opaque_media", "model_engine", "model_engine_threads", "model_cores"]);
  return { enabled: bool(r.enabled), secrets: bool(r.secrets), personal: bool(r.personal), categories: map(r.categories, bool, k => choice(k, categories), 10), words: array(r.words, v => privacyString(v, 256, 1), 200), words_any_case: bool(r.words_any_case), rules: array(r.rules, rule, 32), actions: map(r.actions, action, kind, 256 * 1024), allow: array(r.allow, v => privacyString(v, 256, 1), 200), preserve_format: bool(r.preserve_format), model_enabled: bool(r.model_enabled), model_id: privacyModelID(r.model_id), unmasked_providers: array(r.unmasked_providers, v => privacyString(v, 256 * 1024, 1), 256 * 1024), allow_opaque_media: Object.hasOwn(r, "allow_opaque_media") ? bool(r.allow_opaque_media) : false, model_engine: Object.hasOwn(r, "model_engine") ? modelEngine(r.model_engine) : "go", model_engine_threads: Object.hasOwn(r, "model_engine_threads") ? modelEngineThreads(r.model_engine_threads) : PRIVACY_DEFAULT_MODEL_ENGINE_THREADS, model_cores: Object.hasOwn(r, "model_cores") ? modelCoreMode(r.model_cores) : "all" };
}
export type PrivacySettings = ReturnType<typeof decodePrivacySettings>;
export function decodePrivacyModel(v: unknown, expected?: PrivacyModelID) {
  const r = privacyObject(v, ["supported", "installed", "downloading", "loading", "running", "gpu", "done", "total", "size", "waiting", "load_ms", "operation_id", "model_id", "device", "error_code"], ["failure_count", "backoff_until_ms", "cores", "efficiency_cores"]);
  // The negotiated core counts are one pair: both present on a Core that
  // understands the fixed opt-in, both absent from an older API. A half pair is
  // malformed rather than something to guess around. The two values are
  // independent facts: cores is the current shared limit and efficiency_cores
  // is the hardware count, so either value may be the larger one.
  if (Object.hasOwn(r, "cores") !== Object.hasOwn(r, "efficiency_cores")) return privacyInvalid();
  const cores = Object.hasOwn(r, "cores") ? { cores: num(r.cores), efficiency_cores: num(r.efficiency_cores) } : null;
  const status = { supported: bool(r.supported), installed: bool(r.installed), downloading: bool(r.downloading), loading: bool(r.loading), running: bool(r.running), gpu: bool(r.gpu), done: num(r.done), total: num(r.total), size: num(r.size), waiting: num(r.waiting), load_ms: num(r.load_ms), operation_id: privacyString(r.operation_id, 256), model_id: privacyModelID(r.model_id), device: choice(r.device, ["unknown", "cpu", "metal", "vulkan"]), error_code: errorCode(r.error_code), failure_count: Object.hasOwn(r, "failure_count") ? num(r.failure_count) : 0, backoff_until_ms: Object.hasOwn(r, "backoff_until_ms") ? num(r.backoff_until_ms) : 0, cores };
  if (expected !== undefined && status.model_id !== expected) return privacyInvalid();
  return status;
}
export type PrivacyModelStatus = ReturnType<typeof decodePrivacyModel>;
function category(v: unknown) { const r = privacyObject(v, ["id", "kinds", "default_on"]); return { id: choice(r.id, categories), kinds: array(r.kinds, kind, 256), default_on: bool(r.default_on) }; }
export function decodePrivacy(v: unknown) {
  const r = privacyObject(v, ["privacy_version", "revision", "available", "error_code", "warning_code", "settings", "categories", "model", "models"], ["model_engine_ort_supported", "privacy_wire_version"]);
  if (r.privacy_version !== 2) return privacyInvalid();
  // The ack is the per-response proof that this Core understands the newer
  // shape. It must stay bound to this document: never remember it across a
  // reload, epoch switch or Core restart.
  const privacy_wire_version = Object.hasOwn(r, "privacy_wire_version") ? r.privacy_wire_version === 1 ? 1 as const : privacyInvalid() : 0 as const;
  const available = bool(r.available), error_code = errorCode(r.error_code);
  if (available !== (error_code === "")) return privacyInvalid();
  const settings = decodePrivacySettings(r.settings);
  const rawModels = object(r.models);
  if (Object.keys(rawModels).length !== PRIVACY_MODEL_IDS.length || !PRIVACY_MODEL_IDS.every(id => Object.hasOwn(rawModels, id))) return privacyInvalid();
  const models = Object.fromEntries(PRIVACY_MODEL_IDS.map(id => [id, decodePrivacyModel(rawModels[id], id)])) as Record<PrivacyModelID, PrivacyModelStatus>;
  const model = decodePrivacyModel(r.model, settings.model_id);
  if (JSON.stringify(model) !== JSON.stringify(models[settings.model_id])) return privacyInvalid();
  // The same negotiated response carries the pair on every status (including
  // Privacy Filter's 0/0). A document that mixes observed and legacy statuses
  // cannot establish one capability for its settings.
  const cores_supported = models[PRIVACY_MODEL_IDS[0]].cores !== null;
  if (PRIVACY_MODEL_IDS.some(id => (models[id].cores !== null) !== cores_supported)) return privacyInvalid();
  return { privacy_version: 2 as const, revision: privacyString(r.revision, 256), available, error_code, warning_code: choice(r.warning_code, ["", "privacy_cleanup_pending"]), settings, categories: array(r.categories, category, 10), model, models, model_engine_ort_supported: Object.hasOwn(r, "model_engine_ort_supported") ? bool(r.model_engine_ort_supported) : false, privacy_wire_version, cores_supported };
}
export type PrivacyDocument = ReturnType<typeof decodePrivacy>;
export function decodePrivacyDownload(v: unknown) {
  const r = privacyObject(v, ["operation_id", "state"]), state = choice(r.state, ["downloading", "installed"]);
  // Already installed can have no current operation (pii.Installer.Start).
  return { operation_id: state === "installed" && r.operation_id === "" ? "" : privacyID(r.operation_id, 256), state };
}
function hit(v: unknown) { const r = privacyObject(v, ["id", "kind", "by", "action", "placeholder", "length", "count"]); return { id: privacyID(r.id), kind: kind(r.kind), by: source(r.by), action: action(r.action), placeholder: privacyString(r.placeholder), length: num(r.length), count: num(r.count, 1) }; }
export function decodePrivacyPreview(v: unknown) { const r = privacyObject(v, ["text", "hits", "simulation", "truncated"]); return { text: privacyString(r.text, 1024 * 1024), hits: array(r.hits, hit, 512), simulation: bool(r.simulation), truncated: bool(r.truncated) }; }
function identity(v: unknown) {
  const r = privacyObject(v, ["model_sha256", "helper_archive_sha256", "target", "detector_version"], ["engine"]);
  const hash = (v: unknown) => { const s = privacyString(v, 64); return /^[a-f0-9]{64}$/.test(s) ? s : privacyInvalid(); };
  return { model_sha256: hash(r.model_sha256), helper_archive_sha256: hash(r.helper_archive_sha256), target: privacyString(r.target, 128, 1), detector_version: privacyString(r.detector_version, 128, 1), ...(Object.hasOwn(r, "engine") ? { engine: choice(r.engine, ["go", "ort"]) } : {}) };
}
function counts(v: unknown) { const r = privacyObject(v, ["masked", "warned", "blocked", "restored"]); return { masked: num(r.masked), warned: num(r.warned), blocked: num(r.blocked), restored: num(r.restored) }; }
function timestamp(v: unknown) {
  const s = privacyString(v, 64, 1);
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/.test(s) || !Number.isFinite(Date.parse(s))) return privacyInvalid();
  // Date.parse normalizes February 30, so validate the calendar independently.
  const y = Number(s.slice(0,4)), m = Number(s.slice(5,7)), d = Number(s.slice(8,10));
  if (m < 1 || m > 12 || d < 1 || d > new Date(Date.UTC(y === 0 ? 2000 : y, m, 0)).getUTCDate() || Number(s.slice(11,13)) > 23 || Number(s.slice(14,16)) > 59 || Number(s.slice(17,19)) > 59) return privacyInvalid();
  return s;
}
export function decodeMaskingRecord(v: unknown) {
  const r = privacyObject(v, ["id", "time", "link", "provider", "model", "session", "agent", "policy_revision", "model_artifact", "counts", "values", "extra_values", "truncated", "masking_us", "model_wait_us", "dispatch_attempted", "error_code", "upstream_status", "downstream_status", "payload_available"], ["reused_texts", "reused_model_artifact", "actual_model_artifact"]);
  const nullable = (v: unknown, min = 0, max = Number.MAX_SAFE_INTEGER) => v === null ? null : num(v, min, max);
  return { id: privacyID(r.id), time: timestamp(r.time), link: privacyString(r.link, 128), provider: privacyString(r.provider, 128), model: privacyString(r.model, 128), session: privacyString(r.session, 16), agent: choice(r.agent, ["unknown", "claude-code", "codex", "cursor", "cline", "continue", "opencode", "aider", "gemini-cli"]), policy_revision: privacyString(r.policy_revision, 128), model_artifact: r.model_artifact === null ? null : identity(r.model_artifact), reused_texts: Object.hasOwn(r, "reused_texts") ? num(r.reused_texts) : 0, reused_model_artifact: Object.hasOwn(r, "reused_model_artifact") ? identity(r.reused_model_artifact) : null, actual_model_artifact: Object.hasOwn(r, "actual_model_artifact") ? identity(r.actual_model_artifact) : null, counts: counts(r.counts), values: array(r.values, hit, 256), extra_values: num(r.extra_values), truncated: bool(r.truncated), masking_us: nullable(r.masking_us), model_wait_us: nullable(r.model_wait_us), dispatch_attempted: bool(r.dispatch_attempted), error_code: recordError(r.error_code), upstream_status: nullable(r.upstream_status, 100, 599), downstream_status: nullable(r.downstream_status, 100, 599), payload_available: bool(r.payload_available) };
}
export function decodeMaskingSummary(v: unknown) {
  const r = privacyObject(v, ["from", "to", "coverage", "dropped", "recorded_requests", "counts", "by_kind", "by_source", "by_provider", "by_link", "truncated"]);
  const from = timestamp(r.from), to = timestamp(r.to); if (Date.parse(from) > Date.parse(to)) return privacyInvalid();
  return { from, to, coverage: coverage(r.coverage), dropped: num(r.dropped), recorded_requests: num(r.recorded_requests), counts: counts(r.counts), by_kind: map(r.by_kind, num, kind), by_source: map(r.by_source, num, source), by_provider: map(r.by_provider, num, k => privacyString(k, 256)), by_link: map(r.by_link, num, k => privacyString(k, 256)), truncated: bool(r.truncated) };
}
export function decodeMaskingPage(v: unknown) { const r = privacyObject(v, ["records", "next_cursor", "truncated", "coverage"]); return { records: array(r.records, decodeMaskingRecord, 200), next_cursor: r.next_cursor === "" ? "" : privacyID(r.next_cursor, 256), truncated: bool(r.truncated), coverage: coverage(r.coverage) }; }
export function decodeMaskingPayload(v: unknown) { const r = privacyObject(v, ["body", "snips"]); return { body: privacyString(r.body, 4 * 1024 * 1024), snips: array(r.snips, v => { const s = privacyObject(v, ["hit_id", "text"]); return { hit_id: privacyID(s.hit_id), text: privacyString(s.text, 512) }; }, 64) }; }
export function decodeMaskingReveal(v: unknown) { const r = privacyObject(v, ["value"]); return { value: privacyString(r.value) }; }

// JSON.parse alone loses duplicate keys. Scan the original spelling first,
// including escaped aliases, and reject deep JSON before recursive decoding.
export function parsePrivacyJSON(text: string): unknown {
  let i = 0;
  const ws = () => { while (i < text.length && /[\x20\t\r\n]/.test(text[i])) i++; };
  const string = (): string => {
    const start = i++; let escaped = false;
    while (i < text.length) { const c = text[i++]; if (!escaped && c === '"') return privacyString(JSON.parse(text.slice(start, i))); if (!escaped && c === "\\") escaped = true; else escaped = false; }
    return privacyInvalid();
  };
  const value = (depth: number): void => {
    ws(); const c = text[i];
    if (c === "{" || c === "[") {
      if (depth >= 64) return privacyInvalid();
      i++; ws(); const end = c === "{" ? "}" : "]", keys = new Set<string>();
      if (text[i] === end) { i++; return; }
      for (;;) {
        ws(); if (c === "{") { if (text[i] !== '"') return privacyInvalid(); const key = string(); if (keys.has(key)) return privacyInvalid(); keys.add(key); ws(); if (text[i++] !== ":") return privacyInvalid(); }
        value(depth + 1); ws(); const next = text[i++]; if (next === end) return; if (next !== ",") return privacyInvalid();
      }
    }
    if (c === '"') { string(); return; }
    const match = /^(?:true|false|null|-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)/.exec(text.slice(i));
    if (!match) return privacyInvalid(); i += match[0].length;
    const n: unknown = JSON.parse(match[0]); if (typeof n === "number" && (!Number.isFinite(n) || Number.isInteger(n) && !Number.isSafeInteger(n))) return privacyInvalid();
  };
  try { value(0); ws(); if (i !== text.length) return privacyInvalid(); return JSON.parse(text); } catch { return privacyInvalid(); }
}
