# Privacy acceptance harness — bounded actual acceptance

`offline` runs package checks. Explicitly authorized `model` and `performance`
invoke a dormant package-local Go trial using production Installer/Backend/
StartHelper. `native` uses a separate debug guard, mounted App hook, joined Rust
observations and an isolated supervisor. Source implementation or offline tests
alone never establish actual P20/P21/P22 acceptance; inspect each source-bound
run's receipts and failures. Final bounded P20/P21/P22 actual runs passed; see
[actual acceptance](../../docs/evidence/privacy-masking/2026-10-29-actual-acceptance.md)
for recognition limits and source/run identities. The initial actual model run passed the four fixed
recognition cases but failed a later combined masking case; its FAIL evidence
is preserved separately in the ignored session report.

Current-source integration status is in the
[2026-10-30 report](../../docs/evidence/privacy-masking/2026-10-30-main-integration.md).
Later fixed-model quality and resource trials use their recorded historical
source fingerprints; they are not automatically rerun by this harness or by a
merge. The separate pre-sign release GUI trial used an explicit acceptance
variant and idle lifecycle operations. Integrated native runtime, busy
confirmation UI, notarization and distribution acceptance remain separate gates.

From the repository root, with a fresh, never-used absolute leaf directly below
the approved temporary parent:

```sh
python3 -B -m scripts.privacy_trial.trial --mode offline --run-root /private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/privacy-offline-new-run
python3 -B -m unittest scripts.privacy_trial.test_trial
cd apps/gui
python3 -B -m unittest discover -s scripts/c4_trial -p 'test_privacy_acceptance.py'
```

The parent is checked before any run writes or commands; its ancestors must be
non-symlink directories owned by this user/root. The parent must be user-owned
and not group/other writable; the exclusive run is 0700. Existing roots, HOME,
source overlaps, relative paths, and symlink ancestors are refused. No default
LAB, account, runtime HOME, config, state, service or listener is used. Fake
listeners are allocated by the actual Go tests, not connected to existing ports.

The runtime environment excludes credentials/proxy variables and uses private
HOME/XDG/TMP/build cache locations. Installed Go modules are borrowed read-only
with `GOENV=off`, `-mod=readonly`, `GOPROXY=off`, and `GOSUMDB=off`; missing
modules fail, never download. No dependency install is performed. Rustup is not
given a real HOME; the isolated cargo version can therefore be unavailable.

`source-manifest.json` binds every tracked/nonignored untracked regular file,
including dirty feature files, plus tracked deletions. The one permitted source
alias is current main's tracked `apps/gui/macos/ci_scripts/release` symlink:
HEAD and index must both retain its exact Git mode/blob and its working target
must be exactly `../../../../scripts/release`, resolving to the real in-checkout
`scripts/release` directory. Its row hashes the link text itself; actual target
source files remain separate rows. Unknown, changed, untracked, dangling or
external aliases are refused. Generic artifact `hash_files` remains regular-file
only. Manifest top-level keys and file-row fields are unchanged; checkouts with
no alias retain their original manifest semantics and scope. It distinguishes HEAD
from the actual tested dirty tree. Ignored files, external toolchain binaries,
and ignored build products are outside its explicitly recorded scope. The
manifest is recomputed after execution. A mismatch fails every mode and command
result (CLI exit 1), including successful actual P20/P21/P22 evidence.
The report drops measurements, native receipts and artifact attribution. A
`source-invalid.json` marker refuses subsequent artifact validation/import; any
retained raw child measurements/receipts are diagnostic only, not handoff proof.
No child or source-run files are deleted to enforce invalidation.

`evidence.json` records P IDs, layer, source digest, artifact digest (`null` when
not applicable/verified), actual command, result, and limitations. For offline layers, PASS means only that the named package command exited zero.
Actual P20/P22 rows require the complete measured matrix and P21 requires the
validated native receipt plus cleanup joins. Their PASS is limited to each exact
specification requirement, never release or installation acceptance. The
Restorer, actual Relay, Dispatcher/HTTP, and actual helper/native P07 rows are
independent. Production accepts only n omitted/1 and choice index 0.

No subprocess stdout/stderr is retained, even on failure; diagnostics contain
fixed codes/counts/digests only. Commands retain an unreaped supervisor leader
until owned-group cleanup on success, nonzero exit, interruption and timeout.
The fixed four-byte status pipe is not a log; descendant-held pipe EOF is covered
by concrete offline regressions. Evidence is retained, not recursively removed. Run-root
reuse is always refused. This is a cooperative private-run boundary, not a
guarantee against an adversary continuously renaming writable ancestors during
individual system calls. Do not run from a shared writable temporary parent.

Synthetic benchmarks (not real-model performance acceptance):

```sh
go test ./internal/privacy -run '^$' -bench 'BenchmarkPrivacy(Rules|WarmHistory)$' -benchtime=1x -count=1
```

Rules uses 8 MiB synthetic text. WarmHistory uses eight concurrent requests
with repeated synthetic history through a shared real Engine/TokenStore. It
does not claim model inference counts, cold/warm model timings, or RSS.

## Artifact-dependent entries (explicit authorization required)

Only an explicitly authorized `--mode model` may acquire the pinned model/helper
through the production installer. It uses full SHA verification, then Backend
obtains fresh single-use credentials for real StartHelper calls. No arbitrary
executable/model argument or asserted verification credential is accepted.

`--mode performance --artifacts-from ABSOLUTE_EARLIER_MODEL_RUN` and optional
`--mode model --artifacts-from ABSOLUTE_EARLIER_MODEL_RUN` copy only the
earlier run's hash-bound `state/privacy/model-cache` files into a fresh exclusive
run. No settings, tokens, detection cache or credential is copied. Symlinks,
hardlinks, unexpected paths/receipt fields and changing bytes are refused. The
receipt is NOT launch authority: the production installer repeats pinned full
verification in the new run before issuing fresh launch credentials. No artifact
source in performance means NOT_RUN. Model without a source explicitly acquires
the pinned bytes. Model with a source never calls Start/download. A hash-only
handoff proves bytes only; it does not upgrade a failed source run to acceptance.

Both entries run `go test ./internal/privacy/pii -run
'^TestPrivacyActualHelperTrial$' -count=1` with an explicit private
invocation environment. Acquisition/verification has a 25-minute bound, followed
by a fresh 10-minute workload bound; model has an outer 37-minute Go timeout and
performance 12 minutes. Normal package tests skip this dormant entry before
artifact/network access. Both invoke the same matrix also exercised by
`TestPrivacyTrialFullFakeMatrix`, using installer-issued synthetic credentials:

- Four fixed accuracy cases: English person, Chinese context with person/email,
  exact start/end boundaries, and negative prose. Supported labels and exact
  UTF-8 byte spans are checked; the model-card's intentionally ignored date/URL
  labels are not promoted to supported masking categories. A separate Engine
  positive check uses the original exact person fixture with a fresh TokenStore,
  no local candidates, and a required model-source PERSON hit plus masked body.
- Production Engine + Service-frozen Backend identity and temporary TokenStores:
  20 disabled, rules-only, process-cold, process-warm/cache-miss and cache-hit
  samples. Disabled/rules/process-warm/cache-hit use the same 20 texts; disabled
  must preserve bytes with zero hits/wait/submissions. Separate stores prevent
  model-known values contaminating the rules baseline. Each process-cold sample
  uses a distinct text after production unload/join and must start a new helper;
  all 20 loads are checked. This does not flush OS filesystem caches. Process-warm
  misses must submit one frame without changing the loaded helper; cache hits
  submit none. Legacy `cold_ms` now means process-warm/cache-miss, `warm_ms` means
  cache-hit; `process_cold_ms` is separate. All have nearest-rank P50/P95.
  Exact Engine `Masking` and Backend `ModelWait` are recorded in ns. ModelWait is
  queue wait ONLY. The preserved `local_excluding_model_wait_ns` schema field is
  wall time excluding queue wait, including helper startup/model inference; it is
  neither CPU time nor pure Go overhead. A separate 8 MiB rules case is included.
- Model-source private_person span coverage is observed from each timed Engine
  call's actual Backend result, before any known-token replacement. Safe per-phase
  detected/missed counts sum to 20 for process-cold, warm/cache-miss and cache-hit.
  Arbitrary appended performance text is not a universal accuracy acceptance
  corpus. A detected person must be masked; a detector miss is explicitly counted
  and adds a material limitation to successful evidence. The actual initial,
  second and diagnostic failures remain preserved: the exact failing appended
  sample had no covering person span in a cached Backend recheck, proving a model
  miss rather than an Engine dropping a detected person. Fixed four-case accuracy
  and fresh-store positive Engine assertions remain mandatory; inputs were not
  replaced to conceal the miss.
- Eight repeated-history messages must submit exactly three helper texts in two
  batches (full context plus independent views), then zero new batches on repeat; eight concurrent requests must finish.
  Accepted complete stdin frames/texts are **SUBMITTED**, not completed inferences.
- In-flight request cancellation acknowledgement is separate from final joins.
  A deliberate production Backend unload checks actual wait/stderr channels;
  final service/backend/helper/worker/cache/download joins are also required.
  All eight concurrent outcomes are drained before cleanup, including errors;
  accepted count and finished count are separate safe evidence.
- Owned-PID RSS sampling starts synchronously in Start, before readiness, and
  continues at 100ms, at most 6000 ticks/process, through runtime. macOS kernel
  microsecond birth identity is checked around each bounded ps read, so PID reuse
  cannot donate a sample. Loading/runtime sample counts and sampled peaks are
  separate. This is a sampled peak, not a continuous maximum. Failed/unsupported
  sampling is explicit unknown and fails acceptance, never zero RSS.
- A separate own-PID sampler records Go trial-host baseline/final/maximum sampled
  RSS across policy/store setup, workloads, cancellation and service/backend
  joins, using the same birth identity checks. It is not production router or GUI
  RSS. Independent host/helper maxima are never added into a simultaneous total.
  Joins prove release; RSS is not required to return to baseline. Ordinary fake
  matrix tests inject this reader for portability; actual trials always use the
  real Darwin reader and never substitute synthetic RSS.

Malformed/truncated IPC, wrong UTF-8 spans and unknown labels are injected only
by compiled **fake helpers** through the real Backend/parser, with real wait,
stderr, worker and cache joins. The actual pinned helper is not claimed to have
emitted malformed output. These negatives run in ordinary offline package tests;
they are not mislabeled pinned-executable results. All persisted measurements
are safe counts/codes/timings/identities, never bodies/replies/mappings/originals.
The runnable matrix is source implemented and offline validated. Actual
model/native/performance claims require separately authorized executions and
independent receipt review. Fixed failure phase/sample/code metadata is retained
without raw model responses or input text.

## Native entry (Darwin actual bounded run verified 2026-10-29)

Do **not** execute this without separate explicit native/model authorization:

```sh
python3 -B -m scripts.privacy_trial.trial --mode native --run-root "$NEW_NATIVE_ROOT" --artifacts-from "$EARLIER_MODEL_RUN"
```

`NEW_NATIVE_ROOT` must be a never-used direct child of the approved parent named
`native-` followed by 32 lowercase hexadecimal characters. Native never acquires
artifacts. It privately copies the earlier hash-bound handoff, compiles the
specifically named dormant `internal/app` test host using `go test -c`, and builds
a debug-only, distinct-identifier, deferred-window GUI. Installed public crates.io
cache entries are filtered by Cargo.lock and copied into a private writable cache;
builds are locked/offline and runtime environments do not inherit credentials.

The host independently checks root/manifest/nonce/permissions/no-follow identities,
fixed commands/layout and pinned artifacts before `RunWithPrivacyContainer`.
It owns the fixed container capability through init/serve/shutdown. A private
parent pipe controls lifetime; no control credential crosses into Python or Vue.
Port collisions are checked by bind, not by contacting or stopping the listener.
Only a post-bind host receipt permits Rust's authenticated instance/epoch check,
which completes before the WebView/controller can connect. GUI service management,
adoption, auto-start, model download and arbitrary transport routes are refused.

The probe uses the actual mounted App's usePrivacy/useMasking instances for
save/preview/observations/clear/cancel/remove and sensitive-state cleanup. Fixed
Rust data requests check ordinary, streaming and two-tool restoration; read-abort
and control observations require owned task joins, not invocation/map-removal
counts. Receipts are closed, nonce/source/artifact/document/step bound; reload
revokes the single admitted document. After asynchronous joins, Rust revalidates
nonce/document admission; final receipt/marker and request-fact commits are
serialized with revocation. No admission lock is held during a transport await.
Python validates/aggregates safe receipts,
not protocol facts. The original string-only synthetic receipt is no longer valid.

Evidence is labeled **native GUI against test-hosted production Core composition**,
with separate host/GUI digests and per-file helper/model hashes. Even a later
successful run proves only the exact P21 save/preview/ordinary/stream/tools/
records/clear workflow against this test host. Production router executable
startup, packaging, OS-container/service admission and physical interaction
remain excluded claims. Normal release/C4 behavior is not repointed to this host.

## Focused actual history diagnostic

`--mode history --artifacts-from EARLIER_HASH_BOUND_RUN` uses a fresh exclusive
root, fresh production verification, the four accuracy cases and fixed Engine
positive proof, then the original eight-message history/concurrency/cancellation
workload. It skips the twenty timed reloads. It never projects P20/P21/P22 PASS
or exports a new artifact receipt; success is diagnostic-only.

History evidence records raw detected, accepted, filtered and unmasked units,
including raw-detected/unmasked and accepted/unmasked intersections. The original
actual broad PERSON candidates overlapped the underscored marker in all eight
units. Approved false-positive protections run before longest-first overlap
selection; PERSON normalization rejects embedded underscores. Broad rejected raw
coverage is a normalization/model-quality limitation, never proof that Engine
failed to mask an accepted span. Corresponding accepted/unmasked count must be
zero. Raw rejected/unmasked counts remain visible.

RSS failures preserve fixed classifications (`rss_zero`, identity/process change,
unavailable/shape/value/read failures or sample-limit) and remain unknown; these
codes do not turn a read failure into a zero or a successful acceptance claim.

Helper RSS's `helper_sampling_scope=load_runtime_until_planned_unload` ends each
exact helper's sampler BEFORE a deliberate unload or final service close. The
sampler is stopped and joined while the owned helper remains live, then the
production unload/close and independent process/stderr/worker/cache/service joins
are verified. Host RSS continues through those joins. This measures helper load
and runtime sampled peaks, not an unload/cleanup peak. No post-stop read can
misclassify an intentionally terminated process's zero RSS as a live sample.
Initial/loading/runtime zero values, read failures and identity changes remain
sticky unknown failures, even after a planned stop; safe failure evidence gives
process ordinal, phase and successful-sample count at the first failure.

The previous long run's `rss_zero` had no phase detail, so its exact point remains
unknown. The narrower explicit sampling window does not establish that historical
zero was terminal, and never reclassifies initial/live errors as success.

Native preparation keeps the imported hash-bound model cache under the fixed
private `state/privacy/model-cache` staging path. The Go host independently
validates/pins that staging layout and performs production pinned verification
BEFORE any Core initialization. Runtime `container/application/state` must be
pristine. The host initializes its policy/key pair first, then moves only the
cache through its pinned root and verifies the moved directory identity. A fresh
production verification in runtime state is required before serving; credentials,
settings and tokens are never imported. This preserves fail-closed recovery for
an incomplete model-cache-only privacy state.

After validated admission, a failure may produce an exclusive private
`native-host-failure.json` with only nonce/source/host binding, fixed stage and
CLI exit code. No stdout/stderr, config or credential values are retained. An
existing failure receipt rejects admission of that root again, alongside the
existing used/readiness/probe replay guards.

The native-only saved draft explicitly includes the fixed synthetic reserved
email in `words`, with personal/model detection enabled. This makes P21 a
custom-word masking/restoration workflow with the real model enabled; it does not
claim reserved-example-domain email recognition by the model. P20's independent
fixed model-positive proof supplies that separate recognition evidence. The old
interrupted native attempt's precise step remains unknown; the reserved-domain
fixture mismatch was independently identified from approved filters.

Rust writes private exclusive `native-diagnostic-<closed-stage>-<status>.json`
files for bootstrap, document admission, connection wait and mounted probe
operations. They bind nonce/document/source/host/GUI/artifact identity and carry
only closed stages/status, with `authority=diagnostic_only`; no raw exception or
private draft is sent. Document-bound IPC diagnostics use the same admission and
revocation guard. They never advance sequence, request/join facts or create a
terminal receipt. A failed-stage file wakes Python's receiver as failure; only
unchanged Finish plus actual joined Rust facts can produce P21 evidence.

A fresh Core's disabled-model GET may truthfully report `installed=false`: its
Installer has not inherited verification from the separate host instance.
The native probe requires a supported available document and draft before save;
enabling model detection invokes the production Service/Backend verification,
and the authoritative save response must report installed=true. No host launch
credential or installation claim is injected into Core, and nothing downloads.
The private reload-state diagnostic contains only boolean/null observations of
reload completion, document/draft/availability and model support/installation;
no HTTP body, policy words, token or raw decoder error is exported.

Every native data probe sends one fixed synthetic `X-Router-Session` scoped by
run nonce and request mode. Core's required session-identity contract is unchanged.
The actual request-builder regression gates all four modes on that header before
returning restored ordinary/SSE/tool replies or observing the read abort.
Failed owned data tasks, after joining and rechecking document admission, may
write an HTTP diagnostic: nullable status, closed Rust error enum and whitelisted
Core response-code enum. At most64KiB of error body is inspected in memory solely
for that whitelist; no body/message/token/header value is persisted. Unknown
codes map to `other`, and diagnostic files cannot produce completed/join facts.

Python receipt collection rechecks the authoritative probe completion marker after
observing a failed/ended child boundary: the writer may have published a valid
receipt between those reads. This bounded recheck still runs the full receipt
validator and cannot bypass independent cleanup verification. Closed Python
outcome diagnostics record start/receive/cleanup phase, sanitized exception code,
receive/cleanup booleans and in-memory/disk manifest-context agreement. They are
explicitly diagnostic_only, retain no raw exception text and never turn an older
CLI FAIL into PASS. The historical v5 aggregate failure's exact cause remains
unknown despite its independently valid native receipt and successful joins.

On Darwin only, `killpg(SIGKILL)` can return EPERM when the still-unreaped owned
leader is the only zombie left in its group. The native closer uses a strict
fallback only for that error: bounded fixed numeric ps inventory must include
that exact leader/PGID, every row must be owned by this uid and in Z state, and
no live, foreign, duplicate, missing or malformed entry is accepted. The leader
stays unreaped throughout inspection, then the caller waits once without any
post-reap signal. Unknown inventory remains failure. Normal live-group kill and
independent joined/nonce receipts are unchanged; EPERM is never ignored blindly.

## Bounded mixed-code PERSON context views

The detector keeps full-text inference and its existing short-text batching.
It additionally classifies natural-text fragments outside standalone ASCII
snake identifiers as independent helper inputs. This addresses the pinned
model's observed context sensitivity without guessing names or relaxing the
original-text PERSON/code/filename/path guards. Only returned `private_person`
spans are mapped back to the original text; duplicate spans are removed. Other
labels retain the original full-text result.

One helper attempt admits at most 32 fragment placements, four per original
text, and 64 KiB of added text, with no fragment exceeding 12 KiB. Oversized
fragments are skipped whole. Repeated fragments share one independent helper
input; fragments are never paragraph-joined. The existing single GPU-to-CPU
retry may repeat this bounded attempt. All work uses the existing request/drain
context and lifecycle. Added inputs, cache keys and diagnostics retain no new
plaintext on disk. The detector semantic identity is `privacy-detection/v2`,
so earlier detection-cache entries cannot supply the previous results.

The fixed performance payload now submits two IPC frames per cache miss. The
fixed eight-message history submits one joined full-context text plus two
unique independent context texts in two frames; its cache repeat still submits
zero. These are submission facts, not completed-inference counts. Existing
historical failures and acceptance reports retain their original source binding.

The dormant `TestPrivacyQualityDiagnostic` additionally compares direct pinned
helper spans with production Backend/Resolve/Engine behavior using a frozen
20-positive/24-negative heldout corpus, ten exploratory positive/six negative
cases, all twenty original appended variants and eight repeated-history units.
Ordinary tests skip it. Its authorized runner uses the existing exclusive-root,
private-environment, full-hash artifact-import and owned-process contracts.
Persisted diagnostics contain closed fixture IDs/counts/shapes/identity only.
These synthetic results do not establish general PII recall or precision.
