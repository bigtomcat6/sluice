# F2b coupled event codec format (v3)

Status: inactive pilot. This codec is linked and version-checked at startup, but
no production request path uses it. The existing Go live path is untouched.

## Shape

One `EventStream` handle owns one source decoder and one target encoder from the
existing `cross_stream` implementation. It deliberately does not use
`StreamTranslator`; framing and protocol semantics are reused independently.

```text
Go                            Rust single-owner handle
DecodeNext(chunk, eof)     -> consumed + one source frame's ordered records
                              and typed frame facts, or need-input or clean end
DecodeFrame(chunk, eof)    -> the same, with handle-local refs and one live frame
Emit(ref, mask, edits)     -> encode or split one live ref; the ref is not consumed
EmitValue(record)          -> encode a synthesized or detached-tail record
FinishFrame()              -> release the live frame's remaining refs
EncodeOne(index)           -> encode the retained record untouched
EncodeOne(index, rec)      -> encode a materialized rewrite; discard the retained copy
EndOutput()                -> one bounded target close/terminal step after clean EOF
Close()                    -> release the handle
```

The FIFO `DecodeNext`/`EncodeOne` path is unchanged. `DecodeFrame`, `Emit`,
`EmitValue` and `FinishFrame` are the session path and cannot be mixed with
`DecodeNext`/`EncodeOne` on one handle (the Rust handle refuses the first
crossing). Decoding never writes downstream bytes and never advances runtime
policy. A decoded frame is inert. The target terminal is produced only by
`EndOutput`, and only after the source's genuine terminal plus a clean transport
EOF. Each `Emit` and `EncodeOne` drains the target's bounded buffered steps, so a
mid-stream source error keeps the ordered valid prefix that was already decoded.
A decode failure stops further decoding and retains only records from frames
already returned; the caller may still emit that bounded prefix in order, but
`EndOutput` and any later emission return the stored failure and no terminal is
produced. `Close` releases the retained encoder state.

### Session refs

`DecodeFrame` returns one frame whose record indices are live, handle-local
references. A second frame is rejected until `FinishFrame` releases the current
one. This bounds live refs to one source frame and keeps phase/deferred-close
ordering deterministic.

`Emit` never consumes the reference. One record may be dropped (no call), emitted
once, or, when its target wire shape is a delta (text, thinking or tool
arguments), emitted many times with different replacement values. A structural
record (start, block start/end, tool start, signature, sealed reasoning, usage or
finish) owns an identity or lifecycle transition and may be emitted only once.
Emitting a later ref, or calling `FinishFrame`, drops every skipped record
without emitting it; a skipped record's phase prelude still reaches the encoder.
A stale ref, a ref outside the live frame, an unknown mask bit, a value without
its bit, a missing value for a set bit, or a field the emitted record kind does
not own fails before any byte or encoder state changes.

`EmitValue` encodes one caller-supplied record with no source ref. It is the
synthesized-record and detached-tail path between a clean EOF and `EndOutput`; a
live frame must be finished first so it cannot overtake that frame's emissions.

`FinishFrame` only releases refs. It never emits, never flushes the target's
deferred closes, and never reports a downstream commit.

## Ownership and lifetime

- Every decoded record and frame fact is copied into owned Rust values. The Go
  wrapper copies every record and fact string into Go memory before returning;
  it never uses `unsafe.String` over Rust memory and never retains the C view.
- The decoded-record view and the encode-frame view point into two separate
  Rust-owned arenas on the handle. A view is valid only until the next call that
  writes the same arena, or until `Close`. Callers that retain data copy it.
- Rust never stores a Go pointer. FFI inputs are borrowed for one synchronous
  call.
- `EncodeOne` consumes one stream-order index. Session refs are released when
  emitted past, when `FinishFrame` runs, when the handle is aborted, or on drop.
  A caller that decodes far ahead of encoding is bounded and receives a typed
  backpressure error rather than unbounded retention.

## Record envelope (v3, little-endian)

All scalars are fixed-width little-endian integers. Strings are referenced by
`(offset, length)` pairs relative to the string section; presence bits
distinguish an absent string from an empty one.

The layout grew incompatibly when typed frame facts crossed this boundary and
again when Responses phase and finite input-transformation facts were added.
Version `3` is deliberate: the startup format check must reject a stale v2
archive instead of reading the phase count as reserved and misparsing the
string section.

```text
header (32 bytes)
  u32 format_version = 3
  u32 record_count
  u32 string_bytes
  u32 model_offset            (relative to the string section)
  u32 model_len               (0 means no model observation or an empty one)
  u32 facts_offset            (blob-relative; must equal 32 + record_count*112)
  u32 facts_len               (64 + terminal_count*32 + phase_count*32
                               + transformation_count)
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
  6  u16 phase_count
  8  i64 answer_branch         meaningful with flag bit 2; 0 otherwise
  16 i64 usage_input
  24 i64 usage_cached_read
  32 i64 usage_output
  40 i64 usage_reasoning
  48 u32 facts_model_offset    (relative to the string section)
  52 u32 facts_model_len
  56 u32 terminal_count
  60 u32 transformation_count

terminal_sealed[terminal_count] (32 bytes each, source order)
  0  u32 id_offset             (relative to the string section)
  4  u32 id_len
  8  u32 encrypted_offset      (relative to the string section)
  12 u32 encrypted_len
  16 u64 item_index            (zero-based index in the terminal output array)
  24 u8  origin                1 chat, 2 responses, 3 messages, 4 gemini, 5 ollama
  25 [7]u8 reserved = 0

phases[phase_count] (32 bytes each, source order)
  0  u64 block                 stable item identity shared with the records
  8  u64 before_record         meaningful with byte 25; 0 otherwise
  16 u32 value_offset          (relative to the string section; value state only)
  20 u32 value_len
  24 u8  state                 1 explicit null, 2 string value (absent never crosses)
  25 u8  before_present        0 trailing phase, 1 apply before before_record
  26 [6]u8 reserved = 0

transformations[transformation_count] (1 byte each, source order)
  1 organization_mismatch, 2 end_user_mismatch, 3 model_mismatch,
  4 prefix_mismatch, 5 turn_boundary, 6 unknown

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

Responses assistant-message phases are copied from the frame that established or
changed them, in source order, and bounded to 4096 facts. `before_record` is the
record index the phase applies before; a trailing phase carries
`before_present = 0` and is applied before the next emission or terminal. An
absent phase member never produces a fact; an explicit null and an empty string
stay distinct. The caller replays the phase on the identified block and decides
whether a late change is its own event.

Finite Responses `input_transformations` reasons are copied from the frame's
finish record, in source order, and bounded to 4096 entries. Ids, actions and
free text never cross this boundary; an unrecognized reason becomes `unknown`.
The caller keeps them private and never writes them to a client.

The record envelope is used in both directions: Rust serializes one frame's
records and facts for Go, and Go materializes one rewritten record for
`EncodeOne`/`EmitValue`. A materialized envelope must carry exactly one record
and an all-zero 64-byte facts block; any other count or a non-empty fact section
is rejected before record fields are parsed or copied.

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
`64 + terminal_count*32 + phase_count*32 + transformation_count`, an unknown
phase state, an inconsistent before-presence/value, an unknown transformation
tag, unknown fact/usage bits, inconsistent usage presence/state, an unknown
terminal origin, and a terminal reserved byte. Copied string bytes are charged
against the string section with checked arithmetic, so overlapping ranges cannot
multiply materialized strings beyond the envelope. The whole encode-step
envelope is bounded at 32 MiB.

## Edit envelope (v3, little-endian)

`Emit` carries its finite replacement values in one 48-byte header followed by
the UTF-8 string section. The mask is a separate argument; a value without its
bit, a set bit without its value, or a field that cannot belong to the emitted
record kind fails before any byte is produced.

```text
header (48 bytes)
  0  u32 format_version = 3
  4  u16 presence              bit 0 text, 1 signature, 2 id, 3 name, 4 stop
  6  u16 reserved = 0
  8  u32 text_offset,      12 u32 text_len
  16 u32 signature_offset, 20 u32 signature_len
  24 u32 id_offset,        28 u32 id_len
  32 u32 name_offset,      36 u32 name_len
  40 u32 stop_offset,      44 u32 stop_len

string section: the selected UTF-8 values
```

The mask bits are: 1 text, 2 signature, 4 signature clear, 8 id, 16 name,
32 stop sequence, 64 stop sequence clear. Clear bits need no value and may not
be combined with their corresponding value bit. The reference is not consumed by
`Emit`.

## Encode-step envelope (v3, little-endian)

```text
header (16 bytes)
  u32 format_version = 3
  u32 frame_count
  u32 total_frame_bytes
  u32 flags                  bit 0 semantic, bit 1 terminal

frames[frame_count]
  u32 frame_len
  u8  frame[frame_len]
```

`semantic` is true only when the step carries actual downstream content (or the
genuine terminal). `terminal` is true only on the final step of `EndOutput`.

`EndOutput` never returns a step larger than 32 MiB. A final tail may contain
independently valid close/done records plus a large terminal snapshot whose
combined size crosses the bound; in that case an earlier call returns a
non-terminal prefix and retains the rest. The caller concatenates the steps in
order and keeps calling until one reports the terminal. A non-terminal step is
not success and does not mean the stream is complete. `FinishFrame` and every
ordinary emission never report a terminal.

## Decode states and typed errors

Decode state values: `1 frame`, `2 need input`, `3 clean end`.
Decode flags: bit 0 means the source frame carried its genuine terminal.
Cross-wire Chat and Gemini frames are untyped: a provider SSE event name is
ignored as envelope metadata rather than treated as content or a completion. A
named Chat `[DONE]` is still honored as the Chat terminal; the same sentinel
remains a protocol error for Gemini. The anthropic-messages and
openai-responses event name must still match the data `type`. A same-protocol
`EventStream` keeps the historical named-event rejection for Chat and Gemini.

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
| 13 | a stale, out-of-frame or structurally repeated session reference |
| 14 | an invalid session edit mask or value set |

Cross-wire source decoding ignores unknown object members, treats an explicit
null as an omitted member, defaults an unknown enum, and skips an unknown
content/tool/role/event variant without inventing a replacement. Tolerance is
enabled only when the source and target protocols differ; a same-protocol
`EventStream` keeps the strict source gates described above. If such a
skipped variant leaves no usable content at the source's genuine terminal, the
decode fails once with issue `unsupported source` and one of these fixed schema
details. The detail names the member pattern, never the upstream value.

Not every unrecognized value is a future variant. A known hosted Responses
output item (`web_search_call`, `file_search_call`, ...), a known Anthropic
server-side block (`server_tool_use`, `web_search_tool_result`, ...), and a
known terminal status that contradicts its event remain explicit source errors.
So does a present consumed value of the wrong type, such as a non-string
`incomplete_details.reason`. A text or refusal delta/done at a content-part
position whose content part was skipped is suppressed with that part, so its
fragment cannot become answer text through a known delta event type. A missing,
null or future `response.completed` status is treated as the incomplete length
outcome, never as success.

The schema details are:

| detail | schema path |
| --- | --- |
| 15 | openai-chat `choices[].delta.tool_calls[].type` |
| 16 | openai-chat `choices[].delta.tool_calls[].function.name` |
| 17 | anthropic-messages `content_block.type` |
| 18 | anthropic-messages `content_block.name` |
| 19 | anthropic-messages `delta.type` |
| 20 | openai-responses `content[].type` |
| 21 | openai-responses `output[].type` |
| 22 | openai-responses `summary[].type` |
| 23 | openai-responses `output[].name` |
| 24 | gemini `candidates[].content.parts[]` |
| 25 | gemini `candidates[].content.parts[].functionCall.name` |
| 26 | ollama `message.tool_calls[].function.name` |

Startup `Verify()` checks the linked event format version independently with
`sluice_event_codec_format_v1()`. It does not change `ABI_VERSION`, the decision
output layout, or the conversation request schema.

## Bounds

- source chunk: 8 MiB per call
- one source frame: 4096 records
- frame facts block: 64 bytes plus at most 4096 terminal sealed records (32
  bytes each), 4096 phase facts (32 bytes each) and 4096 transformations (1
  byte each)
- retained decoded records: 16384 records / 16 MiB, then typed backpressure
- queued framed source items: 16384
- record envelope: 8 MiB
- edit envelope: 8 MiB
- encode step: 32 MiB for the whole envelope (16-byte header, 4-byte length
  prefix per frame, and frame payload)
- target close/backlog drain: 131072 steps

The existing SSE and NDJSON framing bounds (line, event, partial line) still
apply. The existing per-stream interleaving waiting bound and in-flight budget
also apply; this pilot gives each handle its own 64 MiB budget.

## Pending full phase (not silently ready)

The following are deliberately outside this slice:

- production switch, runtime wiring, and policy integration;
- non-stream responses and the full response lifecycle;
- the gateway native stream adapter still refuses Responses/Gemini pairs and
  does not consume `DecodeFrame`/`Emit`; it still uses the FIFO `DecodeNext` and
  `EncodeOne` path. This codec exposes the phase and input-transformation facts,
  but the relay policy switch and client-visible application are pending;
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
