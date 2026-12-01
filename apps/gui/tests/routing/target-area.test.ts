// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { v4Capabilities, v5Capabilities, v6Capabilities } from "../capability-fixture";
import { q, routeHarness } from "./harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); });
async function open(change?: (w: any) => void, pin?: string, capabilities?: () => Response) {
  const x = routeHarness({ change: w => { w.links[0].route = [{ provider: "a" }, { provider: "b" }]; change?.(w); }, ...(capabilities ? { capabilities } : {}) });
  mounted.push(x); await flushPromises();
  if (pin) {
    const s = structuredClone(x.state.value.snapshot!);
    s.selections[0].routing = { plan: [], attempts: 2, pin: { provider: pin, pinned_at: "2026-11-05T01:00:00Z", expires_at: null }, primary: { provider: pin, by: "pin" }, unavailable: [], next_change: null, schedule_errors: [] };
    x.state.value = { ...x.state.value, snapshot: s }; await flushPromises();
  }
  q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
  return x;
}
const order = () => [...document.querySelectorAll("[data-list-row]")].map(r => r.getAttribute("data-list-row"));
const key = (el: Element, key: string, altKey = false) => el.dispatchEvent(new KeyboardEvent("keydown", { key, altKey, bubbles: true }));
function rect(el: Element, top: number, height = 40) { (el as HTMLElement).getBoundingClientRect = () => new DOMRect(0, top, 400, height); }
const pointer = (target: EventTarget, type: string, clientY: number) => target.dispatchEvent(new MouseEvent(type, { button: 0, clientX: 100, clientY, bubbles: true }));

it("moves cards with the keyboard and the buttons", async () => {
  const x = await open();
  key(q('[data-list-row="a"]')!, "ArrowDown", true); await flushPromises();
  expect(order()).toEqual(["b", "a"]);
  expect(x.flow.edit.value!.intent.route).toEqual([{ provider: "b" }, { provider: "a" }]);
  expect(document.activeElement?.getAttribute("data-list-row")).toBe("a");
  q('[data-list-row="a"] [data-up]')!.click(); await flushPromises();
  expect(order()).toEqual(["a", "b"]);
  expect(x.flow.edit.value!.intent.route).toBeUndefined();
  key(q('[data-list-row="b"]')!, "Delete"); await flushPromises();
  expect(order()).toEqual(["a"]);
});

it("reorders by dragging a row and adds by dragging a pool card", async () => {
  const x = await open(w => w.providers.push({ ...w.providers[0], id: "d" }));
  rect(q("[data-route-list]")!, 0, 100); rect(q('[data-list-row="a"]')!, 0); rect(q('[data-list-row="b"]')!, 50);
  pointer(q('[data-list-row="a"] [data-grip]')!, "pointerdown", 20);
  pointer(window, "pointermove", 95); await flushPromises();
  expect(q(".ta-drop-end")).not.toBeNull();
  pointer(window, "pointerup", 95); await flushPromises();
  expect(order()).toEqual(["b", "a"]);
  rect(q("[data-route-list]")!, 0, 100); rect(q('[data-list-row="b"]')!, 0); rect(q('[data-list-row="a"]')!, 50);
  expect(x.flow.edit.value!.intent.spec_mode).toBe("min");
  pointer(q('[data-pool="d/small"]')!, "pointerdown", 300);
  pointer(window, "pointermove", 10);
  pointer(window, "pointerup", 10); await flushPromises();
  expect(x.flow.edit.value!.intent.route).toEqual([{ provider: "d", model: "small" }, { provider: "b" }, { provider: "a" }]);
  expect(q('[data-pool="d/small"]')).toBeNull();
  expect(q('[data-pool="c/small"]')).not.toBeNull();
});

it("恢复名单顺序 sets the draft pin to null", async () => {
  const x = await open(undefined, "b");
  expect(q("[data-target-now]")!.textContent).toContain("置顶 b");
  q("[data-restore-order]")!.click(); await flushPromises();
  expect(x.flow.edit.value!.intent.pin).toBeNull();
  expect(x.flow.changes.value!.items).toContain("恢复名单顺序（取消置顶 b）");
});

it("临时改用 pins a provider that serves the model", async () => {
  const x = await open();
  q("[data-temp-switch]")!.click(); await flushPromises();
  expect([...document.querySelectorAll("[data-pin-choice]")].map(e => e.getAttribute("data-pin-choice"))).toEqual(["a", "b"]);
  q('[data-pin-choice="b"]')!.click(); await flushPromises();
  expect(x.flow.edit.value!.intent.pin).toBe("b");
  expect(q("[data-target-now]")!.textContent).toContain("待生效");
  expect(q('[data-dialog-tab="target"] [data-badge="pin"]')).not.toBeNull();
});

it("picks the attempts and blocks an unsupported card", async () => {
  const x = await open();
  q('[data-attempts="4"]')!.click(); await flushPromises();
  expect(x.flow.edit.value!.intent.attempts).toBe(4);
  q('[data-attempts="2"]')!.click(); await flushPromises();
  expect(x.flow.edit.value!.intent.attempts).toBeUndefined();
  x.flow.edit.value!.intent.route = [{ provider: "a" }, { provider: "c" }]; await flushPromises();
  expect(q('[data-list-row="c"] [data-bad-text]')!.textContent).toBe("不支持 大模型，移出或换掉后才能生效");
  expect(q("[data-dialog-apply]")!.hasAttribute("disabled")).toBe(true);
});

it.each([
  ["v4", v4Capabilities],
  ["v5", v5Capabilities],
])("does not offer unlimited attempts on %s", async (_name, capabilities) => {
  await open(undefined, undefined, () => new Response(JSON.stringify(capabilities)));
  expect(q('[data-attempts="-1"]')).toBeNull();
  expect(document.body.textContent).not.toContain("无限制");
});

it("offers and sends unlimited attempts only after exact v6 is verified", async () => {
  const x = await open(undefined, undefined, () => new Response(JSON.stringify(v6Capabilities)));
  const chip = q('[data-attempts="-1"]')!;
  expect(chip.textContent).toBe("无限制");
  expect(chip.getAttribute("aria-pressed")).toBe("false");
  chip.click(); await flushPromises();
  expect(x.flow.edit.value!.intent.attempts).toBe(-1);
  expect(q('[data-attempts="-1"]')!.getAttribute("aria-pressed")).toBe("true");
  expect(document.body.textContent).toContain("最多尝试 2 次 → 无限制");
  expect(document.body.textContent).not.toContain("-1 次");
  await x.flow.apply(); await flushPromises();
  const put = x.calls.filter(call => call.method === "PUT").at(-1)!;
  expect(JSON.parse(put.body!).links[0].attempts).toBe(-1);
});
