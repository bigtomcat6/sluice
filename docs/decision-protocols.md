# Decision protocol conformance

This is the offline wire contract for four decision APIs. It is not a claim
that Core ships the conversions. Existing System One native behavior remains
unchanged. Decisions are one JSON request and one complete JSON result, not
chat, generated text, SSE, or tool execution. No chat/decision conversion is
part of this contract.

## Protocols and transport

| ID | API | POST path | Outbound target credential | Published source |
| --- | --- | --- | --- | --- |
| `system-one` | TypeSafe System One | `/v1/systemone` | `Authorization: Bearer …` | [System One OpenAPI][system] |
| `openai-decisions` | OpenAI Decisions | `/v1/decisions` | `Authorization: Bearer …` | [Guide][openai-guide], [create reference][openai-api] |
| `gemini-decisions` | Gemini Decisions (beta) | `/v1beta/decisions` | `x-goog-api-key` | [Guide][gemini-guide], [response models][gemini-api], [create reference][gemini-create] |
| `openrouter-decisions` | OpenRouter Decisions (alpha) | `/api/alpha/decisions` | `Authorization: Bearer …` | [Guide][or-guide], [schema][or-schema], [create OpenAPI][or-api] |

Paths are the vendor wire paths, not a requirement to append a second version
segment to a configured base. Send `Content-Type: application/json` and
`Accept: application/json` for the JSON profile. Build authentication anew for
that target; never forward an ingress credential, cookie, session header, or
other vendor's credential carrier. TypeSafe's `TypeSafe-Danger-Zone-Images` and
`TypeSafe-Danger-Zone-Long-Context` are explicit `true` opt-ins, not credentials
or a general header-forwarding rule. An adapter must not enable either merely
because a client supplied a lookalike header. Preserve explicit long-context
semantics or reject the conversion. Existing Core does not accept TypeSafe
`assets`, `box`, or multipart as part of its native text profile; the published
vendor surface is broader. Cloudflare's System One transport envelope is not a
fifth decision protocol and is out of scope here.

## Request fields

| Meaning | System One | OpenAI | Gemini | OpenRouter |
| --- | --- | --- | --- | --- |
| Model | `model` name/alias | `model`; currently `gpt-6-luna` | `model`; `gemini-decision-1` | `model` slug; feature support varies by actual provider/model |
| Shared evidence | `state`: string, object, array | `input`: string or ordered message/call/output items | `input`: string, content block or block array | `state`: string, object, array; typed media parts and `assets` are capability-dependent |
| Questions | `questions` map | ordered `questions` array with `name` | `questions` map | `questions` map |
| Instructions | `instructions`: string, object, array, nullable/optional where allowed | string or ordered typed instruction parts, including text, images and `input_json` | string or text blocks only | string, object, array, nullable/optional where allowed |
| Binary | `type: noul`, optional `criteria.true` and `.false` contextual guidance | `type: predicate`, no separate criteria | `type: noul`, optional `criteria.true_description` and `.false_description` (strings) | `type: noul`, optional `criteria.true` and `.false` contextual guidance |
| Choice | `type: choice`, `criteria` map, 1–255; string/object/array/null descriptions | `type: choice`, `choices[]` with unique `value` (string **or boolean**) and optional `description`, 2–255 | `type: choice`, string descriptions in `criteria` map, 2–255; empty description means use the option ID | `type: choice`, `criteria` map with string/object/array/null descriptions; target can impose tighter limits |
| Score | `type: score`, ordered `criteria` array of 1–10 strings/objects/arrays | `type: score`, ordered `levels[]` of `label` plus optional `description`, 2–10 | `type: score`, ordered `criteria` array of 2–255 non-empty strings | `type: score`, ordered `criteria` array of strings/objects/arrays, at least one; target can impose tighter limits |
| Native-only controls | `assets`, image/long-context headers; multipart named `request` plus named images | `prompt_cache_key`, `prompt_cache_options` (`mode`, `ttl`), per-input-part `prompt_cache_breakpoint`, `safety_identifier` | No Decisions context-cache control; `resolution` and document `processing` are media controls | `provider`, `session_id`, `trace`, `user`; `assets` and typed media when supported |

### Cross-wire admission

- Resolve the wire model from the selected route, not from a body override or
  upstream host in the input. Validate the complete request against the selected
  target before sending it. For cross-wire names use 1–64 ASCII characters
  `[A-Za-z0-9_-]`; require unique, non-null OpenAI question names even though its
  native API permits unnamed questions. Reject duplicate JSON keys before
  collapsing maps, including escaped spellings of the same key, and duplicate
  array names/typed values before building any map. Never trim, rename,
  lowercase, or invent a name. Enforce both source and target limits: OpenAI
  1–400 questions; Gemini 1–1,000, with option IDs 1–128 characters and at most
  512 UTF-8 bytes, no control characters, edge spaces or non-ASCII spaces.
  Use the published model-specific limits for OpenRouter.
- Text maps to text. One plain user text item or text block may map to the
  identical string; preserve sequence and significant whitespace. TypeSafe and
  OpenRouter can exchange an unambiguous opaque object `state`. For other
  structured values use only a registered, type-preserving mapping: a plain
  object `state` and a sole OpenAI user `input_json.data` object can map for
  TypeSafe/OpenRouter if no controls, history or media are present and both
  limits are met. Do not infer typed input from a string that looks like JSON.
  Do not stringify native structured input to meet Gemini's text input schema;
  a caller may supply serialized text explicitly. Do not guess whether an
  arbitrary `state` array contains media parts, history, or plain JSON.
- The common instruction form is a non-empty string. Do not stringify an
  instruction object, implicitly concatenate multiple ordered parts, strip
  native media, or substitute a question name for omitted instructions.
  TypeSafe/OpenRouter structured instructions or criteria may pass only between
  those two and only when the target advertises and accepts them.
- Binary criteria describe what counts as yes/no; they are not output labels.
  Preserve them on the TypeSafe/OpenRouter leg. Map reversibly: TypeSafe/OpenRouter
  textual `criteria.true` / `.false` ↔ Gemini `criteria.true_description` / `.false_description`
  (optional strings, never forbidden). Do not append guidance to `instructions` or
  replace it with two choices; do not stringify structured guidance. Refuse
  non-string guidance when targeting OpenAI or Gemini; do not append it to `instructions`
  or replace it with two choices. In the other direction a predicate becomes `noul`
  without invented criteria. Structured guidance (object/array values) has no
  string destination: reject it on the TypeSafe/OpenRouter leg when targeting
  Gemini.
- For portable choice, map string option IDs and matching string descriptions
  without rewriting. For map → array order options by UTF-8 bytes; for array
  → map require that option order is immaterial (use the same order on the
  portable profile). No boolean → string coercion even if `true` is the only
  apparent match. An omitted or null description is portable only where the
  destination documents the same key-only meaning; don't treat a missing
  description as missing criteria. Validate all descriptions and IDs before
  assembly. Gemini sorts keys by UTF-8 bytes; ties may therefore differ from
  another model's native evaluation and are not recomputed on relay.
- Score level order is semantic. Use the exact ordered text of each plain map
  rubric entry as its OpenAI `label`, with no invented description. Reverse only
  for non-empty, unambiguous labels with no separate description. Don't flatten
  label-plus-description or structured rubric entries into a lossy string.
  Zero-based levels are not option names and must never be reordered.
- OpenAI conversation history includes role, sequence, message content, and
  assistant refusals. Function calls carry JSON **text** `arguments`, `call_id`,
  `name` and optional `id`, `namespace`, `status`; custom calls use string
  `input`. Function/custom outputs carry their matching `call_id`, text or
  permitted typed parts, and optional native metadata. These are evidence, not
  tool requests to run. No peer decision wire offers these typed items. Reject
  history, calls/outputs, role or item metadata that cannot be represented, and
  structured `input_json` outside the explicit object mapping. OpenAI's JSON
  part has documented limits (32 levels, 10,000 values, 256 KiB compact JSON);
  inside a user message the guide and create schema differ on array breadth, so
  don't supply an array conversion by inference.
- Reject explicit cache key, options, TTL, or content breakpoints and safety
  identifiers on other wires; implicit vendor caching is not something an
  adapter can promise. Reject OpenRouter `provider`, `trace`, `session_id`, and
  `user` when targeting other wires. Don't recast them as tool arguments,
  user content, headers, or general metadata. Unknown semantic fields,
  conversation-only fields, and any wire `stream` field are not portable.

### Media and capability checks

| Wire | Representation | Boundaries |
| --- | --- | --- |
| TypeSafe | `assets.<key>`: `type: image`, `format: png/jpg/jpeg` and bare `data_base64` (or `part` for multipart) | Placeholder in state/question value; vision model plus `TypeSafe-Danger-Zone-Images: true` for assets or `box`. Not supported by the existing Core native text profile. |
| OpenAI | `input_image.image_url` in shared user evidence, supported tool outputs, or question parts; public HTTP(S) URL or inline data URL; optional `detail` | Only image media. Typed roles, `detail`, question-local images, and cache marks must not be dropped. |
| Gemini | `type: image/audio/video/document`, `mime_type`, `data` (base64) or `uri`; optional `resolution` and document `processing` | Images: png/jpeg/webp/heic/heif/gif/bmp/tiff. Audio and video have explicit MIME allowlists in the guide. Document: `application/pdf`. Public/signed HTTPS or Files API URI, no YouTube or `gs://`. No media in question instructions. |
| OpenRouter | `state` parts `image_url`, `input_audio`, `video_url`, `file`, or placeholder-based `assets` (`format: png/jpg/jpeg`, padded `data_base64`, optional `type: image`) | Verify provider/model modality and placement. `box` supported on TypeSafe Jev endpoints only. Assets must be referenced in an accepted string value; object keys and media metadata like filenames are not placements. |

The initial cross-wire image profile is a single inline PNG or JPEG in shared
input: a sole placeholder occupying the whole `state` string with one matching
asset, or the equivalent sole image part. Use `image/png` for `png` and
`image/jpeg` for `jpg` or `jpeg`; verify that MIME, extension-derived format
and the decoded bytes agree. Preserve bytes; use a data URL for OpenAI/a
compatible OpenRouter image part and bare base64 for Gemini or a TypeSafe
asset. A synthesized placeholder is internal to the outbound body and is
never substituted into unrelated text. Any TypeSafe target must independently
allow JSON assets and its image opt-in. Don't fetch URLs, sniff a replacement
MIME, inline a remote resource, transcode audio/video/PDF, remap multipart, or
ignore unsupported modality/placement/resolution/detail controls. Reject if
any required capability is absent or unknown. The offline `jev-preview` image
cases model an explicitly image-enabled target, as in the TypeSafe OpenAPI
example; the model string alone is not a production permission. Only TypeSafe ↔ OpenRouter can
express `box`; require a compatible vision endpoint and a lossless supported
image placement. Feature support is per target, not inferred from vendor name.

## Response fields

A cross-wire response is checked against the original questions before
anything is committed. Reject duplicate, missing, unknown, or mistyped
answers; a documented, named refusal is not a missing answer. For map → array,
use the original OpenAI ingress question order, not the upstream map iteration
order. For array → map, check exact names and expected order before dropping the
array wrapper. Keep numeric values, exact IDs, and score indices; don't round,
clamp, renormalize, pick a new winner, or turn an absent field into zero.

| Meaning | System One | OpenAI | Gemini | OpenRouter |
| --- | --- | --- | --- | --- |
| Answer correlation | keyed `answers` map | ordered `answers[]`, `name` | keyed `answers` map | keyed `answers` map |
| Binary | `type: noul`, `noul` in `[0,1]` | `type: predicate`, `probability` | `type: noul`, `noul` in `[0.01,0.99]`, mandatory `confidence` | `type: noul`, `noul`, optional `confidence` |
| Choice | string `choice`, `confidence`, `probabilities` map | typed `choice`, `confidence`, `probabilities[]` of `value`, `probability` | string `choice`, `confidence`, `probabilities` map | string `choice`; `confidence` and probability map may be absent |
| Score | `score`, `confidence`, `probabilities` and `legend` keyed by decimal zero-based index | `score`, `confidence`, `probabilities[]` of integer `value`, `label`, `probability` | `score`, `confidence`, `probabilities` and `legend` keyed by decimal zero-based index | `score`; `confidence`, index-keyed `probabilities` and `legend` may be absent |
| Box | normalized `box` edges `top`, `bottom`, `left`, `right` and nullable `confidence` | none | none | same normalized edges, optional numeric `confidence` |
| Individual refusal | no documented answer type | `{ "name": …, "type": "refusal" }` | no documented answer type | keyed `{ "type": "refusal" }` |
| Response metadata | returned `model` may differ from alias | returned `model` | create response does not expose `model`; request-level `prompt_feedback` | returned `model`; optional `id`, `provider`, and typed URL `annotations` |
| Usage | `input_tokens`, `output_tokens` | `input_tokens`, `output_tokens`, `total_tokens`; `input_tokens_details.{cached_tokens,cache_write_tokens}`, `output_tokens_details.reasoning_tokens` | `total_input_tokens`, `total_output_tokens`, `total_tokens`; `initial_input_tokens`, `total_cached_tokens`, `total_tool_use_tokens`, `total_thought_tokens`, modality breakdowns and grounding counts in the shared schema | `input_tokens`, `output_tokens`; optional `input_tokens_details.cached_tokens`, `cost`, `is_byok`, `cost_details` |

- Map binary probabilities directly. Gemini requires a confidence equal to
  `max(noul, 1 - noul)` and, for choice/score, the top outcome's probability.
  Calculate binary confidence only by that documented identity; when a source
  supplies confidence and the destination assigns a different meaning, require
  compatibility or reject. A Gemini-style redundant binary confidence need
  not be emitted on a wire with only a probability. An independently supplied
  binary confidence with no equivalent slot is not silently discarded. Keep
  choice probabilities tied to their exact option IDs and score probabilities
  tied to their exact indices. Merge/split score `legend` entries and `label`
  without inventing missing levels; reject a missing required distribution,
  confidence or legend, incomplete key sets, unsupported boolean winners, or
  ambiguous labels. `null` box confidence maps to omission on OpenRouter;
  missing OpenRouter box confidence maps to documented `null` on System One.
- Map named refusal **only** between OpenAI and OpenRouter, preserving other
  answers. If an individual refusal cannot be represented, fail the whole
  response as blocked. Do not turn a request-level safety block into a set of
  individual refusals, or either refusal into a negative probability/winner.
- Preserve a supplied upstream model in a client slot that represents serving
  model; omit it on Gemini. For Gemini upstream, a required model on another
  wire may use the configured Gemini serving model only when it is the exact
  pinned model at the selected endpoint, not a public alias or an inferred
  revision. Otherwise fail adaptation. Do not put routing IDs, citation data,
  traces, payload arguments, or provider metadata into answer fields.
- Translate only usage counters with equivalent meanings. Cache reads/writes
  are subsets of input for OpenAI, never add them to input; Gemini's no-cache
  feature statement is not a wire observation of a zero cache counter. Keep
  actual zeroes, including documented explicit Gemini zero output. The Gemini
  shared response schema lists cache accounting, but native Decisions does
  not offer context caching: do not inject another provider’s cache counters
  into that wire. On cross-wire responses omit unsupported counters instead of
  emitting guessed zeros, totals, modality splits, or custom extension fields.
  Fail adaptation rather than fill a required destination counter with a guessed
  value; do not derive total from input plus output where the native total also
  includes unobserved internal tokens. Observed OpenRouter `id`, `provider`,
  and `usage.cost` have no foreign slot: do not drop any of them silently; fail
  adaptation when one is present on another wire. Gemini cannot advertise a
  nonzero output counter (its documented Decisions usage example reports
  `total_output_tokens: 0`); fail adaptation rather than replace it with zero.
  With a reported zero output count, an unreported Gemini `total_tokens` is
  omitted because that field is optional.

  An OpenAI Decisions client is the one exception to the omission rules above.
  Its result requires `model`, `total_tokens`,
  `input_tokens_details.cached_tokens`,
  `input_tokens_details.cache_write_tokens` and
  `output_tokens_details.reasoning_tokens`, which the other wires report only in
  part or not at all. Refusing the pair would shut an OpenAI client out of every
  other upstream, and failing after the send would discard a paid answer, so the
  gateway fills these slots:

  | Slot | Value when the upstream does not report it |
  | --- | --- |
  | `total_tokens` | `input_tokens` plus `output_tokens`; a reported total always wins |
  | cached, cache-write and reasoning counters | `0` |
  | `model` (Gemini only) | the upstream model that was requested |

  OpenRouter `id`, `provider`, `annotations` and `usage.cost`, and a binary
  `confidence`, have no OpenAI slot and are left out. Score `label` values come
  from the levels in the client's own request, because the other wires key a
  distribution by level index only.

  The filled zeros exist only in the client's body. The usage handed to the
  gateway for accounting keeps those counters absent. A reply without
  `input_tokens` or `output_tokens` still fails with `502` `upstream_failed`
  naming the field, and a missing distribution or confidence is never invented.
  The same-wire OpenAI reply is copied unchanged.

- Between equal wires a question `type` this gateway does not know is forwarded
  with all its settings, and its answer is returned without being read; the
  upstream decides whether it serves the type. The other questions in the request
  keep their checks. Between different wires an unknown type has no defined
  mapping and is rejected before sending, naming the question.

## Directed pair matrix

Rows are client ingress → upstream. A row first applies request preflight,
then a response representability check on the upstream answer. The common
subset is shared text and named predicate/noul, string choice and plain score;
this is not a guarantee of identical model judgments or fully translatable
usage.

| Ingress → upstream | Request | Response and notable refusal boundary |
| --- | --- | --- |
| System One → OpenAI | `state` → `input`, map → array with names sorted by UTF-8 bytes, `noul` → `predicate`; reject binary criteria or box | array → map, drop unsupported usage counters; refusal has no System One answer form |
| System One → Gemini | `state` → `input`, keyed questions; text-only instructions, map textual binary guidance to `true_description`/`false_description`, no box | map → map, map usage names, check pinned serving model; Gemini safety is request-level |
| System One → OpenRouter | keep keyed request; structured guidance/box only with explicit compatible target capability | keep keyed answers; map usage, check mandatory System One fields; refusal is unrepresentable |
| OpenAI → System One | `input` → `state`, array → keyed questions, `predicate` → `noul`; reject unnamed questions, boolean choices, level descriptions, history and cache or safety controls | map → array in question order; labels from the request; fill the total and unreported counters |
| OpenAI → Gemini | `input` → `input`, array → keyed questions, `predicate` → `noul`; same refusals, and text-only shared input unless images are supported | map → array in question order; name the requested model; fill the unreported counters |
| OpenAI → OpenRouter | `input` → `state`, array → keyed questions, `predicate` → `noul`; same refusals as System One | map → array in question order; drop OpenRouter metadata; fill the total and unreported counters; map a named refusal |
| Gemini → System One | `input` → `state`, keyed questions; map `true_description`/`false_description` to textual `criteria.true`/`.false`; reject Gemini-only media/options or unsupported rubric width | map → map; validate Gemini probability range and confidence semantics; use Gemini usage names |
| Gemini → OpenAI | `input` → `input`, map → sorted array; only supported portable evidence/modality; reject binary guidance (predicate has no criteria) | array → map; reject any individual refusal; map only equivalent usage counters |
| Gemini → OpenRouter | `input` → `state`, keyed questions; map `true_description`/`false_description` to textual `criteria.true`/`.false`; media only with explicit matching capability | map → map; reject per-question refusal; validate Gemini range/confidence and required fields |
| OpenRouter → System One | keep `state`/questions; reject routing/trace/user metadata and unsupported assets/box | map → map; map supported counters; validate OpenRouter endpoint capabilities on ingress |
| OpenRouter → OpenAI | `state` → `input`, map → sorted array; reject structured criteria, binary guidance, box and routing metadata | array → map, including named refusal; omit usage with no OpenRouter slot |
| OpenRouter → Gemini | `state` → `input`, keyed questions; map textual binary guidance to `true_description`/`false_description`; no box or provider routing | map → map, check pinned serving model; Gemini safety stays a request-level failure |

Same-wire checks do not apply cross-wire projection to supported native fields.
Existing System One accepts flat decision JSON and relays the validated raw
answer, including safe opaque JSON members; its runtime tests cover raw
number preservation and sanitized errors. The table is a conversion contract,
not a request to change those native tests or semantics.

## Errors and preflight

| Origin | Documented upstream shape / interpretation |
| --- | --- |
| System One | `400` with `detail` string or object; `422` with `detail[]` of validation entries. These are vendor replies, not the router's System One `error` envelope. Other statuses need no assumed body. |
| OpenAI | The Decisions create reference documents the successful answer/refusal envelope, not a Decisions-specific non-2xx body. Classify other outcomes by HTTP status and only an independently documented error shape; do not copy a Chat/Responses stub into a Decisions fixture. |
| Gemini | The guide documents HTTP `400` with `error.code` and `error.message`; codes include `safety`, `prohibited_content`, `blocklist`, `image_safety`, `content_blocked`. Independently, the create reference documents `prompt_feedback.block_reason` (`safety`, `other`, `blocklist`, `prohibited_content`, `image_safety`) and optional `block_reason_message`, with no answers after blocking. Recognize both; the reference does not specify a separate status for the latter body. Do not use Chat Gemini's `finishReason` or invent a `refusal` answer. |
| OpenRouter | Documented non-2xx JSON `error` has integer `code` and `message`, with optional `metadata`; outer `openrouter_metadata` may be present. The HTTP status remains authoritative. A per-question `refusal` belongs to a successful response, not this envelope. |

Reject malformed requests and lossy/unsupported mappings locally: `400`, zero
sends, with a stable `invalid_body`, `invalid_json`, or `unsupported_feature`
code as applicable. A malformed/unrepresentable upstream success is a
sanitized `502` (`upstream_failed`). A documented safety block, or an
individual refusal with no client representation, is `400` (`content_blocked`),
never a valid answer batch.

Every local refusal may carry a public diagnostic in the client error message.
It uses a one-based question ordinal in the order parsed by the codec, the
fixed field vocabulary and the exact limit or constraint, for example
`question 1 field "choices" must have 2-255 entries (got 1)`.
It never repeats a request value, a client or configured question name, an
upstream answer name, vendor text, credentials or payload bytes. The codec
exposes it as `CodecError.diagnostic`; the FFI returns it in the existing
`SluiceOutput.data`/`len` pair on a non-200 outcome (the struct layout and ABI
version are unchanged), and Core renders it in the inbound protocol's error
envelope. A response-time usage omission names the missing documented field,
for example `upstream response is missing required usage field
"output_tokens" for openai-decisions`. Cross-wire upstream rejections use `upstream_failed`
with the eligible HTTP status; native System One retains its local mapping
(422 → `upstream_rejected`, as its runtime tests record). Record an actual
upstream rejection's status independently of any body; preserve allowed HTTP
status/retry metadata, and do not echo vendor error text, details, request
evidence, headers, or credentials. The fixture error codes refer to the
adapter's stable outcome, not a guessed native JSON error envelope for every
client.

## Fixture layout and format 2

Use [the shared corpus](protocol-conformance.md) and the adjacent
[decision source index](../testdata/conformance/README.md). The common fixture
header and layout are unchanged. Use format 1 for requests and ordinary HTTP
errors, including new protocol IDs while Go defers them. A format-1 decision
response error may add `expect.error_message` to assert the exact public
diagnostic. `stream: false` is a fixture property, not a field to inject into
the vendor body. Exact-ID Go skips record missing replay support, not passing
vendor or conversion tests.

Format 2 is restricted to two non-streaming assertions:

- **`kind: response`:** same fields as format 1 except use `expect.body` (a
  JSON object) in place of `expect.response`, with `expect.status` and
  `expect.content_type`. Compare full client JSON structurally: exact object
  member sets, ordered arrays, same JSON types, and lossless numeric value
  comparison. No omitted fields are wildcards and no generated values may be
  silently normalized. `upstream_body` is still raw wire text.
- **`kind: error`, preflight:** retain `upstream`, `client`, `upstream_model`,
  `stream: false`, and `client_body`, omit `upstream_status` and
  `upstream_body`; require `expect.status`, `expect.error_code`, and
  `expect.upstream_sends: 0`. An optional `expect.error_message` asserts the
  exact public diagnostic rendered in the client envelope. The harness must
  observe no upstream send, not simulate one with status 0. `client_body` is a
  JSON object, or a JSON string whose decoded bytes are the raw request body
  when testing ill-formed or duplicate-key JSON. The string itself must not be
  sent as a JSON value.

A format-2 runner must strictly validate the case shape and reject unknown
fields. Keep new fields out of format 1; defer cases by exact ID until a
runner supports the requisite wire and assertion, and remove the corresponding
skip in the change that adds replay support.

The Rust runner grants no target capability by default. Its only grants are
exact fixture-ID entries in
`testdata/conformance/setup/decision-routes.json`; format-2 bodies compare as the
complete exact JSON value. [The shared corpus document](protocol-conformance.md)
defines that manifest schema, the exact numeric comparison and the preflight
send accounting.

## Core integration and rollback

Core links the decision codecs through one cgo static library. The four IDs are
the exact strings `system-one`, `openai-decisions`, `gemini-decisions` and
`openrouter-decisions` in routing documents, inbound paths, control responses
and CLI output. The inbound paths are `/v1/systemone`, `/v1/decisions`,
`/v1beta/decisions` and `/api/alpha/decisions`. A configured base carries its
own version segment: Core appends `/systemone`, `/decisions`, `/decisions` or
`/alpha/decisions` respectively, so the standard bases are `…/v1`, `…/v1`,
`…/v1beta` and `…/api`.

Target capabilities are never inferred in production: no model alias, host,
header or body field authorizes images, structured state or box questions. The
only grants are exact test entries passed by the conformance harness. The
same-wire System One path remains the existing native Go profile; every other
decision pair, including the three new same-wire protocols, goes through
`translate_request`, `translate_response` and `translate_error`.

Opting in is explicit in Core/CLI code; there is no feature flag or automatic
migration, and Core never adds an ID while reading an older document. An older
GUI build does not know the three new IDs and will reject a document that names
them; that is expected until the follow-up GUI task ships. Downgrading to a Core
without this support requires removing those IDs with the new Core first, or
restoring a pre-opt-in copy of the routing document. If a future protocol ID
would need a routing-document version bump or a one-way migration, stop and ask
before changing the document format.

[system]: https://docs.typesafe.ai/api/system-one.md
[openai-guide]: https://developers.openai.com/api/docs/guides/decisions.md
[openai-api]: https://developers.openai.com/api/reference/resources/decisions/methods/create
[gemini-api]: https://aistudio.google.com/api-reference/decisions.md
[gemini-create]: https://aistudio.google.com/api-reference/decisions/create-decision.md
[gemini-guide]: https://aistudio.google.com/docs/decisions-api
[or-guide]: https://openrouter.ai/docs/guides/features/decisions.md
[or-schema]: https://openrouter.ai/docs/guides/features/decisions-schema.md
[or-api]: https://openrouter.ai/docs/api/api-reference/alphadecisions/submit-a-decisions-request.md
