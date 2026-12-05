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
path. `same` marks native fixtures. `preflight` fixtures name the client and
selected target in their JSON; they have no vendor response by design.

The fixture variants use these published shapes and examples:

- `same-system-one-choice`, `system-one-to-openrouter-decisions-box`, and
  `same-system-one-422`: TypeSafe OpenAPI's choice and box results and
  validation-detail example. Inline PNG cases reuse the published box image.
- `*-predicate`, `*-score`, `*-refusal`, `*-history-cache`, and cache preflights:
  OpenAI's create result, score example, named refusal variant, and the guide's
  typed history, `input_json` and caching sections. Where a reference gives a
  partial example, complete offline envelopes combine documented fields; they
  are not presented as verbatim responses.
- Gemini `*-noul`, `*-safety`, and `*-feedback`: the create reference's noul
  example, the guide's HTTP 400 safety JSON, and the separate `PromptFeedback`
  shape. HTTP 200 on the feedback case exercises the mock success-envelope
  path; it is not asserted to be the only vendor status for `prompt_feedback`.
- OpenRouter `*-mixed` and `*-429`: the create OpenAPI's mixed answers and
  rate-limit JSON. Synthetic generation ID replaces the example's identifier.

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
