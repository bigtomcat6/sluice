import { describe, expect, it } from "vitest";
import { createCoreToolsIpc } from "../src/transport/core-tools";

describe("fixed Core tools IPC", () => {
  it("uses argument-free commands and preserves bounded printed file references", async () => {
    const calls: unknown[] = [];
    const output = '{"apiKey":"{file:/temporary/state/data-token}"}';
    const tools = createCoreToolsIpc(async (...args) => {
      calls.push(args);
      return args[0] === "core_migration_status" ? true : args[0] === "core_integrate" ? output : null;
    });
    expect(await tools.migrationStatus()).toBe(true);
    expect(await tools.migrate()).toBeUndefined();
    expect(await tools.integrate()).toBe(output);
    expect(calls).toEqual([["core_migration_status"], ["core_migrate"], ["core_integrate"]]);
  });
  it("accepts false status and exactly 256 KiB of UTF-8 output", async () => {
    expect(await createCoreToolsIpc(async () => false).migrationStatus()).toBe(false);
    const output = "é".repeat(128 * 1024);
    expect(await createCoreToolsIpc(async () => output).integrate()).toBe(output);
  });
  it("requests a v2 fragment explicitly without changing the default IPC", async () => {
    const calls: unknown[] = [];
    const tools = createCoreToolsIpc(async (...args) => { calls.push(args); return '{"providers":{}}'; });
    expect(await tools.integrate('2')).toBe('{"providers":{}}');
    expect(calls).toEqual([["core_integrate", {version:"2"}]]);
  });
  it("never exposes raw rejections or malformed IPC values", async () => {
    for (const method of ["migrationStatus", "migrate", "integrate"] as const) {
      const tools = createCoreToolsIpc(async () => { throw "SECRET_BODY"; });
      await expect(tools[method]()).rejects.toThrow(/^io$/);
      const running = createCoreToolsIpc(async () => { throw "core_running"; });
      await expect(running[method]()).rejects.toThrow(/^core_running$/);
      await expect(createCoreToolsIpc(async () => ({ body: "SECRET" }))[method]()).rejects.toThrow(/^io$/);
    }
    await expect(createCoreToolsIpc(async () => "é".repeat(128 * 1024) + "x").integrate()).rejects.toThrow(/^too_large$/);
  });
});
