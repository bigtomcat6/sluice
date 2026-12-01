import { AuthError, HttpError, authHeaders, discardBody, readSnapshotJSON, type FetchSnapshotOptions } from "./api/client";
import { DecodeError } from "./api/decode";
import { decodeUsagePage, decodeUsagePageQuery, decodeUsageQuery, decodeUsageSummary } from "./usage-decode";
import { USAGE_QUERY_PATH, USAGE_SUMMARY_PATH, type UsagePageQuery, type UsageQuery, type UsageRequestPage, type UsageSummary } from "./usage-types";

const MAX_USAGE_REQUEST_BYTES = 8 * 1024;
const MAX_USAGE_RESPONSE_BYTES = 256 * 1024;
// Only a successful summary may legitimately exceed the shared page/calendar
// envelope: a day series can cover the full 1000-day history window.
const MAX_USAGE_SUMMARY_RESPONSE_BYTES = 2_097_152;
const encoder = new TextEncoder();

function bodyOf(value: UsageQuery | UsagePageQuery): string {
  const body = JSON.stringify(value);
  if (encoder.encode(body).byteLength > MAX_USAGE_REQUEST_BYTES) throw new DecodeError("invalid_type");
  return body;
}

async function read(options: FetchSnapshotOptions, path: string, body: string, maxBytes = MAX_USAGE_RESPONSE_BYTES): Promise<unknown> {
  const response = await options.fetch(options.baseUrl + path, {
    method: "POST",
    headers: { ...authHeaders(options.token, "application/json"), "content-type": "application/json" },
    signal: options.signal,
    body,
  });
  // An error body is cancelled, never buffered, so the larger summary bound
  // applies only to a successful summary response.
  if (!response.ok) {
    await discardBody(response);
    if (response.status === 401 || response.status === 403) throw new AuthError(response.status);
    throw new HttpError(response.status);
  }
  try {
    return await readSnapshotJSON(response, options.signal, false, maxBytes);
  } catch (error) {
    if (options.signal.aborted) throw new DOMException("Aborted", "AbortError");
    throw error;
  }
}

export async function readUsageSummary(options: FetchSnapshotOptions, query: UsageQuery): Promise<UsageSummary> {
  const normalized = decodeUsageQuery(query);
  return decodeUsageSummary(await read(options, USAGE_SUMMARY_PATH, bodyOf(normalized), MAX_USAGE_SUMMARY_RESPONSE_BYTES));
}

export async function queryUsageRequests(options: FetchSnapshotOptions, query: UsagePageQuery): Promise<UsageRequestPage> {
  const normalized = decodeUsagePageQuery(query);
  return decodeUsagePage(await read(options, USAGE_QUERY_PATH, bodyOf(normalized)));
}

// The viewer's IANA zone is a display/query input only. If the platform cannot
// resolve one, UTC is explicit rather than guessed from the host clock.
export function localUsageTimezone(): string {
  try {
    const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
    return typeof zone === "string" && zone.length > 0 && zone.length <= 255 && zone !== "Local" && !/[\u0000-\u001f\u007f-\u009f]/.test(zone)
      ? zone : "UTC";
  } catch {
    return "UTC";
  }
}

export { read as readUsageJSON };
