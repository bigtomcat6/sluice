// @vitest-environment jsdom
import { expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import Models from "../src/pages/Models.vue";
import ConnectionEvidence from "../src/components/ConnectionEvidence.vue";
import { decodeConfig } from "../src/control/config-client";
import { fromLocalInput, localClock, localDateTime, toLocalInput } from "../src/control/display";
import { configFixture } from "./config-fixture";

const pad = (n: number) => String(n).padStart(2, "0");

it("renders instants in the host time zone and keeps unparseable values visible", () => {
  const instant = "2026-10-26T08:00:05Z", d = new Date(instant);
  expect(localClock(instant)).toBe(`${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`);
  expect(localDateTime(instant)).toBe(`${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${localClock(instant)}`);
  expect(localClock("坏值")).toBe("");
  expect(localDateTime("坏值")).toBe("坏值");
});

it("history time inputs edit local wall time while the query stays UTC", () => {
  const local = toLocalInput("2026-10-26T08:30:00Z");
  expect(local).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/);
  expect(fromLocalInput(local)).toBe("2026-10-26T08:30:00Z");
  expect(fromLocalInput("")).toBeUndefined();
  expect(toLocalInput(undefined)).toBe("");
});

it("model rows show the model logo, provider names, and keep import beside create", () => {
  const raw = configFixture() as ReturnType<typeof configFixture> & { providers: { name?: string }[] };
  raw.providers[0]!.name = "OpenRouter 主账号";
  const w = mount(Models, { props: { document: decodeConfig(raw), disabled: false } });
  const row = w.get('[data-model-row="small"]');
  expect(row.find(".brand-logo").exists()).toBe(true);
  expect(row.text()).toContain("OpenRouter 主账号 · b 等 3 个");
  const actions = w.get(".heading-actions").findAll("button").map(b => b.text());
  expect(actions).toEqual(["从服务商获取", "新建模型"]);
});

it("connection evidence reads as a key-value list", () => {
  const evidence = { config: "配置已接入", traffic: "尚未观察到带标记请求", drift: false, observed: false, request: null, unattributed: null } as unknown as InstanceType<typeof ConnectionEvidence>["$props"]["evidence"];
  const w = mount(ConnectionEvidence, { props: { evidence, error: "", startedAt: null } });
  expect(w.findAll("dt").map(n => n.text())).toEqual(["配置检查", "流量观察"]);
  expect(w.findAll("dd").map(n => n.text())).toEqual(["配置已接入", "尚未观察到带标记请求"]);
});
