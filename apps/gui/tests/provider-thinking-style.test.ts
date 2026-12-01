// @vitest-environment jsdom
import { expect, it } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { reactive } from "vue";
import { buildConfigPut, decodeConfig } from "../src/control/config-client";
import { configFixture } from "./config-fixture";
import { mountProviderSetup } from "./provider-setup-host";

it("custom provider thinking style selects chat_template_kwargs and clearing removes the field", async () => {
  const raw: any = configFixture();
  raw.providers.push({ protocol: "openai-chat", id: "amd", preset: null, base_url: "https://g.invalid/v1", cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "abcd" }, models: [] });
  const document = reactive(decodeConfig(raw));
  const provider = document.providers.find(item => item.id === "amd")!;
  const x = mountProviderSetup(document, { providerId: "amd" });
  await flushPromises();
  const select = x.wrapper.get("select[name=thinking_style]");
  await select.setValue("chat_template_kwargs");
  expect(provider.thinking_style).toBe("chat_template_kwargs");
  await select.setValue("");
  expect("thinking_style" in provider).toBe(false);
  x.wrapper.unmount();
});

it("preset providers hide the thinking style selector", async () => {
  const document = reactive(decodeConfig(configFixture()));
  const x = mountProviderSetup(document, { providerId: "a" });
  await flushPromises();
  expect(x.wrapper.find("select[name=thinking_style]").exists()).toBe(false);
  x.wrapper.unmount();
});

it("thinking_style round-trips through decode and PUT", () => {
  const raw = configFixture() as { providers: Record<string, unknown>[] };
  raw.providers[0]!.thinking_style = "chat_template_kwargs";
  const doc = decodeConfig(raw);
  expect(doc.providers[0]!.thinking_style).toBe("chat_template_kwargs");
  const put = buildConfigPut(doc, doc, {}) as { providers: Record<string, unknown>[] };
  expect(put.providers[0]!.thinking_style).toBe("chat_template_kwargs");
  raw.providers[0]!.thinking_style = "reasoning_effort";
  expect(() => decodeConfig(raw)).toThrow();
});
