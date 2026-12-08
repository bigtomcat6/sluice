# Request client shapes: canonical oracle and direct-view coverage

Date: 2026-12-08. Test: `crates/sluice-protocol/tests/request_client_shapes.rs`.
Toolchain: Rust 1.94.0.

This document records two things: the canonical admission and conversion oracle
for representative public client bodies, and the public `RequestView` direct
check against that oracle. Every body is synthetic: model `wire`, made-up text
and cache IDs, no captured request, account, endpoint or real provider data.
The direct check covers the demonstrated canonical-accepted fixtures; it does
not prove every Claude Code, Codex or SDK release, wrapper option or
model-specific feature variant.

## Version references

| Group | Source | Versioned reference used |
| --- | --- | --- |
| Claude Code | Anthropic Messages | <https://code.claude.com/docs/en/llm-gateway-protocol.md>, read 2026-12-08. The page describes adaptive `thinking`, `output_config.effort`, plain tools, tool choice, stop, `cache_control`, mid-conversation `role:"system"` entries, and an open/release-varying body-field list. |
| AI SDK Anthropic | Anthropic Messages | `@ai-sdk/anthropic@4.0.115`, <https://unpkg.com/@ai-sdk/anthropic@4.0.115/dist/index.js> (`AnthropicMessagesLanguageModel.doGenerate` and `convertToAnthropicPrompt`). |
| Codex | OpenAI Responses | `openai/codex` tag `rust-v0.134.0`: <https://github.com/openai/codex/blob/rust-v0.134.0/codex-rs/core/src/client.rs>, <https://github.com/openai/codex/blob/rust-v0.134.0/codex-rs/codex-api/src/common.rs>, <https://github.com/openai/codex/blob/rust-v0.134.0/codex-rs/protocol/src/models.rs>, <https://github.com/openai/codex/blob/rust-v0.134.0/codex-rs/tools/src/responses_api.rs>. |
| OpenAI Node | OpenAI Chat | `openai/openai-node` tag `v7.71.0`: <https://github.com/openai/openai-node/blob/v7.71.0/src/resources/chat/completions/completions.ts> and <https://github.com/openai/openai-node/blob/v7.71.0/src/resources/shared.ts>. |
| AI SDK OpenAI | OpenAI Chat | `@ai-sdk/openai@4.0.130`, <https://unpkg.com/@ai-sdk/openai@4.0.130/dist/index.js> (`OpenAIChatLanguageModel.getArgs`). |

`tool_result.is_error` is the official Anthropic tool-result shape:
<https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls>
and the repository's `docs/providers/contracts/anthropic-messages-offline-v1.md`.

These versions are a snapshot. The tests model representative fields, not every
release, wrapper option or model-specific capability.

## Accepted canonical source shapes

| Fixture | Source | Target outcome pinned by the test |
| --- | --- | --- |
| `claude-code/adaptive-effort-tools` | Messages | Chat and Responses accept; adaptive + `output_config.effort:"high"`, tools, tool choice and system survive in the target spelling. |
| `claude-code/stop-sequences` | Messages | Chat accepts `stop`; Responses refuses the target combination because it has no stop member. |
| `claude-code/tool-result-is-error` | Messages | Source accepts `is_error:true`; Chat refuses the failed result (no exact spelling); Responses accepts the output but drops `is_error`. |
| `ai-sdk-anthropic/adaptive-effort` | Messages | Chat and Responses accept string system, effort `medium`, `tool_choice:"auto"` and `disable_parallel_tool_use:false`. |
| `codex/function-tools-metadata` | Responses | Chat and Messages accept function tools, `tool_choice:"auto"`, reasoning effort, prompt cache key, client metadata, `include`, text verbosity, store and output tokens. `client_metadata`, `include` and `reasoning.summary` are dropped where the target has no member. |
| `openai-node/chat-tools-metadata` | Chat | Responses and Messages accept metadata, named `tool_choice`, parallel calls, `response_format:"text"`, reasoning effort, verbosity, prompt cache key, safety identifier, user, service tier and store. |
| `openai-node/json-schema` | Chat | Responses accepts the flattened `text.format` JSON schema; Messages refuses the target combination. |
| `openai-node/stop` | Chat | Messages accepts `stop_sequences`; Responses refuses the target combination. |
| `ai-sdk-openai/chat-options` | Chat | Responses and Messages accept wrapper-style developer/system text, metadata, tools, reasoning effort, verbosity, cache and safety identifiers, service tier and store. |

The test mirrors the source's resolved thinking control into
`RequestOptions.intent`. That option is the frozen conversion policy: `None`
clears source reasoning, so a caller that resolves intent correctly must pass it
to exercise the target spelling.

## Public view direct coverage

`public_view_matches_the_canonical_oracle` builds one `RequestView` per accepted
fixture and prepares both other conversation protocols from it. For every
canonical-accepted target conversion, the view must prepare successfully,
`PublicRequestOutcome::direct` must be true, the dropped-hint and loss metadata
must equal the canonical result, and the encoded JSON value must equal the
canonical value. For a canonical target refusal, `view.prepare` must return the
same typed error; falling back must never turn a refused source into a success.
The view is built from an already parsed `RequestSnapshot`; snapshot parsing is
the caller's existing one-time cost and is outside this direct check.

Verified on 2026-12-08 with:

```sh
cargo +1.94.0 test -p sluice-protocol --test request_client_shapes --locked --offline
```

Result: five tests passed, zero failed, zero ignored
(`canonical_client_shapes_match_the_pinned_oracle`,
`refused_sources_never_convert_successfully`,
`chat_json_schema_output_reuses_the_refused_responses_text_shape`,
`public_view_matches_the_canonical_oracle` and
`every_required_client_group_is_represented`).

The accepted fixtures listed above therefore take a borrowed direct writer on
their accepted targets rather than the canonical `Value` fallback. Accepted Chat
assistant text arrays and escaped Messages tool-argument keys are covered by
`request_public_path` and stay direct when the rest of the message fits the
compact spans. This is coverage of the demonstrated shapes, not all variants.

## Source refusals pinned by the test

The gateway admits a body once, so `decode_request`'s admission category is the
source oracle. A separate test also requires both other conversation targets to
reject each source; that closure check does not pin the conversion category,
which may differ for an already-admitted body.

| Fixture | Field shape | Pinned admission outcome |
| --- | --- | --- |
| `claude-code/cache_control` | text block `cache_control` | unsupported feature, non-field |
| `claude-code/metadata-user-id` | top-level `metadata.user_id` | unsupported feature, non-field |
| `claude-code/mid-conversation-system` | `role:"system"` in `messages` | unsupported feature, non-field |
| `ai-sdk-anthropic/output-config-format` | `output_config.format` | unsupported feature, non-field |
| `codex/namespace-tool` | `tools:[{type:"namespace"}]` | field-shaped `tools` |
| `codex/input-item-reference` | input item `item_reference` | invalid admission |
| `codex/top-level-item-reference` | top-level `item_reference` | invalid admission |
| `codex/namespace-input-item` | input item type `namespace` | unsupported feature plus invalid admission |
| `codex/compaction-input-item` | input item type `compaction` | unsupported feature plus invalid admission |
| `codex/text-json-schema` | flat Responses `text.format` JSON schema | unsupported feature, non-field |
| `openai-node/prompt-cache-options` | top-level `prompt_cache_options` | field-shaped, anonymous |
| `openai-node/web-search-options` | top-level `web_search_options` | field-shaped, anonymous |
| `ai-sdk-openai/prompt-cache-retention` | top-level `prompt_cache_retention` | field-shaped, anonymous |

The Codex `text.format` case is a current baseline gap: the official
`rust-v0.134.0` builder sends the flat Responses spelling
(`{"type":"json_schema","name":...,"schema":...,"strict":...}`), while the
canonical decoder reuses the Chat nested-schema parser and refuses `type` in
that position. `text.verbosity` alone is accepted. The same test also proves the
round-trip mismatch: Chat JSON schema -> Responses emits exactly this flat
`text.format` shape, and the canonical Responses source decoder then refuses the
encoder's own output. The test records both sides rather than widening either.

## Result and remaining coverage

Verified here:

- the canonical oracle passes for all fixtures above;
- source acceptance and admission categories are exact;
- accepted sources are converted to both other conversation protocols, with
  target-only unsupported combinations separated from invalid sources;
- the public view accepts every accepted source, refuses every refused source,
  and every accepted target conversion in this fixture set is direct and equal
  to the canonical value.

Not covered or not claimed here:

- the fixture set does not cover Gemini or Ollama targets, or every
  Claude Code, Codex or SDK release, wrapper option or model variant;
- Claude Code caching markers, `metadata.user_id`, mid-conversation system
  entries, and AI SDK Anthropic `output_config.format` remain refused;
- Codex flat `text.format` JSON schema, namespace tools, item references and
  compaction items remain refused;
- Responses currently drops `tool_result.is_error` and Chat refuses it; this is
  recorded, not accepted as a lossless conversion;
- shapes outside the borrowed validators still use the canonical fallback and
  may materialize a target `Value`: escaped image references, Responses
  reasoning with dual or multiple text entries, objects wider than the
  16-member raw scanner (for example a wide tool schema), and carry restore.
  The view caches the canonical source translation on the first fallback plan,
  so later plans do not decode the source again, but that does not make the
  fallback `Value`-free.

A later public-path fallback must end in the same source refusal, not accept a
shape by falling back. A required accepted client shape must be borrowed or
otherwise converted, not silently classified as a fallback success.

## Reproduce

```sh
cargo +1.94.0 test -p sluice-protocol --test request_client_shapes --locked --offline
```

Expected: five tests pass (`canonical_client_shapes_match_the_pinned_oracle`,
`refused_sources_never_convert_successfully`,
`chat_json_schema_output_reuses_the_refused_responses_text_shape`,
`public_view_matches_the_canonical_oracle` and
`every_required_client_group_is_represented`).
