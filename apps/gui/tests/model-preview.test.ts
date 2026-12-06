// @vitest-environment jsdom
import { expect, it } from "vitest";
import { decodePreviewPage, previewModels, type PreviewInput } from "../src/control/model-catalog-client";
import type { FetchSnapshotOptions } from "../src/control/api/client";

const wireItem = (over: Record<string, unknown> = {}) => ({
  upstream_id: "vendor/new", suggested_id: "new", importable: true, conflict: false, ambiguous: false, name: null,
  context_limit: 200000, output_limit: 20000,
  declared_capabilities: { tools: true, vision: null, reasoning: false },
  source_metadata: {},
  list_price: { currency: "USD", per_tokens: 1000000, input: "0", output: "0", cache_read: null, cache_write: null },
  ...over,
});
const receipt = (over: Record<string, unknown> = {}) => ({ status: "loaded", items: [wireItem()], total: 1, truncated: false, ...over });
function options(body: unknown, status = 200): { options: FetchSnapshotOptions; calls: { url: string; init: any }[] } {
  const calls: { url: string; init: any }[] = [];
  return {
    calls,
    options: {
      baseUrl: "tauri-control://core", token: "rust-owned", signal: new AbortController().signal,
      fetch: async (url, init) => { calls.push({ url, init }); return new Response(typeof body === "string" ? body : JSON.stringify(body), { status }); },
    },
  };
}
const input = (over: Partial<PreviewInput> = {}): PreviewInput => ({ protocol: "openai-chat", preset: null, base_url: "https://provider.invalid/v1", credential: { type: "api", key: "SYNTHETIC_KEY" }, ...over });

it("posts the closed preview body and decodes free prices and declared capabilities", async () => {
  const x = options(receipt());
  const page = await previewModels(x.options, input());
  expect(x.calls).toHaveLength(1);
  expect(x.calls[0]!.url).toBe("tauri-control://core/api/v3/models/preview");
  expect(x.calls[0]!.init.method).toBe("POST");
  expect(JSON.parse(x.calls[0]!.init.body)).toEqual({
    protocol: "openai-chat", preset: null, base_url: "https://provider.invalid/v1", credential: { type: "api", key: "SYNTHETIC_KEY" },
  });
  expect(page.status).toBe("loaded");
  expect(page.items[0]).toMatchObject({ upstream_id: "vendor/new", declared_capabilities: { tools: true, vision: null, reasoning: false }, list_price: { input: "0", output: "0" } });
});

it("omits base_url for a preset and accepts opencode/env credentials", async () => {
  const preset = options(receipt());
  await previewModels(preset.options, input({ preset: "openrouter", base_url: undefined, credential: { type: "opencode", ref: "saved-ref" } }));
  expect(JSON.parse(preset.calls[0]!.init.body)).toEqual({ protocol: "openai-chat", preset: "openrouter", credential: { type: "opencode", ref: "saved-ref" } });
  const env = options(receipt());
  await previewModels(env.options, input({ credential: { type: "env", env: "PROVIDER_KEY" } }));
  expect(JSON.parse(env.calls[0]!.init.body).credential).toEqual({ type: "env", env: "PROVIDER_KEY" });
});

it("rejects unsupported or malformed preview targets before any request", async () => {
  const cases: PreviewInput[] = [
    input({ protocol: "system-one" }),
    input({ protocol: "openai-decisions" }),
    input({ protocol: "gemini-decisions" }),
    input({ protocol: "openrouter-decisions" }),
    input({ preset: "openrouter", base_url: "https://provider.invalid/v1" }),
    input({ preset: "openrouter", protocol: "gemini", base_url: undefined }),
    input({ base_url: "" }),
    input({ base_url: "http://remote.invalid/v1" }),
    input({ preset: null, base_url: "https://provider.invalid/v1", credential: { type: "api", key: "" } }),
    input({ preset: null, base_url: "https://provider.invalid/v1", credential: { type: "opencode", ref: "{bad}" } }),
  ];
  for (const value of cases) {
    const x = options(receipt());
    await expect(previewModels(x.options, value)).rejects.toThrow();
    expect(x.calls).toHaveLength(0);
  }
});

it("bounds the request body and the returned item count", async () => {
  const x = options(receipt());
  await expect(previewModels(x.options, input({ credential: { type: "api", key: "k".repeat(17 * 1024) } }))).rejects.toThrow("invalid_request");
  expect(x.calls).toHaveLength(0);
  const many = options(receipt({ items: Array.from({ length: 1001 }, (_, index) => wireItem({ upstream_id: `vendor/${index}`, suggested_id: `m${index}` })), total: 1001, truncated: true }));
  await expect(previewModels(many.options, input())).rejects.toThrow();
  const exact = options(receipt({ items: Array.from({ length: 1000 }, (_, index) => wireItem({ upstream_id: `vendor/${index}`, suggested_id: `m${index}` })), total: 1001, truncated: true }));
  await expect(previewModels(exact.options, input())).resolves.toMatchObject({ total: 1001, truncated: true });
});

it("keeps the bounded code and detail on an actual credential_unavailable envelope", async () => {
  const x = options({ error: { code: "credential_unavailable", message: "provider p: credential is unavailable" } }, 503);
  const failure = previewModels(x.options, input()).catch(error => error);
  await expect(failure).resolves.toMatchObject({
    status: 503,
    code: "credential_unavailable",
    detail: "provider p: credential is unavailable",
  });
  expect(JSON.stringify(await failure)).not.toContain("SYNTHETIC_KEY");
});

it("decodes error.code and error.message independently within their bounds", async () => {
  const codeOnly = options({ error: { code: "credential_unavailable", message: "x".repeat(257) } }, 503);
  await expect(previewModels(codeOnly.options, input()).catch(error => error)).resolves.toMatchObject({
    code: "credential_unavailable",
    detail: undefined,
  });
  const detailOnly = options({ error: { code: "c".repeat(65), message: "safe reason" } }, 503);
  await expect(previewModels(detailOnly.options, input()).catch(error => error)).resolves.toMatchObject({
    code: undefined,
    detail: "safe reason",
  });
});

it("strictly decodes the preview receipt", () => {
  expect(decodePreviewPage(receipt()).items).toHaveLength(1);
  for (const over of [
    { status: "ready" }, { items: {} }, { total: -1 }, { total: 1.5 }, { truncated: "yes" },
    { items: Array.from({ length: 1001 }, () => wireItem()) },
  ]) expect(() => decodePreviewPage(receipt(over))).toThrow();
});
