# Manager handoff coordination — automated validation

## 2026-10-30 Task 11 Core service UI

**Task 11 automated UI implementation and independent scoped review PASS.**
The [portable contract section 8](../../superpowers/specs/2026-10-30-native-renderer-lifecycle-contract.md#8-core-service-ui-and-ordinary-gui-exit)
records the shared Core navigation/diagnostic surface and argument-free
`gui_quit` route. Ordinary exit uses GUI-local guards and never waits for Core
stop, manager work, pending updates or force outcomes. Explicit stop-Core-and-quit
remains a separate protected action. Configured targets do not prove process
startup origin, and retained runtime facts are labelled accordingly.

The final UI correction has tracked binary diff SHA256
`bebfe3f6ea1fbccce3f7255f3dede5896d89ddd95613ec892d44307581f5e85d`,
fix-only diff including the new component
`6ddf3deb493df0504cde6eebebef9b47f3503031dce534f310e7d6ab602b7194`,
and GUI input manifest
`ab040edc87a868bb739f80f20f9d9a102f0a328b725f8b4a6ad5e1548a7b896b`.
New GUI/browser/build gates share that checkpoint. This contract/evidence update
was added afterwards without changing validated product inputs.

| Evidence | Actual result |
| --- | --- |
| Final GUI check | PASS, 878/878 tests in 40 files plus types, 30.052s |
| Final production GUI build | PASS, private output, 2.976s |
| Final affected-state browser QA | PASS, 37 checks / 4 captures, zero console warnings/errors, 3.800s |
| Original broad rendered QA | PASS on original UI checkpoint, 68 checks / 17 captures; six width/theme combinations, keyboard/modal/navigation/diagnostic/action coverage |
| Native full / strict clippy / touched format | Retained PASS for exactly unchanged native inputs: 245/245 in 94.396s / 21.805s / 0.481s |

The 655 native dependencies (including embedded probe JS, Tauri configuration,
permissions, icons and separately frozen existing frontend assets) remain
byte-identical across the four-file TypeScript/UI correction, input-manifest
SHA256 `7a8c6d838f1c1eb97f15df118c412d56e4e844d2289e4087b0df08e80f62f7b5`.
Native receipts retain their original whole-source identity `591af65be250c78a1e94a55c4e648c6a81425f6436ee6f021f6d383f5da6704a`; they
are not relabelled as a new native run on the changed GUI checkpoint. The broad
original layout captures remain original-source evidence; new captures verify
ordinary exit during stopping/hung force and GUI-local guards. An earlier
disabled-exit capture is not presented as correct.

Independent scoped review SHA256:
`4660eacea81778b2dc518d2fcb0ea21e5a79ba77ef2ac76a0da983a7aded7a59`.
Final correction report SHA256:
`8fd97f757370e24fa87e092ca54c2cc370db8e0da0a5ac28aa08a31c9953533e`.
The initial changes-required review and actual four-failure RED remain intact.
Local raw reports/evidence are retained as `task11-ui-lqr0lx_w` and
`task11-exit-fix1-9q_ep2j9`; actual Chrome captures remain in stable external
visualization storage. Both exact temporary roots were removed after zero owned
process residue, without cleanup signals. No new standalone probe/profile or
version allowance was consumed.

The UI/backend boundaries in browser QA are synthetic. Historical native probes
that require a GUI-owned Core or ordinary Quit stopping Core remain legacy
NOT_RUN; their injected unit tests are not current native acceptance. The
separate Go compatibility prerequisites, Task 12 actual GUI/process/bundle
acceptance, physical input, real-user/provider state and Task 13 formal signed
package/install/release gates are not completed by this UI result. Earlier
Task 10 and Task 8 summaries below retain their own validated source identities.

## 2026-10-30 Task 10 native/renderer seam

**Task 10 automated implementation and scoped independent review PASS.** The
[portable native/renderer contract](../../superpowers/specs/2026-10-30-native-renderer-lifecycle-contract.md)
records the identified action envelope, strict native proof, bounded renderer
lease and business admission rules. It explicitly carries the read-only
observation precedence, confirmation/identity adapter corrections and existing
once-only startup opt-in owner. The original approved addendum and failed
reviews/runs remain preserved in the local execution ledger.

The final renderer correction checkpoint has tracked binary diff SHA256
`9506e792555aee6f13dc5aab7da137021daa1d426ed57a683de0dc0c8477ce0d`;
its fix-only diff including new TS files is
`8b2d6347c1b2864e3ffeff69d96eec5c582cbd912452d6f3e5ff223bc027dde6`.
All eight final validation entries share source-input manifest SHA256
`816fdec0a910b02a2dc9bec187e113121f074274411d69569b7951e1fb0c19d0`,
with no source amendment between gates. This documentation was added afterwards
and changes no validated product code.

| Final entry | Actual result |
| --- | --- |
| Focused renderer matrix | PASS, 244 tests in 7 files |
| Native identified / schedule-consent coverage | PASS, 3 / 4 tests |
| Full GUI check | PASS, 851 tests in 38 files plus types, 32.361s |
| Production GUI build | PASS, private output, 3.402s |
| Full locked/offline native tests | PASS, 245/245, 159.129s |
| Plain strict production clippy | PASS, 28.601s |
| Touched Rust format / diff | PASS, 0.416s / exit 0 |

Independent scoped review is SPEC PASS / QUALITY PASS for all seven renderer
findings, with no material remaining issue. Review SHA256:
`be8e11f2191dd3a9de0b53f208121f21aa79c703cbb243cfa31843a71b753245`.
Final report SHA256:
`164a51058e8fa4428f301255dbc7c64777e62ede40381c362363607897de9c64`.
Raw evidence is retained in the parent's local `.superpowers/sdd/` execution
workspace (`renderer-fix-1-co4eifc8`, 1,140 hashed entries); all 1,189 original
renderer entries were reverified unchanged. Exact owned temporary roots were
removed after zero process/case-root residue, with no cleanup signals.

These are synthetic native/renderer behavioral tests, including the valid
both-null lifecycle producer and real retained native process/deadline matrix.
They do not establish actual old-Core-binary GUI survival across bundle
replacement. Tasks 11–13, physical interaction, real-user/provider state,
formal signed/notarized package, installation and release remain separate and
were NOT_RUN in this Task 10 gate. The 2026-10-29 aggregate below describes its
own earlier source and is not relabeled as validation of subsequent changes.

## 2026-10-29 frozen aggregate

**All 14 required automated entries PASS. Final scoped Task 8 / parent Task 9
review: SPEC PASS / QUALITY PASS, no material findings.** Tasks 10–13 and actual signed-App/GUI acceptance are not
completed by this aggregate.

The validated source is HEAD `14fc552b57b9e454cecc1a4ed8d90c431629fc60`
plus the reviewed seven-file snapshot-budget correction, binary diff SHA256
`945d8736900f990485412b95174c537e230a507fc217ac132a2922e44ee84850`.
Full source/index/lock manifest SHA256:
`a5c3649410784c5d9dfdfabd7d6291ef965c6f8adc945f9d12d503bf2ad1d684`.
Every entry and the final checkpoint matched that same manifest. This evidence
summary was added afterwards; it changes no validated product code.

The user explicitly authorized adjusting the real 500ms snapshot read bound.
The new bound is one second; SQLite's separate busy timeout remains 500ms.
Caller cancellation/deadline precedence, error classifications, read-only WAL
access, 10,000 retained bindings/requests, 50 projected recent requests and 100 displayed sessions
are preserved. A synchronized occupied-read-pool regression fails against the
old 500ms source overlay and passes normally and under race with the new bound.
The formerly skipped 1,800-group historical-provider race test now executes.
This is a finite budget adjustment, not a claimed algorithm speedup.

| Required entry | Actual result |
| --- | --- |
| `go run ./scripts/verify fast` | PASS 169.148s; 16 test packages, one no-test package; Bun 284 passed / 0 failed |
| `go run ./scripts/verify integration` | PASS 39.839s; full offline suite |
| `GOMAXPROCS=2 go run ./scripts/verify race` | PASS 961.994s; full internal and integration race suites |
| `go run ./scripts/verify platform` | PASS 5.836s; required platform tests |
| Go `TestCoord(Real\|CLI)ProcessMatrix` | PASS 31.555s; both parents, all 23 named subcases, no skips |
| Rust `manager_coord_process_matrix` | PASS 149.230s; 9 named cases, 10 helper successes and parent success; both cached/cold `startup_production_selection` executed |
| Full locked/offline `cargo test`, single-threaded | PASS 171.086s; 210 passed / 0 failed / 0 ignored |
| Locked/offline plain `cargo clippy -- -D warnings` | PASS 33.797s |
| `cargo fmt --check` | PASS 1.337s |
| GUI `bun --no-install run check` | PASS 41.487s; types and 784 tests in 36 files |
| GUI `bun --no-install run build --outDir <private-output>` | PASS 3.010s; actual Vite argument forwarding and private artifacts verified |
| Release Python unittest discovery | PASS 20.757s; 92 tests |
| `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ... ./cmd/router` | PASS 16.418s; private output parsed as AMD64 PE32+ executable; no Windows runtime support claim |
| `git diff --check` on the frozen patch | PASS 0.339s |

The Go matrix includes actual handoff/crash/pause barriers, Core-stream
independence, old CLI v2-journal refusal, exact selection/bound run and wrong/late
binding rejection. The Rust matrix records actual startup, status, monitor and
direct-action entries, original operation correlation, child isolation and no
Core effects. These observations do not establish signed package pairing or
physical GUI acceptance.

Installed Go 1.27.1, Rust/Cargo 1.91.1, user-approved Bun 1.4.2 and Python 3.12.10
were used offline with unchanged dependency locks. Exact Go 1.25 runtime
acceptance remains unproven. Only the race entry inherited `GOMAXPROCS=2`.
Native tests retain one existing test-only `unused_mut` warning; required plain
clippy passes separately. Vite reports that the exclusive output directory is
outside the project and will not be emptied. The optional native TUI packaging
artifact remains `NOT_RUN` under the verifier's T17 policy. Nonverbose full Go
output does not enumerate per-test skips; the earlier focused Store report
preserves its existing permission-oracle skip.

All executed entries completed without supervisor timeout or cleanup signals;
their direct children were reaped, and known owned processes/case roots were
absent. Only the exact run-owned temporary roots were removed. Raw evidence is
retained locally under the amendment's `.superpowers/sdd/` workspace, including
`snapshot-deadline-validation-report.md` and
`snapshot-deadline-remaining-gates-recovery-report.md`. The latter's SHA256 is
`59be908a075013ad86a618dd705914c6f2f630af8b3faaff59fae2314a10f6e4`.

Historical frozen failures remain failures. The first remaining-gate launcher
failed at unsupported outer sandbox nesting before any test/build payload;
that `NOT_RUN` record was preserved, and the ten unused payloads then ran once
with the same inner policy and the previously working outer execution boundary.
No new diagnostic/profile/version-probe allowance was consumed or renewed.
No real user Core/config/provider, installation, signing, publishing or service
operation was performed.

## Historical checkpoint B2 evidence

**Status: CHECKPOINT B2 (isolation correction) + fix round 1 (privacy, cleanup
and proof gaps) + fix round 2 (bounded failed-poll cleanup) ONLY.** This is not
Task 8 completion, not the frozen aggregate, and not the original Task 9 gate. No
full cargo suite, strict clippy, GUI Bun check/build, signed-App start, GUI quit,
install, publish or sibling-worktree work was executed. No PASS claim is made for
those gates.

## Source identity

- Checkout: `$HOME/Git/How/How/ModelRouter/model-router-lifecycle`
- Branch: `feat/independent-core-lifecycle`
- Base full SHA before B2: `86e789d21076b5206ea8cad846181110dd39c524`
  (`test: verify manager coordination across process failures (checkpoint B)`)
- Correction commit: recorded in `task-8-report.md` after the commit (a commit
  cannot contain its own hash).
- Toolchain: `rustc 1.91.1`, `cargo 1.91.1`, `go version go1.27.1 darwin/arm64`
  (`GOTOOLCHAIN=local`, `GOPROXY=off`, `GOSUMDB=off`). No dependency download.
- Source files before the commit (sha256):

| file | sha256 |
| --- | --- |
| `apps/gui/src-tauri/src/manager/bootstrap.rs` (shared command/setup/start owner + cfg(test) delegate) | `f9b42d54500b9c5f7c052f9ba4becc2423acdc2bc11ceccba16bcd73fc19cd6b` |
| `apps/gui/src-tauri/src/manager/coordination_process_tests.rs` (matrix isolation + receipts) | `6098058f6130e47761f3fae61e5eef3e0016c741d999de0ce8b5793503ecc8d3` |
| `internal/app/coordination_process_rust_helper_darwin_test.go` (explicit private test-root deps) | `43ee213548fc3f5543c571895cb5de602aca518da5542664dfe777da1431e07d` |
| `apps/gui/src-tauri/src/core/tests.rs` (harness entry, unchanged in B2) | `26942372b621b67096ff3b4955ddb74746a286ad6d432847718d1f4c681df2cf` |

## Historical checkpoint B run: NOT accepted for isolation

The checkpoint B receipts committed at `86e789d` are retained only as history.
They are **not** evidence that the native matrix ran under an isolated test
runtime and must not be read as an isolation PASS:

- `coordination_process_tests.rs` line 865 called
  `.env_remove("ROUTER_TEST_INSTANCE")` for every GUI-helper process, and every
  bound/ordinary manager child therefore ran without `ROUTER_TEST_INSTANCE=1`.
- The fixture used the private HOME's **official** runtime root
  (`<home>/Library/Application Support/LocalLLMRouter/runtime`) instead of an
  explicit custom test root.
- The production Task 7 successor argv has no `--test-runtime-root`, so the B
  checkpoint's spawned manager had no isolation flag at all. A private HOME did
  not waive the explicit marker/root requirement.
- That run is therefore INELIGIBLE as execution-isolation evidence. Its raw log
  (`task-8-checkpoint-b-matrix.log`, 100.26s) stays unrelabelled in the plan
  workspace.

The B2 correction below supplies the actual isolated process evidence.

## B2 change (minimal, test-only observable behavior)

### Rust: one shared command construction/setup/start owner

`manager/bootstrap.rs` now has exactly one command owner:

- `manager_run_argv_with_isolation(selection, test_root: Option<&Path>)` builds
  the argv. It is the same source as the original `manager_run_argv`; the three
  frozen handoff fields are emitted in their existing order and the only
  optional suffix is the pre-existing parser flag
  `--test-runtime-root <absolute root>`.
- `manager_command(paths, home, selection, test_root)` performs the existing
  directory creation, 0700 permissions, private `manager.log` append, `HOME`
  environment, `process_group(0)`, null stdin, stdout/stderr log wiring and
  program/args construction. Production and test callers use this same owner.
- `start_manager_command` is the single `spawn` owner.
- `spawn_manager_process(paths, home, selection)` keeps its exact production
  signature and passes `test_root: None`.
- The `#[cfg(test)]` delegate `spawn_manager_process_for_test` passes the
  case's explicit runtime root. It adds only two things to the child:
  `ROUTER_TEST_INSTANCE=1` and the `--test-runtime-root` flag. Before doing so
  it refuses a root that is not absolute, is not under the caller's private
  HOME, equals/aliases HOME, or equals/contains/overlaps the official
  Application Support runtime tree. This is a test-only guard; no production
  root guard or trust switch was relaxed.
- A unit regression (`manager_command_production_setup_is_unchanged`) asserts
  production args equal the fixed `manager_run_argv`, the program is the
  verified private copy, there is no working-directory override, and the
  production environment contains only `HOME`; the test command differs only by
  the two isolation entries. A second regression
  (`manager_spawn_test_delegate_adds_only_explicit_isolation`) executes a real
  child script through the delegate and asserts the actual argv/env.

### Go: explicit validated private test-root dependency

`internal/app/coordination_process_rust_helper_darwin_test.go`:

- `TestMain` still dispatches only the real `supervise bootstrap …` argv through
  the production `runWithDeps`. It now supplies one explicit path dependency,
  `deps.resolveRuntimePaths = coordRustCLIRuntimePaths`, which calls the
  production `platform.ValidateTestRuntimeRoot` (absolute, non-symlink, outside
  the official config/state/runtime trees, marker required) and then
  `platform.ResolveRuntimePaths(home, root)`. The strict parser, manager lock,
  dependency verification and `supervisor.SelectManagerRecovery` remain the
  production owners; there is no fake selection DTO and Rust never parses the
  journal.
- The fixture prep/inspect helpers require `ROUTER_TEST_INSTANCE=1` and the
  explicit `MR_COORD_GO_TEST_ROOT`; they resolve and stage only inside the
  caller's private HOME. Fixture metadata reports `home`, `root` and
  `test_instance`, and the selection sidecar logs the argv, exit, marker,
  requested root and resolved root.
- No production flag, production environment trust, fixture trust expansion or
  CLI grammar changed.

### Rust matrix: explicit isolated children and observed argv/env

`coordination_process_tests.rs`:

- Every case owns `<base>/h` as HOME and `<base>/h/test-runtime` as the explicit
  custom test root (short enough for the 104-byte unix socket path, outside the
  official Application Support trees). The Go fixture and inspect helpers are
  invoked with `ROUTER_TEST_INSTANCE=1`, `HOME=<base>/h` and
  `MR_COORD_GO_TEST_ROOT=<base>/h/test-runtime`.
- Each GUI-helper process is re-executed with the same marker/HOME/test root.
  It calls `CoreManager::startup_recovering_for_test` (the Task 7 delegate to
  the production `startup_recovering` body), never the hello-only
  `CoreManager::startup` shortcut. Because the marker routes the production
  `startup()` fast path to hello-only, the ordinary status/monitor/action rows
  first run `startup_recovering_for_test` and then the ordinary entry body; that
  is one real recovery/spawn, not a second one.
- The spawned manager is still the real tested `./cmd/router` copy selected by
  the real Go lock/selection. The process matrix now records the actual child
  `ps eww -p <pid> -o command=` tokens (argv followed by environment) and
  asserts:
  - exact argv, including the frozen three handoff fields and the final
    `--test-runtime-root <case root>`;
  - the actual child environment contains `ROUTER_TEST_INSTANCE=1` and
    `HOME=<private home>`;
  - the fixture/selection roots are that same explicit test root, which is
    under the private HOME and outside the official tree.
- No parent-environment-only assertion stands in for a child check.

## Production unchanged (exact proof)

- Production signature: `spawn_manager_process(&ManagerPaths, &Path,
  &ManagerRecoverySelection)` is unchanged.
- Production argv is still `<verified private copy> supervise run` followed, only
  for a handoff selection, by exactly:
  `--handoff-operation-id <id> --handoff-request-digest <sha>
  --handoff-accepted-revision <revision>`. The existing Rust regression
  `manager_coord_runtime_selection_argv_is_fixed` still asserts this exact vector
  and B2's new owner test asserts the shared builder produces it byte-for-byte.
- Production environment is still exactly `HOME`; the only environment addition
  is `ROUTER_TEST_INSTANCE=1` in the `#[cfg(test)]` path.
- Directory creation, 0700 root/log permissions, private log mode/no-follow,
  stdin null, stdout/stderr log targets, `process_group(0)` (Setpgid) and
  spawn error mapping are the same shared code; no permission, validation,
  trust or root-guard semantics changed.
- Runtime validation and the Go independent manager lock/startup guard are the
  production owners in the real child; the test delegate only appends the
  existing isolation flag in the parser-required position (last).

## Cases actually run (one `cargo test` invocation)

All rows are the committed case functions; the required case
`startup_production_selection` is not masked by a filter (the run filter is
exactly `manager_coord_process_matrix`).

1. **`startup_production_selection` / `cached`** — cached A is only a hint; the
   real Go selection chooses B. One spawn; the child argv carries the original
   accepted ID/digest/revision plus `--test-runtime-root <root>`; marker and
   HOME observed in the child environment; claim, endpoint and completion at
   `accepted+2`; `operation_result` is confirmed before `status`.
2. **`startup_production_selection` / `cold`** — separate helper process, no
   cache hint, same real selection/B, same isolation, same durable result.
3. **`claimed_handoff_fails_closed`** — pre-claimed journal: one spawn of the
   same B, only the same-ID `manager_handoff_abandoned`, error bound to the
   accepted ID, no fallback.
4. **`frozen_successor_missing_fails_closed`** — B removed after prep: real
   selection fails, **0 spawns**, no child tokens, journal bytes/phase
   unchanged (cached A is never a fallback).
5. **`resume_after_two_helpers_no_replay`** — after a completed start and both
   helper/manager exit, a second cold helper selects an ordinary manager (no
   binding), one spawn, original completed result/revision unchanged.
6. **`status_cached`**, **`status_cold`**, **`monitor`**, **`action`** —
   production startup recovery followed by the ordinary entry body; each is a
   separate helper process with one real selection and one real isolated
   manager child; no Core is started.

### Receipts from the final B2 run (`task-8-b2/matrix.log`)

Accepted operation ID `30000000000000000000000000000001`; accepted revision `2`;
completed revision `4` (exactly one claim between them). B manifest SHA-256
`abe2f385739c8b82c2c1f6b68f97e1e976a69a75ca127d8e242d7122f33c04a6`.

| case | selected build (private ID) | spawns | durable outcome | socket | instance | Core log |
| --- | --- | --- | --- | --- | --- | --- |
| startup/cached | `bbbb…-cc5a6eb5…` | 1 | completed @4, `manager_handoff_completed`, 1 result | gone | none | 0 B |
| startup/cold | `bbbb…-cc5a6eb5…` | 1 | completed @4, `manager_handoff_completed`, 1 result | gone | none | 0 B |
| claimed | `bbbb…-cc5a6eb5…` | 1 | failed @4, `manager_handoff_abandoned`, 1 result | gone | none | 0 B |
| missing successor | none (selection failed) | **0** | unchanged @2, `accepted`, 0 results | absent | none | 0 B |
| resume | `bbbb…-cc5a6eb5…` | 1 | completed @4 unchanged, 1 result | gone | none | 0 B |
| status/cached | `aaaa…-8a5e2b5a…` | 1 | ordinary journal @1 | gone | none | 0 B |
| status/cold | `bbbb…-cc5a6eb5…` | 1 | ordinary journal @1 | gone | none | 0 B |
| monitor | `aaaa…-8a5e2b5a…` | 1 | ordinary journal @1 | gone | none | 0 B |
| action | `aaaa…-8a5e2b5a…` | 1 | ordinary `set_auto_policy`, journal @2 | gone | none | 0 B |

A build: `aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-8a5e2b5ac283de86900481113f2355cca618cdce890e2ae7ab70d79bf1c69e5d`
B build: `bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-cc5a6eb5982e46d97dd61c3a73bc7e27e17ce1b7e041c581590024947c68dad1`

Exact observed child shapes (from `child_argv` receipts; environment abbreviated
to the asserted entries):

```text
bound B:
[<root>/versions/<B build>/router, supervise, run,
 --handoff-operation-id, 30000000000000000000000000000001,
 --handoff-request-digest, ab…ab,
 --handoff-accepted-revision, 2,
 --test-runtime-root, <root>]
env: ROUTER_TEST_INSTANCE=1, HOME=<base>/h  (child_marker=true, child_home=true)

ordinary A/B:
[<root>/versions/<build>/router, supervise, run,
 --test-runtime-root, <root>]
env: ROUTER_TEST_INSTANCE=1, HOME=<base>/h  (child_marker=true, child_home=true)

missing successor: no child tokens (0 spawns)
```

`<base>` = `/private/tmp/mr8-<pid>-<case>`, `<root>` = `<base>/h/test-runtime`,
`<home>` = `<base>/h`. The Go selection sidecar for each row recorded
`test_instance=1` and `resolved_root=<root>`, and the fixture metadata recorded
the same `home`/`root` with `test_instance=true`. Startup wire order remained
`hello(pre-spawn,not forwarded) → hello → hello → operation_result(target
3000…0001) → status`; status is after the same-ID result confirmation.

## Assertions, in code

- one helper process per row; exactly one production entry body (plus the
  required recovery body for ordinary entry rows) per process;
- at most one spawn per trigger (`assert!(*count <= 1)`), and
  `spawn_attempts == 1` (or `0` for the missing successor);
- selected candidate path is `<root>/versions/<build_id>/router`, build and
  manifest equal B's frozen identity; the cache hint never changes the
  successor;
- actual child argv/env/root checks above; fixture/selection root checks above;
- manifest bytes re-hashed before spawn;
- startup returns Ok only after `operation_result` for the accepted ID was
  confirmed before `status`;
- durable inspect (under the real manager lock, by the Go owner): execution
  cleared, exactly one coordination result, same method/digest/accepted
  revision/candidate/build/manifest, `completed_revision == accepted + 2`, no
  rebase; claimed row `failed`/`abandoned`; missing row byte-identical and still
  `accepted`;
- no socket, no `instance.json`, no `test-instance.json`, `core_log_bytes == 0`,
  `job_present == false`, `launch_target_present == false`;
- manager processes gone; only own private PIDs signalled (exact private copy
  path and `supervise run` verified via `ps` before `SIGTERM`).

## Commands and results (final B2 source)

```text
cargo test --locked --offline --manifest-path apps/gui/src-tauri/Cargo.toml \
  manager_coord_process_matrix -- --test-threads=1 --nocapture
  -> ok. 1 passed; 0 failed; 199 filtered out (101.28s)
     raw: task-8-b2/matrix.log

cargo test --locked --offline --manifest-path apps/gui/src-tauri/Cargo.toml \
  manager_coord_runtime -- --test-threads=1
  -> ok. 31 passed; 0 failed          (task-8-b2/runtime.log)

cargo test --locked --offline --manifest-path apps/gui/src-tauri/Cargo.toml \
  'task9r3' -- --test-threads=1
  -> ok. 13 passed; 0 failed          (task-8-b2/task9r3.log)

cargo test --locked --offline --manifest-path apps/gui/src-tauri/Cargo.toml \
  bootstrap::spawn_command_tests -- --test-threads=1
  -> ok. 2 passed; 0 failed           (spawn owner/isolation regressions)

cargo check --locked --offline --manifest-path apps/gui/src-tauri/Cargo.toml
  -> Finished dev; base warnings only, none from the changed test code
     (task-8-b2/nontest-check.log)
cargo fmt --manifest-path apps/gui/src-tauri/Cargo.toml --check  -> PASS
                                                                (task-8-b2/fmt.log)
git diff --check                                               -> clean

GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
  go test ./internal/app -run 'TestCoordRustFixture|TestSupervise|TestCoordCLIProcessMatrix' \
  -count=1 -timeout 600s
  -> ok  local-llm-router/internal/app  30.063s (task-8-b2/go-app.log)
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
  go test ./internal/supervisor -run 'TestManagerHandoff|TestStartupHandoff|TestManagerHandoffV2|TestManagerStartupGuard|TestManagerCleanupOrder|TestTask9R3' \
  -count=1 -timeout 600s
  -> ok  local-llm-router/internal/supervisor  8.412s
     (task-8-b2/go-supervisor.log)
go vet ./internal/app ./internal/supervisor                    -> clean
  (task-8-b2/go-vet.log)
```

Post-run process check: no `/private/tmp/mr8-*` manager children; each case's
own base was removed by its owner.

## RED / gap confirmation

The B2 gap was captured with the named regression
`manager_spawn_test_delegate_adds_only_explicit_isolation` before the fix. On
the pre-fix delegate the real child argv was
`[<copy>, supervise, run, --handoff-operation-id, …, --handoff-accepted-revision,
7]` (no `--test-runtime-root`, no marker), and the test failed with exactly that
difference. After the shared-owner/test-delegate change the same test passes and
the production-parity test passes. No product behavior was broken to manufacture
a RED; the prior Tasks 1–7 RED/remediation history is unchanged.

## Fix round 1 — privacy, cleanup and proof gaps (this commit)

**Status: fix-round-1 test/evidence correction ONLY.** This is not Task 8
completion, not the frozen aggregate, not the original Task 9 gate. Production
argv, permissions, root guard, environment inheritance and the shared spawn
owner semantics are unchanged. No strict clippy, full cargo suite, GUI Bun,
signed-App, install or publish work was executed.

### F1 (P1) — receipts can no longer observe inherited runner environment

- `coordination_process_tests.rs` gained `isolated_command`: every fixture/tool
  child (Go build, `go test -c`, Go fixture prep/inspect, each GUI helper) is
  started with `env_clear()` and only `PATH`, `TMPDIR`, `HOME`, `GOCACHE`,
  `GOMODCACHE` re-added, followed by the explicit per-case overrides (private
  HOME, explicit test root, synthetic marker, case paths). The helper's own
  `HOME` is forced to the case `MR_COORD_HELPER_HOME` when present.
- The `#[cfg(test)]` spawn delegate in `bootstrap.rs` clears the manager child
  environment and passes only the private `HOME`, `ROUTER_TEST_INSTANCE=1` and
  `PATH`/`TMPDIR`. Production (`test_root: None`) still inherits the parent
  environment exactly as before and still sets only `HOME`; the production
  parity regression still passes.
- `assert_isolated_manager` rejects any observed non-allowlisted `KEY=` token in
  the actual `ps eww` manager environment. A future inheritance regression now
  fails the matrix instead of printing a receipt. `ps` splits values containing
  spaces into continuation fragments; only assignment tokens are classified, and
  the 8 real child receipts in the final run contained only
  `HOME`, `PATH`, `TMPDIR`, `ROUTER_TEST_INSTANCE`.
- `manager_coord_helper_ancestor_env_is_allowlisted` sets a synthetic
  parent-only sentinel, spawns `/usr/bin/env` through the same isolation owner,
  and requires the sentinel absent and every captured key in the allowlist. It
  never reads or prints the real environment.
- `manager_spawn_test_delegate_adds_only_explicit_isolation` now also asserts the
  sentinel is absent from the real capture child of the shared spawn owner and
  that every captured key is `HOME`, the synthetic marker, an allowlisted path
  variable or `/bin/sh`-generated (`PWD`/`SHLVL`/`_`).
- Historical B/B2 raw receipts in the ignored plan workspace were redacted
  programmatically: 660 quoted environment observations in
  `task-8-b2/matrix.log` and 1 plain observation in `task-8-b2/red.log`, with
  `task-8-fix-round-1/redaction.md` as the record. Assertion/identity metadata
  (case, root, revision, spawns, selected build, `child_marker`, `child_home`,
  `manager_gone`) is preserved. No secret value was read, printed or inspected.
  Those historical runs remain **INELIGIBLE** and are not relabelled; the
  residual risk is reported as possible inheritance only, not as a discovered
  credential value.
- RED/GREEN: the sentinel regression failed with "a parent-only sentinel reached
  the isolated child" when the child was spawned without the isolation owner
  (`red-env-sentinel.log`), and passes with it.

### F2 (P2) — manager cleanup precedes timeout/unwind, and preserves evidence

- `HelperGuard` owns the helper `Child` and the case metadata and is installed
  before the bounded wait. Cleanup runs on the success path, on the timeout path
  and from `Drop` during any unwind, so a panic between spawn and report cannot
  release the case while its child is alive.
- Cleanup kills only the owned `Child` handle (bounded `kill` + `try_wait`, no
  PID re-lookup after the wait), then reaps only manager PIDs whose command is
  exactly one of this case's private copies (existing verified-prefix check) and
  verifies both are gone. No global kill; no unverified PID is signalled.
- A cleanup receipt (own helper PID, observed own manager PIDs, three booleans,
  root presence) is written into the case directory. If termination cannot be
  verified, `CaseDir::preserve` keeps the tree and the path is reported instead
  of erasing evidence.
- `MR_COORD_HELPER_HANG_AFTER_SPAWN` (test-only) hangs the real helper after the
  real manager child started. The timeout path then verifies `helper_reaped`,
  `manager_gone`, exactly one own manager PID and `root_present_after=true`.
- RED: with the old behavior (no manager reap, no owned cleanup) the new
  regression failed with `manager_gone=false`, `preserved=true` and the case
  tree kept (`red-timeout-cleanup.log`, `red-timeout-cleanup-receipt.json`).
  GREEN after, and the matrix reaps every row (`manager_gone=true`, 9/9).

### F3 (P2) — successor Child/force authority is measured, not inferred

- The existing force reply in the real-Core handoff case is explicitly labelled
  **invalid stop id only**: `coordStopID` was never accepted by any manager, so
  `handleForce` refuses at the manual-stop lookup before any ProcessHost check.
  It is retained only as that label and is no longer described as proof that the
  successor lost Child authority.
- New `recovered_stop_force_is_refused_without_child_authority` seeds one durable
  manual-stop record through the production reducer, starts a real ordinary
  recovery owner via `Run` in a test helper with an observable `ProcessHost`
  (`Options.Host`, the existing production injection point), and records its own
  host facts. Recovery marks the stop `Recovered=true`; the observed host facts
  are `live=false ownership=false stop_owned=false force_owned=false starts=0
  force_signals=0`.
- A force request carrying the genuine accepted/recovered stop ID and identity
  returns `core_not_owned`, not an unknown-ID refusal. Journal bytes are
  unchanged, no `ForceAttempt` is recorded and the live identity target remains
  alive. The evidence fails if a future successor regains a live Child, stop
  origin or force path.
- No fictional counters are claimed: Core start/signal facts are the real-Core
  handoff case's observed PID, `StartedAt`, identity, continuous stream and
  zero-restart checks, combined with this direct empty-ProcessHost observation
  and the journal-byte zero-effect check.

### F4 (P2) — publication is verified before the writer is paused/killed

- `coordPublishedCustom` loads the actual published private candidate from the
  versions directory through `coreruntime.LoadCandidate` (private layout,
  manifest identity, both digests) and requires exactly one candidate whose
  executable bytes hash to the expected source.
- `coordAssertCustomPublication` also requires the accepted custom operation
  with its durable settings-revision binding and the absence of a terminal
  result/`completed`/`failed` receipt.
- Both live registration cases call it before SIGSTOP/SIGKILL, so
  `customBeforeFinishCommit` firing on a failed stage can no longer pass as
  publication. `TestCoordRegistrationPublicationCheckIsNotVacuous` forces the
  real staging owner to fail and requires the same check to fail; a vacuous
  checker was captured as RED (`red-publication-vacuity.log`).

### Coverage gaps added or substantiated

- `managerAfterClaimEndpointReady` (test-only, production nil) plus
  `claim_socket_live_pause_before_complete_then_abandons`: a real claimed owner
  through `Run` is LIVE-paused after its verified 0600 endpoint exists and
  before completion. The socket is still bound/reachable, the claim and both
  locks are owned, journal bytes are stable and no Core exists; after the kill
  the stale endpoint is not completion and the fresh exact owner performs only
  the same-ID abandonment. This is the previously missing
  socket-established-before-complete barrier.
- Lock FD inheritance is substantiated by existing direct evidence rather than a
  new enumeration: `internal/platform/manager_lock_test.go:274-304` scans the
  live descriptor's `FD_CLOEXEC`, `:314-360` (`TestManagerLockNoInherit` /
  `TestManagerLockNoInheritProcess`) drives a real exec/grandchild, and
  `internal/platform/runtime_unix.go:173-176` opens the lock with atomic
  `O_CLOEXEC`. No per-child `/dev/fd` enumeration is claimed.
- Production-binary bootstrap selection remains the documented test-only helper
  limitation (the production CLI has no test-root flag and none was added).
  Formal App/GUI/signature assets remain NOT_RUN for Tasks 12–13.

### Measured results (final source)

```text
cargo test … manager::coordination_process_tests -- --test-threads=1 --nocapture
  -> ok. 3 passed (sentinel, timeout-cleanup, matrix); 100.04s
     matrix: 9 receipts, case=matrix_complete, manager_gone=true 9/9,
     child_marker=true child_home=true 8/8 spawned rows, 0 B Core log
cargo test … bootstrap::spawn_command_tests -- --test-threads=1
  -> ok. 2 passed
cargo test … manager_coord_runtime -- --test-threads=1   -> ok. 31 passed
cargo test … 'task9r3' -- --test-threads=1               -> ok. 13 passed
cargo check --locked --offline …                         -> Finished (base warnings)
cargo fmt --manifest-path apps/gui/src-tauri/Cargo.toml --check -> PASS

GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
  go test ./internal/supervisor ./internal/app \
  -run 'TestCoord(Real|CLI)ProcessMatrix|TestCoordRegistrationPublicationCheckIsNotVacuous'
  -> ok. supervisor 41.40s / app 28.48s; 18 real-process + 5 CLI + 1 negative control
go test -race … same filters -> ok. 37.25s / 21.18s, no race report
go test ./internal/app -run 'TestCoordRustFixture|TestSupervise|TestCoordCLIProcessMatrix'
  -> ok 25.94s
go test ./internal/supervisor -run 'TestManagerHandoff|TestStartupHandoff|TestManagerHandoffV2|TestManagerStartupGuard|TestManagerCleanupOrder|TestTask9R3'
  -> ok 5.62s
go test ./internal/platform -run 'TestManagerLock'       -> ok 0.79s
go vet ./internal/app ./internal/supervisor              -> clean
git diff --check                                         -> clean
```

Rust matrix identities: accepted ID `3000…0001`, accepted revision `2`,
completed `4`; B build
`bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-faf79c23b3f223c5f11d9c4f74a912a5dc065364a63f90cfc032f09e38553ec8`,
A build
`aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-1f3214aa73998bcc042f01bdb134cf6b3f5c5fbb97a63d7a1b752b6807c17beb`,
B manifest SHA-256
`b109a15dbb315628ebf6b7e93db767cb3b8dce472c4dbd32f45b325d9b2cb4ae`. The
observed child environment for the bound successor was exactly
`HOME`, `ROUTER_TEST_INSTANCE=1`, `PATH`, `TMPDIR` (no runner-exported keys).

Source identity for this fix (sha256 before the commit):

| file | sha256 |
| --- | --- |
| `apps/gui/src-tauri/src/manager/bootstrap.rs` | `cca6f0ff229f67c54c2d2e500ac038b44d8f6ea5b86fdbc0ec4e8f1a733e4be2` |
| `apps/gui/src-tauri/src/manager/coordination_process_tests.rs` | `c5bdfac1f7df57751010aefe03dcb95d78b2b405ad9658faef734e8d1d222f3a` |
| `internal/supervisor/coordination_process_darwin_test.go` | `94844875a0d287e61936b4b37f8cde6b95af7ce975712910f96aa20909e65911` |
| `internal/supervisor/server_unix.go` (test-only nil seam) | `faa5baf1f4e69034d9190a4c1edbb3c0419055865b04384a8ac9ac74a0c3eb55` |

Raw RED/GREEN logs, cleanup receipts and the redaction record live in
`task-8-fix-round-1/` in the plan workspace and are not committed.

## Fix round 2 — unconfirmed helper termination no longer blocks cleanup

**Status: fix-round-2 test/evidence correction ONLY.** Product source is
untouched: the only changed source file is the `#[cfg(test)]` coordination
harness. This is not Task 8 completion, not the frozen aggregate and not the
original Task 9 gate.

### F2-r2 (P2) — the owned cleanup no longer ends in an unconditional wait

- `HelperGuard::cleanup` used to finish its bounded `try_wait` loop with an
  unconditional `child.wait()`. If the owned helper was still alive after the
  8 s poll deadline (for example stuck in kernel I/O), that wait could block the
  manager cleanup, the preservation decision and the failure report forever.
- Cleanup is now one composition, `cleanup_owned`: bounded
  `terminate_owned_helper` (only `poll` and `kill`) first, then the owned-manager
  reap/verify, then preservation and the receipt. Removing the wait is
  behaviour-preserving on the success path: a successful `try_wait` already
  reaped the child, so `Child::wait` only returned the cached status.
- A poll error or deadline leaves helper termination **UNCONFIRMED**
  (`helper_reaped=false`). Cleanup then still runs the bounded owned-manager
  stage, writes the receipt with `preserved=true`, keeps the case tree, and the
  caller or `Drop` reports the failure. No `wait` is called from `cleanup`,
  `Drop` or any unwind path. The owned-only direct kill and the verified-prefix
  manager stop are unchanged.
- Seam: `OwnedHelper` (`pid`/`poll`/`kill`, plus a deliberately unused blocking
  `wait` kept only so a reintroduction is observable) implemented for `Child`;
  the helper budget is a parameter so the regression can use a short test-only
  budget. Receipt fields are unchanged.

### Regression and RED/GREEN

- `manager_coord_unconfirmed_helper_cleanup_is_bounded` (test-only, ~5.4 s): a
  `ScriptedHelper` whose `poll` returns `Ok(None)` forever with a 40 ms test
  budget (no real unkillable OS process; its `wait` increments a counter and
  returns instead of blocking), plus one real, owned `/bin/sleep` stand-in
  labelled with this case's private candidate command. Cleanup must finish, keep
  the root, write `preserved=true` / `helper_reaped=false` / `manager_gone=true`,
  stop exactly that owned PID, and never attempt `wait`.
- RED (intermediate seam state that still kept the old unconditional wait):
  `wait_attempts=1`, panic `cleanup attempted a blocking wait on the owned
  helper`, with the same evidence line showing `helper_reaped=false
  manager_gone=true preserved=true manager_pids=[…]`
  (`task-8-fix-round-2/red-unconfirmed-helper.log`).
- GREEN (wait removed): `wait_attempts=0`, same manager/preservation evidence,
  and the whole module passes 4/4 — sentinel, timeout cleanup, this regression,
  and the 9-receipt matrix with `case=matrix_complete`
  (`green-unconfirmed-helper.log`, `green-coordination-process-module.log`,
  104.62 s). The timeout regression still reports
  `helper_reaped=true manager_gone=true`.
- Also green: `bootstrap::spawn_command_tests` 2, `manager_coord_runtime` 31,
  `task9r3` 13, `cargo fmt --check`, `cargo check --locked --offline`,
  `git diff --check`. No real Core, account, credential, service, install,
  publish or sibling worktree was touched; no orphan process remained.

### Limits

- The manager side of the regression is a real, owned sleep stand-in, not a
  router manager: it proves the bounded owned-manager stage still executes and
  stops only the verified private command after unconfirmed helper termination.
  Actual manager endpoint/startup semantics remain the matrix and Go evidence.
- The observed 5.4 s includes the existing 5 s SIGTERM→SIGKILL window because
  the signalled stand-in is this test's direct child and is reaped only after
  cleanup. The bound is finite, not a claim of millisecond cleanup.
- No production argv, environment, root guard or spawn-owner semantics changed;
  marker-1 exclusive HOME/custom root are unchanged. Lint cleanup, frozen
  aggregates, GUI aggregates and dependency changes remain NOT_RUN here.

Source identity for this round (sha256 before the commit):

| file | sha256 |
| --- | --- |
| `apps/gui/src-tauri/src/manager/coordination_process_tests.rs` | `7ecef1b824f40da5f9c43249a74aa1a9a65c7c59805a6926446ce6658076fdec` |

The fix-round-2 commit is recorded in `task-8-report.md` (a commit cannot contain
its own hash). Raw RED/GREEN logs and receipts live in `task-8-fix-round-2/` in
the plan workspace and are not committed.

## Explicit remaining / NOT_RUN

- **Frozen aggregate** (`go run ./scripts/verify fast|integration|platform|race`,
  full `cargo test`, `cargo clippy -- -D warnings`, `cargo fmt --check`, GUI Bun
  `check`/`build`, release Python tests, Windows unsupported build): **NOT_RUN**.
- **Strict clippy**: not run; the known warning set for this crate remains (test
  build: 8 warnings; non-test build: the base's warnings). No new warning
  references the changed files.
- **Real signed GUI cold start, GUI quit, signature-copy acceptance, install,
  publish, Task 13 runtime manifest**: **NOT_RUN**. Fixture trust is test
  preparation only.
- **Native Core**: no Core is started in this matrix; Core identity/stream
  proofs remain the Go actual-Core evidence, and the native crash/pause barriers
  remain the Go A2 matrix. This checkpoint does not duplicate them.
- **Bootstrap as a production CLI process in a test root**: still impossible
  without a forbidden production flag. The selection is the real CLI entry
  (`runWithDeps`), production parser, explicit validated private test-root
  dependency, real manager lock and real `SelectManagerRecovery` in a test-only
  helper process; the bound manager is the real production CLI with the existing
  `--test-runtime-root` flag.
- The pre-B2 checkpoint B receipts remain historical and are **not** accepted as
  isolation evidence.
- No ledger, approved plan/spec, review receipt or sibling worktree was edited.
  No Task 8/Task 9 completion claim.

## Go compatibility prerequisites before Task 12

The selected independent-lifecycle source repairs first-A directional pairing,
manual restart proof and actual same-byte custom restart. A first official A
needs no incoming pair of its own; B still requires the exact compatible A→B
pair. The previous-runtime source identifier is actual transaction A. Manual
restart freezes actual source, exact target bytes/manifest, config and state-dir
authority and rechecks it at every effect boundary. Custom staging metadata
Version=custom remains distinct from the executable's truthful embedded Build.
Partial legacy/external facts cannot authorize restart; separate Stop/diagnostics
remain available. See portable contract §9 for consumer-visible limits.

Final source for the current Go checks is GEN4 e946ae398119d57258da1282767e4147c8b05b51ab1710a5b35f478159cd4100
(1037 captured inputs; Go-with-new-files patch 5df9bc384e455adf3a94bfbc02f6398228de177afeabb9ebf42fbc38757bd33e).
It contains private explicit-Test observation/custody and owning fixture teardown
needed to validate actual successor processes. All observer IO remains outside
memory locks, normal nil/Test=false does not add observation IO/custody delay,
and ordinary Server.Close still detaches. These are observation and exact
creation-ledger cleanup authorities, not new production trust, PID/signal APIs,
independent mapped-image proof or native GUI acceptance.

| Current frozen check | Saved result | Separately assessed owned-creation absence |
| --- | --- | --- |
| Focused custody normal | 9 top-level / 17 total outcomes PASS, 7.061s | 36 records / 0 issues |
| Focused custody race | Same 9 / 17 PASS, 21.421s, 0 race warnings | 57 / 0 |
| Natural actual manager A→B handoff | PASS, 4.120s | 63 / 0 |
| Full supervisor | 221 top-level / 2,055 total PASS, 0 skips, 178.200s | 310 / 0 |
| Full supervisor race | Same 221 / 2,055 PASS, 0 skips/race warnings, 324.151s | 556 / 0 |
| Windows amd64 production cmd/router cross-build | PASS, 1.795s; PE32+ generated and never executed | 560 / 0 |

Windows supervisor **test compilation failed**: an unchanged, unconstrained
custom-registration test references helpers defined only in Unix-tagged tests.
Source comparison confirms that dependency gap exists in HEAD; no baseline
compile was rerun, no test was tagged away, and the production cross-build does
not turn this into Windows test or runtime acceptance.

Root independently checked the original current natural/full/race creation
records, private root bindings and parent-chain closure against the saved
full identities and source hashes. The full run has 245 creation events /
144 distinct births plus two runner anchors; race has 244 / 144 plus two anchors.
Zero unresolved edges were found in those current scopes. Absence checks cover
only the exact saved creation ledgers; they grant no blanket process discovery
or cleanup authority.

The original custom regression failed on the real metadata/runtime version
difference, then passed after the narrow byte-identity repair. Later tracing
failures and the GEN3 actual data race led to the reviewed immutable-PID and
creation-custody repair; the earlier FAIL/STOP/setup-only receipts remain
preserved. The old 19 unattributed processes and lost historical P1 child scope
remain unproved and untouched. Current success cannot reconstruct their missing
creation edges. No old PID or root was adopted by these checks.

Task12 tagged fixture trust, actual native GUI exit/crash/App replacement and
Task13 formal packaging/signed-copy/real-user migration remain separate gates.
No install, signing, release, real provider/account activity or physical
acceptance is claimed here. Independent whole-F1 source/evidence review is SPEC PASS / QUALITY PASS; final
format/scope checks are clean. This accepts only the prerequisite scope.

## Task 12 Stage 1 — Go fixture identity and trust

Independent source/evidence review is SPEC PASS / QUALITY PASS within the Go
identity/trust stage. Tested source snapshot is
`8ef7a250372460fff7d6c18d980add7e30c749bbdc6c45afa9629b7bdef6d390`
(1045 inputs), baseline-relative patch
`b2965042f9383780b834ada5472d740fbd307baba5006c674e8e0042cbcd0cb0`.
The 18-path/eight-new-file change preserves all dispatch-baseline inputs outside
its Go owners; HEAD/index/locks and dependencies remain unchanged. This names
the compiled/tested snapshot, not the workspace after this documentation append.

Actual tagged bytes first reproduced ordinary App/custom acceptance. Separate
behavioral REDs exposed missing-context default-HOME fallback (inside synthetic
HOME) and tagged Core custom-identity fallback. Corrected paths pass. Setup,
root-mode, capability and Describe-shape failures remain preserved at their own
input snapshots. See portable contract §10 for the resulting consumer contract.

| Executed bounded check | Result | Separate exact-ledger absence |
| --- | --- | --- |
| Ordinary/tagged coreruntime packages | 31/32 top-level PASS; 2.712s/7.219s | 32/0 and 30/0 |
| Current app/supervisor regression subsets | 9/13 top-level PASS; 3.087s/55.755s | 36/0 and 87/0 |
| Current tagged coreruntime race | PASS, 27.059s, no race warning | 89/0 |
| Normal/tagged Windows cross-builds only | PASS, 8.693s/1.755s; never executed | 91/0 and 93/0 |
| Final-source normal/tagged builds | PASS, 1.532s/1.512s | 95/0 and 97/0 |
| Final static modes / actual pure Describe | PASS, 0.763s/0.607s | 99/0 and 103/0 |
| Final-artifact ordinary/tagged trust cases | PASS, 1.518s/4.705s | 105/0 and 107/0 |
| Final format/diff/scope and saved creation audit | PASS, 0.637s | 109/0 |

The two full coreruntime package checks precede the final whole-input snapshot
only by a later app capability-test edit; their package/dependency inputs are
unchanged. Later listed gates match the final 1045-input freeze. These subsets
do not constitute new full-supervisor/all-Go/whole-project race acceptance.
The inherited Windows supervisor test-compile helper-gap FAIL remains explicit;
cross-builds do not close it or prove Windows runtime support.

Final actual binary raw SHA-256 values are
`2f434b0b5541656be79d0164e4feb0bdd3483ec6bdb9756aad12f11ab429d606`
(normal) and `ed6bfd9b5ddf69a400be205e121211991cc75c89b14e1c2f8b81ff9b17da48d9`
(tagged). Static inspection precedes actual `supervise describe`; both report
the expected compiled mode, real HEAD, truthful test version and actual raw
hash. The tagged build stamps the exact frozen source-input digest.

Independent review reconciled original child/driver/runner creation records,
root/birth/hash/parent facts and all 109 saved known-record absence results.
Those saved results are ABSENT with zero issues. This is exact recorded-chain
evidence, not global/historical absence or independent mapped-image attestation.
Old unknown/lost scopes remain untouched and unproved.

Final trust positives/negatives consume those actual final Go artifacts and
exercise the real default manager prepare worker, cache reuse and manager
verification. Owning-source review confirms that manual and handoff hashes
cover the complete raw envelope. Their temporary App GUI payload is synthetic Go data,
not Tauri. No real A/B data-readability receipt was produced. Native guard/
AppKit/WK containment, guardian ACK/checkpoints, native GUI replacement/stream/
idle/fault matrix, formal signed packages, installation, real-user migration
and physical acceptance remain separate NOT_RUN stages.

## Task 12 Stage 2 — native guard source and compiler checks

Independent review is SPEC PASS / QUALITY PASS within source/compile/pure-unit
scope. Tested source is
`f04a7d3ea09b9046f89e997a84c1cdc6a2305fc7504bace60124f1a49cb7b8a3`
(1049 inputs), scoped patch
`53b2f3051c44b49357a175a433f75a64287690a4d341f84e145e47bfaf088cea`.
Sixteen paths changed; twelve existing owners and four new. Go source and
dependency locks remain unchanged. This snapshot predates this documentation
append; it is not a new whole-project/native validation. See contract §11.

| Frozen bounded check | Result | Separate exact-record absence |
| --- | --- | --- |
| DEV/DEBUG application-bin clippy, -D warnings | PASS, 2.932s; excludes test harness | 25/0 |
| Lifecycle pure subset | 15 PASS, 8.331s; one artifact case deferred below | 27/0 |
| Settings/autostart/shared command subsets | 15/1/1 PASS | 29/0, 31/0, 33/0 |
| JS bridge / GUI types | 7 PASS / PASS | 35/0, 37/0 |
| Private assets / fresh normal+tag Go builds | PASS | 39/0, 41/0, 43/0 |
| Explicit actual-artifact native static reader | 1 PASS/0 ignored, 2.229s | 45/0 |
| Custom-protocol debug GUI compile only | PASS, 13.954s | 47/0 |
| Ordinary release GUI compile only | PASS, 118.102s; declared two-permission removal | 49/0 |
| Static artifact/ACL audit in release state | PASS, 0.332s | 51/0 |
| Amended final readonly check | PASS, 0.786s; limited raw-index amendment below | 55/0 |

All-targets clippy remains FAIL on 16 inherited manager test-harness lints.
Independent exact-region/baseline comparisons support that attribution; no
baseline clippy rerun or all-targets PASS is inferred. Application-bin clippy
is a dev/debug check, not release-profile clippy. Release compilation retains
three inherited warnings and was not a warnings-as-errors gate. Behavioral
REDs, compiler/setup failures and intermediate input snapshots remain recorded.
The deferred static reader ran later against real files; no deferred case is
counted as runtime App coverage.

Actual compiled arm64 Mach-O raw hashes are
`97e3761487f3342358dbb34bbf1f40f465280af06bbaf360b0407756e449c41d`
(normal Go), `9913e55763ad210e9f4cf6128be636c6a3a073de318a143d20fa0bd96e26f34a`
(tagged Go), `29a0cb6e90b7e20f98b576b52b85f907a7ffdc3be978657cd45172998c734170`
(debug GUI) and `c65e95311ffba9d8f33d80761a8b0b30709eacc00384944221042a6d4729e1e8`
(release GUI). Static seven-marker, source-cfg/command/script and actual ACL/
capability checks support debug presence/release exclusion together; marker
absence alone is not general code/security proof. Ordinary gui_quit remains.
Produced GUI/Router programs were never executed; test/compiler tools ran.

Release deliberately removed exactly the predeclared canonical C4/lifecycle
probe permission files. Its source_unchanged=false is retained, with all other
source/identity inputs unchanged at that gate. Static exclusion was assessed
while those files were absent. Exact bytes/modes were then restored and all
1049 source inputs independently rehashed to f04. No semantic source change
or test suppression is hidden by the generation cycle.

The first final-readonly check failed solely on a raw-index hash change,
`d86e2e77…` to `38d1a6a3…`. Complete staged entries, HEAD/tree/branch, source,
diff/status and locks remained identical. Cause and original index flags/
extensions equality are UNPROVEN; stat-cache refresh is only a possibility.
The index was not reset/restored. Root accepted only that explicit expected-
identity amendment; the amended check was stable at raw38d1 before/after.
The original failed gate remains failed. No unchanged-raw-index-throughout
claim is made.

Independent review reconciled all55 original ledger records and their saved
ABSENT results, with zero issues. This exact known-record scope does not prove
all compiler descendants or any historical unknown/lost process absent.
No prior unknown process/Root was queried, adopted, signalled or reconstructed.

No App/paths-only/AppKit/WK or containment payload ran. Requested policy hashes
and Foundation paths are metadata only. Fixed enforcement self-check source
is not yet implemented; the candidate policy/prearm plan is unexecuted.
Guardian ACK, helper/manager/Core creation acceptance, native exit/crash/App
overwrite, streams/REST/SSE/jobs/idle/fault/two-GUI/foreign-owner matrix, A/B
readability, formal signed packages, real-user/physical acceptance, install
and release remain NOT_RUN.
