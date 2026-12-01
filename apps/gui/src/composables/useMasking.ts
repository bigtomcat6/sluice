import { computed, onUnmounted, reactive, shallowRef, watch, type ShallowRef } from "vue";
import type { ConnectionState } from "../control/state/store";
import { HttpError, type FetchLike } from "../control/api/client";
import { getMaskingSummary, listMaskingRecords, getMaskingRecord, getMaskingPayload, revealMaskingHit, clearMaskingRecords, type MaskingQuery } from "../control/privacy-client";
import { CONTROL_URL } from "../transport/tauri-fetch";
import type { ResultSink } from "./useOperationNotice";

type Summary = Awaited<ReturnType<typeof getMaskingSummary>>;
type RecordSummary = Awaited<ReturnType<typeof getMaskingRecord>>;
type Detail = { record: RecordSummary; payload: Awaited<ReturnType<typeof getMaskingPayload>> | null; originals: { hitID: string; value: string }[]; message: string };
export function useMasking(state: ShallowRef<ConnectionState>, fetch: FetchLike, results?: ResultSink) {
  const summary = shallowRef<Summary | null>(null), records = shallowRef<RecordSummary[]>([]), detail = shallowRef<Detail | null>(null);
  const query = reactive<MaskingQuery>({ days: 30, limit: 50 });
  const busy = shallowRef(false), message = shallowRef("");
  const pageCoverage = shallowRef("unavailable"), truncated = shallowRef(false), cursor = shallowRef("");
  const coverage = computed(() => !summary.value || summary.value.coverage === "unavailable" || pageCoverage.value === "unavailable" ? "unavailable" : summary.value.coverage === "partial" || pageCoverage.value === "partial" ? "partial" : "complete");
  const identity = computed(() => state.value.phase === "connected" && !state.value.stale && state.value.snapshot ? `${state.value.generation}/${state.value.snapshot.server_epoch}` : "");
  let active = true, generation = 0, committedQuery: MaskingQuery = {}, clearing = false;
  const requests = new Map<string, AbortController>();
  function invalidate() { generation++; for (const c of requests.values()) c.abort(); requests.clear(); busy.value = false; }
  function close() { invalidate(); detail.value = null; clearing = false; }
  function reset() { close(); summary.value = null; records.value = []; cursor.value = ""; pageCoverage.value = "unavailable"; truncated.value = false; message.value = ""; clearing = false; }
  watch(identity, reset, { flush: "sync" });
  async function run<T>(slot: string, work: (o: { fetch: FetchLike; signal: AbortSignal; baseUrl: string; token: string }) => Promise<T>, adopt: (value: T) => void, failed?: (error: unknown) => void) {
    if (!active || !identity.value) return;
    requests.get(slot)?.abort();
    const controller = new AbortController(), target = identity.value, ticket = generation;
    requests.set(slot, controller); busy.value = true;
    const valid = () => active && target === identity.value && ticket === generation && requests.get(slot) === controller && !controller.signal.aborted;
    try { const value = await work({ fetch, signal: controller.signal, baseUrl: CONTROL_URL, token: "rust-owned" }); if (valid()) adopt(value); }
    catch (error) { if (valid()) { if (failed) failed(error); else message.value = "读取脱敏记录失败，请手动刷新；未知不等于零。"; } }
    finally { if (requests.get(slot) === controller) { requests.delete(slot); busy.value = requests.size > 0; } }
  }
  async function refresh() {
    if (clearing) return;
    reset(); committedQuery = Object.fromEntries(Object.entries(query).filter(([key, value]) => key !== "cursor" && value !== undefined && value !== ""));
    await Promise.all([
      run("summary", o => getMaskingSummary(o, committedQuery.days ?? 30), v => { summary.value = v; }),
      run("list", o => listMaskingRecords(o, committedQuery), v => { records.value = v.records; cursor.value = v.next_cursor; pageCoverage.value = v.coverage; truncated.value = v.truncated; }),
    ]);
  }
  async function next() {
    if (busy.value || !cursor.value || clearing) return;
    const nextCursor = cursor.value;
    await run("list", o => listMaskingRecords(o, { ...committedQuery, cursor: nextCursor }), v => {
      const seen = new Set(records.value.map(r => r.id));
      const additions = v.records.filter(r => { if (seen.has(r.id)) return false; seen.add(r.id); return true; });
      records.value = [...records.value, ...additions];
      cursor.value = v.next_cursor === nextCursor ? "" : v.next_cursor; pageCoverage.value = v.coverage; truncated.value ||= v.truncated;
    });
  }
  async function open(id: string) {
    if (clearing) return;
    close();
    await run("detail", o => getMaskingRecord(o, id), record => { detail.value = { record, payload: null, originals: [], message: "" }; });
  }
  function unavailable(error: unknown) { return error instanceof HttpError && error.status === 410 ? "原文已不可用" : "读取详情失败，请明确重试；不会从磁盘或日志补全。"; }
  async function loadPayload() {
    const id = detail.value?.record.id;
    if (!id || clearing || detail.value?.payload || requests.has("payload")) return;
    await run("payload", o => getMaskingPayload(o, id), payload => { if (detail.value?.record.id === id) detail.value = { ...detail.value, payload, message: "" }; }, error => { if (detail.value) detail.value = { ...detail.value, message: unavailable(error) }; });
  }
  async function reveal(hitID: string) {
    const id = detail.value?.record.id;
    if (!id || clearing || !detail.value?.record.values.some(h => h.id === hitID) || requests.has("reveal") || detail.value.originals.some(h => h.hitID === hitID)) return;
    await run("reveal", o => revealMaskingHit(o, id, hitID), v => { if (detail.value?.record.id === id) detail.value = { ...detail.value, originals: [...detail.value.originals, { hitID, value: v.value }], message: "" }; }, error => { if (detail.value) detail.value = { ...detail.value, message: unavailable(error) }; });
  }
  async function clear() {
    if (clearing || !identity.value) return;
    // Invalidate BEFORE the POST, including transports which ignore abort.
    reset(); clearing = true;
    const target = identity.value, ticket = generation, result = results?.begin({ retainError: true });
    let confirmed = false;
    await run("clear", clearMaskingRecords, () => { confirmed = true; result?.success("脱敏记录已清空；保留策略、密钥、模型和活跃请求还原映射。"); }, () => { message.value = "清空结果未知，请手动刷新检查；不会自动重试。"; result?.error(message.value); });
    if (active && target === identity.value && ticket === generation) { clearing = false; if (confirmed) await refresh(); }
  }
  onUnmounted(() => { active = false; reset(); });
  return { summary, records, detail, coverage, busy, query, refresh, next, open, loadPayload, reveal, clear, close, message, truncated, cursor };
}
export type MaskingController = ReturnType<typeof useMasking>;
