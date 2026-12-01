# Provider accounts — M1 implementation evidence

Date: **2026-10-13** (UTC). Acceptance/precommit snapshot: **mandatory gates PASS; source correctness SPEC/QUALITY PASS, all three P2 CLOSED; documentation DOC SPEC/QUALITY PASS, both P2 CLOSED; M2 NOT_RUN/STOP**.
At validation: BASE/unchanged HEAD `f2b3c2dafff68bad6d590d5e65fe658e9251e5ab`
**plus dirty approved corrections**. HEAD alone does not identify validated bytes.
Validated source-file SHA256 manifest identity:
`da05a7705835ebe455262927ea54af4b44ea5e510b0fbbda84e782e201d955e4`.
Final commit identity is the containing Task13 git commit, unknown at this snapshot;
no own commit SHA is asserted. The controller's final receipt supplies overall
handoff, not new user approval. No API3 qualification or permission to start M2.

## Scope and provenance

Tasks were implemented/reviewed/committed in order **5 → 7 → 8 → 6 → 9 → 10 → 11 → 12**;
Task 13 validates and applies three approved final-review corrections to that
source. Commits: `28bbdcd`, `57a31b2`, `428fd96`,
`8de8cd3`, `216962c`, `bd56f4d`, `6467531`, `f2b3c2d`, respectively.
At validation this report was untracked alongside eight production corrections
and three added regression-test files (four top-level tests/twelve subtests).
The source inventory identifies validated bytes; this report will archive alongside
the approved corrections in one Task13 commit. No four-input specification/plan,
workflow, service, package/install or user-state change; at validation nothing was
staged or committed. Workers did not dispatch nested agents; the controller
orchestrated independent implementer/reviewer/tester work and reviews. No other
worktree actions by these workers.

Private proofs are under
`.superpowers/sdd/2026-10-12-tui-provider-accounts-implementation-plan/`:
`task-13-report.md` (historical fixwave §12, source/gate receipt §13, current
documentation receipt §14), `task-13-logs/final-fix-*.{log,json}`.
Current documentation metadata: `task-13-logs/evidence-v5.json`; it records the
supplied after-v4 review `ses_ecb315ea0ffe3rEyoyMuQOqGn0`, **DOC SPEC PASS /
QUALITY PASS, both P2 CLOSED**, not a new review or invented transcript.
Unchanged per-gate authority:
`task-13-logs/evidence-v4.json`, SHA256
`18560712b52de68eb6afecb1449325a1f2af5970c2c16694fac30c1c674c979d`.
V4 references immutable v3, source closure and the controller-authorized retry as
current per-gate authority; no gates were replayed in this documentation update.
Historical `task-13-logs/evidence-v3.json`, SHA256
`ead62cf25dddd23c46a3922197e60d993828e628aca0675f4a6d90a5f14af45b`.
It includes 470 source-file hashes, excludes docs/self-reference and ignored
scratch, preserves every RED/regression/performance failure and each command's
source identity. Initial six RED/GREEN attempts retained HEAD-only metadata;
their modified-byte hashes were not retroactively invented.
`final-fix-doc-receipt` verifies the final manifest hash/source/permissions.
The initial v3 build receipt remains historical: its inventory-label-only
correction distinguishes preexisting Task13 CLI tests from the four new fixes;
no runtime result or source hash changed.
Historical `task-13-logs/evidence-v2.json` is untouched, SHA256
`0b95a9e41075e5f4c5d9a1263b249c8008ade516475641a83e8018be330f5d36`.
It preserves exact argv, UTC times, nanosecond durations, exits, log hashes,
per-package/test/subtest events, skips, and input hashes. Private log directory
is 0700, evidence files 0600; commands use umask 022 and private fake HOME/XDG fixtures.

## Current per-gate validation — PASS, historical failure retained

Go counts below are **top-level / subtest PASS events**, including fuzz seeds,
not package counts or sums of repeated gates. `-json` adds output instrumentation
to the approved Go commands; race packages run serially with `-p=1`.

| Gate | PASS events | Package passes | Test skips | Exit / wall seconds |
|---|---:|---:|---:|---:|
| Eight Core packages, ordinary | 373 / 1190 | 8 | 3 | 0 / 26.731 |
| Same eight, race | 373 / 1190 | 8 | 3 | 0 / 177.370 |
| app/control/integration, full ordinary `-v` | 304 / 660 | 3 | 0 | 0 / 35.472 |
| Same three, pre-retry full race (historical failure) | 302 / 660 | 2 | 1 | **1 / 240.763** |
| Same three, controller-authorized original full race (current) | not captured | **3/3** | not captured | **0 / wall not captured** |

Exact final-source JSON stems are `final-fix-v3-{core8-ordinary,core8-race,
app-control-integration-ordinary,app-control-integration-race}`. All carry the
current source manifest above. Core8 exact package list:
`./internal/config ./internal/configured ./internal/credentials ./internal/session
./internal/store ./internal/catalog ./internal/upstream ./internal/gateway`;
ordinary `go test -json … -count=1`, race `go test -json -race -p=1 … -count=1`.
App/control/integration uses the exact three whole packages, ordinary additionally
`-v`. No timeout, logical budget, skip or row-density change.

**Current pending actual test-failure list and test-failure deferral list: EMPTY.**
The explicitly authorized subsequent original race command passed; it is the
current race-gate authority, not an API3 exemption or a claimed performance fix.
The historical pre-retry list contained one failure:
`internal/app::TestHotSnapshotProducerTruncatesToBounds`. The full10,000-row Store
read took **503.163875ms**, returning `store_snapshot_timeout` against the frozen
500ms bound. One test/one package failure; **zero race warnings**. Control and
integration passed. All four new correction tests and twelve subtests passed in
this same failed whole race run. At the v3 stop point, no retry was authorized or
performed. The later one-shot user/controller authorization and PASS receipt
below supersede that gate status, not the failed evidence. No Store optimization.

### Dated, hash-bound source closure and retry receipt — 2026-10-13 UTC

Reviewer `ses_ecb978812ffeVHxsxXxzxjsmO3`'s latest scoped source re-review closed
**P2.1/P2.2/P2.3, correctness SPEC PASS / QUALITY PASS**, on source manifest
`da05a7705835ebe455262927ea54af4b44ea5e510b0fbbda84e782e201d955e4`.
This verdict is supplied by the current user/controller handoff; this document
records it, not a new source review or an invented transcript. The initial
`m1-final-review.md` findings and v3's pending-review status remain historical.
At source closure the race gate was independently BLOCKED; the later explicitly
authorized original single retry now supplies PASS.

Private receipt `task-13-logs/source-closure-retry-receipt.json`, SHA256
`e8533791135821fc913fa27b806302dc617f6e52d754ebf8aedfccc03832461c`,
records fresh verification at **2026-10-13T10:37:04.504826+00:00**: all **470**
inventory entries/file hashes equal v3, including eight production correction
files and three regression files; 001/002/P/B/H/A equal the original hashes.
Source is still **BASE f2b3c2d + dirty approved corrections**, not HEAD alone.
No source/test changed in this evidence-only update; no stage/commit/gate replay.

Controller-observed `task-13-logs/controller-authorized-race-retry.log`, SHA256
`98de13f8d6caa39cec72cda775687ce95cb0af916da2368e52ee25b1df245a6a`:

```sh
umask 022 && uptime && go test -race -p=1 ./internal/app ./internal/control ./tests/integration -count=1
```

Pre-run uptime: `21:28 up 1 day, 6:45, 12 users, load averages 6.60 18.24 19.24`.
Observed **exit0, 3/3 packages, zero failed packages/race warnings**:
app **176.956s**, control **4.792s**, integration **68.928s**. Outer shell timeout
900000ms, not a test/production deadline change. Non-JSON output supplies no
independent top/sub/skip counts, retry snapshot latency, exact UTC start/end or
total command wall time; package durations are **not summed as wall time**.
Binding uses the controller's no-source/test-edit receipt plus fresh matching
inventory; no per-run hash capture is retroactively invented. This scope grants
**no further retry**, retry-until-green, optimization, skip or limit change.

### Other latest per-gate v3 receipts — actual source identities retained

Before strengthening the offline-env-1025 test to have the key present **before
startup**, all requested gates passed on identical production bytes, source
manifest `96f0dfbe4370794724b6c8761e9a1d58c48613b56d784b80645b59b6406373e0`.
Only `internal/app/task13_keys_test.go` changed afterwards; fresh per-file
comparison confirms all other hashes, including production bytes, are identical.
These remain the latest receipts for the other gates, not a newly executed
uninterrupted full passing sweep on final test bytes:

| Gate | PASS top/sub, packages, test skips | Exit / seconds |
|---|---|---:|
| Historical pre-strengthening Core8 ordinary / race | 373/1190;8;3 each | 0 / 26.980,207.951 |
| Historical pre-strengthening app/control/integration ordinary / race | 304/660;3;0 / 303/660;3;1 | 0 / 36.408,244.528 |
| jsonstrict/platform/tests-platform ordinary / race | 99/171;3;12 each | 0 / 4.580,9.466 |
| Whole Go ordinary | 822/2110;18;15 (+3no-test packages) | 0 / 40.000 |
| Tagged publication/precision/locks/identity ordinary / race | 8/7;3;0 each | 0 / 1.698,7.956 |
| Product identity ordinary / race | 1/0;1;0 each | 0 / 0.338,1.626 |
| Tagged full catalog ordinary / race | 3/14;1;0 each | 0 / 0.166,1.256 |

Both product/routertest compile-only checks passed with **zero tests**, not
runtime GREEN; both vet checks passed. Exact commands/per-file identities are in
v3, names and durations in current report§12. Supplemental/tagged/whole/compile/
vet/Python/Bun/TS/F/I/R were **NOT_RUN AGAIN** after the historical race failure;
only the authorized original full app/control/integration race was retried.

- Python: **67 passed**, 0 failed/skipped; wall 9.253s. M0 was 66; Task 6 added
  `test_schema3_fixture_accounts_and_env_scope` and migrated the existing fixture
  assertions to TOML3/private ordered env-reference accounts/Core-only key scope.
- Bun: exact required command passed **242**, failed **0**, skipped **0**,
  wall15.362s. No new JUnit-count run; v2's **242 leaf /242unique /0duplicates**
  measurement is explicitly historical. Native current summary242 is observed,
  not assumed from M0 or a JUnit duplicate count.
- TypeScript: exit 0, **0 diagnostics**. F/I/R wrappers were additionally run,
  each printed its own `verify: entry=… OK`: 45.066s / 35.399s / 405.440s.
  They supplement, not replace, the package gates.
- Compared with the original v2 whole-Go818/2098, the complete sweep822/2110 adds
  four top-level/twelve subtest PASS events (+16), not a sum of repeated gates.
  Original M0 comparison/relocation maps stay in v2 and report§5–6. Do not report
  earlier passing race event totals as the non-JSON retry's counters. The latest
  verified whole-suite JSON is 822/2110 (2932 events), 18 passing packages,
  15 test skips plus 3 no-test packages; 818/2098 is the different historical v2
  baseline, not a new measurement. Per-package/named skips remain report §4/§12.
  Every named Task9/precision/tagged identity alternative matched a runtime PASS
  in both modes; product `TestTestBuildIdentity=false`, routertest `true`.
  Compile-only or a no-match filter would not establish runtime PASS.

## Three accepted final-review correction proofs

1. **P2.1:** `TestAccountCandidateSnapshotBudgetPrecommit` runtime RED committed
   all100accounts; 100endpoints ×100accounts produced534881staticbytes, irreversibly
   above512KiB. The app-owned typed CompileCandidate closure now runs the existing
   internal validator and worst-width/history reserve **before writer/rename**
   on create/auth/precision/delete. Both production and injected compilers are
   gated; no new public candidate API, keys in View or credential I/O. Latest
   ordinary first refused44accounts with250327actualstaticbytes proves this is
   not json.Marshal-only. Rejection gives safe `account_invalid`, equal file
   bytes/View/selection, retained valid source/history/usage. Accepted boundary
   generates real ready snapshot and composes restarted Core. Companion
   `TestAccountCandidateBudgetAllMutationPaths` checks all four paths, unchanged
   valid non-firstB current/gen and new ordered-defaultB after deletion.
2. **P2.2:** `TestContinuationUnavailableOldAccountPolicyAfterRestart` runtime RED
   showed false400/0dispatch for persistedOpenRouterA/currentDeepSeekB, oldenv
   missing and endpointprovider=[]. Account-independent client/endpoint policy
   stays early; actual account is determined before template/precision/reasoning/
   selected-limit assembly. GREEN dispatches B once, strips provider, persists
   `follow_after_failure`/actualB binding across reopen with current/gen unchanged.
   Actual availableOR and new-user currentORinvalidprovider still400/0rows/dispatch.
   Initial full sweep exposed three existing Task11 early-policy regressions
   (conflictinglimits,invalidlimittype,usagepolicy: one resolve instead of0);
   preserved failure, corrected earlyhelper **without altering assertions**, then
   whole ordinary/race passed. No selection/retry/seq/End/stall change.
3. **P2.3:** `TestAccountKeyBoundaryAllSourcesAndEntryPoints` runtime RED accepted
   bothenv1025/OpenCode1025 Create. The existing account1024 validator now covers
   online env/OpenCode validation and selected Resolve/Switch/Begin consistently;
   non-account ValidKey remains8192. Bothsources/bothlengths cover Create,
   ReplaceAuth and dispatch; rejected bytes/View/selection equal, unavailable503/
   0rows/dispatch,1024dispatches once. Exact fakeSource.Path selectedAPI, noOAuth/
   fallback; safe-output/log/error/SQL scans. Final offlineenv1025 already exists
   before startup, which remains `not_checked` until request-time refusal.

Each correction had meaningful RED→GREEN. All three latest proofs passed both
whole ordinary and the historical failed race; their success did not itself close
that gate. Source closure and the later authorized full-race PASS are distinct.
Earlier boundary/physical Header/FS/deadline tests that first passed as
characterization remain characterization, not retroactively behavioral RED.
The four existing precision proofs ran under routertest ordinary/race:
`TestAccountPrecisionFinalOverlay`, `TestViewPrecisionDeepCopyAndActualRoute`,
`TestRuntimeSinglePublicationAllConsumers`,
`TestContinuationActualBoundPrecisionAndNextToolUpdate` (added to historical
publication/lock/identity filter; all8names matched). No schema/wire/new feature.

## Contract evidence and preserved boundary

- Task 6 owns the moved initial View/Runtime, constructors, startup consumers,
  no-selection persistence and zero-account tests. The three private
  `task-6-{config,app,integration}-assertion-map.md` maps preserve old → new →
  owner/assertion rows; the Task 13 report connects those rows to fresh whole
  ordinary/race proofs. Task 9 retains locks/publication/frozen final bodies.
- `TestSchema3ReadyWithOwnedListeners` and `TestSchema3ServeWithoutAccounts`
  prove health ready, model declarations, valid data **503 no_account**, zero
  dispatch and zero new selection/binding/request rows. Retired history remains.
  `TestNoSelectionDoesNotPersistEmptyID` and the unaligned-data-edge test prove
  absent selection, safe 503 store_unavailable and durable Switch recovery.
- `TestSchema3StaticBudgetWithoutAPI2Gate/{zero_account,managed_account}` proves
  genuine ready Core snapshots and **expected old `DecodeSnapshot` rejection**.
  `router status --json` consuming that decoder remains incompatible with these
  legal states. API2 DTO/decoder/OpenAPI/generated wire stayed unchanged: no new
  fields or temporary nullable wire. Formal compatibility remains **NOT_RUN**,
   owned by M2 Tasks 18/19/20. **M2 NOT_RUN/not wire validated**. The
   historical500ms race failure above was not API3-attributable or exempted;
   latest actual test-failure/deferral lists are EMPTY after the authorized PASS.
- Immutable 001 SHA256:
  `7aa5f824966b58385cd6a5e049ad73194bd93160b09db64a60177dc800f01745`.
  Frozen full 002 SHA256:
  `1903c57d02efed4db6dc7602a51fc5de94d829ea5e5a640eb00eb3be2ad4d13e`.
  Store proofs distinguish data/NULL/key/index preservation and transactional
  schema/ledger rollback from preflight refusal's byte/permission preservation.
  Old-binary refusal uses a reconstructed validator, not an executed old binary.
- Account proofs cover strict source/auth unions, safe private replacement,
  rename commitment, ordered postcommit warnings, client-cancel-independent
  finalization, deletion races, crash recovery and exactly-once completion.
  Precision proofs inspect actual final dispatched bodies, frozen in-flight
  revision/route, and later actual-bound-account continuation precision.
  Failure-follow uses greatest completed sequence/account, never Router retry
  or automatic selection. Stall proofs arbitrate uncommitted abort versus the
  first WriteHeader attempt and cover handler-owned native Header preparation.

## Retained risks / stop point

The frozen **500ms** snapshot gate remains load-sensitive: historical Task 11
failures reproduced on its unchanged BASE; they are not erased or waived.
Historical exact-source race **failed at503.163875msStore**. Earlier complete
fixwave race333.089750msStore/340.760500msproducer passed but did not supersede
that failure. The later authorized original full race now passed 3/3; its
non-JSON receipt does not measure Store/producer latency or prove reliability
under arbitrary load. All three attempts remain evidence, not an erased failure.
Latest ordinary10.076917msStore/13.026959msproducer passed. All original historical
timing failures and evidence-v2 measurements remain in the private reports/logs.
No deadline, budget, limit, assertion or skip was changed. The sole approved
historical-snapshot race skip remains; Windows/native-asset/PowerShell and
permission-bypass skips are not platform/runtime PASS claims.

Doctor remains **OPEN**: M1 uses the strict accounts reader without fallback/key
output, but retains credential resolution/probing. M3 Task 24 closes it only
after **both** `TestDoctorOfflineNoCredentialResolution` **and**
`TestDoctorLiveUsesCoreProbe` pass. Neither is qualified here.

Core's rename+5s finalization budget is logical/context-aware, not forcible
interruption of native filesystem calls. Directory-sync failure does not
guarantee power-loss durability. A physically blocking custom Header must return
before its handler can safely finish; no orphan Header worker is used.
Production grace seconds and physical-I/O limitations remain unchanged.

Native Windows/Linux/EACCES/native archives/executed old binary, real
providers/OpenRouter backend/filter/failover/cache/
reasoning, real CLI/new-Router M6 qualification, paid probes/quota and
**GoUsageLimitError** remain **NOT_RUN**. The historical M0.5 outer probe exit
was not captured; SDK/application retry layering remains unqualified here.
No Task 14, M2, live doctor, user service/config/auth/state or package operation.
**STOP:** source correctness is closed and current mandatory gates PASS. The v3
2026-10-13 instruction to stop at the failed500ms gate remains historical; the
subsequent user authorized exactly the original single retry, now PASS. No further
retry-until-green, skip, limit relaxation or Store performance work is authorized.
**Source and documentation reviews are closed; mandatory gates PASS.** This is
the acceptance/precommit snapshot; final commit identity is the containing Task13
git commit, with overall handoff recorded by the controller's final receipt.
**M2 NOT_RUN/STOP**; no new user approval is required for that receipt. This
metadata-only finalization performs no staging/commit, new gates, nested-agent,
live/provider/user-file, publishing/package/node-install or code-optimizer action,
and grants no false M2/API3/overall qualification.
