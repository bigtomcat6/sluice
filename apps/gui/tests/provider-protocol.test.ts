// @vitest-environment jsdom
import { expect, it } from "vitest";
import { reactive } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import Providers from "../src/pages/Providers.vue";
import { decodeConfig, buildConfigPut, PROTOCOLS, PROTOCOL_META, type ConfigProvider } from "../src/control/config-client";
import { configFixture } from "./config-fixture";
import { fixture } from "./fake-control";
import { mountProviderSetup } from "./provider-setup-host";

function documentWith(provider: Record<string, unknown>) {
  const raw: any = configFixture();
  raw.providers.push(provider);
  return reactive(decodeConfig(raw));
}
const custom = (overrides: Partial<ConfigProvider> = {}): Record<string, unknown> => ({
  protocol: "openai-chat", id: "p", preset: null, base_url: "https://gateway.invalid/v1", cache_ttl_seconds: 300,
  auth: { type: "api", has_key: true, key_hint: "abcd" }, models: [{ model: "big", upstream: "vendor/big" }], ...overrides,
});

it("switching protocol preserves the custom base, saved models, upstream and transient password draft", async () => {
  const document = documentWith(custom());
  const x = mountProviderSetup(document, { providerId: "p", password: "PRIVATE_TRANSIENT" });
  const provider = document.providers.find(item => item.id === "p")!;
  await x.wrapper.get('select[name="protocol"]').setValue("anthropic-messages");
  expect(provider.protocol).toBe("anthropic-messages");
  expect(provider.base_url).toBe("https://gateway.invalid/v1");
  expect(provider.models).toEqual([{ model: "big", upstream: "vendor/big" }]);
  expect(x.password.value).toBe("PRIVATE_TRANSIENT");
  expect(x.wrapper.emitted("update:password")).toBeUndefined();
  x.wrapper.unmount();
});

it("a preset provider has no protocol switch and keeps its saved models and upstream", async () => {
  const document = reactive(decodeConfig(configFixture()));
  const provider = document.providers.find(item => item.id === "a")!;
  const x = mountProviderSetup(document, { providerId: "a" });
  expect(x.wrapper.find('select[name="protocol"]').exists()).toBe(false);
  expect(x.wrapper.text()).toContain("预设提供方固定为 OpenAI Chat；协议不可改");
  expect(x.wrapper.find('[name="base_url"]').exists()).toBe(false);
  expect(x.wrapper.text()).toContain("https://openrouter.ai/api/v1");
  expect(provider.models).toEqual([{ model: "big", upstream: "big-upstream" }, { model: "small" }]);
  x.wrapper.unmount();
});

it("selecting System One keeps the whole draft local and shows its native non-stream limits", async () => {
  const document = documentWith(custom({ protocol: "system-one", base_url: "https://api.typesafe.ai/v1", limits: { concurrency: 3 }, models: [{ model: "big", upstream: "vendor/big", limits: { rates: [{ unit: "tokens", per: "minute", limit: 100 }] } }] }));
  const x = mountProviderSetup(document, { providerId: "p", password: "PRIVATE_TRANSIENT" });
  const provider = document.providers.find(item => item.id === "p")!;
  await flushPromises();
  expect(provider.protocol).toBe("system-one");
  expect(provider.base_url).toBe("https://api.typesafe.ai/v1");
  expect(provider.models).toEqual([{ model: "big", upstream: "vendor/big", limits: { rates: [{ unit: "tokens", per: "minute", limit: 100 }] } }]);
  expect(provider.limits).toEqual({ concurrency: 3 });
  expect(x.wrapper.find('[data-provider-limits]').exists()).toBe(true);
  expect(x.wrapper.find('[data-model-limits="big"]').exists()).toBe(true);
  expect(provider.auth).toEqual({ type: "api", has_key: true, key_hint: "abcd" });
  expect(x.password.value).toBe("PRIVATE_TRANSIENT");
  expect(x.wrapper.find('[name="preset"]').exists()).toBe(false);
  expect(x.wrapper.find('[name="thinking_style"]').exists()).toBe(false);
  expect(x.wrapper.find("[data-read-models]").exists()).toBe(false);
  expect(x.wrapper.text()).toContain("System One 不支持模型目录");
  const text = x.wrapper.text();
  expect(text).toContain("原生 decision");
  expect(text).toContain("非流式");
  expect(text).toContain("不与对话协议互转");
  expect(text).toContain("https://api.typesafe.ai/v1");
  expect(text).toContain("/systemone");
  expect(text).toContain("尚不支持 masking");
  expect(text).toContain("privacy_blocked");
  expect(text).toContain("不会自动关闭策略");
  expect(text).toContain("header 可选");
  expect(text).toContain("10000");
  expect(text).toContain("14 天");
  expect(text).toContain("不提供聊天 continuation");
  expect(text).toContain("不是新的鉴权方式");
  expect(text).toContain("不会发起探测");
  expect(text).toContain("旧 Core");
  expect(text).toContain("router_version 6");
  expect(text).toContain("匹配的 revision / snapshot");
  expect(text).toContain("不提供 conversation continuation");
  x.wrapper.unmount();
});

it("shows each new decision protocol's own non-stream, decision-only and pre-send usage notes", async () => {
  const protocols = ["openai-decisions", "gemini-decisions", "openrouter-decisions"] as const;
  for (const protocol of protocols) {
    const document = documentWith(custom({ protocol, base_url: PROTOCOL_META[protocol].base }));
    const x = mountProviderSetup(document, { providerId: "p" });
    await flushPromises();
    const text = x.wrapper.text();
    expect(text).toContain(PROTOCOL_META[protocol].label);
    expect(text).toContain(PROTOCOL_META[protocol].base);
    expect(text).toContain(PROTOCOL_META[protocol].path);
    expect(text).toContain("非流式");
    expect(text).toContain("只能和其他决策协议互转");
    expect(text).toContain("unsupported_feature");
    expect(text).toContain("零发送");
    expect(text).toContain("docs/decision-protocols.md");
    expect(text).toContain("privacy_blocked");
    expect(text).toContain("本机或局域网");
    expect(x.wrapper.find("[data-system-one-note]").exists()).toBe(false);
    expect(text).not.toContain("Session header 可选");
    expect(text).not.toContain("binding 配额");
    // Decision protocols have no model directory, but their output limit is
    // not the System One context convention and the field stays available.
    expect(x.wrapper.find("[data-read-models]").exists()).toBe(false);
    expect(x.wrapper.find("[data-decision-models]").exists()).toBe(true);
    x.wrapper.unmount();
  }
});

it("provider details show a new decision protocol without the System One-only note", async () => {
  const raw = configFixture();
  (raw.providers[1] as { protocol: string }).protocol = "openai-decisions";
  raw.providers[1]!.base_url = "https://api.openai.com/v1";
  const w = mount(Providers, { props: { document: decodeConfig(raw), snapshot: fixture(), connected: true, disabled: false } });
  await w.get('[data-provider-select="b"]').trigger("click");
  const detail = w.get('[data-provider-detail]');
  expect(detail.find("[data-system-one-detail]").exists()).toBe(false);
  const note = detail.get("[data-decision-detail]");
  expect(note.text()).toContain("OpenAI Decisions");
  expect(note.text()).toContain("非流式");
  expect(note.text()).toContain("只能和其他决策协议互转");
  expect(note.text()).toContain("unsupported_feature");
  expect(note.text()).toContain("docs/decision-protocols.md");
  expect(note.text()).toContain("privacy_blocked");
  expect(note.text()).toContain("本机或局域网");
  w.unmount();
});

it("System One blocks stale Chat-only fields until the explicit clear action", async () => {
  const document = documentWith(custom({ thinking_style: "deepseek", openrouter_quantizations: ["fp16"] }));
  const x = mountProviderSetup(document, { providerId: "p", password: "PRIVATE_TRANSIENT" });
  const provider = document.providers.find(item => item.id === "p")!;
  await flushPromises();
  await x.wrapper.get('select[name="protocol"]').setValue("system-one");
  expect(x.wrapper.text()).toContain("当前草稿还保留 Chat 专属参数，无法保存");
  expect(x.wrapper.text()).toContain("非 follow 思考参数");
  await x.wrapper.findAll("button").find(button => button.text() === "清除 Chat 专属参数")!.trigger("click");
  expect(provider.thinking_style).toBeUndefined();
  expect(provider.openrouter_quantizations).toBeUndefined();
  expect(provider.base_url).toBe("https://gateway.invalid/v1");
  expect(provider.models).toEqual([{ model: "big", upstream: "vendor/big" }]);
  expect(x.password.value).toBe("PRIVATE_TRANSIENT");
  x.wrapper.unmount();
});

it("keeps a saved System One envelope through both protocol switch directions", async () => {
  const raw: any = configFixture();
  raw.providers[1].protocol = "system-one";
  raw.providers[1].base_url = "https://api.cloudflare.com/client/v4/accounts/synthetic-account";
  raw.providers[1].system_one_upstream_format = "cloudflare-workers-ai";
  const base = decodeConfig(raw);
  const document = reactive(structuredClone(base));
  const x = mountProviderSetup(document, { providerId: "b", base });
  const provider = document.providers.find(item => item.id === "b")!;
  await flushPromises();

  await x.wrapper.get('select[name="protocol"]').setValue("openai-chat");
  expect(provider.protocol).toBe("openai-chat");
  expect(provider.system_one_upstream_format).toBe("cloudflare-workers-ai");
  expect(buildConfigPut(base, document).providers.find(item => item.id === "b")).not.toHaveProperty("system_one_upstream_format");

  await x.wrapper.get('select[name="protocol"]').setValue("system-one");
  expect(provider.system_one_upstream_format).toBe("cloudflare-workers-ai");
  expect(buildConfigPut(base, document).providers.find(item => item.id === "b")).toMatchObject({ system_one_upstream_format: "cloudflare-workers-ai" });

  provider.name = "Renamed";
  expect(buildConfigPut(base, document).providers.find(item => item.id === "b")).toMatchObject({
    name: "Renamed", protocol: "system-one", system_one_upstream_format: "cloudflare-workers-ai",
  });
  x.wrapper.unmount();
});

it("previews each protocol's base and target path and keeps saved model upstreams editable", async () => {
  const document = documentWith(custom());
  const x = mountProviderSetup(document, { providerId: "p" });
  const provider = document.providers.find(item => item.id === "p")!;
  await flushPromises();
  for (const protocol of PROTOCOLS) {
    await x.wrapper.get('select[name="protocol"]').setValue(protocol);
    expect(provider.protocol).toBe(protocol);
    expect(x.wrapper.text()).toContain(PROTOCOL_META[protocol].base);
    expect(x.wrapper.text()).toContain(PROTOCOL_META[protocol].path);
    expect(x.wrapper.get('input[name="base_url"]').attributes("placeholder")).toBe(PROTOCOL_META[protocol].base);
  }
  await x.wrapper.get('input[name="upstream-big"]').setValue("edited/wire-model");
  expect(provider.models).toEqual([{ model: "big", upstream: "edited/wire-model" }]);
  x.wrapper.unmount();
});

it("provider details show the canonical protocol without exposing the read-only snapshot api as an editor", async () => {
  const raw = configFixture();
  (raw.providers[1] as { protocol: string }).protocol = "anthropic-messages";
  raw.providers[1]!.base_url = "https://api.anthropic.com";
  const w = mount(Providers, { props: { document: decodeConfig(raw), snapshot: fixture(), connected: true, disabled: false } });
  await w.get('[data-provider-select="b"]').trigger("click");
  const detail = w.get('[data-provider-detail]');
  expect(detail.get('[data-provider-protocol]').text()).toContain("anthropic-messages");
  expect(detail.get('[data-provider-protocol]').text()).toContain("Messages");
  expect(detail.find('input[name="api"], select[name="api"]').exists()).toBe(false);
  w.unmount();
});

it("provider details explain System One native-only limits and keep the snapshot api read-only", async () => {
  const raw = configFixture();
  (raw.providers[1] as { protocol: string }).protocol = "system-one";
  raw.providers[1]!.base_url = "https://api.typesafe.ai/v1";
  const w = mount(Providers, { props: { document: decodeConfig(raw), snapshot: fixture(), connected: true, disabled: false } });
  await w.get('[data-provider-select="b"]').trigger("click");
  const detail = w.get('[data-provider-detail]');
  expect(detail.find('[data-system-one-detail]').exists()).toBe(true);
  const text = detail.text();
  expect(text).toContain("原生 decision");
  expect(text).toContain("非流式");
  expect(text).toContain("不与对话协议互转");
  expect(text).toContain("/systemone");
  expect(text).toContain("尚不支持 masking");
  expect(text).toContain("privacy_blocked");
  expect(text).toContain("10000");
  expect(text).toContain("14 天");
  expect(text).toContain("不提供聊天 continuation");
  expect(text).toContain("模型目录不支持");
  expect(text).not.toContain("可编辑 API");
  expect(detail.find('input[name="api"], select[name="api"]').exists()).toBe(false);
  w.unmount();
});
