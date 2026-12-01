// @vitest-environment jsdom
// The routing-extension declaration belongs to one verified Core scope. A
// previous Core's instance-allocation permission, or a late response from it,
// must not authorize authoring/saving the additive variant on a new connection.
import { afterEach, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { defineComponent, h, shallowRef } from "vue";
import { useConfiguration } from "../../src/composables/useConfiguration";
import { useOperationNotice } from "../../src/composables/useOperationNotice";
import { useRoutingExtensions } from "../../src/composables/useRoutingExtensions";
import { configFixture } from "../config-fixture";
import { emptyState, type ConnectionState } from "../../src/control/state/store";
import { NO_ROUTING_EXTENSIONS, setRoutingExtensions } from "../../src/control/routing-extensions";
import { fixture } from "../fake-control";
import { v5Capabilities } from "../capability-fixture";

const mounted: { unmount(): void }[] = [];
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
  setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] });
});

function connected(epoch: string): ConnectionState {
  const snapshot = fixture();
  snapshot.server_epoch = epoch;
  snapshot.settings.config_path = "/fake/instance-allocation-scope";
  return { ...emptyState(), phase: "connected", stale: false, generation: 1, snapshot };
}

function harness() {
  const state = shallowRef<ConnectionState>(connected("aaaaaaaa-0000-4000-8000-aaaaaaaaaaaa"));
  const pending: ((response: Response) => void)[] = [];
  let extensionReads = 0;
  const fetch = async (url: string, init: { method: string }) => {
    if (url.endsWith("/failover/capabilities")) return new Response(JSON.stringify(v5Capabilities));
    if (url.endsWith("/routing/extensions")) {
      extensionReads += 1;
      return await new Promise<Response>(resolve => pending.push(resolve));
    }
    if (url.endsWith("/api/v3/config") && init.method === "GET") {
      return new Response(JSON.stringify({ ...configFixture(), revision: state.value.snapshot!.config_revision }));
    }
    throw new Error(`unexpected ${init.method} ${url}`);
  };
  let config!: ReturnType<typeof useConfiguration>, extensions!: ReturnType<typeof useRoutingExtensions>;
  const wrapper = mount(defineComponent({ setup() {
    const notice = useOperationNotice();
    config = useConfiguration(state, fetch, notice);
    extensions = useRoutingExtensions(state, config, fetch, notice);
    config.ensureRoutingCapabilities();
    return () => h("div");
  } }));
  mounted.push(wrapper);
  return { state, pending, get reads() { return extensionReads; }, get config() { return config; }, get extensions() { return extensions; } };
}

const declared = (enabled = true) => new Response(JSON.stringify({ ...NO_ROUTING_EXTENSIONS, instance_allocation_groups: enabled }));

it("drops the instance-allocation permission while a new Core scope is pending", async () => {
  const x = harness(); await flushPromises();
  expect(x.reads).toBe(1);
  x.pending[0]!(declared());
  await flushPromises();
  expect(x.extensions.flags.instance_allocation_groups).toBe(true);
  expect(x.config.instanceAllocationSupported.value).toBe(true);

  x.state.value = connected("bbbbbbbb-0000-4000-8000-bbbbbbbbbbbb");
  await flushPromises();
  expect(x.reads).toBe(2);
  expect(x.extensions.flags.instance_allocation_groups).toBe(false);
  expect(x.config.instanceAllocationSupported.value).toBe(false);

  x.config.ensureRoutingCapabilities(); await flushPromises();
  x.pending[1]!(declared());
  await flushPromises();
  expect(x.extensions.flags.instance_allocation_groups).toBe(true);
  expect(x.config.instanceAllocationSupported.value).toBe(true);
});

it("ignores a late extension response from the replaced scope", async () => {
  const x = harness(); await flushPromises();
  expect(x.reads).toBe(1);
  x.state.value = connected("bbbbbbbb-0000-4000-8000-bbbbbbbbbbbb");
  await flushPromises();
  expect(x.reads).toBe(2);
  x.config.ensureRoutingCapabilities(); await flushPromises();

  x.pending[0]!(declared());
  await flushPromises();
  expect(x.extensions.flags.instance_allocation_groups).toBe(false);
  expect(x.config.instanceAllocationSupported.value).toBe(false);

  x.pending[1]!(declared());
  await flushPromises();
  expect(x.extensions.flags.instance_allocation_groups).toBe(true);
  expect(x.config.instanceAllocationSupported.value).toBe(true);
});
