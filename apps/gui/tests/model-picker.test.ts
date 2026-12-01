// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import ModelPicker, { type PickerGroup } from "../src/components/ModelPicker.vue";
import Models from "../src/pages/Models.vue";
import { decodeConfig } from "../src/control/config-client";
import { configFixture } from "./config-fixture";

const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => { wrappers.splice(0).forEach(wrapper => wrapper.unmount()); vi.useRealTimers(); });

const groups: PickerGroup[] = [
  { key: "deepseek", name: "DeepSeek", rows: [
    { id: "deepseek-v4-pro", name: "DeepSeek V4 Pro" },
    { id: "small", name: "小模型" },
  ] },
  { key: "other", name: "其他", railMore: true, rows: [{ id: "custom-model", name: "自定义模型" }] },
];

function mountPicker(props: Record<string, unknown> = {}) {
  const wrapper = mount(ModelPicker, { props: { groups, selected: "small", ...props } });
  wrappers.push(wrapper);
  return wrapper;
}

it("renders grouped rows with logos and names (no ID tag), a vendor rail, and a selected detail panel", () => {
  const wrapper = mountPicker();
  expect(wrapper.findAll("[data-vendor-head]").map(node => node.text())).toEqual(["DeepSeek", "其他"]);
  expect(wrapper.findAll("[data-model-row]").map(row => row.attributes("data-model-row"))).toEqual(["deepseek-v4-pro", "small", "custom-model"]);
  expect(wrapper.find("[data-model-id]").exists()).toBe(false);
  expect(wrapper.get('[data-model-row="small"] .ma-name').text()).toBe("小模型");
  expect(wrapper.find(".ma-title").exists()).toBe(false);
  expect(wrapper.find('[data-panel="selected"]').text()).toContain("小模型");
  expect(wrapper.find('[data-panel="selected"]').text()).toContain("small");
  expect(wrapper.get('[data-rail="other"]').text()).toBe("···");
});

it("filters by exact ID or name and resets the hovered detail", async () => {
  const wrapper = mountPicker();
  await wrapper.get("[data-model-search]").setValue("v4-pro");
  expect(wrapper.findAll("[data-model-row]").map(row => row.attributes("data-model-row"))).toEqual(["deepseek-v4-pro"]);
  expect(wrapper.find('[data-panel="hover"]').exists()).toBe(false);
  await wrapper.get('[data-rail="other"]').trigger("click");
  expect(wrapper.findAll("[data-model-row]").map(row => row.attributes("data-model-row"))).toEqual([]);
  expect(wrapper.text()).toContain("没有匹配「v4-pro」的模型。");
});

it("emits a selection and keeps row trailing actions outside the row button", async () => {
  const wrapper = mount(ModelPicker, {
    props: { groups, selected: "small" },
    slots: { "row-trailing": '<button type="button" data-row-action>编辑</button>' },
  });
  wrappers.push(wrapper);
  await wrapper.get('[data-model-row="deepseek-v4-pro"]').trigger("click");
  expect(wrapper.emitted("select")).toEqual([["deepseek-v4-pro"]]);
  await wrapper.get("[data-row-action]").trigger("click");
  expect(wrapper.emitted("select")).toHaveLength(1);
  expect(wrapper.get("[data-row-action]").element.closest(".ma-row")).toBeNull();
});

it("keeps end-toolbar actions after search so the last control stays at the far right", () => {
  const wrapper = mount(ModelPicker, {
    props: { groups, selected: "small" },
    slots: { toolbar: '<span data-age>5 秒前</span><button type="button" data-refresh>刷新</button>' },
  });
  wrappers.push(wrapper);
  expect([...wrapper.get(".ma-tools").element.children].map(node => node.hasAttribute("data-model-search") ? "search" : node.hasAttribute("data-age") ? "age" : "action"))
    .toEqual(["search", "age", "action"]);
});

it("shows a non-interactive hover detail for 80ms after leaving the list", async () => {
  const wrapper = mountPicker();
  vi.useFakeTimers();
  expect(wrapper.find('[data-panel="selected"]').exists()).toBe(true);
  await wrapper.get('[data-model-row="deepseek-v4-pro"]').trigger("mouseenter");
  expect(wrapper.find('[data-panel="hover"]').text()).toContain("DeepSeek V4 Pro");
  expect(wrapper.find('[data-panel="selected"]').classes()).toContain("hidden");
  await wrapper.get(".ma-list").trigger("mouseleave");
  vi.advanceTimersByTime(79);
  expect(wrapper.find('[data-panel="hover"]').exists()).toBe(true);
  vi.advanceTimersByTime(1);
  await flushPromises();
  expect(wrapper.find('[data-panel="hover"]').exists()).toBe(false);
});

it("shows a placeholder panel only when asked, so the list width does not change on selection", async () => {
  const wrapper = mountPicker({ selected: null, placeholder: "选择一个模型查看详情", hoverDetail: false });
  expect(wrapper.get('[data-panel="empty"]').text()).toBe("选择一个模型查看详情");
  await wrapper.setProps({ selected: "small" });
  expect(wrapper.find('[data-panel="empty"]').exists()).toBe(false);
  expect(wrapper.find('[data-panel="selected"]').exists()).toBe(true);
});

it("uses the shared picker for model-page selection, references, and detail actions", async () => {
  const raw = configFixture();
  raw.models.push({ id: "spare", context_limit: 262144, output_limit: 8192, thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false } as any);
  raw.providers[0].models.push({ model: "spare" } as any);
  const wrapper = mount(Models, { props: { document: decodeConfig(raw), disabled: false } });
  wrappers.push(wrapper);
  expect(wrapper.find(".ma-side").exists()).toBe(false);
  expect(wrapper.find(".ma-title").exists()).toBe(false);
  // One grey secondary item and one right-hand slot; only an unused model is marked.
  expect(wrapper.get('[data-model-row="small"] .ma-meta').text()).toBe("a · b 等 3 个");
  expect(wrapper.get('[data-model-row="small"] .ma-end').text()).toBe("50K");
  expect(wrapper.find('[data-model-row="small"] [data-model-unused]').exists()).toBe(false);
  expect(wrapper.get('[data-model-row="spare"] .ma-end').text()).toBe("未使用256K");
  expect(wrapper.find("[data-edit-model]").exists()).toBe(false);
  await wrapper.get('[data-model-row="small"]').trigger("click");
  expect(wrapper.find(".ma-side").exists()).toBe(true);
  expect(wrapper.get('[data-panel="selected"]').text()).toContain("50,000");
  expect(wrapper.get('[data-panel="selected"]').text()).toContain("提供商a、b、c");
  expect(wrapper.get('[data-panel="selected"]').text()).toContain("路由build");
  expect(wrapper.get('[data-delete-model="small"]').attributes("disabled")).toBeDefined();
  expect(wrapper.get('[data-delete-model="small"]').attributes("title")).toContain("仍被提供商或路由引用");
  await wrapper.get('[data-edit-model="small"]').trigger("click");
  expect(wrapper.emitted("edit")?.[0]).toEqual(["small"]);
});
