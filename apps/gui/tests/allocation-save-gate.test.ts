// @vitest-environment jsdom
// T30: every whole-document PUT entry shares one verified capability/document
// gate. exact4 keeps its old operations; allocation content needs exact5, and
// unknown or unverified capabilities never reach the config PUT.
import { afterEach, describe, expect, it, vi } from "vitest";
import { defineComponent, h, nextTick, shallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import ConfigEditor from "../src/components/ConfigEditor.vue";
import { useConfiguration } from "../src/composables/useConfiguration";
import { usePolicyDraft } from "../src/composables/usePolicyDraft";
import { useRequestLimit } from "../src/composables/useRequestLimit";
import { useRouteDraft } from "../src/composables/useRouteDraft";
import { useOperationNotice } from "../src/composables/useOperationNotice";
import { emptyState, type ConnectionState } from "../src/control/state/store";
import type { FetchLike } from "../src/control/api/client";
import { decodeConfig } from "../src/control/config-client";
import { NO_ROUTING_EXTENSIONS, setRoutingExtensions } from "../src/control/routing-extensions";
import { configFixture } from "./config-fixture";
import { fixture } from "./fake-control";
import { v3Capabilities, v4Capabilities, v5Capabilities } from "./capability-fixture";

const wrappers: { unmount(): void }[] = [];
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); localStorage.clear(); vi.useRealTimers(); setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] }); });
const REV1 = "a".repeat(64), REV2 = "b".repeat(64);
type Wire = ReturnType<typeof configFixture>;
type PutBody = Record<string, unknown>;
function record(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("expected an object");
  return Object.fromEntries(Object.entries(value));
}
function list(value: unknown): unknown[] {
  if (!Array.isArray(value)) throw new Error("expected an array");
  return value;
}
function parsePut(text: string | undefined): PutBody {
  const value: unknown = JSON.parse(text ?? "{}");
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("PUT body is not an object");
  return Object.fromEntries(Object.entries(value));
}

function failoverWire(): Wire {
  const raw = configFixture();
  Object.assign(raw.providers[0], { limits: { concurrency: 2, rates: [{ unit: "requests", per: "second", limit: 3 }] } });
  raw.groups = [{ id: "old", name: "旧组", kind: "failover", members: [{ provider: "a" }] }];
  return raw;
}
function allocationWire(): Wire {
  const raw = configFixture();
  Object.assign(raw.providers[0], { limits: { concurrency: 2 } });
  raw.providers[1].models.push({ model: "big" });
  raw.groups = [
    { id: "old", name: "旧组", kind: "failover", members: [{ provider: "a" }] },
    { id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ group: "old" }, { provider: "b" }] },
    { id: "bal", name: "均衡", kind: "allocation", mode: "balanced", members: [{ provider: "a" }, { provider: "b" }] },
  ];
  raw.links[0].route = [{ group: "seq" }];
  return raw;
}
function instanceAllocationWire(): Wire {
  const raw = configFixture();
  raw.router_version = 7;
  raw.providers[0].models[0] = { model: "big", upstream: "big-upstream", spec: { context_limit: 100000, output_limit: 10000, tools: true } } as (typeof raw.providers)[number]["models"][number];
  raw.groups = [
    { id: "inst", name: "实例分配", kind: "allocation", mode: "balanced", spec_mode: "min", members: [{ provider: "a", model: "big" }, { provider: "b", model: "small" }] },
  ];
  raw.links[0].spec_mode = "min";
  raw.links[0].route = [{ group: "inst" }];
  return raw;
}
function unknownKindWire(): Wire {
  const raw = configFixture();
  raw.groups = [{ id: "future", name: "未来", kind: "future", members: [] }];
  return raw;
}
const capabilities = (value: unknown) => () => new Response(JSON.stringify(value));
const v4 = capabilities(v4Capabilities), v5 = capabilities(v5Capabilities);
function verifyExtensions(x: ReturnType<typeof harness>, instanceAllocationGroups: boolean) {
  const state = x.state.value;
  const scope = `${state.generation}/${state.snapshot!.server_epoch}/${state.snapshot!.settings.config_path}`;
  setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [], instance_allocation_groups: instanceAllocationGroups }, scope);
}
function deferred<T>() { let resolve!: (value: T) => void; const promise = new Promise<T>(r => resolve = r); return { promise, resolve }; }

interface HarnessOptions {
  wire?: Wire;
  capabilities?: () => Response | Promise<Response>;
  putResponse?: (body: PutBody) => Response | Promise<Response> | undefined;
  publish?: boolean;
  warnings?: string[];
}
function harness(options: HarnessOptions = {}) {
  let wire = structuredClone(options.wire ?? configFixture());
  const snap = fixture();
  snap.config_revision = wire.revision;
  snap.settings.config_path = "/fake/t30";
  snap.endpoints[0] = { ...snap.endpoints[0], id: "build", models: ["big", "small"], model: "big", upstreams: [{ provider: "a", model: "big" }] };
  snap.selections[0] = { ...snap.selections[0], endpoint: "build", current: "a" };
  const state = shallowRef<ConnectionState>({ ...emptyState(), phase: "connected", generation: 1, snapshot: snap });
  const calls: { url: string; method: string; body?: string }[] = [], puts: PutBody[] = [];
  const publish = (revision = REV2) => {
    snap.config_revision = revision; snap.sequence = String(Number(snap.sequence) + 1);
    state.value = { ...state.value, snapshot: { ...snap } };
  };
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, method: init.method, body: init.body });
    if (url.endsWith("/failover/capabilities")) return (options.capabilities ?? v4)();
    if (url.endsWith("/api/v3/config") && init.method === "GET") return new Response(JSON.stringify(wire));
    if (url.endsWith("/api/v3/config") && init.method === "PUT") {
      const body = parsePut(init.body);
      puts.push(body);
      const custom = await options.putResponse?.(body);
      if (custom) return custom;
      const next = structuredClone(wire);
      next.revision = REV2;
      if (typeof body.max_concurrent_requests === "number") next.max_concurrent_requests = body.max_concurrent_requests;
      wire = next;
      if (options.publish !== false) publish();
      return new Response(JSON.stringify({ revision: REV2, warnings: options.warnings ?? [], selections: {} }));
    }
    throw new Error(`unexpected ${init.method} ${url}`);
  };
  let config!: ReturnType<typeof useConfiguration>, policy!: ReturnType<typeof usePolicyDraft>;
  let route!: ReturnType<typeof useRouteDraft>, limit!: ReturnType<typeof useRequestLimit>, notice!: ReturnType<typeof useOperationNotice>;
  const wrapper = mount(defineComponent({ setup() {
    notice = useOperationNotice();
    config = useConfiguration(state, fetch, notice);
    policy = usePolicyDraft(state, config, fetch, notice);
    route = useRouteDraft(state, config, fetch, notice);
    limit = useRequestLimit(state, config, fetch, notice);
    return () => config.editor.value && config.editor.value.kind !== "import"
      ? h(ConfigEditor, { session: config.editor.value, busy: config.busy.value, available: config.available.value, message: config.message.value, onSave: config.save, onClose: config.close })
      : h("div");
  } }));
  wrappers.push(wrapper);
  return {
    wrapper, state, calls, puts, publish,
    get config() { return config; }, get policy() { return policy; }, get route() { return route; },
    get limit() { return limit; }, get notice() { return notice; }, wire: () => wire,
  };
}
const configPuts = (x: ReturnType<typeof harness>) => x.calls.filter(c => c.method === "PUT" && c.url.endsWith("/api/v3/config"));

describe("allocation save gate", () => {
  it("exact5 writes allocation mode and ordered members through one whole router6 PUT", async () => {
    const x = harness({ wire: allocationWire(), capabilities: v5 }); await flushPromises();
    expect(x.config.routingCapabilitiesReady.value).toBe(true);
    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    draft.models[0].name = "更新后";
    await x.config.save(draft, {});
    expect(x.puts).toHaveLength(1);
    const body = x.puts[0]!;
    expect(body.router_version).toBe(6);
    expect(body.base_revision).toBe(REV1);
    expect(body.max_concurrent_requests).toBe(32);
    const providers = list(body.providers).map(record);
    expect(providers[0]!.protocol).toBe("openai-chat");
    expect(providers[0]!.limits).toEqual({ concurrency: 2 });
    expect(body.groups).toEqual([
      { id: "old", name: "旧组", kind: "failover", members: [{ provider: "a" }] },
      { id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ group: "old" }, { provider: "b" }] },
      { id: "bal", name: "均衡", kind: "allocation", mode: "balanced", members: [{ provider: "a" }, { provider: "b" }] },
    ]);
    expect(x.config.editor.value).toBeNull();
  });

  it("refuses every whole-document PUT entry when exact4 sees an allocation document", async () => {
    const x = harness({ wire: allocationWire(), capabilities: v4 }); await flushPromises();
    expect(x.config.routingCapabilitiesReady.value).toBe(true);

    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    draft.models[0].name = "不能保存";
    await x.config.save(draft, {});
    expect(x.config.editor.value).not.toBeNull();
    expect(x.config.message.value).toContain("分配组");

    expect(x.policy.openGroup("old")).toBe(false);
    expect(x.policy.session.value).toBeNull();
    expect(await x.policy.apply()).toBe(false);
    expect(x.policy.message.value).toContain("分配组");

    expect(x.route.open("build", "switch")).toBe(true);
    x.route.edit.value!.intent.attempts = 3;
    await x.route.apply();
    expect(x.route.edit.value).not.toBeNull();
    expect(x.route.message.value).toContain("分配组");

    x.limit.setInput("64");
    expect(await x.limit.save()).toBe(false);
    expect(x.limit.input.value).toBe("64");
    expect(x.limit.status.value).toContain("分配组");
    expect(configPuts(x)).toHaveLength(0);
  });

  it("keeps allocation mode and member order through a policy draft, without lossy projection", async () => {
    const x = harness({ wire: allocationWire(), capabilities: v5 }); await flushPromises();
    const before = structuredClone(x.config.currentDocument.value!.groups.find(g => g.id === "seq")!);
    expect(x.policy.openGroup("seq")).toBe(true);
    const opened = x.policy.session.value!.groups[0]!;
    if (opened.kind !== "allocation") throw new Error("fixture is not allocation");
    x.policy.updateGroup({ ...opened, name: "顺序 2", members: [...opened.members].reverse() });
    expect(x.config.currentDocument.value!.groups.find(g => g.id === "seq")).toEqual(before);
    expect(await x.policy.apply()).toBe(true);
    expect(x.puts).toHaveLength(1);
    expect(list(x.puts[0]!.groups)[1]).toEqual({
      id: "seq", name: "顺序 2", kind: "allocation", mode: "sequential", members: [{ provider: "b" }, { group: "old" }],
    });
    expect(x.config.currentDocument.value!.groups.find(g => g.id === "seq")).toEqual(before);
    expect(x.policy.session.value).toBeNull();
  });

  it("requires an explicit legal allocation mode before creating a draft", async () => {
    const x = harness({ wire: failoverWire(), capabilities: v5 }); await flushPromises();
    const invoke = (kind: string, mode?: string): unknown => mode === undefined
      ? Reflect.apply(x.policy.newGroup, undefined, [kind])
      : Reflect.apply(x.policy.newGroup, undefined, [kind, mode]);
    expect(invoke("allocation")).toBe(false);
    expect(invoke("allocation", "alternating")).toBe(false);
    expect(x.policy.session.value).toBeNull();
    expect(x.policy.message.value).toContain("分配组");

    expect(x.policy.newGroup("allocation", "balanced")).toBe(true);
    const created = x.policy.session.value!.groups[0]!;
    if (created.kind !== "allocation") throw new Error("new group is not allocation");
    expect(created).toMatchObject({ name: "新的分配组", kind: "allocation", mode: "balanced", members: [] });
    expect(x.config.currentDocument.value!.groups.some(g => g.id === created.id)).toBe(false);
  });

  it("keeps exact4 non-allocation edits, limits and the other two group kinds", async () => {
    const x = harness({ wire: failoverWire(), capabilities: v4 }); await flushPromises();
    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    draft.models[0].name = "更新后";
    await x.config.save(draft, {});
    expect(x.puts).toHaveLength(1);
    expect(list(x.puts[0]!.providers).map(record)[0]).toMatchObject({ protocol: "openai-chat", limits: { concurrency: 2, rates: [{ unit: "requests", per: "second", limit: 3 }] } });

    expect(x.policy.openGroup("old")).toBe(true);
    const group = x.policy.session.value!.groups[0]!;
    x.policy.updateGroup({ ...group, name: "旧组 2" });
    expect(await x.policy.apply()).toBe(true);
    expect(x.policy.session.value).toBeNull();

    expect(x.policy.newGroup("failover")).toBe(true);
    expect(x.policy.newGroup("allocation", "balanced")).toBe(false);
    expect(x.policy.message.value).toContain("分配组");
    x.policy.close();
    expect(x.policy.newGroup("rules")).toBe(true);
    x.policy.close();

    expect(x.route.open("build", "switch")).toBe(true);
    x.route.edit.value!.intent.attempts = 3;
    await x.route.apply(); await flushPromises();
    expect(x.route.edit.value).toBeNull();
    const routePut = x.puts.at(-1)!;
    expect(record(list(routePut.links)[0]!).attempts).toBe(3);
    expect(routePut.max_concurrent_requests).toBe(32);
    expect(list(x.puts[1]!.groups)[0]).toMatchObject({ id: "old", name: "旧组 2", kind: "failover" });

    x.limit.setInput("64");
    expect(await x.limit.save()).toBe(true);
    expect(x.puts.at(-1)!.max_concurrent_requests).toBe(64);
    expect(configPuts(x)).toHaveLength(4);
  });
});

describe("instance allocation capability gate", () => {
  it("keeps the legacy allocation path writable while refusing the additive variant without its flag", async () => {
    const x = harness({ wire: instanceAllocationWire(), capabilities: v5 }); await flushPromises();
    expect(x.config.allocationSupported.value).toBe(true);
    expect(x.config.instanceAllocationSupported.value).toBe(false);

    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    draft.models[0].name = "不能保存";
    await x.config.save(draft, {});
    expect(x.puts).toHaveLength(0);
    expect(x.config.message.value).toContain("实例分配组");

    expect(x.policy.openGroup("inst")).toBe(false);
    expect(x.policy.message.value).toContain("实例分配组");
    expect(x.route.open("build", "switch")).toBe(true);
    x.route.edit.value!.intent.attempts = 3;
    await x.route.apply();
    expect(x.puts).toHaveLength(0);
    expect(x.route.message.value).toContain("实例分配组");
  });

  it("writes the instance allocation variant only when the additive flag is reported", async () => {
    const x = harness({ wire: instanceAllocationWire(), capabilities: v5 }); await flushPromises();
    verifyExtensions(x, true); await flushPromises();
    expect(x.config.instanceAllocationSupported.value).toBe(true);
    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    draft.models[0].name = "可以保存";
    await x.config.save(draft, {});
    expect(x.puts).toHaveLength(1);
    expect(x.puts[0]!.router_version).toBe(7);
    expect(list(x.puts[0]!.groups)[0]).toEqual({
      id: "inst", name: "实例分配", kind: "allocation", mode: "balanced", spec_mode: "min",
      members: [{ provider: "a", model: "big" }, { provider: "b", model: "small" }],
    });
  });

  it("still requires the old allocation capability even when the additive flag is on", async () => {
    const x = harness({ wire: instanceAllocationWire(), capabilities: capabilities(v4Capabilities) }); await flushPromises();
    verifyExtensions(x, true); await flushPromises();
    expect(x.config.instanceAllocationSupported.value).toBe(false);
    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    draft.models[0].name = "不能保存";
    await x.config.save(draft, {});
    expect(x.puts).toHaveLength(0);
    expect(x.config.message.value).toContain("分配组");
  });
});

describe("allocation capability gate", () => {
  it.each([
    ["v3", v3Capabilities],
    ["v5 missing allocation", { ...v4Capabilities, version: 5 }],
    ["missing limits", { version: 4, max_attempts: 4, default_attempts: 2, retryable_statuses: v4Capabilities.retryable_statuses }],
    ["unknown capability field", { ...v4Capabilities, allocation2: v5Capabilities.allocation }],
  ])("fails closed for %s on every PUT entry", async (_name, capability) => {
    const x = harness({ wire: allocationWire(), capabilities: capabilities(capability) }); await flushPromises();
    expect(x.config.routingCapabilitiesReady.value).toBe(false);
    x.config.open("model", "big");
    const draft = decodeConfig(structuredClone(x.wire()));
    await x.config.save({ ...draft, revision: REV1 }, {});
    expect(x.policy.openGroup("seq")).toBe(false);
    expect(await x.policy.apply()).toBe(false);
    expect(x.route.open("build", "switch")).toBe(false);
    x.limit.setInput("64");
    expect(await x.limit.save()).toBe(false);
    expect(configPuts(x)).toHaveLength(0);
  });

  it("never opens or saves when the config decoder rejects an unknown group kind", async () => {
    const x = harness({ wire: unknownKindWire(), capabilities: v5 }); await flushPromises();
    expect(x.config.currentDocument.value).toBeNull();
    x.config.open("model", "big");
    expect(x.config.editor.value).toBeNull();
    expect(x.policy.openGroup("future")).toBe(false);
    expect(x.route.open("build", "switch")).toBe(false);
    x.limit.setInput("64");
    expect(await x.limit.save()).toBe(false);
    expect(configPuts(x)).toHaveLength(0);
  });

  it("ignores a late exact5 capability from the replaced connection epoch", async () => {
    const first = deferred<Response>(), second = deferred<Response>();
    let reads = 0;
    const x = harness({ wire: allocationWire(), capabilities: () => ++reads === 1 ? first.promise : second.promise });
    await flushPromises();
    const next = structuredClone(x.state.value.snapshot!);
    next.sequence = String(Number(next.sequence) + 1);
    next.server_epoch = "bbbbbbbb-0000-4000-8000-bbbbbbbbbbbb";
    x.state.value = { ...x.state.value, generation: 2, snapshot: next };
    await flushPromises();
    first.resolve(new Response(JSON.stringify(v5Capabilities))); await flushPromises();
    expect(x.config.routingCapabilitiesReady.value).toBe(false);
    x.config.open("model", "big");
    const draft = structuredClone(x.wire());
    await x.config.save(decodeConfig(draft), {});
    expect(configPuts(x)).toHaveLength(0);

    second.resolve(new Response(JSON.stringify(v3Capabilities))); await flushPromises();
    await x.config.save(decodeConfig(draft), {});
    expect(x.config.routingCapabilitiesReady.value).toBe(false);
    expect(configPuts(x)).toHaveLength(0);
  });
});

describe("allocation draft confirmation", () => {
  it("does not claim success before a matching snapshot, and a timeout keeps the draft", async () => {
    vi.useFakeTimers();
    const x = harness({ wire: allocationWire(), capabilities: v5, publish: false }); await flushPromises();
    expect(x.route.open("build", "switch")).toBe(true);
    x.route.edit.value!.intent.attempts = 3;
    await x.route.apply(); await flushPromises();
    expect(configPuts(x)).toHaveLength(1);
    expect(x.route.busy.value).toBe(true);
    expect(x.route.edit.value).not.toBeNull();
    expect(x.notice.current.value).toBeNull();
    await vi.advanceTimersByTimeAsync(5000); await flushPromises();
    expect(x.route.busy.value).toBe(false);
    expect(x.route.edit.value).not.toBeNull();
    expect(x.notice.current.value?.error).toBe(true);
    expect(x.notice.current.value?.text ?? "").not.toContain("已生效");
    vi.useRealTimers();
  });

  it("keeps a policy draft and reloads after 409 instead of claiming success", async () => {
    const x = harness({
      wire: allocationWire(), capabilities: v5,
      putResponse: () => new Response(JSON.stringify({ error: { code: "config_revision_conflict" } }), { status: 409 }),
    }); await flushPromises();
    expect(x.policy.openGroup("seq")).toBe(true);
    const group = x.policy.session.value!.groups[0]!;
    x.policy.updateGroup({ ...group, name: "冲突后保留" });
    expect(await x.policy.apply()).toBe(false);
    expect(x.policy.session.value).not.toBeNull();
    expect(x.policy.session.value!.groups[0]!.name).toBe("冲突后保留");
    expect(x.policy.message.value).toContain("重新整理");
    expect(x.notice.current.value?.error).toBe(true);
    expect(configPuts(x)).toHaveLength(1);
  });
});

describe("snapshot-confirmed whole-document saves", () => {
  it("does not PUT a retained editor after the configuration decoder rejects the current document", async () => {
    const x = harness({ wire: allocationWire(), capabilities: v5 }); await flushPromises();
    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    draft.models[0].name = "retained";
    x.wire().groups = unknownKindWire().groups;
    expect(await x.config.reload()).toBe(false);
    expect(x.config.currentDocument.value).toBeNull();
    expect(x.config.editor.value).not.toBeNull();
    await x.config.save(draft, {});
    expect(configPuts(x)).toHaveLength(0);
    expect(x.config.editor.value).not.toBeNull();
  });

  it("blocks all four whole-document entries once the current document cannot be decoded", async () => {
    const x = harness({ wire: allocationWire(), capabilities: v5 }); await flushPromises();
    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    draft.models[0].name = "blocked";
    expect(x.policy.openGroup("seq")).toBe(true);
    const group = x.policy.session.value!.groups[0]!;
    x.policy.updateGroup({ ...group, name: "blocked" });
    expect(x.route.open("build", "switch")).toBe(true);
    x.route.edit.value!.intent.attempts = 3;
    x.limit.setInput("64");

    x.wire().groups = unknownKindWire().groups;
    expect(await x.config.reload()).toBe(false);
    expect(x.config.currentDocument.value).toBeNull();
    await x.config.save(draft, {});
    expect(await x.policy.apply()).toBe(false);
    await x.route.apply();
    expect(await x.limit.save()).toBe(false);

    expect(configPuts(x)).toHaveLength(0);
    expect(x.config.editor.value).not.toBeNull();
    expect(x.policy.session.value).not.toBeNull();
    expect(x.route.edit.value).not.toBeNull();
    expect(x.limit.input.value).toBe("64");
  });

  it("keeps a provider/model draft open until the matching snapshot, then confirms once", async () => {
    const x = harness({ wire: allocationWire(), capabilities: v5, publish: false }); await flushPromises();
    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    draft.models[0].name = "pending";
    await x.config.save(draft, {});
    expect(configPuts(x)).toHaveLength(1);
    expect(x.config.busy.value).toBe(true);
    expect(x.config.editor.value).not.toBeNull();
    expect(x.notice.current.value?.error === false).toBe(false);

    x.publish(); await flushPromises(); await flushPromises();
    expect(x.config.busy.value).toBe(false);
    expect(x.config.editor.value).toBeNull();
    expect(x.notice.current.value?.error).toBe(false);
    expect(x.notice.current.value?.text).toBe("配置已保存");
  });

  it("times out an unconfirmed provider/model save without closing the form", async () => {
    vi.useFakeTimers();
    const x = harness({ wire: allocationWire(), capabilities: v5, publish: false }); await flushPromises();
    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    draft.models[0].name = "timeout";
    await x.config.save(draft, {});
    expect(x.config.busy.value).toBe(true);
    await vi.advanceTimersByTimeAsync(5000); await flushPromises();
    expect(x.config.busy.value).toBe(false);
    expect(x.config.editor.value).not.toBeNull();
    expect(x.notice.current.value?.error).toBe(true);
    expect(x.notice.current.value?.text ?? "").not.toContain("配置已保存");
    vi.useRealTimers();
  });

  it("keeps a policy draft until the matching snapshot, then completes the existing flow", async () => {
    const x = harness({ wire: allocationWire(), capabilities: v5, publish: false }); await flushPromises();
    expect(x.policy.openGroup("seq")).toBe(true);
    const group = x.policy.session.value!.groups[0]!;
    x.policy.updateGroup({ ...group, name: "pending" });
    expect(await x.policy.apply()).toBe(false);
    expect(x.policy.session.value).not.toBeNull();
    expect(x.policy.busy.value).toBe(true);
    expect(x.notice.current.value?.error === false).toBe(false);

    x.publish(); await flushPromises(); await flushPromises();
    expect(x.policy.busy.value).toBe(false);
    expect(x.policy.session.value).toBeNull();
    expect(x.notice.current.value?.error).toBe(false);
    expect(x.notice.current.value?.text).toBe("组和时段已生效");
  });

  it("times out an unconfirmed policy save without clearing the draft", async () => {
    vi.useFakeTimers();
    const x = harness({ wire: allocationWire(), capabilities: v5, publish: false }); await flushPromises();
    expect(x.policy.openGroup("seq")).toBe(true);
    const group = x.policy.session.value!.groups[0]!;
    x.policy.updateGroup({ ...group, name: "timeout" });
    expect(await x.policy.apply()).toBe(false);
    expect(x.policy.busy.value).toBe(true);
    await vi.advanceTimersByTimeAsync(5000); await flushPromises();
    expect(x.policy.busy.value).toBe(false);
    expect(x.policy.session.value).not.toBeNull();
    expect(x.policy.session.value!.groups[0]!.name).toBe("timeout");
    expect(x.notice.current.value?.error).toBe(true);
    expect(x.notice.current.value?.text ?? "").not.toContain("已生效");
    vi.useRealTimers();
  });

  it("rejects a late policy confirmation after the connection scope changes", async () => {
    const x = harness({ wire: allocationWire(), capabilities: v5, publish: false }); await flushPromises();
    expect(x.policy.openGroup("seq")).toBe(true);
    const group = x.policy.session.value!.groups[0]!;
    x.policy.updateGroup({ ...group, name: "scope" });
    expect(await x.policy.apply()).toBe(false);
    const next = structuredClone(x.state.value.snapshot!);
    next.sequence = String(Number(next.sequence) + 1);
    next.server_epoch = "bbbbbbbb-0000-4000-8000-bbbbbbbbbbbb";
    x.state.value = { ...x.state.value, generation: 2, snapshot: next };
    await flushPromises();
    expect(x.policy.busy.value).toBe(false);
    expect(x.policy.session.value).not.toBeNull();
    expect(x.notice.current.value?.error).toBe(true);

    x.publish(); await flushPromises(); await flushPromises();
    expect(x.notice.current.value?.text ?? "").not.toContain("已生效");
    expect(x.policy.session.value).not.toBeNull();
  });
});

describe("configuration confirmation regression boundaries", () => {
  it("retains the real provider form through reconnect, with only an explicit retry reaching the old-base 409 discard", async () => {
    vi.useFakeTimers();
    let attempts = 0;
    const x = harness({ capabilities: v5, publish: false, putResponse: () => ++attempts === 1 ? undefined : new Response("{}", { status: 409 }) });
    await flushPromises();
    x.config.open("provider", "a"); await nextTick();
    await x.wrapper.get('[name="name"]').setValue("retained provider");
    await x.wrapper.get('[name="password"]').setValue("SYNTHETIC_PENDING_KEY");
    await x.wrapper.get("form").trigger("submit"); await flushPromises();
    const editor = x.config.editor.value, form = x.wrapper.get("form").element;
    expect(x.config.document.value?.revision).toBe(REV2);
    expect(x.state.value.snapshot?.config_revision).toBe(REV1);
    expect(x.config.busy.value).toBe(true);

    x.state.value = { ...x.state.value, phase: "reconnecting", generation: 2 };
    await nextTick();
    expect(x.config.busy.value).toBe(false);
    expect(x.config.editor.value).toBe(editor);
    expect(x.wrapper.get("form").element).toBe(form);
    expect(x.wrapper.get<HTMLInputElement>('[name="name"]').element.value).toBe("retained provider");
    expect(x.wrapper.get<HTMLInputElement>('[name="password"]').element.value).toBe("SYNTHETIC_PENDING_KEY");
    expect(x.notice.current.value?.error).toBe(true);

    x.state.value = { ...x.state.value, phase: "connected" }; x.publish(); await flushPromises();
    await vi.advanceTimersByTimeAsync(5000); await flushPromises();
    expect(x.config.editor.value).toBe(editor);
    expect(configPuts(x)).toHaveLength(1);
    expect(x.notice.current.value?.error).toBe(true);
    expect(x.wrapper.text()).not.toContain("SYNTHETIC_PENDING_KEY");
    expect(JSON.stringify({ ...localStorage })).not.toContain("SYNTHETIC_PENDING_KEY");

    await x.wrapper.get("form").trigger("submit"); await flushPromises();
    expect(x.puts).toHaveLength(2);
    expect(x.puts[1]!.base_revision).toBe(REV1);
    expect(x.config.editor.value).toBeNull();
    x.config.open("provider", "a"); await nextTick();
    expect(x.wrapper.get<HTMLInputElement>('[name="password"]').element.value).toBe("");
  });

  it("lets close discard the retained form and ignores the old confirmation after opening a new draft", async () => {
    vi.useFakeTimers();
    const x = harness({ capabilities: v5, publish: false }); await flushPromises();
    x.config.open("model", "big");
    await x.config.save(structuredClone(x.config.currentDocument.value!), {});
    x.state.value = { ...x.state.value, phase: "reconnecting", generation: 2 }; await nextTick();
    expect(x.config.editor.value).not.toBeNull();
    x.config.close(); await nextTick();
    expect(x.wrapper.find("form").exists()).toBe(false);
    x.state.value = { ...x.state.value, phase: "connected" }; x.publish(); await flushPromises();
    x.config.open("model", "small"); await nextTick();
    const newer = x.config.editor.value;
    await x.wrapper.get('[name="name"]').setValue("newer draft");
    x.publish(); await nextTick(); await vi.advanceTimersByTimeAsync(5000); await flushPromises();
    expect(x.config.editor.value).toBe(newer);
    expect(x.wrapper.get<HTMLInputElement>('[name="name"]').element.value).toBe("newer draft");
    expect(x.notice.current.value).toBeNull();
    expect(configPuts(x)).toHaveLength(1);
  });

  it.each(["epoch", "config path"])("discards a retained draft rather than saving it into a different %s", async boundary => {
    const x = harness({ capabilities: v5, publish: false }); await flushPromises();
    x.config.open("model", "big");
    const draft = structuredClone(x.config.currentDocument.value!);
    await x.config.save(draft, {});
    x.state.value = { ...x.state.value, phase: "reconnecting", generation: 2 }; await nextTick();
    expect(x.config.editor.value).not.toBeNull();
    const next = structuredClone(x.state.value.snapshot!);
    if (boundary === "epoch") next.server_epoch = "bbbbbbbb-0000-4000-8000-bbbbbbbbbbbb";
    else next.settings.config_path = "/fake/other-core";
    x.state.value = { ...x.state.value, phase: "connected", snapshot: next }; await flushPromises();
    expect(x.config.editor.value).toBeNull();
    await x.config.save(draft, {});
    expect(configPuts(x)).toHaveLength(1);
  });

  it("keeps ordinary unsaved-editor disconnect cleanup", async () => {
    const x = harness({ capabilities: v5 }); await flushPromises();
    x.config.open("provider", "a"); await nextTick();
    await x.wrapper.get('[name="password"]').setValue("SYNTHETIC_UNSAVED_KEY");
    x.state.value = { ...x.state.value, phase: "reconnecting", generation: 2 }; await nextTick();
    expect(x.config.editor.value).toBeNull();
    expect(x.wrapper.find("form").exists()).toBe(false);
    expect(configPuts(x)).toHaveLength(0);
  });

  it("still discards an unconfirmed form on an explicit disconnect", async () => {
    const x = harness({ capabilities: v5, publish: false }); await flushPromises();
    x.config.open("model", "big");
    await x.config.save(structuredClone(x.config.currentDocument.value!), {});
    x.state.value = { ...x.state.value, phase: "reconnecting", generation: 2 }; await nextTick();
    expect(x.config.editor.value).not.toBeNull();
    x.state.value = { ...x.state.value, phase: "disconnected", generation: 3 }; await nextTick();
    expect(x.config.editor.value).toBeNull();
    expect(x.wrapper.find("form").exists()).toBe(false);
  });

  it("ignores an old scope's late PUT failure while a new draft save is busy", async () => {
    const first = deferred<Response>(), second = deferred<Response>();
    let attempts = 0;
    const x = harness({ capabilities: v5, putResponse: () => ++attempts === 1 ? first.promise : second.promise }); await flushPromises();
    x.config.open("model", "big");
    const oldSave = x.config.save(structuredClone(x.config.currentDocument.value!), {}); await flushPromises();
    const next = structuredClone(x.state.value.snapshot!);
    next.server_epoch = "bbbbbbbb-0000-4000-8000-bbbbbbbbbbbb";
    x.state.value = { ...x.state.value, generation: 2, snapshot: next }; await flushPromises();
    expect(x.config.editor.value).toBeNull();
    expect(x.config.busy.value).toBe(false);
    x.config.open("model", "small"); await nextTick();
    const newer = x.config.editor.value;
    const newSave = x.config.save(structuredClone(x.config.currentDocument.value!), {}); await flushPromises();
    first.resolve(new Response("{}", { status: 409 })); await oldSave; await nextTick();
    expect(x.config.editor.value).toBe(newer);
    expect(x.config.busy.value).toBe(true);
    expect(x.notice.current.value).toBeNull();
    x.wire().revision = REV2;
    next.config_revision = REV2; next.sequence = String(Number(next.sequence) + 1);
    x.state.value = { ...x.state.value, snapshot: { ...next } };
    second.resolve(new Response(JSON.stringify({ revision: REV2, warnings: [], selections: {} })));
    await newSave; await flushPromises();
    expect(x.config.editor.value).toBeNull();
    expect(x.config.busy.value).toBe(false);
    expect(x.notice.current.value?.text).toBe("配置已保存");
    expect(configPuts(x)).toHaveLength(2);
  });

  it("freezes the first matched warning across duplicate and later same-revision selection SSE without resetting expiry", async () => {
    vi.useFakeTimers();
    const x = harness({ capabilities: v5, publish: false, warnings: ["selection_changed:build"] }); await flushPromises();
    x.config.open("model", "big");
    await x.config.save(structuredClone(x.config.currentDocument.value!), {});
    expect(x.config.message.value).not.toContain("已切到");
    expect(x.notice.current.value).toBeNull();
    x.publish(); await flushPromises();
    const text = "配置已保存；build 的当前提供商已不在生效列表里，已切到 a";
    expect(x.notice.current.value?.text).toBe(text);
    x.state.value = { ...x.state.value }; await nextTick();
    expect(x.config.message.value).toBe(text);
    await vi.advanceTimersByTimeAsync(7000);
    const next = structuredClone(x.state.value.snapshot!);
    next.sequence = String(Number(next.sequence) + 1);
    next.selections[0]!.current = "b"; next.selections[0]!.generation = "2";
    x.state.value = { ...x.state.value, snapshot: next }; await nextTick();
    expect(x.config.message.value).toBe(text);
    expect(x.notice.current.value?.text).toBe(text);
    await vi.advanceTimersByTimeAsync(1000);
    expect(x.notice.current.value).toBeNull();
  });

  it("does not consume a newer operation's pending warning with an old matching snapshot", async () => {
    let attempts = 0;
    const rev3 = "c".repeat(64);
    const x = harness({ capabilities: v5, publish: false, warnings: ["selection_changed:build"], putResponse: () => {
      if (++attempts === 1) return undefined;
      x.wire().revision = rev3;
      return new Response(JSON.stringify({ revision: rev3, warnings: ["selection_changed:build"], selections: {} }));
    } }); await flushPromises();
    x.config.open("model", "big");
    await x.config.save(structuredClone(x.config.currentDocument.value!), {});
    x.publish(); await flushPromises();
    expect(x.notice.current.value?.text).toContain("已切到 a");
    x.config.open("model", "small");
    await x.config.save(structuredClone(x.config.currentDocument.value!), {});
    x.publish(); await nextTick();
    expect(x.config.message.value).not.toContain("已切到");
    expect(x.notice.current.value).toBeNull();
    const next = structuredClone(x.state.value.snapshot!);
    next.config_revision = rev3; next.sequence = String(Number(next.sequence) + 1);
    next.selections[0]!.current = "b";
    x.state.value = { ...x.state.value, snapshot: next }; await flushPromises();
    expect(x.config.editor.value).toBeNull();
    expect(x.notice.current.value?.text).toContain("已切到 b");
    expect(configPuts(x)).toHaveLength(2);
  });
});
