import { expect, it, vi } from "vitest";
import { decodeProcessStatus, formatMemory, readProcessStatus } from "../src/control/process-client";
import type { FetchLike } from "../src/control/api/client";

const valid = {
  core: { running: true, rss_bytes: 268435456 },
  privacy: { running: true, rss_bytes: 1073741824 },
};

it("decodes only the exact process status fields and preserves explicit unknown", () => {
  expect(decodeProcessStatus(valid)).toEqual(valid);
  expect(decodeProcessStatus({ core: { running: true, rss_bytes: null }, privacy: { running: false, rss_bytes: null } })).toEqual({
    core: { running: true, rss_bytes: null },
    privacy: { running: false, rss_bytes: null },
  });
  for (const raw of [
    { ...valid, extra: true },
    { core: { ...valid.core, extra: true }, privacy: valid.privacy },
    { core: { running: "yes", rss_bytes: 1 }, privacy: valid.privacy },
    { core: { running: true, rss_bytes: 0 }, privacy: valid.privacy },
    { core: { running: true, rss_bytes: -1 }, privacy: valid.privacy },
    { core: { running: true }, privacy: valid.privacy },
    { core: valid.core },
  ]) {
    expect(() => decodeProcessStatus(raw)).toThrow();
  }
});

it("formats current RSS as human-readable MB or GB and never fabricates zero", () => {
  expect(formatMemory(96 * 1024 * 1024)).toBe("96 MB");
  expect(formatMemory(1024 * 1024 * 1024)).toBe("1.0 GB");
  expect(formatMemory(1536 * 1024 * 1024)).toBe("1.5 GB");
  expect(formatMemory(512 * 1024)).toBe("<1 MB");
  for (const value of [null, 0, -1, Number.NaN, Number.POSITIVE_INFINITY]) expect(formatMemory(value)).toBe("—");
});

it("reads the exact bounded control path and rejects an oversized body", async () => {
  const calls: { url: string; init: Parameters<FetchLike>[1] }[] = [];
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, init });
    return new Response(JSON.stringify(valid));
  };
  const signal = new AbortController().signal;
  await expect(readProcessStatus({ baseUrl: "http://fake", token: "rust-owned", signal, fetch })).resolves.toEqual(valid);
  expect(calls).toHaveLength(1);
  expect(calls[0]!.url).toBe("http://fake/api/v3/status/processes");
  expect(calls[0]!.init.method).toBe("GET");
  expect(calls[0]!.init.headers.authorization).toBe("Bearer rust-owned");

  const tooLarge = "{" + `"padding":"${"x".repeat(4096)}"` + "}";
  const oversized: FetchLike = async () => new Response(tooLarge);
  await expect(readProcessStatus({ baseUrl: "http://fake", token: "rust-owned", signal, fetch: oversized })).rejects.toThrow();
});

it("maps a missing process route to an ordinary HTTP failure without reading its body", async () => {
  let cancelled = 0;
  const fetch: FetchLike = vi.fn(async () => ({
    status: 404,
    ok: false,
    body: new ReadableStream<Uint8Array>({ cancel() { cancelled++; } }),
  }));
  const error = await readProcessStatus({ baseUrl: "http://fake", token: "rust-owned", signal: new AbortController().signal, fetch }).catch(value => value);
  expect(error).toBeInstanceOf(Error);
  expect((error as Error).message).toBe("http_404");
  expect(cancelled).toBe(1);
});
