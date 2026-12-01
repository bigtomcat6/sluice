import { describe, expect, it } from "vitest";
import { AuthError, HttpError, type FetchLike, type HttpResponse } from "../src/control/api/client";
import {
  cancelQuotaAuth,
  confirmQuotaAuth,
  decodeQuotaAuthState,
  getQuotaAuth,
  pollQuotaAuth,
  removeQuotaAuth,
  startQuotaAuth,
} from "../src/control/quota-auth-client";

const revision = "a".repeat(64), otherRevision = "b".repeat(64);
const attempt = "c".repeat(32), binding = "d".repeat(32);
const activation = "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234";
const options = (fetch: FetchLike) => ({ baseUrl: "tauri-control://core", token: "", fetch, signal: new AbortController().signal });

function state(over: Record<string, unknown> = {}) {
  return {
    provider: "od",
    config_revision: revision,
    status: "pending",
    binding_revision: "",
    account_label: "",
    workspace_label: "",
    attempt: {
      id: attempt,
      user_code: "ABCD-1234",
      activation_url: activation,
      expires_at: "2026-10-27T08:10:00Z",
      poll_after_seconds: 2,
      account_label: "",
      workspace_label: "",
    },
    error_code: "",
    warnings: [],
    ...over,
  };
}

const body = (value: unknown): HttpResponse => ({
  ok: true,
  status: 200,
  body: new ReadableStream({ start(controller) { controller.enqueue(new TextEncoder().encode(JSON.stringify(value))); controller.close(); } }),
});

const rawBody = (bytes: Uint8Array): HttpResponse => ({
  ok: true, status: 200,
  body: new ReadableStream({ start(controller) { controller.enqueue(bytes); controller.close(); } }),
});

interface Seen { url: string; method: string; body?: string; headers: Record<string, string> }
function recorder(response: HttpResponse = body(state())) {
  const seen: Seen[] = [];
  const fetch: FetchLike = async (url, init) => { seen.push({ url, method: init.method, body: init.body, headers: init.headers }); return response; };
  return { seen, fetch };
}

describe("quota auth transport", () => {
  it("derives only the six exact control paths, methods and bodies", async () => {
    const cases = [
      [(o: ReturnType<typeof options>) => getQuotaAuth(o, "od", revision), "GET", "/api/v3/providers/od/quota-auth", undefined],
      [(o: ReturnType<typeof options>) => startQuotaAuth(o, "od", revision), "POST", "/api/v3/providers/od/quota-auth/start", JSON.stringify({ config_revision: revision })],
      [(o: ReturnType<typeof options>) => pollQuotaAuth(o, "od", revision, attempt), "POST", "/api/v3/providers/od/quota-auth/poll", JSON.stringify({ attempt_id: attempt })],
      [(o: ReturnType<typeof options>) => confirmQuotaAuth(o, "od", revision, attempt), "POST", "/api/v3/providers/od/quota-auth/confirm", JSON.stringify({ attempt_id: attempt, config_revision: revision })],
      [(o: ReturnType<typeof options>) => cancelQuotaAuth(o, "od", revision, attempt), "POST", "/api/v3/providers/od/quota-auth/cancel", JSON.stringify({ attempt_id: attempt })],
      [(o: ReturnType<typeof options>) => removeQuotaAuth(o, "od", revision, binding), "DELETE", "/api/v3/providers/od/quota-auth", JSON.stringify({ binding_revision: binding })],
    ] as const;
    for (const [run, method, path, payload] of cases) {
      const r = recorder();
      await run(options(r.fetch));
      expect(r.seen).toHaveLength(1);
      expect(r.seen[0]).toMatchObject({ url: `tauri-control://core${path}`, method, headers: { accept: "application/json" } });
      expect(r.seen[0].body).toBe(payload);
      if (payload !== undefined) expect(r.seen[0].headers["content-type"]).toBe("application/json");
      else expect(r.seen[0].headers["content-type"]).toBeUndefined();
      expect(JSON.stringify(r.seen[0])).not.toContain("activation_url");
    }
  });

  it("rejects invalid selectors locally without any request", async () => {
    for (const provider of ["", "A", "../x", "a/b", "a?x", "a\nb", "a".repeat(65)]) {
      const r = recorder();
      await expect(getQuotaAuth(options(r.fetch), provider, revision)).rejects.toThrow(/^invalid_quota_auth$/);
      expect(r.seen).toEqual([]);
    }
    for (const bad of ["", "a".repeat(63), "A".repeat(64), revision + "\n"]) {
      const r = recorder();
      await expect(startQuotaAuth(options(r.fetch), "od", bad)).rejects.toThrow(/^invalid_quota_auth$/);
      expect(r.seen).toEqual([]);
    }
    for (const bad of ["", "a".repeat(31), "C".repeat(32), attempt + ",", activation]) {
      for (const run of [
        (r: ReturnType<typeof recorder>) => pollQuotaAuth(options(r.fetch), "od", revision, bad),
        (r: ReturnType<typeof recorder>) => confirmQuotaAuth(options(r.fetch), "od", revision, bad),
        (r: ReturnType<typeof recorder>) => cancelQuotaAuth(options(r.fetch), "od", revision, bad),
        (r: ReturnType<typeof recorder>) => removeQuotaAuth(options(r.fetch), "od", revision, bad),
      ]) {
        const r = recorder();
        await expect(run(r)).rejects.toThrow(/^invalid_quota_auth$/);
        expect(r.seen).toEqual([]);
      }
    }
  });

  it("retains only the public projection and drops unknown secret fields", async () => {
    const leaked = { ...state(), control_key: "SECRET", device_secret: "SECRET", attempt: { ...state().attempt, device_secret: "SECRET", control_key: "SECRET" }, extra: "SECRET" };
    const r = recorder(body(leaked));
    const decoded = await getQuotaAuth(options(r.fetch), "od", revision);
    expect(decoded).toEqual(state());
    expect(JSON.stringify(decoded)).not.toContain("SECRET");
    expect(Object.keys(decoded)).toEqual(["provider", "config_revision", "status", "binding_revision", "account_label", "workspace_label", "attempt", "error_code", "warnings"]);
    expect(Object.keys(decoded.attempt!)).toEqual(["id", "user_code", "activation_url", "expires_at", "poll_after_seconds", "account_label", "workspace_label"]);
  });

  it("accepts every safe status and a null attempt on a bound state", async () => {
    for (const status of ["none", "pending", "awaiting_binding", "bound", "expired", "error"]) {
      const r = recorder(body(state({ status, binding_revision: status === "bound" ? binding : "", attempt: null, account_label: "A***e", workspace_label: "Design team", error_code: status === "error" ? "auth_required" : "", warnings: ["quota_accounts_directory_sync_failed"] })));
      const decoded = await getQuotaAuth(options(r.fetch), "od", revision);
      expect(decoded.status).toBe(status);
      expect(decoded.warnings).toHaveLength(1);
    }
  });

  it("keeps the previous binding revision and labels during an unbound re-login", async () => {
    for (const status of ["pending", "awaiting_binding", "expired"]) {
      const raw = state({ status, binding_revision: binding, account_label: "A***e", workspace_label: "Design team", attempt: status === "expired" ? null : state().attempt, error_code: status === "expired" ? "authorization_expired" : "" });
      const r = recorder(body(raw));
      await expect(getQuotaAuth(options(r.fetch), "od", revision)).resolves.toMatchObject({ status, binding_revision: binding, account_label: "A***e" });
    }
  });

  it("rejects mismatched identity, malformed enums, URLs and bounds with one fixed local error", async () => {
    const rejected: unknown[] = [
      state({ provider: "other" }),
      state({ config_revision: otherRevision }),
      state({ status: "approved" }),
      state({ binding_revision: "e".repeat(31) }),
      state({ binding_revision: binding, status: "bound", attempt: state().attempt }),
      state({ attempt: { ...state().attempt, id: "e".repeat(31) } }),
      state({ attempt: { ...state().attempt, activation_url: activation.replace("https://", "http://") } }),
      state({ attempt: { ...state().attempt, activation_url: activation + "&extra=1" } }),
      state({ attempt: { ...state().attempt, activation_url: activation + "#fragment" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai.evil/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai/cloud/cli/%61ctivate?deviceId=dev-1&userCode=ABCD-1234" } }),
      // Original-spelling rejections: nothing may be repaired or normalized
      // before the authority/path/query are checked.
      state({ attempt: { ...state().attempt, activation_url: "https:open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https:///open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai/cloud/cli/x/../activate?deviceId=dev-1&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai/cloud/cli/./activate?deviceId=dev-1&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai/cloud/cli/activate?deviceId=dev%ZZ1&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai/cloud/cli/activate?deviceId=dev%2&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai/cloud/cli/activate?deviceId=dev%0A1&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai/cloud/cli/activate?deviceId=dev%7F1&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai/cloud/cli/activate?deviceId=" + "d".repeat(513) + "&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=" + "u".repeat(257) } }),
      state({ attempt: { ...state().attempt, activation_url: "https://open-design.ai:444/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, activation_url: "https://user@open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234" } }),
      state({ attempt: { ...state().attempt, poll_after_seconds: -1 } }),
      state({ attempt: { ...state().attempt, user_code: "" } }),
      state({ warnings: Array(65).fill("w") }),
      state({ warnings: ["w".repeat(1025)] }),
      state({ error_code: "SECRET RAW ERROR" }),
      state({ account_label: "line\nbreak" }),
    ];
    for (const raw of rejected) {
      const r = recorder(body(raw));
      await expect(getQuotaAuth(options(r.fetch), "od", revision)).rejects.toThrow(/^invalid_quota_auth$/);
    }
    for (const raw of [null, [], "text", 42]) {
      const r = recorder(body(raw));
      await expect(getQuotaAuth(options(r.fetch), "od", revision)).rejects.toThrow(/^invalid_quota_auth$/);
    }
    expect(() => decodeQuotaAuthState(state(), "od", revision)).not.toThrow();
    expect(() => decodeQuotaAuthState(state(), "od", otherRevision)).toThrow(/^invalid_quota_auth$/);
  });

  it("bounds streamed replies and rejects invalid UTF-8 or malformed JSON without prose", async () => {
    const oversized = rawBody(new TextEncoder().encode("x".repeat(64 * 1024 + 1)));
    await expect(getQuotaAuth(options(recorder(oversized).fetch), "od", revision)).rejects.toThrow(/^invalid_quota_auth$/);
    await expect(getQuotaAuth(options(recorder(rawBody(new Uint8Array([0x7b, 0xff, 0x7d]))).fetch), "od", revision)).rejects.toThrow(/^invalid_quota_auth$/);
    await expect(getQuotaAuth(options(recorder(rawBody(new TextEncoder().encode("{\"provider\":\"od\" SECRET"))).fetch), "od", revision)).rejects.toThrow(/^invalid_quota_auth$/);
    const duplicate = JSON.stringify(state()).replace('"status":"pending"', '"status":"pending","status":"bound"');
    await expect(getQuotaAuth(options(recorder(rawBody(new TextEncoder().encode(duplicate))).fetch), "od", revision)).rejects.toThrow(/^invalid_quota_auth$/);
    const exact = new TextEncoder().encode(JSON.stringify(state()));
    const padded = new Uint8Array(64 * 1024);
    padded.set(exact);
    padded.fill(0x20, exact.length);
    const r = recorder(rawBody(padded));
    await expect(getQuotaAuth(options(r.fetch), "od", revision)).resolves.toMatchObject({ provider: "od" });
  });

  it("keeps an official link with an explicit :443 and drops a repaired or escaped spelling", () => {
    for (const url of [
      "https://open-design.ai:443/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234",
      "HTTPS://OPEN-DESIGN.ai:443/cloud/cli/activate?userCode=ABCD-1234&deviceId=dev-1",
      // Decoded bounds, not escaped spelling: 512 decoded bytes is the limit.
      `https://open-design.ai/cloud/cli/activate?deviceId=${"d".repeat(512)}&userCode=ABCD-1234`,
      "https://open-design.ai/cloud/cli/activate?deviceId=dev%201%2F%2B&userCode=AB+CD",
    ]) {
      const raw = state({ attempt: { ...state().attempt, activation_url: url } });
      expect(decodeQuotaAuthState(raw, "od", revision).attempt?.activation_url).toBe(url);
    }
  });

  it("bounds the decoded query, rejects a bare pair and a repaired spelling", () => {
    for (const url of [
      `https://open-design.ai/cloud/cli/activate?deviceId=${"d".repeat(512)}%41&userCode=ABCD-1234`,
      `https://open-design.ai/cloud/cli/activate?deviceId=%41${"d".repeat(512)}&userCode=ABCD-1234`,
      "https://open-design.ai/cloud/cli/activate?deviceId&userCode=ABCD-1234",
      "https://open-design.ai/cloud/cli/activate?deviceId=&userCode=ABCD-1234",
    ]) {
      const raw = state({ attempt: { ...state().attempt, activation_url: url } });
      expect(() => decodeQuotaAuthState(raw, "od", revision)).toThrow(/^invalid_quota_auth$/);
    }
  });

  it("accepts a production-shaped Go projection and rejects a null warnings field", async () => {
    // Core marshals the struct field order and an empty, non-nil warnings slice.
    const production = `{"provider":"od","config_revision":"${revision}","status":"none","binding_revision":"","account_label":"","workspace_label":"","attempt":null,"error_code":"","warnings":[]}`;
    const bytes = new TextEncoder().encode(production);
    const r = recorder(rawBody(bytes));
    const decoded = await removeQuotaAuth(options(r.fetch), "od", revision, binding);
    expect(decoded).toEqual({ provider: "od", config_revision: revision, status: "none", binding_revision: "", account_label: "", workspace_label: "", attempt: null, error_code: "", warnings: [] });
    const nulled = recorder(rawBody(new TextEncoder().encode(production.replace('"warnings":[]', '"warnings":null'))));
    await expect(removeQuotaAuth(options(nulled.fetch), "od", revision, binding)).rejects.toThrow(/^invalid_quota_auth$/);
  });

  it("reuses AuthError and HttpError and never reflects response prose", async () => {
    const failing = (status: number): HttpResponse => ({ ok: false, status, body: new ReadableStream({ start(c) { c.enqueue(new TextEncoder().encode('{"error":{"code":"x","message":"SECRET"}}')); c.close(); } }) });
    for (const status of [401, 403]) {
      await expect(getQuotaAuth(options(recorder(failing(status)).fetch), "od", revision)).rejects.toBeInstanceOf(AuthError);
    }
    for (const status of [404, 409, 413, 500, 503]) {
      const error = await getQuotaAuth(options(recorder(failing(status)).fetch), "od", revision).catch((e: unknown) => e);
      expect(error).toBeInstanceOf(HttpError);
      expect((error as HttpError).status).toBe(status);
      expect(String((error as Error).message)).not.toContain("SECRET");
    }
  });
});
