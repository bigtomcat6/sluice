import { describe, expect, it } from "vitest";
import { CARD_HEIGHT, ROW_HEIGHT } from "../src/livepure";
import { LiveDots, LiveLayout, MAX_DOTS, flightEase, moveEase, paintedDots, scaleEase, type DotEdge, type DotInput, type DotPlacement, type DotRequest, type LayoutTarget } from "../src/livemotion";

const card = (key: string, y: number) => ({ key, y, faded: false });
const wire = (key: string, from: string, to: string) => ({ key, from, to, offset1: 14, offset2: 14 });
// Two rows are two pitches less the gap the stage reserves below the last card.
const target = (cards: LayoutTarget["cards"], wires: LayoutTarget["wires"] = [], height = cards.length * ROW_HEIGHT - (ROW_HEIGHT - CARD_HEIGHT)): LayoutTarget => ({ cards, wires, height });
const placed = (t: LayoutTarget) => { const l = new LiveLayout(); l.update(t, 0, false); return l; };
const run = (l: LiveLayout, now: number) => { l.step(now); return l; };

describe("layout timing", () => {
  const two = target([card("a", 0), card("b", ROW_HEIGHT)]);
  it("places directly on first render", () => {
    const l = placed(two);
    expect(l.busy).toBe(false); expect(l.slots.get("b")!.y.value).toBe(ROW_HEIGHT); expect(l.slots.get("a")!.alpha.value).toBe(1); expect(l.height.value).toBe(2 * ROW_HEIGHT - (ROW_HEIGHT - CARD_HEIGHT));
  });
  it("an appearance moves others at once and fades the new card in after 80ms", () => {
    const l = placed(two);
    l.update(target([card("n", 0), card("a", ROW_HEIGHT), card("b", 2 * ROW_HEIGHT)], [wire("w", "n", "b")]), 1000, true);
    const fresh = l.slots.get("n")!, a = l.slots.get("a")!, w = l.wires.get("w")!;
    expect(fresh.y.value).toBe(0);
    run(l, 1040); expect(a.y.value).toBeCloseTo(ROW_HEIGHT * moveEase(40 / 240)); expect(l.height.value).toBeGreaterThan(2 * ROW_HEIGHT - (ROW_HEIGHT - CARD_HEIGHT));
    expect(fresh.alpha.value).toBe(0); expect(fresh.scale.value).toBe(.96); expect(w.alpha.value).toBe(0);
    run(l, 1180); expect(fresh.alpha.value).toBeCloseTo(.5); expect(fresh.scale.value).toBeCloseTo(.96 + .04 * scaleEase(100 / 240));
    run(l, 1220); expect(w.alpha.value).toBeCloseTo(.5);
    run(l, 1240); expect(a.y.value).toBe(ROW_HEIGHT); expect(l.height.value).toBe(3 * ROW_HEIGHT - (ROW_HEIGHT - CARD_HEIGHT));
    run(l, 1320); expect(fresh.scale.value).toBe(1); expect(fresh.alpha.value).toBe(1); expect(w.alpha.value).toBe(1);
    expect(l.busy).toBe(false);
  });
  it("a disappearance fades first and closes the gap after 120ms", () => {
    const l = placed(target([card("a", 0), card("b", ROW_HEIGHT)], [wire("w", "a", "b")]));
    l.update(target([card("b", 0)]), 1000, true);
    const gone = l.slots.get("a")!, b = l.slots.get("b")!;
    expect(gone.leaving).toBe(true); expect(l.wires.get("w")!.leaving).toBe(true);
    run(l, 1070); expect(l.wires.get("w")!.alpha.value).toBeCloseTo(.5); expect(gone.alpha.value).toBeCloseTo(1 - 70 / 160);
    expect(b.y.value).toBe(ROW_HEIGHT); expect(l.height.value).toBe(2 * ROW_HEIGHT - (ROW_HEIGHT - CARD_HEIGHT));
    run(l, 1140); expect(l.wires.has("w")).toBe(false);
    run(l, 1160); expect(l.slots.has("a")).toBe(false);
    run(l, 1240); expect(b.y.value).toBeCloseTo(ROW_HEIGHT * (1 - moveEase(.5))); expect(l.height.value).toBeLessThan(2 * ROW_HEIGHT - (ROW_HEIGHT - CARD_HEIGHT));
    run(l, 1360); expect(b.y.value).toBe(0); expect(l.height.value).toBe(CARD_HEIGHT); expect(l.busy).toBe(false);
  });
  it("one in and one out yields after 120ms, with the new card still on its own delay", () => {
    const l = placed(two);
    l.update(target([card("n", 0), card("b", 2 * ROW_HEIGHT)]), 1000, true);
    run(l, 1100); expect(l.slots.get("b")!.y.value).toBe(ROW_HEIGHT); expect(l.slots.get("a")!.alpha.value).toBeLessThan(1); expect(l.slots.get("n")!.alpha.value).toBeCloseTo(.1);
    run(l, 1240); expect(l.slots.get("b")!.y.value).toBeCloseTo(ROW_HEIGHT + ROW_HEIGHT * moveEase(.5));
  });
  it("retargets from the displayed value without jumping", () => {
    const l = placed(two);
    l.update(target([card("a", 0), card("b", 2 * ROW_HEIGHT)]), 1000, true); run(l, 1120);
    const shown = l.slots.get("b")!.y.value; expect(shown).toBeGreaterThan(ROW_HEIGHT); expect(shown).toBeLessThan(2 * ROW_HEIGHT);
    l.update(target([card("a", 0), card("b", 0)]), 1120, true);
    expect(l.slots.get("b")!.y.value).toBe(shown);
    run(l, 1136); const next = l.slots.get("b")!.y.value; expect(next).toBeLessThan(shown); expect(shown - next).toBeLessThan(40);
    run(l, 1360); expect(l.slots.get("b")!.y.value).toBe(0);
  });
  it("freezes a leaving wire but keeps live wires on their moving cards", () => {
    const l = placed(target([card("a", 0), card("b", ROW_HEIGHT), card("c", 2 * ROW_HEIGHT)], [wire("gone", "a", "c"), wire("live", "b", "c")]));
    l.update(target([card("b", 0), card("c", ROW_HEIGHT)], [wire("live", "b", "c")]), 1000, true); run(l, 1125);
    const frozen = l.ys(l.wires.get("gone")!); expect(frozen).toEqual({ y1: 14, y2: 2 * ROW_HEIGHT + 14 });
    run(l, 1200); const live = l.ys(l.wires.get("live")!);
    expect(live.y1).toBe(l.slots.get("b")!.y.value + 14); expect(live.y2).toBe(l.slots.get("c")!.y.value + 14);
  });
  it("brings a leaving card back from its current opacity and scale", () => {
    const l = placed(two);
    l.update(target([card("b", 0)]), 1000, true); run(l, 1080);
    const a = l.slots.get("a")!, shown = a.alpha.value; expect(shown).toBeCloseTo(.5);
    l.update(two, 1080, true);
    expect(a.leaving).toBe(false); expect(a.alpha.value).toBe(shown);
    run(l, 1180); expect(a.alpha.value).toBeCloseTo(.75); run(l, 1400); expect(a.alpha.value).toBe(1); expect(a.scale.value).toBe(1); expect(a.y.value).toBe(0);
  });
  it("snaps when not animating, dropping anything still leaving", () => {
    const l = placed(two);
    l.update(target([card("b", 0)]), 1000, true); expect(l.slots.has("a")).toBe(true);
    l.update(target([card("n", 0), card("b", ROW_HEIGHT)], [wire("w", "n", "b")]), 1050, false);
    expect(l.slots.has("a")).toBe(false); expect(l.busy).toBe(false); expect(l.slots.get("n")!.alpha.value).toBe(1); expect(l.slots.get("b")!.y.value).toBe(ROW_HEIGHT);
  });
  it("is idle once settled, and for an unchanged target", () => {
    const l = placed(two); l.update(two, 1000, true); expect(l.busy).toBe(false);
  });
  it("eases by the spec's curves", () => {
    expect(moveEase(0)).toBe(0); expect(moveEase(1)).toBe(1); expect(moveEase(.5)).toBeCloseTo(.875);
    expect(scaleEase(0)).toBeCloseTo(0); expect(scaleEase(1)).toBeCloseTo(1); expect(scaleEase(.5)).toBeGreaterThan(.8);
  });
});

describe("request dots", () => {
  const EDGE_A = { key: "l|a|m", link: "l", route: "a|m", color: "var(--series-0)", unknown: 0 }, EDGE_B = { ...EDGE_A, key: "l|b|m", route: "b|m" };
  const WALL = 1_000_000;
  const req = (over: Partial<DotRequest> = {}): DotRequest => ({ id: "r1", link: "l", route: "a|m", final: null, startedAt: WALL, session: "l|s", ...over });
  const input = (requests: DotRequest[], edges = [EDGE_A, EDGE_B], bindings = new Map<string, string>()): DotInput => ({ requests, edges, bindings });
  const started = (requests: DotRequest[] = [], edges?: DotEdge[]) => { const d = new LiveDots(); d.resync(input(requests, edges), 0); return d; };
  const phase = (d: LiveDots, id = "r1") => d.dots.get(id)?.phase;
  const send = (d: LiveDots, requests: DotRequest[], now: number, edges?: DotEdge[], bindings?: Map<string, string>) => d.observe(input(requests, edges, bindings), now, WALL + now);

  it("walks a whole success: out, held, back, gone", () => {
    const d = started(); send(d, [req()], 0);
    expect(phase(d)).toBe("out"); expect(LiveDots.fraction(d.dots.get("r1")!, 450)).toBeCloseTo(.5);
    d.tick(899); expect(phase(d)).toBe("out"); d.tick(900); expect(phase(d)).toBe("held"); expect(d.flying).toBe(false); expect(LiveDots.fraction(d.dots.get("r1")!, 5000)).toBe(1);
    send(d, [req({ final: "ok" })], 3000); expect(phase(d)).toBe("back"); expect(d.flying).toBe(true);
    expect(LiveDots.fraction(d.dots.get("r1")!, 3450)).toBeCloseTo(.5); expect(d.drain()).toEqual({ flash: [], bump: [], shake: [] });
    d.tick(3900); expect(d.dots.has("r1")).toBe(false); expect(d.drain().bump).toEqual(["l"]);
  });
  it("final failure returns red and shakes the target as it leaves", () => {
    const d = started(); send(d, [req()], 0); d.tick(900);
    send(d, [req({ final: "fail" })], 2000); expect(phase(d)).toBe("error"); expect(d.drain().shake).toEqual(["a|m"]);
    expect(d.dots.get("r1")!.duration).toBe(900); d.tick(2900); expect(d.dots.size).toBe(0);
  });
  it("failover returns to the route card in 620ms, then flies to the new target", () => {
    const d = started(); send(d, [req()], 0); d.tick(900);
    send(d, [req({ route: "b|m" })], 2000); const dot = d.dots.get("r1")!;
    expect(dot).toMatchObject({ phase: "error", duration: 620, edge: "l|a|m" }); expect(d.drain().shake).toEqual([]);
    d.tick(2620); expect(dot).toMatchObject({ phase: "out", duration: 900, edge: "l|b|m", route: "b|m" });
    d.tick(3520); expect(dot.phase).toBe("held");
    send(d, [req({ route: "b|m", final: "ok" })], 4000); expect(dot.phase).toBe("back");
  });
  it("cancelled and interrupted requests return as a plain ring without a shake", () => {
    const d = started(); send(d, [req()], 0); d.tick(900);
    send(d, [req({ final: "plain" })], 1000); expect(phase(d)).toBe("back"); expect(d.drain().shake).toEqual([]);
  });
  it("treats sliding out of the recent list as an end", () => {
    const d = started(); send(d, [req()], 0); d.tick(900);
    send(d, [], 1000); expect(phase(d)).toBe("back"); d.tick(1900); expect(d.dots.size).toBe(0);
  });
  it("finishes the outbound leg before reacting, even when the request is already over", () => {
    const d = started(); send(d, [req({ final: "ok" })], 0);
    expect(phase(d)).toBe("out"); send(d, [req({ final: "ok" })], 100); expect(phase(d)).toBe("out");
    d.tick(900); expect(phase(d)).toBe("back"); d.tick(1800); expect(d.dots.size).toBe(0); expect(d.drain().bump).toEqual(["l"]);
  });
  it("applies a target change learned mid-flight only on arrival", () => {
    const d = started(); send(d, [req()], 0); send(d, [req({ route: "b|m" })], 300);
    expect(d.dots.get("r1")).toMatchObject({ phase: "out", edge: "l|a|m" }); d.tick(900); expect(d.dots.get("r1")).toMatchObject({ phase: "error", duration: 620 });
  });
  it("starts the overlap hold when a flight ends, keeps it across snapshots, and clears it on the way back", () => {
    const d = started(); send(d, [req()], 0);
    expect(d.dots.get("r1")!.restedAt).toBeNull();
    d.tick(899); expect(d.dots.get("r1")!.restedAt).toBeNull();
    d.tick(900); expect(d.dots.get("r1")).toMatchObject({ phase: "held", restedAt: 900 });
    send(d, [req()], 1800); expect(d.dots.get("r1")).toMatchObject({ phase: "held", restedAt: 900 });
    send(d, [req({ final: "ok" })], 2000); expect(d.dots.get("r1")).toMatchObject({ phase: "back", restedAt: null });
  });
  it("does not count dots that first appear at rest as fresh arrivals", () => {
    const running = Array.from({ length: 6 }, (_, i) => req({ id: `r${i}`, startedAt: WALL - i * 1000 }));
    const d = started(running);
    expect(d.dots.get("r0")).toMatchObject({ phase: "out", restedAt: null });
    expect(d.dots.get("r5")).toMatchObject({ phase: "held", restedAt: null });
    const counted = started([], [{ ...EDGE_A, unknown: 2 }]);
    for (const dot of counted.dots.values()) expect(dot.restedAt).toBeNull();
  });
  it("flies only requests started in the last 10 seconds, and only once", () => {
    const d = started();
    send(d, [req({ startedAt: WALL - 10000 })], 0); expect(phase(d)).toBe("out");
    send(d, [req({ startedAt: WALL - 10000 }), req({ id: "old", startedAt: WALL - 10001 })], 0); expect(d.dots.has("old")).toBe(false);
    d.tick(900); send(d, [req({ final: "ok" })], 1000); d.tick(1900); expect(d.dots.size).toBe(0);
    send(d, [req({ final: "ok" })], 2000); expect(d.dots.has("r1")).toBe(false);
  });
  it("does not replay finished requests on entry and flies at most the newest four back in", () => {
    const running = Array.from({ length: 6 }, (_, i) => req({ id: `r${i}`, startedAt: WALL - i * 1000 }));
    const d = started([...running, req({ id: "done", final: "ok" })]);
    expect(d.dots.has("done")).toBe(false);
    expect([...d.dots.values()].filter(x => x.phase === "out").map(x => x.key).sort()).toEqual(["r0", "r1", "r2", "r3"]);
    expect([...d.dots.values()].filter(x => x.phase === "held").map(x => x.key).sort()).toEqual(["r4", "r5"]);
    d.observe(input([...running, req({ id: "done", final: "ok" })]), 0, WALL); expect(d.dots.size).toBe(6);
  });
  it("caps simultaneous dots at MAX_DOTS, drawing a skipped request once there is room", () => {
    const many = Array.from({ length: MAX_DOTS + 10 }, (_, i) => req({ id: `r${i}` }));
    const d = started(); send(d, many, 0); expect(d.dots.size).toBe(MAX_DOTS);
    d.tick(900); send(d, many.map((r, i) => i < 3 ? { ...r, final: "ok" as const } : r), 1000); d.tick(1900);
    expect(d.dots.size).toBe(MAX_DOTS - 3); send(d, many.map((r, i) => i < 3 ? { ...r, final: "ok" as const } : r), 2000);
    expect(d.dots.size).toBe(MAX_DOTS); expect([...d.dots.values()].filter(x => x.phase === "held").length).toBe(MAX_DOTS);
  });
  it("keeps a 50-request burst when completed and count-only dots compete for the budget", () => {
    const completed = Array.from({ length: 30 }, (_, i) => req({ id: `done${i}`, final: "ok" }));
    const active = Array.from({ length: 50 }, (_, i) => req({ id: `active${i}` }));
    const counted = { ...EDGE_A, unknown: MAX_DOTS * 2 };
    const d = started([], [counted]);
    expect(d.dots.size).toBe(MAX_DOTS);
    send(d, [...completed, ...active], 0, [counted]);
    const tracked = new Set([...d.dots.values()].filter(x => x.requestId !== null).map(x => x.key));
    for (const r of active) expect(tracked.has(r.id)).toBe(true);
    expect([...d.dots.values()].filter(x => x.final === null).length).toBe(50);
    expect(d.dots.size).toBeLessThanOrEqual(MAX_DOTS);
    expect(MAX_DOTS).toBeGreaterThanOrEqual(50);
  });
  it("keeps a finished return animation, then draws a skipped request when its slot frees", () => {
    const full = Array.from({ length: MAX_DOTS }, (_, i) => req({ id: `r${i}` }));
    const d = started(); send(d, full, 0); d.tick(900);
    const extra = req({ id: "extra" });
    send(d, [...full, extra], 1000); expect(d.dots.has("extra")).toBe(false);
    const next = [...full, extra]; next[0] = { ...next[0]!, final: "ok" };
    send(d, next, 1100);
    expect(d.dots.has("extra")).toBe(false); expect(d.dots.get("r0")?.phase).toBe("back");
    d.tick(2000); send(d, next, 2100);
    expect(d.dots.has("extra")).toBe(true); expect(d.dots.has("r0")).toBe(false);
  });
  it("shows counted requests as waiting only, giving way to real requests", () => {
    const counted = { ...EDGE_A, unknown: 3 };
    const d = started([], [counted]);
    expect([...d.dots.values()].map(x => x.phase)).toEqual(["held", "held", "held"]); expect(d.flying).toBe(false);
    send(d, [], 100, [{ ...counted, unknown: 1 }]); expect(d.dots.size).toBe(1);
    const full = { ...EDGE_A, unknown: 100 }; send(d, [], 200, [full]); expect(d.dots.size).toBe(MAX_DOTS);
    send(d, [req()], 300, [full]); expect(d.dots.size).toBe(MAX_DOTS); expect(phase(d)).toBe("out");
  });
  it("ends a dot whose wire went away, and redraws its running request as waiting", () => {
    const d = started(); send(d, [req()], 0);
    send(d, [req()], 100, [EDGE_B]); expect(d.dots.has("r1")).toBe(false);
    send(d, [req()], 200, [EDGE_A, EDGE_B]); expect(phase(d)).toBe("held");
  });
  it("flashes on arrival only when the session was bound elsewhere in the previous snapshot", () => {
    const d = started(); send(d, [], 0, undefined, new Map([["l|s", "b|m"]]));
    send(d, [req()], 10, undefined, new Map([["l|s", "a|m"]])); expect(d.dots.get("r1")!.flash).toBe(true);
    d.tick(500); expect(d.drain().flash).toEqual([]); d.tick(910); expect(d.drain().flash).toEqual(["a|m"]);
    const same = started(); send(same, [], 0, undefined, new Map([["l|s", "a|m"]])); send(same, [req()], 10, undefined, new Map([["l|s", "a|m"]]));
    same.tick(910); expect(same.drain().flash).toEqual([]);
    const fresh = started(); send(fresh, [req()], 0, undefined, new Map([["l|s", "a|m"]])); fresh.tick(900); expect(fresh.drain().flash).toEqual([]);
  });
  it("reduced motion never flies: waiting while running, gone at the end, no events", () => {
    const d = new LiveDots(); d.reduced = true; d.resync(input([]), 0); send(d, [req()], 0);
    expect(phase(d)).toBe("held"); expect(d.flying).toBe(false);
    send(d, [req({ route: "b|m" })], 100); expect(d.dots.get("r1")).toMatchObject({ phase: "held", edge: "l|b|m" });
    send(d, [req({ route: "b|m", final: "fail" })], 200); expect(d.dots.size).toBe(0); expect(d.drain()).toEqual({ flash: [], bump: [], shake: [] });
    send(d, [req({ id: "r2", final: "ok" })], 300); expect(d.dots.size).toBe(0);
    const resumed = new LiveDots(); resumed.reduced = true; resumed.resync(input([req()]), 0); expect(phase(resumed)).toBe("held"); expect(resumed.flying).toBe(false);
  });
  it("eases by a half cosine", () => { expect(flightEase(0)).toBe(0); expect(flightEase(.5)).toBeCloseTo(.5); expect(flightEase(1)).toBeCloseTo(1); expect(flightEase(.25)).toBeCloseTo((1 - Math.cos(Math.PI / 4)) / 2); });
});

describe("dot overlap painting", () => {
  const dot = (key: string, look: string, over: Partial<DotPlacement> = {}): DotPlacement => ({ key, x: 100, y: 40, radius: 4.5, rank: 3, look, moving: false, restedAt: null, ...over });
  it("collapses only identical looks at a shared position, keeping real over count-only waiting dots", () => {
    const picked = paintedDots([
      dot("count", "c|held", { rank: 4 }),
      dot("held", "c|held"),
      dot("error", "c|error", { x: 100.5, radius: 4, rank: 0 }),
      dot("away", "c|held", { y: 80 }),
    ], 5000);
    expect([...picked].sort()).toEqual(["away", "error", "held"]);
  });
  it("keeps one circle per color and state at the same position", () => {
    const picked = paintedDots([
      dot("green-held", "green|held"),
      dot("pink-held", "pink|held"),
      dot("green-back", "green|back", { radius: 4, rank: 2 }),
      dot("green-held-2", "green|held"),
    ], 5000);
    expect([...picked].sort()).toEqual(["green-back", "green-held", "pink-held"]);
  });
  it("never hides a moving dot behind an identical resting one", () => {
    const picked = paintedDots([
      dot("resting", "c|held"),
      dot("moving", "c|held", { rank: 1, moving: true }),
    ], 5000);
    expect([...picked]).toEqual(["moving"]);
  });
  it("keeps a newly arrived dot for a full second, then lets the resting one stand for it", () => {
    const arrived = (elapsed: number) => paintedDots([
      dot("a-rested", "c|held"),
      dot("z-arrived", "c|held", { restedAt: 5000 }),
    ], 5000 + elapsed);
    expect([...arrived(999)].sort()).toEqual(["a-rested", "z-arrived"]);
    expect([...arrived(1000)]).toEqual(["a-rested"]);
  });
  it("reconsiders a hidden dot after the positions separate", () => {
    const at = (x: number) => paintedDots([
      dot("a-waiting", "c|held", { x: 0 }),
      dot("b-waiting", "c|held", { x }),
    ], 5000);
    expect([...at(0)]).toEqual(["a-waiting"]);
    expect([...at(20)].sort()).toEqual(["a-waiting", "b-waiting"]);
  });
});
