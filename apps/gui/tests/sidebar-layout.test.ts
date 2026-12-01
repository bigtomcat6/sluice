// @vitest-environment jsdom
// The sidebar's layout is CSS-only, so these checks read the real stylesheet
// through jsdom. They cover the narrow rails, the service entry's auto height
// and the sticky top row's scroll clearance.
import { afterEach, expect, it } from "vitest";
import { readFileSync } from "node:fs";

const STYLES = ["src/tokens.css", "src/workspace.css", "src/workspace-theme.css", "src/motion.css"]
  .map(path => readFileSync(path, "utf8")).join("\n");
let style: HTMLStyleElement | null = null;

function loadShell() {
  style?.remove();
  style = document.createElement("style");
  style.textContent = STYLES;
  document.head.append(style);
  document.body.innerHTML = `<div class="app-shell" data-sidebar="expanded" data-sidebar-ready>
    <aside><nav>
      <div class="nav-groups"><div class="nav-group"><button data-page="路由"><span class="nav-label">路由</span></button></div></div>
      <div class="nav-foot">
        <div class="service-status" data-worst="green"><button data-services-entry><span class="service-text"><span class="service-lights"></span><span class="service-resource"></span><span class="service-resource"></span></span></button></div>
        <button class="nav-settings" data-page="设置"><span class="nav-label">设置</span></button>
      </div>
    </nav></aside>
    <div class="workspace"><div class="window-drag"></div><main></main></div>
  </div>`;
}

afterEach(() => {
  style?.remove();
  style = null;
  document.body.replaceChildren();
});

function ruleFor(condition: string, selector: string): CSSStyleRule {
  const wanted = condition.replace(/\s+/g, ""), key = selector.replace(/\s+/g, "");
  const media = [...style!.sheet!.cssRules].filter(rule => rule.type === 4 && (rule as CSSMediaRule).conditionText.replace(/\s+/g, "").includes(wanted)) as CSSMediaRule[];
  for (const block of media) {
    const rule = [...block.cssRules].find(item => item.type === 1 && (item as CSSStyleRule).selectorText.replace(/\s+/g, "") === key) as CSSStyleRule | undefined;
    if (rule) return rule;
  }
  throw new Error(`missing ${selector} under ${condition}`);
}

function topRule(selector: string): CSSStyleRule {
  const rule = [...style!.sheet!.cssRules].find(item => item.type === 1 && (item as CSSStyleRule).selectorText === selector) as CSSStyleRule | undefined;
  expect(rule, selector).toBeDefined();
  return rule!;
}

// Several :root blocks exist; a custom property lives in only one of them.
function styleValue(selector: string, property: string): string {
  for (const rule of [...style!.sheet!.cssRules]) {
    if (rule.type === 1 && (rule as CSSStyleRule).selectorText === selector) {
      const value = (rule as CSSStyleRule).style.getPropertyValue(property);
      if (value) return value;
    }
  }
  return "";
}

it("keeps the ordinary rail at 36px while the service entry grows and the scroller stays narrow", () => {
  loadShell();
  expect(topRule("nav button:not([data-services-entry])").style.getPropertyValue("height")).toBe("var(--nav-item-height)");
  expect(topRule("[data-services-entry]").style.getPropertyValue("height")).toBe("");
  expect(getComputedStyle(document.querySelector<HTMLElement>("[data-services-entry]")!).height).toBe("auto");

  const groups = document.querySelector<HTMLElement>(".nav-groups")!;
  expect(getComputedStyle(groups).alignContent).toBe("start");
  expect(getComputedStyle(groups).scrollbarWidth).toBe("none");
  expect(getComputedStyle(groups).overflowY).toBe("auto");
  expect(topRule(".nav-group").style.getPropertyValue("align-content")).toBe("start");
});

it("keeps the sticky top row's scroll clearance and the approved top inset at every breakpoint", () => {
  loadShell();
  expect(topRule("html").style.getPropertyValue("scroll-padding-top")).toBe("calc(var(--sidebar-top-row) + var(--workspace-top-inset))");
  expect(topRule(".workspace>main").style.getPropertyValue("padding")).toBe("var(--workspace-top-inset) 30px 32px");
  expect(ruleFor("max-width: 900px", ".workspace > main").style.getPropertyValue("padding")).toBe("var(--workspace-top-inset) 20px 24px");
  expect(ruleFor("max-width: 700px", ".workspace > main").style.getPropertyValue("padding")).toBe("var(--workspace-top-inset) 16px 24px");
});

it("keeps the native top row's physical size while the page zooms", () => {
  loadShell();
  for (const [name, value] of [
    ["--sidebar-top-row", "calc(44px/var(--ui-zoom,1))"],
    ["--sidebar-toggle-left", "calc(88px/var(--ui-zoom,1))"],
    ["--sidebar-toggle-top", "calc(8px/var(--ui-zoom,1))"],
    ["--sidebar-toggle-size", "calc(28px/var(--ui-zoom,1))"],
  ]) expect(styleValue(":root", name), name).toBe(value);
  expect(styleValue(".sidebar-toggle .nav-icon", "width")).toBe("calc(18px / var(--ui-zoom, 1))");
  expect(styleValue(".sidebar-toggle .nav-icon", "height")).toBe("calc(18px / var(--ui-zoom, 1))");
  expect(topRule(".sidebar-top").style.getPropertyValue("height")).toBe("var(--sidebar-top-row)");
  expect(topRule(".window-drag").style.getPropertyValue("height")).toBe("var(--sidebar-top-row)");
  expect(topRule(".app-shell>aside::after").style.getPropertyValue("top")).toBe("var(--sidebar-top-row)");
  // Ordinary rail items keep their designed sizes and zoom with the page.
  expect(styleValue(":root", "--nav-icon-size")).toBe("18px");
  expect(styleValue(":root", "--nav-item-height")).toBe("36px");
});

it("gives every collapsed divider the same clear space above and below", () => {
  loadShell();
  const px = (name: string) => Number.parseFloat(styleValue(":root", name));
  const space = px("--nav-rule-space"), gap = px("--nav-item-gap");
  expect(space).toBe(8);
  // Collapsed, groups sit one row gap apart and the label row is only its 1px rule.
  expect(topRule(".app-shell[data-sidebar=collapsed] .nav-groups").style.getPropertyValue("gap")).toBe("var(--nav-item-gap)");
  expect(topRule(".app-shell[data-sidebar=collapsed] .nav-group-label").style.getPropertyValue("height")).toBe("calc(2 * (var(--nav-rule-space) - var(--nav-item-gap)) + 1px)");
  expect(topRule(".nav-group-label::after").style.getPropertyValue("top")).toMatch(/^calc\(50% - 0?\.5px\)$/);
  const row = 2 * (space - gap) + 1, ruleTop = row / 2 - 0.5;
  const above = gap + ruleTop, below = row - ruleTop - 1 + gap;
  expect([above, below]).toEqual([space, space]);
  // The foot divider: the groups' bottom padding plus the foot's margin above, the padding below the rule.
  expect(topRule(".nav-groups").style.getPropertyValue("padding")).toBe("0 0 var(--nav-item-gap)");
  expect(topRule(".nav-foot").style.getPropertyValue("margin-top")).toBe("calc(var(--nav-rule-space) - var(--nav-item-gap))");
  expect(topRule(".nav-foot").style.getPropertyValue("padding-top")).toBe("calc(var(--nav-rule-space) + 1px)");
  // No divider directly under the top row.
  expect(topRule(".nav-highlight+.nav-group .nav-group-label::after").style.getPropertyValue("display")).toBe("none");
});

it("gives sidebar rows no hover fill, selected rows keep their selected fill", () => {
  loadShell();
  expect(topRule("nav button:hover").style.getPropertyValue("background")).toBe("transparent");
  expect(topRule("nav button[aria-current]:hover").style.getPropertyValue("background")).toBe("var(--nav-selected)");
  expect(topRule("[data-services-entry]:hover").style.getPropertyValue("background")).toBe("transparent");
  expect(topRule("[data-services-entry][aria-current]:hover").style.getPropertyValue("background")).toBe("var(--nav-selected)");
});
