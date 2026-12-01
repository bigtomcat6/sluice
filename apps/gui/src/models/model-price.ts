// A list price is free only when the provider catalog named both per-million
// token prices and each decimal string is exactly zero. A missing side, an
// absent list price or a model name containing "free" is not evidence.
export interface ListPriceLike { input: string | null; output: string | null }
const ZERO_DECIMAL = /^0+(?:\.0+)?$/;
export function isFreeListPrice(price: ListPriceLike | null | undefined): boolean {
  if (!price) return false;
  return typeof price.input === "string" && typeof price.output === "string"
    && ZERO_DECIMAL.test(price.input) && ZERO_DECIMAL.test(price.output);
}
