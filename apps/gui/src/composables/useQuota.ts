import { onMounted, onUnmounted, ref, shallowRef, watch, type Ref } from "vue";
import { AuthError, HttpError, type FetchLike } from "../control/api/client";
import { getQuota, QuotaProviderMissingError, type QuotaReport } from "../control/quota-client";
import { CONTROL_URL } from "../transport/tauri-fetch";
// bindingRevision is the locally confirmed OpenDesign binding. It is part of the
// identity so unbinding or rebinding invalidates an in-flight read immediately;
// without one this hook performs no OpenDesign read at all.
export interface QuotaIdentity { provider: string; revision: string; epoch: string; connected: boolean; bindingRevision?: string }
// A manual refresh reports whether it issued a request and what the Core
// answered: skipped means a passive read already owned the lock and nothing was
// sent, queued is Core's serialization marker, and settled is a completed read.
export type QuotaRefreshOutcome = "skipped" | "queued" | "settled";
// QUEUED_RETRY_MS is the single fixed wait before a queued Core answer is
// re-read. The retry is always a passive GET: the manual POST refresh is issued
// once and never repeated.
const QUEUED_RETRY_MS = 3000;
export function useQuota(identity: Ref<QuotaIdentity>, fetch: FetchLike) {
 const report = shallowRef<QuotaReport | null>(null), loading = ref(false), warning = ref(""), failure = ref(""), queued = ref(false);
 let mounted = false, ticket = 0, aborter: AbortController | null = null, timer: ReturnType<typeof setInterval> | undefined, stopped = false, retry: ReturnType<typeof setTimeout> | undefined;
 const identityKey = () => JSON.stringify(identity.value);
 function clearRetry() { if (retry !== undefined) { clearTimeout(retry); retry = undefined; } }
 function invalidate() { ticket++; aborter?.abort(); aborter = null; loading.value = false; queued.value = false; clearRetry(); }
 async function load(refresh = false): Promise<QuotaRefreshOutcome> {
  // While a queued answer's follow-up GET is pending, the regular poll stays out
  // of the way: starting a read would replace that single follow-up and restart
  // the wait. A manual refresh is an explicit user action and may read.
  if (!mounted || !identity.value.connected || !identity.value.provider || loading.value || (stopped || retry !== undefined) && !refresh) return "skipped";
  const { provider, revision, bindingRevision } = identity.value, key = identityKey(), own = ++ticket, controller = new AbortController();
  aborter = controller; loading.value = true; warning.value = ""; failure.value = "";
  const current = () => mounted && own === ticket && key === identityKey() && !controller.signal.aborted;
  try { const result = await getQuota({ baseUrl: CONTROL_URL, token: "", fetch, signal: controller.signal }, provider, revision, refresh, bindingRevision); if (current()) {
   // A queued answer is the Core's serialization marker, not account data. The
   // previous same-identity projection stays visible and one GET follows after
   // the fixed wait; the marker never stops later reads.
   if (result.error_code === "queued") { queued.value = true; stopped = false; clearRetry(); retry = setTimeout(() => { retry = undefined; void load(); }, QUEUED_RETRY_MS); return "queued"; }
   queued.value = false; clearRetry(); report.value = result; stopped = result.status === "unsupported" || result.status === "auth_required"; return "settled";
  } return "skipped"; }
  catch (error) {
   if (!current()) return "skipped";
   queued.value = false;
   clearRetry();
   // Any authentication or entitlement failure clears the previous projection;
   // an old bound report must never reappear after a rotation or removal.
   if (error instanceof AuthError) { report.value = null; failure.value = "控制连接需要重新认证"; stopped = true; }
   else if (error instanceof HttpError) { report.value = null; stopped = [404, 409].includes(error.status); failure.value = error instanceof QuotaProviderMissingError ? "提供商已不存在，等待配置更新" : error.status === 404 ? "当前 Core 不支持额度查询" : error.status === 409 ? "配置已变化，等待新配置后查询" : "额度服务暂不可用"; }
   else if (error instanceof Error && error.message === "invalid_quota") { report.value = null; failure.value = "额度响应无法识别"; }
   else if (report.value && report.value.updated_at && ["ready", "partial", "stale", "no_subscription"].includes(report.value.status)) warning.value = "网络查询失败；显示上次成功结果，可能已过时";
   else failure.value = "额度查询失败，请稍后刷新";
   // The read completed even though it failed; the error is visible in the
   // caller's own state and must not be reported as a skipped request.
   return "settled";
  }
  finally { if (current()) { loading.value = false; aborter = null; } }
 }
 watch(identityKey, () => { invalidate(); stopped = false; report.value = null; warning.value = ""; failure.value = ""; void load(); }, { flush: "sync" });
 onMounted(() => { mounted = true; void load(); timer = setInterval(() => void load(), 60000); });
 onUnmounted(() => { mounted = false; invalidate(); clearInterval(timer); });
 return { report, loading, warning, failure, queued, refresh: () => load(true) };
}
