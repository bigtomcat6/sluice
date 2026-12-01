# Routing policy v5 — acceptance record

Status: **offline gates PASS on the final uncommitted source; real App
acceptance NOT_RUN.** This record supersedes the earlier placeholder version.
Every row below comes from the raw logs in the external Task 18a evidence
directory, not from an earlier run or a historical package result. Real App
acceptance (§5) has not started and needs explicit user approval.

- Branch: `feat/routing-policy`, based on `main` `729a4fec`.
- Source HEAD: `74a76e2fef8bf6817f090e1379a18f15da477ec3` (migration 010, calendar
  units for up to four attempts).
- Gate-source identity recorded before every gate, and after every gate that
  wrote a footer. `verify race` wrote no footer (§1.1 D), so that entry has
  start-time identity only. Identity hashes:
  `git status --porcelain=v1` sha256
  `07c8f5a9f74715bfe4c83cf2ac5da4912c89d875fc7f8f373e09812d2272711b`, binary
  diff sha256 `9727320cee1375de29b7ea86baffcb8c1fa3456e38ac2b926a498327eca4b5a5`.
  Those hashes describe the tree the gates ran on. This documentation-only pass
  then edited `README.md`, `apps/gui/README.md`, `docs/release-notes.md` and this
  file. The binary diff hash therefore no longer describes the current tree, and
  this record does not pretend it does. The path-only `git status --porcelain=v1`
  hash stayed at the same value because the same four paths were already listed
  as modified/untracked; it is not evidence that file contents are unchanged. No
  gate was re-run.
- Environment: `PATH=/opt/homebrew/bin`, Go 1.27.1, Bun 1.4.2, Cargo 1.91.1,
  canonical `/private/var/...` real-path `TMPDIR`, private
  `SUPERVISOR_TEST_OWNERSHIP_DIR` (0700, newly created), explicit `GOMODCACHE`,
  unchanged `HOME`. `TMPDIR` started as `.../T/t18a` (61 characters) for
  build/vet and the first full test run, then moved to `.../T/t` (58 characters)
  for the §1.1 A remediation and every later entry. Machine: 10 CPUs, load
  averages 17–36 during the first full run.
- Scope: Task 18 Step 1 (full gates), Step 2 (leftover-name check), the
  documentation pass, and the calendar capacity measurement
  (50,000 groups × up to 4 units = 200,000 rows). Step 3 real-App acceptance is
  not run; see §5.
- Nothing here installed the App, migrated real `router.json`/databases, opened
  the default GUI or sent a real upstream request. No real key, token, account
  ID, email or user state was read or written.

## 1. Full gates — PASS

Ordered as in the approved task order. All runs are offline, on the final
uncommitted tree, with the identity hashes above.

| # | entry | result | notes |
| --- | --- | --- | --- |
| 1a | `go build ./...` | **PASS**, 3s | no output |
| 1b | `go vet ./...` | **PASS**, 2s | no output |
| 1c | `go test ./... -count=1` | **PASS** on full rerun, 311s | first run failed; §1.1 A |
| 2 | `go run ./scripts/verify fast` | **PASS**, 294s | 31 Go test packages ok (1 package without tests) + Bun TUI 284 pass / 0 fail |
| 3 | `go run ./scripts/verify integration` | **PASS**, 87s | integration 78.257s + compatibility 6.446s |
| 4 | `go run ./scripts/verify race` | **PASS** — 3/3 step `PASS` + `verify: entry=race OK` | snapshot-capacity 1m38.888s, internal 1h3m50.54s, integration 5m37.75s (~71m total); no data race; wrapper footer missing, §1.1 D |
| 5 | `go run ./scripts/verify platform` | **PASS**, go-platform 20.661s (entry 22s) | `native-tui-package` NOT_RUN (T17 artifact absent, optional step) |
| 6a | `cd apps/gui && bun run check` | **PASS** on full rerun, 176s | 1715 passed / 39 skipped across 108 files; first run failed; §1.1 B |
| 6b | `cd apps/gui && bun run build` | **PASS**, 16s | pre-existing >500 kB chunk warning only |
| 7 | `cd apps/gui/src-tauri && cargo test` | **PASS** | 408 passed / 0 failed / 1 ignored, test run 127.77s (entry 129s); first invocation was a PATH error; §1.1 C |

No timeout, test, fixture or production file was changed to make any entry
pass. The race entry's fixed 30-minute per-package budget was not changed and
was not hit.

### 1.1 First-run failures, diagnosis and reruns

Each is separately logged; none is hidden or merged into a "baseline failure"
or into a claim about an unverified `main` baseline. Environment/harness causes,
test-fixture causes and a load-sensitive flake are named as such; no timeout,
test or fixture was edited.

| # | entry | first result | cause | resolution | rerun |
| --- | --- | --- | --- | --- | --- |
| A | `go test ./... -count=1` | FAIL, exit 1, 629s | heavy machine load (17–36 on 10 CPUs) plus a 61-character harness `TMPDIR` that exceeded a socket-path fixture guard | shorter canonical `.../T/t` `TMPDIR`, unchanged tests | 311s PASS |
| B | `cd apps/gui && bun run check` | FAIL, exit 1, 531s | load/order-sensitive `tests/c4-probe.test.ts` (outside the changed tree) against Vitest's 5000 ms default | diagnostics only; no test edit | 176s PASS |
| C | `cargo test` | exit 127 in 0s | runner PATH lacked the Rust toolchain bin directory | rerun with `$HOME/.cargo/bin` | 408/0/1, 127.77s PASS |
| D | `go run ./scripts/verify race` | wrapper exit 2, no footer | temporary runner script edited while running; bash incremental read aborted | syntax-checked fixed runner for later entries; no race step rerun | 3/3 step PASS lines, no data race |

**A. `go test ./... -count=1`, first run — exit 1 after 629s.** Load averages
17–36 on 10 CPUs with unrelated owners (other OpenCode sessions, a research
Python venv, Xcode, WindowServer, `mds_stores`, an existing local router).
- `internal/app` 600.076s package timeout while
  `TestHotSnapshotProducerTruncatesToBounds` itself had run ~10s: earlier
  package tests consumed the rest of the 10-minute default budget. A single
  package diagnostic rerun immediately afterwards was
  `ok internal/app 190.922s`, exit 0.
- `internal/supervisor` 600.444s package timeout, and
  `TestNormalNoObserverOrHooksHasNoCreationCustody` failed instantly with
  `test socket path too long`: the harness `TMPDIR` root was
  `.../T/t18a` (61 characters), so `MkdirTemp(prefix)/manager.sock` reached the
  test's 100-character guard. Harness path, not source. The same package also
  reported `TestActualCoreManualRestartBindsExactBytesAndRefusesUnpairedReplacement`
  failing after 32.94s with a safe `core_identity_unverified` reply error before
  the package timeout. The unchanged full rerun passed this package.
- `internal/privacy/journal` `TestJournalNewestDayStaysInsideTheByteBudget`
  failed at `case=same-day-cap-drained-timeout` after 5.93s on `waitFor`'s fixed
  5-second deadline. The package is not in the changed files.
- `internal/store` was `ok` but 527.788s, close to the same 10-minute budget.

Remediation was limited to the harness environment: `TMPDIR` moved from
`.../T/t18a` (61 chars) to `.../T/t` (58 chars), still the canonical
`/private/var` real path, longest owned test root then 97 characters. The full
entry was rerun unchanged: **all 38 test packages ok, 5 packages without tests,
311s, PASS**.

**B. GUI `bun run check`, first run — exit 1 after 531s.** `vue-tsc --noEmit`
was clean; `tests/c4-probe.test.ts` failed two tests:
`packet observer: short_timeline` hit Vitest's default 5000 ms timeout
(took 6373 ms) and the 100-session/20-route stress measurement assertion saw a
row still at the wrong sequence. Counts: 2 failed / 1713 passed / 39 skipped,
108 files. That file is outside this tree's changed files (unchanged vs HEAD
apart from the documented `it.skip` of the obsolete three-stage probe).
- Same file alone with the gate's `--maxWorkers=1` at load ~27: different two
  scenarios failed (`request_replaced` timeout; `node_detached` assertion), i.e.
  wall-clock/order sensitive.
- Same file with `--no-file-parallelism` at load ~29: 20 passed / 3 skipped,
  12.75s, exit 0, no source change.
- Full `bun run check` rerun: **108 files passed, 1715 passed / 39 skipped,
  176s, PASS**.

**C. `cargo test`, first invocation — exit 127 in 0s.** The runner `PATH`
lacked the Rust toolchain bin directory, so the shell reported
`cargo: command not found`. This is an invocation error, not a test result; the
log is annotated as such. The real entry, rerun with `PATH` including
`$HOME/.cargo/bin`, is **408 passed / 0 failed / 1 ignored, 127.77s, PASS**.
The known `lifecycle_probe` parallel flake did not occur.

**D. `verify race` wrapper — exit 2 with a missing footer, while the entry
itself passed.** The temporary runner script was edited by the tester while the
long race run was still executing; bash reads a script incrementally and aborted
with `unexpected EOF` after the verify process had already printed all three
step `PASS` lines and `verify: entry=race OK`. The wrapper therefore returned 2
from the harness, **not** from the verify command. Only those printed lines plus
`scripts/verify/main.go`'s `entryOK` branch (the branch that prints
`verify: entry=%s OK` and then returns success) support that the verifier
completed its normal success path. **This record does not claim a captured
wrapper exit 0 and does not claim a captured inner exit code**, because the
wrapper's footer was never written. No race step or source was rerun. The runner
script was syntax-checked (`bash -n`) afterwards and later entries used the
fixed runner. Timeout stayed 30 minutes and was not hit.

### 1.2 Skips and NOT_RUN

- Bun TUI: 0 fail, 0 skip reported.
- `verify fast`: 1 package without test files.
- `verify platform`: `native-tui-package` NOT_RUN (owned by T17, optional step).
- GUI check: 39 skipped, including the documented obsolete `c4-probe` stages.
- GUI build: the pre-existing "Some chunks are larger than 500 kB after
  minification" warning.
- `cargo test`: 1 ignored (requires separately compiled private Go artifacts).
- `go test ./...`: 5 packages without test files.

## 2. Leftover-name check — PASS classification

The approved check:

```sh
grep -rn "target_group\|TargetGroup\|failover\"\|FailoverEditor" internal \
  apps/gui/src --include='*.go' --include='*.ts' --include='*.vue'
```

Result: **134 matches = C1 99 + C2 12 + C3 0 + approved v5 exception 23**,
grep exit code 0. The 134-line input file is byte-identical (`cmp`) to the
earlier 18:20 snapshot; classification counted every line and the reviewer's
read-only count agrees. C3 is zero because the `failover"` pattern does not
match the `failover/capabilities` path name itself.

Only these classes remain:

1. **C1** — legacy-read compatibility boundaries: version 1–4 document, group,
   template and field parsing/conversion/rejection, plus a few assertions that
   a v5 document does not carry legacy fields.
2. **C2** — the historical `target_group` decision-source value already
   persisted in request records, including its wire decode/display/tests.
3. **C3** — the capabilities path name (0 matches under this pattern).
4. **V5_EXCEPTION** — legal current v5 `kind:"failover"` constants, decode
   cases, fixtures and edit branches. The user approved this narrow exception
   via the question tool (`scan-exception-approval.txt`); these are not pending
   conflicts.

The old 139-line recovery snapshot is retained as history and is not the final
result. The difference is five C1 hits that disappeared when the pure name
`useTargetGroupTemplates` was renamed to `useConditionTemplates`
(`SchedulesTab.vue` 3 lines + the wrapper 2 lines; the same-name test was also
renamed but is outside this grep's `apps/gui/src` scope). No behavior, wire or
storage key changed.

Two C1 rows are deliberately classified by actual fixture, not test name:
`internal/app/config_document_test.go:224` and
`internal/session/model_compatibility_test.go:42` use version 5 fixtures and
assert that a v5 document does not carry legacy fields. They are not old-reader
tests.

### 2.1 Every remaining path and line

Grouped by file and class; every line number is listed. Total 134.

| file | class | lines |
| --- | --- | --- |
| `internal/app/config_document_test.go` | C1 | 224 |
| `internal/app/routing_preview_control_test.go` | V5_EXCEPTION | 164, 232, 324, 398, 399, 400 |
| `internal/app/router_upgrade_test.go` | C1 | 25, 30, 31 |
| `internal/routepolicy/decode_test.go` | V5_EXCEPTION | 28, 65 |
| `internal/routepolicy/types.go` | V5_EXCEPTION | 10 |
| `internal/control/routing_preview_test.go` | C1 | 94, 95 |
| `internal/control/configuration.go` | C1 | 310, 328 |
| `internal/control/configuration_upgrade_test.go` | C1 | 15, 17, 18, 24 |
| `internal/store/schema_hot_switch.go` | C2 | 160 |
| `internal/store/history_types.go` | C2 | 67, 86 |
| `internal/credentials/router_policy_test.go` | C1 | 83, 84, 85, 91, 106, 119 |
| `internal/credentials/router_policy_test.go` | V5_EXCEPTION | 35 |
| `internal/credentials/router_groups_test.go` | C1 | 46, 57 |
| `internal/credentials/router_candidate.go` | C1 | 38 |
| `internal/credentials/router_model_compatibility_test.go` | C1 | 29 |
| `internal/credentials/thinking_test.go` | C1 | 68 |
| `internal/credentials/router_failover_test.go` | C1 | 15 |
| `internal/credentials/router_convert_test.go` | C1 | 66, 72, 79, 87, 88, 113, 119, 151, 188, 249, 286, 294, 302, 342, 343, 344, 483, 497, 513 |
| `internal/credentials/router_policy.go` | C1 | 57, 58, 119 |
| `internal/credentials/router_groups.go` | C1 | 14, 25, 37, 48, 61, 85, 98, 112, 113, 117, 122, 125, 130, 134, 136, 137, 143, 150, 151, 168, 170, 173, 174, 179, 183, 188, 193, 196, 197 |
| `internal/credentials/router_candidate_v5_test.go` | C1 | 21, 22, 28 |
| `internal/credentials/router_convert.go` | C1 | 42, 63, 72, 84, 85, 110, 111 |
| `internal/credentials/router_failover.go` | C1 | 40 |
| `internal/credentials/router.go` | C1 | 26, 72, 76, 147, 251, 259, 268, 374 |
| `internal/session/decision_trace_test.go` | C2 | 65, 66 |
| `internal/session/decision_trace.go` | C2 | 17, 29 |
| `internal/session/model_compatibility_test.go` | C1 | 42 |
| `apps/gui/src/routepure.ts` | C1 | 10 |
| `apps/gui/src/composables/usePolicyDraft.ts` | V5_EXCEPTION | 79 |
| `apps/gui/src/components/RequestDecision.vue` | C2 | 44 |
| `apps/gui/src/components/routing/GroupsTab.vue` | V5_EXCEPTION | 21, 37 |
| `apps/gui/src/components/routing/GroupEditor.vue` | V5_EXCEPTION | 20 |
| `apps/gui/src/components/routing/TargetArea.vue` | V5_EXCEPTION | 58 |
| `apps/gui/src/routing/decision.ts` | C2 | 2, 10 |
| `apps/gui/src/control/config-client.ts` | C1 | 89, 115, 119 |
| `apps/gui/src/control/config-client.ts` | V5_EXCEPTION | 17, 77, 184, 192, 203, 216, 217, 226 |
| `apps/gui/src/control/history-client.ts` | C2 | 6, 40 |

Class meaning in these rows: C1 keeps legacy version 1–4 readers/converters and
the v5-does-not-carry-legacy-field boundaries they test; C2 keeps the
already-persisted historical decision source and its display; V5_EXCEPTION
keeps the approved current `kind:"failover"` identifiers and branches. The full
per-line reasons remain in `final-leftover-classification.txt` in the evidence
directory.

No remaining match needed cleanup. The 134 count is a static text result; it is
not a test PASS claim.

### 2.2 What this cleanup pass actually removed

No production routing behavior changed. The dead target-group selection-era
shapes were removed and the remaining names were corrected:

- **Legacy target-group selection partial-success error and its consumer
  branch.** `internal/control/selection.go` dropped
  `SelectionNotPersistedCode`/`Message`, the extra `Endpoint`,
  `TargetGroupExited`, `ConfigRevision` and `Warnings` error fields, and
  `IsSelectionNotPersisted`. `internal/app/control_client.go` dropped the
  partial-error parser/validator and warning-safety helper; `internal/app/serve.go`
  no longer refreshes the snapshot for that special error; `internal/app/use.go`
  dropped the third warning return and the CLI's partial-selection message.
  `api/control.openapi.yaml` replaced the `SelectionError` `oneOf` with the single
  safe `code`/`message` object. `apps/gui/src/control/api/client.ts` dropped
  `SelectionNotPersistedError`, its 503 body decoder and related constants;
  `apps/gui/src/composables/useSelection.ts` dropped the matching branch; the
  generated `schema.d.ts` fields were removed. A failed pin never reports a
  partial selection.
- **Session controlled naming.** `CodeGroupDecisionChanged` /
  `target_group_decision_changed` became `CodeRouteDecisionChanged` /
  `route_decision_changed`, and `CodeGroupUnstable` / `target_group_unstable`
  became `CodeRouteUnstable` / `route_unstable`, with call sites and messages
  updated in `internal/session/{configuration,pins,primary,primary_worker,router}.go`
  and the app mapping message `route selection is unavailable`.
- **OpenAPI schedule schema symbol rename, all refs.** `TargetGroupCondition`,
  `TargetGroupTimeCondition`, `TargetGroupDateCondition` and
  `TargetGroupConditionTrace` became `ScheduleCondition`, `ScheduleTimeCondition`,
  `ScheduleDateCondition` and `ScheduleConditionTrace`; the `RoutePolicySchedule`,
  recursive condition and `SchedulePreview` references were renamed with them.
- **Current template wrapper and test rename.** `useTargetGroupTemplates.ts` /
  `TargetGroupTemplateStore` became `useConditionTemplates.ts` /
  `ConditionTemplateStore`; `SchedulesTab.vue` and
  `target-group-templates.test.ts` → `condition-templates.test.ts` follow.
  The local-storage key `model-router:target-group-templates:v1` is deliberately
  **unchanged**: it is local UI storage, not wire/config, and renaming it would
  orphan saved user templates.
- **Condition validation prefix.** `internal/targetgroup/types.go` now reports
  `condition_invalid:` instead of `target_group_invalid:`; the path/reason
  construction and every schema or persisted field are unchanged.

Not changed: migrations 007/009/010 and all earlier migrations, database schema
versions, router-document version namespaces, wire contracts beyond the single
`SelectionError` shape above, the spec and plan, and any persisted
`target_group` history value.

## 3. Calendar capacity — measured

Command (both cases in one invocation; production DDL on a private temporary
database):

```sh
MODELROUTER_CAPACITY_MEASURE=1 go test ./internal/store \
  -run ^TestUsageCalendarStorageFootprint -count=1 -v
```

Each case inserts 50,000 longest-ID groups and their units through a prepared
transaction. Elapsed covers insertion through commit and excludes store setup
and schema validation.

| case | groups | units | rows | DB bytes | WAL bytes | insert elapsed | test | result |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| two units | 50,000 | 2 | 100,000 | 58,470,400 | 58,652,352 | 2,676 ms | 4.59s | PASS |
| four units | 50,000 | 4 | 200,000 | 97,095,680 | 97,503,952 | 5,207 ms | 7.58s | PASS |

Total `ok internal/store 12.184s`, `PASS`.

The four-unit case is an explicit measurement like the other guarded trial
tests: it runs only with `MODELROUTER_CAPACITY_MEASURE=1` and is skipped in
0 seconds by default, so ordinary runs and `verify fast` do not pay for it. DB
and WAL bytes are independent current file sizes; they are not a file total and
not a combined byte budget, and these numbers are not a cap on the shared
database, WAL or backups. The structural bounds remain 50,000 filter groups ×
4 units; the four-attempt route bound is 1–4 (`routepolicy.MaxAttempts`).

## 4. Documentation state and source cross-check

Docs only. This pass touched `README.md`, `apps/gui/README.md`,
`docs/release-notes.md` and this record. It changed no production code, test,
script, migration, spec or plan.

- `README.md`: routing policy v5 (list cards, 1–4 attempts, frozen candidates,
  failover/rules groups, schedules, pin/unpin, cooling skips, 503 when all
  candidates are skipped), version 1–4 startup conversion with content-digest
  backup and report, the 50,000-group × 4-unit / 200,000-unit calendar bound,
  four-attempt history/usage wording, the capabilities v3 contract, the route
  dialog/menu-bar pin behavior, current gate evidence, and the acceptance-record
  link. Older version 1–4 shapes are explicitly historical.
- `apps/gui/README.md`: the route dialog (model area, target area, list editing,
  temporary pin and restore, read-only actual-order preview), the Providers page
  group and schedule tabs, capabilities v3 gating, the 200,000-unit calendar
  bound, the menu-bar pin/restore behavior, the renamed current template wrapper,
  and the current gate summary with the acceptance-record link. The former
  target-group section is gone; removed pages/popups are described only as
  removed/historical. Historical C3–C8 sections stay historical and are not
  relabeled as current acceptance.
- `docs/release-notes.md`: the leading source-status section covers version 5
  conversion/backup, one-way migrations 009/010 with `CodeSchemaTooNew`,
  capabilities v3 with the deliberate old-GUI rejection, the preview / selection
  DELETE / provider-recency / config_revision endpoints, and four-attempt
  history, usage and calendar support; the older capabilities v2 section is
  marked historical and superseded. The acceptance-record link now states that
  the offline gates passed and that real App acceptance is `NOT_RUN`.
- This record replaces the earlier placeholder version with the measured gate
  table, the first-failure table, the complete 134-line classification, both
  capacity measurements, the remaining known issues, and the real-App scope.

### Source cross-check (static; behavior is not runtime acceptance)

| documented behavior | current implementation checked |
| --- | --- |
| cards, groups, schedules, expansion, attempts | `internal/routepolicy/types.go`, `compile.go`, `expand.go`, `validate.go` |
| v1–v4 conversion, backup and report | `internal/credentials/router_convert.go`, `internal/app/router_upgrade.go` |
| frozen candidates, pins, attempt freezing | `internal/session/failover.go`, `pins.go` |
| one-way DB compatibility, migrations 009/010 | `internal/store/migrations/009_route_policy.sql`, `010_usage_calendar_attempts.sql`, `internal/store/sqlite.go` |
| 50,000 groups, four archive ordinals, capacity | `internal/store/usage_calendar_types.go`, `usage_calendar_storage_test.go` |
| capabilities v3 | `internal/control/failover.go` |
| preview, pin, DELETE, recency, snapshot routing | `api/README.md`, `internal/control/routing_preview.go`, `selection.go`, `provider_recency.go` |
| dialog, model/target areas, actual order | `apps/gui/src/components/routing/RouteDialog.vue`, `ModelArea.vue`, `TargetArea.vue`, `ActualOrder.vue` |
| group/schedule tabs, blocked deletion | `apps/gui/src/components/routing/GroupsTab.vue`, `SchedulesTab.vue`, `control/config-client.ts` |
| GUI routing clients and decoders | `apps/gui/src/control/routing-client.ts`, `routing-decode.ts`, `history-client.ts`, `routing/decision.ts` |
| current condition-template wrapper | `apps/gui/src/composables/useConditionTemplates.ts`, `SchedulesTab.vue` |
| renamed schedule schema symbols | `api/control.openapi.yaml` (`ScheduleCondition`, `ScheduleTimeCondition`, `ScheduleDateCondition`, `ScheduleConditionTrace`) |
| renamed route error codes | `internal/session/configuration.go`, `pins.go`, `primary.go`, `router.go`, `internal/app/configuration_control.go` |

Paths are repository-root-relative; `components/routing/*` and
`control/*` GUI paths are under `apps/gui/src/`.

Documentation-only validation for this pass: `git diff --check`; balanced
Markdown fences; JSON example parsing; relative-link targets (including
fragments) resolved; one pre-existing absolute evidence link in
`apps/gui/README.md` (`/var/folders/.../c8-final-revalidation-report.md`) is
absent on this machine and was left unchanged rather than rewriting historical
provenance; `grep` re-run byte-identical to the 134-line evidence input;
classification item count (134) and category totals (99/12/0/23) reconciled
against that file line by line. Historical external links were not re-fetched.
Documentation checks do not run the application and do not replace any gate
row above.

## 5. Real App acceptance — 待用户批准后执行

This step is **NOT_RUN**. It starts only after explicit user approval for the
actions that touch real state: installing the new build, letting the real
`router.json` and database migrate, and any paid real request (including
commandcode). Required preconditions: a stopped Core; a complete pre-upgrade
backup of `router.json`, the database and any existing conversion
backup/report files; `OPENCODE_CONFIG` pointing only at
`router-lab/opencode-config/`, never a real OpenCode file.

The plan's Step 3 acceptance list, in order:

1. The three existing routes' converted lists and attempt bounds match
   expectations.
2. The conversion report is visible.
3. `group-2` was converted but is not referenced.
4. Pinning a provider and then restoring list order works.
5. After changing one route's attempt bound to 3, cooling skips behave as
   specified.

None of these was performed; no paid request, installation, real-state
migration or OpenCode edit may be inferred from this record.

## 6. Known unresolved issues

Only issues still unfixed are listed. All were known before this task and are
unchanged by this validation; none was reproduced as a failure of the final
gate rows above.

1. `lifecycle_probe`: one test can fail when tests run in parallel. Not
   observed in this run.
2. `cargo test`: 10 tests fail under a `TMPDIR` with the `/var` symlink
   spelling; the canonical `/private/var/...` path avoids it. Not reproduced.
3. `verify race`: can time out on a heavily loaded machine. Did not occur;
   longest packages `internal/app` 23m14s and `internal/store` 21m42s stayed
   under the unchanged 30-minute per-package budget.
4. Menu-bar "恢复名单顺序": an in-flight restore silently abandons if the
   connection identity or revision changes. Not manually triggered; real App
   acceptance is unrun.

These are known risks, not evidence that a gate failed on this tree, and they
are not to be confused with the first-run environment/harness failures in
§1.1.

## 7. Review and evidence

- The independent reviewer's initial full review of the change found no
  material findings. The documentation P2 ("restore needs no second
  confirmation") was fixed and the same reviewer confirmed it resolved. No
  review fix round was used from this task's review budget. The final
  documentation pass awaits one last read-only re-check; see
  `review-summary.txt` in the external evidence directory.
- Raw logs live outside the repository in the Task 18a evidence directory
  (`13-final-gate-table.txt`, `03`–`12`, the GUI diagnostics and rerun, the
  capacity log, and the leftover scan/classification/summary files). This record
  summarizes them; it is not a substitute for their raw output.
- Gate logs are bound to HEAD `74a76e2` and the status/diff hashes above. The
  later doc-only edits changed the binary diff hash (the path-only status hash
  happens to stay equal because the same paths were already listed); no gate was
  rerun and this record makes no claim that the gated bytes are the current doc
  tree. Test counts and timings remain those of the gated source.
- This is not an installation, a packaged or signed release, notarization,
  release-runtime acceptance, a real provider acceptance, or a claim that any
  historical package result applies to this tree.
