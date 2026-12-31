//! Fixed little-endian envelope for one decoded non-stream response event.
//!
//! The ordinary gateway non-stream path uses this codec; the Go adapter remains
//! only the eligible raw Responses success bypass validator. `decode_envelope`
//! rebuilds the exact owned [`ResponseEvents`] value that the Rust encoder
//! consumes, so the Go boundary can mutate ordered parts and send them back
//! without parsing an upstream wire document.
//!
//! `sluice_response_events_encode_seeded_v1` carries a fixed 128-bit seed so the
//! Go caller can supply per-response randomness without any clock or random
//! source crossing into Rust. `sluice_response_events_encode_seeded_clock_v1`
//! adds the caller-formatted UTC encode instant for Ollama; both seeded exports
//! generate the same identities for the same seed. The unseeded encode export
//! keeps its fixed deterministic identity sequence for fixtures.
//!
//! The format is independent of the stream event codec and of [`ABI_VERSION`].
//! Startup checks its version separately.

use sluice_protocol::response_events::{
    encode_response_events_with_context_and_tool_names, InputTransformation, RawResponsesBypass,
    ResponseArguments, ResponseEncodeContext, ResponseEventError, ResponseEventIssue,
    ResponseEvents, ResponseFacts, ResponseFinish, ResponsePart, ResponsePartKind, ResponsePhase,
    ResponseUsage, RESPONSE_EVENT_MAX_BODY_BYTES, RESPONSE_EVENT_MAX_PARTS,
    RESPONSE_EVENT_MAX_RETAINED_BYTES,
};
use sluice_protocol::Protocol;

/// Envelope version checked by startup independently of the decision ABI.
pub const RESPONSE_CODEC_FORMAT_VERSION: u32 = 1;
/// Additive envelope version that carries the optional tool-call namespace at
/// part bytes 88..96. Existing v1 decode/encode exports keep the v1 layout and
/// never emit or accept this lane.
pub const RESPONSE_CODEC_FORMAT_VERSION_V2: u32 = 2;

/// Fixed response facts/header.
pub const RESPONSE_CODEC_HEADER_BYTES: usize = 112;

/// Fixed size of one ordered part record.
pub const RESPONSE_CODEC_PART_BYTES: usize = 128;

/// Bound on the ordered input-transformation section. Each entry is one byte,
/// so the byte bound and the entry count are the same number. Both directions
/// check it before allocating the section.
const RESPONSE_CODEC_MAX_TRANSFORMATIONS: usize = RESPONSE_EVENT_MAX_BODY_BYTES;

/// Bound on the caller-formatted UTC encode instant carried by
/// [`sluice_response_events_encode_seeded_clock_v1`]. Go's `time.RFC3339Nano`
/// is far shorter; this only guards the ABI before borrowing the range.
const RESPONSE_CODEC_MAX_CREATED_AT_BYTES: usize = 64;

/// Aggregate envelope bound: retained strings plus the raw Responses bypass
/// plus the bounded transformation section and fixed records. Every section is
/// still checked against its own tighter bound.
pub const RESPONSE_CODEC_MAX_EVENTS_BYTES: usize = RESPONSE_EVENT_MAX_RETAINED_BYTES
    + RESPONSE_EVENT_MAX_BODY_BYTES
    + RESPONSE_CODEC_MAX_TRANSFORMATIONS
    + RESPONSE_EVENT_MAX_PARTS * RESPONSE_CODEC_PART_BYTES
    + RESPONSE_CODEC_HEADER_BYTES;

const FLAG_USAGE_PRESENT: u16 = 1;
const FLAG_USAGE_INVALID: u16 = 2;
const FLAG_BYPASS_PRESENT: u16 = 4;
const FLAG_CLEANED_BODY: u16 = 8;
const FLAG_STOP_SEQUENCE: u16 = 16;
const FLAG_MASK: u16 = FLAG_USAGE_PRESENT
    | FLAG_USAGE_INVALID
    | FLAG_BYPASS_PRESENT
    | FLAG_CLEANED_BODY
    | FLAG_STOP_SEQUENCE;

const USAGE_INPUT: u16 = 1;
const USAGE_CACHED: u16 = 2;
const USAGE_CACHE_WRITE: u16 = 4;
const USAGE_OUTPUT: u16 = 8;
const USAGE_REASONING: u16 = 16;
const USAGE_MASK: u16 =
    USAGE_INPUT | USAGE_CACHED | USAGE_CACHE_WRITE | USAGE_OUTPUT | USAGE_REASONING;

const PART_TEXT: u16 = 1;
const PART_ID: u16 = 2;
const PART_NAME: u16 = 4;
const PART_ARGUMENTS_TEXT: u16 = 8;
const PART_ARGUMENTS_JSON: u16 = 16;
const PART_SIGNATURE: u16 = 32;
const PART_OPAQUE: u16 = 64;
const PART_PHASE_VALUE: u16 = 128;
const PART_GEMINI_RAW: u16 = 256;
const PART_NAMESPACE: u16 = 512;
const PART_PRESENCE_MASK: u16 = PART_TEXT
    | PART_ID
    | PART_NAME
    | PART_ARGUMENTS_TEXT
    | PART_ARGUMENTS_JSON
    | PART_SIGNATURE
    | PART_OPAQUE
    | PART_PHASE_VALUE
    | PART_GEMINI_RAW
    | PART_NAMESPACE;

const PHASE_ABSENT: u8 = 0;
const PHASE_NULL: u8 = 1;
const PHASE_VALUE: u8 = 2;

const PART_TAG_TEXT: u8 = 1;
const PART_TAG_THINKING: u8 = 2;
const PART_TAG_TOOL_CALL: u8 = 3;
const PART_TAG_GEMINI_OPAQUE: u8 = 4;
const PART_TAG_IMAGE: u8 = 5;

const FINISH_STOP: u8 = 1;
const FINISH_LENGTH: u8 = 2;
const FINISH_TOOL_CALLS: u8 = 3;
const FINISH_CONTENT_FILTER: u8 = 4;
const FINISH_REFUSAL: u8 = 5;

const PROTOCOL_OPENAI_CHAT: u8 = 1;
const PROTOCOL_OPENAI_RESPONSES: u8 = 2;
const PROTOCOL_ANTHROPIC_MESSAGES: u8 = 3;
const PROTOCOL_GEMINI: u8 = 4;
const PROTOCOL_OLLAMA: u8 = 5;

const TRANSFORMATION_ORGANIZATION_MISMATCH: u8 = 1;
const TRANSFORMATION_END_USER_MISMATCH: u8 = 2;
const TRANSFORMATION_MODEL_MISMATCH: u8 = 3;
const TRANSFORMATION_PREFIX_MISMATCH: u8 = 4;
const TRANSFORMATION_TURN_BOUNDARY: u8 = 5;
const TRANSFORMATION_UNKNOWN: u8 = 6;

/// One fixed envelope or event failure. `detail` is a fixed sentence chosen by
/// this module or the protocol decoder; it never contains an upstream value.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct ResponseCodecError {
    pub issue: ResponseCodecIssue,
    pub detail: &'static str,
}

/// Stable failure categories shared by envelope parsing and event decoding.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ResponseCodecIssue {
    Malformed,
    DuplicateKey,
    TooLarge,
    Unsupported,
    UpstreamFailed,
    UnmappedFinish,
    InvalidToolCallId,
    Unrepresentable,
    Version,
}

impl ResponseCodecIssue {
    /// Stable numeric code. The HTTP/event categories match
    /// [`ResponseEventIssue`]; `Version` is added for the envelope only.
    pub const fn code(self) -> u32 {
        match self {
            Self::Malformed => 1,
            Self::DuplicateKey => 2,
            Self::TooLarge => 3,
            Self::Unsupported => 4,
            Self::UpstreamFailed => 5,
            Self::UnmappedFinish => 6,
            Self::InvalidToolCallId => 7,
            Self::Unrepresentable => 8,
            Self::Version => 9,
        }
    }
}

impl ResponseCodecError {
    pub const fn new(issue: ResponseCodecIssue, detail: &'static str) -> Self {
        Self { issue, detail }
    }

    pub const fn detail(self) -> &'static str {
        self.detail
    }
}

impl From<ResponseEventError> for ResponseCodecError {
    fn from(error: ResponseEventError) -> Self {
        let issue = match error.issue {
            ResponseEventIssue::Malformed => ResponseCodecIssue::Malformed,
            ResponseEventIssue::DuplicateKey => ResponseCodecIssue::DuplicateKey,
            ResponseEventIssue::TooLarge => ResponseCodecIssue::TooLarge,
            ResponseEventIssue::Unsupported => ResponseCodecIssue::Unsupported,
            ResponseEventIssue::UpstreamFailed => ResponseCodecIssue::UpstreamFailed,
            ResponseEventIssue::UnmappedFinish => ResponseCodecIssue::UnmappedFinish,
            ResponseEventIssue::InvalidToolCallId => ResponseCodecIssue::InvalidToolCallId,
            ResponseEventIssue::Unrepresentable => ResponseCodecIssue::Unrepresentable,
        };
        Self::new(issue, error.detail)
    }
}

fn malformed(detail: &'static str) -> ResponseCodecError {
    ResponseCodecError::new(ResponseCodecIssue::Malformed, detail)
}

fn too_large(detail: &'static str) -> ResponseCodecError {
    ResponseCodecError::new(ResponseCodecIssue::TooLarge, detail)
}

fn unrepresentable(detail: &'static str) -> ResponseCodecError {
    ResponseCodecError::new(ResponseCodecIssue::Unrepresentable, detail)
}

fn protocol_tag(protocol: Protocol) -> u8 {
    match protocol {
        Protocol::OpenAiChat => PROTOCOL_OPENAI_CHAT,
        Protocol::OpenAiResponses => PROTOCOL_OPENAI_RESPONSES,
        Protocol::AnthropicMessages => PROTOCOL_ANTHROPIC_MESSAGES,
        Protocol::Gemini => PROTOCOL_GEMINI,
        Protocol::Ollama => PROTOCOL_OLLAMA,
    }
}

fn protocol_from_tag(tag: u8) -> Option<Protocol> {
    match tag {
        PROTOCOL_OPENAI_CHAT => Some(Protocol::OpenAiChat),
        PROTOCOL_OPENAI_RESPONSES => Some(Protocol::OpenAiResponses),
        PROTOCOL_ANTHROPIC_MESSAGES => Some(Protocol::AnthropicMessages),
        PROTOCOL_GEMINI => Some(Protocol::Gemini),
        PROTOCOL_OLLAMA => Some(Protocol::Ollama),
        _ => None,
    }
}

fn part_tag(kind: ResponsePartKind) -> u8 {
    match kind {
        ResponsePartKind::Text => PART_TAG_TEXT,
        ResponsePartKind::Thinking => PART_TAG_THINKING,
        ResponsePartKind::ToolCall => PART_TAG_TOOL_CALL,
        ResponsePartKind::Image => PART_TAG_IMAGE,
        ResponsePartKind::GeminiOpaque => PART_TAG_GEMINI_OPAQUE,
    }
}

fn part_kind_from_tag(tag: u8) -> Option<ResponsePartKind> {
    match tag {
        PART_TAG_TEXT => Some(ResponsePartKind::Text),
        PART_TAG_THINKING => Some(ResponsePartKind::Thinking),
        PART_TAG_TOOL_CALL => Some(ResponsePartKind::ToolCall),
        PART_TAG_IMAGE => Some(ResponsePartKind::Image),
        PART_TAG_GEMINI_OPAQUE => Some(ResponsePartKind::GeminiOpaque),
        _ => None,
    }
}

fn finish_tag(finish: ResponseFinish) -> u8 {
    match finish {
        ResponseFinish::Stop => FINISH_STOP,
        ResponseFinish::Length => FINISH_LENGTH,
        ResponseFinish::ToolCalls => FINISH_TOOL_CALLS,
        ResponseFinish::ContentFilter => FINISH_CONTENT_FILTER,
        ResponseFinish::Refusal => FINISH_REFUSAL,
    }
}

fn finish_from_tag(tag: u8) -> Option<ResponseFinish> {
    match tag {
        FINISH_STOP => Some(ResponseFinish::Stop),
        FINISH_LENGTH => Some(ResponseFinish::Length),
        FINISH_TOOL_CALLS => Some(ResponseFinish::ToolCalls),
        FINISH_CONTENT_FILTER => Some(ResponseFinish::ContentFilter),
        FINISH_REFUSAL => Some(ResponseFinish::Refusal),
        _ => None,
    }
}

fn transformation_tag(value: InputTransformation) -> u8 {
    match value {
        InputTransformation::OrganizationMismatch => TRANSFORMATION_ORGANIZATION_MISMATCH,
        InputTransformation::EndUserMismatch => TRANSFORMATION_END_USER_MISMATCH,
        InputTransformation::ModelMismatch => TRANSFORMATION_MODEL_MISMATCH,
        InputTransformation::PrefixMismatch => TRANSFORMATION_PREFIX_MISMATCH,
        InputTransformation::TurnBoundary => TRANSFORMATION_TURN_BOUNDARY,
        InputTransformation::Unknown => TRANSFORMATION_UNKNOWN,
    }
}

fn transformation_from_tag(tag: u8) -> Option<InputTransformation> {
    match tag {
        TRANSFORMATION_ORGANIZATION_MISMATCH => Some(InputTransformation::OrganizationMismatch),
        TRANSFORMATION_END_USER_MISMATCH => Some(InputTransformation::EndUserMismatch),
        TRANSFORMATION_MODEL_MISMATCH => Some(InputTransformation::ModelMismatch),
        TRANSFORMATION_PREFIX_MISMATCH => Some(InputTransformation::PrefixMismatch),
        TRANSFORMATION_TURN_BOUNDARY => Some(InputTransformation::TurnBoundary),
        TRANSFORMATION_UNKNOWN => Some(InputTransformation::Unknown),
        _ => None,
    }
}

fn put_u32(out: &mut Vec<u8>, value: u32) {
    out.extend_from_slice(&value.to_le_bytes());
}

fn put_u64(out: &mut Vec<u8>, value: u64) {
    out.extend_from_slice(&value.to_le_bytes());
}

fn read_u16(blob: &[u8], offset: usize) -> u16 {
    u16::from_le_bytes([blob[offset], blob[offset + 1]])
}

fn read_u32(blob: &[u8], offset: usize) -> u32 {
    u32::from_le_bytes([
        blob[offset],
        blob[offset + 1],
        blob[offset + 2],
        blob[offset + 3],
    ])
}

fn read_u64(blob: &[u8], offset: usize) -> u64 {
    u64::from_le_bytes([
        blob[offset],
        blob[offset + 1],
        blob[offset + 2],
        blob[offset + 3],
        blob[offset + 4],
        blob[offset + 5],
        blob[offset + 6],
        blob[offset + 7],
    ])
}

fn read_usage_counter(
    blob: &[u8],
    usage_bits: u16,
    bit: u16,
    offset: usize,
) -> Result<Option<u64>, ResponseCodecError> {
    if usage_bits & bit == 0 {
        return Ok(None);
    }
    let value = read_u64(blob, offset);
    if value > i64::MAX as u64 {
        return Err(malformed("response usage counter exceeds its range"));
    }
    Ok(Some(value))
}

struct Strings {
    bytes: Vec<u8>,
}

impl Strings {
    fn put(&mut self, value: &[u8]) -> Result<(u32, u32), ResponseCodecError> {
        let offset = u32::try_from(self.bytes.len())
            .map_err(|_| too_large("response event string section exceeds the size limit"))?;
        let len = u32::try_from(value.len())
            .map_err(|_| too_large("response event string exceeds the size limit"))?;
        let total = self
            .bytes
            .len()
            .checked_add(value.len())
            .ok_or_else(|| too_large("response event string section exceeds the size limit"))?;
        if total > RESPONSE_EVENT_MAX_RETAINED_BYTES {
            return Err(too_large(
                "response event retained payload exceeds the size limit",
            ));
        }
        self.bytes.extend_from_slice(value);
        Ok((offset, len))
    }
}

// The fixed record writer needs both the presence bit and the two offset
// slots; grouping them would only obscure the wire layout.
#[allow(clippy::too_many_arguments)]
fn put_part_string(
    record: &mut [u8; RESPONSE_CODEC_PART_BYTES],
    presence: &mut u16,
    strings: &mut Strings,
    bits: u16,
    value: &str,
    present: bool,
    offset_at: usize,
    length_at: usize,
) -> Result<(), ResponseCodecError> {
    if !present {
        return Ok(());
    }
    let (offset, len) = strings.put(value.as_bytes())?;
    *presence |= bits;
    record[offset_at..offset_at + 4].copy_from_slice(&offset.to_le_bytes());
    record[length_at..length_at + 4].copy_from_slice(&len.to_le_bytes());
    Ok(())
}

fn encode_part(
    part: &ResponsePart,
    strings: &mut Strings,
    names: bool,
) -> Result<[u8; RESPONSE_CODEC_PART_BYTES], ResponseCodecError> {
    let mut record = [0u8; RESPONSE_CODEC_PART_BYTES];
    record[0] = part_tag(part.kind);
    record[1] = part.origin.map(protocol_tag).unwrap_or(0);
    record[8..16].copy_from_slice(&part.index.to_le_bytes());
    let mut presence = 0u16;
    match part.kind {
        ResponsePartKind::Text => {
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_TEXT,
                &part.text,
                true,
                16,
                20,
            )?;
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_ID,
                &part.id,
                !part.id.is_empty(),
                24,
                28,
            )?;
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_SIGNATURE,
                &part.signature,
                !part.signature.is_empty(),
                56,
                60,
            )?;
            if part.phase.present {
                if part.phase.null {
                    if !part.phase.value.is_empty() {
                        return Err(malformed("null response phase carried a value"));
                    }
                    record[2] = PHASE_NULL;
                } else {
                    record[2] = PHASE_VALUE;
                    put_part_string(
                        &mut record,
                        &mut presence,
                        strings,
                        PART_PHASE_VALUE,
                        &part.phase.value,
                        true,
                        72,
                        76,
                    )?;
                }
            } else if part.phase.null || !part.phase.value.is_empty() {
                return Err(malformed("absent response phase carried a value"));
            }
            if !part.opaque.is_empty()
                || part.arguments.text.is_some()
                || part.arguments.json.is_some()
                || part.gemini_raw.is_some()
                || !part.name.is_empty()
                || part.namespace.is_some()
            {
                return Err(malformed("text part carried kind-inappropriate fields"));
            }
        }
        ResponsePartKind::Thinking => {
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_TEXT,
                &part.text,
                true,
                16,
                20,
            )?;
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_ID,
                &part.id,
                !part.id.is_empty(),
                24,
                28,
            )?;
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_SIGNATURE,
                &part.signature,
                !part.signature.is_empty(),
                56,
                60,
            )?;
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_OPAQUE,
                &part.opaque,
                !part.opaque.is_empty(),
                64,
                68,
            )?;
            if part.phase.present
                || part.phase.null
                || !part.phase.value.is_empty()
                || part.arguments.text.is_some()
                || part.arguments.json.is_some()
                || part.gemini_raw.is_some()
                || !part.name.is_empty()
                || part.namespace.is_some()
            {
                return Err(malformed("thinking part carried kind-inappropriate fields"));
            }
        }
        ResponsePartKind::ToolCall => {
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_ID,
                &part.id,
                true,
                24,
                28,
            )?;
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_NAME,
                &part.name,
                true,
                32,
                36,
            )?;
            if let Some(namespace) = part.namespace.as_deref() {
                if !names {
                    return Err(malformed("tool part carried a namespace in a v1 envelope"));
                }
                put_part_string(
                    &mut record,
                    &mut presence,
                    strings,
                    PART_NAMESPACE,
                    namespace,
                    true,
                    88,
                    92,
                )?;
            }
            if let Some(text) = part.arguments.text.as_deref() {
                put_part_string(
                    &mut record,
                    &mut presence,
                    strings,
                    PART_ARGUMENTS_TEXT,
                    text,
                    true,
                    40,
                    44,
                )?;
            }
            if let Some(json) = part.arguments.json.as_deref() {
                put_part_string(
                    &mut record,
                    &mut presence,
                    strings,
                    PART_ARGUMENTS_JSON,
                    json,
                    true,
                    48,
                    52,
                )?;
            }
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_SIGNATURE,
                &part.signature,
                !part.signature.is_empty(),
                56,
                60,
            )?;
            if part.phase.present
                || part.phase.null
                || !part.phase.value.is_empty()
                || !part.text.is_empty()
                || !part.opaque.is_empty()
                || part.gemini_raw.is_some()
            {
                return Err(malformed("tool part carried kind-inappropriate fields"));
            }
        }
        ResponsePartKind::Image => {
            if part.phase.present
                || part.phase.null
                || !part.phase.value.is_empty()
                || part.arguments.text.is_some()
                || part.arguments.json.is_some()
                || part.gemini_raw.is_some()
                || part.namespace.is_some()
                || !part.signature.is_empty()
                || !part.opaque.is_empty()
                || (part.text.is_empty() != part.name.is_empty())
                || (!part.text.is_empty() && !part.id.is_empty())
            {
                return Err(malformed("image part carried kind-inappropriate fields"));
            }
            if !part.text.is_empty() {
                put_part_string(
                    &mut record,
                    &mut presence,
                    strings,
                    PART_TEXT,
                    &part.text,
                    true,
                    16,
                    20,
                )?;
                put_part_string(
                    &mut record,
                    &mut presence,
                    strings,
                    PART_NAME,
                    &part.name,
                    true,
                    32,
                    36,
                )?;
            } else if !part.id.is_empty() {
                put_part_string(
                    &mut record,
                    &mut presence,
                    strings,
                    PART_ID,
                    &part.id,
                    true,
                    24,
                    28,
                )?;
            }
            // No source is the fixed notice; the empty presence word carries it.
        }
        ResponsePartKind::GeminiOpaque => {
            let raw = part
                .gemini_raw
                .as_deref()
                .ok_or_else(|| unrepresentable("opaque Gemini part has no raw JSON"))?;
            put_part_string(
                &mut record,
                &mut presence,
                strings,
                PART_GEMINI_RAW,
                raw,
                true,
                80,
                84,
            )?;
            if part.phase.present
                || part.phase.null
                || !part.phase.value.is_empty()
                || !part.text.is_empty()
                || !part.id.is_empty()
                || !part.name.is_empty()
                || part.namespace.is_some()
                || part.arguments.text.is_some()
                || part.arguments.json.is_some()
                || !part.signature.is_empty()
                || !part.opaque.is_empty()
            {
                return Err(malformed(
                    "opaque Gemini part carried kind-inappropriate fields",
                ));
            }
        }
    }
    record[4..6].copy_from_slice(&presence.to_le_bytes());
    Ok(record)
}

/// Serialize one decoded response into the fixed envelope.
pub fn encode_envelope(events: &ResponseEvents) -> Result<Vec<u8>, ResponseCodecError> {
    encode_envelope_with(events, false)
}

/// Encode the additive v2 envelope. Only this path may carry a tool-call
/// namespace; the v1 export above stays byte-identical and rejects it.
pub fn encode_envelope_v2(events: &ResponseEvents) -> Result<Vec<u8>, ResponseCodecError> {
    encode_envelope_with(events, true)
}

fn encode_envelope_with(
    events: &ResponseEvents,
    names: bool,
) -> Result<Vec<u8>, ResponseCodecError> {
    let version = if names {
        RESPONSE_CODEC_FORMAT_VERSION_V2
    } else {
        RESPONSE_CODEC_FORMAT_VERSION
    };
    if events.parts.len() > RESPONSE_EVENT_MAX_PARTS {
        return Err(too_large("response has too many parts"));
    }
    let parts_bytes = events
        .parts
        .len()
        .checked_mul(RESPONSE_CODEC_PART_BYTES)
        .ok_or_else(|| too_large("response event parts exceed the size limit"))?;
    let mut strings = Strings { bytes: Vec::new() };
    let mut part_records = Vec::with_capacity(parts_bytes);
    for part in &events.parts {
        let record = encode_part(part, &mut strings, names)?;
        part_records.extend_from_slice(&record);
    }

    if events.facts.input_transformations.len() > RESPONSE_CODEC_MAX_TRANSFORMATIONS {
        return Err(too_large(
            "response transformation section exceeds the size limit",
        ));
    }
    let mut transformations = Vec::with_capacity(events.facts.input_transformations.len());
    for transformation in &events.facts.input_transformations {
        transformations.push(transformation_tag(*transformation));
    }

    let (id_offset, id_len) = strings.put(events.facts.id.as_bytes())?;
    let (model_offset, model_len) = strings.put(events.facts.model.as_bytes())?;
    let (stop_offset, stop_len, stop_present) = match events.facts.stop_sequence.as_deref() {
        Some(sequence) => {
            let (offset, len) = strings.put(sequence.as_bytes())?;
            (offset, len, true)
        }
        None => (0, 0, false),
    };

    let usage = events.facts.usage;
    if usage.invalid && !usage.present {
        return Err(malformed("invalid usage was not present"));
    }
    if usage.invalid && usage.is_known() {
        return Err(malformed("invalid usage carried known counters"));
    }
    if !usage.present && usage.is_known() {
        return Err(malformed("absent usage carried counters"));
    }
    if [
        usage.input,
        usage.cached,
        usage.cache_write,
        usage.output,
        usage.reasoning,
    ]
    .into_iter()
    .flatten()
    .any(|counter| counter > i64::MAX as u64)
    {
        return Err(malformed("response usage counter exceeds its range"));
    }
    let mut usage_bits = 0u16;
    for (present, bit) in [
        (usage.input.is_some(), USAGE_INPUT),
        (usage.cached.is_some(), USAGE_CACHED),
        (usage.cache_write.is_some(), USAGE_CACHE_WRITE),
        (usage.output.is_some(), USAGE_OUTPUT),
        (usage.reasoning.is_some(), USAGE_REASONING),
    ] {
        if present {
            usage_bits |= bit;
        }
    }

    let (bypass_present, cleaned_present, cleaned_body) = match &events.raw_responses {
        None => (false, false, &[][..]),
        Some(RawResponsesBypass { cleaned_body }) => (
            true,
            cleaned_body.is_some(),
            cleaned_body.as_deref().unwrap_or(&[]),
        ),
    };
    if bypass_present && events.facts.source != Protocol::OpenAiResponses {
        return Err(malformed(
            "raw Responses bypass is only valid for an openai-responses source",
        ));
    }
    if cleaned_body.len() > RESPONSE_EVENT_MAX_BODY_BYTES {
        return Err(too_large(
            "raw Responses cleaned body exceeds the size limit",
        ));
    }

    let string_bytes = strings.bytes.len();
    let total = RESPONSE_CODEC_HEADER_BYTES
        .checked_add(parts_bytes)
        .and_then(|value| value.checked_add(transformations.len()))
        .and_then(|value| value.checked_add(string_bytes))
        .and_then(|value| value.checked_add(cleaned_body.len()))
        .ok_or_else(|| too_large("response event envelope exceeds the size limit"))?;
    if total > RESPONSE_CODEC_MAX_EVENTS_BYTES {
        return Err(too_large("response event envelope exceeds the size limit"));
    }
    let string_bytes = u32::try_from(string_bytes)
        .map_err(|_| too_large("response event string section exceeds the size limit"))?;
    let transformation_count = u32::try_from(transformations.len())
        .map_err(|_| too_large("response has too many input transformations"))?;
    let cleaned_len = u32::try_from(cleaned_body.len())
        .map_err(|_| too_large("raw Responses cleaned body exceeds the size limit"))?;

    let mut out = Vec::with_capacity(total);
    put_u32(&mut out, version);
    put_u32(&mut out, events.parts.len() as u32);
    put_u32(&mut out, string_bytes);
    put_u32(&mut out, transformation_count);
    put_u32(&mut out, id_offset);
    put_u32(&mut out, id_len);
    put_u32(&mut out, model_offset);
    put_u32(&mut out, model_len);
    put_u32(&mut out, stop_offset);
    put_u32(&mut out, stop_len);
    put_u32(&mut out, cleaned_len);
    put_u32(&mut out, 0);
    out.push(protocol_tag(events.facts.source));
    out.push(finish_tag(events.facts.finish));
    let mut flags = 0u16;
    if usage.present {
        flags |= FLAG_USAGE_PRESENT;
    }
    if usage.invalid {
        flags |= FLAG_USAGE_INVALID;
    }
    if bypass_present {
        flags |= FLAG_BYPASS_PRESENT;
    }
    if cleaned_present {
        flags |= FLAG_CLEANED_BODY;
    }
    if stop_present {
        flags |= FLAG_STOP_SEQUENCE;
    }
    out.extend_from_slice(&flags.to_le_bytes());
    out.extend_from_slice(&usage_bits.to_le_bytes());
    out.extend_from_slice(&0u16.to_le_bytes());
    for value in [
        usage.input,
        usage.cached,
        usage.cache_write,
        usage.output,
        usage.reasoning,
    ] {
        put_u64(&mut out, value.unwrap_or(0));
    }
    out.extend_from_slice(&[0u8; 16]);
    out.extend_from_slice(&part_records);
    out.extend_from_slice(&transformations);
    out.extend_from_slice(&strings.bytes);
    out.extend_from_slice(cleaned_body);
    Ok(out)
}

fn read_string(
    section: &[u8],
    offset: u32,
    len: u32,
    present: bool,
    copied: &mut usize,
) -> Result<Option<String>, ResponseCodecError> {
    if !present {
        if offset != 0 || len != 0 {
            return Err(malformed("absent response string carried a range"));
        }
        return Ok(None);
    }
    let len_usize = len as usize;
    *copied = copied
        .checked_add(len_usize)
        .ok_or_else(|| malformed("response string ranges exceed the size limit"))?;
    if *copied > section.len() {
        return Err(malformed(
            "overlapping response string ranges exceed the string section",
        ));
    }
    let start = offset as usize;
    let end = start
        .checked_add(len_usize)
        .ok_or_else(|| malformed("response string range overflowed"))?;
    let value = section
        .get(start..end)
        .ok_or_else(|| malformed("response string range is outside the string section"))?;
    let value =
        std::str::from_utf8(value).map_err(|_| malformed("response string is not UTF-8"))?;
    Ok(Some(value.to_owned()))
}

fn optional_string(
    section: &[u8],
    offset: u32,
    len: u32,
    presence: u16,
    bits: u16,
    copied: &mut usize,
) -> Result<Option<String>, ResponseCodecError> {
    read_string(section, offset, len, presence & bits != 0, copied)
}

fn decode_part(
    record: &[u8],
    strings: &[u8],
    copied: &mut usize,
    names: bool,
) -> Result<ResponsePart, ResponseCodecError> {
    if record.len() != RESPONSE_CODEC_PART_BYTES {
        return Err(malformed("response part record is truncated"));
    }
    if record[3] != 0
        || record[6] != 0
        || record[7] != 0
        || record[96..].iter().any(|value| *value != 0)
    {
        return Err(malformed("response part reserved bytes are not zero"));
    }
    let kind = part_kind_from_tag(record[0])
        .ok_or_else(|| malformed("response part kind is not recognized"))?;
    let origin = if record[1] == 0 {
        None
    } else {
        Some(
            protocol_from_tag(record[1])
                .ok_or_else(|| malformed("response part origin is not a conversation protocol"))?,
        )
    };
    let phase_state = record[2];
    if phase_state > PHASE_VALUE {
        return Err(malformed("response phase state is not recognized"));
    }
    let presence = read_u16(record, 4);
    let presence_mask = if names {
        PART_PRESENCE_MASK
    } else {
        PART_PRESENCE_MASK & !PART_NAMESPACE
    };
    if presence & !presence_mask != 0 {
        return Err(malformed("response part presence bits are not recognized"));
    }
    let text = optional_string(
        strings,
        read_u32(record, 16),
        read_u32(record, 20),
        presence,
        PART_TEXT,
        copied,
    )?;
    let id = optional_string(
        strings,
        read_u32(record, 24),
        read_u32(record, 28),
        presence,
        PART_ID,
        copied,
    )?;
    let name = optional_string(
        strings,
        read_u32(record, 32),
        read_u32(record, 36),
        presence,
        PART_NAME,
        copied,
    )?;
    let namespace = if names {
        optional_string(
            strings,
            read_u32(record, 88),
            read_u32(record, 92),
            presence,
            PART_NAMESPACE,
            copied,
        )?
    } else {
        None
    };
    if presence & PART_NAMESPACE == 0 && (read_u32(record, 88) != 0 || read_u32(record, 92) != 0) {
        return Err(malformed("response part namespace bytes are not zero"));
    }
    let arguments_text = optional_string(
        strings,
        read_u32(record, 40),
        read_u32(record, 44),
        presence,
        PART_ARGUMENTS_TEXT,
        copied,
    )?;
    let arguments_json = optional_string(
        strings,
        read_u32(record, 48),
        read_u32(record, 52),
        presence,
        PART_ARGUMENTS_JSON,
        copied,
    )?;
    let signature = optional_string(
        strings,
        read_u32(record, 56),
        read_u32(record, 60),
        presence,
        PART_SIGNATURE,
        copied,
    )?;
    let opaque = optional_string(
        strings,
        read_u32(record, 64),
        read_u32(record, 68),
        presence,
        PART_OPAQUE,
        copied,
    )?;
    let phase_value = optional_string(
        strings,
        read_u32(record, 72),
        read_u32(record, 76),
        presence,
        PART_PHASE_VALUE,
        copied,
    )?;
    let gemini_raw = optional_string(
        strings,
        read_u32(record, 80),
        read_u32(record, 84),
        presence,
        PART_GEMINI_RAW,
        copied,
    )?;
    let index = read_u64(record, 8);

    let mut part = ResponsePart {
        kind,
        index,
        origin,
        ..ResponsePart::default()
    };
    match kind {
        ResponsePartKind::Text => {
            if presence & !(PART_TEXT | PART_ID | PART_SIGNATURE | PART_PHASE_VALUE) != 0 {
                return Err(malformed("text part carried kind-inappropriate fields"));
            }
            part.text = text.ok_or_else(|| malformed("text part has no text field"))?;
            part.id = id.unwrap_or_default();
            part.signature = signature.unwrap_or_default();
            if name.is_some()
                || namespace.is_some()
                || arguments_text.is_some()
                || arguments_json.is_some()
                || opaque.is_some()
                || gemini_raw.is_some()
            {
                return Err(malformed("text part carried kind-inappropriate fields"));
            }
            match phase_state {
                PHASE_ABSENT => {
                    if phase_value.is_some() {
                        return Err(malformed("absent response phase carried a value"));
                    }
                }
                PHASE_NULL => {
                    if phase_value.is_some() {
                        return Err(malformed("null response phase carried a value"));
                    }
                    part.phase = ResponsePhase::null();
                }
                PHASE_VALUE => {
                    part.phase = ResponsePhase {
                        value: phase_value
                            .ok_or_else(|| malformed("value response phase has no value"))?,
                        present: true,
                        null: false,
                    };
                }
                _ => return Err(malformed("response phase state is not recognized")),
            }
        }
        ResponsePartKind::Thinking => {
            if phase_state != PHASE_ABSENT
                || presence & !(PART_TEXT | PART_ID | PART_SIGNATURE | PART_OPAQUE) != 0
            {
                return Err(malformed("thinking part carried kind-inappropriate fields"));
            }
            part.text = text.ok_or_else(|| malformed("thinking part has no text field"))?;
            part.id = id.unwrap_or_default();
            part.signature = signature.unwrap_or_default();
            part.opaque = opaque.unwrap_or_default();
            if name.is_some()
                || namespace.is_some()
                || arguments_text.is_some()
                || arguments_json.is_some()
                || phase_value.is_some()
                || gemini_raw.is_some()
            {
                return Err(malformed("thinking part carried kind-inappropriate fields"));
            }
        }
        ResponsePartKind::ToolCall => {
            if phase_state != PHASE_ABSENT
                || presence
                    & !(PART_ID
                        | PART_NAME
                        | PART_NAMESPACE
                        | PART_ARGUMENTS_TEXT
                        | PART_ARGUMENTS_JSON
                        | PART_SIGNATURE)
                    != 0
            {
                return Err(malformed("tool part carried kind-inappropriate fields"));
            }
            part.id = id.ok_or_else(|| malformed("tool part has no id field"))?;
            part.name = name.ok_or_else(|| malformed("tool part has no name field"))?;
            part.namespace = namespace;
            part.arguments = ResponseArguments {
                text: arguments_text,
                json: arguments_json,
            };
            part.signature = signature.unwrap_or_default();
            if text.is_some() || opaque.is_some() || phase_value.is_some() || gemini_raw.is_some() {
                return Err(malformed("tool part carried kind-inappropriate fields"));
            }
        }
        ResponsePartKind::Image => {
            if phase_state != PHASE_ABSENT
                || origin.is_some()
                || presence & !(PART_TEXT | PART_ID | PART_NAME) != 0
            {
                return Err(malformed("image part carried kind-inappropriate fields"));
            }
            match (text, name, id) {
                (Some(data), Some(media_type), None) => {
                    part.text = data;
                    part.name = media_type;
                }
                (None, None, Some(url)) => part.id = url,
                // The empty source is the fixed notice for an image the cross
                // decoder could not carry as bytes.
                (None, None, None) => {}
                _ => return Err(malformed("image part has no complete source")),
            }
            if arguments_text.is_some()
                || arguments_json.is_some()
                || signature.is_some()
                || opaque.is_some()
                || phase_value.is_some()
                || gemini_raw.is_some()
                || namespace.is_some()
            {
                return Err(malformed("image part carried kind-inappropriate fields"));
            }
        }
        ResponsePartKind::GeminiOpaque => {
            if phase_state != PHASE_ABSENT || presence != PART_GEMINI_RAW {
                return Err(malformed(
                    "opaque Gemini part carried kind-inappropriate fields",
                ));
            }
            part.gemini_raw =
                Some(gemini_raw.ok_or_else(|| malformed("opaque Gemini part has no raw JSON"))?);
            if text.is_some()
                || id.is_some()
                || name.is_some()
                || arguments_text.is_some()
                || arguments_json.is_some()
                || signature.is_some()
                || opaque.is_some()
                || phase_value.is_some()
            {
                return Err(malformed(
                    "opaque Gemini part carried kind-inappropriate fields",
                ));
            }
        }
    }
    Ok(part)
}

/// Parse one fixed envelope back into the exact owned response events.
pub fn decode_envelope(blob: &[u8]) -> Result<ResponseEvents, ResponseCodecError> {
    decode_envelope_with(blob, RESPONSE_CODEC_FORMAT_VERSION, false)
}

/// Decode the additive v2 envelope that may carry a tool-call namespace. The
/// v1 export above stays byte-identical and rejects a v2 document.
pub fn decode_envelope_v2(blob: &[u8]) -> Result<ResponseEvents, ResponseCodecError> {
    decode_envelope_with(blob, RESPONSE_CODEC_FORMAT_VERSION_V2, true)
}

fn decode_envelope_with(
    blob: &[u8],
    version: u32,
    names: bool,
) -> Result<ResponseEvents, ResponseCodecError> {
    if blob.len() > RESPONSE_CODEC_MAX_EVENTS_BYTES {
        return Err(too_large("response event envelope exceeds the size limit"));
    }
    if blob.len() < RESPONSE_CODEC_HEADER_BYTES {
        return Err(malformed("response event envelope is truncated"));
    }
    if read_u32(blob, 0) != version {
        return Err(ResponseCodecError::new(
            ResponseCodecIssue::Version,
            "response event envelope version is not supported",
        ));
    }
    let part_count = read_u32(blob, 4) as usize;
    if part_count > RESPONSE_EVENT_MAX_PARTS {
        return Err(too_large("response has too many parts"));
    }
    let string_bytes = read_u32(blob, 8) as usize;
    let transformation_count = read_u32(blob, 12) as usize;
    if transformation_count > RESPONSE_CODEC_MAX_TRANSFORMATIONS {
        return Err(too_large(
            "response transformation section exceeds the size limit",
        ));
    }
    let id_offset = read_u32(blob, 16);
    let id_len = read_u32(blob, 20);
    let model_offset = read_u32(blob, 24);
    let model_len = read_u32(blob, 28);
    let stop_offset = read_u32(blob, 32);
    let stop_len = read_u32(blob, 36);
    let cleaned_len = read_u32(blob, 40) as usize;
    if read_u32(blob, 44) != 0
        || read_u16(blob, 54) != 0
        || blob[96..RESPONSE_CODEC_HEADER_BYTES]
            .iter()
            .any(|value| *value != 0)
    {
        return Err(malformed(
            "response event header reserved bytes are not zero",
        ));
    }
    if string_bytes > RESPONSE_EVENT_MAX_RETAINED_BYTES {
        return Err(too_large(
            "response event retained payload exceeds the size limit",
        ));
    }
    if cleaned_len > RESPONSE_EVENT_MAX_BODY_BYTES {
        return Err(too_large(
            "raw Responses cleaned body exceeds the size limit",
        ));
    }
    let parts_bytes = part_count
        .checked_mul(RESPONSE_CODEC_PART_BYTES)
        .ok_or_else(|| malformed("response part section overflowed"))?;
    let parts_end = RESPONSE_CODEC_HEADER_BYTES
        .checked_add(parts_bytes)
        .ok_or_else(|| malformed("response part section overflowed"))?;
    let transformations_end = parts_end
        .checked_add(transformation_count)
        .ok_or_else(|| malformed("response transformation section overflowed"))?;
    let strings_end = transformations_end
        .checked_add(string_bytes)
        .ok_or_else(|| malformed("response string section overflowed"))?;
    let total = strings_end
        .checked_add(cleaned_len)
        .ok_or_else(|| malformed("response event envelope overflowed"))?;
    if total != blob.len() {
        return Err(malformed(
            "response event envelope sections do not match its length",
        ));
    }
    let flags = read_u16(blob, 50);
    if flags & !FLAG_MASK != 0 {
        return Err(malformed("response event flags are not recognized"));
    }
    let usage_bits = read_u16(blob, 52);
    if usage_bits & !USAGE_MASK != 0 {
        return Err(malformed("response usage presence bits are not recognized"));
    }
    if flags & FLAG_USAGE_INVALID != 0 && flags & FLAG_USAGE_PRESENT == 0 {
        return Err(malformed("invalid usage was not present"));
    }
    if flags & FLAG_USAGE_INVALID != 0 && usage_bits != 0 {
        return Err(malformed("invalid usage carried known counters"));
    }
    if flags & FLAG_USAGE_PRESENT == 0 && usage_bits != 0 {
        return Err(malformed("absent usage carried counters"));
    }
    let source = protocol_from_tag(blob[48])
        .ok_or_else(|| malformed("response source is not a conversation protocol"))?;
    let finish = finish_from_tag(blob[49])
        .ok_or_else(|| malformed("response finish reason is not recognized"))?;
    if flags & FLAG_BYPASS_PRESENT == 0 {
        if flags & FLAG_CLEANED_BODY != 0 || cleaned_len != 0 {
            return Err(malformed(
                "raw Responses cleaned body is present without a bypass",
            ));
        }
    } else if source != Protocol::OpenAiResponses {
        return Err(malformed(
            "raw Responses bypass is only valid for an openai-responses source",
        ));
    }
    if flags & FLAG_CLEANED_BODY == 0 && cleaned_len != 0 {
        return Err(malformed(
            "raw Responses cleaned body is present without its flag",
        ));
    }

    let transformations = &blob[parts_end..transformations_end];
    let strings = &blob[transformations_end..strings_end];
    let raw = &blob[strings_end..];
    let mut copied = 0usize;
    let id = read_string(strings, id_offset, id_len, true, &mut copied)?.unwrap_or_default();
    let model =
        read_string(strings, model_offset, model_len, true, &mut copied)?.unwrap_or_default();
    let stop_sequence = optional_string(
        strings,
        stop_offset,
        stop_len,
        flags,
        FLAG_STOP_SEQUENCE,
        &mut copied,
    )?;

    let mut input_transformations = Vec::with_capacity(transformation_count);
    for tag in transformations {
        input_transformations.push(
            transformation_from_tag(*tag)
                .ok_or_else(|| malformed("response input transformation is not recognized"))?,
        );
    }

    let usage = if flags & FLAG_USAGE_PRESENT == 0 {
        ResponseUsage::default()
    } else {
        ResponseUsage {
            input: read_usage_counter(blob, usage_bits, USAGE_INPUT, 56)?,
            cached: read_usage_counter(blob, usage_bits, USAGE_CACHED, 64)?,
            cache_write: read_usage_counter(blob, usage_bits, USAGE_CACHE_WRITE, 72)?,
            output: read_usage_counter(blob, usage_bits, USAGE_OUTPUT, 80)?,
            reasoning: read_usage_counter(blob, usage_bits, USAGE_REASONING, 88)?,
            present: true,
            invalid: flags & FLAG_USAGE_INVALID != 0,
        }
    };

    let mut parts = Vec::with_capacity(part_count);
    for position in 0..part_count {
        let start = RESPONSE_CODEC_HEADER_BYTES + position * RESPONSE_CODEC_PART_BYTES;
        parts.push(decode_part(
            &blob[start..start + RESPONSE_CODEC_PART_BYTES],
            strings,
            &mut copied,
            names,
        )?);
    }

    let raw_responses = if flags & FLAG_BYPASS_PRESENT == 0 {
        None
    } else {
        Some(RawResponsesBypass {
            cleaned_body: (flags & FLAG_CLEANED_BODY != 0).then(|| raw.to_vec()),
        })
    };

    Ok(ResponseEvents {
        facts: ResponseFacts {
            source,
            id,
            model,
            finish,
            stop_sequence,
            usage,
            input_transformations,
        },
        parts,
        raw_responses,
    })
}

/// Encode one fixed envelope with caller-supplied per-response identity
/// randomness.
///
/// The Go caller owns the randomness and passes a fixed 128-bit seed, so this
/// codec never reads a random source or the system clock. Every generated
/// target identity derives from the seed; source-supplied semantic identities
/// keep the existing preservation and sanitization rules. The seed is not
/// retained. The encoder's explicit fixture context keeps its fixed fallback
/// `created_at`.
///
/// # Safety
/// `target_id` and `events` must describe readable ranges for this call, and
/// `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_response_events_encode_seeded_v1(
    target_id: *const u8,
    target_id_len: usize,
    events: *const u8,
    events_len: usize,
    seed_hi: u64,
    seed_lo: u64,
    out: *mut crate::SluiceResponseEventsOutput,
) -> u32 {
    unsafe {
        encode_seeded(
            target_id,
            target_id_len,
            events,
            events_len,
            seed_hi,
            seed_lo,
            None,
            None,
            out,
        )
    }
}

/// Encode one fixed envelope with caller-supplied identity randomness and the
/// exact Go-formatted UTC encode instant.
///
/// `created_at` is the non-empty RFC 3339 UTC string produced by Go's
/// `time.Time.UTC().Format(time.RFC3339Nano)`. This codec copies it verbatim
/// into Ollama's `created_at`; it never reads a system or wall clock. The two
/// seeded exports generate the same identities for the same seed.
///
/// # Safety
/// `target_id`, `events` and `created_at` must describe readable ranges for
/// this call, and `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_response_events_encode_seeded_clock_v1(
    target_id: *const u8,
    target_id_len: usize,
    events: *const u8,
    events_len: usize,
    seed_hi: u64,
    seed_lo: u64,
    created_at: *const u8,
    created_at_len: usize,
    out: *mut crate::SluiceResponseEventsOutput,
) -> u32 {
    unsafe {
        encode_seeded(
            target_id,
            target_id_len,
            events,
            events_len,
            seed_hi,
            seed_lo,
            Some((created_at, created_at_len)),
            None,
            out,
        )
    }
}

/// Encode one fixed envelope with caller-supplied identity randomness, the
/// exact Go-formatted UTC encode instant and the selected attempt's namespace
/// tool alias table.
///
/// `tool_names` is the fixed little-endian table produced by the Rust request
/// conversion and carried unchanged by the caller. Responses restores
/// namespace, custom and plain aliases; Messages restores ordinary plain
/// aliases; every other target ignores it. An empty table keeps the ordinary
/// unnamespaced path. This is the additive v2-envelope encode; the existing
/// seeded exports stay v1 and reject a namespace part.
///
/// # Safety
/// `target_id`, `events`, `created_at` and `tool_names` must describe readable
/// ranges for this call, `out` must be null or writable, and `out` must overlap
/// no input range.
#[no_mangle]
pub unsafe extern "C" fn sluice_response_events_encode_seeded_clock_names_v1(
    target_id: *const u8,
    target_id_len: usize,
    events: *const u8,
    events_len: usize,
    seed_hi: u64,
    seed_lo: u64,
    created_at: *const u8,
    created_at_len: usize,
    tool_names: *const u8,
    tool_names_len: usize,
    out: *mut crate::SluiceResponseEventsOutput,
) -> u32 {
    unsafe {
        encode_seeded(
            target_id,
            target_id_len,
            events,
            events_len,
            seed_hi,
            seed_lo,
            Some((created_at, created_at_len)),
            Some((tool_names, tool_names_len)),
            out,
        )
    }
}

/// Shared seeded encode path. `created_at` carries the validated caller clock
/// range; `None` keeps the deterministic fixture fallback. `tool_names` is the
/// optional additive alias table; the target decides which plain, namespace or
/// custom entries it restores.
#[allow(clippy::too_many_arguments)]
unsafe fn encode_seeded(
    target_id: *const u8,
    target_id_len: usize,
    events: *const u8,
    events_len: usize,
    seed_hi: u64,
    seed_lo: u64,
    created_at: Option<(*const u8, usize)>,
    tool_names: Option<(*const u8, usize)>,
    out: *mut crate::SluiceResponseEventsOutput,
) -> u32 {
    crate::guard_response_events(out, |out| {
        if let Err(status) =
            crate::check_event_part(target_id as usize, target_id_len, crate::EVENT_MAX_ID_BYTES)
        {
            return status;
        }
        if let Err(status) =
            crate::check_event_part(events as usize, events_len, RESPONSE_CODEC_MAX_EVENTS_BYTES)
        {
            return status;
        }
        let target = match unsafe { crate::text(target_id as usize, target_id_len) } {
            Ok(target) => target,
            Err(status) => return status,
        };
        let target = match Protocol::from_id(target) {
            Some(target) => target,
            None => return crate::STATUS_INVALID_ARGUMENT,
        };
        let created_at = match created_at {
            None => String::new(),
            Some((address, len)) => {
                if let Err(status) = crate::check_event_part(
                    address as usize,
                    len,
                    RESPONSE_CODEC_MAX_CREATED_AT_BYTES,
                ) {
                    return status;
                }
                match unsafe { crate::text(address as usize, len) } {
                    Ok(value) if !value.is_empty() => value.to_string(),
                    _ => return crate::STATUS_INVALID_ARGUMENT,
                }
            }
        };
        let names_present = tool_names.is_some();
        let tool_names = match tool_names {
            None => sluice_protocol::tool_names::ToolNameMap::default(),
            Some((address, len)) => {
                match unsafe { crate::tool_names_codec::copy_from_borrowed(address as usize, len) }
                {
                    Ok(map) => map,
                    Err(status) => return status,
                }
            }
        };
        let events = unsafe { crate::bytes(events as usize, events_len) };
        let decoded = if names_present {
            decode_envelope_v2(events)
        } else {
            decode_envelope(events)
        };
        let events = match decoded {
            Ok(events) => events,
            Err(error) => {
                crate::set_response_error(out, error);
                return crate::STATUS_OK;
            }
        };
        let context = ResponseEncodeContext {
            id_seed: format!("{seed_hi:016x}{seed_lo:016x}"),
            created_at,
            ..ResponseEncodeContext::default()
        };
        match encode_response_events_with_context_and_tool_names(
            target,
            &events,
            &context,
            &tool_names,
        ) {
            Ok(body) => {
                out.code = 0;
                crate::set_response_body(out, body);
                crate::STATUS_OK
            }
            Err(error) => {
                crate::set_response_error(out, error.into());
                crate::STATUS_OK
            }
        }
    })
}
