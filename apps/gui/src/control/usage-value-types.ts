// Fixed control path and typed read view for the additive USD estimate of
// accounts that have no quota query. Amounts are already in USD; the GUI never
// converts a currency or derives a value from another metric.
export const USAGE_VALUE_PATH = "/api/v3/usage/value";

export type UsageValueStatus = "complete" | "partial" | "unavailable";

export interface UsageValueAmount {
  usd: number | null;
  status: UsageValueStatus;
}

export interface UsageValueAccount {
  provider_id: string;
  cumulative: UsageValueAmount;
  last_30_days: UsageValueAmount;
}

export interface UsageValueResponse {
  accounts: UsageValueAccount[];
}
