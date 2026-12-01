# Codex native — bounded offline auth AND data-plane research v1

**PLANNING ONLY; DRAFT / REVIEWABLE_BOUNDED_SUBSET.** Source entry `codex`
remains **INTERNAL_RESEARCH_REQUIRED**, provider/live **NOT_RUN**, all **17
capability cells unpromoted/unverified**. This is NOT `READY_FOR_OFFLINE` for the
source, a complete adapter contract, or permission to implement P6.4. Mandatory
wire goldens and a lawful independently usable identity are still missing.

Authority: P6 spec (`docs/superpowers/specs/2026-10-31-provider-p6-adapters.md`, parked branch `feat/magpie-compatibility-corpus`),
P6.4 plan (`docs/superpowers/plans/2026-10-31-provider-p6-adapters.md`, parked branch `feat/magpie-compatibility-corpus`),
P3/F3 (`docs/superpowers/specs/2026-10-31-provider-p3-worker.md`, parked branch `feat/magpie-compatibility-corpus`),
P5 (`docs/superpowers/specs/2026-10-31-provider-p5-auth.md`, parked branch `feat/magpie-compatibility-corpus`),
[current dossier](../readiness/codex.md). The reviewed
[Responses API-key subset](openai-responses-offline-v1.md) is a comparison,
not Codex authorization or a drop-in backend contract. Parent independent review
is next; P2–P5 prerequisites and subsequent separate auth/data-plane conformance
remain required. No existing dossier, index, plan, source, tests or module edited.

## 1. Provenance, boundaries and reproducibility

Research read 2026-11-01. Only public official documentation/GitHub HTTP and local
reference source reads; no provider/auth/inference calls, login, account, key,
SDK execution, third-party code execution, product test, install, service/app,
official credential store, browser state or commit. Source comments about live
experiments are the author's observations, **not our live evidence**.

Official Codex pin **C = `67f0994b532b8740f14b5b738af7b7b2a915b1d6`**, resolved
from GitHub's public commit API once, then read by immutable SHA. Exact raw URL
for every C path below is `https://raw.githubusercontent.com/openai/codex/`
+ C + `/` + path. [Immutable tree](https://github.com/openai/codex/tree/67f0994b532b8740f14b5b738af7b7b2a915b1d6).
The protocol Rust types derive Serde/JsonSchema; they are executable-source
schema evidence, not a published guarantee of third-party backend eligibility.

| C path | SHA256 of raw bytes / evidence |
| --- | --- |
| `LICENSE` | `d17f227e4df5da1600391338865ce0f3055211760a36688f816941d58232d8dc`; Apache-2.0 |
| `NOTICE` | `9d71575ecfd9a843fc1677b0efb08053c6ba9fd686a0de1a6f5382fd3c220915`; OpenAI Codex Copyright 2025 OpenAI, Ratatui MIT attribution |
| `codex-rs/login/src/server.rs` | `2f66d1c033e3918bc8bfda0cdad047c4553c10ec6a33ef8f80a7f9d6c2b47c10`; issuer, callback, scopes, exchange |
| `codex-rs/login/src/oauth/authorization.rs` | `a64d8198e65b7555824f24cd641440e9769d1627052b2fbaa4a874a759139465`; authorize query/state validation |
| `codex-rs/login/src/oauth/client.rs` | `f79cdda556c137c9a244026030d604324c7c5df73b0961fc5b7a766f05f7a460`; form code grant, JSON refresh |
| `codex-rs/login/src/oauth/pkce.rs` | `0b11301bdf2a01b2b43d0047d187d70f01da2fec54d93e8175872fd26ed2f9a4`; S256 |
| `codex-rs/login/src/auth/manager.rs` | `584348a470e6d7f147962bf5d642d23859f60a85772aac1e916032d414756a90`; client ID, refresh reason/errors, optional rotated fields |
| `codex-rs/login/src/token_data.rs` | `ca59ca56d607a602bf512603eeb1f60a8f9bbe6ef9f1bbc8555de499800b32ff`; JWT claim extraction is not signature verification |
| `codex-rs/login/src/auth/default_client.rs` | `acfc0eba844d9ba02c9830c66a19ab920b51d8f3a516b95ccf5066f94ef53fcd`; originator/User-Agent identity |
| `codex-rs/model-provider-info/src/lib.rs` | `7a9eb4b69e85fd79c590245fca24b013c24652db3a81c41a2266293495f5ff85`; CHATGPT_CODEX_BASE_URL |
| `codex-rs/codex-api/src/common.rs` | `d761418f9fe1fa4b5397f291fd6f8f041a8b9cf5800c134c665fe9bc5bed1e85`; ResponsesApiRequest vs websocket request |
| `codex-rs/codex-api/src/endpoint/responses.rs` | `4f2fff3da4ca3ca9fcfa40ada8e98a0229af296094e03febb4d823f32ef932c8`; finite POST, SSE, optional session/turn state |
| `codex-rs/codex-api/src/requests/headers.rs` | `98c9579a8f17327fda1792ffbf22e8d09241fdc79620c37b699d94cd9637cd47`; session-id/thread-id |
| `codex-rs/codex-api/src/endpoint/models.rs` | `accf041a6bae9c4dcd88ad6ffd1ea17c3c6e4d6785d42cbadb0767d5b0d1ffd6`; GET models, client_version, ETag |
| `codex-rs/protocol/src/openai_models.rs` | `d38767cc1f05750c73e5aa265e22413098f4de740df2075733baf38e9eb70c84`; account model catalog schema |
| `codex-rs/protocol/src/models.rs` | `daeb5bd499ed49b364be4c031e3c754f7fb39945531214c0b8fe00896eb3da82`; ResponseItem, reasoning/encrypted fields, calls/results |
| `codex-rs/codex-api/src/sse/responses.rs` | `3056d91cc81b40c60f4b9b40c83702e99cfe4b694032a46b50344bb1c6d6a79a`; terminal, usage, metadata differences |
| `codex-rs/http-client/src/client_builder.rs` | `6c6bc802474dbf44477afea07e3f5fc88f7279aa2e4e3bb2f817ee0e640f6a01`; HTTP2 prior knowledge opt-in defaults false, not proof h2 disabled |

Reference **M = `fbeed7e7f73d580f650a42c372ba3607e6544a16`**,
[immutable tree](https://github.com/yetone/magpie/tree/fbeed7e7f73d580f650a42c372ba3607e6544a16).
Local reference HEAD matches M; its working tree was clean when read. Exact URL
for each M path: `https://github.com/yetone/magpie/blob/` + M + `/` + path.

| M path | SHA256 / evidence |
| --- | --- |
| `LICENSE` | `79d2c8444715d4bc453ec4f8a0aaf2051a4c1ee5ac08f5bd2e5848aef87c7572`; MIT |
| `internal/provider/codex_request.go` | `1dd2f698af5d5cbd24b51d03372a1f7a3f1f92dd932c9397bdb413e9eed13b6d`; headers/body/history rewrites |
| `internal/provider/codex_http1.go` | `9eb5ba612c71798539e860fb2fb339edfcc89ba2964405edf1e9b277b80cac49`; backend host HTTP1 selection |
| `internal/provider/codex_http1_test.go` | `9f67eec880013526de84da49d0bdea145e8ef75d459211b137bd319f42045696`; fake TLS/h2-offered checks, own model/usage requests |
| `internal/gateway/codex_http1_test.go` | `a8a7259393311723ec017236c210df270ae527105f8fde7eeff27fc75dbc091e`; fake responses POST HTTP/1.1 |
| `internal/provider/codex_models.go` | `df187cb22aef1b48828e7cd68a396b8dd2228d3f40cba343000bb21d8d39007c`; catalog, efforts, saved/account lists |
| `internal/provider/account.go` | `aae223539f467626a9e4508f750c4b675661847507c297b3db6282672275c733`; base, refresh, account header signer |
| `internal/provider/signin.go` | `3efb8e88d7a041666666192d6f843d4007063d995e1f9514ce0fd985cdfadf40`; authorize/code exchange |
| `internal/provider/subscription_usage.go` | `b670697456d42dc49c5bbe058fdd7ebc9f73e4d14c99269230c51bf8b7d9d5d3`; wham usage/windows/credits |
| `internal/gateway/responses.go` | `44725ebda7510a4371f9e24825f59639ae4f76a3eadd69ac5892dce8fda583a9`; call identity, encrypted history, backend terminal without output |
| `internal/gateway/codex_backend.go` | `083e798b023a695133c24dae4fc66729d5fdd8008de2a19bdd13e21ff722399e`; distinct compact relay path |

Official mutable documentation actually fetched:

- <https://developers.openai.com/codex/auth>: ChatGPT subscription vs API-key
  billing, workspace permissions, browser login, automatic refresh, official
  stores and proxy configuration. Does NOT register Sluice as Codex CLI.
- <https://developers.openai.com/api/docs/guides/streaming-responses>: ordinary
  HTTP POST/SSE vs separate websocket incremental-input mode. API docs do NOT
  establish identical ChatGPT backend payload/entitlement.

No publisher revision for those pages. Attempted C path
`codex-rs/codex-api/src/endpoint/compact.rs` returned 404: not proof compaction
does not exist (M exposes it); official compact wire audit remains open.
No official prompt, vendor fixture, code/algorithm or client branding copied.
New synthetic examples below are authored here. Future code copying requires
file-level notice audit; Apache/MIT licenses do not grant service/subscription
or OAuth-client rights.

## 2. Auth: observable protocol is not independent client permission

Observed origin `https://auth.openai.com` (443), browser GET `/oauth/authorize`,
token POST `/oauth/token`; no alternate issuer, environment override, redirect
following or dynamic registration admitted. Official client literal
`app_EMoamEEZ73f0CkXaXp7hrann` is a **source fact, NOT Sluice permission**.
No login using it is authorized. `chatgpt-api`/SIWC is a separate source ID;
its registration cannot silently legalize or replace this native Codex entry.

Authorize fields observed: response_type=code, client_id, redirect_uri, state,
code_challenge, code_challenge_method=S256, scope. Official extensions:
id_token_add_organizations=true, codex_cli_simplified_flow=true, originator;
optional allowed_workspace_id, current_workspace_id/login_hint/connection are
not admitted. C scope is exactly
`openid profile email offline_access api.connectors.read api.connectors.invoke`.
Connector scopes are observed, **not approved new Sluice scopes**; least
privilege and independently permitted scopes must be decided before activation.

Callback conflict matters: M binds 127.0.0.1:1455 but sends
`http://localhost:1455/auth/callback`; C sends
`http://127.0.0.1:1455/auth/callback`, with source allow-list fallback port 1457.
Do not equate localhost/127.0.0.1, pick an arbitrary port, kill another listener,
call another application's /cancel, or claim either callback is registered for
Sluice. Eligible client/callback pair is **BLOCKED**.

Code exchange is form-urlencoded grant_type=authorization_code plus client_id,
code, redirect_uri and code_verifier; no client secret. Initial response has
id_token/access_token/refresh_token strings. Refresh uses JSON grant_type=
refresh_token, client_id, refresh_token and caller diagnostic refresh_reason
(C: proactive_expiry/scheduled/unauthorized_recovery/forced). No scope expansion
on refresh. M and C rotate returned fields; C response fields are optional.
Exact permitted Sluice reason profile and missing/empty refresh-field policy
need a full acceptance golden; do not infer a complete new token set from `{}`.

JWT claim location: `https://api.openai.com/auth` contains chatgpt_account_id,
chatgpt_user_id (user_id fallback), chatgpt_plan_type and optional FedRAMP marker;
email may be top-level or under `https://api.openai.com/profile`. `exp` can give
an expiration observation. C's decode_jwt_payload/parse_chatgpt_jwt_claims decode
base64/JSON, **do not validate signature/issuer/audience**. These claims alone
cannot authorize an account, origin, plan or route. OIDC discovery/JWKS trust,
audience/issuer/nonce requirements, token response type/expiry validation and
account binding after refresh remain **INTERNAL_RESEARCH_REQUIRED**. No auth
endpoint was fetched to resolve them. Missing expiry stays unknown, not a guessed
TTL. No FedRAMP/default-region substitution from an unverified claim.

Core exclusively retains access/refresh/ID material and authoritative account
header value in P5 private encrypted records; only frozen IDs/typed references
reach ordinary workers. A token-bearing auth codec requires the already-defined
typed LoginSecretGrant field/purpose/expiry contract, still to be settled here;
no ordinary worker secret, arbitrary auth headers, raw secret in PortableState,
control-v3, error, log or URL telemetry. Lack of a settled secret-flow binding is
a blocker, not permission to extend IPC.

P5 rules apply unchanged: single-use state/PKCE; exact callback origin/path,
flow/account/expiry and duplicate-query rejection; current active on each explicit
continue; encrypted transient flow ≤16KiB, ≤30min, budget ≤64 sends never reset.
This authorization-code path has no approved polling endpoint; no invented
authorization_pending/slow_down polling or device-flow fallback. Wrong state,
expired/cancelled/consumed flow or wrong callback means **zero token sends**.

Refresh: BeginRefresh commits pending intent and advances fence before dispatch;
each send requires PrepareSend → ConsumeSend → P3 final egressGate with full
revision/fence/authority binding. One refresh send, no automatic replay. New
tokens, intent completion and receipt commit atomically before publication.
Revoke/reauth supersedes old grants; late success cannot overwrite. After unknown
network outcome or crash, mark unknown/reauthorization_required per P5, not
"old token still works". Receipt lookup never resends. M's detached cancellation,
official-store locks and C retry/recovery policies are NOT imported.

C classifies refresh_token_expired/reused/invalidated as expired/exhausted/revoked,
and 400 invalid_grant or 401 as permanent failure. Local safe errors must not
include provider text. Complete rejection differs from interrupted/unknown;
neither authorizes hidden login, account substitution or a second refresh.

## 3. Data-plane origin, profiles and HTTP1 eligibility

| Purpose | Observed endpoint | Proposed bounded admission / gap |
| --- | --- | --- |
| execute | POST `https://chatgpt.com/backend-api/codex/responses`, query empty | One finite sealed JSON upload, SSE response; no redirects |
| discover | GET same origin `/backend-api/codex/models?client_version=...` | Separate explicit discover; permitted truthful client_version unresolved |
| quota | GET same origin `/backend-api/wham/usage` | Observed in M, not an execute prerequisite; full official schema/golden still blocked |
| compact | POST same origin `/backend-api/codex/responses/compact` in M | Separate operation; official complete wire/permissions/goldens blocked |

Candidate (not registered) HeaderProfile `codex-native-http-v1`, SigningProfile
`{kind:"bearer",profile_id:"codex-native-http-v1"}` stays within approved P3 kind.
Core injects **Authorization: Bearer** plus **chatgpt-account-id**, both from the
same frozen authorized account; empty/missing/mismatched account material rejects.
Account header is not a worker-selected tenant. Worker unsigned allowlist would
be exactly Content-Type: application/json and Accept: text/event-stream for
execute; discover/quota need independent reviewed profiles. Core owns Host,
framing and truthful Sluice User-Agent. No cookies, client-supplied identity,
proxy authorization, arbitrary headers, compression or custom signer.

This is intentionally NOT a claim the candidate header profile is backend
accepted. M additionally sends OpenAI-Beta: responses=experimental, version,
originator=codex_cli_rs and a Codex-branded OS/terminal User-Agent. M comments say
new models can be gated on that identity. C supplies official default identity,
session-id/thread-id, optional x-client-request-id/x-openai-subagent, turn-state
and metadata paths. Their exact necessity/independent-client eligibility is
**BLOCKED**, not solved by omission or copying. Do not spoof version/originator,
TLS identity, OS/terminal, prompt, installation/window IDs, or official brand.
Beta/version/session headers need exact separately reviewed registry values and
permissions if actually necessary; no worker free-form header map is allowed.

HTTP1 conclusion: **serial finite HTTP/SSE is a plausible bounded transport
subset, not a live availability promise**. M codex_http1.go selects HTTP1 by
backend host; its provider test checks actual fake TLS protocol and absence of
h2 ALPN for models/responses/wham, and gateway test checks responses HTTP/1.1
against an h2-capable fake. Tests were READ, NOT RUN. C ResponsesClient sends
encoded finite JSON with POST and reads SSE; public streaming docs distinguish
this from websocket incremental input. C's http2_prior_knowledge default false
alone does NOT prove h2 disabled; do not repeat M's comment as a verified claim
about C's present ALPN. No official documentation fetched guarantees the backend
will serve a non-Codex client over HTTP1 today. That eligibility remains separate
from the observed serial wire shape and from account permission.

Use only P3 fresh private stdlib HTTP/1 transport, no pool/reconnect/proxy/retry,
sealed request ≤512MiB decoded hard cap (the shared live-request byte budget may
be lower; existing smaller limits win); response headers ≤16KiB/64
exposed, transport headers+trailers ≤64KiB, SSE event ≤1MiB, aggregate retained
codec state ≤1MiB, existing credits/deadlines (120s no progress, ≤30min total).
UTF-8/JSON strictness and bounded index maps from Responses subset are reusable.
Early final 401/413/429 without observed upload completion is transport_interrupted,
not eligible HTTP failover. Complete uncommitted 429/502/503/504 can only enter
existing explicit Core policy; worker always sends once. Committed failure,
cancellation and transport loss never retry. If a required mode needs HTTP2-only,
duplex/websocket/overlapping exchange, proxy, new signer, private browser storage
or new scope, propose **UNAVAILABLE_CONTRACT under current Core**, not an extension.

## 4. Model/body/continuation differences that cannot disappear

- Saved upstream model is the exact frozen string, with effort frozen separately;
  no API-key catalog substitution, trimming/alias/default/model/plan fallback.
  M parses models[].slug/display_name/visibility/priority/input_modalities,
  supported_reasoning_levels[].effort, context_window/max_context_window and
  service_tiers. C ModelInfo has default_reasoning_level, supported_in_api and
  additional fields; its endpoint test includes minimal_client_version, but the
  current ModelInfo struct does not declare that field. `supported_in_api` is not native account
  authorization. Account discovery must not union another account's models or
  treat unknown list as universal entitlement (M does both in some paths).
  Missing numeric metadata remains null; no static real-model availability claim.
- M asks `client_version` from a CLI fallback/cache/executable/observed client;
  none may be harvested here. Independent truthful version eligibility and full
  models fixture are open. Synthetic names below are not published models.
- M forces store=false, stream=true, tool_choice=auto, defaults parallel calls
  true and text.verbosity=medium, requests reasoning.encrypted_content unless
  effort=none; maps UI ultra→wire max. It removes sampling/max-output/user/cache
  and previous_response fields, rewrites system→developer, drops item IDs/status,
  rewrites orphan results to prose and hashes long call IDs. These are reference
  transformations, NOT approved lossless conversion. Reject unsupported fields
  and IDs rather than silently delete/hash/truncate/rewrite. ultra→max requires
  independently saved mapping/model evidence; do not infer it from the API model.
- C ResponsesApiRequest requires model/stream/input/tool_choice/parallel_tool_calls/
  reasoning/store/include (reasoning nullable); supports optional tools/text/
  prompt_cache_key/client_metadata/service_tier/stream_options/access_programs.
  Its current struct has no top-level instructions; M injects official model
  instructions. This revision difference is a mandatory-body golden blocker.
  No official prompt insertion is allowed. Synthetic developer content below
  demonstrates only source-schema encoding, not service acceptance.
- Native upstream nonstream is **not established**. M forces streaming and C
  endpoint exposes stream_request. Do not change stream=false into true secretly
  or claim a native JSON nonstream golden. A bounded SSE-to-nonstream downstream
  aggregation would need separate conversion/buffering approval. Current proposal
  rejects native stream=false before egress.
- For exact plain text/function shapes, reuse UTF-8/SSE framing, call_id vs item_id,
  literal argument assembly, usage validation, cancellation and one-terminal
  invariants from the Responses family. Do NOT reuse its full-snapshot closure
  requirements unconditionally: M notes completed backend output may be empty;
  C terminal ResponseCompleted requires id but not full output/status/model, and
  uses output_item.done as the completed item carrier. C tolerates/ignores events
  the strict sibling rejects. Backend snapshot-absent vs contradictory snapshot
  rules need native goldens, not lax blanket ignoring or fabricating missing data.
- C also recognizes response.metadata/codex.response.metadata, end_turn, usage
  metadata, reasoning events and interrupted incomplete outcomes. Its
  response.incomplete reason=interrupted becomes an internal Completed with
  end_turn=false; Sluice must preserve an **unsuccessful interrupted outcome**,
  not a successful final answer. content_filter and other incomplete reasons stay
  distinct. EOF/item done/usage/[DONE] alone never complete; unknown semantic
  events must fail safely until specifically covered, not vanish.
- Reasoning items contain summary/content/encrypted_content; current C also has
  encrypted message/function fields and encrypted_function_args. Final completed
  item, not item.added encryption, is the history authority. Never decrypt,
  synthesize, log, strip or cross-account replay these opaque values. Reasoning
  summary/content index assembly and a lossless accepted gateway carrier are
  **mandatory BLOCKED work**, not optional polish. The sibling's rejection gate
  can fail safely but cannot make Codex native conformance complete.
- previous_response_id appears in C websocket request, not its ordinary HTTP
  ResponsesApiRequest; M removes it when transforming requests. Reject it in this
  proposed serial full-history subset, not delete it. No retrieve/auto-followup,
  server conversation or compact call is authorized. Each tool-result turn needs
  fresh caller admission/current active, same authorized history ownership, full
  completed items including opaque reasoning, and exact call_id/result binding.
- PortableState stays **nil** for this bounded probe grammar. Approved P3/P4 state
  holds only bounded public opaque business IDs/version, NOT a conversation
  content store, tokens, reasoning ciphertext or secret server affinity. Whether
  session-id/thread-id/prompt_cache_key are needed, who mints them, stable account
  binding, TTL/version and rollback schema remain review decisions. x-codex-turn-state
  is not assumed public merely because it is a string. Required unavailable state
  carrier blocks the mode; no new permission is silently introduced.

Usage common wire: terminal response.usage input_tokens/output_tokens and
input_tokens_details.cached_tokens map to P6 nullable fields. Missing/null counts
stay null, explicit zero stays zero, nonnegative int64 only, cached≤input when
both known. Never add reasoning/cache to output/total; no inferred cost. C defaults
some absent details to zero internally; **do not copy that**. Preserve unsupported
usage metadata without treating it as authority; codex_rollout_budget_units,
cache_write_tokens and reasoning_tokens are not extra billable tokens by default.

Quota M reads wham usage: plan_type, primary/secondary rate-limit windows, allowed,
credits.has_credits/unlimited/balance, overage/spend-control/reset-credit fields.
Its helper can additionally fetch reset credits; such side effects are NOT one
quota send. No quota/credit/reset purchase/consume/checkin path approved here;
zero usage is not unlimited/free, and a usage header is not model entitlement.
Official quota schema, response-header whitelist and unit/time/null goldens remain
internal research. No product availability, price or balance asserted.

## 5. Literal SYNTHETIC fragments and bounded oracles

These are **source-schema/decoder/P5-boundary vectors**, NOT missing service
permission or complete native conformance goldens. No token below is usable.
All requests are inert documentation; no actual network is authorized. Exact
request identity profile and mandatory end-to-end goldens remain blocked above.

### A. Auth encoding and PKCE negative/positive binding vector

Fixed test verifier is 43 ASCII `A` characters (never use deterministic production
PKCE). SHA256 base64url without padding challenge is
`DwBzhbb51LfusnSGBa_hqYSgo7-j8BTQnip4TOnlzRo`.
Synthetic client and callback below are **unregistered**, scope deliberately only
a test value; this is not a request to the official authorize endpoint.

```http
GET /oauth/authorize?response_type=code&client_id=SYNTHETIC_CLIENT&redirect_uri=http%3A%2F%2F127.0.0.1%3A1455%2Fauth%2Fcallback&scope=openid&state=SYNTHETIC_STATE&code_challenge=DwBzhbb51LfusnSGBa_hqYSgo7-j8BTQnip4TOnlzRo&code_challenge_method=S256 HTTP/1.1
Host: auth.openai.com

```

```http
POST /oauth/token HTTP/1.1
Host: auth.openai.com
Content-Type: application/x-www-form-urlencoded

grant_type=authorization_code&client_id=SYNTHETIC_CLIENT&code=SYNTHETIC_CODE&redirect_uri=http%3A%2F%2F127.0.0.1%3A1455%2Fauth%2Fcallback&code_verifier=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
```

Decoder-only token/claim fragments (claims object is NOT a verified JWT):

```json
{"id_token":"SYNTHETIC_NOT_A_JWT","access_token":"SYNTHETIC_ACCESS_A","refresh_token":"SYNTHETIC_REFRESH_A"}
```

```json
{"iss":"https://auth.openai.com","aud":"SYNTHETIC_CLIENT","exp":2000000000,"https://api.openai.com/auth":{"chatgpt_account_id":"SYNTHETIC_ACCOUNT","chatgpt_user_id":"SYNTHETIC_USER","chatgpt_plan_type":"SYNTHETIC_PLAN"}}
```

Oracle: field encoding settled; real authorization **must fail/not run** for this
unregistered client/invalid JWT. Validating identity/expiry needs a separate trusted
synthetic issuer contract and its verified token fixture. Callback string
`http://127.0.0.1:1455/auth/callback?code=SYNTHETIC_CODE&state=SYNTHETIC_STATE`
matches only an already admitted fake flow with that exact redirect/state.
Wrong state/localhost substitute/duplicate code parameter/expired flow → no send;
matching state alone does not bypass registration or token validation.

### B. Refresh rotation and knownness

```http
POST /oauth/token HTTP/1.1
Host: auth.openai.com
Content-Type: application/json

{"grant_type":"refresh_token","client_id":"SYNTHETIC_CLIENT","refresh_token":"SYNTHETIC_REFRESH_A","refresh_reason":"scheduled"}
```

HTTP 200 decoder-only result:

```json
{"access_token":"SYNTHETIC_ACCESS_B","refresh_token":"SYNTHETIC_REFRESH_B"}
```

HTTP 400 rejection fragment:

```json
{"error":"invalid_grant","error_description":"SYNTHETIC private diagnostic"}
```

P5 oracle, **conditional on a fake trusted result already validated**: account
revision 7/fence 11 begins refresh → persisted pending/fence 12; one send bound to
that revision/fence. Commit valid result atomically → revision 8/fence 12,
authorized, B/B visible and intent completed. Returned missing ID token does not
invent new claims. Reauth advancing revision/fence first rejects the late result.
Crash after send before atomic commit → unknown/reauthorization_required, zero
replay; crash after commit before receipt → read receipt, zero replay. Token field
omission/empty value/account-change/scope expansion/expiry cases require the
missing full token acceptance contract; not declared successful here. Complete
invalid_grant → safe rejection; incomplete HTTP/JSON → unknown, not pending poll.

### C. Source-shaped serial request (not a backend acceptance golden)

```http
POST /backend-api/codex/responses HTTP/1.1
Host: chatgpt.com
Authorization: Bearer SYNTHETIC_ACCESS_A
chatgpt-account-id: SYNTHETIC_ACCOUNT
Content-Type: application/json
Accept: text/event-stream

{"model":"synthetic-codex-model","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"SYNTHETIC ping"}]}],"tools":[],"tool_choice":"auto","parallel_tool_calls":false,"reasoning":null,"store":false,"include":[]}
```

Core-only auth-header assembly oracle; worker attempting either auth/account
header or changing account/profile rejects. Header branding/mandatory instructions
gaps mean this must NOT be sent as an assertion of a functional provider. Change
stream=false/store=true/previous_response_id → unsupported, not normalization.

### D. Text SSE, terminal missing usage and HTTP failure

HTTP 200 text/event-stream; deliberately uses C's terminal id-only snapshot
subset, **not** sibling full-snapshot parser's accepted grammar:

```sse
event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_syn_text","status":"in_progress"}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_syn_text","role":"assistant","content":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":2,"output_index":0,"item_id":"msg_syn_text","content_index":0,"delta":"SYNTHETIC pong"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"type":"message","id":"msg_syn_text","role":"assistant","status":"completed","content":[{"type":"output_text","text":"SYNTHETIC pong","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_syn_text","usage":null}}

```

Oracle for a future native decoder after review: completed item supplies text;
usage (null,null,null), no invented terminal output; exactly one local terminal.
Current sibling strict decoder rejects missing content lifecycle/full snapshot:
that is a known adaptation gap, not a failing vendor. Remove last frame → failure.
Omit usage entirely → same unknown tuple; explicit zero terminal fixture:

```json
{"type":"response.completed","sequence_number":4,"response":{"id":"resp_syn_text","usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}}
```

```sse
event: response.failed
data: {"type":"response.failed","sequence_number":0,"response":{"id":"resp_syn_failed","status":"failed","error":{"code":"server_error","message":"SYNTHETIC private diagnostic"},"usage":null}}

```

```sse
event: response.incomplete
data: {"type":"response.incomplete","sequence_number":0,"response":{"id":"resp_syn_partial","status":"incomplete","incomplete_details":{"reason":"interrupted"},"output":[],"usage":null}}

```

```http
HTTP/1.1 401 Unauthorized
Content-Type: application/json

{"error":{"code":"invalid_token","message":"SYNTHETIC private diagnostic"}}
```

Failure/incomplete are unsuccessful and sanitized; no refresh/retry/switch by
adapter. 403 equivalent. Complete 429 only existing Core policy consideration;
early/truncated 429 is interrupted. Bare error/nested error distinctions still
need native error-union goldens; do not blindly import API flat error framing.

### E. Function call, caller-owned second turn and opaque-history blocker

Turn 1 body under C request binding:

```json
{"model":"synthetic-codex-model","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"SYNTHETIC lookup"}]}],"tools":[{"type":"function","name":"lookup","description":"SYNTHETIC lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]},"strict":false}],"tool_choice":"auto","parallel_tool_calls":false,"reasoning":null,"store":false,"include":[]}
```

```sse
event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_syn_tool","status":"in_progress"}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"function_call","id":"fc_syn_1","call_id":"call_syn_1","name":"lookup","arguments":""}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","sequence_number":2,"output_index":0,"item_id":"fc_syn_1","delta":"{\"key\":"}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","sequence_number":3,"output_index":0,"item_id":"fc_syn_1","delta":"\"SYNTHETIC\"}"}

event: response.function_call_arguments.done
data: {"type":"response.function_call_arguments.done","sequence_number":4,"output_index":0,"item_id":"fc_syn_1","arguments":"{\"key\":\"SYNTHETIC\"}"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":5,"output_index":0,"item":{"type":"function_call","id":"fc_syn_1","call_id":"call_syn_1","name":"lookup","arguments":"{\"key\":\"SYNTHETIC\"}","status":"completed"}}

event: response.completed
data: {"type":"response.completed","sequence_number":6,"response":{"id":"resp_syn_tool","usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":2},"output_tokens_details":{"reasoning_tokens":0}}}}

```

Oracle: exact arguments object string, call_id=call_syn_1 (NOT fc_syn_1), usage
(10,4,2), caller action pending, zero tools executed, zero automatic second sends.
Delta/final mismatch, changed ID, orphan result or duplicate terminal fail safely.

Turn 2 source-shaped body, new admission; intentionally no item id/status in
input to avoid M's reported backend rejection. The full native ID-preservation
conversion still requires review, not permission to discard incoming data:

```json
{"model":"synthetic-codex-model","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"SYNTHETIC lookup"}]},{"type":"function_call","call_id":"call_syn_1","name":"lookup","arguments":"{\"key\":\"SYNTHETIC\"}"},{"type":"function_call_output","call_id":"call_syn_1","output":"SYNTHETIC result"}],"tools":[{"type":"function","name":"lookup","description":"SYNTHETIC lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]},"strict":false}],"tool_choice":"auto","parallel_tool_calls":false,"reasoning":null,"store":false,"include":[]}
```

Turn 2 response is exactly D, with its own resp_syn_text/msg_syn_text identities;
unknown usage, one send only for that new admission. This exercises a **no-reasoning
source-shaped pair**, not proof a real model omits reasoning. Multi-call/interleaved
native goldens and complete terminal snapshot reconciliation are still mandatory.

Opaque completed-item preservation vector:

```json
{"type":"reasoning","id":"rs_syn_1","summary":[{"type":"summary_text","text":"SYNTHETIC summary"}],"encrypted_content":"SYNTHETIC_OPAQUE_NOT_CIPHERTEXT"}
```

If such an item occurs before the function call, the no-reasoning pair above is
**no longer valid complete history**. Do not strip it to reuse the pair. Current
candidate must fail unsupported; future reviewed carrier must preserve completed
opaque bytes, item ordering, summary/content and same-account ownership. This
literal is a negative preservation oracle, not a fabricated valid ciphertext or
a completed reasoning/compact conformance golden.

## 6. Reopenable blockers and next review decisions

| ID | Classification | Evidence needed before implementation/activation |
| --- | --- | --- |
| CX-A1 | EXTERNAL_AUTH_REQUIRED; decision label EXTERNAL_AUTH_PERMISSION | Official permission for independent Sluice native client/subscription data use; approved client identity, scope, truthful branding, account/workspace eligibility. Public CLI ID/source license does not supply it |
| CX-A2 | Client/callback eligibility unresolved; REGISTRATION_REQUIRED if vendor requires separate registration | Document accepted client_id + exact callback(s) + scope; no claim an unregistered client is eligible, no invented self-registration endpoint |
| CX-A3 | INTERNAL_RESEARCH_REQUIRED | Token validation/JWT trust/issuer/audience/expiry/account/error schema, missing rotation fields; full verified fake auth goldens and typed Core-only secret-flow binding |
| CX-D1 | INTERNAL_RESEARCH_REQUIRED + CX-A1 | Exact truthful static header profile and mandatory body across C/M revision difference; no prompt/transport impersonation; native upstream nonstream unsupported unless evidence changes |
| CX-D2 | INTERNAL_RESEARCH_REQUIRED | Account catalog complete synthetic models.json, saved model/effort map, legitimate client_version; no CLI cache/store/executable reads |
| CX-D3 | INTERNAL_RESEARCH_REQUIRED | Native terminal snapshot variants, full text/function multi-turn and parallel-call/error goldens, reasoning summary/content/encrypted preservation, accepted gateway conversion |
| CX-D4 | INTERNAL_RESEARCH_REQUIRED; UNAVAILABLE_CONTRACT if required carrier exceeds approved Core | Session/turn metadata classification, public-ID-only PortableState schema/TTL/rollback, opaque history carrier, previous-response/compact contract without extra sends |
| CX-D5 | INTERNAL_RESEARCH_REQUIRED | Official quota/window/credit headers and endpoint schema; nullable units/reset times, no implicit resets/consume/refresh |
| CX-T1 | Bounded serial shape evidenced, LIVE_NOT_RUN; independent-client HTTP1 eligibility unresolved | Review exact allowed mode against F3; if necessary mode requires h2/duplex/proxy/overlap/new signer/private storage/new scope, record UNAVAILABLE_CONTRACT, do not extend Core |

"External permission" is a decision label here; the approved readiness enum
remains EXTERNAL_AUTH_REQUIRED, not a new status. Research gaps above are not
misrepresented as vendor contract unavailability. No mandatory goldens are
declared complete just because fragments parse. No 17-cell evidence promotion.

After parent review, resolve CX-A/D gates in planning, then a fresh separately
authorized implementer may materialize a complete approved scope. Both
TestNativeAuthConformance/codex and TestNativeDataPlane/codex must eventually run
through real fake worker/P3/gateway, including send counts, cancellation, opaque
history, crash/fence/rollback and nullable usage. Merely passing generic OAuth or
Responses parser tests cannot finish P6.4.

## 7. Static validation scope

Only UTF-8/final newline/whitespace, local relative links, literal JSON and SSE
framing/event-type/sequence/terminal checks, argument/tool-ID correlation, PKCE
digest and source SHA256 checks are authorized here. Static checks are not product
tests, service availability or contract acceptance. Exact validation results are
reported to the parent; no live/provider/product execution is implied.
