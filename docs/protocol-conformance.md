# Protocol conformance fixtures

`testdata/conformance/` is the language-neutral, versioned corpus for the five
conversation protocols (`openai-chat`, `openai-responses`,
`anthropic-messages`, `gemini`, `ollama`). Every file is inert JSON: it names
synthetic inputs and the observable wire result, never a real credential, user
path, URL, or executable step. The Go runner replays each fixture through the
real Core data listener and an owned loopback upstream, so it exercises
admission, routing, assembly, conversion, relay and the client wire without
calling internal conversion entry points.

## Version and layout

Every file starts with `"format": 1`. A loader must reject another version or
an unknown top-level field. Files live in three directories:

| Directory | Purpose |
| --- | --- |
| `request/` | Inbound request -> target upstream request (path, important headers, body) |
| `response/` | Upstream JSON or raw stream -> client response, usage, terminal |
| `error/` | Upstream rejection, HTTP 200 error envelope, malformed/truncated response -> client error |

Common fields are `format`, `kind` (matching the directory), `id` (unique,
lowercase `[a-z0-9._-]`), `description`, and `upstream_model`. `upstream_model`
is the route's provider wire model, written to the routing document before the
Core boots; it is not hardcoded by the runner. Synthetic client bodies use the
public route model `build`.

## Request fixtures

Required: `inbound`, `target`, `upstream_model`, `stream`, `client_body`,
`expect.path`, `expect.headers`, `expect.body`. Optional:
`expect.absent_headers`.

- `expect.path` is the exact upstream path, including Gemini's model and
  `?alt=sse`.
- `expect.headers` lists only the protocol-important request headers. Header
  names are matched case-insensitively. `{{provider_key}}` expands to the
  fixture's synthetic provider credential; transport headers such as
  `User-Agent`, `Content-Length` and `Accept-Encoding` are not fixture values.
- `expect.absent_headers` names credential carriers that the target protocol
  must not receive, for example `Authorization` on an Anthropic target and
  `x-api-key` on an OpenAI target. The runner checks actual header presence, not
  only a missing string value.
- `expect.body` is canonical JSON: object member order and insignificant
  whitespace do not matter. A JSON string that contains an object (tool-call
  `arguments`) is compared as an embedded JSON value with insignificant
  whitespace ignored, but its native outer type stays a string; a string never
  equals an actual object or array.

## Response fixtures

Required: `upstream`, `client`, `upstream_model`, `stream`, `client_body`,
`upstream_body`, `expect.status`, `expect.content_type`, `expect.response`.

Streaming fixtures use strict SSE framing: every event must end with a blank
line, and Messages/Responses events must carry an `event:` name equal to the
data object's `type`. The D2 check is intentionally separate from the legacy
shared parser, which tolerates a final unterminated frame.

`expect.response` describes client-visible semantics, not generated
identifiers or timestamps:

- `model`, `text`, `finish_reason`.
- `tool_calls[]`: `name`, `arguments` (JSON text); an empty `id` asserts a
  non-empty generated ID rather than a missing one.
- `usage`: `input`, `cached`, `cache_write`, `output`, `reasoning`, `total`.
  An omitted counter is unknown; a present `0` is a known zero. This is how
  cache reads/writes stay explicit instead of becoming zero.
- `terminal` is required for streams and forbidden for non-stream responses.

For native clients the runner reads these values from the client's own wire
response. For raw/legacy Chat-to-Chat responses the values come from the same
client envelope.

## Error fixtures

Required: `upstream`, `client`, `upstream_model`, `stream`,
`upstream_status`, `client_body`, `upstream_body`, `expect.status`.

The expectation names the protocol's stable error surface rather than localized
message text:

- Chat and Responses: `expect.error_code` (`error.code`).
- Anthropic: `expect.error_type` (`error.type`).
- Gemini: `expect.wire_status` (`error.status`).
- Ollama exposes only a message string, so assert `expect.status` and
  `message_nonempty`.
- Optional: `text` (client text delivered before a committed stream error; only
  valid for a 200 stream), `retry_after`, `forbidden_substrings` (leak checks),
  `allow_read_error` (a committed stream may abort), and `terminal_absent` (a
  failed stream must not synthesize a success terminal).
- For a committed 200 stream, assert the final native error frame: Chat and
  Responses use `stream_error_code`, Messages uses `error_type`, Gemini uses
  `wire_status`, and Ollama uses `message_nonempty` on its NDJSON error line.
  If the streaming request fails before commit with a non-200 status, the
  error expectations still apply to the HTTP JSON error envelope.

The corpus remains format 1 with no new top-level fields. Existing fixtures
keep their meaning; format-1 runners predating the new committed-error cases
need to support those stream assertions to replay the expanded corpus.

### Streaming read boundaries

Network reads must not decide the client result. For every streaming error
fixture, the runner replays the same `upstream_body` twice through isolated real
Cores: once with the complete body delivered in one upstream read, and once with
one completed protocol frame per read. Both client outcomes must match in
HTTP status, content type, and whether the client read fails. A committed 200
stream compares the ordered SSE or NDJSON frames after normalizing generated
IDs and creation timestamps. A pre-commit HTTP error compares the JSON
structure and values, ignoring only the generated correlation ID value.
Paired text-then-error fixtures cover all five client ingresses and all five
upstream origins, and assert the delivered prefix with `expect.text`.

The decoder returns frames it completed before a failing frame in the same
`Feed`, and the relay processes that prefix before applying the failure. A valid
prefix that reaches the client's first data frame therefore commits exactly as
it would when the frames arrive in separate reads: the real 200 status and text
stay, followed by the client protocol's existing sanitized in-stream error frame
or abort. A prefix with no committable client data keeps the pre-commit error
envelope. The legacy same-protocol Chat relay keeps its existing ordered-frame
abort behavior. If the request is cancelled while delivering the prefix, the
relay preserves the cancellation and emits no later in-stream error.

## Adding a case

1. Add one JSON file under the matching directory with a new unique `id`,
   `"format": 1`, synthetic input and the independently written expectation.
2. Run `go test ./tests/integration -run 'TestProtocolConformance' -count=1`
   while iterating, then `go run ./scripts/verify integration` before delivery.
   The integration entry and the existing `verify-pr` workflow already include
   this package; no new CI workflow is needed.
3. If the implementation is wrong, add the fixture first and report the
   mismatch. Do not edit the protocol conversion to make a guessed expectation
   pass, and do not encode a known-wrong behavior in the corpus.

Fixtures are the shared contract for later Go and Rust implementations. Keep
them self-describing, synthetic, and free of implementation function names.
