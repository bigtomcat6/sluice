# F2b coupled event codec format (v1)

Status: inactive pilot. This codec is linked and version-checked at startup, but
no production request path uses it. The existing Go live path is untouched.

## Shape

One `EventStream` handle owns one source decoder and one target encoder from the
existing `cross_stream` implementation. It deliberately does not use
`StreamTranslator`; framing and protocol semantics are reused independently.

```text
Go                         Rust single-owner handle
DecodeNext(chunk, eof) -> consumed + one source frame's ordered records
                          or need-input or clean end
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

- Every decoded record is copied into owned Rust values. The Go wrapper copies
  every policy-visible string into Go memory before returning; it never uses
  `unsafe.String` over Rust memory.
- The decoded-record view and the encode-frame view point into two separate
  Rust-owned arenas on the handle. A view is valid only until the next call that
  writes the same arena, or until `Close`. Callers that retain data copy it.
- Rust never stores a Go pointer. FFI inputs are borrowed for one synchronous
  call.
- `EncodeOne` consumes one stream-order index. Retained decoded records are
  released when encoded, when the handle is aborted, or on drop. A caller that
  decodes far ahead of encoding is bounded and receives a typed backpressure
  error rather than unbounded retention.

## Record envelope (v1, little-endian)

All scalars are fixed-width little-endian integers. Strings are referenced by
`(offset, length)` pairs relative to the string section; presence bits
distinguish an absent string from an empty one.

```text
header (24 bytes)
  u32 format_version = 1
  u32 record_count
  u32 string_bytes
  u32 model_offset            (relative to the string section)
  u32 model_len               (0 means no model observation or an empty one)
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

string section: string_bytes UTF-8 bytes
```

The model observation string, when present, occupies the end of the string
section. An empty model observation is encoded as offset `0`, length `0`; it
does not point past the string section. The record envelope is used in both
directions: Rust serializes one frame's records for Go, and Go materializes one
rewritten record for `EncodeOne`. A materialized envelope must carry exactly one
record; any other count is rejected before record fields are parsed or copied.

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
count over 4096, and a blob over 8 MiB. Copied string bytes are charged against
the string section with checked arithmetic, so overlapping ranges cannot
multiply materialized strings beyond the envelope. The whole encode-step
envelope is bounded at 32 MiB.

## Encode-step envelope (v1, little-endian)

```text
header (16 bytes)
  u32 format_version = 1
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
