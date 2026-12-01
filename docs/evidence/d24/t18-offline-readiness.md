# D24 / T18 offline readiness and coverage map

Status: **offline preparation only.** This document contains no live result, no
OpenCode launch, no real credential/config read and no fabricated time, user or
amount. It records the committed offline evidence that already exists, the
provable gaps this round closes, and the run cards a future authorized run must
fill. It is not End-to-end T18 evidence.

- Every synthetic conclusion is labelled `offline_contract`; rows 1–8 are
  sourced from **committed tests at BASE**, and rows 9–10 add a new committed
  full-Core proxy this round. No offline result is ever promoted to a live
  `PASS`.
- Live provider records stay `NOT_RUN`.
- The human pilot stays `PENDING_USER`.
- Frozen package identity: Product Candidate **C** =
  `171e34b1cd49f8283fa02cdad44920bd5b050926`, version `0.1.0`. This offline
  document still asserts no live result.
- No old quota, deadline or status label is carried forward: no inherited
  attempts cap and no default `$0.50` spend.

Related contracts: [live-smoke.md](../live-smoke.md) ·
[pilot.md](../pilot.md) · [m0-compatibility.md](../m0-compatibility.md).

## 0. Scope and safety boundary

Read: committed `docs/evidence/live-smoke.md`, `pilot.md`,
`m0-compatibility.md`, the existing synthetic / wire / integration suites and
fixtures.

Not done this round, and not claimed:

- no live provider call, no provider DNS, no paid upstream;
- no OpenCode process launch; OpenCode plugin/MCP isolation cannot be proven
  offline, so §4 is **guide-only**;
- no real auth file, no real OpenCode configuration and no credential value was
  read;
- no system clock or production billing time was changed to simulate a band;
- no foreign commit, branch, worktree or `evidence/t18` material was read or
  merged.

## 1. The six cases and the ten target/case rows

The closed case set is the one frozen in the committed contract
[`live-smoke.md`](../live-smoke.md) §3 (`required_cases` / `case_id_enum`). The
four later cases each require two targets, so the required combinations are
exactly ten.

| # | `case_id` | `target` | Offline source (committed) | Offline result | Limitation | Live |
|---|---|---|---|---|---|---|
| 1 | `go_new_session` | `opencode-go` | `internal/session/service_test.go::TestServiceNewSessionSelectsByBand`; `internal/app/dispatch_test.go::TestDispatchGoSuccessCorrelatesRequestID`; `tests/integration/router_test.go::TestNoFallbackOnGoRateLimit` | `offline_contract` PASS | selection + dispatch against fakes, not a packaged OpenCode → Core round trip | `NOT_RUN` |
| 2 | `openrouter_new_session` | `openrouter` | `internal/session/service_test.go::TestServiceResolvesOnlyTheSelectedTargetCredential`; `internal/app/dispatch_test.go::TestDispatchOpenRouterProfileAndCostKind`; `tests/integration/router_test.go::TestOpenRouterSelectedSuccessPolicyAndCostKind`, `::TestOpenRouterSelectedMirrorExactlyOneORAttempt`, `::TestOpenRouterOutboundPolicyFieldsExecutable` | `offline_contract` PASS | sealed OpenRouter provider block and cost kind, synthetic upstream only | `NOT_RUN` |
| 3 | `same_session_boundary` | `opencode-go` | `internal/session/service_test.go::TestServiceReusesBindingAcrossBands`, `::TestServiceRestartReusesDurableBinding`; `internal/app/dispatch_test.go::TestDispatchBindingReuseAcrossBandsUsesDispatchRates` | `offline_contract` PASS | a Go-bound session reuses generation 1 across the calendar boundary | `NOT_RUN` |
| 4 | `same_session_boundary` | `openrouter` | `internal/session/service_test.go::TestServiceExpiryBoundary`, `::TestServiceResolvesOnlyTheSelectedTargetCredential` | `offline_contract` **partial** | **target-agnostic partial:** no committed test drives an OpenRouter-bound session across a peak/off-peak boundary and asserts the binding is reused unchanged. The expiry test only rebinds *to* OpenRouter after 24h | `NOT_RUN` |
| 5 | `tool_result_roundtrip` | `opencode-go` | `tests/probe/manifest_test.go::TestProbeManifestAndFixtures` (via `checkToolRoundtripBytes`), governed by `internal/gateway/validate.go`; `internal/gateway/relay_test.go::TestRelayToolFragmentsRemainBytePreservedWithoutReasoning`; `tests/integration/router_test.go::TestSSEArbitraryFragmentationAndToolDeltas` | `offline_contract` PASS | golden fixture round trip + relay fragment preservation; one dispatch per inbound is asserted at unit level, not on a live wire | `NOT_RUN` |
| 6 | `tool_result_roundtrip` | `openrouter` | `tests/probe/manifest_test.go::TestProbeManifestAndFixtures` (via `checkToolRoundtripBytes` over the OpenRouter tool fixtures) | `offline_contract` PASS | per-profile fixture invariant only; no OpenRouter live round trip | `NOT_RUN` |
| 7 | `client_cancel` | `opencode-go` | `tests/integration/fault_test.go::TestSlowDownstreamCancellationIsBoundedAndObserved`; `internal/app/dispatch_test.go::TestDispatchCancellationExactlyOneAttempt`; `internal/gateway/relay_test.go::TestRelayCancelAfterFirstEventClosesUpstreamWithoutReplay`; `tests/probe/manifest_test.go::TestProbeManifestAndFixtures` (via `checkCancelBytes`) | `offline_contract` PASS | cancel propagates with retry count 0 and no replay; synthetic cancel fixture/observation | `NOT_RUN` |
| 8 | `client_cancel` | `openrouter` | `internal/gateway/relay_test.go::TestRelayCancelAfterFirstEventClosesUpstreamWithoutReplay`; `internal/app/dispatch_test.go::TestDispatchCancellationExactlyOneAttempt` | `offline_contract` **partial** | **target-agnostic partial:** the cancel path is exercised at relay/dispatch level; no OpenRouter-specific cancel integration test | `NOT_RUN` |
| 9 | `tui_restart_during_stream` | `opencode-go` | `tests/integration/tui_restart_isolation_test.go::TestTUIStreamRestartIsolationBothTargets/opencode-go` (this round); component-level `internal/gateway/relay_test.go::TestRelayFlushesFirstSSEFrameBeforeUpstreamCompletes` | `offline_contract` PASS | **offline proxy only:** no real TUI process and no packaged OpenCode client; old suites had no full-Core restart test | `NOT_RUN` |
| 10 | `tui_restart_during_stream` | `openrouter` | `tests/integration/tui_restart_isolation_test.go::TestTUIStreamRestartIsolationBothTargets/openrouter` (this round) | `offline_contract` PASS | same offline proxy limitation as row 9 | `NOT_RUN` |

Every row above is an `offline_contract` result: eight rows are `PASS` and rows
4 and 8 are **partial**. The ten `target`/`case_id` rows in this D24 matrix are a
**permanent offline snapshot**: the live column stays `NOT_RUN` here
permanently. Future authorized live results are tracked separately in the
authoritative [`live-smoke.md`](../live-smoke.md) record table, after independent
authorization and evidence review; this offline document never asserts a live
result and never claims an automated authorization.

### 1.1 Cross-cutting primitives already committed (not re-created)

The plan asks for these primitives to be mapped, not duplicated:

| Primitive | Committed test(s) |
|---|---|
| First-frame flush before upstream completion | `internal/gateway/relay_test.go::TestRelayFlushesFirstSSEFrameBeforeUpstreamCompletes` |
| Cancel = zero retry, no replay | `internal/gateway/relay_test.go::TestRelayCancelAfterFirstEventClosesUpstreamWithoutReplay`; `tests/probe/manifest_test.go::checkCancelBytes` (`router_retry_count == 0`); `internal/app/dispatch_test.go::TestDispatchCancellationExactlyOneAttempt`; `tests/integration/fault_test.go::TestSlowDownstreamCancellationIsBoundedAndObserved` |
| Same-generation binding | `internal/session/service_test.go::TestServiceSameKeyConcurrentOneState`; `::TestServiceReusesBindingAcrossBands`; `internal/store/completion_queue_test.go::TestCompleteGenerationMismatchFails` |
| 24h rebind | `internal/session/service_test.go::TestServiceExpiryBoundary` (24h−1ms reuse / exactly 24h rebind once); `::TestServiceRecoveryThenExpiryRebind`; `internal/app/dispatch_test.go::TestDispatchReceiptDrivesExpiry` |
| Stale-completion isolation | `internal/store/completion_queue_test.go::TestCompleteOldGenerationDoesNotTouchNewerBinding`, `::TestCompleteGenerationMismatchFails`; `internal/app/dispatch_test.go::TestDispatchQueueLatchDuringRelayDoesNotReplay`; `tests/integration/fault_test.go::TestQueueFullDuringActiveStreamDoesNotReplay` |

## 2. Future-record schema

The committed [`live-smoke.md`](../live-smoke.md) §2 record schema is
**authoritative and remains mandatory in full**; the D24 fields below are
**additions**, not a replacement. A record missing any inherited mandatory field
is incomplete and may not be `PASS`. A field the router cannot observe is
`null`/missing, never `0`; a missing value is not evidence of no cost.

| Field | Source | Type | Requirement |
|---|---|---|---|
| `case_id` | inherited mandatory | enum | Exactly one of the six IDs in §1 |
| `recorded_at_utc` | inherited mandatory | string | ISO-8601 UTC observation time |
| `package_version` | inherited mandatory | string | Exact package version |
| `package_sha256` | inherited mandatory | string | SHA-256 of the exact archive used |
| `commit` | inherited mandatory | string | Exact commit in the package manifest |
| `platform_os` | inherited mandatory | string | Exact OS/build of the live host |
| `platform_arch` | inherited mandatory | string | Exact CPU architecture |
| `target` | inherited mandatory | enum | `opencode-go` or `openrouter` |
| `session_existed` | inherited mandatory | bool | Whether a binding existed before this request |
| `stream_outcome` | inherited mandatory | enum | `PASS` / `FAIL` / `NOT_RUN` |
| `tool_outcome` | inherited mandatory | enum | `PASS` / `FAIL` / `NOT_RUN` |
| `reasoning_outcome` | inherited mandatory | enum | `PASS` / `FAIL` / `NOT_RUN` |
| `cancel_outcome` | inherited mandatory | enum | `PASS` / `FAIL` / `NOT_RUN` |
| `billing_involved` | inherited mandatory | bool | Whether provider billing could be affected |
| `usage_state` | inherited mandatory | enum | `complete` / `partial` / `missing` / `invalid`; non-`complete` leaves billing unknown |
| `authorization_ref` | inherited mandatory | string | Reference to the user authorization message; never key bytes |
| `evidence_link` | inherited mandatory | string | Content-free path/URL to sanitized evidence |
| `candidate` | D24 addition | string | Candidate label; the frozen current candidate is `C` = `171e34b1cd49f8283fa02cdad44920bd5b050926` |
| `evidence_kind` | D24 addition | enum | `offline_contract` / `committed_test` / `live` / `human_pilot` |
| `actual_os` | D24 addition | string | Exact OS/build of the run host, not the CI runner (same value as `platform_os`) |
| `cost_usd` | D24 addition | string or null | `null` when unknown; never `"0"` for an unobserved cost |

Rules:

1. `live-smoke.md` §2 is the authoritative mandatory schema; the four D24
   additions extend it and never replace an inherited field.
2. A record with `evidence_kind: offline_contract` or `committed_test` can never
   fill a live `case_id`; only `live` may, and only after user authorization.
3. `candidate: C` and a concrete `package_sha256` are required before any live
   record. The frozen candidate is `C = 171e34b1cd49f8283fa02cdad44920bd5b050926`
   (version `0.1.0`); a live record still requires a concrete package SHA-256 and
   separate user authorization.
4. No old attempts cap, USD cap or deadline is inherited from any earlier
   milestone.
5. The D24 readiness matrix in §1 is a permanent offline snapshot: its live
   column remains `NOT_RUN`. Authorized live records belong to the authoritative
   `live-smoke.md` record table and require independent future authorization and
   evidence review. This offline document does not authenticate user consent,
   provenance or a live result.

## 3. Blank user-fill live authorization run card

Fill every field before any live attempt. **No value is pre-filled**, and in
particular there is **no default `$0.50` spend cap** and no default attempts cap.
Keys never go in this card.

<!-- d24-run-card:start -->
```json
{
  "provider": [],
  "case": [],
  "max_attempts_per_provider": null,
  "max_openrouter_spend_usd": null,
  "authorization_ref": ""
}
```
<!-- d24-run-card:end -->

The user completes it in prose instead if preferred, but the fields above are the
minimum: `provider`, `case`, per-provider attempts cap, USD cap and
authorization reference. Until all are present and non-default, the live gate
stays `NOT_RUN`.

## 4. Future OpenCode isolation run card (guide only)

This section is a **guide**. No OpenCode process was launched in this round, and
no run is claimed. Plugin/MCP isolation cannot be proven from a committed
offline harness, so the safe path is: **temporary `XDG_*` directories, no user
plugins, no MCP servers, no real auth**, and a `127.0.0.1` synthetic upstream.

Guide (not executed):

```sh
# 1. Fully isolated OpenCode homes in a disposable temp root.
TMP_ROOT="$(mktemp -d)"
export XDG_CONFIG_HOME="$TMP_ROOT/config"
export XDG_DATA_HOME="$TMP_ROOT/data"
export XDG_STATE_HOME="$TMP_ROOT/state"
export XDG_CACHE_HOME="$TMP_ROOT/cache"
mkdir -p "$XDG_CONFIG_HOME" "$XDG_DATA_HOME" "$XDG_STATE_HOME" "$XDG_CACHE_HOME"

# 2. No user plugins and no MCP servers are visible under these empty homes.
#    Do NOT symlink the real auth/config; a synthetic provider entry only.

# 3. Point OpenCode at a localhost synthetic upstream, never a paid host.
# opencode run --model <provider>/<model> ...

# 4. Delete the disposable root afterwards.
rm -rf "$TMP_ROOT"
```

Hard constraints for any future execution of this card:

- The upstream must be a local synthetic service; no provider DNS and no paid
  call.
- If any real plugin, MCP server or real auth file would be visible, **do not
  launch**; the isolation is unproven and the run must stay `NOT_RUN`.
- All evidence stays content-free: outcomes, counts, booleans and hashed
  identifiers only.

## 5. Synthetic / offline vs live vs human pilot

| Layer | State | Evidence kind |
|---|---|---|
| Ten target/case combinations above | 8 `offline_contract` PASS + 2 partial (rows 4, 8) | committed tests at BASE (rows 1–8) / new full-Core proxy this round (rows 9–10) |
| Real provider live wire (all six cases) | `NOT_RUN` | absence marker, not a result |
| OpenRouter live wire / `reasoning_details` | `NOT_RUN` | absence marker |
| Human pilot | `PENDING_USER` | absence marker, not a sign-off |

An `offline_contract` PASS is not a live `PASS`. No live time, user, target,
attempt or amount is recorded, because none occurred.

## 6. Open items and deferred limitations

- **OpenRouter across-boundary** (`same_session_boundary`/OpenRouter) is only
  target-agnostic partial offline; a live authorized run must observe an
  actual OpenRouter-bound session crossing a real UTC boundary.
- **True TUI restart** is not covered by the old suites. This round adds an
  offline full-Core proxy (control subscriber open/close during an in-flight
  stream) and still does not exercise a real TUI client or a packaged build.
- **Real band timing** is deliberately left to an authorized wall-clock run; the
  system clock and production billing time are not changed offline.
- **OpenCode isolation** is unproven offline; §4 is guide-only until a future
  reviewed run can demonstrate it.

## 7. Offline check result

The contract checks are committed at
`tests/probe/d24_acceptance_contract_test.go` and
`tests/integration/tui_restart_isolation_test.go`. They are synthetic and
offline; they do not contact an upstream, launch OpenCode or read a real auth
file. Their result is `offline_contract` only.
