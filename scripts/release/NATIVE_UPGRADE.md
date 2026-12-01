# Private native upgrade entry

`smoke_live_core_upgrade(old_app, candidate_app, work)` dispatches to the canonical
owner in `live_core_upgrade.py`. This is a **debug/tag fixture** acceptance entry,
not a production signed-App installation or a formal compatibility attestation.
The legacy `smoke_upgrade` first-migration normal-stop gate remains separate.

## Inputs

Use absolute canonical paths without symlink components. `work` must not exist;
its parent must already be a private accessible directory. Both App inputs must
contain actual Darwin arm64 compiler outputs:

- `Contents/MacOS/sluice-gui`: debug native GUI with its compiled fixture stamp.
- `Contents/MacOS/sluice`: actual `lifecyclefixture`, CGO-enabled Core.
- `Contents/Resources/native-upgrade-source.json`: the exact source-manifest bytes
  whose SHA256 was compiled into both executables.
- `Contents/Resources/native-upgrade-input.json`: the closed object below.

A/B must use the same real commit and dirty source-manifest digest, with genuinely
different compiled versions and Core bytes. Ordinary signed Apps do not qualify.
No build, signing, downloading, credentials lookup or artifact rewriting is done
by input admission.

```json
{
  "schema_version": 1,
  "kind": "native_upgrade_fixture_input",
  "test": true,
  "source_sha256": "<exact source-manifest SHA256>",
  "seed_sha256": "<closed synthetic seed inventory SHA256>"
}
```

A supplies `Contents/Resources/native-upgrade-seed/`, containing only the input
file inventory consumed by this recipe:

- `config.toml`, with one `@DATA_ENDPOINT@` and one `@CONTROL_ENDPOINT@` placeholder.
- `state/router.json`, containing only explicit synthetic routing/credentials in
  the protected spelling (`key_protection` plus `auth.key_enc`, no plaintext
  `auth.key`). A plaintext seed is refused at admission: the current Core would
  convert it during the first run, so it could not remain the exact measured input.
- `state/data-token` and `state/control-token`, each a synthetic 43-byte base64url token.
- `state/session-hmac-key`, a synthetic 32-byte raw key.
- `state/credential-key`, the synthetic 32-byte master key that protects
  `state/router.json`. It is always required, copied on every run, and its exact
  bytes are compared privately; only its presence is published.
- `state/router.db`, a closed synthetic database, at most 32 MiB, with 1–64 request
  records and 1–64 session bindings. Its sessions and recent requests must remain
  observable by the actual current Core snapshot during this run. No live WAL,
  external file, real user database or previous acceptance receipt is an input.

`seed_sha256` is SHA256 of canonical JSON plus newline: each relative file name
above maps to SHA256 of its exact input bytes. `state/credential-key` participates
in that aggregate; its individual digest is never written to a receipt, so the
aggregate seed digest is the only seed metadata published. Canonical JSON means
UTF-8, lexically sorted keys, no insignificant spaces and unescaped Unicode, as
produced by the existing `encoded` function. Both App input markers must name this
digest.
The config endpoint substitutions are explicit relocation, not byte-identical
configuration across the two runtime roots; both resulting config hashes and
endpoint sets are recorded.

## What the callable path does

The first owned root stages the actual A and B through the existing Go bootstrap
with **empty pairing**. The retained direct Core children then execute A→B→A
from those immutable staged versions. Every run must ACK its real creator edge,
answer authenticated snapshot requests with its actual PID/version/commit,
project nonempty sessions/history, exit normally through the retained handle,
and preserve the seeded request/session rows and credential bytes. The required
`state/credential-key` is compared by exact bytes on every run; neither its bytes
nor an individual digest is published. Only after
all original joins and successful cleanup is its private receipt accepted.

A fresh nested native root receives the same source, exact A/B binaries and seed.
Its private pair links the measured data root/binding/receipt hash to this new
use binding. Native B is staged once with that pair; no published version
manifest is overwritten. The production packaging writer remains unchanged and
still emits no fabricated formal pairing.

The Guardian starts the real manager as its own direct child. GUI A connects to
Core A and exits through its existing UI control. After the original GUI wait,
the runner renames only its private App copies, launches GUI B, verifies that B
first observes A, and uses the compiled UI to prepare/schedule the real manager
update. It waits for the actual completed job and native Core B observation,
then ordinary GUI quit, the existing typed Core stop, the actual Core creator's
wait report, and normal direct-manager SIGTERM/context shutdown and original wait.
The actor graph is sealed before final teardown; no new launch is admitted.

A third fresh root accepts the GUI's Core controls against a Guardian-owned real
manager, using only App A. In `core_controls` mode the compiled page presses the
service card's stop, start and restart, then the menu bar's restart, stop and start
through the actual `NSMenuItem`, confirming each dialog. Every step needs a native
receipt: stop proves no Core is running, start and restart prove a new PID and
start time. `result['core_controls']['steps']` reports them in order, with
`menu_clicks` when the page closed a dialog before confirmation and it was reopened.

This scope covers GUI quit/replacement/reconnection and Core stop/start/restart
with an already running **Guardian-owned manager**. It does not cover GUI-origin manager parent loss,
crash/fault cases, real provider traffic, physical keyboard/mouse acceptance,
formal signing/notarization, or production signed A/B pairing.

## Results and retained evidence

Missing/wrong inputs return specific `NOT_RUN` preflight results before creating
a work root or actor. Any failure after execution begins is `FAILED`. A private
native PASS requires real native store/renderer receipts, authenticated product
observations, exact waits and successful independent cleanup; process launch
alone cannot pass. Both roots and their evidence are preserved. Failed cleanup
retains the actual owner objects and refuses another native invocation; no PID
report is converted into signal/wait authority.

No native execution is implied by the existence of this source. Fresh artifacts
must be rebuilt from the source digest containing the workflow and reviewed
before an actual run:

```sh
python3 -m scripts.release.build_lifecycle_fixture /absolute/private-parent/new-fixtures \
  --target-dir /absolute/private-parent/target
```

This writes `Fixture A.app` and `Fixture B.app` with a closed synthetic seed. Their
GUI uses `opt-level=2` with debug assertions on: unoptimized, its own SHA-256 of the
Core cannot fit the product's 3 s proof deadline.

Containment requires each bootstrap service the parent can reach to be denied to
the child. macOS 26.7.1 registers no `com.apple.cfprefsd.daemon.system`, so that one
parent control may report 1102 (unknown) and the child must then report 1100 or
1102; the other two controls must still be reachable and denied.

From the selected checkout, invoke the public entry in a retained Python caller:

```sh
python3 -i -c 'import sys; from pathlib import Path; from scripts.release.smoke import smoke_live_core_upgrade; report = smoke_live_core_upgrade(*(Path(p) for p in sys.argv[1:])); print(report)' \
  '/absolute/Fixture A.app' '/absolute/Fixture B.app' \
  '/absolute/private-parent/new-native-run'
```

The `-i` keeps the calling interpreter alive after the report. If cleanup is
unresolved, keep that caller alive: the retained Python objects hold original
process authority, which a filesystem report cannot replace. A successful report
with successful cleanup permits exiting the caller. There is deliberately no
auto-exiting CLI or keeper/IPC service. An embedding caller has the same lifetime
obligation. This command is documentation, not a native execution record.
