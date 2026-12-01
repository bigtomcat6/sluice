// Mounts the 组 or 时段 tab against a fake v5 Core: GET / PUT config, the
// routing preview and capability reads are answered from memory; nothing
// leaves the process. `providersHarness` mounts the whole AI service page so
// the schedule→group navigation can be observed across its two tabs.
import { defineComponent, h, shallowRef } from "vue";
import { mount } from "@vue/test-utils";
import Providers from "../../src/pages/Providers.vue";
import GroupsTab from "../../src/components/routing/GroupsTab.vue";
import SchedulesTab from "../../src/components/routing/SchedulesTab.vue";
import { useConfiguration } from "../../src/composables/useConfiguration";
import { usePolicyDraft } from "../../src/composables/usePolicyDraft";
import { useOperationNotice } from "../../src/composables/useOperationNotice";
import { emptyState, type ConnectionState } from "../../src/control/state/store";
import type { FetchLike } from "../../src/control/api/client";
import { configFixture } from "../config-fixture";
import { fixture } from "../fake-control";
import { v4Capabilities } from "../capability-fixture";

export const peak = { id: "peak", name: "高峰", timezone: "Asia/Shanghai", when: { all: [{ weekday: [1, 2, 3, 4, 5] }, { time: { start: "09:00", end: "12:00" } }] } };
type Options = { capabilities?: (call: number) => Response | Promise<Response> };

// One in-memory backend shared by both harnesses.
function backend(change?: (wire: any) => void, options: Options = {}) {
  let wire: any = configFixture();
  wire.schedules = [structuredClone(peak)];
  change?.(wire);
  const snap = fixture(); snap.config_revision = wire.revision;
  const state = shallowRef<ConnectionState>({ ...emptyState(), phase: "connected", generation: 1, snapshot: snap });
  const calls: { url: string; method: string }[] = [], puts: any[] = [], navigated: string[] = [], previews: any[] = [];
  let capabilityReads = 0;
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, method: init.method });
    if (url.endsWith("/failover/capabilities")) return await (options.capabilities?.(++capabilityReads) ?? new Response(JSON.stringify(v4Capabilities)));
    if (url.endsWith("/routing/preview")) {
      const request = JSON.parse(init.body!);
      previews.push(request);
      if (request.subject.schedule) return new Response(JSON.stringify({ schedule: { active: true, trace: { path: "when", kind: "all", matched: true }, next_change: { state: "known", at: "2026-11-05T04:00:00Z" } } }));
      return new Response(JSON.stringify({ group: { order: [], next_change: null } }));
    }
    if (init.method === "GET") return new Response(JSON.stringify(wire));
    const put = JSON.parse(init.body!); puts.push(put);
    wire = { ...wire, router_version: put.router_version, revision: "b".repeat(64), groups: put.groups, schedules: put.schedules, links: put.links };
    snap.config_revision = wire.revision; state.value = { ...state.value, snapshot: { ...snap } };
    return new Response(JSON.stringify({ revision: wire.revision, warnings: [], selections: {} }));
  };
  return { state, snap, fetch, calls, puts, navigated, previews };
}

export function policyHarness(tab: "groups" | "schedules", change?: (wire: any) => void, props: Record<string, unknown> = {}, options: Options = {}) {
  const store = backend(change, options);
  let flow!: ReturnType<typeof usePolicyDraft>, config!: ReturnType<typeof useConfiguration>;
  const Host = defineComponent({ setup() {
    const notice = useOperationNotice(); config = useConfiguration(store.state, store.fetch, notice);
    flow = usePolicyDraft(store.state, config, store.fetch, notice);
    return () => h(tab === "groups" ? GroupsTab : SchedulesTab, { document: config.currentDocument.value, flow, disabled: false, debounce: 0, ...props, "onNavigateRoute": (id: string) => store.navigated.push(id) });
  } });
  const wrapper = mount(Host, { attachTo: document.body });
  return { wrapper, ...store, get flow() { return flow; }, get config() { return config; } };
}

// The whole page keeps its own tab state, so a 时段 detail can hand a group id
// to the 组 tab. Tests read the child components' props and emits rather than
// assuming either tab's internals.
export function providersHarness(change?: (wire: any) => void, props: Record<string, unknown> = {}, options: Options = {}, mountOptions: Record<string, unknown> = {}) {
  const store = backend(change, options);
  let flow!: ReturnType<typeof usePolicyDraft>, config!: ReturnType<typeof useConfiguration>;
  const Host = defineComponent({ setup() {
    const notice = useOperationNotice(); config = useConfiguration(store.state, store.fetch, notice);
    flow = usePolicyDraft(store.state, config, store.fetch, notice);
    return () => h(Providers, {
      document: config.currentDocument.value, snapshot: store.state.value.snapshot, connected: true, disabled: false,
      policy: flow, "onNavigateRoute": (id: string) => store.navigated.push(id), ...props,
    });
  } });
  const wrapper = mount(Host, { attachTo: document.body, ...mountOptions });
  return { wrapper, ...store, get flow() { return flow; }, get config() { return config; } };
}
