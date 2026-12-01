import { describe, expect, it, vi } from "vitest";
import { getPrivacy, putPrivacy, previewPrivacy, privacyModelOperation, getMaskingSummary, listMaskingRecords, getMaskingRecord, getMaskingPayload, revealMaskingHit, clearMaskingRecords, readPrivacyJSON } from "../../src/control/privacy-client";
import type { FetchLike, FetchSnapshotOptions } from "../../src/control/api/client";
import { MAX_SNAPSHOT_BYTES, readSnapshotJSON } from "../../src/control/api/client";
import { document, installedReceipt, model, record, settings, summary } from "./privacy-fixtures";
const response = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status });
const options = (fetch: FetchLike, signal = new AbortController().signal): FetchSnapshotOptions => ({ fetch, signal, baseUrl: "tauri-control://core", token: "" });
const barrier = <T>() => { let resolve!: (v: T) => void; const promise = new Promise<T>(r => { resolve = r; }); return { promise, resolve }; };

const modelTarget = (operation: "download" | "cancel" | "remove", model_id: "astrlink-guard" | "privacy-filter-q8" = "astrlink-guard") => ({ operation, model_id, base_revision: "rev-1" });

describe("privacy client", () => {
  it("establishes terminal download receipt evidence from the actual already-installed producer shape, not status alone", async () => {
    const fetch = vi.fn(async () => response(installedReceipt(), 202));
    expect(await privacyModelOperation(options(fetch), modelTarget("download"))).toEqual({ completion: "terminal", ok: true, value: { operation_id: "", state: "installed" } });
    expect(fetch).toHaveBeenCalledTimes(1);
    for (const raw of [{ operation_id: "", state: "downloading" }, { ...installedReceipt(), original: "synthetic" }, {}, { operation_id: null, state: "installed" }, { ...installedReceipt(), state: "other" }]) {
      expect(await privacyModelOperation(options(async () => response(raw, 202)), modelTarget("download"))).toEqual({ completion: "unknown", ok: false, code: "privacy_result_unknown" });
    }
  });
  it("posts only the strict model action body and rejects an invalid target before fetch", async () => {
    const calls: { url: string; body: unknown }[] = [];
    const o = options(async (url, init) => { calls.push({ url, body: JSON.parse(init.body!) }); return response(model()); });
    expect(await privacyModelOperation(o, modelTarget("remove"))).toMatchObject({ completion: "terminal", ok: true });
    expect(calls).toMatchObject([{ url: "tauri-control://core/api/v3/privacy/model/remove", body: { model_id: "astrlink-guard", base_revision: "rev-1" } }]);
    const fetch = vi.fn(async () => response(model()));
    for (const action of [
      { ...modelTarget("remove"), model_id: "other" }, { ...modelTarget("remove"), base_revision: "" },
      { ...modelTarget("remove"), operation: "reinstall" }, { ...modelTarget("remove"), extra: true },
      { operation: "remove", model_id: "astrlink-guard" }, { model_id: "astrlink-guard", base_revision: "rev-1" },
    ]) await expect(privacyModelOperation(options(fetch), action as never)).rejects.toThrow(/^privacy_invalid_data$/);
    expect(fetch).not.toHaveBeenCalled();
  });
  it("treats a status for a different target as unknown, never terminal", async () => {
    const fetch = vi.fn(async () => response(model("privacy-filter-q8")));
    expect(await privacyModelOperation(options(fetch), modelTarget("remove"))).toEqual({ completion: "unknown", ok: false, code: "privacy_result_unknown" });
    expect(fetch).toHaveBeenCalledTimes(1);
  });
  it("rejects dot segments for every record client before fetch and preserves ordinary dotted IDs", async () => {
    const fetch = vi.fn(async () => response({})), o = options(fetch);
    for (const id of [".", "..", "r/other", "%2e"]) {
      await expect(getMaskingRecord(o, id)).rejects.toThrow(/^privacy_invalid_data$/);
      await expect(getMaskingPayload(o, id)).rejects.toThrow(/^privacy_invalid_data$/);
      await expect(revealMaskingHit(o, id, "h.1")).rejects.toThrow(/^privacy_invalid_data$/);
    }
    expect(fetch.mock.calls.length).toBe(0);
    const paths: string[] = [], replies = [record(), { body: "", snips: [] }, { value: "" }];
    const valid = options(async (url) => { paths.push(url); return response(replies.shift()); });
    await getMaskingRecord(valid, "r.1"); await getMaskingPayload(valid, "r.1"); await revealMaskingHit(valid, "r.1", "h.1");
    expect(paths).toEqual(["tauri-control://core/api/v3/privacy/masking/records/r.1", "tauri-control://core/api/v3/privacy/masking/records/r.1/payload", "tauri-control://core/api/v3/privacy/masking/records/r.1/reveal"]);
  });
  it("exports ten exact route clients without retry or hidden GET", async () => {
    const replies = [document("privacy_cleanup_pending"), { ...document("privacy_cleanup_pending"), revision: "new" }, { text: "", hits: [], simulation: false, truncated: false }, model(), summary(), { records: [], next_cursor: "", coverage: "partial", truncated: false }, record(), { body: "", snips: [] }, { value: "" }, summary()];
    const calls: string[] = []; const o = options(async (url, init) => { calls.push(init.method + " " + url); return response(replies.shift()); });
    await getPrivacy(o); expect(await putPrivacy(o, { base_revision: "r", settings: settings() })).toMatchObject({ revision: "new", warning_code: "privacy_cleanup_pending", available: true }); await previewPrivacy(o, { base_revision: "r", text: "" });
    expect((await privacyModelOperation(o, modelTarget("remove"))).completion).toBe("terminal");
    await getMaskingSummary(o, 30); await listMaskingRecords(o); await getMaskingRecord(o, "r1"); await getMaskingPayload(o, "r1"); await revealMaskingHit(o, "r1", "h1"); await clearMaskingRecords(o);
    expect(calls).toHaveLength(10); expect(calls[5]).toBe("GET tauri-control://core/api/v3/privacy/masking/records?limit=50");
  });
  it("carries engine settings on save and preview only with an explicit per-core wire ack", async () => {
    const calls: { url: string; init: Parameters<FetchLike>[1] }[] = [];
    const o = options(async (url, init) => {
      calls.push({ url, init });
      return response(url.endsWith("/preview") ? { text: "", hits: [], simulation: false, truncated: false } : document());
    });
    await putPrivacy(o, { base_revision: "rev-1", settings: settings(), privacy_wire: true });
    await previewPrivacy(o, { base_revision: "rev-1", text: "synthetic", settings: settings(), privacy_wire: true });
    await putPrivacy(o, { base_revision: "rev-1", settings: settings() });
    await previewPrivacy(o, { base_revision: "rev-1", text: "synthetic", settings: settings() });
    expect(JSON.parse(calls[0].init.body as string).settings).toMatchObject({ model_engine: "go", model_engine_threads: 2 });
    expect(JSON.parse(calls[1].init.body as string).settings).toMatchObject({ model_engine: "go", model_engine_threads: 2 });
    for (const call of calls) expect(JSON.parse(call.init.body as string)).not.toHaveProperty("privacy_wire");
    for (const call of calls.slice(2)) expect(JSON.parse(call.init.body as string).settings).not.toHaveProperty("model_engine");
    for (const call of calls.slice(2)) expect(JSON.parse(call.init.body as string).settings).not.toHaveProperty("model_engine_threads");
    const fetch = vi.fn(async () => response(document()));
    for (const privacy_wire of [null, "true", 1, {}]) {
      await expect(putPrivacy(options(fetch), { base_revision: "rev-1", settings: settings(), privacy_wire: privacy_wire as never })).rejects.toThrow(/^privacy_invalid_data$/);
      await expect(previewPrivacy(options(fetch), { base_revision: "rev-1", text: "", settings: settings(), privacy_wire: privacy_wire as never })).rejects.toThrow(/^privacy_invalid_data$/);
    }
    expect(fetch).not.toHaveBeenCalled();
  });
  it("carries model_cores only with the observed core-count opt-in and sends all explicitly on reset", async () => {
    const calls: { url: string; init: Parameters<FetchLike>[1] }[] = [];
    const o = options(async (url, init) => {
      calls.push({ url, init });
      return response(url.endsWith("/preview") ? { text: "", hits: [], simulation: false, truncated: false } : document());
    });
    await putPrivacy(o, { base_revision: "rev-1", settings: { ...settings(), model_cores: "efficiency" }, privacy_cores: true });
    await previewPrivacy(o, { base_revision: "rev-1", text: "synthetic", settings: { ...settings(), model_cores: "efficiency" }, privacy_cores: true });
    await putPrivacy(o, { base_revision: "rev-1", settings: { ...settings(), model_cores: "all" }, privacy_cores: true });
    await previewPrivacy(o, { base_revision: "rev-1", text: "synthetic", settings: { ...settings(), model_cores: "all" }, privacy_cores: true });
    await putPrivacy(o, { base_revision: "rev-1", settings: { ...settings(), model_cores: "efficiency" }, privacy_wire: true });
    await putPrivacy(o, { base_revision: "rev-1", settings: { ...settings(), model_cores: "efficiency" }, privacy_wire: true, privacy_cores: true });
    expect(calls.slice(0, 4).map(call => JSON.parse(call.init.body as string).settings.model_cores)).toEqual(["efficiency", "efficiency", "all", "all"]);
    for (const call of calls.slice(0, 4)) expect(JSON.parse(call.init.body as string)).not.toHaveProperty("privacy_cores");
    expect(JSON.parse(calls[4].init.body as string).settings).toMatchObject({ model_engine: "go", model_engine_threads: 2 });
    expect(JSON.parse(calls[4].init.body as string).settings).not.toHaveProperty("model_cores");
    expect(JSON.parse(calls[5].init.body as string).settings).toMatchObject({ model_engine: "go", model_engine_threads: 2, model_cores: "efficiency" });
    const fetch = vi.fn(async () => response(document()));
    for (const privacy_cores of [null, "true", 1, {}]) {
      await expect(putPrivacy(options(fetch), { base_revision: "rev-1", settings: settings(), privacy_cores: privacy_cores as never })).rejects.toThrow(/^privacy_invalid_data$/);
      await expect(previewPrivacy(options(fetch), { base_revision: "rev-1", text: "", settings: settings(), privacy_cores: privacy_cores as never })).rejects.toThrow(/^privacy_invalid_data$/);
    }
    expect(fetch).not.toHaveBeenCalled();
  });
  it("keeps 404 unsupported, not a disabled successful document", async () => {
    await expect(getPrivacy(options(async () => response({ error: { code: "not_found" } }, 404)))).rejects.toThrow("privacy_unsupported");
  });
  it("checks UTF-8 bytes, decoded preview and list bounds before fetch", async () => {
    const fetch = vi.fn(async () => response(document())), o = options(fetch);
    await expect(previewPrivacy(o, { base_revision: "r", text: "é".repeat(8193) })).rejects.toThrow("privacy_invalid_data");
    await expect(listMaskingRecords(o, { limit: 201 })).rejects.toThrow();
    await expect(getMaskingPayload(o, "../r")).rejects.toThrow();
    expect(fetch).not.toHaveBeenCalled();
    expect(MAX_SNAPSHOT_BYTES).toBe(512 * 1024);
    await expect(readSnapshotJSON(response({ value: "x".repeat(512 * 1024) }))).rejects.toThrow();
    await expect(getMaskingPayload(options(async () => response({ body: "x".repeat(600 * 1024), snips: [] })), "r")).resolves.toHaveProperty("snips");
    await expect(getPrivacy(options(async () => new Response(new Uint8Array([0xff]))))).rejects.toThrow(/^privacy_invalid_data$/);
    await expect(getPrivacy(options(async () => response({ ...document(), padding: "x".repeat(264192) })))).rejects.toThrow(/^privacy_invalid_data$/);
  });
  it("privacy late response after identity switch drops original and warning even if fetch ignores signal", async () => {
    for (const invoke of [(o: FetchSnapshotOptions) => getPrivacy(o), (o: FetchSnapshotOptions) => revealMaskingHit(o, "r", "h")]) {
      const b = barrier<Response>(), aborter = new AbortController();
      const pending = invoke(options(() => b.promise, aborter.signal)); const rejected = expect(pending).rejects.toMatchObject({ name: "AbortError" });
      aborter.abort(); b.resolve(response(document("privacy_cleanup_pending"))); await rejected;
    }
  });
  it("bounded timeout includes time to first byte and ignores late fetch", async () => {
    vi.useFakeTimers();
    try { const b = barrier<Response>(); const p = getPrivacy(options(() => b.promise)); const rejected = expect(p).rejects.toThrow("privacy_timeout"); await vi.advanceTimersByTimeAsync(30000); await rejected; b.resolve(response(document())); }
    finally { vi.useRealTimers(); }
  });
  it("response reads share the request deadline rather than waiting indefinitely", async () => {
    vi.useFakeTimers();
    try {
      let canceled = false;
      const stream = new ReadableStream<Uint8Array>({ cancel() { canceled = true; } });
      const p = getPrivacy(options(async () => new Response(stream))), rejected = expect(p).rejects.toThrow(/^privacy_timeout$/);
      await vi.advanceTimersByTimeAsync(30000); await rejected; expect(canceled).toBe(true);
    } finally { vi.useRealTimers(); }
  });
  it("applies exact independent byte bounds, duplicate/depth checks, and fatal split UTF-8", async () => {
    for (const limit of [256 * 1024, 264192, 1024 * 1024, 8 * 1024 * 1024]) {
      const signal = new AbortController().signal;
      await expect(readPrivacyJSON(new Response('"' + "x".repeat(limit - 2) + '"'), signal, limit)).resolves.toHaveLength(limit - 2);
      await expect(readPrivacyJSON(new Response('"' + "x".repeat(limit - 1) + '"'), signal, limit)).rejects.toThrow(/^privacy_invalid_data$/);
    }
    const stream = new ReadableStream<Uint8Array>({ start(c) { c.enqueue(new Uint8Array([34, 0xc3])); c.enqueue(new Uint8Array([0xa9, 34])); c.close(); } });
    await expect(readPrivacyJSON(new Response(stream), new AbortController().signal, 4)).resolves.toBe("é");
    for (const raw of ['{"value":"","value":""}', '['.repeat(65) + '0' + ']'.repeat(65)]) await expect(revealMaskingHit(options(async () => new Response(raw)), "r", "h")).rejects.toThrow(/^privacy_invalid_data$/);
  });
  it("accepts privacy GET and PUT documents at the exact response cap and rejects one byte more", async () => {
    const encoded = JSON.stringify(document()), size = new TextEncoder().encode(encoded).byteLength;
    const atLimit = encoded + " ".repeat(264192 - size), overLimit = encoded + " ".repeat(264193 - size);
    for (const invoke of [
      (o: FetchSnapshotOptions) => getPrivacy(o),
      (o: FetchSnapshotOptions) => putPrivacy(o, { base_revision: "rev-1", settings: settings() }),
    ]) {
      await expect(invoke(options(async () => new Response(atLimit)))).resolves.toMatchObject({ revision: "rev-1" });
      await expect(invoke(options(async () => new Response(overLimit)))).rejects.toThrow(/^privacy_invalid_data$/);
    }
  });
  it("keeps a locked or failed response-reader error fixed and safe", async () => {
    const r = response(document()), reader = r.body!.getReader();
    await expect(getPrivacy(options(async () => r))).rejects.toThrow(/^privacy_invalid_data$/);
    reader.releaseLock(); await r.body!.cancel();
  });
  it("cancels pending reads and drops fully buffered late payload on identity change", async () => {
    const aborter = new AbortController(), reading = barrier<void>(); let controller!: ReadableStreamDefaultController<Uint8Array>;
    const stream = new ReadableStream<Uint8Array>({ start(c) { controller = c; }, pull() { reading.resolve(); } }, { highWaterMark: 0 });
    const p = getMaskingPayload(options(async () => new Response(stream), aborter.signal), "r"); const rejected = expect(p).rejects.toMatchObject({ name: "AbortError" });
    await reading.promise; aborter.abort(); await rejected;
    expect(() => controller.enqueue(new Uint8Array([1]))).toThrow();
  });
  it("preview keeps its 125s deadline and small routes keep 30s, with no POST resend", async () => {
    vi.useFakeTimers();
    try {
      const fetch = vi.fn(() => new Promise<Response>(() => {})); const p = previewPrivacy(options(fetch), { base_revision: "r", text: "" });
      let settled = false; const rejected = expect(p.finally(() => { settled = true; })).rejects.toThrow("privacy_timeout");
      await vi.advanceTimersByTimeAsync(30000); expect(settled).toBe(false); await vi.advanceTimersByTimeAsync(95000); await rejected; expect(fetch).toHaveBeenCalledTimes(1);
    } finally { vi.useRealTimers(); }
  });
  it("remove timeout before C remains unknown after early successful GET and later warning commit", async () => {
    vi.useFakeTimers();
    try {
      const beforeC = barrier<void>(), signals: AbortSignal[] = []; let committed = false, posts = 0, gets = 0;
      const fetch: FetchLike = async (_url, init) => {
        signals.push(init.signal);
        if (init.method === "POST") { posts++; await beforeC.promise; committed = true; return response(model()); }
        gets++; return response({ ...document(committed ? "privacy_cleanup_pending" : ""), revision: committed ? "new" : "old" });
      };
      const p = privacyModelOperation(options(fetch), modelTarget("remove")); await vi.advanceTimersByTimeAsync(30000);
      const outcome = await p; expect(outcome.completion).toBe("unknown");
      const early = await getPrivacy(options(fetch)); expect(early.revision).toBe("old"); expect(early.warning_code).toBe("");
      expect(signals[0]).not.toBe(signals[1]); expect(signals[0]!.aborted).toBe(true);
      beforeC.resolve(); await Promise.resolve(); await Promise.resolve(); expect(committed).toBe(true);
      expect(outcome.completion).toBe("unknown"); expect(posts).toBe(1); expect(gets).toBe(1);
      expect((await getPrivacy(options(fetch))).warning_code).toBe("privacy_cleanup_pending"); expect(outcome.completion).toBe("unknown");
    } finally { vi.useRealTimers(); }
  });
  it("only fully validated safe operation errors establish terminal evidence; caller owns fresh GET", async () => {
    const fetch = vi.fn(async () => response({ error: { code: "privacy_model_install_failed" } }, 503));
    const outcome = await privacyModelOperation(options(fetch), modelTarget("remove")); expect(outcome).toMatchObject({ completion: "terminal", ok: false, code: "privacy_model_install_failed" }); expect(fetch).toHaveBeenCalledTimes(1);
    const fresh = await getPrivacy(options(async () => response({ ...document("privacy_cleanup_pending"), revision: "new" })));
    expect(fresh.settings.model_enabled).toBe(false); expect(fresh.revision).toBe("new"); expect(outcome.completion).toBe("terminal");
    await expect(getPrivacy(options(async () => { throw new Error("untrusted"); }))).rejects.toThrow(/^privacy_transport_failed$/);
    for (const raw of [{ error: { code: "untrusted" } }, { error: { code: "privacy_model_install_failed", message: "x" } }]) {
      expect((await privacyModelOperation(options(async () => response(raw, 503)), modelTarget("remove"))).completion).toBe("unknown");
    }
    expect((await privacyModelOperation(options(async () => new Response("bad", { status: 503 })), modelTarget("remove"))).completion).toBe("unknown");
  });
  it("a definitive error retains completion evidence even when caller GET fails or identity switches", async () => {
    const result = await privacyModelOperation(options(async () => response({ error: { code: "privacy_configuration_unavailable" } }, 503)), modelTarget("remove"));
    expect(result.completion).toBe("terminal");
    const b = barrier<Response>(), aborter = new AbortController(); const next = getPrivacy(options(() => b.promise, aborter.signal));
    const rejected = expect(next).rejects.toMatchObject({ name: "AbortError" }); aborter.abort(); b.resolve(response(document("privacy_cleanup_pending"))); await rejected;
    expect(result.completion).toBe("terminal");
    const failed = await privacyModelOperation(options(async () => ({ status: 200, ok: true, body: new ReadableStream({ start(c) { c.error(new Error("private")); } }) })), modelTarget("remove"));
    expect(failed.completion).toBe("unknown");
  });
});
