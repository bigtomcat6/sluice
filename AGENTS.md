# Sluice agent guide

## Public repository: no private provider names (mandatory)

This repository is public. The rules in this section are mandatory. They
override any task, spec, report, transcript, log or habit that says otherwise.

- Never write, commit, push or post the name of a provider that is not a
  preset. This covers source, tests, fixtures, `testdata/conformance`,
  comments, docs, evidence, screenshots, logs and scripts. It also covers
  commit messages, branch names, tags, PR titles, PR bodies, PR and issue
  comments, and release notes.
- A preset is an entry in `internal/catalog/catalog.go` or in
  `KNOWN_SERVICES` in `apps/gui/src/models/provider-catalog.ts`. OpenAI,
  Anthropic, Gemini and Ollama may still be named as protocols.
- These do not count as non-preset provider names and may stay or be added
  when a task needs them:
  - products, official domains, upstream source references, license notices
    and attribution of OpenAI, Anthropic, Google (Gemini) and Ollama, such as
    Codex, ChatGPT, Claude and Vertex;
  - names inside vendored third-party code, and compatibility or recognition
    tables that mirror another product's own list, such as the bundled OpenCode
    companion in `apps/gui/src-tauri/resources/opencode-managed-switch/` and
    the lists in `internal/privacy`;
  - model developer brands used to label models, such as those in
    `apps/gui/src/models/display.ts` and `apps/gui/src/assets/brands/`.

  These exceptions cover only those uses. Do not use them to show which
  services the user routes traffic through, for example in examples,
  fixtures, docs or PR text. When a task removes non-preset content, do not
  rewrite provenance, license notices or attribution to drop a name that one
  of these exceptions allows.
- The ban also covers anything else that identifies a non-preset service or
  the user's own provider setup:
  - user-defined provider IDs and display names;
  - domains and base URLs;
  - API key prefixes;
  - account and workspace IDs;
  - model IDs that carry a service's channel prefix.
- Use generic placeholders instead, such as `relay-a`, `relay-b` and
  `https://relay-a.example/v1`.
- Task specs, reports and live diagnostics may name real providers. Treat
  those names as private context and replace them with placeholders before
  anything reaches the repository.
- A new provider name may enter the repository only as a new preset, or as
  research for a candidate preset, and only when the task names that provider
  explicitly.
- Content that predates this rule does not permit adding more. Do not copy
  names from it. Removing it is a separate decision for the user.
- Before every commit and push:
  1. Read the full diff, the commit messages and the PR text.
  2. Check every provider-like name, ID, domain and URL against the preset
     list.
  3. Remove anything that is not a preset before pushing.
- If a non-preset name has already been pushed or posted, stop and tell the
  user. Do not rewrite history, force-push, or delete refs, releases or
  comments on your own. Cleaning up public history cannot be undone, so it is
  the user's decision.

## Working agreements

- Work in the checkout selected by the task. Inspect `git status --short --branch`
  before editing; preserve unrelated tracked and untracked changes.
- The default PR base is `main`, unless the task names another base. Check the
  current branch and worktree before branching; do not reset or synchronize a
  divergent checkout as incidental cleanup.
- Implement the smallest complete change. Reuse existing code and dependencies;
  avoid speculative abstractions, unrelated refactors, and new dependencies
  without a concrete need.
- Continue within the authorized scope. Ask only when missing information changes
  the outcome or an action needs authorization not already given. Parallelize
  independent reads/checks; keep dependent writes and lifecycle operations ordered.
- Keep progress updates and the final response concise, in the user's language.
  Report the resulting behavior, checks actually run, and material limitations.
- Use conventional commit and PR titles, such as `fix(gui): preserve route selection`.
  A request to edit code or documentation does not itself request a commit, push,
  merge, installation, or release.
- Merging to `main` uses the MergeSpan merge queue (GitHub App `mergespan`).
  Every push to a pull request, whatever its base (`opened`, `synchronize`,
  `reopened`, `ready_for_review`, drafts included), runs the verification
  workflow from `.github/workflows/verify-pr.yml` on the pull request's test
  merge commit; run `gh pr checks <N>` and wait for the required
  `verify / conformance` summary to pass. Never run
  `gh pr merge` or `gh pr merge --auto`. Only label a ready pull request: when
  the head is final and green, add the `queue` label
  (`gh pr edit <N> --add-label queue`); `urgent` moves it to the front. Do not
  sync merely because the branch is behind: MergeSpan builds latest `main` plus
  the pull request on a `mergespan/queue/<N>` branch, runs the same checks
  there, and squash-merges the pull request when they pass. It never pushes to
  the pull request branch. A push to a queued pull request takes it out of the
  queue; add the label back only when the new head is green and final. Watch
  the pull request until its state is `MERGED`
  (`gh pr view <N> --json state,labels`). If MergeSpan removes the label, read
  its newest `mergespan[bot]` comment and the `mergespan` check on the pull
  request: for a failed check, open the linked run, fix the cause, push, wait
  for green, and re-add the label. Do not requeue without changing anything; a
  flaky check is a bug to fix. For a conflict, merge current `main` only to
  resolve it, push, and re-add the label. `@mergespan help` lists the comment
  commands. Agents that have the `mergespan-pr` skill follow it.
- CI gate: `.github/mergespan.toml` requires only `verify / conformance`, the
  summary job in `.github/workflows/verify.yml`. It runs after changed-path
  detection and always runs; skipped tracks are allowed, but a selected job's
  failure, cancellation, or missing result fails the summary closed. The
  bootstrap pull request is still evaluated against the previous required-check
  list: `verify / fast (...)` is unchanged, and a temporary
  `verify / integration (...)` alias passes only when `verify / conformance`
  succeeds. The actual integration job has a distinct display name. Remove the
  alias and restore the old integration name after the new gate is on `main`.
- Changed-path selection: pull requests diff `merge-base(base.sha, head.sha)..head.sha`;
  MergeSpan queue candidates diff `event.before..github.sha`, treating
  `event.before` as the queue-branch base. Both sides of a rename are compared,
  so a rename across Go/Rust boundaries runs both tracks. Any `.go` file outside
  the explicit Rust roots (`crates/`, `.cargo/`, `apps/gui/src-tauri/`) is
  Go-only, including root and `tests/` Go files; root
  `Cargo.toml`/`Cargo.lock`/`rust-toolchain`/
  `rust-toolchain.toml` and non-Go `.cargo/` changes run Rust and skip heavy
  Go, while every `crates/` change, including a deletion or either side of a
  rename, runs both because the Core and its gateway tests link those Rust
  libraries; mixed, shared conformance/config/workflow changes, empty diffs,
  unknown/new paths, and undeterminable diffs run both.
- Workflow exception: every job in this repository runs on GitHub-hosted
  runners. Linux jobs use `ubuntu-24.04`; the only macOS job is the
  `build-macos` producer in `.github/workflows/release-macos.yml`, which uses
  GitHub-hosted `macos-26` (arm64). Do not add `self-hosted` runner labels,
  and do not restore Xcode Cloud as a release path.
  `verify-pr.yml` runs for fork pull requests too, executing their code on
  those ephemeral runners with the read-only token and no repository secrets,
  so keep GitHub workflow approval enabled for all external contributors.
  MergeSpan queues only same-repository pull requests: to land an external
  contribution, review its head (including workflow changes), push it to a
  branch in this repository, and open a pull request from that branch.

## Repository map and sources of truth

All paths and commands below are relative to the checkout being edited.

| Area | Ownership |
| --- | --- |
| `cmd/sluice`, `internal/app` | CLI entry, Core composition, lifecycle, configuration operations |
| `internal/config`, `internal/configured`, `internal/credentials` | Server configuration, compiled routing documents, credential resolution |
| `internal/session`, `internal/gateway`, `internal/upstream` | Routing decisions, request validation/relay, upstream protocol handling |
| `internal/store`, `internal/usage`, `internal/control` | SQLite metadata, usage normalization, authenticated control API and snapshots |
| `apps/gui/src` | Vue UI, composables, GUI control decoding and state |
| `apps/gui/src-tauri` | Rust native transport, private settings, services and OS integration |
| `apps/tui` | Separate Bun / Solid / OpenTUI client |
| `api`, `tests`, `scripts` | Wire contracts, offline integration/platform tests, verification and packaging |

- Read the owning implementation, nearby tests, and relevant README before
  changing behavior. Start with `README.md`, `api/README.md`, and
  `apps/gui/README.md`; follow feature-specific references only as needed.
- Existing plans and evidence under `docs/` describe their named source/run.
  They do not prove a feature is implemented or a current build is accepted.
  Resolve documentation conflicts against the current contract and implementation;
  report consequential discrepancies instead of silently adopting an old example.
- Toolchain and dependency versions come from `go.mod`, each `package.json`,
  lockfiles, and `apps/gui/src-tauri/Cargo.toml`. The root and GUI Bun versions
  are declared separately. Use `bun install --frozen-lockfile` in the relevant
  directory; do not upgrade dependencies as part of routine verification.

## Architecture and contracts

- Go Core owns routing, configuration publication, persistence, and authoritative
  selections. UI drafts become effective only after the control response and
  matching updated state confirm them. Preserve revision/epoch/generation guards;
  a stale response must not overwrite a newer operation.
- Keep Rust as the native boundary for control credentials and allowlisted HTTP
  transport. Never send the control token or saved provider keys to the WebView,
  browser storage, logs, or errors. New key input remains transient until saved
  through the existing configuration flow.
- In this baseline, Core/GUI use control API v3; the separate TUI is frozen at v2
  and intentionally incompatible with v3 Core. Read `api/README.md` before wire
  changes. Do not update frozen TUI artifacts to make v3 checks pass.
- For a control API change, review OpenAPI, Go DTOs/validation, Rust transport
  allowlists/serialization, GUI schema/decoders, and consumer tests together.
  Use an existing generator where one exists; do not invent a generation command.
- Keep server config, router-document, control API, database, and package schema
  versions distinct. Migration changes need compatibility and interrupted-write
  coverage; do not edit already-applied SQL migrations to change existing databases.
- Preserve the admitted request's frozen route and the existing continuation/TTL
  semantics. A route dispatches at most N real upstream sends to distinct
  providers, where N is the route's `attempts` (1–4; new v5 routes default to 2).
  Candidates are frozen at admission: the start point (a live continuation's
  bound provider, else the current primary) followed by the session's hot
  provider (the last successful answer on this route whose cache TTL is still
  live) and then the deduplicated plan order, filtered to the frozen public
  model. After durable attempt metadata,
  only a complete uncommitted HTTP rejection whose finite classification is
  fallback-eligible moves to the next candidate: the capability v3 matrix is
  400, 401, 402, 403, 404, 408, 422, 429 plus 500–599. An unclassified
  ordinary 400/422 takes the request class and the candidate-scoped C60
  penalty; every fallback-eligible structured rejection also moves, and each
  move consumes one attempt. A complete, uncommitted verified official
  Command Code insufficient-credits 400 also moves: it keeps a neutral
  failure, no health penalty and its exact terminal status, code and text,
  while a frozen account's remaining candidates stay skipped. A
  fallback-eligible 422 that ends a
  failover-enabled sequence is reported as 400 while its finite class keeps the
  final code and message; a single-send (`attempts=1`) request keeps the
  protocol's 422 mapping, matching the shared conformance fixtures and the
  Rust error surface. A complete uncommitted 400/422 unknown-field rejection is never
  fallback-eligible, and an accepted exact
  allowlisted field/location actually carried by the sent request overrides an
  otherwise fallback-eligible native classification: the request keeps the
  original status, one counted send and no cooldown, skip row or switch. It may
  then inform later requests to that same target incarnation in memory only
  (provider, canonical address, wire model, protocol and writing form): only
  `prompt_cache_key` is removed from future bodies; `store`,
  `prompt_cache_retention`, `stream_options`, every thinking field and assistant
  reasoning history become future typed pre-send skips. A history field is proven
  only at its exact assistant message index and direct member, and a bare field
  name only when the sent body has one owning location. `safety_identifier` is
  never learned or touched; overlay-owned fields, nested lookalikes, echoed
  values and value failures are never learned, and a learned value is never
  applied over another link's configured overlay. Eligibility is frozen once per
  request/candidate and reused through admission, capacity wait, commit, retry
  and dispatch; targeted evidence never crosses a changed or removed target
  incarnation, so a late completion can only update a still-alive generation.
  Cancellation, transport/read
  failures, committed responses and HTTP 200 envelope/stream failures never
  move. Here committed means the downstream write of the first data frame has
  begun: a provisional 200 header plus keepalive SSE comments is not committed
  and may still move for `openai-chat`, `openai-responses` and
  `anthropic-messages` streaming clients (Gemini and Ollama clients keep the
  first-frame commit). Once any provisional header is written the downstream
  status is fixed, so a later terminal ends that stream without a JSON error or
  `[DONE]`. A typed local pre-send `thinking_unsupported` refusal is not an HTTP
  rejection: it is removed from the frozen candidates before any credential,
  capacity, attempt row, skip row, health cooldown or send, and it never
  consumes `attempts`. Inexpressible candidates are skipped in the ordinary,
  instance and allocation admission plus later switches; a fixed target, strict
  request, same-target retry or bound live continuation reports the typed error
  directly with only the target and field name (never the value). If every
  candidate refuses, the request is a 400 `thinking_unsupported`. Cooling or
  recovery-busy providers are skipped without counting; when
  every candidate is skipped, N >= 2 returns 503 with Retry-After, while N = 1
  sends once to the first frozen candidate that was not typed-refused, without
  the health gate. A strict claim has no inference body yet, so it freezes the
  selected route and configured credential REFERENCE, never a value: after the
  turn's first validated, policy-eligible body and before capacity, the exact
  still-active binding resolves the value once (shared by concurrent first
  requests) outside locks, and an ineligible body or refused target performs no
  lookup. Configured
  provider/model concurrency and rate limits are checked after health and before
  the attempt row: a full provider is skipped as `capacity_skip` without
  counting, a full start point never takes the N = 1 send, and a request waits
  at most 60 s in total (on its cache-affine or hot target, then while every
  remaining candidate is full) before 429 `provider_capacity_full`, unless a
  real upstream failure is already the terminal. A first-send cache-affine
  request covered by a real provider-concurrency reduction may wait up to
  min(5 min, 60 s + 60 s per captured excess); it stays on that live cache
  target until its expiry and never takes an alternate for pure provider
  overload. Legacy allocation tree admission keeps its ordinary pre-grant
  budget; the extension begins only when the frozen failover path selects the
  affine target.
  Capacity holds, waits and rate windows are memory-only. Passive health uses
  candidate and credential scopes with a shared 4096-slot bound, bounded
  C60/A300 counting and one recovery owner per scope; cooling and recovery
  state are memory-only. No network replay on recovery. Pins and schedule
  changes affect only later turns. Discovery remains an explicit user action,
  separate from routing.
- Unknown usage, missing history, and unavailable telemetry remain explicit.
  Do not substitute zero or average per-row ratios where the metric requires
  summed eligible tokens and durations.
- Every external HTTP client goes through `outbound.Transport`: it drops every
  `X-ModelRouter-*` spelling and sends at most the exact neutral inbound
  `User-Agent: http-client/1.0`; every other inbound or explicit value,
  including a configured one, becomes the canonical blank. Inference keeps
  credentials, sessions, client-observation, RPC/tenant and forwarding headers
  local; target auth and protocol compatibility headers are resolver-owned, and
  there is no user-configured header egress exception. Private `router.json`
  v6/v7 has no provider `headers` member and strict parsing rejects one. The
  internal compiled route/template header map is not user configuration: only
  the resolved auth and the selected trusted descriptor/preset headers, plus
  recognized preset compatibility options (the fixed OpenScale
  `X-Wait-For-Slot: false`), are sent. Never hard-code a router or client
  identity in headers or bodies; the only approved body-identity exception is
  the narrow Mistral Vibe metadata defined in `docs/outbound-identity.md`.
  `TestOutboundClientInventory` must list every client construction. See
  `docs/outbound-identity.md`.

## Code style

- Follow the surrounding Go, Rust, Vue, or TypeScript idiom. Format only touched
  files; avoid repository-wide formatting churn.
- Keep the main path readable with early returns and small, cohesive functions.
  Extract helpers when they name a real concept, hide a complex boundary, or are
  reused; do not split simple one-off expressions into a helper hierarchy.
- Validate untrusted input at its owning boundary, then pass typed values inward.
  Preserve strict wire/config parsing and resource bounds; avoid repeating checks
  already guaranteed by an internal type or constructor.
- In TypeScript, prefer `const`, inference, and `unknown` with narrowing over
  `any` or unchecked assertions. Add explicit types at public boundaries or when
  they clarify intent. Use Vue composables and existing state flows rather than
  duplicating state in components.
- Handle errors explicitly. Add context without exposing credentials, request
  bodies, or private configuration. Do not swallow failures or turn them into
  apparent success.
- Keep Go lock ordering, cancellation, streaming bounds, and shutdown/drain
  behavior explicit. Comments should explain constraints and surprising behavior,
  rather than restate the code.
- Reuse the GUI's CSS variables and component patterns for semantic states.
  Preserve keyboard access, focus behavior, narrow-window layouts, light/dark
  appearance, and reduced motion when touching UI.

## Verification

Use the smallest meaningful check while iterating, then the applicable broader
entry before delivery. There is no root `bun run check`; GUI checks are separate.

| Change / check | Working directory | Command |
| --- | --- | --- |
| Focused Go package | repository root | `go run ./scripts/build-ffi --target <host> && go test ./internal/<package> -count=1` (the Core has no pure-Go fallback, so build the Rust static library first) |
| Linked decision ABI with test instrumentation | repository root | With pinned Rust 1.94.0: `go run ./scripts/build-ffi --target <host> --features alloc-counter && CGO_ENABLED=1 go test -race -count=1 -tags sluice_ffi_alloc_counter ./internal/decisions` (the default archive is not replaced) |
| Core + pure TUI baseline | repository root | `go run ./scripts/verify fast` |
| Offline Core integration | repository root | `go run ./scripts/verify integration` |
| Concurrency / lifecycle | repository root | `go run ./scripts/verify race` (internal + anchored integration concurrency/lifecycle allowlist) |
| Platform / private file handling | repository root | `go run ./scripts/verify platform` |
| Root TUI / build-script types | repository root | `bun x tsc --noEmit` |
| Vue types + GUI unit tests | `apps/gui` | `bun run check` |
| Frontend production build | `apps/gui` | `bun run build` |
| Native Rust behavior | `apps/gui/src-tauri` | `cargo test` |
| Rust lint / formatting | `apps/gui/src-tauri` | `cargo clippy -- -D warnings` and `cargo fmt --check` |
| Shared Rust workspace (fmt, clippy, test) | repository root | `cargo fmt --all --check && cargo clippy --workspace --all-targets --locked -- -D warnings && cargo test --workspace --all-targets --locked` |

- Read `scripts/verify/main.go` for entry coverage. `fast` is not the GUI suite;
  `platform` is not complete native package acceptance. Run additional script or
  packaging checks when those areas change.
- Test production code and observable behavior. Prefer temporary state, local
  fake upstreams, and real parsers/transports; use narrow doubles only for the
  boundary a test must control. Do not duplicate the implementation in assertions.
- For a bug fix, add or adapt a regression test when it meaningfully detects the
  failure. Documentation-only edits need link/path and diff review, not app launch
  or a full product test suite.
- Keep automated checks offline and isolated from real user state. Native GUI
  trials require the current `apps/gui/README.md` and
  `apps/gui/scripts/c4_trial/README.md` preflight, private test paths, and the
  documented test-instance isolation. Opening the default GUI connects immediately;
  it is not a harmless smoke test.
- Put short-path test state under `~/.sluice-work/<task>`, one private directory
  per task: create the parent with `mkdir -p -m 700`, and place custom `TMPDIR`,
  test roots, and Unix-socket directories there rather than in another top-level
  home directory or a 1777 temporary directory. Do not read, write, reuse, or
  clean other tasks' entries such as `mr-work-*`, `k58`, `mrw30`, `.mrt-test`,
  `.fa.*`, or `tmp`. After copying evidence and logs out and completing any
  needed `--record-status`, remove only your task directory and verify it is gone.
- Never infer a current PASS from a historical log. Report failures, skips,
  missing toolchains, and `NOT_RUN` honestly. Unit/browser tests do not establish
  physical keyboard/menu acceptance, release-runtime behavior, or notarization.

## User state and delivery

- Use synthetic credentials and exclusive temporary HOME/config/state directories
  for tests; clean up only processes and files created by that run. Global router
  path flags go before the command. Do not stop an unrelated Core to free a port.
- Do not read secret values into output or use real provider credentials for
  routine checks. Paid/live requests, real-state migration, service changes, and
  edits to user OpenCode configuration require authorization covering that action.
  Inspect the current task for existing authorization before asking again.
- To investigate the user's running router (requests, failures, routing choices),
  start with the `sluice` CLI on PATH, which links to the installed App's bundled
  CLI and matches the running Core: `sluice status`, plus `sluice requests`,
  `sluice request <ID>` and `sluice routes` once `sluice help` lists them. Query
  the real `router.db` directly only read-only (`mode=ro`) and only for what these
  commands do not cover, such as one-off statistics.
- Treat the user's running Core as production. For diagnosis, never read or parse
  `router.json`, its backups, `accounts.json*` or token files, even for non-secret
  fields, and never put such a read in a handoff. Use `sluice status --json`; ask
  the user for anything it does not expose.
- Before advising a stop, restart, key change or state edit, state the effect on
  active, queued, new and failover requests. Verify it, including script failure
  paths, with fake upstreams and synthetic keys in a disposable VM.
- Inability to rule out exposure is not evidence of exposure. Report what is known
  and unchecked; let the user decide on rotation and its scope.
- Before delivering or installing a local package, read
  `.agents/skills/install-local-test/SKILL.md` from this checkout if present, or
  the workspace-provided skill. It governs source identity, archive verification,
  and the shared `dist/current` entry. Do not copy a sibling binary into a package
  or label it as this checkout's build.
- Keep generated bundles, private diagnostics, and credentials out of source
  changes. A successful build is not an installation, user acceptance, signed
  distribution, notarization, or published release; make only verified claims.
- When running a macOS release, follow "等待与自动继续" in `docs/macos-release.md`:
  watch each Actions run, the `ci/linux-race` status and the regression in a
  background shell, and continue on the result. Stop only for a failure or a
  watch timeout; the same workflow run waits for the trusted gates and promotes
  automatically, so install/upgrade acceptance and a second promotion dispatch
  are not required.
