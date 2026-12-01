// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { h, nextTick } from "vue";
import GroupList from "../src/components/GroupList.vue";
import GroupRow from "../src/components/GroupRow.vue";
import StatMetric from "../src/components/StatMetric.vue";
import SegmentedControl from "../src/components/SegmentedControl.vue";
import CheckRow from "../src/components/CheckRow.vue";
import RouteTag from "../src/components/RouteTag.vue";
import StatusTag from "../src/components/StatusTag.vue";
import { joinSentence, serviceLightSentences } from "../src/control/display";

const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); document.body.replaceChildren(); });
const options = [
  { value: "all", label: "全部" },
  { value: "attention", label: "需要关注 2" },
  { value: "success", label: "成功" },
  { value: "blocked", label: "不可用", disabled: true },
];

describe("shared grouped rows", () => {
  it("provides a labelled group and preserves root attributes for callers", () => {
    const w = mount(GroupList, { props: { label: "服务状态" }, attrs: { class: "service-group", "data-test": "core" }, slots: { default: () => h(GroupRow, { title: "Core", sentence: "运行中", id: "core-summary" }) } }); wrappers.push(w);
    expect(w.attributes("aria-label")).toBe("服务状态");
    expect(w.classes()).toContain("service-group");
    expect(w.get("#core-summary").text()).toBe("Core运行中");
  });
  it("uses a button with an expansion state only when the row is clickable", async () => {
    const w = mount(GroupRow, { props: { clickable: true, expanded: false, title: "Core", sentence: "连接正常" }, attrs: { "aria-controls": "core-details" } }); wrappers.push(w);
    expect(w.element.tagName).toBe("BUTTON");
    expect(w.attributes("type")).toBe("button");
    expect(w.attributes("aria-expanded")).toBe("false");
    expect(w.attributes("aria-controls")).toBe("core-details");
    await w.trigger("click");
    expect(w.emitted("activate")).toHaveLength(1);
    await w.setProps({ expanded: true, disabled: true });
    expect(w.attributes("aria-expanded")).toBe("true");
    expect((w.element as HTMLButtonElement).disabled).toBe(true);
    await w.trigger("click");
    expect(w.emitted("activate")).toHaveLength(1);
  });
  it("keeps trailing controls outside a row button and disables the whole static row when requested", async () => {
    const w = mount(GroupRow, { props: { leadingSize: "logo" }, slots: {
      leading: () => h("span", "C"), title: () => h("strong", "Core"),
      sentence: () => "运行中 · 本机", trailing: () => h("button", { type: "button" }, "停止"),
    } }); wrappers.push(w);
    expect(w.element.tagName).toBe("DIV");
    expect(w.findAll("button")).toHaveLength(1);
    expect(w.attributes("aria-expanded")).toBeUndefined();
    expect(w.get(".foundation-row-leading").attributes("data-size")).toBe("logo");
    await w.get("button").trigger("click");
    expect(w.emitted("activate")).toBeUndefined();
    await w.setProps({ disabled: true });
    expect(w.attributes("aria-disabled")).toBe("true");
    expect(w.attributes("inert")).toBeDefined();
  });
});

describe("metric values", () => {
  it.each([null, undefined, NaN, Infinity, ""])("keeps unknown %s distinct from zero", value => {
    const w = mount(StatMetric, { props: { value, label: "请求数", detail: "今日" } }); wrappers.push(w);
    expect(w.get(".foundation-metric-value").text()).toBe("未知");
    expect(w.text()).toContain("请求数");
    expect(w.text()).toContain("今日");
  });
  it.each([0, "0", "12.5k"])("preserves a valid display value %s", value => {
    const w = mount(StatMetric, { props: { value, label: "请求数" } }); wrappers.push(w);
    expect(w.get(".foundation-metric-value").text()).toBe(String(value));
    expect(w.find(".foundation-metric-detail").exists()).toBe(false);
  });
});

describe("controlled segmented filters", () => {
  it("exposes reachable pressed buttons and emits one changed selection without changing the controlled value", async () => {
    const w = mount(SegmentedControl, { props: { modelValue: "all", label: "请求筛选", options } }); wrappers.push(w);
    expect(w.attributes("role")).toBe("group");
    expect(w.attributes("aria-label")).toBe("请求筛选");
    const buttons = w.findAll("button");
    expect(buttons.map(b => b.attributes("aria-pressed"))).toEqual(["true", "false", "false", "false"]);
    expect(buttons.every(b => b.attributes("tabindex") !== "-1")).toBe(true);
    await buttons[0].trigger("click");
    await buttons[1].trigger("click");
    expect(w.emitted("update:modelValue")).toEqual([["attention"]]);
    expect(buttons[0].attributes("aria-pressed")).toBe("true");
    await w.setProps({ modelValue: "attention" });
    expect(buttons[1].attributes("aria-pressed")).toBe("true");
    await buttons[3].trigger("click");
    expect(w.emitted("update:modelValue")).toHaveLength(1);
    await w.setProps({ disabled: true });
    expect(buttons.every(b => (b.element as HTMLButtonElement).disabled)).toBe(true);
    await buttons[2].trigger("click");
    expect(w.emitted("update:modelValue")).toHaveLength(1);
  });
  it("lays more than six options out as buttons that wrap instead of falling back to a select", async () => {
    const many = [...options, ...["一", "二", "三", "四"].map(n => ({ value: n, label: `路由${n}` }))];
    const w = mount(SegmentedControl, { props: { modelValue: "all", label: "路由筛选", options: many } }); wrappers.push(w);
    expect(w.find("select").exists()).toBe(false);
    expect(w.findAll("button")).toHaveLength(8);
    await w.get('[data-segment-value="三"]').trigger("click");
    expect(w.emitted("update:modelValue")).toEqual([["三"]]);
  });
  it("binds each option's own attributes without letting them replace the control's", () => {
    const w = mount(SegmentedControl, { props: { modelValue: "now", label: "时间", options: [
      { value: "now", label: "现在", attrs: { "data-view": "now", "data-segment-value": "forged" } },
      { value: "next", label: "之后", disabled: true, attrs: { "data-view": "next", title: "需要 v3" } },
    ] } }); wrappers.push(w);
    expect(w.get('[data-view="now"]').attributes("data-segment-value")).toBe("now");
    expect(w.get('[data-view="next"]').attributes("title")).toBe("需要 v3");
  });
  it("sizes the control with md by default and sm on request", async () => {
    const w = mount(SegmentedControl, { props: { modelValue: "all", label: "大小", options } }); wrappers.push(w);
    expect(w.attributes("data-size")).toBe("md");
    await w.setProps({ size: "sm" });
    expect(w.attributes("data-size")).toBe("sm");
  });
  it("draws the optional swatch before the label and leaves other options plain", () => {
    const w = mount(SegmentedControl, { props: { modelValue: "blue", label: "强调色", options: [
      { value: "blue", label: "蓝", swatch: "--accent-blue-ink" },
      { value: "teal", label: "青绿" },
    ] } }); wrappers.push(w);
    const button = w.get('[data-segment-value="blue"]');
    const dot = button.get(".foundation-segment-swatch");
    expect(dot.attributes("aria-hidden")).toBe("true");
    expect(dot.attributes("style")).toContain("background: var(--accent-blue-ink)");
    expect(button.find(".foundation-segment-label").text()).toBe("蓝");
    expect(w.get('[data-segment-value="teal"]').find(".foundation-segment-swatch").exists()).toBe(false);
  });
});

// jsdom lays nothing out, so each test gives the buttons the boxes a browser
// would measure: [left, top, width, height] by segment value.
type Box = [number, number, number, number];
function layOut(boxes: Record<string, Box>): () => void {
  const props = ["offsetLeft", "offsetTop", "offsetWidth", "offsetHeight"] as const;
  const originals = props.map(prop => Object.getOwnPropertyDescriptor(HTMLElement.prototype, prop)!);
  props.forEach((prop, i) => Object.defineProperty(HTMLElement.prototype, prop, { configurable: true, get(this: HTMLElement) {
    const box = this.dataset.segmentValue === undefined ? undefined : boxes[this.dataset.segmentValue];
    return box ? box[i] : 0;
  } }));
  return () => props.forEach((prop, i) => Object.defineProperty(HTMLElement.prototype, prop, originals[i]));
}

describe("segmented thumb", () => {
  const boxes: Record<string, Box> = {};
  let restore = () => {};
  afterEach(() => { restore(); delete document.documentElement.dataset.motion; });
  function laidOut(modelValue = "all") {
    Object.assign(boxes, { all: [3, 3, 40, 26], attention: [45, 3, 72, 26], success: [119, 3, 36, 26], blocked: [3, 31, 48, 26] });
    restore = layOut(boxes);
    const w = mount(SegmentedControl, { props: { modelValue, label: "请求筛选", options } }); wrappers.push(w);
    return w;
  }
  const thumb = (w: ReturnType<typeof mount>) => w.get<HTMLElement>(".foundation-segment-thumb").element.style;

  it("sits under the chosen option at once on first display, without a transition", async () => {
    const w = laidOut("attention"); await nextTick();
    const style = thumb(w);
    expect([style.transform, style.width, style.height]).toEqual(["translate(45px, 3px)", "72px", "26px"]);
    expect(style.transition).toBe("none");
  });
  it("slides to a newly chosen option, including one wrapped onto the next row", async () => {
    const w = laidOut();
    await w.setProps({ modelValue: "success" }); await nextTick();
    expect([thumb(w).transform, thumb(w).width]).toEqual(["translate(119px, 3px)", "36px"]);
    expect(thumb(w).transition).toContain("transform 280ms cubic-bezier(.2,.8,.2,1)");
    await w.setProps({ modelValue: "blocked" }); await nextTick();
    expect([thumb(w).transform, thumb(w).width]).toEqual(["translate(3px, 31px)", "48px"]);
  });
  it("follows the chosen option when its label changes, without sliding", async () => {
    const w = laidOut("attention");
    boxes.attention = [45, 3, 88, 26];
    await w.setProps({ options: options.map(o => o.value === "attention" ? { ...o, label: "需要关注 12" } : o) }); await nextTick();
    expect([thumb(w).width, thumb(w).transition]).toEqual(["88px", "none"]);
  });
  it("jumps instead of sliding under reduced motion", async () => {
    const w = laidOut();
    document.documentElement.dataset.motion = "reduce";
    await w.setProps({ modelValue: "success" }); await nextTick();
    expect([thumb(w).transform, thumb(w).transition]).toEqual(["translate(119px, 3px)", "none"]);
  });
  it("shows no thumb while nothing is chosen or the control is not laid out", async () => {
    const w = laidOut("absent");
    expect(w.find(".foundation-segment-thumb").exists()).toBe(false);
    boxes.all = [0, 0, 0, 0];
    await w.setProps({ modelValue: "all" }); await nextTick();
    expect(w.find(".foundation-segment-thumb").exists()).toBe(false);
  });
});

describe("check rows", () => {
  it("puts the caller's hooks on the checkbox and dresses only the row", async () => {
    const native: Event[] = [];
    const w = mount(CheckRow, { props: { modelValue: false, title: "启用", description: "默认关闭" },
      attrs: { class: "wide", name: "exclusive", "data-hook": "x", "aria-describedby": "note", onChange: (e: Event) => native.push(e) } }); wrappers.push(w);
    expect(w.element.tagName).toBe("LABEL");
    expect(w.classes()).toEqual(["check-row", "wide"]);
    const input = w.get<HTMLInputElement>('input[type="checkbox"]');
    expect([input.attributes("name"), input.attributes("data-hook"), input.attributes("aria-describedby")]).toEqual(["exclusive", "x", "note"]);
    expect(input.classes()).toEqual([]);
    expect(w.get(".check-row-title").text()).toBe("启用");
    expect(w.get(".check-row-description").text()).toBe("默认关闭");
    await input.setValue(true);
    expect(w.emitted("update:modelValue")).toEqual([[true]]);
    expect(native).toHaveLength(1);
  });
  it("follows the controlled value, can be disabled and leaves out an absent description", async () => {
    const w = mount(CheckRow, { props: { modelValue: true, title: "保留格式" }, attrs: { disabled: true } }); wrappers.push(w);
    const input = w.get<HTMLInputElement>("input");
    expect(input.element.checked).toBe(true);
    expect(input.element.disabled).toBe(true);
    expect(w.find(".check-row-description").exists()).toBe(false);
    await w.setProps({ modelValue: false });
    expect(input.element.checked).toBe(false);
  });
});

describe("semantic tags and sentence fragments", () => {
  it("renders route text and all supported status tones without treating text as HTML", () => {
    const route = mount(RouteTag, { props: { text: "<route>" } }); wrappers.push(route);
    expect(route.text()).toBe("<route>");
    expect(route.find("route").exists()).toBe(false);
    for (const tone of ["neutral", "muted", "success", "warning", "accent", "danger"] as const) {
      const tag = mount(StatusTag, { props: { tone }, slots: { default: "连接状态" } }); wrappers.push(tag);
      expect(tag.attributes("data-tone")).toBe(tone);
      expect(tag.text()).toBe("连接状态");
    }
    const defaultTag = mount(StatusTag, { slots: { default: "默认" } }); wrappers.push(defaultTag);
    expect(defaultTag.attributes("data-tone")).toBe("neutral");
  });
  it("joins only provided nonempty fragments without inventing missing state", () => {
    expect(joinSentence(["Core 运行中", null, "", undefined, "  ", "  请求数 0  "])).toBe("Core 运行中 · 请求数 0");
    expect(joinSentence([])).toBe("");
    expect(joinSentence([null, undefined, " "])).toBe("");
  });
});

const SRC = "src";
function sourceStyle(path: string): string {
  const text = readFileSync(path, "utf8");
  return path.endsWith(".vue")
    ? [...text.matchAll(/<style\b[^>]*>([\s\S]*?)<\/style>/g)].map(match => match[1]).join("\n")
    : text;
}
type StyleRule = { selector: string; declarations: string[] };
// Reads a style block into selector/declaration pairs; at-rules only group the
// rules inside them, and parentheses/brackets do not end a selector.
function styleRules(css: string): StyleRule[] {
  const text = css.replace(/\/\*[\s\S]*?\*\//g, "");
  const rules: StyleRule[] = [];
  const open: (StyleRule | null)[] = [];
  let depth = 0, quote = "", start = 0;
  for (let i = 0; i < text.length; i++) {
    const char = text[i];
    if (quote) { if (char === "\\") i++; else if (char === quote) quote = ""; continue; }
    if (char === '"' || char === "'") { quote = char; continue; }
    if (char === "(" || char === "[") { depth++; continue; }
    if (char === ")" || char === "]") { depth--; continue; }
    if (depth > 0 || (char !== "{" && char !== "}" && char !== ";")) continue;
    const chunk = text.slice(start, i).trim();
    start = i + 1;
    if (char === "{") {
      const rule = chunk.startsWith("@") ? null : { selector: chunk, declarations: [] };
      if (rule) rules.push(rule);
      open.push(rule);
      continue;
    }
    const current = open.at(-1);
    if (current && chunk) current.declarations.push(chunk);
    if (char === "}") open.pop();
  }
  return rules;
}
function declarationsFor(css: string, selector: string): string[] {
  return styleRules(css).flatMap(rule =>
    rule.selector.split(",").map(value => value.trim()).includes(selector)
      ? rule.declarations.map(declaration => {
        const colon = declaration.indexOf(":");
        return colon < 0 ? declaration : `${declaration.slice(0, colon).trim()}: ${declaration.slice(colon + 1).trim()}`;
      })
      : []);
}

describe("muted status tag", () => {
  it("uses the quiet shared outline instead of a filled neutral tag", () => {
    const w = mount(StatusTag, { props: { tone: "muted" }, slots: { default: "未实体化" } }); wrappers.push(w);
    expect(w.attributes("data-tone")).toBe("muted");
    expect(w.text()).toBe("未实体化");
    expect(declarationsFor(readFileSync(join(SRC, "foundation.css"), "utf8"), '.foundation-status-tag[data-tone="muted"]')).toEqual(expect.arrayContaining([
      "color: var(--muted-text)",
      "background: transparent",
      "box-shadow: inset 0 0 0 1px var(--border-strong)",
    ]));
  });
});

describe("drawer icon buttons", () => {
  const foundation = readFileSync(join(SRC, "foundation.css"), "utf8");
  const drawerStyle = sourceStyle(join(SRC, "components/ModelImportDrawer.vue"));

  it("gives the more summary the icon button's normal and hover appearance", () => {
    expect(declarationsFor(foundation, "summary.icon-button")).toEqual(expect.arrayContaining([
      "display: inline-grid",
      "place-items: center",
      "padding: 0",
      "border: 1px solid transparent",
      "border-radius: 6px",
      "background: transparent",
      "color: var(--muted-text)",
      "cursor: pointer",
    ]));
    expect(declarationsFor(foundation, "summary.icon-button:hover")).toEqual(expect.arrayContaining([
      "background: var(--subtle)",
      "color: var(--ink)",
    ]));
  });

  it("keeps the summary's local style to sizing and marker suppression", () => {
    const summary = declarationsFor(drawerStyle, ".acq-menu summary");
    expect(summary).toContain("list-style: none");
    expect(summary.filter(declaration => /^(border|background|color)(?:-|:)/.test(declaration))).toEqual([]);
    expect(drawerStyle).toContain(".acq-menu summary::-webkit-details-marker{display:none}");
    expect(declarationsFor(drawerStyle, ".acq-icon")).toEqual(expect.arrayContaining([
      "width: 32px",
      "height: 32px",
    ]));
  });

  it("puts a selected provider's badge and initial on the panel ground", () => {
    expect(declarationsFor(drawerStyle, '.import-provider[aria-pressed="true"] .acq-badge'))
      .toContain("background-color: var(--panel)");
    expect(declarationsFor(drawerStyle, '.import-provider[aria-pressed="true"] :deep(.provider-initial)'))
      .toContain("background-color: var(--panel)");
  });
});

describe("sidebar status sentences", () => {
  it("summarizes only observed locally readable credentials and strips the Core source suffix", () => {
    expect(serviceLightSentences("运行中（其他进程启动）", [
      { credential_state: "locally_available" }, { credential_state: "unavailable" },
      { credential_state: "not_checked" }, {}, { credential_state: "future" },
    ], true, "good")).toEqual(["Core 运行中", "服务 1 / 5 可用", "OpenCode 已接入"]);
  });
  it("distinguishes known zero observations from disconnected or unavailable state", () => {
    expect(serviceLightSentences("未运行", [], true, "absent")).toEqual(["Core 未运行", "服务 0 / 0 可用", "OpenCode 未接入"]);
    expect(serviceLightSentences("连接中", [], false)).toEqual(["Core 连接中", "服务状态未知", "OpenCode 还没检查"]);
    expect(serviceLightSentences("运行中", null, true)).toEqual(["Core 运行中", "服务状态未知", "OpenCode 还没检查"]);
  });
  it.each(["caution", "error"])("keeps an OpenCode %s observation actionable", state => {
    expect(serviceLightSentences("运行中", [], true, state)[2]).toBe("OpenCode 接入需检查");
  });
});
