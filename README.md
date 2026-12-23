# Sluice

Privacy masking adds local rules, optional on-device detection, outgoing
replacement, ordinary/SSE/tool-argument restoration, and a private inspection UI.
New policies select AstrLink Guard; existing policies without a selector keep
Privacy Filter Q8. Neither model is downloaded or enabled automatically.
Recognition can miss sensitive values; the near-capacity matcher still
has a material memory cost. Packaging/notarization and active installation are
separate from source integration and have not been completed for this source.

A small local router with a Go Core, a separate TUI and a macOS GUI. The current
source accepts five native conversation protocols plus one native decision
protocol; Chat, Responses and Messages use the request's `model="<link>"`
(OpenCode: `sluice/<link>`; existing `local-router/<link>` references
remain valid), Ollama uses its native `/api/chat` body, Gemini
uses the route ID in its native path, and System One posts one standard
`/v1/systemone` decision request. Providers own their explicitly declared models;
the running Core owns current selections. See
[five native conversation protocols](#five-native-conversation-protocols-current-source-unreleased)
and [System One native decisions](#system-one-native-decisions-current-source-unreleased).

## Five native conversation protocols (current source, unreleased)

The five conversation protocols below are the complete conversation set and
convert into each other through the shared representation. A `system-one`
provider is a separate decision family: it never converts to or from a
conversation protocol, has no stream, and is limited to native
System One↔System One requests. The saved provider `protocol` selects the
upstream wire format. This is not a claim of arbitrary vendor or feature
equivalence: the conversation base set is text, client-declared function tools
and ordinary or streaming responses, and the Router never executes a function
or runs a server-side tool loop.

| Inbound protocol | Exact generation entry | Stream selection |
| --- | --- | --- |
| `openai-chat` | `POST /v1/chat/completions` | body `stream`, absent = false |
| `openai-responses` | `POST /v1/responses` | body `stream`, absent = false |
| `anthropic-messages` | `POST /v1/messages` | body `stream`, absent = false |
| `gemini` | `POST /v1beta/models/{route}:generateContent` | non-stream |
| `gemini` | `POST /v1beta/models/{route}:streamGenerateContent?alt=sse` | SSE; exactly one `alt=sse` |
| `ollama` | `POST /api/chat` | body `stream`, absent = true |

For Chat, Responses, Messages and Ollama the non-empty body `model` is the
route/link ID. Gemini takes the route ID from the path and rejects a body
`model` or `stream`; the only accepted query is exactly `alt=sse` on the
streaming method. The client route ID never selects a provider or its wire
model. Core freezes the route's current public model and each saved provider's
`models[].upstream` (falling back to the public model when omitted), then filters
the frozen candidates to that public model. Path cleaning, redirects, aliases
and extra query keys do not create another entry; unknown routes remain 404,
wrong methods 405, and the existing authenticated `GET /v1/models` and
unauthenticated `GET /healthz` keep their prior behavior.

The upstream URL is the saved API base plus exactly the appended path below.
The examples are documentation, not inferred provider URLs or defaults.

| Protocol | API base example | Appended target path | Upstream authentication |
| --- | --- | --- | --- |
| `openai-chat` | `https://api.openai.com/v1` | `/chat/completions` | `Authorization: Bearer` |
| `openai-responses` | `https://api.openai.com/v1` | `/responses` | `Authorization: Bearer` |
| `anthropic-messages` | `https://api.anthropic.com` | `/v1/messages` | `x-api-key` |
| `gemini` | `https://generativelanguage.googleapis.com/v1beta` | `/models/{wire}:generateContent`, or `...:streamGenerateContent?alt=sse` | `x-goog-api-key` |
| `ollama` | `http://127.0.0.1:11434` | `/api/chat` | `Authorization: Bearer` |

Messages upstream always sends `anthropic-version: 2023-06-01`; an omitted
inbound version is allowed, while a different or duplicated value and any
`anthropic-beta` are rejected. A Gemini wire model may be bare or carry one
`models/` prefix; after removing that prefix it must be one non-empty UTF-8 path
segment and is percent-encoded so it cannot add a method, query or path level. Other protocols keep the wire
model in the body only. Each send resolves only that candidate's saved
`api`/`env`/`opencode` credential; there is no OAuth flow, no credentialless
union and no automatic local Ollama scan.

All six protocol families accept exactly one local data credential. Bearer is
accepted everywhere; Messages may use one `x-api-key` instead and Gemini one
`x-goog-api-key` instead. Multiple carriers, differently-cased duplicates,
comma-joined or empty values, and query-string keys are rejected, even when the
values match, and a failure never tries another carrier. The control API stays
Bearer-only: `x-api-key` or `x-goog-api-key` on a control path fails closed. The
local data token is never forwarded; every upstream request uses only its
resolved saved provider credential. The GUI's Rust boundary still reads the
control token and transports only bounded control requests; saved keys and key
material are not returned to the WebView, browser storage, logs or errors, and a
new key exists only as transient form/request input until saved.

Supported request content is text system/user/assistant history, client function
declarations, calls and matching results, and ordinary or native streaming
responses. Chat→Chat keeps the existing raw validator/assembler instead of
forcing the body through the shared IR: empty or non-object
`function.arguments` strings remain valid history and are privacy-scanned under
the existing string rule. Images, audio, video and native documents are limited
to the P1/P2/P3 trial closures below; server-side tools (declared, replayed or
returned), Gemini `fileData`, provider file IDs/URIs, output media and Google
Code Assist, OAuth/account management, automatic decision routing and decision
streaming are not supported. Native document input is not a general file-upload,
download or extraction platform. System One is a separate native decision family
described below and does not widen this conversation closure.

OpenAI hint fields are accepted instead of rejected. Chat `verbosity` maps to
Responses `text.verbosity`, Chat `reasoning_effort` maps to Responses
`reasoning.effort`, and `prompt_cache_key`, `safety_identifier`, `user`,
`metadata`, `service_tier` and `store` keep the same name on both OpenAI wires.
Acceptance and conversion are an ingress contract, not retention at vendor
egress: the final vendor body drops `prompt_cache_key`, `safety_identifier`,
`user` and a direct `metadata.user_id` on every protocol. Other direct
`metadata` members, `service_tier` and an explicit boolean `store` keep their
protocol-specific handling. See [outbound identity](docs/outbound-identity.md).
Responses also accepts `include` with only `reasoning.encrypted_content`,
`reasoning.summary`, and Codex's `client_metadata`. The captured opencode v2
spelling that places `reasoning_effort`, `verbosity` or `textVerbosity` at the
Responses top level is read as the same hint. A Responses relay outside the
official address receives an explicit Chat effort, or a level saved on the
route, as `reasoning.effort`; the relay decides whether its model accepts it. A
token budget or an on without a level is still refused before send. A normal
answer without reasoning tokens never blocks the official address or a listed
GPT model behind a relay (`-` and `.` in its name read alike); for other models, three in a row still block the
target for ten minutes. Messages, Gemini and Ollama have
no equivalent member for these hints: they are dropped with a `hint_field` loss
marker, never with a client error. Other unrepresentable semantics are still
rejected before send rather than ignored, approximated or emitted as a
loss-tagged request. A field-shaped refusal names the field from a fixed table;
an unknown client key is reported only as `unknown field` and is never echoed.
The request log records the inbound protocol, when one applies the refused
field, and the fixed conversion loss labels such as `hint_field`. A conversion,
privacy or target-validation failure after admission is a local failure: it
ends that request without another candidate or a synthetic HTTP-rejection
fallback and does not erase an earlier real send.

### 图片输入（P1 试用范围）

图片输入是显式 opt-in 的试用能力，默认关闭。媒体授权只看独立保存的
`allow_opaque_media`（GUI 的“允许未经内容识别的媒体和文件输入（试用）”）；它与
隐私总开关 `enabled` 相互独立，不要求 `enabled=true`。仅 `enabled`、
`unmasked_providers` 或请求体字段不能授权媒体。开关关闭时，合法图片
请求在发送前按 `privacy_blocked` 拒绝；隐私配置不可用时保持本地 503、零发送。
媒体槽不进行敏感内容识别，普通文本仍按既有规则扫描；URL 签名参数和内联字节
逐字保留。媒体请求不保存可回看的完整外发正文，也不生成来自正文的上下文
片段；用户不能通过 masking 日志恢复媒体内容。

P1 只支持顶层 user 消息中的自携 JPEG/PNG/WebP 图片，以及 Chat/Responses/
Messages 之间已审计的普通绝对 HTTPS 图片 URL。Chat/Responses data URL 与
Anthropic/Gemini 裸 base64 会按目标协议包装或解包，图片字节不变；不缩放、
不重编码、不生成占位文本，文本/图片顺序和多图数量保持不变。`detail` 只在
Chat↔Responses 的图片形状内保留；显式 `auto`/`low`/`high` 传向
Anthropic/Gemini/Ollama 时发送前拒绝。Responses 仅接受字符串
`input_image.image_url`，嵌套 `{url:…}` 拒绝。向 Gemini/Ollama 发送普通图片
URL、向 Ollama 发送任意图片、Gemini `fileData`、`file_id`/`file_uri`、GIF/
HEIC/AVIF、assistant/system/tool-result 或响应输出中的媒体继续拒绝。

路由仍使用现有 public model 映射、冻结候选和 `attempts`。本版不探测模型视觉
能力，也不宣称模型实际看见图片；首候选不能表达媒体时本地失败，不会为了后续
视觉候选自动跳候选或新增 fallback。上游 content veto 和普通 HTTP 失败的分类与
尝试策略沿用现有 failover 规则，本版不为媒体新增例外。P2 原生文档和 P3 音频/
视频的试用范围见下两节。

### 文档输入（P2 试用范围）

文档输入复用同一个 `allow_opaque_media` 试用许可，默认关闭，许可和启用规则与
图片相同；未许可的合法文档请求在发送前按 `privacy_blocked` 拒绝，隐私配置
不可用时保持本地 503、零发送。文档字节和 URL（含签名 query）不做敏感识别并
逐字保留；普通文本、Anthropic 文档的 `title`/`context` 仍按现有策略扫描。
文档请求同样不保存可回看的完整外发正文，也不生成正文派生片段。

P2 只支持顶层 user 内容中的原生文档，并先保证同协议保真：

- Chat：`file` 内的内联 PDF，`file_data` 可为 PDF data URL 或裸 base64，可带
  `filename`。Chat 的 `file_url`、`file_id` 和非 PDF 文档继续拒绝。
- Responses：`input_file` 的内联 PDF 或官方列明的非 PDF 文档（例如
  `text/plain`）data URL，加 `filename`/PDF `detail`；或普通绝对 HTTPS
  `file_url`。`file_id` 和供应商 Files 资源地址拒绝。
- Anthropic Messages：`document` 的 base64 PDF、普通 HTTPS URL PDF，或显式
  `text/plain` source；`title`/`context` 保留。`citations` 仅接受省略或
  `{enabled:false}` 并原样保留；同协议发送时 `enabled:true`、null 或未知字段在
  发送前拒绝，不会静默改成 false。转到 Chat/Responses 时，内联 PDF 或
  `text/plain` 文档的 `citations` 提示被忽略（`true`/`false` 均不阻断），URL
  文档仍按原规则拒绝。`file_id`、`container_upload` 和非 PDF base64 继续拒绝。
- Gemini generateContent：顶层 user 的 `inlineData` PDF。Gemini Office 的
  generateContent 契约仍未证实，Office 和 `fileData` 均拒绝。

文本/文档交错顺序、多文档数量和内联字节保持不变；已准入的
`filename`/`detail`/`title`/`context`/显式 citations false 不被丢弃。跨协议
只在所有已准入语义都有精确目标字段时转换，否则发送前拒绝：例如 Chat
`filename` 转 Anthropic/Gemini、Anthropic `title`/`context` 转 Chat/
Responses/Gemini、Responses PDF `detail` 转 Chat、Responses 非 PDF 文档转
Chat/Gemini。Router 不下载文档、不抽文本、不做 OCR/Office 转换、不生成历史
占位；普通 HTTPS URL 按原串交给目标。Gemini 通用指南的 100 MB 不是本地预算，
请求受固定 512 MiB 解码硬上限和进程级共享实时请求预算约束（后者可能更小）；
journal 4 MiB 正文副本上限不变。Anthropic 的
JSON/stream 无引用文本响应仍在现有闭包内；回包出现意外 citations 时按现有
严格响应边界拒绝，不承诺引用保真。P3 音频/视频范围见下节；Gemini `fileData`
仍未实现。

### 音频/视频输入（P3 试用范围）

音频/视频输入复用同一个 `allow_opaque_media` 试用许可，默认关闭，不新增第二个
媒体开关。用户在 GUI 隐私设置中勾选“允许未经内容识别的媒体和文件输入（试用）”，
或通过既有 control PUT 提交完整 settings/CAS 生效；控制 token 仍只由 Rust 持有，
不进入 WebView、浏览器存储或日志，普通请求体字段不能授权媒体。未许可的合法
音视频请求在发送前按 `privacy_blocked` 拒绝，隐私配置不可用时保持本地 503、零
发送。音视频槽不做敏感识别，普通文本仍按现有策略扫描；字节、format/MIME 和已
准入 metadata 逐字保留，journal 不保存可回看的完整外发正文或正文派生片段。

P3 只支持顶层 user 的同协议原生输入，不做跨协议音视频转换：

- Chat：`input_audio` 的 `data` 为裸 base64 WAV/MP3，`format` 为 `wav`/`mp3`。
  不接受 data URL、URL、file ID、其他 format 或 output 音频参数；本版不新增
  音频输出媒体、转录或音频输出解析。
- Gemini：`inlineData` 的 `mimeType` 仅 `audio/wav`、`audio/mp3`、
  `audio/mpeg` 或 `video/mp4`，`data` 为裸 base64；视频可带
  `videoMetadata{startOffset,endOffset,fps}`。duration 字符串和 FPS 数值文本
  原样保留，字段类型及范围在发送前校验。

文本/音视频交错顺序、数量和已准入字节/format/metadata 不变；不转录、不抽帧、
不转码、不下载、不生成历史占位，也不新增输出媒体。Responses、Anthropic 和
Ollama 没有本次开放的原生音视频输入；所有跨协议音视频（包括 Chat↔Gemini）在
发送前明确拒绝，不会静默改成文本、URL 或另一种容器。`fileData`、Files/GCS
资源地址、普通 URL 音视频、未知字段、错误角色、非 user 顶层媒体、坏 magic、
不支持 MIME 和 null 继续拒绝。

Chat/Gemini 的音视频输入仍允许原有 JSON/SSE 文本响应；HTTP 200 只证明 Router
线协议通过，不证明模型实际听到或看到，也不证明真实 provider 或真实 URL 可用。
请求硬上限为 512 MiB 解码体和进程级共享实时请求预算；裸 base64 约 4/3 膨胀，
转换、覆盖层和掩码扩张在分配前按保守上界准入，共享预算不足返回 503、实测超出
硬上限返回 413，journal 4 MiB 正文副本上限不变。模型能力、实际
听觉/视频理解、外部签名 URL 可达性和 Files API 均未实测。


Streams use their native framing and terminal: Chat `[DONE]`, Responses typed
terminal events, Messages `message_stop`, Gemini finish/block semantics plus a
clean EOF, and Ollama `done:true`. A truncation, post-terminal business content,
invalid UTF-8/JSON, duplicate terminal or a response Content-Type/mode mismatch
fails without manufacturing a successful terminal or switching candidate.

Responses is stateless by default. It accepts the complete input history and
explicit instructions. Same-protocol requests default an omitted `store` to
`false`; an explicit boolean `store` is preserved on OpenAI targets. `store`
does not enable server-side continuation through the Router. A non-boolean
`store`, `previous_response_id`, `conversation`, `prompt`, `item_reference`,
`background:true` or a non-boolean `background`, an `include` entry other than
`reasoning.encrypted_content`, and non-empty `stream_options` are rejected
before send. There are no response retrieval, cancellation, conversation or
background-task endpoints; generated response/item IDs are wire correlation
only, not server-side history.

Responses-to-Responses preserves the native request values, including
`include: ["reasoning.encrypted_content"]`, `reasoning.summary`,
`text.verbosity`, an explicit boolean `store` and full function-tool history.
The wire model, configured overlays, privacy masking, thinking and output-limit
policies still apply. `prompt_cache_key`, `safety_identifier`, `user` and direct
`metadata.user_id` are accepted but removed from the final vendor body; see
[outbound identity](docs/outbound-identity.md).
Validated successful JSON and SSE retain the upstream bytes unless privacy
restoration or removal of private `input_transformations` diagnostics requires a
rewrite. Gateway keepalives and sanitized errors still apply. Clients can replay
encrypted reasoning as part of the input history, not by referencing server-side
state. Cross-protocol requests still require the conversion codec to represent
the body.

Cross-protocol signed or opaque thinking/tool blocks are rejected. Within one
protocol a signed block is preserved in that protocol's native representation
and without changing content the signature covers; no decryption, signature
removal or Gemini skip-signature sentinel is invented. Gemini stream frames can
make signature ownership ambiguous; when restoration would require rewriting a
signed candidate, the request fails conservatively instead of guessing. These
are Router compatibility boundaries, not claims that a vendor universally
rejects the feature. One response case is dropped instead of rejected: encrypted
reasoning that a Responses target outside the official address returns to a
client of another protocol. The answer, tool calls and any readable summary
are delivered; the reasoning is not carried into the next turn.

Private `router.json` is version 6 for a saved legacy document and version 7
once explicit model-instance semantics are saved. Every provider carries exactly
one canonical `protocol` (`openai-chat`, `openai-responses`,
`anthropic-messages`, `gemini`, `ollama` or `system-one`), which is the
preferred protocol and the only primary-protocol authority; an optional
`additional_protocols` list may declare other wires on the same account. Public
models, routes, auth and request bodies do not carry a second switch. This build describes its router-document format
identity as `router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1`; raising the accepted document version
does not rewrite a v6 file at startup, and version 7 is written only by an
explicit save carrying instance semantics. The separate one-time provider-key
protection rewrite does not change `router_version` (see below). Format
identities that did not change are not renumbered. Server TOML schema 4,
control API v3 and the current SQLite schema 015 are separate version namespaces.
The v3 configuration GET returns the
saved `router_version` (6 or 7); PUT accepts 6 or 7 and a `protocol` on every
provider. A v6 document carrying v7 instance fields is rejected rather than
silently upgraded. A missing envelope or
protocol is an older writer and returns 409 `config_upgrade_required` before any
configuration, credential or quota-binding write; an invalid protocol is a
strict 400. Snapshot `ProviderConfig.api` is read-only compiled output:
`openai-chat` maps to `openai-compatible`, and the other protocols keep their
same ID (`system-one` reads back as `system-one`). Presets remain Chat-only; a
non-Chat provider uses `preset:null` with an explicit base, and Chat-only
`thinking_style`/`openrouter_quantizations` are refused on another protocol.
Provider catalog discovery remains an explicit GUI action over saved Chat providers
only; other protocols report unsupported and send no discovery request, and
discovery never selects or adds a route.

A custom provider may add an optional `additional_protocols` list to declare
that the same base URL, credential and account-wide limits also serve other
conversation protocols. The list is at most four distinct canonical
conversation protocols, never `system-one`, the primary, or a preset provider;
omitting it preserves the saved list on PUT, an explicit empty array clears it,
and an absent list never appears on disk, in GET or in a snapshot. A request
freezes one wire for each candidate before credentials or capacity: a declared
inbound protocol wins and relays natively, an official OpenAI Chat table model
whose Chat wire rejects tools switches to Responses only when that protocol is
declared, and every other target converts to the provider's preferred protocol. A
provider model may set optional `responses_only: true` to force Responses
ahead of a matching inbound protocol; omission on PUT keeps it, false clears it,
and a provider that does not declare Responses rejects it.
Changing which protocol the provider prefers does not revoke an admitted send
whose frozen wire is still declared. Concurrency, rate limits, cooldowns, quota
spending, accounting and provider identity stay shared; there is no second
account. The request log records the inbound protocol and each real send's
`upstream_protocols`. An older Core does not read a document that opts into this
field, so keep the single-protocol spelling until every reader is upgraded.

Startup upgrades and the recovery boundary are described under
[routing policy](#routing-policy-v5-lists-groups-and-schedules-current-source-unreleased).
Offline current-source tests exercise the five conversation protocols and the
native System One decision entry against the real Core and a local fake
upstream, including lifecycle, observation and migration boundaries; they are
not overall product acceptance. Real provider requests, real Jev/System One
service or model behavior, real user-state migration, ordinary App launch,
physical GUI input and installation/release remain **NOT_RUN**.

## System One native decisions (current source, unreleased)

`system-one` is one decision protocol, not a sixth conversation codec. The
current source relays one standard System One request to one configured System One
provider and returns its native ordinary JSON decision answer. It does not
convert to or from Chat, Responses, Messages, Gemini or Ollama, does not enter
the shared message representation, and has no stream variant.

| Item | Current behavior |
| --- | --- |
| Local entry | `POST /v1/systemone` only; no alias, query, trailing slash, stream entry or wrong method |
| Request | `{"model":"<route>","state":...,"questions":{name:question}}`, strict JSON; `state` is a string, object or array (number, boolean and null rejected) and `questions` non-empty |
| Question types | `choice` (object criteria with 1–255 members; values string/object/array/null), `score` (array criteria with 1–10 entries), `noul` (optional object criteria); optional `instructions` (string/object/array/null); unknown types and fields rejected |
| Answer | native `{"answers":{name:answer},"model":?,...,"usage":?}` ordinary JSON; each answer needs at least one non-empty `choice`, numeric `score` or numeric `noul`; extra members and raw numbers are preserved |
| Upstream | saved API base plus `/systemone` by default, or `/ai/run` for an explicit Cloudflare Workers AI provider; both use the saved provider's `Authorization: Bearer` and `Content-Type`/`Accept: application/json` |
| Attempts | route numeric `attempts` 1–4, or `-1` for every distinct frozen candidate; only a complete status-only HTTP rejection may fall back |

The client body `model` selects the route; the saved provider's upstream name is
the wire `model` written upstream. `state` is opaque strict JSON and keeps its
original tokens: large integers, long exponents, `-0.0` and free-form strings are
never rounded or re-encoded. Response `answers` are also delivered as the exact
upstream bytes. A valid answer with `choice`, `score=0` or `noul=0` is business
output even though it carries no chat text; the Router does not synthesize a
finish reason, answer, `type`, confidence or usage.

The fixed profile rejects every stream field (`stream` present at all, including
`false`/`null`), unknown request or question members and conversation parameters
(`messages`, `max_tokens`, `thinking`, `stream_options`, …) before any send.
`assets`, `box` questions, multipart content, compressed request bodies and
`TypeSafe-Danger-Zone-*` headers are rejected as unsupported.
Cross-family configurations are rejected at admission: if the frozen start point
or any later deduplicated candidate for the frozen public model belongs to the
other family, the whole request is 400 `unsupported_feature` with zero upstream
sends. Nothing is silently skipped, no primary is re-chosen and no conversation
codec is involved.

Session handling is independent of conversation sessions. The session header is
**optional**; a request without one receives a request-unique identity generated
once and frozen across admission and all attempts. A present alias keeps the
existing rules: same-alias duplicates (even with the same value), empty values,
comma-joined values and conflicting alias values are rejected rather than
downgraded to a new random identity; cross-alias equal values are one valid
association. Each headerless request occupies the existing shared in-memory
session-state registry (10000 slots) and its durable binding is retained for the
same 14 days as a conversation binding; it is never allowed to evict chat state,
and when the shared capacity is exhausted admission fails safely (`503
session_capacity`). Header and nonce carry no authentication meaning, the alias is
never forwarded upstream, and no conversation continuation, target selection or
TTL reuse happens for a decision request.

System One has **no masking profile yet**. When the privacy policy is unavailable
its existing error applies; when it is enabled and the actual target is not an
existing qualifying local exemption, the request is 400 `privacy_blocked` before a
mapping lease or send, and the policy is not turned off automatically. A disabled
policy, or an already-valid local provider exemption, relays the raw request and
returns the raw answer. Masked placeholders, captures and conversation
restoration are not used for this protocol. An upstream HTTP 200 body whose
top-level `error` is non-null, invalid answers, a wrong media type, plain text or
SSE, and a truncated/oversized body all fail locally: they never fall back, never
report success or recovery, and never become a second attempt. Complete
downstream write, not merely a valid parse, is what produces semantic timing,
`BusinessSuccess` and candidate recovery.

`usage.input_tokens`/`output_tokens` are the only read usage counters
(`prompt`/`output`); cache and reasoning stay unknown rather than zero. Missing,
null, negative, fractional or overflowing counters leave the answer intact and
record unknown/invalid usage; they never fail or rewrite the body. The returned
upstream `model` is retained as a diagnostic declaration and is not rewritten to
the route/public model.

Configuration keeps router JSON v6/v7, control API v3 and SQLite schema 015;
System One adds no migration. `system-one` is one more canonical provider
`protocol` and the same read-only snapshot `api`; presets, `thinking_style` and
`openrouter_quantizations` stay Chat-only. Strict model-instance routing is
conversation-only (text and image input; audio, documents and video are not
forwarded) and rejects a System One provider; the native decision
path keeps its raw request/response and main safety boundary. The router format
identity is `router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1`; an older Core does not support the
new enum and this source does not promise a direct downgrade of a config that
contains it. The GUI reads the same enum, shows a
native decision/non-stream/no-conversion note, and waits for a matching
snapshot/revision instead of saving optimistically. System One is not
automatic effort/score routing and does not enable Vercel, Vercel-eval,
Ark envelopes, OAuth or any live-service claim.

A minimal private `router.json` shape for one decision provider (synthetic
values; credentials are environment references, never inline keys):

```json
{
  "version": 6,
  "models": [{"id":"decision-model","context_limit":1000000,"output_limit":384000}],
  "providers": [{"protocol":"system-one","id":"decisions","preset":null,"base_url":"https://api.typesafe.ai/v1","auth":{"type":"env","env":"DECISION_KEY"},"models":[{"model":"decision-model","upstream":"vendor-decision-model"}]}],
  "links": [{"id":"build","models":["decision-model"],"model":"decision-model","route":[{"provider":"decisions"}],"attempts":2}],
  "retired": {"providers":[]}
}
```

For Jev on Cloudflare Workers AI, use this provider entry in place of the
`decisions` entry above:

```json
{
  "protocol": "system-one",
  "id": "decisions",
  "preset": null,
  "system_one_upstream_format": "cloudflare-workers-ai",
  "base_url": "https://api.cloudflare.com/client/v4/accounts/<account-id>",
  "auth": {"type":"env","env":"CLOUDFLARE_API_TOKEN"},
  "models": [{"model":"decision-model","upstream":"typesafe/jev"}]
}
```

Replace `<account-id>` yourself and leave `/ai/run` off the base; Core appends
that path and sends `{"model":"typesafe/jev","input":{"state":...,"questions":...}}`.
There is no account or model discovery and no hostname-based format selection.

The [Cloudflare Jev model page](https://developers.cloudflare.com/workers-ai/models/jev/)
shows the bare model payload (`model`, `answers`, `usage`). The generic
`POST /ai/run` endpoint in the [Workers AI REST API](https://developers.cloudflare.com/api/resources/ai/)
wraps that payload in `result`, alongside platform `success` and `errors`.
Sluice expects this REST envelope, not the bare payload.

The client still uses the same standard `/v1/systemone` request. Core validates
and relays only the platform `result` as the native answer. `success:false` or
a non-empty `errors` array in an HTTP 200 response produces a sanitized 502
without fallback; platform messages and errors are not exposed. The existing
privacy gate still applies. The opt-in needs no version bump or migration;
omitting the field restores ordinary System One format. Older strict readers
may reject a document containing the new field.

A local client base is Core's data address (`http://<data_addr>`) and the only
decision path is `/v1/systemone`:

```sh
curl -sS http://<data_addr>/v1/systemone \
  -H 'Authorization: Bearer <local data token>' \
  -H 'Content-Type: application/json' \
  --data '{"model":"build","state":{},"questions":{"pick":{"type":"choice","criteria":{"a":"first","b":"second"}}}}'
```

```json
{"model":"vendor-decision-model","answers":{"pick":{"type":"choice","choice":"first","confidence":0.9}},"usage":{"input_tokens":11,"output_tokens":7}}
```

The local data token is only the Router's caller credential; it is never sent
upstream, and the provider key is never returned to the caller. The answer body
is relayed as the upstream bytes; the example's model and usage are observations
and may legitimately be missing or invalid without failing the answer. Against a fake
upstream, offline tests cover ordinary and Cloudflare-wrapped round trips, platform
failures, cross-family zero-send rejection,
privacy blocking/exemption, cancellation, attempt bounds, restart metadata and
observation/no-replay boundaries. They use synthetic fixtures only and are not a
claim that the current Jev/System One service, real model names, bearer
permissions, criteria element requirements or vendor error shapes have been
verified: those live/trial checks remain **NOT_RUN**.

## Independent Core lifecycle (current source, unreleased)

The first migration from an App-owned Core requires a normal Core stop. After
that migration, quitting the GUI leaves the managed Core serving from the private
runtime directory; the GUI can be replaced while that Core stays running. GUI
and Core can therefore report different versions. A candidate is staged, not
automatically activated merely because a new App was opened.

An idle update requires matching data formats and an authenticated source/target
build pairing. Current packages contain **empty verified pairings**, so automatic
update scheduling stays disabled and an unverified, legacy or incompatible Core
keeps serving. For an eligible future pairing, continuous traffic keeps the update
waiting; switching causes a brief unavailable interval. Manager failure pauses
pending work until recovery; an activated Core is never automatically downgraded.
See [manual package replacement](docs/macos-release.md).

## C2 configuration, provider/model switch and cache TTL (current source, unreleased)

```sh
sluice init
# Schema 4: server in config.toml; models/providers/groups/schedules are
# private in router.json (version 6). Versions 1-4 convert through v5 at
# startup; v5 gains explicit provider protocols. Each step uses a backup and
# v1-4 also keeps its conversion report.
# init starts empty. Populate <state>/router.json before sending model requests.
sluice config check
sluice doctor # offline credential-reference check; no upstream request
sluice serve
# Another terminal, with the same --config/--state-dir overrides if used:
sluice integrate opencode --print
# OpenCode v2 native configuration (v1 stays the default):
sluice integrate opencode --print --opencode-version 2
sluice provider list
sluice provider capabilities [--json]
sluice use <provider-id> --endpoint <link>
sluice status
```

Global path flags go **before** the command. `init` creates schema-4 server TOML,
an empty 0600 version 6 `router.json` with no providers or routes, private tokens
and HMAC key, without overwriting existing documents. It requires Core to be
stopped and repairs an independently missing router document on retry. It does
not delete or reset saved state.

For a schema-3 installation, stop Core, then explicitly run `sluice migrate`
with the same config/state flags. Migration preserves legacy TOML and accounts
in `.schema3.bak` / `.v1.bak` backups, rebuilds the legacy route document through
v5 to a v6 document with explicit Chat protocols, and commits `router.json`
before finally committing schema-4 TOML. C5 can resume an interrupted migration
with schema-3 TOML and an existing `router.json` only if strict parsing and
comparison match the regenerated source/destination document. Both backups
must pass their existing checks before config is committed last; matching router
bytes are not overwritten. A differing/invalid router is refused without writes
with the fixed safe error `router.json already exists; restore or finish the
previous migration before retrying`. Conflicting backups
also refuse; do not delete saved state to force a retry. Actual real-user config
migration has **not been performed**; real user/lab migration still needs separate
permission.

Before upgrading, stop Core and back up the complete config/state installation,
including `router.json` and SQLite state. C2 introduced DB migration **003**
(durable public model IDs and `cache_expired`); the current tree also applies its
later additive migrations through the current SQLite schema **015**. Migration
011 only appends allocation metadata: the allocation-group publication journal,
rule epochs, direct-member bindings, continuations and per-request observations;
012 appends the nullable answer-TPS columns; 013 appends the paired nullable
client-session columns; 014 adds the durable UTC half-hour facts, monotonic
source revisions, per-view daily cache and the UTC meta row; 015 widens recorded
attempt numbers to 1041 and adds the bounded per-request overflow surface for
evidence above the legacy fourth send, with an allocation/history wire wait
bound of 2082. 001–010 stay byte-identical, no existing binding or legacy calendar row is
converted, and only the publication and UTC meta singletons get initial rows.
There is no direct downgrade: do not open upgraded state with an older Core;
rollback requires the matching pre-upgrade backup and binary. Router JSON v6, TOML schema 4, control API v3 and
the SQLite schema are separate version namespaces.

A minimal hand-written `<state>/router.json` for a **local OpenAI-compatible**
upstream is below. Keep the file private (0600); set `LOCAL_MODEL_KEY` in Core's
environment to that upstream's key (fake values only in tests). Match the saved
model's limits and upstream name to your server. Hand-edit only while Core is
stopped; running-Core edits use the C2 APIs below or the C7 GUI editors and
route-dialog Apply described in the Desktop GUI section.

```json
{
  "version": 6,
  "models": [{"id":"local-model","context_limit":8192,"output_limit":1024}],
  "providers": [{"protocol":"openai-chat","id":"local","preset":null,"base_url":"http://127.0.0.1:1234/v1","auth":{"type":"env","env":"LOCAL_MODEL_KEY"},"models":[{"model":"local-model","upstream":"your-server-model"}]}],
  "links": [{"id":"build","models":["local-model"],"model":"local-model","route":[{"provider":"local"}],"attempts":2}],
  "retired": {"providers":[]}
}
```

The fragment above is a minimal current version 6 document; every provider names
one `protocol`. Core loads it directly. A version 1-4 or version 5 document is
converted at startup with the backup/report rules in the routing-policy section,
so hand-editing an old shape is unnecessary and a version 5 document without an
explicit protocol is read as Chat only during that conversion. The effective
provider list's first entry determines the initial default. The printed
provider-only flow never writes an OpenCode file. If you manually merge a
fragment or edit a legacy V1 model, follow that OpenCode version's reload
behavior; V2 normally reloads automatically, and a save/merge is not proof of
load, runtime selection, or auth. The current V2 model editor is a separate,
explicitly previewed flow described below.

This private `router.json` has no provider `headers` member: strict parsing
rejects a user-supplied `headers` map as an unknown field, so no user header map
is stored there or forwarded to a vendor. The internal compiled
route/template header representation is not user configuration; it is populated
from the selected trusted preset. In this build the only nonempty builtin
template header is OpenScale's fixed `X-Wait-For-Slot: false`, applied only when
that preset is the selected OpenAI Chat target, and no custom provider can add
or override a vendor header. Vendor requests carry only the resolved target
authentication and the protocol/preset descriptor headers, plus that recognized
preset compatibility option where selected. See
[outbound identity](docs/outbound-identity.md).

New TUI builds disable Bun's automatic bunfig loading at compile time and can start
from the repository root with its bunfig.toml intact. The clean non-repository cwd
workaround is historical and only needed for older compiled artifacts.
Core, CLI and GUI now use control API **v3** and private router JSON **v6**.
TUI and the frozen v2 contract are unchanged: TUI reports incompatible against
this Core and must use an older v2 Core. Earlier [quickstart](docs/quickstart.md) and `configs/` examples are historical,
not C2 runtime starters. Old V1 and earlier V2 Offering-based configurations are
not accepted; old validation evidence below
does not qualify this source, its state schema, or a newly built package.

- `config check` and `integrate --print` compile schema-4 TOML and private
  `router.json` offline, without opening the database or contacting upstreams.
  `provider list` lists presets, not saved providers. `provider capabilities
  [--json]` prints the strictly validated, embedded **source capability
  inventory** offline; it is not a list of runnable providers. All 21 source
  entries are `unverified`, so the output does not claim that any capability has
  been accepted or that an upstream is currently available. This command reads
  no configuration, state, credential, database, control API or network resource.
  `endpoint list` is removed;
  current selections come only from running-Core `status` / GUI.
- Print defaults to the OpenCode v1 `provider` map with `npm` and `options`.
  `--opencode-version 2` emits the native v2 `providers` map, `package` set to
  `@opencode/ai/providers/openai-compatible/responses`, and `settings` for the
  same URL and file reference. V2 writes neither `settings.include` nor
  `compatibility.supportsPromptCacheKey`: the Responses path keeps OpenCode's
  standard encrypted-reasoning include and session `prompt_cache_key`, and an
  existing explicit v2 Chat package, include or compatibility value is preserved
  by the GUI writer instead of being silently switched or overwritten. This
  requires a Core with the Responses acceptance work. In the GUI, choose v1 or v2 in
  Applications or the fragment dialog before checking, previewing, writing or
  copying the provider-only fragment. This is separate from the current V2
  **OpenCode 配置** model editor, which edits root/primary-Agent model fields in
  an explicitly selected `.json`/`.jsonc` file. Version choice does not detect
  the installed binary. Both versions keep the same model references and
  declaration limits. See [OpenCode integration](docs/opencode.md).
- The v1 fragment emits one `sluice` provider using `@ai-sdk/openai-compatible`,
  `http://<data_addr>/v1`, and an absolute `{file:.../data-token}`. Each link is
  a model `sluice/<link>` (model key and name are the link ID; no `id` override).
  Existing `model-router`/`local-router` entries stay readable. The GUI writes
  only the canonical `sluice` entry and new route declarations under it; it does
  not synchronize, recreate or automatically migrate a legacy alias. A separate
  manual upgrade script will be delivered later.
  Advertised limits are the minima across the link's **switchable models**,
  independent of its current model/provider. The CLI fragment never writes a file.
  After adding/deleting a link, re-copy the fragment. V2 normally reloads
  automatically; do not treat a copy or save as proof that OpenCode loaded it.
  V1 chats use `POST /v1/chat/completions`; the v2 Responses runtime uses
  `POST /v1/responses`. Both use `"model":"<link>"`; authenticated
  `GET /v1/models` lists every conversation link in configuration order, and a
  link whose statically reachable providers are all System One is omitted. The
  same conversation set feeds the OpenCode fragment.
  Old `/<link>/v1/...` paths return 404 without reading the body. The old model
  `router` works only if a link is actually named `router`. Link names still match
  `^[a-z][a-z0-9_-]{0,31}$`, but `api`, `v1`, `healthz`, `control` are no longer reserved.
- `use` still switches only the provider on the running Core and refreshes its
  snapshot before returning. C2 also implements `POST /api/v3/endpoints/{id}/model`
  with `{model}` and whole-document `GET` / `PUT /api/v3/config` in Go. PUT requires
  `router_version` 6 or 7, `base_revision`, `models`, `providers`, `links` and one
  canonical `protocol` per provider (256 KiB maximum); omitted schedules/groups
  keep the saved policy and omitted `spec`/`spec_mode` preserve the saved
  instance declaration. A stale revision gets 409 without changes. A body missing
  the version envelope or any provider protocol is an older writer and gets 409
  `config_upgrade_required` before any write; an invalid protocol is a strict 400.
  GET redacts saved keys; `auth:{"type":"keep"}` preserves an existing provider's
  credentials on PUT. Core validates, atomically saves and hot-publishes accepted
  edits; server TOML changes still require restart. See the
  [v3 contract](api/control.openapi.yaml). C3 exposes these in the GUI, not as new
  CLI controls.
- Each admitted request finishes on its frozen route. Continuations pin the
  **provider and public model** durably across restart while the pinned provider's
  `cache_ttl_seconds` permits: default 300, range 0–86400, measured from the previous
  request's **start**, not completion. Equality stays pinned; exceeding TTL follows
  the current route with `cache_expired`; zero always follows. An invalid pinned
  pair or unavailable credentials forces a switch. New user turns immediately
  follow current selection. Models/equivalence are user declarations, not discovery
  or inference; TTL is not a cache-hit guarantee.
- The frozen v2 TUI (older Core only) Overview lists account IDs under each endpoint (`*`/green
  is current, `>` is keyboard focus). Click an account, or select with arrows and
  Enter, then confirm with Enter or cancel with Esc. Selection is its only write:
  it uses the control token and v2 `provider` field containing the **account ID**,
  waits for a newer snapshot generation/account, and never updates optimistically.
  An active turn finishes on the old account. A failed/unconfirmed switch is not
  retried automatically; refresh/check the snapshot before explicitly trying again.
  `ROUTER_TUI_MOUSE=0` disables mouse input; page/search/scroll/quit remain available.
- `doctor` is an explicit **offline diagnostic exception**: it checks paths,
  permissions and each credential reference with no network or state mutation.
  Errors identify the provider, original reference and readable reason, never keys
  or file contents. `doctor --live [--provider ID]` is a separate paid opt-in:
  one tiny request per requested provider, sorted-first declared model, 30 seconds,
  64 KiB read bound, no redirects/retries/fallback. `--provider` requires `--live`.
- Every accepted request follows its route list (routing policy v5) and attempt
  bound (numeric 1–4, or `-1` for every distinct frozen candidate; new routes
  default to 2), described below. Model catalog discovery
  stays explicit; there is no OAuth/account management or automatic file watching.
  Fourteen-day cleanup remains retention, separate from routing TTL; in-flight
  request records are not cleaned. Other TUI views stay read-only.
- C2 v3 snapshots include public session/request models and additive `route_stats`
  over a 900-second window (up to 200 routes), with explicit truncation/availability.
  C3 exposes GUI configuration editors; C4 adds the read-only Real-time Routing
  graph, link filter, six-character session table/drawer and migration animations.
- Pair Core/CLI/GUI for the current control API 3 contract. Unknown usage
  is not zero. Static loaded facts plus bounded dynamic lists must fit the 512 KiB
  pre-listen snapshot budget. If complete retained historical-provider day stats
  are too large, `data_state=unavailable` with unavailable durable stats/counts;
  admission `ready` is unaffected by that observational failure alone.

**Real-cost gates remain NOT_RUN:** L1 commandcode, L2 commandcode2, L3 opencode-go
and L4 a real OpenCode mid-turn switch each need individual user authorization
with the actual account/provider scope. Neither fake-transport tests nor a batch
live verifier grant authorization or prove real cache/reasoning compatibility.

## Provider key protection (current source, unreleased)

A saved inline provider key is stored AES-encrypted in `router.json` as
`auth.key_enc`. On startup, after the existing v1–v5 conversion, Core seals every
inline API key and writes the root `key_protection` marker before any data or
control listener opens. Protection does not by itself change `router_version`.
This is automatic; no separate encryption command or manual step is needed.
`env` and OpenCode references remain references and are not converted. An
already protected document is read as-is, and a live GUI/PUT key edit on it seals
the new or changed key with a fresh nonce before the write is published.

The encryption key is the private `<state>/credential-key` file (0600). Core
creates it when absent, confirms it durable before writing the protected
document, and never replaces a malformed existing file. A conversion that cannot
be completed and confirmed stops startup before the listener opens; restarting
retries it. The key-protection rewrite creates no new backup. After it, Core
reports only the basenames of pre-existing backups and legacy `accounts.json*`
files (for example `router.json.v<version>-<hash>.bak`); it never logs a key,
document content or state path, and never deletes or rewrites them. These files
can still contain plaintext keys; handle them separately.

Protection covers only accidental reading of `router.json`. It does not stop
deliberate decryption, a whole-state-directory backup (which contains
`credential-key`), another program under the same account, or exposure of
environment/OpenCode credentials; it is not disk encryption or a secret manager.
A missing, corrupt or unusable `credential-key` is never regenerated: the
protected document fails closed, so restore a readable backup or re-enter the
affected provider keys. An abrupt conversion or unprotect interruption can leave
a reserved private staging file; the next Core startup or `sluice keys` run
checks and removes it. The rollback path retains `credential-key`; treat it as
private whether or not a protected document remains.

The format identity is `router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1`: an older build
cannot read a protected document, and supervisor activation requires an exact
format set. Automatic switch refuses a cross-identity pair before any stop, and
automatic restore refuses one; crossing this version is a manual maintenance
stop, install and start (cold replacement), not an automatic update. That
lifecycle gate is separate from encryption being automatic: no operator
encryption step is needed, but an in-place hot swap is still refused. Current
packages still contain empty verified pairings.

To roll back to a build without key protection, stop the new Core, run
`sluice --config <config> --state-dir <state> keys unprotect --confirm`, then
install and start the old build. **Do not start or restart the new Core after
unprotect**: it encrypts the keys again on startup. `unprotect --confirm`
refuses while any Core runs, takes the instance and state-directory locks, writes
the full plaintext document back atomically, and preserves `credential-key` and
existing backups. If the allocation publication journal is pending, it writes
nothing: start a compatible current Core to settle it, stop it, and rerun. If the
old build cannot open the current database schema, restore a complete backup of
the config and state directory taken before this build first started (including
`router.db`) and start the old build instead; restoring only `router.json` is
not sufficient. Stopping has the drain/refusal effects described in quickstart.
Offline synthetic-state and fake-upstream coverage exists for this path; packaged-Core,
real-state and cross-version install behavior remain **NOT_RUN**.

## Routing policy v5: lists, groups and schedules (current source, unreleased)

The routing-policy acceptance record
records the 2026-11-11 offline gate results and capacity measurements for that
tree. Real App acceptance remains **NOT_RUN** pending explicit user approval.
Earlier feature-specific evidence below does not establish the current tree's
acceptance.

Every route has an ordered list of cards and an attempt bound. A card names
exactly one provider or one reusable group. At admission Core expands the list
to a deduplicated provider order and freezes it with the route's current public
model and `attempts`; a later pin, schedule boundary or configuration change
affects only later turns. Lists may be empty: admission still starts from the
current selection (or a continuation's bound provider). A save rejects a card
whose reachable providers do not all support the route's current model; at load,
a provider removed outside Core is tolerated and filtered at admission. A
*failover group* expands its members in order; a *rules group* evaluates
ordered “if schedule then card” branches with a mandatory “else”, first match
wins, and one group expands at most once per request.

A v7 instance card is exactly `{provider, model}` and names one real
`(provider, local model)` leaf; the legacy `{provider}` form stays valid only
in a legacy route or group. `groups[].spec_mode` and `links[].spec_mode` are
`min` or `max`; absence is the legacy plane, never the string `legacy`.
Allocation `groups[].mode` remains the separate `sequential|balanced`
scheduler field. Without `spec_mode` it keeps the legacy allocation plane and
its provider/group members; with explicit `spec_mode` it is an instance
allocation group whose members are direct provider/model leaves only. Instance
allocation uses the existing capacity selector on real provider/model keys
after request eligibility, then the ordinary shared-attempt instance fallback;
legacy and instance references never cross on one static route. A new instance
group or direct list defaults to `min`; omitted
`spec_mode` preserves an existing entity's mode. The first explicit instance
save materializes each reachable leaf's `spec` and writes document version 7,
while an unrelated legacy save stays on version 6. The static aggregate scans
every rule branch and else, but a real request sends only its first matching
branch in saved order. A strict route sends one real target at most once,
rejects a new pin, and keeps conversations with tools and image input only;
audio, documents and video are rejected rather than silently metered. `max` is
an optional range, not a promise that one member supports a cross-member
combination.

A schedule is a reusable condition tree with an explicit IANA timezone: nested
AND/OR, weekdays, half-open local wall-clock time (`09:00` included, `12:00`
excluded; `00:00–24:00` is a full day, and a crossing interval belongs to one
local date), and user-maintained date lists. `Local` and invalid zones are
rejected. Sluice does not download or claim to synchronize Chinese
statutory holidays; an empty date list is shown as “尚未填写日期例外”.

`attempts` is a numeric 1–4 send budget, or the explicit `-1` unlimited
sentinel that uses every distinct frozen candidate. The candidates are frozen
at admission: the start point (a live continuation's bound
provider, else the current primary, which a pin can override) followed by the
deduplicated plan order, filtered to the frozen public model. A provider appears
at most once. Cooling or recovery-busy providers are skipped without consuming
an attempt; one request records at most 16 skips. A complete, bounded,
uncommitted HTTP rejection may move to the next candidate only when its
finite classification is fallback-eligible: the fallback matrix is 400,
401, 402, 403, 404, 408, 422, 429 plus 500–599. Ordinary and structured
400/422 rejections move; unknown-field and payload-size/oversize rejections do
not. Cancellation, transport/read
failures, committed responses and HTTP 200 envelope/stream failures never move.
When every candidate is skipped, a route with at least two candidates
(including `attempts=-1`) returns 503 with Retry-After; `attempts=1` sends once
to the start point without the health gate. No recovery path replays a network
request. Recorded attempt metadata is bounded at 1041 rows per request, separate
from the numeric policy send budget.

A pin is `POST /api/v3/endpoints/{id}/selection` with `provider` and an optional
`config_revision` (the GUI sends the config PUT receipt's revision when it
changed configuration first); `DELETE` with an empty body restores list order.
A stale revision returns 409 `config_revision_conflict` without writing. The
pin lives in the `route_pins` table, not in `router.json`, and creates no
configuration revision. It expires at the next actual plan-order change; a configuration
publication cancels it only when that provider was deleted or no longer supports
the route's current model, otherwise the expiry is recomputed. A pin may name a
provider outside the route list and then sorts first for later admissions; an
in-flight request keeps its frozen route.

Core startup upgrades a version 1–5 `router.json` after database migration and
interrupted-request recovery. Versions 1–4 first use the existing routing
conversion to v5; then every legacy document gains the explicit `openai-chat`
protocol and version 6. A version 5 document only gains that protocol and
version: routes, attempts, models, TTL, credentials, pins and schedules are not
reordered or rewritten. Before commit Core writes a content-digested backup of
the original bytes (`router.json.vN-<sha256-prefix>.bak`), validates the
converted document and compiled view, ensures the `router-v5-conversion.json`
report for a v1–4 conversion before the commit, and then atomically replaces
`router.json`. A new report is committed only after its file sync, rename and
parent-directory sync are confirmed; an interrupted retry re-syncs a matching
existing report without rewriting it, and an unconfirmed report sync stops the
upgrade before any router commit. A matching existing backup is reused and synced;
different content, a symlink or unsafe permissions stop the upgrade, as does a
corrupt or conflicting existing report. Every target group
becomes a rules group, including a group no route references. The v1–4 report
records each converted route list and attempt bound, the target-group member list
the v5 groups no longer carry, disabled failover candidates that were not
merged, and schedules merged from equivalent group rules. Conversion never
creates or converts a pin. A v5→v6 upgrade creates no new report and does not
rewrite an existing v5 report. The version upgrade leaves a version 6 or 7
document untouched; startup provider-key protection seals a plaintext one once
(see below). An older Core rejects v6/v7, and rollback requires the matching
whole stopped-state backup. A failed pre-commit step keeps the original. If the
router rename commits but its parent-directory sync cannot be confirmed, `serve`
exits unavailable before readiness with `router.json upgrade was committed but
its durability is unconfirmed; backups preserved`; the new v6 remains
authoritative, backups are preserved, and Core does not roll back, rewrite the
old document or report a clean ready state. A restart reads the validated v6
or v7 instead of replaying the backup. Version 7 is written only by an explicit
instance save, never by the v1–5 startup upgrade. Hand edits require Core
stopped; running-Core edits use the v3 config APIs and GUI editors below. The
first saved provider that supports the route's model remains the startup default
when no selection exists or the saved one became invalid; it is not an
attempt-order preference.

Minimal version 6 fragment (fake provider IDs and env references; no key value):

```json
{
  "version": 6,
  "models": [{"id":"deepseek-v4.1-flash","context_limit":1000000,
               "output_limit":384000}],
  "providers": [
    {"protocol":"openai-chat","id":"target-a","preset":null,"base_url":"https://example.invalid/v1","auth":{"type":"env","env":"FAKE_A_KEY"},"models":[{"model":"deepseek-v4.1-flash","upstream":"vendor-model-a"}]},
    {"protocol":"openai-chat","id":"target-b","preset":null,"base_url":"https://example.invalid/v1","auth":{"type":"env","env":"FAKE_B_KEY"},"models":[{"model":"deepseek-v4.1-flash","upstream":"vendor-model-b"}]}
  ],
  "schedules": [{
    "id": "workday-morning",
    "name": "工作日 09:00–12:00",
    "timezone": "Asia/Shanghai",
    "when": {"all": [
      {"weekday": [1, 2, 3, 4, 5]},
      {"time": {"start": "09:00", "end": "12:00"}}
    ]}
  }],
  "groups": [
    {"id":"auto-workday","name":"工作日轮换","kind":"rules",
     "rules":[{"id":"morning","if":"workday-morning","then":{"provider":"target-a"}}],
     "else":{"provider":"target-b"}},
    {"id":"fallback-pair","name":"备用对","kind":"failover",
     "members":[{"provider":"target-a"},{"provider":"target-b"}]}
  ],
  "links": [{
    "id": "build",
    "models": ["deepseek-v4.1-flash"],
    "model": "deepseek-v4.1-flash",
    "route": [{"group":"auto-workday"},{"group":"fallback-pair"}],
    "attempts": 3
  }],
  "retired": {"providers":[]}
}
```

IDs use the existing provider/group ID grammar (lowercase, at most 64 bytes);
group and schedule IDs are separate namespaces. Limits: each route list holds
0–16 distinct cards; a failover group has 1–16 members; a rules group has at
most 32 “if” branches plus the mandatory else; there are at most 64 groups and
64 schedules; group nesting depth is 4; one schedule condition tree has at most
128 nodes, depth 8 and 512 date values. A
configuration PUT stays at 256 KiB and the control snapshot at 512 KiB; a
candidate that would exceed the snapshot budget is rejected before publication.
Control API remains v3. A configuration PUT accepts `router_version` 6 or 7 and
requires a `protocol` on every provider; a missing envelope or protocol is 409
`config_upgrade_required` before any write, while an invalid protocol is a strict
400. Legacy v1-v5 fields (`target_groups`, `selections`, `links[].failover`,
`links[].target_group`, `links[].providers`) are also refused with 409. Version
1-4 target groups/failover choices are read only by the startup conversion and
by historical records; they grant no current routing authority. Historical
request records can still carry the old `target_group` decision source; that is
history, not current routing.

## Protocol conformance fixtures

`testdata/conformance/` is the language-neutral, versioned corpus for request,
response and error conversion across the five conversation protocols. The
fixtures are replayed through the real Core loopback harness by
`TestProtocolConformanceFixtures` in `tests/integration`. See
[docs/protocol-conformance.md](docs/protocol-conformance.md) for the file
format, the cross-protocol coverage and the "add a fixture first" rule.

## Chat Completions compatibility regression (current source, unreleased)

`tests/compatibility` is an offline end-to-end corpus over the real Core handler,
real Relay/store and a local `httptest` upstream. Each case owns temporary
HOME/config/state, synthetic credentials and a fake upstream; no real provider,
credential, user state or service is contacted. The corpus classifies results as
`supported_preserved`, `supported_transformed`, `rejected_before_commit` or
`failed_after_commit`. A deliberate local rejection is an expected PASS, not a
product failure: single choice/index 0, `n=1`, strict JSON/UTF-8, fixed resource
bounds and the converted legacy fixture's `attempts:1` route still dispatch
once. Recovery never replays network requests. Expected failure is
classified at the point where an upstream final status/header submission was
attempted, including a 0-byte attempt; persisted `commit_state` alone does not
reclassify it.

`tests/compatibility` contains 19 generic fixtures plus Go-controlled cases for
stream errors, truncation, cancellation, oversize bounds, nullable usage and a
frozen route. The configured reasoning-field rename fixture intentionally lives
in `internal/app/testdata/compatibility-reasoning-mapping.json` and runs as
`TestCompatibilityReasoningMapping`: schema-4 custom providers do not expose
`reasoning_field`, so that test uses the existing unexported runtime/catalog
injection with the real handler, Relay and store. It is not a production test
hook, and `fast` already includes the full `./internal/...` app tests.

```sh
go run ./scripts/verify fast         # internal Go (internal/app and internal/supervisor sharded) + Bun pure tests
go run ./scripts/verify integration  # integration + compatibility corpus
```

`fast` runs `internal/app` as three concurrent test processes together with one
aggregate `go test` for every other `./internal/...` package, so the app's serial
real-clock waits overlap the rest of the internal suite. `internal/supervisor`
then runs as its own five-process step, after that group has finished: mixing
five shards into the app/aggregate phase raised the measured summed supervisor
process time from the three-shard profile's 903s to 1,203s and stretched
real-process tests from 131s to 206s with a 309s shard maximum, despite a
predicted 231s maximum.
Isolating the phase keeps each supervisor process inside the unchanged
10-minute test-binary timeout; the tradeoff is that `fast`'s total wall time can
grow even as per-process time falls.
Every shard still gets `-count=1`, the whole-suite `go test` vet pass runs on the
shared compile step, and each app or supervisor shard keeps the previous
whole-package timeout (`GOFLAGS=-timeout=...`; the last occurrence wins, `10m`
when unset). `GOFLAGS=-shuffle=on` (and the other forwarded run-only test flags
such as `-failfast`, `-short` and `-v`) reaches each shard too, for stability
validation; the integration shards keep their fixed 20m bound. The shard counts
are controlled by `ROUTER_INTERNAL_APP_SHARDS` and
`ROUTER_INTERNAL_SUPERVISOR_SHARDS` (1–16; defaults 3 for app and 5 for
supervisor). Setting either to 1, or a
`GOFLAGS` that changes test selection, package concurrency or output and cannot
be split across shards (such as `-coverprofile`, `-json`, `-run` or `-p=1`),
falls back to the original single `go test ./internal/... -count=1` command for
local diagnosis (so `-p=1` and an aggregate `-coverprofile` keep their meaning)
and does not affect `ROUTER_INTEGRATION_SHARDS`. The `fast-go-internal` wall-time
line covers the concurrent app/aggregate phase, and the supervisor step reports
its own elapsed time.
All shard test names together equal the independent
`go test -list` inventory of their package, with actual `-test.run` selectors
checked by `scripts/verify/main_test.go`; a failing shard names itself and its
failed tests in the `FAIL` line.

`integration` adds `go test ./tests/compatibility -count=1`; `fast` stays offline
and does not run the corpus. These checks prove current-source fake-upstream
behavior, not live-provider compatibility, HTTP/2, native/GUI acceptance or a
full Go 1.25 matrix.

## Usage overview and request export (current source, unreleased)

The GUI's **用量 Usage** destination (internal page key `运行状态`) adds a
server-filtered Overview/Requests view over retained request history and a native
CSV export. It does not change routing, TTL, fallback, privacy processing or
legacy history.

The last 72 hours keep request detail without a 50,000-terminal cap; inflight
or terminal rows without a reliable finish/recovery time are never deleted.
Older terminal evidence is archived into UTC half-hour facts before deletion in
the same transaction: facts keep every existing metric (not only tokens), all
single and combined endpoint/provider/model/status/error/session filters, the
same-unit provider+model relationship and the multi-attempt retry result. New
cleanup never appends to the old local-date table and never prunes identities.
Facts are retained for 1000 days and should be queried in an explicit IANA zone.
An archived half-hour bucket split by a local day boundary is distributed by
overlap duration and reported as approximate; this is not a lossless recovery of
each request's actual time.

The 53-week calendar remains at most 371 local dates. The GUI reads it through
`source=utc`, and can separately inspect the 400-day `source=legacy` archive:
legacy rows keep their original local dates,
values and prune coverage, report `timezone:null` because their original zone is
unrecoverable, and never mix with live detail. The summary uses durable
per-timezone daily caches for complete old local days, today stays live, and the
background prepare order is today, 7d, 14d, then a requested custom range, then
remaining prewarm through today − 370. A historical summary without a valid
cache returns 409 `usage_cache_not_ready`. Only the summary success limit is
2 MiB; cache status, calendar and request pages remain limited to 256 KiB.
Request pages and export expose only the effective 72h
detail interval, with `coverage.detail_from_ms/detail_to_ms`; older days are not
presented as an empty complete export.

The database budget is a soft 1 GiB accounting of the DB, WAL and SHM file
lengths. Complete 72h detail, 1000-day facts and all filter identities take
priority: exceeding it reports `over_budget` instead of deleting facts, pruning
filters or truncating writes. Only rebuildable inactive daily caches may be
evicted and non-essential history prewarm paused; no automatic full VACUUM or
`max_page_count` is used.


- A *logical request* is one parent record; attempt and Provider/model rows are
  matching dispatch units. Provider/model rankings count **associated** requests
  and can repeat the same parent across groups, so those counts and per-group
  token/dispatch totals must not be added together into the global logical or
  global token total. The Requests row shows the matching-unit projection; detail
  separately labels the final response usage, matching usage and all attempts.
- `dispatch_started=true` means `transport.RoundTrip` was invoked. It is not proof
  that a vendor received, executed or billed the request; false is a confirmed
  local stop before dispatch and null remains unknown. DB006 does not backfill old
  rows. Usage may resolve a stored null to true from the **same unit's** valid
  upstream response status or valid, safe upstream token usage, with
  `evidence_source` `observed`, `response`, `usage` or `unknown`. Parent usage
  never proves a child attempt; without positive evidence it stays unknown. A
  stored false contradicted by response/usage evidence is a data error, not
  overwritten.
- Token metrics are field-specific: input includes cached tokens and cached is a
  subset, not an extra total. Known values retain field coverage (`available`,
  `partial`, `unknown`, `empty`) and sample counts; a real zero with samples stays
  zero, an empty candidate set shows no sample, and unknown is not a fake zero. A
  value or sum beyond JavaScript's safe integer is null with
  `numeric_unavailable`, never rounded or truncated. Missing legacy evidence
  stays unknown rather than zero.
- Logical elapsed is the stored `finished_at` minus `started_at` (admission to
  record finish). It is not the legacy `duration_ms`, attempt TTFT, recovery time
  or a client round trip; recovered or inflight rows without a real finish keep
  logical elapsed unknown. The detail still shows the old duration under its
  original name.
- DB006 adds nullable `dispatch_started` columns to `request_records` and
  `request_attempts`; it does not rewrite or backfill old rows, and the read-time
  resolution above does not persist its answer. Rollback with an older binary
  requires stopping Core and restoring a complete pre-upgrade config/state backup;
  there is no down migration, and this source's migration was not run against real
  user state.
- Request detail is retained for 72 hours in bounded archive/delete batches;
  a terminal row is deleted only when its reliable finish/recovery time and its
  admission half-hour bucket end are both at or before the cutoff. There is no
  terminal cap and inflight rows are never deleted. Facts live for 1000 days;
  session-binding idle cleanup remains an independent 14 days. This is retention,
  not a completeness guarantee: successful Usage coverage reports
  `detail_retention_hours=72`, `terminal_cap=null`,
  `history_retention_days=1000`, `live=true` and completeness `unknown`.
- Time range is today/7 days/14 days/custom with an explicit IANA zone; there is
  no All choice. The half-open absolute range is resolved once. Hour buckets
  keep the original 14×24-hour and 337-bucket cap; day ranges can span 1000×24
  hours, touching at most 1002 local dates and 1001 UTC dates. Longer-than-hourly
  ranges require `bucket=day`. Custom boundaries carry the actual offset: a repeated DST hour
  requires an explicit offset, a missing local hour is rejected, and future
  ranges are refused. A custom start may lie only on the zone-local day
  containing now−1000×24h, and its end must be after that cutoff.
  Provider/model/endpoint rankings show up to top 20, plus Other when more
  groups exist and Unknown when missing-identity units exist;
  Other is a distinct-parent union over at most 20 exclusions, not a sum of
  displayed groups.
- Export is native, uses the fixed resolved query copied at click time and reads
  the complete matching retained range, not the 500 rows loaded by the WebView.
  Limits are 100,000 logical rows, 64 MiB and 120 seconds; any limit, cursor or
  identity failure fails the whole export without a truncated success. There is
  no frozen database snapshot: later reads may omit records deleted after the
  export starts. Export is all-or-nothing inside the effective 72h detail window:
  a scope extending beyond `coverage.detail_from_ms/detail_to_ms` fails instead of
  publishing a clipped file. CSV schema 2 appends `detail_from_ms` and
  `detail_to_ms` metadata columns; request rows keep those empty, and the file
  never describes a 72h row set as a complete 14-day export. The CSV uses
  formula-safe escaping, contains no prompts, keys,
  credentials, paths or configuration secrets, refuses an existing target, and
  publishes without overwrite from an owned private temporary file; cancel
  removes that task's temporary file. A forced process kill cannot run cleanup,
  so a private `.sluice-export-*.tmp` file may remain; it is not a
  successful CSV and is not an automatic cleanup guarantee.
- The native export accepts only a typed fixed query plus the epoch observed from
  a verified snapshot for the current native target; it never accepts a path,
  URL or arbitrary request from the WebView. The AppKit save panel can remain
  pending under one reservation, so a second start is rejected as busy and late
  panel callbacks cannot publish for a newer reservation. Only `finished` after
  publication is success; a lost completion event never deletes or relabels an
  already-published file.
- A Core without these usage routes is treated as unsupported (404; the
  current handler reports `usage_unsupported`); the GUI stops automatic usage
  reads and shows an upgrade message instead of rebuilding a fake report from the
  old today table or 500-row list.
- When the Usage page is visible and connected, only the summary refreshes every
  30 seconds; list pages, scroll/filter scope and an export keep their own fixed
  resolved query/read times. Summary, list and export read intervals are not a
  single frozen snapshot. Existing frontend build still reports the pre-existing
  >500 kB chunk warning.

On 2026-10-31 T10's
`go test ./internal/usage ./internal/store ./internal/control ./internal/app
./internal/session`, `go run ./scripts/verify fast`, `integration`, `race` and
`platform`, plus GUI `bun run check` (**1244** tests) and `bun run build`, passed
on historical source baseline `7e72c7e`; those are historical results only and
are not evidence for the current integrated tree.

The automated evidence quoted in this paragraph was recorded for the earlier
privacy/usage integration tree with a canonical short private `TMPDIR`,
`umask 022`, an explicit `GOMODCACHE` and a fresh private
`SUPERVISOR_TEST_OWNERSHIP_DIR` ledger: `verify fast` (26 Go packages and the
Bun TUI step), `integration` and `platform` PASSED, the optional native TUI
package step was NOT_RUN, GUI `bun run check` had **1385** tests with
`bun run build` and root `bun x tsc --noEmit` passing, and native serial
`cargo test -- --test-threads=1` reported **354 passed / 0 failed / 1 ignored**.
Those numbers are historical for that tree, not this routing-policy branch.

For this routing-policy tree, the Task 18 acceptance record records
every required offline gate as PASS on the final uncommitted source,
including the full rerun of the two entries whose first attempt failed (the full
`go test ./...` run and GUI `bun run check`). Only the optional native TUI
packaging step stayed NOT_RUN (T17 artifact absent); the recorded skips are 39
GUI tests, one ignored Rust artifact test, and packages without test files, all
listed in the acceptance record. The previous tree's race run hit the
pre-existing `internal/app` 10-minute package timeout and `internal/supervisor`
flakes that also reproduce on clean `origin/main`; this tree's complete `verify
race` passed with the unchanged 30-minute per-package budget, without any
package hitting it, and with no data-race report. The race wrapper's missing
footer is a harness artifact documented in the record: the verifier itself
printed all three step `PASS` lines and `verify: entry=race OK`, but no captured
wrapper or inner exit code is claimed. The `verify` workflow remains
`disabled_manually`; none of this is a green CI run. The user explicitly skipped
native/manual acceptance on 2026-10-31; that scope skip is not an
automated-check waiver. Actual AppKit save-panel interaction, physical
keyboard/menu, real exit UI and release/install acceptance remain **NOT_RUN**.
The earlier integration review and final tester validated the earlier tree; they
do not substitute for native/manual acceptance of this branching change.

## Desktop GUI (current source, unreleased; local macOS arm64)

AI Services provider details now show OpenCode Go, CommandCode and OpenDesign
subscription quota. OpenCode Go and CommandCode use the provider's configured
credentials; OpenDesign uses a separate device-login quota account that is
confirmed in the UI and can be removed locally. All reads support manual and
60-second refresh, reset times and explicit unknown/stale states. This is
independent of local token accounting and never changes routing. See
[subscription quotas](docs/subscription-quotas.md) for supported URLs, native
credit units, the OpenDesign login/local-removal limits, cache behavior and
verification scope. The
[OpenDesign investigation](docs/opendesign-quota-research.md) remains research
provenance, not product acceptance.

The Chinese Tauri 2 / Vue 3 window includes Routes (home), Applications,
OpenCode configuration, Real-time Routing, Usage (display name `用量 Usage`;
internal page key `运行状态`), Masking, Providers (display name AI Services),
Models and Settings. Routes use a
route → model → target capsule row with search and a model/target dialog.
Apply sends model, list, attempt-bound and thinking changes in **one config PUT**
when configuration changed, then applies any pin/unpin separately;
the current marker waits for the matching newer Core snapshot, not PUT success
alone. Clicking outside stashes intent without applying it; resume reprojects it
onto the latest configuration and reports pruned stale references. Thinking can
follow the request, use a model-global level or a route-local override.
Provider/model editors retain whole-document GET/PUT and saved-credential `keep`;
409 discards the active draft and reloads without automatic retry. Editing requires
a configuration matching the current snapshot and connection. Inert backgrounds
and busy-operation exclusion retain the existing single controller/SSE.
All routes still share one `/v1` address and use `model="<route-id>"`; there are
no per-route addresses, reserved IDs or required constant model name.
Clicking a route's model or target capsule opens a centered route dialog and
hides that row's content: the lit area fills the dialog's available width and
the other collapses to a logo strip.
The model area lists models by vendor with a detail panel (context/output,
thinking levels, providers that serve it and their recent use). The target area
edits the ordered list, the numeric 1–4 or explicit unlimited attempt bound, a
temporary pin with “恢复名单顺序”, and a read-only **actual order** preview that
numbers the providers it would really try, marks cooling skips and “只试到这里”, and can switch to the
next schedule-driven change. The Providers page adds **组** and **时段** tabs:
failover groups edit like a list without the bound, rules groups read
“如果 [时段] → [卡片]” with a fixed else, and schedules reuse the timezone/condition
editor with a read-only preview. Deleting a referenced group or schedule is
refused with the referencing routes. Feature capability v6 must be verified for
the current connection before these edits or pin/unpin are allowed; a missing or
older capability message asks to upgrade Core instead of guessing.
Real-time Routing is an
observational view of that same stream, with no polling or switching on the page:
solid current/dashed old routes, inflight packets, session migrations, link filter,
six-character session IDs and a table/detail drawer. Apply on Routes, then watch
the snapshots; the graph does not change routing. A panel narrower than 760px uses
stacked cards without wires; system Reduce Motion removes animations but keeps
static state/table updates. Hiding the window pauses the local cache countdown,
not the SSE connection.

C5 translates save warnings into Chinese; a changed provider is named only from
the matching updated snapshot, never the draft or stale configuration. One shared
operation result replaces the previous result: success/warnings expire after 8s
or on navigation; errors persist until closed or the next operation. Technical
inputs disable capitalization, correction and spellcheck; human-name fields are
unchanged. C5 adds no schema, control API, DB version or dependency changes.

Cache hit and output speed use summed eligible tokens/time, not averages of row
ratios. Link/route/edge/summary metrics cover the 15-minute `route_stats` window;
session/request details use only the recent 50 requests. Missing/truncated history
is not zero or complete history; unknown metrics show `—`. Credential state is
only the cached **last local observation for that provider ID**, possibly predating
credential edits or ID reuse, not a live key check or upstream authentication.
Only `unavailable` shows `凭据不可用`, with the full historical qualifier on hover;
readable/not-checked states show no credential text or hover.

Rust alone reads the control token and transports the allowlisted v3 snapshot,
events, selection, model and config GET/PUT requests; the WebView never receives
the control token or saved keys. New keys are transient form/request input, not
GUI storage. Neither GUI nor Rust reads OpenCode `auth.json` or automatically
validates keys against upstreams. Explicit migration requires stopped Core and
backup confirmation. The Applications/Services OpenCode fragment is provider-only:
the CLI `integrate --print` never writes a file, while the legacy GUI preview can
write only that provider entry after confirmation. The separate current V2
**OpenCode 配置** editor writes selected root/primary-Agent model fields with its
own private backup/undo journal. The frozen v2 TUI cannot connect to this Core.

C3 is based on the user's C2 correction `fe5d7ce`; that behavior is unchanged.
Historical isolated C3 native agent steps **1–5 PASS**, including exactly **two
curl calls to fake upstreams**; synthetic migration also **PASS**. The user's
combined C3+C4 computer-use functional trial **ALL PASS**, with screenshots, and
the C5-only **13/13** native baseline remain historical, not C7 user acceptance.
**Current C7 — 2026-10-21:** latest required automated functional validation
**PASS with limits** (GUI **680** tests; final-source owned native **13/13** including
the C7 block; actual-Vue browser layout/scroll checks). The failed final native
attempt remains **FAIL, root cause unknown**; one controlled unchanged-source
reproduction passed, not proof of an environment fix. User manual §6.3.3 and native
MRU disk flush remain unverified. Browser 375px/light/dark/emulated reduced-motion
PASS is not native 375px or OS-preference evidence. These are supplied tester/
controller facts, not this docs worker's rerun, full user acceptance, live-provider
validation or release qualification. Run identities, cleanup, request/tuple checks,
failure history and current/manual steps are in the
[trial README](apps/gui/scripts/c4_trial/README.md#current-c7-validation--2026-10-21-testercontroller-supplied).
Current C3 probe/repeat instructions, including strict private paths and the debug
identifier, are in the [GUI README](apps/gui/README.md#c3-隔离验证探针debug-onlytester-操作).

The native menu bar shows the first endpoint's current account (20 characters),
connection/Core status and checked accounts. Each route's submenu lists the
provider order from the snapshot's frozen plan first, then the remaining
providers that serve the route's current model; the current primary is checked
and a pinned provider is marked. Choosing one pins it; a route with a pin also
shows “恢复名单顺序”, which calls the selection DELETE. These actions reopen the
window. Choosing a provider and Stop require confirmation; “恢复名单顺序”
submits the DELETE immediately without a second confirmation. Hiding the window
keeps its single SSE. A connection identity or revision change while
that restore is in flight makes the GUI abandon it silently; the pin state then
comes from the next snapshot.
Historically, G2's isolated native debug probe passed a continuous 600149ms hidden interval:
lab CLI selection reached the actual NSStatusItem title in 831ms, before reopening.
Native menu confirmation/check restoration, owned stop/quit and opt-in automatic
start/external no-takeover also ran against router-lab; see the GUI README for safe
reproduction and the remaining physical UI/release-runtime boundaries. G1/G2
scripts use old navigation and are historical evidence, not current C3 proof.

Build locally with Bun, Rust and Xcode command-line tools, from `apps/gui`:

```sh
bun install --frozen-lockfile
bun run check
bun run tauri build --bundles app --no-sign
# Output: src-tauri/target/release/bundle/macos/Sluice.app
```

This builds only the local arm64 `.app`: no install, Developer ID signing,
notarization, updater or CI. `--no-sign` explicitly skips Tauri's signing step;
Apple's arm64 linker still embeds its default ad-hoc Mach-O signature. This is
**not a signed/sealed distribution bundle** (strict bundle signature verification
fails), not a Developer ID app, and not a promise of Gatekeeper acceptance.
Do not set `signingIdentity: "-"` to try to make it unsigned: that requests signing.

**Opening the GUI immediately connects using its saved settings**. “打开 GUI 时自动启动
Core” (`auto_start_core`) is **off by default**, including old three-field settings.
When enabled, it attempts one owned start only after the first connection result
is explicitly `connect_failed`; never after initial success, credential/config or
version errors, later disconnections, or a failed settings read. This is not login
startup and does not take over an external Core. Settings are private, atomically
replaced 0600 `gui-settings.json` under
`~/Library/Application Support/local.sluice.gui/`; logs are under
`~/Library/Logs/local.sluice.gui/core.log`. Set absolute router/config/state
paths before a lab run; empty config/state fields mean the real Core defaults.
See the [GUI development README](apps/gui/README.md) for the native-path preflight
and isolated router-lab procedure. Do not launch the default app as a smoke test.
Multi-client SSE drain validation requires a Core built from **this branch**
(includes `11f7be4`); an older globally installed `router` is not valid evidence.
Build into the isolated runtime HOME; no global install is required.

- Start/stop controls manage only the Core `Child` started by this GUI. An
  externally started Core has **no Stop button**; stop it in its own terminal.
- Stop is confirmed, then sends TERM and waits up to Core's 30-second drain.
  The GUI releases its SSE subscription during stopping. Only after 35 seconds
  can the user explicitly force-kill (requests may become `interrupted`).
- The app menu / ⌘Q asks to stop an owned Core and waits for its exit; Cancel
  leaves it running. Closing the window hides it; Dock reopen shows it again.
  Uninterceptable native quit sends TERM without waiting. A GUI crash leaves
  Core running; a new GUI sees it as external and cannot reclaim ownership.
- Finder does not load terminal exports: env credentials may be unavailable.
  Use file/opencode references, or start Core in a terminal. Changing server TOML
  requires restart; C3 GUI editors use the C2 router-document APIs to hot-publish
  changes. Saved keys are never read back. The Applications/Services fragment is
  provider-only; the separate current V2 **OpenCode 配置** editor can write only
  the selected `.json`/`.jsonc` root and explicit-primary Agent model fields after
  preview. It preserves other bytes and keeps private backup/journal content in
  Rust. See [OpenCode integration](docs/opencode.md).
- No login startup, notifications, tray usage statistics, multi-platform packaging
  or OAuth/account management. Synthetic
  native / DOM probes verify real WKWebView behavior, not every physical ⌘Q,
  red-close or Dock input path; current functional acceptance is recorded above.

## Historical configured-endpoints candidate — not this source's acceptance

This feature is dirty source based on `d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0`,
not functionality already present in old main. **The authorized T0–T18 scope is
complete**: task reviews and final SPEC/QUALITY fix re-review passed; the independent
post-fix tester ran **38 commands (36 exit 0, 2 expected exit 2)** with no unexpected
failures/timeouts. Go: **2072 pass-events / 14 SKIP / 0 fail**; full Bun: **269/0**;
root TypeScript: **0 diagnostics**. Only **user acceptance** remains, followed by
any separately authorized commit/merge or publish/live work. None happened automatically.

- Start with the complete [version-bound historical Offering-based example](docs/quickstart.md#historical-offering-based-example-retrieval),
  not a V1 template with a few added fields. See the [V2 quickstart](docs/quickstart.md#configured-endpoints-v2-current-candidate).
- `init` still creates a V1 template. Manually replace it with a complete V2
  candidate; global `--config` / `--state-dir` flags go **before the command**.
  `config check`, ordinary V2 `doctor`, and `integrate opencode --print` are
  offline. V2 `doctor --live` is **unsupported**.
- Each subagent chooses its own custom Provider/baseURL, e.g.
  `sluice-plan/router`, `sluice-code/router`, `sluice-review/router`.
  Your Harness must already supply a valid session header. Printing a fragment
  cannot create that integration. Router's data token is required even when the
  selected local Provider explicitly declares NoAuth.
- Cloud connections require HTTPS and env/explicit API-key references. Local
  NoAuth permits only generic literal `127.0.0.1` or `[::1]`, not `localhost`.
  Tools/stream default **false**; the complete three-agent example explicitly sets
  both **true for all three**, including reviewer. Declarations are not live verification.
- Restart to apply edits. To keep old sessions working, retain their original
  enabled Offering/Provider/Model unchanged; changed/removed identity is rejected
  with 409 rather than migrated or automatically retried on another route.
- Upgrade Core/CLI/TUI together for **control API 2**. DB **003** is additive but
  cannot directly downgrade; stop and back up the installation before upgrading.
  Package/native-inventory **schema 1** is a different version namespace.
- Missing usage remains **unknown**, not zero. V2 has no price snapshots or
  monetary estimates; price revision/estimate remain null.

Current locally tested archive (scratch, not published):
`logs/final-fix-native-6ttdi9i6/native-tested.tar.gz` under this scope's
`.superpowers/sdd/2026-10-05-config-driven-endpoints-plan/`, SHA256
`bda4c186a4c71b3a4884b1aea4b3a26ed6caf584b238768e488d10b914513f5e`,
version `0.1.0-configured-dev-d16ff063b9af`.
Metadata stays **maturity NOT_RUN**, `tested_native=true` (Mac only). Synthetic
three-agent tools/stream/restart acceptance is **not** actual OpenCode/SDK version
compatibility, live-provider acceptance or a release guarantee.

Final fixes cover all V2 inbound JSON raw UTF-8 and generic complete raw SSE-frame
guards, PowerShell launch-owned status cleanup failure retention, and accurate CLI
help. PowerShell failure-runtime execution remains **NOT_RUN** (static checks only).
Actual same/different compiled Core pairing with the packaged TUI was independently
rerun: same succeeds; wrong build silently exits 1 after one snapshot, zero events
and zero upstream calls. The former snapshot-JSON-only proof gap is closed.
Old 9bf68 packages and pre-fix 33-command results remain historical, not current.
Original permission0500 SKIP, pwsh/native Windows/Linux, real OpenCode/AI SDK and
provider/live validation remain unperformed; this is not all vendors' complete API support.

That historical candidate did not support native Anthropic/Gemini/Responses,
multimodal input, arbitrary upstream headers/query-auth, hot reload,
CRUD/secret backend, automatic discovery, retry/fallback or Router-side tool
execution; the current source's five-conversation-plus-one-decision boundary is
above.

## Historical D24 status (not evidence for V2)

- Historical D24 Product Candidate **C** `171e34b1cd49f8283fa02cdad44920bd5b050926`
  (`integration/d24-pre-t18-closure`, version `0.1.0`): the three native preview
  packages passed the release-packages matrix — a **bounded native preview**,
  **not** a Release Candidate, released artifact or production-ready build. The
  historical package evidence is not included in this repository.
- Historical pre-D24 product candidate `84d33bbc70ce2214d6af19d8cb3eb53869476a92`:
  macOS arm64, Linux amd64 glibc and Windows amd64 packages all passed the
  historical native `0.1.0` matrix (release-packages run `35816332507`).
  The prior local macOS archive (`ff2c9bee36193ff619086e99d0fb6918c1d74eb8b87d29fc60042a0267e69415`)
  is `SUPERSEDED_LOCAL_EVIDENCE`; the prior failed matrix run `35694155630`
  is `SUPERSEDED_FAILED_PACKAGE_RUN`.
- Live OpenRouter, `reasoning_details`, and the T18 end-to-end live cases:
  **NOT_RUN**.
- Human pilot: **PENDING_USER**.

Historical status: the D24 `C` package matrix is **PASS as a bounded native preview**,
but `C` is **not** a published release candidate or production-ready build. The
historical `84d33bb` package is retained as **READY_FOR_T18_AUTHORIZATION**
historical evidence only. Only the listed native targets/OS versions have been
tested. See [release notes](docs/release-notes.md) and
the [release matrix](docs/release-matrix.md) for the full gate table.

## Requirements

The packaged binaries are **runtime-free**: no Bun, Node or Go is needed to run
them. Building or verifying **from source** requires Go `1.25.0`, Bun `>= 1.3.0`
(the floor declared by OpenTUI `0.5.11`; newer Bun is accepted, CI uses `1.3.14`)
and OpenTUI `0.5.11`. See the
[quickstart](docs/quickstart.md).

## Historical V1 preview quickstart (D24 macOS arm64; not the V2 archive)

```sh
shasum -a 256 local-llm-router-0.1.0-darwin-arm64.tar.gz   # current D24 C: expect c0d1b1216ce8956662f667551051b277949709b617a9fa041d2b9be54a9b7791
tar -xzf local-llm-router-0.1.0-darwin-arm64.tar.gz
cd local-llm-router-0.1.0-darwin-arm64

./router init        # creates the private config template and local tokens
# edit the config: set a non-empty OpenRouter provider_slug; keep credentials as references
./router config check
./router doctor      # offline diagnostics; `doctor --live` would spend provider quota
./router serve       # foreground Core: "router serving data=... control=..."
```

In a second terminal run the **separate** TUI (it is read-only and independent;
`q` exits the TUI but never stops Core):

```sh
ROUTER_CONTROL_TOKEN="$(cat "$HOME/Library/Application Support/LocalLLMRouter/state/control-token")" \
./router-tui
```

The TUI defaults to `http://127.0.0.1:8788`, the Core default control address, so
`ROUTER_CONTROL_URL` is only needed when `control_addr` is changed. The
`data-token` and `control-token` files are printable base64url text carrying 32
bytes (256 bits) of random entropy and are the only values usable as bearer
tokens. The `session-hmac-key` file is raw binary and must never be passed as a
bearer token.

Then print (never write) the OpenCode fragment and merge it manually:

```sh
./router integrate opencode --print
```

The fragment references the local data token with OpenCode's literal
`{file:/absolute/path/.../data-token}` substitution and points at
`sluice/deepseek-auto`. Only the agents that should use the router need to
be pointed at that model. The existing OpenAI OAuth main agent is untouched.

### Stop and roll back

- Stop with Ctrl+C or `kill -TERM <pid>`. Core drains in-flight requests for up
  to 30 seconds, flushes metadata, closes the store and releases the lock.
- On restart, Core recovers interrupted requests as explicit unknown states and
  never replays completed work.
- Roll back by restoring your backed-up OpenCode configuration (or changing the
  agent's model back). This historical runbook used the CLI `integrate --print`
  flow, which never writes an OpenCode file, so there is nothing router-driven to
  revert from that flow. The current V2 GUI model editor is separate and records
  its own private backup/undo journal.
- Remove by deleting the extracted directory. Optionally also delete the config
  and state directory (database and local tokens) if you do not want the
  metadata. There is **no service installer/uninstaller and no auto-start**.

## Retained V1 cost semantics (V2 has no price estimates)

Go usage is an **equivalent estimate**, not new cash spend; OpenRouter inference
is **billed spend**. They are reported separately. Unknown usage stays
**unknown** and is never shown as `0`, and no exact ROI/saving is claimed.
Session pinning fixes the route, not the price.

## What V1 does not do

No automatic retry or cross-upstream fallback, no system
service/installer/uninstaller, no OAuth or account management, no quota engine,
no session unbinding, no TUI write controls. TUI Settings shows no credential
values. V1 also had no hot reload: it read configuration at startup, so an edit
needed a restart. The current Core differs: accepted GUI/router-document
`router.json` saves, including provider keys, are validated, saved and
hot-published before the control response returns, while server startup
configuration in `config.toml` (listener/address settings) is still read only at
startup and requires a Core restart.

## Documentation

- [Quickstart](docs/quickstart.md) — canonical CLI usage and exit codes.
- [Outbound identity](docs/outbound-identity.md) — credential, header and body
  identity at vendor egress.
- [Release matrix](docs/release-matrix.md) — per-target native evidence.
- [Release notes](docs/release-notes.md) — scope, invariants, limitations.

## License

Apache-2.0. See [LICENSE](LICENSE).

### 历史记录与目录辅助导入

使用记录页提供保留期内的分页历史和准入时决策解释；旧记录明确缺少解释，不从当前规则反推。历史升级新增DB004；升级/回滚和验证边界见本仓库的迁移测试。

模型页可从已保存提供商显式获取 `/models`，并显式刷新 models.dev 资料。目录是声明与标价，不能证明模型权限或实际能力；未知上限需手填，已有值保留。确认后沿用一次配置PUT，不自动选择模型或路由，也不会把提供商自动加入名单。获取/刷新均无重定向或重试；断网仍可手动添加。

应用连接页分别展示本地配置检查与本次Core启动后的流量观察。新打印片段包含`X-ModelRouter-Client: opencode`，这是可伪造的应用声明，只用于观察，不改变权限、session或路由；不会转发给上游。旧接入未带标记时不能归属为OpenCode，可重新预览后自行确认更新。


## Passive health and routing attempts

Version 5 routes always carry their ordered list and `attempts` bound (numeric
1–4, or `-1` for every distinct frozen candidate; new routes default to 2);
there is no separate route allow-list or policy enable toggle. A route with
`attempts=1` sends once. The GUI reads Core capabilities before it allows
editing the bound and accepts the exact feature-6 contract (`version:6`,
`max_attempts:4`, `default_attempts:2`, `unlimited_attempts:-1`, and the same
108-status matrix: 400, 401, 402, 403, 404, 408, 422, 429 and 500–599).
The current endpoint emits only v6; feature versions 4 and 5 remain historical
response and decoder shapes, never negotiated responses. Older GUIs that know
only a previous feature version reject v6 as unknown.
That is a deliberate safe incompatibility, not transparent compatibility. Core
routing never depends on a GUI decoding the capability. The statuses declare
only possible fallback after semantic and safety gates, never unconditional
retries.

Only a complete bounded non-2xx rejection before downstream commitment can enter
that matrix. Ordinary and structured 400/422 rejections may move; unknown-field
and payload-size/oversize rejections do not. Cooling or
recovery-busy candidates are skipped without probing or counting; one request
records at most 16 skips. No transport/read/SSE-protocol/
cancellation/HTTP200-envelope/configuration/store-error path falls back. If every
candidate is skipped, `attempts>=2` returns 503 with Retry-After, while
`attempts=1` sends once to the start point without the health gate. Preparation
and credentials follow the actual provider. The global selection and pins remain
unchanged. A successful later attempt becomes the session's continuation binding
only if the completing request still owns its head; activity/TTL remains based on
request admission time.

Health is passive, per candidate and private credential identity, held only in
memory with one shared 4096-slot budget and a 15-minute statistics window.
Unknown is not unhealthy. T30/credential/candidate tier durations are fixed
30/60/300 seconds; one RateLimit uses a bounded Retry-After of 1–300 seconds
(default 30). Same scope/class needs two accepted failures within a closed
60-second window for the C60/A300 threshold, after which an unresolved recovery
marker renews a tier on one same-class failure. A verified business success alone
clears the classes it covers; a newer terminal fence prevents late old feedback
from overriding it. Only a cooling-expired recovery scope is single-flighted,
and the first verified semantic output releases that owner. There is no
background provider probe. Health reads never resolve credentials or call a
provider, and cannot discover an unobserved key rotation. GUI observations poll
only while the selected provider panel is visible.

History retains selected/admitted/current-attempt/successful-effective providers
separately. Lazy details are bounded at 32 MiB and show at most 1041 recorded
attempts and up to 16 cooling skips.
Reply usage is the final attempt's usage; accumulated consumption is known only
when every attempt reports complete usage. Provider statistics count attempts
plus legacy requests without attempts once; logical request counts retain one
parent record. If terminal persistence fails after a reply, metadata-only retries
run on the existing bounded writer; subsequent requests in that session fail
closed with `session_finalize_pending` until persistence succeeds or Core
restarts. No request body, credential or network replay is retained by that
retry work.

Core startup upgrades private `router.json` from versions 1–4 through v5 to
version 6, and from v5 to v6 by adding the explicit Chat protocol; the version
upgrade leaves v6 and v7 untouched. Each version upgrade keeps the
content-digest backup described above, and v1–4 conversions keep their
conversion report; the separate automatic key-protection rewrite creates no new
backup. A later config save writes version 6 for a legacy-only document, or
version 7 on the first explicit save that carries instance semantics.
Migration 009 adds `route_pins`, widens `request_records.attempt_count` to 0–4
and its skip JSON to 16 items/4096 bytes, and rebuilds `request_attempts` to
permit attempt numbers 1–4. Migration 010 widens calendar units to ordinals 0–3.
Migration 015 widens recorded attempt numbers to 1041 and adds the bounded
per-request overflow surface for evidence above the legacy fourth send; the
allocation/history wire bound for waits is 2082. Migrations 001–014 stay frozen; there is
no down migration. An older binary refuses a newer database
(`store_schema_too_new` / `CodeSchemaTooNew`) and a version 6 or 7 router
document.
Before running this source against user state, stop Core and back up the complete
state plus router document consistently. Rollback requires the matching whole
stopped-state backup, not deleting columns or downgrading only `router.json`.
No user-state upgrade, installation, real-provider billing or release acceptance
has been performed by the isolated automated tests.
