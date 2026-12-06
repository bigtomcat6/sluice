# OpenCode v1 / v2 integration

Sluice supports two OpenCode client runtimes. Choose the configuration
version explicitly; the CLI and GUI default to v1 and do not execute or detect an
installed OpenCode binary.

```sh
sluice integrate opencode --print                       # v1, unchanged
sluice integrate opencode --print --opencode-version 1 # explicit v1
sluice integrate opencode --print --opencode-version 2 # native v2
```

Place any `--config` and `--state-dir` flags before `integrate`. Printing is
offline, leaves configuration/state untouched, and emits a literal absolute
`{file:.../data-token}` reference without reading the token.

| Version | Provider map | Runtime field | Connection field |
| --- | --- | --- | --- |
| v1 | `provider.sluice` | `npm: "@ai-sdk/openai-compatible"` | `options` |
| v2 | `providers.sluice` | provider `package` plus a per-model `package` for each route | `settings` |

Both fragments expose each configured route as `sluice/<route>` with the
same conservative per-field context/output minima and route order. The URL is
`http://<Core data address>/v1`; requests use `model: "<route>"`. V1 sends
OpenAI-compatible Chat Completions. V2 writes one provider-level `package` and
then one model-level `package` per route, derived from that route's first
target: `openai-responses` keeps the Responses runtime, and every other
currently supported upstream protocol falls back to Chat. OpenCode applies the
model package over the provider package, so `sluice/<route>` keeps one provider
while each route uses its own wire protocol. The provider package remains the
fallback for models without a model-level package, including files written
before per-route packages existed.

Only Chat and Responses are offered. OpenCode's Messages package always carries
an `anthropic-beta` header that the Core boundary rejects, and Gemini is not yet
verified for this path, so neither is surfaced as a per-route choice. The GUI's
OpenCode settings page can change one route between Chat and Responses; it
writes only `providers.sluice.models.<route>.package`, leaves every Agent model
reference (`sluice/<route>`) untouched, and removes the model package when the
chosen value equals the provider-level package so the provider fallback wins
again.

The v2 fragment writes neither `settings.include` nor
`compatibility.supportsPromptCacheKey`. The earlier workaround neutralized two
standard Responses fields (`include: ["reasoning.encrypted_content"]` and the
session's `prompt_cache_key`); the Responses path now supports those hint fields,
so a fresh integration keeps OpenCode's defaults and prompt caching. This
requires a Core that carries the Responses acceptance work; until then a v2
Responses route needs the matching Core build. Explicit existing values for
either member are user-owned: the GUI writer and the append-only route path
preserve them byte-for-byte and never add or remove them.

The builder's assistant text replay is accepted: a prior assistant message may
carry the stateless `id` and `status: "completed"` fields that OpenCode 2.4.x
emits for replayed text (`packages/ai/src/protocols/open-responses.ts` always
writes `status: "completed"` and includes `id` when present). Other fields,
non-completed status values and state references remain rejected; text, tool
calls, tool results and a later assistant message within the same follow-up are
converted normally.

The v2 wire fixtures under `tests/fixtures/wire/opencode-v2` are produced by
the frozen OpenCode 2.2.5 `model(modelID, settings)` package entrypoint with the
generated provider settings and Core's model update (configured provider ID and
merged provider compatibility) applied, including the session `promptCacheKey`
and the builder's assistant replay. They are not hand-reduced requests;
`tests/integration/opencode_v2_builder_test.go` decodes them with the real codec.
The capture predates the removal of the cache workaround, so its Settings column
is historical; the test asserts the current fragment omits that workaround. The
fixture baseline remains the 2.2.5 builder; separately, the host integration
harness boots the real 2.4.2 source and `managed-provider.mjs` uses the 2.4.2
Responses route.

The client protocol is independent of each upstream provider's configured
protocol. A Responses request from OpenCode can route to a Chat upstream (or
another supported protocol), and Router converts the supported text, function
tool and streaming traffic. This does not add hosted tools, background jobs,
provider-side conversation state or cache endpoints.

An existing v2 `sluice` (or legacy `local-router`) entry that explicitly
uses the Chat package (`@opencode/ai/providers/openai-compatible`) is still
recognized. Preview and sync preserve that provider package instead of
silently replacing it with Responses. Per-route model packages are also
preserved independently: the settings page can keep a route on Chat or
Responses while the provider-level package stays as the user wrote it, and an
existing route without a model package keeps inheriting the provider package.
V1 output is unchanged.

The Responses surface remains stateless by default: a converted request without
an explicit `store` sends `store: false`. The stateless hint `store` is copied
when the client set it, and `include` is accepted only with
`reasoning.encrypted_content`; `reasoning.summary`, `verbosity`,
`reasoning_effort`, `prompt_cache_key`, `safety_identifier`, `user`, `metadata`,
`service_tier` and Codex's `client_metadata` are accepted as hints and dropped
with a loss marker by targets that have no equivalent member.
`previous_response_id`, `conversation`, `prompt`, `item_reference`,
`background: true` and non-empty `stream_options` still cannot be converted and
are rejected with the field name. Only client function
tools are converted; hosted tools are not. OpenCode's new logical
`x-opencode-session-id` is distinct from affinity: Core keeps using its existing
affinity headers and conflict checks for routing, and records the single native
value only as the request's optional observation-only client session (see
`api/README.md`). The two headers never substitute for one another.

OpenCode's native OpenAI provider (including a ChatGPT/Codex subscription and
its OAuth login) stays direct to OpenAI and is not sent through Sluice.
Sluice does not read, refresh or switch subscription accounts in the
generated provider fragment. To route OpenAI API traffic through Router, add the
generated `sluice` provider and configure an OpenAI API-key provider (or
another upstream) in Sluice. This is separate from OpenCode's account
login and refresh, which remain OpenCode's. The GUI-managed
`opencode-managed-switch` experiment is a separate opt-in path for switching
the OpenAI subscription account per turn; it uses the public `ctx.integration`
and storage surface plus a private loopback bridge, and does not alter the
generated `sluice` fragment. The managed path is a provisional tested
pin: it accepts only an exact OpenCode 2.4.2 host version, refuses every other
or missing version before the capability file, bridge or requests, and uses a
bundled 2.4.2 provider companion without installing runtime packages. The file
provider also requires a same-process plugin admission before reading private
files. The 2.4.2 source-host harness is the current automated evidence; an
official-binary or GUI smoke has not certified this candidate yet. See
`apps/gui/src-tauri/resources/opencode-managed-switch/README.md` and the GUI
manual-trial panel.

## Model limits in the generated fragment

Each generated model declares `limit.context` and `limit.output`, and also
`limit.input` when that value is known. Context and output are the per-field
minimum across every statically reachable candidate instance of the route:
distinct local model keys that alias the same upstream wire model, members of
both `min` and `max` routes, and rule branches that are not selected at this
moment. This OpenCode projection is separate from the `/v1/models` aggregate,
which keeps a `max` route's wider decision range; OpenCode receives the
narrowest reachable window. The route's declared limits bound the result, and a
route with no candidate instance uses those declared context and output values.

`input_limit` (the optional `spec.input_limit` of one provider-model entry) is
that instance's declared maximum input. It is a different quantity from
`context_limit` and is never inferred from the context window, output limit,
model name, a third-party catalog reference or another instance; it may equal
but not exceed the instance context. The fragment includes `limit.input` only
when the route has at least one statically reachable candidate instance and
every such instance declares it, using the smallest declared value bounded by
the route limit. If any of them leaves it unknown, `limit.input` is omitted:
unknown is not zero and is not replaced by `limit.context`.

A printed or merged fragment is a snapshot. After adding, changing or removing a
candidate's `input_limit`, print again or re-run the GUI preview and merge; a
Core configuration change does not rewrite an existing OpenCode file. The GUI
check compares `context`, `input` (including presence or absence) and `output`
field by field. The GUI merge writes the same leaves but refuses to drop an
existing `limit.input` that the live view cannot attest: it reports a conflict
instead of preserving the stale value, so the entry must be re-exported or that
member removed before confirmation.

These declarations guide OpenCode's client-side budgeting; they do not turn the
declared maximum input into a Router admission gate. For an instance-mode route,
Router's candidate selection uses a decoded-content estimate (a heuristic, not a
tokenizer count) as a soft filter: a candidate whose estimate exceeds its own
context is passed over only while another eligible candidate remains, and when
none passes the estimate the request is still sent to the remaining candidates.
The request body-size bound and the frozen output budget remain hard checks. A
real upstream context overflow is returned as a context error and is not retried
on another candidate; the estimate itself never causes a retry.

## Provider-only integration (CLI and Applications/Services)

`sluice integrate opencode --print` and the Applications/Services fragment are
provider-only: they generate the selected version's `sluice` declaration.
The CLI prints and never writes an OpenCode file. The GUI can copy the fragment
for manual merging, or its separate preview/confirm path can write the
`sluice` provider entry to an explicitly selected file. It writes only that
canonical entry: legacy `model-router` and `local-router` entries stay readable
but are never synchronized, recreated or automatically renamed, even when a V2
save finds one in the same file. This source has no automatic OpenCode
migration; a separate manual upgrade script will be delivered later. An
unproven `sluice` entry (even `{}`) or an externally changed provider entry is
reported as a conflict and is not overwritten.

In the GUI, choose **OpenCode version** in Applications before checking and
previewing, or in the manual fragment dialog before copying. Changing versions
invalidates earlier checks and previews. The provider writer accepts `.json` and
`.jsonc` destinations case-insensitively (`.JsOnC` is valid), and its JSONC path
preserves comments and trailing commas. Confirm only after preview; it writes
the selected version's `sluice` entry in the selected file (the global
`opencode.json` by default), leaving existing `model-router`/`local-router`
entries and references untouched; their migration is left to the later manual
upgrade. The existing private backup, permission preservation, directory
binding and concurrent-change checks still apply. Existing other providers,
unrelated agents, comments and the other version's provider map retain their
bytes. A v2 fragment can therefore be added alongside an existing v1 entry
without migrating that entry.

For the default global destination, the checker also reads `opencode.jsonc` and
warns when it overrides the selected integration. In v2, native provider/agent
entries take precedence over the same legacy entries within each file; JSONC is
applied after JSON. A v2 agent's `sluice/build#high` or legacy
`local-router/build#high` reference is reported as route `build`. The checker
does not resolve file/env substitutions, inspect project/system/managed
overrides, validate every OpenCode setting, or prove that OpenCode loaded or
accepted a file. OpenCode V2 normally reloads configuration
automatically, so this documentation does not require an unconditional restart;
older manual/V1 fragments follow that version's own reload behavior. A saved or
merged file is not proof of loading, runtime selection, or authentication.

### Choose the provider file in the GUI

In the current development source, the Applications/Services chooser opens an
existing `.json`/`.jsonc` file, or selects a new location; **use default file**
restores the global `~/.config/opencode/opencode.json` destination. A new-location
choice only selects the path; the file is not created until save. An explicit
choice is shared by Applications, Services and the model editor in the current
session. Only the model editor restores the choice from private GUI settings
after restart. Provider-only preview still requires a choice in the current
session; a startup/default check alone is not a choice. A new location's
creation permission is spent on save, so the editor and provider-only flow
won't recreate that file if it is later deleted. Canceling the chooser keeps
the previous target, draft and preview.

Checks and previews follow the selected file only. With no choice the check
returns the display path without opening any configuration file, and with an
explicit choice it reads exactly that file. The confirmation shows its full
path, and changing the destination invalidates the previous preview. Existing
files get a 0600 byte-for-byte backup beside the selected file before the
selected version's `sluice` entry is atomically replaced. Other fields and
other files are left intact. File identity, permissions and modification time
are rechecked; changed files or redirected directories require a new preview. A
new destination is created exclusively with private permissions. A matching
custom file is reported as a file match, not proof that OpenCode loaded it.

## V2 model editor (separate current GUI page)

The current development source also has a separate **OpenCode 配置** page. It
edits root, `small_model`, every Agent model selection, and the per-route
Chat/Responses runtime; it is not another provider-fragment generator. A target
must be explicitly selected by opening an
existing `.json`/`.jsonc` file, by choosing a new location, or by explicitly
choosing **use default file**. The explicit choice is stored in the GUI's
private settings and read automatically on restart; a startup/default check or
the displayed default path alone does not authorize reading or editing. If the
remembered file is missing or unreadable the page says so and asks for a
replacement instead of falling back to the default file. Changing the target
requires previewing again, and a canceled chooser retains the draft.

- Root `model`, `small_model` when the file declares it, and every entry under
  `agents` (V1 `agent`) are listed. Each Agent is marked primary or subagent;
  subagents are editable, and an Agent without `model` shows "inherits root" and
  can still be set. `default_agent`, sessions, commands and arbitrary raw fields
  are never changed. Existing model objects and `#variant` values are preserved
  unless that specific field is edited. Root variants are not a durable session
  default.
- The editor requires a preview before writing and validates malformed,
  duplicate/ambiguous, unsupported, ACL, symlink and redirected-directory input
  conservatively. It preserves comments, unknown bytes and fields outside the
  selected leaves. Preview text does not include old values or private file
  content; provider/token references are redacted. Raw configuration, provider
  secrets, backup and journal bytes remain in Rust and are never sent to the
  WebView or written to browser storage/logs.
- Saving affects only the selected file. Existing files get a 0600
  byte-for-byte backup beside the target; the durable undo journal lives in a
  private 0700 directory with 0600 records. Full sensitive original/next bytes
  are retained only in that Rust private boundary. An uncertain publication
  returns a recovery-required state rather than optimistic success; there is no
  automatic rollback or retry. Recovery/reconciliation requires the explicit
  existing flow.
- If the default directory is missing, preview creates nothing. The confirmed
  write creates private directories without following symlinks and binds the
  journal to the directory actually used for the save.
- Undo is field-wise and all-or-nothing for the recorded fields. If any recorded
  field drifted, the whole undo is refused and the file is left unchanged. An
  unrelated field added after the save, and other untouched bytes/comments, are
  preserved by a later valid undo. Empty containers created solely by the
  original edit are pruned only when no comment or unrelated content remains.
  Restoring a removed leaf never recreates a provider or route that was deleted
  after the save; that is treated as drift and refused.
- A **路由协议** section lists the canonical `sluice` routes declared in the
  file and shows their effective Chat/Responses runtime. Each select changes
  only that route's `package` through the same preview/undo flow. Selecting the
  provider-level package removes the model override and restores inheritance;
  an explicit package this editor does not recognize is shown as unknown and is
  read-only instead of being replaced by the provider fallback. Model keys that
  are not route slugs are omitted rather than failing the whole projection. The
  section never rewrites an Agent model reference, so switching a route keeps
  `sluice/<route>` valid everywhere. A full provider sync seeds a protocol only
  on a route it introduces; an existing route without a package keeps
  inheriting the provider-level package, including after an intentional reset.
- Each row chooses an OpenCode model or a Router route. OpenCode models are the
  non-Router provider models and variants declared in the file, and free text is
  also accepted; account, endpoint, availability and OAuth state are not
  verified or changed. A Router choice is a complete `sluice/<route>`, or a
  legacy `model-router/<route>`/`local-router/<route>` reference read from the
  file, optionally with `#variant`; new declarations are only `sluice`.
  Declared routes are selectable offline; when a verified Core is connected its
  full route list is offered and variants come from the route's declared
  variants. Picking a Core route the file does not declare makes the preview
  add only that route's declaration to the canonical `sluice` entry (creating
  it when none exists, in the file's own V1/V2 provider shape), with the limit
  from Core's `open_code_limit`; there is no separate "sync router" checkbox.
  It never extends or recreates a legacy entry, and never rewrites an existing
  entry's package, endpoint, key, client marker, include or compatibility
  settings: a differing value is a conflict that belongs in the provider flow.
  Several new routes for one provider are saved in one preview. The file's own
  `enabled_providers`/`disabled_providers` policy is checked against the actual
  provider ID (`sluice`, `model-router` or `local-router`), not a canonical
  alias. Unavailable targets may fall back, and availability is not guaranteed.
  A V1 `agent` entry keeps its model and `variant` as two separate fields;
  only V2 `agents` use the inline `#variant` form.
- Each row shows the current model's input limit (`limit.input`, otherwise
  `context`), and the preview lists the before and after limits for a switch.
  The page keeps one note — writes affect new sessions and new subagent calls
  only. Saving proves only the file write. OpenCode V2 normally reloads
  automatically; do not instruct a blanket restart. A current session stores its
  selected model separately, so changing root/Agent declarations does not
  immediately switch an existing session; root defaults mainly affect new work,
  and selecting a primary Agent ID does not change that stored model. Native
  OpenAI OAuth/account login belongs to OpenCode. Sluice does not read or
  modify `auth.json`, its credential database or OAuth storage, and does not
  assure a particular resolved endpoint.
- Project/discovered `.opencode` and managed configuration can override global
  values; editing an arbitrary chosen file does not prove OpenCode loads it. The
  final check-to-rename window is still a residual race with an external editor,
  not an absolute CAS: the backup contains the approved original bytes, not
  edits made after the final check.

The model editor does not add OpenCode v2 credential reuse. Existing
`{opencode:...}` references retain the v1 API-key `auth.json` behavior; they do
not read v2's SQLite credential store or OAuth accounts. Configure Sluice's
own provider credentials through its existing supported sources.

The automated integration test uses synthetic credentials, an isolated HOME,
fake local upstreams, the generated v2 fragment and v2-compatible headers. It
sends Responses requests to `/responses` and checks JSON and streaming function
tool continuations without paid requests. The existing protocol matrix also
covers Responses client traffic against Chat and the other supported upstream
protocols. Neither test runs a real OpenCode process or establishes
real-provider/user acceptance.

PR integration validation on 2026-10-27, based on main `3b34e2a`: the full Go
internal and offline integration suites passed. Native Rust passed 133 tests;
clippy, formatting, root/Vue TypeScript checks and the frontend build passed.

The default `verify fast` run failed four unchanged TUI rendering tests at its
5-second deadline: the three viewport sizes in “five real native pages are
bounded and scroll fully” and “50 recent requests and long selections remain
vertically reachable with fixed warnings”. The complete TUI stage then passed
all 284 tests with `bun test --timeout 60000 --preload @opentui/solid/preload apps/tui`.

The complete GUI run with `--testTimeout=15000` passed 780/784 tests. Three C5
probe scenarios exceeded that deadline (`c6_valid`, `c6_copy_rejected`,
`c7_bad_badge`); `c6_delayed_fragment` failed a later assertion in the same run.
All four passed when rerun together with `--testTimeout=60000`. This is not a
clean default-timeout run or proof of the timing failures' root cause. No test
assertions or checked-in timeouts changed. GitHub's `verify` and `probe`
workflows were manually disabled; they were not re-enabled for this change.

Protocol/configuration references were checked against
[OpenCode's V2 config](https://opencode.ai/v2/docs/config),
[V2 providers](https://opencode.ai/v2/docs/providers), and
[source commit fc31a485317970bcf6be7b431a9830aaef875731](https://github.com/anomalyco/opencode/tree/fc31a485317970bcf6be7b431a9830aaef875731)
(version 2.4.2; `packages/ai/package.json`,
`packages/ai/src/providers/openai-compatible/responses.ts`,
`packages/ai/src/protocols/openai-compatible-responses.ts`, and
`packages/core/src/session/model-request.ts`).
