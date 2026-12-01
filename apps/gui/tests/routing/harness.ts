// Mounts real route rows against a fake v5 Core: GET config, PUT config, pin/unpin
// and routing preview are answered from memory; nothing leaves the process.
import { defineComponent, h, shallowRef } from "vue";
import { mount } from "@vue/test-utils";
import RouteRow from "../../src/components/RouteRow.vue";
import { useConfiguration } from "../../src/composables/useConfiguration";
import { useRouteDraft } from "../../src/composables/useRouteDraft";
import { useOperationNotice } from "../../src/composables/useOperationNotice";
import { emptyState, type ConnectionState } from "../../src/control/state/store";
import type { FetchLike } from "../../src/control/api/client";
import { configFixture } from "../config-fixture";
import { fixture } from "../fake-control";
import { v4Capabilities } from "../capability-fixture";

export interface Call { url: string; method: string; body?: string }
export interface HarnessOptions { change?: (wire: any) => void; preview?: (body: any, call: number) => unknown | Promise<unknown>; recency?: unknown; capabilities?: (call: number) => Response | Promise<Response> }
export function routeHarness(options: HarnessOptions = {}) {
  let wire: any = configFixture();
  wire.providers[1].models.push({ model: "big" });
  options.change?.(wire);
  const snap = fixture(); snap.config_revision = wire.revision; snap.settings.config_path = "/fake/dialog";
  snap.endpoints[0] = { ...snap.endpoints[0], id: "build", models: ["big", "small"], model: "big" };
  snap.selections[0] = { ...snap.selections[0], endpoint: "build", current: "a" };
  const state = shallowRef<ConnectionState>({ ...emptyState(), phase: "connected", generation: 1, snapshot: snap });
  const calls: Call[] = [];
  let previews = 0, capabilityReads = 0;
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, method: init.method, body: init.body });
    if (url.endsWith("/failover/capabilities")) return await (options.capabilities?.(++capabilityReads) ?? new Response(JSON.stringify(v4Capabilities)));
    if (url.endsWith("/usage/provider-recency")) return new Response(JSON.stringify(options.recency ?? { oldest_record_at: null, items: [], truncated: false }));
    if (url.endsWith("/routing/preview")) return new Response(JSON.stringify(await (options.preview?.(JSON.parse(init.body!), ++previews) ?? { route: { order: [], cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [] } })));
    if (init.method === "GET") return new Response(JSON.stringify(wire));
    if (url.endsWith("/selection")) return new Response(JSON.stringify({ endpoint: "build", previous: "a", current: "a", changed: false, generation: 2, selected_at: "2026-11-05T01:00:00Z", finishing_sessions: {}, pin: null }));
    const put = JSON.parse(init.body!);
    wire = { ...wire, router_version: put.router_version, revision: "b".repeat(64), links: put.links };
    return new Response(JSON.stringify({ revision: "b".repeat(64), warnings: [], selections: {} }));
  };
  let flow!: ReturnType<typeof useRouteDraft>;
  const Host = defineComponent({ setup() {
    const notice = useOperationNotice(), config = useConfiguration(state, fetch, notice);
    flow = useRouteDraft(state, config, fetch, notice);
    return () => h("section", { class: "routes-page" }, flow.document.value ? flow.document.value.links.map(route => h(RouteRow, { key: route.id, route, document: flow.document.value!, flow, disabled: false, now: Date.parse("2026-11-05T02:00:00Z") })) : []);
  } });
  const wrapper = mount(Host, { attachTo: document.body });
  return { wrapper, state, calls, get flow() { return flow; }, fetch };
}
export const q = <T extends Element = HTMLElement>(selector: string) => document.querySelector<T>(selector);
