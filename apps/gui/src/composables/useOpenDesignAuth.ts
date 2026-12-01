// OpenDesign quota-account login and local binding flow. Every operation
// captures the provider, configured revision, connection epoch and the exact
// attempt/binding revision it was issued for; a response that no longer matches
// the current identity is dropped. Auth and quota reads own independent
// AbortControllers, and teardown cancels a page-owned attempt once through a
// separate bounded request instead of reusing an already-aborted signal.
import { onMounted, onUnmounted, ref, shallowRef, watch, type Ref } from "vue";
import { AuthError, HttpError, type FetchLike } from "../control/api/client";
import {
  cancelQuotaAuth,
  confirmQuotaAuth,
  getQuotaAuth,
  pollQuotaAuth,
  removeQuotaAuth,
  startQuotaAuth,
  type QuotaAuthState,
} from "../control/quota-auth-client";
import type { QuotaIdentity } from "./useQuota";
import { CONTROL_URL } from "../transport/tauri-fetch";

const OFFICIAL = /^https:\/\/([a-z0-9.-]+)(?::(\d+))?(\/[^?#]*)?$/i;
const CANONICAL = "https://amr-link.open-design.ai/v1";
const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const REVISION = /^[0-9a-f]{64}$/;
// The Core already bounds one device request; this only stops a teardown cancel
// from staying pending forever when the control plane never answers.
const CANCEL_BOUND_MS = 10_000;

// officialOpenDesignBase recognizes the only reviewed inference base URL,
// accepting the trailing-slash and explicit :443 spellings plus any letter case
// for scheme and host. A provider is classified by its configured URL, never by
// its user-assigned id or display name.
export function officialOpenDesignBase(raw: string): string | null {
  const match = OFFICIAL.exec(raw);
  if (!match) return null;
  if (match[1].toLowerCase() !== "amr-link.open-design.ai") return null;
  if (match[2] !== undefined && match[2] !== "443") return null;
  const path = match[3] ?? "";
  if (path !== "/v1" && path !== "/v1/") return null;
  return CANONICAL;
}

interface Requested {
  provider: string;
  revision: string;
  attempt: string;
}

// QuotaAuthBinding is the confirmed binding, kept separately from the volatile
// status projection: a transient read failure may discard the current status but
// must not erase the account the Core still has bound.
export interface QuotaAuthBinding {
  revision: string;
  account_label: string;
  workspace_label: string;
}

export function useOpenDesignAuth(identity: Ref<QuotaIdentity>, fetch: FetchLike, open: (url: string) => Promise<void>, interactive?: Ref<boolean>) {
  const state = shallowRef<QuotaAuthState | null>(null), binding = shallowRef<QuotaAuthBinding | null>(null);
  const loading = ref(false), failure = ref("");
  let mounted = false, generation = 0, fatal = false, aborter: AbortController | null = null;
  let timer: ReturnType<typeof setTimeout> | undefined;
  // The attempt this page created. Only such an attempt is canceled on
  // teardown; a pending attempt discovered through GET is polled so a reloaded
  // page still shows approval, but it belongs to the Core and is left to the
  // panel's explicit cancel or the server TTL.
  let owned: Requested | null = null;

  const identityKey = () => JSON.stringify(identity.value);
  const valid = () => identity.value.connected && SLUG.test(identity.value.provider) && REVISION.test(identity.value.revision);
  const options = (signal: AbortSignal) => ({ baseUrl: CONTROL_URL, token: "", fetch, signal });

  function stopTimer() {
    if (timer !== undefined) { clearTimeout(timer); timer = undefined; }
  }

  // abandonOwned sends exactly one bounded cancel for the page's own attempt.
  // It never reuses the aborted read signal and never blocks teardown.
  function abandonOwned() {
    const request = owned;
    owned = null;
    if (!request) return;
    const controller = new AbortController();
    const bound = setTimeout(() => controller.abort(), CANCEL_BOUND_MS);
    void cancelQuotaAuth(options(controller.signal), request.provider, request.revision, request.attempt)
      .catch(() => { /* Core expiry reclaims an unreachable attempt. */ })
      .finally(() => clearTimeout(bound));
  }

  function invalidate() {
    generation++;
    stopTimer();
    aborter?.abort();
    aborter = null;
    loading.value = false;
    abandonOwned();
  }

  // The delay is the server's interval with a two-second floor. Polling follows
  // whatever pending attempt the Core reports, including one created before this
  // page mounted; only cancel-on-teardown is restricted to a page-owned attempt.
  function schedule(next: QuotaAuthState) {
    stopTimer();
    if (interactive?.value === false || next.status !== "pending" || !next.attempt) return;
    const seconds = next.attempt.poll_after_seconds;
    const delay = Math.max(2, Number.isSafeInteger(seconds) && seconds > 0 ? seconds : 2) * 1000;
    timer = setTimeout(() => { timer = undefined; void poll(); }, delay);
  }

  // project stores only the decoded public projection and then reconciles the
  // page-owned attempt: awaiting_binding stops polling until the user confirms,
  // and a terminal state releases ownership so no later teardown cancels it.
  // Pending and awaiting_binding stay owned, because leaving the page abandons
  // them and must send exactly one bounded cancel. It deliberately leaves the
  // failure message alone, so a recovery answer can update the authoritative
  // binding without claiming this page's failed action succeeded.
  function project(next: QuotaAuthState) {
    state.value = next;
    // The Core's answer is authoritative for the bound account: a non-empty
    // revision replaces the previous binding, an empty one means it is gone.
    binding.value = next.binding_revision
      ? { revision: next.binding_revision, account_label: next.account_label, workspace_label: next.workspace_label }
      : null;
    const terminal = next.status === "bound" || next.status === "none" || next.status === "expired" || next.status === "error";
    if (owned && (!next.attempt || next.attempt.id !== owned.attempt || terminal)) owned = null;
    if (next.status === "pending") schedule(next); else stopTimer();
  }

  function accept(next: QuotaAuthState) {
    project(next);
    failure.value = "";
  }

  function fail(error: unknown) {
    stopTimer();
    // Only an authoritative answer discards the last accepted projection, which
    // includes the confirmed binding and the attempt labels. A transient service
    // or network failure keeps it (the Core still holds that binding) and, while
    // an attempt is pending, retries at the server's interval instead of
    // busy-looping; Core expiry reclaims an unreachable attempt.
    const retry = () => {
      if (state.value?.status !== "pending" || timer !== undefined) return;
      const seconds = state.value.attempt?.poll_after_seconds ?? 0;
      timer = setTimeout(() => { timer = undefined; void poll(); }, Math.max(2, Number.isSafeInteger(seconds) && seconds > 0 ? seconds : 2) * 1000);
    };
    if (error instanceof AuthError) {
      fatal = true;
      state.value = null;
      binding.value = null;
      failure.value = "控制连接需要重新认证";
      return;
    }
    if (error instanceof HttpError) {
      if (error.status === 404) { fatal = true; state.value = null; binding.value = null; failure.value = "此提供商不支持 OpenDesign 额度登录"; return; }
      if (error.status === 409) { failure.value = "配置已变化，请重新读取登录状态"; return; }
      failure.value = "额度登录服务暂不可用";
      retry();
      return;
    }
    if (error instanceof Error && error.message === "invalid_quota_auth") {
      failure.value = "登录响应无法识别";
      return;
    }
    failure.value = "登录状态查询失败，请稍后重试";
    retry();
  }

  async function load() {
    if (!mounted || fatal || !valid()) return;
    stopTimer();
    aborter?.abort();
    const own = ++generation, key = identityKey(), controller = new AbortController();
    aborter = controller;
    loading.value = true;
    failure.value = "";
    try {
      const next = await getQuotaAuth(options(controller.signal), identity.value.provider, identity.value.revision);
      if (!mounted || own !== generation || key !== identityKey()) return;
      accept(next);
    } catch (error) {
      if (!mounted || own !== generation || key !== identityKey() || controller.signal.aborted) return;
      fail(error);
    } finally {
      if (own === generation) { loading.value = false; if (aborter === controller) aborter = null; }
    }
  }

  async function start() {
    if (!mounted || fatal || !valid() || loading.value) return;
    stopTimer();
    // The Core invalidates any previous attempt when a new device request starts.
    const provider = identity.value.provider, revision = identity.value.revision;
    const own = ++generation, key = identityKey(), controller = new AbortController();
    aborter?.abort();
    aborter = controller;
    loading.value = true;
    failure.value = "";
    try {
      const next = await startQuotaAuth(options(controller.signal), provider, revision);
      if (!mounted || own !== generation || key !== identityKey()) return;
      owned = next.attempt ? { provider, revision, attempt: next.attempt.id } : null;
      accept(next);
    } catch (error) {
      if (!mounted || own !== generation || key !== identityKey() || controller.signal.aborted) return;
      fail(error);
    } finally {
      if (own === generation) { loading.value = false; if (aborter === controller) aborter = null; }
    }
  }

  async function poll() {
    const attempt = state.value?.status === "pending" ? state.value.attempt?.id : undefined;
    if (!mounted || fatal || !valid() || !attempt) return;
    const provider = identity.value.provider, revision = identity.value.revision;
    const own = ++generation, key = identityKey(), controller = new AbortController();
    aborter?.abort();
    aborter = controller;
    try {
      const next = await pollQuotaAuth(options(controller.signal), provider, revision, attempt);
      if (!mounted || own !== generation || key !== identityKey()) return;
      accept(next);
    } catch (error) {
      if (!mounted || own !== generation || key !== identityKey() || controller.signal.aborted) return;
      fail(error);
    } finally {
      if (aborter === controller) aborter = null;
    }
  }

  // recoverStatus re-reads the authoritative binding after an ambiguous failure.
  // It is the only recovery: a confirmation is never repeated optimistically.
  // The answer is authoritative about which account is bound, so the caller
  // projects it even when it does not prove this mutation took effect; `proved`
  // only decides whether the mutation is reported as successful.
  async function recoverStatus(provider: string, revision: string, own: number, key: string, signal: AbortSignal, proved: (next: QuotaAuthState) => boolean): Promise<{ next: QuotaAuthState; proved: boolean } | null> {
    try {
      // Recovery reads the identity the mutation was issued for and runs on the
      // current tracked operation controller, so an identity change, disconnect
      // or unmount aborts it exactly like the mutation it follows; it never
      // outlives the page operation.
      const next = await getQuotaAuth(options(signal), provider, revision);
      if (!mounted || own !== generation || key !== identityKey()) return null;
      return { next, proved: proved(next) };
    } catch (error) {
      if (signal.aborted || !mounted || own !== generation || key !== identityKey()) return null;
      // A 401/403 from the recovery read is authoritative for the control
      // session and a 404 for the provider; both become the same fatal stops as
      // a direct mutation failure instead of surfacing the earlier, less
      // meaningful network error. A transient failure keeps that earlier error.
      if (error instanceof AuthError || (error instanceof HttpError && error.status === 404)) fail(error);
      return null;
    }
  }

  // recoverOrFail handles one ambiguous mutation failure. A direct control-auth
  // failure is authoritative and stops at once without a recovery read; a
  // transient failure may be resolved by one GET. Whatever that read says about
  // the bound account is projected immediately, so an authoritative empty or
  // newer binding never leaves a stale account reading quota. Only a proven
  // effect clears the failure; otherwise the original message stays, so the
  // requested action is never reported as having succeeded.
  async function recoverOrFail(error: unknown, provider: string, revision: string, own: number, key: string, controller: AbortController, proved: (next: QuotaAuthState) => boolean): Promise<void> {
    if (error instanceof AuthError) { fail(error); return; }
    const recovered = await recoverStatus(provider, revision, own, key, controller.signal, proved);
    if (recovered) {
      if (recovered.proved) { accept(recovered.next); return; }
      project(recovered.next);
    }
    if (!mounted || own !== generation || key !== identityKey() || controller.signal.aborted || fatal) return;
    fail(error);
  }

  async function confirm() {
    if (!mounted || fatal || loading.value) return;
    // Confirmation is offered only after the Core reports approval; a pending
    // device attempt must never be confirmed ahead of that state.
    if (state.value?.status !== "awaiting_binding") return;
    const attempt = state.value.attempt?.id;
    if (!attempt) return;
    const provider = identity.value.provider, revision = identity.value.revision, before = binding.value?.revision ?? "";
    const own = ++generation, key = identityKey(), controller = new AbortController();
    stopTimer();
    aborter?.abort();
    aborter = controller;
    loading.value = true;
    failure.value = "";
    try {
      const next = await confirmQuotaAuth(options(controller.signal), provider, revision, attempt);
      if (!mounted || own !== generation || key !== identityKey()) return;
      accept(next);
    } catch (error) {
      if (!mounted || own !== generation || key !== identityKey() || controller.signal.aborted) return;
      await recoverOrFail(error, provider, revision, own, key, controller, next => next.binding_revision !== "" && next.binding_revision !== before);
    } finally {
      if (own === generation) { loading.value = false; if (aborter === controller) aborter = null; }
    }
  }

  async function cancel() {
    if (!mounted || loading.value) return;
    const request = owned;
    const attempt = state.value?.attempt?.id ?? request?.attempt;
    if (!attempt) { void load(); return; }
    const provider = request?.provider ?? identity.value.provider;
    const revision = request?.revision ?? identity.value.revision;
    owned = null;
    stopTimer();
    const own = ++generation, key = identityKey(), controller = new AbortController();
    aborter?.abort();
    aborter = controller;
    loading.value = true;
    failure.value = "";
    try {
      const next = await cancelQuotaAuth(options(controller.signal), provider, revision, attempt);
      if (!mounted || own !== generation || key !== identityKey()) return;
      accept(next);
    } catch (error) {
      if (!mounted || own !== generation || key !== identityKey() || controller.signal.aborted) return;
      await recoverOrFail(error, provider, revision, own, key, controller, next => next.attempt?.id !== attempt);
    } finally {
      if (own === generation) { loading.value = false; if (aborter === controller) aborter = null; }
    }
  }

  async function remove() {
    if (!mounted || loading.value) return;
    const current = binding.value?.revision ?? "";
    if (!SLUG.test(identity.value.provider) || !/^[0-9a-f]{32}$/.test(current)) return;
    const provider = identity.value.provider, revision = identity.value.revision;
    const own = ++generation, key = identityKey(), controller = new AbortController();
    stopTimer();
    aborter?.abort();
    aborter = controller;
    loading.value = true;
    failure.value = "";
    try {
      const next = await removeQuotaAuth(options(controller.signal), provider, revision, current);
      if (!mounted || own !== generation || key !== identityKey()) return;
      accept(next);
    } catch (error) {
      if (!mounted || own !== generation || key !== identityKey() || controller.signal.aborted) return;
      await recoverOrFail(error, provider, revision, own, key, controller, next => next.binding_revision !== current);
    } finally {
      if (own === generation) { loading.value = false; if (aborter === controller) aborter = null; }
    }
  }

  // openActivation is the only path to the system browser. It is called from a
  // user click and never from polling or a state change.
  async function openActivation() {
    const url = state.value?.attempt?.activation_url;
    if (!url) return;
    try {
      await open(url);
    } catch {
      if (mounted) failure.value = "无法打开系统浏览器，请手动复制授权链接";
    }
  }

  watch(identityKey, () => {
    invalidate();
    state.value = null;
    binding.value = null;
    failure.value = "";
    fatal = false;
    void load();
  }, { flush: "sync" });

  // A list may read the confirmed binding without owning an authorization UI.
  // Closing the floating detail abandons its attempt with the same bounded
  // cleanup used on teardown, while keeping the confirmed binding available.
  if (interactive) watch(interactive, () => {
    invalidate();
    state.value = null;
    void load();
  }, { flush: "sync" });

  onMounted(() => { mounted = true; void load(); });
  onUnmounted(() => { mounted = false; invalidate(); });

  return { state, binding, loading, failure, start, poll, confirm, cancel, remove, openActivation };
}
