# Slice 1 — Task 0 execution baseline & toolchain gate

Content-free evidence. No secret/key/reference values, no raw request/response bodies.

## Identifiers

| Field | Value |
|---|---|
| canonical_product_sha | `990f20a443da3a0f30b69d739aa122fa3bfd11ee` |
| execution_start_sha | `990f20a443da3a0f30b69d739aa122fa3bfd11ee` (matches canonical) |
| execution_branch | `feature/registry-readonly-slice-1` |
| execution_worktree | `$HOME/Git/How/How/ModelRouter/model-router-registry-readonly` |
| main repo (unchanged) | `$HOME/Git/How/How/ModelRouter/model-router` |
| SDD workspace / scratch | `<worktree>/.superpowers/sdd/2026-10-04-registry-readonly-slice-plan` (git-ignored) |

## Worktree / index status at execution start

`git status --short --branch` with the two approved docs copied into the branch:

```
## feature/registry-readonly-slice-1
?? docs/superpowers/plans/2026-10-04-registry-readonly-slice-plan.md
?? docs/superpowers/specs/2026-10-04-modular-provider-model-endpoint-design.md
```

- `git diff --name-status` and `git diff --cached --name-status`: empty (nothing staged; no tracked modifications).
- `git diff 990f20a... -- internal apps api configs scripts go.mod go.sum package.json bun.lock tsconfig.json`: empty (exit 0). No product/tooling delta.
- Raw: `.superpowers/sdd/2026-10-04-registry-readonly-slice-plan/baseline-runs/refs.txt`.

## Approved document deltas

Both approved docs were copied byte-for-byte from the main repo, then only their authorization/status records were edited (design text untouched).

| Doc | Source sha256 (main repo) | Worktree sha256 (after authorization update) |
|---|---|---|
| `docs/superpowers/plans/2026-10-04-registry-readonly-slice-plan.md` | `04a58d355a31e6bb1eb33bc5fc63f4ba5e3fae3d7aec71b6d307cd95cf037ddd` | `36bce1681b8fb80fad0377aacc0b00cdb664501b846f576bb46e1c8cc6f21cfe` |
| `docs/superpowers/specs/2026-10-04-modular-provider-model-endpoint-design.md` | `ba68e3ad2b81cbf19a521c5c82b7a5683642906261435e05af063a61283f9cfc` | `007db9d57c2102ec9e37037dfa70e6bca31635c0776d5df1b0de6accc810a0dc` |

Authorization-only delta diff: `.superpowers/sdd/2026-10-04-registry-readonly-slice-plan/baseline-runs/authorization-doc-delta.diff`. It changes only the plan Status line, the plan closing paragraph, and the spec authorization/§13.1 approval records. No design constraint changed.

## Toolchain (actual, measured)

| Tool | Path | Version | Note |
|---|---|---|---|
| Go (selected) | `$HOME/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.25.0.darwin-arm64/bin/go` | `go1.25.0 darwin/arm64` | `GOTOOLCHAIN=local`; `go env GOROOT` = same toolchain dir. Meets `go 1.25.0`. |
| Go (PATH launcher, rejected) | `/opt/homebrew/bin/go` | `go1.24.5` | Not used; would fail the >=1.25.0 gate. |
| Bun (selected) | `<worktree>/.superpowers/sdd/2026-10-04-registry-readonly-slice-plan/tools/bun-install/node_modules/.bin/bun` | `1.3.14` | Installed locally via `npm install --prefix <workspace>/tools/bun-install --no-save bun@1.3.14` (local only; no global change). Exposed as `ROUTER_BUN`. |
| TypeScript | `<worktree>/node_modules/.bin/tsc` | `Version 5.9.2` | From locked deps. |
| Bun deps | `bun install --frozen-lockfile` (Bun 1.3.14) | 107 packages installed | `bun.lock`/`package.json` unchanged. |

Env helper used for every baseline command: `.superpowers/sdd/2026-10-04-registry-readonly-slice-plan/tools/env.sh` (PATH + `GOTOOLCHAIN=local` + `ROUTER_BUN`; no `go env -w`, no user config change).

## Commands & results (all commands run; raw logs in `baseline-runs/`)

| # | Command | Exit | Result | Log |
|---|---|---|---|---|
| 1 | `go run ./scripts/verify fast` | 0 | PASS go-internal (all internal pkgs ok); PASS bun-tui (Bun 1.3.14, 192 pass / 0 fail) | `baseline-runs/01-verify-fast.log` |
| 2 | `go run ./scripts/verify integration` | 0 | PASS go-integration (`tests/integration` ok) | `baseline-runs/02-verify-integration.log` |
| 3 | `go run ./scripts/verify race` | 0 | PASS go-race-internal (56.62s) + go-race-integration; race supported (darwin/arm64) | `baseline-runs/03-verify-race.log` |
| 4 | `go run ./scripts/verify platform` | 0 | PASS go-platform; `NOT_RUN native-tui-package` (optional: native TUI artifact absent, owned by T17) | `baseline-runs/04-verify-platform.log` |
| 5 | `go test ./... -count=1` | 0 | all packages ok | `baseline-runs/05-go-test-all.log` |
| 6 | `go vet ./...` | 0 | clean | `baseline-runs/06-go-vet.log` |
| 7 | `./node_modules/.bin/tsc --noEmit --project tsconfig.json` | **2** | **1 pre-existing error** (see below) | `baseline-runs/07-tsc.log` |

### Baseline failure (reported, not fixed)

```
scripts/build-probe.ts(44,3): error TS2353: Object literal may only specify known properties,
and 'compile' does not exist in type 'BuildConfig'.
```

- `scripts/build-probe.ts` is tracked and unmodified (`git diff` clean); it uses `Bun.build({ ..., compile: {...} })`.
- `@types/bun@1.2.20` (the locked version declared in the plan/spec) does not declare `compile` on `BuildConfig`.
- Corroborated on the untouched canonical main repo at the same SHA with the same `@types/bun@1.2.20`: identical error, tsc exit 2. This is a pre-existing baseline defect, not introduced by this task or the local toolchain.
- Per instruction, it is NOT fixed here (changing `@types/bun` would alter the lock; only the controller may rule on remediation). T1 must not start until the controller adjudicates this gate.

## Saved old (pre-slice) binary

- Path: `dist/slice-1-checks/router-v1` (fresh private path; no pre-existing artifact to overwrite).
- Build: `CGO_ENABLED=0 go build -o dist/slice-1-checks/router-v1 ./cmd/router` (exit 0), built from execution_start_sha `990f20a...`.
- sha256: `806fe240f3f0737fe3be7b8f77b7f842d6941eff7c80df0d44316fe7ba719a02` (size 16481122 bytes).
- `router-v1 version` -> `local-llm-router dev commit=none built=unknown` (dev identity; no ldflags).
- `router-v1.sha256` sidecar written next to it.
- `dist/` is git-ignored; the worktree had no `dist/` before this build.

## Real v1 fixture (schema 001 only, synthetic rows)

Built with the canonical HEAD store code (no registry) in a private temp dir; no user DB/secret copied.

- Fixture builder: `.superpowers/.../tools/v1fixture/main.go` (scratch, git-ignored).
- Location: `.superpowers/.../fixtures/v1/router.db`.
- `schema_version=1`; tables `[request_records schema_migrations session_bindings]` (exactly the v1 three-table surface).
- Synthetic rows: 1 `session_bindings` row (session hash `v1-fixture-session-hash-0001`, target `opencode-go`, generation 1), 1 `request_records` row (`v1-fixture-request-0001`, status `inflight`).
- Pre-checkpoint (live-WAL) checksums: `baseline-runs/v1-fixture-precheckpoint.sha256`.
- Post-shutdown single-file state: `wal_checkpoint(TRUNCATE)` then `journal_mode=DELETE`; final sha256 `9187ed62d53795c3f9f3d7588e7f8a33b4c856e96e5fcc93ce69249e9cb43751` (`baseline-runs/v1-fixture-final.sha256`), size 40960 bytes.

## NOT_RUN / deferred

- `NOT_RUN native-tui-package`: native TUI packaging artifact absent (owned by T17); platform entry still OK.
- Old-binary-refuses-002 and migration/recovery drills: deferred to T2 (produces 002 + fixture code) and T8 (runs old binary against upgraded 002). Not run now; not claimed as PASS.

## Gate decision

- Version gate READY: Go 1.25.0 (cached binary, `GOTOOLCHAIN=local`), Bun exactly 1.3.14 (local), TypeScript exactly 5.9.2.
- Go/Bun baseline: all `verify` entries, `go test ./...`, and `go vet ./...` PASS.
- Root TS baseline: 1 pre-existing error (`scripts/build-probe.ts`, TS2353), reproduced on canonical main. Baseline is therefore **not fully green**; per plan Task 0 "基础验证未通过则 STOP T1". Controller adjudication required before T1.

## Authorized T0 dependency follow-up (2026-10-05)

The sections above retain the original baseline facts. The user subsequently authorized a dependency-only fix, without production logic changes, casts/suppressions, or tsconfig relaxation.

- Root tsc reproduced TS2353 before editing (exit 2).
- Updated only `@types/bun` and its required `bun-types` dependency from 1.2.20 to 1.3.14. Bun runtime remains 1.3.14, TS 5.9.2, OpenTUI core/solid 0.5.11, Solid 1.9.15. Lock also prunes `@types/react@19.3.0`, since the new bun-types no longer declares that peer; no other package version changes.
- TS2353 is eliminated, but root tsc now fails with TS2322 at `scripts/build-probe.ts(44,14)`: `string` is not assignable to `CompileTarget | undefined`. Existing `hostTarget(): string` and `process.env.PROBE_TARGET` produce an unconstrained string; the new official types require a finite target union. No source/config workaround was applied.
- Fresh `bun install --frozen-lockfile`: exit 0, no changes. `go run ./scripts/verify fast`: exit 0, 192 Bun tests pass / 0 fail. `go test ./... -count=1`: exit 0. `go vet ./...`: exit 0. Root tsc: exit 2 (TS2322). Integration/race/platform verify entries were not rerun in this bounded follow-up; their original passes above remain historical evidence.
- **BLOCKED, not GREEN; T1 not started.** Minimum escalation: authorize a separate bounded build-probe target validation/narrowing fix (no cast), or provide an approved dependency-only alternative whose declarations accept the existing string target. Exact-matching 1.3.14 types cannot make the current source green as-is.
- Raw logs: `.superpowers/sdd/2026-10-04-registry-readonly-slice-plan/baseline-runs/dependency-fix-*.log`. Detailed report: scratch `task-0-dependency-fix-report.md`. API evidence: [bun-compile-types.md](bun-compile-types.md). Review package: scratch `review-0-dependency.diff`.

## Authorized bounded probe-target recovery (2026-10-05)

Historical failures above are retained, not overwritten. Controller authorized minimal typed target validation/narrowing with negative-input tests, without casts, suppressions or tsconfig relaxation.

- Inspected installed `bun-types/bun.d.ts:2594–2606`: `Bun.Build.CompileTarget` has 41 literal members including aarch64 aliases, SIMD and Linux libc variants. Pure `scripts/probe-target.ts` performs exact literal membership lookup and returns the official type; `build-probe.ts` uses it before `Bun.build`. Supported explicit targets and the existing host defaults (including win32 → windows) are unchanged. Unsupported input throws only `Unsupported probe compile target`, never the input value.
- RED: negative helper test failed because the old selection returned unsupported input; root tsc reproduced TS2322. GREEN: 3 helper tests / 55 assertions pass, covering all 41 official members, host defaults, overrides and safe rejection. First post-fix tsc attempt caught test assertion generic typing (TS2769); reversed equality assertion operands without casts, then root tsc passed, including a final post-install/suite run.
- Fresh frozen install: exit 0, 106 installs / 114 packages, no changes. `go run ./scripts/verify fast`: exit 0, 192 Bun tests / 0 fail plus Go internal pass. `go test ./... -count=1`: exit 0. `go vet ./...`: exit 0. Full `bun test --preload @opentui/solid/preload`: exit 0, 195 tests / 0 fail, 942 assertions. Root `tsc --noEmit --project tsconfig.json`: **exit 0**.
- **Root TS gate recovered GREEN.** T0 independent combined review remains pending; no T1 work performed by this implementer. No real probe compilation, probe execution or paid upstream network call. Router, build-tui, tsconfig and runtime versions unchanged. Existing build-tui cast/comment was inspected but not extended or changed in this bounded repair.
- Raw logs: scratch `baseline-runs/probe-fix-*.log` (including the failed TS2769 attempt). Report: `task-0-probe-fix-report.md`. Current cumulative docs/dependency/probe diff: `review-0-combined.diff`. No staging, commit, push or merge.
