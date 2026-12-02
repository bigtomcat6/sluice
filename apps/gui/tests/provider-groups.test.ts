import { readdirSync, readFileSync } from "node:fs";
import { expect, it } from "vitest";
import type { ConfigProvider } from "../src/control/config-client";
import { providerDisplayGroups, serviceBrand } from "../src/models/provider-groups";

const provider = (id: string, preset: string | null, base_url?: string, name?: string): ConfigProvider => ({
  id, ...(name === undefined ? {} : { name }), preset, protocol: "openai-chat", ...(base_url === undefined ? {} : { base_url }),
  cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "safe" }, models: [],
});

it("groups duplicate official accounts by preset and keeps the official service name and account order", () => {
  const groups = providerDisplayGroups([
    provider("openrouter-main", "openrouter", undefined, "OpenRouter 主账号"),
    provider("deepseek-main", "deepseek", undefined, "DeepSeek 主账号"),
    provider("openrouter-second", "openrouter", undefined, "OpenRouter 备用账号"),
  ]);
  expect(groups.map(group => [group.key, group.name, group.official, group.providers.map(p => p.id)]))
    .toEqual([
      ["preset:openrouter", "OpenRouter", true, ["openrouter-main", "openrouter-second"]],
      ["preset:deepseek", "DeepSeek", true, ["deepseek-main"]],
    ]);
  expect(groups[0]!.logo).toMatchObject({ preset: "openrouter", name: "OpenRouter" });
});

it("resolves a bundled brand mark for every built-in Core preset", () => {
  const source = readFileSync("../../internal/catalog/catalog.go", "utf8");
  const ids = [...source.matchAll(/^\s*ID:\s+"([^"]+)",\s*$/gm)].map(match => match[1]);
  expect(ids).toContain("zro");
  const files = new Set(readdirSync("src/assets/brands"));
  for (const id of ids) {
    const brand = serviceBrand(id, undefined);
    expect(brand, `${id} has no service brand`).not.toBeNull();
    expect(files.has(`${brand}.svg`) || files.has(`${brand}.png`), `${id} has no bundled ${brand} mark`).toBe(true);
  }
});

it("names the Rate Cloud, OpenScale and OpenKodo catalog presets officially", () => {
  const groups = providerDisplayGroups([
    provider("ratecloud-main", "ratecloud", undefined, "账号一"),
    provider("ratecloud-second", "ratecloud", undefined, "账号二"),
    provider("openscale-main", "openscale", undefined, "账号三"),
    provider("openkodo-main", "openkodo", undefined, "账号四"),
  ], [
    { id: "ratecloud", name: "Rate Cloud" },
    { id: "openscale", name: "OpenScale" },
    { id: "openkodo", name: "OpenKodo" },
  ]);
  expect(groups.map(group => [group.key, group.name, group.official, group.providers.map(p => p.id)]))
    .toEqual([
      ["preset:ratecloud", "Rate Cloud", true, ["ratecloud-main", "ratecloud-second"]],
      ["preset:openscale", "OpenScale", true, ["openscale-main"]],
      ["preset:openkodo", "OpenKodo", true, ["openkodo-main"]],
    ]);
  expect(groups.map(group => group.logo.preset)).toEqual(["ratecloud", "openscale", "openkodo"]);
});

it("keeps custom endpoints separate by full endpoint identity even on one hostname", () => {
  const groups = providerDisplayGroups([
    provider("custom-a", null, "https://api.openai.com/v1", "OpenAI 兼容账号"),
    provider("custom-b", null, "https://api.openai.com/v2"),
    provider("custom-c", null, "https://api.openai.com/v1/"),
    provider("custom-d", null, "http://localhost:1234/v1"),
    provider("custom-e", null, "http://localhost:1235/v1"),
  ]);
  expect(groups.map(group => [group.key, group.name, group.official, group.providers.map(p => p.id)]))
    .toEqual([
      ["endpoint:https://api.openai.com/v1", "api.openai.com", false, ["custom-a"]],
      ["endpoint:https://api.openai.com/v2", "api.openai.com", false, ["custom-b"]],
      ["endpoint:https://api.openai.com/v1/", "api.openai.com", false, ["custom-c"]],
      ["endpoint:http://localhost:1234/v1", "localhost", false, ["custom-d"]],
      ["endpoint:http://localhost:1235/v1", "localhost", false, ["custom-e"]],
    ]);
  // A custom OpenAI-compatible endpoint is not inferred as the OpenAI service.
  expect(groups[0]!.logo).toMatchObject({ id: "custom-a", name: "api.openai.com" });
  expect(groups[0]!.logo).not.toHaveProperty("preset");
  expect(groups[0]!.logo).not.toHaveProperty("baseUrl");
});

it("keeps multiple accounts on the same custom endpoint in one group without renaming the endpoint", () => {
  const groups = providerDisplayGroups([
    provider("local-a", null, "http://localhost:1234/v1", "本机主账号"),
    provider("local-b", null, "http://localhost:1234/v1", "本机备用账号"),
  ]);
  expect(groups).toHaveLength(1);
  expect(groups[0]).toMatchObject({ key: "endpoint:http://localhost:1234/v1", name: "localhost", official: false });
  expect(groups[0]!.providers.map(p => p.name)).toEqual(["本机主账号", "本机备用账号"]);
  expect(groups[0]!.logo).toEqual({ id: "local-a", name: "localhost" });
});

it("does not merge a custom endpoint with an official provider that uses the same host", () => {
  const groups = providerDisplayGroups([
    provider("official", "openrouter", undefined, "工作账号"),
    provider("custom", null, "https://openrouter.ai/custom/v1"),
  ]);
  expect(groups.map(group => [group.key, group.name, group.official, group.providers.map(p => p.id)]))
    .toEqual([
      ["preset:openrouter", "OpenRouter", true, ["official"]],
      ["endpoint:https://openrouter.ai/custom/v1", "openrouter.ai", false, ["custom"]],
    ]);
});

it("uses the configuration order and falls back to saved provider IDs when an endpoint or preset is uncertain", () => {
  const groups = providerDisplayGroups([
    provider("first", null),
    provider("second", "unknown-preset", "https://example.invalid/v1", "无法确认的账号"),
    provider("third", null, "not a URL", "自定义地址"),
  ]);
  expect(groups.map(group => [group.key, group.name, group.official, group.providers.map(p => p.id)]))
    .toEqual([
      ["provider:first", "自定义服务商", false, ["first"]],
      ["provider:second", "自定义服务商", false, ["second"]],
      ["provider:third", "自定义服务商", false, ["third"]],
    ]);
});

it("accepts the saved preset catalog as the authoritative official identity", () => {
  const groups = providerDisplayGroups([
    provider("team-a", "team-relay", undefined, "团队账号 A"),
    provider("team-b", "team-relay", undefined, "团队账号 B"),
  ], [{ id: "team-relay", name: "团队中转" }]);
  expect(groups).toHaveLength(1);
  expect(groups[0]).toMatchObject({ key: "preset:team-relay", name: "团队中转", official: true });
  expect(groups[0]!.providers.map(p => p.id)).toEqual(["team-a", "team-b"]);
});
