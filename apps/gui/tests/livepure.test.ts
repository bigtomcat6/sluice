import { describe, expect, it } from "vitest";
import { aggregateStats, requestMetrics, projectLive, sessionState, decisionText, dotInput, fitTier, metricText, liveSentence, liveCountText, routeWidthFor, LINK_WIDTH, ROW_HEIGHT } from "../src/livepure";
import { MAX_DOTS } from "../src/livemotion";
import { liveFixture, NOW, options, request, session, stats } from "./live-fixture";

describe("C4 deterministic projection", () => {
  it.each([false, true])("feeds the dots exactly two actual requests after binding A→B (other A session: %s)", other => {
    const s = liveFixture(); s.selections[0].current = "b"; s.sessions = [session(1, { provider: "b", inflight_requests: 2 })];
    if (other) s.sessions.push(session(2));
    s.recent_requests = [request(1, { status: "inflight", finished_at: null }), request(2, { provider: "b", session_hash: session(1).session_hash, status: "inflight", finished_at: null })];
    const v = projectLive(s, options), edges = v.edges.filter(e => e.link === "deepseek");
    expect(dotInput(s, v).requests.map(r => [r.id, r.route]).sort()).toEqual([["00000000000000000000000000000001", "a|deepseek"], ["00000000000000000000000000000002", "b|deepseek"]]);
    expect(edges.find(e => e.provider === "a")).toMatchObject({ count: other ? 1 : 0, kind: "old", unknown: 0 });
    expect(edges.find(e => e.provider === "b")).toMatchObject({ count: 1, kind: "current", unknown: 0 });
    expect(v.sessions.find(x => x.shortId === "000001")?.route).toBe("b|deepseek");
  });
  it.each([[1, 0], [3, 2], [100000, 100]])("subtracts all known requests per session before bounded fallback (%s → %s unknown)", (count, missing) => {
    const s = liveFixture(); s.selections[0].current = "b"; s.sessions = [session(1, { provider: "b", inflight_requests: count })];
    s.recent_requests = [request(1, { provider: "removed", model: "old-public", status: "inflight", finished_at: null })];
    const v = projectLive(s, options), edges = v.edges.filter(e => e.link === "deepseek");
    expect(edges.find(e => e.provider === "removed")).toMatchObject({ count: 0, kind: "old", unknown: 0 });
    expect(v.routes.find(r => r.key === "removed|old-public")).toMatchObject({ retired: true, status: "已移除" });
    expect(edges.find(e => e.provider === "b")?.unknown).toBe(missing);
  });
  it.each([[{ status: "inflight", finished_at: null }, null], [{ status: "completed" }, "ok"], [{ status: "failed", error_code: "upstream_timeout" }, "fail"], [{ status: "failed" }, "fail"], [{ status: "cancelled", error_code: "x" }, "fail"], [{ status: "interrupted", error_code: "x" }, "fail"], [{ status: "cancelled" }, "plain"], [{ status: "interrupted" }, "plain"]])("classifies %j as %s", (over, final) => {
    const s = liveFixture(); s.recent_requests = [request(1, over)];
    expect(dotInput(s, projectLive(s, options)).requests[0].final).toBe(final);
  });
  it("keeps positions and unrelated dots/edges unchanged when adding one session", () => {
    const s = liveFixture(), a = projectLive(s, options);
    expect(a.links).toHaveLength(2); expect(a.routes).toHaveLength(2);
    expect(projectLive(s, options)).toEqual(a);
    s.sessions.push(session(4, { provider: "b" })); const b = projectLive(s, options);
    expect(b.links.map(l => l.y)).toEqual(a.links.map(l => l.y));
    expect(b.routes.map(r => r.y)).toEqual(a.routes.map(r => r.y));
    expect(b.edges.filter(e => e.provider === "a")).toEqual(a.edges.filter(e => e.provider === "a"));
    expect(b.sessions.filter(x => x.provider === "a")).toEqual(a.sessions.filter(x => x.provider === "a"));
  });
  it("uses first effective appearance order, not traffic, and stable retired order", () => {
    const s = liveFixture(); s.endpoints[0].upstreams.reverse();
    s.sessions.push(session(4, { provider: "z" }), session(5, { provider: "c" }));
    const a = projectLive(s, options); s.sessions.reverse();
    expect(a.routes.map(r => r.provider)).toEqual(["b", "a", "c", "z"]);
    expect(projectLive(s, options).routes.map(r => r.key)).toEqual(a.routes.map(r => r.key));
    expect(a.routes.at(-1)?.retired).toBe(true);
  });
  it("adding a retired-route session does not move any existing effective port or card", () => {
    const s = liveFixture(), a = projectLive(s, options); s.sessions.push(session(5, { provider: "removed" })); const b = projectLive(s, options);
    expect(b.edges.filter(e => e.provider !== "removed")).toEqual(a.edges);
    expect(b.routes.slice(0, 2).map(r => r.y)).toEqual([0, ROW_HEIGHT]);
  });
  it("stagger sources one→many and targets many→one; a wire needs its own recent activity", () => {
    const s = liveFixture(), v = projectLive(s, options);
    const a = v.edges.filter(e => e.link === "deepseek"), b = v.edges.filter(e => e.provider === "a");
    expect(a).toHaveLength(2); expect(new Set(a.map(e => e.y1)).size).toBe(2);
    expect(new Set(b.map(e => e.y2)).size).toBe(2);
    expect(a.find(e => e.provider === "b")?.kind).toBe("old");
    expect(a[0].label.x).toBeLessThan((a[0].x1 + a[0].x2) / 2);
    s.sessions = []; const idle = projectLive(s, options);
    expect(idle.edges).toEqual([]); expect(idle.routes).toEqual([]); expect(idle.links).toEqual([]);
    expect(idle.allLinks).toHaveLength(2); expect(idle.allRoutes).toHaveLength(2);
  });
  it("places the tooltip anchor at one third of path length, not one third of cubic parameter", () => {
    const v = projectLive(liveFixture(), options), horizontal = v.edges[0];
    expect(horizontal.x1).toBe(LINK_WIDTH); expect(horizontal.x2).toBe(480);
    expect(horizontal.y1).toBe(horizontal.y2); expect(horizontal.label.x).toBeCloseTo(300, 1);
  });
  it("uses link/hash stable sort, config colors cycle eight, and short ids only", () => {
    const s = liveFixture(); s.sessions.reverse(); const v = projectLive(s, options);
    expect(v.sessions.map(x => x.shortId)).toEqual(["000001", "000002", "000003"]);
    for (let i = 0; i < 7; i++) s.endpoints.push({ ...s.endpoints[0], id: `l${i}` });
    const links = projectLive(s, options).allLinks;
    expect(new Set(links.slice(0, 8).map(l => l.color)).size).toBe(8); expect(links[8].color).toBe(links[0].color);
  });
  it("projects chosen sessions/edges/metrics without optimizing order, dims other cards", () => {
    const s = liveFixture(); s.route_stats = [stats(), stats({ endpoint: "tester", prompt_tokens: 900, cached_tokens: 900 })];
    const a = projectLive(s, options), b = projectLive(s, { ...options, filter: "tester" });
    expect(b.sessions.map(x => x.endpoint)).toEqual(["tester"]); expect(b.edges.every(e => e.link === "tester")).toBe(true);
    expect(b.links.map(l => l.id)).toEqual(["tester"]); expect(b.allLinks.map(l => l.id)).toEqual(a.allLinks.map(l => l.id)); expect(b.routes.map(r => r.key)).toEqual(["a|deepseek"]);
    expect(b.metrics.hit).toBe(1); expect(b.routes[0].current).toBe(true);
    expect(b.allRoutes.find(r => r.key === "b|deepseek")?.current).toBe(false);
  });
  it("keeps wires at every width and derives route geometry from the canvas", () => {
    for (const width of [368, 435, 494, 759]) {
      const v = projectLive(liveFixture(), { ...options, width });
      expect(v.edges.length).toBeGreaterThan(0);
      expect(v.routeWidth).toBe(routeWidthFor(width)); expect(v.routeX).toBe(width - v.routeWidth); expect(v.fit).toBe(fitTier(v.routeWidth));
    }
    expect(routeWidthFor(994)).toBe(520); expect(routeWidthFor(714)).toBe(394); expect(routeWidthFor(435)).toBe(115); expect(routeWidthFor(300)).toBe(48);
    // The stage's 450px minimum is the narrowest real card, and it keeps fit 3.
    expect(routeWidthFor(450)).toBe(130); expect(fitTier(130)).toBe(3);
    expect(projectLive(liveFixture(), { ...options, width: 759 }).routes[0].from).toContain("tester 1");
  });
  it.each([[320, 0], [319, 1], [244, 1], [243, 2], [164, 2], [163, 3], [116, 3], [115, 4], [84, 4], [83, 5], [48, 5]])("fit tier for a %ipx card is %i", (width, tier) => {
    expect(fitTier(width)).toBe(tier);
  });
  it("removed provider uses last request wire metadata, public model fallback and unknown TTL", () => {
    const s = liveFixture(); s.providers = []; s.recent_requests = [request(1, { upstream_model: "historical-wire" })];
    const v = projectLive(s, options);
    expect(v.routes[0].wireModel).toBe("historical-wire"); expect(v.routes[1].wireModel).toBe("deepseek");
    expect(v.sessions[0].cache).toBe("缓存保留时间未知"); expect(v.sessions[0].state).toBe("unknown");
  });
  it("scopes truncated session counts to the current snapshot without losing configured target roles", () => {
    const s = liveFixture(); s.truncated.sessions = true; s.truncated.route_stats = true;
    let v = projectLive(s, options); expect(v.warnings.join()).toContain("只显示最近 100 个会话"); expect(v.warnings.join()).toContain("窗口统计已截断");
    expect(v.sessionScope).toBe("observed");
    expect(v.links.map(l => l.count)).toEqual([2, 1]);
    expect(v.routes.map(r => r.status)).toEqual(["当前目标", "上一个目标"]);
    expect(v.routes[0].from).toBe("来自当前快照：deepseek 1 · tester 1 · 路由 a/deepseek");
    expect(v.edges.find(e => e.key === "deepseek|a|deepseek")?.tooltip).toContain("已观测 1 个会话");
    s.data_state = "unavailable"; v = projectLive(s, options);
    expect(v.sessionScope).toBe("unknown"); expect(v.metrics.hit).toBeNull(); expect(v.reroutes).toBeNull(); expect(v.errors).toBeNull(); expect(v.warnings.join()).toContain("未知");
    expect(v.routes.every(r => r.status === "会话数未知")).toBe(true);
    expect(v.edges.find(e => e.key === "deepseek|a|deepseek")?.tooltip).toContain("未知 个会话");
  });
  it("shows the observed 100-session maximum as a scoped count", () => {
    const s = liveFixture(); s.sessions = Array.from({ length: 100 }, (_, i) => session(i + 4)); s.truncated.sessions = true; s.counts.sessions_total = 250;
    const v = projectLive(s, options);
    expect(v.sessions).toHaveLength(100); expect(v.links[0].count).toBe(100);
    expect(v.edges.find(e => e.key === "deepseek|a|deepseek")?.tooltip).toContain("已观测 100 个会话");
  });
  it("keeps observed zero and filters explicitly scoped", () => {
    const s = liveFixture(); s.sessions = []; s.truncated.sessions = true; s.counts.sessions_total = 100;
    const v = projectLive(s, options);
    expect(v.sessionScope).toBe("observed");
    expect(v.allLinks[0].count).toBe(0);
    expect(v.allRoutes[0].from).toBe("来自当前快照：（无） · 路由 a/deepseek");
    const filtered = projectLive(s, { ...options, filter: "tester" });
    expect(filtered.sessions).toEqual([]); expect(filtered.links.find(l => l.id === "deepseek")).toBeUndefined();
  });
});

describe("combined session and request counts", () => {
  const at = (ms: number) => new Date(NOW - ms).toISOString();
  const counts = (v: ReturnType<typeof projectLive>, id: string) => v.allLinks.find(l => l.id === id)!.counts;
  const inflightRequest = (i: number, hash: string, provider = "a") => request(i, { provider, session_hash: hash, status: "inflight", finished_at: null });
  it("counts historical 2+3 in-flight distribution as two sessions and five requests, not their sum", () => {
    const one = session(1, { inflight_requests: 2, last_activity_at: at(60000) }), three = session(3, { inflight_requests: 3, last_activity_at: at(60000) });
    const s = liveFixture(); s.sessions = [one, three];
    s.recent_requests = [1, 2, 3, 4, 5].map(i => inflightRequest(i, i < 3 ? one.session_hash : three.session_hash));
    const v = projectLive(s, options);
    expect(counts(v, "deepseek")).toEqual({ inflightSessions: 2, inflightRequests: 5, activeSessions: 2, warmRequests: 0 });
    expect(v.counts).toEqual({ inflightSessions: 2, inflightRequests: 5, activeSessions: 2, warmRequests: 0 });
    expect(v.sessions.map(x => [x.shortId, x.inflight])).toEqual([["000001", 2], ["000003", 3]]);
    expect(v.countScope).toBe("complete"); expect(v.unrecordedSessions).toBe(0);
  });
  it("reports implementer 10 active sessions while four have five in-flight requests split 1+1+2+1", () => {
    const s = liveFixture(), inflight = [1, 1, 2, 1, 0, 0, 0, 0, 0, 0];
    s.sessions = inflight.map((n, i) => session(i + 1, { inflight_requests: n, last_activity_at: at(60000) }));
    const v = projectLive(s, options), tally = counts(v, "deepseek");
    expect(tally).toEqual({ inflightSessions: 4, inflightRequests: 5, activeSessions: 10, warmRequests: 6 });
    expect(tally.activeSessions!).toBeGreaterThanOrEqual(tally.inflightSessions!);
    expect(v.sessions.filter(x => x.inflight > 0).map(x => x.inflight)).toEqual([1, 1, 2, 1]);
  });
  it("counts unexpired-cache requests after in-flight and never repeats one already in flight", () => {
    const s = liveFixture();
    s.sessions = [
      session(1, { inflight_requests: 2, last_activity_at: at(60000) }),
      session(2, { last_activity_at: at(60000) }),
      session(3, { last_activity_at: at(400000) }),
      session(4, { last_activity_at: at(2000000) }),
    ];
    const v = projectLive(s, options);
    expect(counts(v, "deepseek")).toEqual({ inflightSessions: 1, inflightRequests: 2, activeSessions: 3, warmRequests: 1 });
    expect(v.counts.warmRequests).toBe(1);
  });
  it("uses the existing cache TTL boundary and treats zero as expired", () => {
    const s = liveFixture();
    s.sessions = [session(1, { last_activity_at: new Date(NOW - 300000).toISOString() })];
    expect(counts(projectLive(s, options), "deepseek").warmRequests).toBe(1);
    expect(counts(projectLive(s, { ...options, now: NOW + 1 }), "deepseek").warmRequests).toBe(0);
    s.providers[0].cache_ttl_seconds = 0;
    expect(counts(projectLive(s, options), "deepseek").warmRequests).toBe(0);
  });
  it("keeps a missing cache TTL unknown instead of counting the cache as expired", () => {
    const s = liveFixture(); s.providers = [];
    s.sessions = [session(1, { last_activity_at: at(60000) })];
    expect(counts(projectLive(s, options), "deepseek").warmRequests).toBeNull();
  });
  it("counts every in-flight session as active even without recent activity or a session row", () => {
    const s = liveFixture();
    s.sessions = [session(1, { inflight_requests: 1, last_activity_at: at(3600000) })];
    s.recent_requests = [inflightRequest(2, session(2).session_hash)];
    const v = projectLive(s, options), tally = counts(v, "deepseek");
    expect(tally).toEqual({ inflightSessions: 2, inflightRequests: 2, activeSessions: 2, warmRequests: 0 });
    expect(tally.activeSessions!).toBeGreaterThanOrEqual(tally.inflightSessions!);
  });
  it("keeps an unknown side of the count pair as ? and compacts known sides", () => {
    expect(liveCountText(null)).toBe("?");
    expect(liveCountText(0)).toBe("0");
    expect(liveCountText(1500)).toBe("1.50k");
  });
  it("keeps an observed zero for an endpoint with no sessions", () => {
    const s = liveFixture(); s.sessions = [session(1, { last_activity_at: at(60000) })];
    expect(counts(projectLive(s, options), "tester")).toEqual({ inflightSessions: 0, inflightRequests: 0, activeSessions: 0, warmRequests: 0 });
  });
  it("counts a session known only from an in-flight request without inventing a session row", () => {
    const s = liveFixture(); s.sessions = [session(1, { inflight_requests: 1, last_activity_at: at(60000) })];
    s.recent_requests = [inflightRequest(2, session(2).session_hash)];
    const v = projectLive(s, options);
    expect(counts(v, "deepseek")).toEqual({ inflightSessions: 2, inflightRequests: 2, activeSessions: 2, warmRequests: 0 });
    expect(v.unrecordedSessions).toBe(1);
    expect(v.sessions.map(x => x.shortId)).toEqual(["000001"]);
  });
  it("deduplicates a session by endpoint and hash when its requests name different providers", () => {
    const s = liveFixture(), hash = session(1).session_hash;
    s.sessions = [session(1, { inflight_requests: 0, last_activity_at: at(3600000) })];
    s.recent_requests = [inflightRequest(1, hash, "a"), inflightRequest(2, hash, "b")];
    const v = projectLive(s, options);
    expect(counts(v, "deepseek")).toEqual({ inflightSessions: 1, inflightRequests: 2, activeSessions: 1, warmRequests: 0 });
    expect(v.sessions).toHaveLength(1); expect(v.sessions[0]).toMatchObject({ inflight: 2, state: "busy" });
  });
  it("keeps 100-session/50-request window counts observed and independent of the dot display cap", () => {
    const s = liveFixture();
    s.sessions = Array.from({ length: 100 }, (_, i) => session(i + 1, { inflight_requests: 1, last_activity_at: at(60000) }));
    s.recent_requests = Array.from({ length: 50 }, (_, i) => inflightRequest(i + 1, session(i + 1).session_hash));
    s.truncated.sessions = true; s.truncated.requests = true; s.counts.sessions_total = 250;
    const v = projectLive(s, options);
    expect(v.countScope).toBe("observed");
    expect(counts(v, "deepseek")).toEqual({ inflightSessions: 100, inflightRequests: 100, activeSessions: 100, warmRequests: 0 });
    expect(v.counts.inflightRequests).toBeGreaterThan(MAX_DOTS);
    expect(v.unrecordedSessions).toBe(0);
  });
  it("marks a truncated request window observed without changing a complete session list", () => {
    const s = liveFixture(); s.truncated.requests = true;
    const v = projectLive(s, options);
    expect(v.sessionScope).toBe("complete"); expect(v.countScope).toBe("observed");
  });
  it("keeps missing counts unknown instead of zero", () => {
    const s = liveFixture(); s.data_state = "unavailable"; s.sessions = []; s.recent_requests = [];
    const v = projectLive(s, options);
    expect(v.counts).toEqual({ inflightSessions: null, inflightRequests: null, activeSessions: null, warmRequests: null });
    expect(v.unrecordedSessions).toBeNull();
  });
  it("scopes totals and unrecorded sessions to configured visible endpoints", () => {
    const s = liveFixture(), removed = session(4, { endpoint: "removed" });
    s.sessions = [session(1, { inflight_requests: 1, last_activity_at: at(60000) })];
    s.recent_requests = [request(4, { endpoint: "removed", session_hash: removed.session_hash, status: "inflight", finished_at: null })];
    const v = projectLive(s, options);
    expect(counts(v, "deepseek")).toEqual({ inflightSessions: 1, inflightRequests: 1, activeSessions: 1, warmRequests: 0 });
    expect(v.counts).toEqual({ inflightSessions: 1, inflightRequests: 1, activeSessions: 1, warmRequests: 0 });
    expect(v.unrecordedSessions).toBe(0);
    const filtered = projectLive(s, { ...options, filter: "deepseek" });
    expect(filtered.counts).toEqual({ inflightSessions: 1, inflightRequests: 1, activeSessions: 1, warmRequests: 0 });
    expect(filtered.unrecordedSessions).toBe(0);
  });
  it("freezes active counts at the last snapshot while disconnected", () => {
    const s = liveFixture(); s.generated_at = at(0); s.sessions = [session(1, { last_activity_at: at(60000) })];
    const later = { ...options, now: NOW + 3600000 };
    expect(counts(projectLive(s, later), "deepseek").activeSessions).toBe(0);
    expect(counts(projectLive(s, { ...later, connected: false }), "deepseek").activeSessions).toBe(1);
  });
});

describe("activity display", () => {
  const at = (ms: number) => new Date(NOW - ms).toISOString();
  const only = (over: object) => { const s = liveFixture(); s.sessions = [session(1, { last_activity_at: at(600000), ...over })]; return s; };
  it("counts a request's start and finish, and a session's last activity", () => {
    const s = only({}); expect(projectLive(s, options).edges).toEqual([]);
    s.recent_requests = [request(9, { session_hash: s.sessions[0].session_hash, started_at: at(290000), finished_at: null, status: "failed" })];
    expect(projectLive(s, options).edges.map(e => e.key)).toEqual(["deepseek|a|deepseek"]);
    s.recent_requests = [request(9, { started_at: at(900000), finished_at: at(5000) })];
    expect(projectLive(s, options).edges[0].state).toBe("lit");
    s.recent_requests = []; s.sessions[0].last_activity_at = at(5000);
    expect(projectLive(s, options).edges[0].state).toBe("lit");
  });
  it("attributes activity to a request's effective provider", () => {
    const s = only({}); s.recent_requests = [request(9, { provider: "a", effective_provider: "b", started_at: at(1000) })];
    expect(projectLive(s, options).edges.map(e => e.route)).toEqual(["b|deepseek"]);
  });
  it("treats future timestamps as now", () => {
    const s = only({ last_activity_at: new Date(NOW + 3600000).toISOString() }), v = projectLive(s, options);
    expect(v.routes[0].faded).toBe(false); expect(projectLive(s, { ...options, now: NOW + 9000 }).routes[0].faded).toBe(false);
  });
  it("never fades or hides while requests are in flight", () => {
    const s = only({ inflight_requests: 1 });
    const v = projectLive(s, options); expect(v.routes[0].faded).toBe(false); expect(v.links[0].faded).toBe(false); expect(v.edges[0].state).toBe("lit");
    s.sessions[0].inflight_requests = 0; s.recent_requests = [request(9, { status: "inflight", finished_at: null, started_at: at(3600000) })];
    expect(projectLive(s, options).edges.map(e => e.state)).toEqual(["lit"]);
  });
  it.each([[10000, false, true], [10001, true, true], [300000, true, true], [300001, true, false]])("at %i ms fades=%s shows=%s", (age, fade, shown) => {
    const v = projectLive(only({ last_activity_at: at(age) }), options);
    if (!shown) { expect(v.links).toEqual([]); expect(v.routes).toEqual([]); expect(v.edges).toEqual([]); return; }
    expect(v.routes[0].faded).toBe(fade); expect(v.links[0].faded).toBe(fade); expect(v.edges[0].state).toBe(fade ? "idle" : "lit");
  });
  it("draws a wire only for its own activity, even when both cards show", () => {
    const s = liveFixture(); s.selections[1].current = "b";
    s.sessions = [session(1, { last_activity_at: at(1000) }), session(3, { endpoint: "tester", provider: "b", last_activity_at: at(1000) })];
    const v = projectLive(s, options);
    expect(v.routes.map(r => r.key).sort()).toEqual(["a|deepseek", "b|deepseek"]);
    expect(v.edges.map(e => e.key).sort()).toEqual(["deepseek|a|deepseek", "tester|b|deepseek"]);
  });
  it("takes a card's activity from its freshest wire, and keeps config order with visible indexes", () => {
    const s = liveFixture(); s.sessions = [session(2, { provider: "b", last_activity_at: at(1000) }), session(3, { endpoint: "tester", last_activity_at: at(60000) })];
    const v = projectLive(s, options);
    expect(v.routes.map(r => [r.key, r.y])).toEqual([["a|deepseek", 0], ["b|deepseek", ROW_HEIGHT]]);
    expect(v.links.find(l => l.id === "deepseek")?.faded).toBe(false); expect(v.links.find(l => l.id === "tester")?.faded).toBe(true);
    s.sessions[1].last_activity_at = at(400000);
    expect(projectLive(s, options).routes.map(r => [r.key, r.y])).toEqual([["b|deepseek", 0]]);
  });
  it("keeps failing and unreadable cards opaque but still hides them when old", () => {
    const s = only({ last_activity_at: at(60000) }); s.recent_requests = [request(9, { status: "failed", error_code: "upstream_timeout", started_at: at(60000), finished_at: at(60000) })];
    expect(projectLive(s, options).routes[0].faded).toBe(false);
    s.recent_requests = []; s.providers[0].credential_state = "unavailable";
    expect(projectLive(s, options).routes[0].faded).toBe(false);
    s.sessions[0].last_activity_at = at(300001); expect(projectLive(s, options).routes).toEqual([]);
  });
  it("shows everything undimmed when local records are unavailable", () => {
    const s = liveFixture(); s.data_state = "unavailable"; s.sessions = []; s.recent_requests = [];
    const v = projectLive(s, options);
    expect(v.links).toHaveLength(2); expect(v.routes).toHaveLength(2); expect(v.routes.every(r => !r.faded)).toBe(true); expect(v.links.every(l => !l.faded)).toBe(true);
    expect(v.edges.map(e => e.state)).toEqual(["lit", "lit"]);
  });
  it("freezes the clock at the snapshot while disconnected", () => {
    const s = only({ last_activity_at: at(5000) }); s.generated_at = at(0);
    const later = { ...options, now: NOW + 3600000 };
    expect(projectLive(s, later).routes).toEqual([]);
    const frozen = projectLive(s, { ...later, connected: false });
    expect(frozen.routes[0].faded).toBe(false); expect(frozen.edges[0].state).toBe("lit");
  });
  it("keeps the sentence, session text and filter options complete once a card hides", () => {
    const s = only({ last_activity_at: at(400000) }); const v = projectLive(s, options);
    expect(v.routes).toEqual([]); expect(v.allRoutes.map(r => r.key)).toEqual(["a|deepseek", "b|deepseek"]);
    expect(liveSentence(v)).toBe("deepseek 和 tester 都在用 A。");
    expect(v.allLinks[0].currentText).toBe("A · deepseek"); expect(v.sessions[0].route).toBe("a|deepseek");
    expect(projectLive(s, { ...options, filter: "tester" }).allLinks.map(l => l.id)).toEqual(["deepseek", "tester"]);
  });
  it("gives a filtered view only the chosen route and its active targets", () => {
    const s = liveFixture(); s.sessions = [session(1, { last_activity_at: at(1000) }), session(2, { provider: "b", last_activity_at: at(400000) }), session(3, { endpoint: "tester", provider: "b", last_activity_at: at(1000) })];
    const v = projectLive(s, { ...options, filter: "deepseek" });
    expect(v.links.map(l => [l.id, l.y])).toEqual([["deepseek", 0]]); expect(v.routes.map(r => r.key)).toEqual(["a|deepseek"]); expect(v.edges.map(e => e.key)).toEqual(["deepseek|a|deepseek"]);
  });
  it("still gives a just-removed target a card for its recent request", () => {
    const s = only({}); s.recent_requests = [request(9, { provider: "gone", started_at: at(5000), finished_at: at(4000) })];
    expect(projectLive(s, options).routes.map(r => [r.key, r.retired])).toEqual([["gone|deepseek", true]]);
  });
});

describe("C4 clock and priority", () => {
  it.each([undefined, "not_checked", "locally_available"] as const)("C5 omits credential observation %s without an upstream-auth claim", state => {
    const s = liveFixture(); s.providers[0].credential_state = state;
    const text = projectLive(s, options).routes[0].credential;
    expect(text).toBe("");
  });
  it("uses request start anchor, active inclusive 30 minutes, TTL inclusive except zero", () => {
    const s = session(1, { last_activity_at: new Date(NOW - 1800000).toISOString() });
    expect(sessionState(s, 300, NOW).active).toBe(true); expect(sessionState(s, 300, NOW + 1).active).toBe(false);
    s.inflight_requests = 1; expect(sessionState(s, 0, NOW + 1).active).toBe(true);
    s.inflight_requests = 0; s.last_activity_at = new Date(NOW - 300000).toISOString();
    expect(sessionState(s, 300, NOW).state).toBe("warm"); expect(sessionState(s, 300, NOW + 1).state).toBe("cold");
    s.last_activity_at = new Date(NOW).toISOString(); expect(sessionState(s, 0, NOW).state).toBe("cold");
  });
  it("priority is observed credential > removed > latest failed <=2min > current > earlier > candidate; activity never shows", () => {
    const s = liveFixture(); Object.assign(s.providers[0], { credential_state: "unavailable" });
    s.sessions[0].inflight_requests = 1; s.recent_requests = [request(1, { status: "inflight", finished_at: null })];
    expect(projectLive(s, options).routes[0].status).toBe("读不到凭据");
    s.sessions[0].inflight_requests = 0; s.recent_requests = [];
    expect(projectLive(s, options).routes[0].credential).toBe("最近一次本地观察：读不到凭据（可能早于凭据修改）");
    delete (s.providers[0] as { credential_state?: string }).credential_state;
    s.recent_requests = [request(1, { status: "failed", error_code: "upstream_rate_limited", started_at: new Date(NOW - 120000).toISOString(), finished_at: new Date(NOW - 120000).toISOString() })];
    expect(projectLive(s, options).routes[0].status).toContain("限流");
    expect(projectLive(s, { ...options, now: NOW + 1 }).routes[0].status).toBe("当前目标");
    s.recent_requests.push(request(2, { started_at: new Date(NOW - 1000).toISOString() }));
    expect(projectLive(s, options).routes[0].status).not.toContain("限流");
    s.endpoints.forEach(e => e.upstreams = []); expect(projectLive(s, options).routes[0].status).toContain("已移除");
    s.endpoints = liveFixture().endpoints; s.sessions = []; s.recent_requests = [];
    expect(projectLive(s, options).allRoutes.map(r => r.status)).toEqual(["当前目标", "候选"]); expect(projectLive(s, options).allRoutes[0].credential).toBe("");
  });
  it("names an earlier target that still holds sessions, and current follows the filter", () => {
    const s = liveFixture(); s.selections[0].current = "b";
    const v = projectLive(s, { ...options, filter: "deepseek" });
    expect(v.routes.map(r => r.status)).toEqual(["上一个目标", "当前目标"]);
    expect(v.routes[0].current).toBe(false); expect(v.routes[1].current).toBe(true);
    expect(projectLive(s, options).routes.map(r => r.status)).toEqual(["当前目标", "当前目标"]);
  });
  it("summarises who uses which target and who still waits on an earlier one", () => {
    const s = liveFixture();
    expect(liveSentence(projectLive(s, options))).toBe("deepseek 和 tester 都在用 A；deepseek 有 1 个会话还留在 B，等这一轮结束再切过去。");
    s.truncated.sessions = true;
    expect(liveSentence(projectLive(s, options))).toBe("deepseek 和 tester 都在用 A；当前快照中 deepseek 有 1 个会话还留在 B，等这一轮结束再切过去。");
    s.truncated.sessions = false;
    const unavailable = liveFixture(); unavailable.data_state = "unavailable"; unavailable.sessions = [];
    expect(liveSentence(projectLive(unavailable, options))).toBe("deepseek 和 tester 都在用 A。");
    s.selections[1].current = "b"; s.sessions = [];
    expect(liveSentence(projectLive(s, options))).toBe("deepseek 在用 A，tester 在用 B。");
    expect(liveSentence(projectLive(s, { ...options, filter: "tester" }))).toBe("tester 在用 B。");
    s.endpoints.push({ ...s.endpoints[0], id: "third" }); s.selections.push({ ...s.selections[0], endpoint: "third" });
    expect(liveSentence(projectLive(s, options))).toBe("deepseek 和 third 都在用 A，tester 在用 B。");
    s.endpoints = []; expect(liveSentence(projectLive(s, options))).toBe("还没有路由。");
  });
  it("recent failure age starts when the failed request ended, not when a long request started", () => {
    const s = liveFixture(); s.recent_requests = [request(1, { status: "failed", error_code: "authentication_failed", started_at: new Date(NOW - 600000).toISOString(), finished_at: new Date(NOW - 1000).toISOString() })];
    expect(projectLive(s, options).routes[0].status).toContain("认证失败 · 1 秒前");
  });
  it.each([[401, "认证失败"], [403, "认证失败"], [429, "限流"], [503, "上游不可用"]])("classifies failed HTTP %s without assuming error-code aliases", (status, text) => {
    const s = liveFixture(); s.recent_requests = [request(1, { status: "failed", error_code: "upstream_rejected", upstream_status: status })];
    expect(projectLive(s, options).routes[0].status).toContain(text);
  });
});

describe("C4 additive metrics and explanations", () => {
  it("sums before division at all/route/link/edge scopes", () => {
    const s = liveFixture(); s.route_stats = [stats(), stats({ prompt_tokens: 900, cached_tokens: 900, speed_output_tokens: 90, generation_ms: 9000 })];
    const v = projectLive(s, options);
    for (const m of [aggregateStats(s.route_stats), v.metrics, v.links[0].metrics, v.routes[0].metrics, v.edges[0].metrics]) {
      expect(m.hit).toBeCloseTo(.92); expect(m.tps).toBe(10);
    }
    expect(metricText(aggregateStats([]))).toBe("缓存 — · — tok/s");
  });
  it("keeps cross-link / cross-route aggregation scopes distinct with hand-weighted totals", () => {
    const s = liveFixture(); s.route_stats = [stats(), stats({ prompt_tokens: 900, cached_tokens: 900, speed_output_tokens: 90, generation_ms: 9000 }),
      stats({ endpoint: "tester", prompt_tokens: 1000, cached_tokens: 500, speed_output_tokens: 100, generation_ms: 2000 }),
      stats({ provider: "b", prompt_tokens: 1000, cached_tokens: 0, speed_output_tokens: 300, generation_ms: 3000 })];
    const v = projectLive(s, options);
    expect(v.edges[0].metrics).toMatchObject({ hit: .92, tps: 10 });
    expect(v.routes[0].metrics.hit).toBe(.71); expect(v.routes[0].metrics.tps).toBeCloseTo(16.666667);
    expect(v.links[0].metrics.hit).toBe(.46); expect(v.links[0].metrics.tps).toBeCloseTo(30.769231);
    expect(v.metrics.hit).toBeCloseTo(.473333); expect(v.metrics.tps).toBeCloseTo(33.333333);
  });
  it("per request/session include complete failed cache but only eligible completed speed", () => {
    const a = request(1, { duration_ms: 1200, ttft_ms: 200, usage: { state: "complete", prompt_tokens: 100, cached_tokens: 10, output_tokens: 10 } });
    const b = request(2, { status: "failed", usage: { state: "complete", prompt_tokens: 900, cached_tokens: 900, output_tokens: 200 } });
    expect(requestMetrics([a, b])).toMatchObject({ hit: .91, tps: 10 });
    const s = liveFixture(); s.recent_requests = [a, { ...b, session_hash: a.session_hash }, request(3, { usage: { state: "complete", prompt_tokens: 90000, cached_tokens: 0, output_tokens: 99999 } })];
    expect(projectLive(s, options).sessions[0].metrics).toMatchObject({ hit: .91, tps: 10 });
  });
  it.each([
    { status: "failed" }, { finished_at: null }, { ttft_ms: null }, { duration_ms: 209, ttft_ms: 10 },
    { usage: { state: "complete", prompt_tokens: 10, cached_tokens: 5, output_tokens: 0 } },
    { usage: { state: "missing", prompt_tokens: null, cached_tokens: null, output_tokens: null } },
  ])("excludes ineligible speed %j", overrides => { expect(requestMetrics([request(1, overrides)]).tps).toBeNull(); });
  it("includes exactly 200ms generation; incomplete cache is unknown not zero", () => {
    expect(requestMetrics([request(1, { duration_ms: 210 })]).tps).toBe(20);
    expect(requestMetrics([request(1, { usage: { state: "missing", prompt_tokens: null, cached_tokens: null, output_tokens: null } })]).hit).toBeNull();
  });
  it.each([
    ["new_session", "新会话，走 build 当前的目标"], ["same_provider", "新消息，目标没变"], ["follow_selection", "新消息，跟随当前选择"],
    ["turn_continuation", "这一轮还没结束，留在上一个目标"], ["cache_expired", "这一轮还没结束，但缓存已过期，改走当前目标"],
    ["forced_switch", "上一个目标已不可用，改走当前目标"], ["follow_after_failure", "上一个目标刚才出错，改走当前目标"], ["future_decision", "路由决策未知"],
  ])("explains %s", (value, text) => expect(decisionText(value, "build")).toBe(text));
});
