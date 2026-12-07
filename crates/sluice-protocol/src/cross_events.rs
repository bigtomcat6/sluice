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
//! Terminal ordering: the target terminal frame is produced only by
//! [`EventStream::end_output`], and only after a clean source EOF. No encode
//! step before that point can carry a terminal.

use std::collections::VecDeque;
use std::sync::Arc;

use serde_json::Value;

use crate::cross_stream::{
    BlockId, BlockKind as CoreBlockKind, Decoder, Encoder, Event, Finish as CoreFinish,
    InFlightByteBudget, Tokens, DEFAULT_MESSAGES_MAX_WAITING_TOOL_BYTES,
    MAX_IN_FLIGHT_WAITING_BYTES,
};
use crate::ndjson::{NdjsonDecoder, NdjsonItem};
use crate::sse::{SseDecoder, SseItem};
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
    pub(crate) fn from_event(event: &Event) -> Self {
        match event {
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
            } => Self::Finish {
                finish: (*finish).into(),
                stop_sequence: stop_sequence.clone(),
            },
        }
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

/// One decoded source frame. Records are in source order. `source_terminal`
/// reports that this frame carried the protocol's genuine terminal; it does not
/// mean downstream output was written.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DecodedFrame {
    pub frame_index: u64,
    pub records: Vec<IndexedRecord>,
    pub source_terminal: bool,
    /// The first distinct upstream model observed on this stream, when the
    /// source frame carries one. It is an observation only, never policy.
    pub observed_model: Option<String>,
}

/// One bounded decode operation.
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
    observed_model: Option<String>,
    failure: Option<EventCodecError>,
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
            observed_model: None,
            failure: None,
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
        let Some(retained) = self.retained.pop_front() else {
            return Err(self.fail_encode(EventCodecIssue::Order, EVENT_DETAIL_ORDER));
        };
        debug_assert_eq!(retained.index, index);
        self.retained_bytes = self.retained_bytes.saturating_sub(retained.bytes);
        self.next_encode = self.next_encode.saturating_add(1);

        let event = match record {
            Some(record) => Some(record.into_event()),
            None => Some(retained.event),
        };

        // The combined translator drains older buffered output before it
        // encodes the next event. Mirror that order exactly.
        let mut step = EncodeStep::default();
        let drained = self.encoder.drain();
        match drained {
            Ok(drained) => {
                if let Err(error) = step.push(view(drained)) {
                    return Err(self.fail_encode(error.issue, error.detail));
                }
            }
            Err(_) => {
                return Err(self.fail_encode(EventCodecIssue::Unrepresentable, EVENT_DETAIL_TARGET));
            }
        }
        if let Some(event) = event {
            let encoded = self.encoder.encode(event);
            match encoded {
                Ok(encoded) => {
                    if let Err(error) = step.push(view(encoded)) {
                        return Err(self.fail_encode(error.issue, error.detail));
                    }
                }
                Err(_) => {
                    return Err(
                        self.fail_encode(EventCodecIssue::Unrepresentable, EVENT_DETAIL_TARGET)
                    );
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
                Err(_) => {
                    return Err(
                        self.fail_encode(EventCodecIssue::Unrepresentable, EVENT_DETAIL_TARGET)
                    );
                }
            };
            if drained.frames.is_empty() {
                break;
            }
            if drained.terminal {
                return Err(self.fail_encode(EventCodecIssue::State, EVENT_DETAIL_TERMINAL));
            }
            if let Err(error) = step.push(drained) {
                return Err(self.fail_encode(error.issue, error.detail));
            }
        }
        Ok(step)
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
        self.pending_items.clear();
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
        // Retained records from frames already returned stay encodable so a
        // caller that processes frames after a feed error can finish the valid
        // prefix. The encoder is not aborted here; abort/drop releases it.
        error
    }

    fn fail_encode(&mut self, issue: EventCodecIssue, detail: u16) -> EventCodecError {
        let error = self.fail(issue, detail);
        self.retained.clear();
        self.retained_bytes = 0;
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
            let finished = self.decoder.finish_at_eof();
            if finished.is_err() {
                return Err(self.fail(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_TERMINAL));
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
            return self.build_frame(events, true, None);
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
        self.build_frame(events, terminal, observed)
    }

    fn empty_frame(&mut self, observed: Option<String>) -> DecodedFrame {
        let frame = DecodedFrame {
            frame_index: self.next_frame,
            records: Vec::new(),
            source_terminal: false,
            observed_model: observed,
        };
        self.next_frame = self.next_frame.saturating_add(1);
        frame
    }

    fn build_frame(
        &mut self,
        events: Vec<Event>,
        terminal: bool,
        observed: Option<String>,
    ) -> Result<DecodedFrame, EventCodecError> {
        if events.len() > EVENT_STREAM_MAX_FRAME_RECORDS {
            return Err(self.fail(EventCodecIssue::TooLarge, EVENT_DETAIL_RETAINED));
        }
        let mut records = Vec::with_capacity(events.len());
        let mut pending = Vec::with_capacity(events.len());
        let mut pending_bytes = 0usize;
        for (position, event) in events.into_iter().enumerate() {
            let index = self.next_record.saturating_add(position as u64);
            let record = EventRecord::from_event(&event);
            let bytes = record.retained_bytes();
            if self.retained.len().saturating_add(position) >= EVENT_STREAM_MAX_RETAINED_RECORDS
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
                event,
                bytes,
            });
            records.push(IndexedRecord { index, record });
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
