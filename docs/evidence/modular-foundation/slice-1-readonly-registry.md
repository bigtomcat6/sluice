# Slice 1 — shadow read-only registry: offline evidence

> 状态时点说明：本文是验证时的未提交候选记录；用户后续已授权提交并合并到 main，具体 SHA 以 Git 历史/集成回执为准。本次任务仅提交功能分支，合并由下一独立任务执行；push/PR/release 未授权。下文未提交/待授权措辞保留原验证时点。

**Current: post-fix independent SPEC PASS / QUALITY PASS / READY; tester PASS.**
Reviewer `ses_ef7425d07ffeqvsoNYQe5JygK4` confirmed the five-table strict-enabled
P2 ADDRESSED, no new material finding (controller/user-supplied conclusion,
recorded here; no separate original reviewer report was filed). Independent tester
`ses_ef7425cfcffeoFfD3CkH64B6Lk` actually reran 25 commands after the fix, all exit 0;
full Bun 225/0. See the current section below and [中文交付报告](final-handoff.md).
Earlier source/archive hashes and `final-validation-report.md` are **pre-fix
history only**; the current tester report is `final-validation-after-fix-report.md`.

## What this candidate does (and does not do)

V1 still routes from the configuration loaded at startup. The additive registry
is shadow metadata, imported once and inspected through the existing read-only
control snapshot. Drift does not rewrite TOML or registry rows. Startup rejects
invalid/partial state before listening; runtime read failures make the snapshot
unavailable/stale without adding a traffic latch, fallback or automatic shutdown.
There is no hot reload, management API, secret backend, endpoint switch/CAS,
migration 003, automatic downgrade, or Slice 2 work.

This is an **uncommitted dirty candidate**, independently reviewed/tested and
awaiting user acceptance, not a release or a clean worktree. No commit,
stage, push, merge, release workflow, live provider or audit command was run.
All traffic tests use synthetic providers; binary drills use only loopback health
and inspection. No real credentials or provider DNS/payment were involved.

## Pre-fix identity and environment (historical)

- Canonical product base, execution-start HEAD and final HEAD:
  `990f20a443da3a0f30b69d739aa122fa3bfd11ee`.
- Branch: `feature/registry-readonly-slice-1`; worktree dirty; index empty.
- First receipted T8 run: `2026-10-04T20:29:20Z` (UTC). Final delivered suite:
  `2026-10-04T21:00:27Z`–`21:03:00Z`; earlier failures retained separately.
- Explicit Go: `$HOME/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.25.0.darwin-arm64/bin/go`;
  Go/GOROOT `go1.25.0` / corresponding cached toolchain root; `GOTOOLCHAIN=local`.
- Local pinned Bun `1.3.14`; TypeScript `5.9.2`; matching Bun types `1.3.14`.
  OpenTUI core/solid `0.5.11`, Solid `1.9.15`; repository bunfig preload unchanged.
- Candidate source-manifest SHA-256:
  `f776051f23cdbaefc8d2009d0ac27d1f09b5d6f0bed9f3d05a43568ed9e43807`.
  This hashes the sorted changed tracked **and untracked** non-document source
  file hashes, not a claim that dirty bytes are committed under HEAD. Document
  and cumulative review-diff hashes are recorded separately in the task receipts.
- Dirty runtime/build-source manifest SHA-256 (same definition, excluding test
  files): `f6286c2553e267782f235616d976368dc9ee1247bddfb5f079400443f311d53b`.
  At that pre-fix handoff, no runtime/build source changed after the native run;
  later additions were test/evidence only. These hashes are provenance receipts,
  not a substitute for the archive/executable byte hashes below.
- Approved R0.3 spec SHA-256:
  `007db9d57c2102ec9e37037dfa70e6bca31635c0776d5df1b0de6accc810a0dc`.
- Approved Slice 1 plan SHA-256:
  `36bce1681b8fb80fad0377aacc0b00cdb664501b846f576bb46e1c8cc6f21cfe`.
- Unchanged 001 migration SHA-256:
  `9e5d97d3519592071cd63923b24f8a62863e22e52d0a4b3759e29a7346666199`.

## Pre-fix actual regression results (historical; retained)

| Oracle | Result |
|---|---|
| Fixed 05:00 off-peak / 06:00 peak choosing before and after bootstrap | PASS: actual Go / OpenRouter targets unchanged |
| Success and selected 503, both targets, both band crossings | PASS: one selected attempt per request; zero other attempts; no retry/fallback |
| Existing binding fingerprint-reference change | PASS: actual request persisted binding, service reconstructed on same DB with changed config; conflict, zero new network/resolution, binding and shadow unchanged |
| 24-hour exact expiry, in-flight protection, durable restart pinning | PASS: existing session suite rerun, not replaced |
| Full Core registry timeout / actual SQLite ownership corruption | PASS: unavailable registry, unknown match/null checked time/empty non-null arrays; V1 traffic and owned shutdown unchanged |
| Next startup with bad ownership, marker or partial completion | PASS: rejected before listening; no repair or degraded-start option |
| Valid effective drift | PASS: current loaded TOML still drives V1; TOML and shadow unchanged |
| Ignored Go policy negative / effective OR policy positive | PASS: typed-projection tests rerun |
| DB/WAL, REST/SSE, human/JSON CLI, rendered TUI, errors/logs redaction | PASS: synthetic-sentinel oracles; references and source fingerprint not exposed |
| Whole legal snapshot with 100 sessions / 50 requests / all registry arrays | PASS: escaped-text 130,339 bytes; UTF-8 116,259 bytes; both below 524,288 |
| Contract and compatibility | PASS: OpenAPI/Go/TS zero diff; strict-known rejection and additive tolerance; compiled identity checks |
| TUI 80×24 / 60×16, warnings, navigation, stale state | PASS: actual Bun TUI suite, 222 tests / 0 failures |
| Read-only scope / dependencies | PASS: only snapshot/events GET; five read-only screens; migration latest 2; V1 request path unchanged; no new runtime dependency |

Regression tests for behavior already implemented by T0–7 are **characterization**,
not fabricated RED. The new native identity gate had a genuine missing-gate RED,
then GREEN; real shell smoke also first failed on its obsolete navigation oracle.
No app/store/session/upstream production change was needed in T8. Only the shell
smoke was updated to the five-screen UX and a strict, content-free identity check;
the existing strict four-field control-selftest validator was preserved.

## Pre-fix migration and recovery — actual synthetic drill (historical; retained)

Fresh 001→002/import/reopen and the preserved T0 real V1 fixture→002→import/reopen
passed with the actual new binary. Direct migration comparison preserved both
legacy tables' rows/columns and the 001 ledger checksum. Startup's existing
interrupted-request recovery is intentionally separate from that migration oracle.
Seed counts were **2 / 2 / 1 / 2 / 1** and one completed version-1 marker; reopen
did not rewrite it. Ordinary fresh/upgraded snapshots were 3,511 / 4,465 bytes.

Eight seed IDs: `legacy-opencode-go`, `legacy-openrouter`,
`legacy-opencode-go-default`, `legacy-openrouter-default`,
`deepseek-v4.1-flash`, `legacy-opencode-go-deepseek-v4.1-flash`,
`legacy-openrouter-deepseek-v4.1-flash`, `default`.

The two failed-transaction oracles remain distinct and were rerun:

1. **002 migration failure** (DDL/surface/checksum/ledger/commit/cancellation):
   original V1 schema/ledger/rows/bytes preserved, no partial registry, no early WAL.
2. **Bootstrap failure** (every insertion/marker/before-commit fault/cancellation):
   schema 002 remains committed; all five tables empty and no completion marker.

The preserved old binary rejected the upgraded 002 state with exit **3** and
`store_schema_too_new`; listeners stayed closed and the DB/sidecar set and hashes
were unchanged. After full stop, restoring the exact original consistent V1
backup allowed that same old binary to serve/reopen successfully. This discards
metadata after backup; it is **not** automatic downgrade or guessed history rewrite.
The original T0 fixture and old binary were not overwritten.

## Pre-fix native package — darwin/arm64 only (historical; retained)

Run root (private, unique; no T0 stage/archive overwritten):
`$HOME/Git/How/How/ModelRouter/model-router-registry-readonly/dist/slice-1-checks/native-package.5e946b17/`

Download/useful local archive:
`registry-readonly.native-tested.tar.gz` in that run root.

| Bytes | SHA-256 |
|---|---|
| Provisional archive | `7b5b4da0128756f150a12fdb35bc34778faef7a5904ec8de4c9bb9317f1ad71e` |
| Provisional sidecar file | `227ee3d43f4786a72baeb43c8b255115296c2d351a4b241860253a1e8b347bd1` |
| Native-tested archive | `63fa60f8a1e4f06c414576b2e3d94c17a93dd4e0ce8fe9c74276de207bd8e5ea` |
| Native-tested sidecar file | `2c3ac8437a7e0eee4d043cc95a79006d1ed63175ea30e970de1f0d24a2015cad` |
| Stage Core | `5d5e69400986ecf0f50d19c2422ff4840ac31f43c29c38b6047289c44f615b95` |
| Stage TUI | `174a85ec5b9e0f609e12d7fd16fd3a4498fa08d3ed18b765b23273809a49ecd6` |

Version `0.1.0-registry-readonly`, actual HEAD commit above, Core version output,
real control snapshot, compiled TUI selftest and build inventory agree exactly.
Provisional manifest is `NOT_RUN / tested_native=false`; only after its shell
smoke and two verify checks succeeded was a **different** final archive created
with `NOT_RUN / tested_native=true`, tested OS **macOS 26.3.1 (Build 25D2128)**.
Final bytes passed shell smoke, verify/reverify and the original
`TestActualPackageSmoke` with an absolute `ROUTER_TEST_ARCHIVE`. Sidecars were
checked separately against actual archive hashes; provisional bytes stayed
immutable. Maturity was not promoted to PASS and nothing was published.

Both shell smokes used a private cwd/HOME and an allowlisted PATH proving Bun,
Node and Go unresolved. A compiled TUI paired with a different-identity synthetic
loopback Core rejected it (exit 1), read snapshot once, attempted no events/retry,
and emitted no unsafe output. Missing native library / inline-secret scenarios
remain covered by the existing startup tests; no cross-OS native PASS is inferred.

## Pre-fix required commands and honest limitations (historical; retained)

All these final runs exited **0**, with fresh logs/UTC receipts: `verify fast`,
`verify integration`, `verify race`, `verify platform`, `go test ./... -count=1`,
`go vet ./...`, CGO-disabled store tests, focused store tests, all control tests,
root TypeScript, read-only/dependency scope check, contract zero-diff check and
`git diff --check`. The real Core build and native build/package also exited 0.

- **SKIP (existing baseline):** `TestPermissionDeniedDoesNotModifyFile` uses 0500
  and Open succeeds here. UID/owner were 501, and private OS probes confirmed
  real EACCES for creation at 0500 and reading/creation at 0000. Its printed
  “privileges” explanation is not supported by that evidence; Open success does
  not prove a WAL-creating query can write. The new 0000 traversal-denial test
  really observed OS permission denial and preserved original bytes. It does
  not claim the old 0500 query/write scenario was tested. No sudo/change-user,
  global setting or permission weakening was used.
- **NOT_RUN (optional generic platform discovery):** the legacy `dist/router-tui`
  discovery reported no artifact. The separately produced new archive passed
  actual native gates above; no old artifact PASS was reused.
- **NOT_RUN:** Linux/Windows native packages, live/audit/paid-provider operations,
  release publication, independent final review/tester, and commit/push/merge.
- Initial failed smoke runs, test-fixture errors and one interrupted aggregate
  suite remain in receipts. Required commands were subsequently rerun fully;
  none is labeled PASS merely from a cached/partial old run.

## Pre-fix detailed receipts (historical; retained)

Relative to the repository, the private execution record is
`.superpowers/sdd/2026-10-04-registry-readonly-slice-plan/`:

- `task-8-report.md`: complete command/results, failure attribution, coverage and
  cumulative diff hashes; no claim of independent final review.
- `task-8-receipts.jsonl`, `task-8-delivered-final-*.log`, `task-8-facts.json`: exact command,
  exits, timings, source inventory and log/document/artifact hashes.
- `review-8.diff`: T8-only tests/smoke/quickstart/evidence plus approved intent docs.
- `final-review.diff`: complete HEAD-to-worktree tracked and untracked source/docs,
  excluding execution scratch, dependencies and dist binaries.
- Native run root: `receipts.jsonl`, `stage/build-inventory.json`,
  `provisional-smoke.log`, `final-smoke.log`, `actual-package.log`,
  `provisional-immutable.json`, `bytes-verified.json`, both archives/sidecars.
- Actual final recovery drill:
  `dist/slice-1-checks/registry-drill.j55apgm4/results.json` and `receipts.jsonl`
  (repeated successfully at `2026-10-04T20:57:28Z`–`20:57:30Z`).

The public evidence is content-free: no key bytes, sensitive reference literals,
configuration fingerprint, raw upstream content or request bodies are recorded.

## Current post-fix candidate — independent review/tester PASS

Status: **AUTHORIZED_EXECUTED_READONLY_REVIEWED**. T0–T8 and the final fix scope
are complete, awaiting user acceptance; conditional commit gates remain SKIP.
Independent reviewer confirmed P2 ADDRESSED / SPEC PASS / QUALITY PASS / READY,
no new material issue. Independent tester ran UTC
`2026-10-04T21:33:55Z`–`21:37:42Z`: 25 fresh commands, all exit 0, no timeout;
fast Bun222/0 and full apps+scripts Bun225/0 (1550 assertions). Exact post-fix
commands/log hashes are in `final-validation-after-fix-report.md`, `.json` and
`final-validation-after-fix-receipts.jsonl` under the private workspace below.
These are actual post-fix runs, not substitution of pre-fix results.

Current archive verify/reverify, original absolute-path ActualPackageSmoke and
separate real stripped-PATH shell smoke passed. Fresh extraction matched executable
identity; actual human+JSON CLI **18 fresh + 18 drift** commands passed with TOML
and all five metadata tables unchanged. Fresh/V1 migration/reopen, old-binary safe
refusal and stop/restore drill, compiled TUI mismatch rejection passed. Expected
refusal exits 3/1 are successful negative oracles, not failed validation commands.
The tester's scratch-runner authoring errors preceded product execution and remain
in raw receipts; no product failure was observed. Native verification is macOS only;
manifest remains **maturity NOT_RUN / tested_native true**, not release PASS.

Independent whole-slice review found one P2: `database/sql` converted persisted
SQLite TEXT booleans into Go bool, allowing CHECK-invalid enabled values to
appear valid. The five registry reads now use a local scanner accepting only
actual `int64` 0/1 before assigning bool. All failures return static
`registry_invalid` without raw driver/record content. No DDL, migration/history,
domain architecture, wire validator, V1 request path or Core lifecycle changed.

Genuine RED `task-8-finalfix-red.log` (exit 1): all five tables × both TEXT values
were incorrectly accepted; startup reached listen; live Core kept publishing
ready. Independently checked `typeof(enabled)=text` and `enabled IN (0,1)=0`
prove each corrupt fixture. Injection uses a separate test connection after
complete synthetic bootstrap and restores `ignore_check_constraints=OFF`.
GREEN `task-8-finalfix-green.log` (exit 0) rejects all ten corrupt fixtures,
accepts integer 0/1 on all five tables, returns no partial data and preserves
DB/sidecar bytes. Startup rejects before either listener and releases lock;
live producer publishes unavailable/unknown/null time/non-null empty arrays,
chat admission remains successful with selected Go1/other0 and normal shutdown;
the same corrupt DB fails closed on the next startup.

Fresh required suite ran UTC `2026-10-04T21:21:29Z`–`21:24:07Z`:
fast (Go + Bun222/0), integration, internal+integration race, platform, root Go,
vet, CGO0 store, focused store/control/regression, root tsc, generated-contract
zero diff (no update flag), scope and diff-check all exit 0. Exact commands,
timings/exits are appended to `task-8-receipts.jsonl`; logs have prefix
`task-8-finalfix-final-`. No pre-fix PASS is substituted for this run.

**New current native archive (absolute path):**
`$HOME/Git/How/How/ModelRouter/model-router-registry-readonly/dist/slice-1-checks/native-package.j2qbwsdw/registry-readonly.native-tested.tar.gz`

- Final SHA-256 `bf283fd6f74b34bcbdd8bdac8f794c18da38ba481756ebe75233f4dcf697274f`.
- Fresh provisional SHA-256 `a597b56bbc9701aac8cf92ea008828497853188e8c4aeb6d7fa1b90a5e8db4d9`.
- Real A/B/C: provisional NOT_RUN/nativefalse → verify/shell smoke/reverify 0;
  distinct NOT_RUN/nativetrue archive → verify/shell smoke/reverify 0;
  absolute-path original ActualPackageSmoke 0. Both external sidecars match;
  provisional immutable. macOS26.3.1/build25D2128, darwin/arm64 only.
- Both real smoke logs contain `NATIVE_IDENTITY_OK`, `CONTROL_WIRE_OK` and
  `SMOKE_PASS Darwin`: compiled TUI, live Core, version and manifest agree.
  HEAD remains `990f20a443da3a0f30b69d739aa122fa3bfd11ee`; dirty runtime/build
  source manifest SHA `7d61d6c99ce5e59f44f98681d9b259dbcb0ae98c326820af15d6b8ec902aae53`;
  complete non-doc source manifest SHA
  `ce2bec59058d4ee755e49286a6ac7df6e9e752e0166a5abe73271a7aeac51ef7`.
  These reflect current source bytes, not committed/reproducible HEAD code.
- Fresh new-binary migration/recovery drill `registry-drill.mitgwfb0` exit 0:
  fresh/bootstrap/reopen, preserved V1→002/history/checksum, no drift writes,
  old binary expected refusal3/no listeners/unchanged bytes, fully stopped
  original V1 restore/reopen, actual compiled TUI mismatch1/one read/no events.

Old `native-package.5e946b17` archive and `final-validation-report.md` are
**pre-fix historical evidence**, no longer the current source/package candidate.
Old failed/successful archives, logs and full receipts are unchanged. Current
details: `scratch/final-fix-report.md`, `final-fix-facts.json`, `final-fix.diff`,
`final-review-after-fix.diff`; task-8 facts/handoff append explicit supersession.
Existing 0500 permission SKIP/query-write gap and optional generic native discovery
NOT_RUN remain; Linux/Windows native, paid/live/audit/release/Slice2 NOT_RUN.
No commits/staging/push/merge or nested agents in this docs-only handoff. The
fix-wave results above are implementer receipts; independent **post-fix** acceptance
is now recorded at this section's opening. No Linux/Windows/live/audit/release or
Slice 2 acceptance is inferred. Latest document checksums and docs-only source/archive
invariance receipt: `latest-document-checksums.json`, `docs-only-handoff-receipt.json`.
