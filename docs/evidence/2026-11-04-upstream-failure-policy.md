# Upstream failure policy and capabilities v2 — current evidence

Status: **READY_FOR_PR_WITH_ACCEPTED_FAST_RISK / unreleased / not installed.**
The implementation and its tests are complete, independently code-reviewed and
committed for landing. On the tested landing commit, full `verify race` and
`verify integration`, the GUI build/types and the native checks pass, but the full
`verify fast` entry is **mixed at one source SHA**: exit 0, then exit 1 on the
untouched `internal/supervisor` package. Two bounded quiet-host windows found no
low-load window and no further Go test was started; on 2026-11-06 the user
explicitly accepted that unresolved fast risk for PR preparation. The PR had not
been created when this was written and GitHub CI had not run; merge remains the
user's decision. Nothing is installed, packaged, signed, notarized, migrated into
user state or published. This report records only what was actually run on the
named sources; historical package/installation/live results are not reused.

## 1. Source identity

- **Current source for this landing:** branch `feat/upstream-failure-policy`,
  based on `origin/main` `7e22411d99e473649f8ad6a29b08ec23f7eac0a6`, at tested
  commit **`74c804f9569b03d788c7a5f4fd42aab4917ea8d0`** (tree
  `580ddbd1323defa43c4862ffaa2ab25e82a438b0`, ahead 1 / behind 0). The working
  tree was clean before this documentation-only closeout. No source, test, API,
  README, schema, package, lock, `go.mod` or `go.sum` file was changed by it.
- **Historical source for the 2026-11-04 runs in §4 and §8 (retained, not
  current):** the isolated linked worktree `failure-policy-design`, detached HEAD
  `729a4fec261e819ac748af80c066dd77aac8c456`; the implementation and its test
  edits were uncommitted. That `VALIDATION_BLOCKED` uncommitted checkout is
  historical and is **not** the source identity of this landing.
- The 47 changed/untracked non-ignored files (34 tracked modified + 13 new) were
  carried byte-identically into the landing commit. The historical pre-commit
  47-file snapshot aggregate was
  `1af8b2f9e8066479d3cd9b94116845fcb57b2c39dfb5221d7bfb35b003f9c3bf`; the
  carried commit manifest aggregate is
  **`f84f39cf2fa8c858b20078a3e3fd86dc5b4dfbfb4157e001fe739c1857c49a32`**.
  Both manifests and the empty comparison diff are retained in the ignored
  landing workspace. The 22 evidence rows below were rechecked against the
  committed tree and all 22 match.
- `git diff --check`: empty (exit 0) before this closeout. The closeout's own
  check is recorded in §4.3/§8.
- `internal/supervisor` and `apps/gui/src-tauri/src/lifecycle_probe` have no
  change between the base and `74c804f`. No failure recorded below is in a source
  file changed by this feature.

Code hashes at this report (SHA-256, committed tree `74c804f`):

| File | SHA-256 |
| --- | --- |
| `internal/upstream/failure.go` | `c5bf26b0bdeb9f107e948cc89b73ed7dd659ee20cee68fadac196d9d0f537e7c` |
| `internal/upstream/failure_test.go` | `b3633dd9b220f232f7ca3c05d6e35dbc7d86013520a5ebe1ce1a94e01b692fdd` |
| `internal/health/policy.go` | `9fd38bb16220f5e1dd811b580f8e057f38b5c414b6df60d9c03b44b9097d7e6d` |
| `internal/health/tracker.go` | `7b74bbc59aed60cbf71434934c17421f1932ac5dbc4ae407cad279288d0443ef` |
| `internal/health/recovery_test.go` | `9a5735fd00b19df9062c8f20fa3764c27b20dff7bc7ec823ecc792c4da31e66b` |
| `internal/app/failover_dispatch.go` | `df2b8cee687edb55875c8b12ac552a7daa478030849966ed33216e5e4a1fd064` |
| `internal/app/failure_policy_test.go` | `0a432c6e16c47fc29ad0d0f1f8e719ae6689fb2bc9025d3bca0585ce7b388657` |
| `internal/app/health_observation.go` | `5e7acc7185eec6d5c20911144b72968f0a8d823b82c87248998faf285b416ef5` |
| `internal/app/dispatch.go` | `e1c1c11954e79590859eecb8f9c0c0c1717dfd039ccecf28ad972cf0e9e553a0` |
| `internal/gateway/relay.go` | `46d7f9a2ccab6b25d28561bfafe49e883d769ac659b78313d0e54c24ebb7caca` |
| `internal/session/failover.go` | `ab0da6c0eaf79923b8d71ab78db41801e1118e01da094834fd98479a85b0925b` |
| `internal/control/failover.go` | `88b4518053997164461833571b251640963ff2319b9b3070e7ce5b0394b465d0` |
| `tests/integration/failure_policy_test.go` (new) | `aa5b97409ade3cbb5af6e546277e6ecb08c38984569c6a475967b69a36b90dd7` |
| `tests/integration/failover_test.go` | `e9568aef9138687699d224f0b903b4b5d881bd2617e009dc2fffc5b7e5cc621a` |
| `tests/integration/hot_switch_test.go` | `cae7a12ce17ade6d1196aa9e8a32e3094c3ace4711b57ebc493d0e9b68f64729` |
| `apps/gui/src/control/failover-client.ts` | `3cc21f90a1508f28c9a2f56a7c949f1000407ad78c86465bb0806377e2274c62` |
| `apps/gui/src/components/FailoverEditor.vue` | `73ea0f5cb2807b0fbfcfd2ac5023a5b1c7b5a186c5682ac0158cc690aa259b94` |
| `apps/gui/tests/failover.test.ts` | `16b1b3a442827b4e0a369030b8199339846a30b433c8c970e314f38cde54f7ff` |
| `apps/gui/tests/model-compatible-routing.test.ts` | `922dcee3848acc1c72ff04f88d33ebb1903a529aa1aabd0d38d1f05a908201cd` |
| `apps/gui/tests/tauri-fetch.test.ts` | `d8ebab737d4925f698a0f496e282658a5479f3e5713fc60a6ac557694c1e62b5` |
| `apps/gui/tests/capability-fixture.ts` (new) | `86bc629f79f830ae49b4b94670f5f5c2785992cdc629d8cf5554f8d664f0b15f` |
| `apps/gui/src-tauri/src/control/tests.rs` | `66c59070ab7668f3424cd13a5ee18b740d0f976b97ab81c05fb397cd820dcb1a` |

The evidence file's own hash is deliberately not part of any manifest row above;
it exists only as a file in the working tree and is not part of the tested
source identity.

## 2. Documentation files changed by this closeout

Documentation-only. No production code, test, verification script, schema,
dependency, package or lock file was touched, and no `DATA RACE`-hiding or
retry-to-green change was made.

- `docs/evidence/2026-11-04-upstream-failure-policy.md` (this file): current
  status, landing source identity, landing revalidation, historical-run labels,
  remaining limits and the accepted fast risk.
- `docs/superpowers/plans/2026-11-04-upstream-failure-policy.md`: Task 5 Step 4
  execution closed by the explicit user-approved landing exception (not an
  all-PASS result) and Step 6 updated to review/delivery-prep complete with PR
  pending. No technical requirement was changed and the old 729 failure history
  is retained.
- `docs/superpowers/specs/2026-11-04-upstream-failure-policy-design.md`: status
  line only (`READY_FOR_PR_WITH_ACCEPTED_FAST_RISK`); no technical text changed
  and the earlier written-design approval is not re-opened.
- `docs/release-notes.md`: the old blocked status paragraph updated to the same
  landing status; no technical feature text changed.
- `README.md`, `api/README.md`, `apps/gui/README.md`: **unchanged by this
  closeout**; their upgrade wording already matches the approved behaviour.

Validation and review reports for this task live in the ignored workspace
`.superpowers/sdd/2026-11-04-upstream-failure-policy/`; they are process
evidence for this checkout, not published documentation.

## 3. Toolchain and environment

- Toolchain actually used (start and end identical): Go `go1.27.1 darwin/arm64`,
  Bun `1.4.2`, Node `v25.9.0`, Cargo `1.91.1 (ea2d97820 2025-10-10)`, rustc
  `1.91.1 (ed61e7d7e 2025-11-07)`, rustfmt `1.8.0-stable`. No toolchain,
  dependency or package installation; no network access. The landing runs in
  §4.3 used the same versions and the same copied `go-env.sh` plus the
  `cargo-env.sh` wrapper, each with a fresh `/private/tmp/fpl.XXXXXX` root.
- Every entry used the saved runner scripts, a fresh short non-symlink exclusive
  root from `mktemp -d /private/tmp/fpg.XXXXXX`, mode 700, `umask 022`, and
  `env -i` so no host secrets, provider keys or user configuration were
  inherited.
- **Absolute-environment note:** the saved runner resolves `PATH`, `GOPATH`,
  `GOMODCACHE`, `GOCACHE`, `CARGO_HOME` and `RUSTUP_HOME` from the invoking host
  `HOME` — i.e. the sanctioned shared user caches — while `HOME`, `TMPDIR`,
  `XDG_CONFIG_HOME`, `XDG_STATE_HOME`, `XDG_CACHE_HOME` and
  `SUPERVISOR_TEST_OWNERSHIP_DIR` point inside the per-run root. The `$HOME`
  template in the saved scripts therefore denotes the host caches, **not** the
  temporary `HOME`. The resolved absolute values are recorded verbatim in
  `logs-task5-go-validation/env-resolved.txt` and its `.root` file; each entry's
  own root is in the matching `*.log.root`. Nothing here re-labels the temporary
  `HOME` as a cache root.
- Go ran with `GOTOOLCHAIN=local`, `GOPROXY=off`, `GOSUMDB=off`; Cargo with
  `CARGO_NET_OFFLINE=true`. Tests used local fakes/`httptest` and the existing
  in-tree `node_modules`/module caches.

### 3.1 Environment mistakes found and corrected (retained history)

These are recorded rather than hidden, because the earlier failures were caused
by the harness invocation, not by the feature:

1. **First native round:** a temporary isolated `HOME`/`TMPDIR` without the
   shared Go module/build caches. The Rust coordination-process fixture compiles
   the real Go router offline, so `go build` failed with
   `module lookup disabled by GOPROXY=off` and two `cargo test` cases panicked
   (`go build 0.3.0 failed`). A paired repro (same command, only cache variables
   added) isolated the environment as the sole difference; the corrected run is
   the authoritative 396-pass result in §4.
2. **Earlier supervisor rounds:** `SUPERVISOR_TEST_OWNERSHIP_DIR` and the XDG
   variables were absent, so the supervisor ledger stayed empty and produced
   `missing owned creation record` / `core_identity_unverified` style failures.
   A preserved runner script did not set them despite a report claiming a
   "corrected environment". That description is corrected here; the final
   Go entries in §4 include all of `HOME`, `TMPDIR`, the XDG trio and
   `SUPERVISOR_TEST_OWNERSHIP_DIR`.

## 4. Task 5 Step 4 — historical 729 validation, executed with a blocked result

**This section is retained history for the uncommitted `729a4fe` source; it is
not the current landing result.** Ordered full entries, saved runner, per-run
roots and logs (all commands from the worktree root; exit status captured with
`pipefail`/`PIPESTATUS`):

| # | entry | exit | wall | raw result | log |
| --- | --- | --- | --- | --- | --- |
| 1 | `go run ./scripts/verify fast` | **1** | 7m48s | `go-internal` FAIL in the untouched `internal/supervisor` package (453.526s); `bun-tui` step **NOT_RUN** because `verify` stops at the first failed step | `logs-task5-go-validation/fast.log` |
| 1d | same `fast` command, diagnostic rerun | **1** | 10m09s | same single failing package, different timing-sensitive tests (600.270s); `bun-tui` again NOT_RUN; retained as a rerun, **not** a substitute for the red entry | `.../fast-rerun.log` |
| 2 | `go run ./scripts/verify integration` | **0** | 1m39s | `go-integration` PASS 1m31.924s, `go-compatibility` PASS 6.907s; 2/2 packages, 0 FAIL, 0 SKIP | `.../integration.log` |
| 3 | `go run ./scripts/verify race` | **1** | 47m28s | `go-race-snapshot-capacity` PASS 1m52.685s; `go-race-internal` FAIL 45m34.683s (28 `ok` packages, 1 `[no test files]`, 1 FAIL); `go-race-integration` step **NOT_RUN** | `.../race.log` |

Both `fast` runs are kept. The first `fast` run failed
`TestManualRestartCheckErrorAbortsContinuation`; the rerun failed
`TestActualCoreParentLossStreamAndRootOwnership/parent_normal`,
`TestManualRestartFreezesProofAtEveryEffectBoundary/postexit/config`, and hit the
default 10-minute package timeout in `TestAttachedReadyCoreUsesUniqueHeartbeat`.
The `race` run failed
`TestIncrement3Fix1ActivationOwnersShareRemainingPrivateBudget/restore/earlier_caller`
(`activation owner not reached: calls=0 before=0 err=fixture instrumentation aborted`).

Important qualifiers, stated exactly:

- **Zero `DATA RACE` reports were emitted. That is not a pass.** The entry exited
  1 on timing/liveness failures and the race-integration step never ran inside
  the entry.
- The failing package has no tracked or untracked change in this worktree. No
  source was edited to make any of these tests pass.
- Focused and full-package diagnostics on the same unchanged source passed in
  fresh isolated roots: the two named failing tests individually
  (`TestManualRestartCheckErrorAbortsContinuation` PASS 3.380s,
  `TestIncrement3Fix1ActivationOwnersShareRemainingPrivateBudget` PASS 7.314s
  under `-race`), and the whole non-race `internal/supervisor` package
  (PASS 268.567s). The full `-race` package run still failed (598.216s) on three
  different timing/reaping tests, so the suite is timing-sensitive under this
  host's load.
- Host state during the runs was heavily loaded (load averages ~8–13 on 10 cores,
  with a separately owned supervisor race suite running concurrently and a user
  GUI/Core at high CPU; none of those processes were stopped).
- **Therefore this evidence does not prove the red gate is environmental.** What
  is established: an unchanged supervisor test harness, focused PASS, full-entry
  FAIL under a loaded host. What is missing: a quiet-host full `fast` + `race`
  PASS comparison. The suspected cause is host load/CPU-process-table contention;
  the failure is not attributed to the feature, but it is also not exonerated.
  The historical `729a4fe` gate remains red.

### 4.1 The two steps the historical failed entries never reached

Because `verify` breaks at the first failed step, two steps were NOT_RUN inside
the historical 729 entries. They were later executed manually, exactly as the
entries run them:

| step | exact command | exit | result | log |
| --- | --- | --- | --- | --- |
| fast-entry `bun-tui` | `bun test --preload @opentui/solid/preload apps/tui` | **0** | **284 pass / 0 fail**, 25,966 `expect()` calls, 13 files | `logs-task5-skipped-steps-validation/bun-tui-final.log` |
| race-entry `go-race-integration` | `go test -race ./tests/integration -count=1` | **0** | `ok local-llm-router/tests/integration 238.514s`; 0 `DATA RACE` | `.../go-race-integration.log` |

These are individual-step results only. They close the two NOT_RUN gaps as
supplementary evidence and **do not** convert `verify fast` or `verify race` into
PASS. `apps/tui` was not modified.

### 4.2 Historical 729 GUI, root TypeScript and native Rust

| check | command | exit | result |
| --- | --- | --- | --- |
| GUI types + unit tests | `cd apps/gui && bun run check` | 0 | `vue-tsc` clean; **94 files / 1655 tests passed**, 0 failed, 0 skipped |
| GUI production build | `cd apps/gui && bun run build` | 0 | 230 modules; built in 484 ms; known retained warning: chunk > 500 kB (`index-DMUwNt1d.js` 695.52 kB / gzip 225.25 kB) |
| root TypeScript | `bun x tsc --noEmit` | 0 | empty output; local `typescript@5.9.2`, no download |
| native tests | `cd apps/gui/src-tauri && cargo test -- --test-threads=1` | 0 | **397 tests: 396 passed / 0 failed / 1 ignored** (237.30s), 0 compiler warnings |
| native clippy | `cargo clippy -- -D warnings` | 0 | 0 warnings, 0 errors |
| whole-crate format | `cargo fmt --check` | **1** | baseline drift in exactly two **untouched** `lifecycle_probe` files (`coordinator.rs`, `fixed_stdio.rs`) |
| touched Rust format | `rustfmt --check --edition 2021 apps/gui/src-tauri/src/control/tests.rs` | 0 | empty diff |

The single ignored native test is
`lifecycle_probe::tests::actual_compiled_artifacts_match_native_mode_reader`
("requires separately compiled private Go artifacts; static reads only") — a
pre-existing explicit gate. The whole-crate format failure was not fixed and no
unrelated file was reformatted.

Run ordering, stated precisely: the GUI `check`/`build`/root-TypeScript results
come from the independent run made **before** the consolidated fix wave; that wave
changed only Go production/test files (`internal/health/tracker.go`,
`internal/app/failover_dispatch.go` and Go tests), so the GUI sources and the one
touched Rust file are byte-identical to the hashes in §1 (UI files untouched by
the fix). The native `cargo test`/`clippy`/`fmt`/rustfmt results were produced in
a **separate later run on the post-fix tree** with the same file hashes. Neither
ordering gap changes the blocked historical Go gate.

### 4.3 Landing revalidation on the committed branch (2026-11-05)

This is the current landing result for commit
`74c804f9569b03d788c7a5f4fd42aab4917ea8d0` on base
`7e22411d99e473649f8ad6a29b08ec23f7eac0a6`. Every command used the copied
`saved runner scripts` with its own fresh root, and `exit` is the command's real
exit. `load` is the `uptime` 1/5/15-minute average immediately before → after on
the 10-logical-CPU host. The host `uptime` was `up 10 days` at every measurement;
each matching `.meta` file retains the raw before/after `uptime` line and run
root. All logs are retained in the ignored
`.superpowers/sdd/2026-11-05-failure-policy-landing/` workspace.

| command | start UTC | exit | wall | load before → after | result / log |
| --- | --- | --- | --- | --- | --- |
| `go run ./scripts/verify fast` (earlier run, same SHA) | 07:02:13Z | **0** | 403s | 11.29/14.26/12.53 → 9.78/12.50/12.66 | PASS: `go-internal` 6m31.471s incl. `internal/supervisor` 376.086s; `bun-tui` 284 pass / 0 fail; `go-fast.log` |
| `go run ./scripts/verify fast` (independent rerun, same SHA) | 08:34:22Z | **1** | 382s | 72.08/54.65/38.60 → 37.03/47.64/41.64 | FAIL: only `internal/supervisor` `TestActualCoreParentLossStreamAndRootOwnership/parent_abnormal` (`executable_match=false`); `bun-tui` NOT_RUN; `go-internal` 6m21.811s, supervisor 373.757s; `go-fast-confirm.log` |
| `go run ./scripts/verify integration` | 07:11:01Z | **0** | 105s | 22.09/16.41/14.17 → 44.77/25.46/17.92 | `go-integration` PASS 92.648s, `go-compatibility` PASS 7.180s; `go-integration.log` |
| `go run ./scripts/verify race` | 07:12:58Z | **0** | 4076s | 46.81/26.95/18.58 → 22.72/20.35/20.84 | PASS: snapshot 2m54.749s; internal 59m15.118s (28 `ok` + 1 `[no test files]`, incl. supervisor 541.808s); integration 5m45.75s; zero `DATA RACE`; `go-race.log` |
| `bun test --preload @opentui/solid/preload apps/tui` | 08:41:10Z | **0** | 23s | 38.44/47.13/41.63 → 42.57/47.53/41.90 | 284 pass / 0 fail, 25,966 `expect()`, 13 files; `fast-bun-tui.log` |
| `go test $(go list ./internal/... \| grep -v '/internal/supervisor$') -count=1` | 08:41:37Z | **0** | 250s | 42.44/47.42/41.90 → 25.62/36.06/38.25 | 27 `ok`, 0 FAIL; `fast-nonsupervisor.log` |
| pure base `go test ./internal/supervisor -count=1` in `/private/tmp/fpl-main-base` | 08:46:00Z | **0** | 276s | 24.67/35.34/37.95 → 53.23/45.30/41.93 | `ok internal/supervisor 270.649s` at `7e22411`; `base-supervisor.log` |
| branch owning package `go test ./internal/supervisor -count=1` | 08:51:41Z | **0** | 266s | 51.41/46.55/42.66 → 36.36/40.12/40.71 | `ok internal/supervisor 264.080s` at `74c804f`; `branch-supervisor-diagnostic.log` |
| `cd apps/gui && bun run check` | 08:21:29Z | **0** | 214s | 23.24/20.76/20.97 → 33.98/27.10/23.56 | `vue-tsc` clean; 94 files / **1655 tests passed**, 0 failed; `gui-check.log` |
| `cd apps/gui && bun run build` | 08:25:12Z | **0** | 14s | 32.27/26.95/23.55 → 34.80/27.73/23.88 | 230 modules; retained chunk-size warning (`index-DMUwNt1d.js` 695.52 kB / gzip 225.25 kB); `gui-build.log` |
| `bun x tsc --noEmit` | 08:25:34Z | **0** | 3s | 43.16/29.74/24.64 → unchanged | empty output; `root-tsc.log` |
| `cd apps/gui/src-tauri && cargo test -- --test-threads=1` | 08:25:41Z | **0** | 361s | 41.14/29.54/24.60 → 41.82/37.04/29.99 | **396 passed / 0 failed / 1 ignored** (251.86s), 0 compiler warnings; `cargo-test.log` |
| `cd apps/gui/src-tauri && cargo clippy -- -D warnings` | 08:32:00Z | **0** | 75s | 51.19/39.49/31.03 → 79.11/50.85/36.06 | 0 warnings, 0 errors; `cargo-clippy.log` |
| `cd apps/gui/src-tauri && cargo fmt --check` | 08:33:21Z | **1** | 2s | 79.18/51.33/36.31 → unchanged | exactly the two untouched baseline `lifecycle_probe` files (`coordinator.rs`, `fixed_stdio.rs`); nothing reformatted; `cargo-fmt.log` |

Judgment, stated precisely:

- **The two full `fast` results at the same SHA are mixed and both are kept.**
  This is not a selective green result and the failing rerun is not discarded.
  The independent rerun failed only in the untouched `internal/supervisor`
  package at load 72.08; the earlier same-SHA run had passed the whole entry at
  load 11.29. The pure-base supervisor run and the branch's own supervisor run
  both passed standalone (load 24.67 and 51.41 respectively). That is
  **non-reproduction in isolation, not a shared-baseline proof and not a feature
  attribution**. The literal Step 4.6 branch-only-supervisor condition was
  triggered by the red entry plus pure-base PASS, so the full `fast` result
  remains **undetermined**.
- **The full `race` result at `74c804f` replaces the current race state:** it
  passed all internal packages (including `internal/supervisor`) and the race
  integration step with zero `DATA RACE`. The historical `729a4fe` race FAIL in
  §4 is retained and is not current.
- **The user accepted the unresolved fast risk on 2026-11-06 for PR preparation
  only.** That is an explicit landing exception to the earlier Step 4.6 stop; it
  does not turn the entry into PASS, does not prove a shared supervisor baseline,
  does not waive GitHub CI, and does not authorize merge or any delivery/install
  claim.
- The four documentation files in §2 are the only files changed by this
  closeout. The other 43 carried files and all 22 evidence-table hashes are
  unchanged. The source commit is `74c804f`; the documentation commit, push, PR
  creation and GitHub CI were still pending when this was written.

### 4.4 Quiet-window retest outcome — no Go test invoked

Two bounded waits used the unchanged criterion `load1 <= 10` on 10 logical CPUs
for three consecutive 30-second samples:

| wait | local window | elapsed | samples / qualifying | load1 | result |
| --- | --- | --- | --- | --- | --- |
| first | 2026-11-05 22:27:31–22:57:05 | 1774s | 60 / 0 | 24.72–51.58, mean 37.63 | **WAIT_TIMEOUT**; `quiet-window.log` |
| resumed | 2026-11-05 23:40:16 – 2026-11-06 00:10:16 | 1800s | 61 / 0 | 17.36–71.18, mean 38.02 | **WAIT_TIMEOUT**; `quiet-window-resume.log` |

No `go run ./scripts/verify fast`, `go-env.sh` invocation, fresh run root, fast
log or baseline worktree was created for either wait. The single authorized extra
fast attempt remained **unconsumed**, and no further local retest was run after
the user cancelled the low-load waiting. The host was not labelled quiet, the
threshold was not relaxed, and no unrelated process was stopped.

## 5. Reviewer outcome (Task 5 Step 6)

- Independent whole-change review initially found three Important issues
  (owner-held credential rotation resurrecting old health, stale `Retry-After`
  leaking from a prior attempt into a later terminal/local exit, and a real-Core
  max-two test without a third authorized candidate). A consolidated fix wave
  addressed all three on the historical `729a4fe` source, whose 47 files were
  carried byte-identically to `74c804f`.
- Scoped re-review by the same independent reviewer: all three ADDRESSED; Task 5
  spec compliance PASS; Task 5 quality PASS; whole-change **code** readiness PASS.
- **Overall delivery is not all-green and is not accepted as a PASS.** Code
  review being complete does not substitute for the mixed `fast` gate; no
  release, install or native acceptance claim follows from it. The 2026-11-06
  user acceptance applies to preparing a PR with this unresolved risk, not to
  merge or delivery.

## 6. Named behaviour evidence (Task 5 Steps 1–3 and 5)

These are the real-Core/real-fixture behaviours confirmed on the carried source.
They remain valid acceptance evidence for the feature behaviour; they do not
override the current mixed `fast` result in §4.3 or the historical blocked result
in §4.

`TestFailurePolicyCapabilitiesAnd402EndToEnd` (real isolated Core; the same Core
instance reads capability then behaves):

- Capabilities: `version=2`, `max_attempts=2`, exactly the 108 independent
  statuses (8 named + 500–599), strictly ascending/unique, exactly three fields,
  response ≤ 4 KiB.
- Enabled 402 flow: attempt 1 `a` fails with real `upstream_status=402`;
  attempt 2 `b` completes; `attempt_count=2`; selected `a` is unchanged;
  admitted `a`, active `b`, effective `b`; session continuation binding becomes
  `b`; both attempt rows use the same frozen public model
  (`deepseek-v4.1-flash`) with provider-specific upstream models; failed
  attempt usage is explicitly missing/nil (not fabricated zero); history/DTO
  usage is missing with nil counters and `attempt_usage.known=false`.
- Health: after the first unknown 402 the candidate is `unknown` with
  `retry_at=null`; only the second same-class 402 within the fixed window makes
  it `cooling`. The next request skips `a` without a probe, dispatches only `b`,
  records `attempt_count=1`, one `cooling_skip` with a non-null `retry_at_ms`,
  and keeps the real failure/skip privacy boundaries.
- Both fixed sentinels (raw 402 body, private prompt, raw client session and both
  synthetic keys) are absent from the client body, Core structured logs, history
  DTO, capability/health DTO and the SQLite database/WAL bytes.
- Missing policy (`failover` never saved) and explicit `enabled:false` each
  dispatch exactly once even when `a` is already cooling. The default path keeps
  `attempt_count=0`, no attempt/skip rows, no fallback and the safe 402 message.
- When both candidates fail, the second real failure is terminal (503 yields a
  safe downstream 502 `upstream_unavailable`), exactly two dispatches, no third,
  no saved provider outside the frozen list, same public model, last real
  `upstream_status=503` retained.
- Three authorized candidates `a`, `b`, `c` with `a`→402 and `b`→500 prove the
  two-attempt bound: `c` is never called, exactly two attempt rows, no skips, and
  the frozen model/selection are unchanged.

`TestFailurePolicyFrozenSetAndMaxTwo`:

- A saved provider that supports the same public model but is not in the saved
  candidate list is never dispatched. The admitted provider plus the declared
  candidate list is the frozen set; attempts are `a` then `c`, never `b`.
- Two different providers serve the same frozen public model with their own
  provider-specific upstream models; a third dispatch never occurs.

`TestFailurePolicyCoolingSkipAfterRealFailure` (test clock, not a wall-clock
Retry-After wait):

- Two real 429s cool both candidates with distinct bounded delays; advancing the
  injected clock 10 s expires `a` while `b` stays cooling. The next request makes
  one real `a` attempt (`upstream_status=402`) and skips `b`; the client gets the
  first attempt's real 402 safe message, `attempt_count=1`, and one
  `cooling_skip` with a non-null deadline. The skip never replaces the real
  terminal reason.

`TestFailurePolicyContinuationAndRestart` (real Core stop/start):

- A successful backup becomes the continuation binding (`turn_continuation`,
  provider `b`, one client request).
- Before restart `a` is cooling. Restart leaves both provider health reports
  empty, keeps the durable continuation binding, and adds **zero** network
  attempts. A new session then dispatches the previously cooled `a` in place
  exactly once (provider `a`, success), proving memory-only cooling/owner reset
  and no replay.
- The exact 300 s TTL equality, TTL+1 ms follow and TTL=0 follow remain proven by
  Task 4's controllable-clock `TestFailurePolicyContinuationTTLBoundary`; this
  real-Core test does not wait 300 seconds or modify the 35 s fixture lifetime.

`TestFailurePolicyLateCompletionKeepsNewestHead` (real Core, one delayed fake
response):

- An older request is held at its fallback response while a newer same-session
  request completes on the admitted provider and becomes the durable
  `head_request_id`. Releasing the older request yields a completed 200 attempt
  with effective provider `b`, but the binding and head stay with the newer `a`
  request. This is the newest-head CAS contract at the real store boundary; the
  delayed body is a test-owned reader, not a production seam.

Extended existing tests:

- `TestFailoverEndToEndTTLHistoryUsageAndRestart` and its target-group variant
  assert the same public model, different providers, failed/completed statuses,
  effective/admitted providers, factual error-body attempt usage vs. explicitly
  missing successful usage, and that restart clears cooling/owners and admits a
  new in-place dispatch without replay.
- `TestFailoverEndToEndRestartInterruptedNoReplay` additionally asserts recovered
  attempts keep unknown commit/no finish, no skips are invented, and both
  provider health reports stay empty after restart.
- `TestFailoverTelemetryFailureAfterReply` uses a private pending sentinel,
  proves the metadata-only retry never resends the network, and verifies the
  completed history and database/WAL never retain the pending body, key or raw
  session.

One existing integration expectation was migrated (tests-only, no production
change): `TestHotUpstreamErrorsClientOnlyAndControlSplit` now asserts the
approved shared fixed safe templates for the default single-dispatch path instead
of the pre-Task-4 raw bounded upstream text. This is a Task 4 integration-caller
migration found by Task 5, not a product regression.

## 7. GUI compatibility evidence (source-level, not native acceptance)

- Old GUI source at baseline `HEAD` contains
  `if(r.version!==1||r.max_attempts!==2||JSON.stringify(r.retryable_statuses)!=='[429,502,503,504]')return fail()`,
  so it safely rejects capability v2. This is a source-level fact, not a run of
  an installed old GUI.
- The current GUI decoder accepts exactly v1 and v2 and fails closed for unknown
  versions/mismatched lists. The full GUI suite (94 files / 1655 tests) covers
  exact sets, version/set mismatch, late capability identity, explicit enable
  cost acknowledgement, model-compatible candidates and disconnect locking.
- No native desktop runtime, installed-runtime or notarization acceptance is
  claimed; those remain NOT_RUN.

## 8. NOT_RUN, NOT_PASS and remaining limits

| item | status | reason |
| --- | --- | --- |
| historical `729a4fe` `go run ./scripts/verify fast` | **FAIL (exit 1)** | retained history in §4; uncommitted source, not current |
| historical `729a4fe` `go run ./scripts/verify race` | **FAIL (exit 1)** | retained history in §4; zero `DATA RACE` is not a pass |
| current `74c804f` `go run ./scripts/verify fast` | **MIXED: exit 0, then exit 1** | same SHA; only untouched `internal/supervisor` failed the rerun; user accepted the unresolved risk for PR preparation on 2026-11-06; **not a PASS** |
| current `74c804f` `go run ./scripts/verify integration` | PASS (exit 0) | integration and compatibility passed |
| current `74c804f` `go run ./scripts/verify race` | **PASS (exit 0)** | all internal packages incl. supervisor and race integration; zero `DATA RACE`; replaces current race state, historical 729 FAIL retained |
| base `7e22411` / branch `74c804f` isolated `internal/supervisor` | PASS each (exit 0) | non-reproduction in isolation; **undetermined**, not a shared-baseline proof |
| quiet-host full `fast` retest | **NOT_RUN** | two bounded waits timed out (1774s, 1800s); extra attempt unconsumed; user cancelled further low-load waiting |
| current `fast` `bun-tui` step | individual command PASS | entry aborted before it; supplementary only |
| current non-supervisor packages | PASS, 27 `ok` | fast-disassembly command; supplementary only |
| current GUI types/unit, GUI build, root TypeScript | PASS (exit 0) | 94 files / 1655 tests, 230-module build with retained chunk warning, empty `tsc` output |
| current native test/clippy | PASS (exit 0) | 396 passed / 0 failed / 1 ignored, 0 compiler warnings; clippy 0 warnings/errors |
| current whole-crate `cargo fmt --check` | **FAIL (exit 1)** | exactly two untouched baseline `lifecycle_probe` files; nothing reformatted |
| `go run ./scripts/verify platform` | NOT_RUN | no platform-private file logic changed; outside this plan's required entries |
| `fuzz`, live/paid provider requests, vendor compatibility, production unknown-usage observation | NOT_RUN | outside authority; production vendor global-scope rules remain empty, so A300/credential R are framework-fixture-only; unknown usage remains explicit |
| packaging, signing, notarization, install, native app launch, physical keyboard/menu trial, real user Core | NOT_RUN | outside authority; no user state was read or migrated |
| documentation commit / push / PR | **PENDING at this writing** | source commit `74c804f` exists; the four-doc closeout is not committed or pushed here |
| GitHub CI | **PENDING** | no workflow run was made or inspected for this landing |
| merge | not performed | user's decision; no merge claim |

Other limits, unchanged:

- Task 4's historical gap stays recorded: the old health-threshold RED sequencing
  was not captured before its interface synchronization and is not fabricated
  here. Task 4's fix rounds produced their own genuine REDs.
- Real-Core tests use the existing isolation fixture and local fake upstreams;
  they are not a user Core, default GUI, installed application or release
  acceptance.
- Unknown usage stays explicit; no per-row zero/average substitution was
  introduced.
- The historical 729 runs in §4, including both `fast` reruns and the race FAIL,
  remain retained. On the current `74c804f` source, the passing full race,
  integration, GUI/native checks and reviewer PASS do not make the mixed `fast`
  entry a PASS. The 2026-11-06 user acceptance covers PR preparation with that
  risk only; it is not an all-green claim, a shared-supervisor-baseline proof, a
  CI/merge result or an install/release acceptance.
