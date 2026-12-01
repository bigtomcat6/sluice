import { describe, expect, it } from "vitest";
import { decodePrivacy, decodeMaskingRecord, decodePrivacySettings, decodePrivacyModel, decodePrivacyDownload, decodePrivacyPreview, decodeMaskingPage, decodeMaskingPayload, decodeMaskingReveal, decodeMaskingSummary, parsePrivacyJSON } from "../../src/control/privacy-decode";
import { coresDocument, document, installedReceipt, legacyDocument, model, record, settings, summary, withCoreMode, withGuardCores, withModel } from "./privacy-fixtures";

describe("privacy limits and strict decoding", () => {
  it("accepts the installed producer receipt without an operation, but keeps download receipts strict", () => {
    expect(decodePrivacyDownload(installedReceipt())).toEqual({ operation_id: "", state: "installed" });
    for (const state of ["installed", "downloading"]) expect(decodePrivacyDownload({ operation_id: "op.1", state })).toEqual({ operation_id: "op.1", state });
    for (const raw of [
      { operation_id: "", state: "downloading" }, { operation_id: "", state: "other" },
      { state: "installed" }, { operation_id: null, state: "installed" }, { operation_id: 1, state: "installed" },
      { operation_id: " ", state: "installed" }, { operation_id: "x".repeat(257), state: "installed" },
      { ...installedReceipt(), original: "synthetic" }, { ...installedReceipt(), state: null },
    ]) expect(() => decodePrivacyDownload(raw)).toThrow(/^privacy_invalid_data$/);
  });
  it("preserves available warning, empty warning and unavailable documents", () => {
    for (const warning of ["", "privacy_cleanup_pending"]) expect(decodePrivacy(document(warning)).warning_code).toBe(warning);
    expect(decodePrivacy({ ...document(), available: false, error_code: "privacy_configuration_unavailable" }).available).toBe(false);
  });
  it("requires privacy_version 2, both fixed model statuses, exact selected identity and a keyed status", () => {
    const legacy = { ...document(), privacy_version: 1 }; delete (legacy as Record<string, unknown>).models;
    expect(() => decodePrivacy(legacy)).toThrow(/^privacy_invalid_data$/);
    const doc = document(), partial = { ...doc, models: { "astrlink-guard": doc.models["astrlink-guard"] } };
    expect(() => decodePrivacy(partial)).toThrow(/^privacy_invalid_data$/);
    expect(() => decodePrivacy({ ...doc, models: { ...doc.models, other: doc.models["astrlink-guard"] } })).toThrow(/^privacy_invalid_data$/);
    expect(() => decodePrivacy({ ...doc, models: { ...doc.models, "privacy-filter-q8": { ...doc.models["privacy-filter-q8"], model_id: "astrlink-guard" } } })).toThrow(/^privacy_invalid_data$/);
    expect(() => decodePrivacy({ ...doc, model: { ...doc.model, model_id: "privacy-filter-q8" } })).toThrow(/^privacy_invalid_data$/);
    expect(() => decodePrivacy({ ...doc, settings: { ...doc.settings, model_id: "privacy-filter-q8" } })).toThrow(/^privacy_invalid_data$/);
    expect(decodePrivacy(document("", "privacy-filter-q8")).settings.model_id).toBe("privacy-filter-q8");
    for (const model_id of ["other", "", null]) expect(() => decodePrivacyModel({ ...model(), model_id })).toThrow(/^privacy_invalid_data$/);
    expect(() => decodePrivacyModel({ ...model(), model_id: "astrlink-guard" }, "privacy-filter-q8")).toThrow(/^privacy_invalid_data$/);
  });
  it.each([undefined, null, 1, "other"])("rejects invalid or absent warning by fixed code", warning_code => {
    const raw: Record<string, unknown> = { ...document(), warning_code }; if (warning_code === undefined) delete raw.warning_code;
    expect(() => decodePrivacy(raw)).toThrow(/^privacy_invalid_data$/);
  });
  it("checks all nested DTO fields, required types and nullable observations", () => {
    expect(decodeMaskingRecord(record()).masking_us).toBeNull();
    for (const raw of [{ ...record(), upstream_status: 99 }, { ...record(), time: "bad" }, { ...record(), model_artifact: {} }, { ...record(), values: [{ id: "1", kind: "SSN", by: "rule", action: "mask", placeholder: "X", length: 1, count: 1, original: "x" }] }]) expect(() => decodeMaskingRecord(raw)).toThrow(/^privacy_invalid_data$/);
    for (const raw of [{ ...model(), device: "other" }, { ...model(), done: -1 }, { ...model(), identity: {} }]) expect(() => decodePrivacyModel(raw)).toThrow(/^privacy_invalid_data$/);
    for (const raw of [{ ...settings(), categories: { other: true } }, { ...settings(), words: ["é".repeat(129)] }, { ...settings(), rules: [{ kind: "X", prefix: "ab" }] }, { ...settings(), rules: [{ kind: "X", prefix: "abc", regex: "x" }] }, { ...settings(), actions: { SSN: "other" } }, { ...settings(), secrets: null }]) expect(() => decodePrivacySettings(raw)).toThrow(/^privacy_invalid_data$/);
  });
  it("accepts actual journal gateway outcome codes and unavailable empty revision", () => {
    expect(decodeMaskingRecord({ ...record(), error_code: "upstream_timeout", policy_revision: "" }).error_code).toBe("upstream_timeout");
    expect(decodeMaskingRecord({ ...record(), error_code: "unknown" }).error_code).toBe("unknown");
    expect(decodePrivacy({ ...document(), available: false, revision: "", error_code: "privacy_configuration_unavailable" }).available).toBe(false);
  });
  it("decodes additive reuse facts only when present and keeps them strict", () => {
    const plain = decodeMaskingRecord(record());
    expect(plain.reused_texts).toBe(0);
    expect(plain.reused_model_artifact).toBeNull();
    const reused = { model_sha256: "a".repeat(64), helper_archive_sha256: "b".repeat(64), target: "darwin-arm64", detector_version: "filter-v1" };
    const decoded = decodeMaskingRecord({ ...record(), reused_texts: 3, reused_model_artifact: reused });
    expect(decoded.reused_texts).toBe(3);
    expect(decoded.reused_model_artifact).toEqual(reused);
    for (const raw of [
      { ...record(), reused_texts: -1 },
      { ...record(), reused_texts: 1.5 },
      { ...record(), reused_texts: "3" },
      { ...record(), reused_texts: null },
      { ...record(), reused_model_artifact: null },
      { ...record(), reused_model_artifact: {} },
      { ...record(), reusedModelArtifact: reused },
    ]) expect(() => decodeMaskingRecord(raw)).toThrow(/^privacy_invalid_data$/);
  });
  it("decodes the optional actual engine identity strictly", () => {
    const actual = { model_sha256: "a".repeat(64), helper_archive_sha256: "b".repeat(64), target: "darwin-arm64", detector_version: "guard-ort-v1", engine: "ort" };
    expect(decodeMaskingRecord(record()).actual_model_artifact).toBeNull();
    expect(decodeMaskingRecord({ ...record(), actual_model_artifact: actual }).actual_model_artifact).toEqual(actual);
    for (const value of [null, {}, { ...actual, engine: "other" }, { ...actual, model_sha256: "x" }]) expect(() => decodeMaskingRecord({ ...record(), actual_model_artifact: value })).toThrow(/^privacy_invalid_data$/);
  });
  it("rejects duplicate escaped keys, excessive depth and invalid scalars", () => {
    for (const text of ['{"a":1,"\\u0061":2}', '['.repeat(65) + '0' + ']'.repeat(65), '"\\ud800"', '1e999']) expect(() => parsePrivacyJSON(text)).toThrow(/^privacy_invalid_data$/);
  });
  it("uses actual settings collection constraints rather than inventing a 4096-entry limit", () => {
    expect(decodePrivacySettings({ ...settings(), unmasked_providers: ["x".repeat(257)] }).unmasked_providers).toHaveLength(1);
    const actions = Object.fromEntries(Array.from({ length: 4097 }, (_, i) => [`K${i}`, "mask"]));
    expect(Object.keys(decodePrivacySettings({ ...settings(), actions }).actions)).toHaveLength(4097);
  });
  it("defaults and validates the optional model engine preference", () => {
    const { model_engine, model_engine_threads, ...legacy } = settings();
    expect(model_engine).toBe("go");
    expect(model_engine_threads).toBe(2);
    expect(decodePrivacySettings(legacy).model_engine).toBe("go");
    expect(decodePrivacySettings(legacy).model_engine_threads).toBe(2);
    expect(decodePrivacy({ ...document(), settings: legacy }).settings.model_engine).toBe("go");
    expect(decodePrivacySettings({ ...settings(), model_engine: "ort", model_engine_threads: 4 })).toMatchObject({ model_engine: "ort", model_engine_threads: 4 });
    expect(decodePrivacySettings({ ...settings(), model_engine_threads: 0 }).model_engine_threads).toBe(2);
    for (const raw of [
      { ...settings(), model_engine: "" },
      { ...settings(), model_engine: "GO" },
      { ...settings(), model_engine: "other" },
      { ...settings(), model_engine: null },
      { ...settings(), model_engine: 1 },
      { ...settings(), model_engine_threads: -1 },
      { ...settings(), model_engine_threads: 5 },
      { ...settings(), model_engine_threads: 1.5 },
      { ...settings(), model_engine_threads: "2" },
      { ...settings(), model_engine_threads: null },
    ]) expect(() => decodePrivacySettings(raw)).toThrow(/^privacy_invalid_data$/);
  });
  it("defaults model_cores to all, accepts efficiency, and rejects unknown spellings", () => {
    const { model_cores, ...legacy } = settings();
    expect(model_cores).toBe("all");
    expect(decodePrivacySettings(legacy).model_cores).toBe("all");
    expect(decodePrivacySettings({ ...settings(), model_cores: "all" }).model_cores).toBe("all");
    expect(decodePrivacySettings({ ...settings(), model_cores: "efficiency" }).model_cores).toBe("efficiency");
    for (const value of ["", "ALL", "Efficiency", "performance", null, 1, true]) {
      expect(() => decodePrivacySettings({ ...settings(), model_cores: value })).toThrow(/^privacy_invalid_data$/);
    }
  });
  it("derives the core-count capability only from the negotiated pair on every status", () => {
    expect(decodePrivacy(document()).cores_supported).toBe(false);
    expect(decodePrivacy(legacyDocument()).cores_supported).toBe(false);
    const decoded = decodePrivacy(coresDocument());
    expect(decoded.cores_supported).toBe(true);
    expect(decoded.models["astrlink-guard"].cores).toEqual({ cores: 8, efficiency_cores: 6 });
    expect(decoded.models["privacy-filter-q8"].cores).toEqual({ cores: 0, efficiency_cores: 0 });
    expect(decodePrivacy({ ...coresDocument(), settings: { ...coresDocument().settings, model_id: "privacy-filter-q8" }, model: coresDocument().models["privacy-filter-q8"] }).cores_supported).toBe(true);
    // Privacy Filter still must carry the pair, even though its counts are 0/0.
    const mixed = withModel(coresDocument(), "privacy-filter-q8", {});
    delete (mixed.models["privacy-filter-q8"] as Record<string, unknown>).cores;
    delete (mixed.models["privacy-filter-q8"] as Record<string, unknown>).efficiency_cores;
    expect(() => decodePrivacy(mixed)).toThrow(/^privacy_invalid_data$/);
  });
  it("requires the core counts as one non-negative integer pair", () => {
    const status = () => withGuardCores(document(), { cores: 8, efficiency_cores: 6 }).models["astrlink-guard"] as Record<string, unknown> & { cores?: unknown; efficiency_cores?: unknown };
    for (const raw of [
      { ...status(), cores: undefined },
      { ...status(), efficiency_cores: undefined },
      { ...status(), cores: -1, efficiency_cores: 0 },
      { ...status(), cores: 8, efficiency_cores: -1 },
      { ...status(), cores: 8.5, efficiency_cores: 6 },
      { ...status(), cores: "8", efficiency_cores: 6 },
      { ...status(), cores: null, efficiency_cores: 6 },
      { ...status(), cores: 8, efficiency_cores: 6, core_mode: "all" },
    ]) expect(() => decodePrivacyModel(raw)).toThrow(/^privacy_invalid_data$/);
    for (const raw of [model(), withGuardCores(document(), { cores: 8, efficiency_cores: 6 }).models["astrlink-guard"]]) decodePrivacyModel(raw);
  });
  it("accepts a hardware efficiency count above the current core limit", () => {
    const raw = withGuardCores(document(), { cores: 1, efficiency_cores: 6 }).models["astrlink-guard"];
    expect(decodePrivacyModel(raw).cores).toEqual({ cores: 1, efficiency_cores: 6 });
  });
  it("keeps an efficiency mode through decoding without inferring it from the counts", () => {
    const saved = decodePrivacy(coresDocument("", "astrlink-guard", "efficiency"));
    expect(saved.settings.model_cores).toBe("efficiency");
    expect(saved.models["astrlink-guard"].cores).toEqual({ cores: 8, efficiency_cores: 6 });
    expect(decodePrivacy(withCoreMode(coresDocument(), "all")).settings.model_cores).toBe("all");
  });
  it("decodes the versioned privacy ack exactly and binds it to each response", () => {
    expect(decodePrivacy(legacyDocument()).privacy_wire_version).toBe(0);
    expect(decodePrivacy(legacyDocument()).model_engine_ort_supported).toBe(false);
    expect(decodePrivacy(document()).privacy_wire_version).toBe(1);
    for (const value of [0, 2, -1, "1", true, null]) expect(() => decodePrivacy({ ...document(), privacy_wire_version: value })).toThrow(/^privacy_invalid_data$/);
  });
  it("reads the additive ORT capability only when Core sends it", () => {
    expect(decodePrivacy(document()).model_engine_ort_supported).toBe(false);
    expect(decodePrivacy({ ...document(), model_engine_ort_supported: true }).model_engine_ort_supported).toBe(true);
    for (const value of [null, "true", 1]) expect(() => decodePrivacy({ ...document(), model_engine_ort_supported: value })).toThrow(/^privacy_invalid_data$/);
  });
  it("defaults the optional media permission to false and keeps both explicit booleans strict", () => {
    const { allow_opaque_media, ...legacy } = settings();
    expect(allow_opaque_media).toBe(false);
    expect(decodePrivacySettings(legacy).allow_opaque_media).toBe(false);
    expect(decodePrivacy({ ...document(), settings: legacy }).settings.allow_opaque_media).toBe(false);
    expect(decodePrivacySettings({ ...settings(), allow_opaque_media: true }).allow_opaque_media).toBe(true);
    expect(decodePrivacySettings({ ...settings(), allow_opaque_media: false }).allow_opaque_media).toBe(false);
    for (const raw of [
      { ...settings(), allow_opaque_media: null },
      { ...settings(), allow_opaque_media: undefined },
      { ...settings(), allow_opaque_media: 1 },
      { ...settings(), allow_opaque_media: "true" },
      { ...settings(), allowOpaqueMedia: true },
    ]) expect(() => decodePrivacySettings(raw)).toThrow(/^privacy_invalid_data$/);
  });
  it("enforces journal's actual snippet limits", () => {
    expect(() => decodeMaskingPayload({ body: "", snips: [{ hit_id: "h", text: "x".repeat(513) }] })).toThrow(/^privacy_invalid_data$/);
    expect(() => decodeMaskingPayload({ body: "", snips: Array.from({ length: 65 }, (_, i) => ({ hit_id: String(i), text: "" })) })).toThrow(/^privacy_invalid_data$/);
  });
  it("decodes both the legacy v2 model status and a new Core's additive failure details", () => {
    // Old Core + new GUI: the additive opt-in fields are absent and default to
    // zero, so the whole privacy document still decodes.
    const legacyStatus = (id: "astrlink-guard" | "privacy-filter-q8") => {
      const status: Record<string, unknown> = { ...model(id) };
      delete status.failure_count;
      delete status.backoff_until_ms;
      return status;
    };
    const legacyDoc = { ...document(), model: legacyStatus("astrlink-guard"), models: { "astrlink-guard": legacyStatus("astrlink-guard"), "privacy-filter-q8": legacyStatus("privacy-filter-q8") } };
    const decoded = decodePrivacy(legacyDoc);
    expect(decoded.model.failure_count).toBe(0);
    expect(decoded.model.backoff_until_ms).toBe(0);
    // New Core + new GUI: present details decode unchanged and are still strict.
    const detailed = { ...model(), failure_count: 2, backoff_until_ms: 1_700_000_060_000 };
    expect(decodePrivacyModel(detailed).failure_count).toBe(2);
    expect(decodePrivacyModel(detailed).backoff_until_ms).toBe(1_700_000_060_000);
    for (const raw of [{ ...model(), failure_count: -1 }, { ...model(), failure_count: 1.5 }, { ...model(), backoff_until_ms: -1 }, { ...model(), backoff_until_ms: "soon" }]) expect(() => decodePrivacyModel(raw)).toThrow(/^privacy_invalid_data$/);
  });
  it("requires every DTO field except the documented optional media permission, rejecting null/type substitutions and unknown fields", () => {
    const hit = { id: "h1", kind: "SSN", by: "rule", action: "mask", placeholder: "X", length: 3, count: 1 };
    const examples: [(v: unknown) => unknown, Record<string, unknown>][] = [
      [decodePrivacy, document()], [decodePrivacySettings, settings()], [decodePrivacyModel, model()],
      [decodePrivacyDownload, { operation_id: "1", state: "installed" }],
      [decodePrivacyPreview, { text: "", hits: [hit], simulation: true, truncated: false }],
      [decodeMaskingRecord, { ...record(), values: [hit], model_artifact: { model_sha256: "a".repeat(64), helper_archive_sha256: "b".repeat(64), target: "darwin-arm64", detector_version: "1" } }],
      [decodeMaskingSummary, summary()], [decodeMaskingPage, { records: [record()], next_cursor: "", truncated: false, coverage: "complete" }],
      [decodeMaskingPayload, { body: "", snips: [{ hit_id: "h1", text: "" }] }], [decodeMaskingReveal, { value: "" }],
    ];
    for (const [decode, valid] of examples) {
      expect(() => decode(valid)).not.toThrow();
      expect(() => decode({ ...valid, unknown_field: true })).toThrow(/^privacy_invalid_data$/);
      for (const key of Object.keys(valid)) {
        const missing = { ...valid }; delete missing[key];
        if (decode === decodePrivacySettings && key === "allow_opaque_media") expect(decodePrivacySettings(missing).allow_opaque_media).toBe(false);
        else if (decode === decodePrivacySettings && key === "model_engine") expect(decodePrivacySettings(missing).model_engine).toBe("go");
        else if (decode === decodePrivacySettings && key === "model_engine_threads") expect(decodePrivacySettings(missing).model_engine_threads).toBe(2);
        else if (decode === decodePrivacySettings && key === "model_cores") expect(decodePrivacySettings(missing).model_cores).toBe("all");
        else if (decode === decodePrivacy && key === "model_engine_ort_supported") expect(decodePrivacy(missing).model_engine_ort_supported).toBe(false);
        else if (decode === decodePrivacy && key === "privacy_wire_version") expect(decodePrivacy(missing).privacy_wire_version).toBe(0);
        else if (decode === decodePrivacyModel && (key === "failure_count" || key === "backoff_until_ms")) {
          const decoded = decodePrivacyModel(missing) as Record<string, unknown>;
          expect(decoded[key]).toBe(0);
        } else expect(() => decode(missing)).toThrow(/^privacy_invalid_data$/);
        expect(() => decode({ ...valid, [key]: undefined })).toThrow(/^privacy_invalid_data$/);
        if (valid[key] !== null && key !== "model_artifact") expect(() => decode({ ...valid, [key]: null })).toThrow(/^privacy_invalid_data$/);
      }
    }
    for (const counts of [{ masked: -1, warned: 0, blocked: 0, restored: 0 }, { masked: 0, warned: 0, blocked: 0, restitched: 0 }]) expect(() => decodeMaskingRecord({ ...record(), counts })).toThrow(/^privacy_invalid_data$/);
    for (const time of ["2026-02-30T00:00:00Z", "2026-01-01", "2026-01-01T24:00:00Z"]) expect(() => decodeMaskingRecord({ ...record(), time })).toThrow(/^privacy_invalid_data$/);
    for (const raw of [{ ...summary(), by_source: { other: 1 } }, { ...summary(), coverage: "unknown" }, { ...summary(), recorded_requests: 0.1 }, { ...summary(), dropped: Number.MAX_SAFE_INTEGER + 1 }]) expect(() => decodeMaskingSummary(raw)).toThrow(/^privacy_invalid_data$/);
    for (const raw of [{ ...model(), done: null }, { ...model(), error_code: "other" }, { ...model(), installed: "true" }]) expect(() => decodePrivacyModel(raw)).toThrow(/^privacy_invalid_data$/);
  });
});
