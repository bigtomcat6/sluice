# F2b coupled event codec format (v2)

Status: inactive pilot. This codec is linked and version-checked at startup, but
no production request path uses it. The existing Go live path is untouched.

## Shape

One `EventStream` handle owns one source decoder and one target encoder from the
existing `cross_stream` implementation. It deliberately does not use
`StreamTranslator`; framing and protocol semantics are reused independently.

```text
Go                         Rust single-owner handle
DecodeNext(chunk, eof) -> consumed + one source frame's ordered records
                          and typed frame facts, or need-input or clean end
EncodeOne(index)       -> encode the retained record untouched
EncodeOne(index, rec)  -> encode a materialized rewrite; discard the retained copy
EndOutput()            -> target closes and terminal, only after clean EOF
Close()                -> release the handle
```

Decoding never writes downstream bytes and never advances runtime policy.
A decoded frame is inert. The target terminal is produced only by `EndOutput`,
and only after the source's genuine terminal plus a clean transport EOF. Each
`EncodeOne` also drains the target's bounded buffered steps, so a mid-stream
source error keeps the ordered valid prefix that was already decoded. A decode
failure stops further decoding and retains only records from frames already
returned; the caller may still encode that bounded prefix in order, but
`EndOutput` and any later encode return the stored failure and no terminal is
produced. `Close` releases the retained encoder state.

## Ownership and lifetime

- Every decoded record and frame fact is copied into owned Rust values. The Go
  wrapper copies every record and fact string into Go memory before returning;
  it never uses `unsafe.String` over Rust memory and never retains the C view.
- The decoded-record view and the encode-frame view point into two separate
  Rust-owned arenas on the handle. A view is valid only until the next call that
  writes the same arena, or until `Close`. Callers that retain data copy it.
- Rust never stores a Go pointer. FFI inputs are borrowed for one synchronous
  call.
- `EncodeOne` consumes one stream-order index. Retained decoded records are
  released when encoded, when the handle is aborted, or on drop. A caller that
  decodes far ahead of encoding is bounded and receives a typed backpressure
  error rather than unbounded retention.

## Record envelope (v2, little-endian)

All scalars are fixed-width little-endian integers. Strings are referenced by
`(offset, length)` pairs relative to the string section; presence bits
distinguish an absent string from an empty one.

The layout grew incompatibly when typed frame facts crossed this boundary.
Version `2` is deliberate: the startup format check must reject a stale v1
archive instead of reading the facts offset as `reserved` and misparsing the
string section.

```text
header (32 bytes)
  u32 format_version = 2
  u32 record_count
  u32 string_bytes
  u32 model_offset            (relative to the string section)
  u32 model_len               (0 means no model observation or an empty one)
  u32 facts_offset            (blob-relative; must equal 32 + record_count*112)
  u32 facts_len               (64 + terminal_count*32)
  u32 reserved = 0

records[record_count] (112 bytes each)
  0   u8  tag
  1   u8  block_kind          BlockStart only
  2   u8  finish_reason       Finish only
  3   u8  reserved = 0
  4   u16 presence
  6   u16 reserved = 0
  8   u64 block
  16  u64 stream_record_index  (identity for EncodeOne)
  24  u64 tool_index           ToolStart / ToolArgs only
  32  u64 usage_input
  40  u64 usage_output
  48  u64 usage_cached_read
  56  u64 usage_cache_write
  64  u64 usage_reasoning
  72  u32 text_offset,      76 u32 text_len
  80  u32 signature_offset, 84 u32 signature_len
  88  u32 id_offset,        92 u32 id_len
  96  u32 name_offset,     100 u32 name_len
  104 u32 stop_offset,     108 u32 stop_len

facts (64 bytes)
  0  u16 flags                 bit 0 model channel present
                               bit 1 usage channel present
                               bit 2 answer branch present
                               bit 3 dropped-tool marker
                               bit 4 recovered fact
  2  u8  payload               0 absent, 1 JSON payload, 2 Chat [DONE]
  3  u8  model_tag             0 absent declaration, 1 declared, 2 invalid
  4  u8  usage_state           0 missing, 1 partial, 2 complete, 3 invalid
  5  u8  usage_present         bit 0 input, 1 cached read, 2 output, 3 reasoning
  6  u16 reserved = 0
  8  i64 answer_branch         meaningful with flag bit 2; 0 otherwise
  16 i64 usage_input
  24 i64 usage_cached_read
  32 i64 usage_output
  40 i64 usage_reasoning
  48 u32 facts_model_offset    (relative to the string section)
  52 u32 facts_model_len
  56 u32 terminal_count
  60 u32 reserved = 0

terminal_sealed[terminal_count] (32 bytes each, source order)
  0  u32 id_offset             (relative to the string section)
  4  u32 id_len
  8  u32 encrypted_offset      (relative to the string section)
  12 u32 encrypted_len
  16 u64 item_index            (zero-based index in the terminal output array)
  24 u8  origin                1 chat, 2 responses, 3 messages, 4 gemini, 5 ollama
  25 [7]u8 reserved = 0

string section: string_bytes UTF-8 bytes
```

The legacy `model_len` convenience channel keeps its v1 meaning: only the first
distinct model observed on the stream is written, and an empty observation is
offset `0`, length `0`. The facts block carries the per-frame declaration
separately, including its absent/declared/invalid state, so a repeated model is
not lost and an invalid declaration is not collapsed into absence.

Usage counters come from the lexical-faithful native observation. A nil counter
stays absent; `missing` is not zero and `invalid` carries no counters. A
non-empty Chat `[DONE]` marker is payload tag `2`: its model channel is observed
and empty, it has no usage channel, and it records the ordinary recovery fact.
A payloadless synthetic EOF result returns no frame and therefore no facts.

Sealed reasoning is copied only from a terminal Responses output snapshot, in
source order, and bounded to 4096 records. It preserves the original item id,
its zero-based output index and the owning protocol. The caller still filters
already-seen items and decides whether to synthesize an event.

The record envelope is used in both directions: Rust serializes one frame's
records and facts for Go, and Go materializes one rewritten record for
`EncodeOne`. A materialized envelope must carry exactly one record and an
all-zero facts block; any other count is rejected before record fields are
parsed or copied.

Presence bits:

| bit | field |
| --- | --- |
| 0 | text |
| 1 | signature |
| 2 | id |
| 3 | name |
| 4 | stop sequence |
| 5 | usage input |
| 6 | usage output |
| 7 | usage cached read |
| 8 | usage cache write |
| 9 | usage reasoning |

Tags: `1 Start`, `2 BlockStart`, `3 Text`, `4 Thinking`, `5 Signature`,
`6 Opaque`, `7 ToolStart`, `8 ToolArgs`, `9 BlockEnd`, `10 Usage`,
`11 Finish`.

Block kinds: `1 Text`, `2 Thinking`, `3 Tool`.
Finish reasons: `1 Stop`, `2 Length`, `3 ToolCalls`, `4 ContentFilter`,
`5 Refusal`.

The parser rejects unknown tags, unknown presence bits, kind-inappropriate
fields, out-of-range offsets, non-UTF-8 strings, a non-zero reserved field, a
count over 4096, and a blob over 8 MiB. It also rejects a facts offset that is
not exactly after the record section, a facts length that is not exactly
`64 + terminal_count*32`, a terminal count over 4096, unknown fact/usage bits,
inconsistent usage presence/state, an unknown terminal origin, and a terminal
reserved byte. Copied string bytes are charged against the string section with
checked arithmetic, so overlapping ranges cannot multiply materialized strings
beyond the envelope. The whole encode-step envelope is bounded at 32 MiB.

## Encode-step envelope (v2, little-endian)

```text
header (16 bytes)
  u32 format_version = 2
  u32 frame_count
  u32 total_frame_bytes
  u32 flags                  bit 0 semantic, bit 1 terminal

frames[frame_count]
  u32 frame_len
  u8  frame[frame_len]
```

`semantic` is true only when the step carries actual downstream content (or the
genuine terminal). `terminal` is true only on the step returned by `EndOutput`.

## Decode states and typed errors

Decode state values: `1 frame`, `2 need input`, `3 clean end`.
Decode flags: bit 0 means the source frame carried its genuine terminal.
Chat and Gemini named SSE events are rejected before data handling, including a
named `[DONE]` sentinel, matching the Go baseline.

No provider sentence or request value crosses the boundary. Errors are a fixed
issue plus a numeric detail:

| code | issue |
| --- | --- |
| 1 | malformed |
| 2 | truncated |
| 3 | unsupported source |
| 4 | unrepresentable |
| 5 | order |
| 6 | state |
| 7 | backpressure |
| 8 | too large |
| 9 | upstream failed |

An upstream-failed issue means the source protocol recognized its own failure
frame; it is not a malformed or unsupported frame. The detail names only the
fixed recognized shape:

| detail | shape |
| --- | --- |
| 10 | a non-null top-level `error` member (openai-chat, gemini, ollama) |
| 11 | an openai-responses `response.failed` terminal |
| 12 | a typed `error` stream event (openai-responses, anthropic-messages) |

Startup `Verify()` checks the linked event format version independently with
`sluice_event_codec_format_v1()`. It does not change `ABI_VERSION`, the decision
output layout, or the conversation request schema.

## Bounds

- source chunk: 8 MiB per call
- one source frame: 4096 records
- frame facts block: 64 bytes plus at most 4096 terminal sealed records (32
  bytes each)
- retained decoded records: 16384 records / 16 MiB, then typed backpressure
- queued framed source items: 16384
- record envelope: 8 MiB
- encode step: 32 MiB for the whole envelope (16-byte header, 4-byte length
  prefix per frame, and frame payload)
- target close/backlog drain: 131072 steps

The existing SSE and NDJSON framing bounds (line, event, partial line) still
apply. The existing per-stream interleaving waiting bound and in-flight budget
also apply; this pilot gives each handle its own 64 MiB budget.

## Pending full phase (not silently ready)

The following are deliberately outside this first slice:

- production switch, runtime wiring, and policy integration;
- non-stream responses and the full response lifecycle;
- the gateway native stream adapter still has to consume these typed facts in
  place of its Go JSON observation; this codec provides the facts, not the
  relay policy switch;
- `InputTransformations` and the full non-stream response-fact surface stay
  outside the stream facts block;
- broader transformations beyond the pilot Chat/Messages and cross pairs the
  existing codec naturally covers;
- Gemini provenance/signature semantics and complete Gemini parity;
- error parity with the Go live path (status, headers, retry/commit rules);
  an upstream error frame maps to a fixed `upstream failed` signal with a
  bounded native-shape detail. The gateway comparator maps that signal to the
  Go `upstream_failed` protocol identity, including when one whole read drains
  the valid prefix and the later error together. The signal still carries no
  provider message, finite failure class or fallback/cooldown decision, so
  those parity aspects remain pending;
- exact production bounds for shared budgets, retained state, and arenas;
- a shared process-wide in-flight budget across handles;
- full event coverage/ordering proofs against every conformance corpus;
- performance acceptance. The Go benchmark reports the pilot cross path for
  4096 text deltas and 1 MiB fragmented tool arguments, but no gate has been
  set.
