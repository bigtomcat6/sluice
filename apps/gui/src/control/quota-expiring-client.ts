import { AuthError, HttpError, authHeaders, discardBody, readSnapshotJSON, type FetchSnapshotOptions } from "./api/client";
import { decodeQuotaExpiring } from "./quota-expiring-decode";
import {
  MAX_QUOTA_EXPIRING_RESPONSE_BYTES, QUOTA_EXPIRING_PATH,
  type QuotaExpiringWindow,
} from "./quota-expiring-types";

// readQuotaExpiring reads the fixed 7-day display list. The Core enforces the
// same 1–336 hour bound; this client only ever asks for the approved view.
export async function readQuotaExpiring(options: FetchSnapshotOptions, withinHours: number): Promise<QuotaExpiringWindow[]> {
  if (!Number.isInteger(withinHours) || withinHours < 1 || withinHours > 336) throw new HttpError(400);
  const response = await options.fetch(`${options.baseUrl}${QUOTA_EXPIRING_PATH}?within_hours=${withinHours}`, {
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
    return decodeQuotaExpiring(await readSnapshotJSON(response, options.signal, false, MAX_QUOTA_EXPIRING_RESPONSE_BYTES));
  } catch (error) {
    if (options.signal.aborted) throw new DOMException("Aborted", "AbortError");
    throw error;
  }
}
