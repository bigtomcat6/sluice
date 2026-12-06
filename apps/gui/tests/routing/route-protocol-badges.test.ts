// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { shallowRef } from "vue";
import TargetArea from "../../src/components/routing/TargetArea.vue";
import ActualOrder from "../../src/components/routing/ActualOrder.vue";
import { decodeConfig, type ConfigDocument, type ConfigLink, type PolicyGroup } from "../../src/control/config-client";
import { decodeRoutingPreview } from "../../src/control/routing-decode";
import type { RouteProtocolProjection } from "../../src/transport/opencode-config";
import { configFixture } from "../config-fixture";

const wrappers: { unmount(): void }[] = [];
afterEach(() => wrappers.splice(0).forEach(w => w.unmount()));

const model = (id: string) => ({ id, context_limit: 100000, output_limit: 10000, thinking_levels: ["follow"], thinking_known: true });
const provider = (id: string, protocol: string, options: { additional?: string[]; models?: unknown[] } = {}) => ({
  protocol, id, name: id, preset: null, base_url: `https://${id}.example/v1`, cache_ttl_seconds: 0,
  auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" },
  models: options.models ?? [{ model: "big" }],
  ...(options.additional === undefined ? {} : { additional_protocols: options.additional }),
});
function document(groups: PolicyGroup[] = [], route: unknown[] = [{ provider: "relay-b" }], current = "big"): ConfigDocument {
  const raw: any = configFixture();
  raw.models = [model("big"), model("only")];
  raw.providers = [
    provider("relay-a", "openai-chat", { additional: ["openai-responses"], models: [{ model: "big" }, { model: "only", responses_only: true }] }),
    provider("relay-b", "openai-chat"),
    provider("relay-messages", "anthropic-messages"),
    provider("relay-r", "openai-responses"),
  ];
  raw.links[0] = { id: "build", models: ["big", "only"], model: current, route, attempts: 2 };
  raw.groups = groups;
  return decodeConfig(raw);
}
const projections = (protocol: RouteProtocolProjection["protocol"] = "responses"): RouteProtocolProjection[] => [
  { route: "build", protocol },
];
const linkOf = (doc: ConfigDocument): ConfigLink => doc.links[0]!;
function mountTarget(doc: ConfigDocument, protocols: RouteProtocolProjection[] | null, routeId = "build", region: "route" | "new" = "route") {
  const link = doc.links.find(item => item.id === routeId) ?? doc.links[0]!;
  const flow = {
    edit: shallowRef({ region, intent: {} }), busy: shallowRef(false),
    projected: shallowRef({ document: doc, route: link, pin: null }),
    capabilitiesReady: shallowRef(true), capabilityReason: shallowRef(""), unlimitedAttemptsSupported: shallowRef(false),
    selection: () => ({ routing: { plan: [] } }), pinned: () => null,
    preview: async () => ({ route: { order: [], cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [] } }),
  };
  const w = mount(TargetArea, { props: { flow: flow as any, document: doc, routeId, routeProtocols: protocols }, global: { stubs: { ActualOrder: true } } });
  wrappers.push(w);
  return w;
}

describe("route protocol badges in the target list", () => {
  it("shows the configured route protocol and one badge for each unsupported candidate", () => {
    const doc = document([], [{ provider: "relay-b" }, { provider: "relay-messages" }, { provider: "relay-r" }]);
    const w = mountTarget(doc, projections());
    const head = w.get("[data-route-protocol]").text();
    expect(head).toContain("路由协议");
    expect(head).toContain("Responses");
    expect(head).toContain("来自 opencode 配置");
    expect(w.get('[data-list-row="relay-b"] [data-protocol-badge]').text()).toBe("Chat");
    expect(w.get('[data-list-row="relay-b"] [data-protocol-badge]').attributes("title")).toBe(
      "relay-b 只收 Chat。轮到这里时，Sluice 把 Responses 请求转成 Chat 发出。上一轮的加密推理内容会丢掉，摘要文字保留。",
    );
    expect(w.get('[data-list-row="relay-messages"] [data-protocol-badge]').text()).toBe("Messages");
    expect(w.find('[data-list-row="relay-r"] [data-protocol-badge]').exists()).toBe(false);
  });

  it("uses the opencode protocol instead of the first list member", () => {
    const doc = document([], [{ provider: "relay-b" }]);
    const w = mountTarget(doc, projections("responses"));
    expect(w.get('[data-list-row="relay-b"] [data-protocol-badge]').text()).toBe("Chat");
  });

  it("badges a responses_only member that cannot serve a Chat route", () => {
    const doc = document([], [{ provider: "relay-a" }], "only");
    const w = mountTarget(doc, projections("chat"));
    expect(w.get('[data-list-row="relay-a"] [data-protocol-badge]').text()).toBe("Responses");
  });

  it("shows the group aggregate only for existing groups with unsupported members", () => {
    const pool: PolicyGroup = { id: "pool", name: "备用池", kind: "failover", members: [{ provider: "relay-b" }, { provider: "relay-messages" }, { provider: "relay-r" }] };
    const doc = document([pool], [{ group: "pool" }]);
    const w = mountTarget(doc, projections());
    expect(w.get('[data-list-row="pool"] [data-protocol-badge]').text()).toBe("含 Chat、Messages");
    expect(w.get('[data-list-row="pool"] [data-protocol-badge]').attributes("title")).toContain("逐个成员看右侧实际顺序");
  });

  it("hides the protocol and every badge when the projection or route is absent", () => {
    const doc = document([], [{ provider: "relay-b" }]);
    for (const protocols of [null, projections(null), [{ route: "other", protocol: "responses" }] as RouteProtocolProjection[]]) {
      const w = mountTarget(doc, protocols);
      expect(w.find("[data-route-protocol]").exists()).toBe(false);
      expect(w.find('[data-list-row="relay-b"] [data-protocol-badge]').exists()).toBe(false);
    }
  });

  it("has no badge for a list item that no longer exists", () => {
    const doc = document();
    doc.links[0]!.route = [{ provider: "gone" }];
    const w = mountTarget(doc, projections());
    expect(w.find('[data-list-row="gone"] [data-protocol-badge]').exists()).toBe(false);
  });

  it("does not borrow a projection for a create draft named like the placeholder", () => {
    const doc = document();
    doc.links[0]!.id = "new";
    const w = mountTarget(doc, [{ route: "new", protocol: "responses" }], "new", "new");
    expect(w.find("[data-route-protocol]").exists()).toBe(false);
    expect(w.find('[data-list-row="relay-b"] [data-protocol-badge]').exists()).toBe(false);
  });
});

function mountOrder(doc: ConfigDocument, preview: unknown, protocols: RouteProtocolProjection["protocol"] | null = "responses") {
  const w = mount(ActualOrder, {
    props: {
      flow: { preview: async () => preview as any },
      doc, routeId: "build", link: linkOf(doc), pin: null, debounce: 0,
      clock: () => new Date(2026, 10, 12, 10, 0), routeProtocol: protocols,
    },
  });
  wrappers.push(w);
  return w;
}
const settle = async () => { await new Promise(r => setTimeout(r, 0)); await flushPromises(); };
const legacy = (patch: Record<string, unknown> = {}) => ({
  route: {
    order: [
      { provider: "relay-b", source: [{ kind: "route", index: 0 }] },
      { provider: "relay-messages", source: [{ kind: "route", index: 1 }, { kind: "group", id: "pool", index: 0 }, { kind: "member", index: 0 }] },
      { provider: "relay-r", source: [{ kind: "route", index: 2 }] },
    ],
    cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [], ...patch,
  },
});

describe("route protocol badges in the actual order", () => {
  it("marks every expanded member, including a group expansion, and coexists with cooling", async () => {
    const doc = document();
    const w = mountOrder(doc, legacy({ cooling_now: [{ provider: "relay-b", retry_at: null }] }));
    await settle();
    expect(w.get('[data-order-item="relay-b"] [data-protocol-badge]').text()).toBe("Chat");
    expect(w.get('[data-order-item="relay-b"]').text()).toContain("冷却中 · 跳过");
    expect(w.get('[data-order-item="relay-messages"] [data-protocol-badge]').text()).toBe("Messages");
    expect(w.find('[data-order-item="relay-r"] [data-protocol-badge]').exists()).toBe(false);
  });

  it("marks allocation members after the tree expansion", async () => {
    const pool: PolicyGroup = { id: "pool", name: "分配池", kind: "allocation", mode: "balanced", members: [{ provider: "relay-b" }, { provider: "relay-r" }] };
    const doc = document([pool], [{ group: "pool" }]);
    const groupStep = [{ kind: "route", index: 0 }, { kind: "group", id: "pool", index: 0 }];
    const preview = decodeRoutingPreview({
      route: {
        order: [], cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [],
        allocation: {
          state: "complete", as_of: "2026-11-12T10:00:00Z", loads: [], decisions: [], pin: null,
          tree: {
            items: [{
              key: "route[0]/group:pool", kind: "allocation", group_id: "pool", mode: "balanced", card: { group: "pool" }, source: groupStep, conditions: [],
              children: [
                { key: "route[0]/group:pool/member[0]", kind: "provider", card: { provider: "relay-b" }, source: [...groupStep, { kind: "member", index: 0 }], conditions: [], children: [] },
                { key: "route[0]/group:pool/member[1]", kind: "provider", card: { provider: "relay-r" }, source: [...groupStep, { kind: "member", index: 1 }], conditions: [], children: [] },
              ],
            }],
            evaluated_at: "2026-11-12T10:00:00Z", has_allocation: true, errors: [],
          },
        },
      },
    }, "route");
    const w = mountOrder(doc, preview);
    await settle();
    expect(w.get('[data-at-node="route[0]/group:pool/member[0]"] [data-protocol-badge]').text()).toBe("Chat");
    expect(w.find('[data-at-node="route[0]/group:pool/member[1]"] [data-protocol-badge]').exists()).toBe(false);
  });

  it("shows no order badges without a route protocol", async () => {
    const doc = document();
    const w = mountOrder(doc, legacy(), null);
    await settle();
    expect(w.find("[data-protocol-badge]").exists()).toBe(false);
  });
});
