// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import LiveIcon from "../src/components/LiveIcon.vue";

const wrappers: ReturnType<typeof mount>[] = [];
function icon(name: string) {
  const wrapper = mount(LiveIcon, { props: { name } });
  wrappers.push(wrapper);
  return wrapper;
}
afterEach(() => wrappers.splice(0).forEach(wrapper => wrapper.unmount()));

const icons: Array<[string, number]> = [
  ["bolt", 1], ["align-left", 3], ["database", 3], ["messages", 2],
  ["eye", 2], ["player-play", 1], ["player-pause", 2], ["arrow-bar-to-up", 4],
  ["box", 4], ["hourglass", 4], ["clock", 2],
];

describe("LiveIcon", () => {
  it.each(icons)("renders the %s outline icon", (name, pathCount) => {
    const svg = icon(name).get("svg");
    expect(svg.element.getAttribute("viewBox")).toBe("0 0 24 24");
    expect(svg.attributes()).toMatchObject({
      fill: "none",
      stroke: "currentColor",
      "stroke-width": "2",
      "stroke-linecap": "round",
      "stroke-linejoin": "round",
      "aria-hidden": "true",
    });
    const paths = svg.findAll("path");
    expect(paths).toHaveLength(pathCount);
    for (const path of paths) expect(path.attributes("d")).toBeTruthy();
    expect(svg.find('path[stroke="none"]').exists()).toBe(false);
  });

  it("keeps every icon distinct", () => {
    expect(new Set(icons.map(([name]) => icon(name).html())).size).toBe(icons.length);
  });

  it("renders nothing for an unknown name", () => {
    const wrapper = icon("not-an-icon");
    expect(wrapper.find("svg").exists()).toBe(false);
    expect(wrapper.findAll("path")).toHaveLength(0);
    expect(wrapper.text()).toBe("");
  });
});
