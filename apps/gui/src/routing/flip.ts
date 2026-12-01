// The row region adds padding and a transparent border around its cards; the
// dialog header has neither. Use the region's content box so the pills, not
// the surrounding chrome, line up when the header hands back to the row.
export function contentRect(el: HTMLElement, rect = el.getBoundingClientRect()): DOMRect {
  const style = getComputedStyle(el);
  const px = (value: string) => Number.parseFloat(value) || 0;
  const k = el.offsetWidth ? rect.width / el.offsetWidth : 1;
  const left = (px(style.borderLeftWidth) + px(style.paddingLeft)) * k;
  const top = (px(style.borderTopWidth) + px(style.paddingTop)) * k;
  const right = (px(style.borderRightWidth) + px(style.paddingRight)) * k;
  const bottom = (px(style.borderBottomWidth) + px(style.paddingBottom)) * k;
  return new DOMRect(rect.left + left, rect.top + top, Math.max(0, rect.width - left - right), Math.max(0, rect.height - top - bottom));
}

// FLIP between a row's pills and the dialog header (spec §8.2). `k` corrects
// for an app-level zoom, where the rect and the layout box differ in scale.
export function flip(el: HTMLElement, from: DOMRect, reduced: boolean, back = false): Animation | null {
  if (reduced || typeof el.animate !== "function") return null;
  const now = el.getBoundingClientRect();
  const k = el.offsetWidth ? now.width / el.offsetWidth : 1;
  const sx = now.width ? from.width / now.width : 1;
  const away = { transform: `translate(${(from.left - now.left) / k}px, ${(from.top - now.top) / k}px) scale(${sx})` };
  const home = { transform: "translate(0px, 0px) scale(1)" };
  return back
    ? el.animate([home, away], { duration: 320, easing: "cubic-bezier(.4,0,.2,1)", fill: "forwards" })
    : el.animate([away, home], { duration: 400, easing: "cubic-bezier(.2,.8,.2,1)" });
}

// Settings' 减少动态效果 or the system's Reduce Motion (motion.ts).
export { calm as prefersReducedMotion } from "../motion";
