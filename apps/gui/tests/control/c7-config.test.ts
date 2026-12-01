import { expect, it } from "vitest";
import { buildConfigPut, decodeConfig, putConfig, removeUncoveredModels } from "../../src/control/config-client";
import { configFixture } from "../config-fixture";

function wire() {
  const raw: any = configFixture();
  raw.models.forEach((m: any) => Object.assign(m, { thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false }));
  raw.models[0].thinking = "high"; raw.links[0].thinking = { big: "follow", small: "max" };
  return raw;
}
it("C7 decodes canonical metadata and preserves explicit local follow, sending no read-only/body/precision values", () => {
  const doc = decodeConfig(wire()), put = buildConfigPut(doc, doc);
  expect(doc.models[0]).toMatchObject({ thinking: "high", thinking_known: false, thinking_levels: ["follow", "off", "low", "high", "max"] });
  expect((doc.links[0] as any).body_keys).toEqual(["reasoning_effort", "nested"]);
  expect(put.models[0]).toEqual({ id: "big", name: "大模型", context_limit: 200000, output_limit: 20000, thinking: "high" });
  expect(put.links[0]).toMatchObject({ thinking: { big: "follow", small: "max" } });
  expect(JSON.stringify(put)).not.toMatch(/thinking_levels|thinking_known|body|openrouter_quantizations|key_hint|has_key/);
  const next = structuredClone(doc); next.providers = next.providers.slice(1);
  expect((removeUncoveredModels(next, [{ link: "build", models: ["big"] }]).links[0] as any).thinking).toEqual({ small: "max" });
});
it.each([
  (x: any) => x.models[0].thinking_levels = null,
  (x: any) => x.models[0].thinking_levels = ["follow", "off", "off"],
  (x: any) => delete x.models[0].thinking_known,
  (x: any) => x.models[0].thinking_known = "false",
  (x: any) => x.models[0].thinking = "follow",
  (x: any) => x.models[0].thinking = null,
  (x: any) => x.links[0].thinking = null,
  (x: any) => x.links[0].thinking = { missing: "high" },
  (x: any) => x.links[0].thinking = { big: "unknown-level" },
  (x: any) => x.providers[0].models[0].thinking_levels = ["high"],
])("rejects malformed C7 metadata/thinking without leaking the response", change => {
  const raw = wire(); change(raw); expect(() => decodeConfig(raw)).toThrow("配置数据无效");
});
it("loads an unsupported legacy level for repair but rejects saving it", () => {
  const raw = wire();
  raw.links[0].thinking = { big: "medium" };
  raw.providers[0].models[0].thinking_levels = ["follow", "high"];
  const doc = decodeConfig(raw);
  expect(doc.links[0].thinking).toEqual({ big: "medium" });
  expect(() => buildConfigPut(doc, doc)).toThrow("配置数据无效");
  doc.links[0].thinking = { big: "high" };
  expect(JSON.stringify(buildConfigPut(doc, doc))).not.toContain("thinking_levels");
});
it("accepts published-primary receipts, exact int64 generations and paired null persistence failure", async () => {
  // Real client and response reader, no network.
  const raw: any = configFixture();
  const options = { baseUrl: "http://127.0.0.1:1", token: "fake", signal: new AbortController().signal,
    fetch: async () => new Response('{"revision":"' + "b".repeat(64) + '","warnings":[],"selections":{"build":{"provider":"a","generation":9223372036854775807,"changed":false}}}') };
  const put: any = { base_revision: raw.revision, models: [], providers: [], links: [], schedules: [], groups: [] };
  expect(await putConfig(options, put)).toMatchObject({ selections: { build: { provider: "a", generation: "9223372036854775807", changed: false } } });
  options.fetch = async () => new Response(JSON.stringify({ revision: "b".repeat(64), warnings: ["selection_not_persisted"], selections: { build: { provider: null, generation: null, changed: true } } }));
  expect(await putConfig(options, put)).toMatchObject({ selections: { build: { provider: null, generation: null } } });
  for (const selections of [{ build: { provider: "Bad Id", generation: 1, changed: true } }, { build: { provider: "a", generation: 0, changed: true } }, { Bad: { provider: "a", generation: 1, changed: true } }, { build: { provider: "a", generation: 1, changed: "yes" } }]) {
    options.fetch = async () => new Response(JSON.stringify({ revision: "b".repeat(64), warnings: [], selections }));
    await expect(putConfig(options, put)).rejects.toThrow("配置数据无效");
  }
});

it("C7 whole save preserves an empty date exception array in a schedule", () => {
  const raw: any = wire();
  raw.schedules = [{ id: "holiday", name: "日期例外", timezone: "Asia/Shanghai", when: { all: [{ weekday: [1, 2, 3, 4, 5] }, { date: { op: "not_in", values: [] } }] } }];
  const doc = decodeConfig(raw), put = buildConfigPut(doc, doc);
  expect(put.schedules).toEqual(raw.schedules);
  expect((put.schedules[0].when as any).all[1].date.values).toEqual([]);
  expect(put.providers.map(p => p.auth)).toEqual([{ type: "keep" }, { type: "keep" }, { type: "keep" }]);
});
