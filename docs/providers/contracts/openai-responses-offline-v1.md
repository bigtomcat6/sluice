# OpenAI API-key Responses — offline upstream subset v1

**DRAFT / READY_FOR_OFFLINE only for the bounded text/refusal/function codec
below, pending independent parent review.** Live conformance: **NOT_RUN**. This
is neither a full OpenAI source-entry readiness claim nor a supported capability.
Cross-protocol reasoning migration and Chat↔Responses conversion are explicit
gates, not silent losses. The original draft's broader implementation is
**NOT_RUN**; the gateway response boundary is implemented and unit-tested
offline per the 2026-11-22 amendment below, which supersedes conflicting
response statements.

## Authority and provenance

Child of P6 spec (`docs/superpowers/specs/2026-10-31-provider-p6-adapters.md`, parked branch `feat/magpie-compatibility-corpus`)
and P6 plan (`docs/superpowers/plans/2026-10-31-provider-p6-adapters.md`, parked branch `feat/magpie-compatibility-corpus`), subject
to P3 F3 (`docs/superpowers/specs/2026-10-31-provider-p3-worker.md`, parked branch `feat/magpie-compatibility-corpus`).
[Chat](openai-chat-offline-v1.md) and
[Messages](anthropic-messages-offline-v1.md) supply sibling scope conventions,
not interchangeable wire contracts. P2–P5 prerequisites remain unchanged.

Read 2026-11-01 local: official mutable documentation
<https://platform.openai.com/docs/guides/streaming-responses> and
<https://platform.openai.com/docs/guides/function-calling> (public fetches
succeeded). They describe finite JSON POST plus semantic SSE, parallel calls,
call_id results, manual full-history turns, and the requirement to carry reasoning
items with tool outputs. Their publisher revision is not exposed. No examples
from those pages are copied. No api.openai.com request was made.

Immutable official SDK revision **S=0dcd904bc2fed26c737d9740bca5f6b0ecc4cb7f**,
same revision as sibling Chat research. Exact source URL construction for every
path in the table: `https://raw.githubusercontent.com/openai/openai-python/`
+ S + `/` + path. Human-readable immutable tree:
<https://github.com/openai/openai-python/tree/0dcd904bc2fed26c737d9740bca5f6b0ecc4cb7f>.
All table paths were fetched/read at S, not executed.

| Path (prefix `src/openai/` unless LICENSE) | Facts used |
| --- | --- |
| `lib/_client_auth.py` | default https://api.openai.com/v1, API-key Bearer; other auth/retry branches NOT adopted |
| `resources/responses/responses.py` | create uses POST /responses; separate retrieve/websocket paths not adopted |
| `types/responses/response_create_params.py` | model/input, stream/store/background, max_output_tokens includes reasoning, truncation disabled |
| `types/responses/function_tool_param.py` | flat type/name/parameters/strict, not Chat's nested function |
| `types/responses/response_input_item_param.py` | function_call_output string or content-list union; this subset only string |
| `types/responses/response_function_tool_call.py`, `response_function_tool_call_param.py` in same directory | arguments string, call_id distinct from optional item id, optional status; async/namespace/program caller excluded |
| `types/responses/response.py` | object=response, ordered output, nullable error/incomplete_details/usage, six response statuses |
| `types/responses/response_output_message.py`, `response_output_text.py`, `response_output_refusal.py` | assistant/message status/content, output_text annotations, refusal string; optional phase must not disappear |
| `types/responses/response_usage.py` | input/output/total, cached/cache_write input details, reasoning output details |
| `types/responses/response_stream_event.py` | discriminated event union, not Chat chunks or DONE |
| `types/responses/response_function_call_arguments_delta_event.py`, `response_function_call_arguments_done_event.py` | item_id/output_index/sequence_number, delta versus final arguments |
| `types/responses/response_content_part_added_event.py`, `response_text_delta_event.py`, `response_text_done_event.py`, `response_refusal_done_event.py` | item/output/content index domains, text/refusal final values, logprobs |
| `types/responses/response_output_item_done_event.py`, `response_completed_event.py`, `response_error_event.py` | item done is not response completion; final response snapshot; error code/message/param |
| `types/responses/response_reasoning_item.py` | summary/content/encrypted_content; completed item encryption may differ from added item; must carry completed value into history |
| `lib/streaming/responses/_responses.py` | identity checks, argument concatenation, completed output reconciliation; SDK tolerates wider snapshot forms than this strict subset |
| `LICENSE` | Apache-2.0, Copyright 2026 OpenAI |

Raw SHA256 anchors: response.py
`b7f94706e91b9e0c7e857b74c0ea2430ec4f3a8f645833e9490d33d57f6b8ee0`;
response_usage.py `aeeb1c2478edc163c375830f1cc8cdd5f94992639ef74f0a6fdbaf3ff904b5a1`;
response_reasoning_item.py `a407ce25e045d11f932d481b115496cf17bfd08600ad8842456eeae380e55e44`;
resources/responses/responses.py
`86130a834c60c1b7df85118cbc918e84d0a23c122099f1f4e931c1a39b35abfa`;
LICENSE `636eb7d79da9bb6d515a4b3fd417aa26679eb3cf16396ddab4bc55fa74e616e4`.
Generated type file headers identify OpenAPI generation. Proposed copied code,
algorithms and vendor fixtures: **none**; future copying requires notice audit.
Public SDK licensing does not establish account entitlement or service permission.
Offline schema research needs no client registration; real use needs separately
authorized account/key/model/data/costs and applicable terms. No auth broker work.

HTTP1 evidence actually re-read: official SDK historical revision
**H=f66d2e6fdc51c4528c99bb25a8fbca6f9b9b872d**, exact URLs:
<https://raw.githubusercontent.com/openai/openai-python/f66d2e6fdc51c4528c99bb25a8fbca6f9b9b872d/src/openai/_base_client.py>
and <https://raw.githubusercontent.com/openai/openai-python/f66d2e6fdc51c4528c99bb25a8fbca6f9b9b872d/src/openai/resources/responses/responses.py>.
H's default HTTPX client has no HTTP2 opt-in and Responses uses ordinary POST.
<https://raw.githubusercontent.com/encode/httpx/26d48e0634e6ee9cdc0533996db289ce4b430177/httpx/_transports/default.py>
explicitly defaults http1=true/http2=false. H is the v1.68.2 SDK reference from
the Chat contract; current S uses httpx2, whose defaults are not inferred here.
This and the HTTP streaming guide establish minimum serial HTTP1 eligibility,
NOT current endpoint/network/account live proof. No duplex or overlapping
exchange is needed; historical SDK retries/pools/redirects are not imported.

## Exact binding and request subset

- SourceEntryID `openai` only, not codex/chatgpt-api/Azure/Mantle/compatible hosts.
  Origin index 0 = `https://api.openai.com` (443); POST `/v1/responses`, query `[]`.
  No alternate origin/path, redirect, proxy fallback, or account/model substitution.
- Proposed HeaderProfile `openai-responses-api-key-v1`, SigningProfile
  `{kind:"bearer",profile_id:"openai-responses-api-key-v1"}` uses existing P3 kind.
  Core injects Authorization from the frozen saved API-key account. Worker may
  supply only Content-Type application/json and Accept application/json or
  text/event-stream. Core owns Host, length/framing and product User-Agent.
  No worker secrets, Cookie, org/project override, SDK fingerprint, version/beta,
  compression request or arbitrary headers. Explicit org/project identity is a
  separately reviewed profile, not a fallback. Unsupported encoded bodies fail.
- Model is the exact frozen user-saved upstream string; no trimming, prefixes,
  alias substitution, discovery or real-model availability assertion. Fixture
  `synthetic-responses-model` is deliberately not an available-model claim.
- One strict UTF-8 JSON object, no duplicate keys at any depth, trailing values,
  invalid surrogates or nonfinite numbers. Preserve string values, array order,
  schema integer precision. Unknown request fields/submodes reject before send.
  This is a **codec input grammar**, not admission of a new client protocol.
- Required model and nonempty input array. Input messages: role user/system/
  developer with string content, or content array of `{type:"input_text",text:string}`;
  assistant history uses complete supported output message items (including id,
  status, content and optional phase). No multimodal parts. Optional instructions
  is a string. This does not expand existing gateway roles/content admission.
- Emit explicit stream boolean (default false), store=false, background=false,
  truncation="disabled". Reject true store/background or any other truncation mode.
  Optional max_output_tokens is a positive int64 within frozen saved output bound;
  no invented vendor/model token limit or default. No Chat stream_options or n.
- Optional tools is an array of unique names, each flat `{type:"function",name,
  parameters,strict:false,description?}`. Name is nonempty ASCII letters/digits/
  underscore/hyphen, max 64 characters; parameters is a JSON Schema object, never
  executed or externally resolved. Explicit false avoids implicit strict-schema
  normalization. strict=true is outside this subset pending schema-mode fixtures.
  tool_choice absent/"auto"/"none" only; parallel_tool_calls optional boolean.
  No namespaces, defer_loading, async or programmatic caller.
- History function_call carries type, nonempty call_id/name, arguments string,
  optional nonempty id and status=completed when present. Function_call_output
  carries type, call_id and string output. For each preceding completed call batch,
  exactly one result per call_id before next user turn; no orphan/duplicate/missing
  result, no reused pending call_id. Order of results may differ from calls;
  preserve it. No tools are executed. A tool output saying failure is content,
  not a transport error or retry instruction. Each next turn is new caller admission.
- State=nil. previous_response_id, conversation, item references, retrieval,
  background/polling/cancel endpoints, websocket steering, compaction and server
  tool loops are excluded. Never auto-fetch missing history or issue follow-up.

Use minimum of frozen grant and existing bounds: request hard cap 512 MiB
decoded (the shared live-request byte budget may be lower), depth 64, SSE
event 1 MiB, nonstream JSON 32 MiB; P3 headers ≤16 KiB/64 exposed fields, transport
headers+trailers ≤64 KiB. Additional conservative codec budget: aggregate retained
item identities, text/refusal, argument buffers and snapshots ≤1 MiB per operation,
including copies; exceed → limit failure, never truncation. Sparse indexes use
bounded maps, never attacker-sized arrays. P3 credit limits (1 MiB aggregate,
256 KiB per stream), 120s no-progress/30min total and stricter current bounds apply.
No unbounded whole-stream buffering or disk content-store workaround.

## Response-boundary amendment (2026-11-22, implemented offline)

The gateway's `openai-responses` codec implements the response boundary below.
It supersedes conflicting response statements in this parked draft; the request
capability subset above is unchanged. Known bookkeeping members listed here are
also accepted when a client replays a delivered output item; unknown request
fields still reject.

- Unknown response-envelope members and unknown top-level members of known
  typed events are ignored when they carry no content. `status`, `error`,
  `output` and `usage` stay strictly validated.
- Unknown output item types, content-part types, event types, non-empty
  citations and unknown item/part fields still reject.
- `output_text` parts and text events accept absent, null or empty `logprobs`;
  non-empty log probabilities reject.
- `function_call` accepts `async:false` and `caller` null or
  `{"type":"direct"}`; other values or unknown caller members reject. These are
  validated bookkeeping and are not replayed.
- Assistant message `phase` round-trips through non-stream responses, typed SSE
  and replayed input, including an explicit null; an absent phase stays absent.
  Only assistant messages may carry it.
- Empty reasoning `summary` encodes as `[]`, never null. Reasoning `id`, item
  order and `encrypted_content` round-trip exactly on the same Responses path;
  they are never cached, decrypted, rewritten or logged.
- Non-empty `input_transformations` means the upstream dropped replayed
  reasoning. Content is delivered normally; only the finite `reason` values are
  logged (an unrecognized reason becomes `unknown`), never ids or other
  members, and they are not re-emitted to clients.

## Decode and terminal contract

Output is preserved Responses JSON/events plus P6 nullable UsageObservation,
safe typed failure and State=nil. Emit headers before data, usage and exactly one
local terminal; Core CommitGate remains authoritative. This does NOT define
Responses-to-Chat framing/finish reasons. Future conversion requires a dedicated
lossless reviewed contract before any gateway route can use this codec.

Nonstream: HTTP 200 application/json (charset allowed); strict object=response,
nonempty id, model string, created_at number, status and ordered output array.
Retain ordinary extra fields without interpreting them as authority. Model returned
may be a resolved alias; it never changes routing. Supported items:

1. message: nonempty unique id, role=assistant, status completed/incomplete;
   content array of output_text (text string, annotations empty array, absent/null/
   empty logprobs) or refusal (refusal string). Preserve optional phase
   commentary/final_answer. Nonempty annotations/logprobs are outside this subset.
2. function_call: fields above; streaming requires item id; nonstream may omit id
   as S allows. call_id is the result correlation key, NOT item id or array index.
   Status absent/completed allowed at completed response. Name must be declared,
   calls cannot violate tool_choice=none or parallel_tool_calls=false.

No assumption that output[0] is text, or that one output item means one response.
Empty output is a protocol possibility, not invented assistant text. A completed
response containing complete calls means caller action is pending, not final prose.
Refusal is preserved as refusal, never rewritten into success prose.

Response statuses: completed requires error/incomplete_details absent or null and
all items finished; failed is a failure with sanitized error, not content success;
incomplete is a distinct non-success outcome, preserving max_output_tokens or
content_filter reason and partial output, never an executable partial function.
Unknown/missing incomplete reason is safe unsupported failure, not stop.
queued/in_progress are intermediate only; nonstream receipt is unsupported, no
polling. cancelled is unsuccessful, no follow-up. Other future statuses fail closed.

### SSE state machine (strict local subset, not all SDK tolerated forms)

Parse HTTP 200 text/event-stream, LF/CRLF, blank-line dispatch, optional space after
colon, multiple data lines joined with LF, arbitrary byte splits including UTF-8.
Comments/empty keepalive frames ignored. id/retry fields never enable reconnect.
Require strict JSON object for data and type string. If event is supplied it must
equal data.type; absent event uses data.type. `[DONE]` is invalid, not terminal.
sequence_number is a nonnegative int64 strictly increasing per response (not IPC
seq, not required contiguous or starting at zero). Optional response_id, if present,
must equal the captured lifecycle response id. No allocating by sequence number.

| Event | Preconditions and action |
| --- | --- |
| response.created | exactly once; capture id/model; status=in_progress, output=[] in this subset |
| response.in_progress | optional once after created and before output; same id/model, status=in_progress/output=[] |
| response.output_item.added | next contiguous output_index starting 0; unique nonempty item id; capture immutable type/id/call_id/name/role/phase; message content=[] or function arguments="", status=in_progress (function status may be absent) |
| response.content_part.added | open message and matching item_id/output_index; next contiguous content_index per item; output_text text="", annotations=[] or refusal refusal=""; create open part |
| response.output_text.delta / response.refusal.delta | matching open part/type, append delta string literally; text logprobs empty in subset |
| response.output_text.done / response.refusal.done | once for matching open part, final text/refusal equals concatenated string; freezes value, does NOT close part/item/response |
| response.content_part.done | matching value-finalized part; final part equals accumulated part (ordinary extras preserved); close once |
| response.function_call_arguments.delta | matching open function item by output_index AND item_id; append literal delta, no partial JSON parsing/execution |
| response.function_call_arguments.done | once; final arguments equal concatenation; freeze arguments; not item/response completion |
| response.output_item.done | once for matching open item; all message parts closed or function arguments finalized; final identity/value agrees, status completed for normal path; close item |
| response.completed | once; same response id/model, status completed; every item closed; final output matches closed items in output_index order, with no new/missing/changed items; terminal success |
| response.failed / response.incomplete | same id/model, matching status; terminal unsuccessful; may interrupt open parts/items, which stay partial and non-executable; snapshot cannot contradict emitted identity/content prefixes; do not demand successful closure before recognizing failure |
| error | at any preterminal point, even before created: sanitized failure, never model content |

Parallel function items may remain open together; deltas/done may interleave and
close in reverse order. Content indexes are per item, not global. Reusing id at a
different output index, changed call_id/name, wrong domain index, duplicate done,
delta after value/part/item close, or final snapshot contradiction fails. Missing
item-done is NOT repaired by a response.completed snapshot in this strict subset,
even though S's general SDK can reconcile broader snapshot-only patterns.
Malformed final argument JSON is invalid model output: preserve the string as
non-executable diagnostic content and fail this function subset; do not repair it.
For successful calls require one complete strict JSON object, but do not promise
JSON Schema validation or execution by the router.

Unknown semantic event types, including future critical events, fail safely as
unsupported (no blanket ignore). Ordinary extra fields such as obfuscation are
preserved and never treated as text. Known excluded annotation/reasoning/hosted-tool
events also fail. This intentional subset policy trades forward compatibility for
no silent loss; it is not a vendor-wide unsupported claim.

Only response.completed/failed/incomplete or error terminates this subset. No
literal response.done exists here. Item-done, text-done, usage or EOF alone cannot
complete. Truncated frame/JSON/UTF-8 or EOF before response terminal fails. Reject
duplicate terminal and data/error after terminal if delivered in the same decoded
input/buffer; do not unbounded-drain the network to hunt late events. A P3 transport
failure observed before exchange completion still overrides apparent protocol
success; never hide Content-Length/chunk/trailer truncation. Terminal acceptance
does not reopen an already closed exchange. Partial downstream commit cannot reset.

### Reasoning preservation — same protocol only

S explicitly requires completed reasoning items, including encrypted_content,
for manual-history continuation; item.added's encryption can be incomplete. On
the Responses client → Responses upstream path the implemented boundary reads
reasoning items from non-stream output, typed SSE (`reasoning_summary_text` /
`reasoning_text` deltas and completed items) and replayed input, preserving
`id`, item order, summary text and `encrypted_content`. Empty summaries encode
as `[]`; sealed content is never stripped, cached, decrypted, rewritten or
logged. Requests carrying it keep only the privacy journal's hit summary, even
if another field was masked. Assistant message `phase` travels with that
history, including when it first appears on item completion or in the final
stream snapshot.

Reasoning request controls remain out of scope: `include` must be absent or
empty, and a `reasoning` object may carry only `effort`; summary/verbosity
requests and stateful or retrieval members still reject before send. Reasoning
is not converted across protocols or to a foreign target: sealed or signature
content outside the same Responses target fails as unsupported rather than being
stripped. `input_transformations` is diagnostic only, as amended above.

### Usage, errors and send count

Only terminal response usage is authoritative; interim usage is partial. Project
input_tokens→InputTokens, output_tokens→OutputTokens,
input_tokens_details.cached_tokens→CachedTokens. Missing/null usage, counters or
details mean unknown, not 0. Empty object likewise unknown. Counts must be int64
nonnegative integers; fractional/string/negative/overflow fail validation. Require
cached_tokens≤input_tokens and reasoning_tokens≤output_tokens when both known;
check cache_write_tokens≤input_tokens when supplied with input. Do not add cache,
cache-write or reasoning to totals; do not infer missing values from total_tokens,
or subtract reasoning to pretend output is visible text only. Preserve raw details;
P6 three-field usage is not full billing. Cumulative snapshots replace, never sum.
Terminal absence of usage yields null even if an earlier partial usage existed.

Any non-200 status is unsuccessful in this subset; error bodies are diagnostic
only, never exposed in errors/logs. 401/403 do not refresh/switch auth; 400/413 no
retry. Stream errors after commit close as failed, no fabricated terminal success.
Preserved data excludes raw error events and provider error messages embedded in
failed response snapshots: emit the safe typed failure instead, retaining only
validated partial content/usage internally as needed. Do not forward error text
under the guise of ordinary response extras.
One model send per admitted attempt; worker never retries. Only Core's existing
explicit policy may consider complete uncommitted 429/502/503/504. Early final
401/413/429 before observed successful upload is P3 transport_interrupted, status
diagnostic only, never eligible HTTP failover. Cancellation/consumer abandon closes
P3 transport and converges; no replay or rollback guarantee. No new error enum is
specified here: semantic failure labels map to existing safe Core errors.

## SYNTHETIC literal goldens

All examples newly authored, no vendor/user traffic; fake key never sent.
Core calculates framing/Content-Length; header order is immaterial.

### A. Full request and nonstream text response

```http
POST /v1/responses HTTP/1.1
Host: api.openai.com
Authorization: Bearer SYNTHETIC_NOT_A_KEY
Content-Type: application/json
Accept: application/json

{"model":"synthetic-responses-model","input":[{"role":"user","content":"SYNTHETIC ping"}],"stream":false,"store":false,"background":false,"truncation":"disabled","max_output_tokens":16}
```

HTTP 200 application/json:

```json
{"id":"resp_syn_a","object":"response","created_at":0,"model":"synthetic-responses-model","status":"completed","error":null,"incomplete_details":null,"output":[{"id":"msg_syn_a","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"SYNTHETIC pong","annotations":[]}]}],"parallel_tool_calls":true,"tool_choice":"auto","tools":[],"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}
```

Oracle: preserved output, completed, usage (4,2,0), State=nil, one send.
Refusal variant replaces the content array with the following, preserving refusal
classification even though response.status remains completed:

```json
[{"type":"refusal","refusal":"SYNTHETIC refusal"}]
```

### B. Full text SSE

A request with stream=true and Accept text/event-stream; HTTP 200 body:

```sse
event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_syn_b","object":"response","created_at":0,"model":"synthetic-responses-model","status":"in_progress","output":[],"parallel_tool_calls":true,"tool_choice":"auto","tools":[],"usage":null}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg_syn_b","type":"message","role":"assistant","status":"in_progress","content":[]}}

event: response.content_part.added
data: {"type":"response.content_part.added","sequence_number":2,"output_index":0,"item_id":"msg_syn_b","content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":3,"output_index":0,"item_id":"msg_syn_b","content_index":0,"delta":"SYNTHETIC pong","logprobs":[]}

event: response.output_text.done
data: {"type":"response.output_text.done","sequence_number":4,"output_index":0,"item_id":"msg_syn_b","content_index":0,"text":"SYNTHETIC pong","logprobs":[]}

event: response.content_part.done
data: {"type":"response.content_part.done","sequence_number":5,"output_index":0,"item_id":"msg_syn_b","content_index":0,"part":{"type":"output_text","text":"SYNTHETIC pong","annotations":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":6,"output_index":0,"item":{"id":"msg_syn_b","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"SYNTHETIC pong","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","sequence_number":7,"response":{"id":"resp_syn_b","object":"response","created_at":0,"model":"synthetic-responses-model","status":"completed","error":null,"incomplete_details":null,"output":[{"id":"msg_syn_b","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"SYNTHETIC pong","annotations":[]}]}],"parallel_tool_calls":true,"tool_choice":"auto","tools":[],"usage":null}}

```

Oracle: one text part, completed, all usage unknown. EOF after event 6 is failure,
not success. Refusal streaming mutation consistently changes part type/value and
delta/done names to refusal; done uses refusal rather than text and no logprobs.

### C. Parallel fragmented calls, then caller-owned second turn

Complete turn-1 request body, same path/auth, Accept text/event-stream:

```json
{"model":"synthetic-responses-model","input":[{"role":"user","content":"SYNTHETIC A and B"}],"stream":true,"store":false,"background":false,"truncation":"disabled","parallel_tool_calls":true,"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]},"strict":false}],"tool_choice":"auto"}
```

HTTP 200 text/event-stream body (B finishes before A):

```sse
event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_syn_c","object":"response","created_at":0,"model":"synthetic-responses-model","status":"in_progress","output":[],"parallel_tool_calls":true,"tool_choice":"auto","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]},"strict":false}],"usage":null}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc_syn_a","type":"function_call","call_id":"call_syn_a","name":"lookup","arguments":"","status":"in_progress"}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":2,"output_index":1,"item":{"id":"fc_syn_b","type":"function_call","call_id":"call_syn_b","name":"lookup","arguments":"","status":"in_progress"}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","sequence_number":3,"output_index":0,"item_id":"fc_syn_a","delta":"{\"key\":"}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","sequence_number":4,"output_index":1,"item_id":"fc_syn_b","delta":"{\"key\":\"B\"}"}

event: response.function_call_arguments.done
data: {"type":"response.function_call_arguments.done","sequence_number":5,"output_index":1,"item_id":"fc_syn_b","arguments":"{\"key\":\"B\"}"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":6,"output_index":1,"item":{"id":"fc_syn_b","type":"function_call","call_id":"call_syn_b","name":"lookup","arguments":"{\"key\":\"B\"}","status":"completed"}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","sequence_number":7,"output_index":0,"item_id":"fc_syn_a","delta":"\"A\"}"}

event: response.function_call_arguments.done
data: {"type":"response.function_call_arguments.done","sequence_number":8,"output_index":0,"item_id":"fc_syn_a","arguments":"{\"key\":\"A\"}"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":9,"output_index":0,"item":{"id":"fc_syn_a","type":"function_call","call_id":"call_syn_a","name":"lookup","arguments":"{\"key\":\"A\"}","status":"completed"}}

event: response.completed
data: {"type":"response.completed","sequence_number":10,"response":{"id":"resp_syn_c","object":"response","created_at":0,"model":"synthetic-responses-model","status":"completed","error":null,"incomplete_details":null,"output":[{"id":"fc_syn_a","type":"function_call","call_id":"call_syn_a","name":"lookup","arguments":"{\"key\":\"A\"}","status":"completed"},{"id":"fc_syn_b","type":"function_call","call_id":"call_syn_b","name":"lookup","arguments":"{\"key\":\"B\"}","status":"completed"}],"parallel_tool_calls":true,"tool_choice":"auto","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]},"strict":false}],"usage":{"input_tokens":20,"output_tokens":8,"total_tokens":28,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}}

```

Oracle: output ordered A,B regardless of closing order, exact arguments
`{"key":"A"}` / `{"key":"B"}`, usage (20,8,3), completed with two pending
caller actions; zero tool executions/automatic second sends.

Full turn-2 request, new admission, Accept application/json, reversed result order:

```json
{"model":"synthetic-responses-model","input":[{"role":"user","content":"SYNTHETIC A and B"},{"id":"fc_syn_a","type":"function_call","call_id":"call_syn_a","name":"lookup","arguments":"{\"key\":\"A\"}","status":"completed"},{"id":"fc_syn_b","type":"function_call","call_id":"call_syn_b","name":"lookup","arguments":"{\"key\":\"B\"}","status":"completed"},{"type":"function_call_output","call_id":"call_syn_b","output":"SYNTHETIC result B"},{"type":"function_call_output","call_id":"call_syn_a","output":"SYNTHETIC result A"}],"stream":false,"store":false,"background":false,"truncation":"disabled","parallel_tool_calls":true,"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]},"strict":false}],"tool_choice":"auto"}
```

HTTP 200 application/json response:

```json
{"id":"resp_syn_final","object":"response","created_at":0,"model":"synthetic-responses-model","status":"completed","error":null,"incomplete_details":null,"output":[{"id":"msg_syn_final","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"SYNTHETIC both received","annotations":[]}]}],"parallel_tool_calls":true,"tool_choice":"auto","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]},"strict":false}],"usage":null}
```

Oracle: completed, usage (null,null,null), one send for this separate admission.
Using fc_syn_a as result call_id, duplicate results or omitting B → zero egress.

### D. Failure and incomplete literals

Standalone error SSE, valid even before created:

```sse
event: error
data: {"type":"error","sequence_number":0,"code":"server_error","message":"SYNTHETIC private diagnostic","param":null}

```

Oracle: failure, sanitized diagnostic, no completed output/no retry. Insert with
an increased sequence after a text delta for committed-partial failure.

Nonstream failed and incomplete response bodies, each independent HTTP 200 case:

```json
[{"id":"resp_syn_failed","object":"response","created_at":0,"model":"synthetic-responses-model","status":"failed","error":{"code":"server_error","message":"SYNTHETIC failure"},"incomplete_details":null,"output":[],"parallel_tool_calls":true,"tool_choice":"auto","tools":[],"usage":null},{"id":"resp_syn_limit","object":"response","created_at":0,"model":"synthetic-responses-model","status":"incomplete","error":null,"incomplete_details":{"reason":"max_output_tokens"},"output":[{"id":"msg_syn_partial","type":"message","role":"assistant","status":"incomplete","content":[{"type":"output_text","text":"SYNTHETIC partial","annotations":[]}]}],"parallel_tool_calls":true,"tool_choice":"auto","tools":[],"usage":{"input_tokens":4,"output_tokens":16,"total_tokens":20,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}]
```

Oracle first failure/unknown usage; second incomplete limit/(4,16,0), not completed
answer. content_filter mutation remains filtered incomplete. Streaming versions
wrap each object in matching response.failed/response.incomplete after created
with the same id/model; no need to fabricate item closure on unsuccessful exit.

HTTP error example:

```http
HTTP/1.1 429 Too Many Requests
Content-Type: application/json
Retry-After: 2

{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"SYNTHETIC throttled","param":null}}
```

Oracle: complete upload/body + uncommitted permits only existing Core policy
consideration; worker sends once. Early headers or truncated HTTP body → interrupted,
no eligibility. 401/403 mutation never retries or switches auth/model.

## Static and future conformance oracles

- B/C every byte split, multibyte text mutation `雪`, CRLF and multiline data must
  preserve strings and order. Remove final blank line → truncated frame; remove
  response.completed → interrupted even after all item-done events.
- Duplicate/reordered sequence, mismatched event/type or response_id, changed
  lifecycle id/model, cross-item content index, reused item/call ID, changed final
  arguments, extra final output, done before added, delta after done, duplicate
  terminal, late error, `[DONE]` or unknown semantic event → failure, not success.
- Usage A deleting usage or setting null/{} → (null,null,null); deleting only
  cached_tokens → (4,2,null); all counters explicitly zero → (0,0,0). cached=5 with
  input=4, reasoning=3 with output=2, negative/fractional/string/overflow fail.
  A reasoning_tokens=1/output=2 maps OutputTokens=2, not 3 or 1; this accounting
  observation alone does not admit reasoning content or a model policy.
- Unknown output item, hosted-tool or content-part types → unsupported without
  stripping. Same-protocol reasoning including `encrypted_content` is preserved
  per the amendment; foreign sealed or signature content fails closed. Any
  preceding commit remains partial failure. No second request, general content
  store or PortableState.
- Bounds, cancellation before/after accept, callback failure/abandon, protocol
  terminal followed by observed transport failure, complete versus early 429 and
  exact send count require future P3 fake-worker/fake-HTTP tests, not self-generated
  JSON comparison. No real SDK execution is necessary or permitted by this draft.

## Ready versus blocked scopes

**READY_FOR_OFFLINE pending parent review:** source facts and strict upstream
text/refusal JSON/SSE lifecycle, saved model encoding, base API-key binding,
parallel direct function identity/two-turn string outputs, nullable usage and HTTP1
eligibility. This is source-scoped codec readiness, not entry activation or PASS.

**INTERNAL_RESEARCH_REQUIRED / separate review:** lossless accepted Chat input to
Responses and reverse conversion (current gateway Chat shapes cannot carry arbitrary
Responses items); cross-protocol reasoning migration or a caller-owned sealed
carrier; real-model effort/tool compatibility; strict-schema and forced-tool modes;
org/project profiles; discovery/metadata/pricing/limits/quota/balance/checkin and
other uncovered 17-cell submodes. Bounded reads above found public schemas, so these
are not falsely labeled unavailable vendor contracts or external authorization
blockers.

Stateful previous_response_id/conversations, background/polling, hosted tools
(web/file search, computer, code interpreter, MCP, image generation), audio/vision,
custom tools, websocket and storage/retrieval operations are deliberately excluded
from this contract, not removed from P6 goals. No implicit follow-up or new Core
permission can unblock them. Live account availability remains LIVE_NOT_RUN.

Next allowed action: independent parent review of this document. Only after that
and P2–P5 prerequisites may a fresh implementer materialize the scoped family
fixtures and codec. End-to-end TestResponsesConformance/TestEntryConformance/openai
through gateway additionally needs settled conversion, then independent tester and
reviewer; a standalone codec PASS cannot mark the whole source or its 17 cells PASS.

Document-only validation passed: 6 JSON fences, 2 HTTP JSON bodies and 20 SSE
events; framing/type/sequence, text/argument assembly, final snapshot equality,
two-turn tool ID correlation, local links, final newline and whitespace. Explicit
content checks cover this untracked file; git diff --check also returned clean
but alone does not validate untracked content. These are not product conformance;
builds/product tests, accounts,
provider APIs, installation, services/apps, real-state access and commits NOT_RUN.
