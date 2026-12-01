import { invoke } from "@tauri-apps/api/core";
import type { SettingsInvoke } from "./settings";
import { safeCode } from "./safe-code";

export type OpenCodeVersion = "1" | "2";

export interface CoreToolsIpc {
  migrationStatus(): Promise<boolean>;
  migrate(): Promise<void>;
  integrate(version?: OpenCodeVersion): Promise<string>;
}

export function createCoreToolsIpc(call: SettingsInvoke = invoke): CoreToolsIpc {
  async function run(command: string, args?: Record<string, unknown>): Promise<unknown> {
    try { return await (args ? call(command, args) : call(command)); }
    catch (error) { throw new Error(safeCode(error)); }
  }
  return {
    async migrationStatus() {
      const value = await run("core_migration_status");
      if (typeof value !== "boolean") throw new Error("io");
      return value;
    },
    async migrate() {
      if (await run("core_migrate") !== null) throw new Error("io");
    },
    async integrate(version = "1") {
      const value = await run("core_integrate", version === "2" ? {version} : undefined);
      if (typeof value !== "string") throw new Error("io");
      if (new TextEncoder().encode(value).byteLength > 256 * 1024) throw new Error("too_large");
      return value;
    },
  };
}
