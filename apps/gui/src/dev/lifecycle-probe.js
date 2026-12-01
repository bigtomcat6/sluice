// DEBUG native injection. Closed workflow over actual component controls.
// No endpoints, tokens, file paths, process IDs or executable actions accepted.
async function (mode) {
  if (window.__lifecycleProbe) return;
  if (!["observe", "quit", "schedule_idle", "core_controls"].includes(mode)) throw new Error("fixture_mode");
  window.__lifecycleProbe = true;
  const call = (kind, timeout = 5000) => new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error("fixture_ipc_timeout")), timeout);
    Promise.resolve(window.__TAURI_INTERNALS__.invoke("lifecycle_probe", { action: { kind } })).then(
      value => { clearTimeout(timer); resolve(value); },
      () => { clearTimeout(timer); reject(new Error("fixture_ipc")); },
    );
  });
  // The native proof refuses rather than waits while the page's own status read
  // holds its single admission, so only a bounded retry can tell busy from wrong.
  const observe = async kind => {
    const end = Date.now() + 15000;
    for (;;) {
      try { return await call(kind); } catch (error) {
        if (error.message === "fixture_ipc_timeout" || Date.now() >= end) throw error;
        await new Promise(resolve => setTimeout(resolve, 250));
      }
    }
  };
  const one = selector => document.querySelector(selector);
  const wait = (predicate, timeout = 15000) => new Promise((resolve, reject) => {
    const timer = setTimeout(() => { observer.disconnect(); reject(new Error("fixture_timeout")); }, timeout);
    const check = () => { if (predicate()) { clearTimeout(timer); observer.disconnect(); resolve(); } };
    const observer = new MutationObserver(check);
    observer.observe(document.body, { childList: true, attributes: true, subtree: true });
    check();
  });
  const click = node => {
    if (!node || node.disabled || node.closest("[inert], fieldset:disabled")) throw new Error("fixture_control");
    node.click();
  };
  const enabled = selector => () => one(selector) && !one(selector).disabled;
  // Cores can take longer than one UI wait to leave and return between steps.
  const press = async selector => { await wait(enabled(selector), 30000); click(one(selector)); };
  const confirm = async () => { await wait(enabled("[data-core-confirm]"), 5000); click(one("[data-core-confirm]")); };
  // A click on a just-moved revision comes back as a rejected receipt with no effect, and
  // the page closes a dialog whose facts moved before confirmation. Only those repeat.
  const refused = () => one("[data-core-service]").textContent.match(/([0-9a-f]{32})：rejected/)?.[1];
  const settles = async (act, kind) => {
    for (let attempt = 0; attempt < 5; attempt++) {
      const before = refused();
      try { await act(); } catch (error) {
        if (error.message !== "fixture_timeout") throw error;
        await new Promise(resolve => setTimeout(resolve, 1000));
        continue;
      }
      for (const end = Date.now() + 30000; ;) {
        // The manager answers the proof only once the transaction it is in lets it.
        try { return await call(kind, 30000); } catch (error) {
          if (error.message === "fixture_ipc_timeout" || Date.now() >= end) throw error;
        }
        if (refused() && refused() !== before) break;
        await new Promise(resolve => setTimeout(resolve, 250));
      }
    }
    throw new Error("fixture_rejected");
  };
  const menu = async (item, confirmed) => {
    await observe(item);
    if (confirmed) await confirm();
  };
  const controls = async () => {
    await settles(async () => { await press("[data-core-stop]"); await confirm(); }, "stopped");
    await settles(() => press("[data-core-start]"), "changed");
    await settles(async () => { await press("[data-core-restart]"); await confirm(); }, "changed");
    await settles(async () => { await wait(enabled("[data-core-stop]"), 30000); await menu("menu_restart", true); }, "changed");
    await settles(async () => { await wait(enabled("[data-core-stop]"), 30000); await menu("menu_stop", true); }, "stopped");
    await settles(async () => { await wait(enabled("[data-core-start]"), 30000); await menu("menu_start", false); }, "changed");
  };
  try {
    await wait(() => one("[data-services-entry]"));
    click(one("[data-services-entry]"));
    await wait(() => one("[data-core-service] [data-runtime-build]"));
    await observe("mounted");
    if (mode === "schedule_idle") {
      await wait(() => one("[data-prepare-core]") && !one("[data-prepare-core]").disabled);
      click(one("[data-prepare-core]"));
      await wait(() => one("[data-schedule-core]") && !one("[data-schedule-core]").disabled);
      // Real controller freezes its own ID/revision. The manager rejects a click that
      // raced the prepare commit without effect, so only that receipt may repeat it.
      const reserved = () => one("[data-core-job]")?.textContent.includes("等待自然空闲");
      const rejected = () => one("[data-core-service]").textContent.includes("revision_conflict");
      for (let attempt = 0; ; attempt++) {
        click(one("[data-schedule-core]"));
        await wait(() => reserved() || rejected());
        if (reserved() || attempt === 4) break;
        await new Promise(resolve => setTimeout(resolve, 1000)); // The stale receipt stays on screen.
        await wait(() => reserved() || !one("[data-schedule-core]").disabled);
        if (reserved()) break;
      }
      await wait(reserved);
      await observe("observed"); // Native proof of the accepted old-Core reservation.
      await wait(() => one("[data-core-job]")?.textContent.includes("更新状态：completed"), 75000);
    }
    if (mode === "core_controls") await controls();
    else await observe("observed");
    if (mode === "quit" || mode === "schedule_idle" || mode === "core_controls") {
      click(one("[data-gui-quit]")); // Existing ordinary GUI exit owner, no TERM.
    }
  } catch {
    try { await call("failed"); } catch { /* Guardian requires a real terminal receipt. */ }
  }
}
