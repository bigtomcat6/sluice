// Native debug injection only. No imports, transport mocks, control fetches or app internals.
async function (mode) {
  if (window.__c3Probe) return;
  window.__c3Probe = true;
  const bounded = (promise, ms = 15000) => new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error("probe_timeout")), ms);
    Promise.resolve(promise).then(value => { clearTimeout(timer); resolve(value); }, () => {
      clearTimeout(timer); reject(new Error("probe_ipc"));
    });
  });
  const call = action => bounded(window.__TAURI_INTERNALS__.invoke("c3_probe", { action }));
  const report = step => call({ kind: "report", step, ok: true });
  const all = (selector, root = document) => [...root.querySelectorAll(selector)];
  const dialog = () => document.querySelector('[role="dialog"]');
  const text = (root = document.body) => root?.textContent ?? "";
  const button = (label, root = document) => all("button", root).find(b => (b.getAttribute("data-page") || text(b).trim()) === label);
  const enabled = b => b && !b.disabled && !b.closest("fieldset:disabled, [inert]");
  const check = ok => { if (!ok) throw new Error("probe_check"); };
  const clickNode = node => { check(enabled(node)); const details = node.closest("details"); if (details && !details.open) details.querySelector("summary").click(); node.click(); };
  const click = (label, root = document) => clickNode(button(label, root));
  // Only natural DOM changes wake these waits; no polling or fixed sleep as evidence.
  const wait = (predicate, ms = 15000) => new Promise((resolve, reject) => {
    let timer;
    const observer = new MutationObserver(test);
    function finish(error) {
      observer.disconnect(); clearTimeout(timer);
      if (error) reject(new Error("probe_wait")); else resolve();
    }
    function test() {
      try { if (predicate()) finish(false); } catch { finish(true); }
    }
    observer.observe(document.body, { subtree: true, childList: true, attributes: true, characterData: true });
    timer = setTimeout(() => finish(true), ms);
    test();
  });
  const field = async (name, value) => {
    const node = dialog()?.querySelector(`[name="${name}"]`);
    check(node && !node.disabled && !node.closest("fieldset:disabled"));
    if (node.type === "checkbox") {
      if (node.checked !== value) node.click();
    } else {
      const proto = node.tagName === "SELECT" ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
      Object.getOwnPropertyDescriptor(proto, "value").set.call(node, String(value));
      node.dispatchEvent(new Event(node.tagName === "SELECT" ? "change" : "input", { bubbles: true }));
    }
    // Let Vue's queued DOM/render jobs settle, without assuming any native IO is done.
    await Promise.resolve();
  };
  const navigate = async label => {
    await wait(() => enabled(button(label, document.querySelector("nav"))));
    click(label, document.querySelector("nav"));
    await wait(() => all("main h1").some(h => text(h) === ({提供商:"AI 服务",运行状态:"用量 Usage"}[label] || label)));
  };
  const services = async () => {
    await wait(() => enabled(document.querySelector("[data-services-entry]")));
    clickNode(document.querySelector("[data-services-entry]"));
    await wait(() => document.querySelector("[data-service-core]"));
  };
  const open = async label => {
    await wait(() => enabled(button(label)));
    click(label);
    await wait(() => dialog()?.querySelector("form"));
  };
  const save = async () => {
    const providerSave = document.querySelector("[data-provider-save]");
    if (providerSave) clickNode(providerSave); else click("保存", dialog());
    await wait(() => !dialog());
    check(!document.querySelector('[name="password"]'));
  };
  // Model edit/delete live in the detail panel: select the row first (idempotent inside wait predicates).
  const showModel = id => { const row = document.querySelector(`[data-model-row="${id}"]`); if (row && row.getAttribute("aria-pressed") !== "true") row.click(); return document.querySelector(`[data-edit-model="${id}"]`); };
  const card = () => document.querySelector('[data-row="build"]');
  const modelCard = () => card()?.querySelector('[data-card="model"]');
  const choice = id => document.querySelector(`[data-candidate="${id}"]`);
  const buildReady = target => card()?.getAttribute('data-model-id') === target && enabled(modelCard()) && !document.querySelector('[data-route-frame]');
  const pick = async id => {
    await wait(() => document.querySelector('[data-route-search]'));
    const input = document.querySelector('[data-route-search]');
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(input, id);
    input.dispatchEvent(new Event('input', { bubbles: true }));
    await wait(() => enabled(choice(id))); clickNode(choice(id)); await Promise.resolve();
  };
  const switchModel = async (target, provider = 'fake-a') => {
    await wait(() => enabled(modelCard())); clickNode(modelCard()); await pick(target);
    if (!dialog()) clickNode(card().querySelector('[data-card="target"]'));
    await pick(provider); click('生效', document.querySelector('.bar'));
    await wait(() => buildReady(target) && card().getAttribute('data-provider-id') === provider);
  };
  const createRoute = async (id, model, provider) => {
    click('新建路由'); await wait(() => document.querySelector('.new-row [data-route-name]'));
    const name = document.querySelector('.new-row [data-route-name]');
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(name, id);
    name.dispatchEvent(new Event('input', { bubbles: true })); await Promise.resolve();
    clickNode(document.querySelector('.new-row [data-card="model"]')); await pick(model); await pick(provider);
    click('创建', document.querySelector('.bar')); await wait(() => !document.querySelector('[data-route-frame]') && document.querySelector(`[data-row="${id}"]`));
  };
  const targetList = async () => { clickNode(card().querySelector('[data-card="target"]')); await wait(() => document.querySelector('[data-route-search]')); };
  const closeList = async () => { document.querySelector('[data-route-search]').dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })); await Promise.resolve(); click('关闭', document.querySelector('.bar')); await wait(() => !document.querySelector('[data-route-frame]')); };
  const stop = async () => {
    await services();
    await wait(() => enabled(button("停止")));
    click("停止");
    await wait(() => dialog()?.getAttribute("aria-label") === "确认 Core 操作");
    check(text(dialog()).includes("30 秒") && !button("强制结束", dialog()));
    await report("stop_confirm");
    click("确认停止", dialog());
    await wait(() => text().includes("未运行（上次退出码 0）") && !dialog(), 45000);
    await report("stopped");
  };
  const complete = async () => {
    await stop();
    await report("probe_complete");
    await call({ kind: "quit" });
  };
  // Usage Request rows show the server-filtered matching identity directly.
  const rows = () => all("[data-usage-row]").filter(row => row.children[2]?.textContent?.includes("build"));
  const rowMatches = upstream => {
    const row = rows()[0];
    return !!row && row.children[1]?.textContent?.includes("已完成") && row.children[3]?.textContent?.includes("fake-a") && row.children[3]?.textContent?.includes(upstream);
  };
  try {
    check(mode === "workflow" || mode === "migration");
    await services();
    await wait(() => text().includes("未运行"));
    check(!button("停止") && !dialog());
    await report("ready");
    await services();
    if (mode === "migration") {
      await wait(() => enabled(button("迁移配置")));
      check(button("启动")?.disabled);
      click("迁移配置");
      await wait(() => dialog()?.getAttribute("aria-label") === "迁移配置");
      check(text(dialog()).includes("config.toml.schema3.bak") && text(dialog()).includes("accounts.json.v1.bak"));
      click("确认迁移", dialog());
      await wait(() => !dialog() && text().includes("迁移完成，可以启动 Core") && enabled(button("启动")));
      click("启动");
      await wait(() => text().includes("运行中（GUI 启动）"));
      await navigate("路由");
      await wait(() => enabled(button("新建路由")));
      await report("core_started");
      await complete();
      return;
    }
    await wait(() => enabled(button("启动")));
    click("启动");
    await wait(() => text().includes("运行中（GUI 启动）"));
    await navigate("路由");
    await wait(() => enabled(button("新建路由")));
    // Fresh, empty tester fixtures only. Do not edit or repurpose existing objects.
    check(text().includes("还没有路由") && !modelCard());
    await report("core_started");
    await navigate("模型");
    check(!document.querySelector("[data-edit-model]"));
    for (const [id, context, output] of [["fake-big", 200000, 4096], ["fake-small", 50000, 1024]]) {
      if (id === "fake-small") await report("small_form_waiting");
      await open("新建模型");
      if (id === "fake-big") await report("big_form_opened");
      else await report("small_form_opened");
      await field("id", id); await field("context_limit", context); await field("output_limit", output);
      await save();
      if (id === "fake-big") {
        await report("big_editor_closed");
        await wait(() => { showModel("fake-big"); return text(document.querySelector("[data-model-facts]")).replace(/[,\s]/g, "").includes("上下文200K200000最大输出4K4096"); });
        await report("big_card_visible");
      }
      await wait(() => enabled(showModel(id)));
      if (id === "fake-big") await report("big_card_ready");
    }
    await report("models_saved");
    await navigate("提供商");
    check(!document.querySelector("[data-edit-provider]"));
    for (const [id, url, key, models] of [
      ["fake-a", "http://127.0.0.1:18921/v1", "C3_ONLY_FAKE_A_0123456789abcdef_NOT_A_REAL_KEY_SENTINEL", ["fake-big", "fake-small"]],
      ["fake-b", "http://127.0.0.1:18922/v1", "C3_ONLY_FAKE_B_fedcba9876543210_NOT_A_REAL_KEY_SENTINEL", ["fake-small"]],
    ]) {
      await open("新建提供商");
      clickNode(document.querySelector('[data-provider-tile="protocol:openai-chat"]'));
      await wait(() => dialog()?.querySelector('input[name="id"]'));
      await field("id", id); await field("base_url", url);
      check(dialog().querySelector('[name="password"]').type === "password");
      await field("password", key);
      for (const model of models) await field(`model-${model}`, true);
      if (id === "fake-a") await field("upstream-fake-big", "big-upstream");
      await save();
      await wait(() => enabled(document.querySelector(`[data-provider-select="${id}"]`)));
      clickNode(document.querySelector(`[data-provider-select="${id}"]`));
      await wait(() => enabled(document.querySelector(`[data-edit-provider="${id}"]`)));
      // A saved credential is never repopulated into a password input.
      clickNode(document.querySelector(`[data-edit-provider="${id}"]`));
      await wait(() => dialog()?.querySelector('[name="password"]'));
      check(dialog().querySelector('[name="password"]').value === "");
      click("取消", dialog()); await wait(() => !dialog());
    }
    await report("providers_saved"); await report("key_absent");
    await navigate("路由");
    await createRoute('build', 'fake-big', 'fake-a');
    await switchModel('fake-small', 'fake-b'); await switchModel('fake-big');
    await report("build_saved");
    await targetList(); check(!choice('fake-b') && !choice('fake-a') && card()?.getAttribute('data-provider-id') === 'fake-a'); await closeList();
    await report("gray_provider");
    await navigate("运行状态");
    await wait(() => enabled(button("请求 Requests")));
    click("请求 Requests");
    check(rows().length === 0);
    await report("big_ready");
    await wait(() => rows().length === 1 && rowMatches("big-upstream"), 120000);
    await report("big_row");
    const bigCount = rows().length;
    await navigate("路由"); await switchModel("fake-small");
    await targetList(); check(enabled(choice('fake-a')) && enabled(choice('fake-b'))); await closeList();
    await navigate("运行状态");
    await wait(() => enabled(button("请求 Requests")));
    click("请求 Requests");
    await report("small_ready");
    await wait(() => rows().length > bigCount && rowMatches("fake-small"), 120000);
    await report("small_row");
    await navigate("路由");
    await createRoute('tester', 'fake-small', 'fake-a');
    await report("tester_saved");
    await targetList(); await pick('fake-b'); click('生效', document.querySelector('.bar'));
    await wait(() => buildReady('fake-small') && card().getAttribute('data-provider-id') === 'fake-b');
    await report("build_edited");
    await switchModel("fake-big"); await switchModel("fake-small");
    await targetList(); check(enabled(choice('fake-b'))); await closeList();
    await report("step5_done");
    click("接入 OpenCode");
    await wait(() => dialog()?.querySelector("pre")?.textContent.includes('"tester"'));
    check(text(dialog().querySelector("pre")).includes("sluice") && text(dialog().querySelector("pre")).includes('"build"') && text(dialog().querySelector("pre")).includes("50000"));
    await report("fragment");
    click("取消", dialog()); await wait(() => !dialog());
    await complete();
  } catch {
    // No exception text, DOM/response dump, key, arbitrary path, retry, force stop or exit.
    await call({ kind: "report", step: "failed", ok: false });
  }
}
