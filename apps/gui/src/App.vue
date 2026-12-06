<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, shallowRef, watch } from "vue";
import { displayPath, sanitize, serviceLightSentences } from "./control/display";
import { CORE_BUILD } from "./control/build-info";
import { checkCoreCompatibility } from "./control/api/decode";
import { createTauriFetch } from "./transport/tauri-fetch";
import type { SettingsInvoke } from "./transport/settings";
import { useConnection } from "./composables/useConnection";
import { useSelection } from "./composables/useSelection";
import { useManagedCore } from "./composables/useManagedCore";
import { coreIpc as defaultCoreIpc } from "./transport/core";
import { useCore } from "./composables/useCore";
import type { CoreIpc } from "./transport/core";
import type { TrayIpc, TrayModel } from "./transport/tray";
import { useTray } from "./composables/useTray";
import Routes from "./pages/Routes.vue";
import Providers from "./pages/Providers.vue";
import Models from "./pages/Models.vue";
import ModelImportDrawer from "./components/ModelImportDrawer.vue";
import ConfigEditor from "./components/ConfigEditor.vue";
import AppDialog from "./components/AppDialog.vue";
import { useConfiguration, type ConfigEditorSession } from "./composables/useConfiguration";
import { useRequestLimit } from "./composables/useRequestLimit";
import { useRoutingExtensions } from "./composables/useRoutingExtensions";
import { useLightweightMode } from "./composables/useLightweightMode";
import { useClientUpdate } from "./composables/useClientUpdate";
import { modalTabTarget } from "./composables/useModalFocus";
import { useRouteDraft } from "./composables/useRouteDraft";
import { usePolicyDraft } from "./composables/usePolicyDraft";
import { createCoreToolsIpc, type CoreToolsIpc } from "./transport/core-tools";
import LiveRouting from "./pages/LiveRouting.vue";
import { nativeOpenActivation, type OpenActivation } from "./transport/quota-open";
import Usage from "./pages/Usage.vue";
import { useUsage } from "./composables/useUsage";
import { useUsageExport } from "./composables/useUsageExport";
import Settings, { type SettingsSection } from "./pages/Settings.vue";
import Services from "./pages/Services.vue";
import CoreService from "./components/CoreService.vue";
import CoreDiagnostics from "./components/CoreDiagnostics.vue";
import Applications from "./pages/Applications.vue";
import OpenCodeConfig from "./pages/OpenCodeConfig.vue";
import NavigationIcon from "./components/NavigationIcon.vue";
import ServiceStatus from "./components/ServiceStatus.vue";
import { useAppearance, type Zoom } from "./composables/useAppearance";
import { navGroups, navPages, pageLabels, type AppPage, type NavPage } from "./navigation";
import { getCurrentWebview } from "@tauri-apps/api/webview";
import { listen } from "@tauri-apps/api/event";
import { useProcessStatus } from "./composables/useProcessStatus";
import "./tokens.css";
import "./workspace.css";
import "./workspace-theme.css";
import "./motion.css";
import { useServices, serviceLights } from "./composables/useServices";
import { useOpenCodeConfig } from "./composables/useOpenCodeConfig";
import { useRouteProtocols } from "./composables/useRouteProtocols";
import { useOpenCodeQuota } from "./composables/useOpenCodeQuota";
import { invoke } from "@tauri-apps/api/core";
import { useOperationNotice } from "./composables/useOperationNotice";
import { useNavHighlight } from "./composables/useNavHighlight";
import { notePress } from "./motion";
import { usePrivacy } from "./composables/usePrivacy";
import { useMasking } from "./composables/useMasking";
import Masking from "./pages/Masking.vue";
import { bindPrivacyProbe } from "./dev/privacy-probe";
import { createNativeManagedService, type ManagedNativeService } from "./transport/managed";
const props = defineProps<{ transport?: ReturnType<typeof createTauriFetch>; settingsInvoke?: SettingsInvoke; coreIpc?: CoreIpc; trayIpc?: TrayIpc; coreToolsIpc?: CoreToolsIpc; quotaOpen?: OpenActivation; managedNative?: ManagedNativeService; webviewZoom?: (factor: number) => Promise<void> }>();
const transport = props.transport ?? createTauriFetch();
// Native opener is injected once; the provider page calls it only from a user
// click, never from a poll or state change.
const openQuotaActivation = props.quotaOpen ?? nativeOpenActivation;
const nativeIpc = props.coreIpc ?? defaultCoreIpc;
const managedNative = props.managedNative ?? createNativeManagedService();
// Explicitly supplied pre-manager adapters retain their old strict API path.
// Production's native adapter always provides the managed policy getter.
const nativeTrial = (window as Window & { __privacyTrial?: { nonce?: unknown; document?: unknown } }).__privacyTrial;
const privacyTrial = (import.meta.env.DEV || import.meta.env.VITE_PRIVACY_NATIVE === "1") && typeof nativeTrial?.nonce === "string" && /^[a-f0-9]{32}$/.test(nativeTrial.nonce) && nativeTrial.document === 1;
// The owned C4 trial runs no manager (GUI_C4_TRIAL_ROOT skips its startup); its Core is reached directly.
const c4Trial = import.meta.env.VITE_C4_TRIAL === "1";
const managed = nativeIpc.manager && !privacyTrial && !c4Trial ? useManagedCore({ ...nativeIpc.manager, reconnect: () => controller.reconnectIfWanted() }) : undefined;
const { controller, state, snapshot, businessFetch } = useConnection({ fetch: transport.fetch, ...(managed ? { compatibilityPolicy: managed.compatibilityPolicy, compatibilityGeneration: () => managed.generation.value } : {}) });
const notices = useOperationNotice();
const privacy = usePrivacy(state, businessFetch, notices);
const masking = useMasking(state, businessFetch, notices);
if (import.meta.env.DEV || import.meta.env.VITE_PRIVACY_NATIVE === "1") bindPrivacyProbe(privacy,masking,state,()=>controller.disconnect());
const privacyVisible = ref(typeof document === "undefined" || document.visibilityState !== "hidden");
const updatePrivacyVisibility = () => { privacyVisible.value = document.visibilityState !== "hidden"; };
document.addEventListener("visibilitychange", updatePrivacyVisibility);
watch(privacyVisible, visible => { if (!visible) masking.close(); }, { flush: "sync" });
onUnmounted(() => document.removeEventListener("visibilitychange", updatePrivacyVisibility));
const { current: notice } = notices;
const config = useConfiguration(state, businessFetch, notices);
const requestLimit = useRequestLimit(state, config, businessFetch, notices);
const routingExt = useRoutingExtensions(state, config, businessFetch, notices);
const selection = useSelection(state, controller, config, notices);
const { pending, prompt, blockedReason } = selection;
const { document: configDocument, currentDocument, editor, busy: configBusy, message: configMessage, available: configAvailable } = config;
const routes = useRouteDraft(state, config, businessFetch, notices);
const { edit: routeEdit, busy: routeBusy, document: routeDocument } = routes;
const policy = usePolicyDraft(state, config, businessFetch, notices);
const { session: groupSession, busy: groupBusy } = policy;
// Page zoom is native and cosmetic; a browser or test page has no WebView to
// zoom, so its failure is swallowed rather than blocking appearance settings.
const webviewZoom = props.webviewZoom ?? (async (factor: number) => { try { await getCurrentWebview().setZoom(factor); } catch { /* no native host */ } });
const appearance = useAppearance({ setZoom: webviewZoom });
// Hiding a page only removes its sidebar row; in-page jumps may still open it.
const groups = computed(() => navGroups.map(group => ({ label: group.label, pages: group.pages.filter(name => !appearance.hiddenPages.includes(name)) })).filter(group => group.pages.length > 0));
const visiblePages = computed(() => navPages.filter(name => !appearance.hiddenPages.includes(name)));
const startPage: NavPage = appearance.hiddenPages.includes(appearance.startPage) ? visiblePages.value[0] ?? "路由" : appearance.startPage;
const page = ref<AppPage>(startPage);
const usageUsdIntent = ref(false);
let unlistenReminder: (() => void) | undefined;
watch(page, notices.pageChanged, { flush: "sync" });
const navGroupsEl = ref<HTMLElement | null>(null);
useNavHighlight(navGroupsEl, page);
// The press a dialog grows from is recorded in the capture phase, before a
// button's own click can change which dialog is open.
const notePointer = (event: PointerEvent) => notePress(event);
document.addEventListener("pointerdown", notePointer, true);
onUnmounted(() => document.removeEventListener("pointerdown", notePointer, true));
const settingsPage = ref<InstanceType<typeof Settings> | null>(null);
const settingsSection = ref<SettingsSection | undefined>();
const lightweightMode = useLightweightMode(props.settingsInvoke ?? invoke);
// Root ownership keeps an outstanding updater check, its offer and a rejected
// offer across Settings mounting and unmounting. The controller only performs
// the same read-only status polling as before; no Settings page is required.
const clientUpdate = useClientUpdate(props.settingsInvoke ?? invoke);
const pageConfirmation = shallowRef<{ target: AppPage; resolve: (value: boolean) => void } | null>(null);
// Every in-app page change passes here. Hiding the window is separate: it clears
// privacy drafts immediately and never asks.
function requestPage(target: AppPage): Promise<boolean> {
  if (page.value === target) return Promise.resolve(true);
  if (page.value !== "设置" || !settingsPage.value?.hasUnsaved()) { page.value = target; return Promise.resolve(true); }
  if (pageConfirmation.value) return Promise.resolve(false);
  return new Promise<boolean>(resolve => { pageConfirmation.value = { target, resolve }; });
}
function answerPageConfirmation(value: boolean) {
  const pending = pageConfirmation.value;
  if (!pending) return;
  pageConfirmation.value = null;
  if (value) page.value = pending.target;
  pending.resolve(value);
}
function openSettings(section?: SettingsSection) { settingsSection.value = section; void requestPage("设置"); }
// Filters, the read list and a running export outlive the Usage page itself.
const usageConnected = computed(() => state.value.phase === "connected" && !state.value.stale);
const usage = useUsage(snapshot, computed(() => page.value === "运行状态" && usageConnected.value), transport.fetch);
const usageExport = useUsageExport(usage, snapshot, usageConnected);
const tools = props.coreToolsIpc ?? createCoreToolsIpc();
const toolModal = ref<"migration" | "fragment" | null>(null), toolsBusy = ref(false), migrationNeeded = ref(false), fragment = ref("");
let toolActive = true, migrationCheck = 0;
onUnmounted(() => { toolActive = false; migrationCheck++; fragment.value = ""; });
const settingsSaving = ref(false);
const groupWriteBlocked = computed(() => groupBusy.value || !!groupSession.value);
// A policy draft is re-projected onto the reloaded document, so only its pending write blocks reconnect.
const reconnectBlocked = computed(() => masking.busy.value || privacy.busy.value || settingsSaving.value || routeBusy.value || groupBusy.value || !!routeEdit.value || toolsBusy.value || services.busy.value || !!services.preview.value || selection.unpinning.value);
const reconnectNow = () => { if (coreState.value?.kind !== "stopping" && !coreState.value?.quit_requested) { controller.disconnect(); controller.start(); } };
const reconnect = () => { if (!reconnectBlocked.value) reconnectNow(); };
const lifecycleLocked = computed(() => masking.busy.value || privacy.busy.value || settingsSaving.value || configBusy.value || routeBusy.value || groupBusy.value || toolsBusy.value || services.busy.value || !!services.preview.value || selection.unpinning.value);
const core = useCore(computed(() => state.value.phase === "connected" && !state.value.stale), lifecycleLocked, () => { if (!managed) reconnect(); else if (!reconnectBlocked.value && coreState.value?.kind !== "stopping") controller.reconnectIfWanted(); }, props.coreIpc, props.settingsInvoke, snapshot, managed, () => guiExitBlocked.value);
const services = useServices(snapshot,computed(()=>state.value.phase==="connected"),computed(()=>page.value==="服务"||page.value==="应用连接"),props.coreIpc?.invoke, businessFetch);
const settingsCall = props.settingsInvoke ?? props.coreIpc?.invoke ?? invoke;
const inspectSettings = () => settingsCall("settings_inspect");
const openCodeEditor = useOpenCodeConfig(services, settingsCall);
// The route page reads the saved OpenCode route protocols without moving the
// shared editor target, so it cannot wake the quota auto-switch reader.
const routeProtocols = useRouteProtocols(page, settingsCall);
const openCodeTargetKey = computed(() => {
  const target = services.editorTarget.value;
  return target ? `${target.path}|${target.generation}` : null;
});
const openCodeQuota = useOpenCodeQuota({
  connection: state,
  targetKey: openCodeTargetKey,
  targetPath: computed(() => services.editorTarget.value?.path ?? null),
  call: settingsCall,
  onSwitched: (agentId, result) => {
    const current = openCodeEditor.projection.value;
    if (result.projection && current?.target.path === result.projection.target.path) {
      openCodeEditor.applyAutoSwitch(result.projection, agentId);
    } else {
      void openCodeEditor.load();
    }
  },
});
async function commitOpenCodeEditor(): Promise<boolean> {
  const previous = openCodeEditor.previousSubscriptions();
  const saved = await openCodeEditor.commit();
  if (saved) {
    await openCodeQuota.rememberPrevious(previous);
    await openCodeQuota.load();
  }
  return saved;
}
const targetConfirmation = shallowRef<{ resolve: (value: boolean) => void } | null>(null);
function answerTargetConfirmation(value: boolean) {
  const pending = targetConfirmation.value;
  if (!pending) return;
  targetConfirmation.value = null;
  pending.resolve(value);
}
async function confirmTargetDiscard(): Promise<boolean> {
  if (!openCodeEditor.hasDraft()) return true;
  if (targetConfirmation.value) return false;
  return new Promise<boolean>(resolve => { targetConfirmation.value = { resolve }; });
}
services.setTargetGuard(confirmTargetDiscard);
onUnmounted(() => { answerTargetConfirmation(false); answerPageConfirmation(false); openCodeEditor.setActive(false); });
const { state: coreState, confirmation: coreConfirmation, busy: coreBusy, message: coreMessage, routerReady, pathsLocked, label: coreLabel, canStart, canForce, showStart, showStop, showLogs, waitingQuit, prompt: corePrompt, log: coreLog, logError } = core;
const coreDisplayLabel = computed(() => {
  if (!managed?.snapshot.value?.native_seam) return coreLabel.value;
  const observation = managed.snapshot.value;
  if (!managed.actionFresh() || !observation.connected || !observation.core.connected) return "Core 状态未知（管理观测不可用或已过期）";
  if (observation.core.kind === "stopping") return "停止中，等待进行中的请求…";
  return observation.status?.core.state === "verified" ? "运行中（已验证，启动来源未知）" : observation.status?.core.state === "absent" ? "未运行" : "Core 身份未验证";
});
const lights = computed(()=>serviceLights(snapshot.value,state.value.phase==="connected",coreDisplayLabel.value,!!coreState.value,services.check.value,core.managing.value));
const lightSentences = computed(() => serviceLightSentences(coreDisplayLabel.value, snapshot.value?.providers ?? null, state.value.phase === "connected", services.check.value?.state));
const { coreBytes: coreMemory, privacyRunning, privacyBytes: privacyMemory } = useProcessStatus(state, businessFetch);
// Our long-lived SSE must not consume Core's 30-second HTTP drain window.
watch([() => coreState.value?.kind, core.managing, () => managed?.compatibilityPolicy()], ([kind, managing, policy]) => {
  if (kind === "stopping" || managing) controller.suspend();
  else if (kind === "running" && (!managed || managed.snapshot.value?.connected && managed.snapshot.value.core.connected && policy)) controller.resume();
}, {flush:"sync"});
const modalKind = computed(() => coreConfirmation.value ? "core" : targetConfirmation.value ? "target" : pageConfirmation.value ? "page" : editor.value ? "config" : pending.value ? "selection" : toolModal.value ? "tool" : openCodeEditor.preview.value ? "opencode-editor" : services.preview.value ? "opencode" : null);
const modal = computed(() => modalKind.value !== null);
const sidebarEl = ref<HTMLElement | null>(null);
const sidebarQuery = typeof window !== "undefined" && typeof window.matchMedia === "function" ? window.matchMedia("(max-width: 700px)") : undefined;
const narrow = ref(!!sidebarQuery?.matches);
const collapsed = computed(() => appearance.sidebar === "collapsed" || narrow.value);
const sidebarToggleDisabled = computed(() => settingsSaving.value || modal.value || !!routeEdit.value || narrow.value);
const sidebarReady = ref(false);
const workspaceScrolled = ref(false);
const sidebarTip = ref<{ label: string; left: number; top: number } | null>(null);
let sidebarTipTimer: ReturnType<typeof setTimeout> | undefined;
let sidebarTipEntry: HTMLElement | null = null;
let sidebarReadyFrame = 0;
function requestFrame(callback: () => void) {
  return typeof requestAnimationFrame === "function" ? requestAnimationFrame(callback) : window.setTimeout(callback, 0);
}
function cancelFrame(id: number) {
  if (typeof cancelAnimationFrame === "function") cancelAnimationFrame(id);
  else window.clearTimeout(id);
}
function sidebarEntry(target: EventTarget | null): HTMLElement | null {
  const node = target instanceof Element ? target : null;
  const entry = node?.closest<HTMLElement>("[data-page]");
  return entry && sidebarEl.value?.contains(entry) ? entry : null;
}
function sidebarLabel(entry: HTMLElement): string {
  const name = entry.dataset.page as keyof typeof pageLabels | undefined;
  return (name && pageLabels[name]) || entry.getAttribute("aria-label") || "";
}
function clearSidebarTip() {
  if (sidebarTipTimer) clearTimeout(sidebarTipTimer);
  sidebarTipTimer = undefined;
  sidebarTipEntry = null;
  sidebarTip.value = null;
}
function scheduleSidebarTip(entry: HTMLElement) {
  if (!collapsed.value || sidebarTipEntry === entry) return;
  clearSidebarTip();
  sidebarTipEntry = entry;
  sidebarTipTimer = setTimeout(() => {
    sidebarTipTimer = undefined;
    if (!collapsed.value) return;
    const rect = entry.getBoundingClientRect();
    sidebarTip.value = { label: sidebarLabel(entry), left: rect.right + 8, top: rect.top + rect.height / 2 };
  }, 300);
}
function sidebarPointerOver(event: MouseEvent) {
  const entry = sidebarEntry(event.target);
  if (entry) scheduleSidebarTip(entry);
}
function sidebarPointerOut(event: MouseEvent) {
  const entry = sidebarEntry(event.target);
  if (!entry || entry !== sidebarTipEntry) return;
  const next = event.relatedTarget as Node | null;
  if (next && entry.contains(next)) return;
  clearSidebarTip();
}
function sidebarFocusIn(event: FocusEvent) {
  const entry = sidebarEntry(event.target);
  if (entry) scheduleSidebarTip(entry);
}
function sidebarFocusOut(event: FocusEvent) {
  const entry = sidebarEntry(event.target);
  if (!entry || entry !== sidebarTipEntry) return;
  const next = event.relatedTarget as Node | null;
  if (next && entry.contains(next)) return;
  clearSidebarTip();
}
function toggleSidebar() {
  if (sidebarToggleDisabled.value) return;
  appearance.sidebar = collapsed.value ? "expanded" : "collapsed";
}
// One listener owns both window shortcuts. Zoom tiers match the settings
// control and always prevent the WebView's default key handling.
const ZOOMS: readonly Zoom[] = [0.9, 1, 1.1, 1.25];
function zoomTier(step: -1 | 1) {
  const index = ZOOMS.indexOf(appearance.zoom);
  return ZOOMS[Math.max(0, Math.min(ZOOMS.length - 1, index + step))] ?? appearance.zoom;
}
function shortcutKey(event: KeyboardEvent) {
  if (event.ctrlKey && event.metaKey && !event.shiftKey && !event.altKey && event.code === "KeyS") {
    if (sidebarToggleDisabled.value) return;
    event.preventDefault();
    toggleSidebar();
    return;
  }
  if (!event.metaKey || event.ctrlKey || event.altKey) return;
  if (event.key === "=" || event.key === "+") {
    event.preventDefault();
    appearance.zoom = zoomTier(1);
  } else if (event.key === "-") {
    event.preventDefault();
    appearance.zoom = zoomTier(-1);
  } else if (event.key === "0") {
    event.preventDefault();
    appearance.zoom = 1;
  }
}
function onSidebarMediaChange() { narrow.value = !!sidebarQuery?.matches; }
function onWorkspaceScroll() {
  workspaceScrolled.value = (document.scrollingElement?.scrollTop ?? window.scrollY) > 0;
  clearSidebarTip();
}
onMounted(() => {
  void listen("quota-reminder-open", () => {
    // Reuse the existing unsaved-settings confirmation; the intent waits for
    // an accepted navigation instead of replacing the user's page directly.
    void requestPage("运行状态").then(accepted => { if (accepted) usageUsdIntent.value = true; });
  })
    .then(off => { unlistenReminder = off; })
    .catch(() => {});
  sidebarQuery?.addEventListener?.("change", onSidebarMediaChange);
  document.addEventListener("keydown", shortcutKey);
  document.addEventListener("scroll", onWorkspaceScroll, { passive: true, capture: true });
  sidebarReadyFrame = requestFrame(() => { sidebarReady.value = true; });
});
onUnmounted(() => {
  sidebarQuery?.removeEventListener?.("change", onSidebarMediaChange);
  document.removeEventListener("keydown", shortcutKey);
  document.removeEventListener("scroll", onWorkspaceScroll, { capture: true });
  cancelFrame(sidebarReadyFrame);
  clearSidebarTip();
  unlistenReminder?.();
  unlistenReminder = undefined;
});
watch([collapsed, sidebarToggleDisabled], ([value, disabled]) => { if (!value || disabled) clearSidebarTip(); });
// The dialog keeps its frame while its contents change, so its label follows
// the kind instead of being one fixed string per branch.
const dialogLabel = computed(() => {
  switch (modalKind.value) {
    case "core": return "确认 Core 操作";
    case "target": return "放弃未保存修改";
    case "page": return "放弃未保存的修改";
    case "config": return "编辑配置";
    case "selection": return "确认切换账号";
    case "tool": return toolModal.value === "migration" ? "迁移配置" : "接入 OpenCode";
    case "opencode-editor": return "确认写入 OpenCode 配置文件";
    case "opencode": return "写入 OpenCode 配置";
    default: return "确认 Core 操作";
  }
});
const catalogIdentity=computed(()=>state.value.phase==="connected"&&!state.value.stale&&snapshot.value ? snapshot.value.server_epoch+"/"+snapshot.value.config_revision : "");
const phase = computed(() => state.value.stale ? "数据陈旧" : ({ connecting: "连接中", verifying: "等待 Core 验证", connected: "已连接", reconnecting: "重连中", disconnected: "已断开", authentication_required: "需要认证", incompatible: "版本不兼容" })[state.value.phase]);
const guiExitBlocked = computed(() => lifecycleLocked.value || modal.value || !!routeEdit.value || !!groupSession.value);
const groupEditingDisabled = computed(() => masking.busy.value || privacy.busy.value || !currentDocument.value || settingsSaving.value || coreBusy.value || configBusy.value || routeBusy.value || !!routeEdit.value || toolsBusy.value || services.busy.value || !!services.preview.value || selection.unpinning.value || !config.routingCapabilitiesReady.value);
const actionBlocked = computed(() => masking.busy.value || privacy.busy.value || settingsSaving.value || coreBusy.value || configBusy.value || routeBusy.value || groupBusy.value || !!routeEdit.value || !!groupSession.value || toolsBusy.value || services.busy.value || selection.unpinning.value || modal.value || !coreState.value || !!coreState.value.quit_requested || coreState.value.kind === "stopping");
const editBlocked = computed(() => !configAvailable.value ? "启动 Core 后才能编辑" : actionBlocked.value ? "操作正在进行" : blockedReason.value);
const routeBlockedReason = computed(() => !configAvailable.value ? "启动 Core 后才能编辑" : actionBlocked.value ? "操作正在进行" : blockedReason.value || config.routingCapabilityReason.value);
watch([() => coreState.value?.revision, () => state.value.phase, () => state.value.generation, core.settingsLoaded], async () => {
  const ticket = ++migrationCheck;
  migrationNeeded.value = false;
  if (!core.settingsLoaded.value || !coreState.value || ["running", "stopping"].includes(coreState.value.kind) || state.value.phase === "connected") { migrationNeeded.value = false; return; }
  try { const needed = await tools.migrationStatus(); if (toolActive && ticket === migrationCheck) migrationNeeded.value = needed; }
  catch { if (toolActive && ticket === migrationCheck) migrationNeeded.value = false; }
});
function openEditor(kind: ConfigEditorSession["kind"], id?: string, deleting = false) { if (!actionBlocked.value) config.open(kind, id, deleting); }
// A blocked delete in the 组 / 时段 tabs jumps to the route that still uses it.
async function openRoute(id: string) {
  if (!await requestPage("路由")) return;
  await nextTick();
  document.querySelector<HTMLElement>(`[data-row="${CSS.escape(id)}"]`)?.scrollIntoView({ block: "center" });
}
async function integrate() {
  if (actionBlocked.value || !configAvailable.value) return;
  toolModal.value = "fragment";
  await loadFragment();
}
async function loadFragment() {
  const result = notices.begin();
  fragment.value = ""; toolsBusy.value = true;
  try { const printed = await tools.integrate(services.version.value); if (toolActive) fragment.value = printed; }
  catch { if (toolActive) result.error("生成接入片段失败，请检查 Core 和设置后重试"); }
  finally { if (toolActive) toolsBusy.value = false; }
}
async function migrate() {
  if (toolModal.value !== "migration" || toolsBusy.value || coreBusy.value || !migrationNeeded.value || state.value.phase === "connected") return;
  const result = notices.begin(); toolsBusy.value = true;
  try { await tools.migrate(); if (toolActive) { migrationNeeded.value = false; toolModal.value = null; result.success("迁移完成，可以启动 Core"); } }
  catch { if (toolActive) result.error("迁移失败，请检查配置和备份后明确重试"); }
  finally { if (toolActive) toolsBusy.value = false; }
}
async function copyFragment() { const result = notices.begin(); try { await navigator.clipboard.writeText(fragment.value); result.success("接入片段已复制；请手动合并，GUI 不会写 opencode.json"); } catch { result.error("复制失败，请手动复制片段"); } }
function openMigration() { if (!actionBlocked.value) { notices.begin(); toolModal.value = "migration"; } }
function closeTool() { if (!toolsBusy.value) { toolModal.value = null; fragment.value = ""; } }
watch(coreConfirmation, value => { if (value) { answerTargetConfirmation(false); answerPageConfirmation(false); config.close(); routes.exit(); closeTool(); services.invalidatePreview(); openCodeEditor.cancelPreview(); } }, {flush:"sync"});
const trayModel = computed<TrayModel>(() => {
  const s = state.value.snapshot;
  const endpoints = (s?.endpoints ?? []).slice(0, 16).map(endpoint => {
    const selection = s?.selections.find(selection => selection.endpoint === endpoint.id), selected = selection?.current;
    // Plan order first, then the other providers serving the model (spec §8.7).
    const plan = selection?.routing?.plan.map(item => item.provider) ?? [];
    const pinned = selection?.routing?.pin?.provider ?? null;
    const rank = (provider: string) => { const i = plan.indexOf(provider); return i < 0 ? plan.length : i; };
    const ordered = endpoint.upstreams.map((upstream, index) => ({ upstream, index })).sort((a, b) => rank(a.upstream.provider) - rank(b.upstream.provider) || a.index - b.index).map(x => x.upstream);
    const required = [...new Set([selected, pinned].filter((id): id is string => typeof id === "string"))];
    const upstreams = ordered.slice(0, 32);
    for (const provider of required) {
      if (upstreams.some(upstream => upstream.provider === provider)) continue;
      let slot = upstreams.length - 1;
      while (slot >= 0 && required.includes(upstreams[slot].provider)) slot--;
      const upstream = ordered.find(candidate => candidate.provider === provider);
      if (slot >= 0 && upstream) upstreams[slot] = upstream;
    }
    const order = new Map(ordered.map((upstream, index) => [upstream, index] as const));
    upstreams.sort((a, b) => order.get(a)! - order.get(b)!);
    return { id: endpoint.id, model: endpoint.model, accounts: upstreams.map(upstream => {
      const current = selected === upstream.provider;
      return { id: upstream.provider, current, pinned: pinned === upstream.provider, enabled: !current && config.routingCapabilitiesReady.value && !blockedReason.value && !actionBlocked.value };
    }) };
  });
  const current = endpoints[0]?.accounts.find(account => account.current)?.id;
  return { title: state.value.phase === "connected" && current ? [...sanitize(current)].slice(0, 20).join("") : "—", connection: sanitize(phase.value), core: sanitize(coreDisplayLabel.value), notice: selection.failure.value ? sanitize(selection.failure.value).slice(0, 128) : undefined, endpoints,
    can_start: canStart.value && !migrationNeeded.value && !actionBlocked.value && state.value.phase !== "incompatible" && state.value.phase !== "authentication_required" && !state.value.stale,
    can_stop: !!coreState.value && showStop.value && !actionBlocked.value, can_restart: core.canRestart.value && !actionBlocked.value };
});
function openAccount(choice: { endpoint: string; accountId: string }) {
  if (!actionBlocked.value) selection.open(choice);
}
useTray(trayModel, action => {
  // Reproject from live state; menu enabled flags are only a presentation cache.
  const model = trayModel.value;
  if (action.kind === "select") {
    if (model.endpoints.find(e => e.id === action.endpoint)?.accounts.some(a => a.id === action.account && a.enabled)) openAccount({ endpoint: action.endpoint, accountId: action.account });
  } else if (action.kind === "unpin") {
    const route = model.endpoints.find(e => e.id === action.endpoint);
    const pin = state.value.snapshot?.selections.find(selection => selection.endpoint === action.endpoint)?.routing?.pin?.provider ?? null;
    if (route?.accounts.some(account => account.pinned) && pin && config.routingCapabilitiesReady.value && !blockedReason.value && !actionBlocked.value) void selection.unpin(action.endpoint);
  } else if (action.kind === "start" && model.can_start) void core.start();
   else if (action.kind === "stop" && model.can_stop) core.openStop();
   else if (action.kind === "restart" && model.can_restart) core.openRestart();
}, props.trayIpc);
// Capture the first completed connection result synchronously, before any later SSE failure.
const firstResult = shallowRef<{ generation: number; code: string | null } | null>(null);
let autoStartConsumed = false;
watch(state, next => {
  if (!firstResult.value && (next.phase === "connected" || next.phase === "incompatible" || next.phase === "authentication_required" || (next.phase === "reconnecting" && next.error))) {
    firstResult.value = { generation: next.generation, code: next.phase === "reconnecting" && next.error === "core_unreachable" ? transport.lastError.value : null };
  }
}, { flush: "sync" });
watch([firstResult, core.settingsLoaded, coreState, () => managed?.initialObservation.value], () => {
  if (autoStartConsumed || !core.settingsLoaded.value) return;
  if (managed) {
    if (!managed.initialObservation.value) return;
    autoStartConsumed = true;
    // Persisted startup policy is independent of HTTP compatibility/proof failure.
    if (core.autoStartCore.value && core.routerReady.value && managed.initialAutoStartAllowed()) void core.start();
    return;
  }
  if (!firstResult.value || !coreState.value) return;
  autoStartConsumed = true;
  if (core.autoStartCore.value && firstResult.value.code === "connect_failed" && firstResult.value.generation === state.value.generation && trayModel.value.can_start) void core.start();
}, { flush: "post" });
const buildLabel = computed(() => {
  const s = snapshot.value, policy = managed?.compatibilityPolicy();
  if (s?.core && policy && checkCoreCompatibility(s.core_build, s.core, policy) === "compatible") return "协议兼容已校验";
  const release = !["dev","none","unknown"].includes(CORE_BUILD.version) && !["dev","none","unknown"].includes(CORE_BUILD.commit);
  return s && release && s.core_build.version === CORE_BUILD.version && s.core_build.commit === CORE_BUILD.commit ? "版本已校验" : "版本未校验";
});
const connectionHint = computed(() => {
  if (state.value.phase === "connected") return "";
  const code = transport.lastError.value;
  if (code && ["settings_invalid", "config_invalid", "config_unreadable", "token_missing", "token_invalid"].includes(code)) return `配置或凭据有问题：${code}，请到服务页的“连接与诊断”查看`;
  if (code === "connect_failed") return "Core 未启动或控制接口不可达";
  return code ? `控制接口错误：${code}` : "";
});
const statusBanner = computed(() => state.value.phase !== "connected" || state.value.stale || !!snapshot.value && (snapshot.value.status.telemetry_degraded || !snapshot.value.status.ready || snapshot.value.data_state !== "ready"));
const statusMessage = computed(() => {
  if (connectionHint.value) return connectionHint.value;
  if (state.value.stale) return "连接数据已过期，请重新连接后操作。";
  if (state.value.phase !== "connected") return "正在等待本机服务，可查看服务状态检查或启动。";
  const current = snapshot.value;
  if (!current) return "服务暂时未就绪，请查看服务状态了解详情。";
  const admissionClosed = !current.status.ready, recordsUnavailable = current.data_state !== "ready";
  if (admissionClosed && recordsUnavailable) return "服务当前不接受新请求，且本地记录不可用，请查看服务状态了解详情。";
  if (admissionClosed) return "服务当前不接受新请求，请查看服务状态了解详情。";
  if (recordsUnavailable) return "本地记录不可用，请查看服务状态了解详情。";
  if (current.status.telemetry_degraded) return "服务可用，但本次运行发生过记录失败，请查看服务状态了解详情。";
  return "服务暂时未就绪，请查看服务状态了解详情。";
});
const servicesPage = ref<InstanceType<typeof Services> | null>(null);
async function openServices(focusCore = false) {
  if (settingsSaving.value || modal.value || routeEdit.value) return;
  if (!await requestPage("服务")) return;
  const ticket = ++coreNavigation;
  if (focusCore) {
    await nextTick();
    if (ticket === coreNavigation && page.value === "服务" && !settingsSaving.value && !modal.value && !routeEdit.value) servicesPage.value?.focusCore();
  }
}
const appDialog = ref<InstanceType<typeof AppDialog> | null>(null);
// AppDialog keeps one card across kind changes and exposes it; focus and the
// Tab loop follow that card rather than whichever branch used to be mounted.
// While the dialog is leaving, the exposed card is still the old, inert one:
// keys that arrive there must not count as this dialog's own (Enter checks
// event.target === dialog.value).
const dialog = computed<HTMLElement | null>(() => modal.value ? appDialog.value?.card ?? null : null);
let previousFocus: HTMLElement | null = null;
watch(modalKind, async (visible, previous) => {
  if (visible) { if (!previous) previousFocus = document.activeElement as HTMLElement; await nextTick(); dialog.value?.focus(); }
  else { const target = previousFocus; previousFocus = null; await nextTick(); if (!modal.value) target?.focus(); }
});
function dialogKey(event: KeyboardEvent) {
  if (event.key === "Escape") { event.preventDefault(); if (coreConfirmation.value) void core.cancel(); else if (targetConfirmation.value) answerTargetConfirmation(false); else if (pageConfirmation.value) answerPageConfirmation(false); else if (editor.value) config.close(); else if (toolModal.value) closeTool(); else if (openCodeEditor.preview.value) openCodeEditor.cancelPreview(); else if (services.preview.value) services.cancel(); else selection.cancel(); }
  if (event.key === "Enter" && event.target === dialog.value) { event.preventDefault(); if (coreConfirmation.value) void core.confirm(); else if (targetConfirmation.value) answerTargetConfirmation(true); else if (pageConfirmation.value) answerPageConfirmation(true); else if (pending.value) selection.confirm(); else if (openCodeEditor.preview.value) void commitOpenCodeEditor(); }
  if (event.key === "Tab") {
    event.preventDefault();
    modalTabTarget(dialog.value, event.shiftKey)?.focus();
  }
}
function settingsSaved() { migrationCheck++; migrationNeeded.value = false; closeTool(); configDocument.value = null; reconnectNow(); void core.readSettings(); }
async function viewLogs() {
  if (settingsSaving.value || !await requestPage("服务")) return;
  await nextTick();
  servicesPage.value?.focusLogs();
}
let coreNavigation = 0;
watch([page, modal, routeEdit, settingsSaving], () => { coreNavigation++; }, {flush:"sync"});
</script>

<template>
  <div class="app-shell" :data-sidebar="collapsed ? 'collapsed' : 'expanded'" :data-sidebar-ready="sidebarReady || undefined">
    <button class="sidebar-toggle" type="button" :aria-label="collapsed ? '展开侧栏' : '收起侧栏'" :aria-expanded="!collapsed" aria-controls="app-sidebar" :title="narrow ? '窗口较窄，侧栏保持收起' : undefined" :disabled="sidebarToggleDisabled" @click="toggleSidebar"><NavigationIcon name="sidebar" /></button>
    <aside id="app-sidebar" ref="sidebarEl" :inert="modal || !!routeEdit || undefined" @mouseover="sidebarPointerOver" @mouseout="sidebarPointerOut" @focusin="sidebarFocusIn" @focusout="sidebarFocusOut" @click="clearSidebarTip">
      <div class="sidebar-top" data-tauri-drag-region></div>
      <nav aria-label="主导航">
        <div class="nav-groups" ref="navGroupsEl"><span class="nav-highlight" aria-hidden="true"></span><div v-for="group in groups" :key="group.label" class="nav-group">
          <span class="nav-group-label"><span class="nav-group-name">{{ group.label }}</span></span>
          <button v-for="name in group.pages" :key="name" :data-page="name" :aria-label="pageLabels[name]" :disabled="settingsSaving || modal || !!routeEdit" :aria-current="page === name ? 'page' : undefined" @click="!settingsSaving && !modal && !routeEdit && (name === page || requestPage(name))"><NavigationIcon :name="name" /><span class="nav-label">{{ pageLabels[name] }}</span></button>
        </div></div>
        <div class="nav-foot">
          <ServiceStatus :lights="lights" :sentences="lightSentences" :core-memory="coreMemory" :privacy-running="privacyRunning" :privacy-memory="privacyMemory" :current="page==='服务'" :disabled="settingsSaving||modal||!!routeEdit" :collapsed="collapsed" @open="openServices(true)" />
          <button class="nav-settings" data-page="设置" aria-label="设置" :disabled="settingsSaving || modal || !!routeEdit" :aria-current="page === '设置' ? 'page' : undefined" @click="!settingsSaving && !modal && !routeEdit && page !== '设置' && openSettings()"><NavigationIcon name="设置" /><span class="nav-label">设置</span></button>
        </div>
      </nav>
    </aside>
    <div class="workspace" :inert="modal || undefined">
      <div class="window-drag" data-tauri-drag-region :data-scrolled="workspaceScrolled || undefined"></div>
      <main :data-snapshot-sequence="snapshot?.sequence">
        <p v-if="statusBanner" class="status-banner" role="status" :inert="!!routeEdit || undefined"><span>{{ statusMessage }}</span><button :disabled="settingsSaving || modal || !!routeEdit" @click="openServices(true)">查看服务状态</button></p>
        <Services v-if="page==='服务'" :snapshot="snapshot" :connected="state.phase==='connected'" ref="servicesPage" :label="coreDisplayLabel" :owned="core.owned.value" :services="services" :disabled="groupWriteBlocked" :startup-log="coreLog" :startup-log-error="logError" @startup-logs="core.loadLogs" @configure="requestPage('OpenCode 配置')">
          <template #core><CoreService :snapshot="snapshot" :connected="state.phase==='connected'&&!state.stale" :core="core" :label="coreDisplayLabel" :managed="managed" :blocked="actionBlocked" :gui-exit-blocked="guiExitBlocked" :migration-needed="migrationNeeded">
            <CoreDiagnostics :snapshot="snapshot" :connected="state.phase==='connected'&&!state.stale" :phase="phase" :build-label="buildLabel" :hint="connectionHint" :core="core" :managed="managed" :blocked="actionBlocked" :saving="settingsSaving" :locked="lifecycleLocked" :reconnect-blocked="reconnectBlocked" :migration-needed="migrationNeeded" :inspect="inspectSettings" @reconnect="reconnect" @disconnect="controller.disconnect" @migration="openMigration" @logs="viewLogs" />
          </CoreService></template>
        </Services>
        <Applications v-else-if="page === '应用连接'" :snapshot="snapshot" :connected="state.phase === 'connected' && !state.stale" :disabled="actionBlocked" :services="services" :fetch="businessFetch" :managed-native="managedNative" @integrate="integrate" @routes="requestPage('路由')" @configure="requestPage('OpenCode 配置')" />
        <Settings ref="settingsPage" :privacy="privacy" :request-limit="requestLimit" :routing-ext="routingExt" :visible="privacyVisible" v-else-if="page === '设置'" :section="settingsSection" :disabled="groupWriteBlocked || privacy.busy.value" :appearance="appearance" :narrow="narrow" :settings-invoke="settingsInvoke" :client-update="clientUpdate" :lightweight-mode="lightweightMode" :paths-locked="pathsLocked" :results="notices" :app-version="CORE_BUILD.version" :core-version="snapshot?.core?.version ?? snapshot?.core_build.version" @saving="settingsSaving = $event" @saved="settingsSaved" @auto-start="core.readSettings" @services="openServices(false)" />
        <Routes v-else-if="page === '路由'" :document="routeDocument" :flow="routes" :disabled="!currentDocument || settingsSaving || coreBusy || configBusy || routeBusy || groupBusy || !!groupSession || toolsBusy || selection.unpinning.value || modal" :blocked-reason="routeEdit ? '' : routeBlockedReason" :can-start="canStart && !migrationNeeded && !actionBlocked" :route-protocols="routeProtocols" @start="core.start" @navigate="requestPage($event)" @integrate="integrate" />
        <Providers :quota-fetch="businessFetch" :quota-open="openQuotaActivation" v-else-if="page === '提供商'" :fetch="businessFetch" :connected="state.phase === 'connected' && !state.stale" :document="configDocument" :snapshot="snapshot" :disabled="!currentDocument || !!editBlocked" :policy="policy" :policy-disabled="groupEditingDisabled" @edit="(id, deleting) => openEditor('provider', id, deleting)" @navigate-route="openRoute" />
        <Models v-else-if="page === '模型'" :document="configDocument" :disabled="!currentDocument || !!editBlocked" @edit="(id, deleting) => openEditor('model', id, deleting)" @import="!actionBlocked && config.open('import')" />
        <Masking v-else-if="page === '脱敏'" :controller="masking" :snapshot="snapshot" :disabled="settingsSaving || coreBusy || configBusy || routeBusy || groupBusy || !!groupSession || toolsBusy || modal" @settings="openSettings('privacy')" />
        <OpenCodeConfig v-else-if="page === 'OpenCode 配置'" :editor="openCodeEditor" :quota="openCodeQuota" :services="services" />
        <Usage v-else-if="page === '运行状态'" :snapshot="snapshot" :connected="usageConnected" :fetch="transport.fetch" :flow="usage" :exporter="usageExport" :document="configDocument" :usd-request="usageUsdIntent" @navigate="requestPage('应用连接')" @usd-consumed="usageUsdIntent = false" />
        <template v-else-if="snapshot">
          <LiveRouting v-if="page === '实时路由'" :snapshot="snapshot" :connected="state.phase === 'connected'" :history-connected="usageConnected" :models="configDocument?.models" :quota-fetch="businessFetch" :quota-open="openQuotaActivation" :history-fetch="businessFetch" />
        </template>
        <p v-else>暂无快照，请等待连接，或到服务页查看路径和令牌状态。</p>
        <Transition name="toast"><p v-if="notice && !modal" class="operation-toast" data-operation-result :inert="!!routeEdit || undefined" :role="notice.error ? 'alert' : 'status'">{{ notice.text }} <button v-if="notice.error" aria-label="关闭操作结果" @click="notices.dismiss">关闭</button></p></Transition>
      </main>
    </div>
    <div v-if="sidebarTip" class="sidebar-tip" role="tooltip" :style="{ left: `${sidebarTip.left}px`, top: `${sidebarTip.top}px` }">{{ sidebarTip.label }}</div>
    <AppDialog ref="appDialog" :open="modal" :kind="modalKind" :label="dialogLabel" :card-class="editor?.kind === 'import' ? 'import-modal' : editor?.kind === 'provider' && !editor.deleting ? 'provider-setup-modal' : undefined" @keydown="dialogKey">
      <template v-if="modalKind === 'core'">
        <p>{{ corePrompt }}</p><p v-if="coreMessage" role="status">{{ coreMessage }}</p>
        <button data-core-confirm v-if="!waitingQuit || coreConfirmation === 'force'" :disabled="coreBusy || lifecycleLocked" @click="core.confirm">{{ coreConfirmation === 'quit' ? '停止 Core 并退出' : coreConfirmation === 'force' ? '确认强制结束' : coreConfirmation==='update'?'确认立即更新':coreConfirmation==='restart'?'确认重启':'确认停止' }}</button>
        <button v-if="!waitingQuit || coreConfirmation === 'force'" :disabled="coreBusy" @click="core.cancel">取消</button>
        <button v-if="waitingQuit && canForce && coreConfirmation !== 'force'" :disabled="coreBusy" @click="core.openForce">强制结束</button>
      </template>
      <template v-else-if="modalKind === 'target'">
        <p>切换目标文件会放弃当前未保存的模型编辑和预览。继续选择文件？</p>
        <button data-target-discard-confirm :disabled="openCodeEditor.busy.value" @click="answerTargetConfirmation(true)">放弃并选择文件</button>
        <button data-target-discard-cancel :disabled="openCodeEditor.busy.value" @click="answerTargetConfirmation(false)">取消</button>
      </template>
      <template v-else-if="modalKind === 'page'">
        <p>放弃未保存的修改？</p>
        <button data-page-discard-confirm @click="answerPageConfirmation(true)">放弃</button>
        <button data-page-discard-cancel @click="answerPageConfirmation(false)">继续编辑</button>
      </template>
      <template v-else-if="modalKind === 'config'">
        <ModelImportDrawer v-if="editor?.kind === 'import'" :base="editor.base" :identity="catalogIdentity" :fetch="businessFetch" :busy="configBusy" :available="configAvailable" :message="configMessage" @save="config.save" @close="config.close"/>
        <ConfigEditor v-else-if="editor" :session="editor" :busy="configBusy" :available="configAvailable" :message="configMessage" :snapshot="snapshot" :fetch="businessFetch" @save="config.save" @close="config.close" />
      </template>
      <template v-else-if="modalKind === 'selection'">
        <p>{{ prompt }}</p><button data-confirm :disabled="pending?.phase !== 'confirm'" @click="selection.confirm" @keydown.enter.prevent="selection.confirm">确认</button> <button :disabled="pending?.phase !== 'confirm'" @click="selection.cancel">取消</button>
      </template>
      <template v-else-if="modalKind === 'tool'">
        <template v-if="toolModal === 'migration'">
          <p>确认迁移配置？会先备份 config.toml → config.toml.schema3.bak，以及 accounts.json → accounts.json.v1.bak。Core 必须停止；使用设置里的 config 和 state 路径。</p><button :disabled="toolsBusy" @click="migrate">确认迁移</button>
        </template>
        <template v-else>
          <label>OpenCode 版本 <select v-model="services.version.value" aria-label="片段的 OpenCode 版本" :disabled="toolsBusy" @change="loadFragment"><option value="1">v1</option><option value="2">v2</option></select></label><p>请手动合并下面打印的接入片段。GUI 不会写 opencode.json。</p><pre>{{ fragment }}</pre><button :disabled="toolsBusy || !fragment" @click="copyFragment">复制片段</button>
        </template>
        <p v-if="toolsBusy" role="status">正在执行…</p><p v-if="notice" data-operation-result :role="notice.error ? 'alert' : 'status'">{{ notice.text }} <button v-if="notice.error" aria-label="关闭操作结果" @click="notices.dismiss">关闭</button></p><button :disabled="toolsBusy" @click="closeTool">取消</button>
      </template>
      <template v-else-if="modalKind === 'opencode-editor'">
        <p>目标文件：<code style="overflow-wrap:anywhere;white-space:pre-wrap">{{ displayPath(openCodeEditor.preview.value?.target.path ?? '') }}</code></p>
        <p data-editor-preview-kind>{{ openCodeEditor.previewKind.value === 'undo' ? '撤销上次写入预览' : '模型字段预览' }}</p>
        <p>以下差异由原生预览生成，只包含模型字段或路由接入的改动。确认写入？</p>
        <p data-editor-upgrade-scope>选择文件里尚未声明的 Router 路由时，预览会自动加入该路由的声明；provider 升级时还会预览 approved 的 <code>model</code>、<code>small_model</code>、<code>agent</code>/<code>agents</code> 引用改写；保留旧 provider，未列出的字段不变。</p>
        <pre>{{ openCodeEditor.preview.value?.lines.map(sanitize).join('\n') ?? '' }}</pre>
        <p v-for="warning in openCodeEditor.preview.value?.warnings ?? []" :key="warning" class="warning">{{ sanitize(warning) }}</p>
        <button data-editor-write :disabled="openCodeEditor.busy.value" @click="commitOpenCodeEditor">写入所选文件</button>
        <button data-editor-preview-cancel :disabled="openCodeEditor.busy.value" @click="openCodeEditor.cancelPreview">取消</button>
      </template>
      <template v-else-if="modalKind === 'opencode'">
        <p>目标 JSON 文件：<code style="overflow-wrap:anywhere;white-space:pre-wrap">{{ displayPath(services.preview.value?.path ?? '') }}</code></p><p>将写入并预览更新当前 <code>{{ services.providerPath.value }}</code> 声明（升级时新旧两条 provider 一并更新）；升级时会改写 approved 的 <code>model</code>、<code>small_model</code>、<code>agent</code>/<code>agents</code> 引用并保留旧 provider。先备份；确认写入？</p><p v-if="services.check.value?.shadow">opencode.jsonc 里还有一份，会覆盖 opencode.json</p><pre>{{ services.preview.value?.lines.map(sanitize).join('\n') ?? '' }}</pre><button :disabled="services.busy.value" @click="services.commit">写入</button><button :disabled="services.busy.value" @click="services.cancel">取消</button>
      </template>
    </AppDialog>
  </div>
</template>
