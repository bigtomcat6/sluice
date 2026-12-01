# Anthropic API-key Messages — offline wire contract v1

**DRAFT / READY_FOR_OFFLINE (scoped upstream codec), independent review pending.**
Implementation, conformance and live availability: **NOT_RUN**. Not a supported
capability assertion, enabled provider, or full P6.2 acceptance. Only `anthropic`,
not `claude`, Bedrock, Vertex or third-party Messages hosts.

## 1. Authority and bounded source evidence

Child of P6 spec (`docs/superpowers/specs/2026-10-31-provider-p6-adapters.md`, parked branch `feat/magpie-compatibility-corpus`)
and P6 plan (`docs/superpowers/plans/2026-10-31-provider-p6-adapters.md`, parked branch `feat/magpie-compatibility-corpus`), obeying
P3 F3 (`docs/superpowers/specs/2026-10-31-provider-p3-worker.md`, parked branch `feat/magpie-compatibility-corpus`).
The original 78 ledger (`docs/superpowers/specs/2026-10-31-provider-source-readiness.md`, parked branch `feat/magpie-compatibility-corpus`)
and [INDEX](../readiness/INDEX.md) remain unchanged historical/global accounting.
This scoped advance is not “one fully ready ID”. No new ingress, Core permission,
crypto, proxy or transport capability is authorized.

Observed **2026-11-01 local**; retrieval shell UTC clock sampled at
**2026-10-31T18:14:14Z**. Documentation URLs are fixed locators but mutable pages;
publisher revision was not exposed. The schema facts below are this observed
snapshot, not a claim that later fetches will match. SDK commits are immutable.
No account/API probe, credentials, installation, CLI, SDK/community execution or
vendor traffic was used. Public documentation GETs are not provider tests.

| Ref | Source actually read | Facts used |
| --- | --- | --- |
| D1 | https://platform.claude.com/docs/en/api/messages/create | POST, body unions, nullable fields, model string, tools, thinking/signatures |
| D2 | https://platform.claude.com/docs/en/build-with-claude/streaming | SSE order/types, cumulative usage, partial JSON, signature, ping/error |
| D3 | https://platform.claude.com/docs/en/agents-and-tools/tool-use/define-tools | custom schemas, auto/none, model-specific forced-tool restrictions |
| D4 | https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls | immediate next-user results, results before text, IDs, is_error |
| D5 | https://platform.claude.com/docs/en/api/errors | error envelope/status, HTTP 200 stream errors, unchanged thinking history |
| D6 | https://platform.claude.com/docs/en/build-with-claude/prompt-caching#tracking-cache-performance | total input = uncached + cache creation + cache read |
| M | https://github.com/yetone/magpie/blob/fbeed7e7f73d580f650a42c372ba3607e6544a16/internal/provider/presets.go#L163-L167 | exact anthropic origin; workspace is account scope |
| S1 | https://github.com/anthropics/anthropic-sdk-python/blob/202db72c87d7c6eaa72129c67ce67fd343a3a20c/src/anthropic/_client.py | default origin/version header |
| S2 | https://github.com/anthropics/anthropic-sdk-python/blob/202db72c87d7c6eaa72129c67ce67fd343a3a20c/src/anthropic/lib/streaming/_messages.py#L477-L558 | JSON accumulation, signature replacement, cumulative usage overwrite |
| S3 | https://github.com/anthropics/anthropic-sdk-python/blob/202db72c87d7c6eaa72129c67ce67fd343a3a20c/src/anthropic/types/usage.py | integer input/output, optional caches; output includes reasoning |
| H1 | https://github.com/anthropics/anthropic-sdk-python/blob/8b244157a7d03766bec645b0e1dc213c6d462165/src/anthropic/_base_client.py#L786-L808 | official SDK v0.49.0 default HTTPTransport, no HTTP2 opt-in |
| H2 | https://github.com/anthropics/anthropic-sdk-python/blob/8b244157a7d03766bec645b0e1dc213c6d462165/pyproject.toml | httpx >=0.23,<1 permits H3 version |
| H3 | https://github.com/encode/httpx/blob/26d48e0634e6ee9cdc0533996db289ce4b430177/httpx/_transports/default.py#L135-L150 | HTTPX 0.28.1 defaults http1=true, http2=false |

D3 was reached from `/implement-tool-use`, redirecting to `/define-tools`.
Direct urllib GETs to `.md` variants of errors, handle-tool-calls, prompt-caching
and extended-thinking returned 403; no authenticated retry/bypass. Normal public
pages D4–D6 were readable through document fetch. The separate extended-thinking
page was not needed: D1/D5 settle the bounded wire shapes; real-model policy is
blocked below. Current SDK `_base_client.py` now uses httpx2, so H1–H3 deliberately
prove a historical official HTTP1 default, not current httpx2 defaults.

SHA256 raw-source cross-checks: S1
`accc43465818e89a6b9db9479162e74af2576773959040848e6b616be62e6533`; S2
`1a9901c6674af6cdbd1faa043986238d5112c6263834e501027e0fffd3fc9217`; S3
`f764427ccd4a722ddb72ebedcbf4bc168e348de7657b565764d84b6110ed6ad1`.
SDK [LICENSE](https://github.com/anthropics/anthropic-sdk-python/blob/202db72c87d7c6eaa72129c67ce67fd343a3a20c/LICENSE)
read: Apache-2.0, Copyright 2023 Anthropic, PBC. M is MIT per original dossier.
No source/algorithms or vendor examples copied into deliverables; no copied
notice payload introduced. Future source copying needs its own notice audit.

API-key is the documented direct API mode (D1/D2), not subscription credential
reuse or official-client impersonation. Offline design needs neither a paid
account nor client registration. Live operations require account-owner consent
covering saved key, workspace, model, data and costs, plus applicable terms and
access eligibility. This research does not certify the user's agreement/key or
grant permission to send. Public issue search was not repeated.

## 2. Exact per-ID binding and HTTP1 eligibility

The following profile IDs are proposed registry identifiers within existing P3
`api_key` capability, not new capabilities:

- `SourceEntryID=anthropic`, shared family `messages`. Origin index 0 maps only
  to `https://api.anthropic.com`, TLS port 443. `POST /v1/messages`, query `[]`.
  No redirects, alternate hosts or fallback paths.
- `HeaderProfile=anthropic-messages-apikey-v1`;
  `SigningProfile={kind:"api_key",profile_id:"anthropic-messages-apikey-v1"}`.
  Core injects exactly `x-api-key` from frozen account material and
  `anthropic-version: 2023-06-01`; worker cannot set either. No Bearer/dual auth,
  cookies, beta headers, workspace/org override or official-client fingerprint.
- Allowed unsigned headers: `content-type: application/json` and
  `accept: application/json` (nonstream) or `text/event-stream` (stream).
  Core owns Host, framing/length, Connection and honest product User-Agent.
  No content encoding requested; unsupported encoded responses fail closed.
- Model is **exact frozen user-saved upstream string** within configuration
  limits, not client routing alias or provider ID. Worker encodes it; Core checks
  against authority before sealing/sending. No trimming, discovery, prefix,
  “latest” substitution or model availability assertion.
- One bounded sealed UTF-8 JSON upload, one JSON/SSE response, one send per
  admitted attempt. No response-dependent upload, websocket, full duplex,
  overlapping exchange, proxy, SDK transport or polling. Tool-result turn is a
  new caller admission, never an adapter-generated second send.
- D1/D2's finite JSON POST + response SSE and H1–H3's official HTTP1 defaults
  settle **offline HTTP1 contract eligibility**. No architectural HTTP2-only
  requirement is present in the inspected path. Current DNS/TLS/network/account
  availability is NOT_RUN, not proof of incompatibility and not a codec blocker.
  P3's fresh private HTTP1 transport suffices; failure never permits h2/proxy
  fallback. Standard request upload followed by streamed response is nonduplex.
- Apply P3 and stricter inherited request/response bounds, 120s no-progress and
  30min total ceilings, cancellation and queue limits. Bound accumulated content
  and partial JSON too; do not allocate from an untrusted index. No guessed
  vendor-specific model token ceiling. No new resource limit weakens Core.

Base profile requires a workspace-bound key. Optional workspace selection in
D1/M is a **blocked separate profile**, not arbitrary header forwarding.

## 3. Exact request subset

Reject duplicate keys, trailing JSON, invalid UTF-8/surrogates, nonfinite numbers,
unknown request fields/submodes and wrong types before egress. Object key order
is insignificant; array order and strings are not. Preserve nested tool JSON
values without float64 conversion. P3 seals actual bytes, not canonical JSON.

| Field | Grammar |
| --- | --- |
| model | required nonempty saved string, never null |
| max_tokens | required integer 1..int64 max, subject to Core bounds; no invented default. D1's 0 prewarming submode excluded |
| messages | nonempty ordered array, at most D1's 100000 and stricter Core bounds; each has role user/assistant and content; last role user (no prefill) |
| content | string or ordered supported-block array, never null; string shorthand retained; no merging/reordering turns |
| system | optional string or text-block array, never null; top-level only |
| stream | optional boolean, absence means false; encoder emits explicit boolean |
| stop_sequences | optional array of strings, never null; preserve order/values |
| tools | optional custom-tool array: unique name matching `[a-zA-Z0-9_-]{1,128}`, optional string description, required object input_schema with `type:"object"`; preserve nested JSON Schema, never execute/fetch `$ref` |
| tool_choice | optional `{type:"auto"}` or `{type:"none"}`; auto may contain boolean disable_parallel_tool_use; forced any/tool policies excluded |
| thinking | absent in base requests; wire-only subcase `{type:"enabled",budget_tokens:N}`, integer 1024 <= N < max_tokens; real-model policy not enabled by this fixture |

Supported blocks:

- Text `{type:"text",text:string}`; request text nonempty per D1; stream starts
  may be empty. No citations/cache-control in this subset.
- Assistant tool `{type:"tool_use",id:string,name:string,input:object}`; id
  `[a-zA-Z0-9_-]+`, unique in assistant turn; declared tool name. Preserve all
  values; do not execute, repair, or stringify the input object.
- User result `{type:"tool_result",tool_use_id:string,content?:string|text-block[],is_error?:boolean}`.
  Omitted content allowed, null not allowed. Every outstanding tool gets one
  result in the immediate next user message, before any user text. Match IDs,
  not positions/names; preserve result order; no unknown/duplicate result IDs.
- Assistant thinking `{type:"thinking",thinking:string,signature:string}`;
  empty thinking allowed; completed signature nonempty and opaque.
- Assistant redacted thinking `{type:"redacted_thinking",data:string}`;
  data nonempty and opaque. Never decrypt, generate, cryptographically verify,
  strip or log these values. Replay every complete thinking/redacted block
  unchanged and in order with original system/tools and earlier history.
  JSON formatting may change, string values may not. Full caller history carries
  these blocks; no PortableState/worker storage. They are conversation content,
  not account credentials.

No effort-to-budget map is invented. Adaptive/disabled/between_tools, effort,
display/binding betas, interleaved/server-thinking policy and real-model bounds
remain blocked, not silently stripped/downgraded. Base requests omitting thinking
may still receive it: decoder must preserve it. Multimodal/citations, server
tools/toolsets, eager/strict modes, cache controls, containers, metadata, sampling,
region/tier overrides and prefill are excluded, not claims Anthropic lacks them.

## 4. Response, state machine and codec output

Nonstream success: HTTP 200 `application/json` (optional charset), one strict
JSON object with type `message`, nonempty id, role `assistant`, model string,
ordered content blocks above, string stop_reason and string-or-null stop_sequence.
Returned model is preserved, not used to change saved routing; aliases may
resolve to another response name. Usage missing/null is defensively unknown,
not a claim that valid vendor responses normally omit required counters.
Ignore additional ordinary response object fields; unknown block/delta semantics
fail safely rather than silently lose conversation content.

Codec output is the preserved Messages object/events plus P6 UsageObservation,
typed failure if any, State=nil; **not a new downstream protocol**. Emit headers
before data, usage observations as applicable and exactly one final terminal.
Core owns downstream commit. Error labels here are semantic test expectations
to map to existing safe errors, not a new P3 IPC error enum.

| State/event | Validation/transition |
| --- | --- |
| before start | HTTP 200 text/event-stream; exactly one message_start; ping/comments may precede |
| message_start | empty content, null stop_reason/stop_sequence; capture id/model/role/usage; next index=0 |
| content_block_start | after start, before message_delta; next contiguous nonnegative index; only one open block; validate initial fields; redacted block may have zero deltas |
| content_block_delta | matching open index; text_delta appends text, thinking_delta appends thinking, input_json_delta appends partial_json to bounded buffer (initial tool input `{}`), signature_delta sets whole opaque signature per S2, not concatenation; wrong pairing fails |
| content_block_stop | matching index once; parse nonempty tool buffer as one complete strict JSON object; absent/empty buffer retains `{}`; thinking signature must be present; close and increment index |
| message_delta | all blocks closed; one or more; update present stop fields, replace cumulative usage, no new content blocks afterward |
| message_stop | once after message_delta with non-null valid stop_reason and all blocks closed; protocol complete, no fabricated text/tool result |
| ping/comment/unknown event | ignore ping/comments; bounded unknown event names ignored per D2 compatibility, cannot advance state/substitute terminal; known event name must match data.type |
| error | any preterminal point fails even under HTTP 200; never content or successful completion |
| EOF/cancel/transport error | before message_stop fails; cancellation is not empty success; transport truncation after protocol stop still fails if observed before exchange completion |

SSE handles arbitrary byte splits (including UTF-8), LF/CRLF, blank-line dispatch,
multiple data lines joined with LF, optional one space after colon, and comments.
Ignore id/retry fields: no reconnect. Invalid known-event JSON fails. `[DONE]`
is not Anthropic's terminal. Duplicate start/stop, reused/skipped indices, delta
after block stop, content after message_delta and data after terminal fail. EOF
never becomes message_stop. Committed partial output cannot be reset/rerouted.

Finish meanings: end_turn = complete assistant turn; tool_use requires complete
tool block(s) and hands control to caller; max_tokens = complete protocol message
with token-limit finish, **not** a completed answer; stop_sequence requires a
string from the request list and preserves it; refusal preserves refusal meaning
and text, never rewrites prose. Other stops (pause_turn, context-window/fallback
variants, future values) are unsupported submodes, never normal end_turn.
Unfinished tool JSON at max_tokens still fails; no executable partial tool.
No finish reason triggers an automatic follow-up request.

### Usage mapping (D2/D6/S2/S3)

All counters must be nonnegative int64 JSON integers. Wrong type, fraction,
negative or overflow invalidates usage, not coerces it. Missing/null = unknown.
Track raw input_tokens, cache_creation_input_tokens, cache_read_input_tokens and
output_tokens independently. Later present numbers replace cumulative counters;
omission retains previous observation; explicit null resets to unknown. Reject
decreasing numeric cumulative counters in this non-server-tool subset. Interim
usage is not final billing. No length/tokenization estimate.

- InputTokens = checked sum of three raw input counters **only if all known**,
  otherwise null. Absent caches are not 0; uncached input is not total prompt.
- CachedTokens = cache_read_input_tokens, not creation.
- OutputTokens = output_tokens, already inclusive of thinking; no adding text,
  reasoning breakdown or cache-creation TTL details again.
- Preserve raw wire usage on data. Three-field projection does not express
  cache-write pricing/cost. Failure retains explicitly partial observations,
  never manufactured final usage. Normal completion makes final Outcome usage
  authoritative; unknown values still stay null.

## 5. SYNTHETIC literal goldens and expected outputs

Everything below is newly authored SYNTHETIC, not vendor/user traffic.
`synthetic-saved-model` is a fake saved ID, not an available model.
`SYNTHETIC_NOT_A_KEY` and signature/data strings are fake and never sent.
HTTP examples show semantic headers/body; Core calculates Content-Length and
hop-by-hop framing, which are not part of JSON equality.

### A. Full request and nonstream response

```http
POST /v1/messages HTTP/1.1
Host: api.anthropic.com
x-api-key: SYNTHETIC_NOT_A_KEY
anthropic-version: 2023-06-01
Content-Type: application/json
Accept: application/json

{"model":"synthetic-saved-model","max_tokens":16,"messages":[{"role":"user","content":"ping"}],"stream":false}
```

HTTP 200 application/json body:

```json
{"id":"msg_synthetic_a","type":"message","role":"assistant","model":"synthetic-saved-model","content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":7,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":2}}
```

Oracle: preserved message, normal end_turn, nil state,
`{InputTokens:7,OutputTokens:2,CachedTokens:0}`; one send, no retry.

### B. Full SSE sequence

Request A changing only stream to true and Accept to text/event-stream.
HTTP 200 text/event-stream body:

```sse
event: message_start
data: {"type":"message_start","message":{"id":"msg_synthetic_b","type":"message","role":"assistant","model":"synthetic-saved-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":7,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: ping
data: {"type":"ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"po"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ng"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}

event: message_stop
data: {"type":"message_stop"}

```

Oracle A with id msg_synthetic_b, output=2, same usage/nil state. Repeat with
every byte split, LF/CRLF and multiline data JSON; equivalent values/order.
Variant text `雪` must survive splits inside its three UTF-8 bytes.

### C. Two-turn tools, thinking/signature and redacted preservation

Both turns use A's origin/path/profile. Turn 1 complete request body:

```json
{"model":"synthetic-saved-model","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"tools":[{"name":"echo","description":"Return the supplied text.","input_schema":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}}],"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"Echo hi."}],"stream":false}
```

Turn 1 HTTP 200 application/json response:

```json
{"id":"msg_synthetic_tool","type":"message","role":"assistant","model":"synthetic-saved-model","content":[{"type":"thinking","thinking":"Synthetic note.","signature":"SYNTHETIC_SIGNATURE"},{"type":"redacted_thinking","data":"SYNTHETIC_OPAQUE"},{"type":"tool_use","id":"toolu_synthetic_1","name":"echo","input":{"text":"hi"}}],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":10,"cache_creation_input_tokens":3,"cache_read_input_tokens":5,"output_tokens":8}}
```

Oracle: unchanged tool ID/input and thinking/redacted blocks; usage
`{InputTokens:18,OutputTokens:8,CachedTokens:5}`. No tool execution, signature
verification, second send or PortableState. Fake model has a **test-only** manual
budget policy; no real-model policy is enabled.

Turn 2 complete request, new caller admission and full append-only history:

```json
{"model":"synthetic-saved-model","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"tools":[{"name":"echo","description":"Return the supplied text.","input_schema":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}}],"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"Echo hi."},{"role":"assistant","content":[{"type":"thinking","thinking":"Synthetic note.","signature":"SYNTHETIC_SIGNATURE"},{"type":"redacted_thinking","data":"SYNTHETIC_OPAQUE"},{"type":"tool_use","id":"toolu_synthetic_1","name":"echo","input":{"text":"hi"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_synthetic_1","content":"hi","is_error":false}]}],"stream":false}
```

Turn 2 HTTP 200 application/json response:

```json
{"id":"msg_synthetic_tool_done","type":"message","role":"assistant","model":"synthetic-saved-model","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":12,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}
```

Oracle: end_turn, usage `(InputTokens,OutputTokens,CachedTokens)=(12,1,0)`;
one send per independently admitted turn. Unknown/duplicate/missing result ID or
text before results fails before egress. Parallel mutation: append assistant
toolu_synthetic_2/echo/input `{"text":"bye"}` and both corresponding results in
the next user message; reversed result order still matches by ID, preserving
array order. Duplicate assistant IDs fail. is_error=true remains a tool result,
not a transport failure; no automatic retry from its content.

### D. Complete streaming equivalent of C turn 1

Request C turn 1 with stream=true and SSE Accept. HTTP 200 SSE body:

```sse
event: message_start
data: {"type":"message_start","message":{"id":"msg_synthetic_tool","type":"message","role":"assistant","model":"synthetic-saved-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"cache_creation_input_tokens":3,"cache_read_input_tokens":5,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Synthetic note."}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SYNTHETIC_SIGNATURE"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"SYNTHETIC_OPAQUE"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_synthetic_1","name":"echo","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"text\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"hi\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":2}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":8}}

event: message_stop
data: {"type":"message_stop"}

```

Oracle: exactly C turn 1 including signatures/order. First input fragment is
not complete JSON and is not executed/parsed as final. Empty thinking_delta
must still round-trip its signature. Unfinished JSON or missing signature at
block_stop fails, not a repaired tool/thought.

### E. Usage unknown versus zero

```json
{"id":"msg_synthetic_unknown","type":"message","role":"assistant","model":"synthetic-saved-model","content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn","stop_sequence":null}
```

Oracle: completion with `(InputTokens,OutputTokens,CachedTokens)=(null,null,null)`.
Usage null/{} has the same oracle. Usage `{"input_tokens":7,"output_tokens":2}`
yields `(null,2,null)` because cache components are unknown. Four explicitly
zero raw counters project to `(0,0,0)`. Raw `(input,creation,read,output)=(7,3,5,2)`
projects to `(15,2,5)`. Repeated delta output counts 1 then 2 give 2, not 3;
omitted later input/cache fields retain prior observations. Negative/fractional/
string/int64-overflow counters invalidate usage, never produce zero.

### F. Errors, truncation, cancellation and no-retry

Literal HTTP error:

```http
HTTP/1.1 401 Unauthorized
Content-Type: application/json

{"type":"error","error":{"type":"authentication_error","message":"SYNTHETIC private diagnostic"},"request_id":"req_synthetic"}
```

Oracle: failed authentication HTTP response, safe local error, no body/key
exposure, retry or alternate header. Also test 403 permission, 400 invalid
request, 402 billing, 413 size, 404 not found, 500 API, 529 overload; no model,
account or workspace change. Unknown error bodies/types use safe generic failure
with status, not vendor text. No response body in public errors/logs.

Literal standalone SSE error (valid before-message-start error):

```sse
event: error
data: {"type":"error","error":{"type":"overloaded_error","message":"SYNTHETIC overload"}}

```

Oracle: terminal failure, no message_stop/completion/retry. Same error inserted
after B's first text delta leaves committed text partial, fails stream, no failover.

Literal truncated stream; EOF immediately after final blank line:

```sse
event: message_start
data: {"type":"message_start","message":{"id":"msg_synthetic_truncated","type":"message","role":"assistant","model":"synthetic-saved-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":7,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"po"}}

```

Oracle: interrupted, not a successful `po` answer; no synthesized stop, usage
only partial `(null,0,null)`. Also fail B missing only message_stop, duplicate
stop, EOF inside JSON/UTF-8, skipped index or delta after block close. Unknown
nonsemantic event inserted in B is ignored without relaxing terminal validation.
Max-token/stop-sequence/refusal mutations retain distinct finish meanings.

Cancel before Core acceptance: zero sends. After acceptance: cancel/close P3
transport, stop emission, converge cancellation; at most consumed one send, no
vendor-rollback guarantee/replay. Emit-callback failure/consumer abandon uses
same cleanup. Early-final 401/413/429 before successful upload observation stays
P3 `transport_interrupted/early_final_response`, status diagnostic only, never
failover eligible. Normal complete uncommitted HTTP 429/502/503/504 is eligible
only through existing explicit Core policy, max two attempts, never adapter retry.
529/stream errors/cancel/transport errors gain no new eligibility. SDK retry,
redirect, resume advice and tool-runner loops are expressly not imported.

## 6. Readiness and future acceptance boundary

**READY_FOR_OFFLINE, pending independent review:** upstream finite JSON and SSE
codec, auto/none custom tools and two-turn ID correlation, thinking/signature/
redacted preservation, manual budget wire-only fixture, nullable usage projection,
exact saved-model encoding, API-key/version binding, HTTP1 eligibility and failure
oracles. Capability cells stay unverified until actual conformance passes.

| Blocked cell/subscope | Exact remaining gate and owner |
| --- | --- |
| request_protocol/streaming/tools/reasoning integration | P6.2 planner/reviewer must settle accepted-client-to-Messages and reverse mapping before route enablement. Current internal/upstream/assemble.go is openai-compatible and adds stream_options; gateway is Chat-shaped. This upstream codec does not authorize native Messages ingress or dropping signed thoughts in conversion. New ingress would be an UNAPPROVED protocol proposal: stop that branch |
| reasoning real-model policy | Exact saved-model enabled/adaptive/effort/display/forced-tool compatibility and budget/output limits need separate reviewed mapping. Preservation is ready, configurable reasoning support is not |
| extended request modes | Multimodal/citations/cache-control/server tools/toolsets/prefill/sampling/betas/region/tier need independent field, finish and permission fixtures; selected unsupported modes must yield zero egress |
| authentication workspace/OAuth/refresh | Base API-key injection only; workspace-selection profile and lifecycle/refresh remain unverified, no subscription inference |
| model_discovery/model_metadata | No GET models/discovery/metadata contract or API call; exact saved string is not discovery/current catalog |
| quota/balance/checkin | No reviewed endpoints/scopes/semantics; independent consent, no empty success/zero/unlimited |
| pricing/promotions | D6 usage semantics only; incidental price text is not pricing/eligibility validation |
| availability/all authorized_live | LIVE_NOT_RUN; separate account permission, terms/eligibility and runtime HTTP1/network/model validation, not prerequisite for synthetic design |

No new architecture decision is needed for scoped upstream codec. Do not ask an
implementer to guess blocked gateway/model-policy mappings. Parent reviewer must
accept this scope first; P2–P5 prerequisites still apply. Reuse one family parser;
entry fixtures independently bind anthropic origin/path/version/header/model and
reject other IDs' credentials. Future TestMessagesConformance and
TestEntryConformance/anthropic materialize A–F and mutations into P6's five fixture
files, then use real P3 fake-worker/fake-HTTP tests; normal gateway validation
requires the conversion contract first. No fixture source, production code or
test result is created by this document.

### Document-only validation recorded

UTF-8, final newline, trailing whitespace and local relative links checked for
this contract and the anthropic dossier. Parsed all 6 JSON fences, 2 HTTP JSON
bodies and 25 SSE JSON event payloads; verified C's assistant blocks equal the
next request's replayed blocks, matching tool-result ID, and D's partial JSON
fragments concatenate to `{"text":"hi"}`. `git diff --check` passed (both owned
documents are currently under untracked docs/providers, so the explicit content
checks, not that command alone, cover them). These are static document checks,
not adapter conformance or an independent review. Implementation **NOT_RUN**.
