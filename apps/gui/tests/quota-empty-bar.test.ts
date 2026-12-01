import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";

// Every used-up quota bar in the GUI is a light red track with no fill drawn on
// it: the provider list summary, the provider details card and the live page.
const flat = (path: string) => readFileSync(path, "utf8").replace(/\s+/g, " ");
const rule = (css: string, selector: string) => {
  const start = css.indexOf(`${selector}{`) >= 0 ? css.indexOf(`${selector}{`) : css.indexOf(`${selector} {`);
  expect(start, selector).toBeGreaterThanOrEqual(0);
  return css.slice(start, css.indexOf("}", start));
};

describe("used-up quota bars", () => {
  it("draws the provider summary's empty meter as a light red track without a fill", () => {
    const css = flat("src/services.css");
    expect(rule(css, ".provider-quota-bar.provider-quota-empty meter, .provider-quota-bar.provider-quota-empty .provider-quota-unknown")).toContain("background: var(--danger-surface)");
    expect(rule(css, ".provider-quota-bar.provider-quota-empty meter::-webkit-meter-bar")).toContain("background: var(--danger-surface)");
    expect(rule(css, ".provider-quota-bar.provider-quota-empty meter::-webkit-meter-optimum-value")).toContain("background: transparent");
    expect(rule(css, ".provider-quota-bar.provider-quota-empty meter::-moz-meter-bar")).toContain("background: transparent");
  });

  it("draws the details card's empty meter and bar as a light red track without a fill", () => {
    const css = flat("src/components/ProviderQuota.vue");
    expect(rule(css, ".quota-window meter.quota-meter-danger,.quota-meter.quota-meter-danger")).toContain("background:var(--danger-surface)");
    expect(rule(css, ".quota-window meter.quota-meter-danger::-webkit-meter-bar,.quota-meter.quota-meter-danger::-webkit-meter-bar")).toContain("background:var(--danger-surface)");
    expect(rule(css, ".quota-window meter.quota-meter-danger::-webkit-meter-optimum-value,.quota-meter.quota-meter-danger::-webkit-meter-optimum-value")).toContain("background:transparent");
    expect(rule(css, ".quota-window meter.quota-meter-danger::-moz-meter-bar,.quota-meter.quota-meter-danger::-moz-meter-bar")).toContain("background:transparent");
    expect(rule(css, ".quota-bar-track.danger")).toContain("background:var(--danger-surface)");
    expect(rule(css, ".quota-bar-fill.danger")).toContain("display:none");
  });

  it("draws the live page's used-up bar as a light red track without a fill", () => {
    const css = flat("src/pages/LiveRouting.vue");
    expect(rule(css, ".live-quota-bar.danger")).toContain("background: var(--danger-surface)");
    expect(rule(css, ".live-quota-bar.danger > i")).toContain("display: none");
  });

  it("no longer paints any used-up bar solid red", () => {
    for (const path of ["src/services.css", "src/components/ProviderQuota.vue", "src/pages/LiveRouting.vue"]) {
      const css = flat(path);
      expect(css, path).not.toMatch(/(?:provider-quota-empty meter|quota-meter-danger|quota-bar-track\.danger|quota-bar-fill\.danger|live-quota-bar\.danger)[^{]*\{[^}]*background: ?var\(--danger\)/);
    }
  });
});
