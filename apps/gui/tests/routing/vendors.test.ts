import { expect, it } from "vitest";
import { groupModelsByVendor, recentProviders } from "../../src/routing/vendors";

const model = (id: string, name?: string) => ({ id, name, context_limit: 1, output_limit: 1 });
const provider = (id: string, models: string[], name?: string) => ({ protocol: "openai-chat" as const, id, name, preset: null, cache_ttl_seconds: 0, auth: { type: "api" as const, has_key: true, key_hint: "" }, models: models.map(model => ({ model })) });
const NOW = Date.parse("2026-11-05T12:00:00Z");

it("groups by brandName prefix, puts the rest under 其他 and skips empty vendors", () => {
  const groups = groupModelsByVendor([model("glm-5", "GLM 5"), model("mystery"), model("deepseek-v4-pro", "DeepSeek V4 Pro"), model("deepseek-flash")]);
  expect(groups.map(g => [g.name, g.models.map(m => m.id)])).toEqual([["DeepSeek", ["deepseek-v4-pro", "deepseek-flash"]], ["智谱 GLM", ["glm-5"]], ["其他", ["mystery"]]]);
});

it("groups Mistral's own and Vibe model names under Mistral", () => {
  const groups = groupModelsByVendor([
    model("mistral-large-4", "Mistral Large 4"), model("mistral-vibe-cli-latest", "CLI Latest"),
    model("devstral-2", "Devstral 2"), model("codestral-2508", "Codestral 2508"), model("magistral-small", "Magistral Small"),
  ]);
  expect(groups.map(g => [g.name, g.models.map(m => m.id)]))
    .toEqual([["Mistral", ["mistral-large-4", "mistral-vibe-cli-latest", "devstral-2", "codestral-2508", "magistral-small"]]]);
});

it("sorts providers by last use, labels unused ones and caps the icons at three", () => {
  const providers = [provider("d", ["m"]), provider("a", ["m"]), provider("b", ["m"]), provider("c", ["m"]), provider("x", ["other"])];
  const recency = { oldest_record_at: "2026-10-01T00:00:00Z", truncated: false, items: [
    { model: "m", provider: "b", last_used_at: "2026-11-05T11:57:00Z" },
    { model: "m", provider: "c", last_used_at: "2026-11-03T12:00:00Z" },
    { model: "other", provider: "a", last_used_at: "2026-11-05T11:59:00Z" },
  ] };
  const r = recentProviders("m", providers, recency, NOW);
  expect(r.rows).toEqual([{ provider: "b", label: "3 分钟前用过" }, { provider: "c", label: "2 天前用过" }, { provider: "a", label: "没有使用记录" }, { provider: "d", label: "没有使用记录" }]);
  expect(r.shown).toEqual(["b", "c", "a"]);
  expect(r.more).toBe(true);
});

it("keeps unknown recency explicit and sorts by name", () => {
  const r = recentProviders("m", [provider("z", ["m"], "Zed"), provider("y", ["m"], "Alpha")], null, NOW);
  expect(r.rows).toEqual([{ provider: "y", label: "最近使用：未知" }, { provider: "z", label: "最近使用：未知" }]);
  expect(r.more).toBe(false);
});
