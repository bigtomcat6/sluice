// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import ActualOrder from "../../src/components/routing/ActualOrder.vue";
import { markOrder } from "../../src/routing/order";
import { configFixture } from "../config-fixture";

const wrappers: { unmount(): void }[] = [];
afterEach(() => wrappers.splice(0).forEach(w => w.unmount()));
const doc = () => { const d: any = configFixture(); d.providers.push({ ...d.providers[0], id: "d" }); return d; };
const link = (route: any[], attempts = 2) => ({ id: "build", models: ["small"], model: "small", route, attempts });
const item = (provider: string, index: number) => ({ provider, source: [{ kind: "route", index }] });
const preview = (patch: any = {}) => ({ route: { order: [item("a", 0), item("b", 1), item("c", 2), item("d", 3)], cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [], ...patch } });
function order(props: any, answer: (req: any) => Promise<unknown> = async () => preview()) {
  const calls: any[] = [];
  const w = mount(ActualOrder, { props: { flow: { preview: (req: any) => { calls.push(req); return answer(req) as any; } }, doc: doc(), routeId: "build", link: link([{ provider: "a" }, { provider: "b" }, { provider: "c" }, { provider: "d" }]), pin: null, debounce: 0, clock: () => new Date(2026, 10, 5, 10, 0), ...props } });
  wrappers.push(w);
  return { w, calls };
}
const settle = async () => { await new Promise(r => setTimeout(r, 0)); await flushPromises(); };
const rows = (w: any) => w.findAll("li").map((li: any) => li.attributes("data-cut") !== undefined ? "|" : `${li.attributes("data-order-item")}:${li.attributes("data-kind")}`);

it("puts the cut after the attempts that count, skipping cooling providers", async () => {
  const { w, calls } = order({}, async () => preview({ cooling_now: [{ provider: "a", retry_at: "2026-11-05T02:00:30Z" }] }));
  await settle();
  expect(calls[0]).toMatchObject({ subject: { route: "build" }, draft: { links: [{ id: "build", attempts: 2 }] } });
  expect(calls[0].at).toMatch(/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/);
  expect(rows(w)).toEqual(["a:skip", "b:try", "c:try", "|", "d:beyond"]);
  expect(w.find('[data-order-item="a"]').text()).toContain("冷却中 · 跳过");
  expect(w.find("[data-cut]").text()).toBe("只试到这里");
});

it("does not apply provider-level cooling to strict instance rows", () => {
  const strict = preview({
    spec_mode: "min",
    order: [
      { provider: "a", model: "big", source: [{ kind: "route", index: 0 }] },
      { provider: "a", model: "small", source: [{ kind: "route", index: 1 }] },
    ],
    cooling_now: [{ provider: "a", retry_at: "2026-11-05T02:00:30Z" }],
  });
  const marks = markOrder(strict.route as any, null, "now");
  expect(marks.map(mark => [mark.provider, mark.model, mark.kind])).toEqual([
    ["a", "big", "try"],
    ["a", "small", "try"],
  ]);
  // Legacy keeps main's provider-level cooling display.
  const legacy = markOrder(preview({ cooling_now: [{ provider: "a", retry_at: null }] }).route as any, null, "now");
  expect(legacy[0]!.kind).toBe("skip");
});

it("never cuts an unlimited order and shows every candidate as tried", async () => {
  const marks = markOrder(preview({ cut: -1 }).route as any, null, "now");
  expect(marks.map(mark => mark.kind)).toEqual(["try", "try", "try", "try"]);
  expect(marks.some(mark => mark.cutBefore)).toBe(false);
  const { w } = order({ link: link([{ provider: "a" }, { provider: "b" }, { provider: "c" }, { provider: "d" }], -1) }, async () => preview({ cut: -1 }));
  await settle();
  expect(rows(w)).toEqual(["a:try", "b:try", "c:try", "d:try"]);
  expect(w.find("[data-cut]").exists()).toBe(false);
});

it("drops a late answer to an older draft", async () => {
  let release!: (v: unknown) => void;
  const { w } = order({}, req => req.draft.links[0].attempts === 2 ? new Promise(r => { release = r; }) : Promise.resolve(preview({ cut: 3 })));
  await settle();
  await w.setProps({ link: link([{ provider: "a" }, { provider: "b" }, { provider: "c" }, { provider: "d" }], 3) }); await settle();
  expect(rows(w)).toEqual(["a:try", "b:try", "c:try", "|", "d:beyond"]);
  release(preview({ cut: 1 })); await settle();
  expect(rows(w)).toEqual(["a:try", "b:try", "c:try", "|", "d:beyond"]);
});

it("says a fixed order is fixed, and that a pin stays", async () => {
  const { w } = order({});
  await settle();
  expect(w.find("[data-order-foot]").text()).toBe("名单里没有随时间变化的规则组，顺序固定。");
  expect(w.find("[data-view]").exists()).toBe(false);
  await w.setProps({ pin: "b" }); await settle();
  expect(w.find("[data-order-foot]").text()).toBe("名单里没有随时间变化的规则组，置顶会一直保持。");
  expect(rows(w)[0]).toBe("b:try");
  expect(w.find('[data-order-item="b"]').text()).toContain("手动置顶");
});

it("explains a pin outside the list and the next-change view cancels it", async () => {
  const { w, calls } = order({ pin: "d", link: link([{ provider: "a" }, { provider: "b" }]) }, async () => preview({ order: [{ provider: "d", source: [] }, item("a", 0), item("b", 1)], next_change: { state: "known", at: new Date(2026, 10, 5, 12, 0).toISOString() }, next_order: [item("b", 0), item("a", 1)] }));
  await settle();
  expect(calls[0].subject).toEqual({ route: "build", pin: "d" });
  expect(rows(w)).toEqual(["d:try", "a:try", "|", "b:beyond"]);
  expect(w.findAll('[data-order-item="d"]')).toHaveLength(1);
  expect(w.find("[data-pin-outside]").text()).toBe("置顶期间它排在最前，后面接名单。");
  expect(w.find("[data-order-foot]").text()).toBe("下次变化：12:00 起变为 b → a；置顶同时取消");
  await w.find('[data-view="next"]').trigger("click");
  expect(w.find("[data-when]").text()).toBe("12:00 起，置顶同时取消");
  expect(rows(w)).toEqual(["b:try", "a:try"]);
  expect(w.find("[data-pin-outside]").exists()).toBe(false);
});

it("prepends a pin once even when the preview already put it first", () => {
  const order = markOrder(preview({ order: [{ provider: "d", source: [] }, item("a", 0), item("b", 1)] }).route as any, "d", "now");
  expect(order.map(mark => mark.provider)).toEqual(["d", "a", "b"]);
  expect(order.map(mark => mark.pinned)).toEqual([true, false, false]);
});

it("keeps editing possible when the preview fails", async () => {
  const { w } = order({}, async () => { throw new Error("404"); });
  await settle();
  expect(w.find("[data-order-error]").text()).toContain("实际顺序暂时算不出来");
});
