// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { defineComponent, h, nextTick, ref, type ShallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import { useRouteProtocols } from "../../src/composables/useRouteProtocols";
import type { RouteProtocolProjection } from "../../src/transport/opencode-config";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
  vi.restoreAllMocks();
});

const projection = (protocol: RouteProtocolProjection["protocol"]): RouteProtocolProjection[] => [{ route: "build", protocol }];

interface Deferred<T> { promise: Promise<T>; resolve(value: T): void }
function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(done => { resolve = done; });
  return { promise, resolve };
}

function harness(read: () => Promise<unknown> = async () => projection("responses")) {
  const page = ref("路由");
  const call = vi.fn(async (command: string, args?: Record<string, unknown>) => {
    if (command === "opencode_config_peek" && args === undefined) return read();
    throw new Error(`unexpected ${command}`);
  });
  let result!: ShallowRef<RouteProtocolProjection[] | null>;
  const Host = defineComponent({
    setup() {
      result = useRouteProtocols(page, call);
      return () => h("div");
    },
  });
  mounted.push(mount(Host));
  return { page, call, result: () => result.value };
}

describe("route protocol projection read", () => {
  it("loads only the route protocol projection without touching the editor or quota", async () => {
    const h = harness();
    await flushPromises();
    expect(h.result()).toEqual([{ route: "build", protocol: "responses" }]);
    expect(h.call.mock.calls).toEqual([["opencode_config_peek"]]);
  });

  it("hides when the projection has invalid rows", async () => {
    const h = harness(async () => [{ route: "build", protocol: "unknown" }]);
    await flushPromises();
    expect(h.result()).toBeNull();
  });

  it("hides on a failed read and retries on the next route entry", async () => {
    let attempts = 0;
    const h = harness(async () => {
      attempts += 1;
      if (attempts === 1) throw new Error("opencode_target_missing");
      return projection("chat");
    });
    await flushPromises();
    expect(h.result()).toBeNull();
    h.page.value = "提供商";
    await nextTick();
    h.page.value = "路由";
    await flushPromises();
    expect(h.result()).toEqual([{ route: "build", protocol: "chat" }]);
    expect(attempts).toBe(2);
  });

  it("clears the previous protocol while refreshing on route entry", async () => {
    const pending = deferred<unknown>();
    let reads = 0;
    const h = harness(() => (++reads === 1 ? Promise.resolve(projection("responses")) : pending.promise));
    await flushPromises();
    expect(h.result()).toEqual([{ route: "build", protocol: "responses" }]);

    h.page.value = "提供商";
    await nextTick();
    h.page.value = "路由";
    await flushPromises();
    expect(h.result()).toBeNull();

    pending.resolve(projection("chat"));
    await flushPromises();
    expect(h.result()).toEqual([{ route: "build", protocol: "chat" }]);
  });

  it("drops a stale read that resolves after a newer route entry", async () => {
    const first = deferred<unknown>(), second = deferred<unknown>();
    let reads = 0;
    const h = harness(() => (++reads === 1 ? first.promise : second.promise));
    await flushPromises();
    h.page.value = "提供商";
    await nextTick();
    h.page.value = "路由";
    await flushPromises();
    second.resolve(projection("chat"));
    await flushPromises();
    expect(h.result()).toEqual([{ route: "build", protocol: "chat" }]);
    first.resolve(projection("responses"));
    await flushPromises();
    expect(h.result()).toEqual([{ route: "build", protocol: "chat" }]);
  });
});
