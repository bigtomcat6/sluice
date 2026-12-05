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
| responses-variant-hints.json | real opencode 2.2.7 isolated capture, `xhigh-low` variant | accepted; top-level `reasoning_effort`/`verbosity` map to the Responses hints |

`responses-variant-hints.json` is a sanitized field-for-field capture from
opencode 2.2.7 (`opencode run --standalone`, synthetic prompt, dummy key,
loopback stub) rather than builder output. Task A accepts all of these hint
shapes on the Go Responses path, so the two former rejections now prove the
builder output is no longer refused. The v2 fragment
still writes `include: []` and `supportsPromptCacheKey: false` until the
OpenCode integration change restores them. `tests/integration/opencode_v2_builder_test.go`
decodes all of them with the real codec, and
`tests/integration/openai_hint_capture_test.go` covers the capture directly.
