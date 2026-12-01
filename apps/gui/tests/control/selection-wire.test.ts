import { describe, expect, it } from "vitest";
import { AuthError, HttpError, decodeSelectionReceipt, postSelection } from "../../src/control/api/client";
import { DecodeError, decodeCondition } from "../../src/control/api/decode";

describe("selection control wire", () => {
  it("keeps the receipt to provider generation plus validated warnings", () => {
    const raw = { endpoint: "build", previous: "a", current: "a", changed: false,
      generation: "7", selected_at: "2026-10-26T01:00:00Z", finishing_sessions: {}, warnings: ["accounts_directory_sync_failed"] };
    expect(decodeSelectionReceipt(raw, "build", "a")).toEqual({ endpoint: "build", current: "a", generation: "7", warnings: ["accounts_directory_sync_failed"] });
    expect(decodeSelectionReceipt({ ...raw, warnings: undefined }, "build", "a")).toEqual({ endpoint: "build", current: "a", generation: "7" });
  });

  it("exposes the same strict condition decoder for local template storage", () => {
    const when = { all: [{ weekday: [1, 2, 3, 4, 5] }, { any: [{ time: { start: "09:00", end: "12:00" } }, { date: { op: "in" as const, values: ["2026-10-01"] } }] }] };
    expect(decodeCondition(when)).toEqual(when);
    expect(() => decodeCondition({ all: [] })).toThrow(DecodeError);
    expect(() => decodeCondition({ time: { start: "09:00", end: "09:00" } })).toThrow(DecodeError);
    expect(() => decodeCondition({ weekday: [1, 1] })).toThrow(DecodeError);
    expect(() => decodeCondition({ date: { op: "not_in", values: Array.from({ length: 513 }, (_, i) => `2026-01-${String(i % 28 + 1).padStart(2, "0")}`) } })).toThrow(DecodeError);
  });

  it("keeps ordinary HTTP errors distinct without reading a partial-success body", async () => {
    const options = (body: string, status = 503, signal = new AbortController().signal) => ({ baseUrl: "tauri-control://core", token: "synthetic", signal,
      fetch: async () => new Response(body, { status, headers: { "content-type": "application/json" } }) });
    const ordinary = await postSelection(options(JSON.stringify({ error: { code: "store_unavailable", message: "selection persistence is unavailable" } })), "build", "b").catch(e => e);
    expect(ordinary).toBeInstanceOf(HttpError);
    expect(ordinary.status).toBe(503);
    expect(await postSelection(options('{"error":{}}', 401), "build", "b").catch(e => e)).toBeInstanceOf(AuthError);
    expect(await postSelection(options("not json", 503), "build", "b").catch(e => e)).toBeInstanceOf(HttpError);
    const invalidUTF8 = await postSelection({ baseUrl: "tauri-control://core", token: "synthetic", signal: new AbortController().signal,
      fetch: async () => new Response(new Uint8Array([0xff]), { status: 503, headers: { "content-type": "application/json" } }) }, "build", "b").catch(e => e);
    expect(invalidUTF8).toBeInstanceOf(HttpError);
    const aborter = new AbortController(); aborter.abort();
    expect(await postSelection(options("{}", 503, aborter.signal), "build", "b").catch(e => e)).toMatchObject({ name: "AbortError" });
  });
});
