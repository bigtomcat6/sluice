// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { defineComponent, h, ref, shallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import Applications from "../src/pages/Applications.vue";
import { useServices } from "../src/composables/useServices";
import { decodeOpenCodeTarget } from "../src/transport/opencode-config";
import { fixture } from "./fake-control";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => mounted.splice(0).forEach(w => w.unmount()));

const target = (path: string, generation: string, is_default = false) => ({ path, is_default, chosen: true, missing: false, generation });

it("requires an explicit provider target before previewing", async () => {
  let services!: ReturnType<typeof useServices>;
  let previews = 0;
  const fallback = { ...target("/fixture/global/opencode.json", "1", true), chosen: false };
  const wrapper = mount(defineComponent({ setup() {
    services = useServices(shallowRef(fixture()), ref(true), ref(false), async command => {
      if (command === "opencode_check") return { state: "absent", reason: "尚未选择", details: [], shadow: false, target: fallback };
      if (command === "opencode_preview") { previews++; return { id: 1, path: fallback.path, lines: [] }; }
      throw new Error("unexpected command");
    });
    return () => h("p", services.message.value);
  } }));
  mounted.push(wrapper); await flushPromises();
  await services.prepare();
  expect(previews).toBe(0);
  expect(services.preview.value).toBeNull();
  expect(wrapper.text()).toContain("请先选择");
});

it("opens an existing mixed-case JSON/JSONC destination and can restore the default file", async () => {
  let selected = target("/fixture/global/opencode.JSON", "1", true);
  let services!: ReturnType<typeof useServices>;
  const actions: string[] = [];
  const wrapper = mount(defineComponent({
    setup() {
      const snapshot = shallowRef(fixture());
      services = useServices(snapshot, ref(true), ref(false), async (command, args) => {
        if (command === "opencode_target") {
          const action = String(args?.action);
          actions.push(action);
          selected = action === "default"
            ? target("/fixture/global/opencode.JSON", "3", true)
            : target("/fixture/project/router-extra.Jsonc", "2");
          return selected;
        }
        if (command === "opencode_check") return { state: "absent", reason: "没有接入", details: [], shadow: false, target: selected };
        if (command === "opencode_preview") return { id: 1, path: selected.path, lines: ["+ sluice"] };
        throw new Error("unexpected mutation");
      });
      return () => h(Applications, { snapshot: snapshot.value, connected: true, disabled: false, services });
    },
  }));
  mounted.push(wrapper);
  await flushPromises();
  const choose = wrapper.find('[data-opencode-target-choose]');
  expect(choose.exists()).toBe(true);
  await choose.trigger("click");
  await flushPromises();
  expect(actions).toEqual(["open"]);
  expect(services.target.value).toEqual(target("/fixture/project/router-extra.Jsonc", "2"));
  expect(wrapper.text()).toContain("/fixture/project/router-extra.Jsonc");
  expect(wrapper.text()).toContain("加载");
  await wrapper.get('[data-opencode-target-default]').trigger("click");
  await flushPromises();
  expect(actions).toEqual(["open", "default"]);
  expect(services.target.value).toEqual(target("/fixture/global/opencode.JSON", "3", true));
  expect(wrapper.text()).toContain("/fixture/global/opencode.JSON");
  expect(wrapper.text()).not.toContain("/fixture/project/router-extra.Jsonc");
});

it("uses save semantics only for the explicit new-location entry", async () => {
  const actions: string[] = [];
  let selected = target("/fixture/global/opencode.json", "1", true);
  let services!: ReturnType<typeof useServices>;
  const wrapper = mount(defineComponent({ setup() {
    services = useServices(shallowRef(fixture()), ref(true), ref(false), async (command, args) => {
      if (command === "opencode_check") return { state: "absent", reason: "没有接入", details: [], shadow: false, target: selected };
      if (command === "opencode_target") {
        const action = String(args?.action);
        actions.push(action);
        selected = action === "default"
          ? target("/fixture/global/opencode.json", "4", true)
          : target(`/fixture/project/router-${action}.jsonc`, action === "open" ? "2" : "3");
        return selected;
      }
      throw new Error("unexpected mutation");
    });
    return () => h(Applications, { snapshot: fixture(), connected: true, disabled: false, services });
  } }));
  mounted.push(wrapper);
  await flushPromises();
  await wrapper.get('[data-opencode-target-choose]').trigger("click");
  await flushPromises();
  await wrapper.get('[data-opencode-target-new]').trigger("click");
  await flushPromises();
  expect(actions).toEqual(["open", "choose"]);
  expect(services.target.value?.path).toBe("/fixture/project/router-choose.jsonc");
  await services.chooseTarget(true);
  expect(actions).toEqual(["open", "choose", "default"]);
});

it("invalidates an approved preview when the destination changes, requiring a fresh preview", async () => {
  let selected = target("/fixture/global/opencode.json", "1", true);
  let services!: ReturnType<typeof useServices>;
  const wrapper = mount(defineComponent({ setup() {
    services = useServices(shallowRef(fixture()), ref(true), ref(false), async command => {
      if (command === "opencode_check") return { state: "absent", reason: "没有接入", details: [], shadow: false, target: selected };
      if (command === "opencode_preview") return { id: 7, path: selected.path, lines: ["+ sluice"] };
      if (command === "opencode_target") { selected = target("/fixture/project/opencode.json", "2"); return selected; }
      throw new Error("No write is authorized in this test");
    });
    return () => h("p", services.targetPath.value);
  } }));
  mounted.push(wrapper); await flushPromises();
  await services.prepare();
  expect(services.preview.value?.path).toBe("/fixture/global/opencode.json");
  await services.chooseTarget();
  expect(services.preview.value).toBeNull();
  expect(services.targetIsCurrent("1")).toBe(false);
  expect(wrapper.text()).toBe("/fixture/project/opencode.json");
  await services.prepare();
  expect(services.preview.value?.path).toBe("/fixture/project/opencode.json");
});

it("keeps the selected file after a stale default-file check arrives", async () => {
  let resolveOld!: (value: unknown) => void;
  let selected = false;
  let services!: ReturnType<typeof useServices>;
  const current = () => target(
    selected ? "/fixture/project/opencode.json" : "/fixture/global/opencode.json",
    selected ? "2" : "1",
    !selected,
  );
  const wrapper = mount(defineComponent({ setup() {
    services = useServices(shallowRef(fixture()), ref(true), ref(false), async command => {
      if (command === "opencode_target") { selected = true; return current(); }
      if (command === "opencode_check") return selected
        ? { state: "absent", reason: "新文件没有接入", details: [], shadow: false, target: current() }
        : new Promise(resolve => { resolveOld = resolve; });
      throw new Error("unexpected command");
    });
    return () => h("p", services.targetPath.value + "|" + services.check.value?.reason + "|" + services.target.value?.generation);
  } }));
  mounted.push(wrapper); await flushPromises();
  await services.chooseTarget();
  resolveOld({ state: "good", reason: "旧文件已接入", details: [], shadow: false, target: target("/fixture/global/opencode.json", "1", true) });
  await flushPromises();
  expect(wrapper.text()).toBe("/fixture/project/opencode.json|新文件没有接入|2");
});

it.each([
  null,
  "failure",
  target("/fixture/router.txt", "2"),
  target("relative/router.jsonc", "2"),
  target("/fixture/router.jsonc", "0"),
  { path: "/fixture/router.jsonc", is_default: false },
])("does not replace the target, generation, draft or preview after a cancelled/invalid chooser result (%j)", async result => {
  const previous = target("/fixture/project/custom.JSONC", "1");
  let services!: ReturnType<typeof useServices>;
  const wrapper = mount(defineComponent({ setup() {
    services = useServices(shallowRef(fixture()), ref(true), ref(false), async command => {
      if (command === "opencode_check") return { state: "absent", reason: "没有接入", details: [], shadow: false, target: previous };
      if (command === "opencode_target") { if (result === "failure") throw new Error("cancelled"); return result; }
      throw new Error("unexpected mutation");
    });
    return () => h("p", services.targetPath.value);
  } }));
  mounted.push(wrapper); await flushPromises();
  const draft = { generation: services.target.value!.generation, text: "unsaved" };
  await services.chooseTarget();
  expect(services.target.value).toEqual(previous);
  expect(services.targetIsCurrent(draft.generation)).toBe(true);
  expect(draft.text).toBe("unsaved");
  expect(wrapper.text()).toBe("/fixture/project/custom.JSONC");
  expect(services.busy.value).toBe(false);
});

it("target_race_preserves_draft and blocks the old commit while the chooser is pending", async () => {
  let current = target("/fixture/project/custom.JSONC", "1");
  let resolveChoice!: (value: unknown) => void;
  let resolveStaleCheck!: (value: unknown) => void;
  let checkCount = 0, writes = 0;
  let services!: ReturnType<typeof useServices>;
  const wrapper = mount(defineComponent({ setup() {
    services = useServices(shallowRef(fixture()), ref(true), ref(false), async command => {
      if (command === "opencode_target") return new Promise(resolve => { resolveChoice = resolve; });
      if (command === "opencode_check") {
        checkCount++;
        return checkCount === 2
          ? new Promise(resolve => { resolveStaleCheck = resolve; })
          : { state: "absent", reason: "没有接入", details: [], shadow: false, target: current };
      }
      if (command === "opencode_preview") return { id: 9, path: current.path, lines: ["+ sluice"] };
      if (command === "opencode_write") { writes++; return null; }
      throw new Error("unexpected command");
    });
    return () => h("p", services.targetPath.value);
  } }));
  mounted.push(wrapper); await flushPromises();
  const draft = { generation: services.target.value!.generation, text: "unsaved" };
  await services.prepare();
  expect(services.preview.value?.path).toBe("/fixture/project/custom.JSONC");

  const cancelled = services.chooseTarget();
  await services.commit();
  expect(writes).toBe(0);
  resolveChoice(null);
  await cancelled; await flushPromises();
  expect(services.target.value).toEqual(current);
  expect(services.targetIsCurrent(draft.generation)).toBe(true);
  expect(draft.text).toBe("unsaved");
  expect(services.preview.value?.path).toBe("/fixture/project/custom.JSONC");

  const staleInspect = services.inspect(true);
  const chosen = services.chooseTarget();
  current = target("/fixture/project/new.JSONC", "2");
  resolveChoice(current);
  await chosen; await flushPromises();
  expect(services.target.value).toEqual(current);
  expect(services.targetIsCurrent(draft.generation)).toBe(false);
  expect(services.preview.value).toBeNull();
  await services.commit();
  expect(writes).toBe(0);

  resolveStaleCheck({ state: "good", reason: "旧文件已接入", details: [], shadow: false, target: target("/fixture/project/custom.JSONC", "1") });
  await staleInspect; await flushPromises();
  expect(services.target.value).toEqual(current);
  expect(wrapper.text()).toBe("/fixture/project/new.JSONC");
});

it("rejects a preview for a different destination or target generation than the selected file", async () => {
  let services!: ReturnType<typeof useServices>;
  const wrapper = mount(defineComponent({ setup() {
    services = useServices(shallowRef(fixture()), ref(true), ref(false), async command => command === "opencode_check"
      ? { state: "absent", reason: "没有接入", details: [], shadow: false, target: target("/fixture/project/opencode.JSONC", "1") }
      : { id: 7, path: "/fixture/global/opencode.json", lines: ["+ sluice"] });
    return () => h("p", services.message.value);
  } }));
  mounted.push(wrapper); await flushPromises();
  await services.prepare();
  expect(services.preview.value).toBeNull();
  expect(wrapper.text()).toContain("无法安全写入");
});

it("reports a provider preview conflict without suggesting a manual paste bypass", async () => {
  let services!: ReturnType<typeof useServices>;
  const wrapper = mount(defineComponent({ setup() {
    services = useServices(shallowRef(fixture()), ref(true), ref(false), async command => {
      if (command === "opencode_check") return { state: "caution", reason: "旧接入未带客户端标记", details: [], shadow: false, target: target("/fixture/global/opencode.json", "1", true) };
      throw "opencode_conflict";
    });
    return () => h("p", services.message.value);
  } }));
  mounted.push(wrapper); await flushPromises();
  await services.prepare();
  expect(services.preview.value).toBeNull();
  expect(wrapper.text()).toContain("冲突");
  expect(wrapper.text()).not.toContain("粘贴");
});

it("rejects a preview accepted before a newer target generation arrives", async () => {
  let services!: ReturnType<typeof useServices>;
  let resolvePreview!: (value: unknown) => void;
  let resolveCheck!: (value: unknown) => void;
  let checkCount = 0;
  const wrapper = mount(defineComponent({ setup() {
    services = useServices(shallowRef(fixture()), ref(true), ref(false), async command => {
      if (command === "opencode_check") {
        checkCount++;
        return checkCount === 2
          ? new Promise(resolve => { resolveCheck = resolve; })
          : { state: "absent", reason: "没有接入", details: [], shadow: false, target: target("/fixture/global/opencode.json", "1", true) };
      }
      if (command === "opencode_preview") return new Promise(resolve => { resolvePreview = resolve; });
      throw new Error("unexpected mutation");
    });
    return () => h("p", services.message.value);
  } }));
  mounted.push(wrapper); await flushPromises();
  const preparing = services.prepare();
  const inspecting = services.inspect(true);
  resolveCheck({ state: "absent", reason: "新目标", details: [], shadow: false, target: target("/fixture/project/new.JSONC", "2") });
  await inspecting; await flushPromises();
  expect(services.target.value?.generation).toBe("2");
  resolvePreview({ id: 9, path: "/fixture/global/opencode.json", lines: ["+ sluice"] });
  await preparing; await flushPromises();
  expect(services.preview.value).toBeNull();
  expect(wrapper.text()).toContain("无法安全写入");
});

it("adopts a newer check target before the chooser completes without failing or keeping an obsolete preview", async () => {
  let current = target("/fixture/project/custom.JSONC", "1");
  let resolveChoice!: (value: unknown) => void;
  let resolveCheck!: (value: unknown) => void;
  let resolveOlderCheck!: (value: unknown) => void;
  let checkCount = 0;
  let services!: ReturnType<typeof useServices>;
  const wrapper = mount(defineComponent({ setup() {
    services = useServices(shallowRef(fixture()), ref(true), ref(false), async command => {
      if (command === "opencode_target") return new Promise(resolve => { resolveChoice = resolve; });
      if (command === "opencode_check") {
        checkCount++;
        if (checkCount === 2) return new Promise(resolve => { resolveCheck = resolve; });
        if (checkCount === 3) return new Promise(resolve => { resolveOlderCheck = resolve; });
        return { state: "absent", reason: "没有接入", details: [], shadow: false, target: current };
      }
      if (command === "opencode_preview") return { id: 11, path: current.path, lines: ["+ sluice"] };
      throw new Error("unexpected mutation");
    });
    return () => h("p", services.targetPath.value);
  } }));
  mounted.push(wrapper); await flushPromises();
  await services.prepare();
  expect(services.preview.value?.path).toBe("/fixture/project/custom.JSONC");

  const choosing = services.chooseTarget();
  const inspecting = services.inspect(true);
  current = target("/fixture/project/new.JSONC", "2");
  resolveCheck({ state: "absent", reason: "新目标", details: [], shadow: false, target: current });
  await inspecting; await flushPromises();
  expect(services.target.value).toEqual(current);
  resolveChoice(current);
  await choosing; await flushPromises();
  expect(services.message.value).toBe("");
  expect(services.preview.value).toBeNull();
  expect(services.busy.value).toBe(false);
  expect(wrapper.text()).toBe("/fixture/project/new.JSONC");

  const older = services.inspect(true);
  resolveOlderCheck({ state: "good", reason: "旧目标", details: [], shadow: false, target: target("/fixture/project/custom.JSONC", "1") });
  await older; await flushPromises();
  expect(services.target.value).toEqual(current);
  expect(services.check.value?.reason).toBe("新目标");
});

it.each([
  ["/fixture/router\u200b.json", "/fixture/router\\u200b.json"],
  ["/fixture/line\nname.jsonc", "/fixture/line\\nname.jsonc"],
  ["/fixture/router\u202e.JSON", "/fixture/router\\u202e.JSON"],
  ["/fixture/back\\nname.Jsonc", "/fixture/back\\\\nname.Jsonc"],
])("displays the chosen destination without deleting filename characters (%j)", async (path, expected) => {
  const wrapper = mount(defineComponent({ setup() {
    const snapshot = shallowRef(fixture());
    const services = useServices(snapshot, ref(true), ref(false), async () => ({ state: "absent", reason: "没有接入", details: [], shadow: false, target: target(path, "7") }));
    return () => h(Applications, { snapshot: snapshot.value, connected: true, disabled: false, services });
  } }));
  mounted.push(wrapper); await flushPromises();
  expect(wrapper.get('[data-opencode-target-path]').text()).toBe(expected);
});

it.each(["JSON", "JSONC", "Jsonc", "jSoNc"])("strictly decodes a case-insensitive %s target generation", extension => {
  const value = { path: `/fixture/config.${extension}`, is_default: false, chosen: true, missing: false, generation: "18446744073709551615", secret: "not projected" };
  const decoded = decodeOpenCodeTarget(value);
  expect(decoded).toEqual({ path: `/fixture/config.${extension}`, is_default: false, chosen: true, missing: false, generation: "18446744073709551615" });
  expect(Object.keys(decoded!)).toEqual(["path", "is_default", "chosen", "missing", "generation"]);
});

it.each([
  { path: "relative/opencode.json", is_default: false, chosen: true, missing: false, generation: "1" },
  { path: "/fixture/router.txt", is_default: false, chosen: true, missing: false, generation: "1" },
  { path: "/fixture/router.json.bak", is_default: false, chosen: true, missing: false, generation: "1" },
  { path: "/fixture/../router.json", is_default: false, chosen: true, missing: false, generation: "1" },
  { path: "/fixture/router.json\u0000", is_default: false, chosen: true, missing: false, generation: "1" },
  { path: "/fixture/router.json", is_default: "false", chosen: true, missing: false, generation: "1" },
  { path: "/fixture/router.json", is_default: false, chosen: true, generation: "1" },
  { path: "/fixture/router.json", is_default: false, chosen: "true", missing: false, generation: "1" },
  { path: "/fixture/router.json", is_default: false, chosen: true, missing: "false", generation: "1" },
  { path: "/fixture/router.json", is_default: false, chosen: true, missing: false },
  { path: "/fixture/router.json", is_default: false, chosen: true, missing: false, generation: 1 },
  { path: "/fixture/router.json", is_default: false, chosen: true, missing: false, generation: "0" },
  { path: "/fixture/router.json", is_default: false, chosen: true, missing: false, generation: "01" },
  { path: "/fixture/router.json", is_default: false, chosen: true, missing: false, generation: "1.0" },
  { path: "/fixture/router.json", is_default: false, chosen: true, missing: false, generation: "18446744073709551616" },
])("strictly rejects an invalid target or generation (%j)", value => {
  expect(decodeOpenCodeTarget(value)).toBeNull();
});
