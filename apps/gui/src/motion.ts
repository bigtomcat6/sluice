// Shared motion: the curves and durations motion.css names, one switch for
// reduced motion, and the dialog's grow/shrink. Every helper does nothing
// (the element simply is at its end state) under reduced motion or where
// Element.animate is missing (jsdom), so callers never branch on it.
export const EASE_OUT = "cubic-bezier(.22,1,.36,1)";
export const EASE_IOS = "cubic-bezier(.32,.72,0,1)";
export const SPRING_FALLBACK = "cubic-bezier(.2,.9,.25,1.02)";
export const SPRING_LINEAR = "linear(0, 0.0203, 0.0723, 0.1448, 0.2292, 0.3188, 0.4086, 0.4951, 0.576, 0.6498, 0.7157, 0.7735, 0.8232, 0.8654, 0.9005, 0.9293, 0.9525, 0.9708, 0.9849, 0.9956, 1.0033, 1.0087, 1.0122, 1.0142, 1.015, 1.0151, 1.0146, 1.0136, 1.0124, 1.0111, 1.0097, 1.0084, 1.0071, 1.0059, 1.0049, 1.0039, 1.0031, 1.0024, 1.0018, 1.0013, 1)";
export const DUR = { 1: 140, 2: 240, 3: 320, 4: 440 } as const;
// A motion still running past this is cut to its end, so a stalled frame
// clock (a hidden window, a busy WebView) never leaves a dialog half-drawn.
export const MOTION_LIMIT_MS = 1500;

export function spring(): string {
  try { return globalThis.CSS?.supports?.("animation-timing-function", "linear(0, 1)") ? SPRING_LINEAR : SPRING_FALLBACK; } catch { return SPRING_FALLBACK; }
}

// Settings' 减少动态效果 (data-motion="reduce") or the system's Reduce Motion.
export function calm(): boolean {
  if (typeof document !== "undefined" && document.documentElement.dataset.motion === "reduce") return true;
  try { return !!globalThis.matchMedia?.("(prefers-reduced-motion: reduce)").matches; } catch { return false; }
}

function canAnimate(el: Element | null | undefined): el is HTMLElement {
  return !!el && typeof (el as HTMLElement).animate === "function";
}

function play(el: HTMLElement, frames: Keyframe[], options: KeyframeAnimationOptions): Animation {
  const animation = el.animate(frames, options);
  const limit = setTimeout(() => { if (animation.playState === "running") animation.finish(); }, MOTION_LIMIT_MS);
  const clear = () => clearTimeout(limit);
  animation.finished.then(clear, clear);
  return animation;
}

// Freeze whatever is moving where it is now, so the next motion starts there.
function settle(el: HTMLElement) {
  for (const animation of el.getAnimations?.() ?? []) {
    try { animation.commitStyles(); } catch { /* not rendered: nothing to keep */ }
    animation.cancel();
  }
}

// The press a dialog grows from: the last pointer press, if it was recent and
// its element is still on screen. A keyboard or tray opening has none.
const PRESS_WINDOW_MS = 1000;
let press: { el: WeakRef<Element>; at: number } | null = null;
export function notePress(event: Event) {
  const target = event.target instanceof Element ? event.target.closest("button, a, summary, [role=button], tr, li, label") : null;
  // A press alone must not keep a removed subtree alive.
  press = target ? { el: new WeakRef(target), at: performance.now() } : null;
}
export function takePress(): Element | null {
  const recent = press && performance.now() - press.at < PRESS_WINDOW_MS ? press.el.deref() : null;
  press = null;
  return recent?.isConnected ? recent : null;
}
export function originRect(el: Element | null, inside?: Element | null): DOMRect | null {
  if (!el?.isConnected || inside?.contains(el)) return null;
  const rect = el.getBoundingClientRect();
  return rect.width > 0 && rect.height > 0 ? rect : null;
}

// The clip a dialog is held to at rest: clear of its shadow on every side.
const CLIP_REST = "inset(-100px round 14px)";
// The dialog (at `to`) drawn over the rect it grows from: moved over it,
// scaled, and clipped to its shape (magpie's morphFrom).
export function morphFrom(from: DOMRect, to: DOMRect): Keyframe {
  const s = Math.max(.3, Math.min(1, from.width / to.width));
  const dx = from.left + from.width / 2 - (to.left + to.width / 2), dy = from.top + from.height / 2 - (to.top + to.height / 2);
  const w = Math.min(to.width, from.width / s), h = Math.min(to.height, from.height / s);
  const r = Math.min(10, from.height / 2) / s;
  return { transform: `translate(${dx}px, ${dy}px) scale(${s})`, clipPath: `inset(${(to.height - h) / 2}px ${(to.width - w) / 2}px round ${r}px)` };
}

// The veil's own colour, never its opacity: the card is inside it, and fading
// the veil faded the card with it.
const VEIL_OFF: Keyframe = { backgroundColor: "rgba(0, 0, 0, 0)" };

// A dialog opening: the veil fades in, the card grows out of `origin` on a
// spring, or rises from a little below when there is no origin.
export function growFrom(veil: HTMLElement, card: HTMLElement, origin: DOMRect | null) {
  if (calm() || !canAnimate(veil) || !canAnimate(card)) return;
  play(veil, [{ ...VEIL_OFF, offset: 0 }], { duration: DUR[2], easing: "ease-out" });
  const to = card.getBoundingClientRect();
  play(card, origin ? [morphFrom(origin, to), { transform: "none", clipPath: CLIP_REST }] : [{ transform: "translateY(24px) scale(.94)" }, { transform: "none" }], { duration: DUR[4], easing: spring() });
  play(card, [{ opacity: 0 }, { opacity: 1 }], { duration: origin ? DUR[1] : DUR[2], easing: "ease-out" });
}

// A dialog closing: the card folds back into `origin` (or sinks a little),
// fading as it lands, and the veil fades on its own. Starts from wherever an
// unfinished opening left it. Resolves once nothing is left moving.
export function shrinkTo(veil: HTMLElement, card: HTMLElement, origin: DOMRect | null): Promise<void> {
  if (calm() || !canAnimate(veil) || !canAnimate(card)) return Promise.resolve();
  settle(veil); settle(card);
  const was = card.style.transform;
  card.style.transform = "none";
  const to = card.getBoundingClientRect();
  card.style.transform = was;
  const shape: KeyframeAnimationOptions = { duration: origin ? DUR[3] : DUR[2], easing: EASE_IOS, fill: "forwards" };
  const moves = [
    play(veil, [VEIL_OFF], { ...shape, easing: "ease-out" }),
    play(card, origin ? [{ transform: was || "none", clipPath: card.style.clipPath || CLIP_REST }, morphFrom(origin, to)] : [{ transform: "translateY(14px) scale(.95)" }], shape),
    // Linear from 60% on: on the curve alone it was all but gone halfway.
    play(card, [{ offset: origin ? .6 : .2, opacity: getComputedStyle(card).opacity, easing: "ease-in" }, { opacity: 0 }], { ...shape, easing: "linear" }),
  ];
  return Promise.all(moves.map(move => move.finished)).then(() => undefined, () => undefined);
}

// One dialog's contents giving way to another's in the same card. The card
// itself may be mid-grow or mid-shrink, and a second animation on its
// transform would replace that one and snap it back, so the fade rides the
// direct children instead: separate elements, separate transform.
export function swapIn(card: HTMLElement | null) {
  if (calm() || !canAnimate(card)) return;
  for (const child of card.children) {
    if (!canAnimate(child)) continue;
    play(child, [{ opacity: .5, transform: "translateY(2px)" }, { opacity: 1, transform: "none" }], { duration: 220, easing: EASE_OUT });
  }
}
