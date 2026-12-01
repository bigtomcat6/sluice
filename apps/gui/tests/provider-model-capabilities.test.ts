// @vitest-environment jsdom
// Provider-details capability chips and the keyboard/portal popover. No network
// or real user configuration: the snapshot fixture is synthetic.
import { expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import { nextTick } from "vue";
import ProviderModelCapabilities from "../src/components/ProviderModelCapabilities.vue";
import { decodeSnapshot } from "../src/control/api/decode";
import type { ModelConfig } from "../src/control/api/schema";
import { hotSnapshotFixture } from "./control/test-fixtures";

const baseModel = { model: "m", upstream: "vendor/m" };

type SnapshotCapabilities = NonNullable<ModelConfig["capabilities"]>;
function snapshotModel(capabilities?: Partial<SnapshotCapabilities>): ModelConfig {
  return { id: "m", upstream: "vendor/m", context_limit: 1000, output_limit: 100, ...(capabilities ? { capabilities: { tools: false, images: false, reasoning: false, image_upstream: null, input_modalities: null, output_modalities: null, ...capabilities } } : {}) };
}

it("shows at most two icon chips and collapses the rest into +N", async () => {
  const model = mount(ProviderModelCapabilities, {
    props: {
      model: baseModel,
      snapshotModel: snapshotModel({
        tools: true, images: true, reasoning: true,
        image_upstream: true,
        input_modalities: ["text", "image", "video"],
        output_modalities: ["text", "audio", "pdf"],
        refreshed_at: "2026-11-24T10:00:00Z",
      }),
    },
  });
  expect(model.findAll("[data-capability-chip]").map(node => node.attributes("data-capability-chip"))).toEqual(["video", "audio"]);
  expect(model.get("[data-capability-more]").text()).toBe("+5");
  expect(model.get("[data-capability-chip='video']").classes()).toContain("muted");
});

it("opens a portal popover with every row, image provenance and grayed non-forwarded capabilities", async () => {
  const model = mount(ProviderModelCapabilities, {
    attachTo: document.body,
    props: {
      model: baseModel,
      snapshotModel: snapshotModel({
        tools: true, images: true, reasoning: true,
        image_upstream: true,
        input_modalities: ["text", "image", "video"],
        output_modalities: ["text", "audio", "pdf"],
        refreshed_at: "2026-11-24T10:00:00Z",
        failed_at: "2026-11-24T11:00:00Z",
        refresh_error: "HTTP 401",
      }),
    },
  });
  await model.get("[data-capability-cell]").trigger("focus");
  await nextTick();
  const popover = document.body.querySelector("[data-capability-popover]") as HTMLElement;
  expect(popover).toBeTruthy();
  const rows = [...popover.querySelectorAll("[data-capability-row]")].map(row => row.getAttribute("data-capability-row"));
  expect(rows).toEqual(["video", "audio", "reasoning", "image", "pdf", "tools", "text"]);
  expect(popover.textContent).toContain("上游支持，router 暂不转发");
  const image = popover.querySelector("[data-capability-row='image']") as HTMLElement;
  expect(image.textContent).toContain("当前图片声明：支持（不代表路由可转发）");
  expect(image.textContent).toContain("你的设置：跟随上游");
  expect(image.textContent).toContain("上游结果：支持");
  expect(image.textContent).toContain("来源：上游模型列表");
  expect(image.textContent).toContain("2026-11-24T10:00:00Z");
  expect(image.textContent).toContain("上次刷新失败");
  expect(image.textContent).toContain("HTTP 401");
  expect(image.textContent).toContain("沿用上次结果");
  popover.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
  await nextTick();
  expect(document.body.querySelector("[data-capability-popover]")).toBeNull();
  model.unmount();
});

it("shows runtime image refusals only as display evidence with the first instant", async () => {
  const model = mount(ProviderModelCapabilities, {
    attachTo: document.body,
    props: {
      model: baseModel,
      snapshotModel: snapshotModel({ tools: true, images: true, image_upstream: true, input_modalities: ["text", "image"] }),
      runtimeRefusedAt: "2026-11-24T12:34:56.789Z",
    },
  });
  await model.get("[data-capability-cell]").trigger("focus");
  await nextTick();
  const image = document.body.querySelector("[data-capability-row='image']") as HTMLElement;
  expect(image.textContent).toContain("运行时拒图：2026-11-24T12:34:56.789Z（首次，Core 本次运行）");
  // The runtime refusal never degrades the declared advertisement.
  expect(image.textContent).toContain("当前图片声明：支持");
  model.unmount();
});

it("reports restart-unknown runtime image state rather than claiming no refusal", async () => {
  const model = mount(ProviderModelCapabilities, {
    attachTo: document.body,
    props: {
      model: baseModel,
      snapshotModel: snapshotModel({ tools: true, images: true, image_upstream: true, input_modalities: ["text", "image"] }),
    },
  });
  await model.get("[data-capability-cell]").trigger("focus");
  await nextTick();
  const image = document.body.querySelector("[data-capability-row='image']") as HTMLElement;
  expect(image.textContent).toContain("运行时拒图：未知（Core 重启后不保留）");
  model.unmount();
});

it("hosts the panel inside the surrounding native dialog so it can cover and receive focus", async () => {
  const dialog = document.createElement("dialog");
  dialog.setAttribute("open", "");
  document.body.appendChild(dialog);
  const model = mount(ProviderModelCapabilities, { attachTo: dialog, props: { model: baseModel, snapshotModel: snapshotModel({ tools: true, images: true, reasoning: false }) } });
  await model.get("[data-capability-cell]").trigger("focus");
  await nextTick();
  const popover = dialog.querySelector("[data-capability-popover]") as HTMLElement;
  expect(popover).toBeTruthy();
  // A body-level portal would sit outside the dialog's top layer and be inert.
  expect(document.body.querySelector(":scope > [data-capability-popover]")).toBeNull();
  expect(popover.closest("dialog")).toBe(dialog);
  expect(popover.getAttribute("tabindex")).toBe("-1");
  popover.focus();
  expect(document.activeElement).toBe(popover);
  model.unmount();
  dialog.remove();
});

it("Escape closes only the capability panel and leaves the provider dialog open", async () => {
  const dialog = document.createElement("dialog");
  dialog.setAttribute("open", "");
  let dialogCancels = 0;
  dialog.addEventListener("cancel", () => { dialogCancels += 1; });
  document.body.appendChild(dialog);
  const model = mount(ProviderModelCapabilities, { attachTo: dialog, props: { model: baseModel, snapshotModel: snapshotModel({ tools: true, images: true, reasoning: false }) } });
  const cell = model.get("[data-capability-cell]");
  await cell.trigger("focus");
  await nextTick();
  expect(dialog.querySelector("[data-capability-popover]")).toBeTruthy();
  const escape = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
  cell.element.dispatchEvent(escape);
  await nextTick();
  expect(dialog.querySelector("[data-capability-popover]")).toBeNull();
  expect(escape.defaultPrevented).toBe(true);
  expect(dialog.open).toBe(true);
  expect(dialogCancels).toBe(0);
  expect(document.activeElement).toBe(cell.element);
  model.unmount();
  dialog.remove();
});

it("restores the trigger and closes only once when Escape repeats", async () => {
  const dialog = document.createElement("dialog");
  dialog.setAttribute("open", "");
  document.body.appendChild(dialog);
  const model = mount(ProviderModelCapabilities, { attachTo: dialog, props: { model: baseModel, snapshotModel: snapshotModel({ tools: true, images: true, reasoning: false }) } });
  const cell = model.get("[data-capability-cell]");
  await cell.trigger("click");
  await nextTick();
  expect(dialog.querySelector("[data-capability-popover]")).toBeTruthy();
  const escape = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
  cell.element.dispatchEvent(escape);
  await nextTick();
  expect(dialog.querySelector("[data-capability-popover]")).toBeNull();
  // A second Escape is no longer this component's key: the native dialog may
  // handle it as its own cancel.
  const second = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
  cell.element.dispatchEvent(second);
  expect(second.defaultPrevented).toBe(false);
  expect(cell.attributes("aria-expanded")).toBe("false");
  model.unmount();
  dialog.remove();
});

it("shows 未知 instead of an empty cell when neither the upstream nor the user supplied a capability", () => {
  const model = mount(ProviderModelCapabilities, { props: { model: baseModel, snapshotModel: snapshotModel() } });
  expect(model.get("[data-capability-chip='unknown']").text()).toContain("未知");
});

it("uses effective booleans from a same-version snapshot even when optional evidence was omitted", async () => {
  const model = mount(ProviderModelCapabilities, {
    attachTo: document.body,
    props: { model: baseModel, snapshotModel: snapshotModel({ tools: true, images: true, reasoning: false }) },
  });
  await model.get("[data-capability-cell]").trigger("focus");
  await nextTick();
  const image = document.body.querySelector("[data-capability-row='image']") as HTMLElement;
  expect(image.textContent).toContain("当前图片声明：支持");
  expect(image.textContent).toContain("上游结果：未知");
  model.unmount();
});

it("shows unknown instead of a static guess when the snapshot omits the capability object", async () => {
  const snapshotModel = decodeSnapshot(hotSnapshotFixture()).providers[0]!.models[0]!;
  const model = mount(ProviderModelCapabilities, { props: { model: { model: snapshotModel.id, upstream: snapshotModel.upstream, spec: { context_limit: 1, output_limit: 1, images: true } }, snapshotModel } });
  expect(model.get("[data-capability-chip='unknown']").text()).toContain("未知");
  await model.get("[data-capability-cell]").trigger("focus");
  await nextTick();
  const image = document.body.querySelector("[data-capability-row='image']") as HTMLElement;
  expect(image.textContent).toContain("当前图片声明：未知（当前 Core 快照未提供）");
  model.unmount();
});

it("does not display refreshed evidence for a stale upstream model ID", () => {
  const model = mount(ProviderModelCapabilities, { props: {
    model: { ...baseModel, upstream: "vendor/new" },
    snapshotModel: snapshotModel({ tools: false, images: true, reasoning: false, image_upstream: true, input_modalities: ["image"], output_modalities: null }),
  } });
  expect(model.get("[data-capability-chip='unknown']").text()).toBe("未知");
});

it("decodes only the finite modality vocabulary and rejects an echoed upstream string", () => {
  const base = hotSnapshotFixture();
  const model = { id: "deepseek", upstream: "vendor/m", context_limit: 1000, output_limit: 100 };
  const capabilities = {
    tools: true, images: true, reasoning: false,
    image_upstream: true,
    input_modalities: ["text", "image"],
    output_modalities: ["pdf"],
  };
  const decoded = decodeSnapshot({ ...base, providers: [{ ...base.providers[0]!, models: [{ ...model, capabilities }] }] });
  expect(decoded.providers[0]!.models[0]!.capabilities?.input_modalities).toEqual(["text", "image"]);

  for (const leaked of [["sk-synthetic-credential"], ["image/jpeg"], ["text", "image/png"]]) {
    // A tampered or older producer must not put provider-supplied text into the
    // WebView: the decoder accepts only the Core's finite kinds.
    expect(() => decodeSnapshot({ ...base, providers: [{ ...base.providers[0]!, models: [{ ...model, capabilities: { ...capabilities, input_modalities: leaked } }] }] })).toThrow();
  }
});
