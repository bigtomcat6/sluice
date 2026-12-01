import { describe, expect, it } from "vitest";
import { isFreeListPrice } from "../src/models/model-price";

const price = (input: string | null, output: string | null) => ({ input, output });

describe("isFreeListPrice", () => {
  it("accepts only decimal zero on both sides", () => {
    for (const input of ["0", "0.00", "00", "0.000"]) {
      expect(isFreeListPrice(price(input, input))).toBe(true);
    }
  });

  it("rejects missing, one-sided and non-zero prices", () => {
    for (const value of [
      null, undefined, {},
      price(null, "0"), price("0", null), price(null, null),
      price("0.0001", "0"), price("0", "0.0001"),
      price("1", "0"), price("0", "2"), price("-0", "0"),
      price("", "0"), price("0", ""), price("0e3", "0"),
    ]) expect(isFreeListPrice(value as never)).toBe(false);
  });
});
