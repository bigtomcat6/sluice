// Injected by the opt-in debug native harness only. All operations go through real DOM/Vue.
async function (mode) {
  if (window.__g1Probe) return;
  window.__g1Probe = true;
  const call = (action) => window.__TAURI_INTERNALS__.invoke("g1_probe", { action });
  let step = "ready";
  const report = (name, ok = true) => call({ kind: "report", step: name, ok });
  const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
  const wait = async (name, predicate, timeout = 15000) => {
    step = name;
    const start = performance.now();
    while (!predicate()) {
      if (performance.now() - start > timeout) throw new Error("probe_timeout");
      await sleep(25);
    }
  };
  const buttons = (root = document) => [...root.querySelectorAll("button")];
  const button = (text, root = document) => buttons(root).find((b) => (b.getAttribute("data-page") || b.textContent.trim()) === text);
  const click = (text, root = document) => {
    const b = button(text, root);
    if (!b || b.disabled) throw new Error("probe_button");
    b.click();
  };
  const has = (text) => document.body.textContent.includes(text) || document.querySelector('[data-services-entry] [data-light="Core"]')?.closest('[role="status"]')?.getAttribute("title")?.includes(text);
  const row = () => document.querySelector('[data-row="lab"]');
  const ready = () => row() && !document.querySelector('[data-route-frame]') && !row().querySelector('[data-card="target"]').disabled;
  const services = async () => {
    const entry = document.querySelector("[data-services-entry]");
    await wait("services", () => entry && !entry.disabled && !entry.closest("[inert]"));
    entry.click(); await wait("services", () => document.querySelector("[data-service-core]"));
  };
  const routes = async () => { click("路由", document.querySelector("nav")); await wait("routes", ready); };
  const current = (id) => row()?.getAttribute('data-provider-id') === id;
  const dialog = () => document.querySelector('[role="dialog"]');
  const select = async (id) => {
    row().querySelector('[data-card="target"]').click();
    await wait("ui_go_a", () => document.querySelector(`[data-candidate="${id}"]`));
    document.querySelector(`[data-candidate="${id}"]`).click();
    await wait("ui_go_a", () => button("生效", document.querySelector('.bar')));
    click("生效", document.querySelector('.bar'));
    await wait("ui_go_a", () => current(id) && ready());
  };
  try {
    await wait("ready", () => has("未运行") || has("运行中（外部启动）"));
    await report("ready");
    step = "event_acl";
    const ipc = window.__TAURI_INTERNALS__;
    const eventId = await ipc.invoke("plugin:event|listen", {
      event: "core-state", target: { kind: "Any" }, handler: ipc.transformCallback(() => {}),
    });
    window.__TAURI_EVENT_PLUGIN_INTERNALS__.unregisterListener("core-state", eventId);
    await ipc.invoke("plugin:event|unlisten", { event: "core-state", eventId });
    await report("event_acl");
    if (mode === "external") {
      await wait("external", () => has("运行中（外部启动）") && ready());
      await services();
      const noLifecycle = !button("停止", document.querySelector("[data-service-core]")) && !button("启动", document.querySelector("[data-service-core]"));
      await routes();
      await report("external", noLifecycle && ready());
      await report("complete");
      await call({ kind: "menu_quit" });
      return;
    }
    await services();
    await wait("ready", () => button("启动") && !button("启动").disabled);
    click("启动");
    await wait("native_view", () => has("运行中（GUI 启动）"));
    await routes();
    await wait("native_view", ready);
    await report("native_view");
    if (mode === "native") {
      await report("native_quit");
      await call({ kind: "native_quit" });
      return;
    }
    if (mode === "quit") {
      await call({ kind: "menu_quit" });
      await wait("quit_wait", () => dialog() && has("退出会停止由 GUI 启动的 Core"));
      click("停止 Core 并退出", dialog());
      // The native monitor exits only after the owned Child has actually exited.
      await report("quit_wait");
      return;
    }
    const initial = current("go-a") ? "go-a" : "go-b";
    await report(initial === "go-a" ? "initial_go_a" : "initial_go_b");
    if (!current("go-a")) await select("go-a");
    await report("baseline_go_a");
    await report("waiting_cli");
    await wait("cli_go_b", () => current("go-b"), 120000);
    await report("cli_go_b");
    await select("go-a");
    await report("ui_go_a");
    for (const name of ["实时路由", "运行状态", "模型", "设置"]) {
      click(name);
      await wait("navigation", () => document.querySelector("main h1")?.textContent === ({运行状态:"用量"}[name] || name));
    }
    await report("navigation");
    await wait("settings", () => document.querySelector('[name="config_path"]').value.endsWith("/router-lab/core/config.toml"));
    await report("settings", document.querySelector('[name="config_path"]').disabled && document.querySelector('[name="state_dir"]').disabled);
    click("保存并重连");
    await wait("settings", () => has("设置已保存"));
    await services();
    await wait("settings", () => [...document.querySelectorAll("[data-core-paths] dd")].some(node => node.textContent === "正常"));
    click("启动日志");
    await wait("logs", () => document.querySelector('[data-log-source="startup"]')?.textContent.includes("sluice serving"));
    await report("logs");
    await call({ kind: "menu_quit" });
    await wait("quit_cancel", () => dialog() && has("退出会停止由 GUI 启动的 Core"));
    click("取消", dialog());
    await wait("quit_cancel", () => !dialog() && has("运行中（GUI 启动）"));
    await report("quit_cancel");
    await call({ kind: "close_reopen" });
    await sleep(1500);
    click("路由");
    // Restore the initial selection using the same Vue confirmation path.
    await wait("stop", ready);
    if (!current(initial)) await select(initial);
    await services();
    click("停止");
    await wait("stop", () => dialog() && has("最多等 30 秒"));
    await report("stop", !button("强制结束"));
    click("确认停止", dialog());
    await wait("stopped", () => has("未运行（上次退出码 0）"), 45000);
    await report("stopped");
    click("设置");
    await wait("settings", () => document.querySelector('[name="config_path"]') && !document.querySelector('[name="config_path"]').disabled);
    await services();
    click("启动日志");
    await wait("logs", () => document.querySelector('[data-log-source="startup"]')?.textContent.includes("GUI: Core exited code=Some(0) signal=None"));
    await report("complete");
    await call({ kind: "menu_quit" });
  } catch {
    // Do not print exceptions, DOM text, settings, responses or credentials.
    await report(step, false);
  }
}
