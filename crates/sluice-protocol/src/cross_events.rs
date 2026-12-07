// SPDX-License-Identifier: Apache-2.0
//! Incremental, single-owner event codec for the F2b FFI slice.
//!
//! This module deliberately wraps the existing source [`Decoder`] and target
//! [`Encoder`] rather than the combined [`crate::cross_stream::StreamTranslator`].
//! A caller owns one stream handle, feeds source bytes one bounded chunk at a
//! time, and decides the order in which decoded records reach the target
//! encoder. Decoding never writes downstream bytes and never advances runtime
//! policy. Encoding is explicit: a decoded record may be encoded untouched by
//! its stream-order index, or rewritten and encoded as a materialized record.
//!
//! Ownership: every decoded record is copied into owned Rust values before it
//! is returned. Retained records are owned by this handle and are released when
//! encoded, when the stream is aborted, or when the handle is dropped. No Go
//! pointer or view is ever retained by Rust.
//!
//! Each returned frame also carries typed facts projected from the same strict
//! source parse ([`DecodedFrameFacts`]): the model and usage observation, the
//! answer branch, the dropped-tool marker, terminal-only sealed reasoning,
//! Responses assistant-message phases, the finite input-transformation reasons
//! and recovery coverage. They are attached chronologically and never move
//! record order or a caller policy decision.
//!
//! Terminal ordering: the target terminal frame is produced only by
//! [`EventStream::end_output`], and only after a clean source EOF. No encode
//! step before that point can carry a terminal.

use std::collections::VecDeque;
use std::sync::Arc;

use serde_json::value::RawValue;
use serde_json::Value;

use crate::adapter::{
    project_native_frame, AdapterConversion, AdapterError, NativeFrameContext, TerminalReasoning,
};
use crate::cross_stream::{
    BlockId, BlockKind as CoreBlockKind, Decoder, Encoder, Event, EventList, Finish as CoreFinish,
    InFlightByteBudget, Tokens, DEFAULT_MESSAGES_MAX_WAITING_TOOL_BYTES,
    MAX_IN_FLIGHT_WAITING_BYTES,
};
use crate::ndjson::{NdjsonDecoder, NdjsonItem};
use crate::response_events::{InputTransformation, ResponsePhase};
use crate::sse::{SseDecoder, SseItem};
use crate::usage::native::{
    model_observation, observe, usage_observation, usage_observation_raw, NativeModelObservation,
    NativeObservation, NativePayload, NativeUsageObservation,
};
use crate::Protocol;

/// Largest source chunk accepted by one decode call. A single SSE frame is
/// bounded much lower by the existing framing decoders.
pub const EVENT_STREAM_MAX_CHUNK_BYTES: usize = 8 * 1024 * 1024;

/// Largest number of records one source frame may decode into.
pub const EVENT_STREAM_MAX_FRAME_RECORDS: usize = 4096;

/// Decoded-but-not-encoded records retained for the untouched-index path.
pub const EVENT_STREAM_MAX_RETAINED_RECORDS: usize = 16_384;
pub const EVENT_STREAM_MAX_RETAINED_BYTES: usize = 16 * 1024 * 1024;

/// Framed source items waiting to be returned one frame per decode call.
pub const EVENT_STREAM_MAX_QUEUED_ITEMS: usize = 16_384;

/// Largest complete serialized output step assembled by one encode/end call:
/// the 16-byte step header, one 4-byte length prefix per frame, and the frame
/// payloads.
pub const EVENT_STREAM_MAX_STEP_BYTES: usize = 32 * 1024 * 1024;

const EVENT_STREAM_STEP_HEADER_BYTES: usize = 16;
const EVENT_STREAM_STEP_FRAME_HEADER_BYTES: usize = 4;

/// Bound on target close/backlog steps drained by one `end_output` call.
pub const EVENT_STREAM_MAX_END_STEPS: usize = 131_072;

/// Bound on Messages target close frames held back for Go's close-at-next-block
/// or end() ordering. Reaching the bound releases them in the current step
/// rather than retaining an unbounded count for a long stream.
pub const EVENT_STREAM_MAX_DEFERRED_CLOSES: usize = 4096;

/// Fixed, non-textual error identity. No upstream value, model, tool name or
/// diagnostic sentence crosses this boundary.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EventCodecIssue {
    Malformed,
    Truncated,
    UnsupportedSource,
    Unrepresentable,
    Order,
    State,
    Backpressure,
    TooLarge,
    UpstreamFailed,
}

/// Stable detail codes that name the failing boundary without carrying text.
pub const EVENT_DETAIL_NONE: u16 = 0;
pub const EVENT_DETAIL_FRAMING: u16 = 1;
pub const EVENT_DETAIL_JSON: u16 = 2;
pub const EVENT_DETAIL_TERMINAL: u16 = 3;
pub const EVENT_DETAIL_EVENT: u16 = 4;
pub const EVENT_DETAIL_TARGET: u16 = 5;
pub const EVENT_DETAIL_ORDER: u16 = 6;
pub const EVENT_DETAIL_RETAINED: u16 = 7;
pub const EVENT_DETAIL_OUTPUT: u16 = 8;
pub const EVENT_DETAIL_VERSION: u16 = 9;
/// A recognized native upstream failure whose protocol shape is a non-null
/// `error` member (Chat, Gemini, Ollama).
pub const EVENT_DETAIL_UPSTREAM_ERROR: u16 = 10;
/// A recognized native upstream failure whose protocol shape is an
/// openai-responses `response.failed` terminal.
pub const EVENT_DETAIL_UPSTREAM_FAILED: u16 = 11;
/// A recognized native upstream failure whose protocol shape is a typed
/// `error` stream event (openai-responses, anthropic-messages).
pub const EVENT_DETAIL_ERROR_EVENT: u16 = 12;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct EventCodecError {
    pub issue: EventCodecIssue,
    pub detail: u16,
}

impl EventCodecError {
    pub const fn new(issue: EventCodecIssue, detail: u16) -> Self {
        Self { issue, detail }
    }
}

/// Stable public block channel. Mirrors the internal streaming IR.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EventBlockKind {
    Text = 1,
    Thinking = 2,
    Tool = 3,
}

impl EventBlockKind {
    pub fn from_tag(tag: u8) -> Option<Self> {
        match tag {
            1 => Some(Self::Text),
            2 => Some(Self::Thinking),
            3 => Some(Self::Tool),
            _ => None,
        }
    }

    pub const fn tag(self) -> u8 {
        self as u8
    }
}

impl From<CoreBlockKind> for EventBlockKind {
    fn from(value: CoreBlockKind) -> Self {
        match value {
            CoreBlockKind::Text => Self::Text,
            CoreBlockKind::Thinking => Self::Thinking,
            CoreBlockKind::Tool => Self::Tool,
        }
    }
}

impl From<EventBlockKind> for CoreBlockKind {
    fn from(value: EventBlockKind) -> Self {
        match value {
            EventBlockKind::Text => Self::Text,
            EventBlockKind::Thinking => Self::Thinking,
            EventBlockKind::Tool => Self::Tool,
        }
    }
}

/// Stable public finish reason. Mirrors the internal streaming IR.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EventFinish {
    Stop = 1,
    Length = 2,
    ToolCalls = 3,
    ContentFilter = 4,
    Refusal = 5,
}

impl EventFinish {
    pub fn from_tag(tag: u8) -> Option<Self> {
        match tag {
            1 => Some(Self::Stop),
            2 => Some(Self::Length),
            3 => Some(Self::ToolCalls),
            4 => Some(Self::ContentFilter),
            5 => Some(Self::Refusal),
            _ => None,
        }
    }

    pub const fn tag(self) -> u8 {
        self as u8
    }
}

impl From<CoreFinish> for EventFinish {
    fn from(value: CoreFinish) -> Self {
        match value {
            CoreFinish::Stop => Self::Stop,
            CoreFinish::Length => Self::Length,
            CoreFinish::ToolCalls => Self::ToolCalls,
            CoreFinish::ContentFilter => Self::ContentFilter,
            CoreFinish::Refusal => Self::Refusal,
        }
    }
}

impl From<EventFinish> for CoreFinish {
    fn from(value: EventFinish) -> Self {
        match value {
            EventFinish::Stop => Self::Stop,
            EventFinish::Length => Self::Length,
            EventFinish::ToolCalls => Self::ToolCalls,
            EventFinish::ContentFilter => Self::ContentFilter,
            EventFinish::Refusal => Self::Refusal,
        }
    }
}

/// One typed usage observation. `None` stays absent; it is never replaced by
/// zero.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct EventUsage {
    pub input: Option<u64>,
    pub output: Option<u64>,
    pub cached_read: Option<u64>,
    pub cache_write: Option<u64>,
    pub reasoning: Option<u64>,
}

/// One owned decoded record. Every string is owned by this value; a caller may
/// rewrite any field and materialize the record for encoding.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum EventRecord {
    Start,
    BlockStart {
        block: u64,
        kind: EventBlockKind,
    },
    Text {
        block: u64,
        text: String,
        signature: Option<String>,
    },
    Thinking {
        block: u64,
        text: String,
    },
    Signature {
        block: u64,
        signature: String,
    },
    Opaque {
        block: u64,
        data: String,
    },
    ToolStart {
        block: u64,
        index: u64,
        id: String,
        name: String,
        signature: Option<String>,
    },
    ToolArgs {
        block: u64,
        index: u64,
        text: String,
    },
    BlockEnd {
        block: u64,
    },
    Usage(EventUsage),
    Finish {
        finish: EventFinish,
        stop_sequence: Option<String>,
    },
}

impl EventRecord {
    /// Convert one encoder-relevant internal event into its owned public form.
    /// A phase update has no public record of its own: it is applied by the
    /// retained encode path and reported through [`DecodedFrameFacts::phases`].
    pub(crate) fn from_event(event: &Event) -> Option<Self> {
        Some(match event {
            Event::Start => Self::Start,
            Event::BlockStart { block, kind } => Self::BlockStart {
                block: block.0,
                kind: (*kind).into(),
            },
            Event::Text {
                block,
                text,
                signature,
            } => Self::Text {
                block: block.0,
                text: text.clone(),
                signature: signature.clone(),
            },
            Event::Thinking { block, text } => Self::Thinking {
                block: block.0,
                text: text.clone(),
            },
            Event::Signature { block, signature } => Self::Signature {
                block: block.0,
                signature: signature.clone(),
            },
            Event::Opaque { block, data } => Self::Opaque {
                block: block.0,
                data: data.clone(),
            },
            Event::ToolStart {
                block,
                index,
                id,
                name,
                signature,
            } => Self::ToolStart {
                block: block.0,
                index: *index as u64,
                id: id.clone(),
                name: name.clone(),
                signature: signature.clone(),
            },
            Event::ToolArgs { block, index, text } => Self::ToolArgs {
                block: block.0,
                index: *index as u64,
                text: text.clone(),
            },
            Event::BlockEnd { block } => Self::BlockEnd { block: block.0 },
            Event::Phase { .. } => return None,
            Event::Usage(tokens) => Self::Usage(EventUsage {
                input: tokens.input,
                output: tokens.output,
                cached_read: tokens.cached_read,
                cache_write: tokens.cache_write,
                reasoning: tokens.reasoning,
            }),
            Event::Finish {
                finish,
                stop_sequence,
                input_transformations: _,
            } => Self::Finish {
                finish: (*finish).into(),
                stop_sequence: stop_sequence.clone(),
            },
        })
    }

    /// Convert a caller-supplied record back into the internal streaming IR.
    pub(crate) fn into_event(self) -> Event {
        match self {
            Self::Start => Event::Start,
            Self::BlockStart { block, kind } => Event::BlockStart {
                block: BlockId(block),
                kind: kind.into(),
            },
            Self::Text {
                block,
                text,
                signature,
            } => Event::Text {
                block: BlockId(block),
                text,
                signature,
            },
            Self::Thinking { block, text } => Event::Thinking {
                block: BlockId(block),
                text,
            },
            Self::Signature { block, signature } => Event::Signature {
                block: BlockId(block),
                signature,
            },
            Self::Opaque { block, data } => Event::Opaque {
                block: BlockId(block),
                data,
            },
            Self::ToolStart {
                block,
                index,
                id,
                name,
                signature,
            } => Event::ToolStart {
                block: BlockId(block),
                index: index as usize,
                id,
                name,
                signature,
            },
            Self::ToolArgs { block, index, text } => Event::ToolArgs {
                block: BlockId(block),
                index: index as usize,
                text,
            },
            Self::BlockEnd { block } => Event::BlockEnd {
                block: BlockId(block),
            },
            Self::Usage(usage) => Event::Usage(Tokens {
                input: usage.input,
                output: usage.output,
                cached_read: usage.cached_read,
                cache_write: usage.cache_write,
                reasoning: usage.reasoning,
            }),
            Self::Finish {
                finish,
                stop_sequence,
            } => Event::Finish {
                finish: finish.into(),
                stop_sequence,
                input_transformations: Vec::new(),
            },
        }
    }

    fn retained_bytes(&self) -> usize {
        let strings = match self {
            Self::Text {
                text, signature, ..
            } => text.len() + signature.as_ref().map_or(0, String::len),
            Self::Thinking { text, .. } => text.len(),
            Self::Signature { signature, .. } => signature.len(),
            Self::Opaque { data, .. } => data.len(),
            Self::ToolStart {
                id,
                name,
                signature,
                ..
            } => id.len() + name.len() + signature.as_ref().map_or(0, String::len),
            Self::ToolArgs { text, .. } => text.len(),
            Self::Finish { stop_sequence, .. } => stop_sequence.as_ref().map_or(0, String::len),
            Self::Start | Self::BlockStart { .. } | Self::BlockEnd { .. } | Self::Usage(_) => 0,
        };
        std::mem::size_of::<Self>().saturating_add(strings)
    }
}

/// One record plus its stable stream-order index. `index` is the identity a
/// caller passes to [`EventStream::encode_one`] when the record is untouched.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct IndexedRecord {
    pub index: u64,
    pub record: EventRecord,
}

/// The native payload shape of one decoded source frame.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum DecodedPayload {
    /// No native JSON payload belongs to this frame. A decoder-synthesized
    /// terminal or a payloadless frame stays at this zero state; no model,
    /// usage or recovery fact may be attributed to it.
    #[default]
    Absent,
    /// One frame whose payload passed the strict native JSON parse.
    Json,
    /// The exact Chat `[DONE]` terminal marker. It is a validated terminal
    /// payload with its own observation rules, so it never collapses into
    /// [`DecodedPayload::Absent`] or a payloadless synthetic EOF.
    ChatDone,
}

/// One terminal-only sealed reasoning value, owned by the frame.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DecodedTerminalReasoning {
    /// The original Responses reasoning item id.
    pub id: String,
    /// The item's zero-based index in the terminal output array.
    pub item_index: u64,
    /// The exact `encrypted_content` value.
    pub encrypted_content: String,
    /// The protocol that owns the sealed value. Always
    /// [`Protocol::OpenAiResponses`] today.
    pub origin: Protocol,
}

impl From<TerminalReasoning<'_>> for DecodedTerminalReasoning {
    fn from(value: TerminalReasoning<'_>) -> Self {
        Self {
            id: value.id.to_string(),
            item_index: value.item_index,
            encrypted_content: value.encrypted_content.to_string(),
            origin: value.origin,
        }
    }
}

/// One Responses assistant-message phase the source frame established.
///
/// `block` is the same stable item identity the frame's `BlockStart`/`Text`
/// records carry across deltas. An absent `phase` member never produces a
/// fact; an explicit JSON null and a string value stay distinct through
/// [`ResponsePhase`].
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DecodedMessagePhase {
    /// Stable internal item identity shared with the frame's records.
    pub block: u64,
    /// Apply this phase before the record with this stream-order index. `None`
    /// means the phase arrived after the frame's last record and is carried to
    /// the next record.
    pub before: Option<u64>,
    /// The exact tri-state. `present` is always true: an absent member never
    /// produces a phase fact.
    pub phase: ResponsePhase,
}

/// Typed facts the source decoder established for one frame.
///
/// These are projections of the exact value the strict native parse already
/// validated, so there is no second parse or shape check. A channel stays
/// `None`/`false` when the frame has no native payload; a declaration the
/// observation rejects keeps its own invalid state instead of collapsing into
/// absence. The caller still owns answer timing, thinking policy, privacy
/// restoration, the finite recovery-class mask and every other decision.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct DecodedFrameFacts {
    /// The native payload shape this frame was projected from.
    pub payload: DecodedPayload,
    /// `Some` when the frame's model channel was observed. Inside the value,
    /// `model.is_none()` with `invalid == false` is an absent declaration and
    /// `invalid == true` is a declaration the strict observation rejected.
    pub model: Option<NativeModelObservation>,
    /// `Some` when the frame's usage channel was observed; `None` for the Chat
    /// `[DONE]` marker and for a frame without a native payload. `Missing`
    /// inside the report means no recognized counter was present, never zero.
    pub usage: Option<NativeUsageObservation>,
    /// The source answer branch owning non-empty text on this frame. `None`
    /// mirrors the Go baseline's unknown `-1`; `Some(0)` is the known implicit
    /// branch zero.
    pub answer_branch: Option<i64>,
    /// Tool/non-text output the decoder may have dropped, including an empty
    /// tool-argument fragment. It is a frame-level marker, not an event.
    pub dropped_tool: bool,
    /// Sealed reasoning carried only by a terminal Responses output snapshot,
    /// in source order. Strings are owned because the parsed source value is
    /// released when the frame is returned. The caller filters already-seen
    /// items and decides whether to synthesize an event.
    pub terminal_reasoning: Vec<DecodedTerminalReasoning>,
    /// Responses assistant-message phases this frame established or changed,
    /// in source order. The caller replays them on the identified item and
    /// decides whether a late change is its own event.
    pub phases: Vec<DecodedMessagePhase>,
    /// Finite Responses `input_transformations` reasons from the frame's
    /// finish record, in source order. Ids, actions and free text never cross
    /// this boundary; an unrecognized reason becomes `Unknown`.
    pub input_transformations: Vec<InputTransformation>,
    /// This frame is a strict-decoder-verified success payload. The caller may
    /// record its ordinary candidate recovery coverage; vendor rule overlays
    /// and the finite class mask stay caller policy.
    pub recovered: bool,
}

/// One decoded source frame. Records are in source order. `source_terminal`
/// reports that this frame carried the protocol's genuine terminal; it does not
/// mean downstream output was written.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DecodedFrame {
    pub frame_index: u64,
    pub records: Vec<IndexedRecord>,
    pub source_terminal: bool,
    /// The first distinct upstream model observed on this stream, when the
    /// source frame carries one. It is an observation only, never policy. It is
    /// the legacy convenience channel; [`DecodedFrameFacts::model`] carries the
    /// typed per-frame declaration, invalid state and absence.
    pub observed_model: Option<String>,
    /// Typed per-frame native facts. They are derived from the same strict
    /// source parse as `records` and never move record order or identity.
    pub facts: DecodedFrameFacts,
}

/// One bounded decode operation.
// The frame variant is returned by value through the single-owner FFI handle.
// Boxing it would keep this enum small but add one allocation per decoded frame
// and force every existing caller to change its pattern. The typed facts are
// bounded metadata read from one already-bounded source frame, so passing the
// larger value on the stack is cheaper than that indirection.
#[allow(clippy::large_enum_variant)]
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum DecodeOutcome {
    Frame(DecodedFrame),
    NeedInput,
    End,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DecodeStep {
    /// Bytes of the supplied chunk consumed by this call. The existing framing
    /// decoders own partial-frame retention, so a non-empty chunk is consumed
    /// in full. A frame already queued from that chunk reports zero.
    pub consumed: usize,
    pub outcome: DecodeOutcome,
}

/// One bounded encode operation. `frames` are complete target wire frames.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct EncodeStep {
    pub frames: Vec<Vec<u8>>,
    pub semantic: bool,
    pub terminal: bool,
}

impl EncodeStep {
    fn push(&mut self, other: EncodedView) -> Result<(), EventCodecError> {
        if self.frames.len().saturating_add(other.frames.len()) > u32::MAX as usize {
            return Err(EventCodecError::new(
                EventCodecIssue::TooLarge,
                EVENT_DETAIL_OUTPUT,
            ));
        }
        self.frames.extend(other.frames);
        self.semantic |= other.semantic;
        self.terminal |= other.terminal;
        if self
            .envelope_len()
            .is_none_or(|len| len > EVENT_STREAM_MAX_STEP_BYTES)
        {
            return Err(EventCodecError::new(
                EventCodecIssue::TooLarge,
                EVENT_DETAIL_OUTPUT,
            ));
        }
        Ok(())
    }

    /// Payload bytes only, without the step header or per-frame length prefixes.
    pub fn wire_len(&self) -> usize {
        self.frames.iter().map(Vec::len).sum()
    }

    /// Complete serialized envelope size: header, frame prefixes and payload.
    /// `None` means the checked arithmetic overflowed `usize`.
    pub fn envelope_len(&self) -> Option<usize> {
        self.frames
            .len()
            .checked_mul(EVENT_STREAM_STEP_FRAME_HEADER_BYTES)?
            .checked_add(EVENT_STREAM_STEP_HEADER_BYTES)?
            .checked_add(self.wire_len())
    }
}

struct EncodedView {
    frames: Vec<Vec<u8>>,
    semantic: bool,
    terminal: bool,
}

enum Framing {
    Sse(SseDecoder),
    Ndjson(NdjsonDecoder),
}

enum SourceItem {
    Sse { event: Option<String>, data: String },
    Ndjson(String),
}

struct RetainedRecord {
    index: u64,
    /// Phase updates that must be applied before `event`. They never become
    /// public records, but they stay owned by this handle so encoding the
    /// untouched index reproduces the source's item state exactly.
    preludes: Vec<Event>,
    event: Event,
    bytes: usize,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum StreamState {
    Open,
    EofClean,
    Ended,
    Failed,
}

/// One single-owner stream codec handle. It is not cloneable and holds no
/// reference to caller memory.
pub struct EventStream {
    source: Protocol,
    decoder: Decoder,
    encoder: Encoder,
    framing: Framing,
    framing_finished: bool,
    pending_items: VecDeque<SourceItem>,
    pending_failure: Option<EventCodecError>,
    state: StreamState,
    eof_seen: bool,
    source_terminal: bool,
    next_frame: u64,
    next_record: u64,
    next_encode: u64,
    retained: VecDeque<RetainedRecord>,
    retained_bytes: usize,
    /// Trailing phase updates from the last decoded frame. They apply before
    /// the next encoded record or before `end_output`'s closes.
    pending_phases: Vec<Event>,
    observed_model: Option<String>,
    failure: Option<EventCodecError>,
    /// Go's Messages encoder emits `content_block_stop` when the next block
    /// starts or at end(), not when the source block ends. This pilot keeps the
    /// shared encoder's immediate close for every other caller and buffers a
    /// Messages target close here until the next content record or `end_output`.
    /// An error or truncation after the close therefore leaves the same valid
    /// prefix Go would have delivered.
    defer_messages_close: bool,
    /// Go's Responses encoder also closes an item when the next item opens or
    /// at end(), not at the source block boundary. Its block-end close frames
    /// are buffered the same way.
    defer_responses_close: bool,
    deferred_closes: Vec<Vec<u8>>,
    deferred_semantic: bool,
}

impl EventStream {
    pub fn new(source: Protocol, target: Protocol, public_model: &str, response_id: &str) -> Self {
        let framing = if source.uses_sse() {
            Framing::Sse(SseDecoder::new_relay())
        } else {
            Framing::Ndjson(NdjsonDecoder::new())
        };
        // Each pilot handle owns one budget so a single stream cannot exceed
        // the documented in-flight bound. Sharing one budget is a later
        // runtime concern; see the format/parity note.
        let budget = Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES));
        Self {
            source,
            decoder: Decoder::new(source),
            encoder: Encoder::new(
                target,
                source,
                public_model,
                response_id,
                DEFAULT_MESSAGES_MAX_WAITING_TOOL_BYTES,
                budget,
            ),
            framing,
            framing_finished: false,
            pending_items: VecDeque::new(),
            pending_failure: None,
            state: StreamState::Open,
            eof_seen: false,
            source_terminal: false,
            next_frame: 0,
            next_record: 0,
            next_encode: 0,
            retained: VecDeque::new(),
            retained_bytes: 0,
            pending_phases: Vec::new(),
            observed_model: None,
            failure: None,
            defer_messages_close: target == Protocol::AnthropicMessages,
            defer_responses_close: target == Protocol::OpenAiResponses,
            deferred_closes: Vec::new(),
            deferred_semantic: false,
        }
    }

    /// Feed one source chunk and return at most one ordered source frame.
    ///
    /// Queued frames drain with zero bytes consumed. A queued framing failure
    /// is then reported before any new input is consumed. Otherwise, a chunk
    /// passed to the framing decoder is consumed in full.
    /// `eof` is the transport EOF flag; it is remembered until the final clean
    /// `End` is returned.
    pub fn decode_next(&mut self, chunk: &[u8], eof: bool) -> Result<DecodeStep, EventCodecError> {
        self.ensure_decoding()?;
        if eof {
            self.eof_seen = true;
        }
        if let Some(item) = self.pending_items.pop_front() {
            let frame = self.decode_item(item)?;
            return Ok(DecodeStep {
                consumed: 0,
                outcome: DecodeOutcome::Frame(frame),
            });
        }
        if let Some(failure) = self.pending_failure {
            return Err(self.fail(failure.issue, failure.detail));
        }
        if chunk.len() > EVENT_STREAM_MAX_CHUNK_BYTES {
            return Err(self.fail(EventCodecIssue::TooLarge, EVENT_DETAIL_FRAMING));
        }
        if self.state == StreamState::EofClean {
            if !chunk.is_empty() {
                return Err(self.fail(EventCodecIssue::State, EVENT_DETAIL_TERMINAL));
            }
            return Ok(DecodeStep {
                consumed: 0,
                outcome: DecodeOutcome::End,
            });
        }

        let mut consumed = 0usize;
        if !chunk.is_empty() {
            self.feed(chunk)?;
            consumed = chunk.len();
        }
        if self.eof_seen && !self.framing_finished && self.pending_failure.is_none() {
            self.finish_framing()?;
            self.framing_finished = true;
        }
        if let Some(item) = self.pending_items.pop_front() {
            let frame = self.decode_item(item)?;
            return Ok(DecodeStep {
                consumed,
                outcome: DecodeOutcome::Frame(frame),
            });
        }
        if let Some(failure) = self.pending_failure {
            return Err(self.fail(failure.issue, failure.detail));
        }
        if self.eof_seen {
            let outcome = self.finalize_eof()?;
            return Ok(DecodeStep { consumed, outcome });
        }
        Ok(DecodeStep {
            consumed,
            outcome: DecodeOutcome::NeedInput,
        })
    }

    /// Encode one stream-order record. `index` must equal the handle's next
    /// unencoded record. With `record == None` the decoded record is encoded
    /// untouched; with `Some(record)` the caller's materialized rewrite is used
    /// and the retained copy is discarded.
    pub fn encode_one(
        &mut self,
        index: u64,
        record: Option<EventRecord>,
    ) -> Result<EncodeStep, EventCodecError> {
        self.ensure_encoding()?;
        if index != self.next_encode {
            return Err(self.fail_encode(EventCodecIssue::Order, EVENT_DETAIL_ORDER));
        }
        // A phase observed in an earlier frame applies before anything this
        // record emits, including buffered closes and the record itself.
        self.apply_pending_phases()?;
        let Some(retained) = self.retained.pop_front() else {
            return Err(self.fail_encode(EventCodecIssue::Order, EVENT_DETAIL_ORDER));
        };
        debug_assert_eq!(retained.index, index);
        self.retained_bytes = self.retained_bytes.saturating_sub(retained.bytes);
        self.next_encode = self.next_encode.saturating_add(1);
        for prelude in retained.preludes {
            if let Err(error) = self.encoder.encode(prelude) {
                return Err(self.encode_failure(error));
            }
        }

        let event = match record {
            Some(record) => Some(record.into_event()),
            None => Some(retained.event),
        };
        let is_block_end = matches!(event.as_ref(), Some(Event::BlockEnd { .. }));
        let defer_block_close = self.defer_responses_close && is_block_end;
        // A target-side incompatibility takes precedence over every buffered
        // close frame: Go rejects the record before it opens the next item, so
        // no close may leave first. This is also why the check runs before the
        // deferred frames are flushed.
        if let Some(event) = event.as_ref() {
            if let Err(error) = self.encoder.check(event) {
                return Err(self.encode_failure(error));
            }
        }
        // Close frames are delayed only across state-only records. Any record
        // that can start or carry content releases them first, preserving the
        // target order. Usage/Finish and block boundaries themselves produce no
        // Go close, so they keep the close pending. A Responses block start
        // does open an item, so it releases a pending close after the
        // compatibility check above.
        let holds_close = matches!(
            event.as_ref(),
            Some(
                Event::Start
                    | Event::BlockEnd { .. }
                    | Event::Phase { .. }
                    | Event::Usage(_)
                    | Event::Finish { .. }
            )
        ) || (matches!(event.as_ref(), Some(Event::BlockStart { .. }))
            && !self.defer_responses_close);

        // The combined translator drains older buffered output before it
        // encodes the next event. Mirror that order exactly.
        let mut step = EncodeStep::default();
        if !holds_close {
            self.flush_deferred_closes(&mut step)?;
        }
        let drained = self.encoder.drain();
        match drained {
            Ok(drained) => {
                let drained = view(drained);
                if defer_block_close {
                    self.defer_closes(drained, &mut step)?;
                } else {
                    if !drained.frames.is_empty() {
                        self.flush_deferred_closes(&mut step)?;
                    }
                    if let Err(error) = step.push(drained) {
                        return Err(self.fail_encode(error.issue, error.detail));
                    }
                }
            }
            Err(error) => {
                return Err(self.encode_failure(error));
            }
        }
        if let Some(event) = event {
            let encoded = self.encoder.encode(event);
            match encoded {
                Ok(encoded) => {
                    let encoded = view(encoded);
                    if self.defer_messages_close && is_block_end {
                        if encoded.terminal || encoded.semantic {
                            return Err(
                                self.fail_encode(EventCodecIssue::State, EVENT_DETAIL_TERMINAL)
                            );
                        }
                        self.deferred_closes.extend(encoded.frames);
                        if self.deferred_closes.len() >= EVENT_STREAM_MAX_DEFERRED_CLOSES {
                            self.flush_deferred_closes(&mut step)?;
                        }
                    } else if defer_block_close {
                        self.defer_closes(encoded, &mut step)?;
                    } else if let Err(error) = step.push(encoded) {
                        return Err(self.fail_encode(error.issue, error.detail));
                    }
                }
                Err(error) => {
                    return Err(self.encode_failure(error));
                }
            }
        }
        // The combined translator drains after a source frame so a buffered
        // target segment is not left behind when the next source frame is an
        // error. Mirror that here: every ordered step produced by this record
        // is returned now, not deferred to the next EncodeOne call.
        for _ in 0..EVENT_STREAM_MAX_END_STEPS {
            let drained = self.encoder.drain();
            let drained = match drained {
                Ok(drained) => view(drained),
                Err(error) => {
                    return Err(self.encode_failure(error));
                }
            };
            if drained.frames.is_empty() {
                break;
            }
            if drained.terminal {
                return Err(self.fail_encode(EventCodecIssue::State, EVENT_DETAIL_TERMINAL));
            }
            if defer_block_close {
                self.defer_closes(drained, &mut step)?;
                continue;
            }
            // Promoted content is causally after the close this record emitted.
            self.flush_deferred_closes(&mut step)?;
            if let Err(error) = step.push(drained) {
                return Err(self.fail_encode(error.issue, error.detail));
            }
        }
        Ok(step)
    }

    /// Hold one target close step until the next content record or end().
    /// The safety bound releases it in the current step rather than retaining
    /// an unbounded count.
    fn defer_closes(
        &mut self,
        encoded: EncodedView,
        step: &mut EncodeStep,
    ) -> Result<(), EventCodecError> {
        self.deferred_closes.extend(encoded.frames);
        self.deferred_semantic |= encoded.semantic;
        if self.deferred_closes.len() >= EVENT_STREAM_MAX_DEFERRED_CLOSES {
            self.flush_deferred_closes(step)?;
        }
        Ok(())
    }

    fn encode_failure(&mut self, error: AdapterError) -> EventCodecError {
        if error.conversion() == AdapterConversion::Unsupported {
            self.fail_encode(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_TARGET)
        } else {
            self.fail_encode(EventCodecIssue::Unrepresentable, EVENT_DETAIL_TARGET)
        }
    }

    fn flush_deferred_closes(&mut self, step: &mut EncodeStep) -> Result<(), EventCodecError> {
        if self.deferred_closes.is_empty() {
            return Ok(());
        }
        let frames = std::mem::take(&mut self.deferred_closes);
        let semantic = std::mem::take(&mut self.deferred_semantic);
        step.push(EncodedView {
            frames,
            semantic,
            terminal: false,
        })
        .map_err(|error| self.fail_encode(error.issue, error.detail))
    }

    /// Apply phase updates that trailed the previous decoded frame. They are
    /// state-only: no downstream bytes are produced until the affected item's
    /// close or terminal snapshot.
    fn apply_pending_phases(&mut self) -> Result<(), EventCodecError> {
        let pending = std::mem::take(&mut self.pending_phases);
        for event in pending {
            if let Err(error) = self.encoder.encode(event) {
                return Err(self.encode_failure(error));
            }
        }
        Ok(())
    }

    /// After a clean source EOF, flush the target's closes and genuine terminal.
    /// Every decoded record must be encoded first; the target's finish step
    /// requires the source finish event that the caller may rewrite.
    pub fn end_output(&mut self) -> Result<EncodeStep, EventCodecError> {
        if let Some(failure) = self.failure {
            return Err(failure);
        }
        if self.state != StreamState::EofClean {
            return Err(self.fail_encode(EventCodecIssue::State, EVENT_DETAIL_TERMINAL));
        }
        if !self.retained.is_empty() {
            return Err(self.fail_encode(EventCodecIssue::Order, EVENT_DETAIL_RETAINED));
        }
        let mut step = EncodeStep::default();
        self.apply_pending_phases()?;
        self.flush_deferred_closes(&mut step)?;
        let finished = self.encoder.finish();
        match finished {
            Ok(finished) => {
                if let Err(error) = step.push(view(finished)) {
                    return Err(self.fail_encode(error.issue, error.detail));
                }
            }
            Err(_) => {
                return Err(self.fail_encode(EventCodecIssue::Unrepresentable, EVENT_DETAIL_TARGET));
            }
        }
        for _ in 0..EVENT_STREAM_MAX_END_STEPS {
            let drained = self.encoder.drain();
            let drained = match drained {
                Ok(drained) => view(drained),
                Err(_) => {
                    return Err(
                        self.fail_encode(EventCodecIssue::Unrepresentable, EVENT_DETAIL_TARGET)
                    );
                }
            };
            if drained.frames.is_empty() {
                break;
            }
            if let Err(error) = step.push(drained) {
                return Err(self.fail_encode(error.issue, error.detail));
            }
        }
        if !step.terminal {
            return Err(self.fail_encode(EventCodecIssue::Unrepresentable, EVENT_DETAIL_TARGET));
        }
        self.state = StreamState::Ended;
        self.encoder.abort();
        Ok(step)
    }

    /// Release any retained state immediately. Safe to call more than once.
    pub fn abort(&mut self) {
        self.retained.clear();
        self.retained_bytes = 0;
        self.deferred_closes.clear();
        self.deferred_semantic = false;
        self.pending_items.clear();
        self.pending_phases.clear();
        self.pending_failure = None;
        self.encoder.abort();
        self.state = StreamState::Ended;
    }

    pub fn observed_model(&self) -> Option<&str> {
        self.observed_model.as_deref()
    }

    fn ensure_decoding(&mut self) -> Result<(), EventCodecError> {
        if let Some(failure) = self.failure {
            return Err(failure);
        }
        match self.state {
            StreamState::Open => Ok(()),
            StreamState::EofClean => Ok(()),
            StreamState::Ended => Err(self.fail(EventCodecIssue::State, EVENT_DETAIL_TERMINAL)),
            StreamState::Failed => Err(self.fail(EventCodecIssue::State, EVENT_DETAIL_TERMINAL)),
        }
    }

    fn ensure_encoding(&mut self) -> Result<(), EventCodecError> {
        if let Some(failure) = self.failure {
            // A decode failure preserves records from frames that were already
            // returned. Encoding that bounded prefix finishes what the caller
            // has in hand; no further records can be decoded or retained.
            if !self.retained.is_empty() {
                return Ok(());
            }
            return Err(failure);
        }
        match self.state {
            StreamState::Open | StreamState::EofClean => Ok(()),
            StreamState::Ended | StreamState::Failed => {
                Err(self.fail_encode(EventCodecIssue::State, EVENT_DETAIL_ORDER))
            }
        }
    }

    fn fail(&mut self, issue: EventCodecIssue, detail: u16) -> EventCodecError {
        let error = EventCodecError::new(issue, detail);
        self.state = StreamState::Failed;
        self.failure = Some(error);
        self.pending_failure = None;
        self.pending_items.clear();
        self.deferred_closes.clear();
        self.deferred_semantic = false;
        // Retained records from frames already returned stay encodable so a
        // caller that processes frames after a feed error can finish the valid
        // prefix. The encoder is not aborted here; abort/drop releases it.
        error
    }

    fn fail_encode(&mut self, issue: EventCodecIssue, detail: u16) -> EventCodecError {
        let error = self.fail(issue, detail);
        self.retained.clear();
        self.retained_bytes = 0;
        self.pending_phases.clear();
        self.encoder.abort();
        error
    }

    fn feed(&mut self, chunk: &[u8]) -> Result<(), EventCodecError> {
        let mut items = Vec::new();
        let mut failure = None;
        match &mut self.framing {
            Framing::Sse(decoder) => {
                for item in decoder.feed_ordered(chunk) {
                    match item {
                        SseItem::Event(event) => items.push(SourceItem::Sse {
                            event: event.event,
                            data: event.data,
                        }),
                        SseItem::Truncated => {
                            failure = Some(EventCodecError::new(
                                EventCodecIssue::Truncated,
                                EVENT_DETAIL_FRAMING,
                            ));
                            break;
                        }
                        SseItem::LeadingBom => {
                            failure = Some(EventCodecError::new(
                                EventCodecIssue::Malformed,
                                EVENT_DETAIL_FRAMING,
                            ));
                            break;
                        }
                    }
                }
            }
            Framing::Ndjson(decoder) => {
                for item in decoder.feed(chunk) {
                    match item {
                        NdjsonItem::Line(line) => items.push(SourceItem::Ndjson(line)),
                        NdjsonItem::Truncated => {
                            failure = Some(EventCodecError::new(
                                EventCodecIssue::Truncated,
                                EVENT_DETAIL_FRAMING,
                            ));
                            break;
                        }
                    }
                }
            }
        }
        self.queue(items, failure)
    }

    fn finish_framing(&mut self) -> Result<(), EventCodecError> {
        let mut items = Vec::new();
        let mut failure = None;
        match &mut self.framing {
            Framing::Sse(decoder) => {
                for item in decoder.finish_framed_ordered() {
                    match item {
                        SseItem::Event(event) => items.push(SourceItem::Sse {
                            event: event.event,
                            data: event.data,
                        }),
                        SseItem::Truncated => {
                            failure = Some(EventCodecError::new(
                                EventCodecIssue::Truncated,
                                EVENT_DETAIL_FRAMING,
                            ));
                            break;
                        }
                        SseItem::LeadingBom => {
                            failure = Some(EventCodecError::new(
                                EventCodecIssue::Malformed,
                                EVENT_DETAIL_FRAMING,
                            ));
                            break;
                        }
                    }
                }
            }
            Framing::Ndjson(decoder) => {
                for item in decoder.finish() {
                    match item {
                        NdjsonItem::Line(line) => items.push(SourceItem::Ndjson(line)),
                        NdjsonItem::Truncated => {
                            failure = Some(EventCodecError::new(
                                EventCodecIssue::Truncated,
                                EVENT_DETAIL_FRAMING,
                            ));
                            break;
                        }
                    }
                }
            }
        }
        self.queue(items, failure)
    }

    fn queue(
        &mut self,
        items: Vec<SourceItem>,
        failure: Option<EventCodecError>,
    ) -> Result<(), EventCodecError> {
        if self.pending_items.len().saturating_add(items.len()) > EVENT_STREAM_MAX_QUEUED_ITEMS {
            return Err(self.fail(EventCodecIssue::Backpressure, EVENT_DETAIL_FRAMING));
        }
        self.pending_items.extend(items);
        if let Some(failure) = failure {
            self.pending_failure.get_or_insert(failure);
        }
        Ok(())
    }

    fn finalize_eof(&mut self) -> Result<DecodeOutcome, EventCodecError> {
        let unframed = match &self.framing {
            Framing::Sse(decoder) => decoder.has_unframed_tail(),
            Framing::Ndjson(decoder) => decoder.truncated_lines() != 0,
        };
        if unframed {
            return Err(self.fail(EventCodecIssue::Truncated, EVENT_DETAIL_FRAMING));
        }
        if !self.source_terminal {
            if self.decoder.finish_at_eof().is_err() {
                // A clean transport EOF without the protocol's genuine terminal
                // (Chat [DONE], Ollama done line, Messages message_stop,
                // Responses response.completed/incomplete/failed, or a Gemini
                // finish reason) is a truncated stream, not an unsupported
                // source shape. The existing stable `truncated` issue is the
                // stream_truncated identity; the terminal detail names which
                // boundary was missing. Framing truncation keeps the framing
                // detail. No terminal frame is invented.
                return Err(self.fail(EventCodecIssue::Truncated, EVENT_DETAIL_TERMINAL));
            }
            self.source_terminal = true;
        }
        self.state = StreamState::EofClean;
        Ok(DecodeOutcome::End)
    }

    fn decode_item(&mut self, item: SourceItem) -> Result<DecodedFrame, EventCodecError> {
        let (event_name, data) = match item {
            SourceItem::Sse { event, data } => (event, data),
            SourceItem::Ndjson(line) => (None, line),
        };
        let data = data.trim();
        // Chat and Gemini use untyped `data:` frames. A named event is a
        // protocol disagreement even when its data is the `[DONE]` sentinel,
        // matching the Go baseline's event-name check before the sentinel.
        if matches!(self.source, Protocol::OpenAiChat | Protocol::Gemini)
            && event_name.as_deref().is_some_and(|name| !name.is_empty())
        {
            return Err(self.fail(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_EVENT));
        }
        if data.is_empty() {
            return Ok(self.empty_frame(None));
        }
        if data == "[DONE]" {
            if self.source_terminal {
                return Err(self.fail(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_TERMINAL));
            }
            let events = self.decoder.done();
            let events = match events {
                Ok(events) => events,
                Err(_) => {
                    return Err(
                        self.fail(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_TERMINAL)
                    );
                }
            };
            self.source_terminal = true;
            // Only the Chat decoder accepts an end marker, so this is the one
            // protocol whose `[DONE]` terminal reaches a returned frame.
            let facts = chat_done_facts(self.source);
            return self.build_frame(events, true, None, facts);
        }
        if self.source_terminal {
            return Err(self.fail(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_TERMINAL));
        }
        let value: Value = match serde_json::from_str(data) {
            Ok(value) => value,
            Err(_) => return Err(self.fail(EventCodecIssue::Malformed, EVENT_DETAIL_JSON)),
        };
        let model = observed_model(self.source, &value).map(str::to_string);
        let decoded = self.decoder.decode(event_name.as_deref(), &value);
        let (events, terminal) = match decoded {
            Ok(decoded) => decoded,
            Err(error) if error.is_upstream_failed() => {
                let detail = upstream_failed_detail(self.source, event_name.as_deref(), &value);
                return Err(self.fail(EventCodecIssue::UpstreamFailed, detail));
            }
            Err(_) => return Err(self.fail(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_EVENT)),
        };
        if terminal && self.source_terminal {
            return Err(self.fail(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_TERMINAL));
        }
        if terminal {
            self.source_terminal = true;
        }
        let observed = match model {
            Some(model) if self.observed_model.as_deref() != Some(&model) => {
                self.observed_model = Some(model.clone());
                Some(model)
            }
            _ => None,
        };
        // The strict parse above is the same value the facts projection reads;
        // a frame the decoder rejected never reaches this point.
        let facts = json_frame_facts(self.source, event_name.as_deref(), terminal, &value, data);
        self.build_frame(events, terminal, observed, facts)
    }

    fn empty_frame(&mut self, observed: Option<String>) -> DecodedFrame {
        let frame = DecodedFrame {
            frame_index: self.next_frame,
            records: Vec::new(),
            source_terminal: false,
            observed_model: observed,
            // A payloadless frame establishes no fact channel.
            facts: DecodedFrameFacts::default(),
        };
        self.next_frame = self.next_frame.saturating_add(1);
        frame
    }

    fn build_frame(
        &mut self,
        events: EventList,
        terminal: bool,
        observed: Option<String>,
        mut facts: DecodedFrameFacts,
    ) -> Result<DecodedFrame, EventCodecError> {
        if events.len() > EVENT_STREAM_MAX_FRAME_RECORDS {
            return Err(self.fail(EventCodecIssue::TooLarge, EVENT_DETAIL_RETAINED));
        }
        let mut records = Vec::with_capacity(events.len());
        let mut pending: Vec<RetainedRecord> = Vec::with_capacity(events.len());
        let mut pending_bytes = 0usize;
        let mut preludes: Vec<Event> = Vec::new();
        let mut prelude_bytes = 0usize;
        for event in events {
            if let Event::Finish {
                input_transformations,
                ..
            } = &event
            {
                // The finish record owns the finite reason list. It is copied
                // into the frame facts so the public record shape and the FFI
                // envelope stay unchanged.
                facts.input_transformations = input_transformations.clone();
            }
            if let Event::Phase { phase, .. } = &event {
                prelude_bytes = prelude_bytes.saturating_add(phase.value.len());
                preludes.push(event);
                continue;
            }
            let index = self.next_record.saturating_add(records.len() as u64);
            for prelude in &preludes {
                if let Event::Phase { block, phase } = prelude {
                    facts.phases.push(DecodedMessagePhase {
                        block: block.0,
                        before: Some(index),
                        phase: phase.clone(),
                    });
                }
            }
            let record =
                EventRecord::from_event(&event).expect("a non-phase event owns a public record");
            let bytes = record
                .retained_bytes()
                .saturating_add(prelude_bytes)
                .saturating_add(std::mem::size_of::<Event>().saturating_mul(preludes.len()));
            if self.retained.len().saturating_add(records.len())
                >= EVENT_STREAM_MAX_RETAINED_RECORDS
                || self
                    .retained_bytes
                    .saturating_add(pending_bytes)
                    .saturating_add(bytes)
                    > EVENT_STREAM_MAX_RETAINED_BYTES
            {
                return Err(self.fail(EventCodecIssue::Backpressure, EVENT_DETAIL_RETAINED));
            }
            pending_bytes = pending_bytes.saturating_add(bytes);
            pending.push(RetainedRecord {
                index,
                preludes: std::mem::take(&mut preludes),
                event,
                bytes,
            });
            prelude_bytes = 0;
            records.push(IndexedRecord { index, record });
        }
        // A trailing phase update applies before the next frame's first record
        // or before the target closes. It still has no record of its own.
        if !preludes.is_empty() {
            if self.pending_phases.len().saturating_add(preludes.len())
                > EVENT_STREAM_MAX_FRAME_RECORDS
            {
                return Err(self.fail(EventCodecIssue::Backpressure, EVENT_DETAIL_RETAINED));
            }
            for prelude in &preludes {
                if let Event::Phase { block, phase } = prelude {
                    facts.phases.push(DecodedMessagePhase {
                        block: block.0,
                        before: None,
                        phase: phase.clone(),
                    });
                }
            }
            self.pending_phases.extend(preludes);
        }
        // Commit the whole frame at once. A frame that fails its retention
        // checks is never returned, so none of its records may stay encodable.
        self.next_record = self.next_record.saturating_add(pending.len() as u64);
        self.retained_bytes = self.retained_bytes.saturating_add(pending_bytes);
        self.retained.extend(pending);
        let frame = DecodedFrame {
            frame_index: self.next_frame,
            records,
            source_terminal: terminal,
            observed_model: observed,
            facts,
        };
        self.next_frame = self.next_frame.saturating_add(1);
        Ok(frame)
    }
}

impl Drop for EventStream {
    fn drop(&mut self) {
        self.encoder.abort();
    }
}

fn view(encoded: crate::cross_stream::Encoded) -> EncodedView {
    EncodedView {
        frames: encoded.frames,
        semantic: encoded.semantic,
        terminal: encoded.terminal,
    }
}

fn observed_model(source: Protocol, value: &Value) -> Option<&str> {
    match source {
        Protocol::OpenAiChat => value.get("model").and_then(Value::as_str),
        Protocol::OpenAiResponses => value.pointer("/response/model").and_then(Value::as_str),
        Protocol::AnthropicMessages => value.pointer("/message/model").and_then(Value::as_str),
        Protocol::Gemini => value.get("modelVersion").and_then(Value::as_str),
        Protocol::Ollama => value.get("model").and_then(Value::as_str),
    }
}

/// Project the typed facts of one strict-parsed JSON frame.
///
/// The model channel reads the validated value. Usage reads the exact accepted
/// raw bytes through the lexical-faithful entry point, so the JSON token `-0`
/// keeps Go's `int64` vocabulary instead of the decoded value's spelling. A raw
/// parse failure is impossible for bytes the strict parse already accepted; the
/// typed fallback exists only so a future parser limit cannot invent a usage
/// fact or panic this boundary.
fn json_frame_facts(
    source: Protocol,
    event: Option<&str>,
    terminal: bool,
    value: &Value,
    raw: &str,
) -> DecodedFrameFacts {
    let evidence = project_native_frame(
        value,
        NativeFrameContext {
            protocol: source,
            event,
            terminal,
        },
    );
    let usage = match RawValue::from_string(raw.to_owned()) {
        Ok(raw) => usage_observation_raw(source, &raw),
        Err(_) => usage_observation(source, value),
    };
    DecodedFrameFacts {
        payload: DecodedPayload::Json,
        model: Some(model_observation(source, value)),
        usage: Some(usage),
        answer_branch: evidence.answer_branch,
        dropped_tool: evidence.dropped_tool,
        terminal_reasoning: evidence
            .terminal_reasoning
            .into_iter()
            .map(DecodedTerminalReasoning::from)
            .collect(),
        phases: Vec::new(),
        input_transformations: Vec::new(),
        recovered: evidence.recovered,
    }
}

/// Facts for the validated Chat `[DONE]` marker.
///
/// Go's facts adapter treats the non-empty terminal marker as an inspected
/// payload: its model channel is observed and empty, it has no usage channel at
/// all (never `Missing`-as-invalid), and its recovery coverage is the ordinary
/// candidate success. A payloadless synthetic EOF frame stays
/// [`DecodedFrameFacts::default`] instead and must not be confused with this.
fn chat_done_facts(source: Protocol) -> DecodedFrameFacts {
    let NativeObservation { usage, model } = observe(source, NativePayload::ChatDone);
    DecodedFrameFacts {
        payload: DecodedPayload::ChatDone,
        model: Some(model),
        usage,
        recovered: true,
        ..DecodedFrameFacts::default()
    }
}

/// Bounded, non-textual evidence for a recognized native upstream failure. It
/// names only the fixed source shape, never a provider value or sentence.
fn upstream_failed_detail(source: Protocol, event: Option<&str>, value: &Value) -> u16 {
    match source {
        Protocol::OpenAiChat | Protocol::Gemini | Protocol::Ollama => EVENT_DETAIL_UPSTREAM_ERROR,
        Protocol::AnthropicMessages => EVENT_DETAIL_ERROR_EVENT,
        Protocol::OpenAiResponses => {
            let kind = event.or_else(|| value.get("type").and_then(Value::as_str));
            if kind == Some("response.failed") {
                EVENT_DETAIL_UPSTREAM_FAILED
            } else {
                EVENT_DETAIL_ERROR_EVENT
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn drive(
        source: Protocol,
        target: Protocol,
        body: &[u8],
    ) -> (Vec<u8>, Option<EventCodecError>) {
        let mut stream =
            EventStream::new(source, target, "wire-large", "msg_0123456789abcdef01234567");
        let mut out = Vec::new();
        let mut input = Some(body);
        loop {
            let (chunk, eof) = match input.take() {
                Some(chunk) => (chunk, false),
                None => (&[][..], true),
            };
            let step = match stream.decode_next(chunk, eof) {
                Ok(step) => step,
                Err(error) => return (out, Some(error)),
            };
            match step.outcome {
                DecodeOutcome::Frame(frame) => {
                    for record in frame.records {
                        match stream.encode_one(record.index, None) {
                            Ok(encoded) => {
                                for frame in encoded.frames {
                                    out.extend(frame);
                                }
                            }
                            Err(error) => return (out, Some(error)),
                        }
                    }
                }
                DecodeOutcome::NeedInput => {
                    assert!(!eof, "the event codec asked for input after EOF");
                }
                DecodeOutcome::End => break,
            }
        }
        match stream.end_output() {
            Ok(encoded) => {
                for frame in encoded.frames {
                    out.extend(frame);
                }
            }
            Err(error) => return (out, Some(error)),
        }
        (out, None)
    }

    fn count(haystack: &[u8], needle: &str) -> usize {
        haystack
            .windows(needle.len())
            .filter(|window| *window == needle.as_bytes())
            .count()
    }

    const RESPONSES_PREFIX: &str = concat!(
        "event: response.created\n",
        "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_up\",\"object\":\"response\",\"model\":\"wire-large\",\"status\":\"in_progress\",\"output\":[]}}\n\n",
        "event: response.output_item.added\n",
        "data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_up\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n",
        "event: response.content_part.added\n",
        "data: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[]}}\n\n",
        "event: response.output_text.delta\n",
        "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"delta\":\"gen-α\"}\n\n",
        "event: response.output_text.delta\n",
        "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"delta\":\"-β\"}\n\n",
        "event: response.output_text.done\n",
        "data: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"text\":\"gen-α-β\"}\n\n",
        "event: response.content_part.done\n",
        "data: {\"type\":\"response.content_part.done\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"gen-α-β\",\"annotations\":[]}}\n\n",
        "event: response.output_item.done\n",
        "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_up\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"gen-α-β\",\"annotations\":[]}]}}\n\n",
    );

    #[test]
    fn missing_source_terminal_is_truncated_not_unsupported() {
        let cases: &[(Protocol, &[u8])] = &[
            (
                Protocol::OpenAiChat,
                b"data: {\"id\":\"chatcmpl_up\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"wire-large\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":null}]}\n\n",
            ),
            (
                Protocol::OpenAiResponses,
                RESPONSES_PREFIX.as_bytes(),
            ),
            (
                Protocol::AnthropicMessages,
                b"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_up\",\"model\":\"wire-large\",\"role\":\"assistant\",\"content\":[],\"usage\":{}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n",
            ),
            (
                Protocol::Gemini,
                "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"x\"}]},\"index\":0}],\"modelVersion\":\"wire-large\"}\n\n".as_bytes(),
            ),
            (
                Protocol::Ollama,
                b"{\"model\":\"wire-large\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"x\"},\"done\":false}\n",
            ),
        ];
        for (source, body) in cases {
            let (_, error) = drive(*source, Protocol::OpenAiChat, body);
            let error = error.expect("a source without its terminal is truncated");
            assert_eq!(
                error.issue,
                EventCodecIssue::Truncated,
                "{source:?}: {error:?}"
            );
            assert_eq!(
                error.detail, EVENT_DETAIL_TERMINAL,
                "{source:?}: missing protocol terminal"
            );
        }
    }

    #[test]
    fn messages_target_defers_stop_until_a_genuine_terminal() {
        let truncated = RESPONSES_PREFIX.as_bytes();
        let (out, error) = drive(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            truncated,
        );
        assert_eq!(
            error
                .expect("missing response.completed is truncated")
                .issue,
            EventCodecIssue::Truncated
        );
        assert_eq!(count(&out, "event: message_start"), 1);
        assert_eq!(count(&out, "event: content_block_start"), 1);
        assert_eq!(count(&out, "event: content_block_delta"), 2);
        assert_eq!(
            count(&out, "event: content_block_stop"),
            0,
            "Go stops the block at end(), not at the source block end"
        );

        let embedded = format!(
            "{RESPONSES_PREFIX}event: error\ndata: {{\"type\":\"error\",\"code\":\"synthetic_generated_failure\",\"message\":\"synthetic generated upstream failure\"}}\n\n"
        );
        let (out, error) = drive(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            embedded.as_bytes(),
        );
        assert_eq!(
            error.expect("embedded upstream failure").issue,
            EventCodecIssue::UpstreamFailed
        );
        assert_eq!(count(&out, "event: message_start"), 1);
        assert_eq!(count(&out, "event: content_block_start"), 1);
        assert_eq!(count(&out, "event: content_block_delta"), 2);
        assert_eq!(
            count(&out, "event: content_block_stop"),
            0,
            "the error prefix keeps the byte-identical valid prefix"
        );
    }
}
