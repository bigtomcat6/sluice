// @vitest-environment jsdom
// The Core serializes vendor account reads and may answer a control read with
// the data-less `queued` marker instead of waiting. The GUI must keep the last
// same-identity data, name the wait exactly, and re-read with GET after three
// seconds; a queued answer to a manual POST refresh is never retried with POST.
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import ProviderQuota from "../src/components/ProviderQuota.vue";
import { QUOTA_TEST_REFRESH, mountQuotaWithToolbar } from "./quota-host";
import { decodeQuota } from "../src/control/quota-client";
import type { FetchLike, HttpResponse } from "../src/control/api/client";

const revision = "a".repeat(64), other = "b".repeat(64);
const base = { provider: "a", revision, epoch: "epoch-1", connected: true };
const QUOTA_URL = "tauri-control://core/api/v3/providers/a/quota";
const REFRESH_URL = `${QUOTA_URL}/refresh`;

const readyRaw = (over: Record<string, unknown> = {}) => ({
  provider: "a", vendor: "opencode-go", config_revision: revision, status: "ready",
  checked_at: "2026-11-24T08:00:00Z", updated_at: "2026-11-24T08:00:00Z", plan: null,
  windows: [{ id: "weekly", unit: "percent", used: 40, limit: 100, remaining: 60, used_percent: 40, limited: false, resets_at: null }],
  balances: [], ...over,
});
const queuedRaw = (over: Record<string, unknown> = {}) => ({
  provider: "a", vendor: "opencode-go", config_revision: revision, status: "unavailable",
  checked_at: "2026-11-24T08:00:00Z", updated_at: null, plan: null, windows: [], balances: [],
  error_code: "queued", ...over,
});
const json = (value: unknown): HttpResponse => ({
  ok: true, status: 200,
  body: new ReadableStream({ start(controller) { controller.enqueue(new TextEncoder().encode(JSON.stringify(value))); controller.close(); } }),
}
);

const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => {
  wrappers.splice(0).forEach(w => { if (w.exists()) w.unmount(); });
  vi.useRealTimers();
  vi.restoreAllMocks();
});

function transport(reply: (method: string) => HttpResponse | Promise<HttpResponse>) {
  const requests: { url: string; method: string; signal: AbortSignal }[] = [];
  const fetch: FetchLike = async (url, init) => {
    requests.push({ url, method: init.method, signal: init.signal });
    return reply(init.method);
  };
  return { fetch, requests };
}

describe("queued quota decoding", () => {
  it("retains only the literal queued marker and drops every other error code", () => {
    const decoded = decodeQuota(queuedRaw(), "a", revision);
    expect(decoded.error_code).toBe("queued");
    expect(decoded.status).toBe("unavailable");
    expect(decoded.windows).toEqual([]);
    expect(decoded.balances).toEqual([]);
    // Arbitrary error prose is dropped without changing the accepted shape.
    for (const code of ["auth_required", "upstream_error", "SECRET", 42]) {
      const raw = { ...queuedRaw(), error_code: code };
      const report = decodeQuota(raw, "a", revision);
      expect(report.error_code).toBeUndefined();
      expect(JSON.stringify(report)).not.toContain("SECRET");
    }
    const plain = decodeQuota(readyRaw(), "a", revision);
    expect(plain.error_code).toBeUndefined();
    expect(plain.windows[0].used_percent).toBe(40);
  });

  it("keeps the existing validation for a queued-looking invalid report", () => {
    expect(() => decodeQuota(queuedRaw({ status: "SECRET" }), "a", revision)).toThrow(/^invalid_quota$/);
    expect(() => decodeQuota(queuedRaw({ config_revision: other }), "a", revision)).toThrow(/^invalid_quota$/);
  });

  it("keeps the OpenDesign binding rules for a queued answer", () => {
    const binding = "d".repeat(32), otherBinding = "e".repeat(32);
    const odQueued = (over: Record<string, unknown> = {}) => ({
      provider: "od", vendor: "opendesign", config_revision: revision, ...over,
      status: "unavailable", checked_at: "2026-11-24T08:00:00Z", updated_at: null,
      plan: null, windows: [], balances: [], error_code: "queued",
    });
    // A data-less queued answer works with or without the echoed binding, but a
    // report for another binding is still stale.
    expect(decodeQuota(odQueued(), "od", revision, binding).error_code).toBe("queued");
    expect(decodeQuota(odQueued({ binding_revision: binding }), "od", revision, binding).binding_revision).toBe(binding);
    expect(() => decodeQuota(odQueued({ binding_revision: otherBinding }), "od", revision, binding)).toThrow(/^invalid_quota$/);
    expect(() => decodeQuota(odQueued(), "od", revision)).toThrow(/^invalid_quota$/);
  });
});

describe("queued quota UI", () => {
  it("shows exactly 排队查询中 without inventing data and re-reads with GET after three seconds", async () => {
    vi.useFakeTimers();
    const { fetch, requests } = transport(() => json(queuedRaw()));
    const w = mount(ProviderQuota, { props: { ...base, fetch } });
    wrappers.push(w);
    await flushPromises();
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");
    expect(w.find("meter").exists()).toBe(false);
    expect(requests).toEqual([{ url: QUOTA_URL, method: "GET", signal: expect.any(AbortSignal) }]);

    await vi.advanceTimersByTimeAsync(2999);
    await flushPromises();
    expect(requests).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    await flushPromises();
    expect(requests).toHaveLength(2);
    expect(requests[1]).toMatchObject({ url: QUOTA_URL, method: "GET" });
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");
  });

  it("keeps same-identity data through recurring queued answers and recovers on a GET", async () => {
    vi.useFakeTimers();
    let mode: "ready" | "queued" = "ready";
    const { fetch, requests } = transport(() => json(mode === "queued" ? queuedRaw() : readyRaw()));
    const w = mount(ProviderQuota, { props: { ...base, fetch } });
    wrappers.push(w);
    await flushPromises();
    expect(w.get("meter").attributes("value")).toBe("60");
    expect(w.find("[data-quota-status]").exists()).toBe(false);

    mode = "queued";
    await vi.advanceTimersByTimeAsync(60000);
    await flushPromises();
    expect(requests).toHaveLength(2);
    expect(w.get("meter").attributes("value")).toBe("60");
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");

    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(requests).toHaveLength(3);
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(requests).toHaveLength(4);
    for (const request of requests) expect(request).toMatchObject({ url: QUOTA_URL, method: "GET" });

    mode = "ready";
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(requests).toHaveLength(5);
    expect(w.get("meter").attributes("value")).toBe("60");
    expect(w.find("[data-quota-status]").exists()).toBe(false);
  });

  it("retries a queued manual refresh with GET only, never another POST", async () => {
    vi.useFakeTimers();
    let queued = false;
    const { fetch, requests } = transport(method => method === "POST" || queued ? json(queuedRaw()) : json(readyRaw()));
    const w = mountQuotaWithToolbar({ ...base, fetch });
    wrappers.push(w);
    await flushPromises();
    await w.get(QUOTA_TEST_REFRESH).trigger("click");
    await flushPromises();
    expect(requests.map(r => r.method)).toEqual(["GET", "POST"]);
    expect(requests[1].url).toBe(REFRESH_URL);
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");
    expect(w.get("meter").attributes("value")).toBe("60");

    queued = true;
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(requests.map(r => r.method)).toEqual(["GET", "POST", "GET", "GET"]);
    expect(requests.slice(2).every(r => r.url === QUOTA_URL)).toBe(true);
    expect(requests.filter(r => r.method === "POST")).toHaveLength(1);
    expect(w.get("meter").attributes("value")).toBe("60");
  });

  it("does not let the regular poll replace a queued follow-up scheduled by a manual refresh", async () => {
    vi.useFakeTimers();
    let mode: "ready" | "queued" = "ready";
    const { fetch, requests } = transport(method => method === "POST" || mode === "queued" ? json(queuedRaw()) : json(readyRaw()));
    const w = mountQuotaWithToolbar({ ...base, fetch });
    wrappers.push(w);
    await flushPromises();
    expect(requests.map(r => r.method)).toEqual(["GET"]);

    await vi.advanceTimersByTimeAsync(59000);
    await flushPromises();
    expect(requests).toHaveLength(1);
    // The manual POST is queued at t=59 and schedules its one follow-up GET for t=62.
    mode = "queued";
    await w.get(QUOTA_TEST_REFRESH).trigger("click");
    await flushPromises();
    expect(requests.map(r => [r.method, r.url])).toEqual([["GET", QUOTA_URL], ["POST", REFRESH_URL]]);
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");

    // A regular t=60 poll would preempt that follow-up; it must stay out of the
    // queued wait instead.
    await vi.advanceTimersByTimeAsync(1000);
    await flushPromises();
    expect(requests).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(1999);
    await flushPromises();
    expect(requests).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(1);
    await flushPromises();
    expect(requests).toHaveLength(3);
    expect(requests[2]).toMatchObject({ url: QUOTA_URL, method: "GET" });
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");

    mode = "ready";
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(requests).toHaveLength(4);
    expect(w.find("[data-quota-status]").exists()).toBe(false);
  });

  it("does not duplicate a read while the queued follow-up is in flight", async () => {
    vi.useFakeTimers();
    let calls = 0;
    const pending: { resolve: (value: HttpResponse) => void; signal: AbortSignal }[] = [];
    const fetch: FetchLike = (_url, init) => {
      calls++;
      return calls === 1 ? Promise.resolve(json(queuedRaw())) : new Promise<HttpResponse>(resolve => pending.push({ resolve, signal: init.signal }));
    };
    const w = mount(ProviderQuota, { props: { ...base, fetch } });
    wrappers.push(w);
    await flushPromises();
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(calls).toBe(2);
    // The 60-second poll fires while the queued follow-up GET is still pending;
    // the existing in-flight guard must keep it from starting a duplicate read.
    await vi.advanceTimersByTimeAsync(57000);
    await flushPromises();
    expect(calls).toBe(2);
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");
    pending[0].resolve(json(queuedRaw()));
    await flushPromises();
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(calls).toBe(3);
  });

  it("drops a stale queued reply and never schedules its retry", async () => {
    vi.useFakeTimers();
    let calls = 0;
    const pending: { resolve: (value: HttpResponse) => void; signal: AbortSignal }[] = [];
    const fetch: FetchLike = (_url, init) => {
      calls++;
      if (calls === 1) return new Promise<HttpResponse>(resolve => pending.push({ resolve, signal: init.signal }));
      return Promise.resolve(json(readyRaw({ config_revision: other })));
    };
    const w = mount(ProviderQuota, { props: { ...base, fetch } });
    wrappers.push(w);
    await flushPromises();
    await w.setProps({ revision: other });
    await flushPromises();
    expect(pending).toHaveLength(1);
    expect(pending[0].signal.aborted).toBe(true);
    expect(w.find("[data-quota-status]").exists()).toBe(false);

    // The reply is well-formed for the superseded identity; only the identity
    // guard may drop it, and a dropped reply must never schedule a retry or
    // surface its own failure.
    pending[0].resolve(json(queuedRaw()));
    await flushPromises();
    expect(w.find("[data-quota-status]").exists()).toBe(false);
    expect(w.find(".warning").exists()).toBe(false);
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(calls).toBe(2);
  });

  it("keeps reading after a queued reply that arrives for the current identity", async () => {
    vi.useFakeTimers();
    let calls = 0;
    const pending: { resolve: (value: HttpResponse) => void; signal: AbortSignal }[] = [];
    const fetch: FetchLike = (_url, init) => {
      calls++;
      return calls === 1 ? Promise.resolve(json(queuedRaw())) : new Promise<HttpResponse>(resolve => pending.push({ resolve, signal: init.signal }));
    };
    const w = mount(ProviderQuota, { props: { ...base, fetch } });
    wrappers.push(w);
    await flushPromises();
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(calls).toBe(2);
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");
    // Identity change abandons the in-flight queued read; the replacement read
    // starts under the new identity and no leftover retry fires.
    await w.setProps({ revision: other });
    await flushPromises();
    expect(calls).toBe(3);
    expect(pending[0].signal.aborted).toBe(true);
    await vi.advanceTimersByTimeAsync(10000);
    await flushPromises();
    expect(calls).toBe(3);
  });

  it("cancels a pending queued retry on identity change and the in-flight retry on unmount", async () => {
    vi.useFakeTimers();
    const pending: { resolve: (value: HttpResponse) => void; signal: AbortSignal }[] = [];
    let calls = 0;
    const fetch: FetchLike = (_url, init) => {
      calls++;
      if (calls === 3) return new Promise<HttpResponse>(resolve => pending.push({ resolve, signal: init.signal }));
      return Promise.resolve(json(queuedRaw({ config_revision: calls === 1 ? revision : other })));
    };
    const w = mount(ProviderQuota, { props: { ...base, fetch } });
    wrappers.push(w);
    await flushPromises();
    expect(calls).toBe(1);
    await vi.advanceTimersByTimeAsync(1000);
    await w.setProps({ revision: other });
    await flushPromises();
    expect(calls).toBe(2);
    // The superseded identity's retry was scheduled for t=3000 and must be gone.
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();
    expect(calls).toBe(2);
    await vi.advanceTimersByTimeAsync(1000);
    await flushPromises();
    expect(calls).toBe(3);
    expect(pending[0].signal.aborted).toBe(false);
    w.unmount();
    expect(pending[0].signal.aborted).toBe(true);
    await vi.advanceTimersByTimeAsync(9000);
    expect(calls).toBe(3);
  });

  it("cancels an unmounted queued retry", async () => {
    vi.useFakeTimers();
    const { fetch, requests } = transport(() => json(queuedRaw()));
    const w = mount(ProviderQuota, { props: { ...base, fetch } });
    await flushPromises();
    expect(requests).toHaveLength(1);
    // The 60-second poll and the pending 3-second queued retry are both live.
    expect(vi.getTimerCount()).toBe(2);
    w.unmount();
    expect(vi.getTimerCount()).toBe(0);
    await vi.advanceTimersByTimeAsync(6000);
    expect(requests).toHaveLength(1);
  });
});
