# T18 live-smoke acceptance record (preparation only)

Status: **PREP — all required cases `NOT_RUN`. No live authorization exists for
T18 and no release candidate may be declared.** This file is the record contract
and the bounded authorization-request template for Plan P21 / Task T18. It
contains no live result, date, user, cost or platform run that did not actually
happen.

This document is **not** End-to-end T18 evidence. The historical M0 OpenCode Go
protocol probe (see [m0-compatibility.md](m0-compatibility.md)) is background
only and cannot satisfy a T18 case, because it predates the packaged product
and did not exercise an inbound OpenCode → packaged Core → upstream round trip.

Related documents: [release-matrix.md](../release-matrix.md) ·
[quickstart.md](../quickstart.md) · [release notes](../release-notes.md) ·
[pilot checklist](pilot.md).

## 1. Current gate state

| Gate | State | Source |
|---|---|---|
| New live-call authorization | **absent** | Run ledger `live.new_authorization=false`, `live.t18_authorized=false` |
| T18 required cases | **all `NOT_RUN`** | This file |
| OpenRouter live wire / `reasoning_details` | **`NOT_RUN`** | Run ledger `external_gates`; [m0-compatibility.md](m0-compatibility.md) §R10 |
| macOS arm64 / Linux amd64 glibc / Windows amd64 native packages | `PASS` as a **bounded native preview** on the exact recorded native OS builds; current product commit `171e34b1cd49f8283fa02cdad44920bd5b050926` (this does **not** satisfy any T18 live case) | [Release matrix](../release-matrix.md) |
| Human pilot | `PENDING_USER` | [pilot.md](pilot.md) |

Cumulative **observed** usage that must be reported honestly and never rounded
down to zero:

| Provider | Observed | Notes |
|---|---|---|
| OpenCode Go | 8 inference requests / 11 attempts (M0, historical) | Authorized M0 probe; 3 attempts rejected |
| OpenRouter | 0 requests / USD 0.00 | No safe runtime credential existed; not called |

Any usage the router cannot observe stays **unknown/nullable**, never `0`.
A missing value is not evidence of no cost.

## 2. Acceptance record schema (define before any result)

Every T18 case record MUST include all of these fields. A record missing any
field is incomplete and may not be marked `PASS`. The schema must yield **one
content-free record per required target/case combination**: a record's `case_id`
binds it to exactly one of the six P21 cases, and the `target` field binds it to
one upstream. The required target(s) for each case are encoded explicitly in the
JSON contract's `required_targets_by_case` map; cases marked `both` require
separate `opencode-go` **and** `openrouter` records. A record without a `case_id`
from the closed enum below proves nothing about case completeness.

| Field | Type | Requirement |
|---|---|---|
| `case_id` | enum | Exactly one of the six P21 case IDs (`go_new_session`, `openrouter_new_session`, `same_session_boundary`, `tool_result_roundtrip`, `client_cancel`, `tui_restart_during_stream`); no other value |
| `recorded_at_utc` | string | ISO-8601 UTC timestamp of the observation |
| `package_version` | string | Exact version, e.g. `0.1.0` |
| `package_sha256` | string | SHA-256 of the exact archive used |
| `commit` | string | Exact commit recorded in the package manifest |
| `platform_os` | string | Exact OS and build of the separately authorized live run (not inferred from the package CI runner) |
| `platform_arch` | string | Exact CPU architecture |
| `target` | enum | `opencode-go` or `openrouter` |
| `session_existed` | bool | Whether the OpenCode session already had a binding before this request |
| `stream_outcome` | enum | `PASS` / `FAIL` / `NOT_RUN` |
| `tool_outcome` | enum | `PASS` / `FAIL` / `NOT_RUN` |
| `reasoning_outcome` | enum | `PASS` / `FAIL` / `NOT_RUN` |
| `cancel_outcome` | enum | `PASS` / `FAIL` / `NOT_RUN` |
| `billing_involved` | bool | Whether provider billing/consumption could be affected |
| `usage_state` | enum | `complete` / `partial` / `missing` / `invalid` (the product's architecture vocabulary); any non-`complete` state leaves billing/usage unknown as applicable, never zero |
| `authorization_ref` | string | Reference to the user authorization message (never key bytes) |
| `evidence_link` | string | Content-free path/URL to sanitized evidence |

Allowed result states are exactly `PASS`, `FAIL`, `NOT_RUN`.

### 2.1 Forbidden fields (never recorded, transmitted or requested)

`prompt`, `completion`, `messages`, any tool arguments or tool results,
`api_key`, `access_token`, `refresh_token`, request/response headers, raw
request or response bodies, and any credential file path or credential value.
Evidence must be content-free: structural booleans, counts, status classes,
and hashed identifiers only.

## 3. Required T18 cases

All six are currently `NOT_RUN`. Each row must eventually be filled from an
authorized run of the **packaged** product, not from source `go test`/`bun run`.

| Case ID | Required target(s) | What it must prove |
|---|---|---|
| `go_new_session` | `opencode-go` | A brand-new off-peak session is bound to Go and streams a completion |
| `openrouter_new_session` | `openrouter` | A brand-new peak session is bound to the single configured host and streams |
| `same_session_boundary` | both (`opencode-go` + `openrouter`, separate records) | An existing binding is reused unchanged across a peak/off-peak boundary |
| `tool_result_roundtrip` | both (`opencode-go` + `openrouter`, separate records) | A full two-request tool-call / tool-result round trip survives relay on each upstream |
| `client_cancel` | both (`opencode-go` + `openrouter`, separate records) | A client cancel is propagated with no retry and no replay |
| `tui_restart_during_stream` | both (`opencode-go` + `openrouter`, separate records) | Restarting/exiting the TUI during an in-flight stream does not disturb Core |

```json
{
  "required_cases": [
    "go_new_session",
    "openrouter_new_session",
    "same_session_boundary",
    "tool_result_roundtrip",
    "client_cancel",
    "tui_restart_during_stream"
  ],
  "case_id_enum": [
    "go_new_session",
    "openrouter_new_session",
    "same_session_boundary",
    "tool_result_roundtrip",
    "client_cancel",
    "tui_restart_during_stream"
  ],
  "requires_one_record_per_required_target_case_combination": true,
  "required_targets_by_case": {
    "go_new_session": ["opencode-go"],
    "openrouter_new_session": ["openrouter"],
    "same_session_boundary": ["opencode-go", "openrouter"],
    "tool_result_roundtrip": ["opencode-go", "openrouter"],
    "client_cancel": ["opencode-go", "openrouter"],
    "tui_restart_during_stream": ["opencode-go", "openrouter"]
  },
  "allowed_states": ["PASS", "FAIL", "NOT_RUN"],
  "requires_user_authorization_for_live": true,
  "forbidden_fields": [
    "api_key", "access_token", "refresh_token", "prompt", "completion",
    "messages", "tool_arguments", "tool_results", "headers", "raw_request",
    "raw_response", "credential_path", "credential_value"
  ]
}
```

Current result table (pre-filled honestly, do not fabricate). Every future
record must carry the matching `case_id`; a row is only complete when a
content-free record with that `case_id` exists for **every** required target in
`required_targets_by_case`:

| Case ID | Required targets | Result | Note |
|---|---|---|---|
| `go_new_session` | `opencode-go` | `NOT_RUN` | No new live authorization; no record |
| `openrouter_new_session` | `openrouter` | `NOT_RUN` | No new live authorization; no record |
| `same_session_boundary` | both, separate records | `NOT_RUN` | No new live authorization; no records |
| `tool_result_roundtrip` | both, separate records | `NOT_RUN` | No new live authorization; no records |
| `client_cancel` | both, separate records | `NOT_RUN` | No new live authorization; no records |
| `tui_restart_during_stream` | both, separate records | `NOT_RUN` | No new live authorization; no records |

### 3.1 Historical background (not a T18 case)

The M0 probe captured real OpenCode Go wire behavior — stream, usage,
`finish_reason`, the `reasoning_content` alias, tool round trip and cancel —
under a separate, bounded authorization (8 inference / 11 attempts). That is
protocol evidence against a temporary relay, not the packaged router. It may be
cited as background but **cannot** fill a T18 case, and OpenRouter plus
`reasoning_details` live remain `NOT_RUN`. See
[m0-compatibility.md](m0-compatibility.md) §R10 and
[`evidence/m0/live-upstream-probe.json`](../../evidence/m0/live-upstream-probe.json).

## 4. Bounded authorization request template

When the user is ready, they may authorize a bounded run by filling this
template. **Do not paste key bytes or credential values into it.** Keys stay in
the environment or in the explicitly referenced OpenCode API-key entry; the
router reads them at runtime.

```text
I authorize a bounded T18 live smoke with these limits:
- providers: <opencode-go | openrouter | both>
- cases: <subset of go_new_session, openrouter_new_session,
          same_session_boundary, tool_result_roundtrip, client_cancel,
          tui_restart_during_stream>
- max request attempts per provider: <N>
- max OpenRouter spend (USD): <X.XX>
- retries: none unless separately authorized
- authorization reference: <user message id / date>
```

Rules for an authorized run:

1. No retries and no cross-upstream fallback. Each attempt is a distinct
   inbound request; OpenCode's own retries are new inbound requests and are
   recorded separately.
2. Stop immediately and report if any attempt exceeds the stated caps.
3. Usage that the router cannot observe is recorded as unknown, never zero.
4. Never include prompt, completion, tool payload, header or credential content
   in the record.

### 4.1 Timing-band coverage

Boundary coverage must be produced by either (a) waiting in wall-clock time for
the real UTC boundary, or (b) an already reviewed controlled test clock in the
offline test suite. It must **never** be produced by secretly changing
production billing time or by editing stored timestamps to claim a different
band. A router that fakes its own clock to claim savings is a release blocker.

## 5. Record template (for a future authorized run)

```yaml
case_id: ""            # exactly one of the six P21 case IDs
recorded_at_utc: ""
package_version: ""
package_sha256: ""
commit: ""
platform_os: ""
platform_arch: ""
target: ""
session_existed: null
stream_outcome: "NOT_RUN"
tool_outcome: "NOT_RUN"
reasoning_outcome: "NOT_RUN"
cancel_outcome: "NOT_RUN"
billing_involved: false
usage_state: "missing"
authorization_ref: ""
evidence_link: ""
```

## 5.1 Current package identity (guidance only)

A future authorized record's `package_version` is `0.1.0`, its `commit` is
`171e34b1cd49f8283fa02cdad44920bd5b050926`, and its `package_sha256` must be the
concrete SHA-256 of the exact archive used (see the
[release matrix](../release-matrix.md)). This is **identity guidance only**:
no live case is `PASS`, no record exists, and there is no user sign-off.

## 6. Evidence handling

- Sanitize by keeping only structural facts: outcome enums, booleans, counts,
  status classes, hashed identifiers and the exact package/version/platform.
- Remove prompts, completions, messages, tool arguments/results, headers and any
  credential or token value before linking evidence.
- Do not upload auth files, and never ask a user to paste a key or token into an
  issue or document.
- A `PASS` requires an actual run of the packaged artifact; a compile, a mock,
  or an offline test is not a live `PASS`.
