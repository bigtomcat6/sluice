# Signed Core Preparation Implementation Plan

> **For agentic workers:** Use superpowers:executing-plans inline and one final independent review. Steps use checkbox (`- [x]`) syntax for tracking.

**Goal:** Ship a signed/notarized DMG whose bundled App can prepare its Core and run the private staged executable, with accurate staging errors.

**Architecture:** Keep the Go source-validation policy intact. Remove group/world write permission from the notarization ticket after stapling, then validate the unchanged signature/ticket. The mounted final DMG smoke must call the real production bootstrap in an exclusive temporary HOME/runtime, verify the resulting candidate identity/hash, and exercise that candidate with isolated configuration/state. Preserve the existing public result schema while requiring a `core_prepared` check in new manifests.

**Tech Stack:** Python 3.9+, Go Core production CLI, Rust native error boundary, Vue/TypeScript error allowlist.

**Spec:** User request in this chat; `release-artifacts/v0.1.17/staging-diagnosis.json` outside the checkout records the confirmed signed-package reproduction.

## Global Constraints

- Preserve installed App, existing manager/Core, real configuration/state and all published release bytes.
- Do not weaken `source_invalid` validation, signature, notarization or Gatekeeper checks.
- No new dependency or provider calls. Keep tests offline and retain owned process cleanup.
- Final distribution comes from the default main workflow with an unused `0.1.x` version.
- User explicitly authorizes implementation, PR creation, squash merge and subsequent release; no additional integration approval is required.

## Review Focus

- The ticket may be missing, a symlink or a special file: reject unexpected objects without following them.
- Real staging rejects the final signed App: no package report or uploaded manifest may claim success.
- Bootstrap returns a wrong build or an executable outside its exclusive runtime: never execute it.
- A staged Core does not reach health/authenticated snapshot or exit normally: fail and reap only the owned child.
- Known staging failures retain a fixed error token; arbitrary diagnostic strings remain redacted.

### Task 1: Normalize stapled App ticket permissions

**Files:** `scripts/release/signing.py`, `scripts/release/tests/test_signing.py`.
**Interface:** `notarize_and_staple(...)` retains its return type; App ticket is regular, nofollow and not group/world writable before final validation.

- [x] Add a fake stapler that creates actual `Contents/CodeResources` bytes with mode `0664`; assert the returned App ticket is `0644`, its bytes are unchanged and nested signatures are untouched. Add symlink/nonregular rejection with outside sentinel unchanged.
- [x] Run the focused tests and observe the mode failure before implementation.
- [x] Normalize only the App ticket using an opened nofollow descriptor after stapling; preserve other permissions and validate the ticket afterward.
- [x] Run the signing suite; expected PASS.

### Task 2: Require real Core preparation in the final DMG smoke

**Files:** `scripts/release/smoke.py`, `dmg.py`, `github.py`, and owning Python tests/fakes.
**Interface:** `smoke_app(...)` additionally returns `core_prepared=True`; `REQUIRED_CHECKS` requires that field for new release verification. Upgrade smoke keeps its existing independent contract.

- [x] Adapt the executable smoke fixture to implement real process bootstrap semantics with a private copied candidate and metadata. Make its bundled serve path fail, so only the prepared executable can pass. Cover bootstrap refusal, wrong metadata/hash/path and input immutability.
- [x] Observe RED: the old smoke executes the bundled path or ignores bootstrap failure.
- [x] Bootstrap the mounted App with its shipped Core in exclusive temporary HOME/runtime; bind candidate layout, version/commit, raw hash and source contract before `_exercise` runs its private copy.
- [x] Require `core_prepared` in `release_dmg`, Cloud and GitHub manifest verification; adapt fixture reports. Verify a missing preparation check prevents a ready report.
- [x] Run the complete Python suite with system Python and the available newer Python; expected PASS, prearmed native proof keeps its explicit existing skip.
- [x] Run the real v0.1.17 App through the new smoke: original permissions must fail; a temporary App copy with only normalized ticket permissions must pass. Never modify the installed App.

### Task 3: Preserve staging errors and ship

**Files:** `apps/gui/src-tauri/src/error.rs`, `manager/mod.rs`, native manager tests, `apps/gui/src/transport/safe-code.ts`, GUI wire tests, release documentation.
**Interface:** Add the closed coreruntime staging error vocabulary to the native error enum/mapping and the GUI allowlist; unknown strings still become a safe generic error.

- [x] Add native and frontend tests showing `source_invalid` and other fixed staging failures survive the boundary while arbitrary strings remain hidden; observe RED.
- [x] Add the explicit enum/mapping/allowlist entries and rerun focused tests; expected PASS.
- [x] Run full native tests, GUI check/build and packaging regressions; Go source is unchanged, while Cloud will rerun all nine existing gates.
- [x] Update release docs to state final mounted staging + staged Core acceptance and the prior smoke gap.
- [x] Independent whole-branch review; fix material findings with regression coverage.
- [ ] Commit, push, create PR, verify its exact head and squash merge as authorized.
- [ ] Dispatch the next free version from main. Reconcile any initial stale Apple source metadata through the existing resume-only journal path.
- [ ] Verify Cloud completion and downloaded final DMG, including real bootstrap/staged Core smoke, signature, stapler, Gatekeeper, source/hash and cleanup. Publish and independently read back Latest only after these pass.
