// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { privacyHarness, reply, barrier } from "./privacy-harness";
import { document as doc, legacyDocument, settings as settingsFixture } from "./control/privacy-fixtures";
import { mount } from "@vue/test-utils";
import Settings from "../src/pages/Settings.vue";
const cleanups: (() => void)[] = [];
afterEach(() => cleanups.splice(0).forEach(f => f()));
it("privacy settings CAS and safe draft: committed warnings survive GET and follow-up bases; 409 discards without retry", async () => {
  let current = doc(), conflict = false; const puts: { base_revision: string }[] = [];
  const x = privacyHarness(async (_, init) => {
    if (init.method === "GET") return reply(current);
    puts.push(JSON.parse(init.body!));
    if (conflict) return reply({ error: { code: "privacy_revision_conflict" } }, 409);
    current = { ...doc("privacy_cleanup_pending"), revision: `rev-${puts.length + 1}`, settings: JSON.parse(init.body!).settings };
    return reply(current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  expect(x.p.draft.value).toMatchObject({ enabled: false, secrets: true, personal: false, model_enabled: false, preserve_format: false });
  await x.w.get('[name="privacy-enabled"]').setValue(true);
  await x.click("保存"); await flushPromises();
  expect(x.p.document.value?.revision).toBe("rev-2"); expect(x.p.dirty.value).toBe(false);
  const warning = "设置已保存，但事务清理尚未确认完成；当前进程可继续使用，重启可能需要显式修复。";
  expect(x.w.text()).toContain(warning); expect(x.errors).toEqual([]);
  await x.p.reload(); expect(x.w.text()).toContain(warning);
  await x.p.save(); expect(puts[1].base_revision).toBe("rev-2");
  conflict = true; x.p.draft.value!.words.push("synthetic-word"); await x.p.save();
  expect(puts.length).toBe(3); expect(x.p.draft.value?.words).toEqual([]); expect(x.p.document.value?.warning_code).toBe("privacy_cleanup_pending");
});
it("shows the ORT engine control only with the Core wire ack and host capability and round-trips the saved preference", async () => {
  let current = { ...doc(), model_engine_ort_supported: true };
  const bodies: { settings: ReturnType<typeof settingsFixture> }[] = [];
  const x = privacyHarness(async (_, init) => {
    if (init.method === "GET") return reply(current);
    const body = JSON.parse(init.body!) as { base_revision: string; settings: ReturnType<typeof settingsFixture> };
    bodies.push(body);
    current = { ...current, revision: `rev-${bodies.length + 1}`, settings: body.settings };
    return reply(current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  const engine = x.w.get<HTMLSelectElement>('[name="privacy-model-engine"]');
  expect(engine.element.value).toBe("go");
  expect(x.w.find('[name="privacy-model-engine-threads"]').exists()).toBe(false);
  await engine.setValue("ort");
  expect(x.p.draft.value?.model_engine).toBe("ort");
  await x.click("保存"); await flushPromises();
  expect(bodies).toHaveLength(1);
  expect(bodies[0].settings.model_engine).toBe("ort");
  expect(bodies[0].settings.model_engine_threads).toBe(2);
  expect(current.model_engine_ort_supported).toBe(true);
  expect(x.p.document.value?.settings.model_engine).toBe("ort");
});
it("hides the ORT switch but preserves a saved preference on an unsupported host", async () => {
  let current = { ...doc(), settings: { ...settingsFixture(), model_engine: "ort" as const, model_engine_threads: 4 } };
  let body: { settings: ReturnType<typeof settingsFixture> } | null = null;
  const x = privacyHarness(async (_, init) => {
    if (init.method === "GET") return reply(current);
    body = JSON.parse(init.body!);
    return reply(current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  expect(x.w.find('[name="privacy-model-engine"]').exists()).toBe(false);
  expect(x.w.get("[data-privacy-model-engine-go-only]").text()).toContain("只使用 Go");
  expect(x.p.draft.value?.model_engine).toBe("ort");
  expect(x.p.draft.value?.model_engine_threads).toBe(4);
  await x.w.get('[name="privacy-enabled"]').setValue(true);
  await x.click("保存"); await flushPromises();
  expect(body!.settings.model_engine).toBe("ort");
  expect(body!.settings.model_engine_threads).toBe(4);
});
it("keeps the media permission independent of the masking switch and uses the existing revision CAS", async () => {
  const warning = "允许未经内容识别的媒体和文件输入（试用）。媒体内容及 URL 签名参数不会进行敏感识别；普通文本仍按当前隐私策略处理。媒体请求不保存可回看的完整外发正文。是否支持由接口决定；模型视觉能力未经验证。";
  let current = doc(), conflict = false;
  const bodies: { base_revision: string; settings: ReturnType<typeof settingsFixture> }[] = [];
  const x = privacyHarness(async (_, init) => {
    if (init.method === "GET") return reply(current);
    const body = JSON.parse(init.body!) as { base_revision: string; settings: ReturnType<typeof settingsFixture> };
    bodies.push(body);
    if (conflict) return reply({ error: { code: "privacy_revision_conflict" } }, 409);
    current = { ...doc(), revision: `rev-${bodies.length + 1}`, settings: body.settings };
    return reply(current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  const permission = x.w.get<HTMLInputElement>('[name="privacy-allow-opaque-media"]');
  expect(permission.element.checked).toBe(false);
  expect(permission.element.closest('[data-privacy-policy]')).toBeNull();
  expect(x.w.get<HTMLFieldSetElement>("[data-privacy-policy]").element.disabled).toBe(true);
  expect(permission.element.disabled).toBe(false);
  expect(x.w.get("[data-privacy-media-warning]").text()).toBe(warning);
  await permission.setValue(true);
  expect(x.p.draft.value?.enabled).toBe(false);
  expect(x.p.draft.value?.allow_opaque_media).toBe(true);
  await x.click("保存"); await flushPromises();
  expect(bodies).toHaveLength(1);
  expect(bodies[0].settings.allow_opaque_media).toBe(true);
  expect(x.p.document.value?.revision).toBe("rev-2");
  expect(x.p.draft.value?.allow_opaque_media).toBe(true);
  expect(x.p.dirty.value).toBe(false);
  await permission.setValue(false);
  await x.p.reload(); await flushPromises();
  expect(x.p.draft.value?.allow_opaque_media).toBe(true);
  conflict = true;
  await permission.setValue(false);
  await x.click("保存"); await flushPromises();
  expect(bodies).toHaveLength(2);
  expect(x.p.document.value?.revision).toBe("rev-2");
  expect(x.p.draft.value?.allow_opaque_media).toBe(true);
  expect(x.w.text()).toContain("已在别处修改");
});
it("drops old identity save/warning and clears private references when hidden", async () => {
  const held = barrier<Response>(); let reads = 0;
  const x = privacyHarness(async (_, i) => i.method === "GET" ? reply({ ...doc(), revision: `read-${++reads}` }) : held.promise);
  cleanups.push(() => x.w.unmount()); await flushPromises();
  x.p.draft.value!.words.push("synthetic-word"); const saving = x.p.save();
  x.state.value = { ...x.state.value, generation: 2 }; await flushPromises();
  held.resolve(reply({ ...doc("privacy_cleanup_pending"), revision: "obsolete" })); await saving;
  expect(x.p.document.value?.revision).not.toBe("obsolete"); expect(x.successes).toEqual([]);
  x.visible.value = false; await flushPromises(); expect(x.p.draft.value).toBeNull(); expect(x.p.document.value).toBeNull();
});
it("unsupported and disconnected are not disabled success; only real unavailability offers explicit separate repair", async () => {
  let current: unknown = null;
  const x = privacyHarness(async () => current ? reply(current) : reply({}, 404)); cleanups.push(() => x.w.unmount()); await flushPromises();
  expect(x.w.text()).toContain("需要升级 Core"); expect(x.w.text()).not.toContain("修复设置（保留密钥）");
  current = { ...doc(), available: false, error_code: "privacy_configuration_unavailable" }; await x.p.reload(); await flushPromises();
  expect(x.w.text()).toContain("修复设置（保留密钥）"); expect(x.w.text()).toContain("可能再次轮换");
  x.state.value = { ...x.state.value, phase: "disconnected" }; await flushPromises();
  expect(x.w.text()).toContain("未连接"); expect(x.p.available.value).toBe(false);
});
it("a GET started during PUT cannot overwrite a newly committed revision or warning", async () => {
  const post = barrier<Response>(), early = barrier<Response>(); let gets = 0;
  const x = privacyHarness(async (_, i) => i.method !== "GET" ? post.promise : ++gets === 1 ? reply(doc()) : early.promise);
  cleanups.push(() => x.w.unmount()); await flushPromises();
  const saving = x.p.save(); await flushPromises(); const reading = x.p.reload(); await flushPromises();
  post.resolve(reply({ ...doc("privacy_cleanup_pending"), revision: "new-commit" })); await saving;
  early.resolve(reply(doc())); await reading; await flushPromises();
  expect(x.p.document.value?.revision).toBe("new-commit"); expect(x.w.text()).toContain("重启可能需要显式修复");
});
it("actual controls submit full private settings independently of startup/autostart controls", async () => {
  let body: Record<string, unknown> = {};
  const x = privacyHarness(async (_, i) => { if (i.method === "GET") return reply(doc()); body = JSON.parse(i.body!); return reply({ ...doc(), revision: "saved", settings: body.settings }); }); cleanups.push(() => x.w.unmount()); await flushPromises();
  for (const name of ["personal", "words-any-case", "preserve-format", "category-passport"]) await x.w.get(`[name="privacy-${name}"]`).setValue(true);
  await x.w.get('[name="privacy-words"]').setValue("synthetic-one\nsynthetic-two");
  await x.w.get('[name="privacy-allow"]').setValue("synthetic-allowed");
  await x.w.get('[name="privacy-unmasked-providers"]').setValue("local-test");
  await x.click("添加规则"); await x.w.get('[name="privacy-rule-prefix-0"]').setValue("safe_");
  await x.w.get('[name="privacy-action-kind"]').setValue("CUSTOM"); await x.click("添加动作"); await x.w.get('[aria-label="CUSTOM 动作"]').setValue("block");
  await x.click("保存"); await flushPromises();
  expect(body).toMatchObject({ base_revision: "rev-1", settings: { enabled: false, secrets: true, personal: true, categories: { passport: true }, words: ["synthetic-one", "synthetic-two"], words_any_case: true, rules: [{ kind: "CUSTOM", prefix: "safe_" }], actions: { CUSTOM: "block" }, allow: ["synthetic-allowed"], preserve_format: true, model_enabled: false, unmasked_providers: ["local-test"] } });
  const page = mount(Settings, { props: { privacy: x.p, visible: true, settingsInvoke: async cmd => cmd === "settings_get" ? { router_path: "/synthetic/router", config_path: null, state_dir: null, auto_start_core: false } : cmd === "autostart_status" ? false : { config_path: "", state_dir: "", token: "ok", config_error: null } } }); cleanups.push(() => page.unmount()); await flushPromises();
  expect(page.find('[name="auto_start_core"]').exists()).toBe(true); expect(page.find('[name="autostart"]').exists()).toBe(true); expect(page.find('[name="privacy-enabled"]').exists()).toBe(true);
});
it("actual unavailable repair keeps the key unless the separate confirmed rotation is chosen", async () => {
  const bodies: Record<string, unknown>[] = [];
  const unavailable = { ...doc(), available: false, error_code: "privacy_configuration_unavailable" };
  const x = privacyHarness(async (_, i) => { if (i.method === "GET") return reply(unavailable); bodies.push(JSON.parse(i.body!)); return reply(unavailable); }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.click("修复设置（保留密钥）"); await flushPromises(); expect(Object.hasOwn(bodies[0], "repair_key")).toBe(false);
  await x.w.get('[name="privacy-repair-confirm"]').setValue(true); await x.click("修复并轮换密钥"); await flushPromises(); expect(bodies[1].repair_key).toBe(true);
});
it("private list editors retain a typed newline until the next item is entered", async () => {
  const x = privacyHarness(async () => reply(doc())); cleanups.push(() => x.w.unmount()); await flushPromises();
  const input = x.w.get('[name="privacy-words"]');
  await input.setValue("synthetic-one\n");
  expect((input.element as HTMLTextAreaElement).value.endsWith("\n")).toBe(true);
  await input.setValue("synthetic-one\nsynthetic-two"); expect(x.p.draft.value?.words.length).toBe(2);
});
it("progress observations cannot silently rebase an unsaved full-settings draft", async () => {
  let current = doc(); const bases: string[] = [];
  const x = privacyHarness(async (_, i) => { if (i.method === "GET") return reply(current); bases.push(JSON.parse(i.body!).base_revision); return reply({ error: { code: "privacy_revision_conflict" } }, 409); }); cleanups.push(() => x.w.unmount()); await flushPromises();
  await x.w.get('[name="privacy-words"]').setValue("synthetic-unsaved");
  current = { ...doc(), revision: "other-editor" }; await x.p.reload(false); await x.p.save();
  expect(bases).toEqual(["rev-1"]); expect(x.p.draft.value?.words).toEqual([]);
});
it("keeps a legacy Core document on the legacy save and preview shape", async () => {
  let current: unknown = legacyDocument();
  const bodies: { url: string; body: Record<string, unknown> }[] = [];
  const x = privacyHarness(async (url, init) => {
    if (init.method === "GET") return reply(current);
    bodies.push({ url, body: JSON.parse(init.body!) as Record<string, unknown> });
    if (url.endsWith("/preview")) return reply({ text: "", hits: [], simulation: false, truncated: false });
    return reply(current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  expect(x.p.document.value?.privacy_wire_version).toBe(0);
  expect(x.w.find('[name="privacy-model-engine"]').exists()).toBe(false);
  await x.w.get('[name="privacy-enabled"]').setValue(true);
  await x.click("保存"); await flushPromises();
  expect(bodies[0].body.settings).not.toHaveProperty("model_engine");
  expect(bodies[0].body.settings).not.toHaveProperty("model_engine_threads");
  await x.p.preview("synthetic"); await flushPromises();
  expect(bodies[1].url).toContain("/preview");
  expect(bodies[1].body.settings).not.toHaveProperty("model_engine");
  expect(bodies[1].body.settings).not.toHaveProperty("model_engine_threads");
});
it("does not let an earlier ack leak into a later legacy document save", async () => {
  let current: unknown = { ...doc(), model_engine_ort_supported: true };
  const bodies: { settings: Record<string, unknown> }[] = [];
  const x = privacyHarness(async (_, init) => {
    if (init.method === "GET") return reply(current);
    const body = JSON.parse(init.body!) as { settings: Record<string, unknown> };
    bodies.push(body);
    return reply(current);
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  const engine = x.w.get<HTMLSelectElement>('[name="privacy-model-engine"]');
  await engine.setValue("ort");
  expect(x.p.draft.value?.model_engine).toBe("ort");
  current = legacyDocument();
  await x.p.reload(false); await flushPromises();
  expect(x.w.find('[name="privacy-model-engine"]').exists()).toBe(false);
  expect(x.p.document.value?.privacy_wire_version).toBe(0);
  await x.w.get('[name="privacy-enabled"]').setValue(true);
  await x.click("保存"); await flushPromises();
  expect(bodies).toHaveLength(1);
  expect(bodies[0].settings).not.toHaveProperty("model_engine");
  expect(bodies[0].settings).not.toHaveProperty("model_engine_threads");
});
it("settings write lock also prevents private policy submission and model actions", async () => {
  let writes = 0;
  const x = privacyHarness(async (_, init) => {
    if (init.method !== "GET") writes++;
    return reply(doc());
  }); cleanups.push(() => x.w.unmount()); await flushPromises();
  const page = mount(Settings, { props: { disabled: true, privacy: x.p, visible: true, settingsInvoke: async cmd => cmd === "settings_get" ? { router_path: "/synthetic/router", config_path: null, state_dir: null, auto_start_core: false } : cmd === "autostart_status" ? false : { config_path: "", state_dir: "", token: "ok", config_error: null } } });
  cleanups.push(() => page.unmount()); await flushPromises();
  const policyForm = page.get('[name="privacy-enabled"]').element.closest("form")!;
  policyForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })); await flushPromises();
  expect(writes).toBe(0);
  expect(page.get('[name="privacy-enabled"]').element.closest("fieldset")?.disabled).toBe(true);
  const download = page.findAll("button").find(button => button.text().startsWith("下载 AstrLink Guard"))!;
  expect(download.attributes("disabled")).toBeDefined();
});
