import { expect, it } from "vitest";
import { applyRouteDraft, PIN_FAILED, pinFailureText } from "../../src/routing/apply";
import { ConfigConflictError } from "../../src/control/config-client";

const OLD = "a".repeat(64), NEW = "b".repeat(64);
const put = { router_version: 6 as const, base_revision: OLD, models: [], providers: [], links: [], schedules: [], groups: [], max_concurrent_requests: 32 };
const pinReceipt = (provider: string | null) => ({ endpoint: "build", previous: "a", current: provider ?? "a", changed: true, generation: "3", selected_at: "2026-11-05T01:00:00Z", pin: provider ? { provider, pinned_at: "2026-11-05T01:00:00Z", expires_at: null } : null, warnings: [] });
function deps(fail = false) {
  const order: string[] = [];
  return { order, deps: {
    put: async () => { order.push("put"); return { revision: NEW, warnings: [], selections: {} }; },
    pin: async (_e: string, p: string, r: string) => { order.push(`pin ${p}@${r}`); if (fail) throw new ConfigConflictError(); return pinReceipt(p); },
    unpin: async () => { order.push("unpin"); if (fail) throw new Error("offline"); return pinReceipt(null); },
  } };
}

it("PUTs first, then pins with the revision the PUT returned", async () => {
  const x = deps();
  expect(await applyRouteDraft(x.deps as any, { endpoint: "build", baseRevision: OLD, put, pin: "b" })).toMatchObject({ config: "applied", pin: "applied", revision: NEW });
  expect(x.order).toEqual(["put", `pin b@${NEW}`]);
});

it("a pin-only draft pins with the base revision and an unchanged draft does nothing", async () => {
  const x = deps();
  expect(await applyRouteDraft(x.deps as any, { endpoint: "build", baseRevision: OLD, put: null, pin: null })).toMatchObject({ config: "unchanged", pin: "applied", revision: OLD });
  expect(await applyRouteDraft(x.deps as any, { endpoint: "build", baseRevision: OLD, put: null, pin: undefined })).toMatchObject({ config: "unchanged", pin: "unchanged" });
  expect(x.order).toEqual(["unpin"]);
});

it("returns { failed } when the pin is refused and keeps the PUT outcome", async () => {
  const x = deps(true);
  const result = await applyRouteDraft(x.deps as any, { endpoint: "build", baseRevision: OLD, put, pin: "b" });
  expect(result).toMatchObject({ config: "applied", revision: NEW, pin: { failed: expect.stringContaining("别处改过") } });
  expect(pinFailureText(result)).toMatch(new RegExp(`^${PIN_FAILED}：`));
  expect(PIN_FAILED).toBe("配置已生效，置顶没有生效");
  const unpin = await applyRouteDraft(x.deps as any, { endpoint: "build", baseRevision: OLD, put, pin: null });
  expect(unpin.pin).toEqual({ failed: "置顶请求没有成功，请检查连接后明确重试（不会自动重试）" });
});

it("propagates PUT errors without pinning", async () => {
  const x = deps();
  await expect(applyRouteDraft({ ...x.deps, put: async () => { throw new ConfigConflictError(); } } as any, { endpoint: "build", baseRevision: OLD, put, pin: "b" })).rejects.toBeInstanceOf(ConfigConflictError);
  expect(x.order).toEqual([]);
});
