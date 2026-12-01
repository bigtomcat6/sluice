// DEBUG C5 only. Rust executes this exact function; arguments are internal constants.
function (phase, field, token, index) {
  const key = "__c5NativeGuard";
  const previous = window[key];
  if (phase === "end" || phase === "cancel") {
    if (!previous) {
      if (phase === "cancel") window.__c5NativeFailed = true;
      return token === undefined && !window.__c5NativeFailed;
    }
    if (previous.field !== field || token !== undefined && previous.token !== token) { previous.invalidate(); return false; }
    const ok = phase === "end" && previous.finishable();
    if (!ok) previous.invalidate();
    // Uncertain text delivery is not cancelled by a timer/eval/error. Only the
    // owned WebView teardown may remove its remaining same-document protection.
    if (previous.pending()) return false;
    previous.cleanup(); return phase === "cancel" || ok;
  }
  if (phase === "begin") {
    if (!previous) return false;
    if (previous.token !== undefined || previous.field !== field || !previous.valid()) { previous.invalidate(); return false; }
    previous.token = token; return true;
  }
  if (phase !== "prepare") {
    if (!previous) return false; // Never establish a new baseline on a check.
    if (previous.token !== token || previous.field !== field) previous.invalidate();
    if (phase === "teardown_required") return previous.pending();
    if (!previous.valid()) return false;
    if (phase === "arm") return previous.arm(index);
    if (phase === "ack") return previous.ack(index);
    return phase === "check" || phase === "settled" && previous.settled();
  }
  if (window.__c5NativeFailed) return false;
  if (previous) { previous.invalidate(); return false; }
  const mapping = {
    link_id: ["link", ['input[data-route-name][name="id"]'], "text", "c5-link", "40"],
    model_id: ["model", ['input[name="id"]'], "text", "c5-model", "64"],
    provider_id: ["provider", ['input[name="id"]'], "text", "c5-provider", "64"],
    base_url: ["provider", ['input[name="base_url"]'], "url", "http://127.0.0.1:18921/v1"],
    upstream: ["provider", ['input[name="upstream-c5-model"]', 'input[name="upstream-fake-small"]'], "text", "c5-upstream", "4096"],
    reference: ["provider", ['input[name="ref"]'], "text", "c5-ref", "256"],
  }[field];
  if (!mapping) return false;
  const [kind, selectors, type, expected, maxlength] = mapping;
  const doc = document, root = doc.documentElement, node = doc.activeElement;
  const dialogs = () => [...doc.querySelectorAll(kind === "link" ? '.new-row[data-route-frame]' : '[role="dialog"][aria-label="编辑配置"]')];
  const dialog = dialogs()[0], form = kind === "link" ? dialog : dialog?.querySelector("form");
  const destinations = () => selectors.flatMap(selector => [...form.querySelectorAll(selector)]);
  let failed = false, pending = false, effect = false, completed = 0;
  const invalidate = () => { failed = true; window.__c5NativeFailed = true; };
  const inspect = records => {
    for (const record of records) {
      if (record.type === "childList" && [...record.removedNodes].some(n => n === node || n.contains?.(node))) invalidate();
      if (record.type === "attributes" && (record.target === node || record.target.contains(node))
        && ["name", "type", "form", "disabled", "readonly", "inert", "hidden", "aria-disabled", "autocapitalize", "autocorrect", "spellcheck", "autocomplete", "maxlength", "data-editor-kind"].includes(record.attributeName)) invalidate();
    }
  };
  const observer = new MutationObserver(inspect);
  const valid = () => {
    inspect(observer.takeRecords());
    if (failed) return false;
    const ok = window.document === doc && doc.documentElement === root
      && node instanceof HTMLInputElement && node.ownerDocument === doc && node.isConnected
      && doc.activeElement === node && dialogs().length === 1 && dialogs()[0] === dialog
      && (kind === "link" ? dialog === form && node.form === null && form.matches('.new-row[data-route-frame]')
        : dialog.querySelectorAll("form").length === 1 && dialog.querySelector("form") === form && form.getAttribute("data-editor-kind") === kind && node.form === form)
      && destinations().filter(n => n === node).length === 1
      && destinations().filter(n => n.name === node.name).length === 1
      && node.type === type && !node.matches(":disabled") && !node.readOnly
      && !node.closest("[inert], [hidden], [aria-disabled='true']")
      && node.getAttribute("autocapitalize") === "off" && node.getAttribute("autocorrect") === "off"
      && node.getAttribute("spellcheck") === "false"
      && (!maxlength || node.getAttribute("maxlength") === maxlength)
      && (!field.endsWith("_id") || node.getAttribute("autocomplete") === "off");
    if (!ok) invalidate();
    return ok;
  };
  if (!valid()) { observer.disconnect(); return false; }
  const beforeinput = event => {
    // This must run in the content process at delivery, not just before IPC.
    if (!valid() || !pending || event.target !== node) {
      invalidate(); event.preventDefault(); event.stopImmediatePropagation();
    }
  };
  const focusout = event => { if (event.target === node) invalidate(); };
  const input = event => {
    if (event.target !== node || event.isTrusted !== true || event.inputType !== "insertText") return;
    if (!valid() || !pending || node.value !== expected.slice(0, completed + 1)) { invalidate(); return; }
    effect = true;
  };
  const settled = () => !failed && !pending && completed === expected.length && node.value === expected;
  const cancel = () => { invalidate(); if (!pending) cleanup(); };
  const cleanup = () => {
    observer.disconnect(); clearTimeout(timer);
    window.removeEventListener("beforeinput", beforeinput, true);
    window.removeEventListener("focusout", focusout, true);
    node.removeEventListener("input", input, true);
    window.removeEventListener("pagehide", cancel, true);
    if (window[key]?.cleanup === cleanup) delete window[key];
  };
  // Lost callers fail sticky; never interpret elapsed time as queue drainage.
  const timer = setTimeout(cancel, 10000);
  window[key] = {
    token, field, valid, invalidate, cleanup, settled, pending: () => pending,
    finishable: () => valid() && (completed === 0 && !pending || settled()),
    arm: index => {
      if (!Number.isInteger(index) || index !== completed || pending || index >= expected.length || window[key].token === undefined) { invalidate(); return false; }
      pending = true; effect = false; return true;
    },
    ack: index => {
      if (index !== completed || !pending || !effect || node.value !== expected.slice(0, completed + 1)) return false;
      pending = false; completed++; return true;
    },
  };
  window.addEventListener("beforeinput", beforeinput, true);
  window.addEventListener("focusout", focusout, true);
  node.addEventListener("input", input, true);
  window.addEventListener("pagehide", cancel, true);
  observer.observe(doc, { subtree: true, childList: true, attributes: true });
  return true;
}
