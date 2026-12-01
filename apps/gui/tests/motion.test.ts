// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { afterEach, describe, expect, it, vi } from "vitest";
import { nextTick } from "vue";
import { DUR, EASE_IOS, EASE_OUT, SPRING_FALLBACK, SPRING_LINEAR, calm, growFrom, shrinkTo, swapIn } from "../src/motion";
import { useAppearance } from "../src/composables/useAppearance";

afterEach(() => { delete document.documentElement.dataset.motion; localStorage.clear(); vi.unstubAllGlobals(); });

describe("motion", () => {
  it("keeps motion.css and motion.ts on the same curves and durations", () => {
    const css = readFileSync("src/motion.css", "utf8").replace(/\s+/g, " ");
    expect(css).toContain(`--ease-out: ${EASE_OUT}`);
    expect(css).toContain(`--ease-ios: ${EASE_IOS}`);
    expect(css).toContain(`--spring: ${SPRING_FALLBACK}`);
    expect(css).toContain(`--spring: ${SPRING_LINEAR}`);
    for (const [step, ms] of Object.entries(DUR)) expect(css).toContain(`--dur-${step}: ${ms}ms`);
  });

  it("is calm under the setting or the system's Reduce Motion", () => {
    expect(calm()).toBe(false);
    document.documentElement.dataset.motion = "reduce";
    expect(calm()).toBe(true);
    document.documentElement.dataset.motion = "system";
    vi.stubGlobal("matchMedia", (query: string) => ({ matches: query.includes("reduce") }));
    expect(calm()).toBe(true);
  });

  it("does nothing where Element.animate is missing", async () => {
    const veil = document.createElement("div"), card = document.createElement("div");
    expect(() => growFrom(veil, card, null)).not.toThrow();
    await expect(shrinkTo(veil, card, null)).resolves.toBeUndefined();
    expect(() => swapIn(card)).not.toThrow();
  });

  it("starts no motion when calm, even where it could animate", async () => {
    document.documentElement.dataset.motion = "reduce";
    const animate = vi.fn();
    const veil = Object.assign(document.createElement("div"), { animate }), card = Object.assign(document.createElement("div"), { animate });
    // The swap fades the card's children, so give it one to leave alone.
    card.append(Object.assign(document.createElement("p"), { animate }));
    growFrom(veil, card, new DOMRect(0, 0, 10, 10));
    await shrinkTo(veil, card, null);
    swapIn(card);
    expect(animate).not.toHaveBeenCalled();
  });

  it("saves 减少动态效果 and writes it to the root", async () => {
    const appearance = useAppearance();
    expect(appearance.motion).toBe("system");
    appearance.motion = "reduce";
    await nextTick();
    expect(document.documentElement.dataset.motion).toBe("reduce");
    expect(JSON.parse(localStorage.getItem("sluice.appearance.v1")!).motion).toBe("reduce");
    expect(useAppearance().motion).toBe("reduce");
  });
});
