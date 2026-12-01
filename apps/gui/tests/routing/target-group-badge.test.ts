// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { flushPromises } from "@vue/test-utils";
import type { SourceStep } from "../../src/control/routing-decode";
import { q, routeHarness } from "./harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); });

function plan(x: ReturnType<typeof routeHarness>, source: SourceStep[], provider = "a", model?: string) {
  const snapshot = structuredClone(x.state.value.snapshot!);
  snapshot.selections[0].routing = {
    plan: [{ provider, ...(model === undefined ? {} : { model }), source }],
    attempts: 2,
    pin: null,
    primary: { provider, by: "plan" },
    unavailable: [],
    next_change: null,
    schedule_errors: [],
  };
  x.state.value = { ...x.state.value, snapshot };
}

it("puts the group icon on the actual target logo and omits it for a direct target", async () => {
  const grouped = routeHarness({ change: w => {
    w.groups = [{ id: "auto", name: "自动选择", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] }];
    w.links[0].route = [{ group: "auto" }];
  }});
  mounted.push(grouped); await flushPromises();
  plan(grouped, [{ kind: "route", index: 0 }, { kind: "group", id: "auto", index: 0 }, { kind: "member", index: 0 }]);
  await flushPromises();
  const groupedTarget = grouped.wrapper.get('[data-row="build"] [data-card="target"]');
  expect(groupedTarget.find(".logo-wrap .brand-logo").exists()).toBe(true);
  expect(groupedTarget.find('[data-group-corner="auto"]').exists()).toBe(true);
  expect(groupedTarget.attributes("aria-label")).toContain("来自组 自动选择");

  const direct = routeHarness();
  mounted.push(direct); await flushPromises();
  plan(direct, [{ kind: "route", index: 0 }]);
  await flushPromises();
  const directTarget = direct.wrapper.get('[data-row="build"] [data-card="target"]');
  expect(directTarget.find(".logo-wrap .brand-logo").exists()).toBe(true);
  expect(directTarget.find("[data-group-corner]").exists()).toBe(false);
});

async function openTarget() {
  q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
}

it("keeps the resolved nested group badge and target names on the dialog target and its group row", async () => {
  const x = routeHarness({ change: w => {
    w.groups = [
      { id: "outer", name: "主力池", kind: "failover", members: [{ group: "inner" }] },
      { id: "inner", name: "高峰备用", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] },
    ];
    w.links[0].route = [{ group: "outer" }];
  }});
  mounted.push(x); await flushPromises();
  plan(x, [{ kind: "route", index: 0 }, { kind: "group", id: "outer", index: 0 }, { kind: "group", id: "inner", index: 0 }, { kind: "member", index: 0 }], "a", "big");
  await flushPromises();
  await openTarget();

  const target = q('[data-dialog-tab="target"]')!;
  expect(target.querySelector(".logo-wrap .brand-logo")).not.toBeNull();
  expect(target.querySelector('[data-group-corner="inner"]')).not.toBeNull();
  expect(target.textContent).toContain("a · 大模型");
  expect(target.querySelector(".main")!.getAttribute("aria-label")).toContain("来自组 高峰备用");
  const groupRow = q('[data-list-row="outer"]')!;
  expect(groupRow.querySelector('[data-group-corner="inner"]')).not.toBeNull();
  expect(groupRow.textContent).toContain("a · 大模型");
  expect(groupRow.querySelector("[data-remove]")!.getAttribute("aria-label")).toContain("主力池");
  expect(groupRow.textContent).toContain("故障转移组");
});

it("does not badge a direct target in the dialog", async () => {
  const x = routeHarness(); mounted.push(x); await flushPromises();
  plan(x, [{ kind: "route", index: 0 }]);
  await flushPromises();
  await openTarget();

  const target = q('[data-dialog-tab="target"]')!;
  expect(target.querySelector("[data-group-corner]")).toBeNull();
  expect(target.querySelector(".group-icon")).toBeNull();
  expect(q('[data-list-row="a"] [data-group-corner]')).toBeNull();
});

it("falls back to the group card when the plan has no target for the group", async () => {
  const x = routeHarness({ change: w => {
    w.groups = [{ id: "auto", name: "自动选择", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] }];
    w.links[0].route = [{ group: "auto" }];
  }});
  mounted.push(x); await flushPromises();
  plan(x, [{ kind: "route", index: 0 }]);
  await flushPromises();
  await openTarget();

  const target = q('[data-dialog-tab="target"]')!;
  expect(target.querySelector("[data-group-corner]")).toBeNull();
  expect(target.querySelector(".logo-wrap")).toBeNull();
  expect(target.querySelector(".group-icon")).not.toBeNull();
  expect(target.textContent).toContain("自动选择");
  const groupRow = q('[data-list-row="auto"]')!;
  expect(groupRow.querySelector("[data-group-corner]")).toBeNull();
  expect(groupRow.querySelector(".ta-gicon")).not.toBeNull();
  expect(groupRow.textContent).toContain("自动选择");
});
