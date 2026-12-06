<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, ref, watch } from "vue";
import { HttpError, type FetchLike } from "../control/api/client";
import type { Snapshot } from "../control/api/schema";
import {
  availableImportID, DEFAULT_CONTEXT_LIMIT, DEFAULT_OUTPUT_LIMIT, describeModels, importDocument, listCatalog, parseLimitInput, prefillLimitSources, previewModels, refreshProviderCatalog,
  resolveDefaultLimits, type CatalogItem, type LimitSource,
} from "../control/model-catalog-client";
import { validBaseURL, validID, type ConfigDocument, type ConfigModel, type ConfigProvider, type ConfigProviderModel, type RouterLimits } from "../control/config-client";
import { DECISION_PROTOCOL_CATALOG_NOTE, DECISION_PROTOCOL_PRIVACY_NOTE, decisionProtocolDescription, isDecisionProtocol } from "../models/decision-protocols";
import { sanitize } from "../control/display";
import { CONTROL_URL } from "../transport/tauri-fetch";
import { exactTokens, shortTokens } from "../models/display";
import { isFreeListPrice } from "../models/model-price";
import { canonicalProviderBase, providerSlug } from "../models/provider-setup";
import { hasUnreplacedWorkspaceID, SYSTEM_ONE_OUTPUT_NOTE, SYSTEM_ONE_VENDORS, type SystemOneSuggestedModel } from "../models/system-one";
import ModelFeatureIcons from "./ModelFeatureIcons.vue";
import ModelPicker, { type PickerGroup, type PickerRow } from "./ModelPicker.vue";
import LimitsEditor from "./LimitsEditor.vue";
import ProviderModelSpec from "./ProviderModelSpec.vue";
import StatusTag from "./StatusTag.vue";

type RowSource = "saved" | "preset" | "catalog" | "manual";
const limitFields = ["context", "output"] as const;
type LimitField = typeof limitFields[number];
interface SetupRow {
  key: string;
  source: RowSource;
  local: string;
  upstream: string;
  upstreamEdited?: boolean;
  name?: string;
  context: number | null;
  output: number | null;
  limitOrigins?: Partial<Record<LimitField, LimitSource | "edited">>;
  limitText?: Partial<Record<LimitField, string>>;
  selected: boolean;
  mapping: ConfigProviderModel;
  item?: CatalogItem;
  // Catalog capability enrichment outside the configured row is scoped to the
  // connection that returned it; the marker lets a connection change remove
  // only that borrowed data.
  catalogCapabilities?: boolean;
}
const props = defineProps<{
  provider: ConfigProvider;
  document: ConfigDocument;
  base: ConfigDocument;
  existing: boolean;
  snapshot?: Snapshot | null;
  fetch?: FetchLike;
  authType: "api" | "opencode" | "env";
  password: string;
  reference: string;
}>();
const count = defineModel<number>("count", { required: true });
const valid = defineModel<boolean>("valid", { required: true });

const rows = ref<SetupRow[]>([]);
const created = reactive(new Set<string>());
const query = ref(""), manual = ref(""), manualError = ref("");
const loaded = ref(false), reading = ref(false), truncated = ref(false), readError = ref("");
let request: AbortController | undefined;
const passwordMissing = "先填 key 再读取模型列表。";
const unsupported = "当前 Core 版本不支持保存前读取。可以先保存，之后在编辑里读取模型。";
const savedProvider = computed(() => props.existing ? props.base.providers.find(provider => provider.id === props.provider.id) : undefined);
const systemOne = computed(() => props.provider.protocol === "system-one");
const decision = computed(() => isDecisionProtocol(props.provider.protocol));
const decisionDescription = computed(() => decisionProtocolDescription(props.provider.protocol));
const systemOneVendorKey = ref("");
const systemOneVendor = computed(() => systemOne.value ? SYSTEM_ONE_VENDORS.find(vendor => vendor.key === systemOneVendorKey.value) : undefined);
function chooseSystemOneVendor(event: Event) {
  const key = (event.target as HTMLSelectElement).value;
  systemOneVendorKey.value = key;
  const vendor = SYSTEM_ONE_VENDORS.find(item => item.key === key);
  // Quick fill is address + suggestions only. It never becomes a preset, adds
  // models, reads a catalog, or changes routing.
  if (vendor) props.provider.base_url = vendor.base_url;
}
function systemOneSuggestionAdded(upstream: string): boolean {
  return rows.value.some(row => wireUpstream(row) === upstream);
}
function addSystemOneSuggestion(model: SystemOneSuggestedModel) {
  if (!addModel(model.upstream, model.context_limit)) return;
  query.value = "";
}

function globalModel(id: string): ConfigModel | undefined { return props.document.models.find(model => model.id === id); }
function customLimits(limits?: RouterLimits): boolean { return !!limits && (limits.concurrency !== undefined || !!limits.rates?.length); }
const upstreamOK = (value: string, max: number) => value.length <= max && /^[\x20-\x7e]+$/.test(value);
function settingsFor(row: SetupRow): ConfigProviderModel { return row.mapping; }
// A saved group row owns an already saved global model. A row this editor
// created remains editable until it is pointed at an existing global model.
function editableLimits(row: SetupRow): boolean { return row.source !== "saved" && (!globalModel(row.local) || created.has(row.local)); }
function shownName(row: SetupRow): string {
  return sanitize(row.name || globalModel(row.local)?.name || row.item?.name || row.local) || row.local;
}
// Core preserves nonempty IDs byte-for-byte. Trim only the user's input, not
// an original configured or catalog ID (even one made entirely of spaces).
const configuredUpstream = (row: SetupRow) => row.upstreamEdited ? row.upstream.trim() : row.upstream;
// An omitted upstream means Core uses the local model id. Matching the catalog
// on that effective value avoids a duplicate row for providers that spell the
// wire model implicitly.
const wireUpstream = (row: SetupRow) => configuredUpstream(row) || row.local;

function seed() {
  const next: SetupRow[] = props.document.models.map(model => {
    const mapping = props.provider.models.find(item => item.model === model.id);
    return {
      key: `saved:${model.id}`, source: "saved", local: model.id, upstream: mapping?.upstream ?? "",
      name: model.name, context: model.context_limit, output: model.output_limit, selected: !!mapping,
      mapping: mapping ? JSON.parse(JSON.stringify(mapping)) as ConfigProviderModel : { model: model.id },
    };
  });
  const byLocal = new Map(next.map(row => [row.local, row]));
  // A preset's own models start selected. When one names an existing global
  // model, the saved row carries the selection instead of duplicating it.
  const preset = props.provider.preset === null || props.existing ? undefined : props.document.presets.find(item => item.id === props.provider.preset);
  if (preset) {
    for (const model of preset.models) {
      const saved = byLocal.get(model.id);
      if (saved) {
        saved.selected = true;
        if (!saved.upstream) saved.upstream = model.upstream;
        continue;
      }
      // Only an actual selected mapping can collide with a default; an
      // unrelated global candidate with the same spelling must not suppress
      // the preset's own model.
      if (next.some(row => row.selected && wireUpstream(row) === model.upstream)) continue;
      next.push({
        key: `preset:${model.upstream}`, source: "preset", local: model.id, upstream: model.upstream, name: model.name,
        context: model.context_limit, output: model.output_limit, selected: true,
        mapping: { model: model.id, upstream: model.upstream },
      });
    }
  }
  rows.value = next;
}
onMounted(seed);

function snapshotOf(item: CatalogItem) {
  return { tools: item.declared_capabilities.tools, images: item.declared_capabilities.vision, reasoning: item.declared_capabilities.reasoning };
}
function fillCatalogLimits(row: SetupRow, item: CatalogItem) {
  if (!editableLimits(row) || !item.importable) return;
  const limits = prefillLimitSources(item);
  const contextOrigin = row.limitOrigins?.context;
  if (contextOrigin !== "edited" && !(contextOrigin === undefined && row.context !== null)) {
    row.context = resolveDefaultLimits(limits.context.value, null).context;
    (row.limitOrigins ??= {}).context = limits.context.value !== null ? limits.context.source : "default";
    delete row.limitText?.context;
  }
  const outputOrigin = row.limitOrigins?.output;
  if (outputOrigin !== "edited" && !(outputOrigin === undefined && row.output !== null)) {
    // A task-A synthesized output is capped by the effective chosen context,
    // including a value the user already edited on this row.
    const resolved = resolveDefaultLimits(row.context, limits.output.value);
    row.output = resolved.output;
    (row.limitOrigins ??= {}).output = limits.output.value !== null ? limits.output.source : "default";
    delete row.limitText?.output;
  }
}
function mergeCatalog(items: CatalogItem[]) {
  const incoming = new Set(items.map(item => item.upstream_id));
  // A fresh list replaces stale, unselected catalog rows. Selected rows and
  // preset/manual entries stay: those are the user's decisions, not a cache.
  rows.value = rows.value.filter(row => row.source !== "catalog" || row.selected || incoming.has(row.upstream));
  // A selected row is an actual mapping for this provider and must win over an
  // unrelated global model candidate that happens to use the same wire name.
  const byUpstream = new Map<string, SetupRow>();
  for (const row of rows.value) {
    const key = wireUpstream(row);
    if (!key) continue;
    const current = byUpstream.get(key);
    if (!current || (!current.selected && row.selected)) byUpstream.set(key, row);
  }
  for (const item of items) {
    const row = byUpstream.get(item.upstream_id);
    if (row) {
      row.item = item;
      if (row.mapping.declared_capabilities === undefined) {
        row.mapping.declared_capabilities = snapshotOf(item);
        row.catalogCapabilities = true;
      }
      if (editableLimits(row)) fillCatalogLimits(row, item);
      continue;
    }
    const reserved = new Set(rows.value.map(candidate => candidate.local));
    const local = availableImportID(props.document, props.provider.id, item, reserved);
    const added: SetupRow = {
      key: `catalog:${item.upstream_id}`, source: "catalog", local, upstream: item.upstream_id, name: item.name ? sanitize(item.name) : undefined,
      context: null, output: null, selected: false, item,
      mapping: { model: local, upstream: item.upstream_id, declared_capabilities: snapshotOf(item) },
    };
    fillCatalogLimits(added, item);
    rows.value.push(added);
    // Keep the match index unique for later items in the same page set.
    byUpstream.set(item.upstream_id, added);
  }
}

// The document is the source of truth for save/impact/review. Every row change
// writes its selected mappings and any new global model right away, so the
// surrounding editor's impact stage sees exactly what will be saved.
function sync() {
  const selected = rows.value.filter(row => row.selected);
  const complete = new Set<string>();
  const models: ConfigProviderModel[] = [];
  for (const row of selected) {
    const local = row.local.trim(), upstream = configuredUpstream(row);
    row.mapping.model = local;
    if (!upstream) delete row.mapping.upstream;
    else row.mapping.upstream = upstream;
    models.push(JSON.parse(JSON.stringify(row.mapping)) as ConfigProviderModel);
  }
  // Reuse the import contract for every new catalog model: it adds the global
  // model and records the provider's declared capability snapshot exactly once.
  const imports = systemOne.value ? [] : selected.flatMap(row => {
    const local = row.local.trim(), upstream = wireUpstream(row), context = row.context, output = row.output;
    if (!row.item || !row.item.importable || !local || globalModel(local) || !context || !output || !Number.isSafeInteger(context) || !Number.isSafeInteger(output) || output > context) return [];
    if (upstream !== row.item.upstream_id || !upstreamOK(upstream, 256)) return [];
    return [{ row, local, selection: { item: row.item, id: local, context, output, ...(row.name ? { name: sanitize(row.name).slice(0, 256) } : {}) } }];
  });
  if (imports.length) {
    try {
      const next = importDocument(props.document, props.provider.id, imports.map(entry => entry.selection));
      props.document.models = next.models;
      const imported = next.providers.find(provider => provider.id === props.provider.id)?.models ?? [];
      for (const entry of imports) {
        created.add(entry.local);
        const mapping = imported.find(item => item.model === entry.local && (item.upstream || item.model) === wireUpstream(entry.row));
        if (mapping?.declared_capabilities) entry.row.mapping.declared_capabilities ??= JSON.parse(JSON.stringify(mapping.declared_capabilities));
      }
    } catch { /* the row-level issue below explains what still needs a fix */ }
  }
  for (const row of selected) {
    const local = row.local.trim(), context = row.context, output = systemOne.value ? context : row.output;
    if (!validID(local) || !context || !output || !Number.isSafeInteger(context) || !Number.isSafeInteger(output) || context < 1 || output < 1 || output > context) continue;
    complete.add(local);
    if (row.item && !row.item.importable) continue;
    const global = globalModel(local);
    // Only rows with no independent output need a placeholder in the live document.
    const draftOutput = row.output ?? output;
    if (!global) {
      props.document.models.push({ id: local, ...(row.name ? { name: sanitize(row.name).slice(0, 256) } : {}), context_limit: context, output_limit: draftOutput });
      created.add(local);
    } else if (created.has(local)) {
      // Keep a model this editor created in step with its row while the user
      // adjusts limits before saving.
      global.context_limit = context;
      global.output_limit = draftOutput;
    }
  }
  // A draft-only global model needs both required limits. Keep incomplete
  // edits in the row, not as a global model with the previous numeric limits.
  props.provider.models = models;
  for (const id of [...created]) {
    if (complete.has(id)) continue;
    const shared = props.document.providers.some(provider => provider !== props.provider && provider.models.some(model => model.model === id));
    // A model from the saved document is shared, never a draft artifact even
    // if a row once pointed at it; only this editor's own entries are removed.
    if (!shared && !props.base.models.some(model => model.id === id)) props.document.models = props.document.models.filter(model => model.id !== id);
    created.delete(id);
  }
  count.value = selected.length;
  valid.value = issues.value.length === 0;
}
watch([rows, systemOne], sync, { deep: true, flush: "sync" });

const issues = computed(() => {
  const out: string[] = [], seen = new Set<string>();
  for (const row of rows.value) {
    if (!row.selected) continue;
    const local = row.local.trim(), upstream = configuredUpstream(row);
    if (!local || !validID(local)) { out.push(`「${local || '未命名'}」不是合法的模型 ID（小写字母、数字、点、下划线或连字符，最多 64 位）`); continue; }
    if (seen.has(local)) out.push(`模型 ID「${local}」重复`); else seen.add(local);
    const upstreamBound = row.item ? 256 : 4096;
    if (upstream && (row.source !== "saved" || row.upstreamEdited) && !upstreamOK(upstream, upstreamBound)) out.push(`「${local}」的上游模型 ID 必须是 1–${upstreamBound} 个可打印 ASCII 字符`);
    if (row.item && !row.item.importable && row.source !== "saved") out.push(`「${row.item.upstream_id}」超出可导入范围`);
    if (editableLimits(row)) {
      const context = row.context;
      if (systemOne.value) {
        if (!context || !Number.isSafeInteger(context) || context < 1) out.push(`先为「${local}」填写有效的上下文上限（${SYSTEM_ONE_OUTPUT_NOTE}）`);
      } else {
        const output = row.output;
        if (!context || !output || !Number.isSafeInteger(context) || !Number.isSafeInteger(output) || context < 1 || output < 1 || output > context) out.push(`先为「${local}」填写有效的上下文和输出上限`);
      }
    } else if (!globalModel(local)) out.push(systemOne.value ? `先为「${local}」填写有效的上下文上限（${SYSTEM_ONE_OUTPUT_NOTE}）` : `先为「${local}」填写有效的上下文和输出上限`);
  }
  return [...new Set(out)];
});

const selectedRows = computed(() => rows.value.filter(row => row.selected));
const savedRows = computed(() => rows.value.filter(row => row.source === "saved"));
const availableRows = computed(() => rows.value.filter(row => row.source !== "saved"));
const rowByKey = computed(() => new Map(rows.value.map(row => [row.key, row])));
function matches(row: SetupRow) {
  const q = query.value.trim().toLowerCase();
  return !q || [row.local, row.upstream, shownName(row)].some(value => value.toLowerCase().includes(q));
}
const visibleRows = computed(() => rows.value.filter(matches));
const pickerGroups = computed<PickerGroup[]>(() => {
  const list = (name: string, members: SetupRow[]): PickerGroup[] => members.length ? [{ key: name, name, rows: members.map(pickerRow) }] : [];
  const availableName = loaded.value ? "服务商模型" : availableRows.value.some(row => row.source === "manual") ? "预设与手动模型" : "预设自带模型";
  return [
    ...list("已保存的模型", savedRows.value.filter(matches)),
    ...list(availableName, availableRows.value.filter(matches)),
  ];
});
function pickerRow(row: SetupRow): PickerRow {
  // The picker's own search reads these two fields; the row slot renders the
  // real columns, while the name keeps every searchable term in one string.
  return { id: row.key, name: `${shownName(row)} ${row.local} ${row.upstream}`.trim(), logoId: row.local, logoName: shownName(row) };
}
function rowOf(picker: PickerRow): SetupRow | undefined { return rowByKey.value.get(picker.id); }
function toggle(row: SetupRow, event: Event) { row.selected = (event.target as HTMLInputElement).checked; }
function selectAll() { for (const row of visibleRows.value) if (!row.item || row.item.importable) row.selected = true; }
function clearAll() { for (const row of visibleRows.value) row.selected = false; }
function setLocal(row: SetupRow, event: Event) { row.local = (event.target as HTMLInputElement).value.trim(); }
function setUpstream(row: SetupRow, event: Event) {
  row.upstream = (event.target as HTMLInputElement).value;
  row.upstreamEdited = true;
}
function setLimit(row: SetupRow, field: LimitField, event: Event) {
  const raw = (event.target as HTMLInputElement).value;
  (row.limitOrigins ??= {})[field] = "edited";
  (row.limitText ??= {})[field] = raw;
  row[field] = parseLimitInput(raw);
}
const limitSourceLabel: Record<LimitSource, string> = { provider: "厂商", catalog: "models.dev", default: "默认" };
function originLabel(row: SetupRow, field: LimitField): string {
  if (row[field] === null) return "";
  const origin = row.limitOrigins?.[field];
  return origin && origin !== "edited" ? limitSourceLabel[origin] : "";
}

// Batch-set applies only to selected, editable rows. A non-empty field is
// parsed like a row input and becomes a user edit that later refreshes keep.
const batchContext = ref(""), batchOutput = ref("");
function applyBatch() {
  const context = parseLimitInput(batchContext.value);
  const output = parseLimitInput(batchOutput.value);
  for (const row of rows.value) {
    if (!row.selected || !editableLimits(row)) continue;
    if (context !== null) {
      (row.limitOrigins ??= {}).context = "edited";
      delete row.limitText?.context;
      row.context = context;
    }
    if (!systemOne.value && output !== null) {
      (row.limitOrigins ??= {}).output = "edited";
      delete row.limitText?.output;
      row.output = output;
    }
  }
}

// Manual-add describe: call /api/v3/models/describe with the current
// connection's effective base URL. If the address is unknown or preset-driven,
// omit base_url: Core still answers for supported immutable upstream IDs. The
// request is advisory: 404/unsupported (including the old native bridge's
// pre-IPC invalid_request) and lookup misses leave the defaults in place.
async function describeManualRow(row: SetupRow) {
  if (systemOne.value || row.source !== "manual") return;
  const baseUrl = effectiveBase(props.provider, props.document);
  const endpoint = canonicalProviderBase(baseUrl);
  const { id: providerId, protocol } = props.provider;
  const upstream = wireUpstream(row);
  try {
    const response = await describeModels(
      { baseUrl: CONTROL_URL, token: "rust-owned", fetch: props.fetch!, signal: new AbortController().signal },
      { ...(validBaseURL(baseUrl) ? { base_url: baseUrl } : {}), ids: [upstream] },
    );
    // Describe uses the endpoint and wire ID, not the provider credential.
    if (!rows.value.includes(row) || props.provider.id !== providerId || props.provider.protocol !== protocol ||
      canonicalProviderBase(effectiveBase(props.provider, props.document)) !== endpoint || wireUpstream(row) !== upstream) return;
    const result = response.items.find(item => item.id === upstream);
    if (!result) return;
    const outputDefaulted = result.outputDefaulted ?? response.outputDefaulted === true;
    // Only an untouched default field follows the advisory response. A live
    // provider/catalog fill or a user edit is stronger.
    if ((row.limitOrigins?.context === "default" || row.limitOrigins?.context === undefined) && result.context_limit !== null) {
      row.context = result.context_limit;
      (row.limitOrigins ??= {}).context = "catalog";
      delete row.limitText?.context;
    }
    if (row.limitOrigins?.output === "default" || row.limitOrigins?.output === undefined) {
      const resolved = resolveDefaultLimits(row.context, outputDefaulted ? null : result.output_limit);
      const value = resolved.output ?? row.output;
      if (value !== null) {
        row.output = value;
        (row.limitOrigins ??= {}).output = !outputDefaulted && result.output_limit !== null ? "catalog" : "default";
        delete row.limitText?.output;
      }
    }
  } catch {
    // No values are safer than mislabelled ones: the defaults inserted at add
    // time stay unless the user has edited them.
  }
}

function addModel(upstream: string, context: number | null, output: number | null = null): SetupRow | null {
  if (rows.value.some(row => wireUpstream(row) === upstream)) return null;
  const suggested = providerSlug(upstream.split("/").pop() || upstream, "model");
  const item: CatalogItem = { upstream_id: upstream, suggested_id: suggested, importable: true, conflict: false, ambiguous: false, name: null, context_limit: context, output_limit: context, declared_capabilities: { tools: null, vision: null, reasoning: null }, source_metadata: {}, list_price: null };
  const local = availableImportID(props.document, props.provider.id, item, new Set(rows.value.map(row => row.local)));
  const row: SetupRow = { key: `manual:${upstream}`, source: "manual", local, upstream, context, output, selected: true, mapping: { model: local, upstream } };
  rows.value.push(row);
  // Push stores the raw object; callers must mutate through this reactive proxy
  // so the synchronous document projection sees later default updates.
  return rows.value[rows.value.length - 1] ?? null;
}
async function addManual() {
  manualError.value = "";
  const upstream = manual.value.trim();
  if (!upstreamOK(upstream, 4096)) { manualError.value = "上游模型 ID 必须是 1–4096 个可打印 ASCII 字符"; return; }
  const row = addModel(upstream, systemOne.value ? null : DEFAULT_CONTEXT_LIMIT, systemOne.value ? null : DEFAULT_OUTPUT_LIMIT);
  if (!row) { manualError.value = "这个上游模型 ID 已在列表里"; return; }
  manual.value = "";
  query.value = "";
  if (!systemOne.value) {
    // Defaults allow saving immediately; describe overwrites them only when
    // Core answers and this row is still untouched.
    row.limitOrigins = { context: "default", output: "default" };
    void describeManualRow(row);
  }
}

function effectiveBase(provider: ConfigProvider, document: ConfigDocument): string {
  return provider.preset === null ? provider.base_url ?? "" : document.presets.find(preset => preset.id === provider.preset)?.base_url ?? "";
}
function endpointUnchanged(): boolean {
  const saved = savedProvider.value;
  return !!saved && saved.protocol === props.provider.protocol && saved.preset === props.provider.preset &&
    canonicalProviderBase(effectiveBase(saved, props.base)) === canonicalProviderBase(effectiveBase(props.provider, props.document));
}
// The saved credential is reusable for a preview only at the same canonical
// destination. OpenCode references compare exactly, including case and spacing.
function savedCredentialUnchanged(): boolean {
  const saved = savedProvider.value;
  if (!saved || props.authType !== saved.auth.type) return false;
  if (props.authType === "api") return !props.password;
  if (props.authType === "opencode") return props.reference === (saved.auth.ref ?? "");
  return props.provider.auth.env === saved.auth.env;
}
function connectionUnchanged(): boolean {
  return !!savedProvider.value && endpointUnchanged() && savedCredentialUnchanged();
}
function connectionSignature(): string {
  return JSON.stringify([
    props.provider.protocol, props.provider.preset, canonicalProviderBase(effectiveBase(props.provider, props.document)),
    props.authType, props.password, props.reference, props.authType === "env" ? props.provider.auth.env ?? "" : "",
  ]);
}
function currentConnection(signature: string, providerId: string): boolean {
  return signature === connectionSignature() && props.provider.id === providerId;
}
function previewInput() {
  const credential = props.authType === "api"
    ? props.password ? { type: "api" as const, key: props.password } : null
    : props.authType === "opencode"
      ? props.reference ? { type: "opencode" as const, ref: props.reference } : null
      : props.provider.auth.type === "env" && props.provider.auth.env ? { type: "env" as const, env: props.provider.auth.env } : null;
  return credential;
}
function failureText(error: unknown, preview = true): string {
  if (error instanceof HttpError) {
    if (error.status === 404 && error.code === "catalog_unsupported" && decision.value) return DECISION_PROTOCOL_CATALOG_NOTE;
    if (error.status === 404 || error.status === 405) return preview ? unsupported : "该提供商不支持模型目录读取。";
    if (!preview && error.status === 409 && error.code === "config_changed") return "Core 配置已变化，请重新打开编辑页后再读取模型列表。";
    if (error.status === 503 && error.code === "credential_unavailable") return "Core 读不到这个凭据";
    if (error.status === 400 && error.code === "unsupported_protocol") return decision.value ? DECISION_PROTOCOL_CATALOG_NOTE : "该协议不支持模型目录";
    return error.detail ? `读取模型列表失败：${sanitize(error.detail).slice(0, 200)}` : "读取模型列表失败";
  }
  // An old native bridge rejects the new route before Core sees it with one of
  // these fixed codes; the same user action still degrades cleanly.
  if (preview && error instanceof Error && ["invalid_request", "io", "unsupported"].includes(error.message)) return unsupported;
  return "读取模型列表失败";
}
class StaleConnection extends Error {}
function cancelRead() {
  request?.abort();
  request = undefined;
  reading.value = false;
}
// Catalog rows, their checked state and any borrowed catalog enrichment belong
// to one connection identity. Changing destination or credential drops exactly
// that data; saved, preset and manual entries stay the user's configured state.
function clearCatalogScope() {
  cancelRead();
  readError.value = "";
  truncated.value = false;
  if (!loaded.value && !rows.value.some(row => row.source === "catalog")) return;
  rows.value = rows.value.filter(row => row.source !== "catalog");
  for (const row of rows.value) {
    row.item = undefined;
    if (row.catalogCapabilities) { delete row.mapping.declared_capabilities; delete row.catalogCapabilities; }
    for (const field of limitFields) {
      const origin = row.limitOrigins?.[field];
      // Values borrowed from the provider/catalog list belong to one
      // connection identity and are dropped when it changes. Defaults and
      // explicit user edits stay.
      if (origin !== "catalog" && origin !== "provider") continue;
      row[field] = null;
      delete row.limitOrigins?.[field];
    }
  }
  loaded.value = false;
}
watch(connectionSignature, clearCatalogScope);

async function readCatalog(signal: AbortSignal, signature: string, providerId: string): Promise<{ items: CatalogItem[]; truncated: boolean }> {
  const options = { baseUrl: CONTROL_URL, token: "rust-owned", fetch: props.fetch!, signal };
  const revision = props.base.revision;
  const ensureCurrent = () => { if (signal.aborted || !currentConnection(signature, providerId)) throw new StaleConnection(); };
  // Each request captures Core's current config independently. Keep all pages
  // local until the receipt and every page match this editor's base revision.
  const ensureRevision = (received: string) => {
    ensureCurrent();
    if (received !== revision) throw new HttpError(409, undefined, "config_changed");
  };
  ensureCurrent();
  const receipt = await refreshProviderCatalog(options, providerId);
  ensureRevision(receipt.config_revision);
  const items: CatalogItem[] = [];
  let cursor: string | undefined, truncated = false;
  while (items.length < 1000) {
    const page = await listCatalog(options, providerId, cursor, null, 100);
    ensureRevision(page.config_revision);
    items.push(...page.items);
    truncated ||= page.truncated;
    if (!page.next_cursor) return { items, truncated };
    cursor = page.next_cursor;
  }
  return { items, truncated: true };
}
async function readModels() {
  if (decision.value || reading.value) return;
  readError.value = ""; manualError.value = ""; truncated.value = false;
  const saved = savedProvider.value;
  if (props.existing && connectionUnchanged()) {
    if (!props.fetch) { readError.value = "读取模型列表失败"; return; }
    request?.abort(); const controller = new AbortController(); request = controller;
    reading.value = true; const signature = connectionSignature(), savedId = props.provider.id;
    try {
      const result = await readCatalog(controller.signal, signature, savedId);
      if (!controller.signal.aborted && currentConnection(signature, savedId)) {
        mergeCatalog(result.items);
        truncated.value = result.truncated;
        loaded.value = true;
      }
    } catch (error) {
      if (!controller.signal.aborted && !(error instanceof StaleConnection) && currentConnection(signature, savedId)) readError.value = failureText(error, false);
    } finally { if (request === controller) { reading.value = false; request = undefined; } }
    return;
  }
  // A saved credential is reusable only at its saved destination. Editing the
  // destination requires an explicit credential for every source, including
  // OpenCode references and Core environment variables.
  if (props.existing && saved && props.authType === "api" && !props.password) {
    readError.value = endpointUnchanged() ? passwordMissing : "改了地址需要重新填 key 才能读取，或者先保存";
    return;
  }
  if (props.existing && saved && !endpointUnchanged() && savedCredentialUnchanged()) {
    readError.value = "改了地址需要重新填 key 才能读取，或者先保存";
    return;
  }
  const credential = previewInput();
  if (!credential) { readError.value = props.authType === "api" ? passwordMissing : "先填 OpenCode 引用再读取模型列表。"; return; }
  if (props.provider.preset === null && !validBaseURL(props.provider.base_url ?? "")) { readError.value = "请填写有效的地址后再读取模型列表。"; return; }
  if (props.authType === "opencode" && (/[{}]/.test(props.reference) || new TextEncoder().encode(props.reference).byteLength > 256 || /[\u0000-\u001f\u007f]/.test(props.reference))) { readError.value = "OpenCode 引用名无效"; return; }
  if (props.authType === "api" && (new TextEncoder().encode(props.password).byteLength > 1024 || /[\u0000-\u001f\u007f]/.test(props.password))) { readError.value = "key 无效"; return; }
  if (!props.fetch) { readError.value = "读取模型列表失败"; return; }
  request?.abort(); const controller = new AbortController(); request = controller;
  reading.value = true; const signature = connectionSignature();
  try {
    const page = await previewModels({ baseUrl: CONTROL_URL, token: "rust-owned", fetch: props.fetch, signal: controller.signal }, {
      protocol: props.provider.protocol,
      preset: props.provider.preset,
      ...(props.provider.preset === null ? { base_url: props.provider.base_url ?? "" } : {}),
      credential,
    });
    if (!controller.signal.aborted && signature === connectionSignature()) {
      mergeCatalog(page.items);
      truncated.value = page.truncated;
      loaded.value = true;
    }
  } catch (error) {
    if (!controller.signal.aborted && signature === connectionSignature()) readError.value = failureText(error);
  } finally { if (request === controller) { reading.value = false; request = undefined; } }
}
onUnmounted(cancelRead);
</script>
<template>
  <section class="provider-setup-models" aria-label="模型">
    <div class="setup-models-heading"><h3>模型</h3><span class="setup-muted" data-model-selected-count>已选 {{ selectedRows.length }} 个</span></div>
    <p v-if="!decision" class="supporting">读取服务商的模型目录再勾选要添加的模型。不读也能保存，之后在详情里添加。</p>
    <p v-if="systemOne" class="setup-model-note" data-system-one-models>System One 不支持模型目录</p>
    <p v-if="systemOne" class="supporting" data-system-one-output-note>{{ SYSTEM_ONE_OUTPUT_NOTE }}</p>
    <template v-if="decisionDescription">
      <p class="setup-model-note" data-decision-models>{{ DECISION_PROTOCOL_CATALOG_NOTE }}</p>
      <p class="supporting" data-decision-note>{{ decisionDescription }}</p>
      <p class="supporting" data-decision-privacy>{{ DECISION_PROTOCOL_PRIVACY_NOTE }}</p>
    </template>
    <div v-if="systemOne && !existing" class="setup-system-one" data-system-one-vendors>
      <label>厂商快捷填入
        <select :value="systemOneVendorKey" name="system-one-vendor" data-system-one-vendor @change="chooseSystemOneVendor">
          <option value="">选择厂商</option>
          <option v-for="item in SYSTEM_ONE_VENDORS" :key="item.key" :value="item.key">{{ item.name }}{{ item.verified ? "" : "（未核实）" }}</option>
        </select>
      </label>
      <p class="supporting">只填入地址并列出建议模型；不会读取模型目录，也不会自动添加。</p>
      <p v-if="hasUnreplacedWorkspaceID(provider.base_url)" class="warning" data-system-one-workspace>请把地址中的 <code>&lt;WorkspaceId&gt;</code> 替换为实际工作空间 ID；未替换时不能保存。</p>
      <template v-if="systemOneVendor">
        <p class="supporting">地址：<code>{{ systemOneVendor.base_url }}</code></p>
        <p v-if="!systemOneVendor.verified" class="warning" data-system-one-unverified>{{ systemOneVendor.name }} 的地址和模型尚未核实。</p>
        <div class="setup-system-one-models">
          <span class="setup-muted">建议模型（{{ systemOneVendor.verified ? "已核实" : "未核实" }}）</span>
          <button v-for="model in systemOneVendor.models" :key="model.upstream" type="button" class="setup-system-one-suggestion" :data-system-one-suggestion="model.upstream" :disabled="systemOneSuggestionAdded(model.upstream)" @click="addSystemOneSuggestion(model)">
            <code>{{ model.upstream }}</code><span v-if="model.context_limit">{{ shortTokens(model.context_limit) }}</span>
          </button>
        </div>
      </template>
    </div>
    <template v-if="!decision">
      <div v-if="!loaded" class="setup-model-empty" data-model-empty>
        <p>填好 key 后，从服务商读取可用模型来勾选。不读也能保存，之后在详情里添加。</p>
        <button type="button" data-read-models :disabled="reading" @click="readModels">{{ reading ? "正在读取…" : "读取模型列表" }}</button>
        <p v-if="readError" class="warning" role="alert" data-read-error>{{ readError }}</p>
      </div>
      <p v-else-if="readError" class="warning setup-model-error" role="alert" data-read-error>{{ readError }}</p>
      <p v-if="truncated" class="supporting" data-model-truncated>模型较多，只显示前 1000 个。</p>
    </template>
    <ModelPicker
      v-if="pickerGroups.length"
      v-model:query="query"
      class="setup-picker"
      :groups="pickerGroups"
      :selected="null"
      :search="true"
      :rail="false"
      :detail="false"
      :hover-detail="false"
      search-placeholder="搜索名称或上游 ID"
      empty-text="没有匹配的模型。"
    >
      <template #toolbar>
        <button type="button" data-model-select-all @click="selectAll">全选</button>
        <button type="button" data-model-clear-all @click="clearAll">清空</button>
        <template v-if="!systemOne">
          <label class="setup-bulk-field">上下文<input inputmode="numeric" v-model="batchContext" data-bulk-context></label>
          <label class="setup-bulk-field">输出<input inputmode="numeric" v-model="batchOutput" data-bulk-output></label>
          <button type="button" data-bulk-apply @click="applyBatch">应用</button>
        </template>
        <button v-if="!decision" type="button" data-read-models :disabled="reading" @click="readModels">{{ reading ? "正在读取…" : "重新读取模型列表" }}</button>
      </template>
      <template #row="{ row }">
        <div v-if="rowOf(row)" class="setup-model-main" :class="{ selected: rowOf(row)!.selected }">
          <input type="checkbox" :name="`model-${rowOf(row)!.local}`" :checked="rowOf(row)!.selected" :disabled="!rowOf(row)!.selected && !!rowOf(row)!.item && !rowOf(row)!.item!.importable" :aria-label="`选择 ${rowOf(row)!.local}`" @change="toggle(rowOf(row)!, $event)">
          <span class="setup-model-name">{{ shownName(rowOf(row)!) }}</span>
          <StatusTag v-if="rowOf(row)!.item && isFreeListPrice(rowOf(row)!.item!.list_price)" tone="success" data-model-free>Free</StatusTag>
          <code class="setup-model-upstream" :title="rowOf(row)!.upstream">{{ rowOf(row)!.upstream }}</code>
          <span class="setup-muted setup-model-context">{{ rowOf(row)!.context ? shortTokens(rowOf(row)!.context!) : "—" }}</span>
          <ModelFeatureIcons :tools="rowOf(row)!.item?.declared_capabilities.tools ?? rowOf(row)!.mapping.declared_capabilities?.tools ?? null" :images="rowOf(row)!.item?.declared_capabilities.vision ?? rowOf(row)!.mapping.declared_capabilities?.images ?? null" :reasoning="rowOf(row)!.item?.declared_capabilities.reasoning ?? rowOf(row)!.mapping.declared_capabilities?.reasoning ?? null" />
        </div>
      </template>
      <template #row-trailing="{ row }">
        <details v-if="rowOf(row)?.selected" class="setup-row-settings" :data-model-settings="rowOf(row)!.local">
          <summary>模型设置</summary>
          <div class="setup-row-fields">
            <label>本地 ID<input :value="rowOf(row)!.local" :name="`local-${rowOf(row)!.key}`" :disabled="rowOf(row)!.source === 'saved'" maxlength="64" autocapitalize="off" autocorrect="off" spellcheck="false" @change="setLocal(rowOf(row)!, $event)"></label>
            <label>上游模型名<input :value="rowOf(row)!.upstream" :name="`upstream-${rowOf(row)!.local}`" maxlength="4096" autocapitalize="off" autocorrect="off" spellcheck="false" @input="setUpstream(rowOf(row)!, $event)"></label>
            <template v-if="editableLimits(rowOf(row)!)">
              <label>上下文<span class="setup-limit-source" v-if="originLabel(rowOf(row)!, 'context')" :title="originLabel(rowOf(row)!, 'context')">{{ originLabel(rowOf(row)!, 'context') }}</span><input inputmode="numeric" :value="rowOf(row)!.limitText?.context ?? (rowOf(row)!.context ?? '')" data-row-context @input="setLimit(rowOf(row)!, 'context', $event)"></label>
              <label v-if="!systemOne">输出<span class="setup-limit-source" v-if="originLabel(rowOf(row)!, 'output')" :title="originLabel(rowOf(row)!, 'output')">{{ originLabel(rowOf(row)!, 'output') }}</span><input inputmode="numeric" :value="rowOf(row)!.limitText?.output ?? (rowOf(row)!.output ?? '')" data-row-output @input="setLimit(rowOf(row)!, 'output', $event)"></label>
            </template>
            <p v-else-if="globalModel(rowOf(row)!.local)" class="supporting">上下文 {{ exactTokens(globalModel(rowOf(row)!.local)!.context_limit) }}<template v-if="!systemOne"> · 输出 {{ exactTokens(globalModel(rowOf(row)!.local)!.output_limit) }}</template>（修改请到模型页）</p>
            <p v-if="systemOne" class="supporting" data-row-system-one-output>{{ SYSTEM_ONE_OUTPUT_NOTE }}</p>
            <details :data-model-limits="rowOf(row)!.local" class="setup-row-sub">
              <summary>单独限额 <StatusTag v-if="customLimits(settingsFor(rowOf(row)!).limits)" class="provider-model-limits-state">已设置</StatusTag></summary>
              <LimitsEditor v-model="settingsFor(rowOf(row)!).limits" title="单独限额" />
            </details>
            <details :data-model-spec="rowOf(row)!.local" class="setup-row-sub">
              <summary>实例规格 <StatusTag v-if="rowOf(row)!.mapping.spec" class="provider-model-limits-state">已实体化</StatusTag><StatusTag v-else class="provider-model-spec-state" tone="muted">未实体化 · 显示当前生效</StatusTag></summary>
              <ProviderModelSpec :wire="settingsFor(rowOf(row)!)" :provider="provider" :document="document" :snapshot="snapshot" />
            </details>
          </div>
        </details>
      </template>
    </ModelPicker>
    <p v-else-if="rows.length" class="supporting">没有匹配的模型。</p>
    <p v-else-if="systemOne || !loaded" class="supporting">还没有已保存的模型。</p>
    <p v-else class="supporting">服务商没有返回可用模型。</p>
    <div class="setup-manual">
      <label>手动添加上游模型 ID<input v-model="manual" maxlength="256" autocapitalize="off" autocorrect="off" spellcheck="false" data-manual-upstream></label>
      <button type="button" data-manual-add :disabled="!manual.trim()" @click="addManual">添加</button>
    </div>
    <p v-if="manualError" class="warning" role="alert">{{ manualError }}</p>
    <p v-if="issues.length" class="warning" role="status" data-models-invalid>{{ issues.join("；") }}</p>
  </section>
</template>
<style scoped>
.provider-setup-models { display: grid; gap: 12px; min-width: 0; }
.setup-models-heading { display: flex; align-items: baseline; justify-content: space-between; gap: 12px; }
.setup-models-heading h3 { margin: 0; font-size: 13px; letter-spacing: .04em; color: var(--muted-text); }
.setup-muted { color: var(--muted-text); font-size: 12px; }
.setup-model-empty { display: grid; gap: 8px; justify-items: start; padding: 14px 16px; border: 1px dashed var(--border); border-radius: 12px; background: var(--surface); }
.setup-model-empty p { margin: 0; font-size: 12.5px; color: var(--muted-text); }
.setup-model-error, .setup-model-note { margin: 0; }
.setup-picker { min-height: 0; }
.setup-picker :deep(.ma-cols) { flex-wrap: nowrap; align-items: stretch; min-height: 0; }
.setup-picker :deep(.ma-list) { align-self: stretch; min-height: 0; }
.setup-picker :deep(.ma-rowline) { flex-wrap: wrap; align-items: flex-start; overflow: visible; }
.setup-picker :deep(.ma-rowtail) { flex: 1 1 100%; box-sizing: border-box; padding: 0 12px 10px 38px; }
.setup-picker :deep(.ma-rowtail:empty) { display: none; }
.setup-model-main { flex: 1 1 100%; display: flex; align-items: center; gap: 8px; min-width: 0; padding: 8px 12px; border-radius: 12px; }
.setup-model-main.selected { background: var(--subtle); }
.setup-model-main input[type="checkbox"] { flex: none; width: 16px; height: 16px; margin: 0; accent-color: var(--accent-ink); }
.setup-model-name { flex: 0 1 auto; min-width: 48px; font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.setup-model-upstream { flex: 0 1000 auto; min-width: 0; font-family: ui-monospace, "SF Mono", Menlo, Consolas, monospace; font-size: 11.5px; color: var(--muted-text); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.setup-model-context { flex: none; font-size: 12px; }
.setup-row-settings { border-top: 1px solid var(--border); padding: 8px 0 0; }
.setup-row-settings > summary { cursor: pointer; color: var(--muted-text); font-size: 12px; }
.setup-row-settings[open] > summary { margin-bottom: 8px; }
.setup-row-fields { display: grid; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 8px; }
.setup-row-fields label { display: grid; gap: 4px; font-size: 12px; color: var(--muted-text); min-width: 0; }
.setup-row-fields input { box-sizing: border-box; width: 100%; }
.setup-row-sub { min-width: 0; margin-top: 2px; }
.setup-row-sub > summary { display: flex; align-items: center; gap: 8px; cursor: pointer; color: var(--muted-text); font-size: 12px; }
.setup-row-sub[open] > summary { margin-bottom: 8px; }
.setup-limit-source {
  font-size: 11px; color: var(--muted-text); margin-left: 6px; white-space: nowrap; padding: 0 2px 1px; border-radius: 3px; border: 1px solid transparent;
}
.acq-origin {
  font-size: 11px; color: var(--muted-text); margin-left: 4px; white-space: nowrap; padding: 0 2px 1px; border-radius: 3px; border: 1px solid transparent;
}
.setup-bulk-field { font-size: 12px; color: var(--muted-text); display: grid; gap: 2px; min-width: 0; }
.setup-bulk-field input { box-sizing: border-box; width: 100%; }
.setup-system-one { display: grid; gap: 6px; padding: 10px 12px; border: 1px dashed var(--border); border-radius: 10px; background: var(--surface); }
.setup-system-one > label { display: grid; gap: 4px; font-size: 12px; color: var(--muted-text); }
.setup-system-one select { box-sizing: border-box; width: 100%; }
.setup-system-one-models { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; }
.setup-system-one-suggestion { display: inline-flex; align-items: center; gap: 6px; height: 26px; padding: 0 8px; border: 1px solid var(--border); border-radius: 6px; background: var(--panel); color: var(--ink); font: inherit; font-size: 11.5px; }
.setup-system-one-suggestion code { font-family: ui-monospace, "SF Mono", Menlo, Consolas, monospace; font-size: 11.5px; }
.setup-system-one-suggestion span { color: var(--muted-text); }
.setup-system-one-suggestion:disabled { opacity: .6; }
.setup-manual { display: flex; flex-wrap: wrap; align-items: end; gap: 8px; }
.setup-manual label { display: grid; gap: 4px; flex: 1 1 240px; font-size: 12px; color: var(--muted-text); min-width: 0; }
.setup-manual input { box-sizing: border-box; width: 100%; }
@media (max-width: 720px) {
  .setup-picker :deep(.ma-rowline) { border-radius: 10px; }
  .setup-model-main { flex-wrap: wrap; }
  .setup-model-upstream { flex-basis: 100%; }
  .setup-picker :deep(.ma-rowtail) { padding-left: 12px; }
}
@media (pointer: coarse) {
  .setup-model-main, .setup-model-empty button, .setup-manual button { min-height: 44px; }
  .setup-model-main input[type="checkbox"] { width: 20px; height: 20px; }
}
</style>
