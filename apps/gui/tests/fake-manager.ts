import { readFileSync } from "node:fs";
import { decodeManagerSnapshot, type ManagerIpc } from "../src/transport/manager";

// Explicit new-native fixture owner. Legacy fakeCore deliberately keeps its old
// injected API, while managed App tests use the real verifier's retained output.
export function fakeManager() {
  const raw = JSON.parse(readFileSync("tests/fixtures/managed-native/actual-native-manager-snapshot.json", "utf8"));
  let receive: Parameters<ManagerIpc["listen"]>[0] | undefined, sequence = 1;
  const calls: { command: string; args?: Record<string, unknown> }[] = [];
  const next = () => { if (raw.native_seam) raw.native_seam.sequence = String(sequence++); return structuredClone(raw); };
  const ipc: ManagerIpc = {
    listen: async fn => { receive = fn; return () => { receive = undefined; }; },
    invoke: async (command,args) => { calls.push({command,args}); if(command === "manager_status") return next(); if(command === "settings_inspect") return {app_source:"/Applications/应用 新版.app"}; const envelope = args!.action as {request_id:string;command:{action:string;confirmed_inflight?:boolean;expected_core?:{pid:number;started_at:number}}}; const id = envelope.request_id;
      const action = envelope.command;
      // Real Go guards: consent is unconditional, and scheduling binds Core identity.
      if ((action.action === 'stop' || action.action === 'restart_now') && action.confirmed_inflight !== true || action.action === 'schedule_idle_restart' && (!action.expected_core || action.expected_core.pid < 1 || action.expected_core.started_at <= 0)) return {v:1,id,result:null,error:{code:'invalid_request'}};
      return {v:1,id,result:{kind:"accepted",operation_id:id,accepted_revision:raw.status.revision},error:null}; },
  };
  return {raw,ipc,calls,observation:next,emit:()=>receive?.(decodeManagerSnapshot(next()))};
}
