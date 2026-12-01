# Configured endpoints — compatibility boundary

- **TOML schema2** selects the immutable configured graph. Init remains schema1;
  complete manual V2 replacement is required. V1 config, fixed Go/OR profiles,
  schedule, HMAC keys, pinning, prices and recovery retain their original semantics.
- **Control API2** is used by new Core/CLI/TUI in both config modes; only
  `/api/v2/snapshot` and `/api/v2/events`. Upgrade the complete matching version/
  commit application suite; API1/major/build mismatch is incompatible, not empty
  data and not an API1 fallback. dev/none/unknown means unverified development
  identity, not compatible-release proof. Sequence/generations use decimal strings.
- **DB003** appends nullable identity columns; old rows remain legacy/null and
  original001/002 migrations/checksums/provenance are preserved. Mode switching is
  not identity migration. Old latest002 binary refuses003; **no direct downgrade**.
  Fully stop and consistently back up DB/required sidecars/config/installation
  state and secrets before upgrading. Returning to old bytes requires explicit
  matching backup restoration, losing post-backup records; no automatic restore.
- **Build/package/native-inventory schema1** stays1. It is not the control API
  major, TOML schema or DB ledger. The native four-key control selftest report
  checks API2/build/epoch/string tuple while consuming schema1 inventory.
- `--source configured|legacy-shadow` is implemented for list/show inspection;
  flags precede positional IDs. There is **no `--context` flag**. Context is output
  metadata. Top-level help still has old V1 shadow wording/omitted verbs; this
  docs-only task reports that discrepancy without changing runtime source.
- V2 `doctor --live` is **unsupported**, not a paid sweep of Offerings. Ordinary
  V2 doctor/config check/print are offline candidate observations only; printing
  does not activate config or read a token. V1 live gate remains separately
  explicit and was not executed here.

Generic compatibility is limited to the approved text/function-tools Chat
Completions subset, including stream tool fragments and actual DONE. Capability
booleans are declarations (default false), not model discovery/verification.
Missing/partial/invalid usage is unknown and V2 price_revision/estimate are null.
Native Anthropic/Gemini/Responses, images/audio/video, arbitrary upstream headers,
query-auth, OAuth/managed secret backend, hot reload, CRUD, retry/fallback and
Router tool execution are **not supported**.

The client must already provide a valid Harness session header plus Router data
token even for upstream literal-loopback NoAuth. Agent Provider/model choice
selects a distinct baseURL; body model remains router. No agent-name inference,
additional alias entity or extra data listener. Old bindings require their
original enabled declarations unchanged; removed/critical changes are409, not
auto-migration. Exact user workflow is in [quickstart](../../quickstart.md).

T11/T17 synthetic tool cycles validate these routing/wire/history semantics, not
actual installed **OpenCode or AI SDK versions**. None were executed. Only new
darwin/arm64 archive bytes have local native acceptance; Windows/Linux/pwsh/live/
paid/Harness/release remain NOT_RUN. Historical D24's three-platform preview
matrix and Slice1's read-only registry results remain historical and cannot be
promoted to this feature's compatibility guarantee. See [validation](validation.md).
