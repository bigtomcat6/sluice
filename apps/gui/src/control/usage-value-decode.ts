// Exact-field decoder for GET /api/v3/usage/value. The response is additive and
// read-only: unknown members are rejected at every object boundary so a renamed
// estimate can never be mistaken for the agreed one.
import { DecodeError, type DecodeReason } from "./api/decode";
import type { UsageValueAccount, UsageValueAmount, UsageValueResponse, UsageValueStatus } from "./usage-value-types";

const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const MAX_ACCOUNTS = 4096;
const MAX_USD = Number.MAX_SAFE_INTEGER;
const STATUSES = ["complete", "partial", "unavailable"] as const;

function fail(reason: DecodeReason = "invalid_type"): never {
  throw new DecodeError(reason);
}
function record(value: unknown): Record<string, unknown> {
  if (value === null || typeof value !== "object" || Array.isArray(value)) fail();
  return value as Record<string, unknown>;
}
function exact(o: Record<string, unknown>, keys: readonly string[]): Record<string, unknown> {
  if (keys.some(key => !Object.hasOwn(o, key)) || Object.keys(o).some(key => !keys.includes(key))) fail();
  return o;
}
function usd(value: unknown): number | null {
  if (value === null) return null;
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0 || value > MAX_USD) fail("invalid_number");
  return value;
}
function status(value: unknown): UsageValueStatus {
  if (typeof value !== "string" || !(STATUSES as readonly string[]).includes(value)) fail("invalid_enum");
  return value as UsageValueStatus;
}
function amount(raw: unknown): UsageValueAmount {
  const o = exact(record(raw), ["usd", "status"]);
  return { usd: usd(o.usd), status: status(o.status) };
}
function account(raw: unknown): UsageValueAccount {
  const o = exact(record(raw), ["provider_id", "cumulative", "last_30_days"]);
  if (typeof o.provider_id !== "string" || !SLUG.test(o.provider_id)) fail();
  return {
    provider_id: o.provider_id,
    cumulative: amount(o.cumulative),
    last_30_days: amount(o.last_30_days),
  };
}

export function decodeUsageValue(raw: unknown): UsageValueResponse {
  const o = exact(record(raw), ["accounts"]);
  if (!Array.isArray(o.accounts) || o.accounts.length > MAX_ACCOUNTS) fail("invalid_number");
  const accounts = o.accounts.map(account);
  if (new Set(accounts.map(item => item.provider_id)).size !== accounts.length) fail();
  return { accounts };
}
