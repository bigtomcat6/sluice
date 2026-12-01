<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, shallowRef, watch } from "vue";
import { invoke } from "@tauri-apps/api/core";
import { sanitize } from "../control/display";
import { describeCode, safeCode } from "../transport/safe-code";
import { decodeSettingsView, type SettingsInspection, type SettingsInvoke, type RouterSource, type SettingsView } from "../transport/settings";
import { useLightweightMode, type LightweightModeController } from "../composables/useLightweightMode";
import { useClientUpdate, type ClientUpdateController } from "../composables/useClientUpdate";
import { useModalFocus } from "../composables/useModalFocus";
import type { ResultSink } from "../composables/useOperationNotice";
import type { Accent, Theme, Density, Motion, Sidebar, Zoom } from "../composables/useAppearance";
import { navPages, pageLabels, type NavPage } from "../navigation";
import PrivacySettings from "../components/PrivacySettings.vue";
import RequestLimitSettings from "../components/RequestLimitSettings.vue";
import NotificationSettings from "../components/NotificationSettings.vue";
import RoutingExtensionSettings from "../components/RoutingExtensionSettings.vue";
import { routingExtensions } from "../control/routing-extensions";
import SegmentedControl from "../components/SegmentedControl.vue";
import CheckRow from "../components/CheckRow.vue";
import type { PrivacyController } from "../composables/usePrivacy";
import type { RequestLimitController } from "../composables/useRequestLimit";
import type { RoutingExtensionController } from "../composables/useRoutingExtensions";
export type SettingsSection = "general" | "privacy" | "advanced";
const props = defineProps<{ disabled?: boolean; privacy?: PrivacyController; requestLimit?: RequestLimitController; routingExt?: RoutingExtensionController; visible?: boolean; settingsInvoke?: SettingsInvoke; clientUpdate?: ClientUpdateController; lightweightMode?: LightweightModeController; pathsLocked?: boolean; results?: ResultSink; appearance?: { theme: Theme; density: Density; motion?: Motion; sidebar?: Sidebar; accent?: Accent; zoom?: Zoom; hiddenPages?: NavPage[]; startPage?: NavPage }; narrow?: boolean; section?: SettingsSection; appVersion?: string; coreVersion?: string }>();
const emit = defineEmits<{ saved: []; saving: [value: boolean]; autoStart: []; services: [] }>();
const call = props.settingsInvoke ?? invoke;
// Native updater commands are read-only here except for the one explicitly
// confirmed install. They run through the same injected IPC seam as settings.
// App owns the controller so an outstanding check and a rejected offer survive
// this page unmounting; a directly mounted page keeps a local test seam.
const clientUpdate = props.clientUpdate ?? useClientUpdate(call);
const updateDialog = ref<HTMLElement | null>(null);
const updateButton = ref<HTMLElement | null>(null);
const settingsRoot = ref<HTMLElement | null>(null);
function closeUpdateDialog() { clientUpdate.cancelInstall(); }
// The controller outlives this page, so a dialog may still be open when the
// page remounts. Only restore to the opener after this page has shown it at
// least once; the closed-on-mount call must not steal focus.
let updateDialogOpened = !!clientUpdate.confirming.value;
watch(() => !!clientUpdate.confirming.value, open => { if (open) updateDialogOpened = true; });
useModalFocus({ open: () => !!clientUpdate.confirming.value, root: updateDialog, onClose: closeUpdateDialog, restoreFocus: () => updateDialogOpened ? updateButton.value : null, fallbackFocus: () => settingsRoot.value });
const updatePrompt = computed(() => clientUpdate.confirming.value?.version ? `更新到 ${sanitize(clientUpdate.confirming.value.version)}？` : "安装这次更新？");
const updateDisabled = computed(() => !!props.disabled || !clientUpdate.idle.value || clientUpdate.progress.value || !!clientUpdate.confirming.value || clientUpdate.status.value?.state === "disabled");
const updateButtonText = computed(() => clientUpdate.action.value === "install" ? "正在开始安装…" : clientUpdate.action.value === "authorize" ? "等待授权…" : clientUpdate.action.value === "check" ? "正在检查…" : "更新 Sluice");
const updateStatusText = computed(() => {
  if (clientUpdate.loading.value) return "正在读取更新状态…";
  const value = clientUpdate.status.value;
  if (!value) return "更新状态不可用。";
  const version = value.version ? ` ${sanitize(value.version)}` : "";
  switch (value.state) {
    case "disabled": return "这个 App 构建未启用应用内更新。";
    case "authorization_required": return "需要完成本机授权；点「更新 Sluice」打开本机输入。";
    case "current": return clientUpdate.checked.value ? `已是最新版本${version}。` : "尚未检查更新。";
    case "available": return `可更新到${version || "新版本"}。`;
    case "installing": return "正在下载并安装更新…";
    case "restart_pending": return "更新已安装，等待 App 重启后生效。";
    case "activated": return `原生已确认新版本正在运行${value.version ? `：${sanitize(value.version)}` : "。"}`;
    case "recovery_required": return "上次更新需要恢复；尚未确认新版本正在运行。";
    case "error": return "更新操作失败；请重新检查。";
  }
});
const updateCoreText = computed(() => {
  switch (clientUpdate.status.value?.core) {
    case "waiting_idle": return "内置 Core：正在等待空闲后切换。";
    case "switching": return "内置 Core：正在切换。";
    case "updated": return "内置 Core：已更新。";
    case "unchanged": return "内置 Core：未更换。";
    case "failed": return "内置 Core：更新失败。";
    default: return "";
  }
});
const section = ref<SettingsSection>(props.section ?? "general");
const sectionOptions = [{ value: "general", label: "通用" }, { value: "privacy", label: "隐私" }, { value: "advanced", label: "高级" }];
// Appearance is a local UI preference, not native settings: each choice writes
// the shared reactive object directly so App's sidebar and zoom follow live.
const accentOptions = [
  { value: "indigo", label: "靛蓝", swatch: "--accent-indigo-ink" },
  { value: "blue", label: "蓝", swatch: "--accent-blue-ink" },
  { value: "teal", label: "青绿", swatch: "--accent-teal-ink" },
  { value: "orange", label: "橙", swatch: "--accent-orange-ink" },
  { value: "rose", label: "玫红", swatch: "--accent-rose-ink" },
  { value: "graphite", label: "石墨", swatch: "--accent-graphite-ink" },
];
const zoomOptions = [{ value: "0.9", label: "90%" }, { value: "1", label: "100%" }, { value: "1.1", label: "110%" }, { value: "1.25", label: "125%" }];
const sidebarOptions = [{ value: "expanded", label: "展开" }, { value: "collapsed", label: "收起" }];
const visiblePages = computed(() => navPages.filter(name => !(props.appearance?.hiddenPages ?? []).includes(name)));
const onlyVisiblePage = computed(() => visiblePages.value.length === 1 ? visiblePages.value[0] : undefined);
const startPage = computed({
  get: () => { const current = props.appearance?.startPage ?? "路由"; return visiblePages.value.includes(current) ? current : visiblePages.value[0] ?? "路由"; },
  set: (value: string) => { if (props.appearance) props.appearance.startPage = value as NavPage; },
});
const accent = computed({ get: () => props.appearance?.accent ?? "indigo", set: (value: string) => { if (props.appearance) props.appearance.accent = value as Accent; } });
const zoom = computed({ get: () => String(props.appearance?.zoom ?? 1), set: (value: string) => { if (props.appearance) props.appearance.zoom = Number(value) as Zoom; } });
const sidebar = computed({ get: () => props.appearance?.sidebar ?? "expanded", set: (value: string) => { if (props.appearance) props.appearance.sidebar = value as Sidebar; } });
function toggleVisiblePage(name: NavPage, checked: boolean) {
  const appearance = props.appearance;
  if (!appearance) return;
  const current = appearance.hiddenPages ?? [];
  const hidden = checked ? current.filter(page => page !== name) : [...new Set([...current, name])];
  if (hidden.length === navPages.length) return;
  appearance.hiddenPages = hidden;
}
const routerSource = ref<RouterSource>("bundled");
const routerPath = ref(""), configPath = ref(""), stateDir = ref("");
const autoStartCore = ref(false), autoStartBusy = ref(false), autoStartError = ref("");
const { enabled: lightweightMode, ready: lightweightReady, busy: lightweightBusy, error: lightweightError, load: loadLightweightMode, save: saveLightweightMode } = props.lightweightMode ?? useLightweightMode(call);
const expectedRevision = ref<string | null>(null);
const saved = shallowRef<SettingsView["settings"] | null>(null);
const autostart = ref(false),autostartBusy=ref(false),autostartError=ref("");
async function toggleAutostart(event:Event){const input=event.target as HTMLInputElement;if(props.disabled){input.checked=autostart.value;return;}autostartBusy.value=true;autostartError.value="";try{const actual=await call("autostart_set",{enabled:input.checked});if(typeof actual!=="boolean")throw new Error();if(active)autostart.value=actual;}catch{try{const actual=await call("autostart_status");if(active&&typeof actual==="boolean")autostart.value=actual;}catch{/* Keep the last verified state. */}if(active)autostartError.value="登录项操作失败，请核对实际状态";}finally{if(active){input.checked=autostart.value;autostartBusy.value=false;}}}
const inspection = shallowRef<SettingsInspection | null>(null);
const busy = ref(true), loadError = ref("");
let active = true;
onUnmounted(() => { active = false; props.requestLimit?.discard(); });
// One immutable edit basis: these fields and the revision they were observed
// with always move together, never one without the other.
function applyEditBasis(view: SettingsView) {
  const s = view.settings;
  saved.value = s;
  routerSource.value = s.router_source; routerPath.value = s.router_path; configPath.value = s.config_path ?? ""; stateDir.value = s.state_dir ?? "";
  autoStartCore.value = s.auto_start_core;
  expectedRevision.value = view.authority_revision;
}
const advancedDirty = computed(() => {
  const s = saved.value;
  if (!s) return false;
  return routerSource.value !== s.router_source
    || routerSource.value !== "bundled" && routerPath.value !== s.router_path
    || configPath.value !== (s.config_path ?? "") || stateDir.value !== (s.state_dir ?? "");
});
const requestSaving = computed(() => !!props.requestLimit?.busy.value);
const privacyAllowsMedia = computed(() => props.privacy?.draft.value?.allow_opaque_media === true);
watch(requestSaving, value => emit("saving", value), { immediate: true, flush: "sync" });
defineExpose({ hasUnsaved: () => advancedDirty.value || !!props.privacy?.dirty.value || !!props.requestLimit?.dirty.value || !!props.routingExt?.dirty.value });
async function inspect() {
  const result = await call("settings_inspect") as SettingsInspection;
  if (active) inspection.value = result;
}
onMounted(async () => {
  props.clientUpdate?.refreshAfterStartupTimeout();
  void loadLightweightMode();
  void call("autostart_status").then(value=>{if(active&&typeof value==="boolean")autostart.value=value;}).catch(()=>{if(active)autostartError.value="无法读取登录项状态";});
  try {
    const view = decodeSettingsView(await call("settings_get"));
    if (!active) return;
    applyEditBasis(view);
    await inspect();
    if (active && inspection.value?.config_error && !props.section) section.value = "advanced";
  } catch (error) { if (active) { loadError.value = `读取设置失败：${safeCode(error)}`; if (!props.section) section.value = "advanced"; } }
  finally { if (active) busy.value = false; }
});
async function refreshBasis() {
  const view = decodeSettingsView(await call("settings_get"));
  if (active) applyEditBasis(view);
}
// Written alone from the saved copy, so it never publishes an advanced draft
// and never reconnects. Only a path change is restricted while Core is running.
async function toggleAutoStartCore(event: Event) {
  const input = event.target as HTMLInputElement, s = saved.value;
  if (!s || props.disabled || busy.value || autoStartBusy.value || requestSaving.value || advancedDirty.value) { input.checked = autoStartCore.value; return; }
  autoStartBusy.value = true; autoStartError.value = ""; emit("saving", true);
  try {
    await call("settings_set", { settings: { router_source: s.router_source, router_path: s.router_source === "bundled" ? "" : s.router_path, config_path: s.config_path, state_dir: s.state_dir, auto_start_core: input.checked }, ...(expectedRevision.value ? { expected_revision: expectedRevision.value } : {}) });
    if (!active) return;
    await refreshBasis();
    if (active) emit("autoStart");
  } catch (error) {
    if (active) autoStartError.value = `没有保存：${safeCode(error)}`;
    try { await refreshBasis(); } catch { /* Keep the whole previous basis. */ }
  } finally {
    if (active) { input.checked = autoStartCore.value; autoStartBusy.value = false; emit("saving", false); }
  }
}
function toggleLightweightMode(event: Event) {
  const input = event.target as HTMLInputElement;
  const enabled = input.checked;
  input.checked = lightweightMode.value;
  if (!props.disabled) void saveLightweightMode(enabled);
}
async function save() {
  if (busy.value || autoStartBusy.value || requestSaving.value || props.disabled) return;
  const result = props.results?.begin();
  busy.value = true; loadError.value = ""; emit("saving", true);
  try {
    await call("settings_set", { settings: { router_source: routerSource.value, router_path: routerSource.value === "bundled" ? "" : routerPath.value, config_path: configPath.value || null, state_dir: stateDir.value || null, auto_start_core: autoStartCore.value }, ...(expectedRevision.value ? { expected_revision: expectedRevision.value } : {}) });
    if (!active) return;
    emit("saved");
    try {
      // Adopt the manager's refreshed view as one whole basis. Never keep the
      // submitted fields while taking only the newer revision.
      await refreshBasis();
    } catch { /* Successful save but no refreshed basis: keep the whole old one. */ }
    await inspect();
    if (active) result?.success("设置已保存");
  } catch (error) { if (active) result?.error(`设置操作失败：${describeCode(error)}`); }
  finally { if (active) { busy.value = false; emit("saving", false); } }
}
const pick = (value: string) => { section.value = value as SettingsSection; };
</script>
<template>
  <section ref="settingsRoot" class="settings-page"><div class="page-heading settings-heading"><h1>设置</h1><SegmentedControl :model-value="section" :options="sectionOptions" label="设置分区" @update:model-value="pick" /></div>
    <div v-show="section === 'general'" data-settings-section="general">
      <section v-if="appearance" class="settings-group"><h2>外观</h2><label class="setting-row"><span>界面主题</span><select v-model="appearance.theme" aria-label="界面主题"><option value="system">跟随系统</option><option value="light">浅色</option><option value="dark">深色</option></select></label><div class="setting-row"><span>强调色</span><SegmentedControl v-model="accent" :options="accentOptions" label="强调色" size="sm" data-settings-accent /></div><div class="setting-row"><span>界面缩放</span><SegmentedControl v-model="zoom" :options="zoomOptions" label="界面缩放" size="sm" data-settings-zoom /></div><label class="setting-row"><span>列表间距</span><select v-model="appearance.density" aria-label="列表间距"><option value="comfortable">舒适</option><option value="compact">紧凑</option></select></label><label v-if="appearance.motion" class="setting-row"><span>减少动态效果<small>开启后切换页面、弹窗等不再播放动画</small></span><select v-model="appearance.motion" aria-label="减少动态效果"><option value="system">跟随系统</option><option value="reduce">开启</option></select></label></section>
      <section v-if="appearance" class="settings-group"><h2>侧栏</h2>
        <div class="setting-row"><span>默认状态</span><span class="setting-control"><small>快捷键 ⌃⌘S</small><SegmentedControl v-model="sidebar" :options="sidebarOptions" label="侧栏默认状态" size="sm" /></span></div>
        <p v-if="narrow" class="supporting" data-settings-sidebar-narrow>窗口较窄时总是收起</p>
        <div class="setting-row setting-row-stack"><span>显示的页面<small>设置和服务始终显示</small></span><div class="settings-nav-pages"><CheckRow v-for="name in navPages" :key="name" :model-value="!(appearance.hiddenPages ?? []).includes(name)" :title="pageLabels[name]" :disabled="name === onlyVisiblePage" :hint="name === onlyVisiblePage ? '至少保留一个页面' : undefined" :data-settings-nav-page="name" @update:model-value="checked => toggleVisiblePage(name, checked)" /></div></div>
        <label class="setting-row"><span>打开时显示</span><select v-model="startPage" aria-label="打开时显示"><option v-for="name in visiblePages" :key="name" :value="name">{{ pageLabels[name] }}</option></select></label>
        <p class="supporting">下次打开时生效</p>
      </section>
      <section class="settings-group"><h2>启动</h2>
        <CheckRow name="autostart" :model-value="autostart" :disabled="autostartBusy || disabled" title="登录时打开 Sluice" description="只显示菜单栏" @change="toggleAutostart" />
        <p v-if="autostartError" class="warning" role="status">{{ autostartError }}</p>
        <CheckRow name="auto_start_core" :model-value="autoStartCore" :disabled="disabled || busy || autoStartBusy || requestSaving || advancedDirty" title="打开时自动启动 Core" :description="advancedDirty ? '先保存或放弃高级设置' : '只在首次连接确认不可达时尝试一次'" @change="toggleAutoStartCore" />
        <p v-if="autoStartError" class="warning" role="status" data-auto-start-error>{{ autoStartError }}</p>
        <CheckRow name="lightweight_mode" :model-value="lightweightMode" :disabled="disabled || !lightweightReady || lightweightBusy" title="轻量模式" description="开启后关闭窗口会退出桌面 App（包括菜单栏图标），Router 继续运行；再次正常打开 App 会重新连接。默认关闭。" @change="toggleLightweightMode" />
        <p v-if="lightweightError" class="warning" role="status" data-lightweight-error>{{ lightweightError }}</p>
      </section>
      <RequestLimitSettings v-if="requestLimit" :controller="requestLimit" :disabled="disabled || busy || autoStartBusy" />
      <NotificationSettings v-if="routingExtensions.quota_expiring" :invoke="settingsInvoke" :disabled="disabled || busy || autoStartBusy" />
      <section class="settings-group"><h2>关于</h2>
        <div class="setting-row" data-settings-about><span>版本<small>App {{ sanitize(appVersion ?? '未知') }} · Core {{ sanitize(coreVersion ?? '未连接') }}</small></span><button ref="updateButton" type="button" data-settings-updates :disabled="updateDisabled" @click="clientUpdate.begin">{{ updateButtonText }}</button></div>
        <p class="supporting" role="status" aria-live="polite" data-client-update-status>{{ updateStatusText }}</p>
        <p v-if="clientUpdate.failure.value" class="warning" role="status" data-client-update-error>{{ clientUpdate.failure.value }}</p>
        <p v-if="updateCoreText" class="supporting" role="status" data-client-update-core>{{ updateCoreText }}</p>
        <div class="setting-row"><span>服务状态、诊断与日志</span><button type="button" data-settings-services @click="emit('services')">打开服务页</button></div>
      </section>
    </div>
    <div v-show="section === 'privacy'" data-settings-section="privacy">
      <PrivacySettings v-if="privacy" :controller="privacy" :visible="visible ?? true" :disabled="disabled || busy" />
    </div>
    <div v-show="section === 'advanced'" data-settings-section="advanced">
      <form class="settings-group" @submit.prevent="save"><fieldset :disabled="busy || disabled || autoStartBusy || requestSaving">
        <label>Core 来源<select v-model="routerSource" name="router_source"><option value="bundled">使用 App 内置 Core</option><option value="custom">自定义 Core</option></select></label>
        <label v-if="routerSource === 'custom'">router 可执行路径<input v-model="routerPath" name="router_path" placeholder="绝对路径"></label>
        <div class="settings-paths">
          <label>config 路径<input v-model="configPath" :disabled="pathsLocked" name="config_path" placeholder="留空使用 Core 默认路径"></label>
          <label>state 目录<input v-model="stateDir" :disabled="pathsLocked" name="state_dir" placeholder="留空使用 Core 默认路径"></label>
        </div>
        <p v-if="pathsLocked" class="supporting">请先停止 Core，再修改 config 和 state 路径。</p>
        <p v-if="inspection?.config_error" class="warning" role="status">配置问题：{{ safeCode(inspection.config_error) }}</p>
        <button class="primary-action" type="submit">保存并重连</button>
      </fieldset></form>
      <RoutingExtensionSettings v-if="routingExt" :controller="routingExt" :disabled="disabled || busy || autoStartBusy" :privacy-allowed="privacyAllowsMedia" @privacy="section = 'privacy'" />
      <p v-if="loadError" class="warning" role="status">{{ loadError }}</p>
    </div>
    <div v-if="clientUpdate.confirming.value" class="modal-backdrop">
      <div ref="updateDialog" class="confirmation card" role="dialog" aria-modal="true" aria-label="确认更新 Sluice" tabindex="-1" data-client-update-confirm>
        <p>{{ updatePrompt }}安装后 App 会重启并核对新版本；如当前运行的是符合条件的 App 内置 Core，更新后会在空闲时切换，届时服务可能短暂中断。</p>
        <button type="button" data-client-update-install :disabled="clientUpdate.busy.value" @click="clientUpdate.confirmInstall">安装更新</button>
        <button type="button" data-client-update-cancel :disabled="clientUpdate.busy.value" @click="clientUpdate.cancelInstall">取消</button>
      </div>
    </div>
  </section>
</template>
<style scoped>
.settings-heading { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 10px 16px; }
.settings-heading h1 { margin: 0; }
.setting-row-stack { align-items: flex-start; }
.setting-control { display: grid; justify-items: end; gap: 2px; }
.settings-nav-pages { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 2px 18px; min-width: 0; }
</style>
