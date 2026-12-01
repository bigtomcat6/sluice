// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { afterEach, describe, expect, it, vi } from "vitest";
import { effectScope, type EffectScope } from "vue";
import { useDragReorder, type DragReorderTarget } from "../src/composables/useDragReorder";

const scopes: EffectScope[] = [];
afterEach(() => {
  for (const scope of scopes.splice(0)) scope.stop();
  vi.useRealTimers();
  vi.restoreAllMocks();
  document.documentElement.removeAttribute("data-motion");
  document.body.replaceChildren();
  document.body.style.userSelect = "";
});

interface Row {
  id: string;
  element: HTMLElement;
  handle: HTMLButtonElement;
}

function makeList(parent: HTMLElement = document.body): HTMLElement {
  const list = document.createElement("div");
  parent.append(list);
  return list;
}

function makeRows(ids: readonly string[], list: HTMLElement): Row[] {
  return ids.map(id => {
    const element = document.createElement("div");
    const handle = document.createElement("button");
    handle.type = "button";
    handle.textContent = id;
    element.append(handle);
    list.append(element);
    return { id, element, handle };
  });
}

function rect(element: Element, top: number, height = 50, left = 0, width = 240) {
  Object.defineProperty(element, "getBoundingClientRect", {
    configurable: true,
    value: () => new DOMRect(left, top, width, height),
  });
}

function fire(target: EventTarget, type: string, y: number, options: { x?: number; pointerType?: string } = {}): MouseEvent {
  const event = new MouseEvent(type, {
    bubbles: true,
    cancelable: true,
    button: 0,
    clientX: options.x ?? 40,
    clientY: y,
  });
  Object.defineProperty(event, "pointerId", { value: 1 });
  Object.defineProperty(event, "pointerType", { value: options.pointerType ?? "mouse" });
  Object.defineProperty(event, "isPrimary", { value: true });
  target.dispatchEvent(event);
  return event;
}

function key(target: EventTarget, value: string, altKey = true): KeyboardEvent {
  const event = new KeyboardEvent("keydown", { key: value, altKey, bubbles: true, cancelable: true });
  target.dispatchEvent(event);
  return event;
}

function click(target: EventTarget = document.body): MouseEvent {
  const event = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
  target.dispatchEvent(event);
  return event;
}

function harness(rows: Row[], targets?: (sourceId: string) => readonly DragReorderTarget[]) {
  const commits: [string, string][] = [];
  const scope = effectScope();
  scopes.push(scope);
  const drag = scope.run(() => useDragReorder({
    targets: targets ?? (() => rows.map(row => ({ id: row.id, element: row.element }))),
    commit: (fromId, toId) => commits.push([fromId, toId]),
  }))!;
  for (const row of rows) {
    row.handle.addEventListener("pointerdown", event => drag.pointerdown(event as PointerEvent, row.id));
    row.handle.addEventListener("keydown", event => drag.keydown(event as KeyboardEvent, row.id));
  }
  return { drag, commits };
}

function capture(row: Row) {
  const set = vi.fn();
  const release = vi.fn();
  Object.assign(row.handle, { setPointerCapture: set, releasePointerCapture: release, hasPointerCapture: () => true });
  return { set, release };
}

const lifted = (row: Row) => row.element.classList.contains("drag-reorder-lifted");
const shifting = (row: Row) => row.element.classList.contains("drag-reorder-shifting");

describe("useDragReorder", () => {
  it("treats a press under the 4px threshold as a click", () => {
    const rows = makeRows(["a", "b", "c"], makeList());
    rect(rows[0].element, 0);
    rect(rows[1].element, 50);
    rect(rows[2].element, 100);
    const { drag, commits } = harness(rows);

    fire(rows[0].handle, "pointerdown", 20);
    fire(document, "pointermove", 23);
    fire(document, "pointerup", 23);

    expect(commits).toEqual([]);
    expect(lifted(rows[0])).toBe(false);
    expect(drag.consumeClick(click())).toBe(false);
  });

  it("starts after 4px, shifts the rows, commits the drop and swallows its click", () => {
    const rows = makeRows(["a", "b", "c"], makeList());
    rect(rows[0].element, 0);
    rect(rows[1].element, 50);
    rect(rows[2].element, 100);
    const { drag, commits } = harness(rows);
    const captureA = capture(rows[0]);

    fire(rows[0].handle, "pointerdown", 20);
    fire(document, "pointermove", 21);
    expect(lifted(rows[0])).toBe(false);

    fire(document, "pointermove", 80);
    expect(lifted(rows[0])).toBe(true);
    expect(rows[0].element.style.transform).toBe("translateY(60px)");
    expect(rows[1].element.style.transform).toBe("translateY(-50px)");
    expect(shifting(rows[1])).toBe(true);
    expect(captureA.set).toHaveBeenCalledWith(1);
    expect(document.body.style.userSelect).toBe("none");

    fire(document, "pointerup", 80);
    expect(commits).toEqual([["a", "b"]]);
    expect(drag.announcement.value).toBe("已移到第 2 位");
    expect(lifted(rows[0])).toBe(false);
    expect(rows[0].element.style.transform).toBe("");
    expect(rows[1].element.style.transform).toBe("");
    expect(captureA.release).toHaveBeenCalledWith(1);
    expect(document.body.style.userSelect).toBe("");

    expect(drag.consumeClick(click())).toBe(true);
    expect(drag.consumeClick(click())).toBe(false);
  });

  it("moves upward to the first place and reports the destination", () => {
    const rows = makeRows(["a", "b", "c"], makeList());
    rect(rows[0].element, 0);
    rect(rows[1].element, 50);
    rect(rows[2].element, 100);
    const { drag, commits } = harness(rows);

    fire(rows[2].handle, "pointerdown", 120);
    fire(document, "pointermove", 10);
    expect(rows[0].element.style.transform).toBe("translateY(50px)");
    fire(document, "pointerup", 10);

    expect(commits).toEqual([["c", "a"]]);
    expect(drag.announcement.value).toBe("已移到第 1 位");
  });

  it("waits 300ms for a coarse pointer and lets an early move scroll", () => {
    vi.useFakeTimers();
    const rows = makeRows(["a", "b", "c"], makeList());
    rect(rows[0].element, 0);
    rect(rows[1].element, 50);
    rect(rows[2].element, 100);
    const { drag, commits } = harness(rows);

    fire(rows[0].handle, "pointerdown", 20, { pointerType: "touch" });
    vi.advanceTimersByTime(100);
    fire(document, "pointerup", 20, { pointerType: "touch" });
    expect(commits).toEqual([]);
    expect(drag.consumeClick(click())).toBe(false);

    fire(rows[0].handle, "pointerdown", 20, { pointerType: "touch" });
    const earlyMove = fire(document, "pointermove", 30, { pointerType: "touch" });
    expect(earlyMove.defaultPrevented).toBe(false);
    const earlyScroll = new Event("touchmove", { bubbles: true, cancelable: true });
    document.dispatchEvent(earlyScroll);
    expect(earlyScroll.defaultPrevented).toBe(false);
    vi.advanceTimersByTime(300);
    fire(document, "pointerup", 30, { pointerType: "touch" });
    expect(lifted(rows[0])).toBe(false);
    expect(commits).toEqual([]);

    fire(rows[0].handle, "pointerdown", 20, { pointerType: "touch" });
    vi.advanceTimersByTime(299);
    expect(lifted(rows[0])).toBe(false);
    vi.advanceTimersByTime(1);
    expect(lifted(rows[0])).toBe(true);
    const scroll = new Event("touchmove", { bubbles: true, cancelable: true });
    document.dispatchEvent(scroll);
    expect(scroll.defaultPrevented).toBe(true);
    fire(document, "pointermove", 80, { pointerType: "touch" });
    expect(rows[0].element.style.transform).toBe("translateY(60px)");
    fire(document, "pointerup", 80, { pointerType: "touch" });

    expect(commits).toEqual([["a", "b"]]);
    expect(drag.announcement.value).toBe("已移到第 2 位");

    fire(rows[0].handle, "pointerdown", 20, { pointerType: "touch" });
    vi.advanceTimersByTime(300);
    expect(lifted(rows[0])).toBe(true);
    fire(document, "pointerup", 20, { pointerType: "touch" });
    expect(commits).toHaveLength(1);
    expect(drag.consumeClick(click())).toBe(true);
  });

  it("moves one place with Alt+arrows and announces the new position", () => {
    const rows = makeRows(["a", "b", "c"], makeList());
    const { drag, commits } = harness(rows);

    const down = key(rows[1].handle, "ArrowDown");
    expect(down.defaultPrevented).toBe(true);
    expect(commits).toEqual([["b", "c"]]);
    expect(drag.announcement.value).toBe("已移到第 3 位");

    const up = key(rows[0].handle, "ArrowUp");
    expect(up.defaultPrevented).toBe(true);
    expect(commits).toHaveLength(1);
    expect(drag.announcement.value).toBe("已移到第 3 位");

    const plain = key(rows[1].handle, "ArrowDown", false);
    expect(plain.defaultPrevented).toBe(false);
    expect(commits).toHaveLength(1);
  });

  it("disables both pointer and keyboard movement where the list returns no targets", () => {
    const rows = makeRows(["a", "b"], makeList());
    const { drag, commits } = harness(rows, () => []);

    fire(rows[0].handle, "pointerdown", 10);
    fire(document, "pointermove", 90);
    fire(document, "pointerup", 90);
    expect(lifted(rows[0])).toBe(false);
    expect(commits).toEqual([]);
    expect(drag.consumeClick(click())).toBe(false);

    key(rows[0].handle, "ArrowDown");
    expect(commits).toEqual([]);
  });

  it("keeps a grouped drag in its own wrapper and cancels a drop in another group", () => {
    const list = makeList();
    const groupA = document.createElement("div");
    const groupB = document.createElement("div");
    groupA.setAttribute("role", "group");
    groupB.setAttribute("role", "group");
    list.append(groupA, groupB);
    const rowsA = makeRows(["a", "b"], groupA);
    const rowsB = makeRows(["c", "d"], groupB);
    const all = [...rowsA, ...rowsB];
    rect(groupA, 0, 100);
    rect(groupB, 120, 100);
    rect(rowsA[0].element, 0);
    rect(rowsA[1].element, 50);
    rect(rowsB[0].element, 120);
    rect(rowsB[1].element, 170);
    const groupTargets = (id: string) => id === "a" || id === "b" ? rowsA : rowsB;
    const { drag, commits } = harness(all, groupTargets);

    fire(rowsA[0].handle, "pointerdown", 20);
    fire(document, "pointermove", 80);
    fire(document, "pointerup", 80);
    expect(commits).toEqual([["a", "b"]]);

    fire(rowsA[0].handle, "pointerdown", 20);
    fire(document, "pointermove", 150);
    expect(rowsA[1].element.style.transform).toBe("translateY(-50px)");
    fire(document, "pointerup", 150);

    expect(commits).toEqual([["a", "b"]]);
    expect(rowsA[0].element.style.transform).toBe("");
    expect(rowsA[1].element.style.transform).toBe("");
    expect(drag.consumeClick(click())).toBe(true);

    // The group's own box is the domain: a pointer below its bottom edge is
    // outside even when it is only just past it.
    fire(rowsA[0].handle, "pointerdown", 20);
    fire(document, "pointermove", 110);
    fire(document, "pointerup", 110);
    expect(commits).toEqual([["a", "b"]]);
    expect(rowsA[0].element.style.transform).toBe("");
    expect(drag.consumeClick(click())).toBe(true);
  });

  it("requires the release point inside the group even when the row centre still lands", () => {
    const list = makeList();
    const groupA = document.createElement("div");
    const groupB = document.createElement("div");
    list.append(groupA, groupB);
    const rowsA = makeRows(["a", "b"], groupA);
    const rowsB = makeRows(["c", "d"], groupB);
    const all = [...rowsA, ...rowsB];
    rect(groupA, 0, 100);
    rect(groupB, 100, 100);
    rect(rowsA[0].element, 0);
    rect(rowsA[1].element, 50);
    rect(rowsB[0].element, 100);
    rect(rowsB[1].element, 150);
    const groupTargets = (id: string) => id === "a" || id === "b" ? rowsA : rowsB;
    const { drag, commits } = harness(all, groupTargets);

    // Grab low on the first member and release just past the wrapper: offset by
    // the grab point the row's centre is still over the last member, but the
    // pointer itself has left the group, so the reorder is cancelled.
    fire(rowsA[0].handle, "pointerdown", 45);
    fire(document, "pointermove", 110);
    expect(rowsA[0].element.style.transform).toBe("translateY(65px)");
    fire(document, "pointerup", 110);
    expect(commits).toEqual([]);
    expect(rowsA[0].element.style.transform).toBe("");
    expect(rowsA[1].element.style.transform).toBe("");
    expect(drag.consumeClick(click())).toBe(true);

    // The same geometry released inside the wrapper still commits, and the row
    // centre still selects which member the row is inserted before.
    fire(rowsA[0].handle, "pointerdown", 45);
    fire(document, "pointermove", 98);
    expect(rowsA[0].element.style.transform).toBe("translateY(53px)");
    expect(rowsA[1].element.style.transform).toBe("translateY(-50px)");
    fire(document, "pointerup", 98);
    expect(commits).toEqual([["a", "b"]]);

    // A release point over the next group is outside this drag's domain even
    // when the lifted row's centre is still within the source group.
    fire(rowsA[0].handle, "pointerdown", 45);
    fire(document, "pointermove", 105);
    fire(document, "pointerup", 105);
    expect(commits).toEqual([["a", "b"]]);
    expect(drag.consumeClick(click())).toBe(true);

    // Leaving the wrapper sideways is equally outside it.
    fire(rowsA[0].handle, "pointerdown", 45);
    fire(document, "pointermove", 98, { x: 400 });
    fire(document, "pointerup", 98, { x: 400 });
    expect(commits).toEqual([["a", "b"]]);
    expect(rowsA[0].element.style.transform).toBe("");
    expect(rowsA[1].element.style.transform).toBe("");
  });

  it("cancels on Escape and lost capture, clearing every transform", () => {
    const rows = makeRows(["a", "b", "c"], makeList());
    rect(rows[0].element, 0);
    rect(rows[1].element, 50);
    rect(rows[2].element, 100);
    const { drag, commits } = harness(rows);

    fire(rows[0].handle, "pointerdown", 20);
    fire(document, "pointermove", 80);
    expect(lifted(rows[0])).toBe(true);
    const escape = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
    document.dispatchEvent(escape);
    expect(escape.defaultPrevented).toBe(true);
    expect(lifted(rows[0])).toBe(false);
    expect(rows[0].element.style.transform).toBe("");
    expect(rows[1].element.style.transform).toBe("");
    fire(document, "pointerup", 80);
    expect(commits).toEqual([]);
    expect(drag.consumeClick(click())).toBe(true);

    fire(rows[1].handle, "pointerdown", 70);
    fire(document, "pointermove", 120);
    expect(lifted(rows[1])).toBe(true);
    rows[1].handle.dispatchEvent(new Event("lostpointercapture"));
    expect(lifted(rows[1])).toBe(false);
    fire(document, "pointerup", 120);
    expect(commits).toEqual([]);
  });

  it("does not commit when a target leaves the DOM during the drag", () => {
    const rows = makeRows(["a", "b", "c"], makeList());
    rect(rows[0].element, 0);
    rect(rows[1].element, 50);
    rect(rows[2].element, 100);
    const { commits } = harness(rows);

    fire(rows[0].handle, "pointerdown", 20);
    fire(document, "pointermove", 80);
    rows[1].element.remove();
    fire(document, "pointerup", 80);

    expect(commits).toEqual([]);
    expect(lifted(rows[0])).toBe(false);
    expect(rows[0].element.style.transform).toBe("");
  });

  it("uses the wrapper's geometry and moves shifted rows without motion when reduced", () => {
    document.documentElement.dataset.motion = "reduce";
    const rows = makeRows(["a", "b", "c"], makeList());
    rect(rows[0].element, 0);
    rect(rows[1].element, 50);
    rect(rows[2].element, 100);
    const { commits } = harness(rows);

    fire(rows[0].handle, "pointerdown", 20);
    fire(document, "pointermove", 80);

    expect(lifted(rows[0])).toBe(true);
    expect(rows[1].element.style.transform).toBe("translateY(-50px)");
    expect(shifting(rows[1])).toBe(false);
    fire(document, "pointerup", 80);
    expect(commits).toEqual([["a", "b"]]);

    const css = readFileSync("src/drag-reorder.css", "utf8");
    expect(css).toContain("transform 150ms var(--ease-out)");
    expect(css).toContain("@media (prefers-reduced-motion: reduce)");
  });
});
