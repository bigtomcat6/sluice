<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, shallowRef } from "vue";
import type { FetchLike } from "../control/api/client";
import type { Snapshot } from "../control/api/schema";
import { PROTOCOL_META, type ConfigDocument, type ConfigProvider } from "../control/config-client";
import { knownServiceBase, providerCatalog, type ProviderCatalogTile } from "../models/provider-catalog";
import { providerHost, providerSlug, uniqueProviderID, uniqueProviderName } from "../models/provider-setup";
import BrandLogo from "./BrandLogo.vue";
import ProviderSetupAdvanced from "./ProviderSetupAdvanced.vue";
import ProviderSetupConnection from "./ProviderSetupConnection.vue";
import ProviderSetupModels from "./ProviderSetupModels.vue";

const props = defineProps<{
  document: ConfigDocument;
  base: ConfigDocument;
  providerId?: string;
  existing: boolean;
  busy: boolean;
  available: boolean;
  snapshot?: Snapshot | null;
  fetch?: FetchLike;
}>();
const password = defineModel<string>("password", { required: true });
const authType = defineModel<"api" | "opencode" | "env">("authType", { required: true });
const reference = defineModel<string>("reference", { required: true });
const authChanged = defineModel<boolean>("authChanged", { required: true });
const emit = defineEmits<{ close: []; provider: [provider: ConfigProvider | null] }>();

const page = ref<"grid" | "form">(props.existing ? "form" : "grid");
const query = ref("");
const created = shallowRef<ConfigProvider | null>(null);
const confirming = ref<"close" | "back" | null>(null);
const modelCount = ref(0), modelsValid = ref(true), touched = ref(false), newCustom = ref(false);
let initial = "", seeded = false;
const provider = computed<ConfigProvider | null>(() => {
  if (props.providerId) return props.document.providers.find(item => item.id === props.providerId) ?? null;
  const item = created.value;
  return item && props.document.providers.includes(item) ? item : null;
});
const sections = computed(() => providerCatalog(props.document));
function customFor(item: ConfigProvider): boolean {
  if (!props.existing && created.value === item) return newCustom.value;
  if (item.preset !== null) return false;
  // An existing provider keeps the classification it was saved with: typing a
  // known service's address into a custom provider must not lock its input.
  const saved = props.providerId ? props.base.providers.find(provider => provider.id === props.providerId) : undefined;
  return saved ? !knownServiceBase(null, saved.base_url ?? "") : !knownServiceBase(null, effectiveBase(item));
}
const effectiveBase = (item: ConfigProvider) => item.preset === null ? item.base_url ?? "" : props.document.presets.find(preset => preset.id === item.preset)?.base_url ?? "";
const protocolLabel = computed(() => provider.value ? PROTOCOL_META[provider.value.protocol].label : "");
const subtitle = computed(() => provider.value ? `${providerHost(effectiveBase(provider.value)) || "自定义地址"} · ${protocolLabel.value}` : "");
const filtered = computed(() => {
  const words = query.value.trim().toLocaleLowerCase().split(/\s+/).filter(Boolean);
  return sections.value.map(section => ({
    ...section,
    tiles: section.tiles.filter(tile => {
      const text = [tile.name, tile.base_url, tile.summary, tile.detail].join(" ").toLocaleLowerCase();
      return words.every(word => text.includes(word));
    }),
  }));
});
const noMatches = computed(() => filtered.value.every(section => !section.tiles.length));

function signature() {
  return JSON.stringify({ provider: provider.value, password: password.value, authType: authType.value, reference: reference.value, authChanged: authChanged.value });
}
function capture() { initial = signature(); seeded = true; touched.value = false; }
const dirty = computed(() => page.value === "form" && seeded && (touched.value || signature() !== initial));
function markTouched(event: Event) { if (page.value !== "form") return; if (event.target instanceof HTMLInputElement && event.target.type === "search") return; touched.value = true; }

function choose(tile: ProviderCatalogTile) {
  if (props.existing || provider.value) return;
  const slug = providerSlug(tile.name, tile.preset ?? tile.protocol);
  const item: ConfigProvider = {
    protocol: tile.protocol, id: uniqueProviderID(slug, props.document.providers),
    name: uniqueProviderName(tile.name, props.document.providers),
    preset: tile.preset,
    ...(tile.preset === null ? { base_url: tile.custom ? "" : tile.base_url } : {}),
    cache_ttl_seconds: 300,
    auth: { type: "api", has_key: false, key_hint: "" },
    models: [],
  };
  props.document.providers.push(item);
  // Read the array back so the draft is the reactive proxy, not the raw object
  // this function created; otherwise nested edits never invalidate computed save
  // projections.
  created.value = props.document.providers[props.document.providers.length - 1] ?? item;
  emit("provider", created.value);
  newCustom.value = tile.custom;
  authType.value = "api"; password.value = ""; reference.value = ""; authChanged.value = false;
  page.value = "form";
  seeded = false;
  void nextTick(capture);
}
function discard() {
  const item = created.value;
  if (item) {
    props.document.providers = props.document.providers.filter(candidate => candidate !== item);
    props.document.models = props.document.models.filter(model =>
      props.base.models.some(existing => existing.id === model.id) ||
      props.document.providers.some(candidate => candidate.models.some(mapping => mapping.model === model.id)));
  }
  created.value = null; newCustom.value = false;
  emit("provider", null);
  authType.value = "api"; password.value = ""; reference.value = ""; authChanged.value = false;
  initial = ""; seeded = false; touched.value = false;
  page.value = "grid";
}
function goBack() { confirming.value = null; discard(); }
function requestBack() {
  if (dirty.value) { confirming.value = "back"; return; }
  goBack();
}
function requestClose() {
  if (page.value === "grid" && query.value) { query.value = ""; return; }
  if (dirty.value) { confirming.value = "close"; return; }
  confirming.value = null;
  emit("close");
}
function cancelFooter() {
  if (confirming.value) { cancelDiscard(); return; }
  if (page.value === "form" && dirty.value) { confirming.value = "close"; return; }
  emit("close");
}
function confirmDiscard() {
  const action = confirming.value;
  confirming.value = null;
  if (action === "back") goBack(); else if (action === "close") emit("close");
}
function cancelDiscard() { confirming.value = null; }

// App's Escape closes the modal directly. A capture listener runs first so a
// search term, an in-progress form or an open discard question can answer it.
function escape(event: KeyboardEvent) {
  if (event.key !== "Escape" || event.defaultPrevented) return;
  event.preventDefault();
  event.stopImmediatePropagation();
  if (confirming.value) { cancelDiscard(); return; }
  requestClose();
}
onMounted(() => {
  document.addEventListener("keydown", escape, true);
  if (props.existing) void nextTick(capture);
});
onBeforeUnmount(() => {
  document.removeEventListener("keydown", escape, true);
});
const primaryLabel = computed(() => props.existing ? "保存" : modelCount.value ? `添加提供商和 ${modelCount.value} 个模型` : "添加提供商");
const saveDisabled = computed(() => props.busy || !props.available || !modelsValid.value);
</script>
<template>
  <div class="provider-setup" :data-provider-setup="page" @input="markTouched" @change="markTouched">
    <header class="provider-setup-head">
      <template v-if="page === 'grid'">
        <h2>新建提供商</h2>
        <input v-model="query" class="setup-search" type="search" aria-label="搜索提供商" placeholder="搜索名称、地址或说明" maxlength="256">
      </template>
      <template v-else-if="provider">
        <button v-if="!existing" type="button" class="icon-button setup-back" data-provider-back aria-label="返回提供商网格" @click="requestBack"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M10 3 5 8l5 5" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></svg></button>
        <BrandLogo class="setup-logo" type="service" :id="provider.id" :name="provider.name || provider.id" :preset="provider.preset" :base-url="effectiveBase(provider)" />
        <div class="setup-title">
          <h2>{{ existing ? '编辑' : '添加' }} {{ provider.name || provider.id }}</h2>
          <p>{{ subtitle }}</p>
        </div>
      </template>
    </header>
    <div v-if="page === 'grid'" class="provider-setup-body setup-grid-body">
      <section v-for="section in filtered" v-show="section.tiles.length" :key="section.id" class="setup-section" :data-provider-section="section.id">
        <div class="setup-section-head"><h3>{{ section.title }}</h3><span class="setup-section-hint">{{ section.hint }}</span></div>
        <div v-if="section.tiles.length" class="setup-grid">
          <button v-for="tile in section.tiles" :key="tile.key" type="button" class="setup-tile" :class="{ 'setup-tile--custom': tile.custom }" :data-provider-tile="tile.key" :title="tile.detail" @click="choose(tile)">
            <BrandLogo v-if="!tile.custom" class="setup-tile-logo" type="service" :id="tile.logo.id" :name="tile.logo.name" :preset="tile.logo.preset" :base-url="tile.base_url" />
            <span class="setup-tile-name">{{ tile.name }}</span>
            <span class="setup-tile-summary">{{ tile.summary }}</span>
          </button>
        </div>
      </section>
      <p v-if="noMatches" class="setup-no-match" role="status">没有匹配的服务商，可以在『自定义』里按协议添加。</p>
    </div>
    <div v-else-if="provider" class="provider-setup-body setup-form-body">
      <ProviderSetupConnection v-model:password="password" v-model:auth-type="authType" v-model:reference="reference" v-model:auth-changed="authChanged" :provider="provider" :document="document" :existing="existing" :custom="customFor(provider)" />
      <ProviderSetupModels v-model:count="modelCount" v-model:valid="modelsValid" :provider="provider" :document="document" :base="base" :existing="existing" :snapshot="snapshot" :fetch="fetch" :auth-type="authType" :password="password" :reference="reference" />
      <ProviderSetupAdvanced :provider="provider" :document="document" :existing="existing" :custom="customFor(provider)" />
    </div>
    <footer class="provider-setup-foot">
      <template v-if="confirming">
        <span class="setup-confirm-text">{{ confirming === 'back' ? '放弃填写并返回？' : '放弃填写？' }}</span>
        <button type="button" data-discard-confirm @click="confirmDiscard">放弃</button>
        <button type="button" data-discard-cancel @click="cancelDiscard">继续编辑</button>
      </template>
      <template v-else>
        <button type="button" :disabled="busy" @click="cancelFooter">取消</button>
        <button v-if="page === 'form' && provider" type="submit" class="primary-action" data-provider-save :disabled="saveDisabled">{{ primaryLabel }}</button>
      </template>
    </footer>
  </div>
</template>
<style scoped>
.provider-setup { flex: 1 1 auto; min-height: 0; display: flex; flex-direction: column; }
.provider-setup-head { flex: none; display: flex; flex-wrap: wrap; align-items: center; gap: 8px 12px; padding: 16px 20px 12px; border-bottom: 1px solid var(--border); }
.provider-setup-head h2 { margin: 0; font-size: 17px; }
.setup-search { flex: 1 1 240px; max-width: 420px; box-sizing: border-box; height: 34px; margin-left: auto; padding: 0 14px; border: 1px solid var(--border); border-radius: 999px; background: var(--panel); color: var(--ink); font: inherit; }
.setup-search:focus { outline: none; border-color: var(--accent-ink); box-shadow: 0 0 0 2px var(--accent-surface); }
.setup-back { flex: none; width: 32px; height: 32px; padding: 0; display: inline-grid; place-items: center; }
.setup-back svg { width: 15px; height: 15px; }
.brand-logo.setup-logo { width: 26px; height: 26px; }
.setup-title { min-width: 0; }
.setup-title p { margin: 2px 0 0; color: var(--muted-text); font-size: 12px; overflow-wrap: anywhere; }
.provider-setup-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; padding: 14px 20px 16px; }
.setup-form-body { display: grid; gap: 18px; }
.setup-grid-body { display: grid; gap: 18px; align-content: start; }
.setup-section { display: grid; gap: 8px; min-width: 0; }
.setup-section-head { display: flex; align-items: baseline; gap: 8px; }
.setup-section-head h3 { margin: 0; font-size: 13px; font-weight: 650; }
.setup-section-hint { font-size: 12.5px; color: var(--muted-text); }
.setup-grid { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 8px; }
.setup-tile { display: grid; grid-template-columns: 28px minmax(0, 1fr); align-items: center; gap: 2px 10px; min-width: 0; padding: 10px 12px; border: 1px solid var(--border); border-radius: 12px; background: var(--panel); color: var(--ink); font: inherit; text-align: left; }
.setup-tile:hover { background: var(--surface); border-color: var(--accent-ink); }
.setup-tile:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 2px; }
.setup-tile--custom { grid-template-columns: minmax(0, 1fr); }
.brand-logo.setup-tile-logo { width: 26px; height: 26px; }
.setup-tile-name { min-width: 0; font-weight: 600; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.setup-tile-summary { grid-column: 1 / -1; font-size: 11.5px; color: var(--muted-text); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.setup-no-match { margin: 0; padding: 10px 12px; border-radius: 8px; background: var(--surface); color: var(--muted-text); font-size: 12.5px; }
.provider-setup-foot { flex: none; display: flex; flex-wrap: wrap; align-items: center; justify-content: flex-end; gap: 8px; padding: 12px 20px; border-top: 1px solid var(--border); }
.setup-confirm-text { margin-right: auto; font-size: 13px; }
@media (max-width: 760px) { .setup-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); } }
@media (max-width: 480px) { .setup-grid { grid-template-columns: minmax(0, 1fr); } .provider-setup-head { padding: 12px 14px 10px; } .provider-setup-body { padding: 12px 14px; } .provider-setup-foot { padding: 10px 14px; } }
@media (pointer: coarse) { .setup-tile, .setup-back, .provider-setup-foot button { min-height: 44px; } }
</style>
