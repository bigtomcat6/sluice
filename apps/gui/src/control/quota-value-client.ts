import { AuthError, HttpError, authHeaders, discardBody, readSnapshotJSON, type FetchSnapshotOptions } from "./api/client";
import { DecodeError } from "./api/decode";
import { decodeQuotaValue } from "./quota-value-decode";
import { QUOTA_VALUE_PATH, type QuotaValueResponse, type QuotaValueSelection } from "./quota-value-types";

// The Core's whole-envelope bound. A truncated cycle list would silently move
// the graph and the conclusion, so an oversized response is never accepted.
const MAX_QUOTA_VALUE_RESPONSE_BYTES = 512 * 1024;
const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const CANONICAL_UTC = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})\.(\d{3})Z$/;
const MAX_SPAN_MS = 366 * 24 * 60 * 60 * 1000;

function fail(): never {
  throw new DecodeError("invalid_type");
}
function validDate(year: number, month: number, day: number): boolean {
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const days = month === 2 ? (leap ? 29 : 28) : [4, 6, 9, 11].includes(month) ? 30 : 31;
  return month >= 1 && month <= 12 && day >= 1 && day <= days;
}
// The Core accepts only this canonical spelling for from/to, so the read
// function refuses a guaranteed-400 value before the transport.
function instant(value: string): number {
  const match = CANONICAL_UTC.exec(value);
  if (!match || !validDate(Number(match[1]), Number(match[2]), Number(match[3])) ||
    Number(match[4]) > 23 || Number(match[5]) > 59 || Number(match[6]) > 59) fail();
  return Date.UTC(Number(match[1]), Number(match[2]) - 1, Number(match[3]), Number(match[4]), Number(match[5]), Number(match[6]), Number(match[7]));
}

export function quotaValueQuery(selection: QuotaValueSelection): string {
  if (selection === null || typeof selection !== "object" ||
    typeof selection.provider !== "string" || typeof selection.window !== "string" ||
    selection.from !== undefined && typeof selection.from !== "string" ||
    selection.to !== undefined && typeof selection.to !== "string" ||
    !SLUG.test(selection.provider) || !SLUG.test(selection.window)) fail();
  let query = `?provider=${selection.provider}&window=${selection.window}`;
  const from = selection.from === undefined ? undefined : instant(selection.from);
  const to = selection.to === undefined ? undefined : instant(selection.to);
  if (selection.from !== undefined) query += `&from=${selection.from}`;
  if (selection.to !== undefined) query += `&to=${selection.to}`;
  if (from !== undefined && to !== undefined) {
    // The wire interval is (from,to]; a reversed, empty or over-long range is
    // the Core's own rejection, not a chart request.
    if (to - from < 2 || to - from > MAX_SPAN_MS) fail();
  }
  return query;
}

// readQuotaValue reads either discovery choices (no selection) or one exact
// provider/window detail. The returned identity must match what was asked for;
// a stale or mismatched 200 is a decode failure, not a different window.
export async function readQuotaValue(options: FetchSnapshotOptions, selection?: QuotaValueSelection): Promise<QuotaValueResponse> {
  const path = selection === undefined ? QUOTA_VALUE_PATH : QUOTA_VALUE_PATH + quotaValueQuery(selection);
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
  let decoded: QuotaValueResponse;
  try {
    decoded = decodeQuotaValue(await readSnapshotJSON(response, options.signal, false, MAX_QUOTA_VALUE_RESPONSE_BYTES));
  } catch (error) {
    if (options.signal.aborted) throw new DOMException("Aborted", "AbortError");
    throw error;
  }
  if (selection === undefined) {
    if (decoded.detail !== null) fail();
  } else if (decoded.detail === null || decoded.detail.provider !== selection.provider || decoded.detail.window !== selection.window) {
    fail();
  }
  return decoded;
}
