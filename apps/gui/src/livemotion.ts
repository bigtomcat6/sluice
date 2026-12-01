// Framework-free motion state for the live page: time is always passed in, so
// every timing rule can be tested without a browser. The composable owns frames and DOM writes.
export const MOVE_MS = 240, ENTER_DELAY_MS = 80, ENTER_ALPHA_MS = 200, ENTER_SCALE_MS = 240, EDGE_ENTER_DELAY_MS = 120, EDGE_ENTER_MS = 200, EDGE_LEAVE_MS = 140, LEAVE_MS = 160, YIELD_DELAY_MS = 120;
export const moveEase = (t: number) => 1 - (1 - t) ** 3;
export const linearEase = (t: number) => t;
// cubic-bezier(.2, .8, .2, 1), solved for x with a few Newton steps.
export function scaleEase(t: number) {
  const ax = 1 - 3 * .2 + 3 * .2, bx = 3 * .2 - 6 * .2, cx = 3 * .2;
  let u = t;
  for (let i = 0; i < 6; i++) {
    const x = ((ax * u + bx) * u + cx) * u - t, dx = (3 * ax * u + 2 * bx) * u + cx;
    if (Math.abs(dx) < 1e-6) break;
    u -= x / dx;
  }
  return 3 * (1 - u) * (1 - u) * u * .8 + 3 * (1 - u) * u * u + u * u * u;
}
export class Track {
  value: number; private from: number; to: number; private start = 0; private duration = 0; private ease = linearEase;
  constructor(value: number) { this.value = this.from = this.to = value; }
  // Always continues from the displayed value, so retargeting mid-flight cannot jump.
  go(to: number, now: number, delay: number, duration: number, ease = linearEase) { this.from = this.value; this.to = to; this.start = now + delay; this.duration = duration; this.ease = ease; }
  snap(value = this.to) { this.value = this.from = this.to = value; this.duration = 0; }
  get moving() { return this.value !== this.to; }
  step(now: number) {
    if (!this.moving) return;
    const t = this.duration <= 0 ? 1 : Math.min(1, Math.max(0, (now - this.start) / this.duration));
    this.value = t >= 1 ? this.to : this.from + (this.to - this.from) * this.ease(t);
  }
}
export interface Slot { key: string; y: Track; alpha: Track; scale: Track; leaving: boolean; faded: boolean }
export interface Wire { key: string; from: string; to: string; offset1: number; offset2: number; alpha: Track; leaving: boolean; frozen: { y1: number; y2: number } | null }
export interface LayoutTarget {
  cards: { key: string; y: number; faded: boolean }[];
  wires: { key: string; from: string; to: string; offset1: number; offset2: number }[];
  height: number;
}
export class LiveLayout {
  slots = new Map<string, Slot>(); wires = new Map<string, Wire>(); height = new Track(0);
  get busy() {
    if (this.height.moving) return true;
    for (const s of this.slots.values()) if (s.y.moving || s.alpha.moving || s.scale.moving) return true;
    for (const w of this.wires.values()) if (w.alpha.moving) return true;
    return false;
  }
  // Live wires hang off their cards' displayed positions, so ends can never leave a moving card.
  ys(w: Wire) {
    if (w.frozen) return w.frozen;
    return { y1: (this.slots.get(w.from)?.y.value ?? 0) + w.offset1, y2: (this.slots.get(w.to)?.y.value ?? 0) + w.offset2 };
  }
  update(target: LayoutTarget, now: number, animate: boolean) {
    const nextCards = new Map(target.cards.map(c => [c.key, c])), nextWires = new Map(target.wires.map(w => [w.key, w]));
    let cardLeft = false;
    for (const [key, slot] of this.slots) if (!nextCards.has(key) && !slot.leaving) cardLeft = true;
    const yieldDelay = cardLeft ? YIELD_DELAY_MS : 0;
    // Freeze leaving wires before any card moves underneath them.
    for (const [key, wire] of this.wires) {
      if (nextWires.has(key) || wire.leaving) continue;
      wire.frozen = this.ys(wire); wire.leaving = true; wire.alpha.go(0, now, 0, EDGE_LEAVE_MS);
    }
    for (const [key, slot] of this.slots) {
      if (nextCards.has(key) || slot.leaving) continue;
      slot.leaving = true; slot.y.snap(slot.y.value); slot.alpha.go(0, now, 0, LEAVE_MS); slot.scale.go(.97, now, 0, LEAVE_MS, scaleEase);
    }
    for (const card of target.cards) {
      const slot = this.slots.get(card.key);
      if (!slot) {
        const fresh: Slot = { key: card.key, y: new Track(card.y), alpha: new Track(0), scale: new Track(.96), leaving: false, faded: card.faded };
        fresh.alpha.go(1, now, ENTER_DELAY_MS, ENTER_ALPHA_MS); fresh.scale.go(1, now, ENTER_DELAY_MS, ENTER_SCALE_MS, scaleEase);
        this.slots.set(card.key, fresh);
        continue;
      }
      slot.faded = card.faded;
      if (slot.leaving) { slot.leaving = false; slot.alpha.go(1, now, 0, ENTER_ALPHA_MS); slot.scale.go(1, now, 0, ENTER_SCALE_MS, scaleEase); }
      if (slot.y.to !== card.y) slot.y.go(card.y, now, yieldDelay, MOVE_MS, moveEase);
    }
    if (this.height.to !== target.height) this.height.go(target.height, now, yieldDelay, MOVE_MS, moveEase);
    for (const next of target.wires) {
      const wire = this.wires.get(next.key);
      if (!wire) {
        const fresh: Wire = { ...next, alpha: new Track(0), leaving: false, frozen: null };
        fresh.alpha.go(1, now, EDGE_ENTER_DELAY_MS, EDGE_ENTER_MS);
        this.wires.set(next.key, fresh);
        continue;
      }
      Object.assign(wire, { from: next.from, to: next.to, offset1: next.offset1, offset2: next.offset2 });
      if (wire.leaving) { wire.leaving = false; wire.frozen = null; wire.alpha.go(1, now, 0, EDGE_ENTER_MS); }
    }
    if (!animate) this.snap();
  }
  // Direct placement: first render, epoch change, a window restored, reduced motion.
  snap() {
    for (const [key, slot] of this.slots) { if (slot.leaving) this.slots.delete(key); else { slot.y.snap(); slot.alpha.snap(); slot.scale.snap(); } }
    for (const [key, wire] of this.wires) { if (wire.leaving) this.wires.delete(key); else wire.alpha.snap(); }
    this.height.snap();
  }
  step(now: number) {
    let removed = false;
    this.height.step(now);
    for (const [key, slot] of this.slots) {
      slot.y.step(now); slot.alpha.step(now); slot.scale.step(now);
      if (slot.leaving && !slot.alpha.moving) { this.slots.delete(key); removed = true; }
    }
    for (const [key, wire] of this.wires) {
      wire.alpha.step(now);
      if (wire.leaving && !wire.alpha.moving) { this.wires.delete(key); removed = true; }
    }
    return removed;
  }
}

// The tracked budget leaves room for a full 50-request burst plus running
// completion animations; count-only placeholders never take an active request's slot.
export const OUT_MS = 900, BACK_MS = 900, FAILOVER_BACK_MS = 620, FRESH_REQUEST_MS = 10000, MAX_DOTS = 64, RESUME_FLYING = 4, OVERLAP_HOLD_MS = 1000;
export const flightEase = (k: number) => (1 - Math.cos(Math.PI * k)) / 2;
export type DotPhase = "out" | "held" | "back" | "error";
export type DotFinal = "ok" | "fail" | "plain";
export interface DotRequest { id: string; link: string; route: string; final: DotFinal | null; startedAt: number; session: string }
export interface DotEdge { key: string; link: string; route: string; color: string; unknown: number }
export interface DotInput { requests: DotRequest[]; edges: DotEdge[]; bindings: Map<string, string> }
export interface Dot { key: string; requestId: string | null; edge: string; link: string; route: string; color: string; phase: DotPhase; start: number; duration: number; final: DotFinal | null; next: string | null; returning: boolean; flash: boolean; restedAt: number | null }
export interface DotEvents { flash: string[]; bump: string[]; shake: string[] }
// Paint order at a shared position: errors carry the most meaning, then real
// moving dots, real waiting dots, and finally count-only placeholders.
export function dotPaintRank(dot: Dot) {
  if (dot.phase === "error") return 0;
  if (dot.requestId === null) return 4;
  return dot.phase === "out" ? 1 : dot.phase === "back" ? 2 : 3;
}
export interface DotPlacement { key: string; x: number; y: number; radius: number; rank: number; look: string; moving: boolean; restedAt: number | null }
// Greedy per-frame culling: a lower-priority dot disappears only where an
// identical circle is already drawn (same position, color and state). A moving
// dot is never culled, and one that has just reached a wire's end keeps its
// circle for OVERLAP_HOLD_MS, so a ball cannot vanish mid-flight or right at
// the shared endpoint. Hidden dots are reconsidered every frame, and routing
// state and counters stay untouched.
export function paintedDots(points: DotPlacement[], now: number) {
  const painted = new Set<string>(), placed: DotPlacement[] = [];
  for (const point of [...points].sort((a, b) => a.rank - b.rank || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0))) {
    const fresh = point.moving || (point.restedAt !== null && now - point.restedAt < OVERLAP_HOLD_MS);
    if (!fresh && placed.some(p => p.look === point.look && (p.x - point.x) ** 2 + (p.y - point.y) ** 2 < (p.radius + point.radius) ** 2)) continue;
    placed.push(point); painted.add(point.key);
  }
  return painted;
}
const edgeKey = (link: string, route: string) => `${link}|${route}`;
// One dot per request, driven only by snapshots. A running flight always finishes
// its leg, so even a request that ends instantly shows the whole round trip.
export class LiveDots {
  dots = new Map<string, Dot>(); changed = false; reduced = false;
  private seen = new Set<string>(); private undrawn = new Set<string>(); private bindings = new Map<string, string>(); private edges = new Map<string, DotEdge>();
  private events: DotEvents = { flash: [], bump: [], shake: [] };
  get flying() { for (const dot of this.dots.values()) if (dot.phase !== "held") return true; return false; }
  flows() { return new Set([...this.dots.values()].map(dot => dot.edge)); }
  drain() { const events = this.events; this.events = { flash: [], bump: [], shake: [] }; return events; }
  // Where a dot sits along its wire, 0 at the route card and 1 at the target card.
  static fraction(dot: Dot, now: number) {
    if (dot.phase === "held") return 1;
    const k = Math.min(1, Math.max(0, (now - dot.start) / dot.duration));
    return dot.phase === "out" ? flightEase(k) : 1 - flightEase(k);
  }
  private evict(match: (dot: Dot) => boolean) {
    for (const dot of this.dots.values()) if (match(dot)) { this.dots.delete(dot.key); return true; }
    return false;
  }
  private room(active: boolean) {
    if (this.dots.size < MAX_DOTS) return true;
    if (this.evict(dot => dot.requestId === null)) return true;
    if (!active) return false;
    // An active request outranks a finished dot's return animation; keep error
    // and success rings as long as the active burst allows.
    return this.evict(dot => dot.final !== null && !dot.returning && dot.phase !== "error")
      || this.evict(dot => dot.final !== null && !dot.returning)
      || this.evict(dot => dot.final !== null);
  }
  private add(r: DotRequest, phase: "out" | "held", now: number) {
    const edge = this.edges.get(edgeKey(r.link, r.route));
    if (!edge || !this.room(r.final === null)) { if (!r.final) this.undrawn.add(r.id); return; }
    const previous = this.bindings.get(r.session);
    this.dots.set(r.id, { key: r.id, requestId: r.id, edge: edge.key, link: r.link, route: r.route, color: edge.color, phase, start: now, duration: OUT_MS, final: r.final, next: null, returning: false, flash: previous !== undefined && previous !== r.route, restedAt: null });
    this.changed = true;
  }
  private remove(dot: Dot) { this.dots.delete(dot.key); this.changed = true; }
  private retarget(dot: Dot, route: string) { dot.route = route; dot.edge = edgeKey(dot.link, route); dot.next = null; }
  // A dot has reached a point where it may act on what the snapshots said meanwhile.
  private decide(dot: Dot, now: number) {
    if (this.reduced) {
      if (dot.final) return this.remove(dot);
      if (dot.next) { this.retarget(dot, dot.next); if (!this.edges.has(dot.edge)) this.remove(dot); else this.changed = true; }
      return;
    }
    const before = dot.phase;
    if (dot.next && dot.next !== dot.route) { dot.phase = "error"; dot.returning = true; dot.start = now; dot.duration = FAILOVER_BACK_MS; }
    else if (dot.final) {
      dot.phase = dot.final === "fail" ? "error" : "back"; dot.start = now; dot.duration = BACK_MS;
      if (dot.final === "fail") this.events.shake.push(dot.route);
    } else dot.phase = "held";
    // A dot that just arrived waits out the overlap hold before an identical
    // resting dot may stand in for it; one that starts moving is fresh again.
    if (dot.phase !== before) { dot.restedAt = dot.phase === "held" ? now : null; this.changed = true; }
  }
  private arrive(dot: Dot, now: number) {
    if (dot.phase === "out") {
      if (dot.flash) { dot.flash = false; this.events.flash.push(dot.route); }
      return this.decide(dot, now);
    }
    this.events.bump.push(dot.link);
    if (!dot.returning) return this.remove(dot);
    dot.returning = false;
    this.retarget(dot, dot.next ?? dot.route);
    if (!this.edges.has(dot.edge)) return this.remove(dot);
    dot.phase = "out"; dot.start = now; dot.duration = OUT_MS; dot.restedAt = null; this.changed = true;
  }
  private syncUnknown() {
    const wanted = new Set<string>();
    for (const edge of this.edges.values()) for (let i = 0; i < edge.unknown && i < MAX_DOTS; i++) wanted.add(`count:${edge.key}:${i}`);
    for (const dot of this.dots.values()) if (dot.requestId === null && !wanted.has(dot.key)) this.remove(dot);
    for (const edge of this.edges.values()) for (let i = 0; i < edge.unknown && i < MAX_DOTS; i++) {
      const key = `count:${edge.key}:${i}`;
      if (this.dots.has(key) || this.dots.size >= MAX_DOTS) continue;
      // Known only as a count: no start time or end to fly between, so it only waits.
      this.dots.set(key, { key, requestId: null, edge: edge.key, link: edge.link, route: edge.route, color: edge.color, phase: "held", start: 0, duration: 0, final: null, next: null, returning: false, flash: false, restedAt: null });
      this.changed = true;
    }
  }
  observe(input: DotInput, now: number, wallClock: number) {
    this.edges = new Map(input.edges.map(e => [e.key, e]));
    const byId = new Map(input.requests.map(r => [r.id, r]));
    for (const dot of [...this.dots.values()]) {
      if (dot.requestId === null) continue;
      const r = byId.get(dot.requestId);
      // Sliding out of the recent list is the only news such a request will ever get.
      if (!r) dot.final ??= "plain";
      else {
        if (r.route !== dot.route) dot.next = r.route; else if (!dot.returning) dot.next = null;
        if (r.final) dot.final = r.final;
      }
      if (!this.edges.has(dot.edge)) { if (r && !r.final) this.undrawn.add(r.id); this.remove(dot); continue; }
      if (dot.phase === "held") this.decide(dot, now);
    }
    for (const r of input.requests) {
      if (this.seen.has(r.id)) continue;
      if (wallClock - r.startedAt > FRESH_REQUEST_MS || this.reduced && r.final) continue;
      this.add(r, this.reduced ? "held" : "out", now);
    }
    for (const id of [...this.undrawn]) {
      const r = byId.get(id);
      if (!r || r.final) { this.undrawn.delete(id); continue; }
      if (this.dots.has(id)) { this.undrawn.delete(id); continue; }
      // A finished return keeps its animation; only a genuinely free slot draws
      // the skipped request. Input additions still evict finished/synthetic dots.
      if (this.edges.has(edgeKey(r.link, r.route)) && this.dots.size < MAX_DOTS) { this.undrawn.delete(id); this.add(r, "held", now); }
    }
    this.syncUnknown();
    this.seen = new Set(byId.keys()); this.bindings = input.bindings;
  }
  // First render, a new epoch or a restored window: nothing replays. What is still
  // running shows up, and only the newest few fly there.
  resync(input: DotInput, now: number) {
    this.dots.clear(); this.undrawn.clear(); this.changed = true; this.drain();
    this.edges = new Map(input.edges.map(e => [e.key, e])); this.bindings = new Map();
    const running = input.requests.filter(r => !r.final).sort((a, b) => b.startedAt - a.startedAt);
    running.forEach((r, i) => this.add(r, !this.reduced && i < RESUME_FLYING ? "out" : "held", now));
    this.syncUnknown();
    this.seen = new Set(input.requests.map(r => r.id)); this.bindings = input.bindings;
  }
  tick(now: number) {
    for (const dot of [...this.dots.values()]) if (dot.phase !== "held" && now - dot.start >= dot.duration) this.arrive(dot, now);
  }
}
