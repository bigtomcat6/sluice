import { sanitize } from "../../control/display";
import type { QuotaExpiringPeriod, QuotaExpiringWindow } from "../../control/quota-expiring-types";

const PERIOD_LABELS: Record<QuotaExpiringPeriod, string> = {
  short: "5 小时",
  day: "天",
  week: "周",
  month: "月",
  unknown: "未知",
};
const WEEKDAYS = ["日", "一", "二", "三", "四", "五", "六"];
const HOUR_MS = 60 * 60 * 1000;

export function quotaExpiringPeriodLabel(period: QuotaExpiringPeriod): string {
  return PERIOD_LABELS[period];
}

export function quotaExpiringRemainingPercent(item: QuotaExpiringWindow): number {
  return Math.max(0, Math.min(100, Math.round(100 - item.used_percent)));
}

export function quotaExpiringValueText(value: number | null): string {
  if (value === null) return "—";
  return `$${new Intl.NumberFormat("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 }).format(value)}`;
}

// Reset text follows the approved sketch: same local day, next seven days, then
// a calendar date. The remaining-hours tag is only meaningful for today.
export function quotaExpiringResetText(item: QuotaExpiringWindow, now: number): string {
  const reset = new Date(item.resets_at);
  if (Number.isNaN(reset.getTime())) return "";
  const today = new Date(now);
  const clock = `${String(reset.getHours()).padStart(2, "0")}:${String(reset.getMinutes()).padStart(2, "0")}`;
  if (reset.getFullYear() === today.getFullYear() && reset.getMonth() === today.getMonth() && reset.getDate() === today.getDate()) {
    const hours = Math.max(1, Math.ceil((reset.getTime() - now) / HOUR_MS));
    return `今天 ${clock} · ${hours} 小时`;
  }
  const endOfToday = new Date(today.getFullYear(), today.getMonth(), today.getDate() + 1).getTime();
  if (reset.getTime() < endOfToday + 6 * 24 * HOUR_MS) {
    return `周${WEEKDAYS[reset.getDay()]} ${clock}`;
  }
  return `${String(reset.getMonth() + 1).padStart(2, "0")}/${String(reset.getDate()).padStart(2, "0")} ${clock}`;
}

// Core already sorts, but the component guarantees its own visible ordering by
// reset deadline so an additive server change cannot reorder the table.
export function quotaExpiringRows(items: readonly QuotaExpiringWindow[]): QuotaExpiringWindow[] {
  return [...items].sort((left, right) => {
    const l = Date.parse(left.resets_at), r = Date.parse(right.resets_at);
    if (l !== r) return l - r;
    if (left.provider !== right.provider) return left.provider < right.provider ? -1 : 1;
    return left.window_id < right.window_id ? -1 : left.window_id > right.window_id ? 1 : 0;
  });
}

export function quotaExpiringProviderText(item: QuotaExpiringWindow): string {
  return sanitize(item.provider_name || item.provider);
}
