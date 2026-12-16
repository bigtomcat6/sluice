# Request client shapes: canonical oracle and direct-view coverage

Date: 2026-12-08. Test: `crates/sluice-protocol/tests/request_client_shapes.rs`.
Toolchain: Rust 1.94.0.

This document records two things: the canonical admission and conversion oracle
for representative public client bodies, and the public `RequestView` direct
check against that oracle. Every body is synthetic: model `wire`, made-up text,
cache and namespace names, no captured request, account, endpoint or real
provider data. The direct check covers the demonstrated canonical-accepted
fixtures; it does not prove every Claude Code, Codex or SDK release, wrapper
option or model-specific feature variant.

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
| `claude-code/tool-result-is-error` | Messages | Chat and Responses accept the failed result text and count one dropped `is_error` flag. |
| `claude-code/cache-control` | Messages | Chat and Responses accept the text and count one dropped `cache_control` marker. |
| `claude-code/metadata-user-id` | Messages | `metadata.user_id` maps to the OpenAI `safety_identifier` member on Chat and Responses; a preapplied top-level overlay wins over the client value. |
| `claude-code/mid-conversation-system` | Messages | A mid-conversation `role:"system"` entry keeps its turn position as a system entry on both OpenAI wires. |
| `ai-sdk-anthropic/adaptive-effort` | Messages | Chat and Responses accept string system, effort `medium`, `tool_choice:"auto"` and `disable_parallel_tool_use:false`. |
| `ai-sdk-anthropic/output-config-format` | Messages | `output_config.format` with exactly `type:"json_schema"` and `schema` maps to Chat `response_format` and Responses `text.format`. |
| `codex/function-tools-metadata` | Responses | Chat and Messages accept function tools, `tool_choice:"auto"`, reasoning effort, prompt cache key, client metadata, `include`, text verbosity, store and output tokens. `client_metadata`, `include` and `reasoning.summary` are dropped where the target has no member. |
| `codex/text-json-schema` | Responses | Flat `text.format` with `type`, `name`, `schema` and `strict` maps to Chat nested `response_format` and Messages `output_config.format`; the emitted flat shape is accepted again as a source. |
| `codex/namespace-tool` | Responses | A namespace wrapper with function children and a namespaced history call flattens to one reversible `namespace__name` alias on Chat and Messages. |
| `codex/namespace-custom-child` | Responses | A namespace wrapper with a custom child becomes one Chat function named by the reversible `namespace__name` alias, with the fixed `{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}` schema and the original description. An actual `text` or `grammar`/`lark` format is dropped and counted as one hint; Messages still refuses the target. |
| `codex/compaction-input-item` | Responses | A foreign `compaction` input item is dropped from both other conversation histories and counted once. |
| `openai-node/chat-tools-metadata` | Chat | Responses and Messages accept metadata, named `tool_choice`, parallel calls, `response_format:"text"`, reasoning effort, verbosity, prompt cache key, safety identifier, user, service tier and store. |
| `openai-node/json-schema` | Chat | Responses accepts the flattened `text.format` JSON schema; Messages accepts the Anthropic `output_config.format` schema spelling. |
| `openai-node/prompt-cache-options` | Chat | Responses keeps `prompt_cache_options`; Messages drops the object and counts its member. |
| `openai-node/stop` | Chat | Messages accepts `stop_sequences`; Responses refuses the target combination. |
| `ai-sdk-openai/chat-options` | Chat | Responses and Messages accept wrapper-style developer/system text, metadata, tools, reasoning effort, verbosity, cache and safety identifiers, service tier and store. |
| `ai-sdk-openai/prompt-cache-retention` | Chat | Responses keeps `prompt_cache_retention`; Messages drops it and counts one. |
| `codex/prompt-cache-options` | Responses | Chat keeps the wire-common `mode` and `ttl:"30m"` members; Messages drops both and counts two. |
| `codex/prompt-cache-options-ttl` | Responses | Chat omits a Responses-only TTL (`"1h"`) and counts that member drop; Messages drops both members. |
| `codex/prompt-cache-retention` | Responses | Chat keeps `prompt_cache_retention`; Messages drops it and counts one. |

The test mirrors the source's resolved thinking control into
`RequestOptions.intent`. That option is the frozen conversion policy: `None`
clears source reasoning, so a caller that resolves intent correctly must pass it
to exercise the target spelling.

### Counted losses

`RequestLosses` keeps the three v1 boolean flags (`thinking`,
`thinking_signature`, `hint_field`) for the conversion ABI and adds exact
occurrence counts through `RequestLosses::counts()` and `RequestLosses::iter()`.
The C2 categories are:

| Count | Meaning |
| --- | --- |
| `cache_control` | Dropped Messages `cache_control` markers on system, content, nested tool-result content or tool definitions. |
| `tool_error` | Dropped `tool_result.is_error:true` flags. |
| `compaction` | Dropped foreign compaction input items. |
| `prompt_cache_options` | Dropped individual `prompt_cache_options` members. |
| `prompt_cache_retention` | One per dropped `prompt_cache_retention` field. |

Every accepted fixture that exercises a counted drop pins the exact category
count as well as the wire body, so a missing observation cannot hide behind
canonical/view equality. Counts are occurrences, never bytes or tokens. A
Responses custom tool's `text` or `grammar` format is one `HintField`
occurrence when present; the custom declaration itself is not a loss. The
typed prompt-cache categories are separate from the legacy `hint_field` count,
so a whole dropped prompt-cache field is not double-counted as a hint. A Chat
target that keeps the field but omits individual members records the omitted
members in `prompt_cache_options`.

### C4 request shapes

`tests/c4_requests.rs` adds minimal cases for six request shapes observed in
Claude Code 2.1.339 and Codex 0.163.0, plus one authored full synthetic request
per client. Every body is invented (`wire`, `lookup`, `repo`, fake call IDs and
plain text); no captured request or client fixture is used.

| Shape | Accepted behavior | Count |
| --- | --- | --- |
| Messages tool `defer_loading:true` | Send the tool eagerly; drop the deferred-loading hint. `false` is accepted without a loss. | `tool_defer_loading` |
| Messages `thinking.display:"summarized"`/`"omitted"` | Keep the adaptive/enabled intent and `output_config.effort` conversion; drop the display choice. | `thinking_display` |
| Messages `context_management.edits` | A Messages target replays the exact object. Chat and Responses have no equivalent and drop each edit. | `context_management` |
| Responses input `additional_tools` (`role:"developer"`) | Merge function and namespace functions into request tools before history is decoded, so namespaced calls resolve through the C2 alias map. A declaration before the first conversation item merges at the request start with no placement loss; a later declaration drops its in-conversation position. | `additional_tools`, once per nonempty late declaration |
| Responses message `id` on any valid role | Validate and drop replay metadata. | none |
| Responses `reasoning.context` | Responses replays `auto`, `current_turn` or `all_turns`; the other conversation targets drop the selection. | `reasoning_context` |

A late `additional_tools` declaration is a semantic placement change, not a
prompt hint, so its exact count does not set the legacy `dropped_hints` flag.
The shared request representation has no in-conversation tool declaration, so
the decode/encode conversion cannot re-emit a late declaration even when the
target is Responses; the same-protocol raw passthrough keeps the original item
and its position. The other C4 drops set both the exact count and the legacy
flag. `RequestView` may use the canonical fallback for these new shapes; the
test pins the view and one-shot public bytes, loss counts and tool-alias map
against the canonical conversion for every C4 target.

Verified on 2026-12-08 with:

```sh
cargo +1.94.0 test -p sluice-protocol --test c4_requests --locked --offline
```

Result: eleven tests passed, zero failed, zero ignored.

### C4b unknown request members

`tests/c4b_unknown_fields.rs` covers unknown sibling members on recognized
protocol-owned objects for Chat, Responses and Messages. A member the codec
does not know is removed rather than emitted, and the result reports one exact
`RequestLoss::UnknownField` plus a value-free `UnknownField { path }` for it.
Paths are sorted, deduplicated RFC 6901 JSON Pointers; `~` and `/` in a member
name become `~0` and `~1`. Counts are occurrences of stripped members, never
bytes, tokens or values.

`tests/request_tolerance_gemini_ollama.rs` applies the same rule to Gemini and
Ollama request sources at the top level and every recognized protocol-owned
object: `contents`, `systemInstruction`, `parts`, tool declarations, tool and
function-calling configuration, generation config, messages, tool calls,
options and format. A null optional member or null array entry is the omitted
form. A future discriminator is skipped beside a usable sibling; when every
conversation variant is skipped the failure names one fixed category and path
(`contents[].role`, `contents[].parts[]`, `messages[].role`). Configuration enums use their ordinary
default: a future Gemini tool-calling mode becomes `auto`, a future reasoning
level or format is omitted, and a future MIME type is the ordinary text
response. Known media, state and server-tool guards stay refusals: Gemini
`model`/`stream`/`cachedContent`, `fileData`, non-text modalities, media
members and metadata, and Ollama non-empty `images` and builtin tools.

The protocol-owned objects are the top-level request object, message or input
item objects, content parts/blocks and their source objects, tool declarations,
tool calls/results, `tool_choice`, text/response-format objects, reasoning
option/item objects, and system/result content envelopes. Messages `metadata`
is protocol-owned and names only `user_id`: a known value keeps its validation
and safety-identifier mapping, while an unknown sibling is dropped and reported
as `/metadata/<name>`. Chat and Responses `metadata`, and Responses
`client_metadata`, stay opaque and free-form. Chat message paths are collected
from the caller's array before tool-result images are moved into the synthetic
user message, so a pointer still names the original message and content-part
positions.
Opaque values are not inspected or rewritten: tool argument strings, tool
schema and property names, Chat/Responses free-form `metadata` and
`client_metadata`, Messages `context_management.edits` members, retained
document/format schema values and existing `prompt_cache_options` handling keep
their prior behavior.

The details are available without changing `decode_request`'s signature:
`RequestIr::unknown_fields()` returns the sorted paths. A successful
`ConvertedRequest` and `PublicRequestOutcome` also carry `unknown_fields`, and
`RequestLosses::count(RequestLoss::UnknownField)` matches their length. A
`RequestView` that contains an unknown member uses the canonical fallback
(`direct = false`); its bytes, errors, loss count and paths match the canonical
conversion. A clean request keeps its former direct lane and the frozen C2
allocation budgets.

For Chat, Responses and Messages, explicit semantic refusals are unchanged:
Chat `web_search_options`, `n` other than one and invalid recognized
`stream_options` values; Responses `previous_response_id`, `conversation`,
`prompt`, `item_reference`, stateful `background`/`store`/`include` rules and
non-empty `stream_options`; known cross-protocol names such as Chat `input` or
Responses `max_tokens`; known media sources such as Responses `file_id`; and
known multimodal or server-tool variants. An unknown item, content or tool
discriminator is instead skipped when a usable sibling remains; when none
remains, the request fails once with one fixed category and schema position.
Malformed known types, duplicate-key checks and existing limits are likewise
not relaxed.

The same-wire Responses raw passthrough keeps every known field byte-for-byte
and adds `passthrough_responses_with_report`, which strips only unknown
top-level names and returns their paths. It does not re-encode nested history,
so nested unknown siblings stay raw on that path; the canonical conversion is
the path that reports and removes them. `passthrough_responses` returns the
same sanitized body without the report.

Gemini and Ollama request decoding now follows the same unknown-member, null
and future-enum rule through `tests/request_tolerance_gemini_ollama.rs`. Go/Core
paths and the C ABI are not changed here. A Gemini media part keeps its explicit
member validation, and Ollama builtin tools and images stay refusals, as listed
above.

Verified on 2026-12-09 with:

```sh
cargo +1.94.0 test -p sluice-protocol --test c4b_unknown_fields --locked --offline
cargo +1.94.0 test -p sluice-protocol --test allocation_budget --locked --offline
cargo +1.94.0 clippy -p sluice-protocol --all-targets --locked --offline -- -D warnings
```

Result: twelve C4b tests and the full allocation-budget suite passed, with
clippy clean.

Gemini and Ollama request tolerance was added on 2026-12-16 and verified with:

```sh
cargo +1.94.0 test -p sluice-protocol --test request_tolerance_gemini_ollama --locked --offline
cargo +1.94.0 test -p sluice-protocol --locked --offline
cargo +1.94.0 clippy -p sluice-protocol --all-targets --locked --offline -- -D warnings
```

Result: the ten new Gemini/Ollama request tolerance tests passed, the full
`sluice-protocol` test suite passed with no failures, and clippy was clean.

## Public view direct coverage

`public_view_matches_the_canonical_oracle` builds one `RequestView` per accepted
fixture and prepares both other conversation protocols from it. For every
canonical-accepted target conversion, the view must prepare successfully, its
`PublicRequestOutcome::direct` bit must match the lane pinned by the fixture,
the dropped-hint and loss metadata must equal the canonical result, and the
encoded JSON value must equal the canonical value. For a canonical target
refusal, `view.prepare` must return the same typed error; falling back must
never turn a refused source into a success. The view is built from an already
parsed `RequestSnapshot`; snapshot parsing is the caller's existing one-time
cost and is outside this direct check.

The canonical side is the owned equivalent: it decodes into `RequestIr`, applies
target policy and encodes through the value fallback. The public side is the
borrowed direct plan. Both must produce the same bytes and the same counted
losses, including the new drop categories.

Verified on 2026-12-08 with:

```sh
cargo +1.94.0 test -p sluice-protocol --test request_client_shapes --locked --offline
```

Result: six tests passed, zero failed, zero ignored
(`canonical_client_shapes_match_the_pinned_oracle`,
`refused_sources_never_convert_successfully`,
`chat_json_schema_round_trips_through_the_flat_responses_shape`,
`namespace_tools_flatten_to_one_reversible_alias`,
`public_view_matches_the_canonical_oracle` and
`every_required_client_group_is_represented`).

Each accepted fixture pins its lane in the test. Every accepted target
conversion is direct except the six target conversions below; those stay on the
canonical fallback because the borrowed compact path does not cover the shape,
and the fallback must equal the owned bytes and counts.

| Fixture (source) | Fallback targets | Practical reason |
| --- | --- | --- |
| `codex/text-json-schema` (Responses) | Chat, Messages | The compact Responses reader accepts only `text.format` `type:"text"` or `"json_object"`; the flat JSON-schema spelling (`name`/`schema`/`strict` beside `type`) has no borrowed reader or writer. |
| `codex/namespace-tool` (Responses) | Chat, Messages | Namespace flattening is canonical-only: the compact reader rejects a `namespace` tool wrapper, because the reversible `namespace__name` alias map has one authority. |
| `codex/namespace-custom-child` (Responses) | Chat | Custom-tool schema construction, the fixed input wrapper and the format hint count are canonical-only; the borrowed reader falls back so the reversible alias map and custom kind have one authority. |
| `openai-node/json-schema` (Chat) | Messages | The compact Chat -> Messages writer rejects every non-text `response_format`; it has no JSON-schema spelling for `output_config.format`. |

Messages-source C2 shapes, and the Responses-source `codex/compaction-input-item`
and prompt-cache lanes, take the borrowed direct writer for this Rust
conversion. The compaction row is cross-wire only: on a same-issuer Responses
target the Go gateway still forwards a sealed compaction item as raw bytes and
strips it only when the target cannot decrypt the history. Accepted Chat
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
| `codex/input-item-reference` | input item `item_reference` | field-shaped `item_reference` on invalid admission; server-state reference |
| `codex/top-level-item-reference` | top-level `item_reference` | field-shaped `item_reference` on invalid admission; server-state reference |
| `openai-node/web-search-options` | top-level `web_search_options` | field-shaped `web_search_options`; semantic tool has no conversion |

There is no official namespace input item. Earlier synthetic rows for
`codex/namespace-input-item` are removed rather than pinned as a client shape;
the decoder still refuses such an item with a field-shaped `input` refusal, but
the conformance table does not claim it as official.

## Result and remaining coverage

Verified here:

- the canonical oracle passes for all fixtures above;
- source acceptance and admission categories are exact;
- accepted sources are converted to both other conversation protocols, with
  target-only unsupported combinations separated from invalid sources;
- every counted drop category is pinned by an exact count on both the canonical
  and public paths;
- the public view accepts every accepted source, refuses every refused source,
  and every accepted target conversion in this fixture set equals the canonical
  value with the pinned direct/fallback lane and exact counts.

Not covered or not claimed here:

- the fixture set does not cover Gemini or Ollama targets, or every
  Claude Code, Codex or SDK release, wrapper option or model variant;
- the `cache_control`, `tool_error`, `compaction`, `prompt_cache_options` and
  `prompt_cache_retention` drops are counted observations, not lossless
  conversions;
- only the documented `output_config.format` JSON-schema shape is covered:
  `type:"json_schema"` plus `schema`; Chat/Responses names and strict flags are
  omitted rather than reinterpreted on the Anthropic wire;
- namespace flattening covers function children, custom children and history
  calls; a custom child's grammar or text format is a counted hint drop, and
  the custom item kind is restored only on a Responses target;
- `item_reference` and `web_search_options` remain refusals;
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

Expected: six tests pass (`canonical_client_shapes_match_the_pinned_oracle`,
`refused_sources_never_convert_successfully`,
`chat_json_schema_round_trips_through_the_flat_responses_shape`,
`namespace_tools_flatten_to_one_reversible_alias`,
`public_view_matches_the_canonical_oracle` and
`every_required_client_group_is_represented`).
