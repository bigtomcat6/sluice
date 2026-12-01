import { commandCodeMonthlyEstimate } from "./control/quota-display";
import type { QuotaBalance, QuotaExhaustion, QuotaReport, QuotaWindow } from "./control/quota-client";

export function quotaWindowLabel(window: QuotaWindow) {
  const known: Record<string, string> = { rolling: "5 小时", weekly: "每周", monthly: "每月", daily: "每日", free: "免费", plan: "套餐", "monthly-vibe": "Vibe 月", "monthly-studio": "API 月" };
  if (known[window.id]) return known[window.id];
  const seconds = window.duration_seconds;
  if (seconds && seconds % 86400 === 0) return `${seconds / 86400} 天`;
  if (seconds && seconds % 3600 === 0) return `${seconds / 3600} 小时`;
  return window.id;
}
function quotaPercentage(value: number, positive = value > 0) {
  return { value, text: positive && value < 0.01 ? "<0.01%" : `${value}%` };
}
export function quotaRemaining(window: QuotaWindow): ReturnType<typeof quotaPercentage> | null {
  if (window.remaining_exact !== undefined && window.limit_exact !== undefined) {
    const left = BigInt(window.remaining_exact), limit = BigInt(window.limit_exact);
    if (limit <= 0n || left > limit) return null;
    return quotaPercentage(Number(left * 10000n / limit) / 100, left > 0n);
  }
  if (window.used_percent !== null) return quotaPercentage(Math.round((100 - window.used_percent) * 100) / 100, window.used_percent < 100);
  if (window.remaining !== null && window.limit !== null && window.limit > 0 && window.remaining <= window.limit) return quotaPercentage(Math.round(window.remaining / window.limit * 10000) / 100, window.remaining > 0);
  return null;
}
// A manual local cap's raw remainder decides whether it has usable headroom;
// its display percentage may round a tiny positive amount to 0%.
export const localQuotaPositive = (window: QuotaWindow) => window.limit_source === "local" && window.remaining !== null && window.remaining > 0;
// A Core exhaustion projection is current only until its known reset passes.
// A null reset is unknown, not expired. AMD never substitutes its window
// numbers for this projection: a retained report must not keep a badge or
// priority after the allowance refills.
export function activeQuotaExhaustion(report: QuotaReport, now = Date.now()): QuotaExhaustion | null {
  const exhaustion = report.exhaustion;
  if (!exhaustion || exhaustion.resets_at === null) return exhaustion;
  const reset = Date.parse(exhaustion.resets_at);
  return Number.isNaN(reset) || reset > now ? exhaustion : null;
}
// A free percentage needs its bucket name only when another percentage competes
// with it; a cash-only pack or an unknown window does not.
export function freePercentNeedsName(windows: readonly QuotaWindow[]) {
  return windows.some(window => window.id === "free" && quotaRemaining(window) !== null)
    && windows.some(window => window.id !== "free" && quotaRemaining(window) !== null);
}

// Mistral's hard stop is the Core's exhaustion projection, never a rounded
// remaining percentage: 0.001 EUR left is still positive. The projection also
// stops applying once the window's reset has passed, even on a stale report.
// An informational allowance is display-only: the key never consumes it, so it
// can neither exhaust the provider nor trigger a badge.
export interface MistralQuotaState { reached: boolean; hardStop: boolean; resetPassed: boolean }
export function mistralQuotaState(window: QuotaWindow, report: QuotaReport, now = Date.now()): MistralQuotaState {
  if (window.informational === true) return { reached: false, hardStop: false, resetPassed: false };
  const resetsAt = window.resets_at ?? report.exhaustion?.resets_at ?? null;
  const resetTime = resetsAt === null ? NaN : Date.parse(resetsAt);
  const resetPassed = !Number.isNaN(resetTime) && resetTime <= now;
  const exhausted = !resetPassed && (report.exhaustion?.windows.includes(window.id) ?? false);
  // Raw remaining share, not the display-rounded percentage. A tiny known
  // remainder is > 0 and must not read as an exhausted window.
  const remainingPercent = window.used_percent !== null
    ? Math.max(0, 100 - window.used_percent)
    : window.remaining !== null && window.limit !== null && window.limit > 0
      ? window.remaining / window.limit * 100
      : null;
  const rawReached = window.limited === true
    || remainingPercent !== null && remainingPercent <= 0
    || window.remaining !== null && window.remaining <= 0;
  return { reached: !resetPassed && (exhausted || rawReached), hardStop: exhausted && window.payg_enabled === false, resetPassed };
}

type MonthlyEstimate = NonNullable<ReturnType<typeof commandCodeMonthlyEstimate>>;
export function monthlyEstimateRemaining(estimate: MonthlyEstimate | null) {
  if (!estimate || estimate.usedPercent === null) return null;
  return quotaPercentage(Math.round((100 - estimate.usedPercent) * 100) / 100, estimate.remaining !== null && estimate.remaining > 0);
}

export const balanceAmount = (balance: QuotaBalance) => balance.exact_decimal ?? balance.remaining;
const resetAt = (window: QuotaWindow) => { const at = window.resets_at === null ? NaN : Date.parse(window.resets_at); return Number.isNaN(at) ? Infinity : at; };
const windowLeft = (window: QuotaWindow) => window.limited === true ? 0 : quotaRemaining(window)?.value ?? null;
export type TightestQuota = { kind: "window"; window: QuotaWindow; left: number } | { kind: "estimate"; estimate: MonthlyEstimate; left: number; text: string } | { kind: "balance"; balance: QuotaBalance };
// Every window competes, not just the three the provider summary lists, and so does CommandCode's estimated month.
export function tightestQuota(report: QuotaReport | null | undefined): TightestQuota | null {
  if (!report) return null;
  let best: { window: QuotaWindow; left: number } | null = null;
  for (const window of report.windows) {
    if (window.informational === true) continue;
    const left = windowLeft(window);
    if (left === null) continue;
    if (!best || left < best.left || left === best.left && (resetAt(window) < resetAt(best.window) || resetAt(window) === resetAt(best.window) && window.id < best.window.id)) best = { window, left };
  }
  const estimate = commandCodeMonthlyEstimate(report), monthly = monthlyEstimateRemaining(estimate);
  // A reported window wins a tie: an estimate only leads when it is strictly tighter.
  if (estimate && monthly && (!best || monthly.value < best.left)) return { kind: "estimate", estimate, left: monthly.value, text: monthly.text };
  if (best) return { kind: "window", ...best };
  const balance = report.balances.find(b => balanceAmount(b) !== null && balanceAmount(b) !== undefined);
  return balance ? { kind: "balance", balance } : null;
}

export interface QuotaDisplay { text: string; tone: "normal" | "warning" | "danger"; fill: number | null; stale: boolean; title: string }
type QuotaPeriod = "rolling" | "weekly" | "monthly";
// OpenDesign may suffix a duplicate known-duration window with its policy hash.
function quotaPeriod(window: QuotaWindow): QuotaPeriod | null {
  const id = window.id.split("-")[0];
  if (id === "rolling" || id === "weekly" || id === "monthly") return id;
  if (window.duration_seconds === 18000) return "rolling";
  if (window.duration_seconds === 604800) return "weekly";
  return null;
}
function quotaBadge(tight: Extract<TightestQuota, { kind: "window" | "estimate" }>) {
  if (tight.kind === "estimate") return `月约${tight.text}`;
  const percent = quotaRemaining(tight.window)?.text ?? `${tight.left}%`, period = quotaPeriod(tight.window);
  return period === "weekly" ? `周${percent}` : period === "monthly" ? `月${percent}` : period === "rolling" ? percent : `剩 ${percent}`;
}
const resetText = (window: QuotaWindow) => {
  if (window.resets_at === null) return "";
  const at = new Date(window.resets_at);
  return Number.isNaN(at.getTime()) ? "" : `，${at.toLocaleString()} 重置`;
};
const displayNumber = (value: number) => value.toLocaleString(undefined, { maximumFractionDigits: 4 });
// Zro's monetary buckets are units the Core already resolved to USD; an
// unknown amount stays unknown, a true zero stays zero, and a positive amount
// below the printed precision stays visibly nonzero.
export const usdAmount = (value: number | null | undefined) => {
  if (value === null || value === undefined) return "未知";
  if (value > 0 && displayNumber(value) === displayNumber(0)) return `<${displayNumber(0.0001)} USD`;
  return `${displayNumber(value)} USD`;
};
// AMD Radeon reports points, not a currency. Keep the exact unit in the value
// and mark a tiny positive amount so it never renders as an invented zero.
export const ptsAmount = (value: number | null | undefined) => {
  if (value === null || value === undefined) return "未知";
  if (value > 0 && displayNumber(value) === displayNumber(0)) return `<${displayNumber(0.0001)} pts`;
  return `${displayNumber(value)} pts`;
};
// Mistral bills a month in the currency billing names. An absent or unknown
// code stays unitless rather than being reported as USD; a tiny positive amount
// is marked so it never reads as zero. Zero and unknown remain distinct.
export const currencyAmount = (value: number | null | undefined, currency?: string) => {
  const unit = currency ? ` ${currency}` : "";
  if (value === null || value === undefined) return "未知";
  if (value > 0 && displayNumber(value) === displayNumber(0)) return `<${displayNumber(0.0001)}${unit}`;
  return `${displayNumber(value)}${unit}`;
};
export const currencyNote = (currency?: string) => currency ? "" : "（币种未标明）";
// PAYG true means the reported budget can be exceeded and billing continues;
// false is the only state that stops at the reported budget. An absent marker
// stays unknown and never becomes either claim.
export const paygLabel = (window: QuotaWindow) => window.payg_enabled === true
  ? "已启用（超出预算后继续按量计费）"
  : window.payg_enabled === false
    ? "未启用（额度用尽后停止）"
    : "未知（服务端未标明额度用尽后是否继续计费）";
const zroBalanceText = (balance: QuotaBalance) => {
  const value = balanceAmount(balance);
  return typeof value === "number" ? usdAmount(value) : "未知";
};
function zroWindowLine(window: QuotaWindow, tight: Exclude<TightestQuota, { kind: "estimate" }>) {
  const mark = tight.kind === "window" && tight.window === window ? "（最接近用完）" : "", limited = window.limited === true ? "（已达上限）" : "";
  if (window.id === "free") {
    const left = quotaRemaining(window)?.text;
    return `免费额度：${left === undefined ? "剩余未知" : `剩余 ${left}`}${limited}${resetText(window)}${mark}`;
  }
  const used = window.used === null ? "已用未知" : `已用 ${usdAmount(window.used)}`,
    limit = window.limit === null ? "上限未知" : `上限 ${usdAmount(window.limit)}`,
    left = window.remaining === null ? "剩余未知" : `剩余 ${usdAmount(window.remaining)}`;
  return `套餐额度：${used} / ${limit} · ${left}${limited}${resetText(window)}${mark}`;
}
// Zro's free percentage, paid plan allowance and usage pack are separate
// account buckets. The compact badge shows the tightest usable percentage,
// names the free bucket only while another percentage competes, and never turns
// one empty bucket into an "account exhausted" claim.
function zroQuotaDisplay(report: QuotaReport, tight: Exclude<TightestQuota, { kind: "estimate" }>): QuotaDisplay {
  const lines = ["额度", ...report.windows.map(window => zroWindowLine(window, tight)), ...report.balances.map(balance => `用量包：${zroBalanceText(balance)}`)];
  if (report.status === "partial") lines.push("部分额度暂不可用");
  if (report.status === "stale") lines.push("数据已过时");
  const title = lines.join("\n"), stale = report.status === "stale";
  if (tight.kind === "balance") { const amount = balanceAmount(tight.balance); return { text: typeof amount === "number" ? `用量包 ${usdAmount(amount)}` : "用量包未知", tone: "normal", fill: null, stale, title }; }
  const left = quotaRemaining(tight.window), percent = left?.value ?? null, free = tight.window.id === "free";
  const named = free && freePercentNeedsName(report.windows);
  const text = free
    ? left ? `${named ? "免费 " : ""}${left.text}` : tight.window.limited === true ? "免费已达上限" : "免费额度未知"
    : left ? left.text : tight.window.remaining !== null ? `套餐 ${usdAmount(tight.window.remaining)}` : tight.window.limited === true ? "套餐已达上限" : "套餐额度未知";
  return { text, tone: percent !== null && percent <= 10 ? "warning" : "normal", fill: percent, stale, title };
}
// AMD Radeon has one daily points bucket. A known cap keeps the share for the
// bar but the text stays in pts; a zero or unknown cap never becomes an
// exhausted/percentage claim, only the reported spend. A manual local cap uses
// the same share as the bar with a concise local label so red 0 is not read as
// vendor enforcement; the full tooltip names the dormant manual setting.
function amdQuotaDisplay(report: QuotaReport): QuotaDisplay | null {
  const window = report.windows[0];
  if (!window) return null;
  const local = window.limit_source === "local";
  const knownCap = window.limit !== null && window.limit > 0 && window.remaining !== null;
  const left = knownCap ? quotaRemaining(window) : null;
  const lines = ["额度", `每日额度${local ? "（本地上限）" : ""}：${knownCap ? `剩余 ${ptsAmount(window.remaining)}` : `已用 ${ptsAmount(window.used)}`}${resetText(window)}`];
  if (local) lines.push("本地上限仅用于本机显示；不改变路由、请求上限或 AMD 返回的用量");
  if (report.status === "partial") lines.push("部分额度暂不可用");
  if (report.status === "stale") lines.push("数据已过时");
  const amount = knownCap ? `剩 ${ptsAmount(window.remaining)}` : `已用 ${ptsAmount(window.used)}`;
  return { text: local && left ? `本地 ${left.text}` : amount,
    tone: left === null ? "normal" : left.value <= 0 ? "danger" : left.value <= 10 ? "warning" : "normal",
    fill: left?.value ?? null, stale: report.status === "stale", title: lines.join("\n") };
}
// Mistral reports one organization budget month: Vibe for a chat key, Studio for
// an API key. The native amount, percent and reset all come from the report; an
// absent currency is never relabeled USD. The Core only projects a hard stop
// when PAYG is explicitly false, so true and unknown remain a warning at 0% and
// the title names what is actually known about continued billing.
function mistralWindowLine(window: QuotaWindow, left: ReturnType<typeof quotaRemaining>, state: MistralQuotaState) {
  const currency = window.currency;
  const end = state.hardStop ? " · 已达套餐额度"
    : state.reached && window.payg_enabled === true ? " · 已达套餐额度，继续按量付费"
      : state.reached && window.payg_enabled === undefined ? " · 已达套餐额度，按量付费未知"
        : "";
  const shown = left ? `剩余 ${left.text}` : window.remaining !== null ? `剩余 ${currencyAmount(window.remaining, currency)}` : "剩余未知";
  const usedLimit = [
    window.used === null ? "" : `已用 ${currencyAmount(window.used, currency)}`,
    window.limit === null ? "" : `上限 ${currencyAmount(window.limit, currency)}`,
  ].filter(Boolean).join(" / ");
  const amounts = [usedLimit, window.remaining === null ? "" : `剩余 ${currencyAmount(window.remaining, currency)}`].filter(Boolean).join(" · ");
  const heading = left ? shown : amounts || "剩余未知";
  const extras = left && amounts ? ` · ${amounts}` : "";
  const fullLabel = window.id === "monthly-studio" ? "API 月度额度" : "Vibe 月度额度";
  return `${fullLabel}：${heading}${extras}${currencyNote(currency)}${resetText(window)}${end}`;
}
function mistralQuotaDisplay(report: QuotaReport): QuotaDisplay | null {
  const window = report.windows.find(item => item.informational !== true) ?? report.windows[0];
  if (!window) return null;
  const left = quotaRemaining(window), state = mistralQuotaState(window, report), label = window.id === "monthly-studio" ? "API" : "Vibe";
  const lines = ["额度", mistralWindowLine(window, left, state), `按量付费：${paygLabel(window)}`];
  if (report.status === "partial") lines.push("部分额度暂不可用");
  if (report.status === "stale") lines.push("数据已过时");
  const title = lines.join("\n"), stale = report.status === "stale";
  if (state.hardStop) return { text: `${label} 已用完`, tone: "danger", fill: 0, stale, title };
  if (state.reached && window.payg_enabled === true) return { text: `${label} ${left?.text ?? "0%"}（按量付费继续）`, tone: "warning", fill: left?.value ?? 0, stale, title };
  if (left) return { text: `${label} ${left.text}`, tone: left.value <= 10 ? "warning" : "normal", fill: left.value, stale, title };
  if (window.remaining !== null) return { text: `${label} 剩 ${currencyAmount(window.remaining, window.currency)}`, tone: "normal", fill: null, stale, title };
  if (window.used !== null) return { text: `${label} 已用 ${currencyAmount(window.used, window.currency)}`, tone: "normal", fill: null, stale, title };
  return { text: `${label} 额度未知`, tone: "normal", fill: null, stale, title };
}

// B3: quota priority ordering. This only ranks rows for presentation; the
// displayed numbers stay exactly as reported.
export type QuotaTier = 1 | 2 | 3 | 4 | 5;
export interface QuotaRank {
  tier: QuotaTier;
  score: number;
  recoverAt: number | null;
  settled: boolean;
}
export interface QuotaRankInput {
  hasListQuota: boolean;
  connected: boolean;
  report: QuotaReport | null | undefined;
  loading?: boolean;
  failed?: boolean;
  // frozenUntil is the Core's confirmed runtime quota freeze horizon for this
  // provider row. It is authoritative account state even when no quota report
  // exists (an explicit error without a reader) and overrides the report's
  // numeric ordering without changing any displayed percentage.
  frozenUntil?: string | null;
}
// Only the last hour before a reset is projected onto the score. A bucket that
// resets soon is worth more than its reported remainder without changing what
// the row displays.
const RANK_PROJECT_MS = 60 * 60 * 1000;
const rankInstant = (value: string | null | undefined) => {
  if (value === null || value === undefined) return null;
  const at = Date.parse(value);
  return Number.isNaN(at) ? null : at;
};
function rankRemaining(percent: number, resetsAt: string | null, now: number, stale: boolean) {
  const reset = rankInstant(resetsAt);
  // A stale answer from before its reset describes a bucket that has already
  // rolled over; only ordering treats it as full.
  if (stale && reset !== null && reset <= now) return 100;
  if (reset === null) return percent;
  const left = Math.max(0, reset - now);
  return left < RANK_PROJECT_MS ? percent + (100 - percent) * (1 - left / RANK_PROJECT_MS) : percent;
}
// balanceAmount keeps exact_decimal as a string. Compare its sign without
// turning a large exact value into a rounded float.
function rankBalanceSign(balance: QuotaBalance): -1 | 0 | 1 | null {
  const amount = balanceAmount(balance);
  if (typeof amount === "number") return amount === 0 ? 0 : amount > 0 ? 1 : -1;
  if (typeof amount !== "string") return null;
  const negative = amount.startsWith("-"), magnitude = negative ? amount.slice(1) : amount;
  if (/^0+(?:\.0+)?$/.test(magnitude)) return 0;
  return negative ? -1 : 1;
}
// A vendor limit or a known zero remainder exhausts the window even when it
// has no usable denominator for a percentage. A manual AMD display cap is
// local-only: it can redden its row, but never shrink the account's usable
// allowance or claim vendor exhaustion; the Core's projection is the only
// source for that.
const rankExhaustedWindow = (window: QuotaWindow) => window.limit_source !== "local"
  && (window.limited === true
    || quotaRemaining(window)?.value === 0
    || window.remaining === 0
    || (window.remaining_exact !== undefined && /^0+$/.test(window.remaining_exact)));
// The Core's exhaustion reset is authoritative; otherwise the nearest zeroed
// window names when that bucket comes back. An unknown reset stays last.
function rankRecoverAt(exhaustionReset: string | null | undefined, exhaustedWindows: QuotaWindow[]) {
  const exhaustion = rankInstant(exhaustionReset);
  if (exhaustion !== null) return exhaustion;
  const resets = exhaustedWindows.map(window => rankInstant(window.resets_at))
    .filter((at): at is number => at !== null);
  return resets.length ? Math.min(...resets) : null;
}

export function quotaRank(input: QuotaRankInput, now: number): QuotaRank {
  const report = input.report;
  // A Core freeze is a confirmed runtime fact about the account, independent of
  // the 60-second quota read. It stays authoritative when the row has no reader
  // or no report, so the provider badge and group counts can never claim usable
  // quota while dispatch blocks that account. The Core omits the field as soon
  // as a recovery probe succeeds; a passed horizon alone is not recovery.
  if (!input.connected) return { tier: 4, score: 0, recoverAt: null, settled: true };
  const frozen = rankInstant(input.frozenUntil);
  if (frozen !== null) return { tier: 5, score: 0, recoverAt: frozen, settled: true };
  // A provider outside the passive list set never reads quota; an unsupported
  // answer is the same known "no quota to compare" state.
  if (!input.hasListQuota || report?.status === "unsupported") return { tier: 3, score: 0, recoverAt: null, settled: true };
  // A failed read keeps any last answer visible but cannot decide its current
  // state. No read is pending, so the row settles.
  if (input.failed) return { tier: 4, score: 0, recoverAt: null, settled: true };
  if (!report) return { tier: 4, score: 0, recoverAt: null, settled: false };
  // Core's serialized wait is not an account answer. A queued report or a read
  // with no rows stays unsettled; a retained prior projection settles normally.
  const hasData = report.windows.length > 0 || report.balances.length > 0;
  const settled = hasData || !(report.error_code === "queued" || input.loading);
  if (report.error_code === "queued" && !hasData) return { tier: 4, score: 0, recoverAt: null, settled: false };
  if (report.status === "auth_required" || report.status === "unavailable") return { tier: 4, score: 0, recoverAt: null, settled };

  const values: { value: number; resetsAt: string | null }[] = [];
  for (const window of report.windows) {
    // A display-only allowance never competes for the tightest budget or
    // projects an exhaustion tier for this key.
    if (window.informational === true) continue;
    const remaining = quotaRemaining(window);
    if (window.limit_source === "local") {
      // A manual AMD display cap can order a row while it still has local
      // headroom, but its zero cannot claim vendor exhaustion or usable vendor
      // quota. The raw remainder decides headroom; the rounded percentage only
      // contributes the score. Only the Core's active projection marks it
      // exhausted.
      if (localQuotaPositive(window)) values.push({ value: remaining?.value ?? 0, resetsAt: window.resets_at });
      continue;
    }
    if (remaining) values.push({ value: remaining.value, resetsAt: window.resets_at });
  }
  const estimate = commandCodeMonthlyEstimate(report), monthly = monthlyEstimateRemaining(estimate);
  if (monthly) values.push({ value: monthly.value, resetsAt: estimate ? estimate.periodEnd : null });
  const stale = report.status === "stale";
  const score = values.length ? Math.min(...values.map(value => rankRemaining(value.value, value.resetsAt, now, stale))) : 0;
  // A Mistral budget at zero is not necessarily a hard stop: match the row's
  // badge and require the active, explicitly PAYG-disabled Core projection.
  const mistral = report.vendor === "mistral", amd = report.vendor === "amd-radeon-cloud";
  // AMD's window numbers can be a local display cap or a retained pre-reset
  // observation, so only the active Core projection may claim exhaustion. Other
  // vendors keep their existing window fallback.
  const exhaustedWindows = amd ? [] : report.windows.filter(window => window.informational !== true && (mistral ? mistralQuotaState(window, report, now).hardStop : rankExhaustedWindow(window)));
  const exhaustion = amd ? activeQuotaExhaustion(report, now) : !mistral || exhaustedWindows.length ? report.exhaustion : null;
  // The provisional monthly estimate is display-only: it never claims an
  // exhausted tier by itself. The confirmed runtime freeze and the report's
  // own exhaustion projection are the only account-exhaustion evidence, so a
  // monthly balance at zero under the provisional denominator cannot turn a
  // generic 429 into an exhausted badge.
  if (exhaustion != null || report.status === "no_subscription" || exhaustedWindows.length) {
    return { tier: 5, score, recoverAt: rankRecoverAt(exhaustion?.resets_at, exhaustedWindows), settled };
  }
  if (values.length) return { tier: 1, score, recoverAt: null, settled };

  // A positive balance is only compared by presence; the configured order
  // breaks ties and amounts are not ranked.
  const signs = report.balances.map(rankBalanceSign);
  if (signs.some(sign => sign === 1)) return { tier: 2, score: 0, recoverAt: null, settled };
  if (signs.length > 0 && signs.every(sign => sign === 0)) return { tier: 5, score: 0, recoverAt: null, settled };
  return { tier: 3, score: 0, recoverAt: null, settled };
}

// A stable comparator for callers that do not carry the configured index:
// equal ranks return 0, so the caller's original order is preserved.
export function compareQuotaRank(left: QuotaRank, right: QuotaRank): number {
  if (left.tier !== right.tier) return left.tier - right.tier;
  if (left.tier === 1) return right.score - left.score;
  if (left.tier === 5) {
    if (left.recoverAt === right.recoverAt) return 0;
    if (left.recoverAt === null) return 1;
    if (right.recoverAt === null) return -1;
    return left.recoverAt - right.recoverAt;
  }
  return 0;
}

export function quotaDisplay(report: QuotaReport | null | undefined): QuotaDisplay | null {
  if (report && report.vendor === "mistral") return mistralQuotaDisplay(report);
  if (report && report.vendor === "amd-radeon-cloud") return amdQuotaDisplay(report);
  const tight = tightestQuota(report);
  if (!report || !tight) return null;
  if (report.vendor === "zro" && tight.kind !== "estimate") return zroQuotaDisplay(report, tight);
  const estimate = commandCodeMonthlyEstimate(report), monthly = monthlyEstimateRemaining(estimate);
  const monthlyLines = estimate ? [`每月（估算）：${estimate.remaining === null ? "剩余未知" : `剩余 ${estimate.remaining} credits`}${monthly ? `（约 ${monthly.text}）` : ""}${tight.kind === "estimate" ? "（最接近用完）" : ""}`] : [];
  const lines = ["额度", ...report.windows.map(window => {
    const left = window.limited === true ? "已用完" : quotaRemaining(window)?.text;
    const mark = tight.kind === "window" && tight.window === window ? "（最接近用完）" : "";
    return `${quotaWindowLabel(window)}：${left === undefined ? "剩余未知" : left === "已用完" ? left : `剩余 ${left}`}${resetText(window)}${mark}`;
  }), ...monthlyLines, ...report.balances.filter(balance => !estimate || balance.id !== "monthly").map(balance => `${balance.unit === "USD" ? "钱包" : "余额"}：${balanceAmount(balance) ?? "未知"} ${balance.unit}`)];
  if (report.status === "partial") lines.push("部分额度暂不可用");
  if (report.status === "stale") lines.push("数据已过时");
  const title = lines.join("\n"), stale = report.status === "stale";
  if (tight.kind === "balance") return { text: `余 ${balanceAmount(tight.balance)}`, tone: "normal", fill: null, stale, title };
  if (tight.left <= 0) return { text: "已用完", tone: "danger", fill: 0, stale, title };
  const shown = quotaBadge(tight);
  return { text: shown, tone: tight.left <= 10 ? "warning" : "normal", fill: tight.left, stale, title };
}
