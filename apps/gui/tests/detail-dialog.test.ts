// @vitest-environment jsdom
// The native dialog is unavailable in jsdom; these stubs model the two calls
// the component relies on and the close event the browser queues afterwards.
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { defineComponent, h, nextTick, type VNode } from "vue";
import DetailDialog from "../src/components/DetailDialog.vue";

let showModal: Mock;
let close: Mock;
let originalShowModal: PropertyDescriptor | undefined;
let originalClose: PropertyDescriptor | undefined;

function installDialogApi(options: { focusOnShow?: boolean } = {}) {
  const proto = HTMLDialogElement.prototype;
  originalShowModal = Object.getOwnPropertyDescriptor(proto, "showModal");
  originalClose = Object.getOwnPropertyDescriptor(proto, "close");
  const focusOnShow = options.focusOnShow ?? true;
  showModal = vi.fn(function (this: HTMLDialogElement) {
    if (this.open) throw new DOMException("The dialog is already open.", "InvalidStateError");
    this.setAttribute("open", "");
    if (focusOnShow) {
      this.querySelector<HTMLElement>('button:not(:disabled), [href], input:not(:disabled), select:not(:disabled), textarea:not(:disabled), [tabindex]:not([tabindex="-1"])')?.focus();
    }
  });
  close = vi.fn(function (this: HTMLDialogElement) {
    if (!this.open) return;
    this.removeAttribute("open");
    queueMicrotask(() => { this.dispatchEvent(new Event("close")); });
  });
  Object.defineProperty(proto, "showModal", { configurable: true, writable: true, value: showModal });
  Object.defineProperty(proto, "close", { configurable: true, writable: true, value: close });
}

function restoreDialogApi() {
  const proto = HTMLDialogElement.prototype;
  if (originalShowModal) Object.defineProperty(proto, "showModal", originalShowModal);
  else Reflect.deleteProperty(proto, "showModal");
  if (originalClose) Object.defineProperty(proto, "close", originalClose);
  else Reflect.deleteProperty(proto, "close");
  originalShowModal = originalClose = undefined;
}

type Slot = () => VNode | string | null;
interface MountOptions {
  open?: boolean;
  title?: string;
  opener?: HTMLElement | null;
  beforeClose?: () => boolean;
  closeLabel?: string;
  slots?: Record<string, Slot>;
  attrs?: Record<string, string>;
}

const wrappers: ReturnType<typeof mount>[] = [];

function mountDialog(options: MountOptions = {}) {
  const wrapper = mount(DetailDialog, {
    props: {
      open: options.open ?? false,
      title: options.title ?? "Go 账户",
      opener: options.opener ?? null,
      beforeClose: options.beforeClose,
      closeLabel: options.closeLabel,
    },
    slots: options.slots ?? { default: () => h("p", { class: "test-body" }, "正文") },
    attrs: options.attrs,
    attachTo: document.body,
  });
  wrappers.push(wrapper);
  return wrapper;
}

function openedDialog(options: Omit<MountOptions, "open"> = {}) {
  return mountDialog({ ...options, open: true });
}

function makeOpener() {
  const opener = document.createElement("button");
  opener.type = "button";
  opener.textContent = "打开";
  document.body.append(opener);
  opener.focus();
  return opener;
}

function unmountOne(wrapper: ReturnType<typeof mount>) {
  const index = wrappers.indexOf(wrapper);
  if (index >= 0) wrappers.splice(index, 1);
  wrapper.unmount();
}

beforeEach(() => installDialogApi());
afterEach(async () => {
  for (const wrapper of wrappers.splice(0)) wrapper.unmount();
  await flushPromises();
  restoreDialogApi();
  document.body.replaceChildren();
  vi.restoreAllMocks();
});

describe("DetailDialog frame", () => {
  it("renders one labelled heading and forwards hooks to the native dialog", async () => {
    const opener = makeOpener();
    const wrapper = openedDialog({
      opener,
      closeLabel: "关闭提供商详情",
      slots: {
        icon: () => h("span", { class: "test-icon" }, "I"),
        subtitle: () => h("span", { class: "test-subtitle" }, "服务类型 · 凭据"),
        actions: () => h("button", { class: "test-action", type: "button" }, "刷新"),
        default: () => h("p", { class: "test-body" }, "正文"),
        footer: () => h("button", { class: "test-footer", type: "button" }, "删除提供商…"),
      },
      attrs: { class: "provider-details-dialog", "data-provider-detail-dialog": "", "aria-describedby": "provider-hint" },
    });
    await flushPromises();

    const dialog = wrapper.get("dialog");
    expect(dialog.attributes("open")).toBeDefined();
    expect(dialog.classes()).toEqual(expect.arrayContaining(["detail-dialog", "provider-details-dialog"]));
    expect(dialog.attributes("data-provider-detail-dialog")).toBe("");
    expect(dialog.attributes("aria-describedby")).toBe("provider-hint");
    expect(dialog.attributes("tabindex")).toBe("-1");
    expect(dialog.attributes("aria-modal")).toBeUndefined();

    const heading = dialog.get("h2");
    expect(heading.text()).toBe("Go 账户");
    expect(heading.attributes("id")).toBeTruthy();
    expect(dialog.attributes("aria-labelledby")).toBe(heading.attributes("id"));
    expect(dialog.findAll("h2")).toHaveLength(1);

    expect(dialog.get(".detail-dialog-icon .test-icon").text()).toBe("I");
    expect(dialog.get(".detail-dialog-subtitle .test-subtitle").text()).toBe("服务类型 · 凭据");
    expect(dialog.get(".detail-dialog-actions .test-action").text()).toBe("刷新");
    expect(dialog.get(".detail-dialog-body .test-body").text()).toBe("正文");
    expect(dialog.get(".detail-dialog-footer .test-footer").text()).toBe("删除提供商…");
    expect(dialog.get(".detail-dialog-close").attributes("aria-label")).toBe("关闭提供商详情");

    const actions = dialog.get(".detail-dialog-actions").element;
    const closeButton = dialog.get(".detail-dialog-close").element;
    expect(actions.compareDocumentPosition(closeButton) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    const body = dialog.get(".detail-dialog-body").element;
    const footer = dialog.get(".detail-dialog-footer").element;
    expect(body.compareDocumentPosition(footer) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(showModal).toHaveBeenCalledTimes(1);
  });

  it("stays closed until the caller sets open", async () => {
    const wrapper = mountDialog();
    await flushPromises();
    expect(wrapper.get("dialog").attributes("open")).toBeUndefined();
    expect(showModal).not.toHaveBeenCalled();
  });

  it("keeps optional slots out when they are not supplied", async () => {
    const wrapper = openedDialog();
    await flushPromises();
    const dialog = wrapper.get("dialog");
    expect(dialog.get(".detail-dialog-body .test-body").text()).toBe("正文");
    expect(dialog.find(".detail-dialog-icon").exists()).toBe(false);
    expect(dialog.find(".detail-dialog-subtitle").exists()).toBe(false);
    expect(dialog.find(".detail-dialog-footer").exists()).toBe(false);
    expect(dialog.get(".detail-dialog-close").attributes("aria-label")).toBe("关闭");
  });

  it("uses a unique heading label for each instance", async () => {
    const Host = defineComponent({
      setup: () => () => h("div", [
        h(DetailDialog, { open: true, title: "A" }),
        h(DetailDialog, { open: true, title: "B" }),
      ]),
    });
    const wrapper = mount(Host, { attachTo: document.body });
    wrappers.push(wrapper);
    await flushPromises();
    const dialogs = wrapper.findAll("dialog");
    expect(dialogs).toHaveLength(2);
    const ids = dialogs.map(dialog => dialog.attributes("aria-labelledby"));
    expect(ids[0]).toBeTruthy();
    expect(ids[1]).toBeTruthy();
    expect(ids[0]).not.toBe(ids[1]);
    dialogs.forEach((dialog, index) => {
      expect(dialog.get("h2").attributes("id")).toBe(ids[index]);
    });
  });
});

describe("DetailDialog close requests", () => {
  it("asks beforeClose from the close button and emits once, only when approved", async () => {
    const refused = vi.fn(() => false);
    const blocked = openedDialog({ beforeClose: refused });
    await flushPromises();
    await blocked.get(".detail-dialog-close").trigger("click");
    expect(refused).toHaveBeenCalledTimes(1);
    expect(blocked.emitted("close")).toBeUndefined();
    expect(blocked.get("dialog").attributes("open")).toBeDefined();

    const approved = vi.fn(() => true);
    const allowed = openedDialog({ beforeClose: approved });
    await flushPromises();
    await allowed.get(".detail-dialog-close").trigger("click");
    expect(approved).toHaveBeenCalledTimes(1);
    expect(allowed.emitted("close")).toHaveLength(1);
    // The caller owns `open`; the control must not close itself behind its back.
    expect(allowed.get("dialog").attributes("open")).toBeDefined();
  });

  it("prevents native cancel, asks beforeClose, and restores only on approval", async () => {
    const refused = vi.fn(() => false);
    const blocked = openedDialog({ beforeClose: refused });
    await flushPromises();
    const blockedCancel = new Event("cancel", { cancelable: true });
    blocked.get("dialog").element.dispatchEvent(blockedCancel);
    await flushPromises();
    expect(blockedCancel.defaultPrevented).toBe(true);
    expect(refused).toHaveBeenCalledTimes(1);
    expect(blocked.emitted("close")).toBeUndefined();
    expect(blocked.get("dialog").attributes("open")).toBeDefined();

    const approved = vi.fn(() => true);
    const allowed = openedDialog({ beforeClose: approved });
    await flushPromises();
    const allowedCancel = new Event("cancel", { cancelable: true });
    allowed.get("dialog").element.dispatchEvent(allowedCancel);
    await flushPromises();
    expect(allowedCancel.defaultPrevented).toBe(true);
    expect(approved).toHaveBeenCalledTimes(1);
    expect(allowed.emitted("close")).toHaveLength(1);
    expect(allowed.get("dialog").attributes("open")).toBeDefined();
  });

  it("treats light dismissal as a backdrop press, not a click that started inside", async () => {
    const beforeClose = vi.fn(() => true);
    const wrapper = openedDialog({ beforeClose, slots: { default: () => h("p", { class: "inside" }, "正文") } });
    await flushPromises();
    const dialog = wrapper.get("dialog");
    const inside = wrapper.get(".inside");

    // A keyboard activation reaches the dialog with detail 0 and must not dismiss.
    dialog.element.dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 0 }));
    await flushPromises();
    expect(beforeClose).not.toHaveBeenCalled();
    expect(wrapper.emitted("close")).toBeUndefined();

    await inside.trigger("pointerdown");
    await inside.trigger("click");
    expect(beforeClose).not.toHaveBeenCalled();
    expect(wrapper.emitted("close")).toBeUndefined();

    // Selecting text inside and releasing over the backdrop must not dismiss.
    await inside.trigger("pointerdown");
    dialog.element.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    await flushPromises();
    expect(beforeClose).not.toHaveBeenCalled();
    expect(wrapper.emitted("close")).toBeUndefined();

    dialog.element.dispatchEvent(new MouseEvent("pointerdown", { bubbles: true }));
    dialog.element.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    await flushPromises();
    expect(beforeClose).toHaveBeenCalledTimes(1);
    expect(wrapper.emitted("close")).toHaveLength(1);
  });

  it("does not ask beforeClose when the parent closes or removes the dialog", async () => {
    const parentCloses = vi.fn(() => true);
    const opener = makeOpener();
    const wrapper = mountDialog({ opener, beforeClose: parentCloses });
    await flushPromises();
    await wrapper.setProps({ open: true });
    await flushPromises();
    await wrapper.setProps({ open: false });
    await flushPromises();
    expect(parentCloses).not.toHaveBeenCalled();
    expect(wrapper.emitted("close")).toBeUndefined();

    const removed = vi.fn(() => true);
    const removedWrapper = openedDialog({ beforeClose: removed });
    await flushPromises();
    unmountOne(removedWrapper);
    await flushPromises();
    expect(removed).not.toHaveBeenCalled();
  });
});

describe("DetailDialog focus", () => {
  it("moves focus inside on open and returns it to the supplied opener on a parent close", async () => {
    const opener = makeOpener();
    const wrapper = mountDialog({ opener });
    await flushPromises();
    await wrapper.setProps({ open: true });
    await flushPromises();
    expect(showModal).toHaveBeenCalledTimes(1);
    // The frame owns the initial focus, not the first action button: a pointer
    // open must not ring 编辑, while keyboard navigation starts from the dialog.
    expect(document.activeElement).toBe(wrapper.get("dialog").element);

    await wrapper.setProps({ open: false });
    await flushPromises();
    expect(wrapper.get("dialog").attributes("open")).toBeUndefined();
    expect(close).toHaveBeenCalledTimes(1);
    expect(document.activeElement).toBe(opener);
  });

  it("captures the active element when no opener is supplied", async () => {
    const opener = makeOpener();
    const wrapper = mountDialog();
    await flushPromises();
    await wrapper.setProps({ open: true });
    await flushPromises();
    await wrapper.setProps({ open: false });
    await flushPromises();
    expect(document.activeElement).toBe(opener);
  });

  it("returns to the latest opener when a reused dialog switches rows", async () => {
    const first = makeOpener();
    const second = makeOpener();
    const wrapper = mountDialog({ opener: first });
    await flushPromises();
    await wrapper.setProps({ open: true });
    await flushPromises();
    await wrapper.setProps({ opener: second });
    await flushPromises();
    await wrapper.setProps({ open: false });
    await flushPromises();
    expect(document.activeElement).toBe(second);
  });

  it("returns focus to the opener when the open dialog is removed", async () => {
    const opener = makeOpener();
    const wrapper = openedDialog({ opener });
    await flushPromises();
    expect(document.activeElement).toBe(wrapper.get("dialog").element);
    unmountOne(wrapper);
    await flushPromises();
    expect(close).toHaveBeenCalledTimes(1);
    expect(document.activeElement).toBe(opener);
  });

  it("focuses the dialog itself when the native modal cannot move focus", async () => {
    restoreDialogApi();
    installDialogApi({ focusOnShow: false });
    const opener = makeOpener();
    const wrapper = openedDialog({ opener });
    await flushPromises();
    expect(document.activeElement).toBe(wrapper.get("dialog").element);
  });
});

describe("DetailDialog native fallback and sync", () => {
  it("falls back to the open attribute when showModal is unavailable", async () => {
    Reflect.deleteProperty(HTMLDialogElement.prototype, "showModal");
    Reflect.deleteProperty(HTMLDialogElement.prototype, "close");
    const opener = makeOpener();
    const wrapper = openedDialog({ opener });
    await flushPromises();
    const dialog = wrapper.get("dialog");
    expect(dialog.attributes("open")).toBeDefined();
    expect(document.activeElement).toBe(dialog.element);

    await wrapper.setProps({ open: false });
    await flushPromises();
    expect(dialog.attributes("open")).toBeUndefined();
    expect(document.activeElement).toBe(opener);
  });

  it("syncs a native close that did not go through the component", async () => {
    const opener = makeOpener();
    const wrapper = openedDialog({ opener });
    await flushPromises();
    (wrapper.get("dialog").element as HTMLDialogElement).close();
    await nextTick();
    await flushPromises();
    expect(wrapper.emitted("close")).toHaveLength(1);
    expect(document.activeElement).toBe(opener);
  });
});
