// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import { mount } from "@vue/test-utils";
import ModelFeatureIcons from "../src/components/ModelFeatureIcons.vue";
import ProviderModelCapabilitiesMenu from "../src/components/ProviderModelCapabilitiesMenu.vue";
import { decodeConfig } from "../src/control/config-client";
import { configFixture } from "./config-fixture";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => mounted.splice(0).forEach(wrapper => wrapper.unmount()));

function icons(props: { reasoning: boolean | null; tools: boolean | null; images: boolean | null; imageRefused?: boolean }) {
  const wrapper = mount(ModelFeatureIcons, { props });
  mounted.push(wrapper);
  return wrapper;
}
const names = (wrapper: ReturnType<typeof mount>) => wrapper.findAll("[data-capability-icon]").map(node => node.attributes("data-capability-icon"));

describe("model feature icons", () => {
  it("draws only supported capabilities in the fixed reasoning, tools, image order", () => {
    expect(names(icons({ reasoning: true, tools: true, images: true }))).toEqual(["reasoning", "tools", "image"]);
    expect(names(icons({ reasoning: true, tools: false, images: null }))).toEqual(["reasoning"]);
    expect(names(icons({ reasoning: false, tools: true, images: true }))).toEqual(["tools", "image"]);
  });

  it("draws one pale question block only when every capability is unknown", () => {
    const wrapper = icons({ reasoning: null, tools: null, images: null });
    expect(names(wrapper)).toEqual(["unknown"]);
    expect(wrapper.get("[data-capability-icon='unknown']").classes()).toContain("model-feature-unknown");
    // A Task 5 catalog artifact uses declared_capabilities with nulls for unknown
    // fields; it reaches the same question block and keeps the fixed footprint.
    const declared = { tools: null, vision: null, reasoning: null };
    expect(names(icons({ reasoning: declared.reasoning, tools: declared.tools, images: declared.vision }))).toEqual(["unknown"]);
    // A caller that omits an optional field also means unknown.
    expect(names(icons({} as never))).toEqual(["unknown"]);
  });

  it("renders no icon for explicit false and keeps the column footprint", () => {
    const allFalse = icons({ reasoning: false, tools: false, images: false });
    expect(names(allFalse)).toEqual([]);
    expect(allFalse.get(".model-features")).toBeTruthy();
    expect(allFalse.get(".model-features").attributes("data-capability-icons")).toBe("none");
    // One known false does not make the whole declaration unknown.
    expect(names(icons({ reasoning: false, tools: false, images: null }))).toEqual([]);
    expect(names(icons({ reasoning: null, tools: false, images: false }))).toEqual([]);
    const source = readFileSync("src/components/ModelFeatureIcons.vue", "utf8");
    expect(source).toContain("min-width: calc(20px * 3 + 3px * 2)");
  });

  it("paints the image block as refused, including an explicit false declaration", () => {
    const wrapper = icons({ reasoning: true, tools: true, images: true, imageRefused: true });
    expect(wrapper.get("[data-capability-icon='image']").classes()).toContain("refused");
    expect(wrapper.get("[data-capability-icon='reasoning']").classes()).not.toContain("refused");
    const refusedOnly = icons({ reasoning: false, tools: false, images: false, imageRefused: true });
    expect(names(refusedOnly)).toEqual(["image"]);
    expect(refusedOnly.get("[data-capability-icon='image']").classes()).toContain("refused");
  });
});

describe("provider model feature trigger", () => {
  const defaults = { tools: true, reasoning: false, images: false, image_upstream: null, input_modalities: null, output_modalities: null };
  function trigger(tools: boolean | null, snapshotCapabilities?: typeof defaults, runtimeRefusedAt?: string) {
    const raw = configFixture();
    Object.assign(raw.models[0]!, { capabilities: { tools: null, images: null, reasoning: null } });
    Object.assign(raw.providers[0]!.models[0]!, { declared_capabilities: { tools, images: null, reasoning: null } });
    const document = decodeConfig(raw), provider = document.providers[0]!, model = provider.models[0]!;
    const snapshotModel = snapshotCapabilities && { id: model.model, upstream: model.upstream || model.model, context_limit: 200000, output_limit: 20000, capabilities: snapshotCapabilities };
    const wrapper = mount(ProviderModelCapabilitiesMenu, { props: { document, provider: provider.id, model, snapshotModel, limits: {}, runtimeRefusedAt } });
    mounted.push(wrapper);
    return wrapper.get("[data-capability-cell]");
  }

  it.each([undefined, defaults])("shows unknown declarations despite effective defaults (%j)", snapshot => {
    expect(trigger(null, snapshot).get("[data-capability-icons]").attributes("data-capability-icons")).toBe("unknown");
  });

  it("does not treat an explicit false as unknown", () => {
    expect(trigger(false, { ...defaults, tools: false }).get("[data-capability-icons]").attributes("data-capability-icons")).toBe("none");
  });

  it("shows the runtime image refusal without a positive declaration", () => {
    const wrapper = trigger(null, defaults, "2026-11-24T10:00:00Z");
    expect(wrapper.findAll("[data-capability-icon]").map(node => node.attributes("data-capability-icon"))).toEqual(["image"]);
    expect(wrapper.get("[data-capability-icon='image']").classes()).toContain("refused");
  });
});
