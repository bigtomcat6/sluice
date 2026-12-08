# F2b non-stream response event codec format (v1)

Status: ordinary non-stream backend. The decoder and encoder are linked and
version-checked at startup. The ordinary gateway non-stream path selects this
Rust event codec; the Go response adapter remains only the eligible raw
Responses success bypass validator. The `sluice_f2b_rust_response` tag does not
select a stream backend.

## Shape

One bounded source body is decoded once into owned facts, ordered mutable parts
and separate raw Responses bypass metadata. Encoding consumes only that owned
event revision; it never re-reads the source body and Go never parses an
upstream response document.

```text
Go                                  Rust
DecodeResponseEvents(source, body) -> fixed envelope: facts + ordered parts
                                      + raw Responses bypass
mutate parts and facts in Go ------>  (owned Go strings and byte slices)
EncodeResponseEvents(target, events, seed) -> complete target response body
```

The two directions use different Rust protocol functions:
`decode_response_events` and `encode_response_events_with_context`. The FFI
surface is `sluice_response_events_decode_v1`,
`sluice_response_events_encode_v1` (fixed deterministic context),
`sluice_response_events_encode_seeded_v1` (caller-supplied per-response identity
seed), `sluice_response_events_encode_seeded_clock_v1` (the same seed plus the
Go-formatted UTC encode instant), and `sluice_response_events_format_v1`.

## Ownership and lifetime

- Rust allocates one envelope or encoded body for a successful call. The caller
  copies what it needs and frees the exact `data`/`len` pair once with
  `sluice_ffi_buffer_free`.
- An error outcome reuses the same pair for one fixed UTF-8 diagnostic sentence.
  The sentence never contains an upstream value, response text or client field
  key.
- The output struct must not overlap either input range. Each call overwrites
  the whole struct and never reads or frees a previous pair; free any previous
  `data`/`len` before reusing the same struct, or that allocation leaks.
- The Go wrapper copies every fact, part string and cleaned-body byte before it
  releases the Rust allocation. It never uses `unsafe.String` over Rust memory.
- Inputs are borrowed for one synchronous call. Rust never stores a Go pointer.

## Envelope (v1, little-endian)

All scalars are fixed-width little-endian integers. Strings are referenced by
`(offset, length)` pairs relative to the single string section. A zero length
with a present bit is a deliberately empty value, not an absent one.

The additive v2 envelope uses the same fixed header and part size. Its only
difference is part bytes `88..96`, which carry the optional Responses
function-call `namespace` string (presence bit `512`). The v1 decode and encode
exports reject a v2 document and never emit the namespace lane; the v2 exports
accept and emit it. The original v1 layout below is unchanged.

```text
header (112 bytes)
  0   u32 format_version = 1 (v2 envelope: 2)
  4   u32 part_count
  8   u32 string_bytes
  12  u32 transformation_count
  16  u32 id_offset,           20 u32 id_len
  24  u32 model_offset,        28 u32 model_len
  32  u32 stop_offset,         36 u32 stop_len
  40  u32 cleaned_body_len
  44  u32 reserved = 0
  48  u8  source protocol tag
  49  u8  finish tag
  50  u16 flags
  52  u16 usage presence bits
  54  u16 reserved = 0
  56  u64 usage_input
  64  u64 usage_cached
  72  u64 usage_cache_write
  80  u64 usage_output
  88  u64 usage_reasoning
  96  16 bytes reserved = 0

parts[part_count] (128 bytes each)
  0   u8  part kind tag
  1   u8  origin protocol tag (0 = none)
  2   u8  phase state (0 absent, 1 null, 2 value)
  3   u8  reserved = 0
  4   u16 presence
  6   u16 reserved = 0
  8   u64 index
  16  u32 text_offset,          20 u32 text_len
  24  u32 id_offset,            28 u32 id_len
  32  u32 name_offset,          36 u32 name_len
  40  u32 arguments_text_offset, 44 u32 arguments_text_len
  48  u32 arguments_json_offset, 52 u32 arguments_json_len
  56  u32 signature_offset,     60 u32 signature_len
  64  u32 opaque_offset,        68 u32 opaque_len
  72  u32 phase_value_offset,   76 u32 phase_value_len
  80  u32 gemini_raw_offset,    84 u32 gemini_raw_len
  88  u32 namespace_offset,     92 u32 namespace_len (v2 only; v1 zero)
  96  32 bytes reserved = 0

transformations[transformation_count] (one byte each)
string section: string_bytes UTF-8 bytes
raw Responses cleaned body: cleaned_body_len bytes
```

Sections follow the header in that order. The exact envelope length must equal
`112 + part_count*128 + transformation_count + string_bytes + cleaned_body_len`.
Offsets are relative to the string section; the cleaned body is one separate
trailing byte range.

Flags:

| bit | meaning |
| --- | --- |
| 0 | usage member present |
| 1 | usage present but malformed; all counters unknown |
| 2 | raw Responses bypass present |
| 3 | cleaned Responses body present (requires bit 2) |
| 4 | stop sequence present |

Usage presence bits: `1 input`, `2 cached`, `4 cache write`, `8 output`,
`16 reasoning`. A bit distinguishes an absent counter from a present zero. If
the invalid flag is set, every usage bit must be clear.

Part presence bits:

| bit | field |
| --- | --- |
| 0 | text |
| 1 | id |
| 2 | name |
| 3 | arguments text |
| 4 | arguments JSON |
| 5 | signature |
| 6 | opaque |
| 7 | phase value |
| 8 | exact Gemini part JSON |

Part kinds: `1 Text`, `2 Thinking`, `3 ToolCall`, `4 GeminiOpaque`.

- `Text` always carries text and may carry a signature, the phase tri-state and a Responses message item id.
- `Thinking` always carries text and may carry a signature, opaque data and a Responses reasoning item id.
- `ToolCall` always carries an id and name; it may carry independent exact
  string and object argument forms and a signature.
- `GeminiOpaque` always carries its exact native Gemini JSON and no semantic
  fields.

Finish tags: `1 Stop`, `2 Length`, `3 ToolCalls`, `4 ContentFilter`,
`5 Refusal`.

Protocol tags: `1 openai-chat`, `2 openai-responses`,
`3 anthropic-messages`, `4 gemini`, `5 ollama`.

Transformation tags: `1 organization_mismatch`, `2 end_user_mismatch`,
`3 model_mismatch`, `4 prefix_mismatch`, `5 turn_boundary`, `6 unknown`.

## Raw Responses bypass projection

`openai-responses` is the only source that may carry bypass metadata. Three
states are distinct:

- no bypass metadata: the source was not `openai-responses`;
- bypass present, cleaned body absent: the caller's exact input bytes are
  already clean;
- bypass present, cleaned body present: private `input_transformations`
  diagnostics were removed, and the returned bytes are the exact cleaned body.

The cleaned body is copied as opaque bytes. Encoding ignores it; it is retained
only so one decode result can be sent back unchanged.

## Bounds and parser checks

- source body: 32 MiB
- ordered parts: 4096
- retained string section: 64 MiB
- ordered input transformations: 32 MiB (one byte per entry)
- raw cleaned Responses body: 32 MiB
- one encoded target response: 32 MiB
- whole envelope: 128 MiB plus the fixed part/header allowance

Every string is UTF-8, and every usage counter must not exceed `2^63-1`. Both
directions enforce those invariants and check the transformation-section bound
before allocating it.

The parser rejects unknown versions, reserved non-zero bytes, unknown tags,
unknown flags or presence bits, kind-inappropriate fields, inconsistent usage
flags, inconsistent bypass flags, non-UTF-8 strings, usage counters above
`2^63-1`, out-of-range offsets, and a length that does not exactly match the
section arithmetic. Every addition is checked. The v1 exports reject version 2
and the namespace presence bit; the additive v2 exports accept the namespace
lane and still apply every other check.

Copied string bytes are charged against the string section, so two fields that
point at the same bytes cannot multiply materialized Go or Rust strings beyond
the envelope. The same copy budget covers id, model, stop sequence, every part
field and the cleaned body is bounded separately.

## Versioning

`sluice_response_events_format_v1` reports this envelope's version. Startup
`Verify()` checks it independently from `ABI_VERSION` and from the stream event
format. A distinct response format does not rev the decision ABI; adding this
surface left the existing decision, conversation and stream layouts unchanged.

`sluice_response_events_format_v2` reports the additive namespace-carrying
version. The v1 decode/encode exports remain byte-identical and reject a v2
document; the gateway's ordinary response path uses the v2 instances
(`decode_v2`, `encode_seeded_clock_names_v1`) so source namespaces survive the
privacy edit round-trip. The v2 functions keep the same no-overlap precondition
as their v1 counterparts: output memory must not overlap any input range.

## Generated and preserved identities

The encoder never reuses a source envelope identity. It generates the target
envelope identity unless the caller supplies `response_id`, and it always
regenerates Responses message and function-call item IDs. A source message ID is
not reused even when it already has the target's `msg_` plus 24-hex-digit shape.

A non-empty source reasoning-item ID is preserved exactly; a non-empty
tool-call ID is preserved apart from the target's existing sanitization. Only an
empty source value is generated. Generated values use Go's target prefix and
24 lowercase hex digits. The deterministic encode export uses a fixed identity
sequence for fixtures. The seeded exports carry the Go caller's per-response
128-bit seed so independently encoded responses do not repeat the same
generated identities; the clocked seeded export also carries the exact Go
`time.Time.UTC().Format(time.RFC3339Nano)` instant used by Ollama, and both
seeded exports generate the same identities for the same seed.

Rust never reads or formats a clock for Ollama's `created_at`. The clocked
seeded export receives a non-empty UTC string already formatted by Go and copies
it verbatim; fixed-context and identity-only seeded calls keep the deterministic
fixture value `1970-01-01T00:00:00Z`.

## Known parity gaps (deliberately not claimed)

This codec is not yet a byte-for-byte replacement for the Go live path. The
following are documented gaps; tests must not normalize them away or pretend
they are equal.

- Foreign reasoning: Rust rejects signatures and sealed reasoning that cannot
  cross into a target family instead of dropping them. The Go live path may
  carry or drop such history under its own policy.
- Strictness: Rust accepts only the explicitly listed successful response
  shapes and fields. Unknown fields, duplicate keys and malformed counters are
  typed refusals, while the Go live path may accept a broader set of bodies.
- Native Gemini media and server-tool parts: the strict decoder currently
  rejects shapes such as `inlineData`, `fileData` and executable code instead
  of retaining them as opaque parts. An opaque part constructed by the runtime
  can still cross the envelope, but it may only be emitted to Gemini.
- Streaming: this format covers complete non-stream responses only. The stream
  event codec is separate and keeps its own handle and bounds.
- Error parity: the codec reports typed issue codes and fixed diagnostics; it
  does not yet reproduce every HTTP status, retry, commit or fallback decision
  of the Go gateway.
