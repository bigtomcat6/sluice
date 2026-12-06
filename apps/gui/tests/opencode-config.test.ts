// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { afterEach, expect, it, vi } from "vitest";
import { defineComponent, h, nextTick, ref, shallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import App from "../src/App.vue";
import OpenCodeConfig from "../src/pages/OpenCodeConfig.vue";
import { useServices } from "../src/composables/useServices";
import { useOpenCodeConfig, type OpenCodeConfigController } from "../src/composables/useOpenCodeConfig";
import { useOpenCodeQuota, type OpenCodeQuotaController } from "../src/composables/useOpenCodeQuota";
import type {
  ConfigPreview,
  ConfigPreviewRequest,
  ConfigProjection,
  ConfigWriteResult,
  EditIntent,
  ModelField,
  OpenCodeTarget,
} from "../src/transport/opencode-config";
import type { QuotaAgent } from "../src/transport/opencode-quota";
import type { ConnectionState } from "../src/control/state/store";
import type { FetchLike } from "../src/control/api/client";
import { displayPath } from "../src/control/display";
import { fakeControl, fixture } from "./fake-control";
import { fakeCore, coreState } from "./fake-core";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
  vi.restoreAllMocks();
});

type Call = { command: string; args?: Record<string, unknown> };

const target = (
  path = "/fixture/global/opencode.JSONC",
  generation = "1",
  is_default = false,
  chosen = true,
  missing = false,
): OpenCodeTarget => ({
  path,
  is_default,
  chosen,
  missing,
  generation,
});

function projection(patch: Partial<ConfigProjection> = {}): ConfigProjection {
  return {
    target: target(),
    baseline_id: "1",
    exists: true,
    fields: [
      { field: { kind: "root" }, value: "openai/gpt-5", editable: true, inherited: false, scope: null, input_limit: 400000, reason: null },
      {
        field: { kind: "agent", agent_id: "coder" },
        value: "sluice/build#high",
        editable: true,
        inherited: false,
        scope: "primary",
        input_limit: 200000,
        reason: null,
      },
      {
        field: { kind: "agent", agent_id: "reviewer" },
        value: null,
        editable: false,
        inherited: true,
        scope: "subagent",
        input_limit: null,
        reason: "不支持的模型值",
      },
    ],
    opencode_models: ["openai/gpt-5"],
    router_models: ["sluice/build"],
    router_declared: ["sluice/build"],
    router_disabled: [],
    route_protocols: [],
    router_ready: true,
    warnings: ["写入只对新开的会话和新的子 Agent 调用生效"],
    undo_id: "9",
    ...patch,
  };
}

function previewFor(
  request: ConfigPreviewRequest,
  previewTarget: OpenCodeTarget = target(),
  lines = ["- 根模型：旧值不显示", "+ 根模型：openai/gpt-6"],
): ConfigPreview {
  return {
    target: previewTarget,
    baseline_id: request.baseline_id,
    draft_revision: request.draft_revision,
    plan_id: "2",
    lines,
    warnings: ["运行时选模未验证"],
  };
}

interface HarnessOptions {
  explicit?: boolean;
  target?: OpenCodeTarget;
  read?: (generation: string) => unknown | Promise<unknown>;
  preview?: (request: ConfigPreviewRequest) => unknown | Promise<unknown>;
  write?: (request: { generation: string; plan_id: string }) => unknown | Promise<unknown>;
  connected?: boolean;
  picker?: () => unknown | Promise<unknown>;
}

function directHarness(options: HarnessOptions = {}) {
  let services!: ReturnType<typeof useServices>;
  let editor!: OpenCodeConfigController;
  let quota!: OpenCodeQuotaController;
  let servicesRef!: ReturnType<typeof useServices>;
  const calls: Call[] = [];
  const selected = options.target ?? target();
  let sessionTarget = options.explicit === false ? target("/fixture/global/opencode.json", "1", true, false) : selected;
  const invoke = async (command: string, args?: Record<string, unknown>): Promise<unknown> => {
    calls.push({ command, args });
    if (command === "opencode_check") {
      return { state: "absent", reason: "没有接入", details: [], shadow: false, target: sessionTarget };
    }
    if (command === "opencode_target") {
      if (args?.action === "remembered") return selected;
      if (options.picker) return options.picker();
      return sessionTarget = { ...selected, chosen: true, generation: "2" };
    }
    if (command === "opencode_config_read") {
      const generation = String(args?.generation);
      return options.read ? options.read(generation) : projection({ target: { ...selected, generation } });
    }
    if (command === "opencode_config_preview") {
      const request = args?.request as ConfigPreviewRequest;
      return options.preview ? options.preview(request) : previewFor(request, selected);
    }
    if (command === "opencode_config_write") {
      const request = args?.request as { generation: string; plan_id: string };
      return options.write
        ? options.write(request)
        : ({ projection: projection({ target: selected, baseline_id: "2" }), status: "saved" } satisfies ConfigWriteResult);
    }
    if (command === "opencode_quota_read") {
      return { target: { path: selected.path, chosen: true, missing: false, generation: selected.generation }, agents: [] };
    }
    throw new Error(`unexpected command ${command}`);
  };
  const wrapper = mount(defineComponent({
    setup() {
      services = useServices(shallowRef(fixture()), ref(options.connected ?? false), ref(true), invoke);
      servicesRef = services;
      editor = useOpenCodeConfig(services, invoke);
      const connection = shallowRef<ConnectionState>({
        phase: "connecting",
        snapshot: null,
        serverEpoch: null,
        sequence: null,
        generation: 0,
        lastSnapshotAt: null,
        stale: false,
        error: null,
        startHint: null,
      });
      quota = useOpenCodeQuota({
        connection,
        targetKey: shallowRef(null),
        targetPath: shallowRef(null),
        call: invoke,
      });
      if (options.explicit) {
        services.target.value = selected;
      }
      return () => h(OpenCodeConfig, { editor, services, quota });
    },
  }));
  mounted.push(wrapper);
  return { wrapper, services: servicesRef, editor, quota, calls, selected };
}

function appHarness(options: { target?: OpenCodeTarget; projection?: ConfigProjection; picker?: () => unknown | Promise<unknown> } = {}) {
  const core = fakeCore(coreState({ kind: "exited" }));
  const control = fakeControl(fixture());
  const settingsCalls: Call[] = [];
  const selected = options.target ?? target();
  const original = core.ipc.invoke;
  core.ipc.invoke = async (command, args) => {
    if (command === "opencode_target") {
      core.calls.push({ command, args });
      if (args?.action === "remembered") return null;
      return options.picker ? options.picker() : selected;
    }
    return original(command, args);
  };
  const settingsInvoke = async (command: string, args?: Record<string, unknown>): Promise<unknown> => {
    settingsCalls.push({ command, args });
    if (command === "settings_get") return { router_path: "/fake/router", config_path: null, state_dir: null, auto_start_core: false };
    if (command === "autostart_status") return false;
    if (command === "settings_inspect") {
      return {
        router_source: "custom",
        effective_router_path: "/fake/router",
        router_available: true,
        config_path: "/fake/config",
        state_dir: "/fake/state",
        control_addr: null,
        config_error: null,
        token: "ok",
      };
    }
    if (command === "opencode_config_read") {
      return options.projection ?? projection({ target: selected });
    }
    if (command === "opencode_config_preview") {
      return previewFor(args?.request as ConfigPreviewRequest, selected);
    }
    if (command === "opencode_config_write") {
      return { projection: projection({ target: selected, baseline_id: "2" }), status: "saved" } satisfies ConfigWriteResult;
    }
    if (command === "opencode_quota_read") {
      return { target: { path: selected.path, chosen: true, missing: false, generation: selected.generation }, agents: [] };
    }
    return undefined;
  };
  const wrapper = mount(App, {
    attachTo: document.body,
    props: {
      transport: control.transport,
      coreIpc: core.ipc,
      settingsInvoke,
      trayIpc: { update: async () => {}, listen: async () => () => {} },
    },
  });
  mounted.push(wrapper);
  return { wrapper, core, control, settingsCalls, selected };
}

it("independent_navigation_and_offline_form only reads after an explicit file choice", async () => {
  const x = appHarness();
  await flushPromises();
  await x.wrapper.get('[data-page="OpenCode 配置"]').trigger("click");
  await flushPromises();
  expect(x.wrapper.get("h1").text()).toContain("OpenCode 配置");
  expect(x.wrapper.find("[data-opencode-choice-required]").exists()).toBe(true);
  expect(x.settingsCalls.some(call => call.command === "opencode_config_read")).toBe(false);

  await x.wrapper.get("[data-opencode-target-choose]").trigger("click");
  await flushPromises();
  expect(x.core.calls.filter(call => call.command === "opencode_target" && call.args?.action === "open")).toHaveLength(1);
  expect(x.settingsCalls.filter(call => call.command === "opencode_config_read")).toEqual([
    { command: "opencode_config_read", args: { generation: "1" } },
  ]);
  expect(x.wrapper.text()).toContain("openai/gpt-5");
  expect(x.wrapper.find('[data-opencode-field="root"]').exists()).toBe(true);
  expect(x.wrapper.find("[data-opencode-choice-required]").exists()).toBe(false);
  expect(x.control.calls.filter(call => call.url.endsWith("/events"))).toHaveLength(1);

  await x.wrapper.get('[data-page="应用连接"]').trigger("click");
  await flushPromises();
  expect(x.wrapper.find("[data-app-prepare]").exists()).toBe(true);
  expect(x.wrapper.find('[aria-label="确认写入 OpenCode 配置文件"]').exists()).toBe(false);
});

it("does not treat the startup default check as explicit file-choice consent", async () => {
  const x = directHarness({
    explicit: false,
    target: target("/fixture/global/opencode.JSONC", "1", true, false),
    read: generation => projection({ target: target("/fixture/global/opencode.JSONC", generation, true) }),
  });
  await flushPromises();
  expect(x.services.editorTarget.value).toEqual(target("/fixture/global/opencode.JSONC", "1", true, false));
  expect(x.services.targetChosen.value).toBe(false);
  expect(x.calls.some(call => call.command === "opencode_config_read")).toBe(false);
  expect(x.wrapper.find("[data-opencode-choice-required]").exists()).toBe(true);
  expect(x.editor.projection.value).toBeNull();

  await x.wrapper.get("[data-opencode-target-choose]").trigger("click");
  await flushPromises();
  expect(x.services.targetChosen.value).toBe(true);
  expect(x.editor.projection.value).not.toBeNull();
});

it("restores the editor file without using it as the Applications or Services target", async () => {
  const x = directHarness({ explicit: false, read: () => projection() });
  await flushPromises();
  expect(x.services.targetChosen.value).toBe(true);
  expect(x.calls.filter(call => call.command === "opencode_target")).toEqual([
    { command: "opencode_target", args: { action: "remembered" } },
  ]);
  expect(x.services.editorTarget.value?.path).toBe(x.selected.path);
  expect(x.services.target.value).toEqual(target("/fixture/global/opencode.json", "1", true, false));
  await x.services.prepare();
  expect(x.services.message.value).toContain("请先选择");
  expect(x.calls.some(call => call.command === "opencode_preview")).toBe(false);
  expect(x.calls.filter(call => call.command === "opencode_config_read")).toHaveLength(1);
  expect(x.editor.projection.value?.fields[0].value).toBe("openai/gpt-5");
  expect(x.wrapper.text()).toContain("更换文件…");
});

it("shows a remembered file that disappeared as missing without reading the default", async () => {
  const missing = target("/fixture/global/opencode.JSONC", "1", false, true, true);
  const x = directHarness({ explicit: false, target: missing, read: () => projection() });
  await flushPromises();
  expect(x.services.targetChosen.value).toBe(true);
  expect(x.wrapper.get("[data-opencode-missing]").text()).toContain("文件不在了");
  expect(x.wrapper.text()).toContain("更换文件…");
  expect(x.editor.projection.value).toBeNull();
  expect(x.calls.some(call => call.command === "opencode_config_read")).toBe(false);
});

it("lists small_model and every subagent as editable with inheritance and input limits", async () => {
  const x = directHarness({
    explicit: true,
    read: () => projection({
      fields: [
        { field: { kind: "root" }, value: "openai/gpt-5", editable: true, inherited: false, scope: null, input_limit: 400000, reason: null },
        { field: { kind: "small_model" }, value: "openai/gpt-5-mini", editable: true, inherited: false, scope: null, input_limit: 272000, reason: null },
        { field: { kind: "agent", agent_id: "reviewer" }, value: "local-router/explore#high", editable: true, inherited: false, scope: "subagent", input_limit: 200000, reason: null },
        { field: { kind: "agent", agent_id: "thinker" }, value: null, editable: true, inherited: true, scope: "subagent", input_limit: null, reason: null },
      ],
      router_models: ["local-router/explore#high"],
      router_declared: ["local-router/explore#high"],
    }),
  });
  await flushPromises();
  const small = x.wrapper.get('[data-opencode-field="small_model"]');
  expect(small.text()).toContain("根级小模型");
  expect(small.text()).toContain("输入上限：272k");
  expect((small.get("[data-opencode-openai-input]").element as HTMLInputElement).value).toBe("openai/gpt-5-mini");

  const reviewer = x.wrapper.get('[data-opencode-field="agent:reviewer"]');
  expect(reviewer.text()).toContain("子 Agent：reviewer");
  expect(reviewer.text()).toContain("输入上限：200k");
  expect(reviewer.find("[data-opencode-undeclared-route]").exists()).toBe(false);
  expect(reviewer.find("[data-opencode-delete-override]").exists()).toBe(true);

  const thinker = x.wrapper.get('[data-opencode-field="agent:thinker"]');
  expect(thinker.text()).toContain("继承根级");
  expect(thinker.find("[data-opencode-openai-input]").exists()).toBe(true);
  expect(thinker.get("[data-opencode-delete-override]").attributes("disabled")).toBeDefined();
});

it("guards every target selection entry before the picker and cancel keeps the draft", async () => {
  const x = appHarness();
  await flushPromises();
  await x.wrapper.get('[data-page="OpenCode 配置"]').trigger("click");
  await flushPromises();
  await x.wrapper.get("[data-opencode-target-choose]").trigger("click");
  await flushPromises();
  await x.wrapper.get('[data-opencode-field="root"] [data-opencode-openai-input]').setValue("gpt-6");
  await flushPromises();

  async function expectGuard(selector: string) {
    const before = x.core.calls.filter(call => call.command === "opencode_target").length;
    await x.wrapper.get(selector).trigger("click");
    await flushPromises();
    expect(x.wrapper.find('[role="dialog"][aria-label="放弃未保存修改"]').exists()).toBe(true);
    expect(x.core.calls.filter(call => call.command === "opencode_target")).toHaveLength(before);
    await x.wrapper.get("[data-target-discard-cancel]").trigger("click");
    await flushPromises();
    expect(x.wrapper.find('[aria-label="放弃未保存修改"]').exists()).toBe(false);
  }

  await expectGuard("[data-opencode-target-choose]");
  await expectGuard("[data-opencode-target-new]");
  await expectGuard("[data-opencode-target-default]");

  await x.wrapper.get('[data-page="应用连接"]').trigger("click");
  await flushPromises();
  await expectGuard("[data-opencode-target-choose]");
  await expectGuard("[data-opencode-target-new]");
  await expectGuard("[data-opencode-target-default]");

  await x.wrapper.get("[data-services-entry]").trigger("click");
  await flushPromises();
  await expectGuard("[data-services-opencode-target-choose]");
  await expectGuard("[data-services-opencode-target-new]");
  await expectGuard("[data-services-opencode-target-default]");

  await x.wrapper.get('[data-page="OpenCode 配置"]').trigger("click");
  await flushPromises();
  expect((x.wrapper.get("[data-opencode-field=root] [data-opencode-openai-input]").element as HTMLInputElement).value).toBe("openai/gpt-6");
  expect(x.wrapper.find('[aria-label="放弃未保存修改"]').exists()).toBe(false);
});

it("confirms discard before the picker but a cancelled chooser keeps the draft and preview", async () => {
  const targetB = target("/fixture/project/new.JSONC", "2");
  let resolveChoice!: (value: unknown) => void;
  const x = directHarness({
    explicit: true,
    target: target("/fixture/project/custom.JSONC", "1"),
    picker: () => new Promise(resolve => { resolveChoice = resolve; }),
    read: generation => generation === "2"
      ? projection({ target: targetB, baseline_id: "2" })
      : projection({ target: target("/fixture/project/custom.JSONC", "1") }),
  });
  await flushPromises();
  let resolveGuard!: (value: boolean) => void;
  const guard = vi.fn(() => new Promise<boolean>(resolve => { resolveGuard = resolve; }));
  x.services.setTargetGuard(guard);
  const field = { kind: "root" as const };
  x.editor.stage(field, "openai/gpt-6");
  await x.editor.prepare();
  await flushPromises();
  expect(x.editor.preview.value).not.toBeNull();

  const cancelled = x.services.chooseTarget();
  await flushPromises();
  expect(guard).toHaveBeenCalledTimes(1);
  expect(x.calls.filter(call => call.command === "opencode_target")).toHaveLength(0);
  resolveGuard(true);
  await flushPromises();
  expect(x.calls.filter(call => call.command === "opencode_target")).toHaveLength(1);
  resolveChoice(null);
  await cancelled;
  await flushPromises();
  expect(x.editor.preview.value).not.toBeNull();
  expect(x.editor.edits.value).toEqual([{ field, value: "openai/gpt-6" }]);
  expect(x.services.target.value?.path).toBe("/fixture/project/custom.JSONC");

  const changed = x.services.chooseTarget();
  await flushPromises();
  resolveGuard(true);
  await flushPromises();
  resolveChoice(targetB);
  await changed;
  await flushPromises();
  expect(x.editor.projection.value?.target).toEqual(targetB);
  expect(x.editor.edits.value).toEqual([]);
  expect(x.editor.preview.value).toBeNull();
});

it("writes only the latest preview plan after explicit confirmation", async () => {
  const x = directHarness({ explicit: true });
  await flushPromises();
  const writes = () => x.calls.filter(call => call.command === "opencode_config_write");
  x.editor.stage({ kind: "root" }, "openai/gpt-6");
  await x.editor.commit();
  expect(writes()).toHaveLength(0);

  await x.editor.prepare();
  expect(x.editor.preview.value?.plan_id).toBe("2");
  x.editor.stage({ kind: "agent", agent_id: "coder" }, "openai/gpt-6-mini");
  await nextTick();
  expect(x.editor.preview.value).toBeNull();
  await x.editor.commit();
  expect(writes()).toHaveLength(0);

  await x.editor.prepare();
  expect(x.editor.preview.value).not.toBeNull();
  await x.editor.commit();
  expect(writes()).toEqual([{
    command: "opencode_config_write",
    args: { request: { generation: "1", plan_id: "2" } },
  }]);
  expect(x.editor.projection.value?.baseline_id).toBe("2");
  expect(x.editor.edits.value).toEqual([]);
  expect(x.editor.preview.value).toBeNull();
  expect(x.editor.saved.value).toBe(true);
});

it("blocks target selection and the legacy writer while a native write is pending", async () => {
  let resolveWrite!: (value: unknown) => void;
  const x = directHarness({
    explicit: true,
    write: () => new Promise(resolve => { resolveWrite = resolve; }),
  });
  await flushPromises();
  x.editor.stage({ kind: "root" }, "openai/gpt-6");
  await x.editor.prepare();
  const committing = x.editor.commit();
  await flushPromises();
  const guard = vi.fn(async () => true);
  x.services.setTargetGuard(guard);
  await x.services.chooseTarget();
  expect(guard).not.toHaveBeenCalled();
  expect(x.calls.some(call => call.command === "opencode_target")).toBe(false);
  x.services.preview.value = { id: 7, path: "/fixture/global/opencode.JSONC", lines: ["+ sluice"] };
  await x.services.commit();
  expect(x.calls.some(call => call.command === "opencode_write")).toBe(false);
  resolveWrite({ projection: projection({ baseline_id: "2" }), status: "saved" });
  await committing;
  await flushPromises();
  expect(x.editor.projection.value?.baseline_id).toBe("2");
});

it("keeps the draft and does not retry a failed write", async () => {
  let attempts = 0;
  const x = directHarness({
    explicit: true,
    write: async () => { attempts++; throw "opencode_conflict"; },
  });
  await flushPromises();
  const field = { kind: "agent" as const, agent_id: "coder" };
  x.editor.stage(field, "openai/gpt-6");
  await x.editor.prepare();
  expect(x.editor.preview.value).not.toBeNull();
  await x.editor.commit();
  expect(attempts).toBe(1);
  expect(x.editor.edits.value).toEqual([{ field, value: "openai/gpt-6" }]);
  expect(x.editor.preview.value).toBeNull();
  expect(x.editor.message.value).toContain("草稿已保留");
  expect(x.calls.filter(call => call.command === "opencode_config_preview")).toHaveLength(1);
});

it("shows an unknown null primary as read-only rather than a missing editable value", async () => {
  const x = directHarness({
    explicit: true,
    target: target("/fixture/global/opencode.JSONC", "1"),
    read: () => projection({
      fields: [
        { field: { kind: "root" }, value: null, editable: true, inherited: false, scope: null, input_limit: null, reason: null },
        { field: { kind: "agent", agent_id: "reviewer" }, value: null, editable: false, inherited: false, scope: null, input_limit: null, reason: "不支持的模型对象" },
      ],
      opencode_models: [],
    }),
  });
  await flushPromises();
  const root = x.wrapper.get('[data-opencode-field="root"]');
  expect(root.text()).toContain("未设置");
  const unknown = x.wrapper.get('[data-opencode-field="agent:reviewer"]');
  expect(unknown.text()).toContain("原值未知（只读）");
  expect(unknown.text()).toContain("不支持的模型对象");
  expect(unknown.find("[data-opencode-openai-input]").exists()).toBe(false);
  expect(unknown.find("[data-opencode-router-select]").exists()).toBe(false);
  expect(unknown.find("[data-opencode-delete-override]").exists()).toBe(false);
  expect(x.editor.edits.value).toEqual([]);
});

it("deletes only an explicit primary agent override and submits its null value", async () => {
  const x = directHarness({ explicit: true });
  await flushPromises();
  await x.wrapper.get('[data-opencode-field="agent:coder"] [data-opencode-delete-override]').trigger("click");
  await x.editor.prepare();
  const call = x.calls.filter(item => item.command === "opencode_config_preview").at(-1);
  const intent = (call?.args?.request as ConfigPreviewRequest).intent as Extract<EditIntent, { kind: "edit" }>;
  expect(intent.edits).toEqual([{ field: { kind: "agent", agent_id: "coder" }, value: null }]);
});

it("preserves untouched model variants and sends only explicitly changed fields", async () => {
  const x = directHarness({
    explicit: true,
    target: target("/fixture/global/opencode.JSONC", "1"),
    read: () => projection({
      fields: [
        { field: { kind: "root" }, value: "local-router/build#high", editable: true, inherited: false, scope: null, input_limit: null, reason: null },
        { field: { kind: "agent", agent_id: "coder" }, value: "openai/gpt-5#reasoning", editable: true, inherited: false, scope: null, input_limit: null, reason: null },
      ],
    }),
  });
  await flushPromises();
  await x.wrapper.get('[data-opencode-field="root"] [data-opencode-router-select]').trigger("focus");
  await x.wrapper.get('[data-opencode-field="agent:coder"] [data-opencode-openai-input]').trigger("focus");
  expect(x.editor.edits.value).toEqual([]);
  x.editor.setActive(false);
  x.editor.setActive(true);
  expect(x.editor.projection.value?.fields[0].value).toBe("local-router/build#high");
  expect(x.editor.projection.value?.fields[1].value).toBe("openai/gpt-5#reasoning");

  await x.wrapper.get('[data-opencode-field="root"] [data-opencode-openai-input]').setValue("gpt-5#high");
  await x.editor.prepare();
  const call = x.calls.filter(item => item.command === "opencode_config_preview").at(-1);
  const intent = (call?.args?.request as ConfigPreviewRequest).intent as Extract<EditIntent, { kind: "edit" }>;
  expect(intent.edits).toEqual([{ field: { kind: "root" }, value: "openai/gpt-5#high" }]);
  expect(x.wrapper.text()).toContain("根级");
});

it("drops late read and preview responses after a page switch or target change", async () => {
  const targetA = target("/fixture/project/a.JSONC", "1");
  const targetB = target("/fixture/project/b.JSONC", "2");
  let resolveRead!: (value: unknown) => void;
  let resolvePreview!: (value: unknown) => void;
  let previewRequest!: ConfigPreviewRequest;
  let reads = 0;
  const x = directHarness({
    explicit: true,
    target: targetA,
    read: () => {
      reads++;
      return reads === 1
        ? new Promise(resolve => { resolveRead = resolve; })
        : projection({ target: targetB, baseline_id: "2" });
    },
    preview: request => { previewRequest = request; return new Promise(resolve => { resolvePreview = resolve; }); },
  });
  await flushPromises();
  x.services.target.value = targetB;
  await nextTick();
  resolveRead(projection({ target: targetA, baseline_id: "1" }));
  await flushPromises();
  expect(x.editor.projection.value?.target).toEqual(targetB);
  expect(reads).toBe(2);

  x.editor.stage({ kind: "root" }, "openai/gpt-6");
  const preparing = x.editor.prepare();
  await flushPromises();
  x.editor.setActive(false);
  resolvePreview(previewFor(previewRequest, targetB));
  await preparing;
  await flushPromises();
  expect(x.editor.preview.value).toBeNull();
  expect(x.editor.edits.value).toEqual([{ field: { kind: "root" }, value: "openai/gpt-6" }]);
  x.editor.setActive(true);
  expect(x.editor.edits.value).toEqual([{ field: { kind: "root" }, value: "openai/gpt-6" }]);
});

it("ignores a preview response after the form revision changes", async () => {
  let resolvePreview!: (value: unknown) => void;
  let request!: ConfigPreviewRequest;
  const x = directHarness({
    explicit: true,
    preview: value => { request = value; return new Promise(resolve => { resolvePreview = resolve; }); },
  });
  await flushPromises();
  x.editor.stage({ kind: "root" }, "openai/gpt-6");
  const preparing = x.editor.prepare();
  await flushPromises();
  x.editor.stage({ kind: "agent", agent_id: "coder" }, "openai/gpt-6-mini");
  await nextTick();
  resolvePreview(previewFor(request));
  await preparing;
  await flushPromises();
  expect(x.editor.preview.value).toBeNull();
  expect(x.editor.edits.value).toHaveLength(2);
});

it("disables only the Router provider id that the file policy disables", async () => {
  const x = directHarness({
    explicit: true,
    connected: true,
    read: () => projection({
      fields: [
        { field: { kind: "root" }, value: "local-router/legacy", editable: true, inherited: false, scope: null, input_limit: null, reason: null },
        { field: { kind: "agent", agent_id: "coder" }, value: "sluice/build", editable: true, inherited: false, scope: null, input_limit: null, reason: null },
      ],
      router_models: ["sluice/build"],
      router_declared: ["local-router/legacy", "sluice/build"],
      router_disabled: ["local-router"],
    }),
  });
  await flushPromises();
  const root = x.wrapper.get('[data-opencode-field="root"]');
  expect(root.find("[data-opencode-route-disabled]").text()).toContain("禁用");
  const current = root.findAll("[data-opencode-router-select] option")
    .find(option => option.attributes("value") === "local-router/legacy");
  expect(current?.attributes("disabled")).toBeDefined();
  const canonical = x.wrapper.get('[data-opencode-field="agent:coder"]');
  expect(canonical.find("[data-opencode-route-disabled]").exists()).toBe(false);
  expect((canonical.get("[data-opencode-router-select]").element as HTMLSelectElement).value)
    .toBe("sluice/build");

  x.editor.stage({ kind: "root" }, "local-router/other");
  await x.editor.prepare();
  expect(x.editor.message.value).toContain("enabled/disabled");
  expect(x.calls.some(call => call.command === "opencode_config_preview")).toBe(false);
});

it("auto-declares an undeclared Router choice on preview and refreshes the declaration after save", async () => {
  let saved = false;
  const x = directHarness({
    explicit: true,
    connected: true,
    read: () => projection({
      router_models: saved ? ["sluice/build"] : [],
      router_declared: saved ? ["sluice/build"] : [],
      router_disabled: [],
    }),
    write: () => {
      saved = true;
      return {
        projection: projection({
          router_models: ["sluice/build"],
          router_declared: ["sluice/build"],
          router_disabled: [],
          baseline_id: "2",
        }),
        status: "saved",
      } satisfies ConfigWriteResult;
    },
  });
  await flushPromises();
  x.editor.stage({ kind: "root" }, "sluice/new");
  await nextTick();
  expect(x.wrapper.find("[data-opencode-route-will-sync]").exists()).toBe(true);
  await x.editor.prepare();
  const call = x.calls.filter(item => item.command === "opencode_config_preview").at(-1);
  expect((call?.args?.request as ConfigPreviewRequest).intent).toEqual({
    kind: "edit",
    edits: [{ field: { kind: "root" }, value: "sluice/new" }],
    sync_router: false,
  });
  await x.editor.commit();
  expect(x.editor.projection.value?.router_declared).toEqual(["sluice/build"]);
  const router = x.wrapper.get('[data-opencode-field="root"] [data-opencode-router-select]');
  expect(router.findAll("option").map(option => option.attributes("value"))).toContain("sluice/build");
});

it.each(["sluice/build", "model-router/build", "local-router/build"])("requires Core to declare an unknown %s reference", async value => {
  const x = directHarness({
    explicit: true,
    connected: false,
    read: () => projection({ router_models: [], router_declared: [] }),
  });
  await flushPromises();
  x.editor.stage({ kind: "root" }, value);
  await x.editor.prepare();
  expect(x.editor.message.value).toContain("需要已验证的 Core 连接");
  expect(x.calls.some(call => call.command === "opencode_config_preview")).toBe(false);
});

it("previews an already declared Router choice offline", async () => {
  const x = directHarness({
    explicit: true,
    connected: false,
    read: () => projection({
      fields: [{ field: { kind: "root" }, value: "openai/gpt-5", editable: true, inherited: false, scope: null, input_limit: null, reason: null }],
      router_models: ["local-router/build"],
      router_declared: ["local-router/build"],
    }),
  });
  await flushPromises();
  x.editor.stage({ kind: "root" }, "local-router/build");
  await x.editor.prepare();
  const call = x.calls.filter(item => item.command === "opencode_config_preview").at(-1);
  expect((call?.args?.request as ConfigPreviewRequest).intent).toEqual({
    kind: "edit",
    edits: [{ field: { kind: "root" }, value: "local-router/build" }],
    sync_router: false,
  });
});

it("offers declared and Core router routes without hiding other provider models", async () => {
  const fields: ConfigProjection["fields"] = [
    { field: { kind: "root" }, value: "local-router/build#high", editable: true, inherited: false, scope: null, input_limit: null, reason: null },
    { field: { kind: "agent", agent_id: "coder" }, value: "commandcode/think", editable: true, inherited: false, scope: null, input_limit: null, reason: null },
    { field: { kind: "agent", agent_id: "reviewer" }, value: "sluice/build", editable: true, inherited: false, scope: "subagent", input_limit: null, reason: null },
  ];
  const x = directHarness({
    explicit: true,
    connected: true,
    read: () => projection({
      fields,
      opencode_models: ["openai/gpt-6.2-sol#xhigh"],
      router_models: ["sluice/build", "local-router/legacy", "local-router/build"],
      router_declared: ["sluice/build", "local-router/legacy", "local-router/build"],
      router_disabled: [],
    }),
  });
  await flushPromises();
  const root = x.wrapper.get('[data-opencode-field="root"] [data-opencode-router-select]');
  const rootValues = root.findAll("option").map(option => option.attributes("value"));
  expect(rootValues).toContain("sluice/build");
  expect(rootValues).toContain("local-router/legacy");
  expect(rootValues).toContain("local-router/build#high");
  expect((root.element as HTMLSelectElement).value).toBe("local-router/build#high");
  expect(x.wrapper.find('[data-opencode-field="root"] [data-opencode-undeclared-route]').exists()).toBe(false);

  // A declared legacy route stays selectable for another row too.
  const declared = x.wrapper.get('[data-opencode-field="agent:reviewer"] [data-opencode-router-select]');
  expect(declared.findAll("option").map(option => option.attributes("value"))).toContain("local-router/legacy");
  expect((declared.element as HTMLSelectElement).value).toBe("sluice/build");

  // Non-router providers are OpenCode models, not Router routes.
  const coder = x.wrapper.get('[data-opencode-field="agent:coder"]');
  expect((coder.get("[data-opencode-openai-input]").element as HTMLInputElement).value).toBe("commandcode/think");
  expect(coder.findAll("[data-opencode-router-select] option").map(option => option.attributes("value")))
    .not.toContain("commandcode/think");
  const datalist = x.wrapper.get("#opencode-model-options");
  expect(datalist.findAll("option").map(option => option.attributes("value"))).toContain("openai/gpt-6.2-sol#xhigh");
});

it("reads a model-router reference as a Router route, never as an OpenCode model", async () => {
  const x = directHarness({
    explicit: true,
    connected: true,
    read: () => projection({
      fields: [{ field: { kind: "root" }, value: "model-router/build#high", editable: true, inherited: false, scope: null, input_limit: null, reason: null }],
      opencode_models: ["openai/gpt-5"],
      router_models: ["sluice/build"],
      router_declared: ["model-router/build"],
      router_disabled: ["model-router"],
    }),
  });
  await flushPromises();
  const root = x.wrapper.get('[data-opencode-field="root"]');
  expect((root.get("[data-opencode-openai-input]").element as HTMLInputElement).value).toBe("");
  const select = root.get("[data-opencode-router-select]");
  expect((select.element as HTMLSelectElement).value).toBe("model-router/build#high");
  expect(select.findAll("option").map(option => option.attributes("value"))).toContain("model-router/build#high");
  expect(root.find("[data-opencode-route-disabled]").text()).toContain("禁用");
  expect(x.wrapper.get("#opencode-model-options").findAll("option").map(option => option.attributes("value")))
    .not.toContain("model-router/build#high");

  // The policy-disabled pre-rename provider cannot become a new writer value.
  x.editor.stage({ kind: "root" }, "model-router/other");
  await x.editor.prepare();
  expect(x.editor.message.value).toContain("enabled/disabled");
  expect(x.calls.some(call => call.command === "opencode_config_preview")).toBe(false);

  // The ordinary writer still emits only the canonical provider.
  x.editor.stage({ kind: "root" }, "sluice/build");
  await nextTick();
  expect(x.editor.pendingChanges()).toEqual([{ field: { kind: "root" }, value: "sluice/build" }]);
});

it("offers only declared routes offline and never invents a declaration", async () => {
  const x = directHarness({
    explicit: true,
    connected: false,
    read: () => projection({
      fields: [{ field: { kind: "root" }, value: "openai/gpt-5", editable: true, inherited: false, scope: null, input_limit: null, reason: null }],
      router_models: ["sluice/build"],
      router_declared: ["sluice/build"],
      router_disabled: [],
    }),
  });
  await flushPromises();
  const root = x.wrapper.get('[data-opencode-field="root"] [data-opencode-router-select]');
  expect(root.findAll("option").map(option => option.attributes("value"))).toEqual(["", "sluice/build"]);
  expect(x.wrapper.find("[data-opencode-offline-note]").exists()).toBe(true);
});

it("marks a current undeclared router reference until Core can declare it", async () => {
  const x = directHarness({
    explicit: true,
    connected: true,
    read: () => projection({
      fields: [{ field: { kind: "root" }, value: "local-router/legacy", editable: true, inherited: false, scope: null, input_limit: null, reason: null }],
      router_models: ["sluice/build"],
      router_declared: ["sluice/build"],
      router_disabled: [],
    }),
  });
  await flushPromises();
  const root = x.wrapper.get('[data-opencode-field="root"]');
  expect(root.get("[data-opencode-undeclared-route]").text()).toContain("在文件里声明");
  const values = root.findAll("[data-opencode-router-select] option").map(option => option.attributes("value"));
  expect(values).toContain("sluice/build");
  expect(values).toContain("local-router/legacy");
  expect((root.get("[data-opencode-router-select]").element as HTMLSelectElement).value).toBe("local-router/legacy");
});

it("marks a newly chosen undeclared route as auto-declared on save", async () => {
  const x = directHarness({
    explicit: true,
    connected: true,
    read: () => projection({
      fields: [{ field: { kind: "root" }, value: "openai/gpt-5", editable: true, inherited: false, scope: null, input_limit: null, reason: null }],
      router_models: ["sluice/build", "sluice/new"],
      router_declared: ["sluice/build"],
    }),
  });
  await flushPromises();
  await x.wrapper.get('[data-opencode-field="root"] [data-opencode-router-select]').setValue("sluice/new");
  await nextTick();
  expect(x.wrapper.find('[data-opencode-field="root"] [data-opencode-route-will-sync]').exists()).toBe(true);
  expect(x.wrapper.find('[data-opencode-field="root"] [data-opencode-undeclared-route]').exists()).toBe(false);
});

it("lists the remembered file with a change-file action and one session note", async () => {
  const x = directHarness({ explicit: true, connected: true });
  await flushPromises();
  const page = x.wrapper.text();
  expect(page).toContain("更换文件…");
  expect(page).toContain("写入只对新开的会话和新的子 Agent 调用生效");
  expect(page).toContain("输入上限");
  expect(x.wrapper.find("[data-opencode-target-choose]").exists()).toBe(true);
  expect(x.wrapper.find("[data-opencode-sync-router]").exists()).toBe(false);
  for (const removed of ["文件加载", "运行时选模", "OpenAI 认证", "文件保存"]) {
    expect(page).not.toContain(removed);
  }
});

it("reports an editor preview conflict without suggesting a manual paste bypass", async () => {
  const x = directHarness({
    explicit: true,
    connected: true,
    preview: async () => { throw "opencode_conflict"; },
  });
  await flushPromises();
  x.editor.stage({ kind: "root" }, "openai/gpt-6");
  await x.editor.prepare();
  expect(x.editor.preview.value).toBeNull();
  expect(x.editor.message.value).toContain("冲突");
  expect(x.editor.message.value).not.toContain("粘贴");
});

it("reuses the shared modal focus trap, Escape cancel and Enter confirmation with a safely escaped path", async () => {
  const path = "/fixture/opencode\u200b.JSONC";
  const x = appHarness({ target: target(path, "1"), projection: projection({ target: target(path, "1") }) });
  await flushPromises();
  await x.wrapper.get('[data-page="OpenCode 配置"]').trigger("click");
  await flushPromises();
  await x.wrapper.get("[data-opencode-target-choose]").trigger("click");
  await flushPromises();
  await x.wrapper.get('[data-opencode-field="root"] [data-opencode-openai-input]').setValue("gpt-6");
  await flushPromises();

  await x.wrapper.get("[data-opencode-preview]").trigger("click");
  await flushPromises();
  const modal = x.wrapper.get('[role="dialog"][aria-label="确认写入 OpenCode 配置文件"]');
  expect(modal.get("code").text()).toBe(displayPath(path));
  await modal.trigger("keydown", { key: "Tab" });
  expect(document.activeElement).toBe(modal.findAll("button")[0].element);
  await modal.trigger("keydown", { key: "Tab", shiftKey: true });
  expect(document.activeElement).toBe(modal.findAll("button").at(-1)!.element);
  await modal.trigger("keydown", { key: "Escape" });
  await flushPromises();
  expect(x.wrapper.find('[aria-label="确认写入 OpenCode 配置文件"]').exists()).toBe(false);
  expect(x.core.calls.some(call => call.command === "opencode_config_write")).toBe(false);
  expect((x.wrapper.get('[data-opencode-field="root"] [data-opencode-openai-input]').element as HTMLInputElement).value).toBe("openai/gpt-6");

  await x.wrapper.get("[data-opencode-preview]").trigger("click");
  await flushPromises();
  const confirm = x.wrapper.get('[role="dialog"][aria-label="确认写入 OpenCode 配置文件"]');
  await confirm.trigger("keydown", { key: "Enter" });
  await flushPromises();
  expect(x.wrapper.find('[aria-label="确认写入 OpenCode 配置文件"]').exists()).toBe(false);
  expect(x.wrapper.text()).toContain("已保存到所选文件");
});



it("keeps the native file editor usable without a connected Core", async () => {
  const core = fakeCore(coreState({ kind: "exited" }));
  const settingsCalls: Call[] = [];
  const selected = target();
  const original = core.ipc.invoke;
  core.ipc.invoke = async (command, args) => {
    if (command === "opencode_target" && args?.action === "remembered") return null;
    if (command === "opencode_target") {
      core.calls.push({ command, args });
      return selected;
    }
    return original(command, args);
  };
  const settingsInvoke = async (command: string, args?: Record<string, unknown>): Promise<unknown> => {
    settingsCalls.push({ command, args });
    if (command === "settings_get") return { router_path: "/fake/router", config_path: null, state_dir: null, auto_start_core: false };
    if (command === "autostart_status") return false;
    if (command === "settings_inspect") return { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" };
    if (command === "opencode_config_read") return projection({ target: selected });
    return undefined;
  };
  const transport = {
    fetch: (async () => { throw new Error("offline"); }) as FetchLike,
    lastError: shallowRef<string | null>("connect_failed"),
  };
  const wrapper = mount(App, {
    props: {
      transport,
      coreIpc: core.ipc,
      settingsInvoke,
      trayIpc: { update: async () => {}, listen: async () => () => {} },
    },
  });
  mounted.push(wrapper);
  await flushPromises();
  await wrapper.get('[data-page="OpenCode 配置"]').trigger("click");
  await flushPromises();
  expect(wrapper.find("[data-opencode-choice-required]").exists()).toBe(true);
  await wrapper.get("[data-opencode-target-choose]").trigger("click");
  await flushPromises();
  expect(wrapper.find('[data-opencode-field="root"]').exists()).toBe(true);
  expect(settingsCalls.some(call => call.command === "opencode_config_read")).toBe(true);
  expect(wrapper.text()).not.toContain("启动 Core 后才能编辑");
});

it("previews undo separately from model edits and never sends an edit intent", async () => {
  const x = directHarness({ explicit: true });
  await flushPromises();
  x.editor.stage({ kind: "root" }, "openai/gpt-6");
  const before = x.calls.filter(call => call.command === "opencode_config_preview").length;
  await x.editor.prepareUndo();
  expect(x.calls.filter(call => call.command === "opencode_config_preview")).toHaveLength(before);
  expect(x.editor.message.value).toContain("先放弃当前修改");
  x.editor.discard();

  await x.editor.prepareUndo();
  const call = x.calls.filter(item => item.command === "opencode_config_preview").at(-1);
  expect((call?.args?.request as ConfigPreviewRequest).intent).toEqual({ kind: "undo", undo_id: "9" });
  expect(x.editor.previewKind.value).toBe("undo");
  await x.editor.commit();
  expect(x.calls.filter(item => item.command === "opencode_config_write")).toEqual([
    { command: "opencode_config_write", args: { request: { generation: "1", plan_id: "2" } } },
  ]);
});

it("does not apply a late old write over a newer target generation", async () => {
  const targetA = target("/fixture/project/a.JSONC", "1");
  const targetC = target("/fixture/project/c.JSONC", "3");
  let resolveWrite!: (value: unknown) => void;
  const x = directHarness({
    explicit: true,
    target: targetA,
    read: generation => projection({ target: generation === "3" ? targetC : targetA, baseline_id: generation === "3" ? "3" : "1" }),
    write: () => new Promise(resolve => { resolveWrite = resolve; }),
  });
  await flushPromises();
  x.editor.stage({ kind: "root" }, "openai/gpt-6");
  await x.editor.prepare();
  const committing = x.editor.commit();
  await flushPromises();
  x.services.target.value = targetC;
  await nextTick();
  await flushPromises();
  resolveWrite({ projection: projection({ target: targetA, baseline_id: "2" }), status: "saved" });
  await committing;
  await flushPromises();
  expect(x.editor.projection.value?.target).toEqual(targetC);
  expect(x.editor.edits.value).toEqual([]);
});

it("uses house narrow, light/dark and reduced-motion conventions without raw HTML", () => {
  const source = readFileSync("src/pages/OpenCodeConfig.vue", "utf8");
  expect(source).toMatch(/@media\s*\(max-width:\s*640px\)/);
  expect(source).toContain("prefers-reduced-motion");
  expect(source).toMatch(/overflow-wrap:\s*anywhere/);
  expect(source).toContain("var(--");
  expect(source).not.toContain("v-html");
  const input = directHarness({ explicit: true });
  return flushPromises().then(() => {
    const field = input.wrapper.get('[data-opencode-field="root"] [data-opencode-openai-input]');
    expect(field.attributes("autocorrect")).toBe("off");
    expect(field.attributes("autocapitalize")).toBe("off");
    expect(field.attributes("autocomplete")).toBe("off");
    expect(field.attributes("spellcheck")).toBe("false");
  });
});

it("shows automatic quota status, unknown evidence and only a preview-confirmed switch-back", async () => {
  const x = directHarness();
  await flushPromises();
  const path = x.selected.path;
  const row = (patch: Partial<QuotaAgent>): QuotaAgent => ({
    agent_id: "coder",
    current_model: "sluice/build#high",
    armed: true,
    router_model: "sluice/build#high",
    fallback_model: "openai/gpt-6.2-sol#xhigh-low",
    switched_to: null,
    switched_at: null,
    last_subscription: null,
    verdict: "unknown",
    recovery: "none",
    latched: false,
    needs_check: false,
    ...patch,
  });
  x.quota.state.value = {
    target: { path, chosen: true, missing: false, generation: "1" },
    agents: [row({})],
  };
  x.quota.state.value = {
    target: { path, chosen: true, missing: false, generation: "1" },
    agents: [row({ verdict: "unknown" })],
  };
  await nextTick();
  expect(x.wrapper.get("[data-opencode-auto-unknown]").text()).toContain("无法判断额度");

  x.quota.state.value = {
    target: { path, chosen: true, missing: false, generation: "1" },
    agents: [row({
      current_model: "openai/gpt-6.2-sol#xhigh-low",
      switched_to: "openai/gpt-6.2-sol#xhigh-low",
      switched_at: 1_700_000_000_000,
      verdict: "available",
      recovery: "confirmed",
    })],
  };
  const current = x.editor.projection.value!;
  x.editor.projection.value = {
    ...current,
    fields: current.fields.map(field => field.field.kind === "agent" && field.field.agent_id === "coder"
      ? { ...field, value: "openai/gpt-6.2-sol#xhigh-low" }
      : field),
  };
  await nextTick();
  expect(x.wrapper.get("[data-opencode-auto-switched]").text()).toContain("额度用完，已切回 OpenCode 订阅");
  expect(x.wrapper.get("[data-opencode-auto-recovered]").text()).toContain("Router 额度已恢复");
  await x.wrapper.get("[data-opencode-auto-switch-back]").trigger("click");
  await flushPromises();
  expect(x.calls.filter(call => call.command === "opencode_config_preview")).toHaveLength(1);
  const request = x.calls.filter(call => call.command === "opencode_config_preview").at(-1)?.args?.request as ConfigPreviewRequest;
  expect(request.intent).toEqual({
    kind: "edit",
    edits: [{ field: { kind: "agent", agent_id: "coder" }, value: "sluice/build#high" }],
    sync_router: false,
  });
});

it("sends automatic settings only through the same preview confirmation", async () => {
  const x = directHarness();
  await flushPromises();
  const current = x.editor.projection.value!;
  x.editor.projection.value = {
    ...current,
    router_models: ["sluice/build"],
    router_declared: ["sluice/build"],
    fields: current.fields.map(field => field.field.kind === "agent" && field.field.agent_id === "coder"
      ? { ...field, value: "openai/gpt-5" }
      : field),
  };
  const coder: ModelField = { kind: "agent", agent_id: "coder" };
  x.editor.stageAuto(coder, "sluice/build", "openai/gpt-5");
  expect(x.editor.hasDraft()).toBe(true);
  expect(x.editor.autoDrafts.value).toEqual([{
    field: coder,
    router: "sluice/build",
    fallback: "openai/gpt-5",
  }]);
  await x.editor.prepare();
  const request = x.calls.filter(call => call.command === "opencode_config_preview").at(-1)?.args?.request as ConfigPreviewRequest;
  expect(request.intent).toEqual({
    kind: "edit",
    edits: [{ field: coder, value: "sluice/build" }],
    sync_router: false,
    auto: [{ field: coder, router: "sluice/build", fallback: "openai/gpt-5" }],
  });
  expect(x.calls.some(call => call.command === "opencode_quota_arm")).toBe(false);
});

it("an automatic switch discards only the switched Agent draft and keeps other drafts", async () => {
  const x = directHarness();
  await flushPromises();
  const current = x.editor.projection.value!;
  const reviewer = { kind: "agent" as const, agent_id: "reviewer" };
  const coder = { kind: "agent" as const, agent_id: "coder" };
  x.editor.projection.value = {
    ...current,
    fields: [
      current.fields[0],
      { field: coder, value: "local-router/build#high", editable: true, inherited: false, scope: "primary" as const, input_limit: null, reason: null },
      { field: reviewer, value: "openai/gpt-5", editable: true, inherited: false, scope: "subagent" as const, input_limit: null, reason: null },
    ],
  };
  x.editor.stage(coder, "openai/other");
  x.editor.stage(reviewer, "openai/keep");
  expect(x.editor.edits.value).toHaveLength(2);

  x.editor.applyAutoSwitch({
    ...x.editor.projection.value!,
    baseline_id: "2",
    fields: x.editor.projection.value!.fields.map(field =>
      field.field.kind === "agent" && field.field.agent_id === "coder"
        ? { ...field, value: "openai/gpt-6.2-sol" }
        : field),
  }, "coder");
  expect(x.editor.edits.value).toEqual([{ field: reviewer, value: "openai/keep" }]);
  expect(x.editor.preview.value).toBeNull();
  expect(x.editor.message.value).toContain("该 Agent 的 Router 额度已用完");
});

it("stages a per-route protocol without touching agent model references", async () => {
  const x = directHarness();
  await flushPromises();
  const current = x.editor.projection.value!;
  x.editor.projection.value = {
    ...current,
    route_protocols: [
      { route: "build", protocol: "responses" },
      { route: "reviewer", protocol: "chat" },
    ],
    fields: current.fields.map(field => field.field.kind === "agent" && field.field.agent_id === "reviewer"
      ? { ...field, value: "sluice/reviewer", editable: true, inherited: false, reason: null }
      : field),
  };
  await nextTick();
  expect(x.wrapper.find("[data-opencode-route-protocols]").exists()).toBe(true);
  expect(x.wrapper.get('[data-opencode-protocol="reviewer"]').text()).toContain("当前：Chat");

  await x.wrapper.get('[data-opencode-protocol="reviewer"] select').setValue("responses");
  await flushPromises();
  expect(x.editor.protocolEdits.value).toEqual([{ route: "reviewer", protocol: "responses" }]);
  expect(x.editor.edits.value).toEqual([]);
  expect(x.editor.hasDraft()).toBe(true);

  await x.editor.prepare();
  const request = x.calls.filter(call => call.command === "opencode_config_preview").at(-1)?.args?.request as ConfigPreviewRequest;
  expect(request.intent).toEqual({
    kind: "edit",
    edits: [],
    sync_router: false,
    protocols: [{ route: "reviewer", protocol: "responses" }],
  });
  expect(x.wrapper.get('[data-opencode-protocol="reviewer"]').text()).toContain("当前：Chat");
  expect(x.wrapper.get("[data-opencode-protocol-pending]").text()).toContain("将改为：Responses");
});

it("clears a staged protocol and disables an unrecognized package", async () => {
  const x = directHarness();
  await flushPromises();
  const current = x.editor.projection.value!;
  x.editor.projection.value = {
    ...current,
    route_protocols: [
      { route: "build", protocol: "chat" },
      { route: "legacy", protocol: null },
    ],
  };
  await nextTick();
  const legacy = x.wrapper.get('[data-opencode-protocol="legacy"] select');
  expect(legacy.attributes("disabled")).toBeDefined();

  await x.wrapper.get('[data-opencode-protocol="build"] select').setValue("responses");
  await flushPromises();
  expect(x.editor.hasDraft()).toBe(true);
  await x.wrapper.get("[data-opencode-protocol-pending] button").trigger("click");
  await flushPromises();
  expect(x.editor.protocolEdits.value).toEqual([]);
  expect(x.editor.hasDraft()).toBe(false);
});
