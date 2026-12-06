import { describe, expect, it } from "vitest";
import { decodeConfig, type ConfigDocument, type PolicyGroup } from "../../src/control/config-client";
import {
  candidateProtocol,
  groupProtocolSummary,
  protocolBadgeTitle,
  protocolLabel,
  resolveRouteProtocol,
} from "../../src/routing/protocol";
import type { RouteProtocolProjection } from "../../src/transport/opencode-config";
import { configFixture } from "../config-fixture";

const model = (id: string) => ({ id, context_limit: 100000, output_limit: 10000, thinking_levels: ["follow"], thinking_known: true });
const provider = (id: string, protocol: string, options: { additional?: string[]; models?: unknown[] } = {}) => ({
  protocol, id, preset: null, base_url: `https://${id}.example/v1`, cache_ttl_seconds: 0,
  auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" },
  models: options.models ?? [{ model: "big" }],
  ...(options.additional === undefined ? {} : { additional_protocols: options.additional }),
});
function document(groups: PolicyGroup[] = []): ConfigDocument {
  const raw: any = configFixture();
  raw.models = [model("big"), model("only")];
  raw.providers = [
    provider("relay-a", "openai-chat", { additional: ["openai-responses"], models: [{ model: "big" }, { model: "only", responses_only: true }] }),
    provider("relay-b", "openai-chat"),
    provider("relay-messages", "anthropic-messages"),
    provider("relay-r", "openai-responses"),
  ];
  raw.links[0] = { id: "build", models: ["big", "only"], model: "big", route: [{ provider: "relay-b" }], attempts: 2 };
  raw.groups = groups;
  return decodeConfig(raw);
}
const projections = (protocol: RouteProtocolProjection["protocol"] = "responses"): RouteProtocolProjection[] => [
  { route: "build", protocol },
];

describe("route protocol candidate policy", () => {
  it("marks a single-protocol candidate that cannot serve the route protocol", () => {
    const doc = document();
    expect(candidateProtocol(doc, { provider: "relay-b" }, "big", "responses")).toEqual({
      provider: "relay-b", model: "big", protocol: "openai-chat", supported: false,
    });
    expect(protocolBadgeTitle("中转 B", "openai-chat", "responses")).toBe(
      "中转 B 只收 Chat。轮到这里时，Sluice 把 Responses 请求转成 Chat 发出。上一轮的推理内容不会带过去，对话照常继续。",
    );
  });

  it("says the encrypted reasoning is lost when the destination is Ollama", () => {
    expect(protocolBadgeTitle("本地模型", "ollama", "chat")).toBe(
      "本地模型 只收 Ollama。轮到这里时，Sluice 把 Chat 请求转成 Ollama 发出。上一轮的加密推理会丢掉，推理文字保留。",
    );
  });

  it("accepts an additional protocol and reports that wire as the selected one", () => {
    const doc = document();
    expect(candidateProtocol(doc, { provider: "relay-a" }, "big", "responses")).toEqual({
      provider: "relay-a", model: "big", protocol: "openai-responses", supported: true,
    });
    expect(candidateProtocol(doc, { provider: "relay-r" }, "big", "responses")).toEqual({
      provider: "relay-r", model: "big", protocol: "openai-responses", supported: true,
    });
  });

  it("treats responses_only as Responses support only", () => {
    const doc = document();
    expect(candidateProtocol(doc, { provider: "relay-a", model: "only" }, "big", "chat")).toEqual({
      provider: "relay-a", model: "only", protocol: "openai-responses", supported: false,
    });
    expect(candidateProtocol(doc, { provider: "relay-a", model: "only" }, "big", "responses")).toMatchObject({
      protocol: "openai-responses", supported: true,
    });
  });

  it("summarizes unsupported member protocols once and names the matched additional wire", () => {
    const group: PolicyGroup = { id: "pool", name: "备用池", kind: "failover", members: [{ provider: "relay-a" }, { provider: "relay-b" }, { provider: "relay-messages" }, { provider: "relay-r" }] };
    const doc = document([group]);
    const summary = groupProtocolSummary(doc, doc.groups[0]!, "big", "responses");
    expect(summary).toMatchObject({ text: "含 Chat、Messages", labels: ["Chat", "Messages"] });
    expect(summary!.title).toBe("备用池里 relay-a 收 Responses，relay-b 只收 Chat，relay-messages 只收 Messages，relay-r 收 Responses。逐个成员看右侧实际顺序。");
  });

  it("reads the protocol only from the opencode projection, never from the first list member", () => {
    const doc = document();
    expect(resolveRouteProtocol(doc, doc.links[0]!, projections("responses"))).toBe("responses");
    expect(candidateProtocol(doc, { provider: "relay-b" }, "big", "responses")).toMatchObject({ supported: false });
  });

  it("hides when the route is absent or the projected protocol is null", () => {
    const doc = document();
    expect(resolveRouteProtocol(doc, doc.links[0]!, [{ route: "other", protocol: "responses" }])).toBeNull();
    expect(resolveRouteProtocol(doc, doc.links[0]!, projections(null))).toBeNull();
    expect(resolveRouteProtocol(doc, doc.links[0]!, null)).toBeNull();
    expect(resolveRouteProtocol(doc, undefined, projections("responses"))).toBeNull();
  });

  it("hides a decision-only route", () => {
    const raw: any = configFixture();
    raw.providers = [
      provider("decision-a", "system-one"),
      provider("relay-a", "openai-chat", { models: [{ model: "other" }] }),
    ];
    raw.models.push(model("other"));
    raw.links[0] = { id: "build", models: ["big"], model: "big", route: [{ provider: "decision-a" }], attempts: 2 };
    const doc = decodeConfig(raw);
    expect(resolveRouteProtocol(doc, doc.links[0]!, projections("responses"))).toBeNull();
  });

  it("keeps a legacy route visible when an unlisted conversation provider supports a declared model", () => {
    const raw: any = configFixture();
    raw.models = [model("big"), model("other")];
    raw.providers = [
      provider("decision-a", "system-one"),
      provider("relay-a", "openai-chat", { models: [{ model: "other" }] }),
    ];
    raw.links[0] = { id: "build", models: ["big", "other"], model: "big", route: [{ provider: "decision-a" }], attempts: 2 };
    const doc = decodeConfig(raw);
    expect(resolveRouteProtocol(doc, doc.links[0]!, projections("responses"))).toBe("responses");
  });

  it("keeps a conversation instance route visible when its public alias is decision-only", () => {
    const raw: any = configFixture();
    raw.router_version = 7;
    raw.models = [model("decision-alias"), model("chat-model")];
    raw.providers = [
      provider("decision-a", "system-one", { models: [{ model: "decision-alias" }] }),
      provider("relay-b", "openai-chat", { models: [{ model: "chat-model" }] }),
    ];
    raw.links[0] = {
      id: "build", models: ["decision-alias"], model: "decision-alias", attempts: 1, spec_mode: "min",
      route: [{ provider: "relay-b", model: "chat-model" }],
    };
    const doc = decodeConfig(raw);
    expect(resolveRouteProtocol(doc, doc.links[0]!, projections("responses"))).toBe("responses");
  });

  it("has no badge for a missing list item or a group without members", () => {
    const doc = document();
    const empty: PolicyGroup = { id: "empty", name: "空组", kind: "failover", members: [] };
    const missing: PolicyGroup = { id: "missing", name: "缺项", kind: "failover", members: [{ provider: "gone" }] };
    expect(candidateProtocol(doc, { provider: "gone" }, "big", "responses")).toBeNull();
    expect(groupProtocolSummary(doc, empty, "big", "responses")).toBeNull();
    expect(groupProtocolSummary(doc, missing, "big", "responses")).toBeNull();
    expect(protocolLabel("gemini")).toBe("Gemini");
  });
});
