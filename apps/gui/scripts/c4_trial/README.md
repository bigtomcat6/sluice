# AUTO-GENERATED C4 TRIAL TOOL v1; canonical source apps/gui/scripts/c4_trial/

# C4 manual trial — fake upstreams only

No real provider, user Core, original lab/core, C2 backup, C3 artifacts, OpenCode,
installation, service or OS accessibility preference is touched by the launcher.
Tooling alone is not an acceptance PASS; dated tester results are recorded below.
Requires macOS, Python 3, sandbox-exec and the existing
offline Go/Rust/Bun caches; unsupported isolation fails closed.

**Default remains manual.** Merely exporting `GUI_C4_ACCEPTANCE` does not opt the
launcher in; its runtime environment does not inherit that variable.

## Current-source acceptance entries (2026-10-31)

From the checkout under test, with no deployment. Each builds that checkout offline
and owns the same isolated run root, fake upstreams and synthetic credentials:

```sh
python3 -B apps/gui/scripts/c4_trial/trial.py start --test-acceptance=workflow  # C4
python3 -B apps/gui/scripts/c4_trial/trial.py start --test-acceptance=c5        # C5, then C6/C7 preflight
python3 -B apps/gui/scripts/c4_trial/c8_acceptance.py                           # C8; do not use `start` directly
python3 -B apps/gui/scripts/c4_trial/trial.py stop
```

- A deployed copy records the checkout that deployed it in `c4-trial-tools/source-checkout`.
- Core is built from `corehost`, a test-only entry using the run root as its privacy
  container; it is never part of a release App, and `cmd/sluice` keeps the account-only rule.
- `c8_acceptance.py` supervises the probe and verifies its receipts. Evidence goes to
  `router-lab/c8-evidence/native-<id>/`.
- C8 window screenshots need Screen Recording for the launching app, which no tool here
  grants. Without it `proof.json` has status `PASS_WITHOUT_MANAGER_LIFECYCLE_WITH_UNVERIFIED_HIDDEN_START_AND_SCREENSHOTS_NOT_RUN`
  and lists `screenshots_not_run`; that is not screenshot evidence.
- The trial runs no lifecycle manager. A build with `VITE_C4_TRIAL=1` connects to its Core
  directly, and debug-only `c4_trial` paths report Core status as unknown and print the
  OpenCode fragment. C4 and C5 therefore do not exercise the managed connection path.
- **C8 does not cover the Core lifecycle.** With no manager in the trial, it opens the stop
  and restart confirmations from the card and the menu bar, then leaves them without
  confirming, and fails if the external Core's PID changes. Its other stages are OpenCode
  write, autostart, narrow layout, logs and health. A real GUI stop, start or restart is
  listed under `not_covered` in `proof.json`; the fixture manager in
  `scripts/release/NATIVE_UPGRADE.md` is a sealed pipeline that this trial cannot join.
- C4 stops at `ReduceMotionNeed` until a person changes the real system preference, then
  restores it at `restore_motion_need`. Without that, `Reduced`, `MotionRestored`, frame
  metrics and `ProbeComplete` are `NOT_RUN`, and the probe reports `Failed` after 180 seconds.

## Exactly one command each

`<workspace>` is the local directory containing this repository and `router-lab`.

Start (foreground; keep this terminal open):

```sh
<workspace>/router-lab/c4-trial start
```

Stop and remove **only this new trial run**, from another terminal:

```sh
<workspace>/router-lab/c4-trial stop
```

The current marked copies are already present: no deployment or other startup
step is required. Ordinary personal trials need neither acceptance nor stress mode.
Stop cleans only its own trial processes/data, never other lab assets.

Ctrl+C or normal GUI Quit also stops the rest. Red close remains the normal GUI
hide action, not Quit. Do not use nohup, disown, launchctl, a global install, or
kill-by-port. Start rejects an existing active/stale run before spawning children;
stop is repeat-safe. `C4 READY` means native path precheck succeeded, two fake
listeners and Core are ready, all eight sessions completed a request, and the
manual GUI process survived startup. The tester must still verify the GUI's
connected snapshot, **one** normal SSE, title, actual native paths and rendering.

Builds are offline from the current source, not the original lab-router binary.
The new owned directory is `router-lab/c3-runtime.c4_trial_<32 hex nonce>` (0700).
Its HOME/XDG/tmp, explicit full 0600 settings, Core config/state/tokens/DB, logs,
and private binary copies are all inside that directory. The debug identifier is
`local.modelrouter.gui.c3-runtime`, distinct from the normal GUI. The title is
`Sluice C4 TRIAL — FAKE ONLY`. The existing `GUI_C3_PROBE=paths` process exits
before settings/connection/App mount; actual GUI has that flag **unset**, only
`GUI_C4_TRIAL_ROOT` set in normal manual mode. There are no automatic C3 actions/capabilities.

The debug native guard checks identifier, actual HOME/config/log, owned marker,
no-symlink ancestors, and exact router/config/state/auto-start settings. Reads,
inspection, CLI, migration and settings writes cannot select outside paths.
Trial token/config/settings reads use checked directory-relative opens, validate
the opened regular file's owner, 0600 mode, single link and device/inode, and
recheck the entry before returning data. Startup checks existing state leaves
(including DB sidecars) without reading DB contents. These are defensive
preflight checks, **not** confinement of Core/SQLite's later pathname opens or
protection against a hostile same-UID writer after preflight. No new Core/VFS
behavior is installed. The existing fake-port-only network restriction remains.
The trial build sets its only window to `create:false`; paths-only precheck exits
without a WebView. Actual trial setup validates paths/settings and registers all
application/probe/tray state before explicitly building main with Tauri's API.
Normal GUI window creation outside trial mode is unchanged.
The private router wrapper revalidates exact config/state/argv then execs Core
under Seatbelt. Outbound TCP is allowed only to IPv4 loopback fake ports
18921/18922; everything else is denied, including remote presets, redirects,
other local ports and IPv6. `tcp4 "localhost:port"` is Seatbelt's **literal
127.0.0.1** syntax, not a DNS hostname allowlist. No HTTP preflight is used as an
egress guarantee. Runtime children receive a clean environment, not real keys,
proxy variables, or real XDG paths. GUI settings cannot enable auto-start.

## Prepared data and workload

### C6 static OpenCode preparation (no execution permission)

`c6_config.py` prepares sibling `opencode-config/c6-trial.json` **only after an
owned trial is READY**. It uses the managed active manifest/owner/inode and live
supervisor identity, checks the ephemeral data-token's private metadata without
reading its bytes, and emits only a `{file:...}` reference at the fixed fake-only
data URL. Unknown existing output is preserved; only its exact generated shape
or the explicit USERPREP_REGENERATE placeholder is replaceable. Run it again for
each new owned trial: stop deletes that run/token, so an old config is unusable.
These are cooperative quiescent-run checks, not hostile same-UID atomic isolation.

```sh
python3 -B <workspace>/router-lab/c4-trial-tools/c6_config.py
```

This command neither launches a trial nor invokes OpenCode. User-only OpenCode
commands and global/managed/plugin isolation caveats are in sibling lab README
C6 §5.1/§5.3. USERPREP did not run OpenCode or a physical trial. A later controller/
tester owns runtime observations, optional user messages, and normal managed stop;
do not treat a prepared config or synthetic helper tests as runtime acceptance.

- Core data/control: **127.0.0.1:18917 / 18918**. Fake A/B: **18921 / 18922**.
  Occupied fixed ports fail closed. Do not kill an unknown listener or default Core.
- Models: `fake-big` (context 200000, output 4096), `fake-small` (50000/2048).
- `fake-a` offers both (`fake-big` upstream `big-upstream`); `fake-b` offers small.
- `build`: both models/providers; `implementer`: small with A/B available;
  `tester`: small/B. All begin on small, with build+implementer current/default A
  and tester current/default B. Provider TTL starts at 300. B eligibility on
  implementer is a fake-only C5/C7 setup correction: provider removal remains a
  valid candidate without changing business validation or selecting B at startup.
- Eight stable sessions: four build, two implementer, two tester. New-user cohort
  follows selection every few seconds, mixed cohorts alternate new turns/tools,
  continual tools stay pinned for ~90 seconds then begin another turn, idle tools
  wait **15 seconds after completion** (~18 seconds start-to-start), starting a
  new turn every fourth request. Tool requests have valid assistant tool_calls
  history and a final `tool` message. No workload control PUT/selection/model call.
- Removing/recreating `build` causes bounded 404s; traffic resumes on the **same
  literal link id**, without silently recreating or choosing a substitute.
- Fake SSE: sixty content chunks at compensated 50ms deadlines, final usage at
  3s: prompt 1000, output 60, total 1060, cached 800 when warm. Three seconds provides
  a positive inflight fixture across at least two 1Hz snapshot intervals (the old
  1s fixture did not). Continual cohorts start a new turn every 18 requests:
  18 × (3s streaming + 2s idle) ≈ 90s, still within the 180s old-edge deadline.
  Workload requests max_tokens=60; readiness/HTTP/cleanup deadlines are unchanged.
  First prefix+upstream-model
  request on each fake, or after >10s, has cached 0. Cold after provider/model
  changes is intentional. Aggregate cache is NOT always 80% (cold and idle samples
  count). Warm samples alone have 800/1000 = **80%** hit; overall/window hit varies.
  Compute sum(cached)/sum(prompt) and sum(output)/sum(duration-ttft);
  expected speed ~20 tok/s, tolerances per spec within 1. No headers, bodies,
  keys or raw session values are logged. Raw session headers stay inside traffic.

## Historical pre-C7 combined manual checklist (C3 user step 6 AND C4)

**Historical C3+C4: ALL PASS.** The user confirmed all C4 checks and the combined C3+C4
functional trial, performed through user-arranged computer use with screenshots.
The former merged/pending step-6 status is historical, not current. This retained
checklist retains the then-current controls (Links/forms/confirmations), not C7
instructions or C7 acceptance. Agent native results alone do not replace that
functional acceptance; C7 user manual §6.3.3 remains pending.

1. Verify the trial title and connected **external** Core. Do not start/stop a
   different Core in Settings. Use ONLY fake URLs and synthetic keys below.
2. **C3 preparation is explicit**: `build` is preloaded for C4. In the GUI delete
   `build` and confirm the restoration warning, then recreate that exact id during
   the following five operations. Background workload errors while it is absent
   are expected; nothing automatically repairs the link.
3. New model: `manual-model` (e.g. context 50000, output 2048).
4. New **custom** provider: `manual-fake`, URL `http://127.0.0.1:18922/v1`, key
   `C4_SYNTHETIC_MANUAL_ONLY_abcdefghijklmnopqrstuvwxyz0123456789`.
   Offer both `manual-model` and `fake-small` (upstream names identical). Never
   choose a real preset or paste a real key. Kernel confinement is a backstop,
   not a reason to use real settings.
5. New link **build**: offer fake-small, fake-big and manual-model; select current
   fake-small; providers fake-a, fake-b, manual-fake. Check declared minimum limits.
6. Switch build provider to manual-fake and confirm; switch model to manual-model
   and confirm; observe the actual new snapshot. This completes all **five C3
   operations** (new model/provider/build link/provider switch/model switch), not
   a replacement wizard or hidden id substitution.
7. Prepare C4 **through GUI controls only**: return build to fake-small/fake-a;
   edit build back to fake-big+fake-small and fake-a+fake-b. Optional manual model
   and provider may remain unused. Do not delete referenced models/providers.
8. Real-time routing: see eight active sessions, build+implementer sharing A, and
   tester on B. Switch build to fake-b on the Links page. Observe simultaneous
   solid new/dashed old paths, new-user migration and continuing-tool retention.
   Continual cohort eventually begins a new turn (~90s max); after the last old
   build session moves, its dashed line disappears (implementer still uses A).
9. **TTL demo**: restore build small/A, wait for idle cohort's next new turn if
    needed (up to ~72s). Set old provider fake-a's cache TTL to **10 in GUI**;
   switch build to B just after idle cohort activity. Its next continuation is
   after a 15s idle: observe migration and `cache_expired` explanation. Busy
   cohorts still use A until a new user turn, so don't confuse the cohorts.
   Use drawer timestamps/request kind to identify the idle session; raw ids are
   deliberately not printed. Repeat by restoring A if timing missed the window.
    The drawer's recent-request decision and the global Latest explanation may be
    short-lived under ongoing traffic; keep the idle session drawer open and repeat
    if needed. A new user turn is not proof of the same-session TTL continuation.
10. Check per-route/link/edge/summary/request/session metrics by the specified
    sums (above), first cold request after changing provider/model, filtering,
    drawer cache countdown, hidden-window pause, and <760px narrow layout. Native
    minimum width is 640; do not use an unsafe fullscreen script.
11. Personally toggle **System Settings → Accessibility → Display → Reduce motion**
    in both directions; this manual user action is allowed, but launcher/GUI never
    changes it. Observe no migration, flow or breathing animations while static
    state/table keeps updating; test both themes. Restore your own original setting
    afterward (also if you stop early). Agent automation requires separate approval.
12. User personally sees the C4 result. Quit GUI or run stop, wait for the explicit
    STOPPED confirmation: real child death + released ports + owned run removed.

## Current C7 manual controls (fake-only; §6.3.3 pending)

Use normal `start`/`stop` above; manual mode does **not** automate these actions.
Keep the trial title/paths and fake-only restrictions; never paste real credentials.

1. On Routes, click the model or target capsule, search/select, inspect the inline
   review and Apply. Model-only, target-only and combined changes use one config
   PUT per Apply; wait for the matching newer snapshot, not an optimistic marker.
2. Click outside to stash without applying; navigate Models → Routes and resume.
   To repeat the rebase case, stash a build target change, edit fake-small context
   50000 → 51000 (output 2048) in Models, then resume/Apply and verify it is retained.
3. Expand the model, select thinking high → 全局, close the panel and Apply.
   Then select max → 本次 for build and Apply: other routes retain global high.
4. Create a disposable route using the inline new row and saved fake model/target;
   delete it through route details and the inline confirmation. The automated
   C5/C7 mode creates/deletes `c5-link`; ordinary manual start does not do so.
5. Inspect details with `!`; explicit pinning makes long info scrollable. Check
   wheel/PageDown reach the last thinking section, search/panel placement, focus/
   Escape, and themes. Browser 375px checks below are not native-width evidence
   (native minimum 640). OS preference changes are not part of this launcher.
6. Observe Real-time Routing only after Apply. Normal stop must join owned groups,
   release ports and remove the owned run; repeat stop is safe. Record personal
   observations separately; do not promote automated PASS to user acceptance.

## TEST ONLY: opt-in native C4 acceptance probe

Tester-owned launch, **not** the combined personal manual checklist:

```sh
<workspace>/router-lab/c4-trial start --test-acceptance=workflow
```

This closed flag passes `GUI_C4_ACCEPTANCE=workflow` only to the actual debug GUI
and the owned workload. It never reaches the paths-only precheck, Core or fakes.
The fixed C3-runtime identifier and full existing C4 Guard remain mandatory;
G0/G1/G2/C3 probe flags must be absent. Release excludes the command, injected
script, capability and C4 permission definition (including stale debug generation).
Normal `start` never grants C4 probe capability or injects the script.

Do not interact with the GUI during the workflow. Observe the private run's
`logs/supervisor.log`, using the root printed by start, without dumping settings,
tokens, requests, headers or DB rows. Logs contain only closed checkpoint enums,
booleans, timestamps and fixed numeric measurement enums plus decimal snapshot
sequence. `LiveRouting` exposes read-only `data-live-sequence` metadata on its root
for independent SSE correlation; it adds no full session identifier.

The probe waits for eight actual rendered sessions, sizes the native window to
1100x800, uses the real Links provider button and one confirmation (A→B), observes
the rendered reverse-old→link→new migration/arrival, solid/dashed paths, shared
build/implementer stagger, and a surviving packet DOM+CSS Animation timeline over
a fresh ~1s SSE update (elapsed ≥900ms, timeline advance ≥850ms, never relaxed).
For packet observation only, it opens the existing session drawer on a one-packet,
one-busy-session edge and requires exactly one known inflight request entry.
That same keyed request entry/time must remain inflight together with the same
packet node and Animation object; fallback-only or ambiguous edges cannot pass.
It closes the drawer afterward. No Vue internals or production animation changes.
It tests six-character table/drawer IDs, cache TTL, filter
and edge tooltip, then waits up to 180s for the last old build cohort to leave.
Packets that naturally finish are not mistaken for reset animations: lack of a
surviving packet within 120s is a failure, not fabricated continuity evidence.

Next it captures numeric per-link/route/summary metrics from one rendered sequence.
Independently map that sequence to SSE and compute SUM(cached)/SUM(prompt) and
SUM(speed_output)/SUM(generation_ms)*1000; compare rounded UI within 1. The fake
out=60/generation≈3s and cold=0 contracts preserve ~20 tok/s; window cache is not
always 80%. The probe does not assert an unjustified constant window hit rate.

Packet observer starts with fixed `PacketObserverStarted`. On observer failure it
emits `PacketObserverFailed ok=false`, then the bounded numeric metrics below,
then the existing generic `Failed`. Capture these **before stop removes the run**:

- `PacketSeenRequests`: eligible known request observations (not all traffic).
- `PacketMaxLifetimeMs`: maximum observed candidate lifetime, not total Core duration.
- `PacketNodeDetached`: candidate packet removals, including natural completion.
- `PacketNodeDetachedInflight`: removal while the same known request entry is still
  connected/inflight; unlike natural completion, this indicates a node reset.
- `PacketNaturalCompletions`: the same request entry changed to completed/答完.
- `PacketRequestUnobserved`: request entry lost/replaced/otherwise no longer provable;
  do not classify this as natural completion or a product reset without SSE evidence.
- `PacketAnimationMissing`, `PacketAnimationIdentity`: missing/non-numeric timeline
  or changed Animation object while that same request is still inflight.
- `PacketFreshSeq`: observed increasing snapshot transitions; local timer/DOM changes
  and regressed sequences do not count. `PacketTimelineAdvanceMs`: maximum nonnegative
  same-object timeline advance, not an animation duration or native PASS.

High natural-completion counts with short lifetimes and no inflight detach/reset
support insufficient request lifetime/phase. An inflight detach, changed Animation,
or stalled timeline across fresh sequences supports a real continuity problem;
compare the same-sequence independent SSE projection to rule out request completion
or history truncation. Zero eligible requests can instead mean missing history or
no unambiguous candidate. Diagnostics are closed enum names/numbers only: never DOM
text, request/session IDs, headers, keys or exception strings. They do not establish
the exact sole cause of the removed first native run, which remains FAIL. The
fixture and observer were corrected before the subsequent native PASS recorded
below; that later result does not retroactively diagnose the first run. The
observer also rejects any same-Animation timeline regression between consecutive
samples, even if it later recovers beyond the initial baseline. Manual default/
release exclusion unchanged.

For TTL it edits **old fake-b** TTL=10 via the actual Provider form (password left
empty/keep), pauses the other owned cohorts at request boundaries, primes the
**existing** build/idle ID with valid tool history on B, switches build B→A via
Links, then sends only that ID's continuation after ≥15s idle. Other cohorts stay
paused so the real Latest Chinese `cache_expired` explanation cannot be overwritten
before the 1Hz snapshot. The probe checks the actual migration and resumes the
normal eight cohorts. These TEST-ONLY files inside the fresh guarded root are not
Core configuration or control API writes. No SIGSTOP or extra request ID is used;
TERM/stop remains interruptible while paused. On failure, use normal stop; do not
manually alter gate files or retry a failed probe in the same run.

The native window then uses only fixed 700x700 and 1100x800 sizes. Narrow checks
stacking, traffic labels and table without wires/packets/migrations. At
`C4 step=ReduceMotionNeed ok=true`, **tester alone** performs the separately
user-approved real system Reduce Motion CLI change. At `RestoreMotionNeed`, tester
restores normal motion temporarily if necessary. Actual `matchMedia` change
events, `.reduced`, no packets/migrations, CSS breathing=none, continuing snapshot
sequence and resumed packets are required; there is no debug emulation. Each
preference wait is bounded to 180s. Preserve original value/existence and restore
in finally, including on failure. If macOS denies access, stop and ask the user;
no bypass, `sudo`, service restart or preference-notification spoofing.
Start workflow with actual motion normal. If the original preference is already
reduced, tester must first record it and, with the same explicit approval, set
normal temporarily; the final restore must still put back that original value.

`ProbeComplete` leaves GUI/external Core alive for independent checks. **Do not
quit early:** normal GUI Quit (or the fixed safe probe Quit) triggers guardian
cleanup of Core, workload, fakes and the private evidence directory. Capture the
numeric evidence before normal `c4-trial stop`; require joined children, free
ports, removed owned run and repeat-safe stop. No forced quit is part of the probe.

Optional tester-only separate stress observation (no config/selection writes by
this read-only probe; not required for the user's normal trial):

```sh
<workspace>/router-lab/c4-trial start --test-acceptance=stress
```

At `StressReady`, tester has up to 600s to supply a **separate actual Core fixture**
with 100 rendered active sessions and 20 route pairs. For this separately authorized
performance fixture, preparation may use the owned Core's configuration API plus
independent synthetic traffic to the same owned Core/fake listeners.
The default eight-session fixture is deliberately NOT represented as that proof.
Add public model/route pairs on the fake provider with synthetic upstream mapping
and links as needed; the fake accepts synthetic model names. API-seeded preparation
is **not** permitted to advance real workflow steps 2–5 or replace their actual GUI
forms/confirmations, TTL, metrics and system-motion checks. Use at least 100 recent
sessions across the fixture routes (Core may truncate earlier default cohorts).
The read-only stress probe waits for the exact 100/20 rendered counts and fresh
sequence, then records two seconds of rAF frame count/max/mean gap, dot/packet/
route/table counts and sequence-mutation→next-frame latency. This last number is
**post-commit presentation latency**, not full Vue render duration, GPU time or a
performance PASS. The tester must judge actual native smoothness. No Vitest timing
is a native-performance assertion. Screenshot/global capture is not implemented.

## TEST ONLY: bounded C5 native validation (tester-owned launch)

```sh
<workspace>/router-lab/c4-trial start --test-acceptance=c5
```

This mode is explicit and closed. Only the GUI receives `GUI_C4_ACCEPTANCE=c5`;
the normal eight-session workload has no special test gate. Manual start and the
existing workflow/stress scenarios are unchanged. Keep the trial's main window
foreground/key and do not type or navigate while the probe runs. It never posts
global desktop input or changes Reduce Motion. No physical-human-keyboard proof
is claimed. Start a fresh run; do not replay a failed probe against its partial data.

The separate fixed C5 script uses actual GUI forms to create `c5-model`, custom
`c5-provider` at fake A, and `c5-link`. Six closed native-input enums insert only:
`c5-link`, `c5-model`, `c5-provider`, `http://127.0.0.1:18921/v1`, `c5-upstream`,
and `c5-ref`. The provider API key is the public synthetic fixture expression
`"C5_SYNTHETIC_NOT_A_SECRET_" + "c".repeat(48)`; no saved key is read or copied.
OpenCode-reference forms are typed and **cancelled**, never saved. Existing edit
IDs remain disabled; create/edit attributes and new dynamic upstream fields are
checked, while human-name attributes must remain absent/unchanged.

Native input uses in-process AppKit NSEvent keyDown/keyUp delivery targeted to this
main WKWebView's own key NSWindow, after DOM focus/select. The native responder
must be a descendant of that WKWebView and remain unchanged. Both pre-dispatch
guard checks retain the same private-root/settings checks. Success requires a trusted input
event, exact lowercase value, and unchanged technical attributes before focus,
after typing, and after blur/settling. DOM assignment alone is rejected. Both the
historical C5-only baseline and the latest C7 native run passed these predicates;
see the dated current summary and separate historical verification below.
`C5NativeDispatchFailed`,
`C5NativeUntrusted`, `C5NativeValueMismatch` or `C5NativeBlurMismatch` followed by
`C5NativeInputUnavailable ok=false` means no lowercase native proof was obtained.

The supported boundary is a **cooperative, quiescent, fake-only owned trial**.
Per-character trusted text-effect acknowledgements are not key-up/queue-drain
proof: an already-queued event cannot be absolutely confined across a new
document/global. On uncertain delivery the same-document guard remains installed;
failure latches, further input/continuation/PASS is rejected, and owned-WebView
teardown is requested. A teardown request is not proof of destruction: observe it
gone, then use normal stop/join. On any `Failed`, false native receipt, or a window
remaining after teardown, do not interact, save, continue or retry; stop the owned
trial and report failure. No physical-keyboard/all-layout/all-IME claim is made.

Next it verifies no credential badge/text/hover on observed fake A/B and the new
unobserved route. It temporarily removes fake-small from fake-a via the real
provider form (fake-b still covers it), requires the actual single
global Chinese result containing `build 的当前提供商已不在生效列表里，已切到 fake-b`, confirms
the current snapshot, and changes navigation to verify the notice disappears.
Implementer also legitimately aligns to B when A loses small; restoring A's
offering does not switch implementer back. Only build is explicitly restored to A.
It then restores fake-a's small offering via GUI (retains build's big/small and A/B choices),
confirms B→A once, checks result replacement, and watches its actual ~8000ms
expiry with continuing 1Hz snapshot-header updates. Native scheduling tolerance
is 7900–8500ms; exact 7999/8000 boundary and persistent error cases are unit-tested.
No unsafe unavailable-credential/409 fixture, live JSON edit, control-API shortcut,
clipboard operation, new dependency, or alternate connection controller is used.

Receipts in the private `logs/supervisor.log` are fixed `C4 step=C5… ok=… at_ms=…`
lines only. A complete run ends `C5Complete` then `ProbeComplete` and **does not
quit**: capture the UI/checkpoint summary before normal `c4-trial stop` removes
this new run. Any `Failed` or native-input-unavailable receipt invalidates a PASS.
Runtime C5 results are not claimed by instrumentation's offline test suite.

### C7 §6.3 fake-only extension — current native PASS with limits

**Latest required automated functional validation PASS; user manual pending.**
The dated current summary below distinguishes final-source native/browser results
from historical C5 and earlier C7 runs. The earlier
implementation was blocked: physical implementer had only A, so C5's removal of
small from A correctly failed business validation. The controller authorized the
fake fixture alone to offer implementer A/B, retaining small/current/default A
and initial shared A. Mounted tests now execute the physical fixture factory,
require the real provider-editor save, and check initial sharing and coverage.
There is no automatic startup switch, Core-API setup write or validation bypass.
The earlier 651-pass/12-fail GUI run remains failed history, not a native PASS.

The same physical command above now runs this block **after `C5AutoClear` and
before `C5Complete`/`ProbeComplete`**. No new mode, Rust permission, keyboard
enum, guard, receipt or request-making probe API is added. The 13 closed success
receipts (including native `NativeView`) and all six trusted C5 field predicates
are unchanged. Historical C5 results below do not constitute a C7 run.

Using existing rendered data attributes and actual user controls, the block:

1. Switches build model small/A → big/A → small/A, then target A → B → A.
2. Applies big/A, then changes **both** to small/B in one Apply, restores small/A.
   B never needs a new big offering; no paid preset is touched.
3. Selects B, clicks the overlay to stash, navigates Models → Routes, resumes,
   and stashes again. The closed row still shows live A until Apply. While the
   draft is stashed, the model editor changes fake-small context 50000 → 51000
   (output remains 2048), including its normal confirm-save stage. Resume/Apply
   must retain that newer model limit, checked in the title, route declaration
   (50K / 2K in the UI's binary-rounded notation), and reopened model form.
4. Restores A, sets fake-small **global high** through expand-model → thinking
   select → 全局 → close panel → Apply; all three route badges show global high.
   After eight seconds of the ongoing workload, sets build **local max** the same
   way with 本次; build shows local max and implementer/tester still global high.
   Another eight seconds allows actual fake requests; no probe request is made.
5. Deletes the already UI-created `c5-link` last via its route panel and inline
   confirmation; completion waits for normal save/newer-snapshot confirmation.
   Build remains small/A with big/small and A/B retained; the original three
   routes and eight workload sessions remain. The synthetic C5 model/provider
   stay saved but receive no workload traffic.

Only the fixed numeric context edit uses an **untrusted synthetic DOM input**;
thinking selects use ordinary synthetic change events. These are UI automation,
not native/hardware typing claims. C5's trusted native field checks are unchanged.
Mounted-App tests require the 19 normal config PUTs (six C5, thirteen C7), exact
combined selections/rebased revision/thinking payloads, zero shortcut selection
writes, no write on stash/resume or first delete click, and no completion on
missing model, lost rebase, missing local badge or missing inline delete control.

The fake **main entrypoint only** derives `logs/c7-thinking.jsonl` from its
existing clean HOME's owned trial root, validates the root marker/private
home/log directory, and exclusively creates a 0600 file (existing files/links
are refused). The ordinary `server(0)` unit factory never reads ambient HOME.
Manual fake trials also get this test-only diagnostic file; no CLI secret or
new environment variable is used. It contains only distinct fixed-key tuples:

- `port`: 18921 or 18922;
- `model`: `small` (fake-small), `big` (big-upstream), or `other`;
- `thinking`: `absent`, `enabled`, `disabled`, `other`;
- `effort`: `absent`, `low`, `medium`, `high`, `max`, `none`, `other`;
- `reasoning`: the effort enums plus `enabled`/`disabled` (or absent/other).

Unknown/malformed values become `other`, never their raw value. Extra nested
thinking/reasoning keys also become `other`. No headers, raw model, prompt/body,
keys, session identifiers, arbitrary values or raw errors are logged. A lock
deduplicates tuples, with a hard 2048-record ceiling; these are **observed tuple
presence, not request counts or chronology**. Capture I/O failure produces a
fixed closed failure and stops the fake main. Capture is not itself PASS proof.

Before normal stop removes the owned root, the independent tester must read the
new file and confirm at least these actual upstream tuples (all `model=small`,
`thinking=enabled`, `reasoning=absent`): port 18921 effort high (global), port
18922 effort high (global), port 18921 effort max (build-local). Check read-only
config/snapshot independently: global high, build-local max, no local override on
the other routes, 51000/2048 retained, c5-link absent. Missing tuples, any false
receipt or capture failure means NOT PASS even if UI completion was emitted.
Viewport/theme/motion and cleanup checks are separate evidence, summarized below.
No real provider, OpenCode or user-state migration is covered by this fake trial;
this documentation worker did not run a physical/native trial.

## Current C7 validation — 2026-10-21 (tester/controller supplied)

**Latest required automated functional validation: PASS with limits, not full
user acceptance or release qualification.** These are supplied tester/controller
facts, not this docs worker's rerun. Current GUI **680** tests/reviews PASS; the
final native run used the same **421-file fingerprint `9e511…`** as the failed
final attempt (reported digest prefix).

- Fresh owned run **`0391f7090c3640228eb7f4b0d1a3323e`**: **13/13 closed success
  receipts through C5Complete/ProbeComplete**, no false receipt/teardown, including
  all six trusted native field predicates and the gated C7 block: model-only,
  target-only, combined Apply; stash/navigation/resume; model-context
  **50000 → 51000 / output 2048** rebase; **global high / build-local max**;
  inline deletion of UI-created `c5-link`. Original three routes/eight sessions
  remain; current providers build/implementer/tester = A/B/B is legitimate.
- Independently captured actual fake tuples: **A/high, B/high, A/max**, all
  `model=small`, `thinking=enabled`, `reasoning=absent`. Capture contains only
  deduplicated closed tuples: **presence, not counts, chronology or endpoint tags**.
  Separate config/snapshot checks establish global high/build max and no other
  route-local override; tuples alone do not attribute a request to a route.
- Independent final snapshot sequence **74**, **75 requests / 71 complete /
  0 contract violations**; checked secret matches **0**. Start, normal stop and
  repeat stop exited **0**; all **10** owned processes/groups gone, root/active
  manifest removed and fixed ports free. Final trial is stopped.
- Failed final run **`0f98613394964eb4aa87fd92d41ced53`** remains **FAIL**:
  **2/13** success receipts, then `C5NativeDispatchFailed`,
  `C5NativeInputUnavailable`, `Failed` (three false receipts) and teardown before
  C7. **ROOT CAUSE UNKNOWN.** One controlled unchanged-source reproduction passed;
  this does not establish an environment fix or retroactively pass the failed run.
  Earlier initial C7 **`2bac729be6e54aa2a3cf5fb7dc5fb59e` 13/13 PASS** preceded the
  final geometry/focus fixes and remains separate history, not final-source proof.
- Actual-Vue synthetic browser final: **375×480 / 375×812**, light/dark, no
  horizontal overflow, **40px** capsules, panels/lists **≥12px** viewport inset;
  real browser wheel and PageDown scrolled pinned info **0 → 75px** and exposed
  the complete final thinking section. Browser-emulated reduced motion PASS.
  **Not native 375px, OS/System Settings preference validation or actual Core
  persistence evidence**; browser/preview were closed.
- Earlier separate browser MRU persistence/stash pruning/no-auth-metadata checks
  PASS; not freshly repeated by the final geometry gate. **Native MRU disk flush
  remains unverified**; no global WebKit storage search was made or is authorized.
  **User manual §6.3.3 pending.** No all-IME/physical-human-keyboard, absolute
  queued-event confinement, live-provider, OpenCode or real-state acceptance claim.

This follow-up edits guidance only: no Rust/source/test change, runtime launch,
installation/service, OS preference, paid/provider request, OpenCode execution of
any kind, or user config/auth/Core DB/state access. Frozen install/provenance
workflows remain unchanged and were not run.

## Prior C5-only native verification — 2026-10-21 (tester supplied)

The final fresh **physical c4-trial launcher** at that time rebuilt Core/debug GUI
offline and passed **13/13 success receipts, NativeView → … → ProbeComplete**,
with no false receipt or teardown. This docs worker did not rerun it.

- All six trusted technical input/value/attribute/post-blur predicates passed;
  `c5-link` was created through the UI. OpenCode references were cancelled, not saved.
- Actual Chinese build→fake-b warning matched config/snapshot at sequence **19**;
  navigation cleared it, B→A replaced the result, and expiry receipt interval was
  **7998ms** with **8** independently observed fresh snapshot transitions. This is
  receipt timing, not an exact DOM timer measurement. Final sequence **31** matched
  build=fake-small/fake-a and c5-link=c5-model/c5-provider.
- Independent read-only trial SQL: **36 requests / 33 complete / 0 contract
  violations**, no c5-link traffic; known synthetic-key/control-token matches **0**.
- Start, stop and repeat-stop all exited **0**; all **10** owned children/groups
  were gone, ports free and owned root removed. Original **8 roots / 1552 entries**
  were unchanged within the stated comparison: HMAC files metadata-only, **no HMAC
  content reads**. Final private helper **12 offline checks** and SQL statements
  were validated before launch.

This is actual bounded owned-WK evidence, not physical-human typing, all IMEs,
new-document queued-event confinement, a release or real-provider validation.
The historical startup **FAIL** and two helper **INCOMPLETE** attempts remain
unchanged, not retroactive PASS; that fresh run supplies only the historical C5
baseline. Current C7 acceptance is established separately in the dated summary,
not by relabeling this earlier run or its fixture.
Actual real-user configuration migration was **not performed**. No C5 OS
preference change was made; normal start remains manual, with this flag for
agent/tester validation only.

## Historical C4 agent validation — 2026-10-20 (tester/controller supplied)

These final native facts were supplied by the tester through the controller; the
standalone report artifact has not yet been saved. This documentation worker did
not rerun the GUI, trial, Core or OS preference changes. They qualify the bounded
local debug/fake fixture, not a release, live provider or personal acceptance.

| Executed check | Final tester result |
| --- | --- |
| Real workflow UI | **21/21 checkpoints through ProbeComplete PASS**; not replaced by API-seeded stress data |
| Packet continuity | Same known inflight request, packet node and Animation across two fresh snapshot endpoints: elapsed **998ms**, timeline advance **984ms**, sequence **14** |
| Old build edge | Disappeared after **86.415s**, consistent with the approximately 90s continual-turn fixture |
| Independent metrics | At the same sequence **93**, all **14 UI values** exactly matched independent SUM calculations; overall hit **70%**, speed **20 tok/s**. Cache varies with window/cold requests; **never assert fixed overall 80%** |
| Workflow population and TTL | Actual **8 sessions / 7 inflight**; TTL used the **same existing idle session's continuation** after a **15004ms** idle gap |
| Workflow fake contract | **132 completed**, **22 cold / 110 warm**, output **60**, generation **3000–3011ms**, **0 usage violations** |
| Real OS Reduce Motion | Actual media change events in both directions; original preference existed as **Boolean 0** and was restored exactly |
| Separate artificial stress fixture | API-seeded **100 sessions / 20 routes**; **121 frames / 2s**, mean gap **16.562ms**, max **19ms**, post-commit latency **7ms**; **179 completed**, outputs **60**, **0 contract violations** |
| New manual 3s-fixture lifecycle | Foreground start, duplicate-start refusal, SIGINT, stop and repeat-stop **PASS**; all trial runs removed, ports free, no active trial GUI/Core |

The stress numbers are rAF/presentation observations, **not full Vue render time,
GPU time or proof of human-perceived smoothness**. The stress fixture does not
replace any real workflow UI requirement. Original lab/core, `c2-core-backup.hl5az4g6`
and all C3 artifacts were reported unchanged. The historical first native packet
run remains **FAIL, exact sole cause unknown**; the fixture/observer corrections
preceded the later PASS, not a retrospective proof of cause.

At that report's time, combined C3+C4 step 6 was merged/pending. The user's later
confirmed computer-use functional trial **ALL PASS**, with screenshots, supersedes
that pending status; it is separate from these historical agent runtime results.

## Failure evidence and cleanup

The foreground launcher holds a pipe to an independently signal-handled guardian;
the guardian owns all Popen handles/process groups (no daemon). Parent pipe EOF,
signals, GUI Quit, or runtime child failure triggers TERM and bounded joins. No
global process discovery/port kills; PID start/uid/exe/argv identity must still
match before TERM. There is no automatic SIGKILL. Unknown listeners, symlink,
owner/nonce/inode/manifest substitution, stale PID or failed joins fail closed.
Cleanup retains the checked run directory and every validated descendant handle
through FD-relative recursive deletion; a substituted pathname is never reopened
as a recursive target. Substitution aborts rather than cleaning the replacement.
The final inode-checked unlink/rmdir operations still use directory-entry names
(POSIX has no atomic unlink-by-inode); a last-instruction concurrent rename is
not a supported hostile-writer boundary. An empty rmdir cannot recurse elsewhere.

On startup/runtime failure, successfully stopped children leave the fresh private
run and logs for inspection. `stop` explicitly removes that **owned failed run**
after validation. A stale/dead guardian or identity/cleanup failure preserves
evidence and reports nonzero, never pretends cleanup succeeded. Do not manually
edit manifests to force deletion. Original lab/core, `c2-core-backup.hl5az4g6`, and
all C3 directories remain untouched. `.c4-trial.lock` is a private tooling lock;
the active manifest exists only until successful stop. Tool copies remain for
the next run. Current copies are present; the following is only a maintainer
redeployment reference, **not an additional user startup step**. With no active
manifest or trial root, run the canonical
`<workspace>/sluice-gui/apps/gui/scripts/c4_trial/deploy.py`.
`deploy.deploy()` now acquires the existing exclusive trial lock itself and
rechecks absence of both manifest and trial roots under that lock. Do not acquire
a second outer lock or bypass its marker/unknown-file preflight.

Deployment refuses unknown files; it never overwrites a destination without its
autogenerated marker. Canonical tests (offline, owned local fakes/children only):

```sh
python3 -B -m unittest discover -s <workspace>/sluice-gui/apps/gui/scripts/c4_trial -p 'test_*.py' -v
```
# C8 review-fix — HISTORICAL preparation record (not current status)

**HISTORICAL：以下待验清单和命令保留当时状态，不是当前 C8 测试入口；当前入口、最终 PASS 与边界见文末。**

本次只运行离线单元测试、类型检查和构建，**没有运行 `start`、GUI 或 Core**。以下仅供 controller 在另行授权原生验收后使用；不要执行历史部署副本来验收当前源码。

- `trial.py` ready 之后允许外部 Core 正常退出，GUI/假上游/workload 留存供停止→启动→重启验收；启动 readiness 期间的 Core 退出仍失败关闭。fakes/workload 异常退出仍触发已知 child 清理。真正 supervisor/前台控制通道退出依旧清理它拥有的进程，不能把它当作长期生产服务。
- `ports_free` 只用 bind/listen 判断占用，拒绝未知监听而不先连接它、不杀它。Core wrapper 允许严格私有的 `state/logs/core.log[.1–.3]`，其他目录/链接/权限检查不放宽。
- wrapper 提供的显式私有 Cargo/Go/Bun 缓存路径通过白名单传给离线构建，不透传 provider/auth/proxy 环境。`CARGO_TARGET_DIR` 生效后，从该目录的 `debug/sluice-gui` 复制本轮 GUI。runtime HOME/XDG/TMP 仍由每轮 guard 限定，autostart 仅用 fake。

经授权运行前，先准备一个当前用户独占的 `0700` lab 目录。建议用新建的目录，且 `start` 和 `stop` 使用同一个路径：

```sh
lab_dir=$(mktemp -d) || exit 1
SLUICE_GUI_TRIAL_LAB=$(cd "$lab_dir" && pwd -P) || exit 1
export SLUICE_GUI_TRIAL_LAB
```

覆盖值必须是绝对路径，目录及其祖先不能是符号链接。未设置覆盖值时，预先准备 canonical 系统临时目录下的 `sluice-gui-trial-lab`（同样必须是自有私有目录）。工具不会创建 lab 目录；目录不存在时会在打开锁之前拒绝运行。

当前环境的**未来**源码入口（工作目录为 sluice-gui 仓库根；未在本次执行）：

```sh
# 仅 controller 明确授权之后；先检查本文件与 trial.py 的 LAB/SOURCE 常量和输出根。
/bin/sh /var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/router-lab/c8/run python3 -B apps/gui/scripts/c4_trial/trial.py start
# 用同一源码、同一包装器发出已知 run 的清理请求；不按端口/PID 杀未知进程。
/bin/sh /var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/router-lab/c8/run python3 -B apps/gui/scripts/c4_trial/trial.py stop
```

注意：native guard 的 `LAB` 默认取系统临时目录的 canonical 路径（macOS 下形如 `/private/var/folders/.../T/sluice-gui-trial-lab`，非符号链接 `/tmp`），也可由 `SLUICE_GUI_TRIAL_LAB` 覆盖。`start` 把校验过的所选根转发给 guardian、GUI、原生预检和需要校验该根的运行子进程；路径本身仍由 native guard 复核，不放宽边界。它会在该处创建独占 nonce run。若本轮授权只允许临时根，先由 controller 明确该根的受控准备/guard 适配；不要临时绕过 native 路径检查。当前源码离线验证不需要任何 start/部署/注册步骤。

原生待验：外部停止后 GUI 保留；GUI 启动/重启后 PID 与 owned 来源变化；原生 640×600 窄/短窗的三圆点与贴底入口；菜单栏/窗口的非零新在途确认；OpenCode 私有目录逐字节备份/唯一块改动；quit 时取消/迟到 preview 不复活；fake autostart 失败及不同读回值的实际 checkbox；WK 焦点/Tab/Shift-Tab/Escape；不触碰真实 OpenCode/auth/用户 Core。下文旧版本 PASS 不证明这些 C8 项目。

## HISTORICAL C8 controlled native attempt — 2026-10-22: BLOCKED, not acceptance PASS

**HISTORICAL：本节含“Do not rerun”、三次 FAIL 和“No fourth GUI run”的文字均为当时记录，不是当前阻塞结论；后续失败仍保留，独立最终复验见下节。**

The current source now accepts the **closed** `--test-acceptance=c8` mode. It
retains the full native C4 path/settings/token guard, C3-runtime identifier,
fake-only Seatbelt restriction, `MODELROUTER_AUTOSTART_TEST=1`, and the exact
per-run `MODELROUTER_OPENCODE_CONFIG_DIR`. C8 has no arbitrary eval/path/URL/text
command. Its fixed script drives real rendered App buttons; DOM clicks and
synthetic dialog Tab/Shift-Tab are **programmatic WK tests, not manual input**.
Screenshots use only this guarded main NSWindow's number, never the desktop or
another app. Closed capture names are reserved as private leaves in owned logs.
Release exclusion and normal manual/C5 behavior are unchanged.

**Do not rerun C8 pending controller review of the stalled native-menu helper.**
Three attempts remain FAIL: independent `ps` executable-column truncation (fixed
with regression); confirmation's pre-Vue-patch disabled-state race (fixed with
mounted-App regression); then a deadline after `C8Started`, before tray-stop
acknowledgment. The latter sole cause is unresolved; no product fix or guard
bypass was made. It does not prove a production tray bug. No fourth GUI run.

The third attempt actually rendered the external test Core, positive-inflight
stop confirmation, retained GUI after stop, and GUI-started replacement Core
(independent PID/PPID evidence plus four target-window PNGs). It did **not**
complete restart, tray confirmation, OpenCode write, fake autostart, narrow layout
or log/health screenshots. The native run cannot pass. An independent new owned
headless nonce proved the normal-user fixed lock refuses a second Core with
different paths/ports and permits a marked test Core alongside it, all under a
replaced private HOME. All managed stops and repeat stops returned 0; roots and
active manifests were removed and known ports/groups released.

Evidence, exact commands and limitations are in the private approved temporary
`c8-native-acceptance-report.md` (not deployed tooling). `c8_acceptance.py` is the
current-source foreground supervisor/evidence collector; it drains only an
independently verified current owned Core for cleanup, then uses normal managed
stop twice. Cleanup requests are **not** UI acceptance actions. Failure records
and screenshots survive outside the nonce. Historical `router-lab/c4-trial-tools`
was not overwritten/deployed. No user app, real Core, protected real settings or
OpenCode/auth files, OS login registration, OpenCode process or real provider was
accessed; charges are zero. C8 full acceptance remains controller-owned.

## C8 final current validation — 2026-10-22: PASS with explicit limits

权威记录为私有临时目录 `/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/c8-final-revalidation-report.md`；这是既有复验结果的文档同步，不是本次重跑。
- 全部所需 gate PASS：GUI **762/33 文件**、Rust **116**、Python **57**；完整 Go fast、race（**600.145s**，internal + integration）、integration、根 tsc、GUI check/build、clippy/fmt。21 个具名 Go C8 用例由完整 internal 覆盖；不声称额外 focused C8 run 或 Go 总数。
- 恰好一次 fresh strict-probe native **PASS_WITH_UNVERIFIED_HIDDEN_START**：证据 `native-4387da05715141a1addddf0c3fde5839`，owned root `c3-runtime.c4_trial_d4f4e862b8aa4b99a8a34645a97e3a3b`（已删除）。
- 外部 PID **59351** 在 Start 前独立确认死亡并留 journal；GUI 启动 **59549** → 重启 **59703**，后两者 PPID **59410**。实际菜单 target/action 与普通 Vue 确认流程通过；不是直接 lifecycle IPC 替代菜单。
- 写入时即独立保留私有 OpenCode 字节：**273 bytes** 备份与原文完全相同、**0600**；只改 `local-router`，agent/JSONC/其余字节不变。fake autostart **off→on→off**，未注册用户系统登录项。
- 实际 native/WK **640×600**、safe client **640×568**；五项布局/标签/颜色/贴底/焦点谓词全通过，选中唯一底部服务入口、三圆点。健康 UI 及日志通过；native Logs 计数 **0→1→1**，空闲 **31006ms**、日志文本不变。
- **12 张**目标窗口 PNG（无 Failed 第十三张）；managed stop / repeat stop / foreground launcher 均 **0**。独立 postcheck 确认已知 PID/进程组、四端口和 owned root 清理完成。
- 正常用户锁沿用先前独立 private-HOME CLI `lock-0f4dad3adfba4b10a0d549d4664cea3a` 证明，未再起额外 fresh CLI/native。六次旧 native **FAIL** 不改写；最新独立 PASS 不证明所有历史问题都是环境原因或已全部修好。
- 历史 500ms capacity deadline 间歇失败**未修复**，最近两次 gate 未复现；SQLite canonical-path fixture 兼容修复未削弱物理 SQLITE_FULL/HTTP503、zero-attempt 或容量断言。
- 边界：程序化 WK/合成按键/原生菜单不是人工物理输入；可选隐藏启动 **UNVERIFIED**，实际 OS 登录/注册、human manual、live providers、release packaging 未运行。已有文件外部编辑 check→rename 竞态仍在，不是绝对 CAS。真实 Core、受保护用户状态/GUI 设置、真实 OpenCode/auth 未触碰，费用 **0**。

**当前源码测试入口仅供 controller 明确 opt-in**；最终复验已结束，不要求再跑。工作目录为 `trial.SOURCE`（本仓库根），先复核 `LAB`/guard、私有 HOME/缓存和 owned nonce 授权；这是会启动隔离 GUI/Core 的安全受控测试，不是生产启动命令或旧部署副本。以下 env-i 包装器是当前机器的临时私有路径，**不可当成可移植生产入口**：

```sh
/usr/bin/env -i /bin/sh /var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode/router-lab/c8/run python3 -B apps/gui/scripts/c4_trial/c8_acceptance.py
```

## GUI 经真实 manager 启停 — 2026-10-31：PASS，调试 fixture

本目录的试验工具不走真实 manager。真实 manager 下的停止、启动、重启由
`scripts/release/live_core_upgrade.py` 的 `core_controls` 模式验收，入口和构建方法见
[NATIVE_UPGRADE.md](../../../../scripts/release/NATIVE_UPGRADE.md)。

- 覆盖：卡片和菜单栏的停止、启动、重启，确认框按下确认后的结果。
- NOT_RUN：物理键鼠、确认框按下取消、正式签名 App。
