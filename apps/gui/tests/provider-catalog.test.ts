// @vitest-environment jsdom
import { expect, it } from "vitest";
import { decodeConfig } from "../src/control/config-client";
import { providerCatalog, PROVIDER_SECTIONS } from "../src/models/provider-catalog";
import { configFixture } from "./config-fixture";

function documentWith(mutate: (raw: any) => void = () => {}) {
  const raw: any = configFixture();
  mutate(raw);
  return decodeConfig(raw);
}

it("groups known presets into the approved subscription and metered sections", () => {
  const document = documentWith(raw => {
    raw.presets.push(
      { id: "opencode-go", name: "OpenCode Go", base_url: "https://opencode.ai/zen/go/v1", verified: true, models: [] },
      { id: "commandcode", name: "Command Code", base_url: "https://api.commandcode.ai/provider/v1", verified: true, models: [] },
      { id: "zro", name: "Zro", base_url: "https://zro.moonmath.ai/v1", verified: false, models: [] },
      { id: "amd-radeon-cloud", name: "AMD Radeon Cloud", base_url: "https://developer.amd.com.cn/radeon/api/v1", verified: true, models: [] },
      { id: "bigmodel", name: "智谱 BigModel", base_url: "https://open.bigmodel.cn/api/coding/paas/v4", verified: true, models: [] },
      { id: "deepseek", name: "DeepSeek", base_url: "https://api.deepseek.com", verified: true, models: [] },
      { id: "zai", name: "Z.ai", base_url: "https://api.z.ai/api/paas/v4", verified: false, models: [] },
      { id: "openkodo", name: "OpenKodo", base_url: "https://api.openkodo.dev/v1", verified: false, models: [] },
    );
  });
  const sections = providerCatalog(document);
  expect(sections.map(section => section.id)).toEqual(PROVIDER_SECTIONS.map(section => section.id));
  expect(sections[0]!.tiles.map(tile => tile.key)).toEqual([
    "opencode-go", "commandcode", "clinepass", "zro", "amd-radeon-cloud", "opendesign", "mistral", "bigmodel", "openkodo",
  ]);
  expect(sections[1]!.tiles.map(tile => tile.key)).toEqual(["deepseek", "zai", "openrouter"]);
  expect(sections[2]!.tiles.map(tile => tile.key)).toEqual([
    "protocol:openai-chat", "protocol:openai-responses", "protocol:anthropic-messages", "protocol:gemini", "protocol:ollama", "protocol:system-one",
    "protocol:openai-decisions", "protocol:gemini-decisions", "protocol:openrouter-decisions",
  ]);
  expect(sections[0]!.tiles.find(tile => tile.key === "clinepass")).toMatchObject({ preset: null, base_url: "https://api.cline.bot/api/v1", custom: false });
  expect(sections[0]!.tiles.find(tile => tile.key === "opendesign")!.base_url).toBe("https://amr-link.open-design.ai/v1");
});

it("puts a Core preset it has not classified into the metered section", () => {
  const document = documentWith(raw => {
    raw.presets.push({ id: "future-vendor", name: "Future Vendor", base_url: "https://future.invalid/v1", verified: false, models: [] });
  });
  const metered = providerCatalog(document).find(section => section.id === "metered")!;
  expect(metered.tiles.find(tile => tile.key === "future-vendor")).toMatchObject({ preset: "future-vendor", base_url: "https://future.invalid/v1" });
});

it("marks readable quota endpoints and counts the existing providers per display group", () => {
  const document = documentWith(raw => {
    raw.providers.push(
      { ...raw.providers[0], id: "a2", preset: "openrouter" },
      { ...raw.providers[1], id: "mistral-1", preset: null, base_url: "https://api.mistral.ai/v1", auth: { type: "api", has_key: true, key_hint: "1" } },
      { ...raw.providers[1], id: "mistral-2", preset: null, base_url: "https://api.mistral.ai/v1", auth: { type: "api", has_key: true, key_hint: "2" } },
    );
  });
  const sections = providerCatalog(document);
  const tile = (key: string) => sections.flatMap(section => section.tiles).find(item => item.key === key)!;
  expect(tile("openrouter")).toMatchObject({ quota: false, added: 2 });
  expect(tile("openrouter").summary).toBe("已添加 2");
  expect(tile("mistral")).toMatchObject({ quota: true, added: 2 });
  expect(tile("mistral").summary).toBe("可读额度 · 已添加 2");
  // A custom tile never claims a group count; its line names the protocol.
  expect(tile("protocol:ollama")).toMatchObject({ quota: false, added: 0, summary: "本机 11434" });
});

it("keeps the full detail in the tile title text", () => {
  const tile = providerCatalog(documentWith()).flatMap(section => section.tiles).find(item => item.key === "openrouter")!;
  expect(tile.detail).toContain("https://openrouter.ai/api/v1");
  expect(tile.detail).toContain("openai-chat");
});
