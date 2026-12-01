# Privacy masking evidence

The [2026-10-30 main-integration report](2026-10-30-main-integration.md) separates
current integration validation from prior model, resource and native runs.
The [2026-10-29 actual report](2026-10-29-actual-acceptance.md) remains an unchanged
historical snapshot, including its original model misses. Subsequent source-bound
quality/resource corrections and pre-sign native GUI observations are described
in the newer report; no historical result is promoted to current native,
notarization or distribution acceptance.

The [trial harness](../../../scripts/privacy_trial/README.md) emits per-layer
rows with P ID, dirty-source SHA-256, artifact SHA-256 (null if absent), command,
PASS/FAIL/NOT_RUN and limitations. Source files and logs are not evidence of
an execution. A package-test PASS does not establish the entire corresponding P.

| P | Offline evidence owner (actual tests, synthetic data only) |
| --- | --- |
| P01 | gateway privacy relay / app dispatch identity and final-body tests |
| P02 | privacy rule/validator/custom detection tests |
| P03 | privacy action/allow/overlap tests; app zero-send block tests |
| P04 | privacy token/known-value/session repository tests |
| P05 | privacy JSON walker/engine and app final override permutations |
| P06 | privacy restorer and gateway ordinary/tool/escaping tests |
| P07 | **Separate** privacy Restorer component; real gateway Relay; app Dispatcher/HTTP; actual helper/native separately verified below |
| P08 | gateway bounded relay/cancellation/write/commit tests; app actual HTTP abort |
| P09 | gateway accounting/terminal tests and app telemetry tests |
| P10 | privacy repository/service and control CAS tests; app frozen policy tests |
| P11 | privacy provider exception and app actual target tests |
| P12 | pii fake download/install/verification tests |
| P13 | pii compiled fake process/backend lifecycle and app shutdown tests |
| P14 | pii protocol/cache/scheduler tests (not actual model accuracy) |
| P15 | privacy/pii/journal/app fixed-output and synthetic sentinel tests |
| P16 | journal capacity/retention/paging/failure tests |
| P17 | service/backend/journal races and app lifecycle tests |
| P18 | control authentication/strict decoding tests; GUI/Rust checks recorded separately |
| P19 | GUI mounted/component tests; not native acceptance |
| P20 | Historical source-bound PASS: pinned helper/model and fresh Engine masks; later bounded quality correction described in the integration report |
| P21 | Historical source-bound PASS: 11 debug GUI steps with test-hosted Core; later separate eight-stage pre-sign release-acceptance variant, not current integrated native runtime |
| P22 | Historical source-bound PASS: five matched 20-sample phases, helper/Go-host sampled RSS and concurrency; separate near-capacity resource trials in the integration report |

P07 current offline command owners:

- Component: `go test ./internal/privacy -count=1`.
- Actual Relay: `go test ./internal/gateway -run '^TestPrivacy' -count=1`.
- Dispatcher/HTTP: `go test ./internal/app -run '^TestPrivacy' -count=1`.
  Includes `TestPrivacyTrialHTTPMultiToolFields` (choice0 content, reasoning and
  two tools), `TestPrivacyDispatchSingleChoiceBoundary`,
  `TestPrivacyFinalOverridePermutations`, and `TestPrivacyCommittedStreamAbort`
  (real HTTP pre/postcommit failure and nil-restorer baseline).
- Actual helper/native: separately executed and independently verified; see the actual report, not preceding component layers.

The source/run, initial ambient-TMPDIR failures, corrected canonical-TMPDIR
validation, TDD history and unresolved integration work are in
`.superpowers/sdd/2026-10-27-privacy-masking/task-17-report.md`.

The model/performance source matrix now includes fixed label/span accuracy,
production Engine rules/combined cache-cold/cache-warm Masking/ModelWait/local
quantiles, 8 MiB rules, repeated-history submission counts, eight concurrent
requests, cancel acknowledgement, unload and concrete worker/cache/download/
process joins, and pre-readiness/runtime identity-pinned RSS sampling. The same
orchestration runs offline with installed synthetic helper credentials. Bad-frame,
wrong-span and unknown-label output is **fake-helper-only** evidence, not a claim
that the pinned executable generated those frames. Owned command-group cleanup
is concretely tested for success/nonzero/timeout/interruption. These capabilities
are backed by the separately executed bounded actual modes above; they do not establish general accuracy, continuous peaks or release acceptance.
