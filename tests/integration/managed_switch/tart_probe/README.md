# Tart managed-switch acceptance — task 2

This directory contains the disposable-Tart acceptance for the managed OpenCode
switch against the official OpenCode 2.4.2 release.

- `build_stage.py` runs on the host, builds the unsigned arm64
  `ModelRouter.app`, stages the resource directory copied out of that `.app`,
  the release Native/Core binaries and the verified
  `opencode-darwin-arm64.zip` under `.build/`, and rechecks the actual source
  digest, app-resource bytes, archive and binary pins before publishing the
  manifest.
- `accept.py` runs inside the guest. It provisions a private root, the
  `synthetic` CA and fake Responses upstreams, imports one `chatgpt-browser` and
  one `chatgpt-token-sharing` OAuth credential through OpenCode's own
  `auth import`, starts Core and the official OpenCode server, and drives
  A -> B -> API -> A through one session.
- `upstream.py` is the guest-local fake subscription (TLS 443) and Core API
  provider (loopback HTTP) upstream. It records only request metadata and
  exact-history/digest summaries; it never stores raw prompts or bodies.
- The earlier HTTPS-only feasibility probe and its `tls_upstream.py` helper run
  unguarded host/trust mutations, so they are deliberately not part of this
  checkout or the acceptance.

## Test-only Native entry

`apps/gui/src-tauri/src/opencode/managed/managed_probe.rs` is compiled only in
debug builds and runs before Tauri creates any AppKit/WebView state when
`GUI_MANAGED_PROBE=tart` is set. It refuses to run unless `HOME`, the app config
dir, `MODELROUTER_OPENCODE_CONFIG_DIR`, `TMPDIR`, the output file and target
file all live under a private 0700 root carrying the harness nonce, and
`ROUTER_TEST_INSTANCE=1`; any other probe environment refuses it.

Actions are the fixed strings `prepare`, `accounts`, `select` and `status`.
They call the same internal functions as the GUI commands (`pair_at`,
`preview_at`, `write_prepared`, `list_accounts_at`, `identify_accounts_at`,
`select_scope_at`, `get_scope_at`, `status_at`) without changing the config
patch logic. The debug-only task-scoped transport pins the private fixture
paths, the Core-written test receipt, exact executable and process start, both
loopback listeners, and the synthetic control-token snapshot. Before sending
credentials it verifies that the same process owns the accepted end of that
connection. It never re-resolves Core settings/token through the GUI transport.
Account RPCs require a rendezvous belonging to the launched fixture OpenCode.
Results contain only safe
projections: scope ids, revisions, opaque refs, labels/methods/statuses and
SHA-256 digests. Capability files, control/data tokens, OAuth tokens, raw
bodies and live user state are never read into a result.

## Isolated guest rules

- The entry first requires the actual Tart guest runner, its VirtioFS share
  (macOS reports the type as `AppleVirtIOFS`) and virtualized Darwin kernel;
  ARM64 on its own is insufficient. All guest traffic runs under a fail-closed
  pf main ruleset that drops all outbound traffic except loopback (both IPv4
  and IPv6). The preflight checks `pfctl` status/rules and proves external
  IPv4/IPv6 connections fail, loopback IPv4/IPv6 succeeds and the mapped OpenAI
  names resolve to `127.0.0.1` before any test binary (including
  `opencode --version`) starts.
- `serve` and session creation do not boot a Location's plugins; the first
  prompt does. The harness sends one prompt for an unknown model to activate
  the configured plugin, then fails before any provider request or network
  send. The acceptance session itself is created later.
- The guest only maps `chatgpt.com`, `api.openai.com` and `auth.openai.com` to
  loopback. PF is left blocked and the mapping remains in place until the
  Tart worker tears down the VM, including on unproved process shutdown.
  The synthetic CA is supplied through `NODE_EXTRA_CA_CERTS`/`SSL_CERT_FILE`;
  no system keychain is changed.
- No user HOME, OpenCode auth/db, Router config/state or production Core is
  used. The OpenCode credentials and all state live under the disposable guest
  root. That root is one uniquely named 0700 leaf below the disposable
  account's real OS container, `Library/Application Support/ModelRouter`; Core
  resolves its privacy container from the account database rather than a
  child's HOME, so a TMPDIR root is not authorized and is refused before any
  turn. A preexisting container is never read, opened, chmodded or removed; a
  run that created the container removes it only when it is still empty.
  Artifacts contain only allowlisted status and SHA-256 evidence; raw argv,
  prompts, logs, auth/session secrets and request dumps are never exported.
  For the API turn, a loopback-only filter reports packet timestamps for the
  exact Core destination and request-line prefix (no headers or payloads).
  The summary joins that ingress witness to the fresh durable request using
  the fixture session HMAC and timestamps, separately from upstream evidence.
  Core renders `finished_at` (and `dispatch_at`/`first_byte_at`) as whole-second
  RFC3339 while `started_at` keeps millisecond precision, so the recorded
  finish is the floor of the real completion: the upstream witness must fall in
  `[started_at, finished_at + 1s)`, never in a later second.
- The fixture refuses an overlong derived manager socket path before starting
  the Core: Darwin's `sockaddr_un.sun_path` is 104 bytes including the
  terminator. After Core startup and before the first turn it reads the
  existing safe `GET /api/v3/privacy` control document and requires
  `available: true` with no error code. The document's settings words/rules are
  never copied into the summary.

## Run

Offline fixture check (Python 3 and Go, no VM or ports):

```sh
GOPROXY=off go test -tags tartprobe ./tests/integration/managed_switch/tart_probe -count=1
```

This passes the fake API's actual HTTP response through Core's Responses relay
and checks the decoded round-three answer and terminal.

Run from the caller's Git worktree root; the stager installs the frozen GUI
dependencies and performs the unsigned Tauri build itself under the sanitized
environment, so invoke it once:

```sh
cd "$(git rev-parse --show-toplevel)"
python3 tests/integration/managed_switch/tart_probe/build_stage.py
python3 ~/.agents/skills/tart-macos-ci/scripts/tart_ci.py run \
  --source "$PWD" --timeout 2700 \
  --include tests/integration/managed_switch/tart_probe/.build \
  -- /usr/bin/python3 tests/integration/managed_switch/tart_probe/accept.py
```

`build_stage.py` builds the unsigned arm64 `ModelRouter.app` on the host, then
stages the resource directory copied out of that `.app` (not a source-tree
copy). It digests the source resource and the app resource, requires them equal,
and records the digest and file count in `.build/manifest.json`. The guest
re-digests the staged tree, the private copy, the actual transferred source
tree, the binaries and the official archive before running anything; there is
no guest download. The host and guest refuse `NODE_PATH`/`NODE_OPTIONS` and
caller OpenCode config overlays; the host build resolves its `TMPDIR` to a
validated physical directory.

Evidence is `$TART_CI_ARTIFACTS_DIR/managed-switch-242/summary.json`; only the
redacted summary and command digests are written. The guest exit code is 0 only
for a complete A -> B -> API -> A PASS.
