import { computed, onUnmounted, ref, watch, type Ref } from "vue";
import type { Snapshot } from "../control/api/schema";
import type { UsageExportScope } from "../control/usage-types";
import { formatUsageBytes, formatUsageRows } from "../control/usage-display";
import { safeCode } from "../transport/safe-code";
import { cancelUsageExport, startUsageExport, type ExportEvent } from "../transport/usage-export";
import type { UsageFlow } from "./useUsage";

type ExportStage = "idle" | "starting" | "running" | "cancelling" | "finished" | "cancelled" | "error";

const exportErrors: Record<string, string> = {
  export_busy: "已有导出或保存窗口在进行，请先完成它。",
  export_cancelled: "导出已取消。",
  export_limit: "导出超过 100,000 行、64 MB 或 120 秒的上限，没有生成文件。请缩小范围后再试。",
  export_cursor_invalid: "数据在导出过程中发生变化，没有生成文件。请重试。",
  export_target_exists: "目标文件已存在，请换一个文件名。",
  export_target_changed: "保存位置已变化，没有生成文件。请重新选择。",
  export_unavailable: "暂时无法导出，请重新连接 Core 后再试。",
  token_invalid: "控制令牌无效，请重新连接 Core。",
  timeout: "导出超时，没有生成完整文件。",
  io: "导出失败，没有生成完整文件。",
};

// The scope is fixed when the export starts, so leaving the page or changing the
// filters does not affect it. Only losing Core or closing the App cancels it.
export function useUsageExport(flow: Pick<UsageFlow, "captureExportScope">, snapshot: Ref<Snapshot | null>, connected: Ref<boolean>) {
  const stage = ref<ExportStage>("idle");
  const id = ref<string | null>(null);
  const rows = ref(0), bytes = ref(0), code = ref(""), note = ref("");
  let generation = 0, alive = true;
  const busy = computed(() => ["starting", "running", "cancelling"].includes(stage.value));
  const canCancel = computed(() => id.value !== null && busy.value);
  const resultText = computed(() => {
    if (stage.value === "starting") return "请选择保存位置…";
    if (stage.value === "running") return `正在导出：${formatUsageRows(rows.value)} 行 · ${formatUsageBytes(bytes.value)}`;
    if (stage.value === "cancelling") return "正在取消导出…";
    if (stage.value === "finished") return `已导出 ${formatUsageRows(rows.value)} 行 · ${formatUsageBytes(bytes.value)}`;
    if (stage.value === "cancelled") return note.value || "导出已取消，没有生成完整文件。";
    if (stage.value === "error") return note.value || (exportErrors[code.value] ?? "导出失败，没有生成完整文件。");
    return "";
  });

  function cancelId(value: string): void {
    void cancelUsageExport(value).catch(() => {});
  }
  function invalidate(reason: string): void {
    generation++;
    if (id.value) cancelId(id.value);
    if (busy.value) {
      stage.value = "cancelled";
      note.value = reason;
    }
    id.value = null;
  }

  async function start(): Promise<void> {
    if (busy.value) return;
    const captured = flow.captureExportScope();
    if (captured === null) {
      generation++;
      id.value = null;
      stage.value = "error";
      code.value = "export_unavailable";
      note.value = "用量还没有读取成功，暂时无法导出。请先刷新。";
      return;
    }
    const fixed = JSON.parse(JSON.stringify(captured)) as UsageExportScope;
    const token = ++generation;
    const valid = () => alive && token === generation && connected.value;
    stage.value = "starting"; id.value = null;
    rows.value = 0; bytes.value = 0; code.value = ""; note.value = "";
    const onEvent = (event: ExportEvent) => {
      if (!valid()) {
        if (event.kind === "reserved") cancelId(event.id);
        return;
      }
      if (event.kind === "reserved") id.value = event.id;
      else if (event.kind === "progress") { stage.value = "running"; rows.value = event.rows; bytes.value = event.bytes; }
      else if (event.kind === "finished") { stage.value = "finished"; rows.value = event.rows; bytes.value = event.bytes; id.value = null; }
      else if (event.kind === "cancelled") { stage.value = "cancelled"; id.value = null; }
      else { stage.value = "error"; code.value = event.code; id.value = null; }
    };
    try {
      const handle = await startUsageExport(fixed, onEvent);
      if (!valid()) {
        if (handle) void handle.cancel().catch(() => {});
        return;
      }
      if (handle === null) {
        // Declining the save panel is not a result worth reporting.
        if (stage.value === "starting") stage.value = "idle";
        id.value = null;
        return;
      }
      if (stage.value === "starting" || stage.value === "running") {
        id.value = handle.id;
        if (stage.value === "starting") stage.value = "running";
      }
    } catch (cause) {
      if (!valid()) return;
      stage.value = "error"; id.value = null;
      code.value = safeCode(cause instanceof Error ? cause.message : cause);
    }
  }

  async function cancel(): Promise<void> {
    const target = id.value;
    if (!target || !busy.value) return;
    stage.value = "cancelling";
    try {
      await cancelUsageExport(target);
    } catch (cause) {
      if (!alive) return;
      stage.value = "error"; id.value = null;
      code.value = safeCode(cause instanceof Error ? cause.message : cause);
    }
  }

  function dismiss(): void {
    if (!busy.value) { stage.value = "idle"; note.value = ""; code.value = ""; }
  }

  watch(connected, on => { if (!on) invalidate("连接已断开，导出已取消。"); });
  watch(() => snapshot.value?.server_epoch ?? "", (next, previous) => { if (previous && next !== previous) invalidate("Core 已重启，导出已取消。"); });
  onUnmounted(() => {
    alive = false;
    invalidate("");
  });

  return { stage, busy, canCancel, resultText, start, cancel, dismiss };
}

export type UsageExportController = ReturnType<typeof useUsageExport>;
