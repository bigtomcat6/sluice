# OpenKodo preset (unverified)

Shipped catalog ID `openkodo`, display name `OpenKodo`. The preset is
`Verified: false`: every value below comes from the official documentation,
and no live key or request has confirmed the wire behavior in this build.

## Documented API

Sources, checked 2026-12-02:

- <https://openkodo.dev/docs/getting-started>
- <https://openkodo.dev/docs/api>
- <https://openkodo.dev/docs/models>

| Item | Value |
| --- | --- |
| OpenAI Chat Completions | `https://api.openkodo.dev/v1`, OpenAI-compatible (`/chat/completions`) |
| OpenAI Responses | `https://api.openkodo.dev/v1` (`/responses`) |
| Anthropic Messages | `https://api.openkodo.dev` (`/v1/messages`) |
| Authentication | `Authorization: Bearer <key>`; Anthropic also accepts `x-api-key` |
| Model list | `GET /v1/models`, OpenAI-compatible, with `context_length` and `max_output_tokens` |
| Chat path | `/chat/completions`, streaming SSE, tools, `usage` in the last chunk |
| Default preset model | `deepseek-v4.1-flash-1017` |
| Documented limits | context `1000000`, maximum output `65536` |

The docs state every catalog model supports up to 1,000,000 context tokens. The
model-list example documents `deepseek-v4.1-flash-1017` with a 1,000,000 context
window and 65,536 maximum output tokens, so the preset uses exactly that pair.
The public model remains Sluice's `deepseek-v4.1-flash`; the provider mapping
sends `deepseek-v4.1-flash-1017`.

## What Sluice does

- The preset is OpenAI Chat only, like every other catalog preset. Anthropic
  Messages and OpenAI Responses are documented upstreams but are not preset
  protocols; create a custom provider with that protocol if needed.
- Model discovery uses the existing saved/preview `/v1/models` flow. No
  OpenKodo-specific parser or endpoint is added.
- No quota or balance reader is added. The documented
  `GET /api/plugin/usage` endpoint is not wired into routing, quota display or
  billing in this change.
- Thinking is left to the existing passthrough. OpenKodo documents
  `thinking` and `reasoning_effort` support per model; no provider-specific
  body or thinking style is asserted.

## Offline setup checks

These steps verify that the preset saves correctly and that the GUI displays
the documented limits. They do not send any request to OpenKodo and work with
a synthetic or placeholder key.

1. Open **新建提供商**, choose the **OpenKodo** subscription tile.
2. Enter any non-empty API key (synthetic is fine) and save. Confirm the
   provider appears in the providers list with the OpenKodo logo and base URL
   `https://api.openkodo.dev/v1`.
3. Open the new provider's detail page. Under **模型设置**, confirm the preset
   model row shows upstream `deepseek-v4.1-flash-1017` and local ID
   `deepseek-v4.1-flash`.
4. Expand **实例规格** for that model row. The status tag should read
   **未实体化 · 显示当前生效**, and the displayed limits should be
   1,000,000 context / 65,536 output, matching the catalog preset. Do not
   materialize an instance spec here unless you intend to override these
   values for this provider only; leaving it unmaterialized keeps the global
   `deepseek-v4.1-flash` model unchanged for other routes.
5. Optionally click **读取模型列表** to verify the catalog read path. With a
   synthetic key this is expected to fail at authentication; the error should
   be a normal 401/403 from OpenKodo, not a GUI crash or schema rejection.

Saving the provider and observing the preset limits are offline operations.
They do not prove that inference, plan limits, streaming, reasoning replay or
error shapes are accepted; record any mismatch before changing the preset or
marking it verified.

## Optional live trial

Live requests require an active paid OpenKodo subscription and an authorized
API key per the official quickstart. Do not use a shared key, and do not run
live requests unless you have explicit authorization covering paid usage.

To route a real Chat completion through OpenKodo without changing the shared
`deepseek-v4.1-flash` model limits used by other routes, create a dedicated
trial route. If the global `deepseek-v4.1-flash` model has an output limit
larger than 65,536, OpenKodo may reject requests with `max_tokens_exceeded`;
in that case, materialize an instance spec on the OpenKodo provider mapping
(the spec applies to all routes using that provider/model pair).

1. In the **路由** page, click **新建路由**. Name it `openkodo-trial` (or any
   valid unused route ID). This ID is the Chat `model` value clients must use;
   the upstream wire model stays `deepseek-v4.1-flash-1017` via the preset
   mapping.
2. In the **模型** area of the new route dialog, select `deepseek-v4.1-flash`.
3. In the **目标** area, add one instance card: provider `openkodo`, model
   `deepseek-v4.1-flash`. Set **最多尝试次数** to `1` so the trial sends only
   to OpenKodo and does not fall back to another provider.
4. Click **生效** and wait for the updated snapshot to confirm the route
   appears with the OpenKodo target and the instance-spec badge (the badge
   shows **未实体化 · 当前生效** with limits 1,000,000 context / 65,536 output,
   matching the catalog preset).
5. Send a short Chat completion with `"model": "openkodo-trial"` and
   `"stream": true`. Confirm the streamed answer arrives, the final chunk
   contains `usage`, and the **实时路由** page shows the request against the
   `openkodo-trial` route with the OpenKodo target card.
6. If the request fails with a 400 `max_tokens_exceeded` (or similar output
   limit error), open the OpenKodo provider detail page, expand **模型设置**
   for the `deepseek-v4.1-flash` row, open **实例规格**, enter context
   `1000000` and output `65536`, and save. This materializes the instance
   spec for the OpenKodo provider only. Re-run the Chat request and confirm
   it succeeds. Note: this spec now applies to every route that uses the
   OpenKodo `deepseek-v4.1-flash` instance; other providers' instances of
   the same global model are unaffected.

If the request fails with a 401/403, the key is unauthorized or expired.
A 429 may indicate plan or rate limits not yet reflected in the preset notes.
Capture the exact HTTP status, error code and response body before adjusting
the preset.

Delete the `openkodo-trial` route after verification to avoid leaving a
single-provider fallback path in production configuration.

## Remaining live checks

Authenticated `GET /models`, one short Chat completion with `stream: true`,
reasoning replay, the exact error shapes for plan/quota exhaustion, and the
interaction between `thinking` / `reasoning_effort` passthrough and the
documented models. These require the user's authorized key and a paid account;
they are NOT_RUN for this change.