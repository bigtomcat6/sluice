# Upstream response model observation — local verification

Date: 2026-11-02 (Australia/Sydney). Base: `e9c50c6c49d48918768c1d5b1a997440223e3b35`.
Implementation branch: `feat/upstream-response-model`.

Implemented ordinary chat JSON/SSE model declarations, first distinct stream
conflict retention, bounded invalid-value handling, DB007 request/attempt metadata,
and optional v3 request-detail projections with exact dispatched-name comparison.
GUI details show sent/returned/conflicting names and explicit unknown/missing
states. No active probes or provider calls were made.

## PR integration

The initial checks below used the base above and a provisional DB007 migration.
For the PR, the branch was rebased onto `2940ea8` (usage calendar). Its frozen
`007_usage_calendar.sql` is unchanged; model observations now use
`008_response_model.sql`. The ledger is
`6956f5937de4b9aa0d385f220721ca85852d8aae44532a6e1df4f42a27f9e0f6`.
The new migration test upgrades a real calendar-enabled v7 database and covers
rollback of each v8 stage. Post-rebase checks are recorded separately below.

Post-rebase validation against the PR implementation `cfa3853`:

- Full `go test ./internal/store -count=1`: passed (91.538s), including calendar
  storage bounds, migration 007 rollback and model-observation migration 008.
- Focused feature and contract checks across app/control/lifecycle/gateway/store:
  passed. Independent reviewer reran gateway/app/store feature cases: passed.
- Final-response/history GUI cases: 9 passed. Production GUI build: passed with
  the existing >500 kB chunk-size advisory.
- Independent immutable-diff review (`2940ea8..cfa3853`): no actionable findings.
  Migration 007 bytes are unchanged; no new Rust route/DTO is required for the
  existing bounded history JSON transport.
- Two full GUI runs reported varying C5 probe failures (8/1506, then 2/1506),
  while the new detail cases passed. Main's isolated native case and all 36 C5
  cases passed; this did not reproduce a consistent baseline failure.
- Temporary instrumentation showed the successful native workflow settled at
  virtual 30.5 seconds, while the harness continued snapshot emissions/renders
  through 90 seconds. The harness now advances only until settlement within the
  same 90-second ceiling, then asserts settlement and awaits the original promise.
  Original native/UI/configuration assertions and virtual deadlines remain.
  No temporary instrumentation or production behavior change is retained.
- Corrected C5/C7 probe file: all 36 passed (42.11s). Independent review confirmed
  that only incidental post-workflow timer activity was removed. A cold full
  suite still exceeded Vitest's implicit 5-second real execution timeout on
  varying workflow cases, so the three workflow groups now declare a bounded
  15-second real execution budget. No global timeout or product/native deadline
  changed. The separate 90-second virtual completion assertion remains.
  Independent review found no weakened product requirement in this adjustment.

- Final cold GUI `bun run check` with the reviewed harness correction: all
  88 files / 1506 tests passed, including `vue-tsc --noEmit` (154.91s).
  Before the final correction, C5 scenarios `native`, `delayed_mount`,
  `delayed_native`, `held_document` and `native_rejected`, and C7 scenarios
  `c7_missing_model`, `c7_bad_rebase`, `c7_bad_badge`, `c7_delete_missing` had
  appeared among timed-out/cascading failures. The settlement-only full run
  still had 4 failures; the final scoped real-time budget eliminated them in
  the fresh full run. No virtual time or native outcome requirement was relaxed.
- Final diff whitespace validation passed. PR #60 includes the implementation
  plus this separately reviewed harness correction; no installation or merge
  was performed.


## Initial implementation checks

- Final focused Go checks across `internal/app`, `control`, `lifecycle`, `gateway`
  and `store`: all passed. Covers new collection, malformed/blank names,
  truncated/conflicting streams, unchanged relay output, durable reopen,
  per-attempt attribution/idempotence, and each DB007 migration rollback stage.
- `TestOpenAPIMatchesDTO`, `TestGeneratedTypeScriptZeroDiff`, and
  `TestFormatIdentitiesMatchSharedManifestContract`: passed on final source.
- `go test ./internal/lifecycle -count=1`: passed after synchronizing DB007 ledger
  fixtures.
- `TestMigrationRequiresStateLockBeforeTraffic` and
  `TestManualShutdownOperationReceiptIsNotAutomaticProof`: passed on focused
  recheck. The latter had failed once in the concurrent full run; its underlying
  cause was not established, and the recheck is not proof of a repaired cause.
- GUI `bun run check`: 86 files / 1499 tests passed, including type checking.
- GUI `bun run build`: passed; Vite retained a >500 kB chunk-size advisory.
- Frozen TUI: 284 passed / 0 failed outside the listener-restricting sandbox.
  Initial sandbox run failed `packaged executable invokes the explicit
  entrypoint` while binding its local fake server; no TUI source changed.
- `go run ./scripts/verify integration`: integration stage passed; compatibility
  stage failed as described below.
- Full fast run passed gateway/store and other packages, but the overall entry
  failed. Final focused checks supersede its corrected contract/version failures.
- `git diff --check`: passed. Independent read-only review: no findings.

## Checks that did not pass

The first `verify fast` run included an optional-field nullability mismatch and
old DB-version/ledger fixture expectations. Those were corrected and their
focused checks passed; the entire eight-minute entry was not rerun. It also
reported supervisor privacy-initialization and process-ownership failures and
terminated in `owned creation recorder: unsafe test root`. Its failed parent test
names were:

- `TestManualShutdownOperationReceiptIsNotAutomaticProof`
- `TestMigrationRequiresStateLockBeforeTraffic`
- `TestOpenAPIMatchesDTO`
- `TestFormatIdentitiesMatchSharedManifestContract`
- `TestRealManagerSubprocessCoreStreamSurvivesManagerLoss`
- `TestActualCoreParentLossStreamAndRootOwnership`
- `TestComposedActualHostEngineUpgradeBindsAndActivates`
- `TestManagerBindsActualCoreIdentity`
- `TestManagerRejectsSemanticManifestMismatchAsVerified`
- `TestActualCustomCoreSameByteRestartPreservesRuntimeIdentity`
- `TestActualCoreManualRestartBindsExactBytesAndRefusesUnpairedReplacement`
- `TestActualCoreCrashAndForceAllowFreshExplicitStart`
- `TestActualCoreReconcilePreservesReplacementRegistry`
- `TestManualRestartFreezesProofAtEveryEffectBoundary`
- `TestManualRestartDedupPrecedesProofAndConcurrentAcceptance`
- `TestManualRestartProofWaitDoesNotHoldArbitration`
- `TestManualRestartCustomOwnedExactBytesNeedsNoPair`
- `TestRetainedRestartFactsAreExactRunningOwnedAndIndependent`
- `TestCoordRealProcessMatrix`
- `TestFix1HostOrdinaryObserverFinalizesOnFixtureFailure`
- `TestFix1SuccessorOrdinaryObserverFinalizesBeforeRetainedError`
- `TestManagerHandoffV2NoForceTransfer`
- `TestSpawnSuccessorLaunchesTheFixedArgv`
- `TestSpawnSuccessorAbortedBeforeReadyEndsTheRecorder`
- `TestOwnedTeardownCoversSuccessorBeforeFinalStop`
- `TestOwnedIdentityChangeRefusesTeardownAndPreservesRoot`
- `TestConfigureTargetAdoptsAuthenticatedLegacyC8AndKeepsManualControl`
- `TestDetachedCoreSurvivesParentExit`
- `TestProcessHostRejectsDuplicateLiveChildAndSupportsObserve`
- `TestGracefulStopFailureDoesNotRecordForceOrigin`
- `TestProcessHostSeparatesOwnershipFromVerifiedFacts`
- `TestImmediateFailedStartupDoesNotBlockNewStart`

The compatibility stage returned `privacy_configuration_unavailable` before
upstream dispatch in these parent tests:

- `TestChatCases`
- `TestChatStreamErrorBeforeAndAfterCommit`
- `TestChatCancelledNeverReplays`
- `TestChatOversizeBounds`
- `TestChatUsageObservations`
- `TestChatRouteFrozenAcrossSwitch`
- `TestCommittedSSEAbortKeepsDurableOutcome`

Pristine base-commit source was exported to a separate temporary directory.
`TestChatCancelledNeverReplays` reproduced the same privacy-configuration error;
`TestProcessHostRejectsDuplicateLiveChildAndSupportsObserve` reproduced the same
`executable_match=false` process-ownership failure. These are representative
baseline reproductions, not a claim that every failed case was independently
reproduced. The ownership checks preserved their diagnostic evidence; no unrelated
processes were stopped or user state changed.

No full race/native package acceptance or installation was performed. All tests
used temporary state, synthetic credentials and local fake transports/upstreams.
DB008 keeps existing model observations NULL and requires the matching stopped
state backup for an old-binary rollback, as documented in `api/README.md`.
