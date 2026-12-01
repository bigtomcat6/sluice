// The v5 conversion report opens by itself once per report (spec §4.3): the
// SHA-256 of its exact text is remembered locally. Storage may be missing or
// throw; then the report simply opens again next time.
import type { StorageLike } from "../targetgroups/storage";

export const CONVERSION_KEY = "model-router:conversion-read:v1";
export async function conversionDigest(text: string): Promise<string> {
  const bytes = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
  return [...new Uint8Array(bytes)].map(b => b.toString(16).padStart(2, "0")).join("");
}
export function conversionRead(storage: StorageLike | undefined, digest: string): boolean {
  try { return storage?.getItem(CONVERSION_KEY) === digest; } catch { return false; }
}
export function markConversionRead(storage: StorageLike | undefined, digest: string) {
  try { storage?.setItem(CONVERSION_KEY, digest); } catch { /* shown again next time */ }
}
