# OpenAI API-key Chat — offline subset contract v1

**DRAFT / READY_FOR_OFFLINE (scoped upstream Chat codec); independent review pending.**
Not implemented, not approved, not a supported capability or full source-entry
claim. Conformance and live: **NOT_RUN**. Only `openai`, not codex, chatgpt-api,
Azure or another “compatible” vendor. [Readiness](../readiness/openai.md).

## Authority and evidence

Child of P6 spec (`docs/superpowers/specs/2026-10-31-provider-p6-adapters.md`, parked branch `feat/magpie-compatibility-corpus`)
and P6 plan (`docs/superpowers/plans/2026-10-31-provider-p6-adapters.md`, parked branch `feat/magpie-compatibility-corpus`), subject
to P3 F3 (`docs/superpowers/specs/2026-10-31-provider-p3-worker.md`, parked branch `feat/magpie-compatibility-corpus`). No new
gateway client protocol, permission, crypto, transport or credential interface.
[INDEX](../readiness/INDEX.md) is the earlier partial pass, unchanged; this does
not make a full ID ready or alter any of the 1326 P1 capability cells.

Observed 2026-11-01 local. Read-only public GitHub API resolved openai-python
`main` to **0dcd904bc2fed26c737d9740bca5f6b0ecc4cb7f** (S); subsequent raw GETs
were pinned to that commit. `_version.py` says **3.42.0**. Official Chat reference
`https://platform.openai.com/docs/api-reference/chat/create` returned 403 in the
prior pass: fetch limitation, NOT provider permission denial. No bypass, API
call, credentials, account lookup, paid request, source execution or installation.
Public issue search not repeated / NOT_RUN.

Source locators below use `https://github.com/openai/openai-python/blob/` followed
by S or H and the exact path. Raw bytes were fetched from the corresponding
`https://raw.githubusercontent.com/openai/openai-python/<commit>/<path>`.

| Ref / exact path at S | Observed facts / SHA256 of raw bytes |
| --- | --- |
| `src/openai/lib/_client_auth.py` | ordinary API-key Bearer; default `https://api.openai.com/v1`; `b62ba420f9ce25564289079541624ba1b0d4c4054365c422ec2875b5729ad065` |
| `src/openai/_client.py` | optional organization/project headers; `4ed7e53a2a8282ca001358386a6e6cd689cb1c42e9d31ea01828399fbd4a0ee8` |
| `src/openai/resources/chat/completions/completions.py` | POST `/chat/completions`, tools/parallel/choice/request parameters; `024326c180b556c045497f041301bd1eb44c26a435dc14eb929cd6a2c5500c96` |
| `src/openai/types/chat/completion_create_params.py` | required model/messages and optional request unions; pinned typed schema read, not a real-model compatibility catalog |
| `src/openai/types/chat/chat_completion.py` | nonstream choices/message/finish/optional usage; pinned typed schema read |
| `src/openai/types/chat/chat_completion_chunk.py` | index/optional delta fields, finish enum, usage null; `6a7cf5c38f379433d05f175ef0601ad0c94bacf5c64168e7ebd44b14d41f22b3` |
| `src/openai/types/chat/chat_completion_stream_options_param.py` | include_usage final empty choices before DONE; interruption may omit it; `e10203a63785037ce01835fdf3a6e924db27393a673a6084a55f4f386a4f6a67` |
| `src/openai/types/completion_usage.py` | prompt/completion/total and optional cached count; `505975694e13d13a3cac7e9b2eff707ef8b125f0de91e32ccc89fc4b7c2161a2` |
| `src/openai/types/shared/function_definition.py` | function name/parameters/optional strict; `23d50efdd0ea7b794dfce1db652d3b8447cbd066f62fac5ebe24b68f4a9923d2` |
| `src/openai/_streaming.py` | DONE/error envelopes and explicit HTTP/1.1 handling; `4dfaf05e9da2e3d00b9ab9a41c3d8cb207b124b1cbeb85cd0b4db925bc3717ad` |
| `LICENSE` | Apache-2.0, Copyright 2026 OpenAI; `636eb7d79da9bb6d515a4b3fd417aa26679eb3cf16396ddab4bc55fa74e616e4` |

HTTP1 cross-check: official SDK tag v1.68.2 resolved to immutable
**f66d2e6fdc51c4528c99bb25a8fbca6f9b9b872d (H)**. Read H
`src/openai/_base_client.py` (SHA256
`10b416dad5b1b9621c602263aabc24270395499dccb29fd09127c681e89d354d`):
default HTTPX client does not opt into HTTP2. H `pyproject.toml` permits HTTPX
`>=0.23.0,<1` (SHA256 `a9d3ad2a6eab97f62dfc408b6a4d3251982b87bfd1f424bbefeb13317ae58d6a`).
Read [HTTPX 0.28.1 default transport](https://github.com/encode/httpx/blob/26d48e0634e6ee9cdc0533996db289ce4b430177/httpx/_transports/default.py)
at `26d48e0634e6ee9cdc0533996db289ce4b430177`: http1=true/http2=false;
SHA256 `03379a454c95c0271c4f2c8d25ec437f49f57457f3cf2769748420bf0ecf2e79`.
This proves documented SDK HTTP1 eligibility, not live endpoint availability or
current httpx2 defaults. Ordinary Chat sends a finite JSON body then receives
JSON/SSE; no duplex or overlapping exchange required. S also explicitly handles
HTTP/1.1 streams. SDK redirects/retries/pools/auth refresh are NOT adopted.

S LICENSE and file headers read; generated files identify generation from OpenAPI.
Pinned recursive tree contained no NOTICE path. Proposed copied code, algorithms,
vendor examples and installed notices: **none**. Only wire facts and original
SYNTHETIC fixtures below; future copying requires a fresh notice audit. Public
SDK license is not account entitlement or a service-terms authorization. API-key
offline protocol definition needs no client registration or paid/live proof.
Real use requires separately authorized saved account/key/model, data and costs.

## Exact binding and boundaries

- Source `openai`, family Chat, origin index 0 = `https://api.openai.com` only;
  POST escaped path `/v1/chat/completions`, query empty. No redirects or alternate
  hosts, organization, account or model substitution. Stateless full history;
  no server continuation IDs or PortableState required in this subset.
- Proposed header/signing profile `openai-chat-api-key-v1` uses existing P3
  `bearer` kind. Core alone injects `Authorization: Bearer <saved key>` and binds
  it to frozen account/authority. Worker supplies only approved Content-Type
  `application/json` and Accept `application/json` or `text/event-stream`.
  No SDK impersonation headers, Cookie, worker Authorization or new secret path.
  Organization/project headers are omitted in this minimal profile; accounts
  requiring explicit values need a separately reviewed fixed identity profile,
  never runtime fallback. Secrets never enter WebView, errors, logs or fixtures.
- Effective `model` is the user-saved upstream ID verbatim, not the caller's
  routing alias or a guessed current model. Fixture `synthetic-chat-model` is
  **not** an available OpenAI model. No prefix, discovery call or automatic effort
  translation. This contract defines non-reasoning text/function wire behavior;
  per-model thinking/effort restrictions remain unverified.
- Preserve existing Core admission: single strict UTF-8 JSON object, recursive
  duplicate-key/depth checks, n omitted or literal 1; nonempty messages; only
  system/user/assistant/tool, string or text-only parts; function tools only;
  no legacy function_call, developer/multimodal ingress expansion. Tool history
  must resolve each pending ID once before another turn; orphan, duplicate and
  unresolved results reject before egress. Reject routing overrides `provider`,
  `models`, `route`, `transforms`, `plugins`, `base_url`, `api_key`.
- Assemble frozen model and approved overlays in existing order then revalidate
  selected limits. Both max_tokens and max_completion_tokens together reject;
  effective supplied limit must be positive and within saved output limit. Do
  not invent vendor context/output limits. Stream is boolean; streaming defaults
  include_usage=true only when absent, explicit false remains false. Nonstream
  fixture omits stream_options. This subset supplies no reasoning overlay.
- Unknown non-routing JSON fields remain raw where current guards allow, without
  float conversion or destructive vendor-wide allowlists. Unknown response extras
  likewise preserved. This is lossless forwarding, NOT advertised support for
  extras such as reasoning, audio, strict-schema generation or service tiers.
  They cannot alter transport authority, bypass known-field validation or imply
  model compatibility. No execution of tools by Core/worker.
- P3 seals full request, applies minimum of granted and existing bounds: request
  hard cap 512 MiB decoded (the shared live-request byte budget may be lower),
  JSON depth 64, SSE event 1 MiB, nonstream response 32 MiB. Streaming uses
  bounded frames/backpressure, not whole-stream accumulation. Tool identity plus
  accumulated arguments must have a bounded per-operation 1 MiB codec budget;
  overflow fails, never truncates silently. P3 header/credit/body budgets and
  30min total/120s no-progress limits remain stricter than gateway lifetime.
  P3 fresh private HTTP1 transport only: no h2, proxy, pool, retry, second dial,
  redirect or upload replay. Configured proxy is unsupported, not bypassed.

## Response, terminal and accounting contract

Nonstream: HTTP 200 JSON, exactly choice index 0 with assistant message and content
string/null; function calls have distinct nonempty ID/type=function/name and string
arguments. Preserve extras/refusal and the exact finish_reason. `stop` means normal
stop, `tool_calls` yields calls for the client, `length` is output-limited and
`content_filter` is filtered, not fabricated successful text. Legacy function_call
and unknown finish modes are outside this offline subset, not mapped to stop.

SSE: HTTP 200 text/event-stream. Parse complete LF or CRLF frames, arbitrary byte
splits including within UTF-8 and JSON escapes; comments/unknown SSE fields do not
produce content or retry. Assemble by choice 0/tool index, not arrival order.
Missing/null optional delta fields mean no update. Repeated identical ID/name is
allowed; changing one, reusing one ID for two indexes, or ending a tool call without
ID/name/type fails. Concatenate argument strings literally; do not parse partial
JSON or execute arguments. Malformed JSON *inside* a completed argument string is
model output, not necessarily malformed Chat: preserve for client validation (SDK
explicitly warns arguments may be invalid). The valid golden strings below parse.

Require a non-null recognized finish for choice 0 before exact `data: [DONE]`.
After finish only the optional usage-only chunk and comments precede DONE; no more
content/tool deltas or second finish. Empty choices is allowed only with usage
object, not usage:null. DONE is the terminal; do not fabricate it on EOF/error.
Duplicate terminal if presented to the codec is invalid; no network drain beyond
terminal merely to look for another frame. Finish alone, usage alone, truncated
frame or EOF before DONE fails. These stronger per-call checks are future family
work, **not claims about today's gateway**, which terminates at first DONE and
observes rather than requires finish_reason.

Usage maps prompt_tokens→InputTokens, completion_tokens→OutputTokens,
prompt_tokens_details.cached_tokens→CachedTokens; cached is a subset of prompt,
not additional input. Absent/null usage or counters are unknown, not zero. Final
usage is cumulative, not added per delta. total_tokens is not used to infer missing
counts; reasoning/cache-write subtotals are not added to completion/prompt. Invalid
negative/fractional/overflow counters or cache>prompt remain invalid, never zero.
Existing NormalizeChat also has a compatible-vendor fallback
prompt_cache_hit_tokens; that field is not OpenAI evidence or a cache guarantee.

HTTP errors: any non-2xx is failure, JSON error envelope is diagnostic only; never
expose provider messages/bodies. Preserve only Core-safe status/Content-Type and
Retry-After where allowed. 401/403 no refresh/retry; 400/413 no retry. SSE error
before commit becomes sanitized local failure; after commit close as failed without
forwarding the error payload or appending DONE. Cancellation always cancels transport.
Exactly one send per adapter invocation. Only existing explicit Core policy can
make a second attempt on eligible complete uncommitted 429/502/503/504, never the
worker. Upload not observed complete at final headers → transport_interrupted,
even if diagnostic status=429; interrupted body likewise not eligible HTTP failure.

## SYNTHETIC literal goldens (not vendor traffic)

F1 nonstream request, exact wire JSON; HTTP headers are the binding above, with a
fake key supplied solely by a future fake Core harness. Saved output bound ≥16.

```json
{"model":"synthetic-chat-model","messages":[{"role":"user","content":"SYNTHETIC ping"}],"stream":false,"max_completion_tokens":16}
```

F1 HTTP 200 application/json response; expected input=4/output=2/cache=0, stop.

```json
{"id":"chatcmpl-synthetic-text","object":"chat.completion","created":0,"model":"synthetic-chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"SYNTHETIC pong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6,"prompt_tokens_details":{"cached_tokens":0}}}
```

F2 streaming parallel-tool request (full body, not shorthand):

```json
{"model":"synthetic-chat-model","messages":[{"role":"user","content":"SYNTHETIC lookup A and B"}],"stream":true,"stream_options":{"include_usage":true},"parallel_tool_calls":true,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]}}}],"tool_choice":"auto"}
```

F2 HTTP 200 text/event-stream response, **including a blank line after DONE**.
All nonfinal usage values below are literally null, not zero counters. Tool 1
finishes its string before tool 0; identity is still by index.

```sse
data: {"id":"chatcmpl-synthetic-tools","object":"chat.completion.chunk","created":0,"model":"synthetic-chat-model","choices":[{"index":0,"delta":{"role":"assistant","content":null},"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-synthetic-tools","object":"chat.completion.chunk","created":0,"model":"synthetic-chat-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-synthetic-A","type":"function","function":{"name":"lookup","arguments":"{\"key\":"}},{"index":1,"id":"call-synthetic-B","type":"function","function":{"name":"lookup","arguments":"{\"key\":"}}]},"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-synthetic-tools","object":"chat.completion.chunk","created":0,"model":"synthetic-chat-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"B\"}"}},{"index":0,"function":{"arguments":"\"A\"}"}}]},"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-synthetic-tools","object":"chat.completion.chunk","created":0,"model":"synthetic-chat-model","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":null}

data: {"id":"chatcmpl-synthetic-tools","object":"chat.completion.chunk","created":0,"model":"synthetic-chat-model","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":8,"total_tokens":28,"prompt_tokens_details":{"cached_tokens":0}}}

data: [DONE]

```

Expected F2 tool 0 `call-synthetic-A`/lookup/`{"key":"A"}`; tool 1
`call-synthetic-B`/lookup/`{"key":"B"}`; usage 20/8/0, terminal tool_calls.
F3 full-history next request preserves both assistant calls and both tool results;
out-of-order results are intentional and correlate by ID, not array position.

```json
{"model":"synthetic-chat-model","messages":[{"role":"user","content":"SYNTHETIC lookup A and B"},{"role":"assistant","content":null,"tool_calls":[{"id":"call-synthetic-A","type":"function","function":{"name":"lookup","arguments":"{\"key\":\"A\"}"}},{"id":"call-synthetic-B","type":"function","function":{"name":"lookup","arguments":"{\"key\":\"B\"}"}}]},{"role":"tool","tool_call_id":"call-synthetic-B","content":"SYNTHETIC result B"},{"role":"tool","tool_call_id":"call-synthetic-A","content":"SYNTHETIC result A"}],"stream":false}
```

F3 response, unknown usage (all three observations null):

```json
{"id":"chatcmpl-synthetic-final","object":"chat.completion","created":0,"model":"synthetic-chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"SYNTHETIC both received"},"finish_reason":"stop"}],"usage":null}
```

F4 zero-vs-unknown usage objects (independent accounting cases, not SSE frames):

```json
[{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":0}},{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6},{"prompt_tokens":null,"completion_tokens":null,"prompt_tokens_details":{"cached_tokens":null}}]
```

Expected respectively complete (0,0,0), partial (4,2,null), missing
(null,null,null). Deleting usage entirely has the same unknown result as null.
F5 HTTP 429 application/json body, Retry-After: 2 (synthetic):

```json
{"error":{"message":"SYNTHETIC throttled","type":"rate_limit_error","param":null,"code":"rate_limit_exceeded"}}
```

F5 complete upload + complete body + uncommitted: HTTP failure, one worker send;
Core may consider explicit failover policy. Same bytes/status arriving before
observed upload completion: transport_interrupted/early_final_response,
UploadComplete=false, BodyComplete=false; diagnostic 429 grants no retry. Complete
upload but Content-Length longer than received body: transport_interrupted, no
retry. Replacing status with 401/403 always yields failure without auth fallback.

F6 stream failure uses this complete event in place of F2's terminal/usage/DONE:

```sse
data: {"error":{"message":"SYNTHETIC interrupted","type":"server_error","code":"synthetic_error"}}

```

Expected failed stream, no DONE, usage unknown if no prior object. A truncation
case is exactly F2 bytes up to (but excluding) its finish event, followed by EOF:
two completed argument strings do NOT turn EOF into success. Another case removes
the terminating blank line of a data event: reject the unterminated event. An
include_usage=false variant removes F2's usage-only frame and changes the request
flag to false: finish + DONE succeeds with usage unknown, not zero.

## Mature Core reuse versus future P6 work

Read actual current files, not a sibling implementation:

| Existing helper | Fit / work still needed |
| --- | --- |
| `internal/gateway/request.go` ValidateRequest/ValidateSelectedRequest, `validate.go` | strict ingress, single choice, text/tool guards and full-history ID validation; retain unchanged client protocol |
| `internal/upstream/assemble.go` AssembleBody | raw-preserving model/overlay/usage-flag assembly; revalidate frozen result, no invented effort mapping |
| same file PrepareRequest | mature fixed Chat request/header semantics; credential-taking legacy helper is **Core-only**, not callable with secrets in worker. P3 must replace actual sending/injection, not pass PreparedRequest with key over IPC |
| `internal/gateway/sse.go` bounded scanner / ParseSSE | LF/CRLF, split reads, exact DONE, truncation; production scanner is private, not an existing exported worker API |
| `internal/gateway/chat_shape.go` | known shape and stable per-index ID/name validation, unknown extras retained; does not ensure completed tool identities/argument budgets/cross-index uniqueness |
| `internal/gateway/relay.go`, `commit.go` | safe headers, sanitized errors, raw relay, finish observation, usage extraction and irreversible commit; does not enforce the stronger finish sequence above |
| `internal/usage/normalize.go` NormalizeChat | nullable nonnegative counters/cache≤prompt, unknown≠0; reuse, no new billing formulas |

Future fresh implementer after parent review and P2–P5 prerequisites: map frozen
Chat body to P6 WireRequest, then P3 exchange; shared family Decode emits existing
headers/data/usage/terminal Events and Outcome. Reuse/extract mature bounded parsing
with shared tests as needed, not a new Gateway or vendor SDK algorithm port. Add
only missing bounded tool/finish state above; errors cannot reset CommitGate or
reclassify P3 transport errors. No per-vendor process, secret IPC or custom crypto.
Other compatible entries still require independent origin/auth/model/usage dossiers.

Acceptance remains future `TestChatConformance` and `TestEntryConformance/openai`
through real P3 fake worker/HTTP transport and gateway, not JSON self-comparison.
Include F1–F6, every SSE byte split plus multibyte text mutation, explicit false
usage, null/zero/missing cache, repeated and changed identities, orphan/duplicate
tool results, oversized event/arguments, unknown raw extras, strict duplicate JSON,
length/content_filter, missing finish/DONE, SSE errors before/after commit, cancel,
and complete versus interrupted 429 with send counts. Test tool_choice none,
required and named-function request encodings separately; schema presence alone
does not prove every real model accepts them. No provider calls in this acceptance.

## Scoped status and residual gates

READY_FOR_OFFLINE means facts sufficient to propose the bounded codec, **not an
independent review approval or passing implementation**. Candidate scopes only:
authentication=ordinary API-key Bearer/no org-project override;
request_protocol=existing text/function Chat ingress to Chat upstream;
model_selection=verbatim saved ID; streaming=bounded JSON SSE lifecycle above;
tools=function parallel/two-turn identity without execution;
usage=prompt/completion/cache nullable observations. All six need later offline
test evidence before supported. Reasoning has no ready submodel mode here.

Remaining INTERNAL_RESEARCH_REQUIRED: real-model effort/thinking/tool restrictions,
Responses and Chat↔Responses conversion/state/terminal mapping, realtime/audio/
vision/custom tools, org/project-specific profiles and alternate authentication,
discovery/metadata/pricing/promotions/quota/balance/checkin/context/output/rate limits
and every other uncovered 17-cell submode. No live account entitlement asserted.
Full-source openai remains research-required; no live proof is required merely to
define this offline subset. Parent independent review, P2–P5 Core prerequisites,
implementation, fake conformance, independent tester/reviewer and evidence digests
are explicit residual delivery gates. This document cannot authorize production.

Documentation validation only: relative links, UTF-8/whitespace, fenced JSON,
SSE framing/data JSON and tool ID/argument correlation checked statically. No
product tests/builds or live tests run; static syntax is not parser conformance.
