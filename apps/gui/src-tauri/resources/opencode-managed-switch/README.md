# opencode-managed-switch

Product resource package for the ModelRouter managed OpenCode switch. Native
configures this resource as a `file://` URL pointing to the package
**directory**; the 2.4.2 loader resolves that directory through the
package `exports` (`index.mjs`). It is not a configured `index.mjs` file URL.
The package contains the plugin entry, the file provider package, the private
loopback bridge, the scoped Core client, the conditional provenance observer
and the pure profile, plaintext-projection and per-assistant provenance modules.

It does **not** fork OpenCode, use a private Core service, or expose the Core
control token, a scoped capability, a receipt, a token or an account value to
the WebView. The plugin is loaded from the package-directory URL Native writes;
it is not globally activated.

## Entry and exact formats

| File | Purpose |
| --- | --- |
| `index.mjs` | `Plugin.define` entry (`@opencode/plugin`), returns the setup cleanup |
| `managed-provider.mjs` | File-loaded provider entry; imports the local companion and the host's Effect runtime |
| `managed-provider-ai.mjs` | Generated provider-only subset of `@opencode/ai` and `@opencode/schema` pinned to 2.4.2 |
| `managed-provider-ai.json`, `managed-provider-ai.LICENSE.txt` | Build provenance and upstream MIT license, shipped beside the companion |
| `provider-core.mjs` | Host-independent managed route/body factory and projection gate |
| `provider-entry.mjs` | Host-independent provider entry; requires the live plugin admission before capability/rendezvous |
| `provider-options.mjs` | Opaque binding option validation and bridge-only headers |
| `plugin-core.mjs` | Public `ctx` setup/cleanup: provider transform, session hooks, RPC, integration/storage |
| `bridge.mjs` | 127.0.0.1 loopback `POST /v1/responses` bridge |
| `core-client.mjs` | Scoped-capability client for `/api/v3/opencode-managed/plugin/*` |
| `accounts.mjs` | `listAccounts` / `identifyAccounts` safe catalog actions |
| `turn.mjs` | Prompt/context turn freeze, Core claim, frozen credential snapshot, history projection |
| `observer.mjs` | Conditional D8 send→response→assistant evidence |
| `ledger.mjs` | Private 0700/0600 atomic provenance ledger |
| `rendezvous.mjs` | Private 0600 atomic bridge rendezvous |
| `cap-file.mjs` | Native-private capability file reader |
| `profiles.mjs`, `portable.mjs`, `provenance.mjs` | Method policy, plaintext projection, per-assistant provenance |

### Native capability file (read-only here)

Written only by Native, exactly:

```json
{
  "version": 1,
  "scope_id": "<32-hex>",
  "instance_id": "<text>",
  "location": "<absolute canonical path>",
  "epoch": "<canonical decimal>",
  "core_url": "http://127.0.0.1:<port>",
  "capability": "<scoped capability>",
  "expires_at": "<RFC3339 UTC>"
}
```

The plugin rejects a symlink, non-regular file, wrong owner/mode, wrong scope,
non-loopback URL, invalid capability or expiry. The capability is sent only as
`Authorization: Bearer <capability>` on the managed plugin routes; the control
token is never read or sent.

### Last setup attempt
The compatibility gate is a provisional tested pin: setup succeeds only when
`ctx.app.version` is exactly the stable `2.4.2` release. Every absent, empty,
non-string, `unknown`, prerelease, patch-range or other reported value is
refused with the static `opencode_version_unsupported` code before reading the
capability, starting the bridge, contacting Core or registering anything. On
macOS with Bun FFI, the plugin records only `opencode_version_unsupported` as
an extended attribute on the verified non-secret Native `binding.json`. It
opens the canonical private root without following symlinks, matches the exact
binding, and changes only that attribute on the verified descriptor. It never
stores the reported version or error text, and never creates a status file.
Native displays the refusal as the last setup attempt only while that binding
is configured and has no live bridge. A supported setup clears the attribute;
scope cleanup removes the binding and its attribute. If the marker cannot be
recorded, setup still refuses the unsupported host.

### Plugin options (Native `plugins[].options`)

```json
{
  "pairing_root": "<absolute 0700 path>",
  "capability_file": "<absolute 0600 path>",
  "scope_id": "<32-hex>",
  "instance_id": "<text>",
  "location": "<absolute canonical path>",
  "epoch": "<canonical decimal>"
}
```

Startup reads the already-approved scope/capability. The plugin does not
request a new epoch, does not activate a global service and does not require the
plugin to be online before Native pairs.

### Provider settings (Native `providers.modelrouter-managed`)

```json
{
  "capabilityFile": "<absolute 0600 path>",
  "pairingRoot": "<absolute 0700 path>",
  "scope": {
    "scope_id": "<32-hex>",
    "instance_id": "<text>",
    "location": "<absolute canonical path>",
    "epoch": "<canonical decimal>"
  },
  "include": []
}
```

Provider/model: `modelrouter-managed/modelresponses`. Provider package:
`file://.../opencode-managed-switch/managed-provider.mjs`.

The compiled 2.4.2 host exposes `effect` and `effect/*`, but not `@opencode/ai`
or `@opencode/schema`. The local companion bundles only the AI/Schema code used
by this provider, keeps host Effect external, and does not contain the plugin or
its binding registry. The plugin and provider still use the same local
`registry.mjs`. There is no runtime install or download.

The file provider is loaded lazily by the 2.4.2 model resolver, while the
plugin's separate setup performs the version gate. The provider therefore
requires an in-process admission record that this exact scope, capability file
and pairing root completed setup and published the matching PID, bridge epoch
and port. This record is memory-only; a failed setup does not publish it, and
cleanup withdraws only its own generation. Native configuration, another
scope's setup or a stale file cannot create an admission. The fixed 2.4.2
runner awaits plugin activation before resolving a session model, so a live
managed request sees the record; an independently loaded provider after a
refused/failed/disposed setup fails closed before reading the private
capability or rendezvous. This admission is the provisional pin's runtime
gate, not a claim that the official binary or GUI has passed acceptance.

From the repository root, verify the provider module graph, provenance and
license offline (the Tauri build runs the same check):

```sh
bun --config=apps/gui/bunfig.toml scripts/build-managed-provider-ai.mjs --verify
```

To regenerate, omit `--verify` and use Bun 1.4.2. Regeneration fetches the two
pinned npm tarballs and checks their integrity before bundling; it is not a
release-build step.

### Rendezvous (written here, verified by Native)

Atomic 0600 `rendezvous.json` under the pairing root, published after all hooks
and registrations are ready and removed before asynchronous teardown, exactly:

```json
{
  "version": 1,
  "scope_id": "<32-hex>",
  "instance_id": "<text>",
  "location": "<absolute canonical path>",
  "pairing_epoch": "<canonical decimal>",
  "bridge_epoch": "<43-char base64url>",
  "pid": 12345,
  "process_start_sec": 123,
  "process_start_usec": 456,
  "expires_at": "<RFC3339 UTC>",
  "port": 19001,
  "rpc_key": "<43-char base64url>"
}
```

`rpc_key` is an independent secret, never the Core capability or a bearer. On
macOS the plugin uses `bun:ffi` `proc_pidinfo` for the exact process start
identity; Node has no production fallback (a fabricated `usec=0` is never
written). If exact identity is unavailable, the plugin skips the rendezvous and
does not admit the listener for provider or Native use. Native
verifies file owner/mode/no-symlink and that the PID/start identity owns the
listening port.

The private native RPC is implemented on the same loopback bridge:

```text
POST http://127.0.0.1:<port>/v1/modelrouter-managed/rpc
content-type: application/json
x-modelrouter-managed-version: 1
x-modelrouter-managed-nonce: <22-char base64url>
x-modelrouter-managed-mac: <43-char base64url>
```

Bodies are exactly `{version:1,action:"listAccounts",payload:{}}` or
`{version:1,action:"identifyAccounts",payload:{connection_refs:[...]}}`.
Canonical bytes are `u32_be(utf8_len)||utf8_bytes` per field in the fixed
request/response order; the response appends the decimal HTTP status. The MAC
is HMAC-SHA256 with the base64url-decoded `rpc_key`, base64url-no-pad. Request
nonces are single-use in a bounded TTL. The shared fixture
`tests/fixtures/managed-switch-rpc.json` is compared byte-for-byte for body
hashes, canonical hex, request MACs and response MACs. The HTTP actions call the
same account functions as `ctx.rpc.register`; `listAccounts` resolves nothing
and `identifyAccounts` resolves only the selected opaque refs. Only the safe
catalog crosses.

## Runtime behavior

- The provider route is explicit, loopback HTTP, `Auth.none`, Responses
  protocol, `store:false`, `include:[]`, `supportsPromptCacheKey:false`.
- `ctx.provider.transform` returns the real disposable registration. Cleanup
  disposes it; no harness pre-install and no global activation.
- `ctx.rpc.register` exposes `listAccounts({})` and
  `identifyAccounts({connection_refs})`. `listAccounts` never resolves or
  refreshes; `identifyAccounts` resolves only the selected opaque refs and
  publishes the safe catalog with a Core epoch/catalog-revision CAS.
- Connection refs are opaque hashes of scope + native connection ID. A label is
  never used to re-bind; a removed/lost mapping invalidates the ref.
- The prompt hook only records the public message ID and delivery. The first
  real primary `session.context` confirms the delivered/steer root, reads the
  Core pending `selection_revision`, claims it atomically (bounded
  `selection_conflict` re-read), and freezes the resolved credential once.
  Later tool steps reuse the original claim and credential snapshot; they never
  read a newer pending selection or re-resolve the account.
- The context hook writes only `{handle, epoch}` into request provider options.
  The provider resolves the handle through the in-process private registry and
  adds bridge-only bearer/scope/binding/request headers. No trusted target or
  token is read from caller options.
- After the actual claim and credential snapshot, the context hook rebuilds a
  plaintext copy of the raw canonical history for that frozen target and records
  its raw/projection digests on the private binding. The provider accepts only
  LLM input that matches the projection digest exactly; a caller cannot supply
  or override the proof through provider options. See "History projection".
- The bridge checks closing/cap/scope/epoch/binding/hooks/session/request before
  any permit request or upstream work. Subscription sends go only to the two
  canonical OpenAI origins. A tool continuation uses the same frozen profile; a
  changed or expired snapshot fails explicitly.
- A subscription send calls Core `send-permits` for its own request ID before
  any direct fetch. It accepts only `subscription_lease` with the exact
  `binding_id`/`request_id` and a live `permission_valid_until`; that lease is
  metadata authorization only. It is never sent to the subscription origin and
  is never Router data-edge authentication. The frozen OpenCode access token is
  still sent directly to the canonical subscription origin.
- API targets use the Core send-permit response exactly: the full
  `data_endpoint` URL, one `Authorization: Bearer <receipt>`, JSON content type,
  and the Responses body. The bridge never appends `/v1`, never uses the scoped
  capability/control bearer/strict handle/API key, and never falls back to Chat
  or the legacy strict edge. The permit URL must be exactly
  `http://127.0.0.1:<port>/v1/responses` with no query, trailing slash,
  credentials or fragment; a non-Responses path is refused. The exact paired
  data port is not present in the current native capability file, so the plugin
  validates loopback origin plus the known Responses path and trusts the
  scoped Core permit for the origin. That exact-port gap is a known trial/open
  question, not a claim that the data origin is fully pinned; this resource does
  not add a capability-file field or a cross-Native design for it.
- The API request is `POST`, no `Origin` header, `redirect: error`, and only the
  single-use receipt bearer. A 200 JSON/SSE response is relayed; 400/401/410/
  429/503 are returned as the actual error and the binding is sealed. The
  receipt is never retried or reused.
- `send-permits` is requested for every subscription and API send with a fresh
  request ID. The response is not cached across sends and is never reused for a
  retry. A subscription lease is checked then discarded; an API receipt is used
  once by the data edge. Core failure, timeout, revocation, expiry, a mismatched
  kind/binding/request, or a malformed lease refuses the send before any
  upstream request.
- The inbound request abort signal is linked with the bridge-close controller
  and passed to both the Core permit request and the one upstream fetch. Before
  dispatch the bridge synchronously re-checks that the request is not aborted,
  the bridge is open, the observer is not blocked, and the binding/request/intent
  are still current. An abort while the permit is pending performs no upstream
  fetch. An abort after dispatch is best-effort and is not a zero-byte
  guarantee; the single attempt is never retried with a new request ID.
- Cleanup disables hooks, seals/releases this scope's bindings, aborts inflight
  requests, closes the bridge, disposes provider/hook/RPC registrations, removes
  only its own rendezvous, and clears the private registry.

## D7 credential generation identity

`credentialIdentity` now includes a private generation fingerprint derived from
the actual access+refresh values. The 2.4.x contract has no trusted stable
account ID for token-sharing, and the Codex account ID is decoded from an
unverified JWT claim; a connection ref/label alone cannot distinguish a refresh
or a replaced account. Any change to the grant changes the identity digest, so
old bound history is no longer replayed natively. The fingerprint is a SHA-256
digest, never the raw token, and is only hashed into the private provenance
identity digest. A new root after a legal refresh is rebuilt from complete
plaintext and tool context; it is not blocked. The same applies to a replaced
account or a model/backend change.

## History projection

Approved behavior: switching accounts must not fail because the previous
account's provider state cannot be replayed. After the real Core claim and
credential resolution, the plugin builds a copy of the raw canonical history
for the new frozen target and assigns that copy to the request context. The
host's persisted history is not edited, deleted, summarized or moved to a new
session.

`portable.mjs`'s `projectHistory` is a clone-on-write materializer:

- user, assistant and tool plaintext, role/part order, tool names, inputs,
  results and call/result pairing are preserved. A canonical tool part `id`
  becomes the wire `call_id` and is kept exactly.
- `providerMetadata`, `native`, cache lineage, namespaces and item IDs are
  backend state and are stripped from materialized messages. Old ciphertext,
  server item references and response IDs are never sent to another account.
- every non-empty reasoning/summary plaintext is converted, in its original
  position, to an ordinary assistant text part with the exact wrapper
  `【历史 reasoning/summary（原文）】\n{verbatim}\n【历史 reasoning/summary 结束】`.
  The text is never trimmed, summarized or paraphrased. A reasoning part with
  no plaintext is ciphertext-only and is omitted; it is never decrypted or
  invented.
- unknown content parts, media, compaction, provider-executed/hosted tool
  references, custom tool results with non-text content and genuinely
  opaque-only content fail explicitly with `context_unavailable`; visible
  content is never silently dropped. On materialized messages,
  reasoning-effort updates and unknown fields that are only backend metadata
  are dropped wholesale, so local plaintext is not misclassified as lost.

Native provider state is retained only per assistant message ID that a
validated provenance record proves belongs to the actual frozen target (same
account, model and backend). Ownership comes from the record's real `messageIDs`; the
record's prefix digest is only a tamper/raw-history consistency check, not
ownership of the whole prefix. A missing, malformed, stale or different-target
record only loses native reuse for its own assistant messages; the complete
plaintext is still available. Assistants after the current human root are
different: if they carry provider state and no matching proof, the request fails
closed (`current_root_proof_missing`). That keeps the D8 actual-send boundary
intact.

The context hook stores the raw-history digest, the projected-context digest,
the frozen target identity and the trusted assistant IDs on the private binding.
`provider-core` accepts only LLM input whose canonical digest equals that
projection, and only allows provider-native state on the trusted assistant IDs.
The observer continues to close actual request/response/assistant proof against
the raw canonical context and the public persisted Info; it records independent
raw-history, projected-context and bridge-wire digests. A new provenance record
names only the assistant IDs produced by that actual response.

API targets never replay provider-native state: their projection materializes
it to Core-supported plaintext and tool context (no phase or encrypted
reasoning items), without changing the account, the Core permit or the send
permission. A genuinely unrepresentable API history still fails
`context_unavailable`.

## D2/D8 provenance

The private ledger stores one 0600 record per closed step under a 0700
directory. Records contain only public identifiers and the identity digest;
they never contain a token, account/client/scope value or raw provider metadata.
`createProvenanceRecord` requires the real frozen target, real assistant message
IDs and the canonical prefix digest. The digest covers the raw prefix and is a
tamper/consistency check; the assistant IDs are the ownership set.

Reads are per-record isolated for reuse eligibility: one damaged, unreadable,
wrong-mode or wrong-owner entry only loses its own record's native-reuse
eligibility; other valid records in the same private directory are still read.
The strict `read()` default still fails closed on the first damaged entry, and
the private root (owner/mode/no symlink), file-name enumeration and aggregate
size bounds always fail closed. A skipped entry is never deleted or rewritten.
Isolation never turns an unreadable or missing current-root proof into trust: a
current-root assistant with provider state and no validated matching record
still fails `current_root_proof_missing`, and a single valid record only
authorizes its own `messageIDs`.

Projected tool input/result/metadata are cloned as JSON with own data
properties, so a legitimate `__proto__` (or `constructor`/`prototype`) business
key survives unchanged without touching `Object.prototype`. Canonical digests
cover those keys like any other JSON key, so changing them invalidates the
recorded proof.

The observer implements only the approved conditional MVP:

- one owner/epoch, one long-lived public event subscription ready before
  execution, one unclosed primary request per session;
- a delivered/steer prompt confirms the execution root in the first primary
  context; multi-root batches, unknown steer/retry associations and missing
  delivered evidence fail closed;
- every primary send persists a bounded `ctx.storage` KV intent before the
  request, freezing the actual target identity, credential generation, root,
  binding/selection revision, epoch, request ID, and the binding's raw-history
  and projected-context digests;
- the 2.4.x `session.step.ended` payload has no content field. The
  observer uses only its real `assistantMessageID`, then reads the exact
  committed assistant Info through public `ctx.session.context` after the
  durable commit. The bridge's validated request digest, actual complete SSE
  response digest, that persisted assistant ID/content/native and the canonical
  context must all agree before the step closes;
- the Info `native` projection preserves `itemId`, message phase presence (a
  legal `null` is kept distinct from absent) and `reasoningEncryptedContent`
  (ciphertext or a legal `null`). It never substitutes event content or a
  synthetic message;
- the next primary context waits for the prior intent's verified public step
  before the existing persisted-Info/canonical-prefix/KV closure. The wait is
  event-driven (no polling), bounded to 2 seconds, and canceled by execution
  failure/interruption, observer loss or cleanup. It runs outside the event
  consumer and before turn binding or provider lowering; timeout/ambiguity/KV
  failure permanently blocks the session, never frees a send slot;
- `title`, `generate` and `compaction` requests never consume the primary slot;
  the managed provider rejects auxiliary kinds explicitly;
- a recovered/open intent, KV failure, cross-epoch intent, missing/duplicated
  persisted assistant ID, context read failure, out-of-order/unknown match or
  missing observer blocks the session; there is no retry or recovery guess;
- recovery is bounded to 4 pages / 1024 intents. If the cursor is still present
  after that bound, is malformed or repeated, or the scan fails, setup fails
  closed before provider/hook/RPC registration and the observer globally blocks
  sends; a partial scan is never treated as success. This is a conservative MVP
  availability limit: more than 1024 private intent records make the plugin
  unavailable until the private store is repaired or cleared. There is no
  automatic deletion, migration or guess;
- `responseID` may be absent, but the request digest, full response digest,
  real assistant IDs, persisted Info content/native, prefix hash and frozen
  target/credential generation are required. A prefix hash alone is not used as
  send association;
- API targets close their intent without writing a subscription provenance
  record. Their history is projected to plaintext and tool context on every
  request; provider-native state is never replayed to the API Router.

If the public API cannot prove a unique root/response/assistant chain for a
binding, that path fails closed and is reported as BLOCKED; no narrow facade or
private service is used to fake a green result. The private synthetic FullHost
matrix is in `tests/integration/managed_switch`; its evidence is distinct from
real OAuth, official-binary or physical GUI acceptance.

## Verification

```sh
node --check *.mjs
node --test *.test.mjs
bun test            # current package has no third-party dependencies
```

Unit tests use synthetic loopback HTTP, private temporary HOME/state roots and
no real provider credential. They do not prove the official binary loader,
real OAuth refresh, GUI→Core subscription closure, full Host ordering, native
MAC handoff, notarization or release packaging.
