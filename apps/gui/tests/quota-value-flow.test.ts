// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { defineComponent, h, toRef, type PropType } from "vue";
import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import type { FetchLike } from "../src/control/api/client";
import type { Snapshot } from "../src/control/api/schema";
import { hotSnapshotFixture } from "./control/test-fixtures";
import { quotaDetail, quotaEnvelope, quotaWindow, QUOTA_VALUE_TEST_PATH } from "./quota-value-fixture";
import { useQuotaValue, quotaValueAccounts, quotaValueDefaultWindow, QUOTA_VALUE_POLL_MS, type QuotaValueFlow } from "../src/composables/useQuotaValue";

const Probe = defineComponent({
  props: {
    snapshot: { type: Object as PropType<Snapshot | null>, default: null },
    active: { type: Boolean, default: true },
    connected: { type: Boolean, default: true },
    fetch: { type: Function as PropType<FetchLike>, required: true },
  },
  setup(props, { expose }) {
    const flow = useQuotaValue({
      snapshot: toRef(props, "snapshot"),
      fetch: props.fetch,
      active: toRef(props, "active"),
      connected: toRef(props, "connected"),
    });
    expose({ flow });
    return () => h("div");
  },
});

const wrappers: VueWrapper[] = [];
function mountFlow(fetch: FetchLike, options: { snapshot?: Snapshot | null; active?: boolean; connected?: boolean } = {}) {
  const wrapper = mount(Probe, {
    props: {
      snapshot: options.snapshot ?? hotSnapshotFixture(),
      active: options.active ?? true,
      connected: options.connected ?? true,
      fetch,
    },
  }) as VueWrapper;
  wrappers.push(wrapper);
  return { wrapper, flow: (wrapper.vm as unknown as { flow: QuotaValueFlow }).flow };
}

function response(value: unknown, status = 200): Response {
  return status === 200 ? new Response(JSON.stringify(value)) : new Response("", { status });
}

function query(url: string): URLSearchParams {
  const index = url.indexOf("?");
  return new URLSearchParams(index < 0 ? "" : url.slice(index + 1));
}

function detailFor(provider: string, window: string): Record<string, unknown> {
  return quotaDetail({ provider, window });
}

function supportedSnapshot(): Snapshot {
  const base = hotSnapshotFixture();
  return {
    ...base,
    providers: [{ ...base.providers[0]!, id: "m", name: "Mistral", base_url: "https://api.mistral.ai/v1" }],
  };
}

beforeEach(() => {
  vi.useRealTimers();
});
afterEach(() => {
  wrappers.splice(0).forEach(wrapper => wrapper.unmount());
  vi.useRealTimers();
});

describe("quota-value account choices", () => {
  it("groups only discovered accounts, orders recognized windows, keeps both Mistral months and defaults longest", () => {
    const choices = quotaWindow(
      ["go-b", "opencode-go", "weekly"],
      ["go-b", "opencode-go", "daily"],
      ["mistral", "mistral", "monthly-studio"],
      ["go-b", "opencode-go", "rolling"],
      ["go-b", "opencode-go", "monthly"],
      ["mistral", "mistral", "monthly-vibe"],
      ["zro", "zro", "free"],
    );
    const accounts = quotaValueAccounts(choices, [{ id: "go-b", name: "Go B" }, { id: "extra", name: "Not Discovered" }]);
    expect(accounts.map(account => account.provider)).toEqual(["go-b", "mistral", "zro"]);
    expect(accounts[0]!.label).toBe("OpenCode Go · Go B");
    expect(accounts[0]!.windows.map(window => [window.value, window.label])).toEqual([
      ["rolling", "5 小时"], ["daily", "每日"], ["weekly", "每周"], ["monthly", "每月"],
    ]);
    const mistral = accounts[1]!;
    expect(mistral.windows.map(window => [window.value, window.label])).toEqual([
      ["monthly-studio", "API 月"], ["monthly-vibe", "Vibe 月"],
    ]);
    expect(quotaValueDefaultWindow(accounts[0]!)).toBe("monthly");
    expect(quotaValueDefaultWindow(accounts[1]!)).toBe("monthly-studio");
    expect(quotaValueDefaultWindow(accounts[2]!)).toBe("free");
  });

  it("falls back to the first discovered unknown window when no recognized one exists", () => {
    const account = quotaValueAccounts(quotaWindow(["p", "v", "custom"]), [{ id: "p", name: "P" }])[0]!;
    expect(account.windows).toEqual([{ value: "custom", label: "custom", recognized: false, rank: -2 }]);
    expect(quotaValueDefaultWindow(account)).toBe("custom");
  });
});

describe("quota-value flow", () => {
  it("reads only while active and keeps the selected identity across unit changes", async () => {
    const calls: string[] = [];
    const fetch: FetchLike = async url => {
      calls.push(url);
      if (!url.includes("?")) {
        return response(quotaEnvelope(quotaWindow(["go-b", "opencode-go", "rolling"], ["go-b", "opencode-go", "weekly"], ["zro", "zro", "daily"])));
      }
      return response(quotaEnvelope([], detailFor(query(url).get("provider")!, query(url).get("window")!)));
    };
    const snapshot = hotSnapshotFixture();
    const { wrapper, flow } = mountFlow(fetch, { snapshot, active: false });
    await flushPromises();
    expect(calls).toHaveLength(0);
    expect(flow.phase.value).toBe("idle");

    await wrapper.setProps({ active: true });
    await flushPromises();
    expect(calls).toHaveLength(2);
    expect(calls.every(url => url.includes(QUOTA_VALUE_TEST_PATH))).toBe(true);
    expect(flow.selection.value).toEqual({ provider: "go-b", window: "weekly" });
    expect(flow.detail.value?.window).toBe("weekly");
    expect(flow.trial.value).toBe(true);
    expect(flow.phase.value).toBe("ready");

    const before = calls.length;
    flow.setUnit("tokens");
    expect(flow.unit.value).toBe("tokens");
    expect(calls).toHaveLength(before);
    expect(flow.detail.value?.current?.cycle.tokens.total).toBe(1700);

    flow.selectWindow("rolling");
    await flushPromises();
    expect(calls).toHaveLength(before + 1);
    expect(flow.detail.value?.window).toBe("rolling");

    flow.selectAccount("zro");
    await flushPromises();
    expect(flow.selection.value).toEqual({ provider: "zro", window: "daily" });
    expect(calls.at(-1)).toContain("provider=zro&window=daily");
  });

  it("ignores a late reply for the previous account/window", async () => {
    let releaseWeekly!: (value: Response) => void;
    const calls: string[] = [];
    const fetch: FetchLike = async url => {
      calls.push(url);
      if (!url.includes("?")) return response(quotaEnvelope(quotaWindow(["go-b", "opencode-go", "weekly"], ["go-b", "opencode-go", "rolling"])));
      const window = query(url).get("window");
      if (window === "weekly") return new Promise<Response>(resolve => { releaseWeekly = resolve; });
      return response(quotaEnvelope([], detailFor("go-b", "rolling")));
    };
    const { flow } = mountFlow(fetch);
    await flushPromises();
    expect(flow.selection.value?.window).toBe("weekly");
    expect(calls).toHaveLength(2);

    flow.selectWindow("rolling");
    await flushPromises();
    expect(flow.selection.value).toEqual({ provider: "go-b", window: "rolling" });
    expect(flow.detail.value?.window).toBe("rolling");
    releaseWeekly(response(quotaEnvelope([], detailFor("go-b", "weekly"))));
    await flushPromises();
    expect(flow.detail.value?.window).toBe("rolling");
    expect(flow.error.value).toBe("");
  });

  it("polls only while active, refreshes the current selection, and never duplicates the timer", async () => {
    vi.useFakeTimers();
    const calls: string[] = [];
    const fetch: FetchLike = async url => {
      calls.push(url);
      if (!url.includes("?")) return response(quotaEnvelope(quotaWindow(["go-b", "opencode-go", "monthly"])));
      return response(quotaEnvelope([], detailFor("go-b", "monthly")));
    };
    const { wrapper, flow } = mountFlow(fetch);
    await flushPromises();
    expect(calls).toHaveLength(2);

    await vi.advanceTimersByTimeAsync(QUOTA_VALUE_POLL_MS - 1000);
    expect(calls).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(1000);
    await flushPromises();
    expect(calls).toHaveLength(4);
    expect(calls.at(-1)).toContain("provider=go-b&window=monthly");

    await flow.refresh();
    await flushPromises();
    expect(calls).toHaveLength(6);
    await vi.advanceTimersByTimeAsync(QUOTA_VALUE_POLL_MS);
    await flushPromises();
    expect(calls).toHaveLength(8);

    // Leaving and re-entering the quota view replaces the one timer instead of
    // stacking a second one.
    await wrapper.setProps({ active: false });
    await flushPromises();
    await wrapper.setProps({ active: true });
    await flushPromises();
    expect(calls).toHaveLength(10);
    await vi.advanceTimersByTimeAsync(QUOTA_VALUE_POLL_MS);
    await flushPromises();
    expect(calls).toHaveLength(12);

    await wrapper.setProps({ active: false });
    await flushPromises();
    const stopped = calls.length;
    await vi.advanceTimersByTimeAsync(QUOTA_VALUE_POLL_MS * 4);
    await flushPromises();
    expect(calls).toHaveLength(stopped);
    expect(flow.detail.value?.window).toBe("monthly");
  });

  it("retains same-account data on disconnect and reads again on reconnect", async () => {
    const calls: string[] = [];
    const fetch: FetchLike = async url => {
      calls.push(url);
      if (!url.includes("?")) return response(quotaEnvelope(quotaWindow(["go-b", "opencode-go", "monthly"])));
      return response(quotaEnvelope([], detailFor("go-b", "monthly")));
    };
    const { wrapper, flow } = mountFlow(fetch);
    await flushPromises();
    expect(flow.detail.value?.provider).toBe("go-b");
    const reads = calls.length;

    await wrapper.setProps({ connected: false });
    await flushPromises();
    expect(flow.phase.value).toBe("stale");
    expect(flow.detail.value?.window).toBe("monthly");
    expect(flow.error.value).toBe("");
    expect(calls).toHaveLength(reads);

    await wrapper.setProps({ connected: true });
    await flushPromises();
    expect(calls).toHaveLength(reads + 2);
    expect(flow.phase.value).toBe("ready");
  });

  it("treats discovery 404 as an older Core and stops automatic retries", async () => {
    vi.useFakeTimers();
    let reads = 0;
    const fetch: FetchLike = async () => { reads++; return response(null, 404); };
    const { flow } = mountFlow(fetch);
    await flushPromises();
    expect(reads).toBe(1);
    expect(flow.phase.value).toBe("unsupported");
    expect(flow.error.value).toBe("");
    expect(flow.detail.value).toBeNull();

    await vi.advanceTimersByTimeAsync(QUOTA_VALUE_POLL_MS * 3);
    await flushPromises();
    expect(reads).toBe(1);

    await flow.refresh();
    await flushPromises();
    expect(reads).toBe(2);
    expect(flow.phase.value).toBe("unsupported");
  });

  it("rediscovers once per refresh after a detail 404 and retries on the next tick", async () => {
    vi.useFakeTimers();
    const choices = quotaWindow(["go-b", "opencode-go", "weekly"], ["go-b", "opencode-go", "rolling"]);
    let discoveries = 0, details = 0;
    const fetch: FetchLike = async url => {
      if (!url.includes("?")) { discoveries++; return response(quotaEnvelope(choices)); }
      details++;
      return response(null, 404);
    };
    const { flow } = mountFlow(fetch);
    await flushPromises();
    expect(flow.selection.value?.window).toBe("weekly");
    expect(discoveries).toBe(2);
    expect(details).toBe(1);
    expect(flow.error.value).toBe("额度窗口暂时不可用");

    // The 404 hold debounces only inside the refresh that saw it. The next
    // five-minute tick discovers and reads again with one rediscovery.
    await vi.advanceTimersByTimeAsync(QUOTA_VALUE_POLL_MS);
    await flushPromises();
    expect([discoveries, details]).toEqual([4, 2]);
    expect(flow.error.value).toBe("额度窗口暂时不可用");
  });

  it("recovers on the next poll when the 404 rediscovery finds no choices", async () => {
    vi.useFakeTimers();
    const choices = quotaWindow(["go-b", "opencode-go", "weekly"]);
    let discoveries = 0, details = 0;
    const fetch: FetchLike = async url => {
      if (!url.includes("?")) {
        discoveries++;
        // The rediscovery after the 404 sees the rotated credential: no choices.
        return response(quotaEnvelope(discoveries === 2 ? [] : choices));
      }
      details++;
      return details === 1 ? response(null, 404) : response(quotaEnvelope([], detailFor("go-b", "weekly")));
    };
    const { flow } = mountFlow(fetch);
    await flushPromises();
    expect([discoveries, details]).toEqual([2, 1]);
    expect(flow.selection.value).toBeNull();
    expect(flow.phase.value).toBe("empty");
    expect(flow.error.value).toBe("");

    // The credential rotation completes while the view is idle. The timer
    // tick must run a fresh discovery instead of being blocked by the 404.
    await vi.advanceTimersByTimeAsync(QUOTA_VALUE_POLL_MS);
    await flushPromises();
    expect(discoveries).toBe(3);
    expect(flow.selection.value).toEqual({ provider: "go-b", window: "weekly" });
    expect(flow.detail.value?.window).toBe("weekly");
    expect(flow.phase.value).toBe("ready");
  });

  it("uses the one rediscovery reply to select and read a rebuilt account", async () => {
    const calls: string[] = [];
    let discoveries = 0;
    const fetch: FetchLike = async url => {
      calls.push(url);
      if (!url.includes("?")) {
        discoveries++;
        return response(quotaEnvelope(quotaWindow(["go-b", "opencode-go", discoveries === 1 ? "weekly" : "rolling"])));
      }
      const window = query(url).get("window");
      if (window === "weekly") return response(null, 404);
      return response(quotaEnvelope([], detailFor("go-b", "rolling")));
    };
    const { flow } = mountFlow(fetch);
    await flushPromises();
    expect(discoveries).toBe(2);
    expect(flow.selection.value).toEqual({ provider: "go-b", window: "rolling" });
    expect(flow.detail.value?.window).toBe("rolling");
    expect(flow.error.value).toBe("");
    expect(calls.filter(url => url.includes("?provider=")).map(url => query(url).get("window"))).toEqual(["weekly", "rolling"]);
  });

  it("does not let a late rediscovery overwrite a newer detail read", async () => {
    let releaseDiscovery!: (value: Response) => void;
    const choices = quotaWindow(["go-b", "opencode-go", "weekly"], ["go-b", "opencode-go", "rolling"]);
    let discoveries = 0, details = 0;
    const fetch: FetchLike = async url => {
      if (!url.includes("?")) {
        discoveries++;
        if (discoveries === 2) return new Promise<Response>(resolve => { releaseDiscovery = resolve; });
        return response(quotaEnvelope(choices));
      }
      details++;
      const window = query(url).get("window")!;
      return details === 1 ? response(null, 404) : response(quotaEnvelope([], detailFor("go-b", window)));
    };
    const { flow } = mountFlow(fetch);
    await flushPromises();
    expect(flow.selection.value?.window).toBe("weekly");
    expect(details).toBe(1);

    flow.selectWindow("rolling");
    await flushPromises();
    expect(flow.detail.value?.window).toBe("rolling");
    flow.selectWindow("weekly");
    await flushPromises();
    expect(flow.detail.value?.window).toBe("weekly");
    expect(flow.error.value).toBe("");

    releaseDiscovery(response(quotaEnvelope(choices)));
    await flushPromises();
    expect(flow.detail.value?.window).toBe("weekly");
    expect(flow.phase.value).toBe("ready");
    expect(flow.error.value).toBe("");
  });

  it("reports a new detail 404 after switching A→B→A during rediscovery", async () => {
    vi.useFakeTimers();
    const choices = quotaWindow(["go-a", "opencode-go", "weekly"], ["go-b", "opencode-go", "weekly"]);
    let releaseDiscovery!: (value: Response) => void;
    let discoveries = 0, aReads = 0;
    const fetch: FetchLike = async url => {
      const provider = query(url).get("provider");
      if (!provider) {
        if (++discoveries === 2) return new Promise<Response>(resolve => { releaseDiscovery = resolve; });
        return response(quotaEnvelope(choices));
      }
      if (provider === "go-a" && ++aReads <= 2) return response(null, 404);
      return response(quotaEnvelope([], detailFor(provider, "weekly")));
    };
    const { flow } = mountFlow(fetch);
    await flushPromises();
    expect(flow.selection.value?.provider).toBe("go-a");
    expect([discoveries, aReads]).toEqual([2, 1]);
    expect(flow.discovering.value).toBe(true);

    flow.selectAccount("go-b");
    await flushPromises();
    expect(flow.detail.value?.provider).toBe("go-b");
    flow.selectAccount("go-a");
    await flushPromises();
    expect([discoveries, aReads]).toEqual([2, 2]);
    expect(flow.detailLoading.value).toBe(false);

    releaseDiscovery(response(quotaEnvelope(choices)));
    await flushPromises();
    expect(flow.selection.value?.provider).toBe("go-a");
    expect(flow.detail.value).toBeNull();
    expect(flow.loading.value).toBe(false);
    expect(flow.phase.value).toBe("error");
    expect(flow.error.value).toBe("额度窗口暂时不可用");

    await vi.advanceTimersByTimeAsync(QUOTA_VALUE_POLL_MS);
    await flushPromises();
    expect([discoveries, aReads]).toEqual([3, 3]);
    expect(flow.detail.value?.provider).toBe("go-a");
    expect(flow.phase.value).toBe("ready");
    expect(flow.error.value).toBe("");
  });

  it("keeps prior data with a stale phase when a detail read fails", async () => {
    let discoveryReads = 0, detailReads = 0;
    const fetch: FetchLike = async url => {
      if (!url.includes("?")) { discoveryReads++; return response(quotaEnvelope(quotaWindow(["go-b", "opencode-go", "monthly"]))); }
      detailReads++;
      return detailReads === 1 ? response(quotaEnvelope([], detailFor("go-b", "monthly"))) : response(null, 503);
    };
    const { flow } = mountFlow(fetch);
    await flushPromises();
    expect(flow.phase.value).toBe("ready");
    await flow.refresh();
    await flushPromises();
    expect(discoveryReads).toBe(2);
    expect(flow.detail.value?.window).toBe("monthly");
    expect(flow.phase.value).toBe("stale");
    expect(flow.error.value).toBe("额度价值暂时不可用");
  });

  it("distinguishes an empty discovered account list from unsupported and no-history states", async () => {
    const emptyFetch: FetchLike = async () => response(quotaEnvelope([]));
    const supported = mountFlow(emptyFetch, { snapshot: supportedSnapshot() });
    await flushPromises();
    expect(supported.flow.phase.value).toBe("no_data");
    expect(supported.flow.confirmedSupport.value).toBe(true);

    const unsupported = mountFlow(emptyFetch);
    await flushPromises();
    expect(unsupported.flow.phase.value).toBe("empty");
    expect(unsupported.flow.confirmedSupport.value).toBe(false);
  });
});
