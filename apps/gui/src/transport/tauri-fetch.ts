import { USAGE_CALENDAR_PATH,decodeUsageCalendarQuery } from "../control/usage-calendar";
import { decodeUsageCacheRequest } from "../control/usage-cache-client";
import { USAGE_VALUE_PATH } from "../control/usage-value-types";
import { shallowRef } from "vue";
import { Channel, invoke } from "@tauri-apps/api/core";
import { hasDuplicateJSONKeys, type FetchLike } from "../control/api/client";
import { safeCode } from "./safe-code";
import { parsePrivacyJSON, privacyID, privacyModelID, privacyObject, privacyString, decodePrivacySettings, utf8Bytes } from "../control/privacy-decode";
import { decodeUsagePageQuery, decodeUsageQuery } from "../control/usage-decode";
import { USAGE_CACHE_PATH, USAGE_QUERY_PATH, USAGE_SUMMARY_PATH } from "../control/usage-types";
export const CONTROL_URL = "tauri-control://core";
export type ControlEvent = { kind: "head"; status: number } | { kind: "chunk"; base64: string } | { kind: "end" } | { kind: "error"; code: string };
export interface TransportDeps<E = ControlEvent> {
  invoke(command: string, args?: Record<string, unknown>): Promise<unknown>;
  channel(handler: (event: E) => void): unknown;
}
const slug = /^[a-z0-9][a-z0-9._-]{0,63}$/;
function privacyRoute(url: string, init: Parameters<FetchLike>[1]) {
  const prefix = `${CONTROL_URL}/api/v3/privacy`;
  if (url !== prefix && !url.startsWith(prefix + "/")) return null;
  const path = url.slice(prefix.length), method = init.method;
  const body = (max = 256 * 1024) => {
    if (typeof init.body !== "string") throw new Error("invalid_request");
    if (utf8Bytes(init.body) > max) throw new Error("too_large");
    return init.body;
  };
  if (method === "PUT" && path === "") return { kind: "privacy_put", body: body() };
  try {
    if (method === "GET" && init.body === undefined) {
      if (path === "") return { kind: "privacy_get" };
      const match = /^\/masking\/(summary|records)(?:\?([^?]+))?$/.exec(path);
      if (match) {
        const query: Record<string, string | number> = {};
        for (const pair of match[2]?.split("&") ?? []) {
          const p = /^([a-z]+)=([A-Za-z0-9_.-]+)$/.exec(pair);
          if (!p || Object.hasOwn(query, p[1])) throw new Error("invalid_request");
          const [, key, value] = p;
          if (!(match[1] === "summary" ? ["days"] : ["days", "limit", "cursor", "provider", "model", "link", "kind", "by", "action"]).includes(key)) throw new Error("invalid_request");
          if (key === "days" || key === "limit") {
            const n = Number(value); if (!/^[1-9][0-9]*$/.test(value) || !Number.isInteger(n) || n > (key === "days" ? 30 : 200)) throw new Error("invalid_request"); query[key] = n;
          } else {
            privacyID(value, key === "cursor" ? 256 : 128);
            if (key === "by" && !["rule", "yours", "word", "model", "known"].includes(value) || key === "action" && !["mask", "warn", "block"].includes(value)) throw new Error("invalid_request");
            query[key] = value;
          }
        }
        return match[1] === "summary" ? { kind: "masking_summary", days: query.days ?? 30 } : { kind: "masking_records", query: { limit: 50, ...query } };
      }
      const record = /^\/masking\/records\/([A-Za-z0-9_.-]+)(\/payload)?$/.exec(path);
      if (record) return { kind: record[2] ? "masking_payload" : "masking_record", id: privacyID(record[1]) };
    }
    if (method === "POST") {
      if (path === "/preview") {
        const raw = body(384 * 1024), p = privacyObject(parsePrivacyJSON(raw), ["base_revision", "text"], ["settings"]);
        privacyString(p.base_revision, 256 * 1024, 1); privacyString(p.text, 16 * 1024); if (Object.hasOwn(p, "settings")) decodePrivacySettings(p.settings);
        return { kind: "privacy_preview", body: raw };
      }
      const operation = /^\/model\/(download|cancel|remove)$/.exec(path);
      if (operation) {
        // Only the dedicated action body crosses IPC; the exact keys and
        // revision are re-validated here rather than normalized by JSON.parse.
        const raw = body(), p = privacyObject(parsePrivacyJSON(raw), ["model_id", "base_revision"]);
        return { kind: "privacy_model", operation: operation[1], model_id: privacyModelID(p.model_id), base_revision: privacyString(p.base_revision, 256 * 1024, 1) };
      }
      if (path === "/masking/clear") {
        if (init.body !== undefined) { const raw = body(); if (raw.trim() !== "") privacyObject(parsePrivacyJSON(raw), []); }
        return { kind: "masking_clear" };
      }
      const reveal = /^\/masking\/records\/([A-Za-z0-9_.-]+)\/reveal$/.exec(path);
      if (reveal) {
        const raw = body(), p = privacyObject(parsePrivacyJSON(raw), ["hit_id"]); privacyID(p.hit_id);
        return { kind: "masking_reveal", id: privacyID(reveal[1]), body: raw };
      }
    }
  } catch (error) { if (error instanceof Error && error.message === "too_large") throw error; throw new Error("invalid_request"); }
  throw new Error("invalid_request");
}
const revision = /^[0-9a-f]{64}$/;
const selector = /^[0-9a-f]{32}$/;
const QUOTA_AUTH_BODY_LIMIT = 4 * 1024;

// parseQuotaAuthBody accepts one strict JSON object with exactly the declared
// string fields. Anything else (extra keys, wrong types, trailing content) stays
// in the WebView and never becomes an IPC route. Duplicate names are rejected
// before JSON.parse, which would otherwise keep only the last value and make a
// repeated selector look like one accepted field.
function parseQuotaAuthBody(raw: string | undefined, fields: readonly string[]): Record<string, string> | null {
  if (typeof raw !== "string") return null;
  if (new TextEncoder().encode(raw).byteLength > QUOTA_AUTH_BODY_LIMIT) throw new Error("too_large");
  if (hasDuplicateJSONKeys(raw)) return null;
  let value: unknown;
  try { value = JSON.parse(raw); } catch { return null; }
  if (!value || typeof value !== "object" || Array.isArray(value)) return null;
  const body = value as Record<string, unknown>;
  if (Object.keys(body).length !== fields.length) return null;
  const result: Record<string, string> = {};
  for (const field of fields) {
    if (!Object.hasOwn(body, field) || typeof body[field] !== "string") return null;
    result[field] = body[field] as string;
  }
  return result;
}

// quotaAuthRoute maps one exact control path/method/body to its Rust enum. The
// selector is re-validated here so a malformed value never becomes a URL.
function quotaAuthRoute(url: string, init: Parameters<FetchLike>[1]) {
  const match = /^tauri-control:\/\/core\/api\/v3\/providers\/([a-z0-9][a-z0-9._-]{0,63})\/quota-auth(\/(start|poll|confirm|cancel))?$/.exec(url);
  if (!match) return null;
  const provider = match[1], action = match[3] ?? "";
  if (action === "" && init.method === "GET" && init.body === undefined) return { kind: "quota_auth_get", provider };
  if (action === "" && init.method === "DELETE") {
    const body = parseQuotaAuthBody(init.body, ["binding_revision"]);
    if (body && selector.test(body.binding_revision)) return { kind: "quota_auth_remove", provider, binding_revision: body.binding_revision };
    return null;
  }
  if (init.method !== "POST") return null;
  const fields = action === "poll" || action === "cancel" ? ["attempt_id"] : action === "confirm" ? ["attempt_id", "config_revision"] : action === "start" ? ["config_revision"] : null;
  if (fields === null) return null;
  const body = parseQuotaAuthBody(init.body, fields);
  if (!body) return null;
  if ("attempt_id" in body && !selector.test(body.attempt_id)) return null;
  if ("config_revision" in body && !revision.test(body.config_revision)) return null;
  return action === "start" ? { kind: "quota_auth_start", provider, config_revision: body.config_revision }
    : action === "poll" ? { kind: "quota_auth_poll", provider, attempt_id: body.attempt_id }
    : action === "confirm" ? { kind: "quota_auth_confirm", provider, attempt_id: body.attempt_id, config_revision: body.config_revision }
    : { kind: "quota_auth_cancel", provider, attempt_id: body.attempt_id };
}

// Usage accepts only these exact raw POST paths, including the single fixed
// cache route. The body is fully validated as the typed route input before IPC,
// so duplicate names, null optionals, unknown fields and non-UTF8 text can never
// be normalized away by JSON.parse.
function usageRoute(url: string, init: Parameters<FetchLike>[1]) {
  const summary = url === CONTROL_URL + USAGE_SUMMARY_PATH;
  const cache = url === CONTROL_URL + USAGE_CACHE_PATH;
  if (!summary && !cache && url !== CONTROL_URL + USAGE_QUERY_PATH && url !== CONTROL_URL + USAGE_CALENDAR_PATH) return null;
  if (init.method !== "POST" || typeof init.body !== "string") return null;
  if (!init.body.isWellFormed()) throw new Error("invalid_request");
  if (utf8Bytes(init.body) > 8 * 1024) throw new Error("too_large");
  if (hasDuplicateJSONKeys(init.body)) throw new Error("invalid_request");
  let raw: unknown;
  try { raw = JSON.parse(init.body); } catch { throw new Error("invalid_request"); }
  try {
    return url === CONTROL_URL + USAGE_CALENDAR_PATH ? { kind: "usage_calendar", query: decodeUsageCalendarQuery(raw) }
      : cache ? { kind: "usage_cache", request: decodeUsageCacheRequest(raw) }
      : summary ? { kind: "usage_summary", query: decodeUsageQuery(raw) }
      : { kind: "usage_query", query: decodeUsagePageQuery(raw) };
  } catch {
    throw new Error("invalid_request");
  }
}

// quotaValueRoute accepts the exact read-only path with either no query
// (discovery) or one provider+window pair and optional from/to. The native
// route owns URL construction, so these validated fields never become a raw
// path or an extra parameter.
function rfc3339(value: string): boolean {
  if (value.length < 20 || value.length > 36 || value[4] !== "-" || value[7] !== "-" || value[10] !== "T" || value[13] !== ":" || value[16] !== ":") return false;
  const parts = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})$/.exec(value);
  if (!parts) return false;
  const year = Number(parts[1]), month = Number(parts[2]), day = Number(parts[3]);
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const days = month === 2 ? (leap ? 29 : 28) : [4, 6, 9, 11].includes(month) ? 30 : 31;
  if (month < 1 || month > 12 || day < 1 || day > days || Number(parts[4]) > 23 || Number(parts[5]) > 59 || Number(parts[6]) > 59) return false;
  const offset = parts[8];
  return offset === "Z" || Number(offset.slice(1, 3)) <= 23 && Number(offset.slice(4, 6)) <= 59;
}
function quotaValueRoute(url: string, init: Parameters<FetchLike>[1]) {
  const path = `${CONTROL_URL}/api/v3/quota/value`;
  if (url !== path && !url.startsWith(path + "?")) return null;
  if (init.method !== "GET" || init.body !== undefined) return null;
  if (url === path) return { kind: "quota_value" };
  const raw = url.slice(path.length + 1);
  if (!raw || raw.length > 2048) return null;
  const params = new URLSearchParams(raw);
  const keys = [...params.keys()];
  if (keys.some(key => !["provider", "window", "from", "to"].includes(key) || params.getAll(key).length !== 1)) return null;
  const provider = params.get("provider"), window = params.get("window");
  if (provider === null || window === null || !slug.test(provider) || !slug.test(window)) return null;
  const from = params.get("from"), to = params.get("to");
  if (from !== null && !rfc3339(from) || to !== null && !rfc3339(to)) return null;
  return { kind: "quota_value", provider, window, ...(from === null ? {} : { from }), ...(to === null ? {} : { to }) };
}

// quotaExpiringRoute accepts the exact read-only path and one bounded
// within_hours integer. The native route owns URL construction, so a malformed
// value never becomes a raw path or an extra parameter.
function quotaExpiringRoute(url: string, init: Parameters<FetchLike>[1]) {
  const path = `${CONTROL_URL}/api/v3/quota/expiring`;
  if (!url.startsWith(path) || init.method !== "GET" || init.body !== undefined) return null;
  const raw = url.slice(path.length);
  if (!raw.startsWith("?") || raw.length > 32) return null;
  const params = new URLSearchParams(raw.slice(1));
  const keys = [...params.keys()];
  if (keys.length !== 1 || keys[0] !== "within_hours" || params.getAll("within_hours").length !== 1) return null;
  const value = params.get("within_hours") ?? "";
  if (!/^[1-9][0-9]{0,2}$/.test(value)) return null;
  const withinHours = Number(value);
  if (withinHours < 1 || withinHours > 336) return null;
  return { kind: "quota_expiring", within_hours: withinHours };
}

function concurrencyInstant(value: string): boolean {
  const parts = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})\.(\d{3})Z$/.exec(value);
  if (!parts) return false;
  const year = Number(parts[1]), month = Number(parts[2]), day = Number(parts[3]);
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const days = month === 2 ? (leap ? 29 : 28) : [4, 6, 9, 11].includes(month) ? 30 : 31;
  return month >= 1 && month <= 12 && day >= 1 && day <= days &&
    Number(parts[4]) <= 23 && Number(parts[5]) <= 59 && Number(parts[6]) <= 59;
}

// usageConcurrencyRoute accepts the exact read-only path with either no query
// or one provider/day_start pair. The native route owns URL construction, so a
// validated field can never become a raw path or an extra parameter.
function usageConcurrencyRoute(url: string, init: Parameters<FetchLike>[1]) {
  const path = `${CONTROL_URL}/api/v3/usage/concurrency`;
  if (url !== path && !url.startsWith(path + "?")) return null;
  if (init.method !== "GET" || init.body !== undefined) return null;
  if (url === path) return { kind: "usage_concurrency" };
  const raw = url.slice(path.length + 1);
  if (!raw || raw.length > 512) return null;
  const params = new URLSearchParams(raw);
  const keys = [...params.keys()];
  if (keys.length !== 2 || keys.some(key => !["provider", "day_start"].includes(key) || params.getAll(key).length !== 1)) return null;
  const provider = params.get("provider"), dayStart = params.get("day_start");
  if (provider === null || dayStart === null || !slug.test(provider) || !concurrencyInstant(dayStart)) return null;
  return { kind: "usage_concurrency", provider, day_start: dayStart };
}

function strictSelectionRoute(url: string, init: Parameters<FetchLike>[1]) {
  if (url === `${CONTROL_URL}/api/v3/opencode/scopes` && init.method === "GET" && init.body === undefined) return { kind: "strict_scopes" };
  const scope = /^tauri-control:\/\/core\/api\/v3\/opencode\/scopes\/([0-9a-f]{32})(\/selection)?$/.exec(url);
  if (!scope) return null;
  if (!scope[2] && init.method === "DELETE" && init.body === undefined) return { kind: "strict_revoke", scope: scope[1] };
  if (!scope[2] || init.method !== "POST" || typeof init.body !== "string") return null;
  if (utf8Bytes(init.body) > 4 * 1024 || hasDuplicateJSONKeys(init.body)) throw new Error("invalid_request");
  let parsed: unknown;
  try { parsed = JSON.parse(init.body); } catch { throw new Error("invalid_request"); }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return null;
  const body = parsed as Record<string, unknown>;
  const keys = Object.keys(body);
  if (keys.length !== 4 || !keys.every(k => ["selection_revision", "endpoint", "provider", "model"].includes(k))) return null;
  if (typeof body.selection_revision !== "number" || !Number.isSafeInteger(body.selection_revision) || body.selection_revision < 0) return null;
  if (typeof body.endpoint !== "string" || !slug.test(body.endpoint) || typeof body.provider !== "string" || !slug.test(body.provider) || typeof body.model !== "string" || !slug.test(body.model) || body.model !== body.endpoint) return null;
  return { kind: "strict_select", scope: scope[1], selection_revision: body.selection_revision, endpoint: body.endpoint, provider: body.provider, model: body.model };
}

function routeFor(url: string, init: Parameters<FetchLike>[1]) {
  const strict = strictSelectionRoute(url, init); if (strict) return strict;
  const privacy = privacyRoute(url, init); if (privacy) return privacy;
  const usage = usageRoute(url, init); if (usage) return usage;
  if (init.method === "GET" && init.body === undefined) {
    if (url === `${CONTROL_URL}/api/v3/snapshot`) return { kind: "snapshot" };
    if (url === `${CONTROL_URL}/api/v3/status/processes`) return { kind: "process_status" };
    if (url === `${CONTROL_URL}/api/v3/events`) return { kind: "events" };
    if (url === `${CONTROL_URL}/api/v3/failover/capabilities`) return {kind:"failover_capabilities"};
    if (url === `${CONTROL_URL}/api/v3/routing/extensions`) return {kind:"routing_extensions"};
    if (url === `${CONTROL_URL}/api/v3/runtime/image-refusals`) return {kind:"runtime_image_refusals"};
 const health = /^tauri-control:\/\/core\/api\/v3\/providers\/([a-z0-9][a-z0-9._-]{0,63})\/health$/.exec(url);
 if(health) return {kind:"provider_health",provider:health[1]};
 if (url === `${CONTROL_URL}/api/v3/clients/activity`) return {kind:"client_activity"};
    if (url === `${CONTROL_URL}/api/v3/usage/provider-recency`) return {kind:"provider_recency"};
    if (url === CONTROL_URL + USAGE_VALUE_PATH) return {kind:"usage_value"};
    if (url === `${CONTROL_URL}/api/v3/config`) return { kind: "config_get" };
  }
  if (init.method === "PUT" && url === `${CONTROL_URL}/api/v3/config` && typeof init.body === "string") {
    if (new TextEncoder().encode(init.body).byteLength > 256 * 1024) throw new Error("too_large");
    return { kind: "config_put", body: init.body };
  }
  if (init.method === "POST" && url === `${CONTROL_URL}/api/v3/routing/preview`) {
    if (typeof init.body !== "string") throw new Error("invalid_request");
    if (utf8Bytes(init.body) > 256 * 1024) throw new Error("too_large");
    return { kind: "routing_preview", body: init.body };
  }
  // The unsaved-provider preview carries a transient key. The exact path and
  // body bound cross IPC as an opaque string; Core validates the JSON shape and
  // no credential is logged or persisted here.
  if (init.method === "POST" && url === `${CONTROL_URL}/api/v3/models/preview`) {
    if (typeof init.body !== "string") throw new Error("invalid_request");
    if (utf8Bytes(init.body) > 16 * 1024) throw new Error("too_large");
    return { kind: "models_preview", body: init.body };
  }
  // Model describe carries only model ids and an optional base URL; no
  // credential crosses IPC and Core answers from its local metadata snapshot.
  if (init.method === "POST" && url === `${CONTROL_URL}/api/v3/models/describe`) {
    if (typeof init.body !== "string") throw new Error("invalid_request");
    if (utf8Bytes(init.body) > 8 * 1024 * 1024) throw new Error("too_large");
    return { kind: "models_describe", body: init.body };
  }
  const quota = /^tauri-control:\/\/core\/api\/v3\/providers\/([a-z0-9][a-z0-9._-]{0,63})\/quota(\/refresh)?$/.exec(url);
  if (quota && init.body === undefined && init.method === (quota[2] ? "POST" : "GET")) {
    return { kind: "quota", provider: quota[1], refresh: !!quota[2] };
  }
  const quotaValue = quotaValueRoute(url, init);
  if (quotaValue) return quotaValue;
  const quotaExpiring = quotaExpiringRoute(url, init);
  if (quotaExpiring) return quotaExpiring;
  const usageConcurrency = usageConcurrencyRoute(url, init);
  if (usageConcurrency) return usageConcurrency;
  const quotaAuth = quotaAuthRoute(url, init);
  if (quotaAuth) return quotaAuth;
  if (init.method === "POST" && url === CONTROL_URL+"/api/v3/history/requests/query" && typeof init.body === "string") {
    if (new TextEncoder().encode(init.body).length > 8192) throw new Error("too_large");
    return {kind:"history_query",body:init.body};
  }
  if (init.method === "POST" && init.body === undefined && url === CONTROL_URL+"/api/v3/catalog/refresh") return {kind:"catalog_refresh"};
  const catalog = /^tauri-control:\/\/core\/api\/v3\/providers\/([a-z0-9][a-z0-9._-]{0,63})\/models\/(catalog|refresh)(\?.*)?$/.exec(url);
  if (catalog && init.body === undefined) {
    if (catalog[2] === "refresh" && !catalog[3] && init.method === "POST") return {kind:"provider_models_refresh",provider:catalog[1]};
    if (catalog[2] === "catalog" && init.method === "GET") {
      const query = (catalog[3] ?? "").slice(1), params = new URLSearchParams(query);
      if (query.length > 2048 || [...params.keys()].some(k => !["limit","cursor","catalog_provider"].includes(k) || params.getAll(k).length !== 1)) throw new Error("invalid_request");
      const raw = params.get("limit") ?? "50", limit = Number(raw), cursor = params.get("cursor"), catalogProvider = params.get("catalog_provider");
      if (!/^[1-9][0-9]*$/.test(raw) || limit > 100 || catalogProvider !== null && !slug.test(catalogProvider) || cursor !== null && (!/^[A-Za-z0-9._-]*$/.test(cursor) || cursor.length+24+(catalogProvider?catalogProvider.length+18:0) > 2048)) throw new Error("invalid_request");
      return {kind:"provider_models_list",provider:catalog[1],limit,cursor,...(catalogProvider?{catalog_provider:catalogProvider}:{})};
    }
  }
  const history = /^tauri-control:\/\/core\/api\/v3\/history\/requests\/([0-9a-f]{32})$/.exec(url);
  if (history && init.method === "GET" && init.body === undefined) return {kind:"history_detail",request_id:history[1]};
  const endpointPrefix = `${CONTROL_URL}/api/v3/endpoints/`;
  const selectionSuffix = "/selection", modelSuffix = "/model";
  if (url.startsWith(endpointPrefix)) {
    if (url.endsWith(selectionSuffix)) {
      const endpoint = url.slice(endpointPrefix.length, -selectionSuffix.length);
      if (slug.test(endpoint)) {
        if (init.method === "DELETE" && init.body === undefined) return { kind: "unpin", endpoint };
        if (init.method === "POST" && typeof init.body === "string") {
          try {
            const raw = init.body;
            if (!hasDuplicateJSONKeys(raw)) {
              const body: unknown = JSON.parse(raw);
              if (body && typeof body === "object" && !Array.isArray(body)) {
                const o = body as Record<string, unknown>, keys = Object.keys(o);
                if (Object.hasOwn(o, "provider") && typeof o.provider === "string" && slug.test(o.provider) &&
                    keys.every(key => key === "provider" || key === "config_revision")) {
                  if (keys.length === 1) return { kind: "select", endpoint, account: o.provider };
                  if (keys.length === 2 && typeof o.config_revision === "string" && revision.test(o.config_revision))
                    return { kind: "select", endpoint, account: o.provider, config_revision: o.config_revision };
                }
              }
            }
          } catch { /* invalid JSON never crosses IPC */ }
        }
      }
    } else if (url.endsWith(modelSuffix) && init.method === "POST") {
      const endpoint = url.slice(endpointPrefix.length, -modelSuffix.length);
      try {
        const body: unknown = JSON.parse(init.body ?? "");
        if (slug.test(endpoint) && body && typeof body === "object" && !Array.isArray(body) && Object.keys(body).length === 1 &&
            "model" in body && typeof body.model === "string" && slug.test(body.model))
          return { kind: "model", endpoint, model: body.model };
      } catch { /* invalid JSON never crosses IPC */ }
    }
  }
  throw new Error("invalid_request");
}

export function createTauriFetch(deps: TransportDeps = { invoke, channel: handler => new Channel<ControlEvent>(handler) }) {
  const lastError = shallowRef<string | null>(null);
  const fetch: FetchLike = async (url, init) => {
    const route = routeFor(url, init);
    if (init.signal.aborted) throw new DOMException("Aborted", "AbortError");
    return new Promise((resolve, reject) => {
      let id: string | null = null, terminal = false, headed = false, cancelWanted = false, cancelSent = false;
      let stream!: ReadableStreamDefaultController<Uint8Array>;
      const cleanup = () => init.signal.removeEventListener("abort", abort);
      const cancelRust = () => {
        cancelWanted = true;
        if (id !== null && !cancelSent) {
          cancelSent = true;
          void deps.invoke("control_cancel", { id }).catch(() => {});
        }
      };
      const fail = (error: Error) => {
        if (terminal) return;
        terminal = true; cleanup();
        if (headed) stream.error(error); else reject(error);
      };
      const abort = () => {
        if (terminal) return;
        cancelRust(); fail(new DOMException("Aborted", "AbortError"));
      };
      const body = new ReadableStream<Uint8Array>({
        start(controller) { stream = controller; },
        cancel() {
          if (terminal) return;
          terminal = true; cleanup(); cancelRust();
        },
      });
      init.signal.addEventListener("abort", abort, { once: true });
      const channel = deps.channel(event => {
        if (terminal) return;
        if (event.kind === "error") {
          lastError.value = safeCode(event.code); fail(new Error(lastError.value)); return;
        }
        try {
          if (event.kind === "head" && !headed) {
            headed = true; lastError.value = null;
            resolve({ status: event.status, ok: event.status >= 200 && event.status < 300, body });
          } else if (event.kind === "chunk" && headed) {
            stream.enqueue(Uint8Array.from(atob(event.base64), c => c.charCodeAt(0)));
          } else if (event.kind === "end" && headed) {
            terminal = true; cleanup(); stream.close();
          } else { throw new Error("io"); }
        } catch {
          lastError.value = "io"; cancelRust(); fail(new Error("io"));
        }
      });
      // Handler is installed before invoke; both events and cancellation can win the id race.
      void deps.invoke("control_open", { route, channel }).then(value => {
        if (typeof value !== "string" || !/^[0-9]+$/.test(value)) {
          lastError.value = "io"; fail(new Error("io")); return;
        }
        id = value;
        if (cancelWanted) cancelRust();
      }, error => {
        if (terminal) return;
        lastError.value = safeCode(error); fail(new Error(lastError.value));
      });
    });
  };
  return { fetch, lastError };
}
