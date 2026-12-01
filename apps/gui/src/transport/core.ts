import { invoke } from "@tauri-apps/api/core";
import { listen } from "@tauri-apps/api/event";
import { managerIpc, type ManagerIpc } from "./manager";
import type { SettingsInvoke } from "./settings";
export interface ForceStopTarget {
  expected_revision: string; expected_core: { pid: number; started_at: number }; stop_operation_id: string;
}
export interface CoreState {
  revision: string; connected: boolean; kind: "none" | "running" | "stopping" | "exited" | "unknown";
  elapsed_ms: number; stop_elapsed_ms: number; code: number | null; signal: number | null;
  quit_requested: boolean; quit_confirmed: boolean;
  owned_pid?: number | null;
}
export interface CoreIpc {
  manager?: ManagerIpc;
  invoke: SettingsInvoke;
  listen: (receive: (state: CoreState) => void) => Promise<() => void>;
}
export const coreIpc: CoreIpc = { invoke, manager: managerIpc, listen: receive => listen<CoreState>("core-state", event => receive(event.payload)) };
