// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { defineComponent, h, ref, shallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import {
  decodeManagedCatalogList,
  decodeManagedNativeStatus,
  decodeManagedPairReceipt,
  decodeManagedScope,
  decodeManagedScopeList,
  decodeManagedTarget,
  isSelectableCatalog,
  managedMessage,
  type ManagedCatalog,
  type ManagedPairReceipt,
  type ManagedScopeProjection,
  type ManagedTarget,
} from "../src/control/api/managed";
import { createManagedSelectionController } from "../src/composables/useManagedSelection";
import { createNativeManagedService, ManagedNativeError, type ManagedNativeService } from "../src/transport/managed";
import ManagedSelectionPanel from "../src/components/ManagedSelectionPanel.vue";
import Applications from "../src/pages/Applications.vue";
import { useServices } from "../src/composables/useServices";
import { fixture } from "./fake-control";

const HASH = "a".repeat(64);
const apiTarget: ManagedTarget = { kind: "api", endpoint: "deepseek", provider: "a", model: "deepseek", config_revision: HASH };
const subTarget: ManagedTarget = { kind: "subscription", connection_ref: "conn-1", model: "gpt-5" };
const catalogEntry: ManagedCatalog = {
  connection_ref: "conn-1",
  label: "ChatGPT 账号",
  method: "chatgpt-browser",
  status: "available",
  models: [{ id: "gpt-5", label: "GPT-5", capabilities: ["chat"] }],
};
const scope: ManagedScopeProjection = {
  scope_id: "1".repeat(32),
  instance_id: "opencode-1",
  location: "/workspace/project",
  epoch: "1",
  selection_revision: "1",
  catalog_revision: "1",
  catalog: [catalogEntry],
  pending: { selection_revision: "1", target: apiTarget, set_at: "2026-11-16T00:00:00Z" },
  current: {
    binding_id: "binding-1",
    session_hash: "2".repeat(64),
    human_root_hash: "3".repeat(64),
    selection_revision: "1",
    target: subTarget,
    claimed_at: "2026-11-16T00:00:00Z",
    expires_at: "2026-11-16T01:00:00Z",
  },
  status: "active",
  capabilities: { allocation_supported: false, automatic_retry: false },
};
const nativeStatus = {
  target: { path: "/tmp/opencode.json", is_default: false, generation: "gen-1" },
  configured: false,
  paired: true,
  bridge_ready: true,
  accounts_available: true,
  identify_supported: true,
  resource_ready: true,
  instance_label: "opencode-1",
  location: "/workspace/project",
  expires_at: "2026-11-16T01:00:00Z",
  model: "modelrouter-managed/modelresponses",
};
const preview = { id: 1, path: "/tmp/opencode.json", generation: "gen-1", lines: ["+ provider.modelrouter-managed"] };
const write = { path: "/tmp/opencode.json", generation: "gen-1", undo_id: "undo-1", status: "saved" as const };

type NativeCall = { method: keyof ManagedNativeService; args?: unknown };

function fakeNative(): ManagedNativeService & { calls: NativeCall[] } {
  const calls: NativeCall[] = [];
  const service: ManagedNativeService = {
    async status(scopeId) { calls.push({ method: "status", args: scopeId }); return nativeStatus; },
    async listScopes() { calls.push({ method: "listScopes" }); return [scope]; },
    async getScope(scopeId) { calls.push({ method: "getScope", args: scopeId }); return scope; },
    async pair(input) {
      calls.push({ method: "pair", args: input });
      return {
        scope: { ...scope, scope_id: "4".repeat(32), selection_revision: "0", pending: null, current: null },
        expires_at: "2026-11-17T00:00:00Z",
      };
    },
    async select(scopeId, request) {
      calls.push({ method: "select", args: { scopeId, request } });
      return {
        ...scope,
        selection_revision: "2",
        pending: { selection_revision: "2", target: request.target, set_at: "2026-11-16T00:00:00Z" },
      };
    },
    async revoke(scopeId) { calls.push({ method: "revoke", args: scopeId }); return true; },
    async preview(input) { calls.push({ method: "preview", args: input }); return preview; },
    async enable(input) { calls.push({ method: "enable", args: input }); return write; },
    async undoPreview(input) { calls.push({ method: "undoPreview", args: input }); return { ...preview, id: 2 }; },
    async undo(input) { calls.push({ method: "undo", args: input }); return { ...write, undo_id: "undo-2" }; },
    async listAccounts(scopeId) { calls.push({ method: "listAccounts", args: scopeId }); return [catalogEntry]; },
    async identifyAccounts(input) {
      calls.push({ method: "identifyAccounts", args: input });
      return [{ ...catalogEntry, status: "needs_auth" }];
    },
  };
  return Object.assign(service, { calls });
}

function controller(native: ManagedNativeService = fakeNative()) {
  return createManagedSelectionController({
    native,
    snapshot: () => fixture(),
    connected: () => true,
  });
}

function panel(native: ManagedNativeService = fakeNative()) {
  return mount(defineComponent(() => () => h(ManagedSelectionPanel, {
    snapshot: fixture(),
    connected: true,
    disabled: false,
    native,
  })));
}

afterEach(() => vi.restoreAllMocks());

describe("managed wire decoder", () => {
  it("decodes the A1 multi-account catalog and keeps pending/current separate", () => {
    const decoded = decodeManagedScopeList({
      scopes: [{ ...scope, catalog: [catalogEntry, { ...catalogEntry, connection_ref: "conn-2", label: "Second" }] }],
    });
    expect(decoded.scopes[0].catalog).toHaveLength(2);
    expect(decoded.scopes[0].pending?.target).toEqual(apiTarget);
    expect(decoded.scopes[0].current?.target).toEqual(subTarget);
    expect(JSON.stringify(decoded)).not.toContain("capability");
  });

  it("rejects unexpected secret fields, the A0 single catalog, cross-kind targets and overstated capabilities", () => {
    expect(() => decodeManagedScope({ ...scope, capability: "secret" })).toThrow();
    expect(() => decodeManagedScope({ ...scope, catalog: catalogEntry })).toThrow();
    expect(() => decodeManagedTarget({ ...apiTarget, connection_ref: "conn-1" })).toThrow();
    expect(() => decodeManagedTarget({ ...subTarget, endpoint: "deepseek" })).toThrow();
    expect(() => decodeManagedScope({ ...scope, capabilities: { allocation_supported: true, automatic_retry: false } })).toThrow();
    expect(() => decodeManagedPairReceipt({ scope, capability: "secret", expires_at: "2026-11-17T00:00:00Z" })).toThrow();
    expect(() => decodeManagedCatalogList({ catalog: [{ ...catalogEntry, access_token: "secret" }] })).toThrow();
  });

  it("keeps large revision strings and requires a 64-hex API config digest", () => {
    const big = decodeManagedScope({ ...scope, selection_revision: "9007199254740993" });
    expect(big.selection_revision).toBe("9007199254740993");
    expect(decodeManagedTarget(apiTarget)).toEqual(apiTarget);
    expect(() => decodeManagedTarget({ ...apiTarget, config_revision: "1" })).toThrow();
    expect(() => decodeManagedTarget({ ...apiTarget, config_revision: "A".repeat(64) })).toThrow();
  });

  it("accepts unknown methods but never selects them", () => {
    const unknown = { ...catalogEntry, method: "unknown" as const, status: "unknown" as const };
    const decoded = decodeManagedCatalogList({ catalog: [unknown] }).catalog[0];
    expect(decoded.method).toBe("unknown");
    expect(isSelectableCatalog(decoded)).toBe(false);
  });

  it("maps unsupported errors without inventing allocation or history behavior", () => {
    expect(managedMessage("managed_allocation_unsupported")).toContain("allocation");
    expect(managedMessage("history_incompatible")).toContain("不会自动删除");
  });

  it("decodes only a sanitized unsupported-host reason and never treats it as a selection", () => {
    const decoded = decodeManagedNativeStatus({
      ...nativeStatus,
      unsupported: { code: "opencode_version_unsupported", message: "因宿主版本不受支持而停止；暂仅允许 OpenCode 2.4.2" },
    });
    expect(decoded.unsupported).toEqual({
      code: "opencode_version_unsupported",
      message: "因宿主版本不受支持而停止；暂仅允许 OpenCode 2.4.2",
    });
    expect(JSON.stringify(decoded)).not.toContain("capability");
    expect(() => decodeManagedNativeStatus({
      ...nativeStatus,
      unsupported: { code: "opencode_version_unsupported", message: "reason", secret: "token" },
    })).toThrow();
    expect(() => decodeManagedNativeStatus({
      ...nativeStatus,
      unsupported: { code: "Bad Code", message: "reason" },
    })).toThrow();
  });
});

describe("managed native transport", () => {
  it("uses Tauri's camelCase top-level IPC keys and keeps request DTOs snake_case", async () => {
    const calls: Array<{ command: string; args?: Record<string, unknown> }> = [];
    const responses: Record<string, unknown> = {
      managed_status: nativeStatus,
      managed_scopes_list: { scopes: [scope] },
      managed_scope_pair: { scope, expires_at: "2026-11-17T00:00:00Z" },
      managed_scope_get: scope,
      managed_scope_select: scope,
      managed_scope_revoke: { revoked: true },
      managed_preview: preview,
      managed_enable: write,
      managed_undo_preview: preview,
      managed_undo: write,
      managed_accounts_list: { catalog: [catalogEntry] },
      managed_accounts_identify: { catalog: [catalogEntry] },
    };
    const invoke = async (command: string, args?: Record<string, unknown>) => {
      if (!(command in responses)) throw new Error(`unexpected ${command}`);
      calls.push({ command, args });
      return responses[command];
    };
    const service = createNativeManagedService(invoke);
    const id = scope.scope_id;
    const request = { selection_revision: "1", target: apiTarget };
    await service.status(id);
    await service.status(null);
    await service.listScopes();
    await service.getScope(id);
    await service.pair({ instance_id: "opencode-1", location: "/workspace/project", epoch: "7" });
    await service.select(id, request);
    await service.revoke(id);
    await service.preview({ scope_id: id, generation: "gen-1" });
    await service.enable({ scope_id: id, generation: "gen-1", plan_id: "1" });
    await service.undoPreview({ scope_id: id, generation: "gen-1", undo_id: "undo-1" });
    await service.undo({ scope_id: id, generation: "gen-1", plan_id: "2" });
    await service.listAccounts(id);
    await service.identifyAccounts({ scope_id: id, connection_refs: ["conn-1"], confirmed: true });

    expect(calls.filter((call) => call.command === "managed_status").map((call) => call.args)).toEqual([
      { scopeId: id },
      { scopeId: null },
    ]);
    const last = (command: string) => calls.filter((call) => call.command === command).at(-1)?.args;
    expect(last("managed_scopes_list")).toBeUndefined();
    expect(last("managed_scope_pair")).toEqual({ request: { instance_id: "opencode-1", location: "/workspace/project" } });
    expect(last("managed_scope_get")).toEqual({ scopeId: id });
    expect(last("managed_scope_select")).toEqual({ scopeId: id, request });
    expect(last("managed_scope_revoke")).toEqual({ scopeId: id });
    expect(last("managed_preview")).toEqual({ request: { scope_id: id, generation: "gen-1" } });
    expect(last("managed_enable")).toEqual({ request: { scope_id: id, generation: "gen-1", plan_id: "1" } });
    expect(last("managed_undo_preview")).toEqual({ request: { scope_id: id, generation: "gen-1", undo_id: "undo-1" } });
    expect(last("managed_undo")).toEqual({ request: { scope_id: id, generation: "gen-1", plan_id: "2" } });
    expect(last("managed_accounts_list")).toEqual({ scopeId: id });
    expect(last("managed_accounts_identify")).toEqual({ request: { scope_id: id, connection_refs: ["conn-1"], confirmed: true } });
    for (const call of calls) {
      expect(Object.keys(call.args ?? {})).not.toContain("scope_id");
    }
    expect(JSON.stringify(last("managed_scope_pair"))).not.toContain("epoch");
  });

  it("pairs without forwarding an epoch and preserves a large decimal epoch", async () => {
    let forwarded: Record<string, unknown> | undefined;
    const invoke = async (command: string, args?: Record<string, unknown>) => {
      if (command !== "managed_scope_pair") throw new Error("unexpected");
      forwarded = args;
      return { scope: { ...scope, epoch: "9007199254740993" }, expires_at: "2026-11-17T00:00:00Z" };
    };
    const service = createNativeManagedService(invoke);
    const receipt = await service.pair({ instance_id: "i", location: "/l", epoch: "7" });
    expect(forwarded).toEqual({ request: { instance_id: "i", location: "/l" } });
    expect(JSON.stringify(forwarded)).not.toContain("epoch");
    expect(receipt.scope.epoch).toBe("9007199254740993");
    expect(typeof receipt.scope.epoch).toBe("string");
  });
});

describe("managed controller", () => {
  it("loads only Core scopes and native status; no identify or account resolve on startup", async () => {
    const native = fakeNative();
    const managed = controller(native);
    await managed.refresh();
    expect(native.calls.map((call) => call.method)).toEqual(["listScopes", "status"]);
    expect(native.calls.find((call) => call.method === "status")?.args).toBe(scope.scope_id);
    expect(managed.scopes.value).toHaveLength(1);
    expect(managed.selectedScope.value?.scope_id).toBe(scope.scope_id);
  });

  it("pairs through native without a plugin epoch and rejects an unsafe receipt", async () => {
    const native = fakeNative();
    const managed = controller(native);
    await managed.refresh();
    expect(await managed.pair({ instance_id: "i", location: "/l" })).toBe(true);
    expect(native.calls.find((call) => call.method === "pair")?.args).toEqual({ instance_id: "i", location: "/l" });

    const unsafeInvoke = vi.fn(async (command: string) => {
      if (command === "managed_scopes_list") return { scopes: [scope] };
      if (command === "managed_status") return nativeStatus;
      if (command === "managed_scope_pair") return { scope: { ...scope, capability: "secret" }, expires_at: "2026-11-17T00:00:00Z" };
      throw new Error("unexpected");
    });
    const rejected = controller(createNativeManagedService(unsafeInvoke));
    await rejected.refresh();
    expect(await rejected.pair({ instance_id: "i", location: "/l" })).toBe(false);
    expect(rejected.error.value).toContain("未允许");
    expect(JSON.stringify(rejected.scopes.value)).not.toContain("secret");
  });

  it("uses only the native-returned epoch and revision after pairing without a plugin epoch", async () => {
    const native = fakeNative();
    const pairedScope: ManagedScopeProjection = {
      ...scope,
      scope_id: "5".repeat(32),
      epoch: "9007199254740993",
      selection_revision: "0",
      pending: null,
      current: null,
    };
    vi.spyOn(native, "pair").mockResolvedValue({ scope: pairedScope, expires_at: "2026-11-17T00:00:00Z" });
    vi.spyOn(native, "listScopes").mockResolvedValue([]);
    vi.spyOn(native, "status").mockResolvedValue({ ...nativeStatus, paired: false, configured: false });
    const managed = controller(native);
    expect(await managed.pair({ instance_id: "i", location: "/l" })).toBe(true);
    expect(managed.selectedScope.value?.epoch).toBe("9007199254740993");
    expect(managed.selectedScope.value?.selection_revision).toBe("0");
    const select = vi.spyOn(native, "select").mockResolvedValue({
      ...pairedScope,
      selection_revision: "1",
      pending: { selection_revision: "1", target: apiTarget, set_at: "2026-11-16T00:00:00Z" },
    });
    expect(await managed.selectTarget(managed.selectedScope.value!, apiTarget)).toBe(true);
    expect(select).toHaveBeenCalledWith(pairedScope.scope_id, { selection_revision: "0", target: apiTarget });
  });

  it("does not apply a stale pair receipt over a newer scope", async () => {
    const native = fakeNative();
    const newer: ManagedScopeProjection = {
      ...scope,
      scope_id: "6".repeat(32),
      epoch: "9007199254740995",
      selection_revision: "4",
      pending: null,
      current: null,
    };
    let resolvePair!: (value: ManagedPairReceipt) => void;
    vi.spyOn(native, "pair").mockReturnValueOnce(new Promise<ManagedPairReceipt>((resolve) => { resolvePair = resolve; }));
    vi.spyOn(native, "listScopes").mockResolvedValue([newer]);
    vi.spyOn(native, "status").mockResolvedValue({ ...nativeStatus, instance_label: newer.instance_id, location: newer.location });
    const managed = controller(native);
    const stale = managed.pair({ instance_id: "old", location: "/old" });
    await managed.refresh();
    expect(managed.selectedScope.value?.scope_id).toBe(newer.scope_id);
    resolvePair({
      scope: { ...scope, scope_id: "7".repeat(32), epoch: "9007199254740997", selection_revision: "0", pending: null, current: null },
      expires_at: "2026-11-17T00:00:00Z",
    });
    expect(await stale).toBe(false);
    expect(managed.selectedScope.value?.scope_id).toBe(newer.scope_id);
    expect(managed.selectedScope.value?.epoch).toBe("9007199254740995");
    expect(managed.pairExpiry.value).toBeNull();
    expect(managed.notice.value).toBe("");
  });

  it("does not surface a stale pair failure over a newer scope", async () => {
    const native = fakeNative();
    const newer: ManagedScopeProjection = {
      ...scope,
      scope_id: "8".repeat(32),
      epoch: "9007199254740996",
      selection_revision: "4",
      pending: null,
      current: null,
    };
    let rejectPair!: (failure: unknown) => void;
    vi.spyOn(native, "pair").mockReturnValueOnce(new Promise<ManagedPairReceipt>((_, reject) => { rejectPair = reject; }));
    vi.spyOn(native, "listScopes").mockResolvedValue([newer]);
    const managed = controller(native);
    const stale = managed.pair({ instance_id: "old", location: "/old" });
    await managed.refresh();
    rejectPair(new ManagedNativeError("connect_failed"));
    expect(await stale).toBe(false);
    expect(managed.error.value).toBe("");
    expect(managed.selectedScope.value?.scope_id).toBe(newer.scope_id);
    expect(managed.selectedScope.value?.epoch).toBe("9007199254740996");
  });

  it("applies only a matching newer selection and keeps current separate", async () => {
    const native = fakeNative();
    const managed = controller(native);
    await managed.refresh();
    const initial = managed.selectedScope.value!;
    expect(await managed.selectTarget(initial, apiTarget)).toBe(true);
    expect(native.calls.find((call) => call.method === "select")?.args).toEqual({
      scopeId: scope.scope_id,
      request: { selection_revision: "1", target: apiTarget },
    });
    expect(managed.selectedScope.value?.selection_revision).toBe("2");
    expect(managed.selectedScope.value?.current?.target).toEqual(subTarget);
  });

  it("ignores a stale selection response after a newer refresh", async () => {
    const native = fakeNative();
    const managed = controller(native);
    await managed.refresh();
    const initial = managed.selectedScope.value!;
    let resolveSelect!: (value: ManagedScopeProjection) => void;
    vi.spyOn(native, "select").mockReturnValue(new Promise((resolve) => { resolveSelect = resolve; }));
    const pending = managed.selectTarget(initial, apiTarget);
    await managed.refresh();
    resolveSelect({
      ...scope,
      selection_revision: "2",
      pending: { selection_revision: "2", target: apiTarget, set_at: "2026-11-16T00:00:00Z" },
    });
    await pending;
    expect(managed.selectedScope.value?.selection_revision).toBe("1");
  });

  it("never downgrades a large revision string", async () => {
    const native = fakeNative();
    vi.spyOn(native, "listScopes").mockResolvedValue([{ ...scope, selection_revision: "9007199254740993" }]);
    const managed = controller(native);
    await managed.refresh();
    const initial = managed.selectedScope.value!;
    vi.spyOn(native, "select").mockResolvedValue({
      ...initial,
      selection_revision: "9007199254740992",
      pending: { selection_revision: "9007199254740992", target: apiTarget, set_at: "2026-11-16T00:00:00Z" },
    });
    expect(await managed.selectTarget(initial, apiTarget)).toBe(false);
    expect(managed.selectedScope.value?.selection_revision).toBe("9007199254740993");
    vi.spyOn(native, "select").mockResolvedValue({
      ...initial,
      selection_revision: "9007199254740994",
      pending: { selection_revision: "9007199254740994", target: apiTarget, set_at: "2026-11-16T00:00:00Z" },
    });
    expect(await managed.selectTarget(initial, apiTarget)).toBe(true);
    expect(managed.selectedScope.value?.selection_revision).toBe("9007199254740994");
  });

  it("requires explicit consent and sends only the selected connection refs", async () => {
    const native = fakeNative();
    const managed = controller(native);
    await managed.refresh();
    await managed.loadAccounts(managed.selectedScope.value!);
    expect(native.calls.some((call) => call.method === "listAccounts")).toBe(true);
    expect(await managed.identifyAccounts([catalogEntry.connection_ref], false)).toBe(false);
    expect(native.calls.some((call) => call.method === "identifyAccounts")).toBe(false);
    expect(await managed.identifyAccounts([catalogEntry.connection_ref], true)).toBe(true);
    expect(native.calls.find((call) => call.method === "identifyAccounts")?.args).toEqual({
      scope_id: scope.scope_id,
      connection_refs: [catalogEntry.connection_ref],
      confirmed: true,
    });
  });

  it("keeps the write success when the follow-up status read fails", async () => {
    const native = fakeNative();
    const managed = controller(native);
    await managed.refresh();
    await managed.previewConfig();
    vi.spyOn(native, "status").mockRejectedValue(new ManagedNativeError("connect_failed"));
    expect(await managed.enableConfig(true)).toBe(true);
    expect(managed.notice.value).toContain("已写入");
    expect(managed.error.value).toContain("不可达");
  });

  it("previews, requires confirmation before enable, and supports drift-safe undo", async () => {
    const native = fakeNative();
    const managed = controller(native);
    await managed.refresh();
    expect(await managed.previewConfig()).toBe(true);
    expect(managed.preview.value?.lines).toEqual(preview.lines);
    expect(await managed.enableConfig(false)).toBe(false);
    expect(native.calls.some((call) => call.method === "enable")).toBe(false);
    expect(await managed.enableConfig(true)).toBe(true);
    expect(native.calls.find((call) => call.method === "enable")?.args).toEqual({
      scope_id: scope.scope_id,
      generation: "gen-1",
      plan_id: "1",
    });
    expect(managed.enabled.value?.undo_id).toBe("undo-1");
    expect(await managed.undoPreviewConfig()).toBe(true);
    expect(await managed.undoConfig(false)).toBe(false);
    expect(native.calls.some((call) => call.method === "undo")).toBe(false);
    expect(await managed.undoConfig(true)).toBe(true);
    expect(native.calls.find((call) => call.method === "undo")?.args).toEqual({
      scope_id: scope.scope_id,
      generation: "gen-1",
      plan_id: "2",
    });

    const drift = fakeNative();
    const drifted = controller(drift);
    await drifted.refresh();
    await drifted.previewConfig();
    await drifted.enableConfig(true);
    vi.spyOn(drift, "undoPreview").mockRejectedValue(new ManagedNativeError("opencode_conflict"));
    expect(await drifted.undoPreviewConfig()).toBe(false);
    expect(drifted.error.value).toContain("已变化");
    expect(drifted.notice.value).not.toContain("已撤销");
    expect(drifted.enabled.value).toBeNull();
  });
});

describe("managed panel", () => {
  it("renders pending/current separately, capabilities and manual-trial-off", async () => {
    const wrapper = panel();
    await flushPromises();
    expect(wrapper.get("[data-managed-pending]").text()).toContain("API deepseek / a / deepseek");
    expect(wrapper.get("[data-managed-current]").text()).toContain("订阅");
    expect(wrapper.text()).toContain("无 allocation");
    expect(wrapper.text()).toContain("排队不 freeze");
    expect(wrapper.get("[data-managed-trial]").text()).toContain("关闭");
    wrapper.unmount();
  });

  it("pairs without a plugin-provided epoch or an enabled config", async () => {
    const native = fakeNative();
    const pairedScope: ManagedScopeProjection = {
      ...scope,
      scope_id: "5".repeat(32),
      epoch: "9007199254740993",
      selection_revision: "0",
      pending: null,
      current: null,
    };
    vi.spyOn(native, "listScopes").mockResolvedValue([]);
    vi.spyOn(native, "status").mockResolvedValue({ ...nativeStatus, paired: false, configured: false });
    const pair = vi.spyOn(native, "pair").mockResolvedValue({ scope: pairedScope, expires_at: "2026-11-17T00:00:00Z" });
    const wrapper = panel(native);
    await flushPromises();
    expect(wrapper.find("[data-managed-epoch]").exists()).toBe(false);
    expect(wrapper.text()).not.toContain("由 managed 插件提供");
    await wrapper.get("[data-managed-instance]").setValue("opencode-new");
    await wrapper.get("[data-managed-location]").setValue("/workspace/new");
    await wrapper.get("form").trigger("submit");
    await flushPromises();
    expect(pair).toHaveBeenCalledWith({ instance_id: "opencode-new", location: "/workspace/new" });
    expect(wrapper.text()).toContain("配对成功");
    expect(wrapper.text()).toContain("epoch 9007199254740993");
    wrapper.unmount();
  });

  it("disables unknown methods and needs_auth entries", async () => {
    const native = fakeNative();
    vi.spyOn(native, "listScopes").mockResolvedValue([{
      ...scope,
      catalog: [
        { ...catalogEntry, method: "unknown", status: "unknown" },
        { ...catalogEntry, connection_ref: "conn-2", status: "needs_auth" },
      ],
    }]);
    const wrapper = panel(native);
    await flushPromises();
    await wrapper.get("[data-managed-mode-subscription]").trigger("click");
    await flushPromises();
    expect(wrapper.get('[data-managed-catalog="conn-1"]').attributes("disabled")).toBeDefined();
    expect(wrapper.get('[data-managed-catalog="conn-2"]').attributes("disabled")).toBeDefined();
    expect(wrapper.text()).toContain("method 未识别");
    expect(wrapper.text()).toContain("需要重新认证");
    wrapper.unmount();
  });

  it("chooses a subscription account from the segmented list and submits it", async () => {
    const native = fakeNative();
    const select = vi.spyOn(native, "select");
    const wrapper = panel(native);
    await flushPromises();
    await wrapper.get("[data-managed-mode-subscription]").trigger("click");
    expect(wrapper.get("[data-managed-mode-subscription]").attributes("aria-pressed")).toBe("true");
    expect(wrapper.get("[data-managed-select-subscription]").attributes("disabled")).toBeDefined();
    await wrapper.get('[data-managed-catalog="conn-1"]').trigger("click");
    await flushPromises();
    expect(wrapper.get('[data-managed-catalog="conn-1"]').attributes("aria-pressed")).toBe("true");
    await wrapper.get("[data-managed-select-subscription]").trigger("click");
    await flushPromises();
    expect(select).toHaveBeenCalledWith(scope.scope_id, expect.objectContaining({ target: subTarget }));
    wrapper.unmount();
  });

  it("submits the API target with the 64-hex config revision", async () => {
    const native = fakeNative();
    const select = vi.spyOn(native, "select");
    const wrapper = panel(native);
    await flushPromises();
    await wrapper.get("[data-managed-select-api]").trigger("click");
    await flushPromises();
    expect(select).toHaveBeenCalledWith(scope.scope_id, { selection_revision: "1", target: apiTarget });
    wrapper.unmount();
  });

  it("requires explicit consent and sends only selected refs", async () => {
    const native = fakeNative();
    const identify = vi.spyOn(native, "identifyAccounts");
    const wrapper = panel(native);
    await flushPromises();
    await wrapper.get("[data-managed-accounts-list]").trigger("click");
    await flushPromises();
    await wrapper.get('input[data-managed-account="conn-1"]').setValue(true);
    expect(wrapper.get("[data-managed-identify]").attributes("disabled")).toBeDefined();
    await wrapper.get("[data-managed-identify-consent]").setValue(true);
    expect(wrapper.get("[data-managed-identify]").attributes("disabled")).toBeUndefined();
    await wrapper.get("[data-managed-identify]").trigger("click");
    await flushPromises();
    expect(identify).toHaveBeenCalledWith({ scope_id: scope.scope_id, connection_refs: ["conn-1"], confirmed: true });
    wrapper.unmount();
  });

  it("previews and requires an explicit confirmation before enable", async () => {
    const native = fakeNative();
    const enable = vi.spyOn(native, "enable");
    const wrapper = panel(native);
    await flushPromises();
    await wrapper.get("[data-managed-preview]").trigger("click");
    await flushPromises();
    expect(wrapper.get("[data-managed-preview-result]").text()).toContain("provider.modelrouter-managed");
    expect(wrapper.get("[data-managed-enable]").attributes("disabled")).toBeDefined();
    await wrapper.get("[data-managed-enable-confirm]").setValue(true);
    await wrapper.get("[data-managed-enable]").trigger("click");
    await flushPromises();
    expect(enable).toHaveBeenCalledWith({ scope_id: scope.scope_id, generation: "gen-1", plan_id: "1" });
    wrapper.unmount();
  });

  it.each([
    { configured: true, bridge_ready: false, shown: true },
    { configured: false, bridge_ready: false, shown: false },
    { configured: true, bridge_ready: true, shown: false },
  ])("shows only a last refusal for enabled managed config without a live bridge ($configured, $bridge_ready)", async ({ configured, bridge_ready, shown }) => {
    const native = fakeNative();
    vi.spyOn(native, "status").mockResolvedValue({
      ...nativeStatus,
      configured,
      bridge_ready,
      accounts_available: false,
      identify_supported: false,
      unsupported: { code: "opencode_version_unsupported", message: "因宿主版本不受支持而停止；暂仅允许 OpenCode 2.4.2" },
    });
    const wrapper = panel(native);
    await flushPromises();
    const warning = wrapper.find("[data-managed-unsupported]");
    expect(warning.exists()).toBe(shown);
    if (shown) expect(warning.text()).toContain("上次设置尝试");
    expect(wrapper.get("[data-managed-accounts-list]").attributes("disabled")).toBeDefined();
    wrapper.unmount();
  });

  it("states the provisional tested host pin without claiming official smoke acceptance", async () => {
    const native = fakeNative();
    const wrapper = panel(native);
    await flushPromises();
    const pin = wrapper.get("[data-managed-host-pin]").text();
    expect(pin).toContain("OpenCode 2.4.2");
    expect(pin).toContain("缺失或其他版本会在读取能力文件前拒绝");
    expect(pin).toContain("尚未");
    wrapper.unmount();
  });

  it("wires the managed panel into Applications only through the native service prop", async () => {
    const native = fakeNative();
    let services!: ReturnType<typeof useServices>;
    const wrapper = mount(defineComponent({
      setup() {
        services = useServices(shallowRef(fixture()), ref(true), ref(false), async () => {
          throw new Error("unexpected");
        });
        return () => h(Applications, {
          snapshot: fixture(),
          connected: true,
          disabled: false,
          services,
          managedNative: native,
        });
      },
    }));
    await flushPromises();
    expect(wrapper.find("[data-managed-panel]").exists()).toBe(true);
    wrapper.unmount();
  });
});
