// Provider-list reset wording. The list shows one line per quota window, so the
// time cell has to stay short: a clock and countdown inside a day, floored day
// and hour words for the first week, then a calendar date. All reading uses the
// machine's local timezone. Inputs and expectations are built in local time in
// the tests, so the suite stays timezone-independent.
export type QuotaResetVerb = "重置" | "恢复" | "续费" | "到期" | "本期结束";
export type QuotaResetTone = "normal" | "muted" | "warning";

export interface QuotaResetDisplay {
  /** Plain full text, also used by assistive technology and tests. */
  text: string;
  /** Leading part rendered with emphasis (the clock, or clock with 明天). */
  strong: string;
  /** Remainder after `strong`; always `text.slice(strong.length)`. */
  rest: string;
  tone: QuotaResetTone;
  /** True once the reset instant has passed. */
  expired: boolean;
  /** Hover text: the full local timestamp or the "not started" hint. */
  title?: string;
}

const MINUTE_MS = 60_000;
const HOUR_MS = 3_600_000;
const DAY_MS = 86_400_000;
const WEEK_MS = 7 * DAY_MS;
const pad = (value: number) => String(value).padStart(2, "0");

// The detail dialog's resetTime format, kept identical here so a hover and the
// dialog never disagree. A missing or malformed instant has no timestamp.
export function resetTimestamp(value: string | null | undefined): string {
  if (!value) return "";
  const at = new Date(value);
  return Number.isNaN(at.getTime()) ? "" : at.toLocaleString(undefined, {
    year: "numeric", month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23",
  });
}

function display(text: string, tone: QuotaResetTone, expired: boolean, strong = "", title?: string): QuotaResetDisplay {
  return { text, strong, rest: text.slice(strong.length), tone, expired, ...(title ? { title } : {}) };
}

// The countdown subtracts minute-truncated instants so the printed clock and the
// countdown cannot disagree. A reset later in the current minute reads
// "不到1分钟"; once the instant has passed, the next clock tick shows the
// passed wording while the 60-second quota poll catches up.
function countdown(minutes: number) {
  if (minutes < 1) return "不到1分钟";
  if (minutes < 60) return `${minutes}分钟`;
  const hours = Math.floor(minutes / 60), rest = minutes % 60;
  return rest === 0 ? `${hours}小时` : `${hours}小时${rest}分`;
}

// A subscription row names the period instead of saying "重置": 续费, 到期 or
// 本期结束, and its passed wording is 本期已结束.
function subscriptionVerb(verb: QuotaResetVerb) {
  return verb === "续费" || verb === "到期" || verb === "本期结束";
}

export function quotaResetDisplay(resetsAt: string | null, now: number, verb: QuotaResetVerb = "重置", used = false): QuotaResetDisplay {
  if (resetsAt === null) {
    return used
      ? display("重置时间未知", "muted", false)
      : display("未开始", "muted", false, "", "第一次使用后开始计时");
  }
  const reset = Date.parse(resetsAt);
  if (Number.isNaN(reset)) return display("重置时间未知", "muted", false);
  const resetMinute = Math.floor(reset / MINUTE_MS), nowMinute = Math.floor(now / MINUTE_MS);
  const elapsed = reset - now, minutes = resetMinute - nowMinute, title = resetTimestamp(resetsAt) || undefined;
  // A reset that has actually passed is waiting for the next poll even when the
  // printed minute is still the current one; a reset later in this minute keeps
  // the less-than-a-minute countdown.
  if (elapsed <= 0) {
    return display(subscriptionVerb(verb) ? "本期已结束 · 等待刷新" : "已重置 · 等待刷新", "muted", true, "", title);
  }
  const tone: QuotaResetTone = verb === "到期" ? "warning" : "normal";
  // The format cutoffs and the floored long spans use the real elapsed time; a
  // truncated minute difference could cross a day or week boundary a few seconds
  // early. Only the sub-day countdown truncates both endpoints to whole minutes.
  if (elapsed < DAY_MS) {
    const resetAt = new Date(resetMinute * MINUTE_MS), nowAt = new Date(nowMinute * MINUTE_MS);
    const tomorrow = resetAt.getFullYear() !== nowAt.getFullYear() || resetAt.getMonth() !== nowAt.getMonth() || resetAt.getDate() !== nowAt.getDate();
    const strong = `${tomorrow ? "明天 " : ""}${pad(resetAt.getHours())}:${pad(resetAt.getMinutes())}`;
    const named = verb === "重置" ? "" : ` ${verb}`;
    return display(`${strong}${named} · ${countdown(minutes)}`, tone, false, strong, title);
  }
  const days = Math.floor(elapsed / DAY_MS);
  if (elapsed < WEEK_MS) {
    const hours = Math.floor(elapsed % DAY_MS / HOUR_MS);
    return display(hours === 0 ? `${days} 天后${verb}` : `${days} 天 ${hours} 小时后${verb}`, tone, false, "", title);
  }
  const resetAt = new Date(resetMinute * MINUTE_MS);
  return display(`${resetAt.getMonth() + 1}/${resetAt.getDate()} ${verb} · ${days} 天`, tone, false, "", title);
}

// The CommandCode monthly estimate is derived from the same plan reset as the
// subscription row, so it must not repeat the date. A passed reset keeps the
// ordinary passed wording so the row and the 60-second poll agree.
export function quotaMonthlyResetDisplay(periodEnd: string | null, autoRenew: boolean | undefined, now: number): QuotaResetDisplay {
  if (periodEnd === null) return display("重置时间未知", "muted", false);
  const reset = Date.parse(periodEnd);
  if (Number.isNaN(reset)) return display("重置时间未知", "muted", false);
  const title = resetTimestamp(periodEnd) || undefined;
  if (reset <= now) {
    return display("已重置 · 等待刷新", "muted", true, "", title);
  }
  return display(autoRenew === false ? "随订阅到期" : "随订阅重置", autoRenew === false ? "warning" : "normal", false, "", title);
}
