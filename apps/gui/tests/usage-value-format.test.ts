import { describe, expect, it } from "vitest";
import {
  usageValueAccountName,
  usageValueAmountView,
  usageValueUSD,
} from "../src/components/usage/usage-value-format";

describe("usage value display", () => {
  it("formats real USD amounts, including zero and small positive values", () => {
    expect(usageValueUSD(0)).toBe("$0.00");
    expect(usageValueUSD(12.5)).toBe("$12.50");
    expect(usageValueUSD(1234.567)).toBe("$1234.57");
    expect(usageValueUSD(0.0042)).toBe("$0.0042");
    expect(usageValueUSD(1e-13)).toBe("$0.0000000000001");
    expect(usageValueUSD(0.01)).toBe("$0.01");
    expect(usageValueUSD(null)).toBe("—");
    expect(usageValueUSD(-1)).toBe("—");
    expect(usageValueUSD(Number.NaN)).toBe("—");
  });

  it("keeps partial explicit and never invents a number for unavailable", () => {
    expect(usageValueAmountView({ usd: 0.0042, status: "partial" })).toEqual({ text: "$0.0042", partial: true, unavailable: false });
    expect(usageValueAmountView({ usd: 0, status: "complete" })).toEqual({ text: "$0.00", partial: false, unavailable: false });
    expect(usageValueAmountView({ usd: null, status: "partial" })).toEqual({ text: "—", partial: true, unavailable: false });
    expect(usageValueAmountView({ usd: null, status: "unavailable" })).toEqual({ text: "—", partial: false, unavailable: true });
    expect(usageValueAmountView({ usd: 9, status: "unavailable" })).toEqual({ text: "—", partial: false, unavailable: true });
  });

  it("uses the snapshot display name and falls back to the provider id", () => {
    expect(usageValueAccountName("a", [{ id: "a", name: "Alpha" }])).toBe("Alpha");
    expect(usageValueAccountName("orphan", [{ id: "a", name: "Alpha" }])).toBe("orphan");
    expect(usageValueAccountName("a", null)).toBe("a");
  });
});
