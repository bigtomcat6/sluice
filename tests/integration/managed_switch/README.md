# Managed OpenCode switch — product integration acceptance (E2)

> **Current product acceptance entry:** this directory.
> `tests/integration/nonfork_bridge` is a historical narrow public-context
> prototype and is **not** product acceptance.

This directory is the E2-owner acceptance harness for the **current product
implementation** on `feat/opencode-managed-switch`. It imports the shipped
resource from `apps/gui/src-tauri/resources/opencode-managed-switch` (copied
byte-for-byte into a private run root), boots the OpenCode 2.4.2 SDK host
(`OpenCode.create` -> `EmbeddedHost` -> `createEmbeddedRoutes` /
`applicationServices` -> `PluginHost.make`), and starts the real Go Core from
this checkout with a private SQLite store and loopback synthetic upstreams.

The runner is **fail-closed**. `summary.json` has `accepted:false` and the
runner exits non-zero when any required positive target is missing, BLOCKED or
NOTPROVEN. A negative regression is evidence, not acceptance. It is not enough
for an assertion to say "BLOCKED"; the positive target must actually be
observed.

## Run

```sh
sh tests/integration/managed_switch/run.sh
```

The default run root is a new `managed-switch-e2-XXXXXXXX` directory under the
approved `/private/var/folders/.../T/opencode` parent. `MR_MANAGED_TMP` can
override the parent. The runner uses `env -i`, a 0700 private root, private
`HOME`/`XDG`/`TMP`/SQLite/config paths, synthetic credentials only, and
loopback-only network. The whole run is normally ~15–40 s.
The OpenCode source defaults to the stable read-only checkout under
`${XDG_CACHE_HOME:-$HOME/.cache}/sluice/opencode-sources/opencode-v2.4.2`; the runner verifies
the repository is at official tag `v2.4.2` (commit
`fc31a485317970bcf6be7b431a9830aaef875731`). The dependency probe root defaults
to the matching `${XDG_CACHE_HOME:-$HOME/.cache}/sluice/opencode-sources/opencode-probe-v2.4.2`.

Optional inputs:
- `OPENCODE_FIXED_SOURCE`: OpenCode 2.4.2 source root (read-only).
- `OPENCODE_PROBE_ROOT`: dependency root containing `node_modules` and the
  pinned `@silvia-odwyer/photon-node` package.
- `MR_MANAGED_ROUTER_BIN`: prebuilt `tests/integration/strict_loop/routerwrapper`
  binary (Core + offline privacy container).
- `MR_MANAGED_TMP`: parent for the private run root.

### Clean-machine source and dependency preparation

The source is a read-only checkout of official tag `v2.4.2`; the probe root is
a separate dependency tree. This one helper copies the pinned tag, installs its
frozen lockfile without lifecycle scripts, and flattens workspace dependencies.
It is not a general OpenCode installer.

```sh
git clone --depth 1 --branch v2.4.2 https://github.com/anomalyco/opencode.git \
  "${XDG_CACHE_HOME:-$HOME/.cache}/sluice/opencode-sources/opencode-v2.4.2"
sh tests/integration/managed_switch/setup-probe.sh
```

`setup-probe.sh` accepts optional source and probe paths. It verifies the tag
and commit, refuses destinations that resolve to or inside the pinned source,
and refuses an incomplete dependency tree.

The complete-target manifest is fail-closed. A no-op runner regression is
separate from the acceptance runner:

```sh
bun test tests/integration/managed_switch/noop.test.ts
```

It runs `run.sh` with `BUN_BIN=/usr/bin/true` and requires a nonzero exit and
the full missing-target list in `summary.json`.

## What is real vs synthetic

Real product paths:

- The shipped resource `index.mjs` / `plugin-core.mjs` / `bridge.mjs` /
  `turn.mjs` / `observer.mjs` / `accounts.mjs` / `native-rpc.mjs` and the file
  provider package.
- Fixed OpenCode 2.4.2 `OpenCode.create`, `EmbeddedHost`, server routes,
  `PluginHost.make`, plugin supervisor, `Provider.loadPackage`, model resolver,
  session runner/inbox/SQLite/projector/tool loop, hooks and public RPC.
- Real Go Core from this checkout through the existing
  `tests/integration/strict_loop/routerwrapper` privacy-container entry:
  control API v3 managed namespace, SQLite store, managed authority
  claim/permit/consume, ordinary data edge, loopback fake upstream. The wrapper
  only supplies the offline privacy container; it is not a managed fixture.
- Public `ctx.integration.oauth.connect` / `complete` / `connection.resolve`
  with a **synthetic OAuth issuer**. The three method IDs are the fixed
  product method names, but the issuer and metadata are synthetic; this is not
  the real OpenAI built-in OAuth implementation and not real account/quota
  acceptance. The issuer rotates the synthetic access/refresh grant per real
  store-locked refresh; a dedicated test explicitly opts into a short refresh
  expiry to rotate the generation under the same connection ref, while other
  tests keep long-lived grants so no resolve refreshes unrelated state.
- The product's private Native RPC (`/v1/modelrouter-managed/rpc`) with
  request/response HMAC directions, real Bun process start identity, nonce
  replay rejection and the shared `tests/fixtures/managed-switch-rpc.json`
  vectors. The RPC key is read only from the private rendezvous and is never
  printed; evidence stores booleans and digests.
- The real fixed-host `ctx.storage` KV (SQLite) and the private provenance
  ledger files. The harness reads the same database/ledger only to report
  status; it does not inject a fake pending selection or a FixtureResolver.
- One product plugin instance: the test process `chdir`s to the private project
  location and the config directory is that same location, so the fixed host
  does not instantiate the local plugin twice for a global and a project
  location.

Synthetic/fixture boundaries:

- The OAuth issuer, access/refresh values, account labels, Responses SSE
  bytes, prompts and tool text are synthetic.
- The product provider is configured through the 2.4.2 config plugin
  loader. Native writes `file://.../opencode-managed-switch` (a package
  **directory** URL) and the provider package
  `file://.../managed-provider.mjs`. `config-entry.test.ts` uses that exact
  fragment shape as a positive consumer and asserts a real subscription send.
  The old `file://.../index.mjs` entry remains a **negative regression**: the
  fixed loader drops a configured plugin *file*.
- Canonical upstream origins are mapped by a test-only network boundary to a
  loopback fake upstream. The original URL, path, method and header/body
  digests are audited; no real `api.openai.com` / `chatgpt.com` request is
  made. Profile policy, bridge URL rewriting and SDK domain code are not
  modified.
- `@ff-labs/fff-bun` and `@opencode/pty` are throw-on-use leaf shims for
  packages absent from the read-only dependency graph. They are never used
  (`fs.fff:false`, no persistent PTY); any use is a recorded trap.

## Evidence

Each run writes `summary.json`, `commands.tsv`, `host.log`, `router.log`,
`wire.jsonl` and `identity.json` under the private run root. Sensitive values
are never written raw: only booleans, synthetic labels and SHA-256 digests.
`identity.json` records the current Git HEAD, `git diff HEAD` digest, untracked
manifest digest, the product resource tree digest, product key-file hashes
(Native `managed.rs`, GUI transport/control, Core managed files), the harness
tree digest, and the fixed-source key-file hashes.

`summary.json` is machine-readable and contains:

- `accepted`: boolean; false on any required block/fail, command failure, leaf
  trap or network violation.
- `requiredPass` / `requiredBlocked`: required positive targets.
- `manifestMissing`: expected required targets absent from the evidence; every
  entry is also folded into `requiredBlocked`, so a silent/no-op runner fails.
- `blocked`: target, file, result and reason.
- `notProven`: explicit branches with no safe public FullHost seam.
- `commands`: file, exit code, seconds, pass/fail/skip counts.
- `leafTraps` / `networkViolations`: aggregate safety counters.

Current required targets and observed state:

| Target | State | Evidence |
| --- | --- | --- |
| `host.single-product` | PASS | one product instance, real KV, zero startup resolve |
| `oauth.three-methods-identify` | PASS | public connect/complete/resolve, chosen ref only, safe catalog |
| `subscription.method.<id>.tool-continuation` (3) | PASS | real tool continuation + next same-account user; exact commentary/encrypted reasoning/legal null phase; 2 completed intents/ledger records |
| `api.default-responses.tool-continuation` | PASS | two real `/v1/responses` sends with portable tool history, no Chat fallback |
| `queue.aab.subscription-to-api` / `.queue-select` | PASS | same session A,A,B in both selection/queue orders, admitted root IDs + frozen bindings/revisions/affinity |
| `queue.aab.api-to-subscription` / `.queue-select` | PASS (required) | same reverse-direction matrix with full portable function call/result history |
| `history.rebuild.subscription-to-subscription` | PASS | real bound phase/reasoning/encrypted history rebuilt as plaintext for a second subscription account; call_id preserved; new account's own tool loop keeps its native state |
| `history.rebuild.subscription-to-api` | PASS | same-session bound history rebuilt to a legal portable `/v1/responses` body with 200; no phase, no Chat fallback |
| `history.rebuild.mixed-api-subscription` | PASS | portable API tool history carried into a subscription B root without old API item ids |
| `history.rebuild.credential-generation` | PASS | same connection ref after a real store-locked refresh; in-flight tool root keeps its frozen grant, later roots rebuild |
| `history.rebuild.old-provenance-unavailable` | PASS | missing / unreadable / digest-mismatched old ledger records do not block a new root; the corrupt variant keeps the damaged old A record across the whole B turn so B's own tool continuation still reads its current-root proof |
| `native.config.directory` | PASS | Native directory URL + provider fragment, real send |
| `observer.user-turn-closure` | PASS | real step Info + `ctx.session.context` + ledger record |
| `observer.tool-continuation` | PASS | public event-driven completion barrier, real second send, completed KV intent + ledger |
| `lifecycle.old-epoch-cap` | PASS | old epoch + valid cap rejected as `unknown_binding`, zero upstream |
| `native.rpc.live` / `native.rpc.refusals` | PASS | live Bun HTTP, MAC/nonce/identity/body/version/path refusals |
| `core.*` | PASS | JSON/SSE, receipt replay, duplicate permit, lease separation, bound-state reject, revoke |
| `resource.unit` | PASS | shipped resource unit suite, including delayed step/response, deadline, interruption/cleanup/observer loss and KV-failure regressions |

## Continuation ordering regression

The fixed runner commits `session.step.ended` before advancing, but its public
subscriber can consume that event after the next `context` hook. Previously
`closeCompletedSteps` saw no step yet and returned; `beforeSend` then rejected
the still-open intent. The next context now waits for that exact intent's
verified step, then runs the unchanged persisted-Info/prefix/KV closure before
turn binding, lowering or send admission. The event consumer never awaits a
context hook. Its public `session.context` call is a storage read, not model
context re-entry. No SDK source or graph change is used.

The event-driven wait has a 2-second deadline. Observer loss, execution
interruption/failure, cleanup, ambiguity and persistence failure remain
fail-closed. The final response still closes at the next context; recovery of
an open intent remains blocked. No persisted history is stripped or rewritten;
cross-target replay is an outgoing projection only.

Queue trials hold the first response at the loopback fixture while selecting
and queuing in both orders. They require exactly A,A,B by wire user-root text,
admitted public root IDs, KV binding/revision/affinity and matching Core current
binding projections—not upstream counts alone. The API fixture identifies an
initial tool request from the actual transcript, not a shared missing-session-
header counter (Core correctly sends no subscription session header).

## Cross-target history replay

The product now replays prior assistant history across a target or credential
identity change. The old `negative.bound-history-api` target is retired: a
bound subscription turn followed by an API or second-subscription root must
succeed by rebuilding the current real canonical context, not by failing
closed on the old phase/reasoning gate.

The required observable contract is:

- User and assistant plaintext is replayed verbatim. Non-empty
  reasoning/summary plaintext is moved in place to ordinary assistant text in
  the fixed wrapper
  `【历史 reasoning/summary（原文）】\n{逐字原文}\n【历史 reasoning/summary 结束】`.
  Empty ciphertext state with no plaintext only omits the backend state.
- No old encrypted reasoning, phase, response id, native item id or backend
  reference crosses to the new target. `call_id` / the canonical tool-part id
  is the exception and is preserved verbatim so the tool result stays linked.
  Tool name, arguments and result keep their complete order; they are never
  replaced by a summary.
- A trusted same-account/model/backend continuation keeps its native state
  (the new target's own reasoning/phase/encrypted state is not stripped on
  every step). A current inflight/proof failure still fails closed.
- `ctx.session.context` keeps the original persisted assistant Info unchanged
  (phase, encrypted reasoning, native item id); the rebuild exists only in the
  outgoing wire. The new target's ledger record carries the new target and
  its own assistant message ids, not the old account's native prefix.
- Missing, unreadable or digest-mismatched old provenance records in the
  private temp ledger do not block a new root. The current root's proof is
  still fail-closed (see the NOTPROVEN list).
- D3/D7/D8, cancel/recovery, the 2-second completion barrier and the Core
  unsupported bound-state guard for a directly illegal body are unchanged.

Against the pre-rebuild resource tree `3a4a9cc98ddc5a6bab6102f0aea88e00fd222d9c8de68fde369abf753b4e1357`
these required targets are RED with the old `history_incompatible` /
`api_target_phase` / `provenance_missing` gate. That is recorded as
`BLOCKED_PRODUCT_BUG` with `oldProducerRed:true`; it is not acceptance.

With the current producer resource tree
`24ae49fd0ec1910cf09761d18a8d5b5a97019207036a452e673de977ff478658` the same
runner observes all five history targets PASS and `accepted:true`,
`requiredPass:28` (`requiredBlocked:[]`, `leafTraps:0`,
`networkViolations:0`) against the real OpenCode 2.4.2 source. The resource tree
digest is recorded in each run's `identity.json`; a future resource change must
be re-run before its PASS is claimed. The corrupt-old-provenance variant is now
a real two-send tool turn:
the prev-account record stays damaged on disk through B's first root, the
actual `probe_tool` execution, its completed step, and the continuation context
that reads B's own proof; B keeps its own new native state and neither A's
ciphertext nor item ids cross. With the strict all-or-nothing ledger read
(the pre-fix `turn.mjs` path) this new variant is RED: B's continuation is
refused and the session records
`TurnError: the current root assistant carries provider state without a
matching provenance proof` (`current_root_proof_missing`), 1 B send instead of
2. That RED log is kept as `evidence/prefix-red-history.log` (and `evidence/oldred-44.json.txt`) in the accepted
run root. It is evidence, never acceptance.

The bounded `settle()` wait (5 s plus 100 ms) makes the harness fail fast on an
old producer instead of waiting for a stuck turn: the pre-rebuild rerun finishes
its history file in ~13 s instead of a 30 s test timeout. H1, H2 and H4 carry
the direct old-gate signatures (`target-bound history requires a private
provenance record`, `cannot replay an OpenAI message phase`); H3 is RED as an
old API item id on the subscription wire, and H5 never completed its first root
on the old producer, so both are recorded `BLOCKED` as
`new_history_rebuild_not_observed`, not acceptance.

## Not proven by this harness

- `d8.aux-primary-slot`, `d8.compaction`, `d8.kv-fail`,
  `d8.reload-cross-epoch-open-intent`, `d8.multi-root-steer`: no safe public
  FullHost trigger without changing the host/plugin boundary or using a fake
  context. The shipped resource unit suite covers the source-level branches;
  FullHost is NOTPROVEN. They are not part of the 28 required targets.
- `native.rust-process`: live Bun HTTP + shared vectors do not prove the Rust
  Native process. `cargo test` was not run here.
- `native.epoch.cas`: Rust C1 epoch/CAS is covered by Rust unit tests, not this
  harness.
- `history.current-root-proof-corrupt`: corrupting the active intent/current
  root proof requires touching live inflight private state; no safe public
  FullHost seam. The shipped resource unit suite covers the fail-closed branch
  directly (`turn.test.mjs`: a damaged current record beside a valid one, a
  fully damaged current proof, and a broken private ledger root/mode/symlink all
  reject with `current_root_proof_missing` and leave no next send). That source
  unit is **NOTPROVEN** for FullHost, not acceptance.
- `history.opaque-only-context-unavailable`: no safe public FullHost seam
  stores an opaque-only assistant state whose plaintext cannot be obtained
  without fabricating a stored message or fake context. Source unit coverage
  by the resource owner.
- `history.account-replacement-same-ref`: the 2.4.2 public credential
  surface cannot replace the secret value under the same native connection id.
  The real store-locked refresh generation is covered; true account
  replacement under the same ref is NOTPROVEN.
- `real.builtin-oauth`, `real.eligibility-quota`, `physical.gui`,
  `official.binary`: not tested.

## Historical fixture

`tests/integration/nonfork_bridge` remains a historical narrow public-context
prototype. Its fake selection source and narrow host adapter are **not**
product acceptance. See that directory's README for its original scope.

## Official-binary Tart acceptance (OpenCode 2.4.2)

`tests/integration/managed_switch/tart_probe` is the disposable-Tart acceptance
for the official OpenCode 2.4.2 release, the built Core and the real unsigned
arm64 `ModelRouter.app` resource bytes (the release Native entry is exercised
through the DEBUG-only probe; the resource comes from the actual `.app`).
It is not part of `run.sh`.

The host builds and stages the current checkout's unsigned `.app`, its
`Contents/Resources/resources/opencode-managed-switch` tree, the Core/UI
binaries and the verified official archive; the guest verifies the source
commit, actual source-tree digest (tracked plus intended non-ignored untracked
files, excluding generated `.build/` output), the exact app-resource tree
digest and file count, archive SHA-256 and binary SHA-256 before running. The
host and guest reject `NODE_PATH`/`NODE_OPTIONS` and caller OpenCode config
overlays; the host build resolves its `TMPDIR` to a validated physical directory
before building. The whole test
executes with a fail-closed pf main ruleset that
drops all outbound traffic except loopback (IPv4 and IPv6); a preflight proves
`pfctl` status/rules, external denial, loopback and mapped-name resolution
before Core, Native or OpenCode is started. The synthetic CA is passed only through
`NODE_EXTRA_CA_CERTS`/`SSL_CERT_FILE`; no system trust store is changed.

Prerequisites: arm64 macOS host with Go, Rust/cargo, Bun and Xcode; the Tart CI
client from `~/.agents/skills/tart-macos-ci`; network access for the first
official archive download. Run from the caller's Git worktree root; the stager
installs the frozen GUI dependencies and performs the unsigned Tauri build
itself under the sanitized environment, so invoke it once:

```sh
cd "$(git rev-parse --show-toplevel)"
python3 tests/integration/managed_switch/tart_probe/build_stage.py
python3 ~/.agents/skills/tart-macos-ci/scripts/tart_ci.py run \
  --source "$PWD" --timeout 2700 \
  --include tests/integration/managed_switch/tart_probe/.build \
  -- /usr/bin/python3 tests/integration/managed_switch/tart_probe/accept.py
```

The guest writes `summary.json` under
`$TART_CI_ARTIFACTS_DIR/managed-switch-242`. It records the source commit and
source-tree digest, the exact app-resource tree digest, the official binary
version/digest, Core config revision, the DEBUG-only Native `GUI_MANAGED_PROBE`
receipts, the two synthetic OAuth accounts' safe catalog, and per-turn target
origin, credential digest prefix and exact-history evidence. The API turn
also requires a fresh completed Core request for the same session and a
separate observation of `POST /v1/responses` at Core's listener. It never
writes a token, prompt or response body. `summary.json` result `FAIL`/`BLOCKED`
exits non-zero; only a complete A -> B -> API -> A flow with all checks is a
PASS.
