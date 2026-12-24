# Decision fixture sources

See [Decision protocol conformance](../../docs/decision-protocols.md) for the
field mappings, reject policy and format-2 shapes, and [Protocol conformance
fixtures](../../docs/protocol-conformance.md) for shared layout and replay.

| Fixture family | Official documentation |
| --- | --- |
| `system-one` | [TypeSafe OpenAPI][system] |
| `openai-decisions` | [OpenAI guide][openai-guide] and [create reference][openai-api] |
| `gemini-decisions` | [Gemini guide][gemini-guide], [response models][gemini-api], [create reference][gemini-create] |
| `openrouter-decisions` | [OpenRouter guide][or-guide], [schema][or-schema], [create OpenAPI][or-api] |

For `request-decision-<client>-to-<upstream>-*`, the two IDs identify the
request sources; for `response-decision-<upstream>-to-<client>-*` and
`error-decision-<upstream>-to-<client>-*`, they identify the reverse wire
path. `same` marks native fixtures. Format-2 preflight fixtures name the client
and selected target in their JSON; they have no vendor response by design,
whatever their ID prefix.

## Per-ID source index

Each row names the official document that anchors the fixture's vendor shape.
Cross-wire expectations are independently written conversions of those shapes;
where a reference gives only a partial example, the offline envelope combines
documented fields and is not presented as a verbatim vendor response.

### Request fixtures

| Fixture ID | Source |
| --- | --- |
| `request-decision-gemini-decisions-to-openai-decisions-inline-png` | [Gemini create][gemini-create] image input; [OpenAI create][openai-api] `input_image` |
| `request-decision-gemini-decisions-to-openai-decisions-text` | [Gemini create][gemini-create]; [OpenAI create][openai-api] |
| `request-decision-gemini-decisions-to-openrouter-decisions-binary-criteria` | [Gemini create][gemini-create] `true_description`/`false_description`; [OpenRouter schema][or-schema] `criteria` |
| `request-decision-gemini-decisions-to-openrouter-decisions-text` | [Gemini create][gemini-create]; [OpenRouter schema][or-schema] |
| `request-decision-gemini-decisions-to-system-one-inline-png` | [Gemini create][gemini-create] image input; [TypeSafe OpenAPI][system] assets and image opt-in |
| `request-decision-gemini-decisions-to-system-one-text` | [Gemini create][gemini-create]; [TypeSafe OpenAPI][system] |
| `request-decision-openrouter-decisions-to-gemini-decisions-binary-criteria` | [OpenRouter schema][or-schema] `criteria`; [Gemini create][gemini-create] `true_description`/`false_description` |
| `request-decision-openrouter-decisions-to-gemini-decisions-text` | [OpenRouter schema][or-schema]; [Gemini create][gemini-create] |
| `request-decision-openrouter-decisions-to-openai-decisions-text` | [OpenRouter schema][or-schema]; [OpenAI create][openai-api] |
| `request-decision-openrouter-decisions-to-system-one-binary-criteria` | [OpenRouter schema][or-schema]; [TypeSafe OpenAPI][system] |
| `request-decision-openrouter-decisions-to-system-one-text` | [OpenRouter schema][or-schema]; [TypeSafe OpenAPI][system] |
| `request-decision-same-gemini-decisions-text` | [Gemini create][gemini-create] |
| `request-decision-same-openai-decisions-history-cache` | [OpenAI guide][openai-guide] typed history, `input_json` and caching; [OpenAI create][openai-api] |
| `request-decision-same-openai-decisions-instruction-input-json` | [OpenAI create][openai-api] question instructions |
| `request-decision-same-openai-decisions-text` | [OpenAI create][openai-api] |
| `request-decision-same-openrouter-decisions-text` | [OpenRouter schema][or-schema] |
| `request-decision-same-system-one-text` | [TypeSafe OpenAPI][system] |
| `request-decision-system-one-to-gemini-decisions-text` | [TypeSafe OpenAPI][system]; [Gemini create][gemini-create] |
| `request-decision-system-one-to-openai-decisions-input-json` | [TypeSafe OpenAPI][system]; [OpenAI guide][openai-guide] `input_json` |
| `request-decision-system-one-to-openai-decisions-text` | [TypeSafe OpenAPI][system]; [OpenAI create][openai-api] |
| `request-decision-system-one-to-openrouter-decisions-binary-criteria` | [TypeSafe OpenAPI][system]; [OpenRouter schema][or-schema] |
| `request-decision-system-one-to-openrouter-decisions-text` | [TypeSafe OpenAPI][system]; [OpenRouter schema][or-schema] |

### Response fixtures

| Fixture ID | Source |
| --- | --- |
| `response-decision-gemini-decisions-to-openai-decisions-noul` | [Gemini create][gemini-create] noul usage example; [OpenAI create][openai-api] usage |
| `response-decision-gemini-decisions-to-openrouter-decisions-noul` | [Gemini create][gemini-create] noul usage example; [OpenRouter schema][or-schema] |
| `response-decision-gemini-decisions-to-system-one-noul` | [Gemini create][gemini-create] noul usage example; [TypeSafe OpenAPI][system] |
| `response-decision-openai-decisions-to-gemini-decisions-predicate` | [OpenAI create][openai-api] predicate; [Gemini create][gemini-create] |
| `response-decision-openai-decisions-to-openrouter-decisions-predicate` | [OpenAI create][openai-api]; [OpenRouter schema][or-schema] |
| `response-decision-openai-decisions-to-openrouter-decisions-refusal` | [OpenAI create][openai-api] named refusal; [OpenRouter schema][or-schema] |
| `response-decision-openai-decisions-to-system-one-predicate` | [OpenAI create][openai-api]; [TypeSafe OpenAPI][system] |
| `response-decision-openai-decisions-to-system-one-score` | [OpenAI create][openai-api] score example; [TypeSafe OpenAPI][system] |
| `response-decision-openrouter-decisions-to-openai-decisions-mixed` | [OpenRouter schema][or-schema] mixed answers, `id`, `provider`, `usage.cost`; [OpenAI create][openai-api] |
| `response-decision-openrouter-decisions-to-system-one-mixed` | [OpenRouter schema][or-schema] mixed answers; [TypeSafe OpenAPI][system] |
| `response-decision-same-gemini-decisions-noul` | [Gemini create][gemini-create] |
| `response-decision-same-openai-decisions-predicate` | [OpenAI create][openai-api] |
| `response-decision-same-openrouter-decisions-mixed` | [OpenRouter schema][or-schema] |
| `response-decision-same-system-one-choice` | [TypeSafe OpenAPI][system] choice example |
| `response-decision-system-one-to-gemini-decisions-zero-output` | [TypeSafe OpenAPI][system] usage; [Gemini create][gemini-create] zero output and optional total |
| `response-decision-system-one-to-openai-decisions-choice` | [TypeSafe OpenAPI][system] choice example; [OpenAI create][openai-api] |
| `response-decision-system-one-to-openrouter-decisions-box` | [TypeSafe OpenAPI][system] box example; [OpenRouter schema][or-schema] |
| `response-decision-system-one-to-openrouter-decisions-choice` | [TypeSafe OpenAPI][system] choice example; [OpenRouter schema][or-schema] |

### Error fixtures

| Fixture ID | Source |
| --- | --- |
| `error-decision-gemini-decisions-to-openrouter-decisions-feedback` | [Gemini create][gemini-create] `prompt_feedback`; [OpenRouter schema][or-schema] |
| `error-decision-gemini-decisions-to-system-one-answer-name` | [Gemini create][gemini-create] answers map; [TypeSafe OpenAPI][system] |
| `error-decision-gemini-decisions-to-system-one-safety` | [Gemini guide][gemini-guide] HTTP 400 safety; [TypeSafe OpenAPI][system] |
| `error-decision-openai-decisions-to-system-one-refusal` | [OpenAI create][openai-api] refusal; [TypeSafe OpenAPI][system] |
| `error-decision-openrouter-decisions-to-gemini-decisions-confidence` | [OpenRouter schema][or-schema] confidence; [Gemini create][gemini-create] |
| `error-decision-openrouter-decisions-to-system-one-429` | [OpenRouter create OpenAPI][or-api] rate limit; [TypeSafe OpenAPI][system] |
| `error-decision-openrouter-decisions-to-system-one-provenance` | [OpenRouter schema][or-schema] `id`, `provider`, `usage.cost`; [TypeSafe OpenAPI][system] |
| `error-decision-preflight-binary-criteria-gemini` | [OpenRouter schema][or-schema] structured `criteria`; [Gemini create][gemini-create] string descriptions |
| `error-decision-preflight-binary-criteria` | [TypeSafe OpenAPI][system] noul criteria; [OpenAI create][openai-api] predicate |
| `error-decision-preflight-cache-breakpoint` | [OpenAI create][openai-api] `prompt_cache_breakpoint`; [TypeSafe OpenAPI][system] |
| `error-decision-preflight-cache-options` | [OpenAI create][openai-api] cache key/options; [Gemini create][gemini-create] |
| `error-decision-preflight-duplicate-choice-values` | [OpenAI create][openai-api] choice values; [OpenRouter schema][or-schema] |
| `error-decision-preflight-duplicate-map-key` | [TypeSafe OpenAPI][system] map questions; [OpenRouter schema][or-schema] |
| `error-decision-preflight-duplicate-openai-name` | [OpenAI create][openai-api] question `name`; [TypeSafe OpenAPI][system] map |
| `error-decision-preflight-image-capability` | [OpenAI create][openai-api] image part; [TypeSafe OpenAPI][system] assets and danger-zone header |
| `error-decision-preflight-input-json-gemini` | [OpenAI guide][openai-guide] user `input_json`; [Gemini create][gemini-create] input |
| `error-decision-preflight-invalid-media-mime` | [Gemini response models][gemini-api] media types |
| `error-decision-preflight-invalid-question-name` | [Gemini create][gemini-create] key limits; [TypeSafe OpenAPI][system] |
| `error-decision-preflight-missing-openai-name` | [OpenAI create][openai-api] optional `name`; [Gemini create][gemini-create] keyed questions |
| `error-decision-preflight-one-choice-option` | [TypeSafe OpenAPI][system] choice width; [OpenAI create][openai-api] 2–255 choices |
| `error-decision-preflight-question-image` | [OpenAI create][openai-api] question instruction image; [Gemini create][gemini-create] text-only instructions |
| `error-decision-preflight-role-history` | [OpenAI guide][openai-guide] conversation history; [TypeSafe OpenAPI][system] `state` |
| `error-decision-preflight-routing-metadata` | [OpenRouter schema][or-schema] `provider`, `trace`, `session_id`, `user`; [OpenAI create][openai-api] |
| `error-decision-preflight-safety-identifier` | [OpenAI create][openai-api] `safety_identifier`; [OpenRouter schema][or-schema] |
| `error-decision-preflight-score-description` | [OpenAI create][openai-api] level label/description; [Gemini create][gemini-create] string criteria |
| `error-decision-preflight-score-width` | [Gemini create][gemini-create] 2–255 criteria; [TypeSafe OpenAPI][system] score limit |
| `error-decision-preflight-stream-field` | All four decision references: one JSON request and one complete JSON result, no stream field |
| `error-decision-preflight-tool-history` | [OpenAI guide][openai-guide] function calls and outputs; [Gemini create][gemini-create] |
| `error-decision-preflight-typed-boolean-choice` | [OpenAI create][openai-api] typed choice value; [TypeSafe OpenAPI][system] string criteria |
| `error-decision-preflight-unsupported-box` | [OpenRouter schema][or-schema] box; [Gemini response models][gemini-api] |
| `error-decision-same-system-one-422` | [TypeSafe OpenAPI][system] validation detail |
| `error-decision-system-one-to-gemini-decisions-output` | [TypeSafe OpenAPI][system] usage; [Gemini create][gemini-create] zero output example |

## Conversation media and reasoning source index

These format-1 request fixtures document the conversation wire for inline and
remote images and for assistant reasoning history. Cross-wire expectations are
independent conversions of both named protocol shapes. A media fixture grants
the trial opaque-media permission during replay; masking stays at its default
off state. `request-same-openai-chat-tool-image` covers the Chat compatibility
normalization that moves a tool-result image into a user message after the tool
batch; the inbound tool envelope is not a vendor-native Chat shape.

| Fixture ID | Source |
| --- | --- |
| `request-cross-anthropic-messages-to-gemini-image` | [Anthropic vision][anthropic-vision]; [Gemini image input][gemini-image] |
| `request-cross-anthropic-messages-to-openai-chat-image` | [Anthropic vision][anthropic-vision]; [OpenAI vision][openai-vision] |
| `request-cross-anthropic-messages-to-openai-responses-image` | [Anthropic vision][anthropic-vision]; [OpenAI vision][openai-vision] |
| `request-cross-anthropic-messages-to-openai-responses-image-url` | [Anthropic vision][anthropic-vision] URL source; [OpenAI vision][openai-vision] |
| `request-cross-gemini-to-anthropic-messages-image` | [Gemini image input][gemini-image]; [Anthropic vision][anthropic-vision] |
| `request-cross-gemini-to-openai-chat-image` | [Gemini image input][gemini-image]; [OpenAI vision][openai-vision] |
| `request-cross-gemini-to-openai-responses-image` | [Gemini image input][gemini-image]; [OpenAI vision][openai-vision] |
| `request-cross-openai-chat-to-anthropic-messages-image` | [OpenAI vision][openai-vision]; [Anthropic vision][anthropic-vision] |
| `request-cross-openai-chat-to-anthropic-messages-image-url` | [OpenAI vision][openai-vision]; [Anthropic vision][anthropic-vision] URL source |
| `request-cross-openai-chat-to-gemini-image` | [OpenAI vision][openai-vision]; [Gemini image input][gemini-image] |
| `request-cross-openai-chat-to-openai-responses-image` | [OpenAI vision][openai-vision] Chat and Responses forms |
| `request-cross-openai-responses-to-anthropic-messages-image` | [OpenAI vision][openai-vision]; [Anthropic vision][anthropic-vision] |
| `request-cross-openai-responses-to-gemini-image` | [OpenAI vision][openai-vision]; [Gemini image input][gemini-image] |
| `request-cross-openai-responses-to-openai-chat-image` | [OpenAI vision][openai-vision] Responses and Chat forms |
| `request-same-anthropic-messages-image-inline` | [Anthropic vision][anthropic-vision] base64 source |
| `request-same-anthropic-messages-image-url` | [Anthropic vision][anthropic-vision] URL source |
| `request-same-gemini-image-inline` | [Gemini image input][gemini-image]; [Gemini generateContent][gemini-generate] `inlineData` |
| `request-same-openai-chat-image-inline` | [OpenAI vision][openai-vision]; [Chat create][openai-chat] |
| `request-same-openai-chat-image-url` | [OpenAI vision][openai-vision]; [Chat create][openai-chat] |
| `request-same-openai-chat-tool-image` | [OpenAI vision][openai-vision]; [Chat create][openai-chat] tool message; Sluice Chat compatibility normalization |
| `request-same-openai-responses-image-inline` | [OpenAI vision][openai-vision]; [Responses create][openai-responses] |
| `request-same-openai-responses-image-url` | [OpenAI vision][openai-vision]; [Responses create][openai-responses] |
| `request-cross-anthropic-messages-to-openai-chat-thinking-history` | [Anthropic thinking][anthropic-thinking] signed block; [Chat create][openai-chat] |
| `request-cross-gemini-to-ollama-thinking-history` | [Gemini thinking][gemini-thinking]; [Ollama thinking][ollama-thinking] |
| `request-cross-openai-chat-to-ollama-reasoning-history` | [DeepSeek thinking mode][deepseek-thinking] `reasoning_content`; [Ollama thinking][ollama-thinking] |
| `request-cross-openai-responses-to-anthropic-messages-reasoning-history` | [OpenAI reasoning][openai-reasoning] `encrypted_content`; [Anthropic thinking][anthropic-thinking] |
| `request-cross-openai-responses-to-ollama-reasoning-history` | [OpenAI reasoning][openai-reasoning] summary items; [Ollama thinking][ollama-thinking] |
| `request-cross-openai-responses-to-openai-chat-reasoning-history` | [OpenAI reasoning][openai-reasoning] `encrypted_content`; [Chat create][openai-chat] |
| `request-same-anthropic-messages-redacted-thinking-history` | [Anthropic thinking][anthropic-thinking] `redacted_thinking` |
| `request-same-anthropic-messages-signed-thinking-history` | [Anthropic thinking][anthropic-thinking] signed `thinking` block |
| `request-same-gemini-signed-thinking-history` | [Gemini thinking][gemini-thinking]; [Gemini thought signatures][gemini-signatures] |
| `request-same-ollama-thinking-history` | [Ollama thinking][ollama-thinking] assistant history |
| `request-same-openai-chat-reasoning-history` | [DeepSeek thinking mode][deepseek-thinking] `reasoning_content`; [Chat create][openai-chat] |
| `request-same-openai-responses-reasoning-history` | [OpenAI reasoning][openai-reasoning] `encrypted_content`; [Responses create][openai-responses] |

Cross-protocol historical reasoning follows the request-loss rule: a target
keeps the thinking text or summary where its wire has a field for it (for
example Ollama's `thinking`), and drops a signature or sealed payload issued by
another protocol, reporting `thinking_signature`; text the target cannot carry
is also reported as `thinking`. These drops are allowed in strict conversion
because only the previous turn's reasoning continuity is lost, not the
conversation. Other signed content, such as a Gemini tool-call signature, is
still refused. Default routing has one route-specific exception outside the
corpus: an exact Mistral Chat route carries assistant history thinking as
`reasoning_content`, which its Chat preparation turns into a thinking block.
Format 1 cannot assert a loss label: a request fixture asserts only the
upstream wire, so Go tests cover the `Lossy` labels and the same-origin cases.
`response-same-openai-responses-encrypted-usage` asserts the answer
text, completion state and usage from a response that also carries an encrypted
reasoning item, but format 1 has no field for asserting that response reasoning
item, its text or encrypted content, or streamed reasoning deltas.

## Conversation documents, audio and video source index

Format-1 request fixtures below document the conversation wire for PDF and
plain-text documents, WAV/MP3/MPEG audio and MP4 video. Cross-wire expectations
are independent conversions of both named protocol shapes. Every media fixture
grants the trial opaque-media permission during replay; masking stays at its
default off state. Payloads are synthetic, independently decodable minimal
files: one valid PDF page, a minimal OOXML Word package, nonzero-sample PCM WAV,
and short MP3 and H.264 MP4 streams. They only assert the Router's upstream wire;
they are not evidence of model document, audio or video understanding, and no
vendor API was called.

Positive cross-protocol coverage is limited to shapes both wires can carry:
inline PDF bytes between every pair of PDF-capable protocols, and the explicit
`text/plain` and ordinary-URL document forms between Responses and Messages.
The corpus does not contain audio or video cross-protocol cases, or a document
to a protocol whose wire has no document shape, because those are refused
locally before any send.
Format 1 cannot assert a zero-send refusal: a request fixture requires a
successful upstream wire and an error fixture requires a post-send upstream
status. The same reason omits the remaining cross-protocol metadata refusals,
such as a Chat filename to Gemini, Responses `detail` to Chat, and Anthropic
`title`/`context` to Responses. Chat audio fixtures assert the documented
`input_audio` content part only; the audio-output fields (`modalities` and
`audio`) are outside this router corpus.

| Fixture ID | Source |
| --- | --- |
| `request-cross-anthropic-messages-to-gemini-document-pdf` | [Anthropic PDF][anthropic-pdf] base64 source; [Gemini document input][gemini-document] |
| `request-cross-anthropic-messages-to-openai-chat-document-pdf` | [Anthropic PDF][anthropic-pdf] base64 source; [OpenAI file inputs][openai-file-inputs] Chat PDF |
| `request-cross-anthropic-messages-to-openai-responses-document-pdf` | [Anthropic PDF][anthropic-pdf] base64 source; [OpenAI file inputs][openai-file-inputs] `input_file` |
| `request-cross-anthropic-messages-to-openai-responses-document-text` | [Anthropic PDF][anthropic-pdf] explicit text source; [OpenAI file inputs][openai-file-inputs] text `input_file` |
| `request-cross-anthropic-messages-to-openai-responses-document-url` | [Anthropic PDF][anthropic-pdf] URL source; [OpenAI file inputs][openai-file-inputs] external `file_url` |
| `request-cross-gemini-to-anthropic-messages-document-pdf` | [Gemini document input][gemini-document]; [Anthropic PDF][anthropic-pdf] |
| `request-cross-gemini-to-openai-chat-document-pdf` | [Gemini document input][gemini-document]; [OpenAI file inputs][openai-file-inputs] Chat PDF |
| `request-cross-gemini-to-openai-responses-document-pdf` | [Gemini document input][gemini-document]; [OpenAI file inputs][openai-file-inputs] `input_file` |
| `request-cross-openai-chat-to-anthropic-messages-document-pdf` | [OpenAI file inputs][openai-file-inputs] Chat PDF; [Anthropic PDF][anthropic-pdf] |
| `request-cross-openai-chat-to-gemini-document-pdf` | [OpenAI file inputs][openai-file-inputs] Chat PDF; [Gemini document input][gemini-document] |
| `request-cross-openai-chat-to-openai-responses-document-pdf` | [OpenAI file inputs][openai-file-inputs] Chat PDF and Responses `input_file` |
| `request-cross-openai-responses-to-anthropic-messages-document-pdf` | [OpenAI file inputs][openai-file-inputs] `input_file`; [Anthropic PDF][anthropic-pdf] |
| `request-cross-openai-responses-to-anthropic-messages-document-text` | [OpenAI file inputs][openai-file-inputs] text file; [Anthropic PDF][anthropic-pdf] explicit text source |
| `request-cross-openai-responses-to-anthropic-messages-document-url` | [OpenAI file inputs][openai-file-inputs] external `file_url`; [Anthropic PDF][anthropic-pdf] URL source |
| `request-cross-openai-responses-to-openai-chat-document-pdf` | [OpenAI file inputs][openai-file-inputs] Responses `input_file` and Chat PDF |
| `request-cross-openai-responses-to-gemini-document-pdf` | [OpenAI file inputs][openai-file-inputs] `input_file`; [Gemini document input][gemini-document] |
| `request-same-anthropic-messages-document-pdf` | [Anthropic PDF][anthropic-pdf] base64 source, `title` and `context` |
| `request-same-anthropic-messages-document-text` | [Anthropic PDF][anthropic-pdf] explicit text source; [Anthropic citations][anthropic-citations] disabled form |
| `request-same-anthropic-messages-document-url` | [Anthropic PDF][anthropic-pdf] URL source |
| `request-same-gemini-document-pdf` | [Gemini document input][gemini-document]; [Gemini generateContent][gemini-generate] `inlineData` |
| `request-same-gemini-audio-wav` | [Gemini audio input][gemini-audio] `audio/wav` |
| `request-same-gemini-audio-mp3` | [Gemini audio input][gemini-audio] `audio/mp3` |
| `request-same-gemini-audio-mpeg` | [Gemini audio input][gemini-audio] `audio/mpeg` |
| `request-same-gemini-video-mp4` | [Gemini video input][gemini-video]; [Gemini generateContent][gemini-generate] `inlineData` and `videoMetadata` |
| `request-same-openai-chat-audio-wav` | [OpenAI audio in Chat Completions][openai-audio-chat] `input_audio` `wav` |
| `request-same-openai-chat-audio-mp3` | [OpenAI audio in Chat Completions][openai-audio-chat] `input_audio` `mp3` |
| `request-same-openai-chat-document-audio` | [OpenAI file inputs][openai-file-inputs] Chat PDF; [OpenAI audio in Chat Completions][openai-audio-chat]; content-part order |
| `request-same-openai-chat-document-pdf` | [OpenAI file inputs][openai-file-inputs] Chat PDF `file_data` and `filename` |
| `request-same-openai-responses-document-docx` | [OpenAI file inputs][openai-file-inputs] Word MIME and `docx` extension |
| `request-same-openai-responses-document-pdf` | [OpenAI file inputs][openai-file-inputs] `input_file`, PDF `detail` |
| `request-same-openai-responses-document-text` | [OpenAI file inputs][openai-file-inputs] text file MIME and extension |
| `request-same-openai-responses-document-url` | [OpenAI file inputs][openai-file-inputs] external `file_url` |

The fixture variants use these published shapes and examples:

- `same-system-one-choice`, `system-one-to-openrouter-decisions-box`, and
  `same-system-one-422`: TypeSafe OpenAPI's choice and box results and
  validation-detail example. Inline PNG cases reuse the published box image.
  The 422 fixture keeps the native `upstream_rejected` category observed by
  the runtime replay.
- `*-predicate`, `*-score`, `*-refusal`, `*-history-cache`, and cache preflights:
  OpenAI's create result, score example, named refusal variant, and the guide's
  typed history, `input_json` and caching sections. `input_json` inside question
  instructions is distinct from message-content `input_json`, which the guide
  limits to the user role. Where a reference gives a partial example, complete
  offline envelopes combine documented fields; they are not presented as
  verbatim responses.
- Gemini `*-noul`, `*-safety`, and `*-feedback`: the create reference's noul
  example, the guide's HTTP 400 safety JSON, and the separate `PromptFeedback`
  shape. HTTP 200 on the feedback case exercises the mock success-envelope
  path; it is not asserted to be the only vendor status for `prompt_feedback`.
  Gemini noul `true_description`/`false_description` are optional strings and
  map reversibly to System One/OpenRouter textual guidance; structured guidance
  is rejected. A nonzero output counter cannot be advertised on Gemini.
- OpenRouter `*-mixed`, `*-provenance`, and `*-429`: the create OpenAPI's mixed
  answers, response metadata/usage and rate-limit JSON. Synthetic generation ID
  replaces the example's identifier. Observed `id`, `provider`, and
  `usage.cost` are not dropped on a foreign wire: the mixed success upstream
  body carries none, and the provenance case fails closed.

The files contain offline inputs, documented upstream shapes, and independent
translation expectations. They are not captured live traffic or claims about
what probability a provider actually returns. A route model named `build` is
synthetic; documented upstream model strings are wire values only. No vendor
endpoint is used for replay. Unrelated conversation fixtures are unchanged.

[system]: https://docs.typesafe.ai/api/system-one.md
[openai-guide]: https://developers.openai.com/api/docs/guides/decisions.md
[openai-api]: https://developers.openai.com/api/reference/resources/decisions/methods/create
[gemini-guide]: https://aistudio.google.com/docs/decisions-api
[gemini-api]: https://aistudio.google.com/api-reference/decisions.md
[gemini-create]: https://aistudio.google.com/api-reference/decisions/create-decision.md
[or-guide]: https://openrouter.ai/docs/guides/features/decisions.md
[or-schema]: https://openrouter.ai/docs/guides/features/decisions-schema.md
[or-api]: https://openrouter.ai/docs/api/api-reference/alphadecisions/submit-a-decisions-request.md
[openai-vision]: https://developers.openai.com/api/docs/guides/images-vision
[openai-chat]: https://developers.openai.com/api/reference/resources/chat
[openai-responses]: https://developers.openai.com/api/reference/resources/responses
[openai-reasoning]: https://developers.openai.com/api/docs/guides/reasoning
[anthropic-vision]: https://platform.claude.com/docs/en/build-with-claude/vision
[anthropic-thinking]: https://platform.claude.com/docs/en/build-with-claude/thinking
[gemini-image]: https://ai.google.dev/gemini-api/docs/image-understanding
[gemini-generate]: https://ai.google.dev/api/generate-content
[gemini-thinking]: https://ai.google.dev/gemini-api/docs/generate-content/thinking
[gemini-signatures]: https://ai.google.dev/gemini-api/docs/generate-content/thought-signatures
[ollama-thinking]: https://docs.ollama.com/capabilities/thinking
[deepseek-thinking]: https://api-docs.deepseek.com/guides/thinking_mode/
[openai-file-inputs]: https://developers.openai.com/api/docs/guides/file-inputs
[openai-audio-chat]: https://developers.openai.com/api/docs/guides/audio-chat-completions
[anthropic-pdf]: https://platform.claude.com/docs/en/build-with-claude/pdf-support
[anthropic-citations]: https://platform.claude.com/docs/en/build-with-claude/citations
[gemini-document]: https://ai.google.dev/gemini-api/docs/document-processing
[gemini-audio]: https://ai.google.dev/gemini-api/docs/audio
[gemini-video]: https://ai.google.dev/gemini-api/docs/video-understanding
