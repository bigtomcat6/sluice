import { AuthError, HttpError, discardBody, type FetchSnapshotOptions } from "./api/client";
import { decodePreviewAt } from "./api/decode";
import { sanitize } from "./display";
export type QuotaStatus = "ready" | "partial" | "stale" | "unsupported" | "auth_required" | "no_subscription" | "unavailable";
export type QuotaVendor = "opencode-go" | "commandcode" | "clinepass" | "opendesign" | "zro" | "amd-radeon-cloud" | "mistral" | "";
export interface QuotaModelUsage { model: string; requests: number; total_tokens: number; cost: number }
export interface QuotaWindow { id: string; unit: "percent" | "credits" | "units" | "pts" | "currency"; used: number | null; limit: number | null; remaining: number | null; used_percent: number | null; limited: boolean | null; resets_at: string | null; by_model?: QuotaModelUsage[]; limit_source?: "local"; duration_seconds?: number; reset_mode?: string; used_exact?: string; limit_exact?: string; remaining_exact?: string; updated_at?: string; currency?: string; payg_enabled?: boolean; informational?: boolean }
export interface QuotaBalance { id: "monthly" | "purchased" | "free" | "wallet"; unit: "credits" | "USD" | "units"; remaining: number | null; exact_decimal?: string; updated_at?: string }
export interface QuotaExhaustion { windows: string[]; resets_at: string | null }
export interface QuotaReport { provider: string; vendor: QuotaVendor; config_revision: string; status: QuotaStatus; checked_at: string; updated_at: string | null; error_code?: "queued"; binding_revision?: string; plan: { id: string; resets_at: string | null; auto_renew?: boolean } | null; windows: QuotaWindow[]; balances: QuotaBalance[]; exhaustion: QuotaExhaustion | null }
const fail = (): never => { throw new Error("invalid_quota"); };
function object(v: unknown): Record<string, unknown> { if (!v || typeof v !== "object" || Array.isArray(v)) return fail(); return v as Record<string, unknown>; }
function choice<T extends string>(v: unknown, choices: readonly T[]): T { if (typeof v !== "string" || !choices.includes(v as T)) return fail(); return v as T; }
function number(v: unknown): number { if (typeof v !== "number" || !Number.isFinite(v) || v < 0 || v > Number.MAX_SAFE_INTEGER) return fail(); return v; }
const nullableNumber = (v: unknown) => v === null ? null : number(v);
// AMD Radeon points are finite nonnegative vendor numbers, not integer counts.
// Mistral's currency amounts are the same kind of vendor number. The Core and
// OpenAPI accept the full finite range, so these windows use this decoder while
// count fields keep their safe-integer bound.
function points(v: unknown): number { if (typeof v !== "number" || !Number.isFinite(v) || v < 0) return fail(); return v; }
const nullablePoints = (v: unknown) => v === null ? null : points(v);
function instant(v: unknown): string { try { return decodePreviewAt(v); } catch { return fail(); } }
const nullableInstant = (v: unknown) => v === null ? null : instant(v);
function list<T>(v: unknown, max: number, decode: (v: unknown) => T): T[] { if (!Array.isArray(v) || v.length > max) return fail(); return v.map(decode); }
const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const REVISION = /^[0-9a-f]{64}$/;
const BINDING = /^[0-9a-f]{32}$/;
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;
const WINDOW_ID = /^(?:(?:rolling|weekly|monthly)(?:-[0-9a-f]{16})?|policy-[0-9a-f]{16})$/;
const EXHAUSTED_WINDOW = /^(?:(?:rolling|weekly|monthly)(?:-[0-9a-f]{16})?|policy-[0-9a-f]{16}|free|plan|daily)$/;
const MISTRAL_WINDOWS = ["monthly-vibe", "monthly-studio"] as const;
const MISTRAL_PLANS = ["Free", "Pro", "Student", "Team"] as const;
const MISTRAL_EXHAUSTED_WINDOW = /^(?:monthly-vibe|monthly-studio)$/;
// Mistral billing names a currency as an uppercase three-letter code. An
// absent code is unknown, never assumed USD; it never blocks the percentage.
const CURRENCY = /^[A-Z]{3}$/;
const EXACT = /^[0-9]+$/;
// A wallet balance is the only signed exact value: the server may report a
// legitimate negative USD balance and the GUI must preserve it verbatim.
// Window exact counts stay unsigned through EXACT.
const EXACT_DECIMAL = /^-?[0-9]+(?:\.[0-9]+)?$/;
const encoder = new TextEncoder();
// exact keeps one native unsigned-integer string. The 64 KiB public response
// bound is the only size limit: an arbitrary per-field cap would reject a large
// but valid server count that the Core accepts, forcing producer and decoder to
// disagree. The value is never converted to a float here.
function exact(v: unknown): string | undefined {
 if (v === undefined) return undefined;
 if (typeof v !== "string" || !EXACT.test(v)) return fail();
 return v;
}
function exactDecimal(v: unknown): string | undefined {
 if (v === undefined) return undefined;
 if (typeof v !== "string" || !EXACT_DECIMAL.test(v)) return fail();
 return v;
}
function boundedText(v: unknown, max: number): string | undefined {
 if (v === undefined) return undefined;
 // Reset modes are retained but never interpreted: bounded, well-formed and
 // free of control characters.
 if (typeof v !== "string" || !v || !v.isWellFormed() || CONTROL.test(v) || encoder.encode(v).length > max) return fail();
 return v;
}
function duration(v: unknown): number | undefined {
 if (v === undefined) return undefined;
 if (typeof v !== "number" || !Number.isSafeInteger(v) || v < 1) return fail();
 return v;
}
function optionalInstant(v: unknown): string | undefined { if (v === undefined) return undefined; return instant(v); }
function count(v: unknown): number {
 if (typeof v !== "number" || !Number.isSafeInteger(v) || v < 0) return fail();
 return v;
}
// Cost is a vendor-reported nonnegative decimal, not an integer count; only a
// finite value is meaningful and it is never converted to a currency here.
function cost(v: unknown): number { return points(v); }
function modelUsage(v: unknown): QuotaModelUsage {
 const row = object(v), model = row.model;
 if (typeof model !== "string" || !model.isWellFormed() || !model.trim() || CONTROL.test(model) || encoder.encode(model).length > 128) return fail();
 return { model, requests: count(row.requests), total_tokens: count(row.total_tokens), cost: cost(row.cost) };
}

// decodeQuota keeps the shared signature and adds an optional binding revision
// for OpenDesign. Only OpenDesign may carry exact decimals, a null wallet,
// unknown window IDs and the extended window fields; Zro keeps its own free/plan
// windows and unit balance; AMD Radeon keeps its single daily pts window and
// optional bounded model rows; Mistral keeps one currency month with an optional
// currency/PAYG marker and no balances; every other vendor keeps its exact
// allowed sets and non-null numeric balances.
export function decodeQuota(raw: unknown, provider: string, revision: string, bindingRevision?: string): QuotaReport {
 const r = object(raw);
 if (!SLUG.test(provider) || !REVISION.test(revision) || r.provider !== provider || r.config_revision !== revision) return fail();
 const vendor = choice(r.vendor, ["opencode-go", "commandcode", "clinepass", "opendesign", "zro", "amd-radeon-cloud", "mistral", ""] as const);
 const mistral = vendor === "mistral";
 const binding = r.binding_revision;
 let reportBinding: string | undefined;
 if (vendor === "opendesign") {
  // The caller must name the binding it holds. A report for another binding
  // revision is stale and rejected. A data-bearing report must also carry it;
  // the safe `auth_required`/`unavailable` projection has no binding and no data.
  if (typeof bindingRevision !== "string" || !BINDING.test(bindingRevision)) return fail();
  if (binding !== undefined ? binding !== bindingRevision : r.plan !== null || !Array.isArray(r.windows) || r.windows.length !== 0 || !Array.isArray(r.balances) || r.balances.length !== 0) return fail();
  reportBinding = bindingRevision;
 } else if (binding !== undefined || bindingRevision !== undefined) return fail();
 // Mistral's plan is omitted/null or a bounded name (Free/Pro/Student/Team);
 // the older vendors keep their exact plan requirement. The plan ID stays a
 // bounded string, never an interpreted routing input.
 const plan = r.plan === null || (mistral && r.plan === undefined) ? null : object(r.plan);
 if (plan && (typeof plan.id !== "string" || plan.id.length > 128 || !plan.id.isWellFormed())) return fail();
 if (mistral && plan) choice(plan.id, MISTRAL_PLANS);
 const openDesign = vendor === "opendesign", amd = vendor === "amd-radeon-cloud";
 // Mistral may report its monthly budget and a second, display-only allowance.
 const decodeWindow = (raw: unknown): QuotaWindow => {
  const w = object(raw), used_percent = nullableNumber(w.used_percent), windowNumber = amd || mistral ? nullablePoints : nullableNumber;
  if (used_percent !== null && used_percent > 100 || w.limited !== null && typeof w.limited !== "boolean") return fail();
  const common = { used: windowNumber(w.used), limit: windowNumber(w.limit), remaining: windowNumber(w.remaining), used_percent, limited: w.limited as boolean | null, resets_at: nullableInstant(w.resets_at) };
  if (amd) {
   const window: QuotaWindow = { id: choice(w.id, ["daily"] as const), unit: choice(w.unit, ["pts"] as const), ...common };
   // Only AMD may mark its cap as local; the marker never widens other vendors.
   if (w.limit_source !== undefined) {
    if (w.limit_source !== "local") return fail();
    window.limit_source = "local";
   }
   // Absence is unknown; an explicit [] is the known "no model rows" state.
   if (w.by_model !== undefined) window.by_model = list(w.by_model, 64, modelUsage);
   return window;
  }
  if (mistral) {
   const window: QuotaWindow = { id: choice(w.id, MISTRAL_WINDOWS), unit: choice(w.unit, ["currency"] as const), ...common };
   // The code is optional because billing may name none; an absent code stays
   // unknown rather than becoming USD. PAYG stays tri-state: true/unknown never
   // become a hard stop, false is the only exhausted state with a badge.
   if (w.currency !== undefined) {
    if (typeof w.currency !== "string" || !CURRENCY.test(w.currency)) return fail();
    window.currency = w.currency;
   }
   if (w.payg_enabled !== undefined) {
    if (typeof w.payg_enabled !== "boolean") return fail();
    window.payg_enabled = w.payg_enabled;
   }
   // A display-only allowance is marked by the Core; absent stays false so an
   // older Core's single budget keeps its existing meaning.
   if (w.informational !== undefined) {
    if (typeof w.informational !== "boolean") return fail();
    if (w.informational) window.informational = true;
   }
   return window;
  }
  const window: QuotaWindow = vendor === "zro" ? zroWindow(w, common) : { id: openDesign ? openDesignWindowID(w.id) : choice(w.id, ["rolling", "weekly", "monthly"] as const), unit: choice(w.unit, ["percent", "credits"] as const), ...common };
  if (!openDesign) return window;
  const duration_seconds = duration(w.duration_seconds), reset_mode = boundedText(w.reset_mode, 128),
   used_exact = exact(w.used_exact), limit_exact = exact(w.limit_exact), remaining_exact = exact(w.remaining_exact),
   updated_at = optionalInstant(w.updated_at);
  if (duration_seconds !== undefined) window.duration_seconds = duration_seconds;
  if (reset_mode !== undefined) window.reset_mode = reset_mode;
  if (used_exact !== undefined) window.used_exact = used_exact;
  if (limit_exact !== undefined) window.limit_exact = limit_exact;
  if (remaining_exact !== undefined) window.remaining_exact = remaining_exact;
  if (updated_at !== undefined) window.updated_at = updated_at;
  return window;
 };
 const windows = list(r.windows, openDesign ? 32 : amd ? 1 : mistral ? 2 : 3, decodeWindow);
 // A released GUI rejects two entries in `windows`, so the Core projects only
 // the primary month there and this field carries the secondary display-only
 // one. Appending it here keeps the list and detail on one decoded shape while
 // an older Core without the field stays valid.
 if (mistral && r.informational_window !== undefined) {
  if (windows.length >= 2) return fail();
  const informational = decodeWindow(r.informational_window);
  if (informational.informational !== true || windows.some(window => window.id === informational.id)) return fail();
  windows.push(informational);
 }
 const balances = list(r.balances, mistral ? 0 : 3, raw => {
  const b = object(raw);
  if (vendor === "zro") {
   if (b.id !== "purchased" || b.unit !== "units") return fail();
   return { id: "purchased" as const, unit: "units" as const, remaining: nullableNumber(b.remaining) };
  }
  if (!openDesign) return { id: choice(b.id, ["monthly", "purchased", "free"] as const), unit: choice(b.unit, ["credits"] as const), remaining: number(b.remaining) };
  const balance: QuotaBalance = { id: choice(b.id, ["wallet"] as const), unit: choice(b.unit, ["USD"] as const), remaining: b.remaining === null ? null : fail() };
  if (typeof b.exact_decimal !== "string") return fail();
  balance.exact_decimal = exactDecimal(b.exact_decimal) as string;
  const updated_at = optionalInstant(b.updated_at);
  if (updated_at !== undefined) balance.updated_at = updated_at;
  return balance;
 });
 // AMD Radeon has no plan or balance bucket; only the daily window is a known
 // allowance shape. Reject injected legacy buckets instead of mislabeling them.
 if (amd && (plan !== null || balances.length !== 0)) return fail();
 if (new Set(windows.map(w => w.id)).size !== windows.length || new Set(balances.map(b => b.id)).size !== balances.length) return fail();
 // The renewal marker is optional and only a real boolean is meaningful. A
 // missing, null or malformed value stays unknown instead of failing the whole
 // report or becoming a false "cancelled" claim, so a newer Core's extra field
 // never breaks this decoder.
 const autoRenew = plan?.auto_renew === true || plan?.auto_renew === false ? plan.auto_renew : undefined;
 // Error prose and unknown fields are intentionally not retained in UI state.
 const report: QuotaReport = { provider, config_revision: revision, vendor, status: choice(r.status, ["ready", "partial", "stale", "unsupported", "auth_required", "no_subscription", "unavailable"] as const), checked_at: instant(r.checked_at), updated_at: nullableInstant(r.updated_at), plan: plan ? { id: sanitize(plan.id as string), resets_at: nullableInstant(plan.resets_at), ...(autoRenew === undefined ? {} : { auto_renew: autoRenew }) } : null, windows, balances, exhaustion: exhaustion(r.exhaustion, mistral ? MISTRAL_EXHAUSTED_WINDOW : EXHAUSTED_WINDOW) };
 // The only retained error code is the Core's literal serialization marker;
 // every other value keeps the existing discard behavior.
 if (r.error_code === "queued") report.error_code = "queued";
 if (reportBinding !== undefined) report.binding_revision = reportBinding;
 return report;
}
// Zro's two account buckets are not interchangeable: the free window is a
// percentage and the paid plan window is a USD allowance in units.
function zroWindow(w: Record<string, unknown>, common: Pick<QuotaWindow, "used" | "limit" | "remaining" | "used_percent" | "limited" | "resets_at">): QuotaWindow {
 const id = choice(w.id, ["free", "plan"] as const);
 return { id, unit: choice(w.unit, id === "free" ? ["percent"] as const : ["units"] as const), ...common };
}
// openDesignWindowID accepts the reviewed stable-ID grammar. Unknown durations
// keep their bounded policy hash; the legacy rolling/weekly/monthly spellings stay
// valid because a unique known duration still maps to them.
function openDesignWindowID(v: unknown): string {
 if (typeof v !== "string" || !WINDOW_ID.test(v)) return fail();
 return v;
}
// The Core exposes a nullable exhaustion projection. A missing key is treated
// like null so an older Core that predates the field still renders normally.
// allowed names the vendor-owned window IDs this report may project; Mistral
// only ever names its own Vibe or Studio month.
function exhaustion(v: unknown, allowed: RegExp): QuotaExhaustion | null {
 if (v === undefined || v === null) return null;
 const e = object(v), windows = list(e.windows, 32, id => { if (typeof id !== "string" || !allowed.test(id)) return fail(); return id; });
 if (!windows.length) return fail();
 return { windows, resets_at: nullableInstant(e.resets_at) };
}
export class QuotaProviderMissingError extends HttpError {
 constructor() { super(404); }
}
async function providerMissing(response: Awaited<ReturnType<FetchSnapshotOptions["fetch"]>>, signal: AbortSignal): Promise<boolean> {
 if (!response.body) return false;
 const reader = response.body.getReader(), decoder = new TextDecoder("utf-8", { fatal: true });
 const cancel = () => { void reader.cancel().catch(() => {}); }, timer = setTimeout(cancel, 250);
 signal.addEventListener("abort", cancel);
 let text = "", size = 0;
 try {
  for (;;) { const { value, done } = await reader.read(); if (done) break; size += value.byteLength; if (size > 4096) return false; text += decoder.decode(value, { stream: true }); }
  const raw: unknown = JSON.parse(text + decoder.decode());
  return object(object(raw).error).code === "provider_not_found";
 } catch { return false; }
 finally { clearTimeout(timer); signal.removeEventListener("abort", cancel); await reader.cancel().catch(() => {}); reader.releaseLock(); }
}
export async function getQuota(options: FetchSnapshotOptions, provider: string, revision: string, refresh = false, bindingRevision?: string): Promise<QuotaReport> {
 if (!SLUG.test(provider)) return fail();
 const response = await options.fetch(`${options.baseUrl}/api/v3/providers/${provider}/quota${refresh ? "/refresh" : ""}`, { method: refresh ? "POST" : "GET", headers: { authorization: `Bearer ${options.token}`, accept: "application/json" }, signal: options.signal });
 if (!response.ok) {
  if (response.status === 404) { if (await providerMissing(response, options.signal)) throw new QuotaProviderMissingError(); }
  else await discardBody(response);
  if ([401, 403].includes(response.status)) throw new AuthError(response.status);
  throw new HttpError(response.status);
 }
 if (!response.body) return fail();
 const reader = response.body.getReader(), decoder = new TextDecoder("utf-8", { fatal: true });
 const abort = () => { void reader.cancel().catch(() => {}); };
 options.signal.addEventListener("abort", abort);
 let bytes = 0, text = "";
 try {
  for (;;) { if (options.signal.aborted) throw new DOMException("Aborted", "AbortError"); const { value, done } = await reader.read().catch(() => { throw new Error("quota_network"); }); if (done) break; bytes += value.byteLength; if (bytes > 64 * 1024) return fail(); text += decoder.decode(value, { stream: true }); }
  if (options.signal.aborted) throw new DOMException("Aborted", "AbortError");
  return decodeQuota(JSON.parse(text + decoder.decode()), provider, revision, bindingRevision);
 } catch (error) { if (options.signal.aborted) throw new DOMException("Aborted", "AbortError"); if (error instanceof Error && error.message === "quota_network") throw error; return fail(); }
 finally { options.signal.removeEventListener("abort", abort); await reader.cancel().catch(() => {}); reader.releaseLock(); }
}
