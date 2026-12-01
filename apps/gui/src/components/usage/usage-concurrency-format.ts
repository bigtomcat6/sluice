// Display helpers for the concurrency view. The day boundary is the local
// midnight of the Usage page's selected timezone, then written as a canonical
// UTC instant for the read-only Core query.
import {
  usageInstantFromLocal,
  usageLocalInputInZone,
  usageOffsetOptions,
} from "../../control/usage-display";

export const USAGE_CONCURRENCY_BUCKET_MS = 30 * 60 * 1000;
const MINUTE_MS = 60 * 1000;
const HOUR_MS = 60 * 60 * 1000;
const DAY_MS = 24 * HOUR_MS;
const AXIS_INTERVALS = 12;

function localMidnight(localDay: string, timeZone: string): number | null {
  const localMidnight = `${localDay}T00:00`;
  const offsets = usageOffsetOptions(localMidnight, timeZone);
  let earliest: number | null = null;
  for (const option of offsets) {
    const instant = usageInstantFromLocal(localMidnight, option.value);
    const parsed = instant === null ? Number.NaN : Date.parse(instant);
    // A repeated midnight has two instants; the civil day starts at the first.
    if (Number.isFinite(parsed) && (earliest === null || parsed < earliest)) earliest = parsed;
  }
  return earliest;
}

// A DST jump can skip local midnight. Find the earliest instant whose local
// date is the requested day instead of falling back to a different UTC day.
function firstCivilInstant(localDay: string, timeZone: string): number | null {
  const nominal = Date.parse(`${localDay}T00:00:00.000Z`);
  if (!Number.isFinite(nominal)) return null;
  const localDate = (ms: number): string => usageLocalInputInZone(ms, timeZone).slice(0, 10);
  let low = nominal - 36 * HOUR_MS, high = nominal + 36 * HOUR_MS;
  if (localDate(low) >= localDay || localDate(high) < localDay) return null;
  while (low < high) {
    const middle = low + Math.floor((high - low) / 2);
    if (localDate(middle) >= localDay) high = middle;
    else low = middle + 1;
  }
  return localDate(low) === localDay ? low : null;
}

function civilDayStart(localDay: string, timeZone: string): number | null {
  return localMidnight(localDay, timeZone) ?? firstCivilInstant(localDay, timeZone);
}

function civilNextDay(localDay: string): string {
  const date = new Date(Date.parse(`${localDay}T00:00:00.000Z`));
  date.setUTCDate(date.getUTCDate() + 1);
  return date.toISOString().slice(0, 10);
}

export function usageConcurrencyDayStart(nowMS: number, timeZone: string): number {
  const localDay = usageLocalInputInZone(nowMS, timeZone).slice(0, 10);
  const start = civilDayStart(localDay, timeZone);
  if (start !== null) return start;
  // An unusable zone falls back to the same civil day in UTC rather than
  // shifting the window into the previous day.
  const fallback = Date.parse(`${localDay}T00:00:00.000Z`);
  return Number.isFinite(fallback) ? fallback : nowMS - (nowMS % DAY_MS);
}

// The next local midnight in the displayed timezone, not a fixed 24-hour
// offset: on DST days the civil day is 23 or 25 elapsed hours long. A skipped
// midnight resolves to the first instant of that next civil day.
export function usageConcurrencyNextDayStart(dayStartMS: number, timeZone: string): number {
  const localDay = usageLocalInputInZone(dayStartMS, timeZone).slice(0, 10);
  const next = civilDayStart(civilNextDay(localDay), timeZone);
  if (next !== null && next > dayStartMS) return next;
  const nominal = localMidnight(localDay, timeZone);
  return nominal !== null && nominal >= dayStartMS ? nominal + DAY_MS : dayStartMS + DAY_MS;
}

// A linear tok/s axis with bounded ticks. Ordinary rates keep the historical
// step sizes; extreme finite rates step by magnitude so tick allocation and
// the y geometry stay finite for the whole accepted float range.
export function usageConcurrencyAxis(base: number, headroom: number): { max: number; step: number } {
  const finite = Number.isFinite(base) && base > 0 ? base : 1;
  const scaled = finite * headroom;
  const value = Number.isFinite(scaled) && scaled > 0 ? scaled : Number.MAX_VALUE;
  let step = value > 1500 ? 500 : value > 600 ? 200 : value > 250 ? 100 : value > 100 ? 50 : value > 40 ? 20 : 10;
  if (value / step > AXIS_INTERVALS) {
    const target = value / AXIS_INTERVALS;
    const magnitude = 10 ** Math.floor(Math.log10(target));
    step = [1, 2, 5, 10].map(multiplier => multiplier * magnitude).find(candidate => candidate >= target) ?? magnitude;
  }
  const max = Math.ceil(value / step) * step;
  if (!Number.isFinite(max) || max < value) {
    // Rounding the ceiling can overflow at the top of the finite range; keep
    // the finite headroom and equally spaced ticks instead.
    return { max: value, step: value / AXIS_INTERVALS };
  }
  return { max, step };
}

// Resolve one local wall-clock hour of the civil day to its actual instant.
// Such an instant may not exist when a DST jump skips that hour.
export function usageConcurrencyLocalInstant(dayStartMS: number, hour: number, timeZone: string): number | null {
  const localDay = usageLocalInputInZone(dayStartMS, timeZone).slice(0, 10);
  const day = hour >= 24 ? civilNextDay(localDay) : localDay;
  const local = `${day}T${String(hour % 24).padStart(2, "0")}:00`;
  for (const option of usageOffsetOptions(local, timeZone)) {
    const instant = usageInstantFromLocal(local, option.value);
    const parsed = instant === null ? Number.NaN : Date.parse(instant);
    if (Number.isFinite(parsed)) return parsed;
  }
  return null;
}

export function usageConcurrencyDayStartWire(value: number): string {
  return new Date(value).toISOString();
}

export function usageConcurrencyTok(value: number | null | undefined): string {
  if (typeof value !== "number" || !Number.isFinite(value)) return "—";
  return String(Math.round(value));
}

export function usageConcurrencyDecimal(value: number | null | undefined, digits = 2): string {
  if (typeof value !== "number" || !Number.isFinite(value)) return "—";
  const fixed = value.toFixed(digits);
  return fixed.includes(".") ? fixed.replace(/0+$/, "").replace(/\.$/, "") : fixed;
}

export function usageConcurrencyDuration(value: number | null | undefined): string {
  if (typeof value !== "number" || !Number.isFinite(value)) return "—";
  const minutes = Math.max(0, value / MINUTE_MS);
  if (minutes < 59.95) return `${Math.round(minutes)} 分钟`;
  return `${(minutes / 60).toFixed(1)} 小时`;
}

export function usageConcurrencyLevelLabel(concurrency: number): string {
  return concurrency === 16 ? "16+" : String(concurrency);
}

export function usageConcurrencyLevelTitle(concurrency: number): string {
  return concurrency === 16 ? "16 条以上同时在跑" : `${concurrency} 条同时在跑`;
}
