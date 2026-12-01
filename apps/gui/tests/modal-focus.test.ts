// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { defineComponent, h, ref, type Component } from "vue";
import Masking from "../src/pages/Masking.vue";
import ConversionNote from "../src/components/routing/ConversionNote.vue";
import { decodeConfig } from "../src/control/config-client";
import { configFixture } from "./config-fixture";

const mounted: { unmount(): void }[] = [];
afterEach(async () => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
  await flushPromises();
  document.body.replaceChildren();
});

function keydown(target: EventTarget, key: string, shiftKey = false) {
  const event = new KeyboardEvent("keydown", { key, shiftKey, bubbles: true, cancelable: true });
  target.dispatchEvent(event);
  return event;
}

function maskingHarness() {
  const controller = {
    summary: ref(null),
    busy: ref(false),
    coverage: ref("complete"),
    truncated: ref(false),
    query: {},
    records: ref([]),
    message: ref(""),
    detail: ref(null),
    cursor: ref(""),
    refresh: vi.fn(),
    close: vi.fn(),
    clear: vi.fn(async () => {}),
    next: vi.fn(),
    open: vi.fn(),
  };
  const wrapper = mount(Masking, {
    props: { controller: controller as never, snapshot: null },
    attachTo: document.body,
  });
  mounted.push(wrapper);
  return { wrapper, controller };
}

async function openMasking() {
  const harness = maskingHarness();
  const opener = harness.wrapper.get<HTMLButtonElement>("[data-masking-clear]");
  opener.element.focus();
  await opener.trigger("click");
  await flushPromises();
  const dialog = document.querySelector<HTMLElement>('[aria-label="确认清空记录"]')!;
  return { ...harness, opener, dialog, buttons: Array.from(dialog.querySelectorAll("button")) };
}

const report = {
  from_version: 4,
  converted_at: "2026-11-05T01:00:00Z",
  dropped_members: {},
  unused_failover: {},
  merged_schedules: {},
  routes: { build: { route: [{ provider: "a" }], attempts: 2 } },
};
const documentFixture = decodeConfig({ ...configFixture(), conversion: report } as never);

function noteHost(options: { disabled?: boolean; inert?: boolean } = {}) {
  const open = ref(true);
  const Host = defineComponent({
    setup() {
      return () => h("section", { class: "routes-page" }, [
        h("button", {
          "data-conversion-open": "",
          disabled: options.disabled,
          onClick: () => { open.value = true; },
        }, "查看转换说明"),
        open.value
          ? h(ConversionNote as Component, {
              report: report as never,
              document: documentFixture,
              onClose: () => { open.value = false; },
            })
          : h("p", { class: "closed" }, "已关闭"),
      ]);
    },
  });
  const wrapper = mount(Host, { attachTo: document.body, global: { stubs: { transition: false } } });
  mounted.push(wrapper);
  if (options.inert) wrapper.element.setAttribute("inert", "");
  return { wrapper, open };
}

describe("Masking clear confirmation", () => {
  it("moves focus into the dialog on open and cycles Tab and Shift+Tab inside it", async () => {
    const { wrapper, dialog, buttons } = await openMasking();
    expect(document.activeElement).toBe(dialog);
    expect(buttons.map(button => button.textContent)).toEqual(["确认清空", "取消"]);

    await wrapper.get('[aria-label="确认清空记录"]').trigger("keydown", { key: "Tab" });
    expect(document.activeElement).toBe(buttons[0]);
    await wrapper.get('[aria-label="确认清空记录"]').trigger("keydown", { key: "Tab" });
    expect(document.activeElement).toBe(buttons[1]);
    await wrapper.get('[aria-label="确认清空记录"]').trigger("keydown", { key: "Tab" });
    expect(document.activeElement).toBe(buttons[0]);

    await wrapper.get('[aria-label="确认清空记录"]').trigger("keydown", { key: "Tab", shiftKey: true });
    expect(document.activeElement).toBe(buttons[1]);
    await wrapper.get('[aria-label="确认清空记录"]').trigger("keydown", { key: "Tab", shiftKey: true });
    expect(document.activeElement).toBe(buttons[0]);
  });

  it("brings Tab and Shift+Tab back into the dialog when focus was lost to the body", async () => {
    const { dialog, buttons } = await openMasking();
    (document.activeElement as HTMLElement | null)?.blur();
    expect(document.activeElement).toBe(document.body);

    const forward = keydown(document.body, "Tab");
    expect(forward.defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(buttons[0]);

    (document.activeElement as HTMLElement | null)?.blur();
    expect(document.activeElement).toBe(document.body);
    const backward = keydown(document.body, "Tab", true);
    expect(backward.defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(buttons[1]);

    expect(dialog.isConnected).toBe(true);
  });

  it("closes on Escape without clearing, and restores focus to the opener", async () => {
    const { opener, dialog, controller } = await openMasking();
    keydown(document.body, "Escape");
    await flushPromises();

    expect(document.querySelector('[aria-label="确认清空记录"]')).toBeNull();
    expect(controller.clear).not.toHaveBeenCalled();
    expect(document.activeElement).toBe(opener.element);
    expect(dialog.isConnected).toBe(false);
  });

  it("restores focus to the opener after cancel and after confirm", async () => {
    const cancelled = await openMasking();
    (cancelled.buttons.find(button => button.textContent === "取消") as HTMLButtonElement).click();
    await flushPromises();
    expect(cancelled.controller.clear).not.toHaveBeenCalled();
    expect(document.activeElement).toBe(cancelled.opener.element);

    const confirmed = await openMasking();
    const confirm = confirmed.buttons.find(button => button.textContent === "确认清空") as HTMLButtonElement;
    confirm.click();
    await flushPromises();
    expect(confirmed.controller.clear).toHaveBeenCalledTimes(1);
    expect(document.activeElement).toBe(confirmed.opener.element);
  });

  it("restores the opener captured from the click even when the browser did not focus it", async () => {
    const { wrapper, controller } = maskingHarness();
    const opener = wrapper.get<HTMLButtonElement>("[data-masking-clear]");
    await opener.trigger("click");
    await flushPromises();
    expect(document.activeElement).not.toBe(opener.element);

    const cancel = Array.from(document.querySelectorAll<HTMLButtonElement>('[aria-label="确认清空记录"] button'))
      .find(button => button.textContent === "取消")!;
    cancel.click();
    await flushPromises();
    expect(controller.clear).not.toHaveBeenCalled();
    expect(document.activeElement).toBe(opener.element);
  });

  it("falls back to the page container when the opener is disabled", async () => {
    const { wrapper, controller, buttons } = await openMasking();
    await wrapper.setProps({ disabled: true });
    (buttons.find(button => button.textContent === "取消") as HTMLButtonElement).click();
    await flushPromises();

    expect(controller.clear).not.toHaveBeenCalled();
    expect(document.activeElement).toBe(wrapper.get(".masking-page").element);
    expect(document.activeElement).not.toBe(document.body);
  });

  it.each(["disabled", "disconnected"] as const)(
    "restores the page, not an unrelated control, when the captured opener is %s",
    async broken => {
      const { wrapper, controller } = maskingHarness();
      const opener = wrapper.get<HTMLButtonElement>("[data-masking-clear]");
      const unrelated = document.createElement("button");
      unrelated.textContent = "无关按钮";
      document.body.prepend(unrelated);
      unrelated.focus();
      expect(document.activeElement).toBe(unrelated);

      opener.element.dispatchEvent(new MouseEvent("click", { bubbles: true }));
      await flushPromises();
      expect(document.activeElement).toBe(document.querySelector('[aria-label="确认清空记录"]'));

      if (broken === "disabled") await wrapper.setProps({ disabled: true });
      else opener.element.remove();
      const cancel = Array.from(document.querySelectorAll<HTMLButtonElement>('[aria-label="确认清空记录"] button'))
        .find(button => button.textContent === "取消")!;
      cancel.click();
      await flushPromises();

      expect(controller.clear).not.toHaveBeenCalled();
      expect(document.activeElement).toBe(wrapper.get(".masking-page").element);
      expect(document.activeElement).not.toBe(unrelated);
    },
  );

  it("does not trap keys while an upper modal has put it in an inert subtree", async () => {
    const { wrapper, dialog, controller } = await openMasking();
    const page = wrapper.get(".masking-page").element;
    page.setAttribute("inert", "");
    (document.activeElement as HTMLElement | null)?.blur();
    expect(document.activeElement).toBe(document.body);

    keydown(document.body, "Tab");
    expect(document.activeElement).toBe(document.body);
    keydown(document.body, "Escape");
    await flushPromises();

    expect(dialog.isConnected).toBe(true);
    expect(controller.clear).not.toHaveBeenCalled();
    page.removeAttribute("inert");
  });
});

describe("conversion report", () => {
  it("focuses its close action on open and traps Tab and Shift+Tab there", async () => {
    noteHost();
    await flushPromises();
    const close = document.querySelector<HTMLElement>("[data-conversion-close]")!;
    expect(document.activeElement).toBe(close);

    const forward = keydown(close, "Tab");
    expect(forward.defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(close);

    const backward = keydown(close, "Tab", true);
    expect(backward.defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(close);
  });

  it("pulls focus back when Tab arrives from outside the report", async () => {
    noteHost();
    await flushPromises();
    const close = document.querySelector<HTMLElement>("[data-conversion-close]")!;
    close.blur();
    expect(document.activeElement).toBe(document.body);

    const forward = keydown(document.body, "Tab");
    expect(forward.defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(close);

    const outside = document.createElement("button");
    document.body.append(outside);
    outside.focus();
    const backward = keydown(outside, "Tab", true);
    expect(backward.defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(close);
  });

  it("closes on Escape and restores focus to the conversion opener after automatic display", async () => {
    const { wrapper } = noteHost();
    await flushPromises();
    const opener = wrapper.get<HTMLButtonElement>("[data-conversion-open]");
    expect(document.activeElement).not.toBe(opener.element);

    keydown(document.body, "Escape");
    await flushPromises();
    expect(document.querySelector("[data-conversion-note]")).toBeNull();
    expect(document.activeElement).toBe(opener.element);
  });

  it("restores focus to the conversion opener after cancel", async () => {
    const cancelled = noteHost();
    await flushPromises();
    document.querySelector<HTMLElement>(".cn-mask")!.click();
    await flushPromises();
    expect(cancelled.open.value).toBe(false);
    expect(document.activeElement).toBe(cancelled.wrapper.get("[data-conversion-open]").element);
  });

  it("restores focus to the conversion opener after confirm", async () => {
    const confirmed = noteHost();
    await flushPromises();
    document.querySelector<HTMLElement>("[data-conversion-close]")!.click();
    await flushPromises();
    expect(confirmed.open.value).toBe(false);
    expect(document.activeElement).toBe(confirmed.wrapper.get("[data-conversion-open]").element);
  });

  it("falls back to the page container when the conversion opener is unavailable", async () => {
    const { wrapper } = noteHost({ disabled: true });
    await flushPromises();
    document.querySelector<HTMLElement>("[data-conversion-close]")!.click();
    await flushPromises();

    expect(document.activeElement).toBe(wrapper.get("section.routes-page").element);
    expect(document.activeElement).not.toBe(document.body);
  });

  it.each(["disabled", "disconnected"] as const)(
    "restores the page, not an unrelated control, when the conversion opener is %s",
    async broken => {
      const unrelated = document.createElement("button");
      unrelated.textContent = "无关按钮";
      document.body.prepend(unrelated);
      unrelated.focus();
      const { wrapper } = noteHost({ disabled: broken === "disabled" });
      await flushPromises();
      expect(document.activeElement).toBe(document.querySelector("[data-conversion-close]"));

      if (broken === "disconnected") wrapper.get("[data-conversion-open]").element.remove();
      document.querySelector<HTMLElement>("[data-conversion-close]")!.click();
      await flushPromises();

      expect(document.activeElement).toBe(wrapper.get("section.routes-page").element);
      expect(document.activeElement).not.toBe(unrelated);
    },
  );

  it("does not trap keys while an upper modal has put it in an inert subtree", async () => {
    const { wrapper } = noteHost({ inert: true });
    await flushPromises();
    const close = document.querySelector<HTMLElement>("[data-conversion-close]")!;
    close.blur();
    expect(document.activeElement).toBe(document.body);

    keydown(document.body, "Tab");
    expect(document.activeElement).toBe(document.body);
    keydown(document.body, "Escape");
    await flushPromises();

    expect(wrapper.find("[data-conversion-note]").exists()).toBe(true);
    wrapper.element.removeAttribute("inert");
  });
});
