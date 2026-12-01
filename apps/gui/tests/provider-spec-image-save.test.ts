// @vitest-environment jsdom
// Saving an instance spec keeps images unset unless the user made an explicit
// choice. Catalog or refreshed-upstream inference is never frozen into a manual
// boolean; an already saved true/false survives numeric and reasoning edits.
import { afterEach, expect, it } from "vitest";
import { reactive } from "vue";
import { flushPromises } from "@vue/test-utils";
import { buildConfigPut, decodeConfig, effectiveCapabilities, type ConfigProvider } from "../src/control/config-client";
import { configFixture } from "./config-fixture";
import { mountProviderSetup } from "./provider-setup-host";

const mounted: { unmount(): void }[] = [];
afterEach(() => { mounted.splice(0).forEach(w => w.unmount()); localStorage.clear(); document.body.replaceChildren(); });

function documentWith(mutate: (raw: any) => void) {
  const raw: any = configFixture();
  raw.router_version = 7;
  mutate(raw);
  return decodeConfig(raw);
}

function form(document: ReturnType<typeof documentWith>) {
  const reactiveDocument = reactive(document);
  const host = mountProviderSetup(reactiveDocument, { providerId: "a" });
  mounted.push(host.wrapper);
  return { wrapper: host.wrapper, provider: reactiveDocument.providers[0]! };
}

function putSpec(document: ReturnType<typeof documentWith>, provider: ConfigProvider) {
  const next = structuredClone(document);
  next.providers[0] = JSON.parse(JSON.stringify(provider)) as ConfigProvider;
  return buildConfigPut(document, next).providers[0]!.models[0]!.spec;
}

it("does not freeze a global image declaration when the first numeric edit materializes a spec", async () => {
  const document = documentWith(raw => { raw.models[0].capabilities = { tools: null, images: true, reasoning: null }; });
  expect(effectiveCapabilities(document, "a", "big").images).toBe(true);
  const { wrapper, provider } = form(document);
  await flushPromises();
  await wrapper.get('[data-model-spec="big"]').get("[data-spec-context]").setValue("180000");
  const spec = putSpec(document, provider);
  expect(spec).toMatchObject({ context_limit: 180000 });
  expect(spec && "images" in spec).toBe(false);
});

it("does not freeze the imported catalog image snapshot when a reasoning edit materializes a spec", async () => {
  const document = documentWith(raw => { raw.providers[0].models[0].declared_capabilities = { tools: true, images: true, reasoning: null }; });
  const { wrapper, provider } = form(document);
  await flushPromises();
  await wrapper.get('[data-model-spec="big"]').get("[data-spec-reasoning]").setValue("on");
  const spec = putSpec(document, provider);
  expect(spec).toMatchObject({ reasoning: true });
  expect(spec && "images" in spec).toBe(false);
});

it("does not invent an image answer when the model declares none", async () => {
  const document = documentWith(() => {});
  expect(effectiveCapabilities(document, "a", "big").images).toBe(false);
  const { wrapper, provider } = form(document);
  await flushPromises();
  await wrapper.get('[data-model-spec="big"]').get("[data-spec-context]").setValue("180000");
  const spec = putSpec(document, provider);
  expect(spec).toMatchObject({ context_limit: 180000 });
  // The refreshed-upstream answer stays pending for the instance-images
  // follow-up rather than being frozen into an explicit boolean here.
  expect(spec && "images" in spec).toBe(false);
});

it("preserves an explicit saved image answer across numeric and reasoning edits", async () => {
  const document = documentWith(raw => { raw.providers[0].models[0].spec = { context_limit: 200000, output_limit: 20000, tools: true, images: true }; });
  const { wrapper, provider } = form(document);
  await flushPromises();
  const spec = wrapper.get('[data-model-spec="big"]');
  await spec.get("[data-spec-context]").setValue("180000");
  await spec.get("[data-spec-reasoning]").setValue("off");
  expect(putSpec(document, provider)).toMatchObject({ context_limit: 180000, images: true, reasoning: false });
});

it("does not silently enable images on a saved spec that omits them", async () => {
  // A legacy saved spec has no images member and the Core already advertises it
  // as unsupported. A numeric edit must not turn the capability on while
  // making nil mean inherit waits for the aligned write chain.
  const document = documentWith(raw => {
    raw.models[0].capabilities = { tools: null, images: true, reasoning: null };
    raw.providers[0].models[0].spec = { context_limit: 200000, output_limit: 20000, tools: true };
  });
  const { wrapper, provider } = form(document);
  await flushPromises();
  await wrapper.get('[data-model-spec="big"]').get("[data-spec-output]").setValue("15000");
  const spec = putSpec(document, provider);
  expect(spec).toMatchObject({ output_limit: 15000 });
  expect(spec && "images" in spec).toBe(false);
});
