// DEBUG native injection only. Fixed DOM actions; no fetch, app internals, mocks or secret output.
async function (mode) {
  if (window.__c4Probe) return;
  window.__c4Probe = true;
  const check = ok => { if (!ok) throw new Error("probe_check"); };
  const bounded = (promise, ms = 15000) => new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error("probe_timeout")), ms);
    Promise.resolve(promise).then(v => { clearTimeout(timer); resolve(v); }, () => { clearTimeout(timer); reject(new Error("probe_ipc")); });
  });
  const call = action => bounded(window.__TAURI_INTERNALS__.invoke("c4_probe", { action }));
  const report = step => call({ kind: "report", step, ok: true });
  const all = (selector, root = document) => [...root.querySelectorAll(selector)];
  const one = selector => document.querySelector(selector);
  // Request times render as local clock text; the machine-readable instant lives in datetime.
  const stamp = node => node?.getAttribute("datetime") || text(node);
  const text = node => node?.textContent ?? "";
  const live = () => one(".live-routing");
  const sequence = () => {
    const value = live()?.getAttribute("data-live-sequence");
    check(typeof value === "string" && /^(0|[1-9][0-9]{0,19})$/.test(value) && BigInt(value) <= 18446744073709551615n);
    return value;
  };
  const measure = (metric, value, seq = sequence()) => {
    check(Number.isFinite(value) && value >= 0 && value <= 1e12);
    return call({ kind: "measure", metric, value, sequence: seq });
  };
  const button = (label, root = document) => all("button", root).find(n => (n.getAttribute("data-page") || text(n).trim()) === label);
  const enabled = node => node && !node.disabled && !node.closest("fieldset:disabled, [inert]");
  const click = node => { check(enabled(node)); node.click(); };
  const dialog = () => one('[role="dialog"]');
  const wait = (predicate, ms = 15000) => new Promise((resolve, reject) => {
    let timer;
    const observer = new MutationObserver(test);
    function finish(ok) { observer.disconnect(); clearTimeout(timer); ok ? resolve() : reject(new Error("probe_wait")); }
    function test() { try { if (predicate()) finish(true); } catch { finish(false); } }
    observer.observe(document.body, { subtree: true, attributes: true, childList: true, characterData: true });
    timer = setTimeout(() => finish(false), ms);
    test();
  });
  const navigate = async label => {
    await wait(() => enabled(button(label, one("nav"))));
    click(button(label, one("nav")));
    await wait(() => text(one("main h1")) === ({提供商:"AI 服务",运行状态:"用量 Usage"}[label] || label));
  };
  const setValue = (node, value) => {
    check(enabled(node));
    const proto = node.tagName === "SELECT" ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
    Object.getOwnPropertyDescriptor(proto, "value").set.call(node, value);
    node.dispatchEvent(new Event(node.tagName === "SELECT" ? "change" : "input", { bubbles: true }));
  };
  const rows = () => all('table[aria-label="活跃会话列表"] tbody tr');
  // The route filter is a segmented control; it falls back to a select above six routes.
  const filterRoute = value => {
    const select = one('select[aria-label="按路由筛选"]');
    if (select) setValue(select, value); else click(one(`[aria-label="按路由筛选"] [data-segment-value="${value}"]`));
  };
  const edge = (link, provider) => one(`[data-edge="${link}|${provider}|fake-small"]`);
  const path = node => node?.querySelector("path")?.getAttribute("d") ?? "";
  const numbers = value => (value.match(/-?\d+(?:\.\d+)?/g) ?? []).map(Number);
  const same = (a, b) => a.length === b.length && a.every((n, i) => Math.abs(n - b[i]) < .01);
  let migrationObserver, motionCleanup;
  // A session that changes target shows it on its next request: the dot's arrival flashes the new card.
  const watchMigration = to => {
    const found = { arrival: false };
    migrationObserver?.disconnect();
    migrationObserver = new MutationObserver(() => { found.arrival ||= !!one(`[data-route="${to}|fake-small"]`)?.classList.contains("flash"); });
    migrationObserver.observe(document.body, { subtree: true, attributes: true, childList: true });
    return found;
  };
  const selectBuild = async provider => {
    await navigate("路由");
    const card = () => one('[data-row="build"]');
    await wait(() => enabled(one('[data-card="target"][data-route="build"]')));
    check(card()?.getAttribute("data-model-id") === "fake-small");
    check(card()?.getAttribute("data-provider-id") !== provider);
    click(one('[data-card="target"][data-route="build"]'));
    await wait(() => enabled(one(`[data-candidate="${provider}"]`)));
    click(one(`[data-candidate="${provider}"]`));
    await wait(() => enabled(button("生效", card())));
    click(button("生效", card())); // Exactly one atomic PUT; no retry or API shortcut.
    await wait(() => !one('[data-route-frame]') && card()?.getAttribute("data-provider-id") === provider);
    await navigate("实时路由");
  };
  const workload = async (stage, status) => {
    await call({ kind: "workload", stage });
    const deadline = performance.now() + 30000;
    while (!await call({ kind: "workload_status", stage: status })) {
      check(performance.now() < deadline);
      await new Promise(resolve => setTimeout(resolve, 100));
    }
  };
  // Cards show value-only badges: "<hit>%" and "<speed> tok/s".
  const metricPair = node => {
    const hit = text(node?.querySelector('[data-metric="hit"]')).match(/^(\d+)%$/);
    const speed = text(node?.querySelector('[data-metric="tps"]')).match(/^(\d+) tok\/s$/);
    return hit && speed ? [Number(hit[1]), Number(speed[1])] : null;
  };
  const metrics = async () => {
    await wait(() => ["build", "implementer", "tester"].every(id => metricPair(one(`[data-link="${id}"]`)))
      && ["fake-a", "fake-b"].every(id => metricPair(one(`[data-route="${id}|fake-small"]`))));
    // Capture synchronously from one rendered sequence, then send only fixed-key numbers.
    const seq = sequence(), values = [];
    const numeric = key => { const m = text(one(`[data-summary] [data-stat="${key}"] b`)).match(/^\d+/); check(m); return Number(m[0]); };
    // The summary no longer shows inflight or overall speed; speed lives on each card below.
    values.push(["summary_sessions", numeric("sessions")], ["summary_hit", numeric("hit")]);
    for (const [id, prefix] of [["build", "build"], ["implementer", "implementer"], ["tester", "tester"]]) {
      const pair = metricPair(one(`[data-link="${id}"]`));
      values.push([`${prefix}_hit`, pair[0]], [`${prefix}_tps`, pair[1]]);
    }
    for (const [id, prefix] of [["fake-a", "route_a"], ["fake-b", "route_b"]]) {
      const pair = metricPair(one(`[data-route="${id}|fake-small"]`));
      values.push([`${prefix}_hit`, pair[0]], [`${prefix}_tps`, pair[1]]);
    }
    for (const [key, value] of values) await measure(key, value, seq);
    await report("metrics");
  };
  const packets = async () => {
    // The existing drawer identifies a known inflight request without exposing IDs or Vue internals.
    // Only unambiguous one-packet/one-busy-session edges qualify; count-only fallbacks never do.
    const seen = new WeakSet();
    const dotsOn = group => all(`[data-dot][data-edge="${group.getAttribute("data-edge")}"]`);
    const stats = { packet_seen_requests: 0, packet_max_lifetime_ms: 0, packet_node_detached: 0,
      packet_node_detached_inflight: 0, packet_natural_completions: 0, packet_request_unobserved: 0,
      packet_animation_missing: 0, packet_animation_identity: 0, packet_fresh_seq: 0, packet_timeline_advance_ms: 0 };
    let pending = null, before = null, result = null, sampleFailed = false, lastSeq = sequence();
    const closeDrawer = () => { const drawer = one("[data-live-drawer]"); if (drawer) { const close = button("关闭", drawer); if (enabled(close)) click(close); } };
    const inflight = item => text(item).includes("正在回答…");
    const observer = new MutationObserver(sample);
    function sample() {
      try {
        const seq = sequence(), now = performance.now();
        if (BigInt(seq) > BigInt(lastSeq)) stats.packet_fresh_seq++;
        lastSeq = seq;
        if (result || sampleFailed) return;
        if (pending) {
          const drawer = one("[data-live-drawer]");
          if (!drawer || text(drawer.querySelector("h2")) !== `会话 ${pending.short}`) return;
          const items = all("ol > li", drawer).filter(inflight);
          // Opening the drawer can cross a render: never associate a stale packet with a newer request.
          if (pending.node.isConnected && pending.row.isConnected && pending.row.getAttribute("data-row-state") === "busy"
              && dotsOn(pending.group).length === 1
              && items.length === 1 && Number.isFinite(Date.parse(stamp(items[0].querySelector("time"))))) {
            const animation = pending.node.getAnimations()[0];
            before = { ...pending, item: items[0], started: stamp(items[0].querySelector("time")), animation,
              seq, at: now, time: animation?.currentTime, lastTime: animation?.currentTime, valid: true, detached: false, missing: false, identity: false };
            stats.packet_seen_requests++;
          } else closeDrawer();
          pending = null;
        }
        if (before) {
          const elapsed = now - before.at;
          stats.packet_max_lifetime_ms = Math.max(stats.packet_max_lifetime_ms, elapsed);
          const known = before.item.isConnected && stamp(before.item.querySelector("time")) === before.started;
          if (!before.node.isConnected && !before.detached) {
            stats.packet_node_detached++; before.detached = true;
            if (known && inflight(before.item)) stats.packet_node_detached_inflight++;
          }
          if (!known || !inflight(before.item)) {
            if (known && text(before.item).includes("答完")) stats.packet_natural_completions++;
            else stats.packet_request_unobserved++;
            before = null; closeDrawer(); return;
          }
          const animation = before.node.isConnected ? before.node.getAnimations()[0] : null;
          if (!animation || typeof animation.currentTime !== "number" || !Number.isFinite(animation.currentTime)) {
            if (!before.missing) stats.packet_animation_missing++;
            before.missing = true; before.valid = false;
          } else if (animation !== before.animation) {
            if (!before.identity) stats.packet_animation_identity++;
            before.identity = true; before.valid = false;
          } else {
            // A recovered timeline cannot redeem a regression on this same known request.
            if (animation.currentTime < before.lastTime) before.valid = false;
            before.lastTime = animation.currentTime;
          }
          // Another request on this edge makes packet↔drawer association ambiguous, never a PASS.
          if (dotsOn(before.group).length !== 1) before.valid = false;
          const timeline = animation && animation === before.animation && typeof before.time === "number" ? animation.currentTime - before.time : 0;
          if (Number.isFinite(timeline)) stats.packet_timeline_advance_ms = Math.max(stats.packet_timeline_advance_ms, timeline);
          if (before.valid && before.node.isConnected && BigInt(seq) > BigInt(before.seq) && elapsed >= 900 && timeline >= 850) {
            result = { elapsed, timeline, seq };
          }
          return;
        }
        if (one("[data-live-drawer]")) return;
        for (const group of all(".live-edge[data-edge]")) {
          const nodes = dotsOn(group);
          if (nodes.length !== 1 || seen.has(nodes[0]) || nodes[0].getAttribute("data-dot") !== "held") continue;
          const [link, provider, model] = group.getAttribute("data-edge").split("|");
          if (!["build", "implementer", "tester"].includes(link) || !["fake-a", "fake-b"].includes(provider) || model !== "fake-small") continue;
          // The session table names each busy session's link and target; exactly one must match this edge.
          const busy = rows().filter(row => row.getAttribute("data-row-link") === link && row.getAttribute("data-row-route") === `${provider}|fake-small` && row.getAttribute("data-row-state") === "busy");
          if (busy.length !== 1) continue;
          const short = text(busy[0].children[1]?.querySelector("button"));
          if (!/^[a-f0-9]{6}$/.test(short) || text(busy[0].children[0]) !== link) continue;
          seen.add(nodes[0]); pending = { node: nodes[0], row: busy[0], group, short };
          click(busy[0].children[1].querySelector("button")); return;
        }
      } catch { sampleFailed = true; }
    }
    await report("packet_observer_started");
    observer.observe(live(), { subtree: true, attributes: true, childList: true });
    try {
      sample(); await wait(() => { check(!sampleFailed); return !!result; }, 120000);
      await measure("packet_elapsed_ms", result.elapsed, result.seq);
      await measure("packet_timeline_ms", result.timeline, result.seq);
      await measure("packet_snapshots", 2, result.seq);
    } catch {
      await call({ kind: "report", step: "packet_observer_failed", ok: false });
      for (const [metric, value] of Object.entries(stats)) await measure(metric, Math.min(1e12, value), lastSeq);
      throw new Error("packet_observer");
    } finally { observer.disconnect(); before = null; pending = null; closeDrawer(); }
    await report("packets_continuous");
  };
  const frames = async () => {
    const start = performance.now(), gaps = [];
    let previous = start, render = 0, changed = 0, raf;
    const observer = new MutationObserver(() => {
      if (!changed) { changed = performance.now(); }
    });
    observer.observe(live(), { attributes: true, attributeFilter: ["data-live-sequence"] });
    try {
      await bounded(new Promise(resolve => {
        function frame(now) {
          gaps.push(now - previous); previous = now;
          if (changed && !render) render = now - changed;
          if (now - start >= 2000) resolve(); else raf = requestAnimationFrame(frame);
        }
        raf = requestAnimationFrame(frame);
      }), 5000);
      check(changed > 0); // A static fixture is not runtime snapshot/render evidence.
      const seq = sequence();
      for (const [key, value] of [["render_ms", render], ["frame_count", gaps.length], ["frame_max_ms", Math.max(...gaps)],
        ["frame_mean_ms", gaps.reduce((a, b) => a + b, 0) / gaps.length], ["dot_count", all("[data-session]").length],
        ["packet_count", all("[data-dot]").length], ["route_count", all("[data-route]").length], ["table_count", rows().length]]) await measure(key, value, seq);
    } finally { observer.disconnect(); cancelAnimationFrame(raf); }
  };
  try {
    check(mode === "workflow" || mode === "stress");
    if (mode === "stress") {
      await report("stress_ready");
      // Tester supplies a separate actual Core fixture. Never inject or mutate a live snapshot.
      if (!live()) await navigate("实时路由");
      sequence();
      await wait(() => rows().length === 100 && all("[data-route]").length === 20, 600000);
      await frames(); await report("stress_complete"); return;
    }
    await report("ready");
    await call({ kind: "set_wide" });
    await navigate("实时路由");
    await wait(() => rows().length === 8 && one(".live-wires") && one('[data-live-state="ready"]'), 30000);
    sequence();
    check(!matchMedia("(prefers-reduced-motion: reduce)").matches && !live().classList.contains("reduced"));
    check(all('[data-link="build"]').length === 1 && all('[data-route="fake-a|fake-small"]').length === 1);
    await report("eight_sessions");
    const shared = edge("implementer", "fake-a"), build = edge("build", "fake-a");
    check(shared && build && numbers(path(shared))[7] !== numbers(path(build))[7]);
    await report("shared_stagger");
    const move = watchMigration("fake-b");
    await selectBuild("fake-b");
    const selectedAt = performance.now();
    await report("selection_confirmed");
    await wait(() => move.arrival && edge("build", "fake-a")?.classList.contains("old")
      && edge("build", "fake-b")?.classList.contains("current"), 30000);
    check(edge("build", "fake-a").querySelector("path").getAttribute("stroke-dasharray") === "2 6");
    check(!edge("build", "fake-b").querySelector("path").hasAttribute("stroke-dasharray"));
    await report("migration");
    await packets();
    check(rows().every(row => /^[a-f0-9]{6}$/.test(text(row.children[1]?.querySelector("button")))));
    click(rows()[0].children[1].querySelector("button"));
    await wait(() => one("[data-live-drawer] [data-cache-left]"));
    check(/秒|缓存已过期/.test(text(one("[data-cache-left]"))));
    check(/^会话 [a-f0-9]{6}$/.test(text(one("[data-live-drawer] h2"))) && !/[a-f0-9]{64}/.test(text(one("[data-live-drawer]"))));
    click(button("关闭", one("[data-live-drawer]"))); await wait(() => !one("[data-live-drawer]"));
    filterRoute("build");
    await wait(() => rows().length === 4 && rows().every(row => text(row.children[0]) === "build"));
    const tooltipEdge = edge("build", "fake-b"); tooltipEdge.focus();
    await wait(() => one('[role="tooltip"]'));
    check(text(one('[role="tooltip"]')).includes("个会话")); tooltipEdge.blur();
    filterRoute(""); await wait(() => rows().length === 8);
    await report("table_drawer_filter_tooltip");
    // The old wire itself stays until five minutes after its last activity; the sessions have to leave it.
    await wait(() => rows().filter(row => text(row.children[0]) === "build").every(row => !text(row.children[2]).includes("上一个目标")), Math.max(1, 180000 - (performance.now() - selectedAt)));
    await report("old_edge_gone");
    await metrics();
    // Old provider is B now. Edit ONLY its TTL through the real configuration form.
    await navigate("提供商");
    await wait(() => enabled(one('[data-provider-select="fake-b"]'))); click(one('[data-provider-select="fake-b"]'));
    await wait(() => enabled(one('[data-edit-provider="fake-b"]')));
    click(one('[data-edit-provider="fake-b"]'));
    await wait(() => dialog()?.querySelector('[name="cache_ttl_seconds"]'));
    const password = dialog().querySelector('[name="password"]'); check(!password || password.value === "");
    setValue(dialog().querySelector('[name="cache_ttl_seconds"]'), "10");
    click(button("保存", dialog())); await wait(() => !dialog());
    // Leaving the editor collapses the provider list; the fact lives in the reopened details.
    await wait(() => enabled(one('[data-provider-select="fake-b"]')));
    if (!one('[data-edit-provider="fake-b"]')) click(one('[data-provider-select="fake-b"]'));
    await wait(() => text(one('[data-edit-provider="fake-b"]')?.closest("article")).includes("缓存保留时间10 秒"));
    await report("ttl_form_saved");
    await workload("pause", "paused");
    await workload("prime", "primed"); // Same existing build/idle ID, still on B, valid tool history.
    await navigate("实时路由");
    await wait(() => rows().length === 8);
    const expiryMove = watchMigration("fake-a");
    await report("ttl_primed");
    await selectBuild("fake-a");
    await workload("continue", "continued");
    await wait(() => expiryMove.arrival
      && all("[data-latest] li").length === 3
      && text(one("[data-latest] li:nth-child(1)")).includes("续请求（工具调用之后）")
      && text(one("[data-latest] li:nth-child(2)")).includes("这一轮还没结束，但缓存已过期，改走当前目标"), 45000);
    await report("cache_expired");
    await workload("resume", "running");
    await call({ kind: "set_narrow" });
    // Narrow windows keep the wires and collapse card content; hover text carries the rest.
    await wait(() => Number(one("[data-live-stage]")?.getAttribute("data-fit")) > 0 && one(".live-wires"));
    check(rows().length === 8 && all(".live-route").every(node => node.title.includes("来自 ") && getComputedStyle(node).position === "absolute"));
    check(document.documentElement.scrollWidth <= innerWidth);
    await report("narrow");
    await call({ kind: "set_wide" });
    await wait(() => one(".live-wires") && one("[data-live-stage]")?.getAttribute("data-fit") === "0"); await report("wide");
    const media = matchMedia("(prefers-reduced-motion: reduce)");
    check(!media.matches);
    const change = value => new Promise((resolve, reject) => {
      const handler = () => { if (media.matches === value) { motionCleanup(); resolve(); } };
      media.addEventListener("change", handler);
      const timer = setTimeout(() => { motionCleanup(); reject(new Error("motion_timeout")); }, 180000);
      motionCleanup = () => { media.removeEventListener("change", handler); clearTimeout(timer); };
    });
    const reduced = change(true);
    await report("reduce_motion_need"); // Tester alone changes the REAL system preference.
    await reduced;
    // Reduced motion may keep a still dot for a request in flight, never one on the move.
    const still = () => all("[data-dot]").every(node => node.getAttribute("data-dot") === "held" && getComputedStyle(node).animationName === "none");
    await wait(() => live().classList.contains("reduced") && still());
    check(all(".live-dot").every(node => getComputedStyle(node).animationName === "none"));
    const reducedSeq = sequence();
    await wait(() => sequence() !== reducedSeq && live().classList.contains("reduced") && still());
    await report("reduced");
    const restored = change(false);
    await report("restore_motion_need");
    await restored;
    await wait(() => !live().classList.contains("reduced") && one("[data-dot]"), 30000);
    await report("motion_restored");
    await frames();
    await report("probe_complete");
    // Leave GUI/Core/evidence alive for independent reads. Tester uses normal stop/quit last.
  } catch {
    // No DOM, path, header, key, response, exception or request-body output.
    await call({ kind: "report", step: "failed", ok: false });
  } finally { migrationObserver?.disconnect(); motionCleanup?.(); }
}
