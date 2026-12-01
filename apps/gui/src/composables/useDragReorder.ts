import { getCurrentScope, onScopeDispose, ref, type Ref } from "vue";
import { calm } from "../motion";
import "../drag-reorder.css";

// Pointer and keyboard sorting for a vertical list. The list owns ids, group
// membership, persistence and the commit; this owns the gesture: a 4px mouse
// threshold, a 300ms touch hold, capture, transforms, cancellation and the
// one click a drag must swallow. `targets` is re-read at drag start, so a
// group can hand this only its own members and a drop outside that set's
// shared container is cancelled. A header that moves a whole block supplies
// that block wrapper as its element; the geometry and lift follow the element.

export interface DragReorderTarget {
  readonly id: string;
  readonly element: HTMLElement;
}

export interface DragReorderOptions {
  /**
   * The source's reorderable domain in its current visual order. The source
   * must be included; an empty list (or one with no other member) disables
   * dragging for that id.
   */
  targets(sourceId: string): readonly DragReorderTarget[];
  /** Put `fromId` at the index `toId` occupied before the move. */
  commit(fromId: string, toId: string): void;
}

export interface DragReorder {
  pointerdown(event: PointerEvent, id: string): void;
  keydown(event: KeyboardEvent, id: string): void;
  /** True once for the click a completed drag must not turn into a row action. */
  consumeClick(event: MouseEvent): boolean;
  /** Text for the list's aria-live region. */
  readonly announcement: Ref<string>;
}

const START_DISTANCE = 4;
const TOUCH_HOLD_MS = 300;
// The grouped domain ends at its wrapper and is checked against the release
// point: releasing past it or into the next group cancels even when the lifted
// row's own centre is still over a member. That centre only picks the insertion.
// The browser emits the click right after pointerup; this only stops a flag
// from a drag whose click never arrived (release outside, capture lost). A new
// press or a keyboard activation clears it sooner, so a stale flag cannot
// swallow a real row action.
const CLICK_SWALLOW_MS = 250;
const LIFTED = "drag-reorder-lifted";
const SHIFTING = "drag-reorder-shifting";
const EDITABLE = "input, textarea, select, option, [contenteditable=''], [contenteditable='true']";

interface TargetLayout {
  target: DragReorderTarget;
  top: number;
  height: number;
  center: number;
  transform: string;
}

interface Gesture {
  id: string;
  pointerId: number;
  coarse: boolean;
  startX: number;
  startY: number;
  lastX: number;
  lastY: number;
  handle: Element;
  bodyUserSelect: string;
  layouts: TargetLayout[];
  source: DragReorderTarget;
  from: number;
  to: number;
  /** The targets' nearest shared container; dropping outside it is a cancel. */
  domain: HTMLElement | null;
  dragging: boolean;
  ended: boolean;
  captured: boolean;
  hold: ReturnType<typeof setTimeout> | undefined;
}

function editable(target: EventTarget | null): boolean {
  return target instanceof Element && !!target.closest(EDITABLE);
}

function commonAncestor(elements: readonly HTMLElement[]): HTMLElement | null {
  const first = elements[0];
  if (!first) return null;
  let ancestor = first.parentElement;
  while (ancestor) {
    const candidate: HTMLElement = ancestor;
    if (elements.every(element => candidate.contains(element))) return candidate;
    ancestor = candidate.parentElement;
  }
  return null;
}

function insideDomain(domain: HTMLElement | null, x: number, y: number): boolean {
  if (!domain) return true;
  const rect = domain.getBoundingClientRect();
  // A hidden or emulated layout has no box to constrain: leave the drop alone.
  if (rect.width === 0 && rect.height === 0) return true;
  return x >= rect.left && x <= rect.right && y >= rect.top && y <= rect.bottom;
}

export function useDragReorder(options: DragReorderOptions): DragReorder {
  const announcement = ref("");
  let gesture: Gesture | null = null;
  let swallow = false;
  let swallowTimer: ReturnType<typeof setTimeout> | undefined;

  function clearSwallow() {
    swallow = false;
    if (swallowTimer !== undefined) {
      clearTimeout(swallowTimer);
      swallowTimer = undefined;
    }
  }

  function swallowNextClick() {
    clearSwallow();
    swallow = true;
    // A new press or the consumed click clears it sooner; this only stops a
    // flag from lingering when the browser emitted no click at all.
    swallowTimer = setTimeout(() => { swallow = false; swallowTimer = undefined; }, CLICK_SWALLOW_MS);
  }

  function apply(g: Gesture, clientY: number) {
    if (!g.dragging || g.ended) return;
    const offset = clientY - g.startY;
    g.source.element.style.transform = `translateY(${offset}px)`;
    const center = g.layouts[g.from].center + offset;
    let to = 0;
    for (let i = 0; i < g.layouts.length; i++) {
      if (i !== g.from && center > g.layouts[i].center) to++;
    }
    g.to = to;
    // Clear space for the lifted block, not for the adjacent row's height.
    // A group wrapper can be taller or shorter than each block it passes.
    const from = g.from, source = g.layouts[from];
    const shift = to > from ? source.top - g.layouts[from + 1].top
      : to < from ? source.height + source.top - (g.layouts[from - 1].top + g.layouts[from - 1].height) : 0;
    for (let i = 0; i < g.layouts.length; i++) {
      if (i === from) continue;
      const layout = g.layouts[i];
      const displaced = i >= Math.min(from, to) && i <= Math.max(from, to);
      layout.target.element.style.transform = displaced && shift !== 0 ? `translateY(${shift}px)` : layout.transform;
    }
  }

  function cleanup(g: Gesture) {
    if (g.ended) return;
    g.ended = true;
    if (g.hold !== undefined) {
      clearTimeout(g.hold);
      g.hold = undefined;
    }
    document.removeEventListener("pointermove", move);
    document.removeEventListener("pointerup", up);
    document.removeEventListener("pointercancel", cancelEvent);
    document.removeEventListener("keydown", escape, true);
    document.removeEventListener("dragstart", preventDrag, true);
    document.removeEventListener("touchmove", preventTouch);
    document.removeEventListener("contextmenu", preventContext, true);
    window.removeEventListener("blur", cancelCurrent);
    window.removeEventListener("resize", cancelCurrent);
    g.handle.removeEventListener("lostpointercapture", lostCapture);
    if (g.captured) {
      try { g.handle.releasePointerCapture(g.pointerId); } catch { /* the pointer is already gone */ }
      g.captured = false;
    }
    for (const layout of g.layouts) {
      layout.target.element.classList.remove(LIFTED, SHIFTING);
      layout.target.element.style.transform = layout.transform;
    }
    g.source.element.classList.remove(LIFTED);
    document.body.style.userSelect = g.bodyUserSelect;
    if (gesture === g) gesture = null;
  }

  function beginDrag(g: Gesture) {
    if (g.ended) return;
    const targets = options.targets(g.id);
    const from = targets.findIndex(target => target.id === g.id);
    if (from < 0 || targets.length < 2 || targets.some(target => !target.element.isConnected)) {
      cancel(g);
      return;
    }
    g.layouts = targets.map(target => {
      const rect = target.element.getBoundingClientRect();
      return {
        target,
        top: rect.top,
        height: rect.height,
        center: rect.top + rect.height / 2,
        transform: target.element.style.transform,
      };
    });
    g.source = targets[from];
    g.from = from;
    g.to = from;
    g.domain = commonAncestor(targets.map(target => target.element));
    g.dragging = true;
    document.body.style.userSelect = "none";
    if (typeof getSelection === "function") getSelection()?.removeAllRanges();
    g.source.element.classList.add(LIFTED);
    if (!calm()) {
      for (const layout of g.layouts) {
        if (layout.target !== g.source) layout.target.element.classList.add(SHIFTING);
      }
      // Read layout once so the first displacement also transitions, not just
      // the ones after the browser has already seen the class.
      void g.source.element.offsetHeight;
    }
    try {
      if (typeof g.handle.setPointerCapture === "function") {
        g.handle.setPointerCapture(g.pointerId);
        g.captured = true;
      }
    } catch {
      g.captured = false;
    }
    g.handle.addEventListener("lostpointercapture", lostCapture);
    document.addEventListener("touchmove", preventTouch, { passive: false });
    apply(g, g.lastY);
  }

  function finish(g: Gesture, swallowClick: boolean) {
    const { from, to } = g;
    const fromId = g.id;
    const toId = g.layouts[to]?.target.id;
    const connected = g.layouts.every(layout => layout.target.element.isConnected);
    // Validate the actual release point: a grab away from the row's centre can
    // leave that centre inside the wrapper while the pointer has already moved
    // past it. The centre only selects the insertion, never the domain.
    const valid = !g.dragging || insideDomain(g.domain, g.lastX, g.lastY);
    const commit = g.dragging && connected && valid && to !== from && toId !== undefined;
    cleanup(g);
    if (swallowClick) swallowNextClick();
    if (commit) {
      options.commit(fromId, toId);
      announcement.value = `已移到第 ${to + 1} 位`;
    }
  }

  function cancel(g: Gesture) {
    if (g.ended) return;
    const swallowClick = g.dragging;
    cleanup(g);
    if (swallowClick) swallowNextClick();
  }

  function cancelCurrent() {
    if (gesture) cancel(gesture);
  }

  function cancelEvent(event: PointerEvent) {
    const g = gesture;
    if (g && !g.ended && event.pointerId === g.pointerId) cancel(g);
  }

  function move(event: PointerEvent) {
    const g = gesture;
    if (!g || g.ended || event.pointerId !== g.pointerId) return;
    g.lastX = event.clientX;
    g.lastY = event.clientY;
    if (!g.dragging) {
      const dx = event.clientX - g.startX;
      const dy = event.clientY - g.startY;
      if (g.coarse) {
        // A finger that moves before the hold is scrolling; let the browser do it.
        if (Math.hypot(dx, dy) > START_DISTANCE) cancel(g);
        return;
      }
      // This list only reorders vertically, so a sideways wobble is still a click.
      if (Math.abs(dy) < START_DISTANCE) return;
      beginDrag(g);
      if (!g.dragging) return;
    } else {
      if (event.cancelable) event.preventDefault();
    }
    apply(g, event.clientY);
  }

  function up(event: PointerEvent) {
    const g = gesture;
    if (!g || g.ended || event.pointerId !== g.pointerId) return;
    g.lastX = event.clientX;
    g.lastY = event.clientY;
    if (g.dragging) apply(g, event.clientY);
    finish(g, g.dragging);
  }

  function escape(event: KeyboardEvent) {
    if (!gesture || event.key !== "Escape") return;
    event.preventDefault();
    event.stopImmediatePropagation();
    cancel(gesture);
  }

  function lostCapture(event: Event) {
    const g = gesture;
    if (g && !g.ended && event.target === g.handle) cancel(g);
  }

  function preventTouch(event: TouchEvent) {
    if (gesture?.dragging && event.cancelable) event.preventDefault();
  }

  function preventDrag(event: DragEvent) {
    if (gesture && event.cancelable) event.preventDefault();
  }

  function preventContext(event: Event) {
    if (gesture?.coarse) event.preventDefault();
  }

  function pointerdown(event: PointerEvent, id: string) {
    clearSwallow();
    if (gesture || event.button !== 0 || event.isPrimary === false || event.defaultPrevented) return;
    if (editable(event.target)) return;
    const targets = options.targets(id);
    const from = targets.findIndex(target => target.id === id);
    if (from < 0 || targets.length < 2) return;
    const source = targets[from];
    if (!source.element.isConnected) return;
    const coarse = event.pointerType === "touch" || event.pointerType === "pen";
    const g: Gesture = {
      id,
      pointerId: event.pointerId,
      coarse,
      startX: event.clientX,
      startY: event.clientY,
      lastX: event.clientX,
      lastY: event.clientY,
      handle: event.currentTarget instanceof Element ? event.currentTarget : source.element,
      bodyUserSelect: document.body.style.userSelect,
      layouts: [],
      source,
      from,
      to: from,
      domain: null,
      dragging: false,
      ended: false,
      captured: false,
      hold: undefined,
    };
    gesture = g;
    document.addEventListener("pointermove", move, { passive: false });
    document.addEventListener("pointerup", up);
    document.addEventListener("pointercancel", cancelEvent);
    document.addEventListener("keydown", escape, true);
    document.addEventListener("dragstart", preventDrag, true);
    window.addEventListener("blur", cancelCurrent);
    window.addEventListener("resize", cancelCurrent);
    if (coarse) {
      document.addEventListener("contextmenu", preventContext, true);
      g.hold = setTimeout(() => {
        g.hold = undefined;
        if (gesture === g) beginDrag(g);
      }, TOUCH_HOLD_MS);
    }
  }

  function keydown(event: KeyboardEvent, id: string) {
    clearSwallow();
    if (gesture || event.defaultPrevented || event.isComposing || !event.altKey || event.ctrlKey || event.metaKey) return;
    if (event.key !== "ArrowUp" && event.key !== "ArrowDown") return;
    if (editable(event.target)) return;
    const targets = options.targets(id);
    const from = targets.findIndex(target => target.id === id);
    if (from < 0) return;
    event.preventDefault();
    if (targets.length < 2) return;
    const to = from + (event.key === "ArrowUp" ? -1 : 1);
    if (to < 0 || to >= targets.length) return;
    options.commit(id, targets[to].id);
    announcement.value = `已移到第 ${to + 1} 位`;
  }

  function consumeClick(event: MouseEvent): boolean {
    if (!swallow) return false;
    clearSwallow();
    event.preventDefault();
    event.stopPropagation();
    return true;
  }

  if (getCurrentScope()) {
    onScopeDispose(() => {
      if (gesture) cleanup(gesture);
      clearSwallow();
    });
  }

  return { pointerdown, keydown, consumeClick, announcement };
}
