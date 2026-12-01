// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { mount, flushPromises } from "@vue/test-utils";
import { defineComponent, h, isReactive } from "vue";
import { useConnection } from "../src/composables/useConnection";
import { useSelection } from "../src/composables/useSelection";
import { useConfiguration } from "../src/composables/useConfiguration";
import { useRouteDraft } from "../src/composables/useRouteDraft";
import { useOperationNotice } from "../src/composables/useOperationNotice";
import { v2Capabilities, v4Capabilities } from "./capability-fixture";
import { fakeControl, fixture } from "./fake-control";

const wrappers: ReturnType<typeof mount>[] = [];
function setup(initial = fixture(), capabilities?: () => Response | Promise<Response>) {
  const fake = fakeControl(initial);
  const transportFetch = fake.transport.fetch;
  if (capabilities) fake.transport.fetch = (url, init) => {
    if (!url.endsWith("/failover/capabilities")) return transportFetch(url, init);
    fake.calls.push({ url, init });
    return Promise.resolve(capabilities());
  };
  let connection!: ReturnType<typeof useConnection>, selection!: ReturnType<typeof useSelection>, config!: ReturnType<typeof useConfiguration>, routes!: ReturnType<typeof useRouteDraft>;
  const wrapper = mount(defineComponent({ setup() {
    connection = useConnection({ fetch: fake.transport.fetch });
    const notices = useOperationNotice();
    config = useConfiguration(connection.state, connection.businessFetch, notices);
    routes = useRouteDraft(connection.state, config, connection.businessFetch, notices);
    selection = useSelection(connection.state, connection.controller, config);
    return () => h("div");
  } }));
  wrappers.push(wrapper);
  return { fake, connection, selection, config, routes, wrapper };
}
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); vi.useRealTimers(); });
describe("shared controller Vue lifecycle", () => {
  it("owns one subscription/stream and cancels it on unmount; snapshots are not reactive proxies", async () => {
    const x = setup(); await flushPromises();
    expect(x.connection.state.value.phase).toBe("connected");
    expect(x.fake.calls.filter(c => /\/(snapshot|events)$/.test(c.url)).map(c => c.url)).toEqual(["tauri-control://core/api/v3/snapshot", "tauri-control://core/api/v3/events"]);
    expect(x.fake.calls.filter(c => c.url.endsWith("/failover/capabilities"))).toHaveLength(1);
    expect(isReactive(x.connection.snapshot.value)).toBe(false);
    x.wrapper.unmount(); await flushPromises();
    expect(x.fake.cancelled).toBe(1);
    expect(x.connection.controller.state().phase).toBe("disconnected");
  });
});
describe("selection IO around shared pure flow", () => {
  it("requires confirmation, posts once, leaves current unchanged until newer snapshot", async () => {
    const x = setup(); await flushPromises(); x.selection.open({ endpoint: "deepseek", accountId: "b" });
    expect(x.selection.pending.value?.phase).toBe("confirm");
    expect(x.fake.calls.filter(c => c.init.method === "POST")).toHaveLength(0);
    x.selection.confirm(); x.selection.confirm();
    expect(x.fake.calls.filter(c => c.init.method === "POST")).toHaveLength(1);
    x.fake.receipt(); await flushPromises();
    expect(x.selection.pending.value?.phase).toBe("waiting");
    expect(x.connection.snapshot.value?.selections[0].current).toBe("a");
    const next = fixture(); next.sequence = "2"; next.selections[0].generation = "2"; next.selections[0].current = "b"; next.selections[0].finishing_sessions = { a: 1 };
    x.fake.emit(next); await flushPromises();
    expect(x.selection.pending.value).toBeNull(); expect(x.selection.message.value).toBe("置顶完成 deepseek：b");
    expect(x.connection.snapshot.value?.selections[0].current).toBe("b");
  });
  it("times out at 5 seconds, aborts and never retries even if receipt arrives late", async () => {
    vi.useFakeTimers(); const x = setup(); await flushPromises();
    x.selection.open({ endpoint: "deepseek", accountId: "b" }); x.selection.confirm();
    await vi.advanceTimersByTimeAsync(4999); expect(x.selection.pending.value).not.toBeNull();
    await vi.advanceTimersByTimeAsync(1); expect(x.selection.pending.value).toBeNull();
    expect(x.selection.message.value).toContain("置顶未确认"); expect(x.fake.calls.find(c => c.init.method === "POST")!.init.signal.aborted).toBe(true);
    x.fake.receipt(); await flushPromises(); await vi.advanceTimersByTimeAsync(15000);
    expect(x.fake.calls.filter(c => c.init.method === "POST")).toHaveLength(1);
    expect(x.selection.message.value).toContain("不会自动重试");
  });
  it("stale and disconnected connections cannot open or confirm a selection", async () => {
    vi.useFakeTimers(); const x = setup(); await flushPromises();
    x.selection.open({ endpoint: "deepseek", accountId: "b" });
    await vi.advanceTimersByTimeAsync(5001); x.selection.confirm();
    expect(x.selection.pending.value).toBeNull();
    x.selection.open({ endpoint: "deepseek", accountId: "b" }); expect(x.selection.pending.value).toBeNull();
    x.connection.controller.disconnect(); x.selection.open({ endpoint: "deepseek", accountId: "b" }); x.selection.confirm();
    expect(x.selection.pending.value).toBeNull(); expect(x.fake.calls.filter(c => c.init.method === "POST")).toHaveLength(0);
  });
  it("failure shows shared TUI wording without retry; unmount aborts pending POST", async () => {
    const x = setup(); await flushPromises(); x.selection.open({ endpoint: "deepseek", accountId: "b" }); x.selection.confirm();
    x.fake.failReceipt(); await flushPromises(); expect(x.selection.message.value).toBe("置顶失败，请刷新或重新选择（不会自动重试）");
    x.selection.open({ endpoint: "deepseek", accountId: "b" }); x.selection.confirm(); x.wrapper.unmount();
    expect(x.fake.calls.at(-1)!.init.signal.aborted).toBe(true);
  });
});

function deferred<T>() { let resolve!: (value: T) => void; const promise = new Promise<T>(r => resolve = r); return { promise, resolve }; }
const validCapabilities = () => new Response(JSON.stringify(v4Capabilities));
const selectionPosts = (x: ReturnType<typeof setup>) => x.fake.calls.filter(c => c.init.method === "POST" && c.url.endsWith("/selection"));

describe("selection uses the routing capability proof through the real controller", () => {
  it.each(["pending", "v2", "HTTP 503"])("refuses open and final POST while capability is %s", async state => {
    const pending = deferred<Response>();
    const x = setup(fixture(), () => state === "pending" ? pending.promise : state === "v2" ? new Response(JSON.stringify(v2Capabilities)) : new Response("", { status: 503 }));
    await flushPromises();
    expect(x.config.routingCapabilitiesReady.value).toBe(false);
    expect(x.routes.open("deepseek", "switch")).toBe(false);
    x.selection.open({ endpoint: "deepseek", accountId: "b" }); x.selection.confirm(); await flushPromises();
    expect(selectionPosts(x)).toHaveLength(0);
    expect(x.selection.pending.value).toBeNull();
    expect(x.selection.message.value).not.toBe("");
    x.wrapper.unmount(); pending.resolve(validCapabilities()); await flushPromises();
  });

  it("verified v3 submits the unchanged selection shape and waits for authoritative state", async () => {
    const x = setup(); await flushPromises();
    expect(x.config.routingCapabilitiesReady.value).toBe(true);
    x.selection.open({ endpoint: "deepseek", accountId: "b" }); x.selection.confirm();
    expect(selectionPosts(x)).toHaveLength(1);
    expect(JSON.parse(selectionPosts(x)[0].init.body!)).toEqual({ provider: "b" });
    expect(x.fake.calls.filter(c => c.init.method === "PUT")).toHaveLength(0);
    x.fake.respond(new Response(JSON.stringify({ endpoint: "deepseek", previous: "a", current: "b", changed: true, generation: 2, selected_at: "2026-11-09T00:00:00Z", finishing_sessions: {}, pin: { provider: "b", pinned_at: "2026-11-09T00:00:00Z", expires_at: null } })));
    await flushPromises(); expect(x.selection.pending.value?.phase).toBe("waiting");
    expect(x.connection.snapshot.value?.selections[0].current).toBe("a");
    const next = fixture(); next.sequence = "2"; next.selections[0].current = "b"; next.selections[0].generation = "2"; next.selections[0].finishing_sessions = { a: 1 };
    x.fake.emit(next); await flushPromises();
    expect(x.selection.pending.value).toBeNull(); expect(x.selection.failure.value).toBe("");
  });

  it.each(["config path", "epoch", "generation", "stale"])("cancels an open confirmation on %s change, even after fresh v3 arrives", async change => {
    vi.useFakeTimers(); const nextProof = deferred<Response>(); let reads = 0;
    const x = setup(fixture(), () => ++reads === 1 ? validCapabilities() : nextProof.promise); await flushPromises();
    x.selection.open({ endpoint: "deepseek", accountId: "b" });
    expect(x.selection.pending.value?.phase).toBe("confirm");
    const next = fixture(); next.sequence = "2";
    if (change === "config path") next.settings.config_path = "/fake/replaced-config";
    if (change === "epoch") next.server_epoch = "bbbbbbbb-0000-4000-8000-bbbbbbbbbbbb";
    if (change === "generation") { x.connection.controller.disconnect(); x.connection.controller.start(); await flushPromises(); x.fake.emit(next); }
    else if (change === "stale") await vi.advanceTimersByTimeAsync(5001);
    else x.fake.emit(next);
    await flushPromises(); x.selection.confirm();
    expect(selectionPosts(x)).toHaveLength(0); expect(x.selection.pending.value).toBeNull();
    if (change === "stale") { x.fake.emit(next); await flushPromises(); }
    nextProof.resolve(validCapabilities()); await flushPromises();
    expect(x.config.routingCapabilitiesReady.value).toBe(true);
    x.selection.confirm(); expect(selectionPosts(x)).toHaveLength(0);
    x.selection.open({ endpoint: "deepseek", accountId: "b" }); x.selection.confirm();
    expect(selectionPosts(x)).toHaveLength(1);
  });

  it("a late v3 from an old path cannot reopen selection for a pending or rejected new path", async () => {
    const old = deferred<Response>(), current = deferred<Response>(); let reads = 0;
    const x = setup(fixture(), () => ++reads === 1 ? old.promise : current.promise); await flushPromises();
    const next = fixture(); next.sequence = "2"; next.settings.config_path = "/fake/other-config";
    x.fake.emit(next); await flushPromises(); expect(reads).toBe(2);
    old.resolve(validCapabilities()); await flushPromises();
    x.selection.open({ endpoint: "deepseek", accountId: "b" }); x.selection.confirm();
    expect(selectionPosts(x)).toHaveLength(0); expect(x.selection.pending.value).toBeNull();
    current.resolve(new Response(JSON.stringify(v2Capabilities))); await flushPromises();
    x.selection.open({ endpoint: "deepseek", accountId: "b" }); x.selection.confirm();
    expect(selectionPosts(x)).toHaveLength(0); expect(x.selection.message.value).not.toBe("");
  });
});
