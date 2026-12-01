import { AuthError, HttpError, authHeaders, discardBody, readSnapshotJSON, type FetchSnapshotOptions } from "./api/client";
import { DecodeError } from "./api/decode";
import { decodeUsageConcurrency } from "./concurrency-decode";
import {
  USAGE_CONCURRENCY_PATH,
  type UsageConcurrencyResponse,
  type UsageConcurrencySelection,
} from "./concurrency-types";

// Fixed whole-envelope bound; the detail has at most 16 tiers and 52 buckets.
const MAX_USAGE_CONCURRENCY_RESPONSE_BYTES = 64 * 1024;
const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const CANONICAL_UTC = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})\.(\d{3})Z$/;

function fail(): never {
  throw new DecodeError("invalid_type");
}
function validDate(year: number, month: number, day: number): boolean {
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const days = month === 2 ? (leap ? 29 : 28) : [4, 6, 9, 11].includes(month) ? 30 : 31;
  return month >= 1 && month <= 12 && day >= 1 && day <= days;
}
// The Core accepts only this canonical spelling, so refuse a guaranteed-400
// value before it reaches the transport.
function instant(value: string): number {
  const match = CANONICAL_UTC.exec(value);
  if (!match || !validDate(Number(match[1]), Number(match[2]), Number(match[3])) ||
    Number(match[4]) > 23 || Number(match[5]) > 59 || Number(match[6]) > 59) fail();
  // Date.UTC maps years 0..99 to 1900..1999; setUTCFullYear keeps the exact
  // canonical year while the already-validated month/day avoid rollover.
  const date = new Date(Date.UTC(2000, Number(match[2]) - 1, Number(match[3]), Number(match[4]), Number(match[5]), Number(match[6]), Number(match[7])));
  date.setUTCFullYear(Number(match[1]));
  return date.getTime();
}

export function usageConcurrencyQuery(selection: UsageConcurrencySelection): string {
  if (selection === null || typeof selection !== "object" ||
    typeof selection.provider !== "string" || typeof selection.day_start !== "string" ||
    !SLUG.test(selection.provider)) fail();
  instant(selection.day_start);
  return `?provider=${selection.provider}&day_start=${selection.day_start}`;
}

// readUsageConcurrency reads either account discovery or one exact
// provider/day detail. The returned day window must agree with the requested
// midnight; a stale or mismatched 200 is a decode failure, not another day.
export async function readUsageConcurrency(options: FetchSnapshotOptions, selection?: UsageConcurrencySelection): Promise<UsageConcurrencyResponse> {
  const path = selection === undefined ? USAGE_CONCURRENCY_PATH : USAGE_CONCURRENCY_PATH + usageConcurrencyQuery(selection);
  const response = await options.fetch(options.baseUrl + path, {
    method: "GET",
    headers: authHeaders(options.token, "application/json"),
    signal: options.signal,
  });
  if (!response.ok) {
    await discardBody(response);
    if (response.status === 401 || response.status === 403) throw new AuthError(response.status);
    throw new HttpError(response.status);
  }
  let decoded: UsageConcurrencyResponse;
  try {
    decoded = decodeUsageConcurrency(await readSnapshotJSON(response, options.signal, false, MAX_USAGE_CONCURRENCY_RESPONSE_BYTES));
  } catch (error) {
    if (options.signal.aborted) throw new DOMException("Aborted", "AbortError");
    throw error;
  }
  if (selection === undefined) {
    if (decoded.detail !== null) fail();
  } else if (decoded.detail === null ||
    decoded.detail.provider !== selection.provider ||
    decoded.detail.day.from_ms !== instant(selection.day_start)) {
    fail();
  }
  return decoded;
}
