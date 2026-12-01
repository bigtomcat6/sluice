import { onMounted, onUnmounted, ref, watch, type ShallowRef } from "vue";
import type { FetchLike } from "../control/api/client";
import { readProcessStatus } from "../control/process-client";
import type { ConnectionState } from "../control/state/store";
import { CONTROL_URL } from "../transport/tauri-fetch";

export const PROCESS_STATUS_POLL_MS = 5000;
const PROCESS_STATUS_TIMEOUT_MS = 4000;

// One bounded read-only poller for the always-visible status area. It never
// stacks requests, stops on disconnect/hidden/unmount, and clears every old
// memory/running fact after a failure or identity change.
export function useProcessStatus(state: ShallowRef<ConnectionState>, fetch: FetchLike) {
  const coreBytes = ref<number | null>(null);
  const privacyRunning = ref(false);
  const privacyBytes = ref<number | null>(null);
  let active = false;
  let visible = typeof document === "undefined" || document.visibilityState !== "hidden";
  let timer: ReturnType<typeof setTimeout> | undefined;
  let request: AbortController | undefined;
  let ticket = 0;

  const target = () => {
    const current = state.value;
    const snapshot = current.snapshot;
    return current.phase === "connected" && !current.stale && snapshot
      ? `${current.generation}/${snapshot.server_epoch}/${snapshot.core?.pid ?? 0}/${snapshot.core?.started_at ?? 0}`
      : "";
  };
  function clear() {
    coreBytes.value = null;
    privacyRunning.value = false;
    privacyBytes.value = null;
  }
  function stop() {
    ticket++;
    if (timer !== undefined) { clearTimeout(timer); timer = undefined; }
    request?.abort();
    request = undefined;
  }
  function schedule() {
    if (timer !== undefined) { clearTimeout(timer); timer = undefined; }
    if (!active || !visible || !target()) return;
    timer = setTimeout(() => { timer = undefined; void load(); }, PROCESS_STATUS_POLL_MS);
  }
  async function load() {
    if (!active || !visible || request || !target()) return;
    const expected = target(), currentTicket = ++ticket;
    const controller = new AbortController();
    request = controller;
    const timeout = setTimeout(() => controller.abort(), PROCESS_STATUS_TIMEOUT_MS);
    try {
      const next = await readProcessStatus({ fetch, signal: controller.signal, baseUrl: CONTROL_URL, token: "rust-owned" });
      if (!active || !visible || currentTicket !== ticket || expected !== target()) return;
      coreBytes.value = next.core.rss_bytes;
      privacyRunning.value = next.privacy.running;
      privacyBytes.value = next.privacy.running ? next.privacy.rss_bytes : null;
    } catch {
      if (currentTicket === ticket) clear();
    } finally {
      clearTimeout(timeout);
      if (request === controller) request = undefined;
      if (currentTicket === ticket) schedule();
    }
  }
  function visibility() {
    const next = typeof document === "undefined" || document.visibilityState !== "hidden";
    if (next === visible) return;
    visible = next;
    if (!visible) { stop(); clear(); }
    else if (active) void load();
  }
  watch(target, () => { stop(); clear(); if (active && visible) void load(); }, { flush: "sync" });
  onMounted(() => {
    active = true;
    document.addEventListener("visibilitychange", visibility);
    void load();
  });
  onUnmounted(() => {
    active = false;
    stop();
    clear();
    document.removeEventListener("visibilitychange", visibility);
  });
  return { coreBytes, privacyRunning, privacyBytes, refresh: load };
}
