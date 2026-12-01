// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { computed, defineComponent, h, nextTick, shallowRef } from "vue";
import RoutingExtensionSettings from "../src/components/RoutingExtensionSettings.vue";
import { useRoutingExtensions } from "../src/composables/useRoutingExtensions";
import { decodeConfig } from "../src/control/config-client";
import { NO_ROUTING_EXTENSIONS, setRoutingExtensions } from "../src/control/routing-extensions";
import { configFixture } from "./config-fixture";

afterEach(() => setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] }));

function setup(imageDescriber = false) {
  const raw = configFixture() as any;
  raw.models[0].capabilities = { images: true };
  const doc = decodeConfig(raw);
  const state = shallowRef<any>({
    phase: "connected", stale: false, generation: 1,
    snapshot: { server_epoch: "epoch", settings: { config_path: "/tmp/router.json" } },
  });
  const config = {
    available: computed(() => true),
    currentDocument: shallowRef<any>(doc),
    reload: async () => true,
    saveGate: () => ({ ok: true, reason: "" }),
  };
  const calls: { url: string; body?: string }[] = [];
  const fetch = async (url: string, init?: any) => {
    calls.push({ url, body: init?.body });
    if (url.endsWith("/routing/extensions")) {
      return Response.json({ ...NO_ROUTING_EXTENSIONS, image_describer: imageDescriber, first_token_timeout: true });
    }
    return new Response(JSON.stringify({ revision: "b".repeat(64), warnings: [], selections: {} }), { status: 200, headers: { "content-type": "application/json" } });
  };
  let controller!: ReturnType<typeof useRoutingExtensions>;
  const wrapper = mount(defineComponent({
    props: { disabled: Boolean },
    setup(props) {
      controller = useRoutingExtensions(state, config as any, fetch as any);
      return () => h(RoutingExtensionSettings, { controller, disabled: props.disabled });
    },
  }));
  return { controller, calls, wrapper };
}

describe("routing extension settings draft", () => {
  it("does not auto-select a describer and never writes a hidden image fallback", async () => {
    const { controller, calls, wrapper } = setup();
    await flushPromises();
    expect(controller.describerOptions.value.length).toBeGreaterThan(0);
    expect(wrapper.find("[data-ext-image] select").exists()).toBe(false);
    // The first visual model is not silently adopted as the describer.
    expect(controller.draft.describerKey).toBe("");
    expect(controller.dirty.value).toBe(false);
    // A change to a hidden image setting must not dirty or enter the PUT.
    controller.draft.imageMode = "note";
    await nextTick();
    expect(controller.dirty.value).toBe(false);
    controller.first.enabled = true;
    await nextTick();
    expect(controller.dirty.value).toBe(true);
    expect(await controller.save()).toBe(true);
    const put = calls.find(call => call.url.endsWith("/config"));
    expect(put).toBeTruthy();
    const body = JSON.parse(put!.body!);
    expect(body.first_token_timeout).toEqual({ enabled: true, seconds: 45, large_request_tokens: 200000 });
    expect(body.image_fallback).toBeUndefined();
    wrapper.unmount();
  });

  it("saves an explicit note even when no image fallback was declared", async () => {
    const { controller, calls, wrapper } = setup(true);
    await flushPromises();
    const mode = wrapper.get<HTMLSelectElement>("[data-ext-image] select");
    const save = wrapper.get<HTMLButtonElement>("[data-ext-save]");
    expect(mode.element.value).toBe("describe");
    expect(save.element.disabled).toBe(true);

    await wrapper.setProps({ disabled: true });
    expect(mode.element.disabled).toBe(true);
    await mode.setValue("note");
    await save.trigger("click");
    expect(controller.dirty.value).toBe(false);
    expect(calls.filter(call => call.url.endsWith("/config"))).toHaveLength(0);

    await wrapper.setProps({ disabled: false });
    await mode.setValue("note");
    expect(save.element.disabled).toBe(false);
    await save.trigger("click");
    await flushPromises();
    const puts = calls.filter(call => call.url.endsWith("/config"));
    expect(puts).toHaveLength(1);
    expect(JSON.parse(puts[0]!.body!).image_fallback).toEqual({ mode: "note" });
    wrapper.unmount();
  });

  it("omits the untouched image default during an unrelated save with the selector enabled", async () => {
    const { controller, calls, wrapper } = setup(true);
    await flushPromises();
    expect(wrapper.get<HTMLSelectElement>("[data-ext-image] select").element.disabled).toBe(false);
    expect(controller.draft.describerKey).toBe("");
    controller.first.enabled = true;
    expect(await controller.save()).toBe(true);
    const put = calls.find(call => call.url.endsWith("/config"));
    expect(JSON.parse(put!.body!)).not.toHaveProperty("image_fallback");
    wrapper.unmount();
  });
});
