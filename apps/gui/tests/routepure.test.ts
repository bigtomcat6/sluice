import { expect, it } from "vitest";
import * as routes from "../src/routepure";
import { decodeConfig } from "../src/control/config-client";
import { configFixture } from "./config-fixture";
function doc() { const raw: any = configFixture(); raw.models.forEach((m: any) => Object.assign(m, { thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false })); raw.models[0].thinking = "high"; raw.links[0].thinking = { big: "follow", small: "max" }; return decodeConfig(raw); }
it("projects only intents onto the latest configuration, removes local thinking with a model and keeps other edits", () => {
  const base = doc(); base.models[0].name = "Changed elsewhere";
  const p = routes.project(base, "build", { model: "small", route: [{ provider: "c" }], attempts: 3, removeModels: ["big"], local: { small: "inherit" }, global: { small: "low" } }, null);
  expect(p.document.links[0]).toMatchObject({ models: ["small"], model: "small", route: [{ provider: "c" }], attempts: 3, thinking: {} });
  expect(p.document.models[0].name).toBe("Changed elsewhere"); expect(p.document.models[1].thinking).toBe("low");
  expect(base.links[0].models).toEqual(["big", "small"]);
});
it("effective thinking distinguishes explicit follow, global and inherited defaults", () => {
  const d = doc(); expect(routes.effThink(d, d.links[0], "big")).toEqual({ level: "follow", source: "本次" });
  delete d.links[0].thinking; expect(routes.effThink(d, d.links[0], "big")).toEqual({ level: "high", source: "全局" });
  expect(routes.effThink(d, d.links[0], "small")).toEqual({ level: "follow", source: "OpenCode" });
});
it("review lists membership, scopes, inherited and unaffected routes, blocks uncovered targets and warns on declaration shrink", () => {
  const d = doc(); d.links[0].models = ["big"]; d.links[0].thinking = { big: "follow" };
  d.links.push({ id: "inherited", models: ["big"], model: "big", route: [{ provider: "a" }], attempts: 2 }, { id: "own", models: ["big"], model: "big", route: [{ provider: "a" }], attempts: 2, thinking: { big: "off" } });
  const r = routes.review(d, "build", { model: "small", route: [{ provider: "c" }], global: { big: "low" }, local: { big: "inherit" } }, null);
  expect(r.items.join(" ")).toMatch(/加入模型列表.*思考程度（本次）.*思考程度（全局）/);
  expect(r.items.join(" ")).toContain("也会影响 inherited"); expect(r.items.join(" ")).toContain("own 有单独设置，不受影响");
  expect(r.warnings.join(" ")).toContain("上下文 195K → 49K"); expect(r.warnings.join(" ")).toContain("重新复制接入片段并重启 OpenCode");
  expect(routes.review(d, "build", { route: [] }, null).block).toBe("");
});
it("review reports a route first-token timeout change and blocks invalid custom seconds", () => {
  const d = doc();
  const off = routes.review(d, "build", { first_token_timeout: { mode: "off" } }, null);
  expect(off.block).toBe("");
  expect(off.items.join("")).toContain("首字超时");
  const custom = routes.review(d, "build", { first_token_timeout: { mode: "custom", seconds: 45 } }, null);
  expect(custom.block).toBe("");
  expect(custom.items.join("")).toContain("45 秒");
  const invalid = routes.review(d, "build", { first_token_timeout: { mode: "custom", seconds: Number.NaN as unknown as number } }, null);
  expect(invalid.block).toContain("5–600");
});
it("candidate ordering filters stale history, de-duplicates and caps only default lists, searches all saved models", () => {
  const d = doc(); for (let i = 0; i < 8; i++) d.models.push({ ...d.models[0], id: `m${i}`, name: `Model ${i}` });
  const recent = { models: ["missing", "m3", "small", "m3", "m1", "m5", "m7"], targets: { small: ["missing", "c", "b"] } };
  expect(routes.candidates(d, d.links[0], "model", "big", "a", "", recent).ids).toEqual(["m3", "small", "m1", "m5", "m7"]);
  expect(routes.candidates(d, d.links[0], "model", "big", "a", "MODEL", recent).ids).toHaveLength(8);
  expect(routes.candidates(d, d.links[0], "target", "small", "a", "", recent).ids).toEqual(["c", "b"]);
  expect(routes.candidates(d, d.links[0], "target", "big", "a", "b", recent).ids).toEqual([]);
});
it("model badges retain changed/shrink facts and selected/live priority with binary units", () => {
  const d = doc(); d.links[0].models = ["big"];
  expect(routes.modelBadges(d, d.links[0], "small", "small").map(b => [b.text, b.bad])).toEqual([["✓", false], ["49K", true], ["↑5K", true], ["+", false]]);
  expect(routes.modelBadges(d, d.links[0], "big", "small")[0].text).toBe("●");
  expect(routes.fmtK(1048576)).toBe("1M"); expect(routes.fmtK(262144)).toBe("256K");
});
it("badge fitting keeps a priority prefix, never a partial badge, including a strip narrower than one badge", () => {
  expect(routes.fitBadges(10, [18, 29, 24])).toEqual([false, false, false]);
  expect(routes.fitBadges(50, [18, 29, 24])).toEqual([true, false, false]);
  expect(routes.fitBadges(51, [18, 29, 24])).toEqual([true, true, false]);
});
it("ordinary IDs named constructor have no inherited thinking, credential, or MRU state", () => {
  const doc = decodeConfig(configFixture()); doc.models.push({ ...doc.models[0], id: 'constructor' });
  doc.providers.push({ ...doc.providers[0], id: 'constructor', models: [{ model: 'constructor' }] });
  const route = doc.links[0]; route.models.push('constructor');
  const state = { stash: {}, recent: {}, deleted: [] };
  expect(() => routes.remember(state, route.id, 'constructor', 'constructor')).not.toThrow();
  expect(routes.candidates(doc, route, 'target', 'constructor', 'constructor', '').ids).toEqual([]);
  expect(routes.review(doc, route.id, { model: 'constructor', route: [{ provider: 'constructor' }], local: { constructor: 'high' as const } }, null).items.join('')).not.toContain('undefined');
  expect(routes.review(doc, route.id, { model: 'constructor', route: [{ provider: 'constructor' }], pin: 'constructor' }, null).warnings.join('')).not.toContain('凭据');
});
it("loading a stash reports pruned references without keeping its old configuration or private fields", () => {
  const d = doc(), discarded: string[] = [];
  const storage = { getItem: () => JSON.stringify({ stash: { 'build:switch': { at: 1, intent: { model: 'missing', local: { big: 'low' } } } } }), setItem() {} };
  const loaded = routes.readLocal(storage, '/fake/c7', d, key => discarded.push(key));
  expect(discarded).toEqual(['build:switch']); expect(loaded.stash['build:switch'].intent).toEqual({ local: { big: 'low' } });
});
it.each([["deepseek-v4", "DeepSeek V4", "deepseek", "V4"], ["glm-4", "GLM 4", "zhipu", "4"], ["kimi-k", "Kimi K", "kimi", "K"], ["qwen3", "Qwen3", "qwen", "3"], ["minimax-m", "MiniMax M", "minimax", "M"], ["mistral-large-latest", "Mistral Large Latest", "mistral", "Large Latest"], ["mistral-vibe-cli-latest", "CLI Latest", "mistral", "CLI Latest"], ["devstral-2", "Devstral 2", "mistral", "Devstral 2"], ["codestral-2508", "Codestral 2508", "mistral", "Codestral 2508"], ["magistral-small", "Magistral Small", "mistral", "Magistral Small"], ["gpt-oss", "GPT OSS", "openai", "OSS"], ["other", "Other", null, "Other"], ["gpt", "GPT ", null, "GPT "]])("brand %s", (id, name, brand, short) => { expect(routes.brandName({ id, name })).toEqual({ brand, short }); });
it("brand without name keeps the id and correct logo", () => { expect(routes.brandName({ id: "glm-4" })).toEqual({ brand: "zhipu", short: "glm-4" }); expect(routes.brandName({ id: "mistral-vibe-cli-latest" })).toEqual({ brand: "mistral", short: "mistral-vibe-cli-latest" }); });
it.each([["2026-10-19T00:59:59Z", false], ["2026-10-19T01:00:00Z", true], ["2026-10-19T04:00:00Z", false], ["2026-10-19T06:00:00Z", true], ["2026-10-19T10:00:00Z", false], ["2026-10-24T02:00:00Z", false]])("peak boundary %s", (date, peak) => { expect(routes.peakNow(Date.parse(date)).peak).toBe(peak); expect(routes.peakNow(Date.parse(date)).next).toBeGreaterThan(Date.parse(date)); });
it("local schedule uses current week and real timezone offsets across midnight, weekday and DST", () => {
  const now = Date.parse("2026-10-21T12:00:00Z");
  expect(routes.peakScheduleLocal(now, "Asia/Shanghai")).toContain("周一至周五 09:00–12:00、14:00–18:00");
  expect(routes.peakScheduleLocal(now, "America/Los_Angeles")).toBe("周日至周四 18:00–21:00、23:00–次日 03:00");
  expect(routes.peakScheduleLocal(Date.parse("2026-11-04T12:00:00Z"), "America/Los_Angeles")).toContain("22:00–次日 02:00");
  expect(routes.timezoneLabel(now, "Asia/Kathmandu")).toContain("UTC+5:45");
});
it("verified prices use only exact official upstream IDs or documented aliases, never guessed catalog IDs", () => {
  expect(routes.verifiedPrice("deepseek-flash")).toEqual({ low: [1, 4, 0.02], high: [2, 8, 0.04] });
  expect(routes.verifiedPrice("deepseek-v4-pro")).toEqual({ low: [4.5, 13.5, 0.15], high: [9, 27, 0.3] });
  expect(routes.verifiedPrice("deepseek-v4-flash-vision-exp")).toEqual(routes.verifiedPrice("deepseek-flash"));
  expect(routes.verifiedPrice("deepseek-v4.1-flash")).toBeNull(); expect(routes.verifiedPrice("deepseek-v4.1-pro")).toBeNull();
});
it("positions panels with side flip, viewport clamping, bounded dimensions and no forced peek on narrow screens", () => {
  const card = { left: 100, top: 0, width: 200, height: 40 };
  expect(routes.placePanel(card, { width: 100, height: 20 }, { width: 1000, height: 600 }, "right")).toMatchObject({ side: "right", left: 314, top: 12, width: 232, height: 96 });
  expect(routes.placePanel({ ...card, left: 700 }, { width: 500, height: 300 }, { width: 1000, height: 600 }, "right")).toMatchObject({ side: "left", width: 320 });
  expect(routes.placePanel(card, { width: 260, height: 200 }, { width: 375, height: 600 }, "right")).toMatchObject({ side: "below", left: 100 });
  expect(routes.placePanel(card, { width: 260, height: 200 }, { width: 375, height: 600 }, "right", true)).toBeNull();
});
it("storage persists only bounded intents/MRU/deleted names, prunes stale references and tolerates throwing storage", () => {
  const d = doc(), memory = new Map<string, string>(), storage = { getItem: (k: string) => memory.get(k) ?? null, setItem: (k: string, v: string) => { memory.set(k, v); } };
  const state: any = { stash: { "build:switch": { at: 1, intent: { model: "small", route: [{ provider: "c" }], pin: "c", local: { big: "follow" }, PRIVATE: "bad" }, auth: "PRIVATE" }, "gone:route": { at: 1, intent: {} } }, recent: { build: { models: ["small", "gone", "big"], targets: { small: ["c", "missing"] }, key_hint: "PRIVATE" } }, deleted: ["old", "BAD"], auth: "PRIVATE" };
  routes.writeLocal(storage, "/fake/A", state, d); const restored = routes.readLocal(storage, "/fake/A", d);
  expect(restored.stash["build:switch"].intent).toEqual({ model: "small", route: [{ provider: "c" }], pin: "c", local: { big: "follow" } });
  expect(restored.stash["gone:route"]).toBeUndefined(); expect(restored.recent.build.models).toEqual(["small", "big"]);
  expect(routes.readLocal(storage, "/fake/B", d).stash).toEqual({}); expect([...memory.values()].join()).not.toMatch(/PRIVATE|auth|key_hint/);
  const bad = { getItem() { throw Error("denied"); }, setItem() { throw Error("denied"); } };
  expect(() => routes.writeLocal(bad, "x", state, d)).not.toThrow(); expect(routes.readLocal(bad, "x", d).stash).toEqual({});
  memory.set(routes.storageKey("/fake/A"), " ".repeat(131073)); expect(routes.readLocal(storage, "/fake/A", d).stash).toEqual({});
});

it("candidate lists omit the draft selection from search and history, fill the limit, and explain no alternatives", () => {
  const d = doc();
  expect(routes.candidates(d, d.links[0], 'model', 'big', 'a', 'big').ids).toEqual([]);
  expect(routes.candidates(d, d.links[0], 'model', 'small', 'a', '').ids).toEqual(['big']);
  expect(routes.candidates(d, d.links[0], 'target', 'small', 'b', 'b').ids).toEqual([]);
  expect(routes.candidates(d, d.links[0], 'target', 'small', 'b', '', { models: [], targets: { small: ['b', 'c', 'a'] } }).ids).toEqual(['c', 'a']);
  expect(routes.candidates(d, d.links[0], 'target', 'big', 'a', '')).toMatchObject({ ids: [], foot: '', empty: '暂无其他目标提供 大模型。' });
  d.models = [d.models[0]];
  expect(routes.candidates(d, d.links[0], 'model', 'big', 'a', '').empty).toContain('暂无其他模型');
  expect(routes.candidates(d, undefined, 'model', '', null, '').ids).toEqual(['big']);
});

function policyDoc() {
  const raw: any = configFixture();
  raw.models.forEach((m: any) => Object.assign(m, { thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false }));
  raw.providers.push({ protocol: "openai-chat", id: "same", preset: null, base_url: "https://example.invalid/v1", cache_ttl_seconds: 0, auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" }, models: [{ model: "big" }] });
  raw.schedules = [{ id: "peak", name: "高峰", timezone: "UTC", when: { time: { start: "09:00", end: "12:00" } } }];
  raw.groups = [{ id: "auto", name: "自动", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "a" } }], else: { provider: "same" } }];
  raw.links[0].route = [{ group: "auto" }];
  return decodeConfig(raw);
}
it("reviews list, attempts and pin changes as separate readable items", () => {
  const d = policyDoc();
  const r = routes.review(d, "build", { route: [{ group: "auto" }, { provider: "same" }], attempts: 3, pin: "same" }, null);
  expect(r.items).toEqual(["名单：自动 → same（原来 自动）", "最多尝试 2 → 3 次", "置顶 same"]);
  expect(r.block).toBe("");
  expect(routes.review(d, "build", { pin: null }, "a").items).toEqual(["恢复名单顺序（取消置顶 a）"]);
  expect(routes.review(d, "build", {}, "a").items).toEqual([]);
});
it("blocks a model that a branch of the list cannot serve and names the providers", () => {
  const d = policyDoc();
  const r = routes.review(d, "build", { model: "small" }, null);
  expect(r.incompatible).toEqual(["same"]);
  expect(r.block).toBe("same 不支持 small；换个模型，或先把它们移出名单");
  expect(routes.review(d, "build", { model: "small", route: [{ provider: "a" }, { provider: "b" }] }, null).block).toBe("");
  expect(routes.review(d, "build", { model: "small", route: [{ provider: "a" }], pin: "same" }, null).block).toBe("same 不支持 small，不能置顶");
});
it("drops a pre-v5 stash whole and reports it once", () => {
  const d = policyDoc(), memory = new Map<string, string>(), storage = { getItem: (k: string) => memory.get(k) ?? null, setItem: (k: string, v: string) => { memory.set(k, v); } };
  memory.set(routes.storageKey("/fake/old"), JSON.stringify({ stash: { "build:switch": { at: 1, intent: { model: "small", provider: "c" } }, "build:route": { at: 1, intent: { targetGroup: "auto" } }, new: { at: 1, intent: { name: "x", model: "big", local: { big: "low" } } } } }));
  const legacy: string[] = [];
  const loaded = routes.readLocal(storage, "/fake/old", d, undefined, key => legacy.push(key));
  expect(legacy).toEqual(["build:switch", "build:route"]);
  expect(Object.keys(loaded.stash)).toEqual(["new"]);
  const again: string[] = [];
  routes.readLocal(storage, "/fake/old", d, undefined, key => again.push(key));
  expect(again).toEqual([]);
});
