// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { mount } from "@vue/test-utils";
import { computed, reactive, shallowRef } from "vue";
import RoutingExtensionSettings from "../src/components/RoutingExtensionSettings.vue";
import ProviderSetupAdvanced from "../src/components/ProviderSetupAdvanced.vue";
import ModelForm from "../src/components/ModelForm.vue";
import GroupEditor from "../src/components/routing/GroupEditor.vue";
import TargetArea from "../src/components/routing/TargetArea.vue";
import { buildConfigPut, decodeConfig, type ConfigDocument, type ConfigModel } from "../src/control/config-client";
import { NO_ROUTING_EXTENSIONS, routingExtensions, setRoutingExtensions } from "../src/control/routing-extensions";
import { configFixture } from "./config-fixture";

const doc = (): ConfigDocument => decodeConfig(configFixture());
function reset() { setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] }); }
afterEach(reset);

function controller(save = vi.fn(async () => true)) {
  return {
    available: computed(() => true), document: computed(() => doc()), flags: routingExtensions,
    busy: shallowRef(false), status: shallowRef(""), statusError: shallowRef(false), dirty: computed(() => true),
    first: reactive({ enabled: false, seconds: 30, large_request_tokens: 200000 }),
    draft: reactive({ patience: "60", imageMode: "error" as const, describerKey: "", cnyPerUsd: "7.2" }),
    validation: computed(() => ""), describerOptions: computed(() => []), save, discard: vi.fn(),
  } as any;
}

describe("routing extension editors", () => {
  it("hides every settings editor while the extension declaration is off", () => {
    const wrapper = mount(RoutingExtensionSettings, { props: { controller: controller() } });
    expect(wrapper.find("[data-settings-routing-extension]").exists()).toBe(false);
  });

  it("renders and saves the global settings only when their flags are on", async () => {
    setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: ["quota_first"], first_token_timeout: true, patience: true, image_describer: true, cost: true });
    const save = vi.fn(async () => true), c = controller(save);
    const wrapper = mount(RoutingExtensionSettings, { props: { controller: c } });
    expect(wrapper.find("[data-ext-first-token]").exists()).toBe(true);
    expect(wrapper.find("[data-ext-patience]").exists()).toBe(true);
    expect(wrapper.get("[data-ext-patience]").text()).toContain("上限只算等待时间");
    expect(wrapper.get("[data-ext-patience]").text()).toContain("响应头的期限");
    expect(wrapper.find("[data-ext-image]").exists()).toBe(true);
    expect(wrapper.find("[data-ext-cost]").exists()).toBe(true);
    await wrapper.find("[data-ext-save]").trigger("click");
    expect(save).toHaveBeenCalledOnce();
  });

  it("sends an explicit price clear only when the user restores catalog pricing", async () => {
    setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [], cost: true });
    const base = decodeConfig(configFixture());
    const model = reactive<ConfigModel>({ ...base.models[0]!, price: { input: 1, output: 2 } });
    const wrapper = mount(ModelForm, { props: { model, existing: true } });
    await wrapper.get(".price-enabled input").setValue(false);
    expect(model.price).toBeUndefined();
    expect(model.clear_price).toBe(true);
    const draft: ConfigDocument = { ...base, models: base.models.map(m => m.id === model.id ? model : m) };
    expect((buildConfigPut(base, draft).models[0] as any).clear_price).toBe(true);
    // Omission without the explicit intent preserves the saved price.
    const omitted: ConfigDocument = { ...base, models: base.models.map(m => m.id === model.id ? { ...m, price: undefined } : m) };
    expect((buildConfigPut(base, omitted).models[0] as any).clear_price).toBeUndefined();
    wrapper.unmount();
  });

  it("hides provider, model, route and group controls while off and shows them while on", async () => {
    const raw = configFixture() as any;
    const document = doc();
    const provider = document.providers[0]!;
    const providerOff = mount(ProviderSetupAdvanced, { props: { provider, document, existing: true, custom: true } });
    expect(providerOff.find("[data-provider-first-token]").exists()).toBe(false);
    const modelOff = mount(ModelForm, { props: { model: document.models[0]!, existing: true } });
    expect(modelOff.find("[data-model-price]").exists()).toBe(false);
    const group = { id: "g", name: "权重组", kind: "allocation" as const, mode: "weighted" as const, members: [{ provider: "a", weight: 2 }] };
    const groupsOff = mount(GroupEditor, { props: { group, document, disabled: false } });
    expect(groupsOff.find(".ge-weight").exists()).toBe(false);
    const flow = { edit: { value: { region: "route", intent: {} } }, busy: { value: false }, projected: { value: null }, capabilitiesReady: { value: true }, capabilityReason: { value: "" }, unlimitedAttemptsSupported: { value: false }, selection: () => null, pinned: () => null, preview: async () => ({ route: { order: [], cut: 1, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [] } }) };
    const targetOff = mount(TargetArea, { props: { flow: flow as any, document, routeId: "build" }, global: { stubs: { ActualOrder: true } } });
    expect(targetOff.find("[data-route-timeout]").exists()).toBe(false);

    setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: ["quota_first", "weighted"], first_token_timeout: true, whole_upstream: true, cost: true });
    const providerOn = mount(ProviderSetupAdvanced, { props: { provider, document, existing: true, custom: true } });
    expect(providerOn.find("[data-provider-first-token]").exists()).toBe(true);
    expect(providerOn.find("[data-provider-stream]").exists()).toBe(true);
    expect(providerOn.find("[data-provider-billing]").exists()).toBe(true);
    const modelOn = mount(ModelForm, { props: { model: document.models[0]!, existing: true } });
    expect(modelOn.find("[data-model-price]").exists()).toBe(true);
    const groupsOn = mount(GroupEditor, { props: { group, document, disabled: false } });
    expect(groupsOn.find(".ge-weight").exists()).toBe(true);
    expect(groupsOn.text()).toContain("额度优先");
    const targetOn = mount(TargetArea, { props: { flow: flow as any, document, routeId: "build" }, global: { stubs: { ActualOrder: true } } });
    expect(targetOn.find("[data-route-timeout]").exists()).toBe(true);
  });
});
