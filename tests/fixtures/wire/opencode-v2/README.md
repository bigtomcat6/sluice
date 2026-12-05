# opencode-v2 wire fixtures

Fixed OpenCode 2.2.5 builder output (`packages/ai/src/protocols/open-responses.ts`),
not hand-reduced requests. They are synthetic: no real account, prompt or token.

Generated with the frozen source checkout commit
`9bbb8ce18c80f099e0e448775f59d965ead40a21` by importing
`@opencode/ai/providers/openai-compatible/responses` and calling its
`model("plan", settings)` entrypoint the way Core's model-resolver does, then
applying Core's model update: provider `local-router` and the provider
`compatibility` overlay from the generated fragment. `promptCacheKey` stands in
for the session affinity the session layer sets. The builder's assistant replay
metadata is supplied as the session history would.

| File | Settings | Expected |
| --- | --- | --- |
| responses-request.json | include: [], compatibility.supportsPromptCacheKey=false | accepted |
| responses-tool-followup.json | same | accepted; assistant text + tool history |
| responses-commentary-tool-followup.json | same | accepted; assistant text before calls |
| responses-text-followup.json | same | accepted; plain multi-turn text |
| responses-default-include.json | include omitted | accepted; Core keeps the encrypted-reasoning hint |
| responses-include-without-compatibility.json | include: [] only | accepted; Core keeps the prompt cache key hint |
| responses-variant-hints.json | real opencode 2.2.7 Responses isolated capture, `xhigh-low` variant | accepted; top-level `reasoning_effort`/`verbosity` map to the Responses hints |
| chat-variant-high.json | real opencode 2.2.7 Chat isolated capture, `high` variant | accepted; Chat→Responses maps `reasoning_effort` to `reasoning.effort` |
| chat-variant-xhigh.json | real opencode 2.2.7 Chat isolated capture, `xhigh` variant | accepted; Chat→Responses maps `reasoning_effort: xhigh` |
| chat-variant-xhigh-low.json | real opencode 2.2.7 Chat isolated capture, `xhigh-low` variant | accepted; Chat→Responses maps `reasoning_effort` and `verbosity` |

The variant files are sanitized field-for-field captures from opencode 2.2.7
(`opencode run --standalone`, synthetic prompt, dummy key, loopback stub,
isolated HOME/XDG) rather than builder output. They keep the real request's
field names, stream mode, `stream_options`, `max_completion_tokens`, one
function tool and system/user message, with synthetic values. Task A accepts
these hint shapes on both Go OpenAI paths, so the two former Responses
rejections now prove the builder output is no longer refused. The v2 fragment
still writes `include: []` and `supportsPromptCacheKey: false` until the
OpenCode integration change restores them. `tests/integration/opencode_v2_builder_test.go`
decodes the builder outputs with the real codec, and
`tests/integration/openai_hint_capture_test.go` covers the captures and asserts
the complete Chat→Responses, Responses→Chat and Responses→Anthropic outputs.
