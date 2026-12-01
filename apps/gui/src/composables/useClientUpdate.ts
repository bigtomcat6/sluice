import { computed, onMounted, onUnmounted, ref } from "vue";
import type { SettingsInvoke } from "../transport/settings";

// The updater's complete wire vocabulary. The native boundary may answer more
// often than it changes: status polling is read-only and never starts an
// install. Only these exact values cross into the renderer.
export const clientUpdateStates = [
  "disabled",
  "authorization_required",
  "current",
  "available",
  "installing",
  "restart_pending",
  "activated",
  "recovery_required",
  "error",
] as const;
export type ClientUpdateState = typeof clientUpdateStates[number];

export const clientUpdateCoreStates = ["waiting_idle", "switching", "updated", "unchanged", "failed"] as const;
export type ClientUpdateCoreState = typeof clientUpdateCoreStates[number];

export interface ClientUpdateStatus {
  state: ClientUpdateState;
  version?: string;
  offerId?: string;
  core?: ClientUpdateCoreState;
  // Read-only native observation: the bounded startup reconciliation has not
  // settled yet, so the reported state (typically a pre-proof `current`) may
  // still advance to `activated`/`restart_pending`/`recovery_required`.
  startupPending?: boolean;
}

export interface ClientUpdateConfirmation {
  offerId: string;
  version?: string;
}

export const CLIENT_UPDATE_POLL_MS = 1500;

// Native startup reconciliation is bounded (one intent-lock retry loop plus a
// single reconciliation). The renderer's follow-up reads are bounded too, so an
// App whose startup never settles cannot leave an idle poll running forever.
// At CLIENT_UPDATE_POLL_MS per read this follows the pending proof for 90 s.
export const CLIENT_UPDATE_STARTUP_POLLS = 60;

const VERSION = /^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$/;
const OFFER_ID = /^[0-9A-Za-z][0-9A-Za-z._:-]{0,255}$/;

function invalid(): never {
  throw "client_update_invalid";
}

function matches(value: unknown, pattern: RegExp): string {
  if (typeof value !== "string" || !pattern.test(value)) invalid();
  return value;
}

// Keep the decoder closed over the agreed fields. A native extension that adds
// a state, a core status, or a top-level field is rejected here instead of
// being guessed into the UI.
export function decodeClientUpdate(value: unknown): ClientUpdateStatus {
  if (!value || typeof value !== "object" || Array.isArray(value)) invalid();
  const raw = value as Record<string, unknown>;
  if (Object.keys(raw).some(key => !["state", "version", "offer_id", "core", "startup_pending"].includes(key))) invalid();
  if (typeof raw.state !== "string" || !(clientUpdateStates as readonly string[]).includes(raw.state)) invalid();
  const version = raw.version === undefined ? undefined : matches(raw.version, VERSION);
  const offerId = raw.offer_id === undefined ? undefined : matches(raw.offer_id, OFFER_ID);
  let core: ClientUpdateCoreState | undefined;
  if (raw.core !== undefined) {
    if (typeof raw.core !== "string" || !(clientUpdateCoreStates as readonly string[]).includes(raw.core)) invalid();
    core = raw.core as ClientUpdateCoreState;
  }
  if (raw.startup_pending !== undefined && typeof raw.startup_pending !== "boolean") invalid();
  return {
    state: raw.state as ClientUpdateState,
    ...(version === undefined ? {} : { version }),
    ...(offerId === undefined ? {} : { offerId }),
    ...(core === undefined ? {} : { core }),
    ...(raw.startup_pending === true ? { startupPending: true } : {}),
  };
}

type ClientUpdateAction = "check" | "authorize" | "install";

// Only two things can still change after a native reply without another user
// action: an install already running in this process, and the built-in Core
// handoff after a proven restart. A `restart_pending` App is about to exit, so
// polling it cannot discover anything new.
function needsPolling(value: ClientUpdateStatus | null): boolean {
  return !!value && (value.state === "installing"
    || value.core === "waiting_idle" || value.core === "switching");
}

// A read-only native observation only exists on the status DTO. The decoder
// drops `false`, so any present value is a real pending startup proof.
function startupPending(value: ClientUpdateStatus | null): boolean {
  return !!value?.startupPending;
}
export function useClientUpdate(call: SettingsInvoke) {
  const status = ref<ClientUpdateStatus | null>(null);
  const confirming = ref<ClientUpdateConfirmation | null>(null);
  const busy = ref(false);
  const loading = ref(true);
  const action = ref<ClientUpdateAction | null>(null);
  const failure = ref("");
  // True only while the displayed `current` was produced by the latest
  // successful explicit release check (or an authorization that checked). The
  // mount/recovery/poll reads may report `current` merely because no update
  // intent is pending, and a newer failed check also invalidates the claim.
  const checked = ref(false);
  let active = true;
  let timer: ReturnType<typeof setTimeout> | undefined;
  // A poll reply may only apply if no renderer action settled since it was
  // requested. This prevents a slower status read from regressing a newer
  // install/check result.
  let epoch = 0;
  let pollInFlight = false;
  // Consecutive read-only status polls while native reports a pending startup
  // proof. The count is bounded so an App whose startup never settles cannot
  // leave an idle status loop running forever.
  const startupReads = ref(0);
  // A failed install makes this process's in-memory offer untrustworthy. The
  // next click then performs a fresh read-only check instead of repeating the
  // same rejected confirmation.
  let offerStale = false;

  // A pending startup proof is a bounded native window. The renderer follows it
  // for at most CLIENT_UPDATE_STARTUP_POLLS reads so a wedged startup cannot
  // leave an idle poll loop or a permanently blocked update action behind.
  function startupUnsettled(): boolean {
    return startupPending(status.value) && startupReads.value < CLIENT_UPDATE_STARTUP_POLLS;
  }

  // Every renderer action is disabled while a native reply is outstanding, and
  // a stale reply is dropped rather than overwriting a newer result.
  const idle = computed(() => !busy.value && !loading.value);
  // The flow is still advancing while an install runs, an exit is pending, or
  // the proven new image is driving the built-in Core handoff. A pending
  // startup reconciliation also holds the native operation lock, so a check
  // waits while the bounded startup observation is active.
  const progress = computed(() => {
    const value = status.value;
    return !!value && (value.state === "installing" || value.state === "restart_pending" || needsPolling(value) || startupUnsettled());
  });

  function stopPolling() {
    if (timer !== undefined) {
      clearTimeout(timer);
      timer = undefined;
    }
  }

  function invalidatePolls() {
    epoch++;
  }

  function pollingWanted() {
    return action.value === "install" || needsPolling(status.value) || startupUnsettled();
  }

  function schedulePolling() {
    if (!active || timer !== undefined) return;
    if (busy.value && action.value !== "install") return;
    if (!pollingWanted()) return;
    timer = setTimeout(() => {
      timer = undefined;
      void poll();
    }, CLIENT_UPDATE_POLL_MS);
  }

  // A successful user action adopts the whole current native status. Only that
  // action may clear the fixed error it replaced or make the in-memory offer
  // trustworthy again.
  function adopt(next: ClientUpdateStatus) {
    status.value = next;
    failure.value = "";
    offerStale = false;
    startupReads.value = 0;
  }

  // A read-only status read reports native progress without confirming a user
  // action, so it must not erase a fixed action error, revive a stale offer, or
  // let the observed `current` state claim the latest release.
  function observe(next: ClientUpdateStatus) {
    status.value = next;
    checked.value = false;
    if (!next.startupPending) startupReads.value = 0;
  }

  async function poll(refreshStartup = false) {
    if (!active || pollInFlight) return;
    if (busy.value && action.value !== "install") return;
    if (!refreshStartup && !pollingWanted()) return;
    const followingStartup = !refreshStartup && startupUnsettled();
    pollInFlight = true;
    const ticket = epoch;
    try {
      const next = decodeClientUpdate(await call("updater_status"));
      if (active && ticket === epoch) {
        if (refreshStartup && next.startupPending) startupReads.value = 0;
        observe(next);
      }
    } catch {
      // A transient status read keeps the last confirmed status. Progress that
      // cannot be re-read is not promoted to success or failure.
    } finally {
      pollInFlight = false;
      // A rejected read still uses up an attempt without changing the status.
      if (followingStartup && active && ticket === epoch && startupPending(status.value)) startupReads.value++;
      schedulePolling();
    }
  }

  function refreshAfterStartupTimeout() {
    if (!idle.value || timer !== undefined || !startupPending(status.value) || startupUnsettled()) return;
    void poll(true);
  }

  // Mount reads the current native status only. It never checks for a release
  // and never sends a mutation.
  async function load() {
    loading.value = true;
    try {
      const next = decodeClientUpdate(await call("updater_status"));
      if (active) observe(next);
    } catch {
      if (active) failure.value = "无法读取更新状态，请稍后重试。";
    } finally {
      if (active) {
        loading.value = false;
        schedulePolling();
      }
    }
  }

  function requestConfirmation(next: ClientUpdateStatus) {
    if (next.state !== "available" || !next.offerId) return false;
    confirming.value = { offerId: next.offerId, ...(next.version === undefined ? {} : { version: next.version }) };
    return true;
  }

  // A successful check or authorization adopts the native offer. An available
  // answer without an offer ID is not something the renderer may invent.
  function present(next: ClientUpdateStatus) {
    if (next.state !== "available") return;
    if (!requestConfirmation(next)) failure.value = "更新信息不完整，请重新检查。";
  }

  function beginAction(name: ClientUpdateAction) {
    busy.value = true;
    action.value = name;
    failure.value = "";
    // A new explicit action supersedes the previous release-check claim before
    // it settles; only its own successful result may establish a new one.
    checked.value = false;
    stopPolling();
    invalidatePolls();
  }

  function finishAction() {
    if (!active) return;
    invalidatePolls();
    busy.value = false;
    action.value = null;
    schedulePolling();
  }

  // A rejected action keeps its fixed failure and asks the read-only status
  // endpoint for the native view it left behind, so the UI does not keep
  // presenting an offer or state the native side already moved past.
  async function recoverStatus() {
    // A poll requested before the rejection describes an older native view.
    // Once recovery starts only this read may replace the status, and it still
    // never clears the fixed error for the rejected action.
    invalidatePolls();
    const ticket = epoch;
    try {
      const next = decodeClientUpdate(await call("updater_status"));
      if (active && ticket === epoch) observe(next);
    } catch {
      // Keep the last confirmed status when even the recovery read fails.
    }
  }

  async function check() {
    if (!idle.value) return;
    beginAction("check");
    try {
      const next = decodeClientUpdate(await call("updater_check"));
      if (!active) return;
      adopt(next);
      checked.value = next.state === "current";
      present(next);
    } catch {
      if (active) {
        offerStale = true;
        failure.value = "检查更新失败，请稍后重试。";
        await recoverStatus();
      }
    } finally {
      finishAction();
    }
  }

  // Native collects the secure authorization input; this call carries no token
  // and receives no credential. A newly available offer gets the same single
  // confirmation step as a plain check.
  async function authorize() {
    if (!idle.value) return;
    beginAction("authorize");
    try {
      const next = decodeClientUpdate(await call("updater_authorize"));
      if (!active) return;
      adopt(next);
      checked.value = next.state === "current";
      if (next.state === "authorization_required") failure.value = "授权没有完成，请重试。";
      else present(next);
    } catch {
      if (active) {
        offerStale = true;
        failure.value = "授权没有完成，请重试。";
        await recoverStatus();
      }
    } finally {
      finishAction();
    }
  }

  // The only mutation the renderer starts, and only from the confirmation.
  async function install(offerId: string) {
    if (!idle.value) return;
    beginAction("install");
    try {
      // The native install command runs until replacement. Status polling is a
      // read-only way to show its progress while that command is still running.
      schedulePolling();
      const next = decodeClientUpdate(await call("updater_install", { offerId }));
      if (!active) return;
      adopt(next);
      if (next.state === "authorization_required") failure.value = "需要先完成授权，请重新检查。";
    } catch {
      if (active) {
        offerStale = true;
        failure.value = "更新没有开始或结果未确认，请重新检查。";
        await recoverStatus();
      }
    } finally {
      finishAction();
    }
  }

  // The About row's single path: re-open the known offer, complete the one
  // authorization step, or run a read-only check for a release.
  async function begin() {
    if (!idle.value) return;
    const current = status.value;
    if (current?.state === "authorization_required") await authorize();
    else if (current?.state === "available" && current.offerId && !offerStale) requestConfirmation(current);
    else await check();
  }

  function confirmInstall() {
    const next = confirming.value;
    if (!next || busy.value) return;
    confirming.value = null;
    void install(next.offerId);
  }

  function cancelInstall() {
    if (!busy.value) confirming.value = null;
  }

  onMounted(() => { void load(); });
  onUnmounted(() => {
    active = false;
    stopPolling();
  });

  return { status, confirming, busy, loading, action, failure, checked, idle, progress, begin, check, authorize, confirmInstall, cancelInstall, refreshAfterStartupTimeout };
}

export type ClientUpdateController = ReturnType<typeof useClientUpdate>;
