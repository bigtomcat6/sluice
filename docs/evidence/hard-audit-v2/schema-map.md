# HARD_AUDIT V2 tooling — schema map

Closed schemas implemented in `tools/hard-audit-v2/haiv2/schemas_v2.py`. Every
object has exact mandatory keys; unknown keys and the forbidden free-text keys
(`notes`, `details`, `description`, `raw_message`, `error_message`, `message`,
`comment(s)`, `text`, `reason`, …) are rejected at any depth.

All integers are exact `int` (never `bool`) with explicit ranges. All strings
are ASCII byte-bounded. `null` is accepted only where a field is wrapped as
nullable.

## Common forms

| Name | Rule |
| --- | --- |
| HASH64 | `^[0-9a-f]{64}$` |
| C40 | `^[0-9a-f]{40}$` |
| HEX32 | `^[0-9a-f]{32}$` |
| UUID36 | lowercase `8-4-4-4-12` hex |
| REQID | HEX32 or UUID36 |
| AUDIT_ID | `AUDIT-` + HEX32 (38 bytes) |
| UTC | `YYYY-MM-DDTHH:MM:SS(.1..9)?Z`, 20–30 bytes, real calendar, no leap second, no offset |
| UTC20 | the same without a fraction, exactly 20 bytes |
| AUTH | the exact live reference or `SYNTHETIC_AUTH_V2`, ≤96 |
| VERSION | `^[0-9]{1,3}(\.[0-9]{1,3}){1,3}([a-z]{1,4}[0-9]{1,3})?$`, ≤32 |
| PK | canonical padded Base64 decoding to 32 bytes |
| SIG | canonical padded Base64 decoding to 64 bytes |
| COST | int `0..1000000000` nanoUSD |
| SIGNER_ID | `audit-run-` + HEX32 (42 bytes) |

## Manifest (`HAI_MANIFEST_V2`)

`manifest_version`=2, `audit_id`, `created_at_utc`, `candidate`, `package_sha256`,
`authorization_ref`, `profile` ∈ {SYNTHETIC, INCIDENT, GO_BOUNDARY},
`schema_id`=`HAI_MANIFEST_V2`, `closure_scheme`=`EXTERNAL_CJ_BASE64_V2`,
`files` (1–32), `total_files` (matches), `total_bytes` (2–2097152, matches sum).

Entry: `logical_name`, `relative_path` (= name), `sha256`, `byte_size`
(2–262144), `media_type`=`application/json`, `schema_id`, `purpose`,
`sensitivity`=`sanitized`, `source_record_sha256`, `candidate`,
`package_sha256`, `authorization_ref` (candidate/package/auth must match the
manifest).

Role table (fixed basename → schema, purpose):

| logical_name | schema_id | purpose |
| --- | --- | --- |
| approved-a.json | SYNTHETIC_A_V2 | SYNTHETIC_FIXTURE |
| approved-b.json | SYNTHETIC_B_V2 | SYNTHETIC_FIXTURE |
| candidate-identity.json | CANDIDATE_IDENTITY_V2 | CANDIDATE_IDENTITY |
| provider-provenance.json | PROVIDER_PROVENANCE_V2 | PROVIDER_PROVENANCE |
| historical-index.json | HISTORICAL_INDEX_V2 | PRIOR_SIGNATURE_INDEX |
| cumulative-ledger.json | CUMULATIVE_LEDGER_V2 | CUMULATIVE_LEDGER |
| go-boundary.json | GO_BOUNDARY_V2 | GO_BOUNDARY_OBSERVATION |
| incident-closure.json | INCIDENT_CLOSURE_V2 | INCIDENT_CLOSURE |
| signatures.json | ED25519_SIGNATURES_V2 | SIGNATURE_PROOFS |
| source-clock-provenance.json | SOURCE_CLOCK_PROVENANCE_V2 | SOURCE_CLOCK_PROVENANCE |

Profile member sets: SYNTHETIC = {a, b}; INCIDENT = {identity, provider,
history, incident, sourceclock}; GO_BOUNDARY = INCIDENT + {ledger, go,
signatures}.

Synthetic payloads are exactly `{"fixture":"a"}` / `{"fixture":"b"}`.

## Identity (`CANDIDATE_IDENTITY_V2`)

`candidate`, `package_sha256`, `authorization_ref`, `status`=`C_UNCHANGED`,
`baseline_go`=5, `baseline_or`=7, `reserve_micro`=630784, `prior_index_sha256`.

## History (`HISTORICAL_INDEX_V2`)

`candidate`, `package_sha256`, `prior_ledger_sha256`, `prior_pass_count`=9,
`entries` (exactly 9). Entry: `ordinal` (1–9), `case`, `target`,
`record_sha256`, `original_signature_receipt_sha256`,
`verification_receipt_sha256`, `time_utc`, `result`=`PASS`,
`scheme`=`LEGACY_HMAC_RECEIPT_ONLY`.

Fixed ordered case → target mapping (ordinals 1..9):

1 GO_NEW_SESSION/OPENCODE_GO, 2 OR_NEW_SESSION/OPENROUTER, 3 OR_BOUNDARY/OPENROUTER,
4 GO_TOOL/OPENCODE_GO, 5 OR_TOOL/OPENROUTER, 6 GO_CANCEL/OPENCODE_GO,
7 OR_CANCEL/OPENROUTER, 8 GO_TUI/OPENCODE_GO, 9 OR_TUI/OPENROUTER.

## Source-clock provenance (`SOURCE_CLOCK_PROVENANCE_V2`)

`candidate`, `package_sha256`, `human_source_review_binding`, `proofs`
(exactly 4). Proof: `symbol`, `blob_sha256`, `line_start`, `line_end`
(1–1000000, ordered), `class`. Fixed symbol → class order:

1 DISPATCH_RECEIPT/DISPATCH_EVENT_TIME,
2 SESSION_BAND_AT_RECEIPT/SESSION_BAND_FROM_RECEIPT,
3 STORE_STARTED_AT_MS/STORE_EPOCH_MILLISECONDS,
4 CONTROL_RFC3339_SECONDS/CONTROL_SECOND_INTERVAL.

## Incident closure (`INCIDENT_CLOSURE_V2`)

`audit_id`, `incident_anchor`, `state` ∈ {PENDING_HARD_AUDIT_ISOLATION,
AUDIT_SCOPE_INCIDENT_CONTAINED}, `gates` (exactly 8: `gate` 1–8, `state`
∈ {PASS,PENDING,REJECT}, `proof`), `local_inventory_complete`,
`historical_scope_classified`, `inventory` (1–16 hashes), `go_state`,
`or_state`, `or_policy`=`INACTIVE_NATIVE_UNSET_ONLY`.

`go_state`/`or_state` reuse the full four approved provider states:
`PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE`,
`PROVIDER_CREDENTIAL_ROTATION_REQUIRED`,
`PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE`,
`PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT`. Abbreviated or inferred labels are
not representable.

Constraint: `AUDIT_SCOPE_INCIDENT_CONTAINED` requires every gate `PASS` and both
completeness booleans true. Containment with incomplete gates/proofs is
unrepresentable; the verifier further requires external authorisation, matching
gate proofs and inventory anchors before the paid gate is satisfied.

## Cumulative ledger (`CUMULATIVE_LEDGER_V2`)

Shared RUN fields `audit_id`, `authorization_ref`, `candidate`,
`package_sha256`, `run_id`, `recorded_at_utc`, `case_id` plus
`prior_ledger_sha256` (mandatory predecessor), `nine_index_sha256`,
`latest_pair_payload_sha256`, `baseline_go`=5, `baseline_or`=7, `new_go` 0–6,
`new_or`=0, `cumulative_go` 5–11, `cumulative_or`=7, `attempts` 0–3,
`pair_post_counts` (length = attempts, each 1–2), `phase_chain` (0–32),
`prior_pass_count`=9, `reserve_micro`=630784, `or_known_nano`=1922480,
`or_known_count`=6, `or_unknown_count`=1, `actual_or`=null, `go_known_count`
0–6, `go_unknown_count` 5–11, `go_known_nano` (nullable COST), `go_cost_state`
∈ {NO_KNOWN_COST, KNOWN_SUBTOTAL}, `actual_go`=null, `quota_units`
∈ {TOKEN_COUNTS, UNKNOWN}.

Constraints: `sum(pair_post_counts) == new_go + new_or` **unconditionally**
(a zero-attempt ledger must still sum to zero); `cumulative_go == 5 + new_go`;
`cumulative_or == 7`; `go_known_count + go_unknown_count == cumulative_go`;
`go_known_nano` null iff `go_known_count == 0` (and then
`go_cost_state == NO_KNOWN_COST`, else `KNOWN_SUBTOTAL`). The verifier also
requires RUN/recorded/case continuity with the Go document, a matching
`latest_pair_payload_sha256 = SHA256(CJ2(go))`, the last pair post count equal to
the Go provider post count, and an equal cumulative count.

## Go boundary (`GO_BOUNDARY_V2`)

RUN fields: `audit_id`, `authorization_ref`, `candidate`, `package_sha256`,
`run_id`, `recorded_at_utc`, `case_id`=`SAME_SESSION_BOUNDARY`.

Plus `target`=`OPENCODE_GO`, `boundary_utc`, `core_epoch` (nullable UUID),
`session_hmac` (nullable HASH64), `session_created_utc` (nullable UTC),
`ttl_seconds`=86400, `pair_attempt` 1–3, `provider_post_count` 1–2,
`cumulative_go` 6–11, `requests` (1–2), `observation`
∈ {COMPLETE,INCOMPLETE,PRODUCT_FAILURE}.

Request: `post_index` 1–2, `request_id`, `core_uuid` (nullable), `session_pseudo`
(nullable), `generation` (nullable 0–2147483647), `target` ∈
{OPENCODE_GO, UNKNOWN}, `session_existed` (nullable), `decision` ∈
{NEW_SESSION, BINDING_REUSE, UNKNOWN}, `receipt_state` ∈
{COMPLETE,PARTIAL,MISSING,INVALID,UNKNOWN}, `missing_flags` (unique, ASCII
sorted, ≤16 fixed flags), `router_admission_utc` (nullable), `precision`
=`RFC3339_SECONDS`, `router_interval` (`lower`/`upper`, nullable),
`dispatch_interval` (independent, same shape), `source`,
`kind`=`DERIVED_SECOND_INTERVAL`, `state` ∈ {VALID,MISSING,INVALID},
`dispatch_utc` (nullable), `current_band` ∈ {PEAK,OFF_PEAK,UNKNOWN},
`source_receipt_sha256` (nullable), `status` ∈
{COMPLETED,FAILED,CANCELLED,UNKNOWN}, `commit` ∈ {YES,NO,UNKNOWN}, `error`
(nullable fixed code), `completion_utc` (nullable UTC 20..30, fractions allowed),
`actual_post` 0–1,
`retry_count`/`fallback_count`/`app_dispatch_count`/`source_upper`/
`semantic_lower` (nullable 0–1), `usage`, `cost`, `quota`, `wire_ack`=null,
`independent_wire_count`=null.

`usage`: `state`, nullable `prompt_tokens` ≤262144, `completion_tokens` ≤32768,
`total_tokens` ≤294912, `cache_tokens` ≤262144.
`cost`: `state`, nullable `cost_nano`, exact-BOOL `observed` (never null).
`quota`: `state`, nullable `quota_units` ≤294912, `units` ∈
{TOKEN_COUNTS,UNKNOWN}, exact-BOOL `observed` (never null).

Constraints: `receipt_state == COMPLETE` requires empty `missing_flags`.
`usage.state == COMPLETE` requires all four counts and
`total == prompt + completion`, `cache <= prompt`; MISSING/UNKNOWN/INVALID usage
may not carry counts. Cost `observed` is true iff `cost_nano` is present (and
then the state is COMPLETE/PARTIAL). Quota `observed`/`units` must be consistent
with the quota value.

The verifier enforces the COMPLETE semantics as real UTC comparisons: exactly
two distinct request IDs (post 1/2), same top-level core epoch and session
pseudonym, generation 1, target `OPENCODE_GO`, pre `NEW_SESSION`/false then post
`BINDING_REUSE`/true, terminal COMPLETED/commit YES/no error, actual post and
dispatch/source/semantic counts of 1, zero retry/fallback, COMPLETE usage, valid
one-second derived intervals, the prescribed pre (T−150..T−90, ≥60s before, and
durable by T−30) and post (T+5..T+15) windows, no TTL expiry, a boundary on the
trusted frozen UTC weekday, an approved band binding, and a boundary matching
the trusted external clock. Every request fact is compared against an exact
external request-receipt tuple; the admission and dispatch second-intervals are
independent derived sources whose observed instants must fall *inside* them
(never forced equal). All instants are compared as integer nanoseconds so the
7..9 fractional digits are preserved. Absent external anchors fail closed; see
`limitations.md`.

## Signatures (`ED25519_SIGNATURES_V2`)

`signer_id`, `scope`=`Go`, `audit_id`, `run_id`, `case_id`,
`candidate`, `package_sha256`, `boundary_utc`, `created_utc`, `public_key`,
`public_key_sha256`, `proofs` (exactly 2). Proof: `payload_name`,
`algorithm`=`ED25519_PURE`, `signer_id`, `scope`, `audit_id`, `run_id`,
`case_id`, `candidate`, `package_sha256`, `boundary_utc`, `created_utc`,
`payload_sha256`, `public_key`, `signature`. Payload names are exactly
`cumulative-ledger.json` and `go-boundary.json`, stored in ASCII-sorted order
(cumulative first). All context fields must equal the document.

## Provider frame (`PROVIDER_PROVENANCE_V2`)

`audit_id`, `incident_utc`, `states` (exactly 2, ordered OPENCODE_GO then
OPENROUTER), `proofs` (0–32).

State: `provider`, `state` ∈ {PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE,
PROVIDER_CREDENTIAL_ROTATION_REQUIRED,
PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE,
PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT}, `source_type` ∈
{ENV_ONLY,FILE,MIXED,UNKNOWN}, `proof_refs` (unique HASH64, 0–32),
`evidence_scope` ∈ {GO_FILE_ENV_PROCESS,GO_REPLACEMENT_CHAIN,OR_INACTIVE_ONLY,
UNKNOWN}.

Proof: `proof_id`, `provider`, `event` (fixed set), `event_utc`, `receipt_sha256`,
`authenticator` (fixed set), `read_scope` (fixed set), `incident_sha256`,
`process_ref` (HEX32 for process events, otherwise null).

Authenticity is checked only against external approved receipts supplied by
Main; self-consistent hashes/booleans are never sufficient.

## Verifier report (`HAI_VERIFIER_REPORT_V2`)

`schema_id`, `verifier_source_sha256`, `script_sha256`,
`verifier_executable_sha256`, `interpreter_sha256`,
`dependencies_manifest_sha256`, `verifier_version`=`HAIV-2.0.0`,
`execution_kind`=`CPYTHON_SCRIPT`, `runtime_version` (`cpython-X.Y.Z`),
`platform_os` ∈ {darwin,linux,windows}, `platform_arch` ∈ {arm64,amd64},
`manifest_sha256` (nullable, null only when unparseable), `manifest_state` ∈
{VALID,MISSING,INVALID}, `input_digest`, `report_sha256`, `exit_code` ∈ {0,2,3}
matching `result` ∈ {PASS,REJECT,ENGINE_ERROR}, `checks` (exactly the 8 fixed
checks in order), `error_codes` (unique, ASCII sorted). Report ≤65536 bytes.

The explicit V2 field names above are preserved; the renamed-contract spellings
(`version`, `execution`, `os`, `arch`, `state`, `input_sha256`) are rejected.
The identity fields are the **observed** runtime measurements, compared against
the external expected registry (a missing/mismatched observation rejects with
`E_VERIFIER_IDENTITY` and a blocked closure with `E_ARCHITECTURE_FAILURE`).

`report_sha256 = SHA256(domain HARD_AUDIT_VERIFIER_REPORT_V2 + NUL +
CJ2(report excluding only report_sha256))`.

## Human receipt (`HAI_HUMAN_RECEIPT_V2`)

`reviewer_id`, `input_sha256`, `approval_scope` ∈ {ARCHITECTURE,TOOL_SOURCE,
INCIDENT_EVIDENCE,GO_EVIDENCE}, `independence`=`AUTHOR_INDEPENDENT`, `verdict`
∈ {APPROVE,REQUEST_CHANGES,PASS,INCONCLUSIVE,FAIL}, `critical` (integer 0–32),
`important` (integer 0–32), `decision_utc`, `findings` (fixed codes, ≤32).

## Canonical/wire bounds

The standalone document context uses input 2097152 and string 262144. The wire
envelope has explicit parser contexts: wire 3145728, manifest 65536, member
count 32, decoded member 262144, decoded total 2097152, Base64 body 349528. The
wire parser and encoder pass the body bound explicitly, so a legal envelope may
exceed the standalone document bound while every decoded member stays within its
own bound.

## Provider frame semantics

An external binding is the entire approved fact tuple (provider, event,
event_utc, authenticator, read_scope, incident_sha256, process_ref); a bare
receipt hash is never sufficient. A claimed post-incident replacement requires
the complete authenticated chain (revocation before creation, native ephemeral
injection, old-tree termination, no file/env persistence) in temporal order
after the incident. `PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE` requires
an affirmative authenticated scope proof. Unresolved OR requires
`OR_INACTIVE_ONLY` evidence; unresolved Go can be represented but never satisfies
the GO_BOUNDARY paid gate.
