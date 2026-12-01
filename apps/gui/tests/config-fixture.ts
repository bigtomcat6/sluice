export function configFixture() {
  return { router_version: 6, revision: "a".repeat(64), models: [
    { id: "big", name: "大模型", context_limit: 200000, output_limit: 20000, thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false },
    { id: "small", context_limit: 50000, output_limit: 5000, thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false },
  ], providers: [
    { protocol: "openai-chat", id: "a", preset: "openrouter", cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "1234" }, models: [{ model: "big", upstream: "big-upstream" }, { model: "small" }], openrouter_quantizations: ["fp16"] },
    { protocol: "openai-chat", id: "b", preset: null, base_url: "http://127.0.0.1:1234/v1", cache_ttl_seconds: 0, auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
    { protocol: "openai-chat", id: "c", preset: null, base_url: "https://example.invalid/v1", cache_ttl_seconds: 300, auth: { type: "opencode", ref: "saved-key", has_key: true, key_hint: "5678" }, models: [{ model: "small" }] },
  ], links: [{ id: "build", models: ["big", "small"], model: "big", route: [{ provider: "a" }], attempts: 2, body: { reasoning_effort: "low", nested: [false, null, 0.25] } }] as any[], schedules: [] as any[], groups: [] as any[], presets: [
    { id: "openrouter", name: "OpenRouter", base_url: "https://openrouter.ai/api/v1", verified: true, models: [{ id: "big", upstream: "recommended/big", context_limit: 200000, output_limit: 20000 }, { id: "unsaved", upstream: "never-add", context_limit: 10, output_limit: 1 }] },
  ], max_concurrent_requests: 32 };
}
