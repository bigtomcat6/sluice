// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { readFileSync } from "node:fs";
import { mount, flushPromises } from "@vue/test-utils";
import ConfigEditor from "../src/components/ConfigEditor.vue";
import { markRaw, ref } from "vue";
import RouteRow from "../src/components/RouteRow.vue";
import { configFixture } from "./config-fixture";
import type { ConfigDocument } from "../src/control/config-client";

// Exact Rust-executed helper, real forms; the event delivery alone is doubled.
const guard = () => new Function(`return (${readFileSync("src/dev/c5-native-guard.js", "utf8")})`)();
const start = (run: ReturnType<typeof guard>, field: string, token = "test") => run("prepare", field) && run("begin", field, token);
const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => {
  (window as any).__c5NativeGuard?.cleanup();
  delete (window as any).__c5NativeFailed;
  wrappers.splice(0).forEach(w => w.unmount()); document.body.replaceChildren();
  vi.restoreAllMocks();
  vi.useRealTimers();
});
async function editor(kind: "provider" | "model" | "link" = "provider", base = configFixture()) {
  const host = document.createElement("div"); host.setAttribute("role", "dialog"); host.setAttribute("aria-label", "编辑配置"); document.body.append(host);
  // Render the actual C7 name destination; these tests exercise only native delivery,
  // not mutation actions (covered by mounted App C7 tests).
  const config = base as unknown as ConfigDocument;
  const flow = { edit: ref({ id: "new", region: "new", intent: {} }), busy: ref(false), message: ref(""), local: ref({ stash: {}, recent: {}, deleted: [] }), changes: ref({ items: [], warnings: [], notes: [], block: "", shrink: false }), projected: ref({ document: config, route: undefined, provider: null }), unavailable: ref({}), current: () => null };
  const w = kind === "link" ? mount(RouteRow, { attachTo: host, props: { document: config, flow: flow as any, disabled: false, now: Date.now() } }) : mount(ConfigEditor, { attachTo: host, props: { session: markRaw({ kind, base: config, deleting: false }), busy: false, available: true, message: "" } });
  wrappers.push(w);
  if (kind === "provider") {
    await w.get('[data-provider-tile="protocol:openai-chat"]').trigger("click"); await flushPromises();
    // The new-provider defaults are visible; these tests assert the native
    // guard's empty-before/insert-after contract, so start the human fields blank.
    for (const name of ["id", "name"]) w.get<HTMLInputElement>(`input[name="${name}"]`).element.value = "";
  }
  const input = (name: string) => w.get<HTMLInputElement>(`input[name="${name}"]`).element;
  const unmount = () => { wrappers.splice(wrappers.indexOf(w), 1); w.unmount(); };
  return { w, host, input, unmount };
}
// Platform double: native insertion consults the focused DOM destination at
// delivery time, not a captured input. A cancelled beforeinput inserts nothing.
function deliver(text = "c5-provider", doc = document) {
  const node = doc.activeElement as HTMLInputElement;
  const event = new doc.defaultView!.InputEvent("beforeinput", { bubbles: true, cancelable: true, inputType: "insertText", data: text });
  if (node.dispatchEvent(event)) { node.setRangeText(text, node.selectionStart!, node.selectionEnd!, "end"); node.dispatchEvent(new doc.defaultView!.InputEvent("input", { bubbles: true, inputType: "insertText" })); }
}
// jsdom cannot create trusted events. Double only the native input trust bit,
// retaining actual event target, beforeinput cancellation and rendered controls.
function trustedDelivery() {
  const add = HTMLInputElement.prototype.addEventListener;
  const remove = HTMLInputElement.prototype.removeEventListener;
  const listeners = new Map<EventListener, EventListener>();
  vi.spyOn(HTMLInputElement.prototype, "addEventListener").mockImplementation(function(this: HTMLInputElement, type, listener, options) {
    if (type !== "input" || typeof listener !== "function") return add.call(this, type, listener, options);
    const wrapped: EventListener = e => listener(new Proxy(e, { get: (t, p) => p === "isTrusted" ? true : Reflect.get(t, p, t) }));
    listeners.set(listener, wrapped); return add.call(this, type, wrapped, options);
  });
  vi.spyOn(HTMLInputElement.prototype, "removeEventListener").mockImplementation(function(this: HTMLInputElement, type, listener, options) {
    return remove.call(this, type, listeners.get(listener as EventListener) ?? listener, options);
  });
}
function complete(run: ReturnType<typeof guard>, field: string, text: string) {
  for (let index = 0; index < text.length; index++) {
    expect(run("arm", field, "test", index)).toBe(true);
    expect(run("ack", field, "test", index)).toBe(false);
    deliver(text[index]);
    expect(run("ack", field, "test", index), `effect ${index}: ${(document.activeElement as HTMLInputElement).value}`).toBe(true);
  }
  expect(run("settled", field, "test")).toBe(true);
}

it.each(["name", "password"])("provider_id refuses actual provider %s before delivery", async destination => {
  const x = await editor(), node = x.input(destination); node.focus();
  const run = guard();
  if (start(run, "provider_id")) deliver();
  expect(node.value).toBe("");
});

it.each([
  ["provider_id", "model"], ["provider_id", "link"],
  ["model_id", "provider"], ["model_id", "link"],
  ["link_id", "provider"], ["link_id", "model"],
] as const)("%s refuses same-name id in wrong %s form", async (field, kind) => {
  const x = await editor(kind), node = x.input("id"); node.focus();
  if (start(guard(), field)) deliver();
  expect(node.value).toBe("");
});

it.each(["name", "password"])("capturing guard cancels delayed delivery into %s after successful check", async destination => {
  const x = await editor(), id = x.input("id"), other = x.input(destination), run = guard();
  id.focus(); expect(start(run, "provider_id")).toBe(true);
  expect(run("check", "provider_id", "test")).toBe(true);
  expect(run("arm", "provider_id", "test", 0)).toBe(true);
  other.focus(); deliver("c");
  expect(other.value).toBe(""); expect(id.value).toBe("");
  id.focus(); expect(run("check", "provider_id", "test")).toBe(false);
});

it.each(["remove", "replace", "remove_restore", "form_replace", "document_replace", "attribute_restore", "disable", "readonly", "inert"])("never rebaselines %s inside one native action", async change => {
  const x = await editor(), id = x.input("id"), run = guard(); id.focus();
  expect(start(run, "provider_id")).toBe(true);
  expect(run("check", "provider_id", "test")).toBe(true);
  expect(run("arm", "provider_id", "test", 0)).toBe(true);
  let destination = id;
  if (change === "remove") { id.remove(); destination = x.input("name"); }
  if (change === "replace") { destination = id.cloneNode() as HTMLInputElement; id.replaceWith(destination); }
  if (change === "remove_restore") { const parent = id.parentNode!; id.remove(); parent.append(id); }
  if (change === "form_replace") { const form = x.w.element; form.replaceWith(form.cloneNode(true)); destination = x.host.querySelector('input[name="id"]')!; }
  if (change === "document_replace") { document.body.replaceChildren(); const next = await editor(); destination = next.input("id"); }
  if (change === "attribute_restore") { id.name = "name"; id.name = "id"; }
  if (change === "disable") x.w.get("fieldset").element.setAttribute("disabled", "");
  if (change === "readonly") id.readOnly = true;
  if (change === "inert") x.host.setAttribute("inert", "");
  destination.focus(); deliver("c");
  expect(destination.value).toBe(""); expect(id.value).toBe("");
  await flushPromises();
  expect(run("check", "provider_id", "test")).toBe(false);
  expect(start(run, "provider_id")).toBe(false);
});

it("pins token/field, rejects overlapping begin and missing/new-document state", async () => {
  const x = await editor(), run = guard(); x.input("id").focus();
  expect(run("check", "provider_id", "missing")).toBe(false);
  expect(run("begin", "provider_id", "test")).toBe(false);
  expect(start(run, "provider_id")).toBe(true);
  expect(run("begin", "provider_id", "other")).toBe(false);
  expect(run("check", "model_id", "test")).toBe(false);
  expect(run("check", "provider_id", "test")).toBe(false);
});

it.each(["link_id", "model_id", "provider_id", "base_url", "upstream", "reference"])("allows fixed enabled technical destination %s and cleans up", async field => {
  trustedDelivery();
  const kind = field === "link_id" ? "link" : field === "model_id" ? "model" : "provider";
  const base = configFixture(); if (field === "upstream") base.models[0].id = "c5-model";
  const x = await editor(kind, base), run = guard();
  if (field === "upstream") {
    // Only the two trial model selectors are permitted, not arbitrary upstream-*.
    await x.w.get('[name="model-c5-model"]').setValue(true);
  }
  if (field === "reference") await x.w.get('[data-auth="opencode"]').trigger("click");
  const name = field.endsWith("_id") ? "id" : field === "upstream" ? "upstream-c5-model" : field === "reference" ? "ref" : "base_url";
  const node = x.input(name); node.focus();
  expect(start(run, field)).toBe(true);
  expect(run("check", field, "test")).toBe(true);
  const expected = { link_id: "c5-link", model_id: "c5-model", provider_id: "c5-provider", base_url: "http://127.0.0.1:18921/v1", upstream: "c5-upstream", reference: "c5-ref" }[field]!;
  node.select(); complete(run, field, expected); expect(node.value).toBe(expected);
  expect(run("end", field, "test")).toBe(true);
  // Ordinary input is not blocked after success/error cleanup.
  const human = kind === "link" ? node : x.input("name"); human.focus(); deliver("ordinary"); expect(human.value).toContain("ordinary");
  expect((window as any).__c5NativeFailed).toBeUndefined();
  expect(run("check", field, "test")).toBe(false);
});

it("does not rebaseline even another allowed upstream between prepare and native begin", async () => {
  const base = configFixture(); base.models[0].id = "c5-model"; base.models[1].id = "fake-small";
  const x = await editor("provider", base), run = guard();
  await x.w.get('[name="model-c5-model"]').setValue(true); await x.w.get('[name="model-fake-small"]').setValue(true);
  const first = x.input("upstream-c5-model"), second = x.input("upstream-fake-small");
  first.focus(); expect(run("prepare", "upstream")).toBe(true);
  second.focus(); expect(run("begin", "upstream", "test")).toBe(false);
  deliver(); expect(first.value).toBe(""); expect(second.value).toBe("");
});

it.each(["autocapitalize", "autocorrect", "spellcheck", "maxlength", "autocomplete", "type", "readonly", "disabled", "duplicate"])("rejects initially invalid technical input: %s", async attribute => {
  const x = await editor(), node = x.input("id"), run = guard();
  node.focus();
  if (attribute === "duplicate") node.after(node.cloneNode());
  else node.setAttribute(attribute, attribute === "type" ? "password" : "wrong");
  expect(start(run, "provider_id")).toBe(false);
  expect(node.value).toBe("");
});

it("rejects non-trial upstream names", async () => {
  const x = await editor(), run = guard(); await x.w.get('[name="model-big"]').setValue(true);
  x.input("upstream-big").focus(); expect(start(run, "upstream")).toBe(false);
});

it.each(["error", "unmount", "pagehide", "lost_caller"])("retains uncertain delivery protection and requires teardown on %s", async reason => {
  vi.useFakeTimers();
  const x = await editor(), run = guard(); x.input("id").focus(); expect(start(run, "provider_id")).toBe(true);
  expect(run("arm", "provider_id", "test", 0)).toBe(true);
  if (reason === "pagehide") window.dispatchEvent(new Event("pagehide"));
  else if (reason === "lost_caller") await vi.advanceTimersByTimeAsync(10000);
  else {
    if (reason === "unmount") { x.unmount(); await flushPromises(); expect(run("check", "provider_id", "test")).toBe(false); }
    expect(run("cancel", "provider_id", "test")).toBe(false);
  }
  expect(run("end", "provider_id", "test")).toBe(false);
  expect(run("teardown_required", "provider_id", "test")).toBe(true);
  expect((window as any).__c5NativeGuard).toBeDefined();
  const next = await editor(), human = next.input("name"); human.focus(); deliver("c"); expect(human.value).toBe("");
  expect(start(run, "provider_id")).toBe(false);
});

it("requires action-bound trusted prefix effects, not a final value or send return", async () => {
  const x = await editor(), node = x.input("id"), run = guard(); node.focus(); expect(start(run, "provider_id")).toBe(true);
  expect(run("arm", "provider_id", "test", 0)).toBe(true);
  deliver("c"); // untrusted DOM event is not native proof
  expect(run("ack", "provider_id", "test", 0)).toBe(false);
  expect(run("settled", "provider_id", "test")).toBe(false);
  expect(run("end", "provider_id", "test")).toBe(false);
  expect(run("teardown_required", "provider_id", "test")).toBe(true);
});

it("cannot arm a second character before the first acknowledgement", async () => {
  const x = await editor(), run = guard(); x.input("id").focus(); expect(start(run, "provider_id")).toBe(true);
  expect(run("arm", "provider_id", "test", 0)).toBe(true);
  expect(run("arm", "provider_id", "test", 1)).toBe(false);
  expect(run("check", "provider_id", "test")).toBe(false);
  expect(run("teardown_required", "provider_id", "test")).toBe(true);
});

it("cancel before text work cleans listeners but keeps failure sticky", async () => {
  const x = await editor(), run = guard(); x.input("id").focus(); expect(start(run, "provider_id")).toBe(true);
  expect(run("cancel", "provider_id", "test")).toBe(true);
  expect((window as any).__c5NativeGuard).toBeUndefined();
  const human = x.input("name"); human.focus(); deliver("ordinary"); expect(human.value).toBe("ordinary");
  x.input("id").focus(); expect(start(run, "provider_id")).toBe(false);
});

it("mismatched or wrong-token text effects cannot acknowledge an action", async () => {
  trustedDelivery();
  const x = await editor(), run = guard(); x.input("id").focus(); expect(start(run, "provider_id")).toBe(true);
  expect(run("arm", "provider_id", "test", 0)).toBe(true);
  deliver("C"); expect(run("ack", "provider_id", "test", 0)).toBe(false);
  expect(run("ack", "provider_id", "other", 0)).toBe(false);
  expect(run("check", "provider_id", "test")).toBe(false);
});

it.each(["input", "form"])("rejects actual %s replacement after prepare but before native begin", async replacement => {
  const x = await editor(), run = guard(), node = x.input("id"); node.focus();
  expect(run("prepare", "provider_id")).toBe(true);
  const old = replacement === "input" ? node : x.w.element;
  old.replaceWith(old.cloneNode(true));
  const next = x.host.querySelector<HTMLInputElement>('input[name="id"]')!; next.focus();
  expect(run("begin", "provider_id", "test")).toBe(false);
  deliver("c"); expect(next.value).toBe(""); expect(node.value).toBe("");
});

it("a trusted non-text input event cannot stand in for the armed text effect", async () => {
  trustedDelivery();
  const x = await editor(), run = guard(), node = x.input("id"); node.focus(); expect(start(run, "provider_id")).toBe(true);
  expect(run("arm", "provider_id", "test", 0)).toBe(true);
  node.value = "c"; node.dispatchEvent(new Event("input", { bubbles: true }));
  expect(run("ack", "provider_id", "test", 0)).toBe(false);
  expect(run("end", "provider_id", "test")).toBe(false);
  expect(run("teardown_required", "provider_id", "test")).toBe(true);
});

it.each(["focus", "attributes"])("final %s loss cannot turn accounted text into native success", async loss => {
  trustedDelivery();
  const x = await editor(), run = guard(), node = x.input("id"); node.focus(); expect(start(run, "provider_id")).toBe(true);
  complete(run, "provider_id", "c5-provider");
  if (loss === "focus") x.input("name").focus();
  else { node.setAttribute("autocorrect", "on"); node.setAttribute("autocorrect", "off"); }
  expect(run("end", "provider_id", "test")).toBe(false);
  // All text effects are accounted, so cleanup is safe, but never a success/retry.
  expect((window as any).__c5NativeGuard).toBeUndefined();
  expect((window as any).__c5NativeFailed).toBe(true);
  node.focus(); expect(start(run, "provider_id")).toBe(false);
});

it("new browsing document cannot claim or check an old action", async () => {
  const x = await editor(), run = guard(); x.input("id").focus(); expect(start(run, "provider_id")).toBe(true);
  const frame = document.createElement("iframe"); document.body.append(frame);
  const next = frame.contentDocument!, win = frame.contentWindow!;
  next.body.append(next.importNode(x.host, true));
  const node = next.querySelector<HTMLInputElement>('input[name="id"]')!; node.focus();
  // A fresh global has no prepared identity, even if its form looks identical.
  const nextRun = new Function("window", "document", `return (${readFileSync("src/dev/c5-native-guard.js", "utf8")})`)(win, next);
  expect(nextRun("begin", "provider_id", "test")).toBe(false);
  expect(nextRun("check", "provider_id", "test")).toBe(false);
  expect(nextRun("end", "provider_id", "test")).toBe(false);
  expect(node.value).toBe("");
});

// LIMITATION, not WK runtime evidence: already-queued text can reach a fresh
// global. The supported boundary is failure + no resumption + owned teardown.
it("LIMITATION: replacement document may receive queued text but cannot inherit/resume or succeed", async () => {
  const x = await editor(), run = guard(); x.input("id").focus(); expect(start(run, "provider_id")).toBe(true);
  expect(run("check", "provider_id", "test")).toBe(true);
  expect(run("arm", "provider_id", "test", 0)).toBe(true);
  const frame = document.createElement("iframe"); document.body.append(frame);
  const next = frame.contentDocument!; next.body.append(next.importNode(x.host, true));
  const human = next.querySelector<HTMLInputElement>('input[name="name"]')!; human.focus();
  // Native queue delivery is doubled, not a claim that WK was run or observed.
  window.dispatchEvent(new Event("pagehide"));
  deliver("c", next);
  expect(human.value).toBe("c"); // impossibility counterexample remains visible
  const nextRun = new Function("window", "document", `return (${readFileSync("src/dev/c5-native-guard.js", "utf8")})`)(frame.contentWindow!, next);
  expect(nextRun("begin", "provider_id", "test")).toBe(false);
  expect(nextRun("check", "provider_id", "test")).toBe(false);
  let furtherDispatch = 0;
  if (run("check", "provider_id", "test")) { furtherDispatch++; deliver("5", next); }
  expect(furtherDispatch).toBe(0); expect(human.value).toBe("c");
  expect(run("settled", "provider_id", "test")).toBe(false);
  expect(run("end", "provider_id", "test")).toBe(false);
  expect(run("teardown_required", "provider_id", "test")).toBe(true);
});
