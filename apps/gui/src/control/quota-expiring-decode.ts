import { DecodeError } from "./api/decode";
import { MAX_QUOTA_EXPIRING_ROWS, type QuotaExpiringPeriod, type QuotaExpiringWindow } from "./quota-expiring-types";

const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const INSTANT = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$/;
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;
const PERIODS: readonly QuotaExpiringPeriod[] = ["short", "day", "week", "month", "unknown"];
const encoder = new TextEncoder();

function fail(): never {
  throw new DecodeError("invalid_type");
}
function object(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) fail();
  return value as Record<string, unknown>;
}
function text(value: unknown, max: number): string {
  if (typeof value !== "string" || !value || !value.isWellFormed() || CONTROL.test(value) || encoder.encode(value).length > max) fail();
  return value;
}
function percent(value: unknown): number {
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0 || value > 100) fail();
  return value;
}
function instant(value: unknown): string {
  if (typeof value !== "string" || !INSTANT.test(value) || Number.isNaN(Date.parse(value))) fail();
  return value;
}
function moneyValue(value: unknown): number | null {
  if (value === null) return null;
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0) fail();
  return value;
}
function row(value: unknown): QuotaExpiringWindow {
  const item = object(value);
  if (Object.keys(item).some(key => ![
    "provider", "provider_name", "window_id", "period", "used_percent",
    "resets_at", "checked_at", "stale", "remaining_value_usd",
  ].includes(key))) fail();
  if (typeof item.provider !== "string" || !SLUG.test(item.provider) ||
    typeof item.window_id !== "string" || !SLUG.test(item.window_id) ||
    typeof item.stale !== "boolean" || !PERIODS.includes(item.period as QuotaExpiringPeriod)) fail();
  return {
    provider: item.provider,
    provider_name: text(item.provider_name, 128),
    window_id: item.window_id,
    period: item.period as QuotaExpiringPeriod,
    used_percent: percent(item.used_percent),
    resets_at: instant(item.resets_at),
    checked_at: instant(item.checked_at),
    stale: item.stale,
    remaining_value_usd: moneyValue(item.remaining_value_usd),
  };
}

export function decodeQuotaExpiring(value: unknown): QuotaExpiringWindow[] {
  const envelope = object(value);
  const windows = envelope.windows;
  if (Object.keys(envelope).length !== 1 || !Array.isArray(windows) ||
    windows.length > MAX_QUOTA_EXPIRING_ROWS) fail();
  return windows.map(row);
}
