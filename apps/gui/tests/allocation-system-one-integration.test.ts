// @vitest-environment jsdom
// T31/System One integration: a configured decision provider is an ordinary
// allocation member/target in the GUI. Mixed protocol families are a valid
// configuration draft; only the request admission layer may reject a mixed
// family. Saving still follows the existing whole-document revision/snapshot
// confirmation path.
import { afterEach, expect, it } from "vitest";
import { defineComponent, h, shallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import { buildConfigPut, configIssues, decodeConfig, PROTOCOLS, type ConfigDocument, type ConfigProvider } from "../src/control/config-client";
import { useConfiguration } from "../src/composables/useConfiguration";
import { useOperationNotice } from "../src/composables/useOperationNotice";
import { usePolicyDraft } from "../src/composables/usePolicyDraft";
import { emptyState, type ConnectionState } from "../src/control/state/store";
import type { FetchLike } from "../src/control/api/client";
import { v5Capabilities } from "./capability-fixture";
import { configFixture } from "./config-fixture";
import { fixture } from "./fake-control";
import { policyHarness } from "./routing/policy-harness";
import { routeHarness } from "./routing/harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); document.body.replaceChildren(); });
const q = <T extends Element = HTMLElement>(selector: string) => document.querySelector<T>(selector);
const v5 = () => new Response(JSON.stringify(v5Capabilities));
type Wire = ReturnType<typeof configFixture>;

function systemOneProvider(model = "small"): ConfigProvider {
  return {
    protocol: "system-one", id: "sys", name: "System One 决策", preset: null, base_url: "https://api.typesafe.ai/v1", cache_ttl_seconds: 0,
    auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" }, limits: { concurrency: 3 },
    models: [{ model, upstream: "decision/wire-small", limits: { concurrency: 1 } }],
  };
}
function allocationWire(): Wire {
  const raw: any = configFixture();
  raw.links[0].model = "small";
  raw.links[0].route = [{ group: "mix" }];
  raw.providers.push(systemOneProvider());
  raw.groups = [{ id: "mix", name: "混合分配", kind: "allocation", mode: "sequential", members: [{ provider: "a" }] }];
  return raw;
}
function conversationProvider(id: string, protocol: ConfigProvider["protocol"], base: string): ConfigProvider {
  return {
    protocol, id, name: `${id} 提供商`, preset: null, base_url: base, cache_ttl_seconds: 300,
    auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" }, limits: { concurrency: 2 },
    models: [{ model: "small", upstream: `${id}/wire-small`, limits: { concurrency: 1 } }],
  };
}
function contractWire(): any {
  return {
    router_version: 6, revision: "a".repeat(64),
    models: [{ id: "small", name: "小模型", context_limit: 10000, output_limit: 1000, thinking_levels: ["follow", "off"], thinking_known: false }],
    providers: [
      conversationProvider("chat", "openai-chat", "https://chat.example.invalid/v1"),
      conversationProvider("responses", "openai-responses", "https://responses.example.invalid/v1"),
      conversationProvider("messages", "anthropic-messages", "https://messages.example.invalid/v1"),
      conversationProvider("gemini", "gemini", "https://gemini.example.invalid/v1beta"),
      conversationProvider("ollama", "ollama", "http://127.0.0.1:11434"),
      systemOneProvider(),
      conversationProvider("openai-decisions", "openai-decisions", "https://api.openai.com/v1"),
      conversationProvider("gemini-decisions", "gemini-decisions", "https://generativelanguage.googleapis.com/v1beta"),
      conversationProvider("openrouter-decisions", "openrouter-decisions", "https://openrouter.ai/api"),
    ],
    links: [{ id: "build", models: ["small"], model: "small", route: [{ group: "mix" }], attempts: 2 }],
    schedules: [],
    groups: [
      { id: "legacy", name: "旧故障转移", kind: "failover", members: [{ provider: "chat" }] },
      { id: "mix", name: "混合分配", kind: "allocation", mode: "balanced", members: [{ provider: "messages" }, { provider: "sys" }, { provider: "chat" }] },
    ],
    presets: [], max_concurrent_requests: 32,
  };
}
function record(value: unknown): Record<string, any> {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("expected an object");
  return Object.fromEntries(Object.entries(value));
}
function list(value: unknown): any[] {
  if (!Array.isArray(value)) throw new Error("expected an array");
  return value;
}

it("selects, orders and saves a System One provider as an allocation direct member", async () => {
  const x = policyHarness("groups", wire => {
    wire.links[0].model = "small";
    wire.links[0].route = [{ group: "mix" }];
    wire.providers.push(systemOneProvider());
    wire.groups = [{ id: "mix", name: "混合分配", kind: "allocation", mode: "sequential", members: [{ provider: "a" }] }];
  }, {}, { capabilities: v5 });
  mounted.push(x);
  await flushPromises();

  q('[data-group-select="mix"]')!.click();
  await flushPromises();
  q('[data-edit-group="mix"]')!.click();
  await flushPromises();

  await x.wrapper.get("[data-open-member-picker]").trigger("click");
  const add = q<HTMLButtonElement>('[data-member-add="provider:sys"]')!;
  expect(add).not.toBeNull();
  expect(add.disabled).toBe(false);
  add.click();
  await flushPromises();
  expect(q('[data-member="provider:sys"]')).not.toBeNull();
  q('[data-member="provider:sys"]')!.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowUp", altKey: true, bubbles: true, cancelable: true }));
  await flushPromises();
  const mode = q<HTMLElement>("[data-allocation-mode]")!;
  mode.querySelector<HTMLElement>('[data-segment-value="balanced"]')!.click();
  await flushPromises();

  const draft = x.flow.session.value!.groups[0]!;
  if (draft.kind !== "allocation") throw new Error("editor emitted another kind");
  expect(draft).toMatchObject({ id: "mix", kind: "allocation", mode: "balanced", members: [{ provider: "sys" }, { provider: "a" }] });
  expect(q("[data-policy-issue]")).toBeNull();
  expect(q<HTMLButtonElement>("[data-policy-apply]")!.disabled).toBe(false);
  expect(x.puts).toHaveLength(0);

  q("[data-policy-apply]")!.click();
  await flushPromises();
  expect(x.puts).toHaveLength(1);
  const put = x.puts[0];
  expect(put.router_version).toBe(6);
  expect(put.base_revision).toBe("a".repeat(64));
  const providers = list(put.providers).map(record);
  expect(providers.map(provider => provider.id)).toEqual(["a", "b", "c", "sys"]);
  expect(providers.slice(0, 3).map(provider => provider.protocol)).toEqual(["openai-chat", "openai-chat", "openai-chat"]);
  expect(providers[3]).toMatchObject({
    protocol: "system-one", id: "sys", name: "System One 决策", base_url: "https://api.typesafe.ai/v1", cache_ttl_seconds: 0,
    limits: { concurrency: 3 }, models: [{ model: "small", upstream: "decision/wire-small", limits: { concurrency: 1 } }],
  });
  expect(list(put.groups).map(record).find(group => group.id === "mix")).toEqual({
    id: "mix", name: "混合分配", kind: "allocation", mode: "balanced", members: [{ provider: "sys" }, { provider: "a" }],
  });
  const link = record(list(put.links)[0]);
  expect(link.model).toBe("small");
  expect(link.route).toEqual([{ group: "mix" }]);
  expect(x.flow.session.value).toBeNull();
  expect(x.flow.message.value).toBe("组和时段已生效");
});

it("keeps a System One provider selectable as a target pin and route-list card", async () => {
  const x = routeHarness({ change: wire => { wire.providers.push(systemOneProvider("big")); } });
  mounted.push(x);
  await flushPromises();
  q('[data-row="build"] .region [data-card="target"]')!.click();
  await flushPromises();

  const pool = q('[data-pool="sys"]');
  expect(pool).not.toBeNull();
  expect(pool!.classList.contains("off")).toBe(false);
  expect(pool!.querySelector("[data-add]")).not.toBeNull();
  pool!.querySelector<HTMLButtonElement>("[data-add]")!.click();
  await flushPromises();
  expect(x.flow.edit.value!.intent.route).toEqual([{ provider: "a" }, { provider: "sys" }]);

  q("[data-temp-switch]")!.click();
  await flushPromises();
  expect([...document.querySelectorAll("[data-pin-choice]")].map(element => element.getAttribute("data-pin-choice"))).toContain("sys");
  q('[data-pin-choice="sys"]')!.click();
  await flushPromises();
  expect(x.flow.edit.value!.intent.pin).toBe("sys");
  expect(q("[data-target-now]")!.textContent).toContain("置顶");
});

it("roundtrips all nine protocols and mixed-family allocation metadata through the production config codec", () => {
  expect([...PROTOCOLS]).toEqual([
    "openai-chat", "openai-responses", "anthropic-messages", "gemini", "ollama", "system-one",
    "openai-decisions", "gemini-decisions", "openrouter-decisions",
  ]);
  const raw = contractWire();
  const document = decodeConfig(raw);
  expect(document.providers.map(provider => provider.protocol)).toEqual([...PROTOCOLS]);
  expect(configIssues(document)).toEqual([]);
  const decision = document.providers.find(provider => provider.id === "sys")!;
  expect(decision).toMatchObject({
    protocol: "system-one", name: "System One 决策", base_url: "https://api.typesafe.ai/v1", cache_ttl_seconds: 0,
    limits: { concurrency: 3 }, models: [{ model: "small", upstream: "decision/wire-small", limits: { concurrency: 1 } }],
  });

  const put = buildConfigPut(document, document);
  expect(put.router_version).toBe(6);
  expect(put.base_revision).toBe("a".repeat(64));
  expect(put.providers.map(provider => provider.protocol)).toEqual([...PROTOCOLS]);
  expect(put.providers.slice(0, 5).every(provider => provider.auth.type === "keep" && provider.cache_ttl_seconds === 300)).toBe(true);
  expect(put.providers[5]).toMatchObject({
    protocol: "system-one", name: "System One 决策", base_url: "https://api.typesafe.ai/v1", cache_ttl_seconds: 0,
    limits: { concurrency: 3 }, models: [{ model: "small", upstream: "decision/wire-small", limits: { concurrency: 1 } }],
  });
  expect(put.groups).toEqual(raw.groups);
  expect(record(put.links[0]).route).toEqual([{ group: "mix" }]);
});

it.each([
  ["unknown protocol", (raw: any) => { raw.providers[5].protocol = "system-one-v2"; }],
  ["case-alias protocol", (raw: any) => { raw.providers[5].protocol = "System-One"; }],
  ["unknown provider field", (raw: any) => { raw.providers[5].family = "decision"; }],
  ["unknown group kind", (raw: any) => { raw.groups[1].kind = "weighted"; }],
  ["unknown allocation mode", (raw: any) => { raw.groups[1].mode = "mystery"; }],
  ["missing member provider", (raw: any) => { raw.groups[1].members.push({ provider: "missing" }); }],
])("still rejects %s", (_name, change) => {
  const raw = contractWire();
  change(raw);
  expect(() => decodeConfig(raw)).toThrow("配置数据无效");
});

it("still rejects an allocation draft whose member cannot serve the route model", () => {
  const base = decodeConfig(contractWire());
  const unsupported = structuredClone(base);
  const big = structuredClone(unsupported.models[0]!);
  big.id = "big";
  unsupported.models.push(big);
  unsupported.links[0]!.models.push("big");
  unsupported.links[0]!.model = "big";
  expect(configIssues(unsupported).join()).toContain("不支持当前模型的提供商");
  expect(() => buildConfigPut(base, unsupported)).toThrow("配置数据无效");

  const missing = structuredClone(base);
  const mix = missing.groups.find(group => group.id === "mix");
  if (!mix || mix.kind !== "allocation") throw new Error("fixture is not allocation");
  mix.members.push({ provider: "missing" });
  expect(configIssues(missing).join()).toContain("引用了不存在的提供商或组");
  expect(() => buildConfigPut(base, missing)).toThrow("配置数据无效");
});

// Delayed snapshot publication: the PUT receipt and a fresh GET are not enough
// to claim success; only the matching config revision on the same connection is.
function gateHarness(input: Wire) {
  let wire = structuredClone(input);
  const snap = fixture(); snap.config_revision = wire.revision;
  const state = shallowRef<ConnectionState>({ ...emptyState(), phase: "connected", generation: 1, snapshot: snap });
  const puts: any[] = [];
  const fetch: FetchLike = async (url, init) => {
    if (url.endsWith("/failover/capabilities")) return v5();
    if (init.method === "GET") return new Response(JSON.stringify(wire));
    const put = JSON.parse(init.body!); puts.push(put);
    wire = { ...wire, revision: "b".repeat(64), groups: put.groups, schedules: put.schedules, links: put.links };
    return new Response(JSON.stringify({ revision: "b".repeat(64), warnings: [], selections: {} }));
  };
  const publish = () => {
    snap.config_revision = "b".repeat(64);
    snap.sequence = String(Number(snap.sequence) + 1);
    state.value = { ...state.value, snapshot: { ...snap } };
  };
  let config!: ReturnType<typeof useConfiguration>, policy!: ReturnType<typeof usePolicyDraft>;
  const wrapper = mount(defineComponent({ setup() {
    const notice = useOperationNotice();
    config = useConfiguration(state, fetch, notice);
    policy = usePolicyDraft(state, config, fetch, notice);
    return () => h("div");
  } }));
  mounted.push({ wrapper });
  return { state, puts, publish, get config() { return config; }, get policy() { return policy; } };
}

it("waits for the matching snapshot revision before a System One allocation save is effective", async () => {
  const x = gateHarness(allocationWire());
  await flushPromises();
  expect(x.policy.openGroup("mix")).toBe(true);
  const group = x.policy.session.value!.groups[0]!;
  if (group.kind !== "allocation") throw new Error("fixture is not allocation");
  x.policy.updateGroup({ ...group, mode: "balanced", members: [{ provider: "sys" }, { provider: "a" }] });

  expect(await x.policy.apply()).toBe(false);
  expect(x.puts).toHaveLength(1);
  expect(x.policy.busy.value).toBe(true);
  expect(x.policy.session.value).not.toBeNull();
  expect(x.policy.message.value).toContain("等待 Core 确认");
  expect(x.policy.message.value).not.toContain("已生效");
  expect(x.policy.applied.value).toBeNull();
  // The reloaded GET already has the new revision, but the authoritative
  // snapshot still carries the old one: this is not confirmation.
  expect(x.config.document.value?.revision).toBe("b".repeat(64));
  expect(x.config.currentDocument.value).toBeNull();

  x.publish();
  await flushPromises();
  await flushPromises();
  expect(x.policy.busy.value).toBe(false);
  expect(x.policy.session.value).toBeNull();
  expect(x.policy.message.value).toBe("组和时段已生效");
  expect(x.policy.applied.value).toMatchObject({ kind: "group", id: "mix", isNew: false });
});
