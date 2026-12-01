// Only injected by the isolated opt-in debug native harness. No response/DOM logging.
async function (mode) {
  if (window.__g2Probe) return;
  window.__g2Probe = true;
  const call = (action) => window.__TAURI_INTERNALS__.invoke("g2_probe", { action });
  let step = "ready";
  const report = (name, ok = true) => call({ kind: "report", step: name, ok });
  const sleep = (ms) => new Promise(resolve => setTimeout(resolve, ms));
  const wait = async (name, predicate, timeout = 15000) => {
    step = name;
    const start = performance.now();
    while (!await predicate()) {
      if (performance.now() - start > timeout) throw new Error("probe_timeout");
      await sleep(25);
    }
  };
  const button = (text, root = document) => [...root.querySelectorAll("button")].find(b => (b.getAttribute("data-page") || b.textContent.trim()) === text);
  const click = (text, root = document) => {
    const b = button(text, root);
    if (!b || b.disabled) throw new Error("probe_button");
    b.click();
  };
  const has = text => document.body.textContent.includes(text) || document.querySelector('[data-services-entry] [data-light="Core"]')?.closest('[role="status"]')?.getAttribute("title")?.includes(text);
  const row = () => document.querySelector('[data-row="lab"]');
  const ready = () => row() && !document.querySelector('[data-route-frame]') && !row().querySelector('[data-card="target"]').disabled;
  const services = async () => {
    const entry = document.querySelector("[data-services-entry]");
    await wait("services", () => entry && !entry.disabled && !entry.closest("[inert]"));
    entry.click(); await wait("services", () => document.querySelector("[data-service-core]"));
  };
  const routes = async () => { click("路由", document.querySelector("nav")); await wait("routes", ready); };
  const current = id => row()?.getAttribute('data-provider-id') === id;
  const dialog = () => document.querySelector('[role="dialog"]');
  const nativeClick = item => call({ kind: "click", item });
  const read = () => call({ kind: "read" });
  const nativeCurrent = async id => {
    const v = await read();
    return v.icon && (id === "go-a" ? v.title_a && v.a_checked && !v.b_checked : v.title_b && v.b_checked && !v.a_checked);
  };
  const select = async id => {
    row().querySelector('[data-card="target"]').click();
    await wait("restored", () => document.querySelector(`[data-candidate="${id}"]`));
    document.querySelector(`[data-candidate="${id}"]`).click();
    await wait("restored", () => button("生效", document.querySelector('.bar')));
    click("生效", document.querySelector('.bar'));
    await wait("restored", () => current(id) && ready());
    await wait("restored", () => nativeCurrent(id));
  };
  const hide = async () => {
    await call({ kind: "hide" });
    await wait("hidden", async () => !(await read()).visible);
  };
  try {
    if (mode === "external") {
      await wait("external", () => has("运行中（外部启动）") && ready());
      const v = await read();
      await services();
      const noLifecycle = !button("停止", document.querySelector("[data-service-core]")) && !button("启动", document.querySelector("[data-service-core]"));
      await routes();
      await report("external", !v.stop_enabled && !v.start_enabled && noLifecycle && ready());
      await report("complete");
      await nativeClick("quit");
      return;
    }
    if (mode !== "auto") {
      await wait("menu_start", async () => (await read()).start_enabled);
      await nativeClick("start");
      await report("menu_start");
    }
    await wait("ready", () => has("运行中（GUI 启动）") && ready());
    const initial = current("go-a") ? "go-a" : "go-b";
    await report(initial === "go-a" ? "initial_go_a" : "initial_go_b", await nativeCurrent(initial));
    if (mode === "quit") {
      await nativeClick("quit");
      await wait("quit_confirm", () => dialog() && has("退出会停止由 GUI 启动的 Core"));
      click("取消", dialog());
      await wait("quit_confirm", () => !dialog() && has("运行中（GUI 启动）"));
      await nativeClick("quit");
      await wait("quit_confirm", () => dialog() && has("退出会停止由 GUI 启动的 Core"));
      await report("quit_confirm");
      click("停止 Core 并退出", dialog());
      return;
    }
    if (mode === "owned") {
      if (!current("go-a")) await select("go-a");
      await report("baseline", await nativeCurrent("go-a"));
      await hide();
      await nativeClick("go_b");
      await wait("menu_before_confirm", () => dialog()?.getAttribute("aria-label") === "确认切换账号");
      await wait("menu_before_confirm", async () => { const v = await read(); return v.visible && v.focused; });
      const v = await read();
      await report("menu_before_confirm", v.visible && v.focused && current("go-a") && v.a_checked && !v.b_checked);
      // Harness checks real CLI status while the Vue confirmation is still open.
      await sleep(1800);
      click("取消", dialog());
      await wait("menu_cancel", () => !dialog());
      await report("menu_cancel", current("go-a") && await nativeCurrent("go-a"));
      await sleep(1200);
      await nativeClick("go_b");
      await wait("menu_confirmed", () => dialog()?.getAttribute("aria-label") === "确认切换账号");
      click("确认", dialog());
      await wait("menu_confirmed", () => current("go-b") && !dialog());
      await wait("menu_confirmed", () => nativeCurrent("go-b"));
      await report("menu_confirmed");
      await select("go-a");
      await hide();
      await report("hidden");
      step = "cli_observed";
      // No timer loop or native wake during the 10-minute hidden interval.
      await new Promise((resolve, reject) => {
        const timer = setTimeout(() => { observer.disconnect(); reject(new Error("probe_timeout")); }, 660000);
        const observer = new MutationObserver(() => {
          if (current("go-b")) { clearTimeout(timer); observer.disconnect(); resolve(); }
        });
        observer.observe(document.body, { childList: true, subtree: true, characterData: true, attributes: true });
      });
      await wait("cli_observed", () => nativeCurrent("go-b"));
      await report("cli_observed", !(await read()).visible);
      await nativeClick("go_a");
      await wait("menu_before_confirm", () => dialog()?.getAttribute("aria-label") === "确认切换账号");
      await wait("menu_before_confirm", async () => { const v = await read(); return v.visible && v.focused; });
      const shown = await read();
      await report("menu_before_confirm", shown.visible && shown.focused && current("go-b") && shown.b_checked && !shown.a_checked);
      await sleep(500);
      click("确认", dialog());
      await wait("restored", () => current("go-a") && !dialog());
      if (initial !== "go-a") await select(initial);
      await report("restored", current(initial) && await nativeCurrent(initial));
    }
    await hide();
    await wait("stop_confirm", async () => (await read()).stop_enabled);
    await nativeClick("stop");
    await wait("stop_confirm", () => dialog() && has("最多等 30 秒"));
    await wait("stop_confirm", async () => { const v = await read(); return v.visible && v.focused; });
    const shown = await read();
    await report("stop_confirm", shown.visible && shown.focused && has("运行中（GUI 启动）"));
    click("确认停止", dialog());
    await wait("stopped", () => has("未运行（上次退出码 0）"), 45000);
    await report("stopped");
    await report("complete");
    await nativeClick("quit");
  } catch {
    await report(step, false);
  }
}
