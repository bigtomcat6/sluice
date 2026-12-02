// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import { compileStyle, parse } from "vue/compiler-sfc";
import BrandLogo from "../src/components/BrandLogo.vue";
import brandLogoSource from "../src/components/BrandLogo.vue?raw";
import RoutePill from "../src/components/RoutePill.vue";
import openaiSource from "../src/assets/brands/openai.svg?url&no-inline";
import deepseekSource from "../src/assets/brands/deepseek.svg?url&no-inline";
import ratecloudSource from "../src/assets/brands/ratecloud.png?url&no-inline";
import openscaleSource from "../src/assets/brands/openscale.svg?url&no-inline";
import openkodoSource from "../src/assets/brands/openkodo.svg?url&no-inline";
import zroSource from "../src/assets/brands/zro.svg?url&no-inline";

const wrappers: ReturnType<typeof mount>[] = [];
function logo(props: { type: "model" | "service"; id: string; name?: string; preset?: string | null; baseUrl?: string }) {
  const wrapper = mount(BrandLogo, { props });
  wrappers.push(wrapper);
  return wrapper;
}
afterEach(() => wrappers.splice(0).forEach(wrapper => wrapper.unmount()));

it.each([
  ["deepseek-flash", "deepseek"], ["glm-5", "zhipu"], ["kimi-k2", "kimi"],
  ["qwen-3", "qwen"], ["minimax-m2", "minimax"],
  ["mistral-large-latest", "mistral"], ["mistral-vibe-cli-latest", "mistral"],
  ["devstral-2", "mistral"], ["codestral-2508", "mistral"], ["magistral-small", "mistral"],
  ["gpt-5", "openai"],
])("uses the existing model ID mapping for %s", (id, brand) => {
  const wrapper = logo({ type: "model", id, name: "Custom model label" });
  expect(wrapper.attributes("data-brand")).toBe(brand);
  expect(wrapper.get("img").attributes("src")).toMatch(/^\/.*\.svg(?:\?.*)?$/);
});

it.each(["jev", "jev-latest", "jev-preview", "jev-1.14", "jev-1.13", "jev-1.13-free"])(
  "shows the bundled TypeSafe AI mark for %s in light and dark appearance", id => {
    const wrapper = logo({ type: "model", id });
    expect(wrapper.element.querySelector("img")?.getAttribute("src") ?? "").toMatch(/^\/(?!\/).*\/typesafeai\.svg(?:\?.*)?$/);
    expect(wrapper.classes()).toContain("brand-logo--monochrome");
  },
);

it("does not apply Jev branding to unrelated model IDs that start with the same letters", () => {
  expect(logo({ type: "model", id: "jevons-custom" }).find("img").exists()).toBe(false);
});

it.each([
  ["opencode-go", "opencode"], ["commandcode", "commandcode"], ["deepseek", "deepseek"],
  ["openrouter", "openrouter"], ["opendesign", "opendesign"],
  ["bigmodel", "zhipu"], ["zai", "zai"], ["amd-radeon-cloud", "amdradeoncloud"],
  ["zro", "zro"], ["ratecloud", "ratecloud"], ["openscale", "openscale"], ["openkodo", "openkodo"],
])("uses the %s preset before the hostname", (preset, brand) => {
  expect(logo({ type: "service", id: "account-2", preset, baseUrl: "https://api.deepseek.com/v1" }).attributes("data-brand")).toBe(brand);
});

it("bundles the Rate Cloud raster mark and the OpenScale favicon locally without inversion", () => {
  const ratecloud = logo({ type: "service", id: "account", preset: "ratecloud" });
  expect(ratecloud.get("img").attributes("src")).toBe(ratecloudSource);
  const openscale = logo({ type: "service", id: "account", preset: "openscale" });
  expect(openscale.get("img").attributes("src")).toBe(openscaleSource);
  for (const wrapper of [ratecloud, openscale]) {
    expect(wrapper.get("img").attributes("src")).toMatch(/^\/(?!\/)/);
    expect(wrapper.classes()).not.toContain("brand-logo--monochrome");
  }
});

it("bundles the OpenKodo favicon locally in its original colors", () => {
  const openkodo = logo({ type: "service", id: "account", preset: "openkodo" });
  expect(openkodo.get("img").attributes("src")).toBe(openkodoSource);
  expect(openkodo.get("img").attributes("src")).toMatch(/^\/(?!\/)/);
  expect(openkodo.classes()).not.toContain("brand-logo--monochrome");
});

it.each([
  ["opencode.ai", "opencode"], ["api.commandcode.ai", "commandcode"], ["api.deepseek.com", "deepseek"],
  ["openrouter.ai", "openrouter"], ["amr-link.open-design.ai", "opendesign"],
  ["open.bigmodel.cn", "zhipu"], ["api.z.ai", "zai"], ["developer.amd.com.cn", "amdradeoncloud"],
  ["zro.moonmath.ai", "zro"], ["api.mistral.ai", "mistral"], ["api.cline.bot", "cline"],
  ["llm.rate-cloud.com", "ratecloud"], ["api.openscale.so", "openscale"], ["api.openkodo.dev", "openkodo"],
])("recognizes the exact %s hostname when the preset is absent", (host, brand) => {
  expect(logo({ type: "service", id: "custom", preset: null, baseUrl: `https://${host.toUpperCase()}:443/v1` }).attributes("data-brand")).toBe(brand);
  expect(logo({ type: "service", id: "custom", baseUrl: `https://${host}/v1` }).attributes("data-brand")).toBe(brand);
});

it("does not infer a brand from a hostname when an unknown preset is present", () => {
  for (const preset of ["custom", "__proto__", "constructor"]) {
    const wrapper = logo({ type: "service", id: "account", preset, baseUrl: "https://openrouter.ai/v1" });
    expect(wrapper.find("img").exists()).toBe(false);
    expect(wrapper.text()).toBe("A");
  }
});

it.each([
  "https://api.deepseek.com.evil.test/v1", "https://evil.test/api.deepseek.com",
  "https://api.deepseek.com@evil.test/v1", "https://proxy.api.deepseek.com/v1",
  "https://api.mistral.ai.evil.test/v1", "https://proxy.api.mistral.ai/v1",
  "https://zro.moonmath.ai.evil.test/v1", "https://proxy.zro.moonmath.ai/v1",
  "https://llm.rate-cloud.com.evil.test/v1", "https://proxy.llm.rate-cloud.com/v1",
  "https://api.openscale.so.evil.test/v1", "https://proxy.api.openscale.so/v1",
  "https://api.openkodo.dev.evil.test/v1", "https://proxy.api.openkodo.dev/v1",
  "api.deepseek.com/v1", "not a URL", "https://api.deepseek.com./v1",
])("does not recognize a spoofed or nonexact hostname: %s", baseUrl => {
  const wrapper = logo({ type: "service", id: "custom", baseUrl });
  expect(wrapper.find("img").exists()).toBe(false);
  expect(wrapper.text()).toBe("C");
});

it("renders a safe Unicode initial or placeholder for an unknown model or service", () => {
  const unknown = logo({ type: "model", id: "custom", name: "\u001b[31m 星辰模型" });
  expect(unknown.classes()).toContain("provider-initial");
  expect(unknown.text()).toBe("星");
  expect(logo({ type: "service", id: "custom", name: "🦉 Example" }).text()).toBe("🦉");
  expect(logo({ type: "service", id: "custom", name: "\u0000\u001b[31m" }).text()).toBe("C");
  expect(logo({ type: "service", id: "", name: " " }).text()).toBe("?");
  const markup = logo({ type: "service", id: "custom", name: '<img src=x onerror="alert(1)">' });
  expect(markup.text()).toBe("<");
  expect(markup.find("img").exists()).toBe(false);
});

it("preserves brandName's no-logo result for an empty shortened model name", () => {
  expect(logo({ type: "model", id: "gpt-test", name: "GPT " }).find("img").exists()).toBe(false);
});

it("marks only monochrome artwork for dark/system inversion and reacts when the brand changes", async () => {
  const wrapper = logo({ type: "service", id: "account", preset: "opendesign" });
  expect(wrapper.classes()).toContain("brand-logo--monochrome");
  expect(logo({ type: "service", id: "account", preset: "zai" }).classes()).toContain("brand-logo--monochrome");
  expect(logo({ type: "service", id: "account", preset: "amd-radeon-cloud" }).classes()).toContain("brand-logo--monochrome");
  const zro = logo({ type: "service", id: "account", preset: "zro" });
  expect(zro.classes()).toContain("brand-logo--monochrome");
  expect(zro.get("img").attributes("src")).toBe(zroSource);
  expect(logo({ type: "service", id: "account", baseUrl: "https://api.cline.bot/v1" }).classes()).toContain("brand-logo--monochrome");
  expect(wrapper.get("img").attributes()).toMatchObject({ alt: "", draggable: "false" });
  expect(wrapper.attributes("aria-hidden")).toBe("true");
  await wrapper.setProps({ preset: "deepseek" });
  expect(wrapper.classes()).not.toContain("brand-logo--monochrome");
  expect(wrapper.get("img").attributes("src")).toBe(deepseekSource);
  expect(logo({ type: "model", id: "gpt-5" }).classes()).toContain("brand-logo--monochrome");
  expect(logo({ type: "model", id: "kimi-k2" }).classes()).toContain("brand-logo--monochrome");
  for (const id of ["deepseek-flash", "glm-5", "qwen-3", "minimax-m2", "mistral-large-latest", "mistral-vibe-cli-latest", "devstral-2"]) {
    expect(logo({ type: "model", id }).classes()).not.toContain("brand-logo--monochrome");
  }
});

it("inverts only monochrome image pixels in explicit dark appearance", () => {
  const css = document.createElement("style");
  const style = parse(brandLogoSource).descriptor.styles[0];
  const scopedAttribute = Object.keys(logo({ type: "model", id: "gpt-5" }).attributes()).find(key => key.startsWith("data-v-"))!;
  css.textContent = compileStyle({ source: style.content, filename: "BrandLogo.vue", id: scopedAttribute, scoped: true }).code;
  document.head.append(css);
  const mono = logo({ type: "service", id: "a", preset: "opendesign" });
  const color = logo({ type: "service", id: "b", preset: "deepseek" });
  document.body.append(mono.element, color.element);
  try {
    document.documentElement.dataset.theme = "dark";
    expect(getComputedStyle(mono.get("img").element).filter).toBe("invert(1)");
    expect(getComputedStyle(color.get("img").element).filter).not.toBe("invert(1)");
    expect(getComputedStyle(document.documentElement).filter).not.toBe("invert(1)");
    document.documentElement.dataset.theme = "light";
    expect(getComputedStyle(mono.get("img").element).filter).not.toBe("invert(1)");
  } finally {
    css.remove();
    delete document.documentElement.dataset.theme;
  }
});

it("keeps the existing route pill model name and icon geometry hook", () => {
  const wrapper = mount(RoutePill, { props: { route: "build", kind: "model", title: "GPT 5", label: "Choose model", tip: "Details", disabled: false, model: { id: "gpt-5", name: "GPT 5", context_limit: 100, output_limit: 50 } } });
  wrappers.push(wrapper);
  expect(wrapper.get("button.main").text()).toBe("5");
  expect(wrapper.getComponent(BrandLogo).classes()).toContain("logo");
  expect(wrapper.get("button.main img").attributes("src")).toBe(openaiSource);
});

it.each([
  ["Zro", "https://zro.moonmath.ai/v1", zroSource],
  ["Rate Cloud", "https://llm.rate-cloud.com/v1", ratecloudSource],
  ["OpenScale", "https://api.openscale.so/v1", openscaleSource],
])("shows a local %s logo on a route target configured by API address", (title, baseUrl, expectedSource) => {
  const wrapper = mount(RoutePill, { props: {
    route: "build", kind: "target", title, label: "Choose target", tip: "Details", disabled: false,
    service: { id: "account-2", preset: null, base_url: baseUrl },
  } });
  wrappers.push(wrapper);
  expect(wrapper.element.querySelector("button.main img")?.getAttribute("src")).toBe(expectedSource);
});
