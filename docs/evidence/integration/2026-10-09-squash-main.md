# Configured endpoints and hot-switch squash integration

Integration date: 2026-10-09 (Australia/Sydney). The user authorized squash
integration of the appropriate completed work into local `main`.

Final disposition: authorized local squash integration after completed repair,
independent review and fresh verification. Earlier failed checkpoints are retained
below. The user chose to address the failures before committing; no failure waiver
was granted. Remote push and release publication are outside this local result.

## Source and scope

- Main base: `d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0`.
- Complete source: `feature/upstream-hot-switch` at
  `085b9f5b3eb9bed66dcd12b2ce8acd10f306e1e9`.
- That source contains all three commits from `feature/config-driven-endpoints`,
  the completed hot-switch implementation, and the final reliability,
  diagnostics, portable test-fixture and historical-example documentation fixes.
- The final followups were saved explicitly as 14 files, including the previously
  untracked `internal/app/followup_diagnostics_test.go`.
- Before adding this integration record, the squash index and complete source
  had identical tree `b105dce454d01ae15f96c4dfa3e92aed063684f0`:
  18 source commits, 230 changed files. The initial squash copied product source
  exactly. The subsequent authorized performance repair changes only
  `internal/store/requests.go`, `internal/store/sqlite.go`, and the race-entry
  scheduling in `scripts/verify/main.go`, as described below.
  This record is the only additional file.

The current product uses provider-owned models and turn-aware manual upstream
selection. It deliberately rejects old configuration and database formats;
historical registry, Offering and peak/pricing documents remain historical.
Automatic scheduled switching and real-provider cache guarantees are not
established by this integration.

## Other branch dispositions

| Branch | Disposition |
|---|---|
| `feature/config-driven-endpoints` | Included through hot-switch source ancestry; no separate merge needed. |
| `feature/registry-readonly-slice-1` | Already identical to the main base. |
| `fix/windows-tui-inherited-cursor` | Reviewed product fixes already backfilled into main (`329cec1`); retained without another merge. |
| `security/windows-package-smoke-job-lab` | Reviewed product fixes already backfilled (`945d24b`) and followed by further fixture fixes; remaining lab diagnostics retained in the branch. |
| `security/windows-preflight-workspace-lab` | Preflight implementation and permanent platform tests already match main; remaining independent experimental workflows/tests retained in the branch. |
| `docs/t18-docs-closure` | Retained separately: its contract binds old candidate `84d33bb`, Go/OpenRouter, peak/off-peak pricing and older acceptance semantics. No claim that it validates current hot-switch behavior. |
| `fix/pre-t18-remediation` | Its remaining commit is included in the retained T18 docs branch. |

All original branches, worktrees, existing archives and private validation
records are preserved. Squash integration copies the final content without
adding feature-branch ancestry to main; Git's `--no-merged` listing can therefore
continue to list source branches after their contents have been integrated.

## Verification and review

Fresh tests ran on both the source worktree and the actual squash tree in main.
Tools: cached Go 1.25.0, Bun 1.4.2, TypeScript 5.9.2. Go dependency resolution
was offline (`GOPROXY=off`, `GOSUMDB=off`, `GOTOOLCHAIN=local`). Tests used
temporary synthetic state and loopback services.

| Check | Actual result |
|---|---|
| `go test ./... -count=1` | PASS on source and main squash tree. |
| `bun test --preload @opentui/solid/preload apps/tui` | PASS on source and main: 239 pass, 0 fail, 32141 expectations. |
| `./node_modules/.bin/tsc --noEmit --project tsconfig.json` | PASS on source and main. |
| `go vet ./...` | PASS on source and main. |
| `go build ./...` | PASS on main. |
| Initial `go run ./scripts/verify race` | FAIL on first entry and one complete unchanged repeat; both stopped in internal tests before integration. These pre-repair results are retained below. Final repaired entry: PASS, see final closure. |
| `git diff --cached --check` and complete source/index equality | PASS before this documentation-only addition. |
| Independent read-only pre-merge review | Approved; no material findings in inspected source, followups, documentation and branch relationships. |

No fresh native Windows/Linux run, native package rebuild, provider/account call,
real OpenCode acceptance or release publication was performed. Existing native
archives do not include the last source followups and are not requalified here.

The first race entry took 3m16.335s and failed without a reported data race:
`TestHotSnapshotProducerTruncatesToBounds` exceeded the real 500ms snapshot
deadline (500.334292ms), and `TestQueueFullLatchesDegraded` received the real
shutdown-timeout error instead of its expected fully-drained degraded result.
The full-drain assertion was not verified in that run. These observations are
consistent with load-sensitive bounds; the review does not establish either a
product regression or a harmless environmental cause. No deadlines, assertions,
test scopes or package-concurrency settings were changed for the repeat.

The complete unchanged repeat took 4m5.135s. The 10,000-binding read timed out
again (512.723083ms); the historical-provider fixture's actual candidate read
succeeded (457.104208ms), but its publication read timed out (503.236542ms).
The queue-full shutdown expectation failed again. No data-race warning was
reported. Observed host load averages increased from 13.86/11.71/10.51 near the
first failure to 26.18/19.42/14.46 after the repeat; that correlation does not
establish causation. The staged squash result remains uncommitted.

An unchanged isolated diagnostic of `TestQueueFullLatchesDegraded` under race
then passed (test 12.63s, package 13.660s), including actual whole-drain validation
of 1,025 accepted completions plus the future item. This narrows the observation
to suite/load sensitivity but does not replace either failed full race entry.

## Local preservation

The two conflicting untracked main design/plan copies were copied, SHA-256
verified and then moved into the workspace-sibling backup directory
`.integration-backups/2026-10-09-squash-main-079e10e3/`. That backup also contains
the original refs/status, binary working-tree/index patches, untracked diagnostics
test and the local skill file. The skill file remains unchanged in main.

The backup manifest and every copied file were verified after squash. No worktree
or branch cleanup is part of this integration. This records local integration;
remote push, CI and publication require their own actual results.

## Authorized performance repair after the failed checks

The two failed complete race entries above are retained as actual RED evidence.
An isolated queue CPU profile sampled 2.24 seconds in `Store.Complete`, including
1.85 seconds in repeated SQLite statement compilation. The repair prepares four
fixed completion statements on the existing bounded writer pool after successful
schema validation and reuses them through `tx.StmtContext`. Each completion still
owns its original transaction, checks all guarded metadata, atomically updates
the request and frozen binding activity, and respects cancellation. Store Close
owns the statement handles and both pools, including partial preparation failure.

The diagnostic after reuse passed the original real whole-drain oracle and took
8.43 seconds versus 11.57 seconds before; sampled completion CPU fell to 0.49
seconds. These are individual measurements, not a host-independent timing promise.
The after profile included a provisional equivalent byte-length optimization;
that optimization was subsequently withdrawn because it did not show a clear
snapshot benefit. The final production delta contains only fixed SQL reuse.

Snapshot-specific measurements kept all 10,000 bindings/requests and the real
500ms deadline. A same-fixture 2MiB/8MiB/2MiB page-cache comparison did not establish
a benefit, so no cache-size change was made. Query-plan inspection confirmed the
recent-request query already performs bounded rowid lookups. The temporary
snapshot profile instrumentation was restored byte-for-byte, and the diagnostic
fixture was moved outside the repository before final verification. No original
test, resource limit, assertion or retry policy was changed. Package scheduling
was subsequently adjusted only in the race orchestrator, as recorded below.

Independent read-only review of the prepared-statement delta found no material
correctness issue in transaction ownership, cancellation, corruption refusal,
missing-binding handling or cleanup. The provisional byte-length change is not
part of the final reviewed implementation.

Fresh SQL-reuse-tree Go full-suite tests, TUI 239/0, TypeScript, build and vet
passed. The complete race entry with the original parallel package scheduling
then passed the prior queue-drain and 10,000-binding cases, but the historical
provider test still exceeded its 500ms reader (508.860167ms). The internal step
failed after 3m6.147s, so integration was not reached. This third failure is
retained, not converted into PASS.

An isolated historical test with temporary CPU profiling passed; the profile
showed SQLite execution/row-reading cost rather than a clear compilation hotspot.
All temporary profile edits were restored. The race orchestrator now uses
`go test -race -p=1 ./internal/... -count=1`: independent package test binaries run
sequentially, while their real goroutine/parallel tests, race instrumentation,
original assertions and deadlines remain unchanged. The full integration race
step is unchanged and still follows the internal step. The fresh complete entry
with this explicit scheduling fix passed. This is not evidence of production
availability under arbitrary CPU load or of passing the earlier parallel-package
race entry.

## Final closure

- Final production/verification delta against source `085b9f5` is exactly the two
  Store files plus `scripts/verify/main.go`; this record is the only added file.
- Original timed tests and fixtures (`snapshot_test.go`, `hot_snapshot_test.go`,
  `completion_queue_test.go`) remained byte-identical to the reviewed source.
- Fresh final-source normal full Go suite, TUI 239/0, root TypeScript, build and
  vet passed. The verifier selftest also passed after the scheduling change.
- Complete repaired race entry: internal packages PASS in 5m59.021s (including
  app 181.243s and Store 123.031s); complete integration PASS in 1m12.498s
  (test package 70.252s); `verify: entry=race OK`, exit 0. No race warning observed.
- Independent read-only final review approved fixed SQL reuse and the explicit
  package scheduling change, with no material findings. Its claim is race
  correctness under this scheduling, not timing under simultaneous unrelated
  test-package workloads.
- Formatting and both staged/unstaged whitespace checks passed. CPU profiles and
  original diagnostic fixtures were preserved in the sibling backup directory.
- The final local main commit squashes the 18 source commits and these repairs;
  source branches/worktrees and archives remain intact. Native Windows/Linux,
  new native packages, real providers/OpenCode, remote CI and release publication
  remain unperformed in this task.
