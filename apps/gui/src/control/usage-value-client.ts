import { AuthError, HttpError, authHeaders, discardBody, readSnapshotJSON, type FetchSnapshotOptions } from "./api/client";
import { DecodeError } from "./api/decode";
import { decodeUsageValue } from "./usage-value-decode";
import { USAGE_VALUE_PATH, type UsageValueResponse } from "./usage-value-types";

// The estimate is one bounded account list; an oversized response is rejected
// instead of silently dropping accounts from the displayed total.
const MAX_USAGE_VALUE_RESPONSE_BYTES = 512 * 1024;

export async function readUsageValue(options: FetchSnapshotOptions): Promise<UsageValueResponse> {
  const response = await options.fetch(options.baseUrl + USAGE_VALUE_PATH, {
    method: "GET",
    headers: authHeaders(options.token, "application/json"),
    signal: options.signal,
  });
  if (!response.ok) {
    await discardBody(response);
    if (response.status === 401 || response.status === 403) throw new AuthError(response.status);
    throw new HttpError(response.status);
  }
  try {
    return decodeUsageValue(await readSnapshotJSON(response, options.signal, false, MAX_USAGE_VALUE_RESPONSE_BYTES));
  } catch (error) {
    if (options.signal.aborted) throw new DOMException("Aborted", "AbortError");
    throw error;
  }
}
