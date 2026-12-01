// Loads the additive routing-extension declaration for the current Core and
// owns the settings-only drafts (first-token timeout, patience, image fallback,
// pricing). Drafts become effective only after the shared configuration save
// flow reloads the matching document.
import { computed, onUnmounted, reactive, shallowRef, watch, type ComputedRef, type ShallowRef } from "vue";
import type { ConnectionState } from "../control/state/store";
import type { FetchLike } from "../control/api/client";
import { buildConfigPut, effectiveCapabilities, putConfig, type ConfigDocument, type FirstTokenTimeout, type ImageFallback, type Pricing } from "../control/config-client";
import { clearRoutingExtensionVerification, NO_ROUTING_EXTENSIONS, readRoutingExtensions, setRoutingExtensions, routingExtensions } from "../control/routing-extensions";
import { CONTROL_URL } from "../transport/tauri-fetch";
import type { ResultSink } from "./useOperationNotice";
import type { useConfiguration } from "./useConfiguration";

export const FIRST_TOKEN_DEFAULT_SECONDS = 45, FIRST_TOKEN_DEFAULT_LARGE = 200000;
export const PATIENCE_DEFAULT_SECONDS = 60, PRICING_DEFAULT_CNY_PER_USD = 7.2;
const integer = (v: unknown, min: number, max: number): v is number => typeof v === "number" && Number.isSafeInteger(v) && v >= min && v <= max;
const DEFAULT_FIRST: FirstTokenTimeout = { enabled: false, seconds: FIRST_TOKEN_DEFAULT_SECONDS, large_request_tokens: FIRST_TOKEN_DEFAULT_LARGE };
const DEFAULT_PRICING: Pricing = { cny_per_usd: PRICING_DEFAULT_CNY_PER_USD };

export interface RoutingExtensionController {
  available: ComputedRef<boolean>;
  document: ComputedRef<ConfigDocument | null>;
  flags: typeof routingExtensions;
  busy: ShallowRef<boolean>;
  status: ShallowRef<string>;
  statusError: ShallowRef<boolean>;
  dirty: ComputedRef<boolean>;
  first: FirstTokenTimeout;
  draft: { patience: string; imageMode: ImageFallback["mode"]; describerKey: string; cnyPerUsd: string };
  validation: ComputedRef<string>;
  describerOptions: ComputedRef<{ key: string; label: string; provider: string; model: string }[]>;
  save: () => Promise<boolean>;
  discard: () => void;
}

export function useRoutingExtensions(state: ShallowRef<ConnectionState>, config: Pick<ReturnType<typeof useConfiguration>, "available" | "currentDocument" | "reload" | "saveGate">, fetch: FetchLike, results?: ResultSink): RoutingExtensionController {
  const busy = shallowRef(false), status = shallowRef(""), statusError = shallowRef(false);
  let active = true, request: AbortController | undefined;
  const scope = computed(() => state.value.phase === "connected" && !state.value.stale && state.value.snapshot ? `${state.value.generation}/${state.value.snapshot.server_epoch}/${state.value.snapshot.settings.config_path}` : "");
  const available = computed(() => config.available.value);
  const document = computed(() => config.currentDocument.value);
  const first = reactive<FirstTokenTimeout>({ ...DEFAULT_FIRST });
  const draft = reactive({ patience: String(PATIENCE_DEFAULT_SECONDS), imageMode: "describe" as ImageFallback["mode"], describerKey: "", cnyPerUsd: String(PRICING_DEFAULT_CNY_PER_USD) });
  const saved = computed(() => {
    const doc = document.value;
    return {
      first: doc?.first_token_timeout ?? DEFAULT_FIRST,
      patience: doc?.failover_patience_seconds ?? PATIENCE_DEFAULT_SECONDS,
      // An absent declaration displays the untouched describe draft, not the runtime note.
      image: doc?.image_fallback ?? { mode: "describe" as const },
      pricing: doc?.pricing ?? DEFAULT_PRICING,
    };
  });
  const describer = computed(() => {
    const [provider, model, ...rest] = draft.describerKey.split("\u0000");
    return provider && model && !rest.length ? { provider, model } : undefined;
  });
  const selectedImage = computed<ImageFallback>(() => draft.imageMode === "describe" && describer.value ? { mode: "describe", describer: describer.value } : { mode: draft.imageMode });
  const parsed = computed(() => ({
    firstSeconds: /^[0-9]{1,3}$/.test(String(first.seconds)) ? Number(first.seconds) : NaN,
    large: /^[0-9]{1,8}$/.test(String(first.large_request_tokens)) ? Number(first.large_request_tokens) : NaN,
    patience: /^[0-9]{1,3}$/.test(draft.patience) ? Number(draft.patience) : NaN,
    cny: /^[0-9]+(?:\.[0-9]+)?$/.test(draft.cnyPerUsd) ? Number(draft.cnyPerUsd) : NaN,
  }));
  // Each setting is dirty only while its capability switch is on. Otherwise a
  // hidden default or a stale draft could make an unrelated save write a
  // field the user never saw.
  const firstDirty = computed(() => routingExtensions.first_token_timeout && (first.enabled !== saved.value.first.enabled || parsed.value.firstSeconds !== saved.value.first.seconds || parsed.value.large !== saved.value.first.large_request_tokens));
  const patienceDirty = computed(() => routingExtensions.patience && parsed.value.patience !== saved.value.patience);
  const imageDirty = computed(() => routingExtensions.image_describer && JSON.stringify(selectedImage.value) !== JSON.stringify(saved.value.image));
  const pricingDirty = computed(() => routingExtensions.cost && parsed.value.cny !== saved.value.pricing.cny_per_usd);
  const dirty = computed(() => firstDirty.value || patienceDirty.value || imageDirty.value || pricingDirty.value);
  const validation = computed(() => {
    if (document.value === null) return "配置尚未加载";
    if (firstDirty.value && (!integer(parsed.value.firstSeconds, 5, 600) || !integer(parsed.value.large, 1000, 10000000))) return "首字超时必须是 5–600 秒、阈值 1000–10000000 token";
    if (patienceDirty.value && !integer(parsed.value.patience, 0, 240)) return "等待重试必须是 0–240 的整数秒";
    // Require an explicit describer selection before saving describe mode.
    // Auto-selection is forbidden: the user must choose which provider sees
    // the image content.
    if (imageDirty.value && draft.imageMode === "describe" && !describer.value) return "选择转述模型，或改用文字说明";
    if (pricingDirty.value && !(Number.isFinite(parsed.value.cny) && parsed.value.cny >= 0.1 && parsed.value.cny <= 100)) return "人民币汇率必须是 0.1–100 的数字";
    return "";
  });
  const describerOptions = computed(() => {
    const doc = document.value;
    if (!doc) return [];
    return doc.providers.flatMap(p => p.models.flatMap(m => effectiveCapabilities(doc, p.id, m.model).images
      ? [{ key: `${p.id}\u0000${m.model}`, label: `${p.name || p.id} · ${doc.models.find(x => x.id === m.model)?.name || m.model}`, provider: p.id, model: m.model }]
      : []));
  });
  function setStatus(text: string, error = false) { status.value = text; statusError.value = error; }
  function adopt() {
    const s = saved.value;
    first.enabled = s.first.enabled; first.seconds = s.first.seconds; first.large_request_tokens = s.first.large_request_tokens;
    draft.patience = String(s.patience);
    draft.imageMode = s.image.mode;
    draft.describerKey = s.image.describer ? `${s.image.describer.provider}\u0000${s.image.describer.model}` : "";
    draft.cnyPerUsd = String(s.pricing.cny_per_usd);
  }
  function resetFlags() { setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] }); }
  async function load() {
    request?.abort(); request = undefined;
    const target = scope.value;
    // A declaration belongs to one verified connection scope. Drop the
    // authorization and the instance-allocation flag immediately when a new
    // scope starts, even before its GET resolves.
    clearRoutingExtensionVerification();
    routingExtensions.instance_allocation_groups = false;
    if (!available.value || !target) { resetFlags(); return; }
    const action = new AbortController(); request = action;
    try {
      const next = await readRoutingExtensions({ fetch, signal: action.signal, baseUrl: CONTROL_URL, token: "rust-owned" });
      if (active && request === action && !action.signal.aborted && scope.value === target) setRoutingExtensions(next, target);
    } catch {
      if (active && request === action && !action.signal.aborted && scope.value === target) resetFlags();
    }
  }
  watch(scope, () => { void load(); }, { immediate: true, flush: "sync" });
  watch(document, () => { if (!busy.value) adopt(); }, { immediate: true, flush: "sync" });
  // Do NOT auto-select the first visual model when options appear. The user
  // must explicitly choose which provider sees image content; auto-selection
  // would silently persist a hidden describer and cause unrelated saves to
  // write image_fallback whenever the provider list changes.

  async function save(): Promise<boolean> {
    const doc = document.value;
    if (busy.value || !available.value || !doc || !dirty.value) return false;
    if (validation.value) { setStatus(validation.value, true); results?.begin({ retainError: true })?.error(validation.value); return false; }
    const gate = config.saveGate(doc);
    if (!gate.ok) { setStatus(gate.reason, true); results?.begin({ retainError: true })?.error(gate.reason); return false; }
    const next: ConfigDocument = { ...doc };
    if (firstDirty.value) next.first_token_timeout = { enabled: first.enabled, seconds: parsed.value.firstSeconds, large_request_tokens: parsed.value.large };
    if (patienceDirty.value) next.failover_patience_seconds = parsed.value.patience;
    if (imageDirty.value) next.image_fallback = selectedImage.value;
    if (pricingDirty.value) next.pricing = { cny_per_usd: parsed.value.cny };
    const ticket = results?.begin({ retainError: true }), mutation = new AbortController();
    busy.value = true; setStatus("");
    try {
      await putConfig({ fetch, signal: mutation.signal, baseUrl: CONTROL_URL, token: "rust-owned" }, buildConfigPut(doc, next));
      if (!active || mutation.signal.aborted) return false;
      setStatus("已保存，正在刷新配置…");
      const reloaded = await config.reload(ticket);
      if (!active || mutation.signal.aborted) return false;
      setStatus(reloaded ? "路由扩展设置已保存" : "已保存，但配置刷新未完成；请重新连接后核对", !reloaded);
      if (reloaded) ticket?.success(status.value); else ticket?.error(status.value);
      return reloaded;
    } catch {
      if (!active || mutation.signal.aborted) return false;
      setStatus("保存路由扩展设置失败，请明确重试（不会自动重试）", true);
      ticket?.error(status.value);
      return false;
    } finally { if (active) busy.value = false; }
  }
  function discard() { if (busy.value) return; setStatus(""); adopt(); }
  onUnmounted(() => { active = false; request?.abort(); });
  return { available, document, flags: routingExtensions, busy, status, statusError, dirty, first, draft, validation, describerOptions, save, discard };
}
