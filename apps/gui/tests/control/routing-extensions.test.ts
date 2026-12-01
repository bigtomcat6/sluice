import { describe, expect, it } from "vitest";
import { reactive } from "vue";
import { buildConfigPut, configIssues, decodeConfig } from "../../src/control/config-client";
import { decodeRoutingExtensions, NO_ROUTING_EXTENSIONS, readRoutingExtensions } from "../../src/control/routing-extensions";
import { configFixture } from "../config-fixture";

const invalid = "配置数据无效";

describe("routing extension decoders", () => {
  it("decodes every new config field and round-trips it through PUT", () => {
    const raw = configFixture() as any;
    raw.first_token_timeout = { enabled: true, seconds: 20, large_request_tokens: 150000 };
    raw.failover_patience_seconds = 90;
    raw.image_fallback = { mode: "describe", describer: { provider: "a", model: "big" } };
    raw.pricing = { cny_per_usd: 7.1 };
    raw.models[0].price = { input: 1.5, output: 2, cache_read: 0.1 };
    raw.providers[0].first_token_timeout_exempt = true;
    raw.providers[0].upstream_stream = "whole";
    raw.providers[0].billing = { kind: "metered", price_multiplier: 0.5 };
    raw.links[0].first_token_timeout = { mode: "custom", seconds: 45 };
    raw.groups.push({ id: "weighted", name: "权重组", kind: "allocation", mode: "weighted", members: [{ provider: "a", weight: 3 }] });
    const doc = decodeConfig(raw);
    expect(doc.first_token_timeout).toEqual(raw.first_token_timeout);
    expect(doc.failover_patience_seconds).toBe(90);
    expect(doc.image_fallback).toEqual(raw.image_fallback);
    expect(doc.pricing).toEqual(raw.pricing);
    expect(doc.models[0]!.price).toEqual(raw.models[0].price);
    expect(doc.providers[0]!.billing).toEqual(raw.providers[0].billing);
    expect(doc.links[0]!.first_token_timeout).toEqual(raw.links[0].first_token_timeout);
    expect(doc.groups.at(-1)).toMatchObject({ mode: "weighted", members: [{ provider: "a", weight: 3 }] });
    const put = buildConfigPut(doc, doc);
    expect(put.first_token_timeout).toEqual(raw.first_token_timeout);
    expect(put.failover_patience_seconds).toBe(90);
    expect(put.image_fallback).toEqual(raw.image_fallback);
    expect(put.pricing).toEqual(raw.pricing);
    expect((put.models[0] as any).price).toEqual(raw.models[0].price);
    expect((put.providers[0] as any).billing).toEqual(raw.providers[0].billing);
    expect((put.providers[0] as any).upstream_stream).toBe("whole");
    expect((put.links[0] as any).first_token_timeout).toEqual({ mode: "custom", seconds: 45 });
  });

  it("serializes a reactive image_fallback draft without DataCloneError", () => {
    const raw = configFixture() as any;
    raw.image_fallback = { mode: "describe", describer: { provider: "a", model: "big" } };
    const base = decodeConfig(raw);
    const draft = reactive(structuredClone(base));
    draft.image_fallback = { mode: "note" };
    expect(() => buildConfigPut(base, draft)).not.toThrow();
    expect(buildConfigPut(base, draft).image_fallback).toEqual({ mode: "note" });
  });

  it("keeps an explicit route-level off timeout in the PUT", () => {
    const raw = configFixture() as any;
    raw.links[0].first_token_timeout = { mode: "off" };
    const doc = decodeConfig(raw);
    expect(buildConfigPut(doc, doc).links[0]!.first_token_timeout).toEqual({ mode: "off" });
  });

  it("rejects invalid new fields and misplaced weights", () => {
    const cases: [string, (raw: any) => void][] = [
      ["timeout seconds", raw => { raw.first_token_timeout = { enabled: true, seconds: 4, large_request_tokens: 200000 }; }],
      ["patience", raw => { raw.failover_patience_seconds = 241; }],
      ["pricing", raw => { raw.pricing = { cny_per_usd: 101 }; }],
      ["image describer on note", raw => { raw.image_fallback = { mode: "note", describer: { provider: "a", model: "big" } }; }],
      ["billing multiplier", raw => { raw.providers[0].billing = { kind: "metered", price_multiplier: 11 }; }],
      ["model price", raw => { raw.models[0].price = { input: -1, output: 2 }; }],
      ["route weight", raw => { raw.links[0].route = [{ provider: "a", model: "big", weight: 2 }]; }],
      ["sequential weight", raw => { raw.groups.push({ id: "g", name: "g", kind: "allocation", mode: "sequential", members: [{ provider: "a", weight: 2 }] }); }],
    ];
    for (const [name, change] of cases) {
      const raw = configFixture() as any;
      change(raw);
      expect(() => decodeConfig(raw), name).toThrow(invalid);
    }
  });

  it("decodes the extensions endpoint leniently, ignoring unknown keys and missing booleans", () => {
    expect(decodeRoutingExtensions({ version: 1, allocation_modes: ["quota_first", "future"], first_token_timeout: true, cost: "yes", future: true })).toEqual({
      ...NO_ROUTING_EXTENSIONS, allocation_modes: ["quota_first"], first_token_timeout: true,
    });
    expect(decodeRoutingExtensions({ version: 1, instance_allocation_groups: true }).instance_allocation_groups).toBe(true);
    expect(decodeRoutingExtensions(null)).toEqual({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] });
    expect(decodeRoutingExtensions({})).toEqual({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] });
  });

  it("treats an older Core's 404 as every feature off", async () => {
    const fetch = async () => new Response("not found", { status: 404 });
    await expect(readRoutingExtensions({ fetch, signal: new AbortController().signal, baseUrl: "tauri-control://core", token: "t" })).resolves.toEqual({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] });
  });

  it("keeps exact allocation capabilities closed to the two legacy modes", async () => {
    const { decodeAllocationCapabilities } = await import("../../src/control/allocation");
    expect(() => decodeAllocationCapabilities({ modes: ["sequential", "balanced", "quota_first"], scope: "actual_path", retry_429: "shared_attempts" })).toThrow(invalid);
  });

  it("treats an unset config document as unchanged", () => {
    expect(configIssues(decodeConfig(configFixture()))).toEqual([]);
  });
});
