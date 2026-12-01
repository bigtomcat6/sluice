// DEBUG-only C4-trial injection. Fixed forms/fixtures; no fetch, Vue internals or secret output.
async function (mode, nativeGuard) {
  if (window.__c5Probe) return;
  window.__c5Probe = true;
  const check = ok => { if (!ok || window.__c5NativeFailed) throw new Error("c5_check"); };
  const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
  const call = action => window.__TAURI_INTERNALS__.invoke("c4_probe", { action });
  const report = (step, ok = true) => call({ kind: "report", step, ok });
  const all = (selector, root = document) => [...(root?.querySelectorAll(selector) ?? [])];
  const one = selector => document.querySelector(selector);
  const text = node => node?.textContent ?? "";
  const button = (label, root = document) => all("button", root).find(n => (n.getAttribute("data-page") || text(n).trim()) === label);
  const enabled = node => node && !node.disabled && !node.closest("fieldset:disabled, [inert]");
  const click = node => { check(enabled(node)); node.click(); };
  const dialog = () => one('[role="dialog"][aria-label="编辑配置"]') ?? one('.new-row[data-route-frame]');
  const field = name => dialog()?.querySelector(`[name="${name}"]`);
  const notices = () => all("[data-operation-result]");
  const notice = () => { check(notices().length === 1); return text(notices()[0]).trim(); };
  const wait = (predicate, ms = 15000) => new Promise((resolve, reject) => {
    let timer;
    const observer = new MutationObserver(test);
    function finish(ok) { observer.disconnect(); clearTimeout(timer); ok ? resolve() : reject(new Error("c5_wait")); }
    function test() { try { if (predicate()) finish(true); } catch { finish(false); } }
    observer.observe(document.body, { subtree: true, attributes: true, childList: true, characterData: true });
    timer = setTimeout(() => finish(false), ms); test();
  });
  const navigate = async label => {
    await wait(() => enabled(button(label, one('nav[aria-label="主导航"]'))));
    click(button(label, one("nav"))); await wait(() => text(one("main h1")) === ({提供商:"AI 服务",运行状态:"用量 Usage"}[label] || label));
  };
  const open = async node => {
    // Disabled edit/create controls are the actual current-document gate (revision/epoch/generation).
    await wait(() => enabled(node())); click(node());
    await wait(() => dialog()?.querySelector("form") && enabled(field("id")) || dialog()?.matches('.new-row[data-route-frame]') && enabled(field("id")) || dialog() && field("id")?.disabled && enabled(button("取消", dialog())));
  };
  // Model edit lives in the detail panel: select the row first (idempotent inside wait predicates).
  const showModel = id => { const row = one(`[data-model-row="${id}"]`); if (row && row.getAttribute("aria-pressed") !== "true") row.click(); return one(`[data-edit-model="${id}"]`); };
  const cancel = async () => { click(button("取消", dialog())); const discard = one('[data-discard-confirm]'); if (discard) click(discard); await wait(() => !dialog()); };
  const save = async () => { click(one('[data-provider-save]') ?? button(dialog()?.matches('.new-row') ? "创建" : "保存", dialog())); await wait(() => !dialog()); };
  // A new provider starts on the grid; the probe uses the custom OpenAI Chat tile.
  const openProvider = async () => {
    await wait(() => enabled(button("新建提供商"))); click(button("新建提供商"));
    await wait(() => one('[data-provider-tile="protocol:openai-chat"]'));
    click(one('[data-provider-tile="protocol:openai-chat"]'));
    await wait(() => enabled(field("id")));
    for (const name of ["id", "name"]) { field(name).value = ""; field(name).dispatchEvent(new Event("input", { bubbles: true })); }
  };
  const routeCard = id => one(`[data-row="${id}"]`);
  const routeReady = (id, model, provider) => !one('[data-route-frame]') && routeCard(id)?.getAttribute('data-model-id') === model && routeCard(id)?.getAttribute('data-provider-id') === provider && enabled(one(`[data-card="route"][data-route="${id}"]`));
  const openRoute = async id => { await wait(() => enabled(one(`[data-card="route"][data-route="${id}"]`))); click(one(`[data-card="route"][data-route="${id}"]`)); await wait(() => one(`[role="dialog"][aria-label="${id} 的路由设置"]`)); };
  const closeRoute = async () => { click(one('[aria-label="收起详细配置"]')); await wait(() => !one('.dpanel')); click(button("关闭", one('.bar'))); await wait(() => !one('[data-route-frame]')); };
  const attributes = node => {
    check(node && node.getAttribute("autocapitalize") === "off" && node.getAttribute("autocorrect") === "off" && node.getAttribute("spellcheck") === "false");
  };
  const humanName = () => {
    const node = field("name"); check(node);
    check(["autocapitalize", "autocorrect", "spellcheck"].every(a => !node.hasAttribute(a)));
  };
  const typed = new Set();
  const nativeFailure = async step => {
    await report(step, false); await report("c5_native_input_unavailable", false); throw new Error("c5_native");
  };
  const typeNative = async (name, target, expected) => {
    const node = field(name); check(enabled(node)); attributes(node);
    node.focus(); node.select(); check(document.activeElement === node); attributes(node);
    let trusted = false, wake = () => {};
    let completed = false;
    // Observe only a trust boolean, never keyboard events, input data, arbitrary values or keys.
    const input = event => { trusted ||= event.isTrusted === true; wake(); };
    node.addEventListener("input", input);
    try {
      // Pin before the IPC hop. Native begin may claim this identity, never replace it.
      check(nativeGuard("prepare", target) === true);
      try { check(await call({ kind: "native_input", field: target }) === true); }
      catch { await nativeFailure("c5_native_dispatch_failed"); }
      // Keep independent trusted-value observation; IPC success alone is not input proof.
      await new Promise(resolve => {
        const timer = setTimeout(resolve, 5000);
        wake = () => { if (trusted && node.value === expected) { clearTimeout(timer); resolve(); } };
        wake();
      });
      await sleep(100);
      if (!trusted) await nativeFailure("c5_native_untrusted");
      if (node.value !== expected) await nativeFailure("c5_native_value_mismatch");
      check(node.isConnected && node.ownerDocument === document && document.activeElement === node);
      nativeGuard("end", target);
      attributes(node); node.blur(); await sleep(400);
      if (document.activeElement === node || node.value !== expected) await nativeFailure("c5_native_blur_mismatch");
      attributes(node); typed.add(target); completed = true;
    } finally {
      // Error/cancel is sticky. In-flight text keeps its protection until the
      // native side tears down this owned trial; finally is not queue drainage.
      if (!completed) nativeGuard("cancel", target);
      node.removeEventListener("input", input);
    }
  };
  const choose = async (name, checked) => {
    const node = field(name); check(enabled(node)); if (node.checked !== checked) click(node);
    await wait(() => field(name)?.checked === checked);
  };
  const authReference = async () => {
    const node = document.querySelector('[data-auth="opencode"]'); check(enabled(node)); click(node);
    await wait(() => field("ref"));
    await typeNative("ref", "reference", "c5-ref");
    // This form must be cancelled: never save an OpenCode reference or cause an auth read.
  };
  const providerFields = async () => {
    await typeNative("id", "provider_id", "c5-provider"); humanName();
    await typeNative("base_url", "base_url", "http://127.0.0.1:18921/v1");
    await choose("model-c5-model", true); await wait(() => field("upstream-c5-model"));
    await typeNative("upstream-c5-model", "upstream", "c5-upstream");
  };
  let timerObserver;
  try {
    check(mode === "c5");
    await navigate("实时路由");
    await wait(() => all('table[aria-label="活跃会话列表"] tbody tr').length === 8
      && one('[data-live-state="ready"]'), 30000);
    await report("c5_ready");

    // C6 preflight on the untouched trial fixture; receipts remain the closed C5 vocabulary.
    const routes = ["build", "implementer", "tester"];
    await navigate("路由");
    await wait(() => routes.every(id => enabled(one(`[data-card="route"][data-route="${id}"]`))));
    check(all("main [data-row]").length === routes.length);
    for (const id of routes) {
      const card = routeCard(id), pill = card.querySelector('[data-card="route"]').parentElement;
      check(pill.title === `OpenCode 里的模型：sluice/${id}`);
      check(!/https?:\/\/|sluice-|地址/.test(text(card)) && !button("复制地址", card));
      await openRoute(id); const code = one('.dpanel .copyrow code'), copy = button("复制", one('.dpanel'));
      check(copy && text(code) === `sluice/${id}`);
      click(copy); await closeRoute(); // Rejection is allowed; rendered proof is not pasteboard proof.
    }
    await wait(() => enabled(button("接入 OpenCode", one("main"))));
    click(button("接入 OpenCode", one("main")));
    const fragmentDialog = () => one('[role="dialog"][aria-label="接入 OpenCode"]');
    await wait(() => text(fragmentDialog()?.querySelector("pre")).trim() && enabled(button("复制片段", fragmentDialog())));
    // Parse in memory only: never report the fragment, token reference or arbitrary DOM text.
    const fragment = JSON.parse(text(fragmentDialog().querySelector("pre")));
    const keys = value => value && typeof value === "object" && !Array.isArray(value) ? Object.keys(value).sort().join() : "";
    check(keys(fragment) === "$schema,provider" && fragment.$schema === "https://opencode.ai/config.json");
    check(keys(fragment.provider) === "sluice");
    const provider = fragment.provider["sluice"];
    check(keys(provider) === "models,name,npm,options" && provider.name === "Sluice" && provider.npm === "@ai-sdk/openai-compatible");
    check(keys(provider.options) === "apiKey,baseURL,headers" && provider.options.baseURL === "http://127.0.0.1:18917/v1");
    check(keys(provider.options.headers) === "X-ModelRouter-Client" && provider.options.headers["X-ModelRouter-Client"] === "opencode");
    check(typeof provider.options.apiKey === "string" && /^\{file:\/[^{}\r\n]+\/data-token\}$/.test(provider.options.apiKey));
    check(keys(provider.models) === "build,implementer,tester" && Object.keys(provider.models).join() === routes.join());
    for (const id of routes) {
      const model = provider.models[id];
      check(keys(model) === "limit,name" && model.name === id); // Exact keys exclude an OpenCode id override.
      check(keys(model.limit) === "context,output" && [model.limit.context, model.limit.output].every(n => Number.isSafeInteger(n) && n > 0));
    }
    click(button("复制片段", fragmentDialog()));
    click(button("取消", fragmentDialog())); await wait(() => !fragmentDialog());

    await navigate("模型"); await open(() => button("新建模型"));
    humanName(); await typeNative("id", "model_id", "c5-model"); await save();
    await open(() => showModel("c5-model"));
    check(field("id").disabled && field("id").value === "c5-model"); attributes(field("id")); humanName(); await cancel();

    await navigate("提供商"); await openProvider();
    await providerFields(); await authReference(); await cancel();
    await openProvider(); await providerFields();
    const password = field("password"); check(enabled(password) && password.value === "");
    // Public synthetic-only fixture, never a real credential. No clipboard access.
    password.value = "C5_SYNTHETIC_NOT_A_SECRET_" + "c".repeat(48);
    password.dispatchEvent(new Event("input", { bubbles: true })); await save();
    await wait(() => enabled(one('[data-provider-select="c5-provider"]')));
    click(one('[data-provider-select="c5-provider"]')); await open(() => one('[data-edit-provider="c5-provider"]'));
    check(field("id").disabled && field("id").value === "c5-provider"); attributes(field("id")); humanName();
    check(field("password").value === "");
    await typeNative("base_url", "base_url", "http://127.0.0.1:18921/v1");
    await typeNative("upstream-c5-model", "upstream", "c5-upstream");
    await choose("model-fake-small", true); await wait(() => field("upstream-fake-small"));
    await typeNative("upstream-fake-small", "upstream", "c5-upstream");
    await authReference(); await cancel();

    await navigate("路由"); await open(() => button("新建路由"));
    await typeNative("id", "link_id", "c5-link");
    click(one('.new-row [data-card="model"]')); await wait(() => enabled(one('[data-candidate="c5-model"]'))); click(one('[data-candidate="c5-model"]'));
    await wait(() => enabled(one('[data-candidate="c5-provider"]'))); click(one('[data-candidate="c5-provider"]'));
    check(routeCard("new").getAttribute('data-model-id') === 'c5-model');
    await report("c5_create_attributes"); check(typed.size === 6); await report("c5_lowercase_native");
    await save();
    await wait(() => routeReady("c5-link", "c5-model", "c5-provider"));
    await report("c5_link_created");
    await openRoute("c5-link"); check(text(one('.dpanel .copyrow code')) === 'sluice/c5-link' && !one('.dpanel input[name="id"]')); await closeRoute(); await report("c5_edit_attributes");

    await navigate("实时路由");
    // Only targets with traffic have cards: the workload drives A and B, and the new route has none yet.
    await wait(() => ["fake-a|fake-small", "fake-b|fake-small"].every(id => one(`[data-route="${id}"]`)), 30000);
    check(!one('[data-route="c5-provider|c5-model"]'));
    for (const card of all("[data-route].live-route")) {
      check(!card.querySelector("[data-credential]") && !text(card).includes("凭据") && !card.title.includes("凭据") && all("[title]", card).every(n => !n.title.includes("凭据")));
    }
    await report("c5_credentials_absent");

    // C7 cannot remove a route's current target. Exercise implicit alignment via
    // the real provider form instead: fake-b still covers fake-small everywhere.
    await navigate("提供商"); click(one('[data-provider-select="fake-a"]')); await open(() => one('[data-edit-provider="fake-a"]'));
    await choose("model-fake-small", false); await save();
    await wait(() => notices().length === 1 && notice().includes("build 的当前提供商已不在生效列表里，已切到 fake-b")
      && enabled(one('[data-provider-select="fake-a"]')));
    check(!notice().includes("selection_changed") && !notice().includes("已切到 fake-a"));
    await report("c5_warning_chinese");
    await navigate("实时路由"); check(notices().length === 0);
    // A newly selected target's wire appears with its first request, which the workload sends.
    await wait(() => one('[data-route="fake-b|fake-small"]')?.classList.contains("current")
      && one('[data-edge="build|fake-b|fake-small"]') && !one('[data-edge="build|fake-b|fake-small"]').classList.contains("old"), 30000);
    await report("c5_navigation_clear");

    await navigate("提供商"); click(one('[data-provider-select="fake-a"]')); await open(() => one('[data-edit-provider="fake-a"]'));
    await choose("model-fake-small", true); await save();
    await wait(() => enabled(one('[data-provider-select="fake-a"]')) && notices().length === 1 && notice() === "配置已保存");
    await navigate("路由"); await wait(() => routeReady('build', 'fake-small', 'fake-b'));
    click(one('[data-card="target"][data-route="build"]')); await wait(() => enabled(one('[data-candidate="fake-a"]'))); click(one('[data-candidate="fake-a"]'));
    await wait(() => enabled(button('生效', routeCard('build'))));
    check(notices().length === 0); // New operation clears old result before its receipt.
    let started = 0, removed = 0, sequence = "", updates = 0;
    timerObserver = new MutationObserver(() => {
      const result = notices();
      if (!started && result.length === 1 && text(result[0]).includes("已改走")) started = performance.now();
      if (started && !result.length && !removed) removed = performance.now();
      // Count real accepted snapshot projections while diagnostics stay on Services.
      const next = one("main")?.getAttribute("data-snapshot-sequence") ?? "";
      if (started && next && next !== sequence) { updates++; sequence = next; }
    });
    timerObserver.observe(document.body, { subtree: true, childList: true, characterData: true, attributes: true });
    click(button('生效', routeCard('build'))); // One atomic PUT, no shortcut/retry or clipboard.
    await wait(() => routeReady('build', 'fake-small', 'fake-a') && notices().length === 1 && notice().includes("已改走") && started > 0);
    check(!notice().includes("配置已保存"));
    await report("c5_replacement");
    await sleep(Math.max(0, 7500 - (performance.now() - started)));
    check(notices().length === 1 && notice().includes("已改走"));
    await wait(() => notices().length === 0 && removed > 0, 1500);
    check(removed - started >= 7900 && removed - started <= 8500 && updates >= 5);
    await report("c5_auto_clear");

    // C7 §6.3: actual rendered controls only. No new native-input enums/receipts.
    const pick = async (kind, id) => {
      await wait(() => enabled(one(`[data-card="${kind}"][data-route="build"]`)));
      click(one(`[data-card="${kind}"][data-route="build"]`));
      await wait(() => enabled(one(`[data-candidate="${id}"]`)));
      click(one(`[data-candidate="${id}"]`));
      await wait(() => !one('.pop'));
    };
    const applyBuild = async (model, provider) => {
      await wait(() => enabled(button('生效', routeCard('build'))));
      click(button('生效', routeCard('build')));
      await wait(() => routeReady('build', model, provider) && notices().length === 1);
    };
    // Separate model-only, target-only, then combined model+target in ONE Apply.
    await pick('model', 'fake-big'); await applyBuild('fake-big', 'fake-a');
    await pick('model', 'fake-small'); await applyBuild('fake-small', 'fake-a');
    await pick('target', 'fake-b'); await applyBuild('fake-small', 'fake-b');
    await pick('target', 'fake-a'); await applyBuild('fake-small', 'fake-a');
    await pick('model', 'fake-big'); await applyBuild('fake-big', 'fake-a');
    await pick('model', 'fake-small'); await pick('target', 'fake-b'); await applyBuild('fake-small', 'fake-b');
    await pick('target', 'fake-a'); await applyBuild('fake-small', 'fake-a');

    await pick('target', 'fake-b'); click(one('[data-route-overlay]'));
    await wait(() => routeReady('build', 'fake-small', 'fake-a') && enabled(one('[data-resume="build:switch"]')));
    await navigate('模型'); await navigate('路由');
    await wait(() => routeReady('build', 'fake-small', 'fake-a') && enabled(one('[data-resume="build:switch"]')));
    click(one('[data-resume="build:switch"]'));
    await wait(() => routeCard('build')?.getAttribute('data-provider-id') === 'fake-b' && enabled(button('生效', routeCard('build'))));
    // Stash again, edit the real model form, then resume/rebase the same pending B.
    click(one('[data-route-overlay]')); await wait(() => routeReady('build', 'fake-small', 'fake-a'));
    await navigate('模型'); await open(() => showModel("fake-small"));
    check(field('context_limit').value === '50000' && field('output_limit').value === '2048');
    // Fixed synthetic numeric UI fixture; NOT trusted/native/hardware input evidence.
    field('context_limit').value = '51000'; field('context_limit').dispatchEvent(new Event('input', { bubbles: true }));
    click(button('保存', dialog())); await wait(() => enabled(button('确认保存', dialog())));
    click(button('确认保存', dialog())); await wait(() => !dialog() && enabled(showModel("fake-small")));
    await navigate('路由'); await wait(() => routeReady('build', 'fake-small', 'fake-a') && enabled(one('[data-resume="build:switch"]')));
    click(one('[data-resume="build:switch"]')); await applyBuild('fake-small', 'fake-b');
    check(one('[data-card="model"][data-route="build"]').parentElement.title.includes('上下文 50K · 输出 2K'));
    await openRoute('build'); check(text(one('.dpanel')).includes('上下文 50K') && text(one('.dpanel')).includes('输出 2K')); await closeRoute();
    await navigate('模型'); await open(() => showModel("fake-small"));
    check(field('context_limit').value === '51000' && field('output_limit').value === '2048'); await cancel();
    await navigate('路由'); await wait(() => routeReady('build', 'fake-small', 'fake-b'));
    await pick('target', 'fake-a'); await applyBuild('fake-small', 'fake-a');

    const setThinking = async (level, scope) => {
      await wait(() => enabled(one('[data-expand="model"][data-route="build"]'))); click(one('[data-expand="model"][data-route="build"]'));
      await wait(() => enabled(one('[data-thinking]')));
      const select = one('[data-thinking]'); select.value = level;
      select.dispatchEvent(new Event('change', { bubbles: true }));
      await wait(() => enabled(button(scope, one('.dpanel')))); click(button(scope, one('.dpanel')));
      click(one('[aria-label="收起详细配置"]')); await wait(() => !one('.dpanel'));
      await applyBuild('fake-small', 'fake-a');
    };
    const badge = id => routeCard(id)?.querySelector('[data-card="model"] .thb');
    await setThinking('high', '全局');
    for (const id of routes) check(text(badge(id)).trim() === 'high' && badge(id).title === '思考程度：高（全局）');
    // Let the existing eight-session workload reach the fakes; the probe makes no requests.
    await sleep(8000);
    await setThinking('max', '本次');
    check(text(badge('build')).trim() === 'max' && badge('build').title === '思考程度：最高（本次）');
    for (const id of ['implementer', 'tester']) check(text(badge(id)).trim() === 'high' && badge(id).title === '思考程度：高（全局）');
    await sleep(8000);

    // C5 already created this route through native UI; delete it last, inline-confirmed.
    await openRoute('c5-link'); await wait(() => enabled(one('[data-delete-route]'))); click(one('[data-delete-route]'));
    await wait(() => enabled(one('[data-delete-confirm]')));
    check(routeCard('c5-link') && text(one('.dpanel')).includes('新建同名路由即可恢复'));
    click(one('[data-delete-confirm]'));
    await wait(() => !routeCard('c5-link') && !one('[data-route-frame]') && notices().length === 1 && notice().includes('已删除 c5-link'));
    check(all('main [data-row]').length === 3 && routeReady('build', 'fake-small', 'fake-a'));
    check(text(badge('build')).trim() === 'max' && ['implementer', 'tester'].every(id => text(badge(id)).trim() === 'high'));
    await report("c5_complete"); await report("probe_complete");
    // Leave GUI, external Core, workload and guardians alive for the tester's evidence/normal stop.
  } catch {
    // Closed bool/time receipts only. No exception, DOM/text, path, body or credential dumps.
    await report("failed", false);
  } finally { timerObserver?.disconnect(); }
}
