// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { nextTick } from "vue";
import { decodeSnapshot } from "../src/control/api/decode";
import { CARD_HEIGHT, ROW_HEIGHT } from "../src/livepure";
import { MAX_DOTS } from "../src/livemotion";
import LiveRouting from "../src/pages/LiveRouting.vue";
import App from "../src/App.vue";
import { readFileSync } from "node:fs";
const appStyle = readFileSync("src/workspace.css", "utf8");
import liveSource from "../src/pages/LiveRouting.vue?raw";
import { coreState, fakeCore } from "./fake-core";
import { fakeControl } from "./fake-control";
import { liveFixture, NOW, request, session, stats } from "./live-fixture";

const wrappers: ReturnType<typeof mount>[] = [];
let motion: EventTarget & { matches: boolean; addEventListener: typeof EventTarget.prototype.addEventListener; removeEventListener: typeof EventTarget.prototype.removeEventListener };
let resize: ResizeObserverCallback;
// Each observer's disconnect count, by its callback: the page's own observer is
// the last one built (it mounts after its children, such as a SegmentedControl).
let disconnects: Map<ResizeObserverCallback, number>;
beforeEach(() => {
  vi.useFakeTimers(); vi.setSystemTime(NOW);
  vi.spyOn(performance, "now").mockImplementation(() => Date.now() - NOW);
  Object.defineProperty(document, "hidden", { configurable: true, value: false });
  motion = Object.assign(new EventTarget(), { matches: false });
  vi.stubGlobal("matchMedia", () => motion);
  disconnects = new Map();
  vi.stubGlobal("ResizeObserver", class {
    constructor(private cb: ResizeObserverCallback) { resize = cb; disconnects.set(cb, 0); }
    observe() {}
    disconnect() { disconnects.set(this.cb, disconnects.get(this.cb)! + 1); }
  });
});
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); document.body.replaceChildren(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });
function setup(s = liveFixture()) { const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true }, global: { stubs: { TransitionGroup: false } } }); wrappers.push(w); return w; }
async function width(n: number) { resize([{ contentRect: { width: n } } as ResizeObserverEntry], {} as ResizeObserver); await nextTick(); }
async function reduce(value: boolean) { motion.matches = value; motion.dispatchEvent(new Event("change")); await nextTick(); }
function countParts(w: ReturnType<typeof setup>, id = "deepseek") {
  const card = w.get(`[data-link="${id}"]`), root = card.get('[data-link-stat="inflight"]');
  return { root, main: root.get(".live-link-count-main").text(), active: root.get(".live-link-count-active").text(), requests: card.get("[data-link-requests] .live-link-count-requests").text(), total: card.get("[data-link-requests] .live-link-count-total").text(), title: root.attributes("title") };
}

describe("activity and card motion", () => {
  const at = (ms: number) => new Date(NOW - ms).toISOString();
  const frames = (ms: number) => vi.advanceTimersByTimeAsync(ms);
  const y = (w: ReturnType<typeof setup>, selector: string) => Number(/translateY\((-?[\d.]+)px\)/.exec((w.get(selector).element as HTMLElement).style.transform)?.[1]);
  const twoTargets = () => { const s = liveFixture(); s.sessions = [session(1, { last_activity_at: at(1000) }), session(2, { provider: "b", last_activity_at: at(1000) })]; return s; };
  it("places everything directly on first render without requesting frames", async () => {
    const raf = vi.spyOn(globalThis, "requestAnimationFrame");
    const w = setup(twoTargets()); await width(1000);
    expect(y(w, '[data-route="b|deepseek"]')).toBe(ROW_HEIGHT); expect(w.get("[data-live-stage]").attributes("style")).toContain(`height: ${2 * ROW_HEIGHT - ROW_HEIGHT + CARD_HEIGHT}px`);
    await frames(2000); expect(raf).not.toHaveBeenCalled();
    expect(w.findAll("[data-leaving]")).toHaveLength(0);
  });
  it("hides a card only after its fade, moves the others, and then stops requesting frames", async () => {
    const s = twoTargets(), w = setup(s); await width(1000);
    const next = structuredClone(s); next.sessions[0].last_activity_at = at(400000); await w.setProps({ snapshot: next });
    const leaving = w.get('[data-route="a|deepseek"]');
    expect(leaving.attributes("data-leaving")).toBe(""); expect(leaving.attributes("aria-hidden")).toBe("true");
    expect(w.get('[data-edge="deepseek|a|deepseek"]').attributes("tabindex")).toBe("-1");
    await frames(100); expect(y(w, '[data-route="b|deepseek"]')).toBe(ROW_HEIGHT);
    await frames(120); const mid = y(w, '[data-route="b|deepseek"]'); expect(mid).toBeLessThan(ROW_HEIGHT); expect(mid).toBeGreaterThan(0);
    expect(w.find('[data-route="a|deepseek"]').exists()).toBe(false);
    await frames(300); expect(y(w, '[data-route="b|deepseek"]')).toBe(0);
    const raf = vi.spyOn(globalThis, "requestAnimationFrame"); await frames(1000); expect(raf).not.toHaveBeenCalled();
  });
  it("keeps wire ends on the moving card", async () => {
    const s = twoTargets(), w = setup(s); await width(1000);
    const next = structuredClone(s); next.sessions[0].last_activity_at = at(400000); await w.setProps({ snapshot: next });
    await frames(220);
    const d = w.get('[data-edge="deepseek|b|deepseek"] path').attributes("d")!, end = Number(d.split(",").at(-1));
    expect(end).toBeCloseTo(y(w, '[data-route="b|deepseek"]') + 14, 5);
  });
  it("brings a leaving card back from its current opacity", async () => {
    const s = twoTargets(), w = setup(s); await width(1000);
    const next = structuredClone(s); next.sessions[0].last_activity_at = at(400000); await w.setProps({ snapshot: next });
    await frames(80);
    const card = w.get('[data-route="a|deepseek"]').element as HTMLElement, shown = Number(card.style.opacity);
    expect(shown).toBeGreaterThan(0); expect(shown).toBeLessThan(1);
    await w.setProps({ snapshot: s }); await frames(16);
    expect(w.get('[data-route="a|deepseek"]').element).toBe(card); expect(w.get('[data-route="a|deepseek"]').attributes("data-leaving")).toBeUndefined();
    expect(Math.abs(Number(card.style.opacity) - shown)).toBeLessThan(.2);
    await frames(400); expect(card.style.opacity).toBe("");
  });
  it("places cards directly on an epoch change and when reduced motion is on", async () => {
    const s = twoTargets(), w = setup(s); await width(1000);
    const next = structuredClone(s); next.server_epoch = "new"; next.sessions[0].last_activity_at = at(400000); await w.setProps({ snapshot: next });
    expect(w.find('[data-route="a|deepseek"]').exists()).toBe(false); expect(y(w, '[data-route="b|deepseek"]')).toBe(0);
    await reduce(true); await w.setProps({ snapshot: { ...structuredClone(s), server_epoch: "new" } });
    expect(y(w, '[data-route="b|deepseek"]')).toBe(ROW_HEIGHT); expect((w.get('[data-route="a|deepseek"]').element as HTMLElement).style.opacity).toBe("");
  });
  it("shows the idle notice for an empty canvas, and a route-specific one under a filter", async () => {
    const s = liveFixture(); s.sessions = [session(1, { last_activity_at: at(400000) })];
    const w = setup(s); await width(1000);
    expect(w.get("[data-live-idle]").text()).toBe("最近 5 分钟没有动态");
    await w.get('[data-segment-value="tester"]').trigger("click"); expect(w.get("[data-live-idle]").text()).toBe("这条路由最近 5 分钟没有动态");
    expect(w.get(".live-sentence").text()).toBe("tester 在用 A。"); expect(w.findAll('[data-segment-value]').map(n => n.text())).toEqual(["全部路由", "deepseek", "tester"]);
  });
  it("does not fade or hide cards for a disconnection", async () => {
    const s = twoTargets(); s.generated_at = at(0);
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: false } }); wrappers.push(w); await width(1000);
    // Jump the wall clock, then run one real clock interval. Advancing 600,000ms
    // would fire 600 one-second ticks, each rendering the whole view.
    vi.setSystemTime(NOW + 599000); await frames(1000);
    expect(w.get('[data-route="a|deepseek"]').classes()).not.toContain("faded"); expect(w.findAll("[data-route]")).toHaveLength(2);
  });
});

describe("target card content", () => {
  it("shows the provider logo, the model badge from the config document, and keeps text for hidden tiers", async () => {
    const s = liveFixture(); s.providers[0].preset = "deepseek"; s.endpoints[0].upstreams = [{ provider: "a", model: "deepseek-v4-pro" }];
    s.sessions = [session(1, { model: "deepseek-v4-pro" })];
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, models: [{ id: "deepseek-v4-pro", name: "DeepSeek V4 Pro" } as never] } }); wrappers.push(w); await width(1000);
    const route = w.get('[data-route="a|deepseek-v4-pro"]');
    expect(route.get(".live-model-name").text()).toBe("V4 Pro"); expect(route.get(".live-logo").attributes("data-brand")).toBe("deepseek"); expect(route.get(".live-model-logo").attributes("data-brand")).toBe("deepseek");
    // The 450px stage minimum keeps fit 3; hidden metrics stay in the DOM for text readers.
    await width(450); expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("3"); expect(route.get('[data-metric="hit"]').element.isConnected).toBe(true); expect(route.get(".live-model-name").element.isConnected).toBe(true); expect(route.text()).toContain("V4 Pro");
    expect(liveSource).toContain("min-width: 450px"); expect(liveSource).toContain("tight: width <= 450");
  });
  it("falls back to the raw model id without a config document", () => {
    const w = setup(); expect(w.get('[data-route="a|deepseek"] .live-model-name').text()).toBe("deepseek");
  });
  it("dashes problem cards and titles the full problem", () => {
    const s = liveFixture(); s.recent_requests = [request(1, { status: "failed", error_code: "upstream_rate_limited", finished_at: new Date(NOW - 1000).toISOString() })];
    const w = setup(s), route = w.get('[data-route="a|deepseek"]'), status = route.get(".live-route-status");
    expect(route.classes()).toContain("problem"); expect(status.text()).toBe("出错：限流 · 1 秒前"); expect(status.attributes("title")).toBe(status.text()); expect(route.attributes("title")).toContain(status.text());
    expect(w.get('[data-route="b|deepseek"]').classes()).not.toContain("problem");
  });
});

describe("simplified live card layout", () => {
  const styleOf = (w: ReturnType<typeof setup>, selector: string) => getComputedStyle(w.get(selector).element);
  const withCapacity = () => {
    const s = liveFixture();
    s.route_stats = [stats({ answer_speed_requests: 1, answer_speed_output_tokens: 100, answer_generation_ms: 1000 })];
    s.capacity = { scopes: [{ provider: "a", model: null, concurrency: { limit: 3, in_flight: 2, strong_holds: 1, weak_holds: 0 }, rates: [{ unit: "requests", per: "minute", limit: 60, used: 12 }], waiting: 1, retry_at: new Date(NOW + 5000).toISOString() }], holds: [], holds_total: 0 };
    return s;
  };
  function sheetOf(css: HTMLStyleElement) {
    return Array.from(document.styleSheets).find(sheet => sheet.ownerNode === css)!;
  }
  const ruleOf = (sheet: CSSStyleSheet, selector: string) => Array.from(sheet.cssRules).find((rule): rule is CSSStyleRule => "selectorText" in rule && rule.selectorText === selector)!;

  it("uses the same three-row grid on both cards, an empty left third row, and a route-coloured left border instead of an inset bar", async () => {
    const s = withCapacity();
    const css = document.createElement("style");
    css.textContent = liveSource.match(/<style[^>]*>([\s\S]*?)<\/style>/)![1];
    document.head.append(css);
    try {
      const w = setup(s); await width(1000);
      const link = w.get('[data-link="deepseek"]'), route = w.get('[data-route="a|deepseek"]');
      expect(CARD_HEIGHT).toBe(68);
      for (const card of [link, route]) {
        const style = getComputedStyle(card.element);
        expect(style.display).toBe("grid");
        expect(style.gridTemplateRows).toBe("26px 18px 3px");
        expect(style.padding).toBe("0px 12px");
        expect(style.borderRadius).toBe("10px");
      }
      // jsdom cannot resolve a var() inside the border shorthand, so read the rule itself.
      const cardRule = ruleOf(sheetOf(css), ".live-link, .live-route").style;
      expect(cardRule.getPropertyValue("height")).toBe("var(--live-card-h)");
      expect(cardRule.getPropertyValue("border")).toBe("1px solid var(--border)");
      expect(cardRule.getPropertyValue("border-radius")).toBe("10px");
      expect(getComputedStyle(link.element).gridTemplateColumns).toBe("minmax(0, 1fr) max-content max-content");
      expect(getComputedStyle(route.element).gridTemplateColumns).toBe("20px minmax(0, 1fr) 88px minmax(48px, max-content)");
      expect(getComputedStyle(link.element).columnGap).toBe("4px"); expect(getComputedStyle(route.element).columnGap).toBe("8px");
      // The left card takes its colour from the route, with no leftover inset shadow.
      expect(ruleOf(sheetOf(css), ".live-link").style.getPropertyValue("border-color")).toBe("var(--route-color)");
      expect(getComputedStyle(link.element).boxShadow).toBe("none");
      expect(link.attributes("style")).toContain("--route-color");
      // Every rendered cell names its own grid column and row.
      const placed = (selector: string, column: string, row: string) => {
        const style = styleOf(w, selector); expect(style.gridColumn).toBe(column); expect(style.gridRow).toBe(row);
      };
      placed('[data-link="deepseek"] .live-link-name', "1", "1"); placed('[data-link="deepseek"] [data-metric="tps"]', "2", "1"); placed('[data-link="deepseek"] [data-metric="hit"]', "3", "1");
      placed('[data-link="deepseek"] [data-link-stat="inflight"]', "1", "2"); placed('[data-link="deepseek"] [data-link-answer]', "2", "2"); placed('[data-link="deepseek"] [data-link-requests]', "3", "2");
      expect(styleOf(w, '[data-link="deepseek"] [data-link-answer]').justifySelf).toBe("start"); expect(styleOf(w, '[data-link="deepseek"] [data-link-requests]').justifySelf).toBe("start");
      expect(styleOf(w, '[data-link="deepseek"] [data-metric="tps"]').justifySelf).toBe("start"); expect(styleOf(w, '[data-link="deepseek"] [data-metric="hit"]').justifySelf).toBe("start");
      expect(styleOf(w, '[data-link="deepseek"] [data-metric="tps"]').maxWidth).toBe("88px"); expect(styleOf(w, '[data-link="deepseek"] [data-metric="hit"]').maxWidth).toBe("44px"); expect(styleOf(w, '[data-link="deepseek"] [data-link-answer]').maxWidth).toBe("64px");
      expect([...link.element.children].filter(element => getComputedStyle(element).gridRow === "3")).toHaveLength(0);
      // The answer metric and the request count share row 2, answer first.
      const answer = link.get("[data-link-answer]").element, requests = link.get("[data-link-requests]").element;
      expect(answer.nextElementSibling).toBe(requests);
      expect([...link.element.children].filter(element => getComputedStyle(element).gridRow === "2")).toEqual([link.get('[data-link-stat="inflight"]').element, answer, requests]);
      placed('[data-route="a|deepseek"] .live-logo', "1", "1"); placed('[data-route="a|deepseek"] .live-model-line', "2", "1");
      placed('[data-route="a|deepseek"] [data-metric="tps"]', "3", "1"); placed('[data-route="a|deepseek"] [data-metric="hit"]', "4", "1");
      placed('[data-route="a|deepseek"] [data-capacity]', "2", "2"); placed('[data-route="a|deepseek"] [data-answer-metric="tps"]', "3", "2");
      placed('[data-route="a|deepseek"] [data-quota-slot]', "4", "2");
      // Without a quota fill the third row is empty on both cards; the bar's
      // placement is checked in the quota tests.
      expect([...route.element.children].filter(element => getComputedStyle(element).gridRow === "3")).toHaveLength(0);
    } finally { css.remove(); }
  });

  it("keeps the in-flight request count immediately right of the answer metric on row 2, even without answer TPS", async () => {
    const s = withCapacity();
    s.sessions = [session(1, { inflight_requests: 1500, last_activity_at: new Date(NOW - 60000).toISOString() })];
    const css = document.createElement("style");
    css.textContent = liveSource.match(/<style[^>]*>([\s\S]*?)<\/style>/)![1];
    document.head.append(css);
    try {
      const w = setup(s); await width(1000);
      const link = w.get('[data-link="deepseek"]'), answer = link.get("[data-link-answer]"), requests = link.get("[data-link-requests]");
      expect(answer.text()).toBe("100 tok/s");
      expect(answer.element.nextElementSibling).toBe(requests.element);
      expect(getComputedStyle(answer.element).gridRow).toBe("2"); expect(getComputedStyle(requests.element).gridRow).toBe("2");
      expect(getComputedStyle(answer.element).gridColumn).toBe("2"); expect(getComputedStyle(requests.element).gridColumn).toBe("3");
      expect(requests.get(".live-link-count-requests").text()).toBe("1.50k");
      expect(requests.get(".live-link-count-total").text()).toBe("1.50k");
      expect(requests.get(".live-link-count-request-icon").attributes("aria-hidden")).toBe("true");
      expect(requests.attributes("title")).toContain("在途 1.50k 个请求"); expect(requests.attributes("title")).toContain("缓存未过期 0 个请求"); expect(requests.attributes("title")).toContain("在途加缓存未过期共 1.50k 个请求");
      expect(requests.attributes("aria-label")).toBe(requests.attributes("title"));
      expect(link.get('[data-link-stat="inflight"]').find(".live-link-count-requests").exists()).toBe(false);
      // An unknown answer still renders its dash before the request count.
      const plain = liveFixture(); plain.route_stats = [stats()]; plain.sessions = [session(1, { inflight_requests: 1 })];
      const w2 = setup(plain); await width(1000);
      const answer2 = w2.get('[data-link="deepseek"] [data-link-answer]'), requests2 = w2.get('[data-link="deepseek"] [data-link-requests]');
      expect(answer2.text()).toContain("—");
      expect(answer2.element.nextElementSibling).toBe(requests2.element);
      expect(requests2.get(".live-link-count-requests").text()).toBe("1");
    } finally { css.remove(); }
  });

  it("orders the first row model, output TPS, cache hit and left-aligns both speed and percent columns", async () => {
    const s = withCapacity();
    const css = document.createElement("style");
    css.textContent = liveSource.match(/<style[^>]*>([\s\S]*?)<\/style>/)![1];
    document.head.append(css);
    try {
      const w = setup(s); await width(1000);
      const link = w.get('[data-link="deepseek"]'), route = w.get('[data-route="a|deepseek"]');
      const children = (wrapper: typeof route) => [...wrapper.element.children];
      const leftChildren = children(link);
      expect(leftChildren.indexOf(link.get(".live-link-name").element)).toBeLessThan(leftChildren.indexOf(link.get('[data-metric="tps"]').element));
      expect(link.get('[data-metric="tps"]').element.nextElementSibling).toBe(link.get('[data-metric="hit"]').element);
      const rightChildren = children(route), line = route.get(".live-model-line").element, model = line.firstElementChild, tps = route.get('[data-metric="tps"]').element, hit = route.get('[data-metric="hit"]').element;
      expect(rightChildren.indexOf(line)).toBeLessThan(rightChildren.indexOf(tps)); expect(rightChildren.indexOf(tps)).toBeLessThan(rightChildren.indexOf(hit));
      expect(tps.nextElementSibling).toBe(hit);
      expect(route.get('[data-answer-metric="tps"]').element.nextElementSibling).toBe(route.get("[data-quota-slot]").element);
      for (const selector of ['[data-metric="tps"]', '[data-metric="hit"]', '[data-answer-metric="tps"]', "[data-quota-slot]"]) {
        expect(styleOf(w, `[data-route="a|deepseek"] ${selector}`).textAlign).toBe("left");
      }
      expect(ruleOf(sheetOf(css), '.live-route [data-metric="tps"], .live-route [data-metric="hit"], .live-route [data-answer-metric="tps"], .live-route .live-quota-text').style.getPropertyValue("justify-content")).toBe("flex-start");
      // The right speed columns collapse to zero at fit 1 without moving the remaining
      // cells; the two gutters around the empty track are replaced by main-cell margins.
      await width(600); expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("1");
      const fit1 = getComputedStyle(route.element);
      expect(fit1.gridTemplateColumns).toBe("20px minmax(0, 1fr) 0 minmax(48px, max-content)");
      expect(fit1.columnGap).toBe("0px");
      expect(styleOf(w, '[data-route="a|deepseek"] [data-metric="tps"]').display).toBe("none");
      expect(styleOf(w, '[data-route="a|deepseek"] [data-answer-metric="tps"]').display).toBe("none");
      expect(styleOf(w, '[data-route="a|deepseek"] [data-metric="hit"]').gridColumn).toBe("4");
      expect(styleOf(w, '[data-route="a|deepseek"] [data-capacity]').gridColumn).toBe("2");
      expect(styleOf(w, '[data-route="a|deepseek"] .live-model-line').gridColumn).toBe("2");
      for (const selector of [".live-model-line", "[data-capacity]"]) {
        expect(styleOf(w, `[data-route="a|deepseek"] ${selector}`).marginLeft).toBe("8px");
        expect(styleOf(w, `[data-route="a|deepseek"] ${selector}`).marginRight).toBe("8px");
      }
      expect(styleOf(w, '[data-route="a|deepseek"] [data-metric="hit"]').marginLeft).toBe("0");
      expect(styleOf(w, '[data-route="a|deepseek"] [data-quota-slot]').marginLeft).toBe("0");
      // The left card keeps its own metrics and columns; only the right speed column hides.
      for (const selector of ['[data-metric="tps"]', '[data-metric="hit"]', '[data-link-stat="inflight"]', "[data-link-answer]", "[data-link-requests]"]) {
        expect(styleOf(w, `[data-link="deepseek"] ${selector}`).display).not.toBe("none");
      }
      expect(styleOf(w, '[data-link="deepseek"]').gridTemplateColumns).toBe("minmax(0, 1fr) max-content max-content");
      // At fit 2 the hidden hit cell is explicitly covered by the model line, not auto-filled.
      await width(500); expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("2");
      expect(styleOf(w, '[data-route="a|deepseek"] [data-metric="hit"]').display).toBe("none");
      expect(styleOf(w, '[data-route="a|deepseek"] .live-model-line').gridColumn).toBe("2 / -1");
      expect(styleOf(w, '[data-route="a|deepseek"] .live-model-line').gridRow).toBe("1");
      expect(styleOf(w, '[data-route="a|deepseek"] [data-capacity]').gridColumn).toBe("2");
      expect(styleOf(w, '[data-route="a|deepseek"] [data-quota-slot]').gridColumn).toBe("4");
      await width(450); expect(styleOf(w, '[data-route="a|deepseek"] [data-metric="hit"]').display).toBe("none");
      expect(styleOf(w, '[data-link="deepseek"] [data-metric="hit"]').display).not.toBe("none");
    } finally { css.remove(); }
  });

  it("labels every icon and value with its metric, window and units, and keeps the messages count icon plus route-coloured request mark", async () => {
    const s = withCapacity(); s.truncated.sessions = true;
    const css = document.createElement("style");
    css.textContent = liveSource.match(/<style[^>]*>([\s\S]*?)<\/style>/)![1];
    document.head.append(css);
    try {
      const w = setup(s); await width(1000);
      const link = w.get('[data-link="deepseek"]'), route = w.get('[data-route="a|deepseek"]');
      const icon = (metric: ReturnType<typeof link.get>) => metric.get("svg path").attributes("d");
      const expected = (selector: string) => selector === '[data-metric="hit"]' ? ["%", "M4 6a8 3"] : selector.includes("count-value") ? ["会话", "M21 14"] : selector === "[data-link-answer]" || selector === '[data-answer-metric="tps"]' ? ["tok/s", "M4 6l16 0"] : ["tok/s", "M13 3"];
      const cards = [[link, ['[data-metric="tps"]', '[data-metric="hit"]', '[data-link-stat="inflight"] .live-link-count-value', "[data-link-answer]"]], [route, ['[data-metric="tps"]', '[data-metric="hit"]', '[data-answer-metric="tps"]']]] as const;
      for (const [card, selectors] of cards) for (const selector of selectors) {
        const metric = card.get(selector), [unit, path] = expected(selector);
        expect(metric.find("svg").exists()).toBe(true);
        expect(metric.attributes("role")).toBe("img");
        expect(metric.attributes("aria-label")).toBe(metric.attributes("title"));
        expect(metric.attributes("title")).toContain(unit!);
        expect(icon(metric)?.startsWith(path!)).toBe(true);
      }
      expect(link.get('[data-metric="tps"]').attributes("title")).toContain("近 15 分钟"); expect(link.get('[data-metric="tps"]').attributes("title")).toContain("10 tok/s");
      expect(route.get('[data-metric="hit"]').attributes("title")).toContain("20%");
      const requestIcon = link.get(".live-link-count-request-icon");
      expect(requestIcon.attributes("aria-hidden")).toBe("true");
      expect(requestIcon.get("path").attributes("d")).toBe("M7 4v16l13 -8l-13 -8");
      expect(ruleOf(sheetOf(css), ".live-link-count-request-icon").style.getPropertyValue("color")).toBe("var(--route-color)");
    } finally { css.remove(); }
  });

  it("removes the trial chip only from the answer cells, keeping the hover explanation and the capacity panel label", async () => {
    const w = setup(withCapacity()); await width(1000);
    expect(w.find('[data-link-answer] .live-trial').exists()).toBe(false);
    expect(w.find('[data-answer-metric="tps"] .live-trial').exists()).toBe(false);
    expect(w.get('[data-link-answer]').attributes("title")).toContain("回答文本 TPS（试用）");
    expect(w.get('[data-answer-metric="tps"]').attributes("title")).toContain("交付窗口平均");
    for (const selector of ["[data-link-answer]", '[data-answer-metric="tps"]']) {
      expect(w.get(selector).attributes("title")).toContain("近 15 分钟"); expect(w.get(selector).attributes("aria-label")).toContain("近 15 分钟");
    }
    expect(w.get("[data-capacity-trial]").text()).toBe("试用");
  });

  it("clips capacity as atomic inline-flex fragments inside a nowrap ellipsis pill at the 320px fit-0 card", async () => {
    const s = liveFixture();
    s.capacity = { scopes: [
      { provider: "a", model: null, concurrency: { limit: 3000, in_flight: 2000, strong_holds: 1000, weak_holds: 1000 }, rates: [], waiting: 1000, retry_at: new Date(NOW + 5000).toISOString() },
      { provider: "a", model: "deepseek", concurrency: { limit: 2, in_flight: 1, strong_holds: 1, weak_holds: 0 }, rates: [], waiting: 0, retry_at: null },
    ], holds: [], holds_total: 0 };
    const css = document.createElement("style");
    css.textContent = liveSource.match(/<style[^>]*>([\s\S]*?)<\/style>/)![1];
    document.head.append(css);
    try {
      const w = setup(s); await width(640);
      expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("0");
      const route = w.get('[data-route="a|deepseek"]'), capacity = route.get("[data-capacity]"), status = route.get("[data-capacity-status]");
      expect((route.element as HTMLElement).style.width).toBe("320px");
      expect(getComputedStyle(capacity.element).display).toBe("inline-block");
      expect(getComputedStyle(capacity.element).whiteSpace).toBe("nowrap"); expect(getComputedStyle(capacity.element).overflow).toBe("hidden"); expect(getComputedStyle(capacity.element).textOverflow).toBe("ellipsis");
      expect(getComputedStyle(status.element).whiteSpace).toBe("nowrap"); expect(getComputedStyle(status.element).overflow).toBe("hidden"); expect(getComputedStyle(status.element).textOverflow).toBe("ellipsis");
      expect(getComputedStyle(route.get(".live-model-name").element).textOverflow).toBe("ellipsis");
      for (const group of route.findAll("[data-capacity-group], [data-status-group]")) expect(getComputedStyle(group.element).display).toBe("inline-flex");
      for (const part of route.findAll("[data-capacity-part], [data-status-part]")) { expect(getComputedStyle(part.element).display).toBe("inline-flex"); expect(getComputedStyle(part.element).flexShrink).toBe("0"); }
      expect(capacity.attributes("title")).toContain("服务 A · 上限 3.00k"); expect(capacity.attributes("title")).toContain("模型 deepseek"); expect(capacity.attributes("aria-label")).toBe(capacity.attributes("title"));
      expect(status.attributes("title")).toContain("服务 A · 模型 deepseek · 当前没有在途请求");
      expect(status.attributes("title")).toContain("服务 A · 保留 2.00k"); expect(status.attributes("aria-label")).toBe(status.attributes("title"));
      const texts = (group: string) => route.findAll(`[data-status-group="${group}"] [data-status-part]`).map(part => part.text()).filter(Boolean);
      expect(texts("request")).toEqual(["空闲"]); expect(texts("service")).toEqual(["2.00k"]); expect(texts("model")).toEqual(["1"]); expect(texts("queue")).toEqual(["1.00k"]); expect(texts("retry")).toEqual(["5 秒"]);
      expect(route.get('[data-status-group="service"] [data-status-part="reserve"]').attributes("title")).toContain("服务 A · 保留 2.00k 个并发名额");
    } finally { css.remove(); }
  });
});

describe("live quota source", () => {
  const quotaFixture = (provider: string, windows: unknown[] = [{ id: "rolling", unit: "percent", used: null, limit: null, remaining: null, used_percent: 62, limited: null, resets_at: null }], balances: unknown[] = []) => ({ provider, vendor: "opencode-go", config_revision: liveFixture().config_revision, status: "ready", checked_at: "2026-10-07T08:00:00Z", updated_at: "2026-10-07T08:00:00Z", plan: null, windows, balances });
  function quotaFetch(body: (provider: string) => unknown) {
    const calls: string[] = [];
    return { calls, fetch: async (url: string) => {
      calls.push(url);
      const provider = decodeURIComponent(/providers\/([^/]+)\/quota/.exec(url)?.[1] ?? "");
      return { ok: true, status: 200, body: new ReadableStream({ start(c) { c.enqueue(new TextEncoder().encode(JSON.stringify(body(provider)))); c.close(); } }) } as never;
    } };
  }
  it("polls one provider once for all its cards and shows the tightest window", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://opencode.ai/zen/go/v1"; s.endpoints[0].upstreams.push({ provider: "a", model: "other" }); s.sessions.push(session(9, { model: "other" }));
    const q = quotaFetch(provider => quotaFixture(provider));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    expect(q.calls).toHaveLength(1);
    for (const key of ["a|deepseek", "a|other"]) {
      const route = w.get(`[data-route="${key}"]`), line = route.get(".live-quota-line");
      expect(route.findAll('[data-metric="quota"]')).toHaveLength(1);
      expect(route.get('[data-metric="quota"]').text()).toBe("38%"); expect(line.get(".live-quota-bar > i").attributes("style")).toContain("38%");
      expect(route.attributes("title")).toContain("5 小时：剩余 38%（最接近用完）");
    }
    expect(w.find('[data-route="b|deepseek"] [data-metric="quota"]').exists()).toBe(false); expect(w.find('[data-route="b|deepseek"] .live-quota-bar').exists()).toBe(false); expect(w.find('[data-route="b|deepseek"] .live-quota-line').exists()).toBe(false);
    // A card without a quota keeps an empty slot after the answer metric, so that column lines up across cards.
    const other = w.get('[data-route="b|deepseek"]'), slot = other.get("[data-quota-slot]");
    expect(slot.text()).toBe(""); expect(slot.attributes("aria-hidden")).toBe("true");
    expect(other.get('[data-answer-metric="tps"]').element.nextElementSibling).toBe(slot.element);
    expect(w.find('[data-route="a|deepseek"] [data-quota-slot]').exists()).toBe(false);
  });
  it("rounds the visible quota percentage to a whole number and keeps the exact bar share", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://opencode.ai/zen/go/v1";
    const q = quotaFetch(provider => quotaFixture(provider, [{ id: "rolling", unit: "percent", used: null, limit: null, remaining: null, used_percent: 12.4, limited: null, resets_at: null }]));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const route = w.get('[data-route="a|deepseek"]'), line = route.get(".live-quota-line");
    // The percent is the last cell of the second row; the bar alone owns the third.
    expect(route.element.lastElementChild).toBe(line.element);
    expect(line.element.children).toHaveLength(1);
    expect(line.element.firstElementChild?.classList.contains("live-quota-bar")).toBe(true);
    expect(route.element.children[route.element.children.length - 2]?.getAttribute("data-metric")).toBe("quota");
    expect(route.get('[data-metric="quota"]').text()).toBe("88%");
    expect(line.get(".live-quota-bar > i").attributes("style")).toContain("87.6%");
    expect(route.findAll('[data-metric="quota"]')).toHaveLength(1);
    // The hover title keeps its wording and rounds the same share as the card text;
    // only the bar and the warning tone keep the exact value.
    expect(route.attributes("title")).toContain("5 小时：剩余 88%（最接近用完）");
    expect(route.attributes("title")).not.toContain("87.6");
  });
  it("puts the whole percent in the second row and the bar alone in the third", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://opencode.ai/zen/go/v1";
    const q = quotaFetch(provider => quotaFixture(provider));
    // Vitest does not apply SFC CSS; apply the actual styles to assert the row placement.
    const css = document.createElement("style");
    css.textContent = liveSource.match(/<style[^>]*>([\s\S]*?)<\/style>/)![1];
    document.head.append(css);
    try {
      const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
      await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
      const route = w.get('[data-route="a|deepseek"]'), line = route.get(".live-quota-line"), quota = route.get('[data-metric="quota"]'), answer = route.get('[data-answer-metric="tps"]');
      const card = getComputedStyle(route.element), track = getComputedStyle(line.element), bar = getComputedStyle(line.get(".live-quota-bar").element), text = getComputedStyle(quota.element);
      // The card is the shared four-column, three-row grid; the quota text ends row 2.
      expect(card.display).toBe("grid");
      expect(card.gridTemplateColumns).toBe("20px minmax(0, 1fr) 88px minmax(48px, max-content)");
      expect(card.gridTemplateRows).toBe("26px 18px 3px");
      expect(getComputedStyle(route.get('[data-metric="tps"]').element).gridColumn).toBe("3");
      expect(getComputedStyle(route.get('[data-metric="tps"]').element).gridRow).toBe("1");
      expect(getComputedStyle(route.get('[data-metric="hit"]').element).gridColumn).toBe("4");
      expect(getComputedStyle(route.get('[data-metric="hit"]').element).gridRow).toBe("1");
      expect(getComputedStyle(answer.element).gridColumn).toBe("3"); expect(getComputedStyle(answer.element).gridRow).toBe("2");
      expect(getComputedStyle(quota.element).gridColumn).toBe("4"); expect(getComputedStyle(quota.element).gridRow).toBe("2");
      expect(answer.element.nextElementSibling).toBe(quota.element);
      // The quota text sits flush with the card's right edge; the 48px track
      // minimum gives short text room, while a longer quota grows instead.
      expect(text.textAlign).toBe("right"); expect(text.minWidth).toBe("0px");
      expect(card.gridTemplateColumns).toContain("minmax(48px, max-content)");
      // The bar alone rides the third row, from the model pill to the right padding.
      expect(getComputedStyle(line.element).gridColumn).toBe("2 / -1"); expect(getComputedStyle(line.element).gridRow).toBe("3");
      expect(track.position).toBe("static");
      expect(line.element.children).toHaveLength(1);
      expect(bar.display).toBe("block"); expect(bar.width).toBe("100%"); expect(bar.height).toBe("3px");
      // The narrowest real card (fit 3) hides the two speed metrics but keeps
      // the model, quota text and bar; the tok/s track collapses but cells do not move.
      await width(450); expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("3");
      expect(getComputedStyle(answer.element).display).toBe("none");
      expect(getComputedStyle(quota.element).display).not.toBe("none");
      expect(getComputedStyle(quota.element).minWidth).toBe("0px");
      expect(getComputedStyle(route.element).gridTemplateColumns).toBe("20px minmax(0, 1fr) 0 minmax(48px, max-content)");
      expect(getComputedStyle(quota.element).gridColumn).toBe("4"); expect(getComputedStyle(quota.element).gridRow).toBe("2");
      expect(getComputedStyle(route.get(".live-model").element).display).not.toBe("none");
      expect(getComputedStyle(line.element).display).not.toBe("none");
      // Even below the minimum, fit 5 keeps the model row, quota text and bar.
      await width(360); expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("5");
      expect(getComputedStyle(route.get(".live-model").element).display).not.toBe("none");
      expect(getComputedStyle(route.get(".live-model-name").element).display).not.toBe("none");
      expect(getComputedStyle(quota.element).display).not.toBe("none");
      expect(getComputedStyle(line.element).display).not.toBe("none");
    } finally { css.remove(); }
  });
  it("keeps a quota text without a fill, and draws no empty progress row", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://opencode.ai/zen/go/v1";
    const q = quotaFetch(provider => quotaFixture(provider, [], [{ id: "free", unit: "credits", remaining: 35 }]));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const route = w.get('[data-route="a|deepseek"]');
    expect(route.get('[data-metric="quota"]').text()).toBe("余 35");
    expect(route.find(".live-quota-line").exists()).toBe(false); expect(route.find(".live-quota-bar").exists()).toBe(false);
    expect(route.attributes("title")).toContain("余额：35 credits");
  });
  it("compacts a long balance while keeping the empty slot's minimum width", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://opencode.ai/zen/go/v1";
    const q = quotaFetch(provider => quotaFixture(provider, [], [{ id: "free", unit: "credits", remaining: 1234.5678 }]));
    const css = document.createElement("style");
    css.textContent = liveSource.match(/<style[^>]*>([\s\S]*?)<\/style>/)![1];
    document.head.append(css);
    try {
      const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
      await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
      const text = w.get('[data-route="a|deepseek"] [data-metric="quota"]'), route = w.get('[data-route="a|deepseek"]');
      expect(text.text()).toBe("余 1.23k");
      expect(getComputedStyle(text.element).textAlign).toBe("right");
      expect(getComputedStyle(text.element).minWidth).toBe("0px");
      expect(getComputedStyle(route.element).gridTemplateColumns).toContain("minmax(48px, max-content)");
      expect(getComputedStyle(w.get('[data-route="b|deepseek"] [data-quota-slot]').element).minWidth).toBe("0px");
    } finally { css.remove(); }
  });
  it("keeps a positive sub-percent quota visible instead of rounding it to zero", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://opencode.ai/zen/go/v1";
    const q = quotaFetch(provider => quotaFixture(provider, [{ id: "rolling", unit: "percent", used: null, limit: null, remaining: null, used_percent: 99.9, limited: null, resets_at: null }]));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    expect(w.get('[data-route="a|deepseek"] [data-metric="quota"]').text()).toBe("<1%");
    expect(w.get('[data-route="a|deepseek"]').attributes("title")).toContain("5 小时：剩余 <1%（最接近用完）");
  });
  it("shows Mistral Vibe's native budget percent from the official base", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://api.mistral.ai/v1";
    const q = quotaFetch(provider => ({ ...quotaFixture(provider), vendor: "mistral", plan: { id: "Pro", resets_at: null },
      windows: [{ id: "monthly-vibe", unit: "currency", used: 20, limit: 100, remaining: 80, used_percent: 20, limited: false, resets_at: "2026-12-01T00:00:00Z", currency: "EUR", payg_enabled: false }] }));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    expect(q.calls).toHaveLength(1);
    const route = w.get('[data-route="a|deepseek"]');
    expect(route.get('[data-metric="quota"]').text()).toBe("Vibe 80%");
    expect(route.get('[data-metric="quota"]').classes()).toContain("normal");
    expect(route.get(".live-quota-bar > i").attributes("style")).toContain("80%");
    const title = route.attributes("title") ?? "";
    expect(title).toContain("Vibe 月度额度");
    expect(title).toContain("已用 20 EUR / 上限 100 EUR · 剩余 80 EUR");
    expect(title).toContain("按量付费：未启用（额度用尽后停止）");
    expect(title).not.toContain("USD");
  });
  it("keeps a tiny nonzero Mistral remainder out of the live hard stop", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://api.mistral.ai/v1";
    const q = quotaFetch(provider => ({ ...quotaFixture(provider), vendor: "mistral", plan: { id: "Pro", resets_at: null },
      windows: [{ id: "monthly-vibe", unit: "currency", used: 99.999, limit: 100, remaining: 0.001, used_percent: 99.999, limited: false, resets_at: "2099-12-01T00:00:00Z", currency: "EUR", payg_enabled: false }] }));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const route = w.get('[data-route="a|deepseek"]');
    expect(route.get('[data-metric="quota"]').text()).toBe("Vibe <1%");
    expect(route.get('[data-metric="quota"]').classes()).not.toContain("danger");
    expect(route.attributes("title")).toContain("0.001 EUR");
    expect(route.attributes("title")).not.toContain("已用完");
    expect(route.attributes("title")).not.toContain("已达套餐额度");
  });
  it("keeps PAYG true at zero as continued paid usage in the live card", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://api.mistral.ai/v1";
    const q = quotaFetch(provider => ({ ...quotaFixture(provider), vendor: "mistral", plan: { id: "Pro", resets_at: null },
      windows: [{ id: "monthly-studio", unit: "currency", used: 300, limit: 300, remaining: 0, used_percent: 100, limited: true, resets_at: null, currency: "EUR", payg_enabled: true }] }));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const route = w.get('[data-route="a|deepseek"]');
    expect(route.get('[data-metric="quota"]').text()).toBe("API 0%（按量付费继续）");
    expect(route.get('[data-metric="quota"]').classes()).toContain("warning");
    expect(route.attributes("title")).toContain("按量付费：已启用（超出预算后继续按量计费）");
    expect(route.attributes("title")).not.toContain("已用完");
  });
  it("never requests a provider without a list quota endpoint", async () => {
    const q = quotaFetch(provider => quotaFixture(provider)), w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: liveFixture(), connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(61000); expect(q.calls).toHaveLength(0);
  });
  it("shows a free-only Zro bucket as a percentage instead of claiming the whole account is exhausted", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://zro.moonmath.ai/v1";
    const q = quotaFetch(provider => ({ ...quotaFixture(provider), vendor: "zro", plan: { id: "plan_2026", resets_at: null },
      windows: [{ id: "free", unit: "percent", used: 100, limit: 100, remaining: 0, used_percent: 100, limited: true, resets_at: null }], balances: [] }));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    expect(q.calls).toHaveLength(1);
    const route = w.get('[data-route="a|deepseek"]');
    const badge = route.get('[data-metric="quota"]').text();
    expect(badge).toBe("0%");
    expect(badge).not.toContain("已用完");
    expect(route.get(".live-quota-bar > i").attributes("style")).toContain("0%");
    expect(route.attributes("title")).toContain("免费额度：剩余 0%（已达上限）");
  });
  it("labels Zro's free percentage only when the paid plan also has a usable percentage", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://zro.moonmath.ai/v1";
    const q = quotaFetch(provider => ({ ...quotaFixture(provider), vendor: "zro", plan: { id: "plan_2026", resets_at: null },
      windows: [
        { id: "free", unit: "percent", used: 40, limit: 100, remaining: 60, used_percent: 40, limited: false, resets_at: null },
        { id: "plan", unit: "units", used: 2, limit: 10, remaining: 8, used_percent: null, limited: false, resets_at: null },
      ], balances: [] }));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const route = w.get('[data-route="a|deepseek"]');
    expect(route.get('[data-metric="quota"]').text()).toBe("免费 60%");
    expect(route.get(".live-quota-bar > i").attributes("style")).toContain("60%");
    expect(route.attributes("title")).toContain("套餐额度：已用 2 USD / 上限 10 USD · 剩余 8 USD");
  });
  it("keeps Zro's free-only percentage plain beside a USD usage pack", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://zro.moonmath.ai/v1";
    const q = quotaFetch(provider => ({ ...quotaFixture(provider), vendor: "zro", plan: { id: "plan_2026", resets_at: null },
      windows: [{ id: "free", unit: "percent", used: 40, limit: 100, remaining: 60, used_percent: 40, limited: false, resets_at: null }],
      balances: [{ id: "purchased", unit: "units", remaining: 5 }] }));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const route = w.get('[data-route="a|deepseek"]');
    expect(route.get('[data-metric="quota"]').text()).toBe("60%");
    expect(route.get(".live-quota-bar > i").attributes("style")).toContain("60%");
    expect(route.attributes("title")).toContain("用量包：5 USD");
  });
  it("marks a manual AMD cap as local in the badge and full tooltip so red zero is not vendor enforcement", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://developer.amd.com.cn/radeon/api/v1";
    const q = quotaFetch(provider => ({ provider, vendor: "amd-radeon-cloud", config_revision: s.config_revision, status: "ready", checked_at: "2026-11-20T00:00:00Z", updated_at: "2026-11-20T00:00:00Z",
      plan: null, windows: [{ id: "daily", unit: "pts", used: 5, limit: 5, remaining: 0, used_percent: 100, limited: false, resets_at: null, limit_source: "local", by_model: [] }], balances: [] }));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const route = w.get('[data-route="a|deepseek"]'), badge = route.get('[data-metric="quota"]');
    expect(badge.text()).toBe("本地 0%");
    expect(badge.classes()).toContain("danger");
    expect(route.get(".live-quota-bar > i").attributes("style")).toContain("0%");
    expect(route.attributes("title")).toContain("每日额度（本地上限）：剩余 0 pts");
    expect(route.attributes("title")).toContain("不改变路由、请求上限或 AMD 返回的用量");
    expect(route.attributes("title")).not.toContain("已用完");
    expect(route.attributes("aria-label")).toBe(route.attributes("title"));
  });
  it("keeps the AMD upstream cap in pts and applies the whole-percent formatter only to a local share", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://developer.amd.com.cn/radeon/api/v1";
    const report = (over: Record<string, unknown>) => ({ provider: "a", vendor: "amd-radeon-cloud", config_revision: s.config_revision, status: "ready", checked_at: "2026-11-20T00:00:00Z", updated_at: "2026-11-20T00:00:00Z",
      plan: null, windows: [{ id: "daily", unit: "pts", used: 1.25, limit: 5, remaining: 3.75, used_percent: 25, limited: false, resets_at: "2026-11-21T00:00:00Z", by_model: [], ...over }], balances: [] });
    const upstream = quotaFetch(() => report({}));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: upstream.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const route = w.get('[data-route="a|deepseek"]');
    expect(route.get('[data-metric="quota"]').text()).toBe("剩 3.75 pts");
    expect(route.attributes("title")).toContain("每日额度：剩余 3.75 pts");
    expect(route.attributes("title")).not.toContain("本地上限");
    w.unmount();
    const local = quotaFetch(() => report({ used: 0.625, remaining: 4.375, used_percent: 12.5, limit_source: "local" }));
    const w2 = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: local.fetch as never } }); wrappers.push(w2);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const localRoute = w2.get('[data-route="a|deepseek"]');
    expect(localRoute.get('[data-metric="quota"]').text()).toBe("本地 88%");
    expect(localRoute.get(".live-quota-bar > i").attributes("style")).toContain("87.5%");
  });
  it("shows nothing for unsupported, and clears the card when the source unmounts", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://opencode.ai/zen/go/v1";
    const q = quotaFetch(provider => ({ ...quotaFixture(provider, []), status: "unsupported" }));
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s, connected: true, quotaFetch: q.fetch as never } }); wrappers.push(w);
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    expect(q.calls).toHaveLength(1); expect(w.find('[data-route="a|deepseek"] [data-metric="quota"]').exists()).toBe(false);
    expect(w.get('[data-route="a|deepseek"]').attributes("title")).not.toContain("额度");
  });
});

describe("C4 mounted read-only live view", () => {
  it("does not present a cached credential failure as confirmed after synthetic same-ID configuration repair", async () => {
    const s = liveFixture(); s.providers[0].credential_state = "unavailable";
    const fake = fakeControl(decodeSnapshot(s));
    const w = mount(App, { props: { transport: fake.transport, coreIpc: fakeCore().ipc, settingsInvoke: async cmd => cmd === "settings_get" ? { router_path: "/fake/router", config_path: null, state_dir: null } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: "127.0.0.1:8788", token: "missing", config_error: null } } }); wrappers.push(w);
    await flushPromises(); await w.get("nav").findAll("button").find(b => b.text() === "实时路由")!.trigger("click");
    const repaired = structuredClone(s); repaired.sequence = "2"; repaired.config_revision = "b".repeat(64);
    repaired.providers[0].base_url = "https://repaired.example.invalid/v1";
    // Core's provider-ID observation deliberately survives a config revision; no active check is implied.
    fake.emit(decodeSnapshot(repaired)); await flushPromises();
    expect(w.get('.live-routing').attributes('data-live-sequence')).toBe("2");
    const route = w.get('[data-route="a|deepseek"]');
    for (const element of [route.get('.live-route-status'), route.get('[data-credential]')]) {
      expect(element.text()).toBe("读不到凭据");
      expect(element.attributes("title")).toBe("最近一次本地观察：读不到凭据（可能早于凭据修改）");
    }
    expect(fake.calls.filter(c => c.url.endsWith('/events'))).toHaveLength(1);
    expect(fake.calls.filter(c => ["POST", "PUT"].includes(c.init.method ?? "") && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(0);
  });
  it.each([undefined, "not_checked", "locally_available"] as const)("C5 no credential text or hover for %s", state => {
    const s = liveFixture(); s.providers.forEach(p => p.credential_state = state);
    const w = setup(s);
    for (const route of w.findAll('[data-route]')) { expect(route.text()).not.toContain("凭据"); expect(route.html()).not.toContain("凭据"); }
  });
  it("identifies all three same-provider public models on edges and card titles independently of shared wire metadata", async () => {
    const s = liveFixture(); s.sessions = [session(1), session(2, { model: "old-one" }), session(3, { model: "old-two" })];
    s.recent_requests = [request(2, { model: "old-one", upstream_model: "shared-wire" }), request(3, { model: "old-two", upstream_model: "shared-wire" })];
    const w = setup(decodeSnapshot(s)); await width(1000);
    for (const model of ["deepseek", "old-one", "old-two"]) {
      const edge = w.get(`[data-edge="deepseek|a|${model}"]`);
      expect(edge.attributes("aria-label")).toContain(`A（a/${model}）`);
      expect(edge.attributes("aria-label")).toContain("1 个会话");
      const route = w.get(`[data-route="a|${model}"]`);
      expect(route.attributes("title")).toContain(`来自 deepseek 1 · 路由 a/${model}`);
      expect(route.attributes("aria-label")).toBe(route.attributes("title"));
      expect(route.attributes("title")).toContain(`上游模型 ${model === "deepseek" ? "deepseek" : "shared-wire"}`);
    }
    await width(495); expect(w.find('svg').exists()).toBe(true);
  });
  it("keeps accepted unavailable history unknown after real App link filtering", async () => {
    const s = liveFixture(); s.data_state = "unavailable"; s.sessions = []; s.recent_requests = []; s.route_stats = [];
    s.counts = { sessions_total: null, requests_retained_total: null }; s.usage_today_utc = null; s.status.inflight_requests = 3;
    const accepted = decodeSnapshot(s), fake = fakeControl(accepted);
    const w = mount(App, { props: { transport: fake.transport, coreIpc: fakeCore().ipc, settingsInvoke: async cmd => cmd === "settings_get" ? { router_path: "/fake/router", config_path: null, state_dir: null } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: "127.0.0.1:8788", token: "missing", config_error: null } } }); wrappers.push(w);
    await flushPromises(); await w.get("nav").findAll("button").find(b => b.text() === "实时路由")!.trigger("click");
    const stat = (key: string) => w.get(`[data-stat="${key}"] b`).text();
    expect([stat("sessions"), stat("reroutes"), stat("errors"), stat("hit")]).toEqual(["未知", "未知", "未知", "—"]);
    await w.get('[data-segment-value="deepseek"]').trigger("click");
    expect([stat("sessions"), stat("reroutes"), stat("errors"), stat("hit")]).toEqual(["未知", "未知", "未知", "—"]);
    expect(w.get('[data-latest]').text()).toContain("请求记录不可用"); expect(w.get('[data-latest]').text()).not.toContain("还没有请求");
    await width(1000);
    expect(w.get('[data-edge="deepseek|a|deepseek"]').attributes('aria-label')).toContain("未知 个会话");
    await w.get('[data-segment-value=""]').trigger("click");
    expect(w.find('[data-live-empty]').exists()).toBe(false); expect(w.get(".live-routing").attributes("data-live-inflight")).toBe("3");
    expect(fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
    expect(fake.calls.filter(c => ["POST", "PUT"].includes(c.init.method ?? "") && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(0);
  });
  it("does not call filtered or truncated request history empty; only ready known-empty means no requests", async () => {
    const s = liveFixture(); s.recent_requests = [request(1)]; s.counts.requests_retained_total = 1;
    const w = setup(decodeSnapshot(s)); await w.get('[data-segment-value="tester"]').trigger("click");
    expect(w.get('[data-latest]').text()).not.toContain("还没有请求");
    expect(w.get('[data-latest]').text()).toContain("最近 50 个请求中没有这条路由的记录");
    s.recent_requests = []; s.truncated.requests = true; await w.setProps({ snapshot: decodeSnapshot(s) });
    expect(w.get('[data-latest]').text()).not.toContain("还没有请求");
    s.truncated.requests = false; s.counts.requests_retained_total = 0; await w.setProps({ snapshot: decodeSnapshot(s) });
    expect(w.get('[data-latest]').text()).toContain("还没有请求");
  });
  it("labels truncated active counts as current-snapshot counts and keeps configured target roles", async () => {
    const s = liveFixture(); s.counts.sessions_total = 100; s.truncated.sessions = true; s.status.inflight_requests = 3;
    const w = setup(decodeSnapshot(s)); await width(1000);
    const edge = w.get('[data-edge="deepseek|a|deepseek"]');
    expect(edge.attributes("aria-label")).toContain("已观测 1 个会话");
    expect(edge.get("title").text()).toBe(edge.attributes("aria-label"));
    await width(759);
    expect(w.get('[data-stat="sessions"] b').text()).toBe("3"); expect(w.get('[data-stat="sessions"]').text()).toBe("3已观测会话");
    expect(w.get('.live-sessions summary').text()).toContain("已观测 3 个"); expect(w.get('table').attributes('aria-label')).toBe("当前快照中的活跃会话列表");
    const deepseekCounts = countParts(w), testerCounts = countParts(w, "tester");
    expect([deepseekCounts.main, deepseekCounts.active, deepseekCounts.requests, deepseekCounts.total]).toEqual(["0", "2", "0", "2"]);
    expect(deepseekCounts.title).toContain("在途 0 会话"); expect(deepseekCounts.title).toContain("在途 0 个请求"); expect(deepseekCounts.title).toContain("近 30 分钟活跃 2 会话"); expect(deepseekCounts.title).toContain("缓存未过期 2 个请求"); expect(deepseekCounts.title).toContain("在途加缓存未过期共 2 个请求");
    expect(w.find('[data-link="deepseek"] [data-link-observed]').exists()).toBe(false);
    expect([testerCounts.main, testerCounts.active, testerCounts.requests, testerCounts.total]).toEqual(["0", "1", "0", "1"]); expect(testerCounts.title).toContain("近 30 分钟活跃 1 会话"); expect(testerCounts.title).toContain("缓存未过期 1 个请求");
    expect(w.get('[data-route="a|deepseek"]').attributes("title")).toContain("来自当前快照：deepseek 1 · tester 1 · 路由 a/deepseek");
    expect(w.get('[data-route="a|deepseek"]').attributes("title")).toContain("A · 当前目标");
    expect(w.get('[data-route="b|deepseek"]').attributes("title")).toContain("B · 上一个目标");
    expect(w.text()).toContain("只显示最近 100 个会话（已截断）");
    await w.get('[data-segment-value="tester"]').trigger("click");
    expect(w.get('[data-stat="sessions"] b').text()).toBe("1"); expect(w.get('[data-stat="sessions"]').text()).toBe("1已观测会话");
    expect(w.findAll('tbody tr')).toHaveLength(1); expect(w.find('[data-live-empty]').exists()).toBe(false);
  });
  it("treats a truncated empty snapshot as observed zero, not a globally empty router", async () => {
    const s = liveFixture(); s.sessions = []; s.counts.sessions_total = 100; s.truncated.sessions = true;
    const w = setup(decodeSnapshot(s));
    expect(w.get('[data-stat="sessions"] b').text()).toBe("0"); expect(w.get('[data-stat="sessions"]').text()).toBe("0已观测会话");
    expect(w.get('.live-sessions summary').text()).toContain("已观测 0 个");
    expect(w.find('[data-live-idle]').exists()).toBe(true);
    expect(w.get('.live-sessions-empty').text()).toBe("当前快照中没有活跃会话。");
    expect(w.find('[data-live-empty]').exists()).toBe(false);
    expect(w.text()).not.toContain("还没有会话。在 OpenCode 里发一条消息，这里就会出现。");
    expect(w.text()).toContain("只显示最近 100 个会话（已截断）");
  });
  it("tray stop paints the shared Core confirmation above an open drawer and preserves modal focus", async () => {
    // Vitest does not apply SFC CSS; apply the actual styles to the mounted DOM for stacking assertions.
    const css = document.createElement("style");
    css.textContent = appStyle + "\n" + liveSource.match(/<style[^>]*>([\s\S]*?)<\/style>/)![1];
    document.head.append(css);
    try {
      const fake = fakeControl(liveFixture()), core = fakeCore(coreState({ kind: "running" }));
      let trayEvent: (event: unknown) => void = () => {};
      const w = mount(App, { attachTo: document.body, props: { transport: fake.transport, coreIpc: core.ipc, trayIpc: { update: async () => {}, listen: async handler => { trayEvent = handler; return () => {}; } }, settingsInvoke: async cmd => cmd === "settings_get" ? { router_path: "/fake/router", config_path: null, state_dir: null } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: "127.0.0.1:8788", token: "missing", config_error: null } } }); wrappers.push(w);
      await flushPromises();
      await w.get("nav").findAll("button").find(b => b.text() === "实时路由")!.trigger("click");
      await w.get('[data-session="000001"]').trigger("click");
      const drawer = w.get('[data-live-drawer]'); expect(document.activeElement).toBe(drawer.element);
      const focused = document.activeElement;
      trayEvent({ kind: "stop" }); await flushPromises();
      const dialog = w.get('[aria-label="确认 Core 操作"]'), backdrop = w.get(".modal-backdrop");
      expect(w.findAll('[aria-modal="true"]')).toHaveLength(1); expect(w.find('[data-live-drawer]').exists()).toBe(true);
      expect(getComputedStyle(backdrop.element).position).toBe("fixed");
      expect(Number(getComputedStyle(backdrop.element).zIndex)).toBeGreaterThan(Number(getComputedStyle(drawer.element).zIndex));
      expect(document.activeElement).toBe(dialog.element);
      await dialog.trigger("keydown", { key: "Tab" }); expect(document.activeElement?.textContent).toBe("确认停止");
      await dialog.trigger("keydown", { key: "Tab", shiftKey: true }); expect(document.activeElement?.textContent).toBe("取消");
      await dialog.trigger("keydown", { key: "Escape" }); await flushPromises();
      expect(w.find(".modal-backdrop").exists()).toBe(false); expect(document.activeElement).toBe(focused);
      expect(w.find('[data-live-drawer]').exists()).toBe(true);
      expect(core.calls.filter(c => c.command === "core_stop")).toHaveLength(0);
      expect(fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
    } finally { css.remove(); }
  });
  it("mounts the real App view with one SSE and retains all C3 navigation", async () => {
    const fake = fakeControl(liveFixture());
    const w = mount(App, { props: { transport: fake.transport, coreIpc: fakeCore().ipc, settingsInvoke: async cmd => cmd === "settings_get" ? { router_path: "/fake/router", config_path: null, state_dir: null } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: "127.0.0.1:8788", token: "missing", config_error: null } } }); wrappers.push(w);
    await flushPromises();
    for (const page of ["实时路由", "提供商", "模型", "运行状态", "设置", "路由", "实时路由"]) {
      await w.get("nav").findAll("button").find(b => (b.attributes("data-page") || b.text()) === page)!.trigger("click"); await flushPromises();
    }
    expect(w.find('[data-live-stage]').exists()).toBe(true); expect(w.text()).not.toContain("临时视图");
    expect(fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
    expect(fake.calls.filter(c => ["POST", "PUT"].includes(c.init.method ?? "") && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(0);
    const calls = fake.calls.length; await vi.advanceTimersByTimeAsync(2000); expect(fake.calls).toHaveLength(calls);
    const next = liveFixture(); next.sequence = "2"; next.recent_requests = [request(1)]; Object.assign(next.recent_requests[0], { decision: "future_decision" }); fake.emit(next); await flushPromises();
    expect(w.get('[data-latest]').text()).toContain("路由决策未知");
    for (const [i, decision] of ["constructor", "__proto__"].entries()) {
      next.sequence = String(i + 3); Object.assign(next.recent_requests[0], { decision }); fake.emit(next); await flushPromises();
      expect(w.get('[data-latest] li:nth-child(2)').text()).toBe("路由决策未知：A · deepseek");
    }
    expect(fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
    expect(fake.calls).toHaveLength(calls);
  });
  it("preserves SVG path and dot identity over unchanged snapshots and local ticks", async () => {
    const s = liveFixture(); s.sessions[0].inflight_requests = 1; s.recent_requests = [request(1, { status: "inflight", finished_at: null })];
    const w = setup(s); await width(1000); await vi.advanceTimersByTimeAsync(1000);
    const path = w.get('[data-edge="deepseek|a|deepseek"] path').element, dot = w.get('[data-session="000001"]').element;
    const held = w.get('[data-dot="held"]').element, place = held.getAttribute("cx");
    const changes: MutationRecord[] = [], observer = new MutationObserver(records => changes.push(...records)); observer.observe(held, { attributes: true });
    const next = structuredClone(s); next.sequence = "2"; next.generated_at = new Date(NOW + 1000).toISOString();
    await w.setProps({ snapshot: next }); await vi.advanceTimersByTimeAsync(1000);
    expect(w.get('[data-edge="deepseek|a|deepseek"] path').element).toBe(path);
    expect(w.get('[data-session="000001"]').element).toBe(dot);
    expect(w.get('[data-dot="held"]').element).toBe(held); expect(held.getAttribute("cx")).toBe(place);
    observer.disconnect(); expect(changes).toHaveLength(0);
  });
  it("uses request identity, not recent-request array index for dot keys", async () => {
    const s = liveFixture(); s.sessions[0].inflight_requests = 2; s.recent_requests = [request(1, { status: "inflight", finished_at: null }), request(2, { status: "inflight", finished_at: null })];
    const w = setup(s); await width(1000); const before = w.findAll('[data-dot]').map(x => x.element);
    s.recent_requests.reverse(); await w.setProps({ snapshot: structuredClone(s) });
    expect(w.findAll('[data-dot]').map(x => x.element)).toEqual(before);
  });
  it("adding another inflight request leaves an existing dot alone", async () => {
    const s = liveFixture(); s.sessions[0].inflight_requests = 1; s.recent_requests = [request(1, { status: "inflight", finished_at: null })];
    const w = setup(s); await width(1000); await vi.advanceTimersByTimeAsync(1000); const dot = w.get('[data-dot]').element, before = dot.getAttribute("cx");
    const b = structuredClone(s); b.sessions[0].inflight_requests = 2; b.recent_requests.push(request(2, { status: "inflight", finished_at: null, started_at: new Date(NOW + 1000).toISOString() })); await w.setProps({ snapshot: b });
    expect(w.findAll('[data-dot]').map(x => x.element)).toContain(dot); expect(dot.getAttribute("cx")).toBe(before);
  });
  it("bounds fallback dots when recent-50 omits ongoing requests and never flies them", async () => {
    const s = liveFixture(); s.sessions[0].inflight_requests = 100000; const w = setup(s); await width(1000);
    expect(w.findAll('[data-dot]')).toHaveLength(MAX_DOTS); expect(w.findAll('[data-dot="held"]')).toHaveLength(MAX_DOTS);
    expect(w.findAll('[data-dot]').filter(d => (d.element as SVGElement).style.display !== "none")).toHaveLength(1);
    const dot = w.get('[data-dot]').element;
    await w.setProps({ snapshot: structuredClone(s) }); expect(w.get('[data-dot]').element).toBe(dot);
    const raf = vi.spyOn(globalThis, "requestAnimationFrame"); await vi.advanceTimersByTimeAsync(1000); expect(raf).not.toHaveBeenCalled();
  });
  it("tracks 50 in-flight requests and collapses only identical waiting circles after their hold", async () => {
    const s = liveFixture(), hash = s.sessions[0].session_hash;
    s.sessions = [session(1, { inflight_requests: 50, last_activity_at: new Date(NOW - 60000).toISOString() })];
    s.recent_requests = Array.from({ length: 50 }, (_, i) => request(i + 1, { session_hash: hash, status: "inflight", finished_at: null, started_at: new Date(NOW - (i + 1) * 100).toISOString() }));
    const w = setup(s); await width(1000);
    expect(countParts(w).requests).toBe("50");
    const visible = () => w.findAll("[data-dot]").filter(d => (d.element as SVGElement).style.display !== "none");
    expect(w.findAll("[data-dot]")).toHaveLength(50);
    // The newest four fly in on entry, each drawn while moving; the 46 waiting dots share one circle.
    expect(visible()).toHaveLength(5);
    await vi.advanceTimersByTimeAsync(1000);
    // Every arrival keeps its own circle for a second, standing in for the older waiting one.
    expect(visible()).toHaveLength(4);
    await vi.advanceTimersByTimeAsync(1000);
    expect(visible()).toHaveLength(1);
  });
  it("keeps both dots drawn while two requests share a start port and then separate", async () => {
    const s = liveFixture(), at = new Date(NOW).toISOString();
    s.sessions = [session(1, { inflight_requests: 1, last_activity_at: new Date(NOW - 60000).toISOString() }), session(2, { provider: "b", inflight_requests: 1, last_activity_at: new Date(NOW - 60000).toISOString() })];
    s.recent_requests = [request(1, { status: "inflight", finished_at: null, started_at: at }), request(2, { status: "inflight", finished_at: null, provider: "b", started_at: at })];
    const w = setup(s); await width(1000);
    const visible = () => w.findAll("[data-dot]").filter(d => (d.element as SVGElement).style.display !== "none");
    expect(visible()).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(1000);
    expect(visible()).toHaveLength(2);
  });
  it("keeps a failure ring and a waiting dot together at the same endpoint", async () => {
    const s = liveFixture(), started = new Date(NOW).toISOString(), hash = s.sessions[0].session_hash;
    s.sessions[0].inflight_requests = 2;
    s.recent_requests = [request(1, { session_hash: hash, status: "inflight", finished_at: null, started_at: started }), request(2, { session_hash: hash, status: "inflight", finished_at: null, started_at: started })];
    const w = setup(s); await width(1000); await vi.advanceTimersByTimeAsync(1000);
    const failed = structuredClone(s);
    failed.recent_requests[0] = request(1, { session_hash: hash, status: "failed", error_code: "upstream_timeout", started_at: started, finished_at: new Date(NOW + 1000).toISOString() });
    await w.setProps({ snapshot: failed });
    const visible = () => w.findAll("[data-dot]").filter(d => (d.element as SVGElement).style.display !== "none");
    expect(visible().map(d => d.attributes("data-dot")).sort()).toEqual(["error", "held"]);
    await vi.advanceTimersByTimeAsync(1000);
    expect(visible().map(d => d.attributes("data-dot"))).toEqual(["held"]);
  });
  it("keeps a newly arrived dot for a second beside an identical waiting dot", async () => {
    const s = liveFixture(), hash = s.sessions[0].session_hash, started = new Date(NOW).toISOString();
    s.sessions[0].inflight_requests = 1;
    s.recent_requests = [request(1, { session_hash: hash, status: "inflight", finished_at: null, started_at: started })];
    const w = setup(s); await width(1000);
    const visible = () => w.findAll("[data-dot]").filter(d => (d.element as SVGElement).style.display !== "none");
    await vi.advanceTimersByTimeAsync(1000);
    expect(visible()).toHaveLength(1);
    const two = structuredClone(s);
    two.sessions[0].inflight_requests = 2;
    two.recent_requests.push(request(2, { session_hash: hash, status: "inflight", finished_at: null, started_at: new Date(NOW + 1000).toISOString() }));
    await w.setProps({ snapshot: two });
    expect(visible()).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(1000);
    expect(visible()).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(1000);
    expect(visible()).toHaveLength(1);
  });
  it("keeps one waiting circle per link color at a shared target card", async () => {
    const s = liveFixture(), active = new Date(NOW - 60000).toISOString(), started = new Date(NOW).toISOString();
    s.sessions = [session(1, { inflight_requests: 1, last_activity_at: active }), session(3, { endpoint: "tester", inflight_requests: 1, last_activity_at: active })];
    s.recent_requests = [
      request(1, { session_hash: s.sessions[0].session_hash, status: "inflight", finished_at: null, started_at: started }),
      request(3, { endpoint: "tester", session_hash: s.sessions[1].session_hash, status: "inflight", finished_at: null, started_at: started }),
    ];
    const w = setup(s); await width(1000); await vi.advanceTimersByTimeAsync(2000);
    const visible = () => w.findAll("[data-dot]").filter(d => (d.element as SVGElement).style.display !== "none");
    expect(visible().map(d => d.attributes("data-edge")).sort()).toEqual(["deepseek|a|deepseek", "tester|a|deepseek"]);
    expect(new Set(visible().map(d => (d.element as SVGElement).style.getPropertyValue("--dot-color"))).size).toBe(2);
  });
  it("stops stale keyboard tooltip when its edge disappears", async () => {
    const s = liveFixture(), w = setup(s); await width(1000);
    await w.get('[data-edge="deepseek|b|deepseek"]').trigger("focus"); expect(w.find('[role="tooltip"]').exists()).toBe(true);
    const next = structuredClone(s); next.sessions[1].last_activity_at = new Date(NOW - 400000).toISOString(); await w.setProps({ snapshot: next });
    expect(w.find('[role="tooltip"]').exists()).toBe(false);
  });
  it("flies a request out and back along its wire, flashing a new target and bumping the route on return", async () => {
    const s = liveFixture(), w = setup(s); await width(1000);
    const started = new Date(NOW).toISOString();
    const out = structuredClone(s); out.sessions[0].provider = "b"; out.sessions[0].inflight_requests = 1; out.recent_requests = [request(1, { provider: "b", started_at: started, finished_at: null, status: "inflight" })];
    await w.setProps({ snapshot: out });
    const dot = w.get('[data-dot]'), edge = w.get('[data-edge="deepseek|b|deepseek"]');
    expect(dot.attributes("data-dot")).toBe("out"); expect(dot.attributes("r")).toBe("4.5"); expect(dot.attributes("data-edge")).toBe("deepseek|b|deepseek"); expect(edge.classes()).toContain("flowing"); expect(w.find('[data-flow="deepseek|b|deepseek"]').exists()).toBe(true);
    expect(w.get('[data-route="b|deepseek"]').classes()).not.toContain("flash");
    await vi.advanceTimersByTimeAsync(450); const x = Number(dot.attributes("cx")); expect(x).toBeGreaterThan(216); expect(x).toBeLessThan(474);
    await vi.advanceTimersByTimeAsync(470); expect(dot.attributes("data-dot")).toBe("held"); expect(Number(dot.attributes("cx"))).toBeCloseTo(474, 0);
    expect(w.get('[data-route="b|deepseek"]').classes()).toContain("flash");
    await vi.advanceTimersByTimeAsync(700); expect(w.get('[data-route="b|deepseek"]').classes()).not.toContain("flash");
    const raf = vi.spyOn(globalThis, "requestAnimationFrame"); await vi.advanceTimersByTimeAsync(1000); expect(raf).not.toHaveBeenCalled(); raf.mockRestore();
    const done = structuredClone(out); done.sessions[0].inflight_requests = 0; done.recent_requests = [request(1, { provider: "b", started_at: started, finished_at: new Date(NOW + 3000).toISOString() })];
    await w.setProps({ snapshot: done });
    expect(dot.attributes("data-dot")).toBe("back"); expect(dot.attributes("r")).toBe("4");
    await vi.advanceTimersByTimeAsync(920); expect(w.find('[data-dot]').exists()).toBe(false); expect(w.get('[data-link="deepseek"]').classes()).toContain("bump");
    expect(w.find('[data-flow]').exists()).toBe(false);
    await vi.advanceTimersByTimeAsync(300); expect(w.get('[data-link="deepseek"]').classes()).not.toContain("bump");
    const idle = vi.spyOn(globalThis, "requestAnimationFrame"); await vi.advanceTimersByTimeAsync(1000); expect(idle).not.toHaveBeenCalled();
  });
  it("shakes the target when a failed request leaves it", async () => {
    const s = liveFixture(); s.sessions[0].inflight_requests = 1; const started = new Date(NOW).toISOString();
    s.recent_requests = [request(1, { status: "inflight", finished_at: null, started_at: started })];
    const w = setup(s); await width(1000); await vi.advanceTimersByTimeAsync(1000);
    const failed = structuredClone(s); failed.sessions[0].inflight_requests = 0; failed.recent_requests = [request(1, { status: "failed", error_code: "upstream_timeout", started_at: started, finished_at: new Date(NOW + 1000).toISOString() })];
    await w.setProps({ snapshot: failed });
    expect(w.get('[data-dot]').attributes("data-dot")).toBe("error"); expect(w.get('[data-route="a|deepseek"]').classes()).toContain("shake");
    await vi.advanceTimersByTimeAsync(450); expect(w.get('[data-route="a|deepseek"]').classes()).not.toContain("shake");
  });
  it("does not replay finished requests on entry, and stops flying when the epoch changes", async () => {
    const s = liveFixture(); s.recent_requests = [request(1, { started_at: new Date(NOW - 1000).toISOString(), finished_at: new Date(NOW).toISOString() })];
    const w = setup(s); await width(1000); expect(w.find('[data-dot]').exists()).toBe(false);
    const fresh = structuredClone(s); fresh.sessions[0].inflight_requests = 1; fresh.recent_requests.push(request(2, { started_at: new Date(NOW).toISOString(), finished_at: null, status: "inflight" }));
    await w.setProps({ snapshot: fresh }); expect(w.get('[data-dot]').attributes("data-dot")).toBe("out");
    const epoch = structuredClone(fresh); epoch.server_epoch = "new"; epoch.sessions[0].inflight_requests = 0; epoch.recent_requests[1] = request(2, { started_at: new Date(NOW).toISOString() });
    await w.setProps({ snapshot: epoch }); expect(w.find('[data-dot]').exists()).toBe(false); expect(w.findAll(".flash")).toHaveLength(0);
  });
  it("ends a dot whose wire a filter removes, and shows its still-running request as waiting when the filter is cleared", async () => {
    const s = liveFixture(); s.sessions[0].inflight_requests = 1; s.recent_requests = [request(1, { status: "inflight", finished_at: null, started_at: new Date(NOW).toISOString() })];
    const w = setup(s); await width(1000); expect(w.findAll('[data-dot]')).toHaveLength(1);
    await w.get('[data-segment-value="tester"]').trigger("click"); expect(w.find('[data-dot]').exists()).toBe(false);
    await w.get('[data-segment-value=""]').trigger("click"); expect(w.get('[data-dot]').attributes("data-dot")).toBe("held");
  });
  it("restarts from the snapshot after a hidden window instead of replaying", async () => {
    const s = liveFixture(); s.sessions[0].inflight_requests = 1; const started = new Date(NOW).toISOString(); s.recent_requests = [request(1, { status: "inflight", finished_at: null, started_at: started })];
    const w = setup(s); await width(1000);
    const raf = vi.spyOn(globalThis, "requestAnimationFrame");
    Object.defineProperty(document, "hidden", { configurable: true, value: true }); document.dispatchEvent(new Event("visibilitychange"));
    raf.mockClear(); await vi.advanceTimersByTimeAsync(3000); expect(raf).not.toHaveBeenCalled();
    const later = structuredClone(s); later.sessions[0].inflight_requests = 0; later.recent_requests = [request(1, { started_at: started, finished_at: new Date(NOW + 2000).toISOString() })];
    await w.setProps({ snapshot: later });
    Object.defineProperty(document, "hidden", { configurable: true, value: false }); document.dispatchEvent(new Event("visibilitychange")); await nextTick();
    expect(w.find('[data-dot]').exists()).toBe(false);
  });
  it("reduced motion keeps a still dot for a request in flight, removes it at the end, and never bumps or flashes", async () => {
    const s = liveFixture(); s.sessions[0].inflight_requests = 1; const started = new Date(NOW).toISOString(); s.recent_requests = [request(1, { status: "inflight", finished_at: null, started_at: started })];
    const w = setup(s); await width(1000); expect(w.get('[data-dot]').attributes("data-dot")).toBe("out");
    await reduce(true); expect(w.attributes("class")).toContain("reduced"); expect(w.get('[data-dot]').attributes("data-dot")).toBe("held");
    const raf = vi.spyOn(globalThis, "requestAnimationFrame"); await vi.advanceTimersByTimeAsync(1000); expect(raf).not.toHaveBeenCalled();
    const moved = structuredClone(s); moved.sessions[0].provider = "b"; await w.setProps({ snapshot: moved });
    expect(w.find('[data-row-route="b|deepseek"] [data-session="000001"]').exists()).toBe(true);
    const done = structuredClone(moved); done.sessions[0].inflight_requests = 0; done.recent_requests = [request(1, { started_at: started, finished_at: new Date(NOW + 1000).toISOString() })];
    await w.setProps({ snapshot: done }); expect(w.find('[data-dot]').exists()).toBe(false);
    await vi.advanceTimersByTimeAsync(1000); expect(w.findAll(".flash, .bump, .shake")).toHaveLength(0);
    expect(raf).not.toHaveBeenCalled();
  });
  it("cleans every timer and frame on unmount", async () => {
    const s = liveFixture(); s.sessions[0].inflight_requests = 1; s.recent_requests = [request(1, { status: "inflight", finished_at: null, started_at: new Date(NOW).toISOString() })];
    const w = setup(s); await width(1000); expect(vi.getTimerCount()).toBeGreaterThan(0);
    w.unmount(); wrappers.pop(); expect(vi.getTimerCount()).toBe(0);
  });
  it("filter projects table, dots, drawer, route border, counts and latest request together", async () => {
    const s = liveFixture(); s.recent_requests = [request(1, { decision: "follow_selection" }), request(3, { endpoint: "tester", started_at: new Date(NOW - 1).toISOString() })];
    const w = setup(s); await w.get('[data-session="000001"]').trigger("click"); expect(w.find('[data-live-drawer]').exists()).toBe(true);
    await w.get('[data-segment-value="tester"]').trigger("click"); expect(w.find('[data-live-drawer]').exists()).toBe(false);
    expect(w.findAll('[data-session]')).toHaveLength(1); expect(w.get('tbody').text()).toContain("000003");
    expect(w.get('[data-latest]').text()).toContain("tester 的会话 000003"); expect(w.get('[data-stat="reroutes"] b').text()).toBe("0");
    expect(w.get('.live-sentence').text()).toBe("tester 在用 A。");
  });
  it("shows in-flight/active sessions plus a separate in-flight request count, with distinct labels", async () => {
    const s = liveFixture(), activeAt = new Date(NOW - 60000).toISOString();
    const one = session(1, { inflight_requests: 2, last_activity_at: activeAt }), three = session(3, { inflight_requests: 1, last_activity_at: activeAt });
    s.sessions = [one, three, session(4, { last_activity_at: activeAt }), session(5, { last_activity_at: activeAt }), session(6, { last_activity_at: activeAt })];
    s.recent_requests = [request(1, { session_hash: one.session_hash, status: "inflight", finished_at: null }), request(2, { session_hash: one.session_hash, status: "inflight", finished_at: null }), request(3, { session_hash: three.session_hash, status: "inflight", finished_at: null })];
    const w = setup(decodeSnapshot(s)); await width(1000);
    const link = w.get('[data-link="deepseek"]'), counts = countParts(w);
    expect([counts.main, counts.active, counts.requests, counts.total]).toEqual(["2", "5", "3", "6"]);
    expect(counts.active).not.toBe(counts.requests);
    expect(counts.title).toContain("在途 2 会话"); expect(counts.title).toContain("近 30 分钟活跃 5 会话"); expect(counts.title).toContain("在途 3 个请求"); expect(counts.title).toContain("缓存未过期 3 个请求"); expect(counts.title).toContain("在途加缓存未过期共 6 个请求");
    expect(counts.title).toContain("斜杠前为当前在途请求数"); expect(counts.title).toContain(String(MAX_DOTS)); expect(counts.title).toContain("重叠处每种颜色和状态各留一个");
    expect(counts.root.get(".live-link-count-value").attributes("aria-label")).toBe(counts.title);
    expect(link.find('[data-link-stat="active"]').exists()).toBe(false);
    expect(link.find('[data-link-observed]').exists()).toBe(false);
    expect(w.findAll('[data-session-inflight]').map(n => n.text())).toEqual(["在途 2 请求", "在途 1 请求"]);
  });
  it("keeps card and summary counts on the same configured endpoint scope", async () => {
    const s = liveFixture(), removed = session(4, { endpoint: "removed" });
    s.sessions = [session(1, { inflight_requests: 1, last_activity_at: new Date(NOW - 60000).toISOString() })];
    s.recent_requests = [request(4, { endpoint: "removed", session_hash: removed.session_hash, status: "inflight", finished_at: null })];
    const w = setup(decodeSnapshot(s)); await width(1000);
    const check = () => {
      const counts = countParts(w);
      expect([counts.main, counts.active, counts.requests, counts.total]).toEqual(["1", "1", "1", "1"]);
      expect(counts.title).toContain("在途 1 会话"); expect(counts.title).toContain("在途 1 个请求"); expect(counts.title).toContain("缓存未过期 0 个请求");
      expect(w.get('[data-stat="sessions"] b').text()).toBe("1");
      expect(w.find('[data-live-unrecorded]').exists()).toBe(false);
    };
    check();
    await w.get('[data-segment-value="deepseek"]').trigger("click");
    check();
  });
  it("keeps the cache side of the request pair unknown when the provider TTL is unknown", async () => {
    const s = liveFixture(); s.providers = [];
    s.sessions = [session(1, { last_activity_at: new Date(NOW - 60000).toISOString() })];
    const w = setup(s); await width(1000);
    const requests = w.get('[data-link="deepseek"] [data-link-requests]');
    expect([requests.get(".live-link-count-requests").text(), requests.get(".live-link-count-total").text()]).toEqual(["0", "?"]);
    expect(requests.attributes("title")).toContain("缓存未过期请求数未知");
    expect(w.get('[data-link="deepseek"] [data-link-stat="inflight"]').attributes("title")).toContain("近 30 分钟活跃 1 会话");
  });
  it("notes in-flight sessions that only exist in the request window", async () => {
    const s = liveFixture(); s.sessions = [session(1, { inflight_requests: 1, last_activity_at: new Date(NOW - 60000).toISOString() })];
    s.recent_requests = [request(2, { status: "inflight", finished_at: null })];
    const w = setup(decodeSnapshot(s)); await width(1000);
    const counts = countParts(w);
    expect([counts.main, counts.active, counts.requests, counts.total]).toEqual(["2", "2", "2", "2"]);
    expect(counts.title).toContain("在途 2 会话"); expect(counts.title).toContain("在途 2 个请求"); expect(counts.title).toContain("缓存未过期 0 个请求");
    expect(w.get('[data-live-unrecorded]').text()).toContain("另有 1 个在途会话");
    expect(w.findAll('tbody tr')).toHaveLength(1);
  });
  it("keeps 100 observed in-flight counts while the animation still caps at MAX_DOTS dots", async () => {
    const s = liveFixture();
    s.sessions = Array.from({ length: 100 }, (_, i) => session(i + 1, { inflight_requests: 1, last_activity_at: new Date(NOW - 60000).toISOString() }));
    s.recent_requests = Array.from({ length: 50 }, (_, i) => request(i + 1, { status: "inflight", finished_at: null }));
    s.truncated.sessions = true; s.truncated.requests = true; s.counts.sessions_total = 250;
    const w = setup(decodeSnapshot(s)); await width(1000);
    const counts = countParts(w);
    expect([counts.main, counts.active, counts.requests, counts.total]).toEqual(["100", "100", "100", "100"]);
    expect(counts.title).toContain("在途 100 会话"); expect(counts.title).toContain("在途 100 个请求"); expect(counts.title).toContain("缓存未过期 0 个请求");
    expect(w.findAll('[data-dot]')).toHaveLength(MAX_DOTS);
  });
  it("the session table opens the drawer with 6 chars only and session recent-50 metrics", async () => {
    const s = liveFixture(); s.recent_requests = [request(1), request(4, { session_hash: s.sessions[0].session_hash })];
    const w = setup(s); expect(w.get('[data-session="000001"]').element.tagName).toBe("BUTTON"); await w.get('[data-session="000001"]').trigger("click");
    const drawer = w.get('[data-live-drawer]'); expect(drawer.text()).toContain("会话 000001"); expect(drawer.text()).toContain("缓存 50%");
    expect(drawer.text()).toContain("创建时间"); expect(drawer.text()).toContain("最近活动"); expect(drawer.findAll('li')).toHaveLength(2);
    expect(w.html()).not.toContain(s.sessions[0].session_hash); expect(w.html()).not.toContain("FAKE_KEY");
    await drawer.trigger("keydown", { key: "Escape" }); expect(w.find('[data-live-drawer]').exists()).toBe(false);
    await w.get('tbody button').trigger("click"); expect(w.get('[data-live-drawer]').text()).toContain("000001");
  });
  it("edge tooltip works on keyboard focus", async () => {
    const s = liveFixture(), w = setup(s); await width(1000);
    const edge = w.get('[data-edge="deepseek|b|deepseek"]'); await edge.trigger("focus");
    expect(w.get('[role="tooltip"]').text()).toContain("1 个会话"); expect(w.get('[role="tooltip"]').text()).toContain("缓存 —");
  });
  it("keeps raw request codes in the last line of session details instead of the latest summary", async () => {
    const s = liveFixture(); s.recent_requests = [request(1, { decision: "future_decision", status: "failed", error_code: "future_error", upstream_status: 599 })];
    const w = setup(s);
    expect(w.get('[data-latest]').text()).toContain("路由决策未知");
    expect(w.get('[data-latest]').text()).toContain("其他错误");
    for (const raw of ["future_decision", "future_error", "599", s.recent_requests[0].request_id]) expect(w.text()).not.toContain(raw);
    await w.get('[data-session="000001"]').trigger("click");
    const item = w.get('[data-live-drawer] li'), raw = item.get('small code');
    expect(raw.text()).toContain("decision=future_decision");
    expect(raw.text()).toContain("error_code=future_error");
    expect(raw.text()).toContain("upstream_status=599");
    expect(item.element.textContent?.trim().endsWith(raw.text())).toBe(true);
  });
  it("every card shows its own cache and speed as value-only badges; target cards word only problems, never activity", async () => {
    const s = liveFixture(); s.route_stats = [stats(), stats({ endpoint: "tester", prompt_tokens: 100, cached_tokens: 80, speed_output_tokens: 30 })];
    s.sessions[0].inflight_requests = 1; s.recent_requests = [request(1, { status: "inflight", finished_at: null })];
    const w = setup(s); await width(1000);
    const badges = (selector: string) => w.get(selector).findAll("[data-metric]").map(n => n.text());
    const counts = countParts(w);
    expect([counts.main, counts.active, counts.requests, counts.total]).toEqual(["1", "2", "1", "2"]);
    expect(counts.title).toContain("在途 1 会话"); expect(counts.title).toContain("近 30 分钟活跃 2 会话"); expect(counts.title).toContain("在途 1 个请求"); expect(counts.title).toContain("缓存未过期 1 个请求"); expect(counts.title).toContain("在途加缓存未过期共 2 个请求");
    expect(badges('[data-link="deepseek"]')).toEqual(["10 tok/s", "20%"]); expect(badges('[data-link="tester"]')).toEqual(["30 tok/s", "80%"]);
    expect(badges('[data-route="a|deepseek"]')).toEqual(["20 tok/s", "50%"]); expect(badges('[data-route="b|deepseek"]')).toEqual(["— tok/s", "—"]);
    expect(w.get('[data-route="a|deepseek"] [data-metric="hit"]').attributes("title")).toContain("缓存命中率");
    for (const route of w.findAll("[data-route]")) { expect(route.text()).not.toMatch(/回答|缓存|当前目标|上一个目标|候选/); expect(route.find(".live-route-status").exists()).toBe(false); }
    expect(w.get('[data-route="a|deepseek"]').classes()).toContain("current"); expect(w.get('[data-route="a|deepseek"]').attributes("title")).toContain("A · 当前目标");
    expect(w.findAll("[data-dot]")).toHaveLength(1); expect(w.find("[data-route] .live-dot").exists()).toBe(false);
    expect(w.get('[data-row-link="deepseek"][data-row-route="a|deepseek"]').attributes("data-row-state")).toBe("busy");
    expect(w.find("[data-route] .live-mark").exists()).toBe(false); expect(w.find("[data-route] h2").exists()).toBe(false);
    expect(w.find(".live-legend").exists()).toBe(false); expect(w.find(".live-count").exists()).toBe(false);
    expect(w.get('.live-sentence').text()).toBe("deepseek 和 tester 都在用 A；deepseek 有 1 个会话还留在 B，等这一轮结束再切过去。");
    expect(w.findAll('[data-summary] [data-stat]').map(n => n.text())).toEqual(["3会话", "0改道", "0出错", "50%缓存命中"]);
    expect(w.get('.live-sessions').element.hasAttribute("open")).toBe(false); expect(w.findAll('tbody tr')).toHaveLength(3);
  });
  it("latest request has three real lines with decision, TTFT, speed and cache; unknown decisions are text", async () => {
    const s = liveFixture(); s.recent_requests = [request(1, { decision: "cache_expired", turn: "continuation" })]; s.route_stats = [stats()];
    const w = setup(s); const lines = w.get('[data-latest]').findAll('li'); expect(lines).toHaveLength(3);
    expect(lines[0].text()).toContain("续请求（工具调用之后）"); expect(lines[1].text()).toContain("但缓存已过期，改走当前目标");
    expect(lines[2].text()).toContain("首 token"); expect(lines[2].text()).toContain("20 / 40 token（50%）");
    Object.assign(s.recent_requests[0], { decision: "future_decision" }); await w.setProps({ snapshot: structuredClone(s) }); expect(w.get('[data-latest]').text()).toContain("路由决策未知");
    Object.assign(s.recent_requests[0], { status: "inflight", finished_at: null }); await w.setProps({ snapshot: structuredClone(s) }); expect(w.get('[data-latest]').text()).toContain("不显示实时 tok/s");
  });
  it("empty/truncated/earlier/unknown stats are explicit and not fabricated", async () => {
    const s = liveFixture(); s.sessions.push(session(4, { last_activity_at: new Date(NOW - 1800001).toISOString() })); s.counts.sessions_total = 20; s.truncated.sessions = true; s.truncated.route_stats = true;
    const w = setup(s); expect(w.get('[data-stat="sessions"] b').text()).toBe("3"); expect(w.get('[data-stat="sessions"]').text()).toBe("3已观测会话"); expect(w.text()).toContain("只显示最近 100 个会话"); expect(w.text()).toContain("窗口统计已截断");
    s.sessions = []; s.counts.sessions_total = 0; s.truncated.sessions = false; await w.setProps({ snapshot: structuredClone(s) }); expect(w.text()).toContain("还没有会话。在 OpenCode 里发一条消息，这里就会出现。");
    s.data_state = "unavailable"; await w.setProps({ snapshot: structuredClone(s) }); expect(w.text()).toContain("窗口统计 / 请求统计未知");
    expect(w.find('[data-live-empty]').exists()).toBe(false); expect(w.get('[data-stat="sessions"] b').text()).toBe("未知"); expect(w.get('[data-stat="sessions"]').text()).toBe("未知会话");
    const unknownCounts = countParts(w);
    expect([unknownCounts.main, unknownCounts.active, unknownCounts.requests, unknownCounts.total]).toEqual(["?", "?", "?", "?"]);
    expect(unknownCounts.title).toContain("在途会话数未知"); expect(unknownCounts.title).toContain("在途请求数未知"); expect(unknownCounts.title).toContain("缓存未过期请求数未知"); expect(unknownCounts.title).toContain("近 30 分钟活跃会话数未知");
    expect(w.find('[data-link-observed]').exists()).toBe(false); expect(w.get('[data-route="a|deepseek"]').attributes("title")).toContain("会话数未知");
  });
  it("drawer countdown stops ONLY local clock when hidden, resumes once, removes resources on unmount", async () => {
    const w = setup(); await w.get('[data-session="000001"]').trigger("click"); const start = w.get('[data-cache-left]').text();
    // jsdom schedules a zero-delay selectionchange when the drawer receives focus.
    await vi.advanceTimersByTimeAsync(0);
    expect(vi.getTimerCount()).toBe(1); await vi.advanceTimersByTimeAsync(1000); expect(w.get('[data-cache-left]').text()).not.toBe(start);
    Object.defineProperty(document, "hidden", { configurable: true, value: true }); document.dispatchEvent(new Event("visibilitychange")); await nextTick();
    expect(vi.getTimerCount()).toBe(0); const paused = w.get('[data-cache-left]').text(); await vi.advanceTimersByTimeAsync(2000); expect(w.get('[data-cache-left]').text()).toBe(paused);
    Object.defineProperty(document, "hidden", { configurable: true, value: false }); document.dispatchEvent(new Event("visibilitychange")); document.dispatchEvent(new Event("visibilitychange")); await nextTick();
    expect(vi.getTimerCount()).toBe(1); expect(w.get('[data-cache-left]').text()).not.toBe(paused);
    w.unmount(); wrappers.pop(); expect(vi.getTimerCount()).toBe(0); expect(disconnects.get(resize)).toBe(1); expect([...disconnects.values()].every(n => n > 0)).toBe(true);
    document.dispatchEvent(new Event("visibilitychange")); motion.dispatchEvent(new Event("change")); expect(vi.getTimerCount()).toBe(0);
  });
});

// T32 cold consumer: the optional Snapshot.allocation_waiting collection is a
// read-only pre-owner projection. It is shown beside sessions/requests but is
// not counted as a bound session, exposes no provider/TTL/usage/history action,
// and keeps truncated/absent collections explicit.
describe("allocation waiting collection", () => {
  const nanos = "2026-11-12T10:00:00.000000001Z";
  const waiting = (i = 1, overrides: Record<string, unknown> = {}) => ({
    request_id: i.toString(16).padStart(32, "0"),
    session_hash: `${i.toString(16).padStart(6, "0")}${"a".repeat(58)}`,
    endpoint: "deepseek",
    model: "deepseek",
    received_at: nanos,
    allocation: {
      state: "waiting_capacity", scope: "allocation", reason: "initial",
      path: null, attempts: [], waits: [{ attempt: 1, kind: "capacity", elapsed_ms: "12" }],
      revision: String(i), generation: "9",
    },
    ...overrides,
  });
  const withWaiting = (items: unknown[], truncated = false, base: () => object = () => structuredClone(liveFixture())) => {
    const raw: Record<string, unknown> = { ...base() };
    raw.allocation_waiting = { items, truncated };
    return decodeSnapshot(raw);
  };
  const coldEmpty = (): Record<string, unknown> => {
    const raw: Record<string, unknown> = { ...structuredClone(liveFixture()) };
    raw.sessions = []; raw.recent_requests = []; raw.route_stats = [];
    raw.counts = { sessions_total: 0, requests_retained_total: 0 };
    return raw;
  };

  it("shows a cold wait before any DB row exists, and stops calling the empty view empty", async () => {
    // Zero durable rows: no session, no recent request, only the pre-owner wait.
    const raw: Record<string, unknown> = { ...structuredClone(liveFixture()) };
    raw.sessions = []; raw.recent_requests = []; raw.route_stats = [];
    raw.counts = { sessions_total: 0, requests_retained_total: 0 };
    raw.allocation_waiting = { items: [waiting(1)], truncated: false };
    const w = setup(decodeSnapshot(raw));
    expect(w.find("[data-live-empty]").exists()).toBe(false);
    expect(w.text()).not.toContain("还没有会话。在 OpenCode 里发一条消息，这里就会出现。");
    expect(w.text()).not.toContain("还没有请求。");
    const panel = w.get("[data-allocation-waiting]");
    expect(panel.text()).toContain("本地容量等待／尚未分配");
    expect(panel.text()).toContain("deepseek");
    expect(w.get('[data-wait-row="1"]').text()).toContain("deepseek");
    // Frozen identity only: the row carries no provider binding, TTL countdown,
    // usage or clickable history action — the panel only disclaims them.
    const row = w.get('[data-wait-row="1"]');
    expect(row.text()).not.toContain("提供商");
    expect(row.text()).not.toContain("缓存");
    expect(row.text()).not.toContain("token");
    expect(row.find("button").exists()).toBe(false);
    expect(row.find("[data-wait-provider]").exists()).toBe(false);
    expect(row.find("[data-wait-detail]").exists()).toBe(false);
    expect(w.get('[data-stat="sessions"]').text()).toBe("0会话");
    expect(w.get('[data-wait-metadata]').text()).toContain("本地容量");
  });

  it("keeps absent and known-empty collections distinct, without inventing an empty claim", async () => {
    const absent = setup(decodeSnapshot(coldEmpty()));
    expect(absent.find("[data-allocation-waiting]").exists()).toBe(false);
    expect(absent.find("[data-live-empty]").exists()).toBe(true);
    // A present empty collection is a known "no wait", and the ordinary empty
    // state still applies because nothing is actually waiting.
    const known = setup(withWaiting([], false, coldEmpty));
    const panel = known.get("[data-allocation-waiting]");
    expect(panel.attributes("data-waiting-truncated")).toBe("false");
    expect(known.get("[data-waiting-empty]").text()).toContain("当前没有在本地容量等待的请求");
    expect(known.find("[data-live-empty]").exists()).toBe(true);
    expect(panel.text()).toContain("只读观察");
  });

  it("moves a single request from the wait collection into the durable rows without a ghost or a write", async () => {
    // Core hands the request over once it commits: the collection no longer
    // carries the request_id and the durable session/request rows own it. The
    // page only re-renders the new snapshot; it never merges, writes or
    // fabricates the missing side.
    const raw: Record<string, unknown> = { ...structuredClone(liveFixture()) };
    raw.sessions = []; raw.recent_requests = []; raw.counts = { sessions_total: 0, requests_retained_total: 0 };
    raw.allocation_waiting = { items: [waiting(1)], truncated: false };
    const w = setup(decodeSnapshot(raw));
    expect(w.findAll("[data-wait-row]")).toHaveLength(1);
    const committed: Record<string, unknown> = structuredClone(raw);
    committed.allocation_waiting = { items: [], truncated: false };
    committed.sessions = [session(1)];
    committed.recent_requests = [request(1)];
    committed.counts = { sessions_total: 1, requests_retained_total: 1 };
    await w.setProps({ snapshot: decodeSnapshot(committed) });
    expect(w.findAll("[data-wait-row]")).toHaveLength(0);
    expect(w.get("[data-waiting-empty]").text()).toContain("当前没有在本地容量等待的请求");
    expect(w.findAll("[data-row-link='deepseek']")).toHaveLength(1);
    expect(w.find("[data-live-empty]").exists()).toBe(false);
    expect(w.find("[data-live-drawer]").exists()).toBe(false);
  });

  it("labels bound, waiting and invalidation from the session's decoded observation", async () => {
    const s = liveFixture(); s.sessions = [session(1, { allocation: {
      state: "bound", scope: "allocation", reason: "http_failover", path: {
        source: [{ kind: "route", index: 0 }],
        nodes: [{ node_key: "route[0]/group:alloc", group_id: "alloc", member: { kind: "provider", id: "a" }, rule_epoch: "3", binding_revision: "7" }],
      },
      attempts: [{ number: 1, scope: "allocation", path: {
        source: [{ kind: "route", index: 0 }],
        nodes: [{ node_key: "route[0]/group:alloc", group_id: "alloc", member: { kind: "provider", id: "a" }, rule_epoch: "3", binding_revision: "7" }],
      } }],
      waits: [{ attempt: 1, kind: "upstream_429", elapsed_ms: "0" }, { attempt: 2, kind: "capacity", elapsed_ms: null }],
      revision: "5", generation: "9",
    } })];
    const w = setup(decodeSnapshot(s));
    await w.get('[data-session="000001"]').trigger("click");
    const obs = w.get("[data-live-drawer]").get("[data-allocation-observation]");
    expect(obs.attributes("data-observation-state")).toBe("bound");
    expect(obs.attributes("data-observation-confirmed")).toBe("true");
    expect(obs.text()).toContain("已确认路径");
    expect(obs.text()).toContain("提供商成员 a");
    expect(obs.text()).toContain("HTTP 故障转移");
    expect(obs.get('[data-wait="upstream_429"]').text()).toContain("上游 429 等待");
    expect(obs.get('[data-wait-elapsed="unknown"]').text()).toContain("时长未知");
    expect(obs.text()).not.toContain("已换成功");

    const pending = liveFixture();
    pending.sessions = [{ ...session(1), allocation: { ...s.sessions[0]!.allocation!, state: "finalize_pending" } }];
    await w.setProps({ snapshot: decodeSnapshot(pending) });
    const still = w.get("[data-live-drawer]").get("[data-allocation-observation]");
    expect(still.attributes("data-observation-confirmed")).toBe("false");
    expect(still.text()).toContain("终态尚未确认");
    expect(still.text()).not.toContain("已换成功");

    const invalid = liveFixture();
    invalid.sessions = [{ ...session(1), allocation: { ...s.sessions[0]!.allocation!, state: "invalidated", reason: "member_removed", path: null } }];
    await w.setProps({ snapshot: decodeSnapshot(invalid) });
    const gone = w.get("[data-live-drawer]").get("[data-allocation-observation]");
    expect(gone.attributes("data-observation-confirmed")).toBe("false");
    expect(gone.text()).toContain("所选成员已移除");
    expect(gone.text()).not.toContain("已绑定");
  });

  it("does not present an unavailable collection as an empty one", () => {
    const s = decodeSnapshot(liveFixture());
    expect(s).not.toHaveProperty("allocation_waiting");
    const w = setup(s);
    expect(w.find("[data-allocation-waiting]").exists()).toBe(false);
    expect(w.text()).not.toContain("当前没有在本地容量等待的请求");
  });

  it("flags a truncated 50-item projection instead of presenting it as complete", () => {
    const items = Array.from({ length: 50 }, (_, i) => waiting(i + 1, {
      // One instant with ascending request_id is the strict producer order.
      received_at: nanos,
      request_id: (i + 1).toString(16).padStart(32, "0"),
    }));
    const raw: Record<string, unknown> = { ...structuredClone(liveFixture()), allocation_waiting: { items, truncated: true } };
    const w = setup(decodeSnapshot(raw));
    expect(w.findAll("[data-wait-row]")).toHaveLength(50);
    expect(w.get("[data-allocation-waiting]").attributes("data-waiting-truncated")).toBe("true");
    expect(w.get("[data-waiting-truncated-chip]").text()).toBe("已截断");
    expect(w.get("[data-waiting-truncated-note]").text()).toContain("未列出的等待未知");
    expect(w.get("[data-stat='sessions']").text()).toBe("3会话");
  });
});
