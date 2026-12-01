# T18 human pilot checklist

Status: **`PENDING_USER`.** This is an executable checklist and record template,
not evidence. Nothing here has been run by an agent. A human pilot is a required
T18 gate and only the user can sign it off; agents must not fill it on the
user's behalf or invent observations.

Use the **packaged product only** (the extracted `router` / `router-tui`
binaries). Do not run from source and do not claim pilot results from offline
tests. Related: [live-smoke.md](live-smoke.md) ·
[release-matrix.md](../release-matrix.md) · [quickstart.md](../quickstart.md).

## 0. Pilot identity

Record before starting:

| Field | Value |
|---|---|
| Package version | `0.1.0` (expected) |
| Package SHA-256 | `c0d1b1216ce8956662f667551051b277949709b617a9fa041d2b9be54a9b7791` (current D24 `C` macOS arm64 archive; choose the matching [release matrix](../release-matrix.md) row for another target and re-check your own archive) |
| Product commit | `171e34b1cd49f8283fa02cdad44920bd5b050926` (embedded in each current `C` package manifest) |
| Package size | `32319085` bytes (macOS arm64; replace with your chosen target's exact size) |
| Platform / OS build | Record the pilot host's actual OS/build, not the package CI runner's |
| Pilot start (UTC) | |
| Pilot end (UTC) | |
| Operator | |
| Authorization / consent reference | |

Verify your archive locally before use:

```sh
shasum -a 256 local-llm-router-0.1.0-darwin-arm64.tar.gz
# macOS arm64 (current D24 C): must equal c0d1b1216ce8956662f667551051b277949709b617a9fa041d2b9be54a9b7791
tar -xzf local-llm-router-0.1.0-darwin-arm64.tar.gz
```

The macOS package is **unsigned and unnotarized**, so Gatekeeper warns. It is a
natively verified preview, not a published release candidate.

## 1. Install and initialize (macOS defaults)

```sh
./router init
```

This creates the private config template and the state directory with three
independent local tokens. It does not read or write OpenCode files, credentials
or an existing database. Defaults on macOS:

- config: `~/Library/Application Support/LocalLLMRouter/config.toml`
- state: `~/Library/Application Support/LocalLLMRouter/state`

Use `--config PATH` and `--state-dir PATH` **before** the command to override.

Record UTC time of init: `__________`.

## 2. Configure (no secrets in the file)

Edit the config and choose a non-empty OpenRouter `provider_slug`. Keep
credentials as references only:

- `credential_source = "env"` + `credential_env = "..."`, or
- `credential_source = "opencode"` + an absolute `credential_file` and
  `credential_provider_id` for an explicit OpenCode API-key entry.

Never paste a key or token into the config, this checklist, a report or an
issue. OAuth is not read, borrowed or refreshed.

Checklist:

- [ ] `router config check` passes (offline; opens no socket).
- [ ] `router doctor` reports state/secret presence and listener validity
      (offline; no DNS, no paid call).
- [ ] `router doctor --json` captured (content-free).
- [ ] Only when intentionally spending provider quota: `router doctor --live`
      prints its cost warning and sends exactly one small request per upstream.
      Record the exact warning and outcome, or record `NOT_RUN`.

Record config revision: `__________`.

## 3. Start Core and the TUI (separate processes)

Terminal A:

```sh
./router serve
# expected: "router serving data=127.0.0.1:8787 control=127.0.0.1:8788"
```

Terminal B (use the configured control address and the Router-owned control
token; never print the token):

```sh
export ROUTER_CONTROL_URL="http://127.0.0.1:8788"
export ROUTER_CONTROL_TOKEN="$(cat "$HOME/Library/Application Support/LocalLLMRouter/state/control-token")"
./router-tui
```

The TUI is independent and read-only. `1/2/3` switch Overview/Sessions/Settings,
`r` refreshes, `q` exits the TUI only — it never stops Core. Closing the TUI
must not disturb an in-flight request.

- [ ] TUI connects and shows all three views at >= 80x24.
- [ ] `router status` and `router status --json` read the control snapshot
      (content-free).
- [ ] `q` exits the TUI; Core still answers `router status` afterwards.

## 4. Connect one OpenCode agent (print-only)

```sh
./router integrate opencode --print
```

This only prints a provider fragment. It **never** edits an OpenCode file. The
fragment references the local data token with OpenCode's literal
`{file:/absolute/path/.../data-token}` substitution, so no token value is
printed. Review the output, merge it manually into your OpenCode configuration,
and point only the agents that should use the router at the
`local-router/deepseek-auto` model. Record the number of manual edits: `___`.

- [ ] Original OpenCode configuration backed up before any manual merge.
- [ ] `integrate opencode --print` ran with no file modification.
- [ ] Only the intended agent(s) point at `local-router/deepseek-auto`.
- [ ] The existing OpenAI OAuth main agent is untouched.

## 5. Pilot scenarios (content-free observations)

For each scenario record only: scenario id, UTC time, observed target, outcome,
and whether usage/billing was observable. **Never** record prompts, outputs,
tool arguments/results, headers or credential values.

- [ ] **Peak new session** — start a new OpenCode session during a peak window.
      Expected new-session target `openrouter`. Record target, stream outcome,
      time.
- [ ] **Off-peak new session** — start a new session in an off-peak window.
      Expected target `opencode-go`. Record target, stream outcome, time.
- [ ] **Long session crossing a boundary** — keep one session alive across a
      peak/off-peak boundary. The binding must not change; record both band
      times and confirm the same target.
- [ ] **Tools** — run the tool-call / tool-result round trip exactly as defined
      in §5.1 (fresh dedicated session, fixed no-sensitive-data test tool).
      Record only the structural booleans, never tool/argument/result content.
- [ ] **Cancel** — cancel a streaming request mid-stream. Record that the
      client cancel propagated, no retry, no replay.
- [ ] **TUI restart during a stream** — exit/restart the TUI while a request is
      streaming. Core and the stream must be unaffected.
- [ ] **Manual switches** — note any manual provider/model switching you had to
      do (the goal is fewer, not zero). Count: `___`.
- [ ] **OpenRouter incremental spend** — record OpenRouter usage/spend observed
      during the pilot. If unknown, write `unknown`; never write `0` for an
      unobserved value.
- [ ] **Errors** — record each error class/status you saw and whether it was
      clearly reported. Do not paste raw error bodies.
- [ ] **Cache change** — note any change in cache-hit / cached-token behavior
      between Go and OpenRouter runs. Unknown stays unknown.
- [ ] **Router-added latency** — note any perceived or measured extra latency
      versus the original route.

### 5.1 Tool-result round trip (`tool_result_roundtrip`) — safe fixed test tool

The router **relays** standard OpenAI-compatible function tools declared by the
client; it never defines, owns or executes a tool. The pilot therefore uses a
fixed, no-side-effect test tool supplied for the dedicated session, not a
router-owned tool.

Procedure:

1. Create a **fresh dedicated OpenCode test session** used only for this case
   (confirm it is a new binding, `session_existed=false`). Do not reuse a
   working session that contains real user data.
2. Declare one test function tool that is **pure and fixed**: numeric or empty
   input only, no file read/write, no network call, no user data, no side
   effect, and a constant return. The reference shape is the pure `add(a, b)`
   function already exercised by the M0 Go probe and the committed wire
   fixtures (`tests/fixtures/wire/go/tool-roundtrip-request-1.json`,
   `tests/fixtures/wire/openrouter/tool-roundtrip-request-1.json`).
3. Drive one round trip, which is **two inbound client chat-completion
   requests**: (a) the client declares the tool and receives a function
   `tool_calls` entry; (b) the client executes the fixed rule and sends a second
   inbound request whose `tool` message has the matching `tool_call_id` and the
   fixed result, and receives the final assistant message. The router performs
   exactly one upstream dispatch **per inbound request** — two inbound requests
   therefore mean two dispatches total, not one.
4. Record **content-free** observations only: `tool_calls_observed` (bool),
   `tool_result_accepted` (bool), `final_assistant_text_received` (bool),
   `inbound_request_count` (must be `2`), `total_dispatch_count` (must be `2`),
   `dispatches_per_inbound_request` (must be `1`), `retry_count` (must be `0`)
   and the `case_id`/`target`. Never record the tool name, arguments, result
   content, tool-call id or raw frames.

Supported-behavior basis (offline, no live call): the committed golden fixtures
above (each upstream has a `tool-roundtrip-request-1` and a
`tool-roundtrip-request-2` — two inbound requests) plus
`tests/fixtures/wire/*/tool-roundtrip-response-1.sse` and the gateway
tool-sequence validation in `internal/gateway/validate.go` (function-only tools;
`tool_choice` `auto`/`none`/`required` or a function object; a `tool` result must
resolve exactly one outstanding assistant tool-call id). The router's dispatch
owns exactly one upstream `RoundTrip` **per inbound request**
(`internal/app/dispatch.go`), and the M0 live probe recorded the tool round trip
as **2 requests** (`evidence/m0/live-upstream-probe.json`, `tool_roundtrip.requests: 2`).
T16's offline integration suite exercises SSE tool deltas and the
one-dispatch/no-fallback path per request. This definition does **not** claim any
live `PASS`; the live case remains `NOT_RUN` until separately authorized.

### 5.2 Timing-band honesty

Band coverage during the pilot must come from real wall-clock time or an
already reviewed controlled test clock. Do not edit timestamps or production
billing time to claim a band or a saving.

## 6. Recovery checks

- [ ] Stop and restart `router serve`. Core recovers interrupted requests
      without replaying completed ones, and reports an explicit state for
      uncertain requests.
- [ ] Kill/restart the TUI repeatedly; Core lifecycle is independent.
- [ ] Restart Core after a config edit (V1 has no hot reload; it must be a
      restart).
- [ ] Confirm the instance lock prevents a second Core on the same state.

## 7. Stop and roll back

Stop Core:

```sh
# Ctrl+C in the `router serve` terminal, or:
kill -TERM <router-pid>
```

Shutdown stops new admission, drains in-flight requests for up to 30 seconds,
flushes completion metadata, closes the store and releases the instance lock.

Roll back to the original OpenCode route:

1. Restore your backed-up OpenCode configuration (or change the agent's model
   back to its previous value).
2. Stop `router serve` and exit the TUI.
3. No external configuration was modified by the router, so no router-driven
   revert is required.

- [ ] Original agent model selection restored.
- [ ] Core stopped cleanly; `router status` no longer reachable.

## 8. Removal

Removal distinguishes **binaries** from **optional retained state**:

- [ ] Binaries: delete the extracted package directory (`router`, `router-tui`,
      `LICENSE`, `manifest.json`, `SHA256SUMS`, `licenses/`).
- [ ] Optional retained state (delete only if you do not want your metadata):
      config `~/Library/Application Support/LocalLLMRouter/config.toml` and
      state directory `~/Library/Application Support/LocalLLMRouter/state`
      (database, lock and the three local tokens).
- [ ] There is **no service installer or uninstaller** and no auto-start; V1
      installs nothing globally, so there is nothing else to remove.

## 9. Sign-off

- [ ] All scenarios above are recorded with UTC times and content-free detail.
- [ ] Evidence sanitized: no prompts, outputs, tool payloads, headers, tokens or
      credential values.
- [ ] Exact package version, SHA-256 and platform recorded in §0.
- [ ] User sign-off (name / date): `__________________________`.

User notes (content-free):

```text

```

## 10. How to sanitize evidence

1. Keep structural facts only: outcome, target, UTC time, booleans, counts and
   the exact package/version/platform/sha.
2. Delete prompts, completions, messages, tool arguments/results, headers,
   request/response bodies, and every credential or token value.
3. Replace raw session identifiers with a hash if correlation is needed.
4. Never attach an OpenCode auth file or router secret file. Never ask for key
   bytes in a report or issue.
