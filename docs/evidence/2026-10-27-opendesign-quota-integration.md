# OpenDesign quota integration — implementation evidence

Date: 2026-10-28; latest acceptance update: 2026-10-29
Checkout: `model-router-subscription-quotas`
Branch: `feat/subscription-quotas`
Scope: Original implementation, isolated account trials, private diagnostics,
and the 2026-10-29 optional-account-ID compatibility repair.
Latest status: **production Go direct and fresh-device native GUI lifecycle PASS**:
approval, explicit binding, quota/wallet, Core and GUI restart recovery, local
removal and restart after removal. Early transient Start failures remain recorded;
the successful same-source retry does not establish universal network reliability.
See the [latest native acceptance record](2026-10-29-opendesign-native-acceptance.md)
for source identity, actual operations, tests and limitations.

The original uncommitted feature at branch `feat/subscription-quotas`, HEAD
`20ea514`, passed the historical **Final independent verification** matrix: its
reviewed final-fix snapshot, source hash and git status were unchanged across that
run. That section is authoritative only for the original offline verification,
before the live attempts and later diagnostic change. Earlier "pending",
"deferred", no-account/no-launch/no-live-request statements describe their named
historical runs, not the latest acceptance status. No commit, staging, push,
installation or dependency change is claimed by either record.

## What was implemented

- `apps/gui/src/composables/useOpenDesignAuth.ts` — device login → approval →
  explicit confirmation → bound quota → local removal flow. Every operation
  captures provider, config revision, epoch, binding and attempt; auth and quota
  reads own independent `AbortController`s; teardown sends one bounded cancel
  for a page-owned attempt through a separate signal.
- `apps/gui/src/components/OpenDesignQuotaAuth.vue` — public-projection-only
  panel that renders the confirmed binding from its own `binding` prop, with
  keyboard-operable buttons, an `aria-live="polite"` status, a
  first-confirmation permission/ownership warning and a local-removal warning
  that states the server authorization is not revoked and the inference key is
  unchanged.
- `apps/gui/src/composables/useQuota.ts` — optional `bindingRevision` in the
  identity; no quota read without a bound revision and immediate invalidation on
  unbind/rebind; authentication and entitlement failures stop polling.
- `apps/gui/src/components/ProviderQuota.vue` — recognizes the official
  OpenDesign base URL, renders bound/awaiting labels separately, exact credits,
  an independent USD wallet, per-window duration/`resetMode`/reset time and
  per-side `updated_at`; legacy OpenCode/CommandCode rendering is unchanged.
- `apps/gui/src/pages/Providers.vue`, `apps/gui/src/App.vue`,
  `apps/gui/src/transport/quota-open.ts` — pass the configured base URL, injected
  fetch and a single native opener; the opener is invoked only from a user click.
- `apps/gui/tests/opendesign-quota.test.ts` — 29 tests covering login/confirm/
  quota/removal, canceled re-login keeping A, lost-confirm recovery, lifecycle
  invalidation and one-shot cancel, resuming a Core-owned pending attempt without
  canceling it, transient poll retry, 401/403 and `auth_required`, polling floor,
  exact/tiny/unknown presentation, accessibility, narrow-window wrapping,
  App-injected opener wiring, "no quota-auth request for the legacy vendors",
  preserved binding across a transient re-login/start/poll failure,
  authoritative 401/403, empty-binding, newer-binding and 404 handling on
  direct and recovery paths, and the `auth_required` unbound status line.

## Focused RED → GREEN (Task 7 historical)

Step 1 wrote the tests first; the composable, component and classification did
not exist, so the focused suite failed before implementation.

```text
$ cd apps/gui && bun x vitest run tests/opendesign-quota.test.ts tests/quota.test.ts --maxWorkers=1
# RED (Step 2)
FAIL tests/opendesign-quota.test.ts [ tests/opendesign-quota.test.ts ]
Error: Failed to resolve import "../src/composables/useOpenDesignAuth" from "tests/opendesign-quota.test.ts". Does the file exist?
Test Files  1 failed | 1 passed (2)
     Tests  19 passed (19)
```

Implementation-time RED/GREEN corrections (each failed first, then fixed):

```text
× keeps A bound through a canceled re-login and drops late B results
  expected '...未绑定额度账户，未查询额度等待批准...' to contain 'A 账户'
× invalidates on provider/revision/disconnect/unmount and cancels a page-owned attempt exactly once
  expected false to be true        # cleanup cancel reused an aborted signal in the test double
× cancels an in-flight page attempt when leaving the provider tab for target groups
  Error: Unable to get [data-od-start]  # baseURL prop name casing in Providers.vue
× polls no faster than the server interval and never below two seconds
  expected 2 to be +0              # fake Core ignored the server poll interval
```

The first three were real acceptance issues: a pending attempt hid the existing
binding, the cleanup cancel had to use its own signal, and the page passed the
wrong prop spelling so no provider was recognized. The fourth was a test-double
defect (the fixture ignored `poll_after_seconds`). Two further self-check
corrections during the same step made a lost-confirm recovery require positive
proof (otherwise the failure stays visible) and restricted confirmation to an
`awaiting_binding` state so a merely opened or signed-in page cannot be
confirmed. The independent review that followed raised three Important findings,
fixed in the round below; a re-review is the controller's next step.

```text
$ cd apps/gui && bun x vitest run tests/opendesign-quota.test.ts tests/quota.test.ts --maxWorkers=1
# GREEN (Step 4)
Test Files  2 passed (2)
     Tests  39 passed (39)
```

## Review fix round 1 (three Important findings; Task 7 historical)

The independent review found that a transient re-login failure erased the
confirmed binding, that the recovery GET swallowed an authoritative 401/403, and
that the recovery GET used an untracked controller. All three were fixed with
regression tests that first failed against the reviewed source:

```text
$ cd apps/gui && bun x vitest run tests/opendesign-quota.test.ts tests/quota.test.ts --maxWorkers=1
# RED (reviewed source)
     × keeps the confirmed binding and its quota when a re-login start is unavailable
     × keeps A bound and retries after failed pending B polls
     × stops immediately on a direct mutation 401/403 without a recovery GET
     × propagates a recovery GET 401/403 to a fatal stop and cannot resubmit
     × aborts the tracked recovery GET on identity changes and unmount
 Test Files  1 failed | 1 passed (2)
      Tests  5 failed | 39 passed (44)

$ cd apps/gui && bun x vitest run tests/opendesign-quota.test.ts tests/quota.test.ts --maxWorkers=1
# GREEN (after fix)
 Test Files  2 passed (2)
      Tests  44 passed (44)
```

## Review fix round 2 (authoritative recovery projection; Task 7 historical)

The re-review found that a recovery GET answered authoritatively with an empty
binding (or `auth_required`) while the mutation's effect was unproven was
discarded, so a stale binding A kept reading and displaying quota; a recovery
404 was also swallowed. The recovery read is now split from the mutation-success
proof: its binding projection is always applied and only `proved` may clear the
failure. A 404 on the recovery read takes the existing fatal
unsupported-provider path. Regression tests first failed against the round-1
source:

```text
$ cd apps/gui && bun x vitest run tests/opendesign-quota.test.ts tests/quota.test.ts --maxWorkers=1
# RED (round-1 source restored from task-7-fix-2-snapshot.json)
     × clears a stale binding when the recovery GET is authoritatively empty
     × projects a newer authoritative binding without claiming an unproven mutation succeeded
     × treats a recovery GET 404 as the fatal unsupported provider
     × names a Core auth_required projection instead of claiming no binding
 Test Files  1 failed | 1 passed (2)
      Tests  4 failed | 44 passed (48)

$ cd apps/gui && bun x vitest run tests/opendesign-quota.test.ts tests/quota.test.ts --maxWorkers=1
# GREEN (after fix round 2)
 Test Files  2 passed (2)
      Tests  48 passed (48)
```

## Task-scoped checks actually run (Task 7 historical)

```text
$ cd apps/gui && bun run check
$ vue-tsc --noEmit && vitest run --maxWorkers=1
 Test Files  46 passed (46)
      Tests  996 passed (996)

$ cd apps/gui && bun run build
$ vue-tsc --noEmit && vite build
vite v8.3.4 building client environment for production...
✓ 110 modules transformed.
dist/index.html                   0.39 kB │ gzip:   0.27 kB
dist/assets/index-BXleS3xd.css   50.64 kB │ gzip:  10.16 kB
dist/assets/index-B3YU9J_2.js   384.50 kB │ gzip: 130.38 kB
✓ built in 230ms
```

Both were run after the final fix-round-2 source edits; the counts and build
asset names above are from that run. A separate one-line `ProviderQuota` status
assertion (`names a Core auth_required projection instead of claiming no
binding`) was added with the status-text change and failed first (`expected
'未绑定额度账户，未查询额度' to contain '额度账户需要重新登录'`); it is one of
the 29 focused OpenDesign tests. `apps/gui/dist` is not tracked and no build
artifact was added to source.

## What the Task 7 historical record does NOT establish

- No real OpenDesign account was authorized or bound. Device authorization,
  approval and workspace confirmation remain a user action in the GUI and are
  **NOT_RUN** here; importing a probe key is not a substitute.
- No system browser was opened and no native opener was executed. The macOS
  `/usr/bin/open` handoff and the non-macOS `open_unavailable` refusal are
  compile/test-only, as recorded in the Task 6 report.
- No production or real-user-state Core was run and no live provider was called.
  The offline tests start an isolated Core against a local fake provider using
  synthetic temporary HOME/config/state; that is not a product Core or a live
  quota/model request. Windows/Linux runtime, packaging, installation, signing
  and notarization were not exercised either.
- Whole-workspace gates (`verify fast`/`integration`/`platform`, race matrix,
  `cargo test`/`clippy`/`fmt`, Windows cross-compile) and the independent Step 6
  review were deferred at the time of this Task 7 record. They were later run;
  see **Final independent verification** for the authoritative result.

## Known limitations carried into user-facing docs

- The bound workspace is fixed; changing it requires a re-login, and the
  integration never changes the server's active workspace.
- Local removal does not revoke server-side authorization, and the control key's
  scope is broader than quota reads.
- Inference-key account ownership cannot be verified by the server; the user
  confirms it during the first binding.
- Configuration deletion or inference-identity changes use conservative
  invalidation ordering: a failed invalidation rejects the change, and a
  committed invalidation followed by a failed write leaves the quota account
  requiring authorization again.

## Final fix wave (whole-review Important findings) — historical record

The independent whole-review found three Important issues; one consolidated final
fix wave was authorized. The preferred implementer was interrupted by an
`insufficient_balance` provider abort after changing 12 files, with no report and
no test result. `.superpowers/sdd/2026-10-27-opendesign-quota-integration/final-fix-interruption.diff`
preserves that partial wave against the `final-fix-1` filesystem snapshot. The
partial source was inspected and tested as-is; no result was inferred for the
interrupted run. The only additional edit in the resumed wave is test hardening in
`internal/app/quota_auth_control_test.go` (stale base-revision guard and the
"reuse as new provider" degraded case). No production behavior was redesigned.

### Findings resolved

1. **Degraded manager bypassed configuration/selection coordination.** Both
   wrappers now stay installed when the private binding document is unreadable, and
   `putConfiguration` refuses a deletion/identity change/reuse with 503
   `quota_invalidation_failed` before touching the inference document. Unrelated
   name/model/target-group/cache-TTL edits and inference still work; the unsafe
   file is never repaired. The base-revision check runs first and still returns
   409; all writes remain serialized by the existing gate.
2. **Numeric ceiling and exact-string cap.** Core now uses `2^53-1`
   (`Number.MAX_SAFE_INTEGER`): `2^53-1` keeps its numeric projection, while
   exactly `2^53` and larger are `null` with the exact decimal string preserved.
   The GUI decoder and OpenAPI schema no longer impose an 80-character per-field
   cap; the strict decimal grammar and the shared 64 KiB response bound remain.
   `tests/fixtures/quota/opendesign-boundary.json` is produced by
   `internal/opendesign` and decoded by the GUI.
3. **Workspace 403 classification.** A 401 or 403 from either workspace-side
   read is now the whole-account `auth_required` projection (403 keeps the safe
   `forbidden` error code), clearing plan/windows/balances/updated time so the GUI
   stops automatic refresh and asks for a new login. A summary-only 403 remains a
   supplemental `partial` failure and does not erase verified workspace data.

### Prewave independent matrix (prior tester; logs 01–15) — historical

- `verify fast` PASS (covers the whole `./internal/...` set; Bun TUI 284 pass).
  No Go package count is quoted: the entry's package set and its `ok` / `no test
  files` split are not a reliable invariant to cite.
- `verify integration` PASS; `verify platform` PASS (native TUI packaging
  NOT_RUN, owned by T17).
- Exact four-package race first run PASS (`internal/app`, `internal/control`,
  `internal/opendesign`, `internal/quota`; log 04).
- Root `bun x tsc --noEmit` PASS. GUI `bun run check` PASS (46 files, 996 tests);
  GUI build PASS.
- Native `cargo test` PASS (146 tests), `cargo fmt --check` PASS, required
  `cargo clippy -- -D warnings` PASS (log 12), Windows cross-compile PASS.
- Extra race `-count` rerun hit the unchanged timing-sensitive
  `TestHotSnapshotProducerTruncatesToBounds` 500 ms bound at 502.961 ms once.
  The raw JSON log is preserved as `logs/05b-race-default-json.log`
  (`--- FAIL: TestHotSnapshotProducerTruncatesToBounds` with
  `store_snapshot_timeout: snapshot read exceeded its 500ms bound`). The
  documented isolated `-p=1` rerun then passed: 1620 pass, 1 skip, 0 fail
  (`logs/13-race-p1-json.log`). No test or deadline was weakened.
- Optional `cargo clippy --all-targets -- -D warnings` fails on the unchanged
  `src/core/bootstrap.rs:255` `suspicious_open_options` lint
  (`logs/09-cargo-clippy.log`); the required standard
  `cargo clippy -- -D warnings` remains PASS
  (`logs/12-cargo-clippy-plan-exact.log`).

### Postwave runs (this resumed wave; logs `final-*`) — historical

```text
$ go test ./internal/app -run 'TestQuotaAuth|TestQuota' -count=1
ok  local-llm-router/internal/app  2.045s

$ go test ./internal/opendesign ./internal/quota ./internal/control -count=1
ok  internal/opendesign  0.940s
ok  internal/quota       0.067s
ok  internal/control     0.564s

$ go test ./tests/integration -run 'TestOpenDesignQuota' -count=1
ok  local-llm-router/tests/integration  6.676s

$ go test -race ./internal/app ./internal/control ./internal/opendesign ./internal/quota -count=1
ok  internal/app         273.376s
ok  internal/control       5.372s
ok  internal/opendesign    1.974s
ok  internal/quota         1.096s   EXIT=0

$ go run ./scripts/verify fast
PASS go-internal (76.625s); PASS bun-tui (284 pass); verify: entry=fast OK

$ go run ./scripts/verify integration
ok  local-llm-router/tests/integration  48.810s; verify: entry=integration OK

$ bun x tsc --noEmit            # EXIT=0
$ cd apps/gui && bun run check  # 46 files, 998 tests PASS
$ cd apps/gui && bun run build  # 110 modules, built successfully
$ cd apps/gui && bun x vitest run tests/quota.test.ts tests/opendesign-quota.test.ts --maxWorkers=1
Test Files 2 passed (2); Tests 50 passed (50)
```

Platform and native suites were not repeated after this wave because the wave
changed no platform/native source. The later final verification re-ran
`verify platform` and byte-verified that native and Windows-facing files were
unchanged from the pre-final-fix snapshot, so the earlier native PASS remains
valid (see **Final independent verification**).

The prior interruption left no RED log for the new tests, so none is claimed.
The added degraded-mode assertions pass on first run because the behavior was
already implemented by the partial wave; they are regression coverage, not a
fabricated RED→GREEN record.

### Runs not established by this historical wave

Windows runtime, a real OpenDesign account/authorization, imported live
credentials, physical GUI keyboard/menu acceptance, the native opener, packaging,
installation, signing/notarization and any remote revoke are **NOT_RUN**. Browser
launch and app launch were not attempted.

## Final independent verification (historical original offline feature)

A fresh tester (session `ses_e8024dc2affe8Lqc6uH9JLMkCl`) ran this matrix
sequentially against the checkout's actual final source, not a snapshot. It
independently confirmed that the final-fix diff was byte-identical to the
reviewed `final-fix-1` snapshot, and that the source hash
(`24d1495c…3bbf95`, 967 files) and git status count (57) were identical before
and after the run. The results therefore describe that historical source, not the
later diagnostic change or real-account acceptance.

```text
$ GOCACHE=/tmp/modelrouter-quota-go-cache go run ./scripts/verify fast
PASS go-internal; PASS bun-tui (284 pass, 0 fail); verify: entry=fast OK

$ go run ./scripts/verify integration
ok  local-llm-router/tests/integration  52.108s; verify: entry=integration OK

$ go run ./scripts/verify platform
ok  internal/platform; ok tests/platform; verify: entry=platform OK
NOT_RUN native-tui-package: artifact absent (owned by T17)

$ go test -race -p=1 ./internal/opendesign ./internal/quota ./internal/control ./internal/app -count=1
ok  internal/opendesign  1.933s
ok  internal/quota       1.101s
ok  internal/control     5.073s
ok  internal/app       265.020s      # no DATA RACE

$ bun x tsc --noEmit                     # EXIT=0
$ cd apps/gui && bun run check           # vue-tsc + 46 files, 998 tests PASS
$ cd apps/gui && bun run build           # 110 modules transformed, built
$ cd apps/gui && bun x vitest run tests/quota.test.ts tests/opendesign-quota.test.ts --maxWorkers=1
Test Files 2 passed (2); Tests 50 passed (50)
```

- `-p=1` is the repository's documented isolated scheduling for the race matrix,
  not a weakened variant. The exact parallel four-package command also passed
  initially (`logs/04-race-default.log`). The already-disclosed extra `-count`
  rerun failed only on the unchanged 500 ms snapshot bound (502.961 ms) before
  the `-p=1` run passed; that failure is retained and no test or deadline was
  altered.
- Native files were not rebuilt in this run. The fresh comparison
  (`logs/postfix-18-native-platform-unchanged.txt`) shows 64
  `apps/gui/src-tauri` files, 15 `internal/platform` files, all 17
  Windows-bearing paths, and 15 Windows-bearing go/rs/toml files unchanged from
  the pre-final-fix snapshot. The earlier native 146-test `cargo test`,
  `cargo fmt --check`, required `cargo clippy -- -D warnings`, and Windows
  cross-compile PASS therefore remain valid; Windows runtime is **NOT_RUN**.
- The final scoped reviewer (`ses_e8025d724ffeTw4yHrIq8N200Q`) marked all three
  Important findings addressed with spec PASS and quality PASS, and reported no
  residual or new material issue.
- Every executed test passed with 0 failures. The only known lint failure is the
  pre-existing optional `cargo clippy --all-targets` warning at
  `src/core/bootstrap.rs:255`; the required standard clippy passes.

**Not established:** a real OpenDesign product account or authorization, browser
or native opener execution, physical GUI keyboard/menu acceptance, Windows
runtime, packaging, installation, signing/notarization, or release. The offline
tests use an isolated fake-provider Core with synthetic temporary HOME/config/
state; no production Core, real-user-state Core, or live provider request was
used.

Raw logs for this section are in the gitignored
`.superpowers/sdd/2026-10-27-opendesign-quota-integration/logs/`:
`postfix-01-verify-fast.log`, `postfix-02-verify-integration.log`,
`postfix-03-verify-platform.log`, `postfix-07-race-p1.log`,
`postfix-08-root-tsc.log`, `postfix-09-gui-check.log`,
`postfix-10-gui-build.log`, `postfix-11-gui-focused.log`, and
`postfix-18-native-platform-unchanged.txt`, alongside the prewave and postwave
files named above.

This evidence file was edited after that run to correct the record; the edit is
documentation-only and changes no source, test, plan or spec file.

## 2026-10-29 latest real-account result and private diagnostics

**Acceptance FAIL, not product PASS.** The user selected an isolated real-account
flow using source-built Core and an incognito GUI with fresh HOME/XDG paths, a
test instance, zero routes and a synthetic inference placeholder. No actual
inference key, reused grant or probe key was used; no inference calls were made.
The user confirmed the test window was connected. Starting login, opening the
official approval page and approving authorization are **USER-REPORTED** actions;
this is not a claim of desktop-tool observation or physical GUI acceptance.

### First attempt and approved diagnostic scope

The first user-reported approval ended in public `invalid_response` with no
binding and no stage diagnostic available. A subsequent tools-server restart
killed the test Core, and the owned test window was stopped. That interruption
does not establish successful authorization, binding or quota acceptance.

The user then explicitly approved private fixed-stage/reason diagnostics only.
The completed change spans ten Go files and preserves public Error codes, DTOs,
parser acceptance rules and endpoints. It adds a closed allowlist projection to
the existing private Core logger; no response body, account/key value, URL or
grant details are captured or logged by these diagnostics. Implementation details
and offline checks are recorded in the local, gitignored
`.superpowers/sdd/2026-10-27-opendesign-quota-integration/diagnostic-1-report.md`.
Its "pending a controlled new attempt" wording predates the second attempt below.

Reviewer `ses_e7d175cf1ffe8I1526B6L9O28a` reported spec PASS and quality PASS.
Independent tester `ses_e7d175cefffe4pBGrIm0giLzDh` passed all six Go commands
(focused diagnostics, full OpenDesign/control/quota/app packages, serve wiring,
OpenDesign/quota integration, manager race and serve race), with zero failures or
skips; its comparison found all 646 snapshotted source files unchanged during
verification. Local raw results exist under the same gitignored `logs/` directory:

- `diagnostic-independent-focused.jsonl`
- `diagnostic-independent-packages.jsonl`
- `diagnostic-independent-serve.jsonl`
- `diagnostic-independent-integration.jsonl`
- `diagnostic-independent-race-manager.jsonl`
- `diagnostic-independent-race-serve.jsonl`

The implementer's `verify fast` and separately rerun full `verify integration`
also passed. The earlier combined fast/integration command timed out after fast
passed; its interrupted integration phase is **not** counted as PASS. These are
offline diagnostic checks, not successful live-account acceptance. Earlier race
flake, optional clippy failure, native/platform limits and Windows runtime
**NOT_RUN** disclosures above remain unchanged.

### Second isolated attempt: observed gate, unresolved alternative (pre-repair)

A fresh Core was built from the reviewed diagnostic source and used with the
unchanged, verified incognito GUI. The user reported manually approving **one new
grant**. The private logger's closed-allowlist extraction yielded only this fixed
entry:

```text
opendesign_auth_validation current_workspace user_identity_invalid
```

The public state remained generic login failure (`invalid_response`), with no
binding. This identifies the existing optional user-identity rejection gate.
Token validation and workspace/member checks had already been reached and passed.
It does **not** distinguish conflicting identity values from invalid identity
text, reveal response contents, or prove whether the four candidate identity
fields are aliases or distinct identifiers. The exact root-cause alternative is
**UNKNOWN**. Read-only public research found no endpoint contract establishing
that relationship; this diagnostic does not justify adding `/workspaces`
discovery or any request endpoint.

Bind/Confirm, quota and wallet acceptance, persistence across restart, and local
binding removal were **not completed in that trial**. At that point the
optional-identity correction was unapproved and unimplemented. The later
2026-10-29 repair below follows the user's subsequent instruction to take over,
fix and verify the problem; it does not retroactively turn either trial into PASS.

### Cleanup and evidence boundaries

The owned Core and GUI were stopped only after PID, start identity and executable
verification; both exited. Production applications and services were untouched.
No installation, commit, staging, publication or inference request occurred.
**Remote authorization was not revoked**: local process shutdown is not revoke.

This update contains no actual account labels, emails, identifiers, keys or
ephemeral grant links. Local ignored reports/logs are not published artifacts and
their presence does not broaden the acceptance claim. This documentation-only
update changes no production source, tests, design or plan; verification is limited
to referenced local paths, content/diff hygiene and an unchanged-source check.

## 2026-10-29 optional-account-ID compatibility repair

The user instructed the new session to take over, solve the problem and continue
without further questions. Work stayed in the existing dirty
`feat/subscription-quotas` checkout, HEAD `20ea514`; prior OpenCode/CommandCode
and OpenDesign changes were preserved. No commit, staging, dependency update,
installation, service change or release was performed.

### Confirmed compatibility failure and correction

The old `CurrentWorkspace` parser pooled `userId`, `appUserId`, `user.id` and
`user.appUserId` with `consistentNonEmpty`, rejecting any nonempty disagreement.
An existing, previously authorized independent control credential was used only
for bounded read-only compatibility diagnosis. Its real current-workspace
response contained **two nonempty, individually valid, unequal optional IDs**.
That combination deterministically triggers the old rejection gate; no candidate
value or raw response was printed or saved.

The corrected parser:

- Validates every optional value independently using the existing type, UTF-8,
  control-character and 512-byte checks; malformed values still fail.
- Does not select an authoritative account ID from these fields. New workspace
  resolutions leave the legacy private `UserID` empty. Stored old values and the
  version-1 schema remain compatible and are not rewritten.
- Keeps every candidate transiently in the private label blocklist. It checks
  both input and transformed labels, including masked names/emails and generated
  generic fallbacks. An unsafe fallback is omitted; the existing GUI already
  handles empty labels as unknown.
- Preserves workspace/member equality and billing scope validation, control-key
  separation, inference digest, binding revision, cache partitioning and stale
  response guards. There are no new endpoints, public DTO fields or dependencies.

Production changes are limited to `internal/opendesign/client_auth.go` and the
`Workspace` comment in `types.go`. Regression coverage is in
`client_identity_test.go`, the existing current-workspace/diagnostic tests, and
the synthetic Core integration fixture, which now supplies four distinct
optional IDs.

### Regression proof and independent review

Before implementation, the new distinct-ID and storage-compatibility cases
failed with `invalid_response`; individual candidate cases also exposed the old
promotion to canonical `UserID`. The corrected package passed afterward.

An independent scoped reviewer found one remaining privacy gap: generated
fallbacks bypassed the blocklist. All three new team/personal/default fallback
regressions failed first, then passed after applying the same protection to
generated labels. The reviewer rechecked the final source and relevant
consumers, ran focused offline tests and approved with no remaining actionable
finding. Unchanged null handling and JSON surrogate repair were explicitly
outside this correction.

### Actual checks in this repair

| Check | Result |
| --- | --- |
| Full `go test ./internal/opendesign -count=1` after the final correction | PASS |
| `go run ./scripts/verify fast` after the main correction | PASS: all internal Go packages; TUI 284 tests, 0 failures |
| `go run ./scripts/verify integration` after the main correction | PASS, 54.873 seconds |
| `go test ./tests/integration -run '^TestOpenDesign' -count=1` after final fallback fix | PASS, 11.220 seconds; real Core with synthetic control plane, binding, quota, restart and local removal |
| `go test -race -p=1 ./internal/opendesign ./internal/quota ./internal/control ./internal/app -count=1` after final fallback fix | PASS: 2.157s / 1.121s / 7.296s / 307.926s respectively; no race reported |
| GUI `bun run check` | PASS: 46 files, 998 tests |
| GUI `bun run build` | PASS |
| `go run ./scripts/verify platform` | PASS; native TUI package remains NOT_RUN because its artifact is absent |
| Windows amd64 OpenDesign test cross-compile | PASS; Windows runtime NOT_RUN |
| Current Core `go build -o /tmp/modelrouter-opendesign-takeover-router ./cmd/router` | PASS; scratch build only, not a delivered/installed package |

The first sandboxed integration/race commands could not bind temporary loopback
ports (`operation not permitted`). They are not counted as passing; applicable
checks were rerun with the required sandbox exception. No test assertion or
deadline was weakened.

### Real-response validation and limits

The actual corrected Go `Client.CurrentWorkspace` and `ReadQuota` returned:

```text
workspace=passed
optional_id_count=2; optional_ids_equal=false; optional_ids_valid=true
canonical_user_id_omitted=true; label_privacy=passed
quota_status=ready; quota_error=""; window_count=2; wallet_count=1
read_only_requests=4; new_device_grants=0; model_requests=0; user_state_writes=0
```

**Transport qualification:** direct `net/http` from the temporary validation
process timed out after DNS resolution, including a credential-free system-DNS
check. System curl reached the same official endpoint with normal certificate
validation. The successful check therefore used a private harness with system
curl as its transport and the unchanged real Go response parsers/normalizer.
It allowed only the existing four official GET routes, no redirects, bounded
time/body sizes, passed authorization headers through stdin rather than argv,
and discarded raw response/account/credential values. No curl fallback was added
to production.

This establishes live response compatibility and scoped quota parsing, **not** a
fresh device grant, native live transport, GUI login approval/confirmation,
physical UI acceptance or real-account persistence/removal. The live credential
was never imported into a product binding or formal configuration; it is not
being used as a substitute for new-device acceptance. Full binding/restart/remove
behavior is established only by the offline real-Core integration test above.
No system browser, GUI or production Core was launched in this repair.

The key-free validation harness and scoped source hashes are private ignored
artifacts under `.superpowers/sdd/2026-10-29-opendesign-takeover/`; no actual
account label, email, ID, key, grant URL or quota amount appears in this record.

Final source-hash comparison confirmed that all six scoped Go source/test files
were unchanged throughout the last verification and documentation updates.
Edited-document relative links and `git diff --check` passed. That scoped repair
was complete in source at this stage. The later
[native acceptance record](2026-10-29-opendesign-native-acceptance.md) supersedes
the native/new-device NOT_RUN status above; earlier failures remain historical.
