# Sluice — Quickstart

## Current C6 source (unreleased)

Use schema-4 server TOML and the private `router.json` model/provider/link library
(edit it through the GUI while Core is running). Schema 3 is migration input only;
stop Core and explicitly run `sluice migrate` before using that configuration.

`sluice integrate opencode --print` only prints a fragment; it never edits OpenCode
files or reads the token bytes. With the same `--config` and `--state-dir` flags
before the command, copy its single `sluice` provider into your own config.
It uses `@ai-sdk/openai-compatible`, baseURL `http://<data_addr>/v1`, an absolute
`{file:.../data-token}` reference, and one model key per link, in saved order. Bind
agents to `sluice/build`, `sluice/tester`, or another saved link name.
Do not add model `id` overrides. After creating/deleting links, re-copy the fragment
and restart OpenCode once; later provider/model switches need no OpenCode restart.
A config that still has only the legacy `local-router` entry is upgraded through
the GUI preview/confirm flow: it adds `sluice`, keeps the old entry for
existing sessions, and rewrites `model`, `small_model` and agent references to the
new prefix (variants preserved).
Advertised limits are fixed minima over each link's switchable models.

All links use `POST /v1/chat/completions`; the JSON `model` is the link name.
`GET /v1/models` lists every conversation link; a link whose statically
reachable providers are all System One is omitted. Both require the data token;
`/healthz` does not.
Old `/<link>/v1/...` addresses no longer work. `router` is not a special model;
it works only when there is a link named `router`.

Never change an existing OpenCode config for a test. Prepare a separate JSON file
and use `OPENCODE_CONFIG=<absolute-test-file> OPENCODE_DISABLE_PROJECT_CONFIG=1`.
Pin its `model`, `small_model`, and all used agents (at least general/explore/build/plan)
to the fake route, with only a loopback fake upstream. This does not eliminate
OpenCode's global/managed config sources. Running OpenCode needs separate permission;
no real config, auth file, or paid provider is needed for the automatic tests.

### Changing a provider key

A key saved through the GUI (or `PUT /api/v3/config`) lives in the router
document, not in `config.toml`. The save is validated, written and
hot-published before the control response returns; no Core restart is needed.
A key change does not reach backward into work already in progress:

- A send already on the wire keeps the key it used; revoking that key upstream
  can still fail it.
- An already-admitted request that has not yet sent to the changed provider,
  including one waiting for a provider capacity slot, is fenced with 503
  `config_changed`; failover to the changed provider is fenced the same way.
  The router rechecks the frozen target before the send and the credential
  digest is part of that identity, so it never sends the saved key under the
  old admission and does not skip past the changed target. Editing a different
  provider does not fence an unrelated in-flight target.
- A request still waiting for a global concurrency slot has not been admitted
  yet; when it dispatches it resolves the current key. A request already in the
  initial allocation capacity wait was prepared against the earlier view and is
  fenced with 503 `config_changed` if the key changed before it commits. Neither
  wait is included in `inflight_requests`.

With `upstream_account_exclusive: true` (default `false`), a target using a
different account identity is not admitted while another account on the same
normalized origin is still communicating. The guard covers only the same origin
(scheme, host and port; the path is ignored) and only a different identity
(provider ID plus the SHA-256 digest of the resolved key). Other origins are
unaffected; the same account stays concurrent, and a cache hold alone does not
block. If no other candidate can serve the request, it waits within the ordinary
shared 60-second capacity budget. If capacity exhaustion is the only terminal,
the result is 429 `provider_capacity_full`; an earlier fallback-eligible real
upstream rejection is preserved instead.
"Communicating" lasts until the response body ends. Enabling the switch while
two identities are already live closes that origin to new admissions until it
empties; already-dispatched communication is not terminated.

`status.inflight_requests` is a sampled count of admitted logical requests,
republished about once per second. To rotate a key, save the new key first; if
you choose to keep the old key valid while old-key work drains, wait for a fresh
post-save `0` as a heuristic before revoking it. That is not an unconditional
test: continuing new-key traffic keeps the count nonzero, and requests waiting
for global ingress or the initial allocation wait are not counted at all, so a
`0` is not proof that no queue remains. Later ordinary admissions resolve the
current key; strict-selection and managed requests freeze the target credential
and fail closed rather than switching to the saved key mid-request.

Stopping Core is not a substitute for waiting: drain wakes queued waiters, and a
valid request that reaches the draining data handler is refused with 503
`router_draining`; after the listener closes, new connections receive no HTTP
response. Work already sending may finish for up to 30 seconds, but a request
that needs a failover send after drain begins is also refused with 503
`router_draining`. At the deadline the rest is force-cancelled, so a long
stream can be cut after about 30 seconds even if its HTTP response was already
`200`. Nothing is replayed; startup recovery marks rows left `inflight` by an
unclean stop as interrupted with an unknown downstream commit state.

A startup upgrade of a v1–v5 router document writes the original bytes to
`router.json.v<version>-<hash>.bak`, which keeps the old key. A v6/v7 document
gets no version upgrade or new backup, but a plaintext one is sealed once by
startup key protection (below); an already protected one is read as-is. A later
key change rewrites only `router.json` and leaves any existing backup unchanged,
so a rotation that must remove the old key everywhere also has to handle that
backup file.

### Quota sampling

Core passively reads every configured provider that has a quota reader once per
round and stores the observations in `router.db`. The optional strict server
key `quota_sample_interval` selects the cadence; absent means `10m`. It lives in
`config.toml`, never in `router.json`:

```toml
[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
quota_sample_interval = "10m"
```

The value is a positive Go duration of at most 24 hours. Rounds do not overlap,
keep each vendor's existing serialization and minimum spacing, and reuse the
same cached reader as the GUI and the quota freeze. Only fresh `ready` or
`partial` observations are recorded; unsupported, authentication, missing
subscription and rate-limited results are not retried or persisted. Informational
display-only windows are not sampled, so a budget the saved key does not spend
never enters quota-value history. Quota value history follows the same 1000-day
retention as other UTC usage facts.

### Provider key protection at startup

A saved inline provider key (`auth.key`) is stored AES-encrypted as
`auth.key_enc`; `env` and OpenCode references are not converted. This is
automatic: on startup, after the existing v1–v5 conversion, Core seals every
inline key and writes the protected document before the listeners open. No
separate encryption command or manual step is needed. An already protected
document is read as-is, and later GUI/PUT key edits on it are sealed with fresh
nonces. A live key save keeps its hot-change fencing described above.

The separate key is `<state>/credential-key` (0600). Core creates it when it
first protects a plaintext document and never replaces an existing malformed
file; a protected document whose key is missing or unusable fails closed, so
restore a readable backup or re-enter the affected provider keys. An interrupted
conversion or unprotect can leave a reserved private staging file; the next
startup or `sluice keys` run removes it. A failed conversion stops startup
before the listeners open, and the next start retries it. The protection rewrite
creates no new backup. After a conversion, startup reports only the basenames of
pre-existing backups and legacy `accounts.json*` files, and never deletes or
rewrites them.

Protection covers only accidental reading of `router.json`. It does not resist
deliberate decryption, a whole-state backup (which includes `credential-key`),
another program under the same account, or exposure of `env`/OpenCode
credentials; it is not disk encryption or a secret manager. Existing
`router.json.v<version>-<hash>.bak` backups and legacy `accounts.json*` documents
can still contain plaintext; handle them separately.

To roll back to a build without key protection, stop the new Core and run:

```sh
sluice --config <config> --state-dir <state> keys unprotect --confirm
```

`unprotect --confirm` takes the instance and state-directory locks, refuses while
any Core runs, writes the full plaintext document back atomically, and preserves
`credential-key` and existing backups. Then install and start the old build.
**Do not start or restart the new Core after unprotect**: it encrypts the keys
again on startup. If the allocation publication journal is pending, `unprotect`
writes nothing: start a compatible current Core to settle it, stop it, then
rerun. If the old build cannot open the current database schema, restore a
complete backup of the config and state directory taken before this build first
started, including `router.db`, and start the old build instead; restoring only
`router.json` is not sufficient. Stopping has the drain/refusal effects in
[Changing a provider key](#changing-a-provider-key). Offline synthetic-state and
fake-upstream coverage exists for this path; packaged-Core, real-state and
cross-version install behavior remain **NOT_RUN**.

The protected format identity is `router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1`, so an
older build cannot read a protected document and supervisor activation requires
an exact format set. Automatic switch refuses a cross-identity pair before any
stop, and automatic restore refuses one; crossing this version is a manual stop,
install and start (cold replacement), not an automatic update. That lifecycle
gate is separate from encryption being automatic. Current packages still contain
empty verified pairings.

## Historical upstream hot-switch source (not current instructions)

These are operator instructions, not actions performed on your installation.
Historical instructions below apply only to their historical binaries. The
current binary accepts **only the new schema-2 provider-owned model/upstreams
format**; it does not accept V1 or earlier V2 Offering-based configuration.

### 1. Initialize and declare your models

```sh
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" init
```

Global path flags precede every command. Init creates private state, independent
data/control tokens and a binary session HMAC key without overwriting existing
files or opening a database. The template has one example provider/model/endpoint
and `{env:ROUTER_EXAMPLE_API_KEY}`. It validates without that env value. Replace
the synthetic URL/model/limits before real use; config check is not authentication.

See [minimal example](../configs/example.toml) and
[multi-endpoint example](../configs/example-v2.toml). Providers use
`api="openai-compatible"`, `name`, `base_url`, `api_key`, and their own `models`.
Each model declares `limit={context=...,output=...}`; each endpoint declares
`path_prefix`, `upstreams=[{provider=...,model=...},...]`, and `default`.
There are no offerings, global model registry, calendar, price or TTL fields.

Credential references are `{env:NAME}`, `{file:/absolute/path}` or
`{opencode:original-entry-id}` with an explicitly supplied top-level absolute
`opencode_auth_file`. Only API-key entries are supported; no OAuth refresh or
account management is performed. Keep key values out of TOML. HTTPS is required
except literal loopback HTTP. No model identity/equivalence is inferred.

### 2. Check, inspect and print the candidate

Use the same global path flags on these commands:

```sh
sluice config check
sluice provider list --json
sluice endpoint list --json
sluice integrate opencode --print
```

These commands read/compile TOML only: no DB, selected-credential I/O or network.
Provider lists include name/API, credential **kind**, models and limits; endpoint
lists include upstreams/default/minimum limits, not current selection. There are
no `model`, `offering`, `show`, `--source` or registry CRUD commands.

Print writes JSON to stdout and candidate/restart context to stderr, never files.
For endpoint `code`, merge its `sluice-code` provider manually into OpenCode
and select `sluice-code/router`. The npm package is
`@ai-sdk/openai-compatible`; baseURL is `http://<data_addr>/code/v1`; API key is
the literal `{file:<absolute-state-path>/data-token}`. The `router` model's limits
are the minima across **all endpoint upstreams**, not default-model limits. No
variants/display-name aliases are generated; add client variants yourself if
needed (`reasoning_effort` is forwarded). Printing does not install session middleware.

### 3. Run, select and inspect the Core

```sh
sluice serve
# Another terminal, same paths:
sluice use cloud-chat --endpoint code
sluice status
sluice status --json
```

The endpoint flag may be omitted only when the **running Core** has one endpoint.
`use` posts to its real selection API; `status` reads its final API-2 snapshot.
Both project only the configured control address, so unactivated routing edits
cannot override running selections or prevent inspection. They need the private
control token, not provider keys. Offline Core is exit 3; invalid/ambiguous input
is exit 2. Upgrade Core/CLI/TUI together; no API-1 fallback.

Switching affects new user turns. A turn's continuation/tool loop finishes on the
old provider; status shows current/default/generation and finishing-session counts.
Selections survive restart. Configuration changes still require restart; there
is no automatic retry, cross-provider fallback or cache-hit guarantee.

Data routes are `GET <path_prefix>/v1/models` (only `router`) and
`POST <path_prefix>/v1/chat/completions`; root `/v1` is not a default endpoint.
The client must supply the data bearer token and a legal session header
(`x-router-session`, `x-opencode-session`, `x-session-affinity`, or `x-session-id`;
agreeing aliases, one 1–256-byte printable ASCII value without whitespace/comma).
The router executes no tools and reads no client repository files.

The separate TUI is read-only: it never switches, writes DB, reads provider
credentials, or starts/stops Core. `q` exits only TUI. Set `ROUTER_CONTROL_URL`
when using a nondefault control address and supply the matching control token.
Never use the binary HMAC key or control token as a data bearer token.

### 4. Offline diagnostics and separately authorized live probes

```sh
sluice doctor
sluice doctor --json
```

Doctor is the explicit offline exception to candidate-only commands: it checks
local paths/permissions and resolves **each provider credential reference**.
It performs no network, selection/binding writes, DB opening or repairs. Local
key availability does not prove upstream authentication. Failures show provider
ID, original `{env:...}`/`{file:...}`/`{opencode:...}` and a readable category;
values and file contents never appear in stdout/stderr.

Only after separate explicit account/provider/cost authorization:

```sh
sluice doctor --live --provider <id> --json
```

Omit `--provider` only if you explicitly intend one request to **every** provider.
Without `--live`, `--provider` is an input error; unknown/missing/ambiguous IDs
exit 2. Each requested provider gets one application attempt using its
lexicographically first declared model (not endpoint selection), common request
assembly/preparation, synthetic session HMAC, 30-second timeout and 64 KiB response
read bound. Missing keys cause zero attempts; no redirects/retries/fallback and
no probe result is persisted. Live failure exits 4; raw responses/errors are not
printed. Never run live doctor automatically or from CI.

Real-cost acceptance L1 (commandcode), L2 (commandcode2), L3 (opencode-go), and L4
(real OpenCode mid-turn switching) remain **NOT_RUN**. Obtain individual user
approval for each; `verify.live` or a batch probe is not substitute authorization.
Synthetic tests do not prove real reasoning-history/cache compatibility.

### Cleanup, bounds and recovery

Fourteen-day idle-binding/terminal-request cleanup is retention, **not routing
TTL**; in-flight request records are not cleaned. Terminal history also has the
existing 50,000-record cap. Missing usage remains unknown, not zero.
Control projections reserve static loaded facts and bounded lists within 512 KiB
before listening. Complete oversized historical-provider day statistics make
durable `data_state=unavailable` (usage/counts unavailable), without changing
admission `ready` for that observational failure alone. No arbitrary historical
provider group is silently dropped.

Stop Core with Ctrl+C/SIGTERM: it drains active work up to 30 seconds and never
replays interrupted requests. Stop and back up configuration, DB and installation
secrets consistently before replacing binaries/state; historical backup/downgrade
instructions are not a supported current migration path. Return to the old client
model manually to stop using the router; it never rewrites OpenCode configuration.
No user service is installed or started automatically.

Exit codes: **0** success, **2** input/configuration, **3** local service/storage/
listener unavailable, **4** explicit live-probe failure.

---

## Historical configured-endpoints / V1 guide (prior binaries only)

Everything below is retained historical guidance/evidence, **not current command
syntax or acceptance**. Its “current/new binary” language refers to that earlier
candidate, not the upstream hot-switch source described above.

This guide describes the uncommitted configured-endpoints candidate, then the
retained V1 workflow. Use its matching Core/CLI/TUI, not an old-main or D24 binary.
These are operator instructions, **not actions performed on your installation**.
No real OpenCode/SDK version or provider was exercised by this documentation task.

**Current completion:** authorized T0–T18 delivered; final SPEC/QUALITY fix re-review
and independent post-fix **38 commands (36 exit0 + 2 expected exit2)** passed.
Go **2072 pass-events /14 SKIP**, full Bun **269/0**, root TS **0 diagnostics**.
User acceptance remains; no commit/merge/publish/live action is implied. The current
Mac-only archive is `logs/final-fix-native-6ttdi9i6/native-tested.tar.gz` under this
scope's private workspace, version `0.1.0-configured-dev-d16ff063b9af`, SHA256
`bda4c186a4c71b3a4884b1aea4b3a26ed6caf584b238768e488d10b914513f5e`;
maturity NOT_RUN / native=true. Old9bf68 and pre-fix33 commands are history.

## Configured endpoints V2 (current candidate)

### 1. Initialize privately, then use the complete V2 file

From a matching extracted package, choose explicit private paths. The placeholders
below are operator-selected absolute paths, not an instruction to use real state
during testing. Global flags always precede the command:

```sh
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" init
```

`init` still creates the **V1** template, never overwrites an existing config and
does not auto-convert it. Fully stop an existing Core and take a consistent backup
before upgrading its state (see recovery below). For V2, manually replace the
whole file with [the complete historical Offering-based example](#historical-offering-based-example-retrieval).
Do not mix V1 `targets/routing/prices/model` keys into V2. The source example is
synthetic: `example.invalid` URLs and model names do not identify working services.
Retrieve the frozen source below; do not assume it is bundled in an archive.

#### Historical Offering-based example retrieval

From a local repository checkout containing commit
`1436bd96307e77fa4d72204fc53ff42f767e0d7d`, display the complete historical file:

```sh
git show 1436bd96307e77fa4d72204fc53ff42f767e0d7d:configs/example-v2.toml
```

This committed example uses the earlier schema-2 Providers/Models/Offerings/Endpoints
format described here, not the current provider-owned models/upstreams format at
the same path. Retrieval is read-only and needs no network when the commit is
present locally; a shallow/source-only copy without it cannot use this command.
The candidate's original dirty-source baseline `d5fe3fe8f1dcd3c8a3e6a8726c02cbf6722220d0`
predates this file; the retrieval commit does not replace that baseline or the
historical archive/review provenance. Use only matching historical binaries.

The complete example supplies `schema_version=2`, `[server]`, optional `[session]`,
three Providers, Models, Offerings and Endpoints. Customize Provider URLs, actual
upstream model names, limits and credential references for your approved services.
Keep credentials as references, never inline secrets:

- Remote generic Chat: `adapter="openai_compatible"`, HTTPS `base_url`,
  `credential_source="env"` with `credential_env`, or `credential_source="opencode"`
  with absolute `credential_file` and explicit API-key `credential_provider_id`.
  OAuth is not supported. No arbitrary headers, query-auth or TLS bypass exists.
- Local generic NoAuth: explicitly `credential_source="none"`; only literal
  `127.0.0.1` or `[::1]`. HTTP requires an explicit port. `localhost`, other 127/8
  addresses and remote HTTP are rejected. NoAuth does **not** waive Router data auth.
- Each Offering uses `wire_profile="openai-chat-v1"` and explicitly declares
  `supports_tools=true`, `supports_stream=true` **only if your selected service
  supports them**. Both default false. The example declares them for all three,
  including reviewer, but no live capability is inferred from those booleans.
- Existing Go/OR dedicated profiles retain their exact URL/model and privacy
  restrictions; generic is not a substitute for OR's host/ZDR/price policy.

Bounds include 1 MiB config, 8/16/32/16 objects (including disabled declarations),
8 global in-flight requests and 10,000 total bindings/key states, not per Endpoint.

### 2. Validate and print offline before activation

```sh
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" config check
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" doctor --json
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" integrate opencode --print
```

V2 checks/ordinary doctor/print do not resolve upstream keys, stat auth files,
read token contents, open DB or perform provider/DNS calls. Output describes a
**disk candidate, not activated**; the public revision is not a private binding
fingerprint. V2 `doctor --live` returns input error (exit 2, unsupported).
Print writes JSON to stdout and candidate/restart context to stderr; it never
writes OpenCode files. The fragment uses `@ai-sdk/openai-compatible` and a literal
`{file:/absolute/private/router/state/data-token}` reference, not token bytes.

### 3. Select a separate custom Provider for each subagent

Manually merge the printed Provider fragment, then select models per agent:

| Agent | Client Provider/model | SDK baseURL | Every HTTP body model |
|---|---|---|---|
| planner | `sluice-plan/router` | `http://127.0.0.1:8787/plan/v1` | `router` |
| coder | `sluice-code/router` | `http://127.0.0.1:8787/code/v1` | `router` |
| reviewer | `sluice-review/router` | `http://127.0.0.1:8787/review/v1` | `router` |

The URL selects the Endpoint; client Provider prefixes are **not** additional
Router aliases. Each prefixed `GET /models` lists only `router`. V2 root
`/v1/models` and `/v1/chat/completions` return 404 (no default route).

Illustrative manual agent selection (check your installed Harness's own schema):

```json
{
  "agent": {
    "example-planner": {"description": "Example planning subagent", "mode": "subagent", "model": "sluice-plan/router"},
    "example-coder": {"description": "Example coding subagent", "mode": "subagent", "model": "sluice-code/router"},
    "example-reviewer": {"description": "Example review subagent", "mode": "subagent", "model": "sluice-review/router"}
  }
}
```

**Prerequisite:** the Harness must already send a legal session header on every
chat request: `x-router-session`, `x-opencode-session`, `x-session-affinity` or
`x-session-id`; one value of 1–256 printable ASCII bytes without whitespace/comma.
Multiple aliases must agree; repeated/conflicting values are rejected. Print
does not invent a dynamic session ID, configure session middleware, or infer an
agent from its prompt/IP. Supply Router's `Authorization: Bearer <data-token>`
through the printed file reference even for local NoAuth. Never use control-token
or the raw binary session-hmac-key as a data bearer token.

For **each** agent, tool acceptance means: send the complete function tools
definition and initial messages → receive tool_calls → client executes its tool →
append the assistant call and matching `role="tool"`/`tool_call_id` result → send
the complete history to the **same** baseURL with `model="router"` → final response.
For streaming, assemble ID/name/arguments fragments before constructing history;
real `[DONE]` is required. Router does not execute tools/read files. T11/T17 tested
these rounds, including reviewer and shared-session restart, with synthetic
in-memory `read_file` results only. This is **not live OpenCode/AI SDK compatibility
or a publishing guarantee**; actual installed versions remain NOT_RUN.

### 4. Activate and inspect loaded facts (operator action)

```sh
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" serve
# Another terminal, same paths and matching binary:
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" status --json
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" provider list --source configured --json
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" model list --source configured
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" offering list --source configured --provider cloud-chat --model chat
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" offering show --source configured cloud-chat
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" endpoint list --source configured --json
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" endpoint show --source configured --json review
sluice --config "/absolute/private/router/config.toml" --state-dir "/absolute/private/router/state" provider list --source legacy-shadow --json
```

Inspection flags follow `list/show` and precede a positional ID; offering filters
combine with AND. `--source` accepts only `configured` / `legacy-shadow`, defaults
by loaded mode (V2 configured, V1 shadow). **There is no `--context` flag**: source,
inspection_source, routing_mode, config_revision, role/state/build/match context
are output fields, including an empty valid filter intersection. Current extracted
`sluice help` now correctly advertises these source/list/show forms, defaults and
V1-only live doctor / unsupported V2 live. The former incomplete-help note is historical.

All inspection reads the running Core's redacted API2 cache, never offline DB
migration or provider credentials. Configured source is `loaded_toml_v2`; retained
shadow is `retained_legacy_registry`, not current routing authority. Fresh V2 has
`not_imported`, retained V2 comparison `not_applicable` with null checked time;
V1 explicit configured inspection is inactive. Loaded static facts may survive
durable unavailable/stale state without asserting that sessions/telemetry are ready.
Use matching Core/CLI/TUI together: API1 does not fall back into API2. Sequence and
binding generations are decimal strings to preserve int64 precision.

### 5. Restart, pinning and recovery

Stop with Ctrl+C/SIGTERM; Core drains up to 30 seconds, closes DB/lock and never
replays interrupted requests. Config edits take effect **only on restart**.
Different Endpoints sharing one Harness session have distinct durable bindings;
the same Endpoint/session keeps its original Offering across restart.

Changing default A→B affects new bindings only. Retain A and its enabled Provider
and Model with unchanged URL/model/profile/reference/limits/capabilities/policy for
old sessions. Removal/disable/critical identity change yields
**409 `binding_target_changed`, zero dispatch**, not migration/fallback. Path
changes with the same stable ID require updating the client URL; old path is 404.
The original 24h idle/no-inflight expiry rules still apply, not forced reset.

New binaries preserve V1 configuration/schedule/profile/session semantics while
opening DB **003** in either mode. Before upgrade, fully stop and back up a
consistent DB/required sidecars, config and associated installation secrets/state.
Old schema002 binaries reject 003 (`store_schema_too_new`, exit 3) without mutation.
There is **no direct downgrade**: returning to an old binary requires separately
authorized restoration of its matching stopped backup and discards post-backup
records. Never delete migration rows/tables/checksums to bypass refusal. See
[migration/recovery evidence](evidence/config-driven-endpoints/migration-recovery.md).
Control API2, TOML schema2, DB003 and package/native-inventory schema1 are **separate**
contracts; upgrade the entire API2 application suite, not inventory to schema2.

V2 missing/partial/invalid usage stays unknown (no zero inference). No V2 price
snapshot, price revision or cash/equivalent estimate is introduced. Native
Anthropic/Gemini/Responses, multimodal input, arbitrary headers/query-auth,
hot reload, CRUD, managed secret backends and automatic retry/fallback are absent.
[Current validation/14 skips](evidence/config-driven-endpoints/validation.md) and
[handoff/gates](evidence/config-driven-endpoints/final-handoff.md) separate synthetic
proof from native Linux/Windows, pwsh, real Harness, live/paid and release NOT_RUN.

Final raw UTF-8 rejection covers all V2 inbound JSON before Start/dispatch and the
entire generic raw SSE frame (including comments/id/event/extensions/DONE).
PowerShell launch-owned status cleanup now retains protected directories after
uncertain Kill/Wait; its runtime failure oracle remains SKIP, not runtime PASS.
Actual compiled same/different Core pairing has been independently rerun against
the packaged TUI; wrong build is silent exit1/snapshot1/events0/upstream0, rather
than relying only on mutated snapshot JSON. These scoped proofs do not qualify
every vendor API, native Responses, multimodal, query-auth/custom headers, hot
reload, CRUD/key backend or fallback.

## Retained V1 workflow (new binary; historical Slice 1 evidence remains separate)

## 1. Create local state

```sh
sluice init
```

`init` creates the Router's private directory, the configuration template and
three independent local secrets. It never reads or writes OpenCode files,
credentials or an existing database. Running it again leaves an existing
template unchanged. If a database already exists but a secret is missing, it
fails with `state_secret_missing` instead of regenerating identity.

By default the config path and state directory follow the platform conventions
(see architecture A19). Use `--config PATH` and `--state-dir PATH` **before** the
command to override them; paths with spaces or non-ASCII characters are fine.

SQLite preflight uses a disposable workspace under the OS temp directory. On
Windows, unsafe TEMP ancestry or permissions fail closed before database bytes
are copied. On Unix, V1 relies on a private per-user temp directory or normal
trusted-owner sticky system temp semantics; it does **not** defend against
attacker-replaceable ancestors in a hostile custom `TMPDIR`/`TEMP`.

## 2. Edit the configuration

The generated template intentionally leaves the OpenRouter `provider_slug`
empty, so `config check` fails with an actionable error until you choose a host.
Secrets are referenced, never written into the file:

- `credential_source = "env"` + `credential_env = "..."`, or
- `credential_source = "opencode"` + an absolute `credential_file` and a
  `credential_provider_id` for an explicit OpenCode API-key entry.

In V1 only the `env` and explicit OpenCode API-key sources exist. OAuth is not read,
borrowed or refreshed. V1 has no hot reload: edit and restart.

```sh
sluice config check
```

This reads and validates the file locally. It opens no socket and reads no
credential. It also does not make a candidate configuration active.

## 3. Diagnose before starting

```sh
sluice doctor
sluice doctor --json
```

The default `doctor` reports the version, paths, state and secret presence,
credential-source observations and listener validity. It opens no socket, does
no DNS lookup and performs no recovery or write.

```sh
sluice doctor --live
```

For V1 only, `--live` is the explicit live gate. It prints a cost warning, then sends exactly
one small, built-in, non-sensitive request to each configured upstream. There is
no retry and no fallback; any failure exits with code 4. Never run it from CI or
without intending to spend provider quota.

## 4. Run the core

```sh
sluice serve
```

`serve` runs in the foreground, binds both loopback listeners
(`data_addr` and `control_addr`), recovers interrupted requests, and maintains
retention and the read-only control snapshot. Stop it with Ctrl+C or SIGTERM.
Shutdown stops new admission, drains in-flight requests for up to 30 seconds,
flushes completion metadata, closes the store and releases the instance lock.

The data plane exposes only:

| Method | Path | Notes |
|---|---|---|
| `GET` | `/healthz` | unauthenticated, Host/Origin checked, alive/ready only |
| `GET` | `/v1/models` | data token; returns only `deepseek-auto` |
| `POST` | `/v1/chat/completions` | data token, session header, one upstream dispatch |

Both listeners bind IPv4 `127.0.0.1` only. The data token, control token and
session HMAC key are different values; the control token never authorizes the
data plane and vice versa.

## 5. Inspect status

```sh
sluice status
sluice status --json
```

In this new binary (both config modes), `status` reads `GET /api/v2/snapshot` on the configured control address using
the Router-owned control token. Redirects are not followed. `--json` prints the
exact structured snapshot to stdout; human output is allowed otherwise. No
token or raw error body is ever printed.

### Shadow registry inspection

With the Core running, these read-only commands inspect its redacted snapshot:

```sh
sluice provider list
sluice provider show --json legacy-opencode-go
sluice model list --json
sluice model show deepseek-v4.1-flash
sluice offering list --provider legacy-opencode-go --model deepseek-v4.1-flash
sluice endpoint show --json default
```

Every command supports `--json`. Global `--config` / `--state-dir` options go
before the noun; inspection flags go before a positional ID. Offering filters
combine with AND; an empty intersection still retains the shadow/drift context.
IDs can be discovered with the list commands.

The registry is **shadow, not the runtime configuration source**. V1 still
routes from TOML and its schedule; `default` is `legacy_schedule`, with
`active_offering_id: null` and initial `route_generation: "1"`, not one selected
Offering. The existing `status` new-session target is separate. Human and JSON
inspection retain configuration-match context. After valid TOML edits, restart
the Core to detect drift against the original import; there is no hot reload or
automatic re-import. Credential observations are `unknown` / `not_checked`,
not proof of availability or upstream authentication.

Inspection reads no offline database or upstream credentials, and opens no
database when the Core is unavailable. Input/unknown IDs exit 2; unavailable or
incompatible Core/registry exits 3. Use CLI and Core from the **same release**;
development builds report their identity as unverified. An old API-1 Core
without the registry contract is incompatible, not an empty registry.

Starting this new Core upgrades a valid 001/002 database to schema 003. An old
schema002 binary cannot open 003 (`store_schema_too_new`); there is no automatic DB downgrade.
Before upgrading, preserve a consistent, recoverable v1 backup. Returning to an
old binary requires a fully stopped, explicitly authorized restoration of that
backup and related state, losing records after the backup. Do not delete tables
or migration records to pretend the database is v1. This slice exposes no
add/edit/delete/switch commands or management API.

## 6. Observe with the read-only TUI

`router-tui` is a separate, read-only observer. It never starts or stops the
Core, never reads a database or credential store, and never issues a write
request. In a second terminal:

```sh
ROUTER_CONTROL_TOKEN="$(cat /path/to/state/control-token)" ./router-tui
```

The TUI defaults to the Core default control address
`http://127.0.0.1:8788`, so `ROUTER_CONTROL_URL` is only needed when
`control_addr` is changed. `q` exits the TUI; the Core keeps running.

The `data-token` and `control-token` files are printable base64url text derived
from 32 bytes (256 bits) of random entropy, so they can be supplied as an HTTP
`Authorization: Bearer` value or environment text. The `session-hmac-key` file is
raw binary: it is never a printable bearer token and must never be passed as one.

## 7. Connect OpenCode

```sh
sluice integrate opencode --print
```

This prints a custom-provider fragment and **never** modifies an OpenCode file.
It references the local data token with an OpenCode literal file substitution,
`{file:/absolute/path/to/state/data-token}`, so no token value is printed. Review
the output, merge it into your OpenCode configuration manually, and point only
the agents that should use the router at the `sluice/deepseek-auto` model.

The existing OpenAI OAuth main agent is untouched; restore the previous model
selection to stop routing through the router.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | success |
| 2 | input or configuration error |
| 3 | local service, storage or listener unavailable |
| 4 | explicit `doctor --live` probe failure |

## What V1 does not do

No OAuth or account management, no quota engine, no automatic retry or
cross-upstream fallback, no hot reload, no service install, no session
unbinding, and no write API for the TUI or CLI. There is at most one Router
application-layer upstream dispatch per inbound model request.

## Registry lifecycle and recovery

The registry is **shadow metadata**, not the active routing configuration. On
first V1 `serve`, the new Core upgrades the additive schema to 003 and atomically imports
the two configured legacy providers, credential references, one model, two
offerings and the default legacy-schedule endpoint. It does not resolve upstream
keys during import. Subsequent starts validate the graph and completion marker;
they do not refresh the imported rows or repair a partial registry.

`matches_import` means the effective configuration still matches the import;
`drifted` means it differs, not that the database is corrupt. V1 continues using
the configuration loaded at startup. Neither inspection nor drift rewrites TOML
or the registry. There is no hot reload. Changing a selected credential reference
can still make an existing V1 binding refuse with `binding_target_changed`; drift
is not permission to migrate that session.

An invalid or partial registry at startup is rejected **before either listener
opens**. A registry read timeout or integrity failure while running makes the
control snapshot unavailable (and any retained TUI data stale); it does not add
an admission latch, retry, fallback, route switch or automatic Core shutdown.
The next start validates again and cannot use this runtime observation as a
degraded-start option. `unknown` / `not_checked` credentials do not mean verified
availability. Use CLI, TUI and Core from the same release; incompatible clients
must not keep reconnecting to an incompatible Core.

Before upgrading, stop the Core completely and take a consistent backup of the
original database and local state/configuration. An old schema002 binary rejects schema 003
with `store_schema_too_new`: there is **no automatic downgrade**. To return to
the old binary (not merely V1 config mode), fully stop all processes, restore its
original consistent matching backup and use the corresponding old binary.
Metadata recorded after that backup is discarded.
Do not remove a schema ledger entry, guess historical rows, or edit migration
checksums to force an old binary to open the new database.

For current candidate validation see [configured-endpoints evidence](evidence/config-driven-endpoints/validation.md).
[Slice 1 evidence](evidence/modular-foundation/slice-1-readonly-registry.md) is retained
as historical evidence, not V2 acceptance.
