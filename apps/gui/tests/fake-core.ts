import type { CoreIpc, CoreState } from "../src/transport/core";
export function coreState(patch: Partial<Omit<CoreState, "revision">> & { revision?: string | number } = {}): CoreState {
  const { revision, ...rest } = patch;
  return { revision: String(revision ?? 0), connected: true, kind: "none", elapsed_ms: 0, stop_elapsed_ms: 0, code: null, signal: null, quit_requested: false, quit_confirmed: false, ...rest };
}
export function fakeCore(initial = coreState()) {
  let state = initial, receive: ((state: CoreState) => void) | undefined;
  const calls: { command: string; args?: Record<string, unknown> }[] = [];
  let unlistened = false;
  const ipc: CoreIpc = {
    listen: async handler => { receive = handler; return () => { unlistened = true; receive = undefined; }; },
    invoke: async (command, args) => {
      calls.push({ command, args });
      if (command === "core_start") state = coreState({ revision: (BigInt(state.revision) + 1n).toString(), kind: "running" });
      if (command === "core_stop" || command === "core_quit_confirm") state = { ...state, revision: (BigInt(state.revision) + 1n).toString(), kind: "stopping", quit_confirmed: command === "core_quit_confirm" };
      if (command === "core_quit_cancel") state = { ...state, revision: (BigInt(state.revision) + 1n).toString(), quit_requested: false };
      if (command === "core_log_tail") return "line-one\nline-two\n";
      if (command === "opencode_check") return {state:"absent",reason:"没有接入",details:[],shadow:false};
      if (command === "service_health") return "正常";
      if (command === "service_logs") return {available:true,lines:["line-one","line-two"]};
      if (command === "autostart_status" || command === "autostart_set") return false;
      if (command === "core_manage") {state = coreState({revision:(BigInt(state.revision)+1n).toString(),kind:args?.restart?"running":"exited"});return {kind:'completed',state};}
      return state;
    },
  };
  return { ipc, calls, emit: (next: CoreState) => { state = next; receive?.(next); }, get unlistened() { return unlistened; } };
}
