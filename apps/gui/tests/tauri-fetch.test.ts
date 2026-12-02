import { describe, expect, it } from "vitest";
import { readProcessStatus } from "../src/control/process-client";
import { getProviderRecency, pinProvider, previewRouting, unpinProvider } from "../src/control/routing-client";
import { createTauriFetch, CONTROL_URL, type ControlEvent } from "../src/transport/tauri-fetch";

function setup() {
  const opens: Record<string, unknown>[] = [], cancels: unknown[] = [];
  let send!: (event: ControlEvent) => void, resolve!: (id: string) => void;
  const transport = createTauriFetch({
    channel: handler => { send = handler; return {}; },
    invoke: (command, args) => {
      if (command === "control_cancel") { cancels.push(args); return Promise.resolve(); }
      opens.push(args!);
      return new Promise<string>(r => { resolve = r; });
    },
  });
  const aborter = new AbortController();
  const request = (path = "/api/v3/snapshot", method = "GET", body?: string, url = CONTROL_URL) =>
    transport.fetch(url + path, { method, body, headers: { authorization: "DO_NOT_FORWARD", origin: "bad" }, signal: aborter.signal });
  return { transport, opens, cancels, aborter, request, send: (e: ControlEvent) => send(e), resolve: () => resolve("9007199254740993") };
}
const chunk = (bytes: number[]): ControlEvent => ({ kind: "chunk", base64: btoa(String.fromCharCode(...bytes)) });
const rev64 = "0123456789abcdef".repeat(4);

describe("control fetch boundary", () => {
  it("refuses record dot-segment route crossings before native invocation", async () => {
    for (const [suffix, method, body] of [["", "GET", undefined], ["/payload", "GET", undefined], ["/reveal", "POST", '{"hit_id":"h1"}']] as const) {
      const h = setup();
      const pending = h.request(`/api/v3/privacy/masking/records/.${suffix}`, method, body);
      // Settle an incorrectly admitted request too, so regression fails on
      // behavior rather than hanging on the native-boundary double.
      if (h.opens.length) { h.send({ kind: "head", status: 200 }); h.send({ kind: "end" }); h.resolve(); }
      await expect(pending).rejects.toThrow(/^invalid_request$/);
      expect(h.opens).toHaveLength(0);
    }
    for (const path of ["/api/v3/privacy/masking/records/./unknown", "/api/v3/privacy/masking/records//payload"]) {
      const h = setup(); await expect(h.request(path)).rejects.toThrow(/^invalid_request$/); expect(h.opens).toHaveLength(0);
    }
  });
  it("maps privacy only to explicit native routes and forwards no credentials", async () => {
    const h = setup(), p = h.request("/api/v3/privacy", "GET");
    expect(h.opens).toEqual([{ route: { kind: "privacy_get" }, channel: {} }]);
    h.send({ kind: "head", status: 200 }); h.send({ kind: "end" }); h.resolve(); await p;
  });
  it("caps oversized privacy operation requests and rejects old empty action bodies before IPC", async () => {
    const h = setup(); await expect(h.request("/api/v3/privacy/model/remove", "POST", '{"model_id":"astrlink-guard","base_revision":"rev-1"}'.padEnd(256 * 1024 + 1, " "))).rejects.toThrow("too_large"); expect(h.opens).toHaveLength(0);
    for (const body of ["{}", " ", JSON.stringify({ operation: "remove", model_id: "astrlink-guard", base_revision: "rev-1" }), JSON.stringify({ model_id: "other", base_revision: "rev-1" }), JSON.stringify({ model_id: "astrlink-guard", base_revision: "" }), `{"model_id":"astrlink-guard","base_revision":"rev-1","model_id":"astrlink-guard"}`]) {
      const bad = setup(); await expect(bad.request("/api/v3/privacy/model/remove", "POST", body)).rejects.toThrow(/^invalid_request$/); expect(bad.opens).toEqual([]);
    }
  });
  it.each(["/api/v3/privacy/masking/records/r\n", "/api/v3/privacy/masking/summary?days=1\n", "/api/v3/privacy/model/remove\n"])("rejects nonliteral privacy path spelling case %s", async path => {
    const h = setup(); await expect(h.request(path, path.includes("model") ? "POST" : "GET", path.includes("model") ? "{}" : undefined)).rejects.toThrow("invalid_request"); expect(h.opens).toHaveLength(0);
  });
  it("maps all privacy routes with bounded typed arguments only", async () => {
    const cases: [string, string, string | undefined, unknown][] = [
      ["/api/v3/privacy", "PUT", "{}", { kind: "privacy_put", body: "{}" }],
      ["/api/v3/privacy/preview", "POST", '{"base_revision":"r","text":""}', { kind: "privacy_preview", body: '{"base_revision":"r","text":""}' }],
      ...["download", "cancel", "remove"].map(operation => [`/api/v3/privacy/model/${operation}`, "POST", '{"model_id":"astrlink-guard","base_revision":"rev-1"}', { kind: "privacy_model", operation, model_id: "astrlink-guard", base_revision: "rev-1" }] as [string, string, string, unknown]),
      ["/api/v3/privacy/masking/summary", "GET", undefined, { kind: "masking_summary", days: 30 }],
      ["/api/v3/privacy/masking/records?cursor=v1.x&limit=200&days=1&provider=p&model=m&link=l&kind=SSN&by=known&action=warn", "GET", undefined, { kind: "masking_records", query: { cursor: "v1.x", limit: 200, days: 1, provider: "p", model: "m", link: "l", kind: "SSN", by: "known", action: "warn" } }],
      ["/api/v3/privacy/masking/records/r.1", "GET", undefined, { kind: "masking_record", id: "r.1" }],
      ["/api/v3/privacy/masking/records/r.1/payload", "GET", undefined, { kind: "masking_payload", id: "r.1" }],
      ["/api/v3/privacy/masking/records/r.1/reveal", "POST", '{"hit_id":"h1"}', { kind: "masking_reveal", id: "r.1", body: '{"hit_id":"h1"}' }],
      ["/api/v3/privacy/masking/clear", "POST", "{}", { kind: "masking_clear" }],
    ];
    for (const [path, method, body, route] of cases) {
      const h = setup(), p = h.request(path, method, body); expect(h.opens[0]?.route).toEqual(route);
      h.send({ kind: "head", status: 200 }); h.send({ kind: "end" }); h.resolve(); await p;
    }
  });
  it("rejects privacy injection, aliases, duplicate queries and over-bounds before IPC", async () => {
    const paths = ["/api/v3/privacy/", "/api/v3/privacy?days=1", "/api/v3/privacy/masking/records/r/other", "/api/v3/privacy/masking/records/../payload", "/api/v3/privacy/masking/records/%72/payload", "/api/v3/privacy/masking/records?limit=201", "/api/v3/privacy/masking/records?cursor=" + "x".repeat(257), "/api/v3/privacy/masking/records?provider=" + "x".repeat(129), "/api/v3/privacy/masking/records?by=other", "/api/v3/privacy/masking/records?action=other", "/api/v3/privacy/masking/records?limit=1&limit=2", "/api/v3/privacy/masking/records?%6cimit=1", "/api/v3/privacy/masking/records?limit=01", "/api/v3/privacy/masking/summary?days=31", "/api/v3/privacy/masking/summary?limit=1", "/api/v3/privacy/masking/records?url=x"];
    for (const path of paths) { const h = setup(); await expect(h.request(path)).rejects.toThrow(/^invalid_request$/); expect(h.opens).toHaveLength(0); }
    for (const body of ['{"base_revision":"r","text":"","text":""}', '{"base_revision":"r","text":"","settings":null}', JSON.stringify({ base_revision: "r", text: "é".repeat(8193) })]) { const h = setup(); await expect(h.request("/api/v3/privacy/preview", "POST", body)).rejects.toThrow(/^invalid_request$/); expect(h.opens).toHaveLength(0); }
    const h = setup(); await expect(h.request("/api/v3/privacy/preview", "POST", " ".repeat(384 * 1024 + 1))).rejects.toThrow(/^too_large$/);
  });
  it.each([
    ["/api/v3/snapshot", "GET", undefined, { kind: "snapshot" }],
["/api/v3/providers/p/models/catalog?limit=50", "GET", undefined, {kind:"provider_models_list",provider:"p",limit:50,cursor:null}],
["/api/v3/providers/p/models/catalog?limit=50&catalog_provider=openrouter", "GET", undefined, {kind:"provider_models_list",provider:"p",limit:50,cursor:null,catalog_provider:"openrouter"}],
["/api/v3/providers/p/models/catalog?limit=100&cursor=next&catalog_provider=amazon-bedrock", "GET", undefined, {kind:"provider_models_list",provider:"p",limit:100,cursor:"next",catalog_provider:"amazon-bedrock"}],
["/api/v3/providers/p/models/refresh", "POST", undefined, {kind:"provider_models_refresh",provider:"p"}],
["/api/v3/catalog/refresh", "POST", undefined, {kind:"catalog_refresh"}],
    ["/api/v3/history/requests/query", "POST", "{}", {kind:"history_query",body:"{}"}],
    ["/api/v3/history/requests/"+"a".repeat(32), "GET", undefined, {kind:"history_detail",request_id:"a".repeat(32)}],
    ["/api/v3/events", "GET", undefined, { kind: "events" }],
    ["/api/v3/failover/capabilities", "GET", undefined, { kind: "failover_capabilities" }],
    ["/api/v3/runtime/image-refusals", "GET", undefined, { kind: "runtime_image_refusals" }],
["/api/v3/clients/activity", "GET", undefined, {kind:"client_activity"}],
    ["/api/v3/config", "GET", undefined, { kind: "config_get" }],
    ["/api/v3/providers/go-b/quota", "GET", undefined, { kind: "quota", provider: "go-b", refresh: false }],
    ["/api/v3/providers/go-b/quota/refresh", "POST", undefined, { kind: "quota", provider: "go-b", refresh: true }],
    ["/api/v3/quota/value", "GET", undefined, { kind: "quota_value" }],
    ["/api/v3/quota/value?provider=go-b&window=rolling", "GET", undefined, { kind: "quota_value", provider: "go-b", window: "rolling" }],
    ["/api/v3/quota/value?provider=go-b&window=rolling&from=2026-11-01T00:00:00Z&to=2026-11-25T12:30:00.5Z", "GET", undefined, { kind: "quota_value", provider: "go-b", window: "rolling", from: "2026-11-01T00:00:00Z", to: "2026-11-25T12:30:00.5Z" }],
    ["/api/v3/quota/value?provider=go-b&window=rolling&from=2026-11-01T08:00:00%2B08:00", "GET", undefined, { kind: "quota_value", provider: "go-b", window: "rolling", from: "2026-11-01T08:00:00+08:00" }],
    ["/api/v3/quota/expiring?within_hours=168", "GET", undefined, { kind: "quota_expiring", within_hours: 168 }],
    ["/api/v3/usage/concurrency", "GET", undefined, { kind: "usage_concurrency" }],
    ["/api/v3/usage/concurrency?provider=go-b&day_start=2026-11-26T02:00:00.000Z", "GET", undefined, { kind: "usage_concurrency", provider: "go-b", day_start: "2026-11-26T02:00:00.000Z" }],
    ["/api/v3/config", "PUT", '  {"key":"SECRET"}\n', { kind: "config_put", body: '  {"key":"SECRET"}\n' }],
    ["/api/v3/config", "PUT", 'not JSON', { kind: "config_put", body: 'not JSON' }],
    ["/api/v3/endpoints/main/model", "POST", '{"model":"m._-1"}', { kind: "model", endpoint: "main", model: "m._-1" }],
    ["/api/v3/endpoints/main/selection", "POST", '{"provider":"go-b"}', { kind: "select", endpoint: "main", account: "go-b" }],
    ["/api/v3/endpoints/main/selection", "POST", `{"provider":"go-b","config_revision":"${rev64}"}`, { kind: "select", endpoint: "main", account: "go-b", config_revision: rev64 }],
    ["/api/v3/endpoints/main/selection", "DELETE", undefined, { kind: "unpin", endpoint: "main" }],
    ["/api/v3/routing/preview", "POST", '{"at":"2026-11-05T10:00:00Z","draft":{},"subject":{"route":"main"}}', { kind: "routing_preview", body: '{"at":"2026-11-05T10:00:00Z","draft":{},"subject":{"route":"main"}}' }],
    ["/api/v3/usage/provider-recency", "GET", undefined, { kind: "provider_recency" }],
    ["/api/v3/usage/value", "GET", undefined, { kind: "usage_value" }],
  ])("only maps %s %s and does not forward headers/body/token", async (path, method, body, route) => {
    const h = setup(), response = h.request(path, method, body);
    expect(h.opens).toEqual([{ route, channel: {} }]);
    h.send({ kind: "head", status: 422 }); h.send({ kind: "end" }); h.resolve();
    expect((await response).status).toBe(422);
    expect((await response).ok).toBe(false);
  });
  it("omits config_revision entirely for a provider-only pin and never maps the removed target-group path", async () => {
    const h = setup(), p = h.request("/api/v3/endpoints/main/selection", "POST", '{"provider":"go-b"}');
    expect(h.opens[0]).toStrictEqual({ route: { kind: "select", endpoint: "main", account: "go-b" }, channel: {} });
    h.send({ kind: "head", status: 200 }); h.send({ kind: "end" }); h.resolve(); await p;

    for (const [method, body] of [["POST", '{"group":{},"at":"2026-10-26T10:00:00Z"}'], ["GET", undefined], ["DELETE", undefined]] as const) {
      const old = setup();
      await expect(old.request("/api/v3/target-groups/preview", method, body)).rejects.toThrow(/^invalid_request$/);
      expect(old.opens).toEqual([]);
    }
  });
  it("caps the routing preview at exactly 256 KiB of UTF-8 bytes", async () => {
    for (const body of ["x".repeat(256 * 1024), "é".repeat(128 * 1024)]) {
      const h = setup(), p = h.request("/api/v3/routing/preview", "POST", body);
      expect(h.opens[0]?.route).toEqual({ kind: "routing_preview", body });
      h.send({ kind: "head", status: 204 }); h.send({ kind: "end" }); h.resolve(); await p;
    }
    // The second case is under 256K JS UTF-16 code units but over 256 KiB UTF-8.
    for (const body of ["x".repeat(256 * 1024 + 1), "é".repeat(128 * 1024) + "x", "é".repeat(128 * 1024 + 1)]) {
      const h = setup();
      await expect(h.request("/api/v3/routing/preview", "POST", body)).rejects.toThrow(/^too_large$/);
      expect(h.opens).toEqual([]);
    }
  });
  it("maps the unsaved model preview to its opaque native route with a 16 KiB body bound", async () => {
    const body = JSON.stringify({ protocol: "openai-chat", preset: null, base_url: "https://provider.invalid/v1", credential: { type: "api", key: "SYNTHETIC" } });
    const h = setup(), p = h.request("/api/v3/models/preview", "POST", body);
    expect(h.opens).toEqual([{ route: { kind: "models_preview", body }, channel: {} }]);
    h.send({ kind: "head", status: 200 }); h.send({ kind: "end" }); h.resolve(); await p;

    for (const [method, payload] of [["GET", undefined], ["POST", undefined], ["POST", "x".repeat(16 * 1024 + 1)], ["POST", "é".repeat(8 * 1024 + 1)]] as const) {
      const bad = setup();
      await expect(bad.request("/api/v3/models/preview", method, payload)).rejects.toThrow(/^(invalid_request|too_large)$/);
      expect(bad.opens).toEqual([]);
    }
    const exact = setup(), request = exact.request("/api/v3/models/preview", "POST", "x".repeat(16 * 1024));
    expect(exact.opens[0]?.route).toEqual({ kind: "models_preview", body: "x".repeat(16 * 1024) });
    exact.send({ kind: "head", status: 200 }); exact.send({ kind: "end" }); exact.resolve(); await request;
  });
  it("maps model describe to its opaque native route with an 8 MiB body bound", async () => {
    const body = JSON.stringify({ base_url: "https://proxy.invalid/v1", ids: ["openai/gpt-5", "GPT-5"] });
    const h = setup(), pending = h.request("/api/v3/models/describe", "POST", body);
    expect(h.opens).toEqual([{ route: { kind: "models_describe", body }, channel: {} }]);
    h.send({ kind: "head", status: 200 });
    h.send({ kind: "chunk", base64: btoa(JSON.stringify({ items: [{ id: "openai/gpt-5", context_limit: 128000, output_limit: 32000, match: "same_model" }] })) });
    h.send({ kind: "end" }); h.resolve();
    expect((await pending).status).toBe(200);

    for (const [method, payload] of [["GET", undefined], ["POST", undefined], ["POST", "x".repeat(8 * 1024 * 1024 + 1)]] as const) {
      const bad = setup();
      await expect(bad.request("/api/v3/models/describe", method, payload)).rejects.toThrow(/^(invalid_request|too_large)$/);
      expect(bad.opens).toEqual([]);
    }
    const exact = setup(), request = exact.request("/api/v3/models/describe", "POST", "x".repeat(8 * 1024 * 1024));
    expect(exact.opens[0]?.route).toEqual({ kind: "models_describe", body: "x".repeat(8 * 1024 * 1024) });
    exact.send({ kind: "head", status: 200 }); exact.send({ kind: "end" }); exact.resolve(); await request;
  });
  it("maps the production routing clients through the same native boundary", async () => {
    const h = setup(), options = { baseUrl: CONTROL_URL, token: "rust-owned", fetch: h.transport.fetch, signal: h.aborter.signal };
    const answer = (status: number, value?: unknown) => {
      h.send({ kind: "head", status });
      if (value !== undefined) h.send(chunk(Array.from(new TextEncoder().encode(JSON.stringify(value)))));
      h.send({ kind: "end" }); h.resolve();
    };
    const pinned = pinProvider(options, "main", "go-b", rev64);
    expect(h.opens[0]?.route).toEqual({ kind: "select", endpoint: "main", account: "go-b", config_revision: rev64 });
    answer(200, { endpoint: "main", previous: "a", current: "go-b", changed: true, generation: "2", selected_at: "2026-11-05T01:00:00Z", finishing_sessions: {}, pin: { provider: "go-b", pinned_at: "2026-11-05T01:00:00Z", expires_at: null } });
    expect((await pinned).pin?.provider).toBe("go-b");

    const unpinned = unpinProvider(options, "main");
    expect(h.opens[1]?.route).toEqual({ kind: "unpin", endpoint: "main" });
    answer(200, { endpoint: "main", previous: "go-b", current: "go-b", changed: false, generation: "2", selected_at: "2026-11-05T01:00:00Z", finishing_sessions: {}, pin: null });
    expect((await unpinned).pin).toBeNull();

    const req = { at: "2026-11-05T10:00:00Z", draft: {}, subject: { route: "main" } } as const;
    const previewed = previewRouting(options, req);
    expect(h.opens[2]?.route).toStrictEqual({ kind: "routing_preview", body: JSON.stringify(req) });
    answer(200, { route: { order: [], cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [] } });
    expect(await previewed).toHaveProperty("route");

    const recency = getProviderRecency(options);
    expect(h.opens[3]?.route).toEqual({ kind: "provider_recency" });
    answer(200, { oldest_record_at: null, items: [], truncated: false });
    expect((await recency).oldest_record_at).toBeNull();
  });
  it.each([
    ["/api/v3/providers/p/models/catalog?limit=50&catalog_provider=OpenRouter", "GET", undefined],
    ["/api/v3/providers/p/models/catalog?limit=50&catalog_provider=../openai", "GET", undefined],
    ["/api/v3/providers/p/models/catalog?limit=50&catalog_provider=", "GET", undefined],
    ["/api/v3/providers/p/models/catalog?limit=50&catalog_provider=openai&catalog_provider=deepseek", "GET", undefined],
    ["/api/v3/providers/p/models/catalog?limit=50&catalog_provider=" + "a".repeat(65), "GET", undefined],
    ["/api/v3/providers/p/models/catalog?limit=50&cursor=" + "x".repeat(2001) + "&catalog_provider=openai", "GET", undefined],
    ["/api/v3/providers/a/quota\n", "GET", undefined], ["/api/v3/providers/a/quota/refresh\n", "POST", undefined],
    ["/api/v3/providers/../quota", "GET", undefined], ["/api/v3/providers/a%2fb/quota", "GET", undefined],
    ["/api/v3/providers/a/quota?x=1", "GET", undefined], ["/api/v3/providers/a/quota/refresh", "GET", undefined],
    ["/api/v3/providers/a/quota", "POST", undefined], ["/api/v3/providers/a/quota/refresh", "POST", "{}"],
    ["/api/v3/quota/value/", "GET", undefined], ["/api/v3/quota/value?", "GET", undefined],
    ["/api/v3/quota/value?provider=p", "GET", undefined], ["/api/v3/quota/value?window=rolling", "GET", undefined],
    ["/api/v3/quota/value?from=2026-11-01T00:00:00Z", "GET", undefined],
    ["/api/v3/quota/value?provider=p&window=rolling&x=1", "GET", undefined],
    ["/api/v3/quota/value?provider=p&provider=p&window=rolling", "GET", undefined],
    ["/api/v3/quota/value?provider=P&window=rolling", "GET", undefined],
    ["/api/v3/quota/value?provider=../p&window=rolling", "GET", undefined],
    ["/api/v3/quota/value?provider=p&window=rolling/other", "GET", undefined],
    ["/api/v3/quota/value?provider=p&window=rolling&from=2026-02-30T00:00:00Z", "GET", undefined],
    ["/api/v3/quota/value?provider=p&window=rolling&from=2026-11-01T24:00:00Z", "GET", undefined],
    ["/api/v3/quota/value?provider=p&window=rolling&from=not-a-time", "GET", undefined],
    ["/api/v3/quota/value", "POST", undefined], ["/api/v3/quota/value", "GET", "{}"],
    ["/api/v3/quota/expiring", "GET", undefined], ["/api/v3/quota/expiring?", "GET", undefined],
    ["/api/v3/quota/expiring?within_hours=", "GET", undefined], ["/api/v3/quota/expiring?within_hours=0", "GET", undefined],
    ["/api/v3/quota/expiring?within_hours=337", "GET", undefined], ["/api/v3/quota/expiring?within_hours=1.5", "GET", undefined],
    ["/api/v3/quota/expiring?within_hours=1&x=2", "GET", undefined], ["/api/v3/quota/expiring?within_hours=1&within_hours=2", "GET", undefined],
    ["/api/v3/quota/expiring?within_hours=168", "POST", undefined], ["/api/v3/quota/expiring?within_hours=168", "GET", "{}"],
    ["/api/v3/quota/value?provider=p&window=rolling", "POST", undefined],
    ["/api/v3/quota/value?provider=p&window=rolling&" + "x=1&".repeat(600), "GET", undefined],
    ["/api/v3/usage/concurrency/", "GET", undefined],
    ["/api/v3/usage/concurrency?", "GET", undefined],
    ["/api/v3/usage/concurrency?provider=p", "GET", undefined],
    ["/api/v3/usage/concurrency?day_start=2026-11-26T00:00:00.000Z", "GET", undefined],
    ["/api/v3/usage/concurrency?provider=p&day_start=2026-11-26T00:00:00.000Z&x=1", "GET", undefined],
    ["/api/v3/usage/concurrency?provider=p&provider=p&day_start=2026-11-26T00:00:00.000Z", "GET", undefined],
    ["/api/v3/usage/concurrency?provider=P&day_start=2026-11-26T00:00:00.000Z", "GET", undefined],
    ["/api/v3/usage/concurrency?provider=../p&day_start=2026-11-26T00:00:00.000Z", "GET", undefined],
    ["/api/v3/usage/concurrency?provider=p&day_start=2026-11-26T00:00:00Z", "GET", undefined],
    ["/api/v3/usage/concurrency?provider=p&day_start=2026-02-30T00:00:00.000Z", "GET", undefined],
    ["/api/v3/usage/concurrency?provider=p&day_start=2026-11-26T24:00:00.000Z", "GET", undefined],
    ["/api/v3/usage/concurrency?provider=p&day_start=not-a-time", "GET", undefined],
    ["/api/v3/usage/concurrency", "POST", undefined],
    ["/api/v3/usage/concurrency", "GET", "{}"],
    ["/api/v3/usage/concurrency?provider=p&day_start=" + "x".repeat(600), "GET", undefined],
    ["/api/v3/usage/value/", "GET", undefined],
    ["/api/v3/usage/value?", "GET", undefined],
    ["/api/v3/usage/value?x=1", "GET", undefined],
    ["/api/v3/usage/value", "POST", undefined],
    ["/api/v3/usage/value", "GET", "{}"],
    ["/api/v3/snapshot", "POST", undefined], ["/api/v3/events", "GET", "{}"],
    ["/api/v3/failover/capabilities?x=1", "GET", undefined],
    ["/api/v3/failover/capabilities/", "GET", undefined],
    ["/api/v3/failover/capabilities", "POST", undefined],
    ["/api/v3/failover/capabilities", "GET", ""],
    ["/api/v3/failover/capabilities", "GET", "{}"],
    ["/api/v3/snapshot?x=1", "GET", undefined], ["/api/v3/snapshot/", "GET", undefined],
    ["/api/v3/endpoints/%6dain/selection", "POST", '{"provider":"b"}'],
    ["/api/v3/endpoints/main/selection", "POST", '{"provider":"B"}'],
    ["/api/v3/endpoints/main/selection", "POST", '{"provider":"b","token":"bad"}'],
    ["/api/v3/endpoints/main/selection", "POST", '{"provider":1}'],
    ["/api/v3/endpoints/main/selection", "POST", 'null'],
    ["/api/v3/endpoints/main/selection", "POST", '{'],
    ["/api/v3/endpoints/main/selection", "POST", '{"provider":"b\\n"}'],
    ["/api/v3/endpoints/main\n/selection", "POST", '{"provider":"b"}'],
    ["/api/v3/endpoints/main/selection", "GET", undefined],
    ["/api/v3/endpoints/main/selection", "PUT", '{"provider":"b"}'],
    ["/api/v3/endpoints/main/selection", "PATCH", '{"provider":"b"}'],
    ["/api/v3/endpoints/main/selection", "DELETE", ""],
    ["/api/v3/endpoints/main/selection", "DELETE", "{}"],
    ["/api/v3/endpoints/main/selection/", "DELETE", undefined],
    ["/api/v3/endpoints/main/selection?x=1", "DELETE", undefined],
    ["/api/v3/endpoints/main/selection", "POST", '{"provider":"b","config_revision":"not-a-revision"}'],
    ["/api/v3/endpoints/main/selection", "POST", `{"provider":"b","config_revision":"${rev64.slice(1)}"}`],
    ["/api/v3/endpoints/main/selection", "POST", `{"provider":"b","config_revision":"${rev64}a"}`],
    ["/api/v3/endpoints/main/selection", "POST", `{"provider":"b","config_revision":"${rev64.toUpperCase()}"}`],
    ["/api/v3/endpoints/main/selection", "POST", `{"provider":"b","config_revision":"${"g".repeat(64)}"}`],
    ["/api/v3/endpoints/main/selection", "POST", '{"provider":"b","config_revision":null}'],
    ["/api/v3/endpoints/main/selection", "POST", '{"provider":"b","config_revision":1}'],
    ["/api/v3/endpoints/main/selection", "POST", `{"provider":"b","config_revision":"${rev64}","token":"bad"}`],
    ["/api/v3/endpoints/main/selection", "POST", `{"config_revision":"${rev64}"}`],
    ["/api/v3/endpoints/main/model", "DELETE", undefined],
    ["/api/v3/routing/preview", "GET", undefined],
    ["/api/v3/routing/preview", "PUT", "{}"],
    ["/api/v3/routing/preview", "POST", undefined],
    ["/api/v3/routing/preview?x=1", "POST", "{}"],
    ["/api/v3/routing/preview/", "POST", "{}"],
    ["/api/v3/usage/provider-recency", "POST", undefined],
    ["/api/v3/usage/provider-recency", "GET", "{}"],
    ["/api/v3/usage/provider-recency", "GET", ""],
    ["/api/v3/usage/provider-recency?x=1", "GET", undefined],
    ["/api/v3/usage/provider-recency/", "GET", undefined],
    ["/api/v2/snapshot", "GET", undefined], ["/api/v2/events", "GET", undefined],
    ["/api/v2/endpoints/main/selection", "POST", '{"provider":"b"}'],
    ["/api/v3/config", "GET", '{}'], ["/api/v3/config", "POST", '{}'],
    ["/api/v3/config", "PUT", undefined], ["/api/v3/config?x=1", "PUT", '{}'],
    ["/api/v3/endpoints/main/model", "POST", '{"model":"m","key":"SECRET"}'],
    ["/api/v3/endpoints/main/model", "POST", '{"model":"../m"}'],
    ["/api/v3/endpoints/main/model", "PUT", '{"model":"m"}'],
    ["/api/v3/endpoints/main/model/", "POST", '{"model":"m"}'],
    ["/api/v3/target-groups/preview", "GET", undefined],
    ["/api/v3/target-groups/preview", "POST", undefined],
    ["/api/v3/target-groups/preview", "POST", '{"group":{},"at":"2026-10-26T10:00:00Z"}'],
    ["/api/v3/target-groups/preview", "PUT", '{"group":{},"at":"2026-10-26T10:00:00Z"}'],
    ["/api/v3/target-groups/preview?x=1", "POST", '{"group":{},"at":"2026-10-26T10:00:00Z"}'],
  ])("rejects invalid route/body %s %s %s before IPC", async (path, method, body) => {
    const h = setup(), request = h.request(path, method, body);
    expect(h.opens).toEqual([]); await expect(request).rejects.toThrow("invalid_request");
  });
  it("rejects any other base URL", async () => {
    const h = setup(); await expect(h.request(undefined, undefined, undefined, "http://127.0.0.1:8788")).rejects.toThrow("invalid_request");
    expect(h.opens).toEqual([]);
  });
  it("caps opaque config PUT by UTF-8 bytes, accepting the exact boundary without parsing", async () => {
    for (const [path, method, route] of [
      ["/api/v3/config", "PUT", (body: string) => ({ kind: "config_put", body })],
    ] as const) {
      for (const body of ["x".repeat(256 * 1024), "é".repeat(128 * 1024)]) {
        const h = setup(), p = h.request(path, method, body);
        expect(h.opens[0]?.route).toEqual(route(body));
        h.send({ kind: "head", status: 204 }); h.send({ kind: "end" }); h.resolve(); await p;
      }
      for (const body of ["SECRET" + "x".repeat(256 * 1024), "é".repeat(128 * 1024) + "x"]) {
        const h = setup();
        await expect(h.request(path, method, body)).rejects.toThrow(/^too_large$/);
        expect(h.opens).toEqual([]);
      }
    }
  });
  it("streams exact bytes in chunk order even before invoke resolves", async () => {
    const h = setup(), p = h.request();
    h.send({ kind: "head", status: 200 }); h.send(chunk([0xe4, 0xb8])); h.send(chunk([0xad, 0, 255])); h.send({ kind: "end" });
    const reader = (await p).body!.getReader();
    expect((await reader.read()).value).toEqual(new Uint8Array([0xe4, 0xb8]));
    expect((await reader.read()).value).toEqual(new Uint8Array([0xad, 0, 255]));
    expect((await reader.read()).done).toBe(true); h.resolve();
  });
  it("rejects pre-head errors and exposes only allowlisted reactive codes", async () => {
    const h = setup(), p = h.request();
    h.send({ kind: "error", code: "token_missing" });
    await expect(p).rejects.toThrow("token_missing"); expect(h.transport.lastError.value).toBe("token_missing"); h.resolve();
    const next = h.request(); h.send({ kind: "error", code: "SECRET_RAW_ERROR" });
    await expect(next).rejects.toThrow("io"); expect(h.transport.lastError.value).toBe("io"); h.resolve();
  });
  it("errors the body after head rather than resolving a truncated body", async () => {
    const h = setup(), p = h.request(); h.send({ kind: "head", status: 200 });
    const reader = (await p).body!.getReader(); const read = reader.read();
    h.send({ kind: "error", code: "timeout" }); await expect(read).rejects.toThrow("timeout"); h.resolve();
  });
  it("abort before head rejects immediately and cancels once when delayed id arrives", async () => {
    const h = setup(), p = h.request(); h.aborter.abort();
    await expect(p).rejects.toMatchObject({ name: "AbortError" });
    expect(h.cancels).toEqual([]); h.resolve(); await Promise.resolve();
    expect(h.cancels).toEqual([{ id: "9007199254740993" }]);
    h.send({ kind: "head", status: 200 }); h.send({ kind: "end" });
  });
  it("body cancel before delayed id settles locally with no Rust terminal event", async () => {
    const h = setup(), p = h.request(); h.send({ kind: "head", status: 200 });
    await (await p).body!.cancel(); h.aborter.abort(); h.resolve(); await Promise.resolve();
    expect(h.cancels).toEqual([{ id: "9007199254740993" }]);
  });
  it("abort after head rejects a pending read and cancels the known id", async () => {
    const h = setup(), p = h.request(); h.resolve(); await Promise.resolve(); h.send({ kind: "head", status: 200 });
    const read = (await p).body!.getReader().read(); h.aborter.abort();
    await expect(read).rejects.toMatchObject({ name: "AbortError" });
    expect(h.cancels).toEqual([{ id: "9007199254740993" }]);
  });
  it("already aborted signals never open Rust work", async () => {
    const h = setup(); h.aborter.abort(); await expect(h.request()).rejects.toMatchObject({ name: "AbortError" }); expect(h.opens).toEqual([]);
  });
});

describe("quota auth fetch boundary", () => {
  const revision = "a".repeat(64), attempt = "b".repeat(32);
  const prefix = "/api/v3/providers/od/quota-auth";
  const json = (body: unknown) => JSON.stringify(body);
  it.each([
    [prefix, "GET", undefined, { kind: "quota_auth_get", provider: "od" }],
    [`${prefix}/start`, "POST", json({ config_revision: revision }), { kind: "quota_auth_start", provider: "od", config_revision: revision }],
    [`${prefix}/poll`, "POST", json({ attempt_id: attempt }), { kind: "quota_auth_poll", provider: "od", attempt_id: attempt }],
    [`${prefix}/confirm`, "POST", json({ attempt_id: attempt, config_revision: revision }), { kind: "quota_auth_confirm", provider: "od", attempt_id: attempt, config_revision: revision }],
    [`${prefix}/cancel`, "POST", json({ attempt_id: attempt }), { kind: "quota_auth_cancel", provider: "od", attempt_id: attempt }],
    [prefix, "DELETE", json({ binding_revision: attempt }), { kind: "quota_auth_remove", provider: "od", binding_revision: attempt }],
  ])("maps only %s %s to its exact Rust enum", async (path, method, body, route) => {
    const h = setup(), response = h.request(path, method, body);
    expect(h.opens).toEqual([{ route, channel: {} }]);
    h.send({ kind: "head", status: 200 }); h.send({ kind: "end" }); h.resolve();
    expect((await response).status).toBe(200);
  });
  it.each([
    [prefix, "POST", json({ config_revision: revision })],
    [`${prefix}/start`, "GET", undefined],
    [`${prefix}/start`, "POST", undefined],
    [`${prefix}/start`, "POST", json({ config_revision: "A".repeat(64) })],
    [`${prefix}/start`, "POST", json({ config_revision: "a".repeat(63) })],
    [`${prefix}/start`, "POST", json({ config_revision: revision, extra: "SECRET" })],
    [`${prefix}/start`, "POST", json({ config_revision: revision }) + "{}"],
    // Duplicate selectors must be refused by key inspection, before JSON.parse
    // can collapse them into a single accepted field. Includes an escaped-name
    // duplicate (`\u0063onfig_revision`) that decodes to the same key.
    [`${prefix}/start`, "POST", `{"config_revision":"${revision}","config_revision":"${revision}"}`],
    [`${prefix}/start`, "POST", `{"config_revision":"${revision}","\\u0063onfig_revision":"${revision}"}`],
    [`${prefix}/poll`, "POST", `{"attempt_id":"${attempt}","attempt_id":"${attempt}"}`],
    [`${prefix}/confirm`, "POST", `{"attempt_id":"${attempt}","config_revision":"${revision}","attempt_id":"${attempt}"}`],
    [`${prefix}/cancel`, "POST", `{"attempt_id":"${attempt}","\\u0061ttempt_id":"${attempt}"}`],
    [prefix, "DELETE", `{"binding_revision":"${attempt}","binding_revision":"${attempt}"}`],
    [prefix, "DELETE", `{"binding_revision":"${attempt}","\\u0062inding_revision":"${attempt}"}`],
    [`${prefix}/poll`, "POST", json({ attempt_id: "b".repeat(31) })],
    [`${prefix}/poll`, "POST", json({ attempt_id: attempt.toUpperCase() })],
    [`${prefix}/poll`, "POST", json({ attempt_id: attempt, config_revision: revision })],
    [`${prefix}/confirm`, "POST", json({ attempt_id: attempt })],
    [`${prefix}/confirm`, "POST", json({ attempt_id: attempt, config_revision: revision, url: "https://evil.invalid" })],
    [`${prefix}/cancel`, "POST", json({ attempt_id: attempt, binding_revision: attempt })],
    [prefix, "DELETE", json({ binding_revision: revision })],
    [prefix, "DELETE", json({ binding_revision: attempt, attempt_id: attempt })],
    [prefix, "DELETE", undefined],
    [prefix, "PUT", json({ binding_revision: attempt })],
    [`${prefix}/poll/`, "POST", json({ attempt_id: attempt })],
    [`${prefix}/poll?x=1`, "POST", json({ attempt_id: attempt })],
    [`/api/v3/providers/../quota-auth`, "GET", undefined],
    [`/api/v3/providers/od%2f/quota-auth`, "GET", undefined],
    [`/api/v3/providers/OD/quota-auth`, "GET", undefined],
    [`${prefix}/unknown`, "POST", json({ attempt_id: attempt })],
    [`${prefix}/poll`, "POST", json({ attempt_id: attempt }) + " ".repeat(4096)],
  ])("rejects invalid route/body %s %s %s before IPC", async (path, method, body) => {
    const h = setup(), request = h.request(path, method, body);
    expect(h.opens).toEqual([]);
    await expect(request).rejects.toThrow(/^(invalid_request|too_large)$/);
  });
  it("accepts exactly 4096 body bytes and refuses 4097 for every write", async () => {
    const pad = (value: string, size: number) => value + " ".repeat(size - new TextEncoder().encode(value).length);
    for (const [path, method] of [[`${prefix}/start`, "POST"], [`${prefix}/poll`, "POST"], [`${prefix}/confirm`, "POST"], [`${prefix}/cancel`, "POST"], [prefix, "DELETE"]] as const) {
      const payload = path.endsWith("/start") || path.endsWith("/confirm")
        ? json(path.endsWith("/start") ? { config_revision: revision } : { attempt_id: attempt, config_revision: revision })
        : json(path === prefix ? { binding_revision: attempt } : { attempt_id: attempt });
      const exact = setup(), p = exact.request(path, method, pad(payload, 4096));
      expect(exact.opens).toHaveLength(1);
      exact.send({ kind: "head", status: 200 }); exact.send({ kind: "end" }); exact.resolve(); await p;
      const over = setup();
      await expect(over.request(path, method, pad(payload, 4097))).rejects.toThrow(/^too_large$/);
      expect(over.opens).toEqual([]);
    }
  });
  it("exposes the new opener rejection codes instead of collapsing them to io", async () => {
    for (const code of ["open_rejected", "open_unavailable"]) {
      const h = setup(), p = h.request(`${prefix}/poll`, "POST", json({ attempt_id: attempt }));
      h.send({ kind: "error", code });
      await expect(p).rejects.toThrow(code);
      expect(h.transport.lastError.value).toBe(code);
      h.resolve();
    }
  });
  it("forwards the response untouched and never injects a URL or token", async () => {
    const h = setup(), p = h.request(`${prefix}/poll`, "POST", json({ attempt_id: attempt }));
    expect(JSON.stringify(h.opens[0])).not.toContain("open-design.ai");
    expect(JSON.stringify(h.opens[0])).not.toContain("DO_NOT_FORWARD");
    h.send({ kind: "head", status: 200 }); h.send({ kind: "end" }); h.resolve();
    expect((await p).status).toBe(200);
  });
});

describe("process status fetch boundary", () => {
  const path = "/api/v3/status/processes";
  const status = { core: { running: true, rss_bytes: 268435456 }, privacy: { running: false, rss_bytes: null } };
  it("maps the exact GET to the native route and feeds the production decoder", async () => {
    const h = setup();
    const outcome = readProcessStatus({ baseUrl: CONTROL_URL, token: "rust-owned", signal: new AbortController().signal, fetch: h.transport.fetch })
      .then(value => ({ value }), error => ({ error }));
    expect(h.opens).toEqual([{ route: { kind: "process_status" }, channel: {} }]);
    expect(JSON.stringify(h.opens[0])).not.toContain("rust-owned");
    h.send({ kind: "head", status: 200 });
    h.send(chunk(Array.from(new TextEncoder().encode(JSON.stringify(status)))));
    h.send({ kind: "end" }); h.resolve();
    await expect(outcome).resolves.toEqual({ value: status });
  });
  it.each([
    [`${path}?x=1`, "GET", undefined],
    [`${path}/`, "GET", undefined],
    [path, "POST", undefined],
    [path, "DELETE", undefined],
    [path, "GET", "{}"],
    [path, "GET", ""],
  ])("rejects process status %s %s %s before IPC", async (p, method, body) => {
    const h = setup();
    await expect(h.request(p, method, body)).rejects.toThrow(/^invalid_request$/);
    expect(h.opens).toEqual([]);
  });
});
