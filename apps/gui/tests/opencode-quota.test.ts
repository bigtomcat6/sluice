// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { defineComponent, h, nextTick, shallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import { useOpenCodeQuota, type OpenCodeQuotaController } from "../src/composables/useOpenCodeQuota";
import type { ConnectionState } from "../src/control/state/store";
import type { QuotaAgent, QuotaState, QuotaSwitchResult } from "../src/transport/opencode-quota";
import type { ConfigProjection } from "../src/transport/opencode-config";

const PATH = "/fixture/global/opencode.jsonc";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
  vi.restoreAllMocks();
});

function connection(): ConnectionState {
  return {
    phase: "connected",
    snapshot: null,
    serverEpoch: null,
    sequence: null,
    generation: 1,
    lastSnapshotAt: null,
    stale: false,
    error: null,
    startHint: null,
  };
}

function row(patch: Partial<QuotaAgent> = {}): QuotaAgent {
  return {
    agent_id: "reviewer",
    current_model: "sluice/review#high",
    armed: true,
    router_model: "sluice/review#high",
    fallback_model: "openai/gpt-6.2-sol#xhigh-low",
    switched_to: null,
    switched_at: null,
    last_subscription: "openai/gpt-5",
    verdict: "frozen",
    recovery: "none",
    latched: false,
    needs_check: false,
    ...patch,
  };
}

function state(agents: QuotaAgent[]): QuotaState {
  return {
    target: { path: PATH, chosen: true, missing: false, generation: "1" },
    agents,
  };
}

function projection(): ConfigProjection {
  return {
    target: { path: PATH, is_default: false, chosen: true, missing: false, generation: "1" },
    baseline_id: "2",
    exists: true,
    fields: [{
      field: { kind: "root" },
      value: "openai/gpt-5",
      editable: true,
      inherited: false,
      scope: null,
      input_limit: null,
      reason: null,
    }],
    opencode_models: ["openai/gpt-5"],
    router_models: [],
    router_declared: [],
    router_disabled: [],
    route_protocols: [],
    router_ready: true,
    warnings: [],
    undo_id: null,
  };
}

function mountQuota(
  call: (command: string, args?: Record<string, unknown>) => Promise<unknown>,
  targetKey = shallowRef<string | null>(`${PATH}|1`),
  targetPath = shallowRef<string | null>(PATH),
  onSwitched = vi.fn(),
) {
  let quota!: OpenCodeQuotaController;
  const live = shallowRef(connection());
  const wrapper = mount(defineComponent({
    setup() {
      quota = useOpenCodeQuota({
        connection: live,
        targetKey,
        targetPath,
        call,
        onSwitched,
      });
      return () => h("div");
    },
  }));
  mounted.push(wrapper);
  return { wrapper, quota, live, onSwitched };
}

it("asks Native to decide and switches without a WebView token", async () => {
  const calls: { command: string; args?: Record<string, unknown> }[] = [];
  const call = async (command: string, args?: Record<string, unknown>): Promise<unknown> => {
    calls.push({ command, args });
    if (command === "opencode_quota_read") return state([row()]);
    if (command === "opencode_quota_switch") {
      return {
        outcome: "switched",
        record_saved: true,
        projection: projection(),
        state: state([row({
          current_model: "openai/gpt-6.2-sol#xhigh-low",
          switched_to: "openai/gpt-6.2-sol#xhigh-low",
          switched_at: 1000,
          verdict: "frozen",
          latched: true,
        })]),
      } satisfies QuotaSwitchResult;
    }
    throw new Error(`unexpected ${command}`);
  };
  const { onSwitched } = mountQuota(call);
  await flushPromises();
  expect(calls.filter(item => item.command === "opencode_quota_read")).toHaveLength(1);
  const switchCall = calls.find(item => item.command === "opencode_quota_switch")!;
  expect(switchCall.args).toEqual({ generation: "1", agentId: "reviewer" });
  expect(onSwitched).toHaveBeenCalledTimes(1);

  calls.length = 0;
  await flushPromises();
  expect(calls.filter(item => item.command === "opencode_quota_switch")).toHaveLength(0);
});

it("never switches on unknown verdict or while Native has a latch", async () => {
  const calls: string[] = [];
  const call = async (command: string): Promise<unknown> => {
    calls.push(command);
    if (command === "opencode_quota_read") return state([row({ verdict: "unknown" })]);
    if (command === "opencode_quota_switch") return { outcome: "blocked", record_saved: true, projection: null, state: state([row({ verdict: "unknown" })]) };
    throw new Error(`unexpected ${command}`);
  };
  mountQuota(call);
  await flushPromises();
  expect(calls).not.toContain("opencode_quota_switch");
});

it("keeps a confirmed recovery as a prompt and does not request another write", async () => {
  const calls: string[] = [];
  let switched = false;
  const call = async (command: string): Promise<unknown> => {
    calls.push(command);
    if (command === "opencode_quota_read") {
      return state([row(switched
        ? { current_model: "openai/gpt-6.2-sol#xhigh-low", switched_to: "openai/gpt-6.2-sol#xhigh-low", switched_at: 1000, verdict: "available", recovery: "confirmed", latched: false }
        : {})]);
    }
    if (command === "opencode_quota_switch") {
      switched = true;
      return {
        outcome: "switched",
        record_saved: true,
        projection: projection(),
        state: state([row({ current_model: "openai/gpt-6.2-sol#xhigh-low", switched_to: "openai/gpt-6.2-sol#xhigh-low", switched_at: 1000, verdict: "available", recovery: "confirmed", latched: false })]),
      } satisfies QuotaSwitchResult;
    }
    throw new Error(`unexpected ${command}`);
  };
  const { quota } = mountQuota(call);
  await flushPromises();
  expect(calls.filter(item => item === "opencode_quota_switch")).toHaveLength(1);
  await quota.load();
  await flushPromises();
  expect(calls.filter(item => item === "opencode_quota_switch")).toHaveLength(1);
  expect(quota.agent("reviewer")?.recovery).toBe("confirmed");
});

it("ignores a switch receipt after the selected target changed", async () => {
  let resolveSwitch!: (value: unknown) => void;
  let read = 0;
  const targetKey = shallowRef<string | null>(`${PATH}|1`);
  const targetPath = shallowRef<string | null>(PATH);
  const call = async (command: string): Promise<unknown> => {
    if (command === "opencode_quota_read") {
      read += 1;
      return state([row()]);
    }
    if (command === "opencode_quota_switch") {
      return new Promise(resolve => { resolveSwitch = resolve; });
    }
    throw new Error(`unexpected ${command}`);
  };
  const { onSwitched } = mountQuota(call, targetKey, targetPath);
  await flushPromises();
  targetKey.value = `${PATH}|2`;
  await nextTick();
  resolveSwitch({
    outcome: "switched",
    record_saved: true,
    projection: projection(),
    state: state([row({ current_model: "openai/gpt-6.2-sol#xhigh-low", switched_to: "openai/gpt-6.2-sol#xhigh-low", switched_at: 1000, latched: true })]),
  });
  await flushPromises();
  expect(onSwitched).not.toHaveBeenCalled();
  expect(read).toBeGreaterThan(1);
});

it("does not poll Native when there are no armed agents", async () => {
  const calls: string[] = [];
  const call = async (command: string): Promise<unknown> => {
    calls.push(command);
    if (command === "opencode_quota_read") return state([]);
    throw new Error(`unexpected ${command}`);
  };
  const { live } = mountQuota(call);
  await flushPromises();
  const before = calls.length;
  live.value = connection();
  await nextTick();
  await flushPromises();
  expect(calls.filter(item => item === "opencode_quota_read")).toHaveLength(1);
  expect(calls.length).toBe(before);
});
