# Configured endpoints — actual validation, not release acceptance

## Current final status — authorized T0–T18 complete, user acceptance pending

Controller `S/progress.md` records final fix reviewer
`ses_ef1cfb3e0ffeo79BB5Ce3dk5RJ`: **SPEC PASS / QUALITY PASS**, three P2s and help
P3 addressed, no new material finding. Independent tester
`ses_ef1cfb39fffep71PH770cDQYlM` independently reran **38 commands: 36 exit0,
2 expected exit2**, no unexpected failures/timeouts. Full Go **2072 pass-events /
14 SKIP /0 fail**, full Bun **269/0**, fast Bun266/0, root TS **0 diagnostics**.
This documentation-only closeout completes the authorized T0–T18 delivery; only
user acceptance and separately authorized commit/merge or publish/live decisions
remain. No release, main integration, commit or provider probe occurred.

Current absolute archive:
`$HOME/Git/How/How/ModelRouter/model-router-config-driven-endpoints/.superpowers/sdd/2026-10-05-config-driven-endpoints-plan/logs/final-fix-native-6ttdi9i6/native-tested.tar.gz`

- SHA256 **`bda4c186a4c71b3a4884b1aea4b3a26ed6caf584b238768e488d10b914513f5e`**;
  **32527420 bytes**, version **`0.1.0-configured-dev-d16ff063b9af`**.
- Manifest **maturity NOT_RUN / tested_native=true**, macOS arm64 only; dirty
  baseline HEAD/Commit `d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0`, feature branch,
  **not merged to main**. Runtime manifest `d16ff063b9af5734ba7fe1846af6439b10ca8458d1bc269b7859e43741327d44`.
- Definitive independent post-fix command table, exact14 SKIPs and seals:
  `S/scratch/final-validation-after-fix-report.md`, `scratch/after-fix-independent/`.
  Fix RED/GREEN provenance: `S/scratch/final-fix-report.md`, `final-fix-rawreceipts/`.
  Earlier pending labels in those immutable author/tester reports describe their
  roles at writing time; current controller review closure is recorded above.
- Actual package tests (5 top-level, normal and race), native shell and extracted
  migration passed. **Fresh actually compiled different-Core pairing** was rerun
  independently: same build snapshot1/events1/upstream0 succeeds; different valid
  injected build identity silently exits1/snapshot1/events0/upstream0. Counting
  proxy forwards real bytes, not fabricated build JSON. Pre-fix snapshot-JSON-only
  gap is no longer current. Synthetic mismatch Commit is not a Git commit.
- All inbound V2 JSON raw UTF-8 is checked before binding/credential/Start/dispatch;
  generic full Raw SSE frame is checked before comments/id/event/DONE handling.
  Legal Unicode/raw fragments remain intact. PS launch-owned status cleanup sticky
  failure latch protects directory retention; help now matches supported syntax.
  **PS Kill/Wait failure-runtime NOT_RUN**, not inferred from source/static PASS.

### Current14 root SKIPs and limits

The historical12 names below remain, plus `TestConfiguredActualPackageBuildPairing`
(absolute archive/different-Core opt-in absent in root run) and
`TestPowerShellStatusCleanupFailureLatch` (pwsh unavailable). Three archive opt-in
root SKIPs are separately discharged by actual-current-archive tests; root events
are never rewritten. All14 exact names/reasons are in the independent report.
Permission0500 remains SKIP; pwsh parser/runtime/raw capture/failure cleanup,
Windows DACL/Job/cursor/process/native, Linux native, real OpenCode/AI SDK/Harness,
real provider DNS/auth/live/paid/HardAudit and real-user upgrade/restore remain
**NOT_RUN**. No all-vendor complete API or reproducible-build guarantee. Native
Anthropic/Gemini/Responses, multimodal, query-auth/custom headers, hot reload,
CRUD/key backend, tool execution and retry/fallback were not implemented.
Tools/stream still default false; all three approved sample agents declare true.

### Documentation-only seal (not a new product test run)

`S/scratch/docs-only-checksums.json` and `docs-only-document-manifest.json` bind
this final documentation, with `docs-only-final.diff` and `final-acceptance-report.md`.
The manifest excludes itself. Before/after source **excluding changed documents**,
runtime135 files, tests/configs/locks, all4152 dependency files, old/current archives
and preexisting evidence are byte-compared. README/docs change means the old whole
source manifest is **not** the new whole-tree hash; old manifests stay immutable.
No package rebuild, metadata rewrite or product test rerun is needed for this
docs-only delta. Controller will fresh-verify the final documentation tree afterward.

## Historical pre-fix gates (superseded, retained verbatim below)

1. **Independent task review T0–T17: PASS**, per controller `progress.md` (each
   SPEC/QUALITY review, including bounded fixes). Historical implementer reports
   retain their then-pending wording; the controller's latest gate entries are
   authoritative for task closure, not retroactively edited receipts.
2. **T17 actual fresh tests / darwin-arm64 package bytes: PASS within stated scope**.
   Latest evidence is `logs/task17-4txgutw_/`, including enhanced tool-definition
   and strict per-prefix models oracles. This is not just a manifest-shape check.
3. **Final whole-source independent reviewer, independent tester, controller final
   gate and user acceptance: PENDING**. T18 authors docs and the review packet;
   it does not perform or impersonate these independent roles.

Scope root `S = .superpowers/sdd/2026-10-05-config-driven-endpoints-plan/` in
`$HOME/Git/How/How/ModelRouter/model-router-config-driven-endpoints`.
Source is uncommitted, HEAD/base
`d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0`, branch
`feature/config-driven-endpoints`, empty real index. **HEAD is the old baseline,
not a clean feature source identity.** Old main/D24/Slice1 do not possess or prove V2.

## Historical T17 artifact and source identity (not current)

| Identity | Actual value |
|---|---|
| Current archive | `S/logs/task17-4txgutw_/native-tested.tar.gz` |
| Archive SHA256 / bytes | `9bf68b5c3f33cb3a9248f7b62cd458fa08201d7315bd3758bc34952099f4ba9c` / 32,527,053 |
| Artifact Version | `0.1.0-configured-dev-2a92964d80d1` |
| Artifact Commit | `d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0` (baseline-only dirty candidate) |
| Original full source manifest | `2a92964d80d10074d69866c2523b4d9cb5a4ed278a8ef9e5d1c6946665e2d7a7` |
| T17 fix1 full source manifest | `8b519ba96bd4cc8afe28cfb42065ac7c12e9354ee894fd6462f1cdb49895df2d` |
| Historical runtime/build filtered manifest | `b74e0fea56c6490e704118d537a06041c64ba31a63c0d5683d5f2155299a6acf` |
| T17 production-labeled build-input manifest (also retains README) | `e765ff3e3ffcc6be3c6444b487f61d946aaff6638834bbae56f297bf4b2146c0` |
| Core / TUI SHA256 | `ca273767466320d3437a59cefdb938b462e8ed3a7989ef5f90fa79be1b20ce82` / `3d0729d572b167ad5a388ca455a2ac2341cd0281623900b1f408b098a9da67b0` |
| Native dylib SHA256 | `6855c9c93747ea620e95fa486ee792f5919c6f96f08faacdcc041f03cdc5cd4d` |
| Metadata | maturity **NOT_RUN**, tested_native=true, actual Mac OS only |

T17 fix1 changes tests, not runtime payload; its fresh new build/stage/package
compared byte-identically to the earlier payload. Deterministic packaging therefore
has the same SHA as the previous archive but a **new acceptance path/receipts**.
Version suffix and build-date input (`2026-10-05T21:48:21Z`) retain the original
runtime identity, not the fix1 full-source hash. Exact actual command UTC is in
each receipt. Approval context Oct 6 is not substituted for the host clock.

T18 adds documentation only. **No rebuild or archive rewriting.** New source/doc
hashes are appended separately in `S/logs/task18-docs/current-source-manifest.json`,
`documentation-append.json`, `documentation.sha256` and `checksums.sha256`.
The full current inventory includes the new evidence docs; its hash is in
`seal.json` outside that inventory (no self-referential hash). Old source/receipt
manifests stay immutable. Both historical T17 runtime/build filters include README, so a
docs-only README update can change that filter's recomputed value; it must **not**
be relabeled as changed executable identity. T18 separately seals actual
executable/build inputs **excluding README/docs and test-only files** in
`executable-source-manifest.json` and proves equality against the same T17 subset.
All code/tests/configs are also separately byte-compared against T17; archive
identity still refers to the actual tested bytes above.

## Historical fresh required T17 commands (then-latest fix1)

Environment: installed Go **1.25.0**, Bun **1.3.14**, TypeScript **5.9.2**, locked
OpenTUI **0.5.11**; macOS **26.3.1 / 25D2128 / arm64**.
`GOTOOLCHAIN=local`, `GOPROXY=off`; existing dependencies reused read-only, no
install/download. Exact tool paths are in `S/tools/env.sh` and `final-tools.log`.
All paths/commands below are scoped scratch. Each T17 `.json` receipt includes
actual argv/cwd/UTC/elapsed/exit, owned PID/PGID/reap/group-stop and log SHA/size.

| Command | Exit / latest receipt basename |
|---|---|
| `go run ./scripts/verify fast` | 0 / `fast` (266 Bun tests) |
| `go run ./scripts/verify integration` | 0 / `integration-env-corrected` |
| `go run ./scripts/verify race` | 0 / `race-outer-timeout-repeat`, full internal + integration |
| `go run ./scripts/verify platform` | 0 / `platform`, discovery NOT_RUN remains honest |
| `go test ./... -count=1` | 0 / `root-go` |
| `CGO_ENABLED=0 go test ./internal/store -count=1` | 0 / `cgo0` |
| `go vet ./...` | 0 / `vet` |
| `go build -o <new-private-root>/bin/router-new ./cmd/router` | 0 / `core-build` |
| `./node_modules/.bin/tsc --noEmit --project tsconfig.json` | 0 / `root-ts`, zero diagnostics |
| `go test ./internal/control -count=1` | 0 / `schema`, no update flag or source diff |
| `bun test --preload @opentui/solid/preload apps/tui scripts` | 0 / `full-bun`, 269 pass / 0 fail |
| `go test ./... -count=1 -json` | 0 / `root-json`, **2047 pass events, 12 skip events, 0 fail** |
| Standard build / provisional+final package+verify | 0 / `build-native`, `provisional-*`, `final-*` |
| Actual final archive selector (2 tests) | 0 / `final-v2` |
| Final archive + mutation-oracle unit tests, `-race` (4 top-level tests) | 0 / `final-oracle-race`, then `final-positive-after-negative` |
| Three controlled tools/models negatives | **expected 1** / `final-negative-*`, oracle failures only |
| Final verify / diff / reverse packet | 0 / `final-verify-after`, `diff-check`, `packet-check` |

Full argv (including selectors, build/package flags and archive overrides), every
exit, receipt/log hash and task/phase packet hash are indexed in the separate
`S/logs/task18-docs/evidence-index.json`. Earlier named redaction/history/profile/
rollback tests remain in `S/logs/task17-ti7b6fw_/named-scope-redaction.*`; the latest
full suites include them. These are provenance references, not T18 re-execution.

### Actual extracted-byte acceptance

Both newly packaged provisional/final archives executed their **own** Core/CLI/TUI,
private HOME/config/state, unrelated CWD and stripped developer-runtime PATH.
Local fake backends only; no external provider traffic. Shell smoke observed
`NATIVE_IDENTITY_OK`, `CONTROL_WIRE_OK`, `SMOKE_PASS Darwin`. It checks same-build
API2 TUI, auth/token separation, native inventory, reopen and terminal markers.

The enhanced V2 oracle parses actual print-fragment baseURLs, checks complete
tools definitions every initial/continuation round (opaque integer preserved),
strictly decodes every prefixed models list as exactly router, performs all three
agents' nonstream/stream tool-result cycles, shared-session namespaces, restart,
old A pinning/new B selection and denied wrong models/tokens. **22 actual requests,
plan=8/code=8/review=6, four durable V2 bindings**. A separately authored historical
V1 store fixture yields a fifth binding/23rd retained request; **not a V1 provider
dispatch claim**. Standard shell smoke independently exercises packaged V1.

T15 migration/old-denial/backup/restore/mode drills also run against the **extracted
new Core**, preserved T0 old binary, stopped synthetic002 backups and same-owned
installation secrets. Old binary rejects003 at exit3 without DB/sidecar mutation;
restored002 serves/reopens and lacks post-backup records. See
[migration recovery](migration-recovery.md) for phase-specific mutation boundaries.

### Historical12 real root JSON SKIP events (current14 described above)

These names are extracted from **latest** T17 `root-json.log`, not guessed from a
previous baseline. Parent package skip events are not counted as test skips.

| Package suffix / test | Reason / remaining scope |
|---|---|
| internal/platform / `TestNativePrivateObjectPolicy` | native Windows policy not available on Darwin |
| internal/config / `TestOpenCodeCredentialFileOnWindows` | Windows-only credential-file behavior |
| tests/platform / `TestConfiguredActualPackageEndpoints` | root run has no opt-in archive |
| tests/platform / `TestPowerShellFrameBytesNativeCommandCapture` | native Windows/PowerShell capture |
| tests/platform / `TestPackageSmokeAPI2Status/pwsh` | pwsh unavailable (subtest skip) |
| tests/platform / `TestPowerShellControlSelftestAPI2` | native Windows/PowerShell execution |
| tests/platform / `TestActualPackageSmoke` | root run has no opt-in archive |
| tests/platform / `TestPowerShellSmokeCommandGates` | pwsh unavailable |
| tests/platform / `TestPowerShellControlSelftestWorkingDirectory` | native Windows process semantics |
| tests/platform / `TestPowerShellSmokeIndependentObserverCleanup` | native Windows observer/Job cleanup |
| tests/platform / `TestPowerShellTUIRootRetention` | pwsh unavailable |
| internal/store / `TestPermissionDeniedDoesNotModifyFile` | host privileges ignore original0500 directory restriction |

The **separate supplied-archive native gates** pass for the two archive opt-in
tests; this does not rewrite root SKIP events or turn other native tests green.
Windows/Linux native, pwsh AST/parser/runtime/raw-byte capture/Job/console cursor
restoration, real OpenCode/AI SDK installations/versions/Harness, real providers/
auth/DNS, paid traffic, live doctor, real user upgrade/restore, Hard-Audit and release
are **NOT_RUN**. Source-script checks on Mac are not Windows runtime evidence.

## Historical initial T18 documentation acceptance

RED is a **documentation gap**, not invented runtime failure: original quickstart
only described deepseek-auto/API1/schema002 and could not guide complete V2 or
three-Provider tools. It is corrected in [quickstart](../../quickstart.md).
T18 directly ran the already-built T17 binary's help/version, offline example
check/print, invalid `--source`/unsupported `--context` rejection, and V2 live-gate
unsupported rejection, with a **nonexistent scratch state path**. No state/token
creation, init/serve/provider/real-state operation or build was performed.
Every receipt is in `S/logs/task18-docs/`; schema/flags/path/code self-checks and
reverse applicability of both packets are recorded there. The CLI help omission
is disclosed, not silently fixed by changing product code.

All initial failures and characterization limits remain visible in
[final handoff](final-handoff.md); settled spec and plan only receive execution
status appends. Historical D24/Slice1/baseline/migration evidence remains unchanged.

## Historical consolidated final fix delivery (review then PENDING, now passed)

This append supersedes the earlier **current** artifact/source labels above.
The old `9bf68b5c…` archives and pre-fix independent tester's
`S/scratch/final-validation-report.md` remain immutable **historical evidence**;
their PASS is not acceptance of this changed runtime. No normative spec/plan,
dependency, migration001/002, API/schema or old receipt was edited.

The authorized single fix wave adds sticky Windows status-cleanup ownership,
V2 inbound raw UTF-8 rejection, complete generic SSE-frame UTF-8 rejection and
accurate help text, plus actual different-Core pairing acceptance. V1 validation
and legacy relay profiles are unchanged. TDD assertions failed first in
`scratch/final-fix-rawreceipts/red.log`, then passed; PowerShell's failure-path
oracle is **static contract evidence only** on this host. Its runnable fake
Kill/Wait-throw/Wait-false/normal/sticky-latch test explicitly SKIPs without pwsh.
No installation or fabricated PowerShell runtime PASS.

After the last code/test edit, fresh receipts in
`S/scratch/final-fix-rawreceipts/final-*.json` record exit0 for verify
fast/integration/race/platform, root Go JSON, CGO0 store, vet, build, root TS,
schema without update, complete Bun, and owning scope/proof tests. Root Go:
**2072 passed test events, 14 skips, 0 failures**; fast Bun **266/0**, complete
Bun **269/0**. Scope covers three synthetic subagents' complete tools/stream/
restart cycles, UTF-8/raw-schema/big integers, source/projection/CLI/redaction,
capacity (actual producer **394931 bytes**), migration/refusal/restore and V1
regressions. Exact names, all skip reasons and receipts are in
`go-events.json` / `final-validation-audit.json`, not inferred from an old PASS.
The 14 skips include the two newly added opt-in pairing / pwsh cleanup tests;
supplied-archive acceptance separately discharges pairing, not Windows runtime.

### New actual darwin/arm64 archive

Absolute path:
`$HOME/Git/How/How/ModelRouter/model-router-config-driven-endpoints/.superpowers/sdd/2026-10-05-config-driven-endpoints-plan/logs/final-fix-native-6ttdi9i6/native-tested.tar.gz`

- **SHA256:** `bda4c186a4c71b3a4884b1aea4b3a26ed6caf584b238768e488d10b914513f5e`
  (**32527420 bytes**).
- **Version:** `0.1.0-configured-dev-d16ff063b9af`.
- Actual HEAD/Commit: `d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0`, still dirty,
  uncommitted feature source. No new commit is claimed.
- Actual build-date input: `2026-10-05T23:12:41Z` (host UTC, not fabricated to
  match the authorization date).
- Runtime/build-input manifest SHA:
  `d16ff063b9af5734ba7fe1846af6439b10ca8458d1bc269b7859e43741327d44`.
  The Version suffix now derives from this real runtime manifest, excluding
  docs/test-only files; it includes the changed smoke/build inputs.
- Build-time full dirty source manifest SHA:
  `4a4fcb3bee9eba41d6de30dc770b43113ed1c3c6953ab952f690587e4bbf6f17`.
  This documentation append is additionally bound by the final current-source
  manifest in `scratch/final-fix-rawreceipts/`; executable inputs rehash equal.

Standard builder created a **new unique native stage**. Standard packager first
created `candidate.tar.gz` with NOT_RUN/native=false; real shell smoke, enhanced
configured oracle, migration drill and actual pairing passed before a distinct
final archive was produced with **NOT_RUN/native=true**. Both archives were
actually executed and verified, their external SHA sidecars match, provisional
bytes stay immutable, and Core/TUI/license/native payload hashes are equal.
Final absolute-archive original `TestActualPackageSmoke`, configured tools/models
oracle and new pairing passed again, including `-race`. Shell observed
`NATIVE_IDENTITY_OK`, `CONTROL_WIRE_OK`, `SMOKE_PASS Darwin`; extracted final Core
also passed the old-binary003 denial / original002 stopped-restore drill.

Same-package TUI against current Core: connected, **1 snapshot / 1 events /
0 upstream**. Against a second **actually compiled same-source Core**, injected
Version `0.1.0-configured-mismatch-d16ff063b9af` and valid synthetic Commit
`1111111111111111111111111111111111111111`: **silent exit1, 1 snapshot / 0 events /
0 upstream**, no blind retry. The mismatch Commit is a deliberately injected
test identity, not a repository commit. The proxy only counts and forwards
actual Core bytes; it does not mutate JSON. Both use private config/tokens/state
and empty child PATH. Pairing receipts are `provisional-pairing`,
`final-enhanced`, `final-enhanced-race` in the new native root.

All 4152 reused dependency files rehash unchanged. Original schema,001/002,
old binary, snapshots, archives/logs/manifests/failure receipts are byte-preserved;
index remains empty. Initial new-oracle private-directory-mode failure and old
static deletion-predicate mismatch are retained, corrected in bounded test-only
changes, and the entire required suite reran afterward. Neither is hidden as PASS.

**Still NOT_RUN:** pwsh parser/runtime and Windows Kill/Wait/Job/cursor behavior;
native Linux/Windows packages; actual OpenCode/SDK client execution; real userdata,
providers/DNS/credentials/live doctor/paid traffic; release. Permission0500 host
skip remains. Final independent whole-source review and post-fix independent
tester acceptance are **PENDING**, not replaced by this implementer's receipts.
