import { onBeforeUnmount, ref, shallowRef, watch, type Ref, type ShallowRef } from "vue";
import { HttpError, type FetchLike } from "../control/api/client";
import { readProviderHealth, type ProviderHealth as ProviderHealthReport } from "../control/routing-client";
import { CONTROL_URL } from "../transport/tauri-fetch";

export interface ProviderHealthIdentity { provider: string; epoch: string; revision: string; connected: boolean }
export interface ProviderHealthModel {
  report: ShallowRef<ProviderHealthReport | null>;
  error: Ref<string>;
  loading: Ref<boolean>;
  read: () => Promise<void>;
}

// Reports are reusable only for the exact provider, server epoch and config
// revision they were read under. A reopen inside the refresh cooldown shows the
// last completed read instead of issuing another request.
const MAX_CACHED_REPORTS = 32;
const cached = new Map<string, ProviderHealthReport>();
function reportKey(identity: Pick<ProviderHealthIdentity, "provider" | "epoch" | "revision">) {
  return `${identity.provider}/${identity.epoch}/${identity.revision}`;
}
function remember(key: string, report: ProviderHealthReport) {
  cached.delete(key);
  cached.set(key, report);
  if (cached.size > MAX_CACHED_REPORTS) cached.delete(cached.keys().next().value!);
}
// Test isolation only; production keeps the bounded module cache for the
// lifetime of the WebView.
export function clearProviderHealthCache() {
  cached.clear();
}

export function useProviderHealth(identity: Ref<ProviderHealthIdentity>, fetch: FetchLike, options: { auto?: boolean } = {}): ProviderHealthModel {
  const report = shallowRef<ProviderHealthReport | null>(null);
  const error = ref("");
  const loading = ref(false);
  let alive = true;
  let serial = 0;
  let request: AbortController | undefined;
  function stop() {
    serial++;
    request?.abort();
    request = undefined;
    loading.value = false;
  }
  async function read() {
    const current = identity.value;
    if (!alive || !current.connected || !current.epoch || !current.revision || !current.provider) return;
    stop();
    const ticket = serial, key = reportKey(current), controller = new AbortController();
    request = controller;
    loading.value = true;
    error.value = "";
    try {
      const next = await readProviderHealth({ baseUrl: CONTROL_URL, token: "rust-owned", fetch, signal: controller.signal }, current.provider);
      if (controller.signal.aborted) return;
      // The answer must belong to the identity that asked. A response for an
      // older epoch/revision is discarded rather than shown as current health.
      if (next.provider !== current.provider || next.server_epoch !== current.epoch || next.config_revision !== current.revision) {
        if (alive && ticket === serial) { report.value = null; cached.delete(key); }
        return;
      }
      remember(key, next);
      if (!alive || ticket !== serial) return;
      report.value = next;
      error.value = "";
    } catch (caught) {
      if (!alive || ticket !== serial || controller.signal.aborted) return;
      report.value = null;
      cached.delete(key);
      error.value = caught instanceof HttpError && caught.status === 404
        ? "当前 Core 不支持被动健康，请升级 Core"
        : "健康观察暂不可用";
    } finally {
      if (alive && ticket === serial) { loading.value = false; request = undefined; }
    }
  }
  function follow() {
    stop();
    const current = identity.value;
    const key = reportKey(current);
    const known = current.connected && current.epoch && current.revision && current.provider ? cached.get(key) ?? null : null;
    report.value = known;
    error.value = "";
    if (options.auto !== false) void read();
  }
  watch(() => [identity.value.provider, identity.value.epoch, identity.value.revision, identity.value.connected].join("/"), follow, { immediate: true, flush: "sync" });
  onBeforeUnmount(() => { alive = false; stop(); });
  return { report, error, loading, read };
}
