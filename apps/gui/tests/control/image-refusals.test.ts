// @vitest-environment jsdom
import { expect, it } from "vitest";
import { decodeRuntimeImageRefusals, readRuntimeImageRefusals, RUNTIME_IMAGE_REFUSALS_PATH } from "../../src/control/image-refusals-client";

const row = { provider: "go", model: "large", upstream_model: "vendor/large", first_refused_at: "2026-11-24T10:00:00.123Z" };
const report = { refusals: [row] };

it("decodes the bounded runtime refusal projection with no extra text", () => {
  expect(decodeRuntimeImageRefusals(report)).toEqual(report);
  for (const bad of [
    { ...report, secret: "SECRET" },
    { refusals: [{ ...row, provider: "Bad Provider" }] },
    { refusals: [{ ...row, model: "../model" }] },
    { refusals: [{ ...row, upstream_model: "" }] },
    { refusals: [{ ...row, first_refused_at: "not-a-time" }] },
    { refusals: [{ ...row, upstream_model: "x\u0000y" }] },
    { refusals: [row, row] },
    { refusals: Array(1025).fill(row) },
  ]) {
    expect(() => decodeRuntimeImageRefusals(bad)).toThrow("image_refusals_invalid");
  }
});

it("reads through the authenticated control fetch and refuses non-success without echoing a body", async () => {
  const seen: string[] = [];
  const options = {
    baseUrl: "tauri-control://core",
    token: "rust-owned",
    signal: new AbortController().signal,
    fetch: async (url: string, init: { method: string; headers: Record<string, string> }) => {
      seen.push(`${init.method} ${url} ${init.headers.authorization}`);
      return new Response(JSON.stringify(report), { status: 200, headers: { "Content-Type": "application/json" } });
    },
  };
  expect(await readRuntimeImageRefusals(options)).toEqual(report);
  expect(seen).toEqual([`GET tauri-control://core${RUNTIME_IMAGE_REFUSALS_PATH} Bearer rust-owned`]);

  await expect(readRuntimeImageRefusals({
    ...options,
    fetch: async () => new Response(JSON.stringify({ error: "SECRET" }), { status: 404 }),
  })).rejects.toMatchObject({ status: 404 });
});
