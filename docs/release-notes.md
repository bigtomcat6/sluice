# Sluice — release notes (0.1.0 preview)

## Sluice rename and manual upgrade (source only)

- This source targets the Sluice application identity: `Sluice.app`,
  `local.sluice.gui`, and the `sluice` Core executable. Installing or upgrading
  an existing installation is a manual scripted handoff to be delivered
  separately. Do not cross identities through the old repository's updater or
  release channel; this repository is not a release source for the old
  repository.
- Existing `LocalLLMRouter` data and pre-rename OpenCode provider entries remain
  readable through the existing compatibility paths. This change does not add
  automatic `ModelRouter` directory migration, automatic OpenCode migration, or
  a new login item.

## Routing policy v5, capabilities v3 and four attempts (source only)

This section describes the source in this checkout. Nothing here is installed,
packaged, signed, notarized, migrated into real user state or accepted on a real
device. Every required offline gate for this source passed on the final
uncommitted tree and is recorded separately in the acceptance record linked
below; the optional native TUI packaging step stayed `NOT_RUN`, and the
record's skips/ignored tests are unchanged. This section remains behavior and
migration documentation, not an installation or release claim.

### router.json version 5

- `router.json` is now version 5: each link carries an ordered `route` list of
  `{"provider": id}` or `{"group": id}` cards plus `attempts`, and the document
  adds reusable `schedules` and `groups` (failover groups and rules groups).
  `target_groups`, `links[].target_group`, `links[].failover` and
  `links[].providers` are version 1-4 legacy shapes.
- On Core startup, after database migration and interrupted-request recovery,
  versions 1-4 convert automatically. Core first writes a content-digested
  backup
  (`router.json.vN-<sha256-prefix>.bak`), validates the converted document,
  atomically replaces `router.json`, and then writes the conversion report
  `router-v5-conversion.json` next to it. Conversion never creates, converts or
  drops a pin; pins live in the database, not in the document.
- Every target group becomes a rules group, including a group no route
  references. The report lists each converted route list and attempt bound, the
  target-group member list the v5 groups no longer carry, disabled failover
  candidates that were not merged, and schedules merged from equivalent group
  rules. The GUI shows it once per report text and offers “查看转换说明”.
- A version 5 document is left untouched on startup. Older cores reject version
  5; the current Core also rejects legacy fields inside version 5. There is no
  down-conversion: rollback requires the matching whole stopped-state backup.

### Database migrations 009 and 010 are one-way

- Migration 009 adds `route_pins`, widens `request_records.attempt_count` to
  0-4 and its skip JSON to 16 items/4096 bytes, and rebuilds the
  `request_attempts` leaf table so attempt numbers 1-4 are storable. Migration
  010 widens `usage_calendar_units` ordinals to 0-3 so up to four dispatch units
  can be archived. Migrations 001-008 stay frozen.
- Both run forward only. An older binary refuses a newer database with
  `store_schema_too_new` (`CodeSchemaTooNew`) instead of guessing, so upgrading
  the database is effectively one-way. Stop Core and back up the complete
  config/state installation, including `router.json` and SQLite state, before
  the first launch of this build; a failed or mistaken upgrade is recovered only
  from that backup and the matching older binary.
- The calendar archive keeps at most 50,000 filter groups and four units per
  group, so its bounded worst case is 200,000 units. Raw history/export keep
  their existing 14-day / 50,000-terminal policy.

### capabilities version 3 and deliberate GUI incompatibility

- `GET /api/v3/failover/capabilities` keeps its path but now advertises feature
  version 3 (not control API v3): exactly `version:3`, `max_attempts:4`,
  `default_attempts:2` and the same ascending unique 108-status set 400, 401,
  402, 403, 404, 408, 422, 429 and 500-599. Version 1 and 2 shapes remain in
  the schema for legacy clients; the current endpoint emits v3, not a
  negotiated older response.
- Only a route-capability-verified GUI may edit the attempt bound or pin. Old
  GUIs that accept only capabilities v1/v2 reject v3 and refuse those writes.
  This is a deliberate safe incompatibility, not transparent compatibility;
  Core routing never depends on a GUI decoding the capability.
- Each route's `attempts` is 1-4 and new version 5 routes default to 2. The
  frozen candidate order starts at the continuation's bound provider or the
  current primary (a pin may override it) and then follows the deduplicated
  plan, filtered to the frozen public model. Cooling or recovery-busy providers
  are skipped without consuming an attempt (at most 16 recorded skips per
  request). When every candidate is skipped, `attempts>=2` returns 503 with
  Retry-After, while `attempts=1` sends once to the start point without the
  health gate. Ordinary 400/422, trusted request/content/context vetoes,
  transport/read failures, cancellation, committed responses and HTTP 200
  envelope/stream failures never move.

### New and changed control endpoints

- `POST /api/v3/routing/preview` replaces `POST /api/v3/target-groups/preview`.
  It is pure and read-only: one RFC3339 instant with an offset, a draft
  `schedules`/`groups`/`links` overlay (providers always come from saved
  configuration), and one subject (`route` with optional draft `pin`, `group` or
  `schedule`). Requests are at most 256 KiB and responses at most 64 KiB.
- `POST /api/v3/endpoints/{id}/selection` pins the named provider and accepts an
  optional `config_revision`; a stale revision returns 409
  `config_revision_conflict` without writing. `DELETE` on the same path with an
  empty body restores list order. Both keep `changed`/`generation` as
  actual-provider-change facts and return `pin` (`provider`, `pinned_at`,
  `expires_at` or `null`). A pin does not create a configuration revision.
- `GET /api/v3/usage/provider-recency` is an exact authenticated read with no
  body or query, at most 4096 items and 256 KiB. It returns
  `oldest_record_at` and `{model, provider, last_used_at}` rows; the GUI orders
  model-provider pickers by it and keeps unknown/missing distinct from zero.
- Config GET returns the v5 shape and a read-only `conversion` report;
  PUT writes the v5 configuration, and legacy keys are refused with 409
  `config_upgrade_required`. Snapshots replace
  the old `target_group` summary with `selections[].routing` (`plan`,
  `attempts`,
  `pin`, `primary`, `unavailable`, `next_change`, `schedule_errors`), within the
  unchanged 512 KiB bound.
- History, usage and the calendar all accept up to four attempts. History detail
  shows at most four attempts and 16 cooling skips; usage aggregates count
  attempts plus attempt-free legacy rows once, and parent counts stay logical.
  Unknown accumulated usage remains null.

The Task 18 acceptance record (full gates, leftover-name classification,
capacity measurement and real-App scope) is
[the acceptance record](evidence/2026-11-05-routing-policy.md). It records the
2026-11-11 offline gate results on the final uncommitted source, the complete
134-line leftover classification and both capacity measurements. Real App
acceptance remains `NOT_RUN`, pending explicit user approval.

## Upstream failure policy and capabilities v2 (historical; superseded by v3)

This section describes the earlier v2 contract and its source status. The
current Core advertises capabilities version 3 with `max_attempts:4`; see the
new leading section. The v1 and v2 wire shapes remain for older clients, and
the core safety gates below still hold under v3.

Source-only behavior in this checkout. It is not installed, packaged, notarized,
released, or measured against any real vendor; the current validation is offline
synthetic fixtures only.

- `/api/v3/failover/capabilities` advertises feature version2 (not control API
  v2) with max_attempts2 and the exact ascending unique 108-status set 400, 401,
  402, 403, 404, 408, 422, 429 and 500–599. Version1 remains the exact four-status
  contract for existing consumers.
- Only an explicitly enabled policy can take a second, different-provider attempt
  with the same frozen public model; under v2, default requests still dispatch
  once. (Under v5 every route carries its own `attempts`; newly created routes
  default to 2, and converted legacy routes keep one unless failover was
  enabled.) A
  complete bounded non-2xx rejection is required. Ordinary 400/422 and trusted
  request/content/context vetoes never replay; transport, cancellation, commit,
  HTTP200 envelope/stream failure and local safety exits never replay.
- Existing enabled policies apply the v2 matrix after a Core upgrade. Missing or
  disabled policies remain single-dispatch and are not enabled implicitly. No new
  policy schema version, database migration, feature flag, control endpoint or
  public field is added.
- New GUI builds accept exact v1 and v2; old GUI builds safely reject v2. This is
  a deliberate safe incompatibility, not transparent compatibility. Core routing
  does not depend on a GUI decoding the capability.
- Health/cooling/owners are memory-only and clear on restart; durable attempts and
  cooling skips remain audit metadata and are never replayed. T30/R/candidate-C60/
  credential-R/A300 duration evidence uses controllable test clocks, not a real
  300-second wall-clock wait.
- Production vendor global-scope rules remain empty. A300 and credential-scope R
  are proven by framework fixtures only; this is not a claim about any real vendor.
  No quota polling, background probe, account pool, permanent ban, exponential
  backoff or Magpie transport/replan was adopted.
- Upstream rejection messages now use the shared fixed safe templates for the
  default single-dispatch path too (provider prefix plus real status/class), not
  raw bounded upstream text. See the approved specification §10.2.

Current focused evidence is recorded in
[the 2026-11-04 upstream failure policy evidence](evidence/2026-11-04-upstream-failure-policy.md).
That evidence records the current status: source implemented, independently
code-reviewed and committed for landing, with full `verify race` and `verify
integration`, GUI check/build, root TypeScript and native Rust passing on the
tested commit, but the full `verify fast` entry **mixed at one source SHA** (exit
0, then exit 1 in the untouched `internal/supervisor` timing tests); two
low-load retest windows timed out without starting Go. On 2026-11-06 the user
explicitly accepted that unresolved fast risk for PR preparation. The PR had not
been created and GitHub CI had not run when this was written; merge remains the
user's decision. This is not a full validation pass, a shared-supervisor-baseline
proof, a release, installation or whole-product acceptance claim, and no
`DATA RACE`-free result is treated as a pass. Historical package, installation or
paid-provider results do not apply to this source.

## Privacy masking (unreleased)

Adds opt-in local masking rules and the pinned local Privacy Filter model,
per-session known-value detection, ordinary/SSE/tool-argument restoration, and
GUI settings, preview and masking records. The total switch is disabled by
default; model acquisition and activation remain explicit. Existing controlled
failover prepares each actual target's final body under one frozen privacy
policy; privacy failures do not add retry eligibility. Privacy record detail and
counts describe the final prepared attempt, while durable attempt metadata owns
all routing attempts.

The [main-integration report](evidence/privacy-masking/2026-10-30-main-integration.md)
records current-source validation and limitations. Earlier fixed-model tests
improved the original 20 variants and eight history units, but another plain
sentence still missed its expected person. The known-value index now allocates
state pages on demand: shared-prefix explicit arrays fell from about 1.61 GB to
29.75 MB in the same synthetic fixture; disjoint near-64-MiB history still reached
2.11 GB sampled worker RSS. These are bounded samples, not general accuracy or
whole-application memory guarantees. Further index optimization is deferred.

The [2026-10-29 report](evidence/privacy-masking/2026-10-29-actual-acceptance.md)
keeps its original source/run results. Later model/resource/native results also
belong to their named source; they are not a native rerun on the integrated
source. No notarization, package release, active installation or real-account
acceptance follows from this integration.

## C6 model-based routes (unreleased)

Breaking change: OpenCode now uses a single `local-router` provider at
`http://<data_addr>/v1`, with one `local-router/<link>` model per saved link.
Chats select the link by JSON `model`; old prefixed URLs are 404, and `router`
is no longer a special model. `/v1/models` lists links in configuration order.
Integration prints model keys/names without `id` overrides and only references
the data-token file. Re-copy the fragment after adding/deleting links.
Session identity, database schema/history, upstream model replacement, and API v3
are unchanged; v3 snapshots no longer contain `path_prefix`. The GUI still calls
these entries “链接”; the separate C7 redesign is not included.
Existing OpenCode configurations are not automatically migrated or edited.

## Historical upstream hot-switch source

Only new TOML schema 2 is accepted: provider-owned models/limits, explicit
credential references, and endpoints with upstreams/default. Init now emits a
minimal valid example, not V1; both repository examples use the new format.
No key value is needed for config check. No old configuration is auto-converted.

`provider list` / `endpoint list` inspect TOML, never DB or running selections;
model/offering/show/source commands are no longer public. Integrate only prints
`local-router-<endpoint>/router` fragments with absolute data-token references,
per-endpoint minimum limits and no generated variants. Use persists current
selection on running Core; status reads its final control API 2 snapshot through
the address-only projection even with invalid unactivated routing edits.

Active turns/tool loops finish on their old provider; new turns follow current
selection. Configuration edits require restart. Models are user declarations,
not discovery/inference. There is no automatic retry, fallback or cache guarantee.
Fourteen-day cleanup is retention (in-flight request records excluded), not routing TTL.
TUI remains read-only. Unknown usage is never fabricated as zero.

Doctor offline explicitly checks paths/permissions and resolves provider key
references, with provider/original-reference/readable safe failures but no key
contents, network or state mutation. Opt-in live doctor supports provider filtering,
uses each provider's sorted-first declared model and the common assembler/preparer,
one application attempt, 30 seconds, 64 KiB, no redirects/retries. Missing credentials
cause zero attempts; live errors exit 4 without printing raw responses.

Static snapshot representability (loaded facts plus bounded dynamic lists) is
checked within 512 KiB before listening. Complete oversized retained historical
provider-day stats yield durable `data_state=unavailable`; that observational
failure alone does not change `ready`. Upgrade Core/CLI/TUI together; earlier
API-2 wire shapes and historical package acceptance are not this source's evidence.

L1 commandcode, L2 commandcode2, L3 opencode-go and L4 real OpenCode switching
remain **NOT_RUN**, each requiring individual real-account/cost authorization.
Task 10 verification uses synthetic temp paths/env and fake RoundTrippers only;
no publication, provider call, user service or real account action is implied.

## Historical configured-endpoints worktree (not current source acceptance)

TOML V2 adds independently configured URL Endpoints using `model="router"`,
generic OpenAI-compatible Chat Completions, explicit tools/stream declarations,
durable per-Endpoint session pinning, and source-aware read-only API2/CLI/TUI.
V1 routing remains supported; init still emits V1. Apply edits by restart.
Upgrade Core/CLI/TUI together (control API2); DB003 cannot directly downgrade,
while package/native-inventory schema stays 1. Back up a fully stopped installation
before upgrade; old schema002 binaries refuse003. Restore a matching old backup
only with explicit authorization, accepting loss of post-backup records.

This is an **uncommitted dirty candidate based on d5fe3fe**, not a release or
old-main capability. T0–T17 independent task reviews and T17 required fresh/native
Mac archive tests passed; final whole-source independent reviewer/tester and user
acceptance remain **PENDING**. Exact current source/artifact binding, skips,
failure history and rulings are in [validation](evidence/config-driven-endpoints/validation.md)
and [handoff](evidence/config-driven-endpoints/final-handoff.md). Synthetic tool
cycles are not actual OpenCode/SDK version, live-provider or publication guarantees.
Native Linux/Windows, pwsh, real Harness and paid tests remain NOT_RUN. No native
Anthropic/Responses/multimodal, arbitrary headers/query-auth, hot reload, CRUD,
secret backend or automatic fallback has been added.

## Historical D24 0.1.0 preview notes (preserved below; not V2 evidence)

Status: **bounded native preview** for the current D24 Product Candidate
`C = 171e34b1cd49f8283fa02cdad44920bd5b050926` (version `0.1.0`). The three
native preview packages passed release-packages run `36688454665`,
but none was published, signed or notarized. This is not a Release Candidate,
released artifact, or production-ready build. The historical package evidence
is not included in this repository.

A release candidate requires the T18 live cases and the human pilot in
[live-smoke.md](evidence/live-smoke.md) and [pilot.md](evidence/pilot.md) to be
complete. They are not.

The earlier `READY_FOR_T18_AUTHORIZATION` framing for the historical pre-D24
candidate `84d33bbc70ce2214d6af19d8cb3eb53869476a92` is retained as historical
only and is **not** the current candidate.

## 1. What this is

A one-repository, two-process local router. A Go Core (`router`) serves one
OpenAI-compatible model alias, `deepseek-auto`, and routes each new session to
one of two upstreams by a configured UTC peak/off-peak calendar. A separate,
read-only TUI (`router-tui`) observes the Core over a loopback control API. The
first client is OpenCode via a printed custom-provider fragment.

### Implemented scope

- Single local model alias `deepseek-auto` mapped to a per-target model ID.
- Two upstreams: `opencode-go` and `openrouter` (one explicitly configured,
  non-DeepSeek provider host; no automatic fallback, no third provider).
- UTC peak/off-peak new-session selection; existing sessions stay pinned to
  their original target (session pinning, 24h idle expiry).
- Streaming and non-streaming OpenAI chat completions, tool-call deltas,
  reasoning separation, client cancellation.
- `env` credentials or an explicit read-only OpenCode API-key entry; no OAuth.
- Minimal SQLite metadata (bindings, request records, migration version) with
  no prompt/completion/tool/credential content.
- Read-only control API (snapshot + SSE) and three TUI views
  (Overview / Sessions / Settings).
- CLI: `init`, `serve`, `status`, `doctor`, `config check`,
  `integrate opencode --print`, `version`.
- Runtime-free packaged binaries for the three natively tested targets below.

### Safety invariants (fixed)

- At most **one** application-layer upstream dispatch per inbound model request.
- **No** automatic retry and **no** cross-upstream fallback, even before the
  first byte. OpenCode's own retries are separate inbound requests.
- No replay of completed work; an interrupted request is recovered as an
  explicit unknown state, never re-sent.
- Upstream credentials never reach the client, another target, the TUI or logs;
  the TUI talks only to the control API.
- Loopback-only listeners, distinct data/control tokens, Host/Origin checks,
  no redirect following.
- Usage is nullable; missing or partial usage displays as unknown, never zero.

## 2. Actual verification

Results below are for the current candidate `C`. The native package rows are the
downloaded archives from run `36688454665`; the H4 Windows console/Job oracles
are **separate** evidence from the same-`C` push verify run `36687339392` and are
not part of the package workflow.

| Layer | Evidence | Result |
|---|---|---|
| Offline unit/integration | `go test ./...`, race, fake-upstream fault/security matrix (T16) | PASS on the dev host |
| Offline CLI/TUI | locked Bun 1.3.14 TUI suite (192 pass / 0 fail); scoped TypeScript | PASS |
| macOS arm64 package | Final downloaded archive, native Core + TUI PTY stripped-runtime smoke; plus a local offline quickstart drill | PASS |
| Linux amd64 glibc native | Provisional and rewritten final archive, native Core + TUI PTY stripped-runtime smoke | PASS |
| Windows amd64 native | Provisional and rewritten final ZIP, private-console product frame/restoration, authenticated data/control and clean Core shutdown | PASS |
| Windows H4 console/Job | Same-`C` push verify run `36687339392` (not the package workflow) | PASS |
| Live OpenRouter / `reasoning_details` | No safe runtime credential | NOT_RUN |
| T18 end-to-end live cases | No new live authorization | NOT_RUN |
| Human pilot | Not performed | PENDING_USER |

The package is **runtime-free**: the extracted `router` and `router-tui` run
without a user-installed Bun or Node, and the stripped-runtime smoke proves the
binaries resolve with a minimal PATH. This is **not** a claim that no tools are
needed to build or verify from source: source verification/build requires the
pinned toolchain (Go `1.25.0`, Bun `1.3.14`, OpenTUI `0.5.11`). Both statements
are true and must not be read as contradictory.

## 3. Current `C` platform gate table

| Target | Channel | Maturity | Native status | Notes |
|---|---|---|---|---|
| macOS arm64 | primary | PASS | **PASS** on `macOS 14.8.9 (Build 23J631)` | only tested matrix version; unsigned/unnotarized |
| Linux amd64 glibc | preview | PASS | **PASS** on `Ubuntu 24.04.5 LTS` / glibc 2.39 | musl never produced |
| Windows amd64 | preview | PASS | **PASS** on `Windows Server 2025 Datacenter 10.0.26100` | full final ZIP frame/restoration PASS |

The platform gate table above summarizes the current `C` archive hashes and
exact tested OSes. The detailed historical package evidence is not included in
this repository; it also covered the retained `84d33bb` candidate. The former
local macOS SHA-256
`ff2c9bee36193ff619086e99d0fb6918c1d74eb8b87d29fc60042a0267e69415` is
`SUPERSEDED_LOCAL_EVIDENCE`; failed workflow `35694155630` is
`SUPERSEDED_FAILED_PACKAGE_RUN` and was not rerun or reused.

## 4. Cost semantics

- **Go usage is an equivalent estimate, not new cash spend.** OpenRouter
  inference is **billed spend**. The two are reported in separate columns.
- An OpenRouter spend value that the router cannot observe is **unknown**; it is
  never displayed as `0`. Absence of data is not zero cost.
- The router does not know whether you will exhaust Go quota, so it makes **no
  exact ROI or "automatic saving" claim**.
- Peaking traffic to OpenRouter can protect Go usage but adds metered spend.
- Session pinning fixes the **route**, not the price; a Go session entering peak
  still goes to Go, and actual billing is decided upstream.

## 5. Installation, upgrade, rollback, removal

### Installation (macOS arm64)

```sh
shasum -a 256 local-llm-router-0.1.0-darwin-arm64.tar.gz   # verify the SHA-256
tar -xzf local-llm-router-0.1.0-darwin-arm64.tar.gz
cd local-llm-router-0.1.0-darwin-arm64
./router init
# edit config: set a non-empty OpenRouter provider_slug, keep credentials as references
./router config check
./router doctor            # offline
./router serve             # foreground Core
# second terminal:
ROUTER_CONTROL_URL="http://127.0.0.1:8788" \
ROUTER_CONTROL_TOKEN="$(cat "$HOME/Library/Application Support/LocalLLMRouter/state/control-token")" \
./router-tui
# third step: review and manually merge the printed fragment
./router integrate opencode --print
```

`router integrate opencode --print` only prints; it never edits an OpenCode
file. The fragment references the local data token with OpenCode's literal
`{file:/absolute/path/.../data-token}` substitution, so no token value is
printed. Point only the intended agents at `local-router/deepseek-auto`.

Secrets are references, never values in the config: use
`credential_source = "env"` with `credential_env`, or
`credential_source = "opencode"` with an explicit absolute `credential_file`
and `credential_provider_id`. OAuth is not read, borrowed or refreshed.

### Upgrade

There is **no supported in-place migration from an older product release** in
this initial preview. Before replacing binaries: back up the state directory,
and keep the prior archive so you can roll back. Config edits require a restart;
V1 has no hot reload.

### Rollback

1. Restore your OpenCode configuration backup (or change the agent's model back
   to its previous value). The router never modified OpenCode, so no
   router-driven revert is needed.
2. Stop `router serve` and exit the TUI.
3. If needed, re-extract the prior archive and run the older binaries.

### Removal

- Delete the extracted package directory (binaries, `LICENSE`, `manifest.json`,
  `SHA256SUMS`, `licenses/`).
- Optionally delete retained state: the config file and state directory (which
  hold the metadata database, lock and three local tokens). Delete them only if
  you do not want that metadata.
- There is **no service installer/uninstaller and no auto-start**; nothing was
  installed globally.

Default macOS locations: config `~/Library/Application Support/LocalLLMRouter/config.toml`,
state `~/Library/Application Support/LocalLLMRouter/state`. Use `--config` /
`--state-dir` before the command to override.

## 6. Known limitations and deferred features

- **No** automatic retry, cross-upstream fallback, or circuit breaker.
- **No** hot reload; edit the configuration and restart.
- **No** system service installer/uninstaller, LaunchAgent/systemd/Task
  Scheduler, or package-manager distribution.
- TUI is read-only with no routing controls; Settings shows no credential
  values.
- **No** OAuth/account management, quota engine, dynamic price feed, or
  multi-model routing platform.
- `q` in the TUI never stops Core; stop Core with its own signal.
- macOS artifact is unsigned/unnotarized; a modern terminal (>= 80x24) is
  required.
- Repo-wide strict TypeScript retains one pre-existing M0 probe typing gap and
  is not a product behavior issue.
- Live OpenCode Go, OpenRouter, `reasoning_details` and T18 cases remain
  `NOT_RUN`; the human pilot is `PENDING_USER`.
- No exact post-pilot evaluation (latency, cache change, manual-switch count)
  has been recorded yet.

## 7. Evidence links

- [Release matrix](release-matrix.md) — per-target maturity and evidence.
- [Quickstart](quickstart.md) — canonical CLI usage.
- [M0 compatibility and packaging probe](evidence/m0-compatibility.md)
  (OpenCode Go historical wire: 8 inference / 11 attempts; OpenRouter 0 / USD
  0.00; `reasoning_details` NOT_RUN).
- [Live-smoke acceptance record](evidence/live-smoke.md) — schema, required
  cases (all NOT_RUN), authorization template.
- [Human pilot checklist](evidence/pilot.md) — `PENDING_USER`.
- [Scope baseline](superpowers/specs/2026-09-20-llm-router-mvp-scope.md) and
  [implementation plan](superpowers/plans/2026-09-20-llm-router-mvp-implementation-plan.md).
- Raw sanitized M0 evidence:
  [`evidence/m0/live-upstream-probe.json`](../evidence/m0/live-upstream-probe.json),
  [`evidence/m0/opentui-packaging.json`](../evidence/m0/opentui-packaging.json).

## 8. Not claimed

This artifact is **not** "released", **not** "supported on all platforms", and
**not** a "release candidate". Do not read this file, a workflow definition, or
a cross-compile as a native or live PASS.
