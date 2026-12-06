import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { buildConfigPut, configIssues, decodeConfig, PROTOCOL_META, PROTOCOLS } from "../src/control/config-client";
import { configFixture } from "./config-fixture";

const repositoryRoot = resolve(dirname(fileURLToPath(import.meta.url)), "../../..");

// The decision wires are shared contracts. Read the Core registry directly so a
// new protocol ID cannot land in one side without failing this check.
function coreProtocolIDs(): string[] {
  const source = readFileSync(resolve(repositoryRoot, "internal/protocol/protocol.go"), "utf8");
  const constants = new Map([...source.matchAll(/^\t([A-Za-z]+) ID = "([^"]+)"$/gm)].map(match => [match[1]!, match[2]!]));
  const registry = source.slice(source.indexOf("var registry = []Descriptor{"), source.indexOf("// All returns every supported protocol"));
  const names = [...registry.matchAll(/^\t\tID: ([A-Za-z]+), Name:/gm)].map(match => match[1]!);
  expect(names.length).toBeGreaterThan(0);
  return names.map(name => constants.get(name) ?? failUnknown(name));
}

function failUnknown(name: string): never {
  throw new Error(`Core registry references an unknown protocol constant: ${name}`);
}

function decisionProvider(protocol: "openai-decisions" | "gemini-decisions" | "openrouter-decisions", id: string) {
  return {
    protocol, id, name: PROTOCOL_META[protocol].label, preset: null, base_url: PROTOCOL_META[protocol].base,
    cache_ttl_seconds: 120, auth: { type: "api", has_key: true, key_hint: "9876" },
    limits: { concurrency: 2 },
    models: [{ model: "small", upstream: `${id}/wire-small`, limits: { rates: [{ unit: "requests", per: "minute", limit: 30 }] } }],
  };
}

function decisionDocument() {
  const raw: any = configFixture();
  raw.providers.push(
    decisionProvider("openai-decisions", "openai-decisions"),
    decisionProvider("gemini-decisions", "gemini-decisions"),
    decisionProvider("openrouter-decisions", "openrouter-decisions"),
  );
  raw.links[0].route = [
    { provider: "openai-decisions" },
    { provider: "gemini-decisions" },
    { provider: "openrouter-decisions" },
  ];
  return raw;
}

function savedProvider(put: ReturnType<typeof buildConfigPut>, id: string) {
  return put.providers.find(provider => provider.id === id)!;
}

describe("Core and GUI protocol IDs", () => {
  it("matches the Core registry exactly and in order", () => {
    expect(coreProtocolIDs()).toEqual([...PROTOCOLS]);
    expect(Object.keys(PROTOCOL_META)).toEqual([...PROTOCOLS]);
  });

  it("declares the three decision bases, wire paths and non-streaming family", () => {
    expect(PROTOCOL_META["openai-decisions"]).toEqual({
      label: "OpenAI Decisions", base: "https://api.openai.com/v1", path: "/decisions", family: "decision", streaming: false,
    });
    expect(PROTOCOL_META["gemini-decisions"]).toEqual({
      label: "Gemini Decisions", base: "https://generativelanguage.googleapis.com/v1beta", path: "/decisions", family: "decision", streaming: false,
    });
    expect(PROTOCOL_META["openrouter-decisions"]).toEqual({
      label: "OpenRouter Decisions", base: "https://openrouter.ai/api", path: "/alpha/decisions", family: "decision", streaming: false,
    });
  });
});

describe("decision protocol config roundtrips", () => {
  it("decodes and saves an empty document without inventing providers", () => {
    const raw: any = configFixture();
    raw.models = []; raw.providers = []; raw.links = []; raw.groups = []; raw.schedules = [];
    const document = decodeConfig(raw);
    expect(configIssues(document)).toEqual([]);
    const put = buildConfigPut(document, document);
    expect(put).toMatchObject({ router_version: 6, base_revision: "a".repeat(64), providers: [], models: [], links: [] });
  });

  it("keeps decision-only providers and every saved value through GET and PUT", () => {
    const raw: any = configFixture();
    raw.providers = [
      decisionProvider("openai-decisions", "openai-decisions"),
      decisionProvider("gemini-decisions", "gemini-decisions"),
      decisionProvider("openrouter-decisions", "openrouter-decisions"),
    ];
    raw.links[0].models = ["small"];
    raw.links[0].model = "small";
    raw.links[0].route = raw.providers.map((provider: { id: string }) => ({ provider: provider.id }));
    const document = decodeConfig(raw);
    expect(configIssues(document)).toEqual([]);

    const put = buildConfigPut(document, document);
    for (const protocol of ["openai-decisions", "gemini-decisions", "openrouter-decisions"] as const) {
      const saved = savedProvider(put, protocol);
      expect(saved).toMatchObject({
        protocol, name: PROTOCOL_META[protocol].label, preset: null, base_url: PROTOCOL_META[protocol].base,
        cache_ttl_seconds: 120, limits: { concurrency: 2 }, auth: { type: "keep" },
        models: [{ model: "small", upstream: `${protocol}/wire-small`, limits: { rates: [{ unit: "requests", per: "minute", limit: 30 }] } }],
      });
      expect(saved).not.toHaveProperty("system_one_upstream_format");
    }
    expect(put.providers.map(provider => provider.protocol)).toEqual([
      "openai-decisions", "gemini-decisions", "openrouter-decisions",
    ]);
  });

  it("keeps conversation, System One and decision providers together in a mixed document", () => {
    const raw: any = decisionDocument();
    raw.providers.push({
      protocol: "system-one", id: "sys", name: "System One", preset: null, base_url: "https://api.typesafe.ai/v1",
      cache_ttl_seconds: 0, auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }],
    });
    raw.links[0].models = ["big", "small"];
    raw.links[0].model = "small";
    raw.links[0].route = [
      { provider: "a" }, { provider: "sys" }, { provider: "openai-decisions" }, { provider: "gemini-decisions" }, { provider: "openrouter-decisions" },
    ];
    const document = decodeConfig(raw);
    expect(configIssues(document)).toEqual([]);
    const put = buildConfigPut(document, document);
    expect(put.providers.map(provider => provider.protocol)).toEqual([
      "openai-chat", "openai-chat", "openai-chat", "openai-decisions", "gemini-decisions", "openrouter-decisions", "system-one",
    ]);
    expect(savedProvider(put, "openai-decisions")).toMatchObject({ base_url: "https://api.openai.com/v1" });
    expect(savedProvider(put, "gemini-decisions")).toMatchObject({ base_url: "https://generativelanguage.googleapis.com/v1beta" });
    expect(savedProvider(put, "openrouter-decisions")).toMatchObject({ base_url: "https://openrouter.ai/api" });
    expect(put.links[0]!.route).toEqual([
      { provider: "a" }, { provider: "sys" }, { provider: "openai-decisions" }, { provider: "gemini-decisions" }, { provider: "openrouter-decisions" },
    ]);
    expect(put.providers).toHaveLength(document.providers.length);
  });
});