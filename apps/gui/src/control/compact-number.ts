// Compact quantities for the live routing page: lower-case k, then M, B and T
// from 1000 upward. A scaled value always keeps two decimals; anything below
// the boundary keeps the caller's existing formatting (rounded counts,
// one-decimal seconds, locale amounts, ...). Non-finite input is not treated as
// a quantity and is returned through the caller's formatter.
const UNITS = [
  { suffix: "k", divisor: 1e3 },
  { suffix: "M", divisor: 1e6 },
  { suffix: "B", divisor: 1e9 },
  { suffix: "T", divisor: 1e12 },
] as const;

const plain = (value: number) => String(Math.round(value));
const shownValue = (text: string) => Number(text.replace(/,/g, ""));

export function compactNumber(value: number, below1000: (value: number) => string = plain): string {
  if (!Number.isFinite(value)) return below1000(value);
  const shown = below1000(value);
  // A count whose existing rendering already reads 1000 or more must not stay
  // non-compact at the exact boundary (999.6 -> "1000" becomes "1.00k"), so the
  // check uses the displayed value as well as the raw one.
  if (Math.abs(value) < 1e3 && !(Math.abs(shownValue(shown)) >= 1e3)) return shown;
  let unit = 0;
  for (let index = UNITS.length - 1; index > 0; index--) {
    if (Math.abs(value) >= UNITS[index]!.divisor) { unit = index; break; }
  }
  let text = (value / UNITS[unit]!.divisor).toFixed(2);
  // Rounding can reach the next thousand (999,999 -> 1000.00k); promote it so a
  // compact label never carries a four-digit mantissa.
  while (unit < UNITS.length - 1 && Math.abs(Number(text)) >= 1e3) {
    unit += 1;
    text = (value / UNITS[unit]!.divisor).toFixed(2);
  }
  return `${text}${UNITS[unit]!.suffix}`;
}

export const compactCount = (value: number | null | undefined, missing = "未知"): string =>
  value === null || value === undefined ? missing : compactNumber(value);

// Exact non-negative integer strings stay exact beyond the safe-integer range;
// otherwise they are ordinary compact counts.
export function compactIntegerString(raw: string): string {
  const value = Number(raw);
  return Number.isSafeInteger(value) ? compactNumber(value) : raw;
}

// Exact decimal strings (allocation loads) keep their recorded spelling below
// the boundary and compact only when scaled.
export function compactDecimalString(raw: string): string {
  const value = Number(raw);
  return Number.isFinite(value) ? compactNumber(value, () => raw) : raw;
}

// A duration keeps its existing ms/second precision below 1000 ms and then
// switches to seconds as a compact value. Durations never take a "k ms" unit,
// and a value that would round to "1000 ms" reads as "1.0 秒" instead.
export function compactDuration(ms: number): string {
  if (Math.round(ms) < 1000) return `${Math.round(ms)} ms`;
  const exact = ms % 1000 === 0;
  return `${compactNumber(ms / 1000, value => exact ? String(Math.floor(value)) : value.toFixed(1))} 秒`;
}

// The request line always rendered its duration as one-decimal seconds, so the
// compact form below the boundary must keep that same precision.
export const compactSeconds = (ms: number): string => `${compactNumber(ms / 1000, value => value.toFixed(1))} 秒`;
