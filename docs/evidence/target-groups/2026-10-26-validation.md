# Target groups end-to-end validation — 2026-10-26

## Final corrected-source validation (2026-10-27)

**PASS on the exact product source of
`56fdc1f6c452d382d0e3feef89a8ab35ae38604c`** (`fix: close target group final
review findings`, tree `f2b8bd778299de858b59d0b0c91adea38b4bd675`). Independent
whole-branch review and scoped fix review approved all five findings (0 open).
This record is documentation-only: no production, test, spec, plan, dependency or
lockfile content changed. A later docs-only commit changes `HEAD` but not these
product files; validation stays bound to the `56fdc1f` product tree, not to that
docs commit. The 15-file corrected-source manifest is
`825340c1ec755210b9bf1d72d318ad4d7b17aefec43e251e501a0ab657cae081`.

The five corrected behaviors exercised by the matrix and focused tests were:
immutable admission selection capture under the existing decision read lock;
group metadata reserve only for endpoints referencing a group; no silent date
truncation (the 512 limit is reported and apply is blocked at 513); retained
successful selection warnings until the matching snapshot; and same-local-date
cross-midnight summary/editor text.

### Current versus historical evidence

- **Current, corrected source:** `final-verification-corrected.md` (SHA-256
  `666d0b4c4e0e24dd7e6e4e8f83658ac67ba1829081a2a495dafe966ba1253ffe`),
  `final-verification-corrected-logs/` and
  `final-verification-corrected-browser-evidence/`. Tester window
  `2026-10-26T21:18:47Z`–`2026-10-26T21:37:19Z`.
- **Historical, not evidence for the corrected tree:** `final-verification.md`
  (SHA-256 `a585d54fc4c34ebd0e8a2cdb10682509ef6c19c11d597fa983abdbcf95704b00`)
  and `final-verification-logs/`, produced on `d9a4812...`; both remained
  unchanged before and after the corrected run.
- **Historical review:** `final-review.md` (SHA-256
  `0f956ff42fc9c0e23f08b9f90546064ab487d49cce6dc7e1dfd28fbd3e1eb5bb`) is the
  pre-fix `9194282..d9a4812` NOT APPROVED report with five material findings.
  After the single consolidated fix wave at `56fdc1f`, the independent
  whole-branch review and scoped fix review approved all five as fixed, with
  none open.

### Environment and isolation

Toolchain: Go `go1.27.1 darwin/arm64`, Bun `1.4.2`, cargo/rustc `1.91.1`.
Go commands used `GOFLAGS=-mod=readonly` and `GOPROXY=off`; Rust used
`CARGO_NET_OFFLINE=true`; existing `node_modules` were used and no install ran.
Tests used isolated temporary state, fake providers/upstreams and the routertest
literal-loopback catalog bootstrap. Browser checks used only
`apps/gui/tests/workspace-preview.html`, an owned Vite server on
`127.0.0.1:14210`, fake control/core fixtures, and headless Google Chrome. No
product source edits, subagents, app installs, service starts, user-settings or
real Core/provider access occurred.

### Required corrected-source matrix

Each command ran once on `56fdc1f`; no command was rerun.

| # | cwd | Command | Exit | Observed result / counts | Status |
| ---: | --- | --- | ---: | --- | --- |
| 1 | repo | `GOFLAGS=-mod=readonly GOPROXY=off go run ./scripts/verify fast` | 0 | All 15 internal packages ok; app 75.251s; Bun TUI **284 pass / 0 fail**, 13 files; `verify: entry=fast OK`. | PASS |
| 2 | repo | `GOFLAGS=-mod=readonly GOPROXY=off go run ./scripts/verify integration` | 0 | Integration `ok`, 41.481s; `verify: entry=integration OK`. | PASS |
| 3 | repo | `GOFLAGS=-mod=readonly GOPROXY=off go run ./scripts/verify race` | 0 | Internal race all ok, 7m52.062s; integration race `ok`, 88.231s; no race report; `verify: entry=race OK`. | PASS |
| 4 | repo | `GOFLAGS=-mod=readonly GOPROXY=off go test -tags routertest ./internal/session ./internal/app -count=1` | 0 | session `ok` 7.693s; app `ok` 74.827s. | PASS |
| 5 | repo | `bunx tsc --noEmit -p tsconfig.json` | 0 | No output; no type errors. | PASS |
| 6 | `apps/gui` | `bun run check` | 0 | `vue-tsc`; **41 files / 866 tests passed**, 0 failed; 27.04s. | PASS |
| 7 | `apps/gui` | `bun run build` | 0 | **99 modules transformed**; built in 226ms; fixture-string scan found none. | PASS |
| 8 | `apps/gui/src-tauri` | `CARGO_NET_OFFLINE=true cargo test` | 0 | **118 passed; 0 failed; 0 ignored**; 20.77s. | PASS |
| 9 | `apps/gui/src-tauri` | `CARGO_NET_OFFLINE=true cargo clippy -- -D warnings` | 0 | Finished with no warning/error. | PASS |
| 10 | `apps/gui/src-tauri` | `CARGO_NET_OFFLINE=true cargo fmt --check` | 0 | No output; no formatting differences. | PASS |
| 11 | repo | `git diff --check` | 0 | No whitespace-error output. | PASS |

All 11 commands exited 0. No `DATA RACE`, race report, panic, `FAIL`, `not ok`,
formatting error, tracked change or lockfile change was observed. The Bun line
`0 fail` is the zero failing-test count; cargo test names containing `failure`
are names, and the package result is `0 failed`.

### Corrected-source browser rerun (not native)

The retained Task 9 script (SHA-256
`83d1171dc545fa7052820e106bd0fa243d07cda89e4e39f0e5b8adaabc93f71a`) was rerun
on the corrected source through an owned Vite fixture server and headless Chrome.

| Viewport | Scheme | Shared refs | Impact heading | Failure state | Mismatch | Preview calls/status | Preview error | Overflow | Page/console errors |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | ---: |
| 1024×900 | dark | deepseek, review | yes | error | yes | 1 / 503 | yes | no | 0 |
| 736×900 | light | deepseek, review | yes | error | yes | 1 / 503 | yes | no | 0 |
| 375×812 | light | deepseek, review | yes | error | yes | 1 / 503 | yes | no | 0 |
| 320×800 | light | deepseek, review | yes | error | yes | 1 / 503 | yes | no | 0 |

The fixture's shared document has `deepseek` and `review`; `build` is absent.
`scrollWidth == innerWidth` at every viewport. A supplemental cross-midnight
layout probe on the corrected source at 1024×900, 375×812 and 320×800 observed
the same-local-date note and summary, no `次日`, no horizontal overflow and no
page/console errors.

Browser harness attempts and limits:

- An initial `bun run dev` was launched from the repository root and failed with
  `error: Script not found "dev"` before the fixture or browser started. It was
  corrected to `apps/gui`; the successful run is in `12`/`13`.
- Supplemental cross-midnight attempt 1 timed out because the rule condition was
  still collapsed; attempt 2 timed out while changing a time condition to the
  date kind. Their logs are preserved as `14a`/`15a` and `14b`/`15b`. Neither was
  a product test failure and neither is hidden; the final probe succeeded in
  `16`/`17`.
- The full GUI suite includes current-source **unit** coverage that retains all
  513 pasted date values and blocks apply at 513 until corrected to 512. That is
  unit evidence, not a browser visual-truncation assertion. The browser
  supplemental probe covers cross-midnight layout and summary text, not the
  513-value textarea.

### Durable limits and evidence scope

- **Native and live acceptance NOT_RUN:** native WKWebView, installed app,
  physical keyboard/IME, OS reduced-motion, real Core, live provider/model
  discovery, paid request, request replay, installer, service mutation and user
  state.
- Browser evidence is the isolated Vue fixture harness with fake transports, not
  native WKWebView or installed-app acceptance.
- The evidence paths below are under the ignored local `.superpowers/` worktree
  directory. They are local verification artifacts, not shipped/portable
  deliverables; the digests identify those local files only.

### Evidence paths and digests

| Local evidence (ignored) | Content | SHA-256 |
| --- | --- | --- |
| `final-verification-corrected.md` | Tester report | `666d0b4c4e0e24dd7e6e4e8f83658ac67ba1829081a2a495dafe966ba1253ffe` |
| `final-verification-corrected-logs/log-sha256.txt` | Per-log/browser-JSON checksum manifest | `5476acd80cbbc5fb1f6948eb0191cc91b3b5720a2753293502308bc7ba39f4f5` |
| `final-verification-corrected-browser-evidence/browser-matrix.json` | Corrected four-viewport matrix | `f88b7833547bbc92e269cc3dc199d9bb1832b59257b3aaf163da6f8dfe8219bc` |
| `final-verification-corrected-browser-evidence/cross-midnight-layout.json` | Corrected cross-midnight probe | `bc4e2954294a424cabef1d59f065e64c96d09ed869ea9585a94d9c94b772515a` |
| `task-9-evidence/target-group-browser.mjs` | Retained browser script | `83d1171dc545fa7052820e106bd0fa243d07cda89e4e39f0e5b8adaabc93f71a` |
| `final-fix-report.md` | Five-finding fix report | `b9889a229e7db2754364142a2db0ae5d705934b1ed5ed4bdedb6bc3654425771` |
| `final-review.md` | Pre-fix review (historical) | `0f956ff42fc9c0e23f08b9f90546064ab487d49cce6dc7e1dfd28fbd3e1eb5bb` |

## Source identity

- Branch: `feature/target-groups-rule-routing`
- Historical fix-round-2 base: `b126f17b1fafcdbfec7e2b672e190dbdace7a2cf`
  (`test: harden target group evidence and restart coverage`).
- Historical round-2 changed harness file:
  `internal/app/target_group_capacity_test.go` SHA-256
  `5796c819fb85bf369ed970a3b15ebc07c09dadba28902e83733ca8e27f0168df`.
  It uses the production `routerMutationHooks` factory and only wraps the
  returned validator to count calls.
- Historical fix-round-1 base was
  `f6945523bbcd6d734c345f62da11d578e8213c14`; its five-file worktree manifest
  digest was
  `9c00020e13b773af19e8afb32c24a855a5d4784086946797f09d7a685730116d`.
  The matrix further below was run on that source and committed as `b126f17`.
  It is historical; the final corrected-source matrix is above.
- The historical round-2 fix commit `d9a4812` is recorded in
  `.superpowers/sdd/2026-10-26-target-groups-rule-routing/task-9-report.md`; the
  final fix commit under test is `56fdc1f`.
- No user state, GUI settings, OpenCode configuration, real credential or running
  Core was read or modified.

## Historical fix-round-2 targeted checks

The only source change in round 2 was the capacity test's use of the real
production mutation factory. These targeted checks predate the final fix wave and
are not the final matrix; the corrected-source results are above:

| cwd | Command | Actual result |
| --- | --- | --- |
| repo | `go test ./internal/app -count=1` | **PASS** (exit 0): 80.222s. |
| repo | `go test -tags routertest ./internal/app -count=1` | **PASS** (exit 0): 80.412s, including the actual-producer snapshot test. |
| repo | `go test -race ./internal/app -run 'TestTargetGroupCapacity|TestTargetGroupStartup' -count=1` | **PASS** (exit 0): 4.106s, no race report. |
| repo | `git diff --check` | **PASS** (exit 0), no output. |

The capacity test now builds the dispatcher with the production
`routerMutationHooks` factory. Its wrapper only counts calls around the returned
validator; `PutConfig`, candidate compilation, snapshot projection and rejection
are the production path. A separate counterfactual subtest removes **only** that
factory validator and shows the same 221-route candidate commits, proving the
primary rejection assertion would fail on a missing/miswired hook. It does not
reimplement the validator.

## Historical fix-round-1 full matrix (source f694552 + manifest 9c000…)

This matrix predates the final fix wave and is superseded by the
corrected-source matrix above; its GUI count of 860 later grew to 866.



All commands ran in an isolated temporary test environment (temp HOME/state,
synthetic provider IDs/keys, local fake upstreams and fake control transport).
No live entry, real provider, paid request, installer, service, merge or push
was run.

| cwd | Command | Actual result |
| --- | --- | --- |
| repo | `go run ./scripts/verify fast` | **PASS** (exit 0): app 74.503s; all internal packages ok; Bun TUI 284 pass / 0 fail. |
| repo | `go run ./scripts/verify integration` | **PASS** (exit 0): `go test ./tests/integration -count=1` 42.589s, including the five `TestTargetGroupCore*` cases. |
| repo | `go run ./scripts/verify race` | **PASS** (exit 0): internal race 7m57.576s; integration race 1m34.886s; no race report. |
| repo | `go test -tags routertest ./internal/session ./internal/app -count=1` | **PASS** (exit 0): session 8.000s; app 75.551s. Includes the actual-producer stale-observation snapshot test. |
| repo | `bunx tsc --noEmit -p tsconfig.json` | **PASS** (exit 0, no output). |
| `apps/gui` | `bun run check` | **PASS** (exit 0): `vue-tsc --noEmit`; 41 test files / 860 tests passed. |
| `apps/gui` | `bun run build` | **PASS** (exit 0): 99 modules, 202ms. `dist` contains no `workspace-preview`, `fake-control` or `隔离演示数据` fixture strings. |
| `apps/gui/src-tauri` | `cargo test` | **PASS** (exit 0): 118 passed / 0 failed / 0 ignored. |
| `apps/gui/src-tauri` | `cargo clippy -- -D warnings` | **PASS** (exit 0). |
| `apps/gui/src-tauri` | `cargo fmt --check` | **PASS** (exit 0), no output. |
| repo | `git diff --check` | **PASS** (exit 0), no output. |

The bare routertest command passes with the task-local test-only `TestMain`
synthetic loopback catalog when `ROUTER_TEST_CATALOG` is absent. It does not
weaken the production catalog or use a public URL.

## Capacity, mutation and observation evidence

- **Actual mutation through the production hook factory.** The 220-route group
  sample is compiled and started through the real
  dispatcher/router/runtime/store. The dispatcher is built from
  `routerMutationHooks`; only the returned validator is wrapped for call
  counting. A 221-route candidate remains far below the 256 KiB config request
  bound, but `Router.PutConfig` invokes that production snapshot validator and
  rejects it as `config_invalid` **before** publication. The test captures disk
  bytes, runtime pointer/revision, endpoint count and the seeded durable `r0000`
  b/generation-4 selection first; all remain unchanged. The separate
  counterfactual subtest removes only the factory validator and observes the
  candidate commit, so a missing/miswired production hook makes the test fail.
- **Actual startup before listen.** `serveRuntime.run` with the 221-route
  document returns `ExitUnavailable`, reports
  `control_snapshot_static_budget`, and calls the injected listener zero times.
  Removing the startup budget check would create a listener and fail the test.
- **Actual producer snapshot.** Under the routertest seam, a live producer
  snapshot is captured after publishing a distinct view revision while the
  router cell still holds the old ready observation. The snapshot's durable
  current is `b`, generation `4`, target-group state is `pending`, and old
  evaluated/desired/rule/next-change metadata is absent. Cancelling history
  generation yields `data_state=unavailable` with the same current/generation
  and pending group; no retained history is fabricated. This uses the production
  `captureRoutingStatic`/`generateRoutingSnapshot` path, not a local projection.
- The max fitting sample uses 220 routes and one group. Missing/stale/
  wrong-group/wrong-model observations project `pending`; only an exact `ready`
  record shows `ready`. The old durable current stays in its existing field and
  is never merged into the observation.

## Historical d9a isolated browser matrix (not native installation)

This table is the historical `d9a4812` run. The corrected-source four-viewport
rerun is above.

The actual Vue app was mounted from `apps/gui/tests/workspace-preview.html` by an
owned Vite server and driven by headless Google Chrome. Fixtures only; no user
settings, real Core, installer or provider call. The retained script, raw JSON
and screenshots are in the ignored task-9 evidence directory; exact invocation,
script SHA-256 and output SHA-256 are in
[`2026-10-26-browser-repro.md`](2026-10-26-browser-repro.md).

| Viewport | Scheme | Motion | Shared references | Failure state | Mismatch | Preview calls | Preview status | Preview error | Overflow | Page/console errors |
| --- | --- | --- | --- | --- | --- | ---: | ---: | --- | --- | --- |
| 1024×900 | dark | reduce | deepseek + review | error | yes | 1 | 503 | yes | no | 0 |
| 736×900 | light | reduce | deepseek + review | error | yes | 1 | 503 | yes | no | 0 |
| 375×812 | light | reduce | deepseek + review | error | yes | 1 | 503 | yes | no | 0 |
| 320×800 | light | reduce | deepseek + review | error | yes | 1 | 503 | yes | no | 0 |

The fixture's shared document contains `deepseek` and `review`; `build` is not
present. Every failure page executed exactly one preview interaction after the
date/time inputs, received the fixture's 503 response, and rendered the preview
error text. `scrollWidth == innerWidth` on both shared and failure pages at all
four sizes. The screenshots are simulation evidence, not native WKWebView,
physical keyboard/IME, OS reduced-motion or installed-app acceptance.

## Spec §10 mapping

| §10 acceptance area | Test / evidence |
| --- | --- |
| 1. Conditions, nesting, first match, default, limits | `go test ./internal/targetgroup`; `TestTargetGroupObservationProjectionNeverInventsReady`; existing credentials/configured tests. |
| 2. Time, timezone, DST, clock jumps, sleep/resume | `go test ./internal/targetgroup`; `TestTargetGroupCoreBoundaryFrozenRestartExitAndOldPut` uses the isolated file clock at 08:00 → 09:00 → 13:00 → next-day 09:00; Task 2 remains the exhaustive DST/zone matrix. |
| 3. Authority, generation, same target, races, late result | `TestTargetGroupCoreBoundaryFrozenRestartExitAndOldPut` (frozen in-flight, restart across a different target, exact generation), `TestTargetGroupCoreRecreatedRouteGetsNewAuthority`, `go test ./internal/session -run TestTargetGroup`. |
| 4. Session/continuation/TTL and in-flight freeze | `TestTargetGroupCoreContinuationUsesExistingTTL`, boundary test blocked request, existing session continuation tests. |
| 5. Failure and no default fallback/retry | `TestTargetGroupCoreCredentialFailureKeepsConfirmedTarget`, `TestTargetGroupServeStoreFailureKeepsConfirmedSelection`, session failure tests. |
| 6. Config v1/v2, shared edits, old PUT, capacity | `TestTargetGroupCoreSharedEditAffectsEveryRoute`, `TestTargetGroupCoreRecreatedRouteGetsNewAuthority`, old-PUT assertion in boundary test, `TestTargetGroupCapacityRejectsSnapshotThroughActualMutation`, `TestTargetGroupStartupRejectsSnapshotBeforeListen`. |
| 7. Preview consistency, read-only, auth/bounds | `go test ./internal/control -run 'TestTargetGroup'`; `go test ./internal/app -run 'TestTargetGroupPreview'`; browser preview call/status/error above. |
| 8. GUI summary editing, nesting, exit, impact, failure, sizes | `bun run check` (41 files / 866 tests on the corrected source; 860 at historical `d9a4812`); corrected browser matrix above with shared references, error/mismatch, real preview interaction and four sizes. |
| 9. Runtime without GUI, no request at boundary, restart no replay | Boundary test observes idle worker changes at 09:00, restart at 13:00 changes target with zero new attempts, manual build exit stays manual while review changes at the next real boundary with zero new attempts; worker serve tests cover join/lifecycle. |

## Limits / not run

- No real provider, paid/live probe, model discovery, upstream retry/fallback,
  real migration, native GUI launch, app install, service mutation, merge or push.
- No native WKWebView, physical keyboard/IME, OS reduced-motion or installed-app
  acceptance. Browser evidence is the isolated Vue fixture harness.
- The SQL selection-write failure runs through the real serve-runtime
  composition with an injected `saveSelection` failure, not `app.Run` HTTP. The
  credential failure does run through `app.Run`.
- Routertest observation/actual-producer coverage requires the `routertest` build
  tag; the routertest catalog is a literal-loopback synthetic override, not a
  product catalog or real-provider compatibility claim.
- The wall-clock test seam (`ROUTER_TEST_CLOCK_FILE`) is active only with
  `ROUTER_TEST_INSTANCE=1` and a file inside the isolated state directory;
  production uses `time.Now`.
- Date exceptions remain user-maintained; no Chinese statutory holiday data was
  downloaded, bundled or claimed as synchronized.

## Follow-up fixes after `fb274f2` (local implementation evidence)

Bounded user-review follow-up on `feature/target-groups-rule-routing` at base
`fb274f2`, fixed by `36f0030` (product tree commit). This is local
implementer evidence, not an independent review or a rerun of the full corrected
matrix above. It does not replace the `56fdc1f` record.

- Optional group/rule `name` fields are deleted when cleared instead of carrying
  `undefined`/`""`; strict decode and nonempty validation are unchanged. Actual
  saved-group and new-group PUT bodies were asserted to omit both cleared names.
- Preview-time `Intl` formatting now tolerates restored invalid or empty
  timezones, makes no preview request while invalid, does not fall back to
  UTC/host time, and recovers after correction. Mount/remount and existing
  `previewAt` paths were exercised with zero Vue error/unhandled warnings.
- Boundary date enumeration now derives the local-date range from every offset
  segment, so future backward transitions can revisit a previous local date.
  Pinned America/Goose_Bay `1988-10-30T02:01:00Z` (`-02:00` → `-04:00`):
  the repeated `1988-10-29 23:30–23:45` boundaries are
  `1988-10-30T03:30:00Z`/`03:45:00Z`; `NextChange` at `02:00:30Z` now returns
  `03:30:00Z` instead of the 24-hour-late next-day wall time. The first
  `NextBoundary` result remains the `02:01:00Z` offset transition.
  Horizon rollback coverage now includes the pre-transition local date.

Local commands and results after the fix (implementer run; no independent
tester): `go test ./internal/targetgroup -count=1` ok; the same package with
`-race` ok; `go run ./scripts/verify fast` ok (all internal Go packages, Bun TUI
284 pass / 0 fail); `go run ./scripts/verify integration` ok; `go test -tags
routertest ./internal/session ./internal/app -count=1` ok; `bun run check` ok
(41 files / 876 tests); `bun run build` ok (99 modules); `git diff --check` ok.
The failing regressions and green logs are retained under the ignored
`.superpowers/sdd/2026-10-26-target-groups-rule-routing/followup-logs/`
directory, with the detailed report at
`.superpowers/sdd/2026-10-26-target-groups-rule-routing/followup-fb274f2-report.md`.

## Final follow-up status — validated product `b07fb19`

**PASS on product HEAD `b07fb190d17852a4fd8607b6d571ac62d77363be`**
(`fix: keep authored target group fold offset`). This supersedes the earlier
partial `d6b0586` docs status, which is historical only and made no
final-HEAD validation claim. The test/doc commit carrying this record changes
no production, dependency or lockfile bytes relative to `b07fb19`.

The original P2 follow-ups and their fixes are closed: cleared optional
group/rule names are omitted from PUT bodies; an invalid zone makes no preview
request, preserves the authored instant, and recovers after correction; the
Goose Bay rollback boundaries remain `1988-10-30T03:30:00Z`/`03:45:00Z`;
caller offset representations and the year-zero unbounded segment start remain
covered. The final fold fix keeps the authored second Sydney fold
`2026-04-04T16:15:00Z` through the invalid-zone edit and correction. Its
real-flow regression now captures the request count before the invalid edit,
asserts no request while invalid, waits for a strict count increase after
correction, and only then asserts the new request body and selected offset.

Independent final report:
`.superpowers/sdd/2026-10-26-target-groups-rule-routing/followup-independent-validation-final.md`
records 8/8 fresh gates exit 0 at `b07fb19`: focused GUI 65/65,
`bun run check` **879/879**, GUI build, root `tsc`, `go test ./...`, targeted
Goose Bay/caller/year-zero Go tests with no skips, optional
`-race ./internal/targetgroup`, and `git diff --check`. After the reviewer's
request-count strengthening, the focused GUI file passes 30/30 and the full GUI
suite passes **879/879** with `bun run check`. The earlier `5a7b9ee` Go race and
routertest session/app runs are cited by unchanged Go/dependency source
identity; they are not claimed as fresh `b07fb19` runs.

Not rerun and not claimed here: Rust/cargo, Bun TUI, browser/native/Tauri
acceptance, or the full 11-gate matrix. The detailed local record is the ignored
`.superpowers/sdd/2026-10-26-target-groups-rule-routing/followup-final-record-report.md`.


## Merge validation — 2026-10-27

Validated feature source `46e1837a81843862f443dc6b5bc7e4f839f88949`
merged with `main` at `3b34e2aa43c7d17294bcb6665e01a7e54185822e`.
The Settings/workspace conflict resolution preserves bundled/custom Core
settings, target-group write guards, and both sets of regressions. The release
plan conflict retains main's complete deployment notes. Independent read-only
review found no remaining actionable issue in these resolutions or the earlier
follow-up fixes.

| Check | Result |
| --- | --- |
| `GOPROXY=off GOFLAGS=-mod=readonly go test ./... -count=1` | PASS, including offline integration/platform tests |
| `go test -tags routertest ./internal/session ./internal/app -count=1` with the same offline flags | PASS, both packages |
| `go test -race ./internal/targetgroup ./internal/session ./internal/app -run 'Test(Group\|Next\|Boundary\|TargetGroup)' -count=1` with the same offline flags | PASS, all three packages |
| GUI `bunx vue-tsc --noEmit` | PASS |
| GUI `bunx vitest run --maxWorkers=1 --testTimeout=30000` | PASS, 884/884 tests in 43 files |
| GUI `bun run build` | PASS |
| `bun test --timeout 30000 --preload @opentui/solid/preload apps/tui` | PASS, 284/284 tests |
| Root `bunx tsc --noEmit -p tsconfig.json` | PASS |
| `CARGO_NET_OFFLINE=true cargo test` | PASS, 130/130 tests |
| `CARGO_NET_OFFLINE=true cargo clippy -- -D warnings` | PASS |
| `CARGO_NET_OFFLINE=true cargo fmt --check` | PASS |
| `git diff --check origin/main` | PASS |

Local-listener tests ran with sandbox restrictions lifted and synthetic test
state. The first sandboxed TUI startup run failed to bind its loopback listener;
the unrestricted startup test passed. Shared-host load caused default 5-second
GUI/TUI runner timeouts, so the final sequential runs used a 30-second runner
budget without changing assertions or product code. Interrupted runs do not
count as successful verification. These checks do not establish native GUI,
live-provider, installation, or release acceptance.


### Final main sync — OpenCode v1/v2 PR #17

While validation was running, main advanced to
`3add5f604e9cd609c1f6ff2df0f7cdf995c1707a`. A second merge preserves the new
OpenCode v1/v2 selector together with the target-group write guards. The combined
workspace regression now switches to v2 during a pending group PUT, confirms
that the read-only version check occurs, and verifies that preview/write stay
blocked. Independent read-only conflict review found no actionable regression.

Fresh checks after this sync: full offline `go test ./... -count=1` PASS; GUI
Vue types, all **887/887** tests in 43 files (same 30-second runner budget), and
production build PASS; Rust **135/135**, clippy with warnings denied, and fmt
check PASS. The earlier TUI, root TypeScript, tagged routing, and focused routing
race results remain evidence for their unchanged source; those commands were
not repeated after this sync.

GitHub workflow inspection on 2026-10-27 reported `verify`, `m0-protocol-probe`,
and `release-packages` as `disabled_manually`. Workflow settings were preserved;
this local record does not claim remote CI success.
