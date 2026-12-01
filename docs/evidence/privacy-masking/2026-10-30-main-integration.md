# Privacy masking — main integration, 2026-10-30

This report separates code integration from model/native trials and distributable
package acceptance. The user accepted the current paged matching index and
deferred further optimization, then authorized conflict resolution, PR creation
and squash merge. This authorization does not include Apple notarization uploads,
public releases, replacing the active installation or changing real user state.

## Source and integration scope

- Integration base: remote `main` `b1f1d3e9979a87b5bf23ad2919e184f4cea81a3a`,
  verified against GitHub before integration.
- The original dirty feature checkout and its acceptance artifacts remain intact.
  Only the privacy feature's HEAD-to-working-tree delta was migrated onto current
  main; unrelated historical branch commits and dirty main-checkout edits were
  not imported.
- Resolution preserves current-main target groups, request history, controlled
  failover, quota/device authorization, provider dialogs and OpenCode configuration
  destination handling. Integration validation below applies to the resulting
  code, not to the original signed App bytes.
- Privacy remains disabled by default. Model download and activation are explicit;
  rules/model may miss or misclassify information. Core/GUI remain control API v3,
  and the frozen TUI v2 remains incompatible with v3 Core.

## Controlled failover and privacy ownership

The original privacy branch predates main's controlled failover. The combined
contract keeps one frozen privacy policy per admitted request and prepares each
actual provider's final overridden body before that attempt. Each attempt owns
its mapping through response restoration and cleanup. Privacy failures,
cancellation, transport failures and committed responses do not gain new retry
eligibility. Existing main policy alone permits a second qualifying uncommitted
HTTP 429/502/503/504 attempt, after durable attempt metadata.

Local privacy preparation is measured separately from logical upstream TTFT and
duration; observed wall event times and the logical deadline remain unchanged.
Privacy Journal retains one logical request record. Its details, hit counts and
restoration counts describe the final prepared attempt; durable routing attempt
metadata describes all attempts. A prior send remains recorded even if the next
privacy preparation blocks. The record must not report zero sends or attribute
a previous target's mapping to the successful fallback target.

## Current integration verification

Checks ran on macOS with Go 1.27.1, Bun 1.4.2 and Rust/Cargo 1.91.1, using
locked dependencies, private caches/state and synthetic loopback fixtures.

| Check | Completed result |
| --- | --- |
| `go test ./... -count=1 -timeout=10m -json` | PASS, 28 tested packages / 3 packages without tests; 1,583 passing top-level tests, 5,632 passing test/subtest actions, 20 skipped actions, zero failures; 153.711 s |
| `go run ./scripts/verify race` | PASS, 1,286.570 s; isolated capacity, all serial internal packages and complete integration; no assertions weakened |
| `go test -race ./tests/compatibility -count=1` | PASS, 28.570 s |
| `go vet ./...` | PASS, 0.538 s |
| `bun x tsc --noEmit` | PASS |
| `bun test --preload @opentui/solid/preload apps/tui` | PASS, 284 tests; all 38 TUI/locked-input files remain byte-identical to main |
| GUI `bun run check` | PASS, typecheck plus 67 files / 1,204 tests |
| GUI `bun run build` | PASS; combined minified bundle warning at 514.35 kB |
| Rust `cargo test --offline` | PASS, 181 tests |
| Rust clippy / format | PASS, `cargo clippy --offline -- -D warnings`, `cargo fmt --check` |
| Trial / native-harness Python unit tests | PASS, 21 / 18 tests; synthetic fixture evidence only |
| Diff whitespace and new report links | PASS |

Independent source review found and resolved one Important integration defect:
controlled failover included local privacy preparation in logical upstream
TTFT/duration and lost prior network duration after a second preparation failure.
Four delayed-detector regressions now cover first success, successful fallback,
blocked second preparation and blocked first preparation. They preserve all
actual network intervals, real event timestamps, total deadline and per-attempt
TTFT while excluding measured local preparation from projected logical metrics.
The scoped re-review found the correction consistent with those contracts.

A separate harness integration probe reproduced `source_not_regular` for main's
existing tracked release-script directory alias. The source fingerprint reader
now admits only that exact HEAD/index-tracked internal link, binds its link text
and separately hashes all 27 tracked target-source files. Unknown, dangling,
external and wrong-type links remain rejected; generic artifact hashing is
unchanged and still rejects links. Five added regressions preserve old no-alias
manifest semantics and source/native proof fields. The actual read-only source
fingerprint now succeeds; this is harness validation, not a model/native run.

Initial full-Go and broad-race attempts retain failures from a compatibility
fixture missing the mandatory private-container seam, source-era SSE-abort
expectations, and the broad race suite's capacity-test timeout. Only synthetic
fixtures/obsolete expectations were corrected; production guards and main's
committed-SSE abort behavior stayed in place. The final race entry uses the
repository's existing isolated capacity test followed by serial internal tests,
excluding only the duplicate capacity invocation. One duplicate focused run was
terminated and is recorded as failed/canceled, not a passing run or proven
deadlock. A TUI invocation missing the prescribed explicit preload failed; the
correct entry passed after its sandbox-denied synthetic loopback fixture was
allowed. Rust/harness initial sandbox-denied fixture attempts are likewise not
promoted to PASS.

`verify`, protocol-probe and package-release GitHub workflows are manually
disabled at inspection; local checks are not remote CI. No workflow was enabled
or dispatched. Native launch, actual-model and near-capacity resource trials
have not been rerun on the integrated source; gated/skipped tests do not count
as those acceptances.

## Earlier source-bound model quality

The original [2026-10-29 report](2026-10-29-actual-acceptance.md) remains unchanged,
including its 16/20 misses. Later bounded inference-context corrections preserved
full inference and added independent natural fragments outside standalone ASCII
snake identifiers. Additional model-returned PERSON spans still pass the original
filtering, overlap, action and allow-list rules; no hardcoded-name detector was
added. Detection/cache semantics changed to `privacy-detection/v2`.

At that later source, the original 20 variants were detected and masked 20/20 by
the production Backend/fresh Engine, with eight history units masked and no new
helper work for cached repeats. A frozen held-out positive set improved 19/20 to
20/20 with 0/24 accepted negatives; a separate exploratory set improved 7/10 to
10/10 with 0/6 accepted negatives. These populations are synthetic and fixed.
A later plain sentence, “Alice can be reached at native@example.invalid.”,
still missed the accepted PERSON span while masking the configured email; raw
model output versus downstream filtering was not distinguished for that miss.
The passing native fixture used “My name is Alice. Email: native@example.invalid.”
This is no general precision/recall or arbitrary-text guarantee.

The model is pinned to LocalAI GGUF revision
`935d86882f4b5dc6e0eef05aae48ae5ba0a82a7a`, 1,637,572,192 bytes,
SHA-256 `80efc1803eda7c095a79741d2008c07e2e0a57b01bac8825fbeb448fd097998c`.
The pf-v2 darwin-arm64 archive SHA-256 is
`13ea258cc139dd0fc024f8eab70ee3566aa12ce6b5ab71f890b68bc8507159d3`.
The extracted helper is unchanged and was not re-signed. Neither model weights
nor its downloaded helper cache is bundled in the prepared App archives.

## Earlier resource acceptance and accepted cost

Production known-value matching uses stable 4,096-state pages, allocating actual
states without relocating an old contiguous array. The request limit remains
8 MiB; idle-known and active-map payload budgets remain separately 64 MiB. Those
are accounting budgets, not process RSS limits.

For the same shared-prefix synthetic fixture, explicit cumulative arrays fell
from 1,614,414,192 to 29,753,616 bytes (about 98.16%); retained scan arrays were
25,560,056 bytes. This percentage is not an RSS reduction. Disjoint near-capacity
input retained 67,092,361 states, with 1,878,983,196 cumulative explicit array bytes
and 1,610,613,752 retained scan-array bytes. Paging does not compress distinct
paths.

The final source-bound external worker sampler recorded 312,803,328 bytes peak
RSS for shared near-64-MiB history (59 samples), and 2,110,111,744 bytes for disjoint
history (222 samples, 22.124 seconds). Six cases passed, including 1/2/8 Engine
requests, waiting/build/scan cancellation, recovery, zero final active bytes and
owned worker/reader/watcher joins. The cooperative guard probe joined in 6 ms
without TERM/KILL. Sampling targeted 100 ms with adaptive watchdogs; Go's 2-GiB
soft memory limit is not a hard process ceiling. Natural reclamation and explicit
GC/scavenging were recorded separately; immediate OS baseline return was not
proved. These are worker-only measurements, not total GUI/helper/OS memory.
Further matcher optimization and a same-workload Magpie comparison are deferred.

## Earlier native and signing evidence

The combined later P20/P21/P22 runs bind source fingerprint
`9b64a3e306190ca5d4214bcc0edecb9cb90a21dfe04a9a25c7fd654765321022`
(980 files). The 11-step P21 debug GUI run used test-hosted production Core
composition; it is separate from the later pre-sign release-acceptance variant.
The original model/performance runs repeat the same 20 samples across phases;
60 completed phase requests are not 60 distinct recognition samples. Helper
submission counts include canceled work, not only completed inference.

The later release build binds fingerprint
`596eaba7a2e58738348c79aadfa56313d2a85715c1300442e15b25d209bfb168`
(979 files). The sole transition removed generated `c4_probe.toml`; its original
bytes and conversion receipt remain. Business source was otherwise unchanged.
At that source, the pre-sign acceptance variant completed eight native stages:
start, settings, privacy processing, restart preserving state, clear, restart
confirming cleared state, natural stop and normal quit. It included real local
model PERSON recognition, four fake-upstream HTTP modes, cache/journal persistence
and all owned process/cohort joins.

Native actions used bounded public Apple Accessibility APIs against the uniquely
identified acceptance variant. Restart/stop used the product's zero-inflight
automatic-confirmation path; busy confirmation UI was not exercised. Configuration
was seeded through controlled CLI/API calls, not every form physically typed.
Shipping App identity received static checks and was not launched. The acceptance
variant has an explicit isolated launcher/library overlay and is not represented
as an unchanged shipping executable. System-managed WebKit delegates were
validated using public running-code identity/window ownership; no whole-OS
service-termination or RSS claim follows. Core path selection remains manual.

The two original App bundles received Developer ID signatures. This is local
signing evidence for those original artifacts, not notarization, mounted-copy
acceptance or signing of current integrated code. Original pre-sign run and signed
stage identities are distinct and are not relabeled after integration.

## Retained failures and distribution gates

Historical failures remain classified as failures: the initial model context
misses; private fake-response omission of `role: assistant`; controller self-probe
classification errors; guarded App lookup timeouts; WebKit delegate rejection;
and a lifecycle harness that incorrectly expected a confirmation dialog at zero
inflight requests. Corrections to private fixtures/controllers do not prove
production behavior by themselves. A few early diagnostic attempts lacked an
original join receipt; later no-candidate observations prove current absence,
not a retroactive successful join. Original reports/receipts are preserved.

Apple submission commands were rejected by automatic approval before execution.
No remote upload, submission ID or Apple ticket exists. Signed App ZIPs were
prepared and independently checked locally; current integration does not reuse
their source identity or promote them to current-source delivery artifacts.
App/DMG notarization, stapling/Gatekeeper, post-sign read-only mounted and isolated
copy native acceptance, and final distributable DMG delivery remain incomplete.
They belong to a separately authorized distribution gate and do not block this
source-only PR after its code checks/review pass. No shared current pointer,
active App/Core, real account/provider/OpenCode configuration or installation
was changed by this integration. Windows-native durability, other-macOS native
runs, real-provider accuracy and physical keyboard/IME acceptance are unproved.
