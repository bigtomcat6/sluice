import { describe, expect, it } from "vitest";
import { buildConfigPut, configIssues, decodeConfig, ConfigUpgradeRequiredError, PROTOCOLS, PROTOCOL_META, putConfig, type Protocol } from "../src/control/config-client";
import type { FetchLike } from "../src/control/api/client";
import { configFixture } from "./config-fixture";

describe("protocol config version gate", () => {
  it("requires router_version 6 even when there are no providers", () => {
    const missing = configFixture() as unknown as Record<string, unknown>;
    delete missing.router_version;
    expect(() => decodeConfig(missing)).toThrow(ConfigUpgradeRequiredError);

    const empty = configFixture();
    empty.providers = [];
    delete (empty as { router_version?: number }).router_version;
    expect(() => decodeConfig(empty)).toThrow(ConfigUpgradeRequiredError);

    const wrong = configFixture();
    (wrong as { router_version: number }).router_version = 5;
    expect(() => decodeConfig(wrong)).toThrow("配置数据无效");
  });

  it("treats a missing provider protocol as an old Core document, not as Chat", () => {
    const raw = configFixture();
    delete (raw.providers[1] as { protocol?: string }).protocol;
    expect(() => decodeConfig(raw)).toThrow(ConfigUpgradeRequiredError);
  });

  it.each(["", "openai-compatible", "anthropic", "OpenAI-Chat", "gemini ", "systemone", "system_one", "System-One", "system-one "])("rejects unknown protocol %j without falling back to Chat", protocol => {
    const raw = configFixture();
    (raw.providers[1] as { protocol: string }).protocol = protocol;
    expect(() => decodeConfig(raw)).toThrow("配置数据无效");
  });

  it.each([
    ["openai-decisions", "https://api.openai.com/v1", "/decisions"],
    ["gemini-decisions", "https://generativelanguage.googleapis.com/v1beta", "/decisions"],
    ["openrouter-decisions", "https://openrouter.ai/api", "/alpha/decisions"],
  ] as const)("accepts %s as a non-stream decision protocol at its exact base and path", (protocol, base, path) => {
    const raw = configFixture();
    const provider = raw.providers[1] as Record<string, unknown>;
    provider.protocol = protocol;
    provider.base_url = base;
    const decoded = decodeConfig(raw);
    expect(PROTOCOL_META[protocol]).toMatchObject({ base, path, family: "decision", streaming: false });
    expect(configIssues(decoded)).toEqual([]);
    const put = buildConfigPut(decoded, decoded);
    expect(put.providers[1]).toMatchObject({ protocol, base_url: base, preset: null });
    expect(put.providers[1]).not.toHaveProperty("system_one_upstream_format");
  });

  it("accepts system-one as a native non-stream decision protocol with reference-only examples", () => {
    expect(PROTOCOL_META["system-one"]).toMatchObject({
      label: "System One",
      base: "https://api.typesafe.ai/v1",
      path: "/systemone",
      family: "decision",
      streaming: false,
    });
    // The base is only an illustrative example: there is no model default and
    // no writable snapshot api field in the configuration document.
    expect(PROTOCOL_META["system-one"]).not.toHaveProperty("model");
    const base = decodeConfig(configFixture());
    const draft = structuredClone(base);
    draft.providers[1]!.protocol = "system-one";
    draft.providers[1]!.base_url = PROTOCOL_META["system-one"].base;
    expect(configIssues(draft)).toEqual([]);
    const put = buildConfigPut(base, draft);
    expect(put).toMatchObject({ router_version: 6, base_revision: base.revision });
    expect(put.providers[1]).toMatchObject({ protocol: "system-one", base_url: "https://api.typesafe.ai/v1" });
    expect(put.providers[1]).not.toHaveProperty("api");
    expect(JSON.stringify(put)).not.toMatch(/has_key|key_hint/);
  });

  it("rejects a writable api spelling even when the protocol is system-one", () => {
    const raw = configFixture();
    const provider = raw.providers[1] as Record<string, unknown>;
    provider.protocol = "system-one";
    provider.api = "system-one";
    expect(() => decodeConfig(raw)).toThrow("配置数据无效");
  });

  it("accepts and round-trips Core additional_protocols on a custom conversation provider", () => {
    const raw: any = configFixture();
    raw.providers[1].additional_protocols = ["openai-responses", "anthropic-messages"];
    const base = decodeConfig(raw);
    expect(base.providers[1]!.additional_protocols).toEqual(["openai-responses", "anthropic-messages"]);
    expect(configIssues(base)).toEqual([]);
    const draft = structuredClone(base);
    draft.providers[1]!.name = "Renamed";
    draft.providers[1]!.models[0]!.limits = { concurrency: 4 };
    const put = buildConfigPut(base, draft);
    expect(put.providers[1]).toMatchObject({
      name: "Renamed", additional_protocols: ["openai-responses", "anthropic-messages"], limits: {},
    });
    expect(put.providers[1]!.models[0]!.limits).toEqual({ concurrency: 4 });
    expect(put.providers[0]).not.toHaveProperty("additional_protocols");
    expect(put.providers[2]).not.toHaveProperty("additional_protocols");
  });

  it("round-trips the absent, empty and non-empty additional_protocols config states", () => {
    for (const [label, additional, wire] of [
      ["absent", undefined, false],
      ["empty", [], true],
      ["non-empty", ["gemini"], true],
    ] as const) {
      const raw: any = configFixture();
      if (additional !== undefined) raw.providers[1].additional_protocols = [...additional];
      const document = decodeConfig(raw);
      expect(document.providers[1]!.additional_protocols, label).toEqual(additional === undefined ? undefined : [...additional]);
      const put = buildConfigPut(document, document);
      expect(put.providers[1]!.additional_protocols, label).toEqual(additional === undefined ? undefined : [...additional]);
      expect(Object.hasOwn(put.providers[1]!, "additional_protocols"), label).toBe(wire);
    }
  });

  it("accepts additional_protocols in a mixed conversation and decision document", () => {
    const raw: any = configFixture();
    raw.providers[1].additional_protocols = ["openai-responses"];
    raw.providers.push({
      protocol: "openai-decisions", id: "decision", preset: null, base_url: PROTOCOL_META["openai-decisions"].base,
      cache_ttl_seconds: 0, auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" }, models: [],
    });
    const base = decodeConfig(raw);
    expect(configIssues(base)).toEqual([]);
    const put = buildConfigPut(base, base);
    expect(put.providers.map(provider => provider.protocol)).toEqual(["openai-chat", "openai-chat", "openai-chat", "openai-decisions"]);
    expect(put.providers[1]).toMatchObject({ additional_protocols: ["openai-responses"] });
    expect(put.providers[2]).not.toHaveProperty("additional_protocols");
    expect(put.providers[3]).not.toHaveProperty("additional_protocols");
  });

  it("rejects invalid additional_protocols wire declarations without changing the Core schema", () => {
    const cases: Array<(provider: Record<string, unknown>) => void> = [
      provider => { provider.preset = "openrouter"; provider.additional_protocols = ["openai-responses"]; },
      provider => { provider.additional_protocols = ["system-one"]; },
      provider => { provider.additional_protocols = ["chat"]; },
      provider => { provider.additional_protocols = ["openai-chat"]; },
      provider => { provider.additional_protocols = ["openai-responses", "openai-responses"]; },
      provider => { provider.additional_protocols = ["openai-responses", "anthropic-messages", "gemini", "ollama", "openai-chat"]; },
      provider => { provider.protocol = "openai-decisions"; provider.base_url = PROTOCOL_META["openai-decisions"].base; provider.additional_protocols = ["openai-responses"]; },
      provider => { provider.additional_protocols = "openai-responses"; },
      provider => { provider.additional_protocols = [null]; },
    ];
    for (const mutate of cases) {
      const raw: any = configFixture();
      mutate(raw.providers[1] as Record<string, unknown>);
      expect(() => decodeConfig(raw)).toThrow("配置数据无效");
    }
  });

  it("blocks a draft whose changed primary makes its saved additional_protocols invalid", () => {
    const raw: any = configFixture();
    raw.providers[1].additional_protocols = ["openai-responses"];
    const base = decodeConfig(raw);
    const draft = structuredClone(base);
    draft.providers[1]!.protocol = "system-one";
    draft.providers[1]!.base_url = PROTOCOL_META["system-one"].base;
    expect(configIssues(draft).join(" ")).toContain("附加协议");
    expect(() => buildConfigPut(base, draft)).toThrow("配置数据无效");
    expect(draft.providers[1]!.additional_protocols).toEqual(["openai-responses"]);
  });

  it("preserves the saved Workers AI opt-in on an unrelated config save", () => {
    const raw = configFixture();
    Object.assign(raw.providers[1], {
      protocol: "system-one", base_url: "https://api.cloudflare.com/client/v4/accounts/synthetic-account",
      system_one_upstream_format: "cloudflare-workers-ai",
    });
    const base = decodeConfig(raw);
    const draft = structuredClone(base);
    draft.providers[1].name = "Renamed";
    expect(buildConfigPut(base, draft)).toMatchObject({ router_version: 6 });
    expect(buildConfigPut(base, draft).providers[1]).toMatchObject({ system_one_upstream_format: "cloudflare-workers-ai" });
    expect(buildConfigPut(base, draft).providers[0]).not.toHaveProperty("system_one_upstream_format");
  });

  it("rejects a Workers AI opt-in on another protocol or an unknown System One format", () => {
    const raw = configFixture();
    const provider = raw.providers[1] as Record<string, unknown>;
    provider.system_one_upstream_format = "cloudflare-workers-ai";
    expect(() => decodeConfig(raw)).toThrow("配置数据无效");
    provider.protocol = "system-one";
    provider.system_one_upstream_format = "some-other-envelope";
    expect(() => decodeConfig(raw)).toThrow("配置数据无效");
  });

  it.each(["openai-decisions", "gemini-decisions", "openrouter-decisions"] as const)("rejects the System One envelope selector on %s", protocol => {
    const raw = configFixture();
    Object.assign(raw.providers[1], {
      protocol,
      base_url: PROTOCOL_META[protocol].base,
      system_one_upstream_format: "cloudflare-workers-ai",
    });
    expect(() => decodeConfig(raw)).toThrow("配置数据无效");
  });

  it("roundtrips every canonical protocol and always writes router_version 6", () => {
    const base = decodeConfig(configFixture());
    base.providers[1].limits = { concurrency: 2 };
    base.providers[1].models[0]!.limits = { rates: [{ unit: "requests", per: "minute", limit: 60 }] };
    for (const protocol of PROTOCOLS) {
      const draft = structuredClone(base);
      draft.providers[1].protocol = protocol;
      draft.providers[1].base_url = PROTOCOL_META[protocol].base;
      expect(configIssues(draft)).toEqual([]);
      const put = buildConfigPut(base, draft);
      expect(put.router_version).toBe(6);
      expect(put.providers[1].protocol).toBe(protocol);
      expect(put.providers[1].limits).toEqual({ concurrency: 2 });
      expect(put.providers[1].models[0]!.limits).toEqual({ rates: [{ unit: "requests", per: "minute", limit: 60 }] });
      expect(put.providers[0].protocol).toBe("openai-chat");
    }
  });

  it("always writes a keep union for saved providers and never includes saved key metadata", () => {
    const base = decodeConfig(configFixture());
    const put = buildConfigPut(base, base, { b: { type: "api", key: "PRIVATE_TRANSIENT" } });
    expect(put.router_version).toBe(6);
    expect(put.providers.map(provider => provider.protocol)).toEqual(["openai-chat", "openai-chat", "openai-chat"]);
    expect(put.providers.map(provider => provider.auth)).toEqual([{ type: "keep" }, { type: "api", key: "PRIVATE_TRANSIENT" }, { type: "keep" }]);
    expect(JSON.stringify(put)).not.toMatch(/has_key|key_hint/);
    const empty = structuredClone(base);
    empty.providers = []; empty.links = []; empty.models = [];
    expect(buildConfigPut(empty, empty)).toMatchObject({ router_version: 6, providers: [] });
  });

  it("blocks Chat-only preset and thinking fields on other protocols without clearing the draft", () => {
    const base = decodeConfig(configFixture());
    const cases: [Protocol, (provider: Record<string, unknown>) => void, string][] = [
      ["openai-responses", provider => { provider.preset = "openrouter"; }, "预设仅用于 OpenAI Chat"],
      ["anthropic-messages", provider => { provider.thinking_style = "deepseek"; }, "thinking_style"],
      ["gemini", provider => { provider.openrouter_quantizations = ["fp16"]; }, "OpenRouter quantizations"],
      ["system-one", provider => { provider.preset = "openrouter"; }, "预设仅用于 OpenAI Chat"],
      ["system-one", provider => { provider.thinking_style = "deepseek"; }, "thinking_style"],
      ["system-one", provider => { provider.openrouter_quantizations = ["fp16"]; }, "OpenRouter quantizations"],
    ];
    for (const [protocol, mutate, reason] of cases) {
      const draft = structuredClone(base) as unknown as { providers: Record<string, unknown>[] };
      mutate(draft.providers[1]!);
      draft.providers[1]!.protocol = protocol;
      const before = structuredClone(draft.providers[1]);
      expect(configIssues(draft as never).join(" ")).toContain(reason);
      expect(() => buildConfigPut(base, draft as never)).toThrow();
      expect(draft.providers[1]).toEqual(before);
    }
  });

  it("does not optimistically save system-one when a router_version 6 Core rejects the new enum", async () => {
    const base = decodeConfig(configFixture());
    const draft = structuredClone(base);
    draft.providers[1]!.protocol = "system-one";
    draft.providers[1]!.base_url = PROTOCOL_META["system-one"].base;
    const put = buildConfigPut(base, draft);
    const frozen = structuredClone(draft);
    for (const [status, body] of [
      [400, '{"error":{"code":"config_invalid","path":"providers[1].protocol","message":"PRIVATE_KEY_ECHO"}}'],
      [409, '{"error":{"code":"config_upgrade_required","message":"PRIVATE_KEY_ECHO"}}'],
    ] as const) {
      const sent: string[] = [];
      const options = {
        baseUrl: "http://fake",
        token: "PRIVATE_CONTROL_TOKEN",
        signal: new AbortController().signal,
        fetch: async (_url: string, init: Parameters<FetchLike>[1]) => {
          sent.push(init.body!);
          return new Response(body, { status });
        },
      };
      await expect(putConfig(options, put)).rejects.toMatchObject({ status });
      expect(sent).toHaveLength(1);
      expect(sent[0]).toBe(JSON.stringify(put));
      expect(sent[0]).not.toMatch(/has_key|key_hint|PRIVATE_CONTROL_TOKEN/);
    }
    // Rejection never mutates the local draft or substitutes a Chat fallback.
    expect(draft).toEqual(frozen);
  });
});
