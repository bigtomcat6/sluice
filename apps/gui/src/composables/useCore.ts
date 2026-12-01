import { computed, onMounted, onUnmounted, ref, shallowRef, watch, type Ref } from "vue";
import { coreIpc, type CoreIpc, type CoreState } from "../transport/core";
import { decodeSettingsView, type SettingsInvoke, type SettingsInspection } from "../transport/settings";
import { describeCode, safeCode } from "../transport/safe-code";
import type { ManagedCoreController } from "./useManagedCore";
import type { ForceStopTarget } from "../transport/core";
import type { Snapshot } from "../control/api/schema";

export function useCore(connected: Ref<boolean>, saving: Ref<boolean>, reconnect: () => void, ipc: CoreIpc = coreIpc, settingsCall: SettingsInvoke = ipc.invoke, snapshot?: Ref<Snapshot | null>, managed?: ManagedCoreController, guiExitBlocked?: () => boolean) {
  const state = shallowRef<CoreState | null>(null), receivedAt = ref(0), now = ref(performance.now());
  // Highest authority revision ever observed, independent of the connectivity
  // presentation. A disconnected unknown may replace the visible state but may
  // not lower this watermark and let a late older connected reply win.
  let authorityRevision: bigint | null = null;
  const confirmation = ref<"stop" | "restart" | "update" | "force" | "quit" | null>(null), busy = ref(false), message = ref("");
  const managing = ref(false), guiQuitBusy = ref(false);
  let forceTarget: ForceStopTarget | null = null;
  let confirmationMode: "modern" | "legacy" | null = null;
  let forceFacts: ReturnType<typeof captureManualFacts> = null;
  let updateCandidate: string | null = null;
  let manualConfirmation: ReturnType<typeof captureManualFacts> = null;
  let expected: {pid:number;started_at:number} | null = null;
  const inflight = ref<number | null>(0);
  const routerReady = ref(false), log = ref(""), logError = ref("");
  const settingsLoaded = ref(false), autoStartCore = ref(false);
  let active = true, unlisten: (() => void) | undefined, timer: ReturnType<typeof setInterval> | undefined;
  function accept(next: CoreState) {
    if (!active) return;
    const incoming = BigInt(next.revision), unknown = next.kind === "unknown" && !next.connected;
    if (authorityRevision !== null && incoming < authorityRevision && !unknown) return;
    if (authorityRevision === null || incoming > authorityRevision) authorityRevision = incoming;
    state.value = next; receivedAt.value = performance.now(); now.value = receivedAt.value;
    if (next.quit_requested && confirmation.value !== "force") confirmation.value = "quit";
  }
  async function readSettings() {
    try { const s = decodeSettingsView(await settingsCall("settings_get")).settings; const inspection = await settingsCall("settings_inspect") as SettingsInspection; if (active) { routerReady.value = inspection?.router_available === true; autoStartCore.value = s.auto_start_core; } }
    catch { if (active) { routerReady.value = false; autoStartCore.value = false; } }
    finally { if (active) settingsLoaded.value = true; }
  }
  if (managed) watch(managed.snapshot, value => { if (value) {
    if (confirmation.value === "force" && (!value.connected || !value.core.connected || forceTarget?.expected_revision !== value.status?.revision || forceTarget?.stop_operation_id !== value.status?.manual_stop?.operation_id)) { confirmation.value = null; forceTarget = null; }
    accept(value.core);
  } else { state.value = null; confirmation.value = null; forceTarget = null; } }, { flush: "sync", immediate: true });
  onMounted(async () => {
    timer = setInterval(() => { now.value = performance.now(); }, 250);
    void readSettings();
    if (managed) return;
    try {
      const off = await ipc.listen(accept);
      if (!active) { off(); return; }
      unlisten = off;
      // Subscribe first, then query the sticky native state; revisions reject a late stale query.
      accept(await ipc.invoke("core_status") as CoreState);
    } catch (error) { if (active) message.value = `Core 状态错误：${safeCode(error)}`; }
  });
  onUnmounted(() => { active = false; unlisten?.(); clearInterval(timer); });
  const owned = computed(() => snapshot?.value?.core && connected.value ? snapshot.value.core.pid === state.value?.owned_pid : state.value?.kind === "running" || state.value?.kind === "stopping");
  const pathsLocked = computed(() => managed?.status.value?.core.state === "verified" || !!managed?.status.value?.manual_stop || !state.value || state.value.kind === "unknown" || owned.value || managing.value);
  const elapsed = computed(() => (state.value?.elapsed_ms ?? 0) + Math.max(0, now.value - receivedAt.value));
  const stopElapsed = computed(() => (state.value?.stop_elapsed_ms ?? 0) + Math.max(0, now.value - receivedAt.value));
  const canForce = computed(() => { now.value; return managed?.canForce.value === true; });
  const observed = computed(() => managed?.snapshot.value?.connected && managed.snapshot.value.core.connected && managed.status.value?.core.state === "verified" || connected.value && !!snapshot?.value?.core);
  const canRestart = computed(() => observed.value && (managed?.snapshot.value?.native_seam ? managed.canRestart.value : routerReady.value) && !saving.value && !busy.value && !managing.value && !state.value?.quit_requested);
  const canStart = computed(() => !!state.value && !observed.value && !owned.value && !connected.value && routerReady.value && !saving.value && !busy.value && !state.value.quit_requested);
  const label = computed(() => {
    const s = state.value;
    if (managing.value) return "正在停止…";
    if (!s) return "Core 状态读取中…";
    if (s.kind === "unknown") return "Core 状态未知（管理器未连接）";
    if (s.kind === "stopping") return "停止中，等待进行中的请求…";
    if (s.kind === "running") return connected.value ? owned.value ? "运行中（GUI 启动）" : "运行中（外部启动）" : elapsed.value < 15000 ? "启动中…" : "已启动但连不上控制接口";
    if (connected.value) return "运行中（外部启动）";
    return s.code !== null ? `未运行（上次退出码 ${s.code}）` : s.signal !== null ? `未运行（上次退出信号 ${s.signal}）` : "未运行";
  });
  const showStop = computed(() => observed.value || state.value?.kind === "running" && (connected.value || elapsed.value >= 15000));
  const showStart = computed(() => !!state.value && !observed.value && !owned.value && !connected.value);
  const showLogs = computed(() => !!state.value && !connected.value && (!owned.value || (state.value.kind === "running" && elapsed.value >= 15000)));
  const waitingQuit = computed(() => !!state.value?.quit_confirmed);
  function captureManualFacts() {
    const observation = managed?.snapshot.value, current = observation?.status;
    if (!managed || !observation?.native_seam || !observation.connected || !observation.core.connected || !managed.actionFresh() || current?.core.state !== "verified" || !current.core.identity) return null;
    const identity = current.core.identity, business = snapshot?.value;
    const count = connected.value && business?.core?.pid === identity.pid && business.core.started_at === identity.started_at ? business.status.inflight_requests : null;
    return {revision:current.revision,generation:managed.generation.value,identity:{...identity},build:JSON.stringify(current.core.build),candidate:current.launch_target?.candidate_id??null,prepared:JSON.stringify(current.candidate),count};
  }
  // Capture and recheck use exactly the same definition of current activity.
  watch(() => confirmation.value === "stop" || confirmation.value === "restart" || confirmation.value === "update" ? JSON.stringify(captureManualFacts()) : null, current => {
    if ((confirmation.value === "stop" || confirmation.value === "restart" || confirmation.value === "update") && confirmationMode === "modern" && manualConfirmation && current !== JSON.stringify(manualConfirmation)) {
      confirmation.value = null; manualConfirmation = null;
      message.value = "Core 状态或进行中的请求已变化，请重新确认";
    }
  }, {flush:"sync"});
  const prompt = computed(() => {
    if (confirmation.value === "stop" || confirmation.value === "restart" || confirmation.value === "update") {
      const verb = confirmation.value === "update" ? "立即更新" : confirmation.value === "restart" ? "重启" : "停止";
      if (confirmationMode === "modern") return inflight.value === null
        ? `${verb} Core？当前进行中的请求数量未知；最多等待 30 秒，未完成或未观测到的请求可能被中断。`
        : `${verb} Core？当前有 ${inflight.value} 个进行中的请求；最多等待 30 秒，未完成的请求可能被中断。`;
      return expected ? `${verb} Core？进行中的 ${inflight.value} 个请求最多再等 30 秒，之后会被中断` : "停止 Core？进行中的请求最多等 30 秒；OpenCode 在此期间会连不上 router";
    }
    return confirmation.value === "force" ? `强制结束 Core？${forceFacts?.count === null || !forceFacts ? "当前进行中的请求数量未知" : `当前有 ${forceFacts.count} 个进行中的请求`}；请求会被中断，重启后记为 interrupted。若原操作为重启，强制结束请求一经接受，本次重启即取消；之后须另行启动。` : waitingQuit.value ? "等待 Core 退出后关闭 GUI" : "退出会停止由 GUI 启动的 Core";
  });
  function openAction(action:"stop"|"restart") {
    if(saving.value||busy.value||managing.value||!showStop.value || action==="restart"&&!canRestart.value)return;
    if (managed?.snapshot.value?.native_seam) {
      const captured = captureManualFacts();
      if (!captured) { message.value = "Core 状态未验证或已过期，请重新读取后再确认"; return; }
      confirmationMode = "modern"; manualConfirmation = captured; expected = captured.identity; inflight.value = captured.count;
      confirmation.value = action;
      return; // Modern zero and unknown counts both need visible user consent.
    }
    confirmationMode = "legacy"; manualConfirmation = null;
    const c=managed?.status.value?.core.identity ?? snapshot?.value?.core;expected=c?{pid:c.pid,started_at:c.started_at}:null;
    inflight.value=snapshot?.value?.status.inflight_requests??0;
    confirmation.value=action;
    if(c&&inflight.value===0)void confirm(false);
  }
  function openStop() { openAction("stop"); }
  function openRestart() { openAction("restart"); }
  function openUpdate(candidate: string) {
    if (!managed || saving.value || busy.value || managing.value || !showStop.value) return;
    const captured = captureManualFacts();
    if (!captured || managed.status.value?.candidate?.candidate_id !== candidate || managed.status.value.candidate.state === "stale") { message.value = "候选或 Core 状态未验证，请重新读取后确认"; return; }
    updateCandidate = candidate; confirmationMode = "modern"; manualConfirmation = captured; expected = captured.identity; inflight.value = captured.count; confirmation.value = "update";
  }
  function openQuit() { if (!saving.value && !busy.value) confirmation.value = "quit"; }
  async function quitGui() {
    if (saving.value || confirmation.value || guiExitBlocked?.() || guiQuitBusy.value) return;
    guiQuitBusy.value = true; message.value = "";
    try { await ipc.invoke("gui_quit"); }
    catch (error) { if (active) message.value = `退出 GUI 失败：${safeCode(error)}`; }
    finally { if (active) guiQuitBusy.value = false; }
  }
  watch(() => confirmation.value === "force" ? JSON.stringify([captureManualFacts(),canForce.value,managed?.status.value?.manual_stop]) : null, () => {
    if (confirmation.value === "force" && (!canForce.value || JSON.stringify(captureManualFacts()) !== JSON.stringify(forceFacts))) { confirmation.value = null; forceTarget = null; forceFacts = null; message.value = "Core 状态或进行中的请求已变化，请重新确认"; }
  }, {flush:"sync"});
  function openForce() { if (canForce.value && !saving.value && !busy.value) { forceFacts = captureManualFacts(); forceTarget = managed?.captureForce() ?? null; if (forceTarget && forceFacts) confirmation.value = "force"; } }
  async function start() {
    if (!canStart.value) return;
    busy.value = true; message.value = "";
    try { const next = await ipc.invoke("core_start") as CoreState; if (active) { accept(next); reconnect(); } }
    catch (error) { if (active) message.value = safeCode(error) === "core_running" ? "Core 已在运行" : `启动失败：${describeCode(error)}`; }
    finally { if (active) busy.value = false; }
  }
  async function confirm(userConfirmed: unknown = true) {
    const action = confirmation.value;
    if (!action || busy.value || saving.value || (action === "quit" && waitingQuit.value)) return;
    busy.value = true; message.value = "";
    try {
      if (managed && (action === "force" || confirmationMode === "modern" && (action === "stop" || action === "restart" || action === "update"))) {
        if (action === "force") { if (!forceFacts || JSON.stringify(captureManualFacts()) !== JSON.stringify(forceFacts)) { confirmation.value = null; forceTarget = null; return; } const target = forceTarget; forceTarget = null; confirmation.value = null; if (target) await managed.forceStop(target); }
        else {
          const captured = manualConfirmation;
          if (!captured || userConfirmed === false || JSON.stringify(captureManualFacts()) !== JSON.stringify(captured)) { confirmation.value = null; manualConfirmation = null; throw "revision_conflict"; }
          confirmation.value = null; manualConfirmation = null;
          const candidate = updateCandidate; updateCandidate = null;
          if (action === "update") {
            if (!candidate) throw "invalid_request";
            await managed.updateNow(candidate, captured.count);
          } else await (action === "stop" ? managed.stop(captured.count) : managed.restart(captured.count));
        }
        if (active) message.value = managed.message.value;
        return;
      }
      const useManaged=(action==="stop"||action==="restart")&&expected!==null;
      if(useManaged)managing.value=true;
      const result = await ipc.invoke(useManaged?"core_manage":action === "quit" ? "core_quit_confirm" : "core_stop", useManaged?{expected, restart:action==="restart",confirmedInflight:userConfirmed===false?null:inflight.value}:action === "quit" ? undefined : { force: action === "force" });
      if (!active) return;
      if(useManaged&&(result as {kind:string}).kind==='confirmation_required'){
        inflight.value=(result as {inflight:number}).inflight;
        reconnect();return;
      }
      const next=useManaged?(result as {kind:'completed';state:CoreState}).state:result as CoreState;
      if (confirmation.value === action) confirmation.value = null;
      accept(next);
      if(useManaged&&action==="restart")reconnect();
      if (state.value?.quit_requested && confirmation.value !== "force") confirmation.value = "quit";
    } catch (error) { if (active) {message.value = safeCode(error)==="timeout" ? "Core 没有在 40 秒内退出" : `Core 操作失败：${safeCode(error)}`;if(action==='stop'||action==='restart')reconnect();} }
    finally { if (active) {busy.value = false;managing.value=false;} }
  }
  async function cancel() {
    if (busy.value || (confirmation.value === "quit" && waitingQuit.value)) return;
    if (confirmation.value === "quit") {
      busy.value = true;
      try { await ipc.invoke("core_quit_cancel"); if (active) { confirmation.value = null; accept(await ipc.invoke("core_status") as CoreState); } }
      catch (error) { if (active) message.value = `取消退出失败：${safeCode(error)}`; }
      finally { if (active) busy.value = false; }
    } else { confirmation.value = null; if (state.value?.quit_requested) confirmation.value = "quit"; }
  }
  async function loadLogs() {
    logError.value = "";
    try { const tail = await ipc.invoke("core_log_tail", { n: 200 }) as string; if (active) log.value = tail; }
    catch (error) { if (active) logError.value = `读取日志失败：${safeCode(error)}`; }
  }
  return { state, observed, confirmation, busy, guiQuitBusy, message, routerReady, settingsLoaded, autoStartCore, owned, pathsLocked, label, canStart, canRestart, managing, canForce, showStart, showStop, showLogs, waitingQuit, prompt, log, logError, openStop, openRestart, openUpdate, openQuit, quitGui, openForce, start, confirm, cancel, loadLogs, readSettings };
}
