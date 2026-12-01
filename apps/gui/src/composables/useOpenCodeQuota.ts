import { onMounted, onUnmounted, ref, shallowRef, watch, type Ref, type ShallowRef } from "vue";
import type { ConnectionState } from "../control/state/store";
import type { SettingsInvoke } from "../transport/settings";
import { safeCode } from "../transport/safe-code";
import { decodeConfigProjection } from "../transport/opencode-config";
import {
  decodeQuotaState,
  decodeQuotaSwitchResult,
  type QuotaAgent,
  type QuotaState,
  type QuotaSwitchResult,
} from "../transport/opencode-quota";

interface QuotaDeps {
  connection: ShallowRef<ConnectionState>;
  targetKey: Ref<string | null>;
  targetPath: Ref<string | null>;
  call: SettingsInvoke;
  onSwitched?: (agentId: string, result: QuotaSwitchResult) => void;
}

export interface OpenCodeQuotaController {
  state: ShallowRef<QuotaState | null>;
  busy: Ref<boolean>;
  message: Ref<string>;
  switching: Ref<Record<string, boolean>>;
  load(): Promise<void>;
  disarm(agentId: string): Promise<boolean>;
  rememberPrevious(agents: { agent_id: string; model: string }[]): Promise<void>;
  agent(agentId: string): QuotaAgent | null;
}

function errorText(error: unknown): string {
  const code = safeCode(error);
  if (code === "core_running") return "另一个文件操作正在进行；将在下一次状态刷新后重试自动切换";
  if (code === "core_identity_unverified" || code === "core_identity_mismatch") {
    return "无法确认当前 Core 启动身份；不自动切换";
  }
  if (code === "opencode_selection_required") return "请先选择并读取配置文件";
  if (code === "opencode_target_missing") return "文件不在了；请更换文件";
  if (code === "opencode_conflict") return "当前文件里的 Agent 值或 Router 接入已变化；未切换，请重新读取核对";
  if (code === "opencode_unsupported") return "该文件或 Agent 不支持自动切换";
  if (code === "connect_failed" || code === "timeout") return "无法从当前 Core 读取额度证据；暂不切换";
  return `自动切换失败：${code}；不会自动重试`;
}

function frozenPresence(connection: ConnectionState): string {
  const snapshot = connection.snapshot;
  if (!snapshot || connection.phase !== "connected" || connection.stale) return "";
  return snapshot.providers
    .filter(provider => typeof provider.quota_frozen_until === "string" && provider.quota_frozen_until !== "")
    .map(provider => provider.id)
    .sort()
    .join(",");
}

export function useOpenCodeQuota(deps: QuotaDeps): OpenCodeQuotaController {
  const state = shallowRef<QuotaState | null>(null);
  const switching = ref<Record<string, boolean>>({});
  const busy = ref(false);
  const message = ref("");

  let active = true;
  let loading = false;
  let needsLoad = false;
  let loadSerial = 0;
  let pending = 0;
  let mounted = true;
  let lastReadAt = 0;
  let retryTimer: ReturnType<typeof setTimeout> | undefined;
  const tickets = new Map<string, number>();
  const requested = new Set<string>();

  function begin(): void {
    pending += 1;
    busy.value = true;
  }

  function end(): void {
    pending = Math.max(0, pending - 1);
    busy.value = pending > 0;
  }

  function agent(agentId: string): QuotaAgent | null {
    return state.value?.agents.find(item => item.agent_id === agentId) ?? null;
  }

  function ready(): boolean {
    const connection = deps.connection.value;
    return connection.phase === "connected" && !connection.stale;
  }

  function adoptState(next: QuotaState): void {
    state.value = next;
    for (const row of next.agents) {
      if (!row.armed || row.latched || row.needs_check || row.switched_to !== null || row.verdict !== "frozen") {
        requested.delete(row.agent_id);
      }
    }
  }

  function maybeSwitch(): void {
    if (!active || !ready() || deps.targetPath.value !== null
      && state.value?.target.path !== deps.targetPath.value) return;
    for (const row of state.value?.agents ?? []) {
      if (!row.armed || row.router_model === null || row.fallback_model === null) continue;
      if (row.switched_to !== null || row.latched || row.needs_check) continue;
      if (row.current_model !== row.router_model || row.verdict !== "frozen") {
        requested.delete(row.agent_id);
        continue;
      }
      if (requested.has(row.agent_id) || switching.value[row.agent_id]) continue;
      requested.add(row.agent_id);
      void switchAgent(row);
    }
  }

  async function load(): Promise<void> {
    if (!active) return;
    if (loading) {
      needsLoad = true;
      return;
    }
    loading = true;
    lastReadAt = Date.now();
    const ticket = ++loadSerial;
    begin();
    try {
      const raw = await deps.call("opencode_quota_read");
      if (!active || ticket !== loadSerial) return;
      const next = decodeQuotaState(raw);
      if (!next) throw new Error("quota_invalid");
      adoptState(next);
      maybeSwitch();
    } catch (error) {
      if (active && ticket === loadSerial) {
        message.value = errorText(error);
        if (safeCode(error) === "core_running") {
          if (retryTimer !== undefined) clearTimeout(retryTimer);
          retryTimer = setTimeout(() => {
            retryTimer = undefined;
            if (active) void load();
          }, 500);
        }
      }
    } finally {
      loading = false;
      end();
      if (needsLoad && active) {
        needsLoad = false;
        void load();
      }
    }
  }

  async function switchAgent(row: QuotaAgent): Promise<void> {
    if (!active || switching.value[row.agent_id]) return;
    const ticket = (tickets.get(row.agent_id) ?? 0) + 1;
    tickets.set(row.agent_id, ticket);
    const visible = state.value;
    const generation = visible?.target.generation;
    if (!generation) return;
    // At startup the WebView may not have restored its editor target yet. Use
    // the Native-selected target as the guard and only ignore a later receipt
    // when the WebView has since selected a different key.
    const target = deps.targetKey.value ?? `${visible.target.path}|${generation}`;
    switching.value = { ...switching.value, [row.agent_id]: true };
    begin();
    try {
      const raw = await deps.call("opencode_quota_switch", {
        generation,
        agentId: row.agent_id,
      });
      const currentTarget = deps.targetKey.value
        ?? (state.value ? `${state.value.target.path}|${state.value.target.generation}` : null);
      if (!active || ticket !== tickets.get(row.agent_id) || target !== currentTarget) return;
      const result = decodeQuotaSwitchResult(raw);
      if (!result) throw new Error("quota_invalid");
      adoptState(result.state);
      if (result.outcome === "switched" && result.projection) {
        let receipt = result;
        let rereadFailed = false;
        try {
          // The receipt may arrive after another writer touched the file. Read
          // the current disk again and use only a projection for this target;
          // `applyAutoSwitch` then discards only the written Agent's draft.
          const fresh = decodeConfigProjection(await deps.call("opencode_config_read", { generation }));
          if (!fresh || fresh.target.path !== result.projection.target.path
            || fresh.target.generation !== result.projection.target.generation) {
            throw new Error("receipt_target_changed");
          }
          receipt = { ...result, projection: fresh };
        } catch {
          rereadFailed = true;
        }
        if (active && target === (deps.targetKey.value
          ?? (state.value ? `${state.value.target.path}|${state.value.target.generation}` : null))) {
          deps.onSwitched?.(row.agent_id, receipt);
        }
        if (active) message.value = rereadFailed
          ? "自动切换已写入，但回执后重读当前文件失败；请重新读取核对"
          : result.record_saved
            ? "Router 额度用完，已切回 OpenCode 订阅；其他字段草稿保留，旧预览已作废"
            : "文件已切回 OpenCode 订阅，但自动状态未能保存；请重新读取核对";
      } else if (result.outcome === "already_processing") {
        message.value = "同一次额度冻结已处理；需要确认恢复后才会再次自动切换";
      } else if (result.outcome === "not_frozen") {
        message.value = "当前额度证据不满足全冻条件；未写入";
      } else if (result.outcome === "blocked") {
        message.value = "自动切换待提交记录未完成；请重新读取核对，保持停用";
      } else if (result.outcome === "changed") {
        message.value = "该 Agent 的文件值或 Router 接入已变化；未写入，请重新读取核对";
      } else if (result.outcome === "unavailable") {
        message.value = "无法确认当前 Core 身份或额度证据；未写入";
      } else if (result.outcome === "not_armed") {
        message.value = "该 Agent 没有有效的自动设置";
      }
      requested.delete(row.agent_id);
    } catch (error) {
      if (active && ticket === tickets.get(row.agent_id)) message.value = errorText(error);
      requested.delete(row.agent_id);
    } finally {
      switching.value = { ...switching.value, [row.agent_id]: false };
      end();
    }
  }

  async function disarm(agentId: string): Promise<boolean> {
    if (busy.value || !active) return false;
    const ticket = (tickets.get(agentId) ?? 0) + 1;
    tickets.set(agentId, ticket);
    begin();
    try {
      const raw = await deps.call("opencode_quota_disarm", { agentId });
      if (!active || ticket !== tickets.get(agentId)) return false;
      const next = decodeQuotaState(raw);
      if (!next) throw new Error("quota_invalid");
      adoptState(next);
      requested.delete(agentId);
      message.value = "已取消该 Agent 的自动切换设置；文件里的模型不变";
      return true;
    } catch (error) {
      if (active && ticket === tickets.get(agentId)) message.value = errorText(error);
      return false;
    } finally {
      end();
    }
  }

  async function rememberPrevious(agents: { agent_id: string; model: string }[]): Promise<void> {
    if (!mounted || agents.length === 0 || !active) return;
    try {
      await deps.call("opencode_quota_remember", { agents });
    } catch (error) {
      if (active) message.value = `未能记住切换前的订阅模型：${safeCode(error)}`;
    }
  }

  watch(() => deps.targetKey.value, (next, previous) => {
    if (!next || next === previous) return;
    requested.clear();
    loadSerial += 1;
    void load();
  }, { flush: "sync" });

  watch([
    () => deps.connection.value.phase,
    () => deps.connection.value.stale,
    () => deps.connection.value.snapshot?.server_epoch,
    () => deps.connection.value.snapshot?.config_revision,
  ], () => {
    if (ready()) void load();
  }, { flush: "sync" });

  watch(() => frozenPresence(deps.connection.value), (next, previous) => {
    if (next === previous) return;
    // A disappearing provider is the recovery edge too. With no automation
    // configured this watcher performs no native read.
    if (state.value?.agents.some(row => row.armed)) void load();
  }, { flush: "sync" });

  // A running GUI must also notice an external file switch-back while the
  // freeze set is unchanged. This is a bounded status recheck only when an
  // automation binding exists; it is not a WebView verdict or token.
  watch(() => deps.connection.value.snapshot?.sequence, () => {
    if (!ready() || !state.value?.agents.some(row => row.armed)) return;
    if (Date.now() - lastReadAt < 10_000) return;
    void load();
  }, { flush: "sync" });

  onMounted(() => {
    void load();
  });

  onUnmounted(() => {
    active = false;
    if (retryTimer !== undefined) clearTimeout(retryTimer);
    retryTimer = undefined;
    mounted = false;
    loading = false;
    loadSerial += 1;
    pending = 0;
    busy.value = false;
  });

  return {
    state,
    busy,
    message,
    switching,
    load,
    disarm,
    rememberPrevious,
    agent,
  };
}
