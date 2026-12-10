# Control contracts

## Same-origin upstream account exclusivity (additive)

`upstream_account_exclusive` defaults to false in router.json. Configuration
GET always returns its effective boolean; PUT accepts an optional boolean,
preserves the saved value when omitted, and rejects null. An explicit false
disables the gate. No database migration or schema-version change is required.

When enabled, each normalized scheme/host/port (ignoring API paths) admits one
account identity: provider ID plus a private digest of the actual resolved key.
That account can remain concurrent within its existing limits. Another account
waits until all communication, including response bodies, has ended. When an
eligible queued request must switch accounts and its target's concurrency and
rate limits permit, later same-account arrivals wait under the normal capacity
rules instead of keeping the active account occupied, and that queued request's
existing wait budget is not extended. Frozen
candidates never expand; ordinary, allocation and strict sends share the gate.
Discovery and quota polling are excluded. Turning on with multiple live
identities drains that origin until empty; turning off removes blocking but
preserves accounting and any existing drain latch. Keys/digests remain private
attempt memory, never control output or durable metadata.

## Protocol configuration (router document v6 baseline, v7 additive, control API v3)

- Private `router.json` is version 6 for a saved legacy document and version 7
  once explicit instance semantics are saved. Every provider carries exactly one
  required canonical `protocol`: `openai-chat`, `openai-responses`,
  `anthropic-messages`, `gemini`, `ollama` or `system-one`. This saved provider
  field is the preferred protocol and the only primary-protocol authority;
  optional `additional_protocols` may declare the same account also serves other
  conversation wires. Public models, routes, auth, request bodies and the
  read-only snapshot API are not another switch.
- `openai-chat`, `openai-responses`, `anthropic-messages`, `gemini` and `ollama`
  are conversation protocols and convert into each other. `system-one` is a
  decision protocol: it never converts to or from a conversation, has no stream
  variant, and keeps the raw request/answer profile. A frozen plan whose start
  point or any later candidate belongs to the other family is rejected at
  admission with 400 `unsupported_feature` and zero upstream sends; it is never
  silently skipped.
- `GET /api/v3/config` returns the saved document's `router_version` (6 or 7),
  the redacted document and each provider's `protocol`. A snapshot
  `ProviderConfig.api` is compiled, read-only output: `openai-chat` maps to
  `openai-compatible`, while the other five protocol IDs (including
  `system-one`) keep the same spelling. It is not accepted in a configuration
  PUT. Unknown or missing API/protocol values fail closed instead of falling
  back to Chat.
- `PUT /api/v3/config` accepts `router_version` 6 or 7 and, for every provider,
  a `protocol`; the version gate applies even when the provider list is empty. A
  missing envelope or provider protocol is an older writer and returns 409
  `config_upgrade_required` before any configuration, credential or
  quota-binding write. A present but invalid
  protocol is a strict 400. `base_revision`, whole-document replacement, `keep`
  auth, retired IDs and the 256 KiB request bound are unchanged; omitted
  schedules/groups keep the saved route policy, and omitted `spec`/`spec_mode`
  preserve a saved instance declaration by identity.
- Provider-key protection is storage-only: Core serves the same control
  representation for plaintext and protected documents. PUT accepts only the
  existing `auth.key`/reference/`keep` forms and rejects `key_protection` or
  `auth.key_enc` as unknown fields; GET exposes only the credential kind,
  reference/env name, `has_key` and `key_hint`.
- Presets remain Chat-only. A non-Chat provider uses
  `preset:null` with an explicit base; Chat-only `thinking_style` and
  `openrouter_quantizations` are refused on another protocol rather than
  ignored. The router-document format identity is `router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1`;
  a v6 document stays v6 at startup and an older Core rejects the new enum
  rather than partially saving it. Identities without a format change are not
  renumbered. Router JSON v6/v7, server TOML schema 4, control API v3 and the
  current SQLite schema 015 are separate version namespaces; this protocol
  configuration feature adds no SQLite migration of its own.
- A custom conversation provider may carry an optional `additional_protocols`
  list. It declares that the same base URL, credential and account-wide limits
  also serve those wires. The list has at most four distinct canonical
  conversation protocols (`openai-chat`, `openai-responses`,
  `anthropic-messages`, `gemini`, `ollama`); it never repeats the primary,
  never contains `system-one`, and is refused on a preset provider. Omission on
  PUT keeps the saved list, an explicit empty array clears it, and an empty or
  absent list is omitted from GET, snapshots and `router.json`. A request
  freezes one wire per candidate before credentials or capacity: a declared
  inbound protocol wins, an official OpenAI Chat table model that cannot carry
  tools switches to Responses only when Responses is declared, and otherwise
  the preferred `protocol` is used. A provider model may set optional
  `responses_only: true` to select Responses ahead of a matching inbound
  protocol; omission on PUT preserves it, false clears it, and a provider that
  does not declare Responses rejects it. Concurrency, rates, cooldowns, quota,
  accounting and account identity stay shared. The request log records the
  inbound `protocol` and each send's `upstream_protocols`. A provider without
  the field keeps its exact previous document, GET and snapshot shape; an older
  Core rejects a document that opts in.
- `system_one_upstream_format` is optional in a saved System One provider and
  in control config GET/PUT. The only value is `cloudflare-workers-ai`, which
  opts the provider into Cloudflare's `/ai/run` request and response envelope.
  Omission on PUT selects the ordinary `/systemone` upstream format. The field
  is not valid for other protocols and requires no version or migration change.
- Startup upgrades `router.json` from v1–4 through v5 to v6 and from v5 to v6;
  a version 5 document only gains explicit Chat protocols and the version 6
  stamp, and the version upgrade leaves a valid v6 or v7 document untouched.
  Automatic provider-key protection rewrites a plaintext v6/v7 document once
  without changing `router_version`; version 7 is written only by an explicit
  instance save, never by the startup upgrade. The version upgrade writes a
  content-digest backup of the original bytes
  (`router.json.vN-<sha256-prefix>.bak`), validates the converted document and
  compiled view, ensures the `router-v5-conversion.json` report for v1–4 before
  commit, then atomically replaces the document. A new report is committed only
  after its file sync, rename and parent-directory sync are confirmed; an
  unconfirmed report sync blocks the router commit, and an interrupted retry
  re-syncs a matching existing report without rewriting it. If the router rename
  commits but its directory sync is unconfirmed, Core exits unavailable before
  readiness; the new v6 and backups are preserved, with no rollback or clean-ready
  claim. A v5→v6 upgrade creates no new report and does not rewrite an existing
  one; a corrupt or conflicting report stops the upgrade rather than being
  overwritten. An older Core rejects v6/v7; rollback requires stopping Core and
  restoring the matching complete config/state backup, not deleting `protocol`/`spec`
  or editing the version number.
- The six data-plane protocol families keep their local credential separate
  from the control credential. All accept exactly one `Authorization: Bearer`
  data token; Messages may instead use one `x-api-key`, and Gemini one
  `x-goog-api-key`. Duplicate, comma-joined, empty, mixed-carrier or query-string
  keys are rejected. Control paths accept only the control Bearer; either native
  header on a control path fails closed. The local data token is never forwarded
  upstream, and each send uses only the resolved saved provider credential.
- System One accepts `POST /v1/systemone` with one strict
  `{model,state,questions}` request and answers with the native ordinary JSON
  `{answers,...}` body. `model` is the route ID, while the saved provider's
  wire model is forced upstream. Stream fields, unknown request/question
  fields, conversation-only parameters and message IR are rejected before send.
  The session header is optional; a headerless request takes a request-unique
  identity that occupies the existing shared 10000-slot session-state registry
  and a durable binding with the same 14-day retention, and it never
  establishes a conversation continuation. Masking is not supported
  yet: an enabled policy blocks a non-exempt target with 400 `privacy_blocked`
  before any send, while a disabled policy or an existing qualifying local
  exemption relays the raw body and returns the raw answer bytes.
- Provider catalog discovery is explicit user action. Saved-provider refresh is
  exposed only for saved Chat providers; other protocols return 404
  `catalog_unsupported` and send no discovery request. The separate
  `POST /api/v3/models/preview` reads an unsaved provider under the rules below.
  Neither path becomes implicit route probing or a new model/route authority.
- Verification boundary: offline tests exercise the focused five-conversation
  matrix plus the native System One decision entry against the real Core and
  local fake upstreams; this contract description is not a product-acceptance
  claim, and a synthetic decision fixture is not Jev/System One service or model
  qualification. Real providers, live requests, real user-state
  migration, ordinary App launch and release/install remain **NOT_RUN**.

## Model instances and min/max aggregation (v3 additive, router document v7)

- A provider model entry is one real instance: `(provider, model)` resolves to
  the endpoint's `upstream` wire model, and an empty `upstream` falls back to the
  local `model` key. A provider model optionally carries `spec`
  (`context_limit`, `output_limit`, optional `input_limit`, `tools`, `images`,
  nullable `reasoning`): positive integers, `output_limit <= context_limit`,
  `input_limit <= context_limit`, all within JavaScript's safe integer range.
  `input_limit` is an independent per-instance declaration, never inferred from
  `context_limit`, a live catalog, a model name or another instance; omission
  keeps the prompt budget unknown and is preserved across save/reload. Absent
  `spec` inherits numeric limits from the global model and resolves
  capabilities as described below, never from names or a live catalog. The old concurrency/rate `limits`
  object is unchanged and separate from `spec`.
- A group or a direct `links[].route` list carries `spec_mode`: `min` or `max`.
  The absent field is the un-converted legacy plane and keeps its old
  single-model semantics; the literal string `legacy` is never accepted. A new
  group or new direct instance list defaults to `min`; an unrelated save never
  converts an existing legacy scope. An allocation group keeps its separate
  `groups[].mode` (`sequential|balanced`); explicit `spec_mode` makes it an
  instance allocation group whose members are direct `{provider, model}`
  leaves only (no grouped member in this first release). An allocation group
  without `spec_mode` keeps the exact legacy form, and legacy/instance
  references never cross: one static route may not mix a legacy allocation
  group with the min/max instance plane, including branches not selected at
  preview time.
- A card is exactly `{provider, model}` or `{group}`. The legacy `{provider}`
  form remains valid only inside a legacy route/group and is never guessed onto
  a model. Parent aggregation re-reads the real leaves of all reachable rule
  branches and else, never a child group summary; an actual request expands only
  its first matching branch. `min` publishes the numeric per-field minimum and
  capability intersection; `max` publishes the numeric per-field maximum and
  capability union, which is an optional range and never a promise that one
  member supports the combination. Empty leaf sets are not a guarantee.
- Creating/converting an instance scope or adding a newly reachable instance
  reference materializes an independent `spec` for those leaves, then writes
  document version 7. A plain save/read/preview/import/global capability edit
  leaves missing specs absent and existing specs untouched. Materialization
  freezes effective numeric limits and tools, while images and reasoning stay undeclared so they keep inheriting (images from the refreshed upstream list).
  Later edits of a global model do not change that instance; an unrelated save
  preserves legacy declarations, modes, cards, specs and old pins. A pin cannot
  select a member of an instance-mode route; reorder the members instead. An
  instance route sends text conversations with tools and image input (audio,
  documents and video are rejected, not silently metered or converted); a System
  One decision target is rejected.
- `/v1/models` keeps the route ID and the existing `limit.context`/`limit.output`
  keys. For an instance-mode route those values come from the static aggregate
  above. An endpoint whose every statically reachable provider is System One is
  decision-only and is omitted; `POST /v1/systemone` still routes and forwards it.
  Request fit is checked per candidate with a decoded-content estimate:
  UTF-8 bytes of conversation text, tool arguments and tool definitions divided
  by four, plus a fixed framing allowance, plus a fixed 4096 input tokens per
  image. The router never decodes pixels or image dimensions. It is a heuristic,
  not a tokenizer count or a proven upper bound, and wire-only growth (escaping,
  whitespace, member names) does not consume it. A candidate estimated over its
  own context
  is passed over only while another eligible candidate remains; when none
  passes, the remaining eligible candidates are still sent, so an estimate never
  refuses the request. The frozen output budget remains a hard per-candidate
  mismatch, and a declared `input_limit` is a client-budget declaration, never
  an admission gate. A max range never merges different members or branches
  into one supported request.
- `snapshot.endpoints[].open_code_limit` is the additive conservative client
  budget (`context`, optional `input`, `output`) shared with the CLI OpenCode
  fragment's model `limit` object. Context and output are per-field minima
  across every statically selectable instance — distinct local model keys that
  alias the same wire model, both min and max modes, and rule branches that are
  not selected now — bounded by the endpoint declaration; a route with no
  candidate leaf uses that declaration. `input` is present only when at least
  one candidate exists and every candidate declares `spec.input_limit`, using
  the smallest declared value bounded by context; otherwise it is omitted, never
  zero or `context`. Max-mode routes keep their wider advertised
  `context_limit`/`output_limit` and capabilities; this object only narrows the
  writer budget. A current producer emits it for every endpoint and an older v3
  producer omits it entirely; an explicit null is rejected, an absent `input` is
  not a declaration of zero. The same values appear in
  `sluice integrate opencode --print` and the native GUI preview, so the CLI and
  snapshot never disagree field by field.

## Model capability declarations (v3 additive)

- Global `models[].capabilities` and provider-model `declared_capabilities` each
  contain optional `tools`, `images`, `reasoning` boolean/null members. Omission
  of the whole object on PUT preserves it by identity; a supplied object replaces
  all members, with absent/null members inheriting. Unknown is never saved as false.
- The image declaration uses global false, explicit raw instance value, global
  true, verified upstream declaration, then false. The imported catalog snapshot
  is display-only for images and never fills an absent instance image answer.
  Absent/null `spec.images` follows upstream; true/false is explicit.
  Documents are not rewritten to add the setting. The same resolved answer feeds
  provider details, instance admission, live endpoint min/max advertisement and
  `integrate opencode --print`; a runtime image refusal remains display-only.
- Tools/images constrain the overlaid source and final outgoing body, including
  fixed targets and live continuations without rebinding them. Image rejection
  is terminal on a legacy route, not a media fallback; an instance link instead
  skips an image-incapable frozen candidate as described below. Only actual
  image parts use this flag. Opaque-media consent stays separate. Reasoning is
  metadata, not a thinking knob.
- Instance min/max intersect/union capabilities. Legacy advertisement intersects
  the complete statically reachable candidate set, including inactive branches,
  not only healthy providers or the first N attempts. Numeric endpoint limits
  retain their existing meaning. Strict instance media accounting admits image
  input only: audio, documents and video remain terminal `400
  unsupported_content`, and a request carrying an image is sent only to an
  instance whose resolved `images` declaration is true. Image-incapable
  instances are skipped without consuming an attempt and appear as
  `image_unsupported` target skips (`provider` plus `model`); when no eligible
  instance remains because all targets were image-filtered, the request is
  `400 unsupported_content` with a durable request ID (also in `X-Request-ID`).
  Its detail carries the bounded exact-target skips, zero attempts and
  `dispatch_started: false`; it does not advance the session's binding or head.
  An instance link's
  advertised images follow the same min-intersection/max-union rule as its
  other capabilities, using the resolved declaration above. Legacy Chat,
  Responses, Messages and Gemini intersect every reachable candidate; Ollama
  and System One cannot forward image input.
- Runtime image refusal is the failover-time backstop, separate from health,
  quotas, cooling and selection. A complete, bounded `400`, `415` or `422`
  response to a request that actually carried an image marks the exact
  provider+model in Core memory only (restart clears it) when the message is an
  explicit model-level statement that the model cannot accept image input or an
  explicit rejection of the `image_url` variant. A rejection of one image's
  format, bytes, size or content policy is not a model-capability fact and never
  marks the target. Explicit context, content, quota and proved unknown-field
  rejections take precedence over matching prose. The marker is scoped to the
  provider and local model generation observed at
  admission, so a changed, removed or re-created target neither inherits nor
  revives it. It writes no skip row for the send that was rejected, no provider
  health or quota state, and does not change `router.json`. Later requests
  carrying images skip that target as `image_refused` (again with `provider`
  plus `model`); a text-only request is unaffected. The refused send persists
  its actual `upstream_status` and fixed `error_code: image_refused` on the
  attempt even after a successful switch, and consumes the ordinary attempt budget like a
  fallback-eligible rejection, and never resends the same target. A
  fixed/strict target or an `attempts=1` link is rejected at the original
  target; no candidate budget is increased. Only an image refusal with nothing
  left to try, or a link in which no instance declares images, becomes `400
  unsupported_content`; a mixed exhaustion keeps the most recent ordinary real
  `503`/`429` terminal. The public refusal reason is one of the fixed finite
  categories (unknown `image_url` variant, not multimodal, no image input); it
  never echoes upstream bytes, request text, thinking content or credential
  material, and the same rule keeps that text out of diagnostics and logs.
  The shared 16-row history bound does not let image skips consume the
  separate health/capacity scan budget.
- `GET /api/v3/runtime/image-refusals` is the bounded read-only view of the
  memory-only refusal list: exact provider/model, upstream wire model and the
  first refusal instant, only while that target generation is still current, at
  most 1024 rows and 64 KiB. It is not part of the
  snapshot, resolves no credential and reads no durable state; restart empties
  it. The GUI provider details reads it as display-only evidence: it does not
  rewrite configuration or lower the advertised image declaration.
- Live `snapshot.endpoints[].capabilities` publishes concrete tools/images/reasoning
  from the same view as the OpenCode fragment. V1 explicitly emits `tool_call`,
  `reasoning`, `modalities`; V2 emits `capabilities.tools/input/output` and
  `capabilities.reasoning.supported`. Input is text or text+image, output text;
  no effort or variants are generated. Missing live capability fields cannot
  authorize a native OpenCode write. Printing never changes user configuration.
- Additive `snapshot.providers[].models[].capabilities` is the provider-detail
  projection of tools/images/reasoning plus the verified
  refreshed upstream row (`image_upstream`, `input_modalities`,
  `output_modalities`, `refreshed_at`, `failed_at`, `refresh_error`). An older
  v3 producer omits the whole object. Under byte pressure a current producer
  drops refreshed evidence first, then omits the capability object if keeping
  the effective booleans would still exceed the wire budget. Omitted data is
  unknown, never a locally recomputed static inference. The projection never
  resolves a credential and does not change `config_revision`.

## Startup image capability refresh (v3 additive)

- The Core refreshes image input from one upstream model-list request per
  audited provider after ordinary active readiness, or after the first
  successful handoff activation. Standby performs no credential read, request
  or state write. A failed or canceled activation never starts a refresh, and
  repeated activation reuses the one flight.
- Only frozen catalog templates with a documented OpenAI Chat `GET {base}/models`
  contract are audited in this version. The request uses the canonical saved
  base plus exactly `/models`, the provider's own resolved credential, no
  version guessing, no redirect (same-origin included), no auth-header fallback,
  no retry and no pagination walk. A `has_more`/`next`/`next_page_token`
  pagination claim is a failed refresh, not a truncated overwrite. Models.dev is
  never contacted.
- A successful result is stored in the private state directory in a separate
  file with source, success timestamp and per-upstream-ID image/modality values.
  An explicit `vision`/`supports_vision`/`capabilities.vision` boolean wins;
  otherwise an input-modality list decides, with `image/jpeg` and other
  `image/*` media types counting as image. Neither source means unknown. Only
  the upstream ids this Core is configured to route are recorded: a row for any
  other id, including one that echoes the request's credential, is discarded
  before it can reach state or the WebView. Modalities are normalized to the
  finite `text`/`image`/`audio`/`video`/`pdf` vocabulary, so no provider-supplied
  string is persisted or projected. The file never contains a credential value:
  the actual credential identity is an HMAC under a state-private stable key.
- Evidence crosses a restart only when provider ID, protocol, canonical address
  including path, credential reference, actual credential identity and the
  trusted provider configuration digest all match. The digest covers the audited
  template, protocol, address, credential reference and the ordered
  public-to-wire model mapping; numeric limits, capability flags, capacity,
  headers, bodies, the display name and credential values are excluded. The
  configured managed-key identity uses a separate HMAC purpose from the resolved
  credential identity. Older cache records with credential-dependent ordinary
  digests are discarded, not migrated.
  Active startup loads and reconciles local state even without any eligible
  HTTP jobs. A managed-key rotation, a template/address/model mapping change, a
  delete-and-recreate under the same id or a provider removal retires old rows in
  publication order. An unrelated provider keeps its verified history. Failed
  cleanup leaves retired rows untrusted in memory and is retried. If storage
  keeps failing and the Core stops before cleanup is durably recorded, a later
  process cannot know about an intermediate configuration that is no longer on
  disk. A missing or unavailable key is a
  memory-only observation: it never writes an unverifiable record, so one
  provider's missing key cannot make the shared file unreadable for the others.
  A same-identity failure keeps the last success rows and success time and adds
  the failure time. A late result for a changed, removed or recreated provider is
  discarded without recording a failure. The state file and runtime overlay
  never enter `router.json` or a public/private configuration revision;
  admitted requests keep their own frozen route.
- Startup evidence is read through the same immutable graph that admission and
  snapshot projection use, so a completed refresh affects later requests'
  candidate filtering, live min/max endpoint capabilities and
  `integrate opencode --print` without a configuration revision or a
  `router.json` write. It does not enter configuration, does not rewrite a
  document and does not change runtime image-refusal evidence or advertisement
  downward.

## Upstream response model observation (v3 additive)

- Request history detail and each attempt optionally include `response_model`:
  `returned_model`, `conflicting_model` and `state` (`match`, `different`,
  `missing`, `conflict`, `invalid`). Omission/null means unrecorded, including
  older records, inflight requests and calls with no valid response frame.
- Ordinary chat JSON and validated SSE frames observe the original `model`
  before conversion/restoration. The first declared name and first distinct
  name are retained; later empty/matching frames never clear a conflict.
  Names are bounded to 256 printable ASCII bytes without surrounding whitespace.
  Malformed names are flagged without retaining their values. Error envelopes
  are not model declarations, and a missing/invalid name never fails the relay.
- Comparison uses the exact dispatched upstream name, separately for each
  attempt. `different` is a name difference, which can be a legitimate alias or
  version; neither `match` nor any upstream declaration verifies actual weights.
  Observation never changes forwarding, routing, pricing or retry eligibility.
- Database migration 008 adds nullable bounded observation metadata to requests
  and attempts. Existing rows stay unknown; terminal writes preserve observations
  atomically with their existing completion barriers. Old-binary rollback needs
  the matching complete stopped-state backup. Snapshots, lists and frozen v2
  artifacts are unchanged; the existing native history route and 32 MiB detail
  bound apply.

## History failure diagnostics and standalone rejections (v3 additive)

- `GET /api/v3/history/requests/{request_id}` may include an optional
  `diagnostics` object: `state` is `available`, `partial` or `unavailable`, and
  `records` has at most five unique attempt numbers 0–4. Each record carries
  only fixed local enums (`stage`, `reason`, `source`), `observed_at_ms`,
  optional real `upstream_http`/`downstream_http` statuses (100–599) and
  optional `dispatch_started`/`downstream_committed` facts. The object is
  optional as a whole: omission means an older Core or no diagnostics, and an
  absent member is never an empty success. The sidecar remains a separate
  five-record projection even when an unlimited route records more sends: the
  extra `attempts` rows are durable ordinary history and are never clamped,
  renumbered or truncated to the diagnostics bound.
- `source` is `upstream` only when the upstream itself made the statement: a
  non-2xx HTTP rejection or an upstream error envelope. Transport, admission,
  stream-decoder, recovery and Core policy observations stay `router`, even
  when the upstream had already returned HTTP 200.
- Attempt 0 is the request-level admission refusal. A privacy-preparation
  refusal that happened after admission but before any attempt row is linked to
  its parent detail; it is never a standalone rejection. A record for an attempt
  whose main row is `completed` is contradictory and is omitted.
- Linked evidence is promised only while the request start is younger than
  72 hours. After that window a failed, cancelled, interrupted or
  expected-failed request reports `unavailable`; a clean completed request
  omits the object entirely. An unreadable sidecar never fails the
  authoritative history read: it only narrows the object to `unavailable` (or
  omission when no failure is expected).
- If the complete detail would exceed the 32 MiB bound, the
  memory-only `upstream_error` messages are trimmed oldest-first exactly as
  before; if it still does not fit, the whole `diagnostics` object is removed.
  A shortened diagnostic set is never published.
- `GET /api/v3/history/rejections` is the standalone list for authenticated
  ordinary requests refused before any selection, attempt row or transport
  send. Such a request has no history parent, so `diagnostic_id` (32 lowercase
  hex) is only a local correlation handle; the inference response is unchanged.
  `as_of` is the read time and `items` contains at most 50 entries. Only
  attempt-0 records with `stage=prehistory`, `source=prehistory`, wire
  `source=router`, rejected and younger than 14 days are included;
  privacy-preparation refusals and every dispatched attempt are excluded. The
  body must be empty, the method is GET, and the response is no-store and
  bounded to 64 KiB. An unreadable store is `503 history_unavailable`, never an
  empty success.
- Both surfaces contain no prompt, response body, credential, upstream message,
  URL or arbitrary upstream identifier. `diagnostic_id` never appears in the
  inference response and is never a substitute for a request id.

## Request-scoped client session attribution (v3 additive)

- `RoutingRequest` adds the optional `client_session` object, exactly
  `{"client":"opencode","id":"<logical id>"}`. It appears in history items and
  detail, usage request pages and snapshot recent requests. Omission means
  unknown: every record admitted before this fact existed, and every request
  whose native header was absent, duplicated or invalid.
- The only source is OpenCode's single native `x-opencode-session-id` header
  (case-insensitive name). The value is kept verbatim and must be 1–256
  printable ASCII bytes (0x21–0x7E) without a comma. A missing header, two keys
  in any casing, a repeated value or any invalid byte contract is unknown; none
  of them produces an error or changes the response, headers or routing.
- This value is observation only. Session affinity aliases, their conflict rules
  and the installation-keyed session HMAC remain the sole routing identity, so a
  parent and child that share an affinity are still attributed to their own
  request records. The value never reaches an upstream or the routing decision.
- Migration 013 appends the paired nullable `client_session_client` and
  `client_session_id` columns to `request_records` and enforces
  all-or-nothing at the SQL boundary plus the row validator. The pair is written
  in the existing admission transaction, is never copied into the usage
  calendar or aggregates, and is deleted with its request row under the ordinary
  72-hour detail retention. Existing rows stay NULL; an older binary refuses
  the newer database, and there is no down migration or backfill.
- Strict decoders on the GUI/Rust side reject an unknown member or field; Core
  never repairs a malformed stored pair, it treats the surface as invalid.
  Real-state migration still requires the user's explicit authorization.

## OpenDesign login and quota binding (v3 additive)

OpenDesign quota reads additionally require a locally confirmed control-account
binding. All six operations use the exact raw path, existing Host/Origin/control
Bearer checks, strict `application/json` bodies with exactly the named fields,
a 4096-byte body bound and a 64 KiB response bound. They never appear in a
snapshot, configuration GET, database or the frozen v2 TUI.

| Path | Operation |
| --- | --- |
| `GET /api/v3/providers/{id}/quota-auth` | Public authorization/binding projection; no body, no network I/O, no write |
| `POST /api/v3/providers/{id}/quota-auth/start` | `config_revision` → pending attempt with user code, official activation URL and server expiry |
| `POST /api/v3/providers/{id}/quota-auth/poll` | `attempt_id` → pending, awaiting-binding labels, safe expiry/denial/error state |
| `POST /api/v3/providers/{id}/quota-auth/confirm` | `attempt_id` + `config_revision` → persistent bound state and `binding_revision` |
| `POST /api/v3/providers/{id}/quota-auth/cancel` | `attempt_id` → canceled attempt; an existing binding is untouched |
| `DELETE /api/v3/providers/{id}/quota-auth` | `binding_revision` → local removal of exactly that binding revision |

- Only the official `https://amr-link.open-design.ai/v1` inference base URL is
  eligible; other providers return 404 `quota_auth_unsupported`. The device
  protocol uses the fixed `https://amr-api.open-design.ai` origin.
- Fixed errors: 404 provider missing/unsupported, 409 configuration-revision,
  attempt or binding-revision conflict, 400 invalid body, 413 body over 4096
  bytes, 401/403 the normal control boundary, 503 the feature or the upstream
  control plane unavailable. A vendor 401/403 is reported as a safe
  `QuotaAuthState` or 503, never as a rejected Core Bearer. In the quota report a
  rejected workspace credential (401) and a credential without the workspace
  scope (403) are both authoritative `auth_required` states that clear the old
  windows/wallet, so the GUI stops refreshing and asks for a new login instead of
  retrying an outage.
- `QuotaAuthState` contains only `provider`, `config_revision`, `status`,
  `binding_revision`, `account_label`, `workspace_label`, `attempt`,
  `error_code` and `warnings`. No control key, runtime key, device secret, raw
  account/workspace/member identifier, email or upstream prose crosses the
  boundary. Top-level labels describe the existing binding; attempt labels
  describe the account awaiting confirmation. `warnings` is always a JSON array
  on every successful operation, including a removal that produced none; a nil
  internal slice is projected as `[]`, never `null`.
- Confirm, local removal, every control configuration write and every manual
  selection pin or unpin are serialized by one coordinator gate. A configuration
  PUT publishes a new revision, so it is covered by the same gate; a stale
  configuration request therefore observes the new revision and is refused with
  409 before it can invalidate a usable binding. Device and billing requests never
  hold the gate, the routing lock or the manager lock. The coordinator captures
  the provider and revision in a short `DecisionRW` read section, resolves the
  inference credential outside it, and before accepting a response re-resolves
  the credential content and rechecks the
  revision and binding with that freshly validated identity. Because that second
  resolution reads a local source again, the published provider and revision are
  re-checked once more **after** it, on every return path including a credential
  error or digest change: a publication or deletion that lands during the read
  turns the response into 409 `config_changed` instead of returning state for a
  provider that is no longer published at the captured revision.
- Cancellation and local removal are pure local teardown: `POST .../cancel`
  selects the record by provider ID plus the exact `attempt_id`, and
  `DELETE .../quota-auth` by provider ID plus the exact `binding_revision`.
  Neither requires a usable inference credential, so a missing or rotated
  env/OpenCode reference, or an unrelated configuration publication, never
  strands a pending attempt or a binding. The exact selector is also the stale
  guard: a stale attempt or binding revision never deletes a newer record, and
  cancellation still wins over a late approval.
- The binding is keyed by provider ID, canonical base URL and the digest of the
  resolved inference credential content, plus its own `binding_revision`.
  Rotating the content behind the same env/OpenCode reference makes the binding
  unusable (`auth_required`); unrelated edits such as name, models, routes,
  schedules or groups keep it. Deleting a provider retires the ID, and deleting
  or re-adding an identical ID/base/key never revives the removed disk binding.
- Conservative configuration ordering: a delete or an inference-identity change
  (declared base/preset or credential source/content) persists the binding
  invalidation **before** the existing configuration `PUT`. A failed invalidation
  rejects the change with 503 `quota_invalidation_failed`. If the invalidation
  committed but the configuration `PUT` then failed, the inference configuration
  is unchanged, the quota account must authorize again, and the original error is
  returned with `reason: quota_binding_invalidated`. The old control key is never
  restored or reused.
- Cache identity for OpenDesign combines the control-key digest, the fixed
  workspace and member, the inference digest and the `binding_revision`; a
  concurrent rebind or removal can never repopulate a usable projection.
- At startup only the existing private `quota-accounts.json` is read. A corrupt
  or unsafe document disables this feature with the fixed
  `quota_accounts_unavailable` log entry and a `quota_auth_unavailable` /
  `quota_unavailable` observation; inference, configuration, snapshot and the
  OpenCode/CommandCode readers keep working. The document is never repaired in
  place. Core shutdown clears in-memory device secrets and never revokes anything
  remotely.
- Configuration and selection coordination stay installed while that document is
  unusable. A binding cannot be identified or retired without the manager, so a
  write that deletes a provider or changes its inference identity is refused with
  503 `quota_invalidation_failed` and changes nothing; otherwise a repaired file
  or a restart could re-attribute a still-present record to the new identity.
  Unrelated edits (name, models, routes, schedules, groups, cache TTL) and
  normal inference are unaffected, and no unsafe file is repaired.
  `GET quota-auth` keeps returning 503 `quota_auth_unavailable` while degraded.
- `QuotaReport` is additive: optional `binding_revision`; optional
  `duration_seconds`, `reset_mode`, `used_exact`, `limit_exact`,
  `remaining_exact`, `currency` and `payg_enabled` per window; nullable balance
  `remaining` plus optional `exact_decimal`/`updated_at` and the `wallet`/`USD`
  pair. Windows are bounded to 32. The original two vendors keep their numeric
  balances and omit the new fields. The `currency` window unit is Mistral's
  native budget amount; its optional `currency` member is an uppercase
  three-letter code and `payg_enabled` an optional boolean, never inferred
  when absent.
- `used_exact`, `limit_exact` and `remaining_exact` are strict non-negative
  decimal strings with no per-field length cap; the 64 KiB response bound is the
  only limit, matched by Core, the OpenAPI schema and the GUI decoder.
  `exact_decimal` is the wallet's signed decimal string: an optional leading `-`
  preserves a legitimate negative USD balance verbatim, and the same response
  bound applies. The numeric fields are the exact-value projection only up to
  JavaScript's `Number.MAX_SAFE_INTEGER` (2^53-1); anything larger, including
  exactly 2^53, is `null` while the exact string is preserved.


## Provider and model limits, global concurrency (v3 additive)

- Provider and model configuration objects optionally carry `limits`, exactly
  as in router.json version 5 and newer: `concurrency` is 1–1024, `rates` holds 0–4
  rules with `unit` (`requests`/`tokens`), `per` (`second`/`minute`) and
  `limit` (requests 1–1,000,000; tokens 1–1,000,000,000), and one scope cannot
  repeat a `unit`/`per` pair. GET includes `limits` only when the scope
  declares at least one limit. PUT preserves the saved value when a `limits`
  member is absent, clears the scope on `{}`, and replaces it on a non-empty
  object. Validation errors keep the private schema path and fixed reason.
  Provider and model identity, not array position, owns saved limits across an
  ordinary rename/reorder.
- The top-level `max_concurrent_requests` is the effective global request
  concurrency (1–128, default 32). GET always returns the effective number,
  including the default when the saved document omits it. PUT omission keeps
  the saved value and an explicit 32 restores the default. A successful
  publication applies the new value immediately: raising the limit grants
  queued requests in arrival order, while lowering it never aborts active
  requests and withholds the excess until releases fall below the new bound.
  The 32-slot queue and 60-second base wait stay fixed; a cache-affine request
  covered by a provider-concurrency reduction may extend its own wait up to
  5 minutes. A request waiting for a provider slot still holds its global slot.
- Snapshots add the shared `capacity` object defined by the OpenAPI
  `Capacity`/`CapacityScope`/`CapacityRate`/`CapacityHold` components: one
  `scopes` row per
  limited provider/model scope with the concurrency limit, in-flight count and
  strong/weak hold counts, each rate rule's limit and current usage, `waiting`
  and `retry_at`; plus `holds` rows (`session_hash`, `endpoint`, `provider`,
  `model`, `strength`, `expires_at`) capped at 256 with the full `holds_total`.
  `retry_at` is the earliest natural refill that restores at least one unit to
  every rate rule (the latest full-rule expiry); it is null when quota is
  sufficient, any rule holds a pending reservation (it has no natural expiry),
  or `in_flight + strong_holds` reached the concurrency limit. Request usage
  stays exact, including an admitted but unsent request; an unresolved token
  reservation is an estimate and its usage stays null, while the additive
  `estimated_used` carries the current window total (including pending
  reservations) until that reservation settles. It is emitted only when the
  native GUI sends exactly one fixed `X-ModelRouter-Capacity-Estimate: 1`
  request header on the complete snapshot read or its SSE connection; without
  that exact header, including on the SSE stream, the rate keeps the legacy
  shape (`used:null` with no unknown member) so an older strict decoder can
  still read the whole snapshot. `estimated_used` is omitted once usage is
  exact, never accompanies a non-null `used`, and is also omitted when the
  total exceeds JavaScript's safe integer range; a new GUI treats an absent
  field from an older Core as unknown. The complete snapshot keeps its 512 KiB
  bound.
- An older version 5 Core rejects `limits` or `max_concurrent_requests` at
  startup, so rollback requires removing the fields or restoring a backup. A
  GUI that understands only capabilities versions before 4 refuses this Core;
  that incompatibility is deliberate.

## Provider subscription quotas (v3 additive)

- Authenticated `GET /api/v3/providers/{id}/quota` reads the configured provider's
  subscription allowance independently of snapshots and request routing.
  `POST /api/v3/providers/{id}/quota/refresh` requests a refresh. Both paths are
  exact, accept no query/body and require the existing Host/Origin/control-token
  checks. Removed providers return 404; configuration changes during I/O return
  409. Rust permits only these fixed routes and bounds responses to 64 KiB.
- The Core uses the saved credential source, fixed official HTTPS endpoints,
  bounded reads, no redirects and an eight-second upstream deadline; queue wait
  and the per-vendor not-before interval are outside it. Reads are
  cached for 60 seconds, manual refreshes at least five seconds apart, coalesced
  per credential/config identity, and limited to four concurrent provider reads.
- Billing queries are additionally serialized per vendor account: the scope is
  `ReadRequest.Vendor` from the saved base URL, not the provider entry, so
  separate provider entries for one vendor share a single query at a time, while
  independent vendors still run up to the global four concurrently. Automatic
  polling, live routing reads and manual refresh use this scope. A following
  query starts after a uniform randomized 300–1000 ms not-before measured from
  the previous query's actual completion, including a failure or timeout. That
  interval and queue wait are outside the eight-second upstream deadline, the
  waiting read holds no global provider slot, and starting it never delays the
  previous result. An unsent background read belongs to no caller, so it may wait
  across more than one eight-second slot window before a global slot frees; the
  send that finally starts takes a fresh eight-second deadline of its own rather
  than an inherited one. A vendor 429 changes no queue state and adds no special
  pause. One logical query keeps its vendor's own parallel sub-requests and
  single deadline, such as CommandCode's two billing calls. The queue is
  process-local to one Core; a second Core does not share it.
- A caller still waiting when the five-second wait cap is reached receives the
  normal unavailable observation with `error_code: queued` and no plan, windows
  or balances; the coalesced read continues in the background and its result is
  cached. `status` stays `unavailable`, so no new status or schema field is
  added. That cap is one budget shared with admission and the closing credential
  check, so a caller whose remaining budget cannot finish that check receives
  `error_code: timeout` with no data instead of a `queued` claim it could not
  verify. A read that has not sent yet can instead return an existing credential
  error if resolving its credential now fails, and obsolete unsent work is
  dropped without an upstream request or not-before delay. Clients retry with
  `GET` after about three seconds rather than sending another refresh POST; the
  GUI keeps the previous same-identity data on screen meanwhile.
- `QuotaReport` contains explicit unknowns, separate windows and native credits,
  last-success/last-check timestamps and fixed error codes. Transient failures
  can return `stale`; auth/entitlement failures clear old data. An unavailable
  CommandCode subscription lookup can return `partial` with valid fresh balances.
  Zro reads its fixed account-status endpoint; its daily free percent is always
  projected and paid plan/pack amounts only when the vendor currency is USD.
  Mistral first reads its fixed `console.mistral.ai` whoami kind, then both
  budgets, and reads the optional subscription only after a positive selected
  budget. The key's own `chat`/`api` budget is the only hard-stop candidate, a
  `monthly-vibe`/`monthly-studio` window in `currency`, with the vendor's spend
  and reset, an optional uppercase three-letter `currency` and optional
  `payg_enabled`; no balance, USD conversion or hard stop beyond the explicit
  PAYG-false case is invented. When the other budget exists with a positive
  initial budget, the reader retains it as a second `informational: true`
  window: amount, percentage, currency and reset are read the same way, its PAYG
  falls back to the subscription's field for that budget kind, and it never sets
  `limited` or drives exhaustion, account freeze or quota sampling. The HTTP
  response keeps the key's own window in `windows` and exposes that secondary
  once in the optional top-level `informational_window`, omitted when absent, so
  an older GUI that caps Mistral at one window still decodes the report. A
  missing, null, zero or malformed other budget, or a computed amount that is
  not finite, drops only that display window and does not change the report
  status. An identified unsupported kind or no positive selected budget
  is `no_subscription`, a missing/malformed kind or selected budget is
  `invalid_response`. Its fixed requests bypass environment proxies and use no
  configured host.
  No hardcoded subscription amounts, USD conversions or cross-key totals.
- The new report types are checked against the OpenAPI by the existing DTO
  contract test. No snapshot, configuration, database or frozen TUI schema is
  changed. See [usage and supported endpoints](../docs/subscription-quotas.md).

## Local process status (v3 additive)

- Authenticated `GET /api/v3/status/processes` is a small read-only observation
  for the GUI status area. It accepts no body or query, returns at most 4 KiB and
  covers only the Core process and the currently installed privacy helper.
  `rss_bytes` is the current resident set size sampled on demand from that exact
  PID; `null` means unavailable or unsupported, never zero. Core memory is read
  from its own process; the helper is reported only while its owned process is
  still live. The route never scans for processes, resolves credentials, writes
  state or contacts a provider. It is not part of snapshots/events or the frozen
  v2 TUI contract.
- macOS samples the fixed system `ps` current-RSS field; Linux reads procfs
  `statm`. Other platforms return an explicit unavailable reading. A failed
  sample does not affect serving, routing or the privacy helper.
- `control.openapi.yaml` describes the C2 **v3** Core: snapshots, events, provider/model selection and whole-document configuration GET/PUT. Snapshots include durable public models, cache expiry decisions and additive 900-second route statistics.
- Dedicated privacy control routes expose bounded policy/repair, isolated preview, Core-owned model installation and retained masking journal views. They require the same control Bearer/Host/Origin boundary and are never added to global snapshots/events. Privacy-prefixed schemas do not replace existing Settings/Counts or frozen v2 artifacts. Model removal is synchronous; after a terminal response issue a new privacy GET (a timeout followed by GET is only an observation, not proof of completion).
- Privacy settings freeze once before routing. Every permitted dispatch masks the
  final overridden body for its actual target, including each route-plan attempt;
  a local-provider exception is evaluated separately for that target. Each route
  dispatches at most `attempts` real upstream sends to distinct providers: a
  numeric 1–4 budget, or `-1` to use every distinct frozen candidate. Only a
  complete uncommitted HTTP rejection whose finite classification is
  fallback-eligible passes the existing semantic/safety gates and moves to the next
  candidate. Ordinary and structured 400/422 rejections
  move; unknown-field and payload-size/oversize rejections do not.
  Cancellation, transport/read failure, a committed response and an HTTP 200
  envelope/stream failure never dispatch again. Cooling or recovery-busy
  candidates are skipped without counting; when every candidate is skipped,
  N ≥ 2 returns 503 `failover_all_cooling` with Retry-After, while N = 1 sends
  once to the start point without the health gate. Privacy failure, cancellation,
  transport failure and committed output never create another retry. Pins and
  schedule changes affect only later turns; an admitted request keeps its frozen
  route candidates.
- A masking journal record remains one logical request summary. Its provider,
  hit counts, sensitive payload and restoration counts describe the final prepared
  attempt, not an aggregate across targets. `dispatch_attempted` stays true after
  any earlier send, even when preparation blocks the next target; `upstream_status`
  is the last actual upstream status observed. A final body is available only if
  that preparation itself was dispatched. `reused_texts` and
  `reused_model_artifact` are additive reuse facts, only emitted when opted in
  and only for that final attempt (both omitted when zero); they never carry
  text, values or positions. Request-history
  attempt metadata is the
  authority for all attempted targets and their outcomes. Earlier mapping/detail
  copies are released before the next preparation; the final mapping remains
  alive through restoration and closes after the request settles.
- Failover duration and logical TTFT retain retry/network elapsed time while
  excluding measured privacy preparation from every target. Actual start,
  dispatch, first-byte and finish timestamps keep their observed wall instants;
  attempt TTFT remains measured from its own network start. A request blocked
  before any dispatch keeps unsampled network metrics.
- C4 adds optional `ProviderConfig.credential_state`: `not_checked`, `locally_available`, or `unavailable`. Current producers emit it on every row; Go/GUI decoders default an older v3 missing field to `not_checked` and reject invalid present values. This is the existing last local read observation for the provider ID, never live availability or upstream authentication; it may predate credential edits (or provider ID reuse) until the next selected credential resolution. Snapshot projection performs no credential reads, exposes no key/reference/env/path/check timestamp, and does not change routing or cache authority.
- Additive `ProviderConfig.quota_frozen_until` is an RFC3339 horizon present only while one confirmed account-wide runtime quota freeze is still held for that exact provider/origin/credential identity (a hard entry for its whole lifetime, or an observed-429 entry after a report confirmed it). Core verifies the current credential locally for matching freeze candidates. A different or unverifiable credential omits the field, as does a successful recovery probe; neither the key nor its digest is published. It covers explicit quota errors on providers with no quota reader. The GUI uses it only for the **额度已耗尽** badge and the group exhausted count: it never rewrites a report window, percentage, balance or plan, and it adds no request because it rides the existing snapshot refresh.
- `control.v2.openapi.yaml` is the frozen v2 source for the unchanged TUI artifact. Its generated header retains the original source name to preserve the artifact byte for byte. The TUI remains incompatible with v3 Core by design (C-D6).

`go test ./internal/control` checks v3 against the Go DTO wire fields (including custom nullable selection IDs) and independently regenerates v2 **in memory** to compare with `apps/tui/src/api/schema.d.ts`. It never writes either application's schema; `-update-schema` is rejected while the TUI is frozen. GUI schema ownership is separate.

Config GET may include read-only `providers[].models[].thinking_levels` when
that target's levels differ from the public model's projected levels. The
route editor uses the union over its configured targets; PUT validates saved
levels against the candidate document rather than trusting this projection.

## Privacy model selection (control v3, privacy capability v2)

- Privacy GET and successful PUT return `privacy_version: 2`, a required
  `settings.model_id`, and `models` with exactly two entries: `astrlink-guard`
  and `privacy-filter-q8`. Each entry's `model_id` matches its key; the top-level
  `model` repeats the selected entry.
- The raw PUT request stays at 262144 bytes, including whitespace. The complete
  successful GET/PUT `PrivacyDocument` response may reach 264192 encoded bytes:
  the extra 2048 bytes only cover the response projection, so an on-disk policy
  written by the raw-request limit remains readable and re-saveable. Error
  responses keep the existing small budget. `checkDocumentBudget` projects the
  reserved worst-case model progress, so a candidate is rejected with 413 before
  it could produce a response over 264192 bytes.
- Each model status carries the detector's own failure state as fixed values
  only: `error_code` (the last fixed code, never text), `failure_count`
  (consecutive failures) and `backoff_until_ms` (Unix milliseconds when the next
  attempt is allowed; zero when not in backoff). `failure_count` and
  `backoff_until_ms` are additive and opt-in: the native GUI transport sends
  exactly one fixed `X-ModelRouter-Privacy-Details: 1` request header, and only
  then are the two fields emitted. Without that exact header the response keeps
  the legacy privacy v2 status shape, so an older strict decoder keeps working;
  a new GUI talking to an older Core simply gets no fields and treats them as
  zero. A detector failure fails closed exactly as before. A request-local
  refusal records its fixed code without changing the prior crash count or retry
  deadline. It can be reported even when the detector has not loaded.
- New policies select AstrLink Guard without enabling or downloading it. On
  disk, privacy settings remain version 1: an absent selector means Privacy
  Filter Q8; Q8 saves omit the selector and Guard saves it explicitly. Reading
  a legacy policy does not rewrite it. In PUT and preview, omission instead
  retains the base revision's selection. Empty, null and unknown IDs are invalid.
- The existing download/cancel/remove routes accept `{model_id?, base_revision?}`.
  An omitted target (including a legacy empty body or `{}`) means Q8. A supplied
  stale revision returns 409 without side effects. Cancel/remove return the
  target's status. Removing the selected enabled model durably disables model
  detection before deleting its artifacts; removing an inactive model does not
  save the policy. An enabled switch must verify its target before committing.
- Request masking uses the selected local backend for every new text and never
  runs another backend as a fallback. When the selected detector is enabled but
  unavailable, there is no fallback to a rule-only send. Preview always runs
  the selected backend and does not consume another detector's stored results.
- After a privacy-model switch, content that only another installed detector
  already read keeps that detector's complete result. Per text, the current
  detector's own cache wins; otherwise the other installed detector's valid
  stored result is used (same derived cache key, model/helper/version identity,
  cache generation and install epoch); only text neither cache holds is read by
  the currently selected detector, and it must finish before dispatch. The other
  detector is consulted only through its cache: it is never loaded, queued,
  started or backfilled. A reset cache, a removed or removing model and a
  mismatched model version are misses, so that text is rescanned by the current
  detector. A record that exists under the other detector's own current
  key/model scope but is corrupt fails the request closed, while a stale,
  foreign or absent scope remains a miss. A reused span, label or chunk flag
  that fails the normal result validation also fails closed and never
  dispatches. For text only the earlier detector read, reusing its result keeps
  already-sent bytes stable across a switch (and preserves an upstream prompt
  cache) as long as the detection result, matching rules and session-known
  values are unchanged. If both caches hold the same text with different
  results, the current detector's result takes precedence, so that text's bytes
  follow the current result rather than the previous send. Either way privacy is
  not relaxed: every text still comes from a complete local detector, either
  the current one or the one the user selected before. The masking record and
  `sluice request <ID>` report only `reused_texts` and the fixed
  `reused_model_artifact` identity; they never include reused text, values or
  positions. Those two record fields are additive and opt-in through the same
  fixed `X-ModelRouter-Privacy-Details: 1` request header: without it the
  legacy record shape is returned, so an older strict GUI keeps decoding. A new
  GUI or CLI talking to an older Core simply never receives them.

## Opaque media permission (v3 additive)

- `PrivacySettings.allow_opaque_media` is the only permission for media and file
  inputs whose bytes are not content-recognized. It defaults to `false`.
- Every privacy GET and every newly saved document includes the boolean. A legacy
  private settings document or an older PUT that omits it reads as `false`, never
  inherits a previously saved `true`, and is not migrated or rewritten merely by
  loading it. Explicit `null`, non-boolean, case-variant, duplicate or unknown
  fields remain invalid, and the whole-settings CAS is unchanged.
- The permission is frozen with an admitted request's policy; a later save
  applies only to later requests, and a CAS conflict publishes nothing.
  `enabled=false`, `unmasked_providers`, and a same-named key in inference
  request data are not media permission: only a saved
  `settings.allow_opaque_media` grants it.
- The flag is an explicit trial opt-in for recognized media/file slots. It does
  not authorize bypassing the text policy, and it does not promise that a target
  accepts the input or that the model can interpret it.

## Local model engine preference (v3 additive)

- `PrivacySettings.model_engine` selects `ort` (the default) or `go` (the
  explicit opt-out). `ort` takes effect only where the host supports it; every
  other host runs `go`. `PrivacySettings.model_engine_threads` is the
  requested worker count: an explicit `0` reads as the default `2`, the accepted
  static range is `0..4`, and every document returned to the wire opt-in reports
  the normalized `1..4` value. A save freezes both with the admitted request
  policy; later saves affect only later requests.
- These two settings and the read-only capability are negotiated by the separate
  fixed request header `X-ModelRouter-Privacy-Wire: 1`. A GET or PUT response to
  exactly that header includes both settings and acknowledges the shape with
  `privacy_wire_version: 1`; it includes
  `model_engine_ort_supported: true` only when the host and its verified helper
  can run the optional engine. Without the header, and from an older Core, all
  four keys are absent, so an older strict privacy v2 decoder keeps receiving
  the legacy document shape. The baseline `X-ModelRouter-Privacy-Details: 1`
  header is unchanged and still controls only detector failure/reuse details.
- An older PUT or preview draft that omits either engine field retains the
  current saved preference; the save keeps its whole-settings CAS and a preview
  still checks `base_revision`. A legacy private settings document that omits
  them reads as `ort` and `2` and is not rewritten merely by loading it; a newly
  written document includes both fields unless the pair is the default, which
  stays implicit so an older build can still read the file after rollback. An
  older build reads the implicit pair as its own default (`go` before ORT
  became the default). An explicit `go` is written, so rolling back past the
  build that introduced the engine fields requires removing it first.
  Explicit `null`, wrong-type, out-of-range, case-variant, duplicate or unknown
  values remain invalid, and the whole-settings CAS is unchanged.
- The saved preference is not an enable signal. The optional engine is effective
  only on macOS arm64 and only when `model_engine_ort_supported` is true. Other
  hosts retain the saved `ort` value but run Go, and the detector clamps the
  effective worker count to its own core budget.
- Masking records returned to the same wire opt-in can carry
  `actual_model_artifact` and an `engine: "ort"` marker on a reused identity;
  the legacy shape omits them. Switching back to `go` retains
  `model_engine_threads` for a later ORT selection; the preference is not
  applied to the Go detector.

## AstrLink Guard core budget (v3 additive)

- `PrivacySettings.model_cores` selects the AstrLink Guard CPU budget:
  `all` (the default) uses the guard's machine-derived all-core limit, and
  `efficiency` uses only the host's efficiency cores where it has them.
  Unsupported hardware runs `efficiency` as all cores and reports the actual
  count. The mode changes speed only: it never changes detection results,
  windows, thresholds, labels, sharding, caches, queued work or the detector
  epoch, and a save applies only to windows admitted afterwards.
- The setting is optional and `all` is never written: only `efficiency` appears
  in a saved private settings document or a privacy response. An omitted field
  therefore means `all` and keeps a user who never selects it byte-identical
  to an older build's document. In a PUT or preview, omission inherits the
  current saved mode; an explicit `all` clears it. Explicit `null`, non-string,
  empty, case-variant, unknown, duplicate or unknown-field values remain
  invalid under the existing strict whole-settings CAS. Preview still applies
  only to the draft and never publishes the mode.
- The field and the paired `cores`/`efficiency_cores` model-status integers are
  negotiated independently of the engine wire shape by the exact single request
  header `X-ModelRouter-Privacy-Cores: 1`. Without that header, `model_cores`
  and both status keys are stripped from every response, including the nested
  `models` entries, the top-level `model`, and bare cancel/remove model-status
  responses, so an older strict privacy v2 decoder keeps reading the legacy
  document. A duplicate or differently valued header does not opt in. The
  baseline `X-ModelRouter-Privacy-Details: 1` and engine
  `X-ModelRouter-Privacy-Wire: 1` headers keep their existing, separate scopes.
- Negotiated statuses always carry both integers. For `astrlink-guard`, `cores`
  is AstrLink Guard's shared CPU limit and `efficiency_cores` is this machine's
  efficiency-core count (0 when it has none). The limit is not a per-core
  affinity claim, and selecting the optional ORT engine does not change this
  negotiation. `privacy-filter-q8` reports paired `0`/`0`; the GUI does not
  display the guard facts for it. ORT remains a separate selected engine
  preference and is unaffected by this setting.
- Rollback: an older Core's strict settings decoder rejects a private settings
  document that contains `model_cores`. Before downgrading a Core that has
  `efficiency` saved, select `all` in the privacy page (or save it through the
  control API) so the document omits the field again.

## Routing policy (v3 additive)

- Configuration GET returns the saved public shape: the document's
  `router_version` (6, or 7 after an explicit instance save), existing
  `models`, `providers` (each with the required `protocol`) and `links`, new
  top-level `schedules` and `groups`, `links[].route` (0–16 cards),
  `links[].attempts` (numeric 1–4 or `-1` for every distinct frozen
  candidate, default 2 on create), and a read-only `conversion`
  report when `router-v5-conversion.json` exists. A card is exactly
  `{"provider": id, "model": id}` or `{"group": id}`; the legacy
  `{"provider": id}` form is accepted only by a legacy route/group. Group and
  link `spec_mode` is `min` or `max`, absent for legacy; allocation
  `groups[].mode` remains `sequential|balanced`, and an allocation group may
  carry `spec_mode` only with direct provider/model members. A missing version envelope or
  provider protocol, and legacy `target_groups`, `selections`,
  `links[].failover`, `links[].target_group` and `links[].providers`, are
  refused with 409 `config_upgrade_required` before any mutation. Omitted
  `schedules`/`groups`/`attempts` keep the saved value; omitted `route` is
  allowed only for an existing route; omitted `spec_mode` preserves the saved
  mode. v1–v4 are converted through v5 to v6 at Core startup after the database
  migration, and an existing v5 document gains explicit Chat protocols. Each
  version upgrade writes a content-digest backup of the original document and
  then atomically replaces it; the version upgrade leaves v6 and v7 untouched,
  and conversion never creates a pin or writes version 7. The separate startup
  provider-key rewrite creates no new backup and does not change the version.
  Validation paths keep the existing `links[2].route[1]` form.
- `POST /api/v3/routing/preview` replaces the deleted
  `POST /api/v3/target-groups/preview`. It is pure and read-only: one
  RFC3339 instant with a real offset, a draft `schedules`/`groups`/`links`
  overlay (providers always come from saved configuration), and one subject
  (`{"route": id}` with optional draft `pin`, `{"group": id}` or
  `{"schedule": id}`). The route result carries `spec_mode`, `order`, `cut`,
  `incompatible`, `reasons`, `next_change`, `next_order`, `pin_expires_at`
  and `cooling_now`; group and schedule results carry their order/trace,
  `spec_mode` and next change. `order` is the static declaration order (first
  matching rule branch/else) and is not a per-request capacity-filtered order.
  A `model` on an order item identifies the real instance. An instance-mode
  route rejects a draft `pin` with 422 `subject.pin`; reorder the members
  instead. Allocation preview is owned by the execution tree and does not
  fabricate a guaranteed `order`/`next_order`. Structural errors return 422.
  The request is at most 256 KiB and the response at most 64 KiB. It never
  resolves credentials, writes state, mutates health or contacts an upstream.
- `POST /api/v3/endpoints/{id}/selection` pins the named provider; `DELETE`
  with an empty body restores list order. Both are idempotent for an unchanged
  state, keep `changed`/`generation` as actual-provider-change facts, and
  return `pin` (`provider`, `pinned_at`, `expires_at` or `null`). A pin lives
  in `route_pins`, not router.json, and does not create a configuration
  revision. The POST body stays `provider` plus optional `config_revision`;
  a stale revision returns 409 `config_revision_conflict` without writing a
  pin, and the DELETE receipt is 200 with `pin: null` and `changed: false`
  when no pin exists. A configuration publication cancels a pin only when
  its provider is deleted or no longer supports the route's current model;
  if the provider supports the new model, the pin survives and every
  surviving pin's expiry is recomputed from the new configuration. An
  unreadable credential keeps the pin but selects the next usable provider.
  A pin expires at the next actual plan-order change;
  `none_until`/`unavailable` means no expiry. Both methods
  keep the existing Host/Origin/control-Bearer checks and 64 KiB response
  bound. POST requires the existing application/json selection body (≤ 4 KiB);
  DELETE accepts only an empty body and returns 413 over 4 KiB.
- Snapshots add `selections[].routing`: `plan` items with their source path,
  `attempts`, `pin`, `primary` (`by: "pin" | "plan"`), `unavailable` reasons,
  `next_change` and `schedule_errors`; the old `target_group` summary is
  removed. The complete 512 KiB snapshot bound is unchanged.
- Exact authenticated `GET /api/v3/usage/provider-recency` accepts no body or
  query and returns at most 4096 items and 256 KiB. `oldest_record_at` is the
  earliest retained request record or `null`; `items` are
  `{model, provider, last_used_at}` and `truncated` marks a byte-bound trim.
  Recency counts the maximum completed attempt start per model/provider,
  unioned with attempt-free completed legacy rows, filtered to the current
  configuration. Missing combinations are absent, never zero, and an
  unavailable read is explicit failure for the GUI. It never resolves
  credentials, writes state or contacts an upstream.

历史与目录扩展保持control API v3：历史query POST只读且请求<=8KiB/响应<=256KiB，详情<=64KiB；分页游标绑定Core epoch和进程身份。目录list GET只读内存中的provider缓存与已加载models.dev参考索引（query<=2KiB、响应<=256KiB），两个refresh POST均为空body/receipt<=8KiB；provider刷新8s/2MiB/2000项，公共源固定models.dev/api.json、10s/16MiB/10000模型。未保存provider的`POST /api/v3/models/preview`是第三个独立读取面：严格JSON<=16KiB、8s、累计原始响应<=16MiB、最多1000项且编码响应<=4MiB，不写目录缓存/配置/磁盘；相同规范地址和解析后凭据摘要的并发请求合并，完成后5秒内重复返回`catalog_throttled`且不保留/重放结果；预设与自定义协议不拆共享读取，各自补全。已保存认证只发送给已保存provider origin，公开资料不携带provider认证。完整DTO见control.openapi.yaml；两类资料均不扩大512KiB snapshot。

`GET /api/v3/clients/activity`只读当前Core的内存观察，空body/query，最多16KiB。客户端标记在data-token/host/origin校验后接受，唯一值opencode或缺失；它不是认证，不参与session HMAC或路由，且不转发给provider。无标记请求归unattributed，Core重启清空；snapshot不新增活动数组。

- `GET /api/v3/providers/{id}/health` keeps its 32 KiB passive observation
  contract.
- `GET /api/v3/config` no longer reports target-group or failover policy, and
  manual choice never travels through a configuration PUT. A client that
  writes the legacy shape gets 409; it can read the v6 document but must not
  treat its old fields as supported.
- `RoutingRequest` adds optional `active_provider`, `effective_provider`,
  `effective_upstream`, `attempt_count` and `failover_state`; snapshots carry
  no attempt arrays and keep the existing 512 KiB bound. History detail keeps
  its 32 MiB bound and adds at most 1041 recorded attempts, max 16 skips and
  nullable `attempt_usage`. Unknown accumulated consumption stays null. Provider
  dispatch and usage aggregates use attempts UNION legacy rows without
  attempts; parent counts stay logical.
- Nullable attempt counters and timings outside JavaScript's safe integer range
  project to null in history details; the safe boundary and a literal zero
  remain exact. Stored int64 facts stay unchanged. Attempt totals remain
  unknown when any raw count is missing or cannot be represented safely.
- Failed terminal barriers block session admission; writer retries metadata
  only. Recovery marks unfinished attempts interrupted, never dispatches them
  again.
- Migration 009 adds `route_pins`, widens `request_records.attempt_count` to
  0–4 and its skip JSON to 16 items/4096 bytes, and rebuilds the
  `request_attempts` leaf table to permit attempt numbers 1–4 while retaining
  the 006/008 columns. It runs in one transaction, preserves row counts and
  `request_records` foreign keys, and never edits migrations 001–008.
  Migration 015 widens recorded attempt numbers to 1041 and adds the bounded
  per-request overflow surface for evidence above the legacy fourth send; the
  allocation/history wire bound for waits is 2082.
  Rollback to an older binary requires the Core stopped and a consistent
  whole backup of both the database and router.json (v6/v7); an older binary
  refuses the newer database (`store_schema_too_new`) and v6/v7 router
  document.
  The frozen TUI v2 artifacts and `control.v2.openapi.yaml` stay byte-for-byte
  unchanged and remain intentionally incompatible with v3 Core.

## Provider acquisition details (v3 additive)

- `CatalogItem.details` is optional and only present when the selected account's
  provider model-list row supplied at least one whitelisted detail field. It is
  the provider declaration for that exact upstream ID: never copied from another
  row, a canonical variant, `:free` sibling, or models.dev. Identity `name`
  enrichment keeps its existing behavior above `details`.
- Exact shape: `source` (`"provider"`), nullable
  `context_window`/`max_input_tokens`/`max_output_tokens`,
  `input_modalities`/`output_modalities` (nullable arrays) and nullable
  `tools`/`vision`/`reasoning`, plus `comparison`. `null` means the provider did
  not supply a usable value; explicit `false`, `0` and `[]` are kept distinct
  from absent. `source_metadata.details` carries the existing provider source,
  fetch timestamp and fresh/stale status.
- Whitelisted payload names include OpenAI-compatible `context_length`,
  `max_completion_tokens`, `architecture.input_modalities`/`output_modalities`,
  top-level `input_modalities`/`output_modalities`,
  `context_window`/`max_context_window`, `max_input_tokens`,
  `max_output_tokens`, nested `limit`/`top_provider` limits, and explicit
  boolean/`capabilities` tools, vision and reasoning fields. A malformed optional
  value stays unknown instead of invalidating discovery; `supported_parameters`
  is not interpreted and no capability is derived from another field. Input and
  output modalities, and total context versus maximum input and output, remain
  separate fields.
- `comparison.status` is `different`, `same` or `unknown`; `official_provider`
  and `official_id` are the exact models.dev provider/model keys, or null when no
  counterpart exists. `differing_fields` is always a deterministic array and
  `reference_source` is `"models.dev"`. A counterpart exists only when the
  configured frozen template ID equals the models.dev provider key and the
  upstream model ID equals its model key exactly. The comparison is recomputed
  from the current cached public catalog at read time; the provider profile keeps
  its own fetch timestamp. No new configuration, migration, probe, fuzzy alias or
  canonical capability copying is introduced.

## Provider catalog reference fallback (v3 additive)

- The existing `GET /api/v3/providers/{id}/models/catalog` accepts one optional
  `catalog_provider` query value: an exact loaded models.dev provider ID matching
  `^[a-z0-9][a-z0-9._-]{0,63}$`. It is never a URL. A value outside that shape or
  an unknown loaded ID is `400 invalid_request`; the query remains at most 2048
  bytes and the page at most 262144 bytes. No new route, database/config schema
  or refresh target is introduced. GET stays local-only and resolves no
  credential.
- Source precedence is one list only, never a union: a nonempty correctly
  account/config-scoped saved-provider list wins; otherwise the explicit
  `catalog_provider`; otherwise one unambiguous exact match from the optional
  models.dev provider `api` to the saved provider base URL; otherwise the exact
  official canonical OpenDesign base `https://amr-link.open-design.ai/v1`.
  Display names and template IDs alone never select a reference. The old
  provider-list lifetime is unchanged; an empty, expired or never-fetched
  provider list may be filled from the reference.
- Optional page fields are `list_source` (`provider`, `models.dev`,
  `opendesign-plugin` or null), `reference_provider`, `reference_updated_at`,
  `reference_version`, and `reference_providers` (`[{id,name}]`, compact
  identities only, at most 512 and empty when no public reference is loaded).
  Only IDs matching the query pattern are offered; other loaded rows remain
  indexed for internal comparison but are never silently offered as choices.
  They are exposed even while the live provider list wins so a transient
  selector can choose a provider whose rows have no usable `api`. `updated_at`
  remains only the last successful selected-account provider fetch.
- models.dev reference rows are exact provider/model identities only. Their
  `source_metadata.upstream_id` and `name` use the existing `catalog` source,
  `details` is omitted, and no limits, prices, capabilities, reasoning or
  provider suggestions are inherited; `importable` is syntactic configuration
  eligibility only and availability is unverified. `reference_updated_at` is
  the loaded metadata fetch time and `reference_version` its revision/hash. A
  reference provider list is capped at the existing 2000-row list bound and
  reports `truncated: true` if the loaded provider has more rows.
- The OpenDesign adapter is pinned to
  `@magpie-community/opencode-opendesign-auth@0.1.13`, commit
  `397da020de21218dd01916cc22500d8b92a17007`: only its exact 12 seed model IDs
  and display names are embedded. `reference_provider` and
  `reference_updated_at` are null and `reference_version` is the pinned version.
  No plugin execution, network call, runtime-key use, default cap or price copy
  occurs; suggestions remain available after a rejected provider refresh.
- A catalog page cursor binds the config/account identity, explicit
  `catalog_provider`, effective list source, reference identity and reference
  revision. A mismatch returns `409 catalog_cursor_expired` instead of mixing
  sources or revisions. Provider details remain exact-ID-only and unchanged.

## Unsaved provider model preview (v3 additive)

- `POST /api/v3/models/preview` is the only discovery route that accepts a
  credential not yet stored in configuration. It requires the ordinary control
  Bearer, exact raw path, no query, and a strict UTF-8 JSON body of at most
  16384 bytes with exactly `protocol`, `preset`, optional `base_url` and
  `credential`. Unknown, duplicate, case-variant or null members are rejected;
  `preset` is the sole nullable member.
- `protocol` is one of the six canonical IDs. `system-one` returns 400
  `unsupported_protocol` before any credential read. A non-null `preset` takes
  the frozen template `base_url`, requires `openai-chat`, and forbids
  `base_url`; a null preset requires `base_url`, validated by
  `configured.CanonicalModelBaseURL`. No protocol-specific parser is added:
  the read reuses the saved-provider `fetchModelList` → `ParseProvider` path.
- `credential` is exactly one of `{type:api,key}`,
  `{type:opencode,ref}` or `{type:env,env}`. The inline key uses the saved
  account key grammar; OpenCode and env references use the same Core resolver
  and configured auth-file path as saved discovery. Resolution failure is 503
  `credential_unavailable`. There is no saved-key lookup by provider ID, no
  `keep`/`file`/`managed_local` member and no new trust authority.
- The preview is read-only: it writes no provider cache, metadata, configuration
  or other disk state, and an ordinary catalog read still reports
  `not_loaded`. It uses the same transport and same-origin redirect policy as
  saved discovery, with an 8-second deadline and a preview-only cumulative raw
  response budget of 16 MiB.
- Identical in-flight requests share one immutable fetch/parse by canonical
  `base_url` plus the resolved credential digest only; `preset` and `protocol`
  are not part of that key. A caller joins the active flight's existing
  8-second deadline and enriches its own copy, so equivalent preset and custom
  calls share one upstream read without sharing mutable items. After the flight
  completes, success or failure records only one completion timestamp: repeats
  starting within five seconds return the existing 429 `catalog_throttled`, and
  no completed result is retained or replayed. Preview flight accounting is
  separate from saved discovery.
- The 200 receipt is `{status:"loaded", items:[CatalogItem…], total, truncated}`.
  Items are enriched from the already loaded models.dev snapshot exactly like a
  saved catalog page (including `list_price`), triggering no public refresh.
  Provider-derived `source_metadata` values carry the preview fetch timestamp
  and `fresh` status exactly like a saved decoded row. At most 1000 items are
  returned; `total` is the full parsed count and any item-count or 4 MiB
  encoded-success trim sets `truncated:true`.
- Upstream failures use the existing sanitized catalog status/detail: 502
  `catalog_invalid_response`, 503 `catalog_unavailable`, 429
  `catalog_throttled`. Failure detail is only a fixed class or numeric HTTP
  status, never provider pagination text, a URL, a request body or the
  credential. A resolved credential reflected anywhere in provider-derived
  returned strings rejects the preview; built-in field/source/status names are
  not compared. The 8-second deadline covers fetch, parsing, enrichment and
  response encoding, and a late success is never returned.

## Model describe and cross-provider catalog lookup (v3 additive)

- `POST /api/v3/models/describe` resolves model limits without a credential and
  without contacting any upstream provider. Exact raw path, no query, ordinary
  control Bearer, strict UTF-8 JSON body of at most 8 MiB with only optional
  `base_url` (<=2048 bytes) and required `ids` (1-200 entries, each 1-4096
  printable ASCII bytes). Unknown, duplicate, case-variant or null members are
  rejected; `ids` is never null or empty.
- Each id is resolved against the loaded models.dev snapshot. An exact
  canonical `base_url` + id row wins and reports `match:"exact"`. An ambiguous
  exact row (two providers claiming the same endpoint and id) returns null
  limits and null match; it never falls through. A clean miss uses a normalized
  id lookup across every models.dev provider: lowercase, strip the last `/`
  prefix, drop a trailing `-YYYYMMDD`/`-YYYY-MM-DD` snapshot, and drop leading
  or trailing bracket tags that stand alone as a space-separated token
  (ASCII or full-width). Tag and date removal repeat, so `m-20250929 (WB)`
  collapses to `m`; unknown internal text and whitespace are preserved.
  `gpt-5` and `gpt-5-mini`, and `qwen3-coder` and `qwen3-coder-plus`, stay
  distinct.
- Each provider contributes at most one vote per field: its row whose raw id
  already equals the normalized id when that value is usable, otherwise the
  provider's alias mode with a smaller-value tie. Provider votes are then
  combined by mode with the same tie. Context-only hits synthesize output as
  `min(32000, context)` and set `output_defaulted:true`; output above context
  is capped to context. A hit reports `match:"same_model"`; a miss returns
  `{id, context_limit:null, output_limit:null, match:null}`.
- The 200 receipt is `{items:[{id, context_limit, output_limit, match,
  output_defaulted?}]}` in request order, bounded at 2 MiB, which fits 200
  echoed ids of 4096 bytes plus the envelope. 400 is a strict request or
  id-bound failure, 404 means the exact describe route is unsupported, 413 is
  a body over 8 MiB, and 503 is an oversized response or unavailable catalog.
  A never-downloaded models.dev snapshot is awaited for at most 10 seconds; a
  stale-but-valid local cache answers immediately.
- The saved provider model list and `POST /api/v3/models/preview` apply the
  same exact-then-normalized resolution to `context_limit`/`output_limit`. On
  `CatalogItem` the top-level `catalog_match` is always present: `"exact"` for
  an exact base+id row, `"same_model"` for the normalized cross-provider lookup,
  and `null` when nothing matched (including an ambiguous exact row).
  `output_defaulted` is omitted unless a `same_model` hit synthesized output
  from context, in which case it is `true`; it is never `false`. Older strict
  GUI decoders ignore these top-level fields; `details` stays closed and never
  carries either field. `source_metadata` keeps `source` = `"catalog"` for the
  borrowed limits.
- Core downloads `https://models.dev/api.json` in the background once the
  lifecycle admits mutations (immediately when already active, from the
  activation callback for `--await-activation`) when no local snapshot exists
  or it is older than 24 hours. A genuine failure keeps the previous cache and
  starts a one-hour cooldown; the failed-at stamp is written atomically in the
  private catalog directory, so the cooldown survives a restart, while a write
  failure leaves only the in-memory cooldown. Cancellation, a lifecycle lease
  refusal and an explicit-refresh throttle do not start it. These requests
  carry no user information or provider credential.

## Allocation groups (v3 additive, feature 5-6, instance allocation additive)

- Allocation keeps the same `groups[].mode` and execution-tree contract on a
  v6 or v7 document; the format identity is `router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1`,
  the control API remains `/api/v3`, and the current SQLite schema is 015.
  These are separate namespaces; allocation adds no control v4 or runtime
  compatibility mode. An allocation group without `spec_mode` stays on the
  legacy scheduler plane. With explicit `spec_mode` it is selected by the
  ordinary frozen instance plan: sequential and balanced reuse the existing
  capacity selector on exact `(provider, model)` keys after request capability,
  thinking and local-eligibility filtering, and ineligible candidates never
  acquire capacity or an attempt. The legacy allocation journal, bindings and
  429 retry remain scoped to legacy allocation groups; instance allocation uses
  the route's shared `attempts`, normal instance fallback and same-target short
  429 rules. `GET /api/v3/routing/extensions` reports the additive
  `instance_allocation_groups` flag so an older GUI does not author the variant.
- `GET /api/v3/failover/capabilities` now declares feature version 6. It is the
  exact version-5 response plus the required `unlimited_attempts: -1` sentinel:
  the required `allocation` object remains
  `{"modes":["sequential","balanced"],"scope":"actual_path","retry_429":"shared_attempts"}`,
  and `max_attempts` remains `4`. Versions 4, 5 and 6 all require the exact
  `limits` object (`units:["requests","tokens"]`,
  `windows:["second","minute"]`, `max_rates:4`, `max_concurrency:1024`,
  `max_global_concurrency:128`). Version 4 independently rejects either
  `allocation` or `unlimited_attempts`; version 5 must carry `allocation` and
  independently rejects `unlimited_attempts`; version 6 must carry both.
  Unknown versions/fields and any substitute limits, allocation or unlimited
  values are refused. An older
  GUI that knows only a previous feature version rejects version 6 as an
  unknown version instead of silently filtering it. The four-field feature-v3
  bytes remain only as a source-table historical golden; current Core never
  emits or accepts v3 as a runtime capability.
- A configuration `groups` entry is the closed `failover|rules|allocation`
  union. Only `allocation` carries both `kind:"allocation"`, an explicit
  `mode` (`sequential` or `balanced`) and `members`; `failover` carries only
  members, and `rules` carries rules plus a mandatory `else`. Unknown kind,
  mode or field, explicit null, duplicate keys and wrong types are rejected at
  the owning decoder. No default mode is added.
- The allocation wire types are closed and snake_case. A preview tree node has
  `key`, `kind`, `card`, `source`, `conditions` and `children`; `group_id`
  appears only on non-provider nodes and `mode` only on allocation nodes.
  Legal empty arrays are `[]`, never `null`. `trace` is null only when the
  condition is unavailable. Preview `state` is `complete|truncated|unavailable`;
  `unavailable` has a null tree and no fabricated reference winner. Load
  observations distinguish `known:false` from real numbers: unavailable or
  unsafe values stay null and are never replaced with zero, 100% or an even
  probability split. A present limits snapshot does not make allocation numeric
  load available.
- Snapshots add one optional `allocation_waiting` collection for requests that
  are already waiting on full local capacity but have no durable session,
  request, attempt or binding row yet. It is present (never null) when
  observation is available and the configuration can reach an allocation node;
  `items: []` is the known no-wait state, and the member is omitted when the
  observation is unavailable or on a pure legacy edit4 route. Items are capped
  at 50, ordered by `received_at` descending then `request_id` ascending, and
  deduplicated by request id against the durable session/request projection:
  once the request commits, its wait disappears and the real durable row takes
  over. Each item carries only `request_id`, `session_hash`, `endpoint`, `model`,
  `received_at` and one allocation observation; there is deliberately no
  provider, upstream model, activity, TTL or usage, because the request has no
  durable row. The observation is always `scope:"allocation"`,
  `state:"waiting_capacity"`, a null confirmed `path`, no attempt, real closed
  `waits` (an open interval is never reported as zero) and positive decimal
  `revision`/`generation` from the request's frozen facts and admission. The
  collection does not enter `counts`, sessions or recent requests, and the
  complete snapshot keeps its 512 KiB bound.
- Path steps use `member` (`provider|group`) and strictly positive decimal
  strings for `rule_epoch` and `binding_revision`. A read-only observation has
  `state` (`unassigned|bound|waiting_capacity|waiting_429|finalize_pending|invalidated`),
  request `scope` (`legacy|allocation`), one of the fixed reasons
  (`initial|http_failover|target_removed|model_incompatible|member_removed|rules_changed|record_reclaimed`),
  and strictly positive decimal `revision`/`generation`. Each attempt keeps its
  own `scope` and nullable `path`; the top-level scope is never copied over a
  legacy attempt. A same-provider retry remains a separate numbered attempt.
  Wait kinds stay `capacity|upstream_429`; `elapsed_ms` is a non-negative
  decimal string or an explicit null, and a real `"0"` is not unknown.
- These are wire contracts, not proof of a runtime projection: the focused Go
  and OpenAPI tests validate closed shapes and version gates with synthetic
  fixtures, while live preview/load/observation producers and the native/GUI
  consumers are added by their own tasks. Producers must keep the existing
  bounds: 256 KiB configuration/preview requests, 64 KiB preview responses,
  32 MiB history-detail responses, 512 KiB snapshots, at most 1041 recorded
  attempts and 2082 waits, and a 512-byte node key. The recorded-attempt bound
  is separate from the selected allocation path, which still binds at most one
  node per allocation group (four).
- An old strict Core that does not know `allocation` rejects the new group kind
  instead of treating it as failover; the current format identity (JSON version
  7, `router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1`) is not a promise that an old Core can read
  the new kind or the additive instance fields. A GUI that knows only feature 4
  or 5 rejects feature 6 safely. A feature-4-aware GUI keeps its existing routing,
  selection and limits operations but must disable allocation editing/saving;
  any unknown version, field, kind, enum or decoder failure refuses the whole
  document PUT rather than filtering the unknown content and saving the rest.
  Deleting allocation groups is not a database downgrade.

## Usage calendar (v3 additive)

- Exact `POST /api/v3/usage/calendar` uses the existing Host/Origin/control-Bearer
  boundary, strict JSON (8192-byte request) and 262144-byte complete-response limit.
  The query requires `timezone` (IANA, `Local` invalid), accepts optional
  `source` (`utc` default, or `legacy`), endpoint/provider/model selectors and
  optional parent status/error_code/session_hash. No bucket/sort/time choice is
  accepted.
- `source=utc` reads the same 53-week calendar (at most 371 local dates) from
  the 1000-day UTC fact store plus retained detail in one read-only transaction.
  `retention_days:1000` describes the source, not the returned date count.
  Every existing single and combined filter remains exact:
  provider/model must match the same unit, and no 50,000-group prune or permanent
  Other fold exists. A fact bucket split by a local day boundary (for example
  +05:45 midnight) is distributed by overlap duration and reports `approx=true`;
  DST days keep their real 23/25-hour shape.
- `source=legacy` reads only the old 400-day local-date archive. It never merges live
  detail, keeps the original `filtered_pruned` coverage and any missing legacy
  metric explicitly unknown. Its response has `timezone:null` because the old
  date's original zone cannot be recovered, and it exposes no drill interval.
- The response carries `source`, `timezone`, `stats_version=1`, `data_version`
  and `max_filter_groups:null`; each day also carries `approx`. Legacy rows keep
  the historical 50,000-group prune text in their coverage explanation only.
  `detail_from/to` are the actual retained-detail drill bounds; they are not
  evidence that pre-migration history was complete.
- Unsupported Core returns 404 for this capability alone. Read failures never
  return a truncated success.

## Usage cache jobs (v3 additive)

- Fixed `POST /api/v3/usage/cache` accepts strict JSON
  `{filters,timezone,action,generation?,range?}`. `filters` is the calendar
  filter shape without timezone; `action` is `read|prepare|rebuild|retry`.
  Optional `range` is half-open with RFC3339 boundaries and real offsets. It
  must end after now−1000×24h, may start only on the zone-local day containing
  that cutoff, and is no longer than 1000×24 hours. It asks the background queue
  to fill those local dates.
- Accepted operations return one 200 envelope:
  `{server_epoch,cache_key,generation,stats_version,cache_timezone,current_timezone,state,days,ranges,storage}`.
  `state` is `missing|running|ready|failed|timezone_mismatch`; each day is
  `pending|running|ready|failed` plus its `data_version`; `ranges` always has
  `today`,`7d`,`14d`,`custom`. `days` is the ordered union of the 371-day
  prewarm window (today through today − 370) and the current explicit selection
  in the cache timezone (at most 1373 distinct days). Only a complete local day
  older than the 72h detail boundary, inside the 1000-day fact window and wholly
  inside the requested range needs a durable row; today, the boundary days and
  partial selection days are read live, are `ready` with `data_version:null` and
  never block a range. Missing or invalid required days are not ready. `storage`
  reports `{budget_bytes:1073741824,used_bytes,state}`.
- The optional fixed header `X-ModelRouter-Usage-Details: 1` (sent only by the
  native GUI) opts into measured `progress:{completed_units,total_units}` and
  `storage:{recent_bytes,compressed_bytes,unknown_bytes}` fields; the request
  body and route are unchanged. Without that exact header the legacy envelope
  above is returned unchanged. With it, an absent detail field means that
  measurement is unavailable; the three storage byte fields are either all
  present and exactly sum to `used_bytes`, or all absent.
- Invalid request is 400, a stale task generation is 409
  `usage_generation_expired`, an unreadable cache is 503 and a missing capability
  is 404. `cache_key` is the digest of the timezone and `stats_version` only, so
  a different filter set shares the same job, generation and queued days; the
  filter is applied when the shared day is read. Repeating prepare for the same
  timezone reuses the job; rebuild starts a new generation; retry requires the
  failed generation. A timezone change is view-scoped and reported as
  `timezone_mismatch`, never silently switched in Core.
- Durable per-timezone daily caches reuse completed days across restarts. The
  worker fills today, then 7d, then 14d, then a requested custom range, then the
  remaining history; failure is retryable and a cancelled/replaced task cannot
  write the new key. A valid day version is read from row metadata and source
  revisions without decoding the payload, so a corrupt or oversized payload
  cannot hide a version from the scheduler even though the day is not readable.
  A retention pass that changes a ready day's revisions or removes its row
  reopens and requeues it immediately instead of leaving a stale ready marker
  until the next 409. Storage pressure evicts only rebuildable inactive cached
  days and pauses non-essential prewarm; complete 72h detail, 1000-day facts and
  all filter identities are never deleted for budget.

## Usage summary and request pages (v3 additive)

- Two exact raw POST paths, inside the existing Host/Origin/control-Bearer
  boundary: `/api/v3/usage/summary` and `/api/v3/usage/requests/query`. No query
  string, suffix or alternate spelling is accepted. Request bodies are strict
  UTF-8 JSON, exactly `application/json`, at most 8192 bytes, and reject
  duplicate/unknown/null/case-alias fields and trailing content; larger bodies
  are 413 `request_too_large`, and other media types are 415
  `unsupported_media_type`.
- Summary performs one 5 s SQLite read and returns cards, 1..337 hour buckets
  (1..1002 day buckets) and three rankings in one response. Page reads one live keyset page: limit defaults
  to 50, maximum 100; cursor is at most 2048 bytes and binds the normalized
  resolved query, Core epoch, first absolute upper bound and the last
  `(started_at, request_id)`. Invalid shape/time/selector is 400
  `invalid_request`; invalid cursor is 400 `invalid_cursor`; an old-epoch cursor
  is 409 `usage_cursor_expired`.
- A summary response is at most 2097152 bytes; page, calendar and cache
  responses stay at 262144 bytes. A summary that cannot fit after
  its legal projection returns 503 `usage_unavailable`; it is never truncated. A
  page may drop trailing rows and re-sign a continuation cursor from the last
  returned parent; one row still over budget returns 503, never a dropped-row
  success. Other read failures also return 503 `usage_unavailable`; the current
  handler returns 404 `usage_unsupported` when the capability is absent, and the
  GUI treats any 404 as unsupported. Native transport allows only these paths,
  uses a 5-second total deadline for page and calendar reads and 10 seconds for
  summary, has no redirects/retries, and releases only validated typed responses
  to the WebView; the control token stays in Rust.
- Both responses return `server_epoch`, `query_identity`, `resolved_from/to`,
  `timezone`, `read_started/finished`, `resolved_query` and `coverage`.
  `today`/`7d`/`14d` resolve once to a custom `resolved_query`; later pages and export
  must reuse it, so "now" does not move. Read times describe that read interval,
  not a database freeze. Coverage is
  `{detail_retention_hours:72,terminal_cap:null,history_retention_days:1000,live:true,completeness,evidence,detail_from_ms,detail_to_ms}`.
  Completeness stays `unknown` because this version has no coverage ledger;
  effective detail bounds are not proof of pre-migration completeness.
- Summary responses add `approx` and
  `cache:{timezone,stats_version,data_version}`; each series point adds `approx`.
  Weighted counters and sample counts are non-negative finite JSON numbers and
  may be fractional when an archived half-hour bucket is split; a per-request row
  keeps its exact integer fields. All existing metrics remain, not only tokens.
- A historical summary whose complete old local inside days lack a valid cache
  returns 409 `usage_cache_not_ready`. The handler never falls back to a
  synchronous full-range scan; today and the 72h detail interval remain live.
  Request pages and detail export only expose that effective 72h `started_at`
  interval; older days are not silently listed as an empty complete export.
- Time selection requires an IANA zone (`Local` invalid), supports today/7d/14d/custom
  only, is half-open `from <= started_at < to`, and rejects future ranges. A
  custom range must start at or after the zone-local day containing
  now−1000×24h and end after that cutoff. Hour spans stay capped at 14×24 hours
  and 337 clipped buckets; day spans are capped at 1000×24 hours, at most 1002
  clipped local buckets and 1001 UTC dates. A longer-than-hourly range must
  select `bucket=day`. Custom boundaries are RFC3339 with a real offset;
  repeated local hours require the chosen offset and a nonexistent local hour
  is rejected. Rankings return up to
  the top 20 known keys, plus the union `other` (1..20 exclusions) when more
  groups exist and, when present, `unknown`; other and unknown never mix, and
  Other's logical count is a distinct-parent union, not a sum of displayed
  groups.
- The shared query has exactly `time`, `endpoint`, `provider`, `model`, optional
  `status`/`error_code`/`session_hash`, `bucket` (hour/day) and `sort`
  (tokens/dispatch). Selectors are one of all, key, missing-identity unknown or
  other; Provider and model filters must match the same dispatch unit. Parent
  time/status/error/session filters select logical records; no arbitrary SQL,
  group field or URL is accepted.
- Metrics distinguish actual transport dispatch (`dispatch_started=true`) from a
  confirmed pre-dispatch stop (`false`) and missing evidence (`null`/unknown). It
  means `RoundTrip` was invoked, not vendor receipt, execution or billing.
  Logical result counts use parent records; Provider/model rankings count
  associated requests and matching attempt/dispatch units, so per-group request
  counts are not additive into global logical requests. `retry_succeeded`
  requires a completed parent with at least two confirmed calls; insufficient
  evidence is `retry_unknown`; attempt failed/cancelled/interrupted stay separate
  from logical results.
- Token values are field-specific and nullable. Input includes cached, cached is a
  subset, and known tokens count input plus output only; coverage and sample
  counts are returned independently so a missing cache does not erase known P/O.
  A real zero with candidates is `0`/available; no candidates is `empty`; partial
  fields are `partial`; all unknown is `unknown`; a value or sum outside the
  JS-safe integer range is `null` with `numeric_unavailable`, preserving any safe
  sample counts. The UI does not recompute coverage or ratios.
- `logical_elapsed` is the mean of safe `finished_at - started_at` values for
  non-inflight parents with a real finish; it excludes legacy `duration_ms`,
  attempt TTFT and `recovered_at`, and leaves inflight/recovered/negative cases
  unknown rather than clamping. Existing history `duration_ms` and TTFT semantics
  are unchanged. `attempt_ttft` and record-scope `throughput` use their own
  qualified samples, never TTFT as a throughput denominator or vice versa.
- History detail adds only required nullable `dispatch_started` on the parent and
  each attempt (missing old data stays null); `RoutingRequest`, old provider
  filtering, legacy duration and the 64 KiB detail bound are unchanged. DB006 adds
  nullable dispatch observation columns to `request_records`/`request_attempts`,
  rewrites no old row and writes no synthetic attempt. Old-binary rollback needs a
  complete stopped-state backup; there is no down migration. This does not widen
  the 512 KiB snapshot or add an SSE/controller, and a usage read failure does not
  make the old snapshot or admission `ready` unavailable.
