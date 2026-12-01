# Model-compatible routing validation — 2026-10-31

Source: isolated `feat/model-compatible-routing` worktree, base `4bfc485`.
Scope: remove per-route provider membership authority while retaining independent
manual/group/failover choices, existing request freezing, TTL, CAS and retry rules.
Changes are uncommitted; no installed application or live configuration changed.

## Regression evidence

New credential/compiler/session tests failed first for sparse legacy membership,
current-model-only failover, independent group membership, atomic selection and
retained-model backup filtering, then passed after implementation. A separate
model-switch test caught the legacy-document mutation path and passed after its
version-4 normalization fix.

GUI regressions failed first for hidden compatible candidates, group/list
coupling, no-list wire decoding and disabled-policy validation. Independent
review identified an inability to remove incompatible candidates retained by a
disabled policy after a model switch; the removal-control regression failed then
passed. A model-switch review regression also failed then passed, so the GUI
explains an incompatible enabled policy before attempting a save.

## Completed checks

- GUI type checking and all unit tests: `bun run check --testTimeout=20000`,
  72 files / 1232 tests passed. A 20-second limit was used for the final suite after default 5-second
  runs timed out during concurrent Go/race load. Product timers were unchanged.
- GUI production build: `bun run build`, passed (existing large-chunk advisory).
- Credentials/configured/session/control full package tests passed. The full
  internal entry below confirms all other packages except the named app failures.
- All `tests/integration`: passed (134.005s), including sparse-list config PUT,
  v4 persistence/GET omission, group selection, 429 -> backup, binding TTL,
  history/counters and restart without replay.
- Focused race: credentials/configured/session/app/integration, selecting
  ModelCompatible/Failover/TargetGroup/AttemptLease/C2CacheTTL tests, all passed.
- `verify platform`: passed; native TUI package self-test explicitly NOT_RUN
  because that artifact is absent. No TUI source or frozen schema changed.
- `git diff --check`: passed.
- Independent read-only code review: one P2 GUI issue, fixed with RED -> GREEN;
  no additional actionable backend finding.

## Baseline failures and full-entry limitations

`verify fast` ran all internal packages and failed only these application tests:
`TestHotInitAndIntegrate` and `TestPrivacyRealServeActiveHelperShutdown`, both at
privacy initialization. The same two tests fail using unmodified base source
through a Go overlay; no routing change is necessary to reproduce them. The
entry stops before its frozen-TUI step; that unchanged suite was run separately
with its required loopback permission and passed 284/284 tests.

`verify integration` passed the entire integration package, then failed the
compatibility corpus because fixtures return `privacy_configuration_unavailable`
before upstream dispatch. Unmodified-base overlay checks independently reproduce
`TestChatRouteFrozenAcrossSwitch` and `TestCommittedSSEAbortKeepsDurableOutcome`
with the same privacy failure / 503 and zero dispatches. This is not counted as a
passing complete integration entry.

Full `verify race`: snapshot-capacity precheck passed (128.718s); the complete
serial internal race run finished (20m27.062s) with only the same two app privacy
initialization failures. All other internal packages passed, including session
(93.874s) and store (290.295s); no data-race warning was reported. This failed
entry stops before its unfiltered integration phase. The five-package focused
race run above includes the relevant real-Core integration cases and passed.

## Delivery boundary

No commits, push, merge, package installation, real-state migration, default GUI
launch, real-provider inference or billing calls were performed. The running app
continues using its existing installed package until a separately requested
build/install. V4 private documents cannot be read by old Core binaries; no DB
migration was added.

## PR integration follow-up

At the user's explicit request, changes were committed and rebased without
conflicts onto main `7057f97` for PR #44. On the rebased source, all 77 GUI files /
1353 tests and the frontend production build passed. Relevant Go regression
packages and real-Core integration cases passed; re-running the two named privacy
initialization tests still reproduced the same baseline failures. GitHub reported
the PR mergeable with no status-check entries. No installation or real-state
migration was performed as part of PR preparation.
