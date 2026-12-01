# OpenCode strict per-turn API selection (trial)

This feature is additive and opt-in. Ordinary Router routing, attempt/failover
behavior, selection pins and existing OpenCode provider configuration are
unchanged. It is an in-memory HTTP trial for OpenCode 2.2.5 primary Chat
Completions and Responses requests only; it is not a subscription hot-switch and
does not read or refresh subscription credentials.

## What is frozen

A trusted native pairing step creates a scope for one OpenCode instance and
Location. The GUI writes only the **next-turn** pending selection through the
authenticated control route with a `selection_revision` compare-and-swap.
Nothing is retargeted while a turn is running.

At the plugin's public `prompt` hook, it records only the human message ID for that session. It does not read the pending selection, claim a binding or freeze an account, so a queued prompt remains unpinned. At the first real `context` hook for that root, the plugin matches the root ID against `context.messages` and calls `POST /api/v3/opencode/plugin/claims` with the public session, human-root prompt identity, route and model. A synthetic or unregistered user message is never treated as a human root. The turn identity is only the scope, session and human root: the endpoint/model are immutable binding constraints, so changing either for the same root is rejected instead of claiming a second pending target. The Core resolves the pending account and atomically freezes:

- provider ID and the published configuration revision;
- the public route/model and exact upstream model;
- protocol, base URL, request headers/body policy and output limit;
- the exact resolved credential **value**, not only its source reference.

Every later step in the same turn presents `X-ModelRouter-Strict-Handle`. The
plugin binds each new step model reference to the same frozen handle; a step
without a matching context binding is refused. The strict data edge still
requires the existing data client token (`Authorization: Bearer`), then sends
exactly one request through the frozen route. It does not run the session
router, TTL re-selection, health bypass, ordinary attempts or a second provider.
Configured capacity admission uses the real validated request body, and a
complete relay usage observation settles the same provider's token window and
session ratio; missing/partial usage keeps the estimate.

A failed claim is durable for the turn. Before the first claim request the
plugin writes an `attempted` record keyed by the scope epoch, session and human
root; success replaces it with the bound handle and failure with a terminal
record. A reload restores only a definite bound handle for the same scope and
target. A restored prompt without a definite bound record (even if its attempted
write failed), an interrupted attempt, a terminal record, a changed
scope epoch, an old state format or a corrupt document is refused rather than
re-claiming the current pending selection. The private plugin state contains no
capability and is bounded.

A selection change is visible only to a new human root. A continuation always
uses the prior binding. A failed, canceled, expired, released or revoked binding
is terminal for that turn: the same turn cannot re-claim the current selection.
Core restart destroys all scopes, capabilities and bindings; an old turn is
rejected rather than restored.

## Subscription accounts

Subscription catalog entries are displayed with `status: "unsupported"` and a
fixed reason. Activation is disabled. OpenCode's native runtime resolves the
connection before the session context hook and does not expose a public per-call
connection binding, so changing only a bearer/account/global active connection
would not be a real hot-switch. This trial makes no such claim and does not
touch subscription tokens, `auth.json` or the OpenCode credential database.

## Pairing and plugin setup (manual)

1. Start the Core and open **应用连接** in the GUI.
2. Enter an opaque instance label and the OpenCode Location, then click
   **配对实例**. The native command calls the control-only pairing route and
   writes a 0600 capability file under the app support directory:
   `.../opencode-strict/strict-scope-<scope>.json`.
3. The capability itself is returned only to native code and is never sent to
   the WebView, placed in a URL, or logged. The GUI shows only the scope ID and
   file path.
4. Add the plugin directory to the opencode configuration manually. Do not edit
   files automatically from this panel.

```jsonc
{
  "$schema": "https://opencode.ai/config.json",
  "plugins": [
    {
      "package": "/absolute/path/to/apps/gui/src-tauri/resources/opencode-strict-switch",
      "options": {
        "capability_file": "/absolute/path/to/strict-scope-<scope>.json",
        "provider_id": "sluice",
        "models": ["chat"]
      }
    }
  ]
}
```

The plugin accepts `provider_id` `sluice` (the current name) or the legacy
`local-router`. Either value opts in both router provider IDs so an existing
session that still references the old entry stays protected; any other provider
ID keeps its single scope. An in-flight event seen through both provider guards
is processed once. Only the listed models on those provider IDs are guarded.
The plugin installs its
context/HTTP/WebSocket fail-closed guards before validating the capability option
or reading its file, so a missing/non-string option, invalid file or partially
registered hook set refuses the managed models
instead of falling back to ordinary routing. Even if all session hooks fail to
register, setup first tries to remove the managed models through the model
transform. If the host cannot provide either guard, setup fails visibly. The
public loader does not terminate the host: do not use the managed models if
OpenCode cannot enforce their disablement. The plugin publishes `api:...`
entries with chat/HTTP and tools only when the loaded model declares support,
plus one subscription entry that is deliberately unsupported. It
never returns a token, credential or prompt body.

Old version-1 capability files lack a verified data address. Do not add an
address yourself or use the managed models while strict mode is unavailable.
In **应用连接 → 严格 API 按轮切换**, revoke the old pairing if still listed,
pair again and update the plugin's `capability_file` to the new path. Native
pairing obtains the data address from the authenticated Core snapshot; it is
not inferred from the control address or OpenCode provider settings.

The trial shares OpenCode's existing custom provider path. For a 2.2.5
OpenAI Responses provider, the real builder also sends
`compatibility.supportsPromptCacheKey: false`, and its settings must include the
explicit `include: []`. Without both, the upstream library adds
`reasoning.encrypted_content` (which this stateless gateway does not support)
and may send `prompt_cache_key`. The B plugin does not edit the A writer or the
Responses codec; use the final integrated fragment when it lands:

```jsonc
{
  "providers": {
    "sluice": {
      "package": "@opencode/ai/providers/openai-compatible/responses",
      "settings": {
        "baseURL": "http://127.0.0.1:<data-port>/v1",
        "apiKey": "{file:/absolute/path/to/data-token}",
        "include": []
      },
      "compatibility": { "supportsPromptCacheKey": false }
    }
  }
}
```

The reviewed A worktree fixes the exact V2 integration: provider-level
`compatibility.supportsPromptCacheKey: false`, `settings.include: []`, and a
codec that accepts only assistant replay metadata (`id` string,
`status: "completed"`) while rejecting unknown/phased/stateRef fields and other
roles. The integrated `feat/opencode-hot-switch-integrated` branch contains both
the reviewed A V2 default and this strict trial. Strict dispatch additionally
requires the Core privacy switch to be readable and disabled; a running privacy
service alone is not a refusal because production always attaches one.

## Rejections

The strict path fails closed, without falling back to ordinary routing, when:

- the handle is missing, duplicate, tampered, cross-scope, expired, released,
  failed or unknown after a Core restart/reload;
- the pending selection is missing or names another route/model;
- the request is not primary HTTP Chat Completions or Responses (WebSocket,
  auxiliary title/compaction/generate traffic is refused);
- the route/model in the body disagrees with the binding;
- the final prepared body carries opaque media and the frozen privacy policy
  does not allow it (`allow_opaque_media`); the ordinary masking pipeline's
  permission is reused, so a denied turn sends nothing;
- the frozen credential snapshot or target cannot be resolved at claim time.

No automatic replay or retry occurs. A non-2xx upstream response terminates the
turn binding and returns a safe generic error without response prose, tool
arguments, prompt text or the credential. An authenticated strict request that
is cancelled, times out or is rejected by the global queue before dispatch also
terminates its binding; an unauthenticated request cannot reach that path.

## Automated verification

- `go test ./internal/strictselection ./internal/control ./internal/app -run 'Strict|Freeze|Claim' -count=1`
- `go test -race ./internal/strictselection ./internal/control -count=1`
- `node --test apps/gui/src-tauri/resources/opencode-strict-switch/index.test.mjs` (17 pass)
- `bun x vitest run apps/gui/tests/strict-selection.test.ts` from `apps/gui`
- native focused tests: `cargo test strict::tests` and `cargo test control::tests::strict_control_routes_use_only_fixed_native_bodies`

Tests use synthetic credentials, local fake HTTP/SSE upstreams, temporary
capability files and fake HTTP scopes. The fixed OpenCode 2.2.5 tree in the
reference probe is used read-only to load this plugin through the real
`PluginModule.load`/`Host.resolve` path and register its hooks through the real
`PluginHooks` service plus official Promise adapter.

`tests/integration/strict_loop/run.sh` is the real offline closed loop:

```sh
OPENCODE_PROBE_ROOT=/path/to/read-only-opencode-probe \
  sh tests/integration/strict_loop/run.sh
```

It starts a real Router Core data/control listener with a private temporary
state directory, synthetic data/control keys, a synthetic client key, and fake
loopback upstreams A/B. The shipped plugin is loaded through the real public
loader; the real `SessionRunnerLLM`/`SessionExecution`/`SessionInbox`/SQLite/
projector/tool loop drives it. The `reverse` and `forward` runs assert the wire
order `A,A,B`, one reused U1 handle, a new U2 handle, real public root events,
default include/cache shape, and no provider reselect; a `refusal` run asserts a
missing selection sends nothing. The probe tree supplies only the fixed
OpenCode source and dependencies; no installed OpenCode, paid account, OAuth or
quota is used. This is not proof of the installed OpenCode loader or a complete
product hot-switch; those remain separate acceptance layers.
