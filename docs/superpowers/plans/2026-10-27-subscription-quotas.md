# Subscription Quotas Implementation Plan

**Goal:** Display authoritative OpenCode Go and CommandCode quota in AI Services.
**Architecture:** Core reader/cache → authenticated per-provider endpoint → Rust
allowlisted transport → bounded GUI decoder and lifecycle-aware quota component.
**Tech Stack:** Go standard library, existing Tauri/Rust and Vue/TypeScript.
**Spec:** ../specs/2026-10-27-subscription-quotas-design.md

## Global constraints

No new dependencies, real credentials in tests, paid model calls, config/DB
migrations, automatic routing decisions, v2 TUI edits, commits or publishing.
Use only this checkout based on origin/main 20ea514. Other worktrees are active.

## Review focus

Credential rotation must invalidate old values; config edits/Core restarts must
not attach old results to a reused provider ID; unsupported domains must never
receive a vendor key; a partial subscriptions failure must not erase balances;
canceling a UI request must not poison another concurrent reader's cache.

### Task 1: Vendor readers and cache

- [x] Write reader/cache regression tests; run RED.
- [x] Implement `internal/quota` Report types and Service.Get against real parsers.
- [x] Cover all review-focus cases owned by the service; run GREEN and race tests.

### Task 2: Control boundary and Core composition

- [x] Test authenticated exact routes, malformed paths and changed revision, RED.
- [x] Add quota handler and app adapter; document OpenAPI/types, run GREEN.

### Task 3: Native transport and provider details

- [x] Test native allowlist and GUI decoding/rendering/races, RED.
- [x] Add exact Rust/TS routes, lifecycle-aware composable/component, integrate
  provider page, run GUI check/build and Rust tests/clippy/format.

### Task 4: Research and final verification

- [x] Inspect other OpenDesign implementations and official source; save report.
- [x] Run full fast/integration and relevant race suites; inspect final diff.
- [x] Obtain independent review and repair material findings; report observed
  checks and remaining live-account/installation boundaries honestly.

## Execution record

Implemented in this checkout without commits/pushes. Vendor readers and UI were
implemented in independent scoped tasks; a separate read-only reviewer found no
Critical/Important issues. Minor OpenAPI plan-id bounds and no-subscription
balance copy were corrected. Code, offline probes and live-account acceptance
are reported separately in docs/evidence/2026-10-27-subscription-quotas.md.

All recorded offline verification passed. This does not imply native installation
or real-account acceptance.
