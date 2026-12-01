# Subscription quota implementation verification

Date: 2026-10-27, Australia/Sydney. Source: this checkout on
`feat/subscription-quotas`, based on `origin/main` commit `20ea514`.
Changes remain uncommitted; no install, merge, push or release was performed.

## Delivered behavior

- OpenCode Go and CommandCode fixed-origin quota readers, private credential
  resolution, bounded cache/coalescing/concurrency, explicit partial/stale/auth
  states, independent of routing and snapshot generation.
- Authenticated per-provider GET/manual-refresh POST, revision guards, OpenAPI
  DTO checks, native route allowlists and bounded GUI response decoding.
- AI Services provider-detail meters, native credits, reset/update timestamps,
  manual/60-second refresh and provider/revision/Core identity cancellation.
- Detailed OpenDesign investigation comparing the official source and three
  community implementations, with public unauthenticated HTTP probe evidence.

## Checks actually run

All Go checks used `GOCACHE=/tmp/modelrouter-quota-go-cache`.

| Check | Result |
| --- | --- |
| `go run ./scripts/verify fast` | PASS on final source; all internal Go packages and 284 frozen TUI tests |
| `go run ./scripts/verify integration` | PASS, complete offline Core integration suite; 47.216s test runtime |
| `go test -race ./internal/quota ./internal/control ./internal/app -count=1` | PASS, all three complete package suites (app 288.746s) |
| Final CommandCode credits-403 regression plus `go test -race ./internal/quota -count=1` / `go vet ./internal/quota` | PASS after the narrowly scoped 403 interpretation fix |
| `bun run check` in apps/gui | PASS, 44 files / 907 tests |
| `bun run build` in apps/gui | PASS, production frontend bundle |
| `CARGO_TARGET_DIR=/tmp/modelrouter-quota-cargo-target cargo test` in apps/gui/src-tauri | PASS, 136 tests; 20.77s |
| Same target dir, `cargo clippy -- -D warnings` | PASS |
| `cargo fmt --check` in apps/gui/src-tauri | PASS |
| `git diff --check`, OpenAPI JSON parse and local documentation links | PASS |

Rust commands were executed by the scoped GUI implementer; original tool
sessions were 36782 (test), 69833 (clippy), formatting chunk d296c8. No invented
standalone Rust log is claimed. The full three-package race run began before the
last CommandCode 403 refinement; that refinement was separately rerun under quota
race and the final full fast entry. Frontend final verification includes the
no-subscription balance clarification.

The new running-Core integration test intercepts both official vendor origins
with synthetic responses, exercises saved managed credentials, cache reuse,
refresh throttling and key rotation, and checks for key leakage in reports.
It never dials a public provider. Baseline tests initially needed local socket
permission and fresh-worktree dependencies; restoring existing locked dependencies
and running offline tests with local-port access resolved these environment
issues. No dependency manifest or lockfile was changed.

## Review and corrections

An independent read-only reviewer inspected the complete working-tree changes,
including new untracked files, and ran focused quota/control/app race tests.
No Critical/Important finding remained. Both reported minor issues were fixed:
OpenAPI plan ID length is consistently 128, and CommandCode ready data with no
plan plus valid balances explicitly says that only account balances are shown.

Additional review regressions cover invalid OpenCode percentages, CommandCode
over-cap usage, subscription metadata failure retaining fresh balances,
credential rotation, canceled concurrent waiters and global query bounds.
CommandCode billing-credits HTTP 403 is an access/auth failure, not proof of no
subscription; OpenCode's documented Go entitlement interpretation stays separate.

## Verification boundaries

- Public probes used system curl with default TLS verification, no credentials,
  no redirects and GET only. They establish unauthenticated route behavior:
  [probe evidence](2026-10-27-quota-public-probes.json).
- No real provider key, official signed-in CLI session, paid model request or
  real account/workspace was used. Successful real-account responses and native
  installed-app acceptance remain untested, rather than inferred from fixtures.
- No default GUI launch, user config migration, application replacement,
  signing/notarization or publishing was performed.
- OpenDesign was researched, not implemented. Its broader control-key authority,
  account/workspace binding and unverified remote-revocation lifecycle remain
  material inputs to any future implementation.

## Subsequent user-authorized OpenDesign check

After the implementation verification, the user explicitly authorized testing
the existing OpenCode auth.json OpenDesign API entry. Its inference key produced
200 with 13 models on `/v1/models`; no key and an invalid synthetic key both
produced 401. The same real key produced 401 on control-plane workspace/current
and billing/summary, and 404 on inference `/v1/usage` and `/v1/me`. No model
generation, login, credential mutation or paid request occurred. This subsequent
check supersedes the earlier no-real-key boundary for OpenDesign research only;
OpenCode Go/CommandCode real-account acceptance remains untested. See section 10
of the OpenDesign report. The raw account response/key was not retained.

## Subsequent successful OpenDesign device flow

The user explicitly approved starting device authorization and then approved the
official page. The device request returned 201; token polling returned 200 with
control/runtime keys. Using only the control key, current-workspace, preflight,
workspace-wallet and billing-summary GETs all returned 200. The directory,
preflight and wallet member identities matched. Actual allowance values remain
in a private 0600 diagnostics record outside this repository. No model request
or OpenCode credential mutation occurred; the unused runtime key was removed
from temporary state. This supersedes the prior research-only limitation for
that authorized account; OpenDesign product/UI integration remains unimplemented.
See section 11 of the research report.
