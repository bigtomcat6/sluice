import { onMounted, onUnmounted, watch, type Ref } from "vue";

// Positions the sidebar's highlight over the current page's row. The row is
// found through its aria-current, which stays the source of truth for a11y;
// 设置 and 服务 have no row in the groups, so the static selected style shows.
export function useNavHighlight(groups: Ref<HTMLElement | null>, current: Readonly<Ref<string>>) {
  let shown = false;
  let observer: ResizeObserver | null = null;

  function seek(highlight: HTMLElement, button: HTMLElement) {
    highlight.style.transform = `translate(${button.offsetLeft}px, ${button.offsetTop}px)`;
    highlight.style.width = `${button.offsetWidth}px`;
    highlight.style.height = `${button.offsetHeight}px`;
  }

  // snap: the first show, a resize, or a return from a page without a row.
  // The highlight is put in place with transitions off, then removed from
  // .placing, so it fades in instead of sliding from where it was last seen.
  function sync(snap: boolean) {
    const node = groups.value;
    const highlight = node?.querySelector<HTMLElement>(".nav-highlight");
    if (!node || !highlight) return;
    const button = node.querySelector<HTMLElement>('button[aria-current="page"]');
    if (!button) {
      highlight.classList.remove("on");
      node.classList.remove("glide");
      shown = false;
      return;
    }
    const place = snap || !shown;
    if (place) highlight.classList.add("placing");
    seek(highlight, button);
    if (place) { void highlight.offsetWidth; highlight.classList.remove("placing"); }
    highlight.classList.add("on");
    node.classList.add("glide");
    shown = true;
  }

  function observe() {
    observer?.disconnect();
    observer = null;
    if (typeof ResizeObserver === "undefined" || !groups.value) return;
    observer = new ResizeObserver(() => sync(true));
    observer.observe(groups.value);
  }

  onMounted(() => { observe(); sync(true); });
  watch(groups, () => { observe(); sync(true); }, { flush: "post" });
  watch(current, () => sync(false), { flush: "post" });
  onUnmounted(() => { observer?.disconnect(); observer = null; });
}
