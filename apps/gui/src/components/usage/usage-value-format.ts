// Display-only projection of the additive USD estimate. The formatter never
// substitutes zero when an amount is unavailable; a real zero stays "$0.00".
import { sanitize } from "../../control/display";
import { usageProviderName } from "../../control/usage-display";
import type { UsageValueAmount } from "../../control/usage-value-types";

const MAX_FRACTION_DIGITS = 12;

function plainBelowCent(value: number): string {
  const fixed = value.toFixed(MAX_FRACTION_DIGITS).replace(/0+$/, "").replace(/\.$/, "");
  if (fixed !== "0") return fixed;
  // Even the fixed bound rounded away; keep the real estimate in plain decimal
  // notation rather than presenting a zero that the Core did not send.
  const [mantissa, exponent = "0"] = value.toExponential().split("e");
  const [whole, fraction = ""] = mantissa!.split(".");
  const digits = whole! + fraction;
  const point = whole!.length + Number(exponent);
  if (point <= 0) return `0.${"0".repeat(-point)}${digits}`;
  if (point >= digits.length) return `${digits}${"0".repeat(point - digits.length)}`;
  return `${digits.slice(0, point)}.${digits.slice(point)}`;
}

function usdText(value: number): string {
  if (value === 0) return "$0.00";
  if (value >= 0.01) return `$${value.toFixed(2)}`;
  // Small positive estimates stay visible instead of rounding to $0.00.
  return `$${plainBelowCent(value)}`;
}

export function usageValueUSD(value: number | null): string {
  if (value === null || !Number.isFinite(value) || value < 0) return "—";
  return usdText(value);
}

export interface UsageValueAmountView {
  text: string;
  partial: boolean;
  unavailable: boolean;
}

// The status is the contract's completeness fact, not decoration. A partial
// estimate keeps its amount and gets an explicit label; an unavailable one has
// no number to show, even if a stray usd member accompanied it on the wire.
export function usageValueAmountView(amount: UsageValueAmount): UsageValueAmountView {
  if (amount.status === "unavailable") {
    return { text: "—", partial: false, unavailable: true };
  }
  const partial = amount.status === "partial";
  if (amount.usd === null || !Number.isFinite(amount.usd) || amount.usd < 0) {
    return { text: "—", partial, unavailable: false };
  }
  return { text: usageValueUSD(amount.usd), partial, unavailable: false };
}

export function usageValueAccountName(
  providerId: string,
  providers: readonly { id: string; name: string }[] | null | undefined,
): string {
  return sanitize(usageProviderName(providers ?? undefined, providerId));
}
