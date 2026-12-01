# Config-driven endpoints — Task 0 baseline

## Scope and authority

User approved R0.3 and recommended Subagent-driven execution of T0 + A+B+C.
This dispatch performed **T0 only**: isolated worktree verification, approved-document
copy/status records, fresh SDD preparation, existing-runtime checks and old-source baseline.
No T1 production logic was written. No staging, commit, merge, push, release, new dependency
installation/download, live provider/DNS probe, real credential/state access or nested agents.
No old Slice1 ledger was read or adopted; its existing Bun binary was used only as a tool.

| Identity | Value |
|---|---|
| WORK_ROOT | `$HOME/Git/How/How/ModelRouter/model-router-config-driven-endpoints` |
| Branch | `feature/config-driven-endpoints` |
| SRC_HEAD / baseline source SHA | `d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0` |
| EVIDENCE_ROOT (ignored scratch) | `$HOME/Git/How/How/ModelRouter/model-router-config-driven-endpoints/.superpowers/sdd/2026-10-05-config-driven-endpoints-plan` |
| Env checkpoint | `EVIDENCE_ROOT/tools/env.sh` (source explicitly; no automatic cd/installation) |
| Public evidence | `docs/evidence/config-driven-endpoints/baseline.md` |

Actual host-clock UTC execution receipts start **2026-10-05T13:40:02Z**; approval/handoff
context uses 2026-10-06. Receipts retain the observed clock rather than rewriting dates.
The linked worktree has a different git-dir from git-common-dir and no superproject;
actual branch/HEAD match the approved values. Initial status was clean.

## Locked, existing tools and dependency reuse

- GO_BIN: `$HOME/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.25.0.darwin-arm64/bin/go`; actual `go version`: **go1.25.0 darwin/arm64**, exit 0.
- BUN_BIN / ROUTER_BUN: `$HOME/Git/How/How/ModelRouter/model-router-registry-readonly/.superpowers/sdd/2026-10-04-registry-readonly-slice-plan/tools/bun-install/node_modules/.bin/bun`; actual `--version`: **1.3.14**, exit 0.
- Existing TypeScript binary reports **5.9.2**, exit 0; existing `@types/bun` package is **1.3.14**.
- Process-local PATH prepends the two binary directories; `GOTOOLCHAIN=local`, `GOPROXY=off`. No auto toolchain/module download, global config or shellrc edits.
- New `node_modules` was absent before creation. After verifying the new root and existing dependency parent, native `ln -s` linked it to `$HOME/Git/How/How/ModelRouter/model-router/node_modules`. Commands only read/build/test using these dependencies; no package manager install/update ran.
- Before/after inventories cover 4152 dependency/lock file records including both worktrees' `bun.lock`, `package.json`, `go.mod`, `go.sum`. Contents match exactly; inventory digest: `12efeaff3a568dc4b51fae6a8adf8a90e0a4ce33bfe574f9b0c43caf67fb59ec`. Full inventories are new-scope `deps-before.json` / `deps-after.json`.
- The dependency symlink is visible as **untracked `node_modules`**: the existing `node_modules/` ignore pattern does not hide a symlink. It is intentionally excluded from the review diff and must never be staged. No main/shared git exclude or tracked ignore file was changed.

## Fresh baseline results

All commands ran from WORK_ROOT with the above environment. Each command has a separate
`logs/<label>.json` receipt with argv/cwd/start/time/real exit code and an unfiltered
`logs/<label>.log`; errors were not piped away or rewritten as PASS.

| Command (go resolves to GO_BIN) | Real exit | Result | Raw log |
|---|---:|---|---|
| `go run ./scripts/verify fast` | 0 | Go internal tests passed; Bun **222 pass / 0 fail**, 1495 assertions, 7 files | `logs/fast.log` |
| `go run ./scripts/verify integration` | 0 | Existing offline integration passed | `logs/integration.log` |
| `go run ./scripts/verify race` | 0 | Existing internal + integration race suites passed | `logs/race.log` |
| `go run ./scripts/verify platform` | 0 | Host Go platform checks passed; native artifact explicitly NOT_RUN | `logs/platform.log` |
| `./node_modules/.bin/tsc --noEmit --project tsconfig.json` | 0 | Full root typecheck passed, no excluded files | `logs/root-tsc.log` |
| `go vet ./...` | 0 | Passed | `logs/vet.log` |
| `go test ./... -count=1` | 0 | Full root Go suite passed; nested audit module not entered | `logs/full-go.log` |
| `go build -o "$OLD_ROUTER" ./cmd/router` | 0 | Old-source Core binary archived in this new scope | `logs/old-router.log` |
| `go test ./tests/platform -v -count=1` | 0 | Additional observed skip receipts, not a native package claim | `logs/platform-skips.log` |
| `go test ./internal/store -run 'Test.*Permission' -v -count=1` | 0 | Traversal-denial test passed; original 0500 test SKIP | `logs/permission-skips.log` |

These are **old baseline characterizations**, not feature RED/GREEN and not new configured
endpoint functionality, tool-cycle/restart/API2/schema003/native-package acceptance.

## Archived old Core

- OLD_ROUTER: `$HOME/Git/How/How/ModelRouter/model-router-config-driven-endpoints/.superpowers/sdd/2026-10-05-config-driven-endpoints-plan/bin/router-old-d5fe3fe`.
- Actual source HEAD: `d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0`; tracked production paths remained byte-identical to HEAD.
- Binary SHA-256: **`d4300150f2e074b1319d8d6468353abc75461d57fcfca421669745cfd80ca8fc`**.
- Output directory and absent binary verified first; no old archive/ledger or repository dist was overwritten. Keep this binary for T15; do not rebuild it from feature source.

## Observed SKIP / NOT_RUN

- Original `TestPermissionDeniedDoesNotModifyFile` (directory mode 0500): **SKIP**, `store_test.go:698`, “running with privileges that ignore a read-only directory”. Recorded only; no test/permission semantics were changed. `TestRegistryPermissionDeniedTraversalPreservesFile` passed.
- Native TUI packaging artifact absent: **NOT_RUN**, as reported by verify platform.
- `TestActualPackageSmoke`: **NOT_RUN/SKIP**; no `ROUTER_TEST_ARCHIVE` provided.
- `TestPowerShellSmokeCommandGates` and `TestPowerShellTUIRootRetention`: **NOT_RUN/SKIP**, pwsh unavailable.
- `TestPowerShellControlSelftestWorkingDirectory` and `TestPowerShellSmokeIndependentObserverCleanup`: **NOT_RUN/SKIP**, native Windows process semantics required.
- Native Linux/Windows packages, actual native artifact smoke, real OpenCode Harness compatibility, provider live/paid validation: **NOT_RUN**. Source-script checks are not native platform evidence.
- T1–T18 feature tests and all feature phase gates: **NOT_RUN**, not included in this dispatch.

## SDD preparation and handoff

Complete spec (592 lines) and plan (1123 lines) were read. Both were copied byte-identically
with apply_patch, then **only current status/approval records** were updated; settled design,
plan task bodies, Global Constraints and historical records remain unchanged.

Fresh workspace was created with the skill's `sdd-workspace` script; its `plan-path` marker
and ledger first line name `docs/superpowers/plans/2026-10-05-config-driven-endpoints-plan.md`.
The skill's `task-brief` script extracted `task-0-brief.md` (14 lines), which was read as
T0's requirement source. New ledger contains **19 self-consistency rows**, **171 task-pair
rows covering 36 shared surfaces**, contracts/findings and current progress; no prior ledger
was imported. T9 production constructor dependency is already fixed in approved R0.3.

**Ruling:** T14 prose `UsageToday.Generic` is a naming typo. Consume generated T9
`OpenAICompatible` Go / `openai_compatible` wire+TS field per spec §11 and plan §2.4;
do not add a Generic DTO/group. Cost if wrong: one bounded property rename, no scope/capacity
change. Controller must carry this ruling to T14.

Review package: new-scope `review-0.diff` includes **only the two new docs and this baseline
evidence** (untracked additions included), not production paths/dependencies/scratch.
Approval-only source-to-copy changes are separately recorded for review. Implementer report:
`task-0-report.md`. **Independent controller spec/quality review remains pending**;
ledger does not falsely mark Task 0 reviewed/complete. After that gate, next task is T1.
