// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import type { FetchLike } from "../src/control/api/client";
import { hotSnapshotFixture } from "./control/test-fixtures";
import { UsageHost } from "./usage-host";

const wrappers: { unmount(): void }[] = [];
afterEach(() => { for (const wrapper of wrappers.splice(0)) wrapper.unmount(); });

const offlineFetch: FetchLike = async () => new Response("", { status: 503 });

function usdVisible(host: ReturnType<typeof mount>): boolean {
  return host.find('section[aria-label="USD"]').exists();
}

describe("usage USD notification intent", () => {
  it("consumes the request on first mount", async () => {
    const wrapper = mount(UsageHost, {
      props: { snapshot: hotSnapshotFixture(), connected: true, active: true, fetch: offlineFetch, usdRequest: true },
    });
    wrappers.push(wrapper);
    await flushPromises();
    expect(usdVisible(wrapper)).toBe(true);
    expect(wrapper.emitted("usdConsumed")).toHaveLength(1);
  });

  it("consumes a request while already mounted without reopening on remount", async () => {
    const wrapper = mount(UsageHost, {
      props: { snapshot: hotSnapshotFixture(), connected: true, active: true, fetch: offlineFetch },
    });
    wrappers.push(wrapper);
    await flushPromises();
    expect(usdVisible(wrapper)).toBe(false);
    await wrapper.setProps({ usdRequest: true });
    await flushPromises();
    expect(usdVisible(wrapper)).toBe(true);
    expect(wrapper.emitted("usdConsumed")).toHaveLength(1);
    await wrapper.setProps({ usdRequest: false });
    await wrapper.setProps({ usdRequest: true });
    await flushPromises();
    expect(wrapper.emitted("usdConsumed")).toHaveLength(2);
  });
});
