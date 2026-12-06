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

Every executable fixture starts with `"format"`; format 1 is the normal version.
Before a case is replayed,
the loader must reject another version or an unknown top-level field. A fixture
listed exactly in the executing language's skip manifest is only inventoried by
its stable header until that entry is removed; see "Language skip manifests".
The scoped decision format 2 is described under "Format 2 (decision corpus)".
Files live in three directories:

| Directory | Purpose |
| --- | --- |
| `request/` | Inbound request -> target upstream request (path, important headers, body) |
| `response/` | Upstream JSON or raw stream -> client response, usage, terminal |
| `error/` | Upstream rejection, HTTP 200 error envelope, malformed/truncated response -> client error |

Only direct `.json` files in these directories are fixtures; nested directories
remain ignored as they were before M1. The two skip manifests are the only
root-level JSON exceptions.

Common fields are `format`, `kind` (matching the directory), `id` (unique,
lowercase `[a-z0-9._-]`), `description`, and `upstream_model`. `upstream_model`
is the route's provider wire model, written to the routing document before the
Core boots; it is not hardcoded by the runner. Synthetic client bodies use the
public route model `build`.

## Language skip manifests

Fixtures are written before every language can replay them. A language that does
not implement a fixture yet records that fact in its own manifest:

- `testdata/conformance/unimplemented-go.json`
- `testdata/conformance/unimplemented-rust.json`

Both files are always present. An empty skip list is exactly `[]`. The exact
schema is a JSON array of objects with only these two fields:

```json
[
  {
    "id": "response-same-openai-chat-text",
    "reason": "Rust response replay is not implemented yet"
  }
]
```

- `id` is one complete fixture ID from `request/`, `response/` or `error/`. It
  must match exactly, including case. Wildcards, glob patterns, paths, prefixes,
  suffixes, empty IDs and duplicate IDs are rejected.
- `reason` is a non-blank explanation. A missing, `null` or whitespace-only
  reason is rejected.
- Object keys are case-sensitive and may appear at most once. A duplicate key,
  including a repeated `id` or `reason`, a case alias such as `ID`, invalid
  UTF-8, trailing data, a JSON `null` root and a missing manifest are rejected.

The complete fixture corpus is inventoried by its stable header (`format`,
`kind`, `id` and `description`) before either manifest is read. Inventory
validation still rejects malformed JSON, duplicate or case-mismatched header
keys, invalid UTF-8, missing or non-positive common header fields, invalid IDs,
blank descriptions, wrong directory layout and duplicate IDs, including for
deferred fixtures. A malformed header is fatal even when the fixture is listed
in a skip manifest. Each manifest is then checked against that complete
inventory, so a stale entry cannot reference an unknown or removed fixture.

A deferred fixture may carry a later format version, a not-yet-registered
protocol ID or fields from a later schema; strict decoding and full schema
validation wait until its skip entry is removed. A fixture that is not listed in
the executing language's manifest always goes through the current strict
validation and fails normally if its version, protocol or fields do not match.
A fixture listed only in the other language's manifest is therefore still
strict-validated. Only a language's own manifest removes cases from its replay.
The Go runner validates both files and applies only `unimplemented-go.json`; the
Rust runner applies only `unimplemented-rust.json`.

### Fixture-first workflow

1. Add the fixture and its independently derived expectation first, and run the
   language being changed against it.
2. If that language cannot replay the new case yet, add exactly that fixture ID
   and a concrete reason to its skip manifest. While deferred, the fixture may
   use a later schema or a protocol the runner does not register yet, because
   only its stable header is validated. Keep it in the shared corpus and
   available to the other language and to coverage checks.
3. Remove the skip entry in the same change that implements the behavior. Do not
   delete, weaken or rewrite the fixture to make an implementation pass.
4. Never use a wildcard or a directory-level skip. A skipped fixture is still
   part of the corpus; its ID must stay in the inventory and its header must stay
   valid.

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

A request fixture whose synthetic body carries media replays with the trial
opaque-media permission; the plain-text corpus keeps masking and that permission
at their default off state. The Go admission normalizes a Chat tool-result image
into a user message before the media check, so the replay grants the permission
for that normalized body too.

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

These additions keep the executable corpus at format 1 and add no top-level
fields. Existing fixtures keep their meaning; format-1 runners predating the new
committed-error cases need to support those stream assertions to replay the
expanded corpus.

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

## Format 2 (decision corpus)

The decision conformance fixtures under `testdata/conformance/` use a scoped
format 2 for selected non-streaming response and error (preflight) cases. The
common fixture header and layout are unchanged. Use format 1 for requests and
ordinary HTTP errors. Both the Go Core replay and the Rust runner now support
the scoped format-2 decision response and preflight assertions.
`stream: false` is a fixture property, not a field to inject into the vendor
body. Exact-ID Go skips record missing replay support, not passing vendor or
conversion tests.

Format 2 is restricted to two non-streaming assertions:

- **`kind: response`:** same fields as format 1 except use `expect.body` (a
  JSON object) in place of `expect.response`, with `expect.status` and
  `expect.content_type`. Compare full client JSON structurally: exact object
  member sets, ordered arrays, same JSON types, and lossless numeric value
  comparison. No omitted fields are wildcards and no generated values may be
  silently normalized. `upstream_body` is still raw wire text.
- **`kind: error`, preflight:** retain `upstream`, `client`, `upstream_model`,
  `stream: false`, and `client_body`, omit `upstream_status` and
  `upstream_body`; require `expect.status`, `expect.error_code`, and
  `expect.upstream_sends: 0`. An optional `expect.error_message` asserts the
  exact public diagnostic; a format-1 decision response error may use the same
  field. The harness must observe no upstream send, not simulate one with
  status 0. `client_body` is a JSON object, or a JSON string whose decoded
  bytes are the raw request body when testing ill-formed or duplicate-key JSON.
  The string itself must not be sent as a JSON value.

A format-2 runner must strictly validate the case shape and reject unknown
fields. Do not add fields that change the format-1 wire shape; defer cases by
exact ID until a runner supports the requisite wire and assertion, and remove
the corresponding skip in the change that adds replay support.

### Exact format-2 comparison

Both runners compare the complete decoded client JSON value, never a
projected subset. Object member sets must be identical, arrays keep their order,
JSON types must match, and numbers compare by exact decimal value without a
floating-point round-trip: `1`, `1.0` and `1e0` are equal, while `0.1` and
`0.10000000000000001` are not. A number whose canonical form would exceed the
runner's signed 64-bit exponent range is rejected as a load or comparison error,
never wrapped or approximated. Missing members are not wildcards, and generated
identifiers, timestamps or model aliases are not normalized away. A case that
cannot state an exact value must be deferred by exact ID instead.

The preflight path is routed through request translation first. Its rejection is
observed before a dispatch record or send exists, so `expect.upstream_sends: 0`
counts real attempts and is never a synthesized status-0 response. A 2xx upstream
body, including a documented HTTP-200 safety block, goes through response
translation and must fail closed; a non-2xx reply goes through error
classification.

### Trusted per-fixture decision setup

Decision conversion needs target facts that the vendor body cannot prove:
whether the selected route independently accepts image media, structured
state/instructions/criteria, or box questions, and whether its model is the exact
pinned serving model. Neither runner trusts any of these by default. The only
source is the strict, exact-ID manifest
`testdata/conformance/setup/decision-routes.json`:

```json
{
  "format": 1,
  "fixtures": {
    "<fixture-id>": {
      "images": true,
      "structured": false,
      "boxes": false,
      "gemini_serving_model": "gemini-decision-1"
    }
  }
}
```

- The map key is one complete fixture ID. Unknown IDs, deferred IDs, empty
  entries, unknown fields and duplicate keys are setup errors.
- Omitted flags default to `false`; there is no family-, directory-, model- or
  protocol-wide grant.
- `gemini_serving_model` sets the exact-model fact and must equal the fixture's
  `upstream_model`. It is never read from `expect.body` or inferred from an alias.
- The file lives in `setup/`, not in `request/`, `response/` or `error/`, so it
  is not a fixture and cannot be replayed as one.

Capabilities are never derived from a protocol name, a model string or the
expected output. A fixture that needs a grant the documentation does not justify
must stay deferred rather than widening the setup implicitly.

## Adding a case

1. Add one JSON file under the matching directory with a new unique `id`, a
   valid header, synthetic input and the independently written expectation. Use
   `"format": 1` for a case the current runners execute; a deferred future
   schema is allowed only through the skip-manifest workflow above.
2. Run `go test ./tests/integration -run 'TestProtocolConformance' -count=1`
   while iterating, then `go run ./scripts/verify integration` before delivery.
   The integration entry and the existing `verify-pr` workflow already include
   this package; no new CI workflow is needed.
3. If the implementation is wrong, add the fixture first and report the
   mismatch. Do not edit the protocol conversion to make a guessed expectation
   pass, and do not encode a known-wrong behavior in the corpus.

Fixtures are the shared contract for later Go and Rust implementations. Keep
them self-describing, synthetic, and free of implementation function names.
