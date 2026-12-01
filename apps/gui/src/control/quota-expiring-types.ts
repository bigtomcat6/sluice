// Fixed control path and typed read view for the read-only expiring-quota API.
// The periods and values are display facts from Core; the GUI never recomputes
// a quota estimate or treats a missing value as zero.
export const QUOTA_EXPIRING_PATH = "/api/v3/quota/expiring";
export const QUOTA_EXPIRING_WITHIN_HOURS = 168;
export const MAX_QUOTA_EXPIRING_RESPONSE_BYTES = 64 * 1024;
export const MAX_QUOTA_EXPIRING_ROWS = 200;

export type QuotaExpiringPeriod = "short" | "day" | "week" | "month" | "unknown";

export interface QuotaExpiringWindow {
  provider: string;
  provider_name: string;
  window_id: string;
  period: QuotaExpiringPeriod;
  used_percent: number;
  resets_at: string;
  checked_at: string;
  stale: boolean;
  remaining_value_usd: number | null;
}
