export const settings = (model_id: "astrlink-guard" | "privacy-filter-q8" = "astrlink-guard"): PrivacySettingsFixture => ({ enabled: false, secrets: true, personal: false, categories: {}, words: [], words_any_case: false, rules: [], actions: {}, allow: [], preserve_format: false, model_enabled: false, model_id, model_engine: "go", model_engine_threads: 2, model_cores: "all", unmasked_providers: [], allow_opaque_media: false });
type PrivacySettingsFixture = {
  enabled: boolean; secrets: boolean; personal: boolean; categories: Record<string, boolean>; words: string[]; words_any_case: boolean;
  rules: { kind: string; prefix?: string; regex?: string }[]; actions: Record<string, "mask" | "warn" | "block">; allow: string[];
  preserve_format: boolean; model_enabled: boolean; model_id: "astrlink-guard" | "privacy-filter-q8"; model_engine: "go" | "ort"; model_engine_threads: number; model_cores: "all" | "efficiency"; unmasked_providers: string[]; allow_opaque_media: boolean;
};
export const model = (model_id = "astrlink-guard") => ({ supported: true, installed: false, downloading: false, loading: false, running: false, gpu: false, done: 0, total: 0, size: 0, waiting: 0, load_ms: 0, operation_id: "", model_id, device: "unknown", error_code: "", failure_count: 0, backoff_until_ms: 0 });
export const models = () => ({ "astrlink-guard": model("astrlink-guard"), "privacy-filter-q8": model("privacy-filter-q8") });
// A newer Core that acknowledged the versioned wire opt-in. The capability is
// still false here because this synthetic host does not support ORT.
export const document = (warning = "", model_id: "astrlink-guard" | "privacy-filter-q8" = "astrlink-guard") => {
  const all = models();
  return { privacy_version: 2, revision: "rev-1", available: true, error_code: "", warning_code: warning, settings: { ...settings(model_id) }, categories: [{ id: "ssn", kinds: ["SSN"], default_on: true }], model: all[model_id], models: all, model_engine_ort_supported: false, privacy_wire_version: 1 as const };
};
// An older Core ignores the wire header: no ack, capability or engine settings.
// A newer GUI must still decode it and must not send those settings back.
export const legacyDocument = (warning = "", model_id: "astrlink-guard" | "privacy-filter-q8" = "astrlink-guard") => {
  const { privacy_wire_version, model_engine_ort_supported, ...rest } = document(warning, model_id);
  const { model_engine, model_engine_threads, model_cores, ...legacySettings } = rest.settings;
  return { ...rest, settings: legacySettings };
};
// Keep the selected status and its models entry in sync after a synthetic change.
export const withModel = <D extends ReturnType<typeof document>>(doc: D, id: "astrlink-guard" | "privacy-filter-q8", patch: Partial<ReturnType<typeof model>>): D => {
  const next = doc.models[id], models = { ...doc.models, [id]: { ...next, ...patch } };
  return { ...doc, models, ...(doc.settings.model_id === id ? { model: models[id] } : {}) };
};
// A Core that negotiated the paired core counts puts them on every status.
// Privacy Filter reports 0/0; only AstrLink Guard's counts drive the UI.
export const withGuardCores = <D extends ReturnType<typeof document>>(doc: D, cores: { cores: number; efficiency_cores: number }): D => {
  const models = {
    ...doc.models,
    "astrlink-guard": { ...doc.models["astrlink-guard"], ...cores },
    "privacy-filter-q8": { ...doc.models["privacy-filter-q8"], cores: 0, efficiency_cores: 0 },
  };
  return { ...doc, models, ...(doc.settings.model_id === "astrlink-guard" ? { model: models["astrlink-guard"] } : {}) };
};
export const withCoreMode = <D extends ReturnType<typeof document>>(doc: D, model_cores: "all" | "efficiency"): D =>
  ({ ...doc, settings: { ...doc.settings, model_cores } });
export const coresDocument = (warning = "", model_id: "astrlink-guard" | "privacy-filter-q8" = "astrlink-guard", mode: "all" | "efficiency" = "all", cores = { cores: 8, efficiency_cores: 6 }) =>
  withCoreMode(withGuardCores(document(warning, model_id), cores), mode);
// Change the selected identity and keep the required top-level status in sync.
export const withSelection = <D extends ReturnType<typeof document>>(doc: D, id: "astrlink-guard" | "privacy-filter-q8"): D =>
  ({ ...doc, settings: { ...doc.settings, model_id: id }, model: doc.models[id] });
export const counts = () => ({ masked: 0, warned: 0, blocked: 0, restored: 0 });
// pii.Installer.Start: already installed, with no current install operation.
export const installedReceipt = () => ({ operation_id: "", state: "installed" });
export const record = () => ({ id: "r1", time: "2026-10-28T00:00:00Z", link: "", provider: "", model: "", session: "", agent: "unknown", policy_revision: "rev-1", model_artifact: null, counts: counts(), values: [], extra_values: 0, truncated: false, masking_us: null, model_wait_us: null, dispatch_attempted: false, error_code: "", upstream_status: null, downstream_status: null, payload_available: false });
export const summary = () => ({ from: "2026-10-01T00:00:00Z", to: "2026-10-28T00:00:00Z", coverage: "partial", dropped: 0, recorded_requests: 0, counts: counts(), by_kind: {}, by_source: {}, by_provider: {}, by_link: {}, truncated: false });
