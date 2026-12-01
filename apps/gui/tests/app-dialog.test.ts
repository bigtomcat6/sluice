// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi, type Mock } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { h, ref, type Component } from "vue";
import AppDialog from "../src/components/AppDialog.vue";
import ConfigEditor from "../src/components/ConfigEditor.vue";
import { DUR, notePress, takePress } from "../src/motion";
import type { ConfigDocument } from "../src/control/config-client";
import { configFixture } from "./config-fixture";

type Fake = {
  el: Element;
  frames: Keyframe[];
  options: KeyframeAnimationOptions;
  playState: "running" | "idle" | "finished";
  finished: Promise<void>;
  commitStyles: Mock<() => void>;
  cancel: Mock<() => void>;
  settle: () => void;
};

let created: Fake[] = [];
let animate: Mock<(this: Element, frames: Keyframe[], options: KeyframeAnimationOptions) => Animation>;

// jsdom has no Web Animations. The fakes are kept in creation order so a test
// can separate the opening's animations from later ones, and behave as the real
// ones do here: finish resolves, cancel rejects a running one, and only a
// fill: forwards animation stays "relevant" after it finishes.
function installAnimation() {
  animate = vi.fn<(this: Element, frames: Keyframe[], options: KeyframeAnimationOptions) => Animation>(function (this: Element, frames, options) {
    let resolve!: () => void;
    let reject!: (reason: unknown) => void;
    const finished = new Promise<void>((ok, no) => { resolve = ok; reject = no; });
    const fake: Fake = {
      el: this,
      frames,
      options,
      playState: "running",
      finished,
      commitStyles: vi.fn<() => void>(),
      cancel: vi.fn<() => void>(() => {
        if (fake.playState === "running") reject(new DOMException("The operation was aborted.", "AbortError"));
        fake.playState = "idle";
      }),
      settle: () => {
        if (fake.playState !== "running") return;
        fake.playState = "finished";
        resolve();
      },
    };
    created.push(fake);
    return fake as unknown as Animation;
  });
  (Element.prototype as unknown as { animate: typeof animate }).animate = animate;
  Object.defineProperty(Element.prototype, "getAnimations", {
    configurable: true,
    value(this: Element, options?: GetAnimationsOptions) {
      return created.filter(fake =>
        fake.playState !== "idle"
        && (fake.playState === "running" || fake.options.fill === "forwards")
        && (options?.subtree ? this.contains(fake.el) : fake.el === this));
    },
  });
}

const wrappers: { unmount(): void }[] = [];
// The slot follows `kind` the way App's modalKind does: it renders nothing when
// there is no kind, so the leave has to keep the old contents itself.
function mountDialog(options: { open?: boolean; cardClass?: string; attrs?: Record<string, unknown> } = {}) {
  const kind = ref("core");
  const wrapper = mount(AppDialog as Component, {
    props: { open: options.open ?? false, kind: kind.value, label: `dialog-${kind.value}`, cardClass: options.cardClass },
    attrs: options.attrs,
    slots: { default: () => kind.value ? h("p", { class: "body" }, `body ${kind.value}`) : null },
    attachTo: document.body,
    global: { stubs: { transition: false } },
  });
  wrappers.push(wrapper);
  return { wrapper, kind };
}

const veil = () => document.querySelector<HTMLElement>(".modal-backdrop");
const card = () => document.querySelector<HTMLElement>(".confirmation.card");

afterEach(() => {
  for (const wrapper of wrappers.splice(0)) wrapper.unmount();
  for (const fake of created) fake.cancel();
  created = [];
  takePress();
  document.body.replaceChildren();
  delete document.documentElement.dataset.motion;
  delete (Element.prototype as Partial<Element>).animate;
  delete (Element.prototype as Partial<Element>).getAnimations;
  vi.restoreAllMocks();
});

describe("AppDialog", () => {
  it("grows out of the press it was opened from and folds back into it", async () => {
    installAnimation();
    vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
      // The pressed button, then the card it grows into.
      return this.classList.contains("card") ? new DOMRect(100, 100, 600, 400) : new DOMRect(10, 10, 80, 24);
    });
    const { wrapper } = mountDialog();
    const trigger = document.createElement("button");
    document.body.append(trigger);
    notePress({ target: trigger } as unknown as Event);

    await wrapper.setProps({ open: true });
    await flushPromises();
    const veilEl = veil()!;
    const cardEl = card()!;
    expect(veilEl.hasAttribute("inert")).toBe(false);
    expect(cardEl.getAttribute("role")).toBe("dialog");
    expect(cardEl.getAttribute("aria-modal")).toBe("true");
    expect(cardEl.getAttribute("aria-label")).toBe("dialog-core");
    expect(cardEl.getAttribute("tabindex")).toBe("-1");
    expect(cardEl.textContent).toBe("body core");

    // Opening only: the veil fades in, the card morphs from the press and
    // fades — it does not also run the kind swap.
    expect(created.map(fake => fake.el)).toEqual([veilEl, cardEl, cardEl]);
    expect(created.map(fake => fake.options.duration)).toEqual([DUR[2], DUR[4], DUR[1]]);
    expect(created[0]!.frames).toEqual([{ backgroundColor: "rgba(0, 0, 0, 0)", offset: 0 }]);
    expect(created[1]!.frames[0]).toMatchObject({ transform: "translate(-350px, -278px) scale(0.3)" });
    expect(String((created[1]!.frames[0] as Keyframe).clipPath)).toContain("inset(");
    expect(created[1]!.frames[1]).toEqual({ transform: "none", clipPath: "inset(-100px round 14px)" });

    const before = created.length;
    await wrapper.setProps({ open: false, kind: null });
    await flushPromises();
    // Vue keeps the old contents on screen while the leave runs; the wrapper's
    // own root is already the v-if comment, so read the real DOM.
    expect(veil()!.classList.contains("leaving")).toBe(true);
    expect(veil()!.getAttribute("inert")).toBe("");
    expect(card()!.textContent).toBe("body core");

    const fold = created.slice(before);
    expect(fold.map(fake => fake.el)).toEqual([veilEl, cardEl, cardEl]);
    for (const fake of fold) {
      expect(fake.options.fill).toBe("forwards");
      expect(fake.options.duration).toBe(DUR[3]);
    }
    // It folds back into the stored press, not into wherever the card ended up.
    expect(fold[1]!.frames[0]).toEqual({ transform: "none", clipPath: "inset(-100px round 14px)" });
    expect(fold[1]!.frames.at(-1)).toEqual(created[1]!.frames[0]);

    for (const fake of fold) fake.settle();
    await flushPromises();
    // The query is gone; the nodes it held are detached.
    expect(veil()).toBeNull();
    expect(veilEl.isConnected).toBe(false);
    expect(cardEl.isConnected).toBe(false);
  });

  it("keeps the contents, label and card class mounted until the leave ends", async () => {
    installAnimation();
    const { wrapper, kind } = mountDialog({ cardClass: "import-modal" });
    await wrapper.setProps({ open: true });
    await flushPromises();
    const veilEl = veil()!;
    const cardEl = card()!;
    expect(cardEl.getAttribute("aria-label")).toBe("dialog-core");
    expect(cardEl.classList).toContain("import-modal");

    // App drops both the kind and the import class on close, but the frame on
    // screen must keep what it showed while it folds away.
    kind.value = "";
    await wrapper.setProps({ open: false, kind: null, label: "dialog-none", cardClass: undefined });
    await flushPromises();
    expect(veil()).toBe(veilEl);
    expect(card()).toBe(cardEl);
    expect(cardEl.textContent).toBe("body core");
    expect(cardEl.getAttribute("aria-label")).toBe("dialog-core");
    expect(cardEl.classList).toContain("import-modal");
    expect(veilEl.classList.contains("leaving")).toBe(true);
    expect(veilEl.getAttribute("inert")).toBe("");
    expect(created.some(fake => fake.el === veilEl && fake.playState === "running")).toBe(true);

    created.forEach(fake => fake.settle());
    await flushPromises();
    expect(veil()).toBeNull();
    expect(card()).toBeNull();
    expect(wrapper.find(".body").exists()).toBe(false);
  });

  it("freezes the opening in place before the card folds away", async () => {
    installAnimation();
    const { wrapper } = mountDialog();
    await wrapper.setProps({ open: true });
    await flushPromises();
    const grow = created.slice();
    expect(grow.map(fake => fake.el)).toEqual([veil(), card(), card()]);
    expect(grow[1]!.frames[0]).toEqual({ transform: "translateY(24px) scale(.94)" });

    await wrapper.setProps({ open: false, kind: null });
    await flushPromises();
    const fold = created.slice(grow.length);
    expect(fold.map(fake => fake.el)).toEqual([veil(), card(), card()]);
    for (const fake of grow.slice(1)) {
      expect(fake.commitStyles).toHaveBeenCalledOnce();
      expect(fake.cancel).toHaveBeenCalledOnce();
      // Commit, then cancel: the card's opening is frozen where it is, and
      // only then does the shrink start from there.
      expect(fake.commitStyles.mock.invocationCallOrder[0]).toBeLessThan(fake.cancel.mock.invocationCallOrder[0]!);
      expect(fake.cancel.mock.invocationCallOrder[0]).toBeLessThan(animate.mock.invocationCallOrder[grow.length]!);
      expect(fake.playState).toBe("idle");
    }
    // No press and no committed styles: it starts at rest and sinks a little,
    // fading from the opacity it had (the fakes never change the computed one).
    expect(fold[1]!.frames[0]).toEqual({ transform: "translateY(14px) scale(.95)" });
    expect(fold[2]!.frames[0]).toMatchObject({ offset: .2, opacity: "1" });

    fold.forEach(fake => fake.settle());
    await flushPromises();
    expect(veil()).toBeNull();
  });

  it("starts no motion under reduced motion, and still closes at once", async () => {
    installAnimation();
    document.documentElement.dataset.motion = "reduce";
    const { wrapper } = mountDialog({ open: true });
    await flushPromises();
    expect(card()!.textContent).toBe("body core");
    expect(animate).not.toHaveBeenCalled();

    await wrapper.setProps({ open: false, kind: null });
    await flushPromises();
    expect(veil()).toBeNull();
    expect(animate).not.toHaveBeenCalled();
  });

  it("starts no motion where Element.animate is missing, and still closes at once", async () => {
    const { wrapper } = mountDialog({ open: true });
    await flushPromises();
    expect(card()!.textContent).toBe("body core");

    await wrapper.setProps({ open: false, kind: null });
    await flushPromises();
    expect(veil()).toBeNull();
    expect(wrapper.find(".body").exists()).toBe(false);
  });

  it("swaps the contents of the same card when the kind changes while open", async () => {
    installAnimation();
    const { wrapper, kind } = mountDialog({ cardClass: "import-modal" });
    await wrapper.setProps({ open: true });
    await flushPromises();
    const cardEl = card()!;
    created.forEach(fake => fake.settle());
    // A finished fill: none animation is no longer relevant.
    created = [];

    kind.value = "target";
    await wrapper.setProps({ kind: "target", label: "dialog-target", cardClass: undefined });
    await flushPromises();
    expect(card()).toBe(cardEl);
    expect(cardEl.textContent).toBe("body target");
    expect(cardEl.getAttribute("aria-label")).toBe("dialog-target");
    // A live kind change patches the frame, unlike the leaving subtree above.
    expect(cardEl.classList).not.toContain("import-modal");
    // The contents fade on their own element: animating the card's transform
    // here would replace whatever grow/shrink already rides it.
    expect(created).toHaveLength(1);
    expect(created[0]!.el).toBe(cardEl.querySelector(".body"));
    expect(created[0]!.options).toMatchObject({ duration: 220 });
    expect(created[0]!.frames).toEqual([{ opacity: .5, transform: "translateY(2px)" }, { opacity: 1, transform: "none" }]);
  });

  it("leaves a still-growing card's own animations alone when the kind changes", async () => {
    installAnimation();
    const { wrapper, kind } = mountDialog();
    await wrapper.setProps({ open: true });
    await flushPromises();
    const cardEl = card()!;
    const grow = created.slice();
    const own = grow.filter(fake => fake.el === cardEl);
    expect(own).toHaveLength(2);
    expect(own.every(fake => fake.playState === "running")).toBe(true);

    kind.value = "target";
    await wrapper.setProps({ kind: "target", label: "dialog-target" });
    await flushPromises();
    const bodyEl = cardEl.querySelector(".body")!;
    expect(bodyEl.textContent).toBe("body target");
    expect(created.slice(grow.length).map(fake => fake.el)).toEqual([bodyEl]);
    // No commit and no cancel on the card: its opening continues undisturbed,
    // so the new contents cannot snap the frame back.
    for (const fake of own) {
      expect(fake.playState).toBe("running");
      expect(fake.commitStyles).not.toHaveBeenCalled();
      expect(fake.cancel).not.toHaveBeenCalled();
    }
  });

  it("wipes a typed key from the transient input before the card folds away", async () => {
    installAnimation();
    const base = configFixture() as unknown as ConfigDocument;
    const session = { kind: "provider" as const, base, deleting: false };
    const wrapper = mount(AppDialog as Component, {
      props: { open: true, kind: "provider", label: "编辑配置" },
      slots: { default: () => h(ConfigEditor, { session, busy: false, available: true, message: "" }) },
      attachTo: document.body,
      global: { stubs: { transition: false } },
    });
    wrappers.push(wrapper);
    await flushPromises();
    await wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
    await flushPromises();
    const input = wrapper.get<HTMLInputElement>('input[name="password"]').element;
    expect(input.type).toBe("password");
    const key = "sk-fake-test-key";
    await wrapper.get('input[name="password"]').setValue(key);
    expect(input.value).toBe(key);

    await wrapper.setProps({ open: false, kind: null, label: "确认 Core 操作" });
    await flushPromises();
    // The card is still on screen for the fold, and the typed key is already
    // gone: neither the leaving frame nor the detached card keeps it.
    expect(card()).not.toBeNull();
    expect(input.isConnected).toBe(true);
    expect(input.value).toBe("");
    expect(created.some(fake => fake.el === card() && fake.playState === "running")).toBe(true);

    created.forEach(fake => fake.settle());
    await flushPromises();
    expect(veil()).toBeNull();
    expect(input.value).toBe("");
  });

  it("reopens mid-leave and still folds to the same trigger on the next close", async () => {
    installAnimation();
    vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
      return this.classList.contains("card") ? new DOMRect(100, 100, 600, 400) : new DOMRect(10, 10, 80, 24);
    });
    const { wrapper, kind } = mountDialog();
    const trigger = document.createElement("button");
    document.body.append(trigger);
    notePress({ target: trigger } as unknown as Event);
    await wrapper.setProps({ open: true });
    await flushPromises();

    await wrapper.setProps({ open: false, kind: null });
    await flushPromises();
    const leaving = veil()!;
    expect(leaving.classList.contains("leaving")).toBe(true);
    expect(created.some(fake => fake.el === leaving && fake.playState === "running")).toBe(true);

    kind.value = "target";
    notePress({ target: trigger } as unknown as Event);
    await wrapper.setProps({ open: true, kind: "target", label: "dialog-target" });
    await flushPromises();
    const opened = veil()!;
    expect(document.querySelectorAll(".modal-backdrop")).toHaveLength(1);
    expect(leaving.isConnected).toBe(false);
    expect(opened.classList.contains("leaving")).toBe(false);
    expect(opened.hasAttribute("inert")).toBe(false);
    expect(card()!.textContent).toBe("body target");
    expect(card()!.getAttribute("aria-label")).toBe("dialog-target");
    // The dropped leave's shrink is stopped, not left filled on its old nodes.
    expect(created.filter(fake => fake.el === leaving).every(fake => fake.playState === "idle")).toBe(true);

    // Its late completion cannot remove the dialog that is open now.
    created.forEach(fake => fake.settle());
    await flushPromises();
    expect(veil()).toBe(opened);
    expect(card()!.textContent).toBe("body target");
    expect(wrapper.find(".body").exists()).toBe(true);

    const reopenedCard = card()!;
    const before = created.length;
    await wrapper.setProps({ open: false, kind: null });
    const fold = created.slice(before);
    expect(fold.map(fake => fake.el)).toEqual([opened, reopenedCard, reopenedCard]);
    expect(fold[1]!.frames.at(-1)).toMatchObject({ transform: "translate(-350px, -278px) scale(0.3)" });
    fold.forEach(fake => fake.settle());
    await flushPromises();
    expect(veil()).toBeNull();
  });

  it("puts fallthrough attributes on the card and exposes the card element", async () => {
    const keydown = vi.fn();
    const { wrapper } = mountDialog({
      open: true,
      cardClass: "import-modal",
      attrs: { "data-probe": "attribute", onKeydown: keydown },
    });
    await flushPromises();
    const cardEl = card()!;
    expect(cardEl.classList).toContain("confirmation");
    expect(cardEl.classList).toContain("card");
    expect(cardEl.classList).toContain("import-modal");
    expect(cardEl.getAttribute("data-probe")).toBe("attribute");
    await wrapper.get(".confirmation.card").trigger("keydown", { key: "Tab" });
    expect(keydown).toHaveBeenCalledOnce();
    expect((wrapper.vm as unknown as { card: HTMLElement | null }).card).toBe(cardEl);
  });
});
