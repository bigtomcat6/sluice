import { invoke } from "@tauri-apps/api/core";
import { listen } from "@tauri-apps/api/event";
export interface TrayModel {
  title: string; connection: string; core: string; can_start: boolean; can_stop: boolean;
  can_restart?: boolean;
  notice?: string;
  endpoints: { id: string; model: string; group?: string; accounts: { id: string; current: boolean; enabled: boolean; pinned: boolean }[] }[];
}
export type TrayAction = { kind: "select"; endpoint: string; account: string } | { kind: "unpin"; endpoint: string } | { kind: "start" | "stop" | "restart" };
export interface TrayIpc { update(model: TrayModel): Promise<unknown>; listen(handler: (event: unknown) => void): Promise<() => void> }
export const trayIpc: TrayIpc = {
  update: model => invoke("tray_update", { model }),
  listen: handler => listen<unknown>("tray-action", event => handler(event.payload)),
};
export function trayAction(value: unknown): TrayAction | null {
  if (!value || typeof value !== "object" || Array.isArray(value)) return null;
  const e = value as Record<string, unknown>, keys = Object.keys(e);
  if ((e.kind === "start" || e.kind === "stop" || e.kind === "restart") && keys.length === 1) return { kind: e.kind };
  const slug = /^[a-z0-9][a-z0-9._-]{0,63}$/;
  if (e.kind === "select" && keys.length === 3 && typeof e.endpoint === "string" && slug.test(e.endpoint) && typeof e.account === "string" && slug.test(e.account)) return { kind: "select", endpoint: e.endpoint, account: e.account };
  if (e.kind === "unpin" && keys.length === 2 && typeof e.endpoint === "string" && slug.test(e.endpoint)) return { kind: "unpin", endpoint: e.endpoint };
  return null;
}
