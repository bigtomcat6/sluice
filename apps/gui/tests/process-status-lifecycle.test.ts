// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { defineComponent, h, shallowRef, type ShallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import { useProcessStatus } from "../src/composables/useProcessStatus";
import { emptyState, type ConnectionState } from "../src/control/state/store";
import { fixture } from "./fake-control";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
  vi.useRealTimers();
});

function state(epoch = "a".repeat(32)): ConnectionState {
  return { ...emptyState(), phase: "connected", generation: 1, serverEpoch: epoch, sequence: "1", stale: false, snapshot: { ...fixture(), server_epoch: epoch } };
}
function status(core: number | null, privacyRunning: boolean, privacy: number | null) {
  return { core: { running: true, rss_bytes: core }, privacy: { running: privacyRunning, rss_bytes: privacy } };
}
function view(target: ShallowRef<ConnectionState>, fetch: Parameters<typeof useProcessStatus>[1]) {
  let process!: ReturnType<typeof useProcessStatus>;
  const wrapper = mount(defineComponent({
    setup() {
      process = useProcessStatus(target, fetch);
      return () => h("p", `${process.coreBytes.value}|${process.privacyRunning.value}|${process.privacyBytes.value}`);
    },
  }));
  mounted.push(wrapper);
  return { wrapper, process };
}

it("polls one reading at a time and clears every value on disconnect", async () => {
  vi.useFakeTimers();
  const target = shallowRef(state());
  const fetch = vi.fn(async () => new Response(JSON.stringify(status(256 * 1024 * 1024, true, 512 * 1024 * 1024))));
  const x = view(target, fetch);
  await flushPromises();
  expect(fetch).toHaveBeenCalledTimes(1);
  expect(x.wrapper.text()).toBe(`${256 * 1024 * 1024}|true|${512 * 1024 * 1024}`);

  await vi.advanceTimersByTimeAsync(5000);
  expect(fetch).toHaveBeenCalledTimes(2);
  target.value = { ...target.value, phase: "disconnected", snapshot: null };
  await flushPromises();
  expect(x.wrapper.text()).toBe("null|false|null");
  await vi.advanceTimersByTimeAsync(20000);
  expect(fetch).toHaveBeenCalledTimes(2);
});

it("clears old memory and running facts when one observation fails", async () => {
  vi.useFakeTimers();
  const target = shallowRef(state());
  let calls = 0;
  const fetch = vi.fn(async () => {
    calls++;
    if (calls === 2) throw new Error("sample_failed");
    return new Response(JSON.stringify(status(128 * 1024 * 1024, true, 64 * 1024 * 1024)));
  });
  const x = view(target, fetch);
  await flushPromises();
  expect(x.wrapper.text()).toBe(`${128 * 1024 * 1024}|true|${64 * 1024 * 1024}`);
  await vi.advanceTimersByTimeAsync(5000);
  await flushPromises();
  expect(x.wrapper.text()).toBe("null|false|null");
  await vi.advanceTimersByTimeAsync(5000);
  expect(fetch).toHaveBeenCalledTimes(3);
});

it("does not stack requests while one is still in flight", async () => {
  vi.useFakeTimers();
  const target = shallowRef(state());
  let release!: (response: Response) => void;
  let calls = 0;
  const fetch = vi.fn(() => {
    calls++;
    if (calls === 1) return new Promise<Response>(resolve => { release = resolve; });
    return Promise.resolve(new Response(JSON.stringify(status(1, false, null))));
  });
  const x = view(target, fetch);
  await flushPromises();
  await vi.advanceTimersByTimeAsync(3000);
  expect(fetch).toHaveBeenCalledTimes(1);
  release(new Response(JSON.stringify(status(256, true, 128))));
  await flushPromises();
  expect(x.wrapper.text()).toContain("256");
  await vi.advanceTimersByTimeAsync(5000);
  expect(fetch).toHaveBeenCalledTimes(2);
  expect(x.wrapper.text()).toBe("1|false|null");
});

it("stops polling and aborts the current request on unmount", async () => {
  vi.useFakeTimers();
  const target = shallowRef(state());
  let signal: AbortSignal | undefined;
  const fetch = vi.fn((_url, init) => {
    signal = init.signal;
    return new Promise<Response>(() => {});
  });
  const x = view(target, fetch);
  await flushPromises();
  expect(fetch).toHaveBeenCalledTimes(1);
  x.wrapper.unmount();
  expect(signal?.aborted).toBe(true);
  await vi.advanceTimersByTimeAsync(20000);
  expect(fetch).toHaveBeenCalledTimes(1);
});
