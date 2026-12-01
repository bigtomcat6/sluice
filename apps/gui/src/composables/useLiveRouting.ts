import { computed, onMounted, onUnmounted, onUpdated, ref, shallowRef, watch, type Ref, type ShallowRef } from "vue";
import type { Snapshot } from "../control/api/schema";
import { LiveDots, LiveLayout, dotPaintRank, paintedDots, type Dot, type DotPlacement, type LayoutTarget } from "../livemotion";
import { calm } from "../motion";
import { CARD_HEIGHT, LINK_WIDTH, ROW_HEIGHT, dotInput, edgePath, edgeSamples, pointAlong, projectLive, type Edge, type EdgeSamples, type LiveLink, type LiveRoute, type LiveView } from "../livepure";

const GAP = ROW_HEIGHT - CARD_HEIGHT, DOT_INSET = 6, FLASH_MS = 700, BUMP_MS = 300, SHAKE_MS = 450;
const layoutTarget = (v: LiveView): LayoutTarget => ({
  cards: [...v.links.map(l => ({ key: `link:${l.id}`, y: l.y, faded: l.faded })), ...v.routes.map(r => ({ key: `route:${r.key}`, y: r.y, faded: r.faded }))],
  wires: v.edges.map(e => ({ key: e.key, from: `link:${e.link}`, to: `route:${e.route}`, offset1: e.offset1, offset2: e.offset2 })),
  height: v.height - GAP,
});

export function useLiveRouting(snapshot: () => Snapshot, panel: Ref<HTMLElement | null>, connected: () => boolean | undefined = () => undefined) {
  const now = ref(Date.now()), width = ref(window.innerWidth), filter = ref("");
  const reduced = ref(false), flashes = shallowRef(new Set<string>()), bumps = shallowRef(new Set<string>()), shakes = shallowRef(new Set<string>());
  const dotList = shallowRef<Dot[]>([]), flowing = shallowRef(new Set<string>());
  const options = computed(() => ({ now: now.value, width: width.value, filter: filter.value, connected: connected() }));
  const view = computed(() => projectLive(snapshot(), options.value));
  // Cards and wires leaving stay rendered, frozen, until their fade ends.
  const leaving = shallowRef<{ links: LiveLink[]; routes: LiveRoute[]; edges: Edge[] }>({ links: [], routes: [], edges: [] });
  const links = computed(() => [...view.value.links, ...leaving.value.links]);
  const routes = computed(() => [...view.value.routes, ...leaving.value.routes]);
  const edges = computed(() => [...view.value.edges, ...leaving.value.edges]);
  const layout = new LiveLayout(), dots = new LiveDots();
  // Wire geometry is sampled once per shape; only a wire whose ends move costs anything per frame.
  const shapes = new Map<string, EdgeSamples>();
  const shapeOf = (x1: number, y1: number, x2: number, y2: number) => {
    const key = `${x1},${y1},${x2},${y2}`; let shape = shapes.get(key);
    if (!shape) { if (shapes.size >= 64) shapes.clear(); shape = edgeSamples(x1, y1, x2, y2); shapes.set(key, shape); }
    return shape;
  };
  let settled: LiveView | null = null, epoch = "", frameId: number | undefined, lastFrame = 0;
  const elements = new Map<string, HTMLElement | SVGElement>();
  function indexElements() {
    elements.clear();
    panel.value?.querySelectorAll<HTMLElement | SVGElement>("[data-link], [data-route], .live-edge, [data-flow], [data-dot]").forEach(el => {
      const d = el.dataset;
      elements.set(d.link !== undefined ? `link:${d.link}` : d.route !== undefined ? `route:${d.route}` : d.flow !== undefined ? `flow:${d.flow}` : d.dot !== undefined ? `dot:${d.dotKey}` : `edge:${d.edge}`, el);
    });
  }
  function writeLayout() {
    if (panel.value) panel.value.style.height = `${layout.height.value}px`;
    const x2 = view.value.routeX;
    for (const slot of layout.slots.values()) {
      const el = elements.get(slot.key); if (!el) continue;
      el.style.transform = `translateY(${slot.y.value}px)`;
      if (slot.alpha.moving || slot.scale.moving) {
        // Inline values win over the CSS fade only while a tween runs; the class takes over afterwards.
        el.style.transition = "none"; el.style.opacity = String(slot.alpha.value * (slot.faded ? .45 : 1)); el.style.setProperty("scale", String(slot.scale.value));
      } else { el.style.removeProperty("transition"); el.style.removeProperty("opacity"); el.style.removeProperty("scale"); }
    }
    for (const wire of layout.wires.values()) {
      const el = elements.get(`edge:${wire.key}`); if (!el) continue;
      const { y1, y2 } = layout.ys(wire), d = edgePath(LINK_WIDTH, y1, x2, y2);
      el.querySelectorAll("path").forEach(p => { if (p.getAttribute("d") !== d) p.setAttribute("d", d); });
      if (wire.alpha.moving) el.style.opacity = String(wire.alpha.value); else el.style.removeProperty("opacity");
      const flow = elements.get(`flow:${wire.key}`);
      if (flow) { if (flow.getAttribute("d") !== d) flow.setAttribute("d", d); if (wire.alpha.moving) flow.style.opacity = String(wire.alpha.value); else flow.style.removeProperty("opacity"); }
    }
  }
  function writeDots(at: number) {
    const x2 = view.value.routeX, placements: { point: DotPlacement; el: HTMLElement | SVGElement }[] = [];
    for (const dot of dots.dots.values()) {
      const el = elements.get(`dot:${dot.key}`), wire = layout.wires.get(dot.edge);
      if (!el || !wire) continue;
      const { y1, y2 } = layout.ys(wire), shape = shapeOf(LINK_WIDTH, y1, x2, y2);
      const { x, y } = pointAlong(shape, DOT_INSET + LiveDots.fraction(dot, at) * Math.max(0, shape.total - 2 * DOT_INSET));
      placements.push({ el, point: { key: dot.key, x, y, radius: dot.phase === "out" || dot.phase === "held" ? 4.5 : 4, rank: dotPaintRank(dot), look: `${dot.color}|${dot.phase}`, moving: dot.phase !== "held", restedAt: dot.restedAt } });
    }
    const painted = paintedDots(placements.map(({ point }) => point), at);
    for (const { point, el } of placements) {
      if (!painted.has(point.key)) {
        if (el.style.display !== "none") el.style.display = "none";
        continue;
      }
      const cx = point.x.toFixed(2), cy = point.y.toFixed(2);
      if (el.getAttribute("cx") !== cx) el.setAttribute("cx", cx);
      if (el.getAttribute("cy") !== cy) el.setAttribute("cy", cy);
      if (el.style.display === "none") el.style.removeProperty("display");
    }
  }
  const pulseTimers = new Set<ReturnType<typeof setTimeout>>();
  function pulse(target: ShallowRef<Set<string>>, key: string, ms: number) {
    target.value = new Set([...target.value, key]);
    const timer = setTimeout(() => { pulseTimers.delete(timer); const next = new Set(target.value); next.delete(key); target.value = next; }, ms);
    pulseTimers.add(timer);
  }
  function clearPulses() { pulseTimers.forEach(clearTimeout); pulseTimers.clear(); flashes.value = new Set(); bumps.value = new Set(); shakes.value = new Set(); }
  function publishDots() {
    const events = dots.drain();
    for (const key of events.flash) pulse(flashes, key, FLASH_MS);
    for (const key of events.bump) pulse(bumps, key, BUMP_MS);
    for (const key of events.shake) pulse(shakes, key, SHAKE_MS);
    if (!dots.changed) return;
    dots.changed = false; dotList.value = [...dots.dots.values()]; flowing.value = dots.flows();
  }
  function schedule() { if (frameId === undefined && !document.hidden && (layout.busy || dots.flying)) { lastFrame = performance.now(); frameId = requestAnimationFrame(frame); } }
  function cancelFrame() { if (frameId !== undefined) cancelAnimationFrame(frameId); frameId = undefined; }
  function dropFinished() {
    const has = (key: string) => layout.slots.get(key)?.leaving === true, wire = (key: string) => layout.wires.get(key)?.leaving === true;
    const was = leaving.value, next = { links: was.links.filter(l => has(`link:${l.id}`)), routes: was.routes.filter(r => has(`route:${r.key}`)), edges: was.edges.filter(e => wire(e.key)) };
    if (next.links.length !== was.links.length || next.routes.length !== was.routes.length || next.edges.length !== was.edges.length) leaving.value = next;
  }
  function frame() {
    frameId = undefined;
    const at = performance.now();
    // Frames stop while hidden; after a long gap the animation would only replay stale motion.
    if (at - lastFrame > 1000) { layout.snap(); dots.resync(dotInput(snapshot(), view.value), at); clearPulses(); }
    else { layout.step(at); dots.tick(at); }
    lastFrame = at;
    dropFinished(); publishDots(); writeLayout(); writeDots(at);
    if (layout.busy || dots.flying) frameId = requestAnimationFrame(frame);
  }
  // Runs before render, so a card that just left is still in this render's list.
  function syncLayout() {
    const v = view.value, at = performance.now(), s = snapshot();
    const animate = settled !== null && !reduced.value && !document.hidden && s.server_epoch === epoch;
    const previous = settled, was = leaving.value;
    if (animate && previous) {
      const links = previous.links.filter(l => !v.links.some(x => x.id === l.id) && !was.links.some(x => x.id === l.id)).map(l => ({ ...l, leaving: true }));
      const routes = previous.routes.filter(r => !v.routes.some(x => x.key === r.key) && !was.routes.some(x => x.key === r.key)).map(r => ({ ...r, leaving: true }));
      const edges = previous.edges.filter(e => !v.edges.some(x => x.key === e.key) && !was.edges.some(x => x.key === e.key)).map(e => ({ ...e, leaving: true }));
      if (links.length || routes.length || edges.length) leaving.value = { links: [...was.links, ...links], routes: [...was.routes, ...routes], edges: [...was.edges, ...edges] };
    }
    layout.update(layoutTarget(v), at, animate);
    if (!document.hidden) {
      if (settled === null || s.server_epoch !== epoch) { dots.resync(dotInput(s, v), at); clearPulses(); }
      else dots.observe(dotInput(s, v), at, now.value);
      publishDots();
    }
    if (leaving.value.links.length || leaving.value.routes.length || leaving.value.edges.length) leaving.value = { links: leaving.value.links.filter(l => !v.links.some(x => x.id === l.id) && layout.slots.has(`link:${l.id}`)), routes: leaving.value.routes.filter(r => !v.routes.some(x => x.key === r.key) && layout.slots.has(`route:${r.key}`)), edges: leaving.value.edges.filter(e => !v.edges.some(x => x.key === e.key) && layout.wires.has(e.key)) };
    settled = v; epoch = s.server_epoch;
    schedule();
  }
  function placeNow() {
    const at = performance.now();
    layout.snap(); dots.resync(dotInput(snapshot(), view.value), at); clearPulses(); dropFinished(); publishDots();
    indexElements(); writeLayout(); writeDots(at); schedule();
  }
  watch(view, syncLayout, { flush: "pre" });
  onUpdated(() => { indexElements(); writeLayout(); writeDots(performance.now()); });
  let clock: ReturnType<typeof setInterval> | undefined, observer: ResizeObserver | undefined, media: MediaQueryList | undefined;
  function visibility() {
    if (document.hidden) { if (clock !== undefined) clearInterval(clock); clock = undefined; cancelFrame(); }
    else { placeNow(); now.value = Date.now(); if (clock === undefined) clock = setInterval(() => { now.value = Date.now(); }, 1000); }
  }
  function motionChanged() { reduced.value = dots.reduced = calm(); cancelFrame(); placeNow(); }
  function resizeFallback() { width.value = panel.value?.clientWidth || window.innerWidth; }
  onMounted(() => {
    media = window.matchMedia?.("(prefers-reduced-motion: reduce)"); motionChanged(); media?.addEventListener("change", motionChanged);
    visibility(); document.addEventListener("visibilitychange", visibility);
    resizeFallback();
    syncLayout(); indexElements(); writeLayout(); writeDots(performance.now());
    if (typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(entries => { const size = entries[0]?.contentRect.width; if (size && size !== width.value) width.value = size; });
      if (panel.value) observer.observe(panel.value);
    } else window.addEventListener("resize", resizeFallback);
  });
  onUnmounted(() => {
    if (clock !== undefined) clearInterval(clock); clearPulses(); cancelFrame(); observer?.disconnect();
    document.removeEventListener("visibilitychange", visibility); window.removeEventListener("resize", resizeFallback); media?.removeEventListener("change", motionChanged);
  });
  return { view, links, routes, edges, width, filter, reduced, flashes, bumps, shakes, dots: dotList, flowing };
}
