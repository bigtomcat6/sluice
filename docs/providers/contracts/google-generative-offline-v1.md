# Native Google Generative API — bounded offline contract v1

**DRAFT / READY_FOR_OFFLINE for the bounded upstream codec below, pending
independent review.** Implementation, product conformance and live availability:
**NOT_RUN**. No capability cell is supported by this document. All 17 cells for
the full `google` entry remain unsatisfied; neither 78 entries nor 1326 cells are
complete. This is native REST `generateContent`/`streamGenerateContent`, not the
reference Google OpenAI-compatible preset, a new native ingress, Vertex, OAuth,
the `gemini` native-login entry, or a Chat↔Google conversion contract.

## Authority, provenance and research limits

Child of P6 spec (`docs/superpowers/specs/2026-10-31-provider-p6-adapters.md`, parked branch `feat/magpie-compatibility-corpus`)
and P6 plan (`docs/superpowers/plans/2026-10-31-provider-p6-adapters.md`, parked branch `feat/magpie-compatibility-corpus`), subject
to P3 (`docs/superpowers/specs/2026-10-31-provider-p3-worker.md`, parked branch `feat/magpie-compatibility-corpus`).
[google readiness](../readiness/google.md) describes a **different** C1 preset:
`/v1beta/openai/chat/completions` with Bearer authentication. It is not replaced
or promoted here. [Chat](openai-chat-offline-v1.md) and
[Messages](anthropic-messages-offline-v1.md) supply handoff conventions, not
Google wire facts. No other document or evidence record is changed.

Observed 2026-11-01 local, public read-only documentation/GitHub GETs only.
Documentation pages are mutable; their retrieval is not a live model probe.
Official `googleapis/python-genai` main resolved through GitHub API to immutable
commit **96f0f5a3106bdb240ce7c05be243754f85b6491e** (S), dated
2026-10-30T23:57:53Z. Source paths below are at S, not floating main.

| Ref | URL / facts actually read |
| --- | --- |
| D1 | https://ai.google.dev/api/generate-content — native endpoints, Content/Part, function IDs, safety/finish/block enums, UsageMetadata |
| D2 | https://ai.google.dev/gemini-api/docs/function-calling — currently predominantly **Interactions** examples; do not transplant its steps/events into GenerateContent |
| D3 | https://ai.google.dev/gemini-api/docs/thought-signatures — moved-page notice, directs to D4 |
| D4 | https://ai.google.dev/gemini-api/docs/thinking — explicitly distinguishes GenerateContent signatures attached to parts from Interactions thought steps; encrypted opaque representation. Interactions model policy/examples are NOT native-policy evidence |
| S1 | https://github.com/googleapis/python-genai/blob/96f0f5a3106bdb240ce7c05be243754f85b6491e/google/genai/types.py — Content, Part, FunctionCall/Response/Declaration, configs, enums and counters |
| S2 | https://github.com/googleapis/python-genai/blob/96f0f5a3106bdb240ce7c05be243754f85b6491e/google/genai/models.py — MLDev transforms, endpoint methods and literal `alt=sse`; rejects partial_args/will_continue for Developer API FunctionCall |
| S3 | https://github.com/googleapis/python-genai/blob/96f0f5a3106bdb240ce7c05be243754f85b6491e/google/genai/_api_client.py — direct origin, v1beta, x-goog-api-key, finite POST/SSE, HTTPX construction |
| S4 | https://github.com/googleapis/python-genai/blob/96f0f5a3106bdb240ce7c05be243754f85b6491e/google/genai/errors.py — error code/status/message envelope, non-200 failure |
| S5 | https://github.com/googleapis/python-genai/blob/96f0f5a3106bdb240ce7c05be243754f85b6491e/pyproject.toml — HTTPX >=0.28.1,<1, optional httpx2 |
| H | https://github.com/encode/httpx/blob/26d48e0634e6ee9cdc0533996db289ce4b430177/httpx/_transports/default.py — HTTPX 0.28.1 defaults http1=true/http2=false |
| L | https://github.com/googleapis/python-genai/blob/96f0f5a3106bdb240ce7c05be243754f85b6491e/LICENSE — Apache-2.0; source headers Copyright Google LLC |

Raw SHA256: S1 `1a435d319fb2cd9da117ab962433c53783c3e5ab71851762574700ec975a5350`;
S2 `c10b4942dc2c05f3b4669d84ca23bc091b5933c168b67ded77eb824a70729d82`;
S3 `b179b80a126a35c98b98aeefa701950304c38c8a1e117136a2270a0901fd93e4`;
S4 `8858d9cd48655f9c0268515e687fc743a304640b2aa3bfdcb264288622ca67c0`.
Google documentation footer: CC BY 4.0 prose / Apache-2.0 samples. No code,
algorithm or vendor example copied; all fixtures authored SYNTHETIC. No copied
notice payload needed; any future source copying requires its own notice audit.
SDK license does not grant service/account entitlement. No credentials, signup,
account access, SDK execution/install, community execution, apps/services, paid
calls, inference endpoints, product tests or wire probes were used.

Source conflicts are bounded rather than guessed: S1's usage class docstring
says unsupported in Gemini API, but S2's MLDev response transform expressly maps
usageMetadata and D1 specifies it. D1 and those wire mappings take precedence over
that class comment. S1 permits broader function names than D1 FunctionCall text;
this contract chooses their conservative intersection below. D1 Tool prose still
mentions role `function`; D1 Content and S1 Content use user/model. This subset
uses explicit user results, never adds a third role. Interactions DONE, steps,
continuation/storage and thinking policies are not GenerateContent facts.

## Exact transport binding and Core authority

- Proposed native profile `google-generative-apikey-v1`, family G1; origin index
  0 is exactly `https://generativelanguage.googleapis.com`, TLS 443. POST only.
  Nonstream escaped path `/v1beta/models/{savedSegment}:generateContent`, query
  `[]`. Stream path `/v1beta/models/{savedSegment}:streamGenerateContent`, typed
  query exactly `[{"key":"alt","value":"sse"}]`, RawQuery `alt=sse`.
- Frozen model mapping contains the **bare saved upstream model segment**,
  conservatively `[A-Za-z0-9][A-Za-z0-9._-]*` within existing saved-value limits,
  excluding `.`/`..`. Core encodes that one segment and adds fixed `models/` and
  method suffix. Reject slash, backslash, percent, colon, query/fragment, URL,
  whitespace and already-prefixed `models/`; no trimming or double encoding.
  A routing alias is never a path. No model body field, discovery, latest-name
  replacement or endpoint fallback. Fixture `synthetic-saved-model` is fake.
- SigningProfile `{kind:"api_key",profile_id:"google-generative-apikey-v1"}`;
  HeaderProfile same ID. Core alone injects `x-goog-api-key` from frozen account
  material. No Bearer, query `key`, cookies, project override, SDK impersonation,
  quota-user/user-project header or credential IPC. Worker unsigned headers only
  Content-Type application/json and Accept application/json or text/event-stream.
  Core owns Host/framing/length/Connection and honest product User-Agent.
- P3 spec lines 70–73 already permit compiled per-contract api_key header profiles
  and sorted unique typed query. `alt=sse` is a static non-secret field within
  that mechanism, **not a new authority or user-permission request**. Inspection
  of this checkout found no internal/providerworker, provideroperation or
  providersigning implementation/profile registry yet (only providerpackage and
  providercapability directories). Thus this is NOT a claim that a compiled
  Google profile exists. Future P3 integration must register exact header/query
  allowlists and reject unknown/duplicate keys, alternate values and key-in-query.
  If actual Core later cannot express this approved mechanism, stop integration
  and report the concrete mismatch; do not silently relax a global allowlist.
- New native client ingress, arbitrary query/header forwarding, OAuth, arbitrary
  origins, h2/proxy/duplex or remote dereference would be **UNAPPROVED new
  authority**, not implicitly granted by this document. Normal P6 native fields
  below require ordinary independent review, not new user permission.
- D1's finite JSON upload followed by JSON/SSE, S3/S5 HTTPX path and H defaults
  establish offline HTTP/1 serial eligibility, not current network availability.
  No overlap, duplex, websocket or response-dependent upload is needed. Use P3
  fresh private HTTP1 only, no SDK transport/pools/redirects/retries/h2 fallback.
  Apply stricter Core/grant limits: request ≤512 MiB decoded hard cap (the
  shared live-request byte budget may be lower), depth ≤64, SSE event ≤1 MiB,
  nonstream ≤32 MiB, per-operation retained tool/signature/history codec buffer
  ≤1 MiB, bounded backpressure, 120s no-progress and 30min total ceilings. A
  caller's full history remains caller data, not worker persistence/PortableState.

## Strict native JSON subset

Reject duplicate keys recursively, trailing JSON, invalid UTF-8/surrogates,
nonfinite numbers, unknown fields/submodes and wrong types before egress. No
coercion from numbers to strings, enum case-folding or null-to-default. Optional
request fields may be absent, not null. Preserve strings, numeric JSON values,
array/part order and field presence; never round-trip arbitrary JSON via float64.
Scope restrictions here are not assertions that Google lacks other features.

| Field | Exact admitted grammar |
| --- | --- |
| contents | required nonempty ordered array of Content; full history, final role user |
| Content | role explicitly `user` or `model`; nonempty parts array. No assistant/system/tool/function role aliases |
| systemInstruction | optional Content with only nonempty text parts; role omitted; no insertion into contents |
| generationConfig | optional object; only candidateCount integer exactly 1 and maxOutputTokens integer 1..2147483647, additionally within saved output bound. No invented default/token limit |
| safetySettings | optional array of unique category/threshold objects; category one of HARM_CATEGORY_HARASSMENT, HARM_CATEGORY_HATE_SPEECH, HARM_CATEGORY_SEXUALLY_EXPLICIT, HARM_CATEGORY_DANGEROUS_CONTENT; threshold one of BLOCK_LOW_AND_ABOVE, BLOCK_MEDIUM_AND_ABOVE, BLOCK_ONLY_HIGH. Absence preserves server defaults; no automatic weakening after block |
| tools | optional array containing only functionDeclarations arrays; unique names globally, `[A-Za-z_][A-Za-z0-9_-]{0,127}`; optional string description; optional parameters as Schema below |
| Schema | object with type `OBJECT`, `ARRAY`, `STRING`, `NUMBER`, `INTEGER` or `BOOLEAN`; optional string description; OBJECT properties map and required unique string array naming existing properties; ARRAY requires items Schema; STRING optional unique string enum array. Root parameters type OBJECT. Property names `[A-Za-z_][A-Za-z0-9_]{0,63}`; other schema dialects/fields gated, no `$ref` resolution |
| toolConfig | optional `{functionCallingConfig:{mode:"AUTO"}}` or mode `NONE`; no forced ANY/VALIDATED or streamFunctionCallArguments |

Parts in user turns: text string or functionResponse. Model turns: text,
functionCall, or signature-only carrier. Exactly one content member per part,
except signature-only; optional `thought` boolean and `thoughtSignature` base64
string metadata on model parts only. Text may be empty (not discarded). Signature
bytes follow protobuf JSON base64 standard or URL-safe alphabet with/without
padding; validate encoding without canonicalizing the original string. Reject
empty signature, malformed encoding or excess size. Signature-only is preserved,
not converted to empty visible text. Unknown critical part kinds/fields fail closed.

- FunctionCall: required declared `name`, optional object `args` (absence retained,
  not rewritten to `{}`), optional nonempty string `id`. Never a JSON argument
  string, Chat index delta or executable command. Preserve nested values.
- FunctionResponse: required matching `name` and object `response`, optional
  nonempty `id`. `response.error` is caller tool-result data, not transport error.
  No functionResponse parts/media, scheduling, willContinue or nonblocking mode.
- If calls have IDs: unique within model turn; next user results match every
  outstanding ID **and name** once. Preserve result order; no position-based
  substitution. Mixed present/absent IDs, unknown/duplicate/missing results fail.
- ID-less native calls are documented. Ready correlation subset permits exactly
  one ID-less call and one same-name ID-less result in the next user turn, before
  optional text. Do not invent an ID. Multiple ID-less calls (even different
  names) remain a separate correlation gate, not an implicit array-index ID map.
  All results precede user text; no unresolved earlier calls or orphan results.
  Native history validation and part replay do not authorize conversion into the
  gateway's mandatory Chat tool_call_id. That mapping is **gated**.
- `thought:true` text is not ordinary visible answer text. Preserve all returned
  model parts, signatures and order in subsequent full history. Do not combine
  signed parts, strip signatures, synthesize dummy signatures, decrypt, inspect
  hidden reasoning, regenerate, log or cryptographically validate opaque bytes.
  A signature can accompany non-thought text or a function call. No portable
  credential/state storage. This preservation grammar is ready; real-model
  thinkingConfig/budget/effort policy and signed-history conversion are not.

## Responses, stream state, usage and failures

Only HTTP 200 with application/json (nonstream) or text/event-stream (stream),
optional charset, enters success-shape decoding. Unsupported content encoding
fails closed. Root fields in this subset: candidates, promptFeedback,
usageMetadata, optional string modelVersion/responseId. Other root fields gate
rather than disappear. Returned modelVersion does not change frozen routing.
Candidate has optional integer index exactly 0 (absent is implicit sole candidate,
retain absence), optional Content role model, optional finishReason and
safetyRatings. No multiple candidates. In nonstream require exactly one candidate
with terminal reason, or a recognized prompt block with no candidates.

SafetyRating: category from the four request categories, probability exactly
HARM_PROBABILITY_UNSPECIFIED/NEGLIGIBLE/LOW/MEDIUM/HIGH, optional boolean blocked;
unique category. Other categories/fields gate. PromptFeedback only blockReason
and safetyRatings. Accepted blockReason SAFETY/OTHER/BLOCKLIST/PROHIBITED_CONTENT:
typed blocked failure, never empty answer success or automatic rephrase.
Missing/empty candidates without a recognized block cannot complete.

FinishReason exact case-sensitive strings:

| Reason | Outcome |
| --- | --- |
| STOP | normal model turn, or tool handoff if complete functionCall parts present; Google does NOT use Chat `tool_calls` finish |
| MAX_TOKENS | bounded incomplete/token-limit result, never complete answer; no automatic continuation; do not release tool calls as executable completion |
| SAFETY, RECITATION, BLOCKLIST, PROHIBITED_CONTENT, SPII | filtered/blocked outcome; retain raw meaning/ratings, no fabricated content |
| LANGUAGE, OTHER, MALFORMED_FUNCTION_CALL, UNEXPECTED_TOOL_CALL, TOO_MANY_TOOL_CALLS | typed failed outcome, not STOP; no tool execution/repair/retry |
| absent or FINISH_REASON_UNSPECIFIED | nonterminal only in stream; null/wrong type invalid; cannot finish |
| CONTINUATION, image-specific or unknown enum | unsupported submode, fail closed. Never follow a continuation token |

SSE consists of data JSON GenerateContentResponse objects, **not** Interactions
events or OpenAI chunks. LF/CRLF, comments, multiple data lines joined by LF,
arbitrary byte/UTF-8 splits and optional one space after colon must work. Ignore
id/retry fields without reconnect. Allow absent/empty event name or `message`;
unknown named events fail closed. `[DONE]` is invalid here, not a terminal.

1. Open: each candidate's ordered parts are incremental output; retain each part
   and boundary exactly. Concatenated unsigned text for display is merely a
   projection, not a destructive history merge. `thought` text is separate.
2. Each functionCall is a whole object with whole args object in this subset.
   There is no concatenation of JSON strings or merging partial object fields.
   S2 explicitly excludes partialArgs/willContinue in Developer API; their
   presence gates the stream. Duplicate IDs across parts/chunks fail. ID-less
   repeated calls gate as ambiguous, not guessed fragments. Retain signatures
   at their original part position, including empty-text/signature-only chunks.
3. A candidate finish closes content once. Same-frame final parts allowed;
   afterward only usage-only objects (candidates absent or []) and comments.
   A prompt block closes as failed; candidate output and prompt block together
   are contradictory. Duplicate finishes, content after finish, unknown critical
   fields, unexpected functionResponse output and malformed JSON fail closed.
4. **Completion requires recognized finish/block AND clean HTTP body completion**
   with no unfinished SSE frame. No Google DONE marker. EOF without finish fails;
   finish followed by transport error also fails. A final blank-line-terminated
   data frame followed by clean EOF is the positive terminal oracle. Emit one
   P6 terminal only when exchange outcome is known, never manufacture upstream
   frames. Headers precede data; Core alone decides downstream commitment.

Codec result is preserved native data plus P6 UsageObservation, safe failure and
State=nil, not a new ingress/downstream protocol. On blocked output after any
committed text, terminate failed; do not rewrite already committed output or
pretend it passed safety. A future conversion must settle that representation.

UsageMetadata admitted counters: promptTokenCount, candidatesTokenCount,
cachedContentTokenCount, thoughtsTokenCount, toolUsePromptTokenCount,
totalTokenCount. Values nonnegative int32 JSON integers; missing/null explicitly
unknown, never 0. Wrong type/fraction/negative/overflow fails usage validation.
Extra breakdown fields are outside this subset and gated rather than silently
converted. Cache cannot exceed known prompt. Nonzero toolUsePromptTokenCount is
outside this no-hosted-tools subset; it cannot authorize a tool loop.

- InputTokens = promptTokenCount (includes cached input); CachedTokens =
  cachedContentTokenCount. Never add cache to prompt or infer cache=0.
- OutputTokens = checked candidatesTokenCount + thoughtsTokenCount **only if both
  known**, otherwise null. Raw candidates count remains available; absent thought
  count does not prove a nonthinking model. No inference from total or text length.
- Repeated stream usage is request-level snapshot data, not increments. Present
  counters replace prior observations; absent fields retain previous observation,
  explicit null resets to unknown. Never sum snapshots. Final Outcome is the last
  observed projection after clean completion; interrupted usage stays partial.
  This is token observation, not cost/pricing or a promise of full billing data.

HTTP non-200 is failure even with plausible candidates. Error object has integer
code, string status/message; details may be retained only inside bounded private
diagnostics, never forwarded/logged. Unknown/malformed envelope is generic safe
HTTP failure. An `error` object in an SSE data frame is terminal failure even at
200; no completion appended. No provider body/key/signature in public errors.
401/403 never refresh, retry, substitute headers/account/model or change region.
No adapter retry at all. Only existing explicit Core policy may consider complete
uncommitted HTTP 429/502/503/504; max two attempts, not an adapter second send.
P3 early-final 401/413/429 before observed upload completion remains
transport_interrupted/early_final_response; diagnostic status grants no failover.
Truncated HTTP body, stream error, consumer abandon, emit error or cancellation
closes/cancels transport, never resumes/replays. Cancel before send acceptance
means zero sends; after acceptance at most one consumed send, no remote rollback
guarantee. Tool-result turn requires a new caller admission. SDK automatic tools,
continuations, token counting, retries and discovery are expressly not adopted.

## SYNTHETIC literal goldens and static oracles

All values below are fake; no endpoint was invoked. HTTP framing length is Core
owned. Omitted usage means unknown. Each separate request consumes one admission.

### A — exact request and nonstream response

```http
POST /v1beta/models/synthetic-saved-model:generateContent HTTP/1.1
Host: generativelanguage.googleapis.com
x-goog-api-key: SYNTHETIC_NOT_A_KEY
Content-Type: application/json
Accept: application/json

{"systemInstruction":{"parts":[{"text":"Be concise."}]},"contents":[{"role":"user","parts":[{"text":"ping"}]}],"generationConfig":{"candidateCount":1,"maxOutputTokens":16},"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_MEDIUM_AND_ABOVE"}]}
```

HTTP 200 application/json:

```json
{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"pong"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":2,"thoughtsTokenCount":0,"cachedContentTokenCount":0,"totalTokenCount":9},"modelVersion":"synthetic-saved-model","responseId":"synthetic-response-a"}
```

Oracle normal STOP, Input/Output/Cache=(7,2,0), nil state, one send. No real-model
policy inferred from maxOutputTokens or modelVersion.

### B — exact stream request and complete SSE body

```http
POST /v1beta/models/synthetic-saved-model:streamGenerateContent?alt=sse HTTP/1.1
Host: generativelanguage.googleapis.com
x-goog-api-key: SYNTHETIC_NOT_A_KEY
Content-Type: application/json
Accept: text/event-stream

{"contents":[{"role":"user","parts":[{"text":"ping"}]}],"generationConfig":{"candidateCount":1}}
```

HTTP 200 text/event-stream; clean EOF after the final blank line:

```sse
data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"po"}]}}],"usageMetadata":{"promptTokenCount":7}}

data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"ng"}]},"finishReason":"STOP"}]}

data: {"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":2,"thoughtsTokenCount":0,"cachedContentTokenCount":0,"totalTokenCount":9}}

```

Oracle parts `[text po,text ng]` preserved, display pong, usage (7,2,0), one
terminal after clean HTTP end. Every byte split, multibyte `雪`, CRLF and multiline
data formatting must preserve values. No event IDs or DONE invented.

### C — tool two-turn history and opaque signature

Turn 1 POST nonstream at A's binding:

```json
{"contents":[{"role":"user","parts":[{"text":"Echo hi."}]}],"tools":[{"functionDeclarations":[{"name":"echo","parameters":{"type":"OBJECT","properties":{"text":{"type":"STRING"}},"required":["text"]}}]}],"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}
```

HTTP 200 application/json:

```json
{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"Synthetic note.","thought":true},{"functionCall":{"id":"synthetic-call-1","name":"echo","args":{"text":"hi"}},"thoughtSignature":"U1lOVEhFVElDX09QQVFVRQ=="}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":3,"cachedContentTokenCount":2,"totalTokenCount":17}}
```

Oracle tool handoff, native id preserved, output=7/input=10/cache=2; signature is
fake base64 SYNTHETIC_OPAQUE, not valid provider crypto. No execution/second send.
Turn 2 independently admitted request, same path/profile, full history:

```json
{"contents":[{"role":"user","parts":[{"text":"Echo hi."}]},{"role":"model","parts":[{"text":"Synthetic note.","thought":true},{"functionCall":{"id":"synthetic-call-1","name":"echo","args":{"text":"hi"}},"thoughtSignature":"U1lOVEhFVElDX09QQVFVRQ=="}]},{"role":"user","parts":[{"functionResponse":{"id":"synthetic-call-1","name":"echo","response":{"output":"hi"}}}]}],"tools":[{"functionDeclarations":[{"name":"echo","parameters":{"type":"OBJECT","properties":{"text":{"type":"STRING"}},"required":["text"]}}]}],"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}
```

HTTP 200 application/json:

```json
{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}]}
```

Oracle normal STOP, all usage unknown. The entire prior model Content must equal
the replayed Content, including signature, thought flag and part boundaries.
Delete BOTH call/result IDs: single-call native roundtrip remains lossless; Chat
conversion remains gated. Delete just one ID, change name, duplicate result or
omit result: reject before egress. Parallel extension with two distinct IDs and
same function name correlates by IDs even if result order reverses; no renumbering.

Streaming equivalent of C turn 1 (request C body, B stream binding):

```sse
data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"Synthetic note.","thought":true}]}}]}

data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"synthetic-call-1","name":"echo","args":{"text":"hi"}},"thoughtSignature":"U1lOVEhFVElDX09QQVFVRQ=="}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":3,"cachedContentTokenCount":2,"totalTokenCount":17}}

```

Oracle same ordered parts and usage as nonstream C after clean EOF. Replace args
with string `"{\"text\":"` or add partialArgs: fail, not partial-JSON assembly.
Standalone carrier `{"thoughtSignature":"U1lOVEhFVElDX09QQVFVRQ=="}` inserted as
a part is retained exactly; dropping it to fit a Chat message is forbidden.

### D — prompt-block, candidate safety and error

HTTP 200 application/json blocked prompt:

```json
{"promptFeedback":{"blockReason":"SAFETY","safetyRatings":[{"category":"HARM_CATEGORY_HARASSMENT","probability":"HIGH","blocked":true}]},"usageMetadata":{"promptTokenCount":5}}
```

Oracle blocked failure, no candidates/text, usage (5,null,null), no rephrase or
retry. Same object as a single SSE data frame + blank line + clean EOF is blocked,
not malformed for lacking candidate finish. Candidate-blocked SSE literal:

```sse
data: {"candidates":[{"index":0,"finishReason":"SAFETY","safetyRatings":[{"category":"HARM_CATEGORY_HARASSMENT","probability":"HIGH","blocked":true}]}]}

```

Oracle filtered failure, usage all unknown. With prior B first chunk, `po` stays
partial/failed, not a successful empty or rewritten answer.

```http
HTTP/1.1 403 Forbidden
Content-Type: application/json

{"error":{"code":403,"status":"PERMISSION_DENIED","message":"SYNTHETIC private diagnostic"}}
```

Oracle safe HTTP failure, one send/no retry/auth fallback; message not exposed.
SSE error at HTTP 200:

```sse
data: {"error":{"code":503,"status":"UNAVAILABLE","message":"SYNTHETIC failure"}}

```

Oracle failed, no terminal success, no adapter retry even before first candidate.
Same after committed text closes failed. Complete HTTP 429 vs early-final 429
must follow the distinct P3 rules above; HTTP status alone is insufficient.

### E — unknown/zero/cache/terminal oracles

Independent literal usageMetadata values:

```json
[null,{}, {"promptTokenCount":0,"candidatesTokenCount":0,"thoughtsTokenCount":0,"cachedContentTokenCount":0}, {"promptTokenCount":7,"candidatesTokenCount":2}, {"promptTokenCount":7,"candidatesTokenCount":2,"thoughtsTokenCount":3,"cachedContentTokenCount":4}, {"promptTokenCount":null,"candidatesTokenCount":null,"thoughtsTokenCount":null,"cachedContentTokenCount":null}]
```

Oracles respectively (null,null,null), (null,null,null), (0,0,0), (7,null,null),
(7,5,4), (null,null,null). Missing usage equals first. Repeating identical usage
twice does not double it. Cache 8 with prompt 7, -1, 0.5, string `"2"`, boolean
or 2147483648 is invalid; no inferred zero. A later explicit null resets that
counter; omission retains it. Raw total does not fill missing counters.

Literal truncated stream, clean EOF after this frame:

```sse
data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"po"}]}}]}

```

Oracle missing terminal failure, not successful po. B with STOP but truncated
HTTP framing fails too; B without final usage but clean HTTP end succeeds with
(7,null,null). B with duplicate STOP/content after STOP/DONE/unknown event or
unknown part fails. STOP→MAX_TOKENS is incomplete, not normal completion;
STOP→CONTINUATION gates, never sends another request. Empty JSON/candidates=[]
alone, EOF within UTF-8/JSON, missing final blank line, cancellation and bounds
overflow fail without synthetic completion or repaired tool arguments.

## Handoff: ready subset versus exact remaining gates

READY_FOR_OFFLINE pending review means enough facts for a future bounded upstream
codec: saved path, API-key profile, static SSE query, finite HTTP1 exchange,
strict text/system/safety/custom function schema, single candidate, ID-preserving
two-turn tools (and unambiguous single no-ID native case), whole-object streamed
calls, signed-part preservation, finish/block/error and nullable usage. No product
implementation, evidence digest, enabled provider or native ingress is delivered.

| Gate / owner | Exact missing fact or decision before that scope can proceed |
| --- | --- |
| End-to-end P6.2 / planner+reviewer | Accepted Chat ingress→native request and native→gateway response mapping, including absent Google IDs versus mandatory Chat IDs, thought/signature roundtrip, safety after commit, native STOP tools and output usage. Current gateway is Chat-shaped. No silent ID synthesis/dropping/Chat preset substitution |
| Signature replay across stream aggregation / planner | If a consumer requires merged native parts rather than ordered original carriers, settle signed-part boundary reconstruction without reassigning signatures first. This codec preserves carriers, does not promise arbitrary SDK-style aggregation |
| Broader function streaming/correlation / planner | No evidence here for Developer API partialArgs fragments or parallel no-ID unambiguous correlation; exact semantics and fixtures needed before enabling those cases |
| Real models/reasoning / planner | Per-saved-model thinking/budget/effort, mandatory signatures, forced tools and limits not settled; no Interactions or C1 reasoning map imported |
| Core integration / P3 implementer after approval | Compile exact profile/query/path rules using existing api_key authority; verify Core injection and model binding with fake transport. No compiled implementation currently observed, no Core capability extension authorized |
| Other native features / separate P6 research | Multiple candidates; media/inline/file parts/uploads/remote URLs; grounding/search/maps/code execution/hosted tools; caching operations/cachedContent; sampling/JSON-schema outputs; continuation/store/Interactions/realtime/Live; batch/tuning/discovery/token counting excluded. Reject requested unsupported modes with zero egress; never dereference URL/$ref or execute tool/code |
| Full entry / separate evidence | Discovery, metadata, context/output/rate limits, quota, balance, checkin, pricing/promotions and all remaining 17-cell subscopes unverified; no empty-success/zero/unlimited substitutes |
| Availability / account owner | LIVE_NOT_RUN: future separate saved-key/model/account, data/cost/terms consent and HTTP1 runtime validation; not prerequisite to define this synthetic subset |

After independent review and P2–P5 prerequisites, a fresh implementer may be
assigned only approved upstream work. Future TestGoogleConformance must use real
P3 worker/fake HTTP transport, exact query/header authority, all A–E and mutations,
arbitrary splits, send counts and cancellation. Entry/gateway conformance cannot
pass until conversion gates are settled. Product tests, source/tests/dependencies,
existing plans/specs, dossiers/index and capability evidence remain untouched.

### Document-only checks

Static checks PASS: UTF-8, final newline/whitespace, relative links, 7 JSON fences,
3 HTTP JSON bodies and 8 SSE JSON frames (including final blank lines), tool
ID/name correlation, full signed Content replay and positive/blocked/error/
truncated terminal oracles. `git diff --check` also passed, but the new file is
untracked, so the explicit content checks provide its coverage. Public source
URLs were read as documentation/source, not inference endpoints. These are
document-only checks, not product conformance. No product/live validation or
independent review is claimed; implementation and availability **NOT_RUN**.
