//! Fixed little-endian envelope for one legacy same-wire Chat projection.
//!
//! The ordinary legacy Chat relay uses this envelope. It carries the bounded
//! typed facts the relay policy consumes, the legacy-observed non-null raw
//! usage token (exact source bytes, or the compacted token after content-part
//! normalization), plus either an unchanged-passthrough flag or the exact
//! Rust-encoded replacement data payload. Go never parses an upstream Chat
//! document.
//!
//! Layout (v3, little-endian):
//!
//! ```text
//! header (128 bytes)
//!   0   u32 format_version = 3
//!   4   u32 flags (1 unchanged output, 2 usage-only, 4 has choice,
//!       8 exact raw usage bytes present)
//!   8   u32 occurrence_count
//!   12  u32 string_bytes
//!   16  u32 rewritten_bytes
//!   20  u32 source scope offset
//!   24  u8  model state (0 absent, 1 declared, 2 invalid)
//!   25  u8  semantic bits
//!   26  u8  answer kind, 27 u8 answer text
//!   28  u8  answer branch present
//!   29  u8  finish present, 30 u8 finish class
//!   31  u8  tool-order finish present, 32 u8 tool-order finish class
//!   33  u8  tool-order field present, 34 u8 tool-order field
//!   35  u8  reserved = 0
//!   36  u32 model offset, 40 u32 model len
//!   44  u32 finish value offset, 48 u32 finish value len
//!   52  u32 source scope length
//!   56  u64 choice, 64 u64 answer branch, 72 u64 finish choice
//!   80  u8 usage present, 81 u8 usage null, 82 u8 usage state
//!   83  u8 usage counter bits
//!   84  u32 exact raw usage byte count, 0 when the flag is clear
//!   88  u64 input, 96 u64 output, 104 u64 cached read, 112 u64 reasoning
//!   120 u8 error present, 121 u8 error null, 122 u8 error object
//!   123 u8 error status present, 124 u16 error status
//!   126 u16 reserved = 0
//!
//! occurrences[occurrence_count] (64 bytes each)
//!   0 u32 immutable id, 4 u8 kind, 5 u8 field, 6 u8 container, 7 u8 reserved
//!   8 u32 field-name offset, 12 u32 field-name len
//!   16 u32 value offset, 20 u32 value len
//!   24 u64 choice
//!   32 u8 tool present, 40 u64 tool
//!   48 u8 call present, 56 u64 call
//!
//! string section: the 32-byte SHA-256 source scope, model, finish value, then
//! occurrence field names and values
//! rewritten section: the Rust-encoded replacement payload, only when the
//! unchanged flag is clear
//! raw usage section: legacy-observed top-level usage token bytes, only when
//! the raw usage flag is set; it follows the rewritten section
//! ```
//!
//! The format is independent of the stream event codec, the non-stream
//! response event envelope and [`ABI_VERSION`](crate::ABI_VERSION). Startup
//! checks its version separately.
//!
//! Remaining boundary: this slice carries the projector's own replacement
//! payload, so Go can forward a changed shape without parsing JSON. A
//! Go-mutated occurrence set is not rendered back into a new Chat payload yet;
//! the legacy privacy rewrite still owns that step. Error message text is also
//! not retained: the envelope carries only the typed presence/null/object/status
//! observation. A reasoning collision carries the declared-model fact observed
//! before the mapping in a separate fixed diagnostic, because the legacy relay
//! records that observation before it reports the transform failure.

use sluice_protocol::cross_stream::chat_response_events::{
    ChatAnswerFacts, ChatAnswerKind, ChatCodecError, ChatContainerKind, ChatContentIssue,
    ChatErrorFacts, ChatFacts, ChatFinishClass, ChatFinishFacts, ChatModelFact, ChatOccurrence,
    ChatOccurrenceField, ChatOccurrenceKind, ChatOccurrencePatch, ChatOutput, ChatProjection,
    ChatRenderError, ChatRenderIssue, ChatRendered, ChatResponseCodec, ChatResponseRenderer,
    ChatSemanticFacts, ChatShapeError, ChatShapeIssue, ChatSourceScope, ChatToolOrderFacts,
    ChatToolOrderField, ChatUsageFacts, ChatUsageState, CHAT_BODY_LIMIT, CHAT_STREAM_DATA_LIMIT,
};

/// Envelope version checked by startup independently of the decision ABI.
/// Version 3 carries the legacy-observed non-null top-level usage token so
/// the legacy relay keeps its RawUsage side channel without a Go parse. Version 2 changed
/// the source binding to a 32-byte SHA-256 digest; an archive built for an
/// older layout must be rejected rather than read under the new one.
pub const CHAT_EVENT_FORMAT_VERSION: u32 = 3;

/// Fixed facts/header block.
pub const CHAT_EVENT_HEADER_BYTES: usize = 128;

/// Fixed size of one ordered occurrence record.
pub const CHAT_EVENT_OCCURRENCE_BYTES: usize = 64;

/// Bound on the ordered occurrence section. Both directions check it before
/// allocating the section.
pub const CHAT_EVENT_MAX_OCCURRENCES: usize = 65_536;

/// Bound on owned strings. Occurrence values appear once, so this is close to
/// the source payload bound rather than a multiple of it.
pub const CHAT_EVENT_MAX_RETAINED_BYTES: usize = 64 << 20;

/// Bound on one Rust-encoded replacement data payload. A non-stream body may
/// use the full body limit; a stream frame is already limited by the projector.
pub const CHAT_EVENT_MAX_REWRITTEN_BYTES: usize = CHAT_BODY_LIMIT;

/// Bound on the observed raw usage token. It is derived from the source body
/// and may be its compacted form after content-part normalization, so the
/// non-stream body bound is the natural ceiling.
pub const CHAT_EVENT_MAX_RAW_USAGE_BYTES: usize = CHAT_BODY_LIMIT;

/// Aggregate envelope bound. Every section still has its own tighter bound.
pub const CHAT_EVENT_MAX_PROJECTION_BYTES: usize = CHAT_EVENT_HEADER_BYTES
    + CHAT_EVENT_MAX_OCCURRENCES * CHAT_EVENT_OCCURRENCE_BYTES
    + CHAT_EVENT_MAX_RETAINED_BYTES
    + CHAT_EVENT_MAX_REWRITTEN_BYTES
    + CHAT_EVENT_MAX_RAW_USAGE_BYTES;

/// Fixed shape-diagnostic header. The field name follows it.
pub const CHAT_EVENT_DIAGNOSTIC_HEADER_BYTES: usize = 48;

/// Fixed reasoning-collision diagnostic header. The model bytes follow it.
pub const CHAT_EVENT_COLLISION_HEADER_BYTES: usize = 12;

/// Bound on one reasoning-collision diagnostic. It carries at most one model.
pub const CHAT_EVENT_MAX_COLLISION_BYTES: usize =
    CHAT_EVENT_COLLISION_HEADER_BYTES + CHAT_EVENT_MAX_MODEL_BYTES;

/// Bound on the fixed protocol field name in a shape diagnostic.
pub const CHAT_EVENT_MAX_FIELD_BYTES: usize = 64;

/// Bound on a configured reasoning member name.
pub const CHAT_EVENT_MAX_REASONING_FIELD_BYTES: usize = 1_024;

/// Bound on one declared model observation.
pub const CHAT_EVENT_MAX_MODEL_BYTES: usize = 256;

const FLAG_OUTPUT_UNCHANGED: u32 = 1;
const FLAG_USAGE_ONLY: u32 = 2;
const FLAG_HAS_CHOICE: u32 = 4;
const FLAG_RAW_USAGE: u32 = 8;
const FLAG_MASK: u32 = FLAG_OUTPUT_UNCHANGED | FLAG_USAGE_ONLY | FLAG_HAS_CHOICE | FLAG_RAW_USAGE;

const MODEL_ABSENT: u8 = 0;
const MODEL_DECLARED: u8 = 1;
const MODEL_INVALID: u8 = 2;

const SEMANTIC_CONTENT: u8 = 1;
const SEMANTIC_REASONING: u8 = 2;
const SEMANTIC_TOOL: u8 = 4;
const SEMANTIC_REFUSAL: u8 = 8;
const SEMANTIC_MASK: u8 = SEMANTIC_CONTENT | SEMANTIC_REASONING | SEMANTIC_TOOL | SEMANTIC_REFUSAL;

const ANSWER_NONE: u8 = 0;
const ANSWER_TEXT: u8 = 1;
const ANSWER_REASONING: u8 = 2;
const ANSWER_TOOL: u8 = 3;
const ANSWER_UNSUPPORTED: u8 = 4;

const FINISH_ABSENT: u8 = 0;
const FINISH_STOP: u8 = 1;
const FINISH_LENGTH: u8 = 2;
const FINISH_TOOL_CALLS: u8 = 3;
const FINISH_CONTENT_FILTER: u8 = 4;
const FINISH_FUNCTION_CALL: u8 = 5;
const FINISH_OTHER: u8 = 6;

const TOOL_ORDER_ABSENT: u8 = 0;
const TOOL_ORDER_ID: u8 = 1;
const TOOL_ORDER_NAME: u8 = 2;
const TOOL_ORDER_ARGUMENTS: u8 = 3;
const TOOL_ORDER_CUSTOM_INPUT: u8 = 4;

const USAGE_MISSING: u8 = 0;
const USAGE_PARTIAL: u8 = 1;
const USAGE_COMPLETE: u8 = 2;
const USAGE_INVALID: u8 = 3;

const USAGE_INPUT: u8 = 1;
const USAGE_OUTPUT: u8 = 2;
const USAGE_CACHED_READ: u8 = 4;
const USAGE_REASONING: u8 = 8;
const USAGE_MASK: u8 = USAGE_INPUT | USAGE_OUTPUT | USAGE_CACHED_READ | USAGE_REASONING;

const OCCURRENCE_TEXT: u8 = 1;
const OCCURRENCE_REFUSAL: u8 = 2;
const OCCURRENCE_THINKING: u8 = 3;
const OCCURRENCE_TOOL_ARGUMENTS: u8 = 4;

const OCCURRENCE_FIELD_CONTENT: u8 = 1;
const OCCURRENCE_FIELD_REFUSAL: u8 = 2;
const OCCURRENCE_FIELD_REASONING: u8 = 3;
const OCCURRENCE_FIELD_TOOL_ARGUMENTS: u8 = 4;

const CONTAINER_MESSAGE: u8 = 1;
const CONTAINER_DELTA: u8 = 2;

/// One fixed envelope or diagnostic failure. `detail` is a fixed sentence
/// chosen by this module or the protocol projector; it never contains an
/// upstream value.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct ChatEventError {
    pub issue: ChatEventIssue,
    pub detail: &'static str,
}

/// Stable failure categories shared by the FFI transport and the Go parser.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ChatEventIssue {
    Malformed,
    Version,
    TooLarge,
    Shape,
    ReasoningCollision,
}

impl ChatEventIssue {
    pub const fn code(self) -> u32 {
        match self {
            Self::Malformed => 1,
            Self::Version => 2,
            Self::TooLarge => 3,
            Self::Shape => 4,
            Self::ReasoningCollision => 5,
        }
    }
}

impl ChatEventError {
    pub const fn new(issue: ChatEventIssue, detail: &'static str) -> Self {
        Self { issue, detail }
    }
}

fn malformed(detail: &'static str) -> ChatEventError {
    ChatEventError::new(ChatEventIssue::Malformed, detail)
}

fn too_large(detail: &'static str) -> ChatEventError {
    ChatEventError::new(ChatEventIssue::TooLarge, detail)
}

fn version(detail: &'static str) -> ChatEventError {
    ChatEventError::new(ChatEventIssue::Version, detail)
}

/// One decoded Chat projection envelope. The fields are the bounded facts the
/// legacy relay consumes; ordered choice/tool-call member details stay inside
/// the Rust projector.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChatResponseEvent {
    /// Exact source binding the projector established for this payload.
    pub source: ChatSourceScope,
    pub model: ChatModelFact,
    pub usage: ChatUsageFacts,
    pub raw_usage: Option<Vec<u8>>,
    pub error: ChatErrorFacts,
    pub occurrences: Vec<ChatOccurrence>,
    pub semantic: ChatSemanticFacts,
    pub answer: ChatAnswerFacts,
    pub finish: Option<ChatFinishFacts>,
    pub tool_order: ChatToolOrderFacts,
    pub usage_only: bool,
    pub choice: Option<u64>,
    pub output: ChatOutput,
}

impl ChatResponseEvent {
    pub fn from_projection(projection: ChatProjection) -> Self {
        let ChatProjection {
            facts,
            output,
            source,
        } = projection;
        let ChatFacts {
            choice,
            usage_only,
            usage,
            raw_usage,
            model,
            error,
            occurrences,
            semantic,
            answer,
            finish,
            tool_order,
        } = facts;
        Self {
            source,
            model,
            usage,
            raw_usage,
            error,
            occurrences,
            semantic,
            answer,
            finish,
            tool_order,
            usage_only,
            choice: choice.and_then(|choice| choice.index),
            output,
        }
    }
}

/// One decoded shape diagnostic.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChatShapeDiagnostic {
    pub shape: ChatShapeIssue,
    pub content: Option<ChatContentIssue>,
    pub choice_index: Option<u64>,
    pub tool_index: Option<u64>,
    pub field: Option<String>,
    pub field_present: bool,
    pub field_null: bool,
}

/// Stable numeric code for every projector shape category. Append-only.
pub const fn shape_issue_code(issue: ChatShapeIssue) -> u32 {
    match issue {
        ChatShapeIssue::InvalidUtf8 => 1,
        ChatShapeIssue::InvalidJson => 2,
        ChatShapeIssue::DuplicateKey => 3,
        ChatShapeIssue::JsonDepthExceeded => 4,
        ChatShapeIssue::TopNotObject => 5,
        ChatShapeIssue::ErrorField => 6,
        ChatShapeIssue::ChoicesInvalid => 7,
        ChatShapeIssue::UsageInvalid => 8,
        ChatShapeIssue::ChoicesCount => 9,
        ChatShapeIssue::ChoiceInvalid => 10,
        ChatShapeIssue::ChoiceIndexInvalid => 11,
        ChatShapeIssue::ContainerInvalid => 12,
        ChatShapeIssue::FinishReasonInvalid => 13,
        ChatShapeIssue::RoleInvalid => 14,
        ChatShapeIssue::RoleMissing => 15,
        ChatShapeIssue::ContentInvalid => 16,
        ChatShapeIssue::ContentMissing => 17,
        ChatShapeIssue::ToolCallsInvalid => 18,
        ChatShapeIssue::ToolCallInvalid => 19,
        ChatShapeIssue::ToolIndexInvalid => 20,
        ChatShapeIssue::ToolFieldInvalid => 21,
        ChatShapeIssue::ToolTypeInvalid => 22,
        ChatShapeIssue::ToolFunctionInvalid => 23,
        ChatShapeIssue::ToolFunctionFieldInvalid => 24,
        ChatShapeIssue::ToolIdentityIdConflict => 25,
        ChatShapeIssue::ToolIdentityNameConflict => 26,
        ChatShapeIssue::ToolIdentityBudget => 27,
    }
}

fn shape_issue_from_code(code: u32) -> Option<ChatShapeIssue> {
    Some(match code {
        1 => ChatShapeIssue::InvalidUtf8,
        2 => ChatShapeIssue::InvalidJson,
        3 => ChatShapeIssue::DuplicateKey,
        4 => ChatShapeIssue::JsonDepthExceeded,
        5 => ChatShapeIssue::TopNotObject,
        6 => ChatShapeIssue::ErrorField,
        7 => ChatShapeIssue::ChoicesInvalid,
        8 => ChatShapeIssue::UsageInvalid,
        9 => ChatShapeIssue::ChoicesCount,
        10 => ChatShapeIssue::ChoiceInvalid,
        11 => ChatShapeIssue::ChoiceIndexInvalid,
        12 => ChatShapeIssue::ContainerInvalid,
        13 => ChatShapeIssue::FinishReasonInvalid,
        14 => ChatShapeIssue::RoleInvalid,
        15 => ChatShapeIssue::RoleMissing,
        16 => ChatShapeIssue::ContentInvalid,
        17 => ChatShapeIssue::ContentMissing,
        18 => ChatShapeIssue::ToolCallsInvalid,
        19 => ChatShapeIssue::ToolCallInvalid,
        20 => ChatShapeIssue::ToolIndexInvalid,
        21 => ChatShapeIssue::ToolFieldInvalid,
        22 => ChatShapeIssue::ToolTypeInvalid,
        23 => ChatShapeIssue::ToolFunctionInvalid,
        24 => ChatShapeIssue::ToolFunctionFieldInvalid,
        25 => ChatShapeIssue::ToolIdentityIdConflict,
        26 => ChatShapeIssue::ToolIdentityNameConflict,
        27 => ChatShapeIssue::ToolIdentityBudget,
        _ => return None,
    })
}

/// Stable numeric code for every content-normalization detail. Append-only.
pub const fn content_issue_code(issue: ChatContentIssue) -> u32 {
    match issue {
        ChatContentIssue::NotArray => 1,
        ChatContentIssue::PartNotObject => 2,
        ChatContentIssue::PartTypeMissing => 3,
        ChatContentIssue::PartTypeInvalid => 4,
        ChatContentIssue::UnsupportedPartType => 5,
        ChatContentIssue::UnsupportedPartField => 6,
        ChatContentIssue::TextMissing => 7,
        ChatContentIssue::TextInvalid => 8,
        ChatContentIssue::AnnotationsUnsupported => 9,
        ChatContentIssue::ThinkingMissing => 10,
        ChatContentIssue::ThinkingInvalid => 11,
        ChatContentIssue::ThinkingChunk => 12,
        ChatContentIssue::ClosedInvalid => 13,
        ChatContentIssue::SignatureInvalid => 14,
        ChatContentIssue::LegacyRefusalPart => 15,
        ChatContentIssue::TwoReasoningFields => 16,
        ChatContentIssue::ReasoningFieldInvalid => 17,
        ChatContentIssue::ReasoningConflict => 18,
    }
}

fn content_issue_from_code(code: u32) -> Option<ChatContentIssue> {
    Some(match code {
        1 => ChatContentIssue::NotArray,
        2 => ChatContentIssue::PartNotObject,
        3 => ChatContentIssue::PartTypeMissing,
        4 => ChatContentIssue::PartTypeInvalid,
        5 => ChatContentIssue::UnsupportedPartType,
        6 => ChatContentIssue::UnsupportedPartField,
        7 => ChatContentIssue::TextMissing,
        8 => ChatContentIssue::TextInvalid,
        9 => ChatContentIssue::AnnotationsUnsupported,
        10 => ChatContentIssue::ThinkingMissing,
        11 => ChatContentIssue::ThinkingInvalid,
        12 => ChatContentIssue::ThinkingChunk,
        13 => ChatContentIssue::ClosedInvalid,
        14 => ChatContentIssue::SignatureInvalid,
        15 => ChatContentIssue::LegacyRefusalPart,
        16 => ChatContentIssue::TwoReasoningFields,
        17 => ChatContentIssue::ReasoningFieldInvalid,
        18 => ChatContentIssue::ReasoningConflict,
        _ => return None,
    })
}

fn semantic_bits(facts: ChatSemanticFacts) -> u8 {
    let mut bits = 0u8;
    if facts.content {
        bits |= SEMANTIC_CONTENT;
    }
    if facts.reasoning {
        bits |= SEMANTIC_REASONING;
    }
    if facts.tool {
        bits |= SEMANTIC_TOOL;
    }
    if facts.refusal {
        bits |= SEMANTIC_REFUSAL;
    }
    bits
}

fn semantic_from_bits(bits: u8) -> Option<ChatSemanticFacts> {
    if bits & !SEMANTIC_MASK != 0 {
        return None;
    }
    Some(ChatSemanticFacts {
        content: bits & SEMANTIC_CONTENT != 0,
        reasoning: bits & SEMANTIC_REASONING != 0,
        tool: bits & SEMANTIC_TOOL != 0,
        refusal: bits & SEMANTIC_REFUSAL != 0,
    })
}

fn answer_kind_tag(kind: ChatAnswerKind) -> u8 {
    match kind {
        ChatAnswerKind::None => ANSWER_NONE,
        ChatAnswerKind::Text => ANSWER_TEXT,
        ChatAnswerKind::Reasoning => ANSWER_REASONING,
        ChatAnswerKind::Tool => ANSWER_TOOL,
        ChatAnswerKind::Unsupported => ANSWER_UNSUPPORTED,
    }
}

fn answer_kind_from_tag(tag: u8) -> Option<ChatAnswerKind> {
    match tag {
        ANSWER_NONE => Some(ChatAnswerKind::None),
        ANSWER_TEXT => Some(ChatAnswerKind::Text),
        ANSWER_REASONING => Some(ChatAnswerKind::Reasoning),
        ANSWER_TOOL => Some(ChatAnswerKind::Tool),
        ANSWER_UNSUPPORTED => Some(ChatAnswerKind::Unsupported),
        _ => None,
    }
}

fn finish_class_tag(class: ChatFinishClass) -> u8 {
    match class {
        ChatFinishClass::Stop => FINISH_STOP,
        ChatFinishClass::Length => FINISH_LENGTH,
        ChatFinishClass::ToolCalls => FINISH_TOOL_CALLS,
        ChatFinishClass::ContentFilter => FINISH_CONTENT_FILTER,
        ChatFinishClass::FunctionCall => FINISH_FUNCTION_CALL,
        ChatFinishClass::Other => FINISH_OTHER,
    }
}

fn finish_class_from_tag(tag: u8) -> Option<Option<ChatFinishClass>> {
    Some(match tag {
        FINISH_ABSENT => None,
        FINISH_STOP => Some(ChatFinishClass::Stop),
        FINISH_LENGTH => Some(ChatFinishClass::Length),
        FINISH_TOOL_CALLS => Some(ChatFinishClass::ToolCalls),
        FINISH_CONTENT_FILTER => Some(ChatFinishClass::ContentFilter),
        FINISH_FUNCTION_CALL => Some(ChatFinishClass::FunctionCall),
        FINISH_OTHER => Some(ChatFinishClass::Other),
        _ => return None,
    })
}

fn tool_order_field_tag(field: ChatToolOrderField) -> u8 {
    match field {
        ChatToolOrderField::Id => TOOL_ORDER_ID,
        ChatToolOrderField::Name => TOOL_ORDER_NAME,
        ChatToolOrderField::Arguments => TOOL_ORDER_ARGUMENTS,
        ChatToolOrderField::CustomInput => TOOL_ORDER_CUSTOM_INPUT,
    }
}

fn tool_order_field_from_tag(tag: u8) -> Option<Option<ChatToolOrderField>> {
    Some(match tag {
        TOOL_ORDER_ABSENT => None,
        TOOL_ORDER_ID => Some(ChatToolOrderField::Id),
        TOOL_ORDER_NAME => Some(ChatToolOrderField::Name),
        TOOL_ORDER_ARGUMENTS => Some(ChatToolOrderField::Arguments),
        TOOL_ORDER_CUSTOM_INPUT => Some(ChatToolOrderField::CustomInput),
        _ => return None,
    })
}

fn usage_state_tag(state: ChatUsageState) -> u8 {
    match state {
        ChatUsageState::Missing => USAGE_MISSING,
        ChatUsageState::Partial => USAGE_PARTIAL,
        ChatUsageState::Complete => USAGE_COMPLETE,
        ChatUsageState::Invalid => USAGE_INVALID,
    }
}

fn usage_state_from_tag(tag: u8) -> Option<ChatUsageState> {
    match tag {
        USAGE_MISSING => Some(ChatUsageState::Missing),
        USAGE_PARTIAL => Some(ChatUsageState::Partial),
        USAGE_COMPLETE => Some(ChatUsageState::Complete),
        USAGE_INVALID => Some(ChatUsageState::Invalid),
        _ => None,
    }
}

fn occurrence_kind_tag(kind: ChatOccurrenceKind) -> u8 {
    match kind {
        ChatOccurrenceKind::Text => OCCURRENCE_TEXT,
        ChatOccurrenceKind::Refusal => OCCURRENCE_REFUSAL,
        ChatOccurrenceKind::Thinking => OCCURRENCE_THINKING,
        ChatOccurrenceKind::ToolArguments => OCCURRENCE_TOOL_ARGUMENTS,
    }
}

fn occurrence_kind_from_tag(tag: u8) -> Option<ChatOccurrenceKind> {
    match tag {
        OCCURRENCE_TEXT => Some(ChatOccurrenceKind::Text),
        OCCURRENCE_REFUSAL => Some(ChatOccurrenceKind::Refusal),
        OCCURRENCE_THINKING => Some(ChatOccurrenceKind::Thinking),
        OCCURRENCE_TOOL_ARGUMENTS => Some(ChatOccurrenceKind::ToolArguments),
        _ => None,
    }
}

fn occurrence_field_tag(field: ChatOccurrenceField) -> u8 {
    match field {
        ChatOccurrenceField::Content => OCCURRENCE_FIELD_CONTENT,
        ChatOccurrenceField::Refusal => OCCURRENCE_FIELD_REFUSAL,
        ChatOccurrenceField::ReasoningContent => OCCURRENCE_FIELD_REASONING,
        ChatOccurrenceField::ToolArguments => OCCURRENCE_FIELD_TOOL_ARGUMENTS,
    }
}

fn occurrence_field_from_tag(tag: u8) -> Option<ChatOccurrenceField> {
    match tag {
        OCCURRENCE_FIELD_CONTENT => Some(ChatOccurrenceField::Content),
        OCCURRENCE_FIELD_REFUSAL => Some(ChatOccurrenceField::Refusal),
        OCCURRENCE_FIELD_REASONING => Some(ChatOccurrenceField::ReasoningContent),
        OCCURRENCE_FIELD_TOOL_ARGUMENTS => Some(ChatOccurrenceField::ToolArguments),
        _ => None,
    }
}

fn container_tag(container: ChatContainerKind) -> u8 {
    match container {
        ChatContainerKind::Message => CONTAINER_MESSAGE,
        ChatContainerKind::Delta => CONTAINER_DELTA,
    }
}

fn container_from_tag(tag: u8) -> Option<ChatContainerKind> {
    match tag {
        CONTAINER_MESSAGE => Some(ChatContainerKind::Message),
        CONTAINER_DELTA => Some(ChatContainerKind::Delta),
        _ => None,
    }
}

fn put_u16(out: &mut [u8], at: usize, value: u16) {
    out[at..at + 2].copy_from_slice(&value.to_le_bytes());
}

fn put_u32(out: &mut [u8], at: usize, value: u32) {
    out[at..at + 4].copy_from_slice(&value.to_le_bytes());
}

fn put_u64(out: &mut [u8], at: usize, value: u64) {
    out[at..at + 8].copy_from_slice(&value.to_le_bytes());
}

fn read_u16(blob: &[u8], at: usize) -> u16 {
    u16::from_le_bytes([blob[at], blob[at + 1]])
}

fn read_u32(blob: &[u8], at: usize) -> u32 {
    u32::from_le_bytes([blob[at], blob[at + 1], blob[at + 2], blob[at + 3]])
}

fn read_u64(blob: &[u8], at: usize) -> u64 {
    u64::from_le_bytes([
        blob[at],
        blob[at + 1],
        blob[at + 2],
        blob[at + 3],
        blob[at + 4],
        blob[at + 5],
        blob[at + 6],
        blob[at + 7],
    ])
}

fn all_zero(value: &[u8]) -> bool {
    value.iter().all(|byte| *byte == 0)
}

struct Strings {
    bytes: Vec<u8>,
}

impl Strings {
    fn new() -> Self {
        Self { bytes: Vec::new() }
    }

    fn put(&mut self, value: &[u8]) -> Result<(u32, u32), ChatEventError> {
        let offset = u32::try_from(self.bytes.len())
            .map_err(|_| too_large("chat event string section exceeds the size limit"))?;
        let len = u32::try_from(value.len())
            .map_err(|_| too_large("chat event string exceeds the size limit"))?;
        let total = self
            .bytes
            .len()
            .checked_add(value.len())
            .ok_or_else(|| too_large("chat event string section exceeds the size limit"))?;
        if total > CHAT_EVENT_MAX_RETAINED_BYTES {
            return Err(too_large(
                "chat event retained payload exceeds the size limit",
            ));
        }
        self.bytes.extend_from_slice(value);
        Ok((offset, len))
    }
}

fn encode_occurrence(
    id: u32,
    occurrence: &ChatOccurrence,
    strings: &mut Strings,
) -> Result<[u8; CHAT_EVENT_OCCURRENCE_BYTES], ChatEventError> {
    let (field_offset, field_len) = strings.put(occurrence.field_name.as_bytes())?;
    let (value_offset, value_len) = strings.put(occurrence.value.as_bytes())?;
    let mut record = [0u8; CHAT_EVENT_OCCURRENCE_BYTES];
    put_u32(&mut record, 0, id);
    record[4] = occurrence_kind_tag(occurrence.kind);
    record[5] = occurrence_field_tag(occurrence.field);
    record[6] = container_tag(occurrence.container);
    put_u32(&mut record, 8, field_offset);
    put_u32(&mut record, 12, field_len);
    put_u32(&mut record, 16, value_offset);
    put_u32(&mut record, 20, value_len);
    put_u64(&mut record, 24, occurrence.choice);
    if let Some(tool) = occurrence.tool {
        record[32] = 1;
        put_u64(&mut record, 40, tool);
    }
    if let Some(call) = occurrence.call {
        let call = u64::try_from(call)
            .map_err(|_| too_large("chat occurrence call index exceeds its range"))?;
        record[48] = 1;
        put_u64(&mut record, 56, call);
    }
    Ok(record)
}

/// Serialize one projected Chat data payload into the fixed envelope.
pub fn encode_event(event: &ChatResponseEvent) -> Result<Vec<u8>, ChatEventError> {
    if event.occurrences.len() > CHAT_EVENT_MAX_OCCURRENCES {
        return Err(too_large("chat event has too many occurrences"));
    }
    let model = match &event.model {
        ChatModelFact::Absent => None,
        ChatModelFact::Invalid => None,
        ChatModelFact::Declared(model) => {
            if model.is_empty() {
                return Err(malformed("declared chat model is empty"));
            }
            if model.len() > CHAT_EVENT_MAX_MODEL_BYTES {
                return Err(too_large("declared chat model exceeds the size limit"));
            }
            Some(model.as_str())
        }
    };
    for counter in [
        event.usage.input,
        event.usage.output,
        event.usage.cached_read,
        event.usage.reasoning,
    ]
    .into_iter()
    .flatten()
    {
        if counter > i64::MAX as u64 {
            return Err(malformed("chat usage counter exceeds its range"));
        }
    }
    if !event.usage.present
        && (event.usage.input.is_some()
            || event.usage.output.is_some()
            || event.usage.cached_read.is_some()
            || event.usage.reasoning.is_some())
    {
        return Err(malformed("absent chat usage carried counters"));
    }
    if !event.error.present
        && (event.error.null || event.error.object || event.error.status.is_some())
    {
        return Err(malformed("absent chat error carried facts"));
    }
    if event.error.null && event.error.object {
        return Err(malformed("null chat error was an object"));
    }
    if event.error.status.is_some() && !event.error.object {
        return Err(malformed("chat error status appeared without an object"));
    }
    if event.choice != event.answer.branch {
        return Err(malformed("chat choice did not match the answer branch"));
    }

    let rewritten = match &event.output {
        ChatOutput::Unchanged => &[][..],
        ChatOutput::Rewritten(bytes) => {
            if bytes.is_empty() {
                return Err(malformed("rewritten chat output was empty"));
            }
            if bytes.len() > CHAT_EVENT_MAX_REWRITTEN_BYTES {
                return Err(too_large("rewritten chat output exceeds the size limit"));
            }
            bytes.as_slice()
        }
    };
    let raw_usage = match &event.raw_usage {
        Some(bytes) => {
            if bytes.is_empty() {
                return Err(malformed("exact chat raw usage was empty"));
            }
            if bytes.len() > CHAT_EVENT_MAX_RAW_USAGE_BYTES {
                return Err(too_large("exact chat raw usage exceeds the size limit"));
            }
            bytes.as_slice()
        }
        None => &[][..],
    };

    let mut strings = Strings::new();
    // The opaque source scope travels once per projection. Go copies it onto
    // every occurrence and the edit request carries it back.
    let scope_bytes = event.source.to_bytes();
    let (source_offset, source_len) = strings.put(&scope_bytes)?;
    let (model_offset, model_len) = match model {
        Some(model) => strings.put(model.as_bytes())?,
        None => (0, 0),
    };
    let (finish_offset, finish_len) = match &event.finish {
        Some(finish) => strings.put(finish.value.as_bytes())?,
        None => (0, 0),
    };
    let mut occurrence_records = Vec::with_capacity(
        event
            .occurrences
            .len()
            .saturating_mul(CHAT_EVENT_OCCURRENCE_BYTES),
    );
    for (index, occurrence) in event.occurrences.iter().enumerate() {
        let id =
            u32::try_from(index).map_err(|_| too_large("chat event has too many occurrences"))?;
        occurrence_records.extend_from_slice(&encode_occurrence(id, occurrence, &mut strings)?);
    }

    let occurrence_bytes = occurrence_records.len();
    let total = CHAT_EVENT_HEADER_BYTES
        .checked_add(occurrence_bytes)
        .and_then(|value| value.checked_add(strings.bytes.len()))
        .and_then(|value| value.checked_add(rewritten.len()))
        .and_then(|value| value.checked_add(raw_usage.len()))
        .ok_or_else(|| too_large("chat event envelope exceeds the size limit"))?;
    if total > CHAT_EVENT_MAX_PROJECTION_BYTES {
        return Err(too_large("chat event envelope exceeds the size limit"));
    }
    let string_bytes = u32::try_from(strings.bytes.len())
        .map_err(|_| too_large("chat event string section exceeds the size limit"))?;
    let rewritten_len = u32::try_from(rewritten.len())
        .map_err(|_| too_large("rewritten chat output exceeds the size limit"))?;
    let occurrence_count = u32::try_from(event.occurrences.len())
        .map_err(|_| too_large("chat event has too many occurrences"))?;

    let mut header = [0u8; CHAT_EVENT_HEADER_BYTES];
    put_u32(&mut header, 0, CHAT_EVENT_FORMAT_VERSION);
    let mut flags = 0u32;
    if matches!(&event.output, ChatOutput::Unchanged) {
        flags |= FLAG_OUTPUT_UNCHANGED;
    }
    if event.usage_only {
        flags |= FLAG_USAGE_ONLY;
    }
    if event.choice.is_some() {
        flags |= FLAG_HAS_CHOICE;
    }
    if !raw_usage.is_empty() {
        flags |= FLAG_RAW_USAGE;
    }
    put_u32(&mut header, 4, flags);
    put_u32(&mut header, 8, occurrence_count);
    put_u32(&mut header, 12, string_bytes);
    put_u32(&mut header, 16, rewritten_len);
    put_u32(&mut header, 20, source_offset);
    header[24] = match &event.model {
        ChatModelFact::Absent => MODEL_ABSENT,
        ChatModelFact::Declared(_) => MODEL_DECLARED,
        ChatModelFact::Invalid => MODEL_INVALID,
    };
    header[25] = semantic_bits(event.semantic);
    header[26] = answer_kind_tag(event.answer.kind);
    header[27] = u8::from(event.answer.text);
    header[28] = u8::from(event.answer.branch.is_some());
    header[29] = u8::from(event.finish.is_some());
    header[30] = event
        .finish
        .as_ref()
        .and_then(|finish| finish.class)
        .map(finish_class_tag)
        .unwrap_or(FINISH_ABSENT);
    header[31] = u8::from(event.tool_order.finish.is_some());
    header[32] = event
        .tool_order
        .finish
        .map(finish_class_tag)
        .unwrap_or(FINISH_ABSENT);
    header[33] = u8::from(event.tool_order.tool_field.is_some());
    header[34] = event
        .tool_order
        .tool_field
        .map(tool_order_field_tag)
        .unwrap_or(TOOL_ORDER_ABSENT);
    // 35 reserved.
    put_u32(&mut header, 36, model_offset);
    put_u32(&mut header, 40, model_len);
    put_u32(&mut header, 44, finish_offset);
    put_u32(&mut header, 48, finish_len);
    put_u32(&mut header, 52, source_len);
    put_u64(&mut header, 56, event.choice.unwrap_or(0));
    put_u64(&mut header, 64, event.answer.branch.unwrap_or(0));
    put_u64(
        &mut header,
        72,
        event
            .finish
            .as_ref()
            .map(|finish| finish.choice)
            .unwrap_or(0),
    );
    header[80] = u8::from(event.usage.present);
    header[81] = u8::from(event.usage.null);
    header[82] = usage_state_tag(event.usage.state);
    let mut usage_bits = 0u8;
    if event.usage.input.is_some() {
        usage_bits |= USAGE_INPUT;
    }
    if event.usage.output.is_some() {
        usage_bits |= USAGE_OUTPUT;
    }
    if event.usage.cached_read.is_some() {
        usage_bits |= USAGE_CACHED_READ;
    }
    if event.usage.reasoning.is_some() {
        usage_bits |= USAGE_REASONING;
    }
    header[83] = usage_bits;
    put_u32(
        &mut header,
        84,
        u32::try_from(raw_usage.len())
            .map_err(|_| too_large("exact chat raw usage exceeds the size limit"))?,
    );
    put_u64(&mut header, 88, event.usage.input.unwrap_or(0));
    put_u64(&mut header, 96, event.usage.output.unwrap_or(0));
    put_u64(&mut header, 104, event.usage.cached_read.unwrap_or(0));
    put_u64(&mut header, 112, event.usage.reasoning.unwrap_or(0));
    header[120] = u8::from(event.error.present);
    header[121] = u8::from(event.error.null);
    header[122] = u8::from(event.error.object);
    header[123] = u8::from(event.error.status.is_some());
    put_u16(&mut header, 124, event.error.status.unwrap_or(0));
    // 126..128 reserved.

    let mut out = Vec::with_capacity(total);
    out.extend_from_slice(&header);
    out.extend_from_slice(&occurrence_records);
    out.extend_from_slice(&strings.bytes);
    out.extend_from_slice(rewritten);
    out.extend_from_slice(raw_usage);
    Ok(out)
}

/// One projection failure exposed by [`ChatResponseStream`].
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ChatProjectionFailure {
    Shape(ChatShapeError),
    ReasoningCollision(ChatModelFact),
    TooLarge,
    Malformed(&'static str),
}

impl From<ChatCodecError> for ChatProjectionFailure {
    fn from(error: ChatCodecError) -> Self {
        match error {
            ChatCodecError::Shape(shape) => Self::Shape(shape),
            ChatCodecError::ReasoningFieldCollision(model) => Self::ReasoningCollision(model),
            ChatCodecError::TooLarge => Self::TooLarge,
        }
    }
}

impl From<ChatEventError> for ChatProjectionFailure {
    fn from(error: ChatEventError) -> Self {
        match error.issue {
            ChatEventIssue::TooLarge => Self::TooLarge,
            // Envelope encoding never produces a collision; keep it typed as a
            // malformed envelope rather than inventing a model fact here.
            ChatEventIssue::ReasoningCollision
            | ChatEventIssue::Malformed
            | ChatEventIssue::Version
            | ChatEventIssue::Shape => Self::Malformed(error.detail),
        }
    }
}

/// One single-owner streaming projector. It keeps the cross-frame tool identity
/// state that the legacy Chat stream validator uses, so a repeated tool index
/// with a changed id or name is rejected across frames.
pub struct ChatResponseStream {
    codec: ChatResponseCodec,
}

impl ChatResponseStream {
    pub fn new(configured_reasoning_field: &str) -> Self {
        Self {
            codec: ChatResponseCodec::new(true, configured_reasoning_field),
        }
    }

    /// Project one SSE data payload, preserving tool identity across calls.
    pub fn project(&mut self, data: &[u8]) -> Result<Vec<u8>, ChatProjectionFailure> {
        let projection = self.codec.project(data)?;
        let event = ChatResponseEvent::from_projection(projection);
        encode_event(&event).map_err(Into::into)
    }
}

fn read_section_bytes<'a>(
    section: &'a [u8],
    offset: u32,
    len: u32,
    copied: &mut usize,
) -> Result<&'a [u8], ChatEventError> {
    let len_usize = len as usize;
    *copied = copied
        .checked_add(len_usize)
        .ok_or_else(|| malformed("chat string ranges exceed the size limit"))?;
    if *copied > section.len() {
        return Err(malformed(
            "overlapping chat string ranges exceed the string section",
        ));
    }
    let start = offset as usize;
    let end = start
        .checked_add(len_usize)
        .ok_or_else(|| malformed("chat string range overflowed"))?;
    section
        .get(start..end)
        .ok_or_else(|| malformed("chat string range is outside the string section"))
}

fn read_string(
    section: &[u8],
    offset: u32,
    len: u32,
    copied: &mut usize,
) -> Result<String, ChatEventError> {
    let value = read_section_bytes(section, offset, len, copied)?;
    let value = std::str::from_utf8(value).map_err(|_| malformed("chat string is not UTF-8"))?;
    Ok(value.to_owned())
}

fn usage_counter(
    header: &[u8],
    bits: u8,
    bit: u8,
    offset: usize,
) -> Result<Option<u64>, ChatEventError> {
    if bits & bit == 0 {
        return Ok(None);
    }
    let value = read_u64(header, offset);
    if value > i64::MAX as u64 {
        return Err(malformed("chat usage counter exceeds its range"));
    }
    Ok(Some(value))
}

/// Parse one fixed envelope back into the bounded Chat facts. This is used by
/// the linked tests and the differential replay; no C export calls it yet.
pub fn decode_event(blob: &[u8]) -> Result<ChatResponseEvent, ChatEventError> {
    if blob.len() > CHAT_EVENT_MAX_PROJECTION_BYTES {
        return Err(too_large("chat event envelope exceeds the size limit"));
    }
    if blob.len() < CHAT_EVENT_HEADER_BYTES {
        return Err(malformed("chat event envelope is truncated"));
    }
    if read_u32(blob, 0) != CHAT_EVENT_FORMAT_VERSION {
        return Err(version("chat event envelope version is not supported"));
    }
    let flags = read_u32(blob, 4);
    if flags & !FLAG_MASK != 0 {
        return Err(malformed("chat event flags are not recognized"));
    }
    if blob[35] != 0 {
        return Err(malformed("chat event header reserved bytes are not zero"));
    }
    let occurrence_count = read_u32(blob, 8) as usize;
    if occurrence_count > CHAT_EVENT_MAX_OCCURRENCES {
        return Err(too_large("chat event has too many occurrences"));
    }
    let string_bytes = read_u32(blob, 12) as usize;
    if string_bytes > CHAT_EVENT_MAX_RETAINED_BYTES {
        return Err(too_large(
            "chat event retained payload exceeds the size limit",
        ));
    }
    let rewritten_bytes = read_u32(blob, 16) as usize;
    if rewritten_bytes > CHAT_EVENT_MAX_REWRITTEN_BYTES {
        return Err(too_large("rewritten chat output exceeds the size limit"));
    }
    let occurrence_bytes = occurrence_count
        .checked_mul(CHAT_EVENT_OCCURRENCE_BYTES)
        .ok_or_else(|| malformed("chat occurrence section overflowed"))?;
    let strings_start = CHAT_EVENT_HEADER_BYTES
        .checked_add(occurrence_bytes)
        .ok_or_else(|| malformed("chat occurrence section overflowed"))?;
    let strings_end = strings_start
        .checked_add(string_bytes)
        .ok_or_else(|| malformed("chat string section overflowed"))?;
    let raw_usage_bytes = read_u32(blob, 84) as usize;
    if raw_usage_bytes > CHAT_EVENT_MAX_RAW_USAGE_BYTES {
        return Err(too_large("exact chat raw usage exceeds the size limit"));
    }
    if (flags & FLAG_RAW_USAGE == 0) != (raw_usage_bytes == 0) {
        return Err(malformed(
            "chat raw usage flag did not match its byte count",
        ));
    }
    let total = strings_end
        .checked_add(rewritten_bytes)
        .and_then(|value| value.checked_add(raw_usage_bytes))
        .ok_or_else(|| malformed("chat event envelope overflowed"))?;
    if total != blob.len() {
        return Err(malformed(
            "chat event envelope sections do not match its length",
        ));
    }
    let occurrences_blob = &blob[CHAT_EVENT_HEADER_BYTES..strings_start];
    let strings = &blob[strings_start..strings_end];
    let rewritten = &blob[strings_end..strings_end + rewritten_bytes];
    let raw_usage = (raw_usage_bytes != 0).then(|| blob[strings_end + rewritten_bytes..].to_vec());
    let mut copied = 0usize;
    let source = ChatSourceScope::from_bytes(read_section_bytes(
        strings,
        read_u32(blob, 20),
        read_u32(blob, 52),
        &mut copied,
    )?)
    .ok_or_else(|| malformed("chat source scope is not recognized"))?;

    let model_tag = blob[24];
    let (model_offset, model_len) = (read_u32(blob, 36), read_u32(blob, 40));
    let model = match model_tag {
        MODEL_ABSENT => {
            if model_offset != 0 || model_len != 0 {
                return Err(malformed("absent chat model carried a range"));
            }
            ChatModelFact::Absent
        }
        MODEL_INVALID => {
            if model_offset != 0 || model_len != 0 {
                return Err(malformed("invalid chat model carried a range"));
            }
            ChatModelFact::Invalid
        }
        MODEL_DECLARED => {
            let value = read_string(strings, model_offset, model_len, &mut copied)?;
            if value.is_empty() {
                return Err(malformed("declared chat model is empty"));
            }
            if value.len() > CHAT_EVENT_MAX_MODEL_BYTES {
                return Err(too_large("declared chat model exceeds the size limit"));
            }
            ChatModelFact::Declared(value)
        }
        _ => return Err(malformed("chat model state is not recognized")),
    };
    let semantic = semantic_from_bits(blob[25])
        .ok_or_else(|| malformed("chat semantic bits are not recognized"))?;
    let answer_kind = answer_kind_from_tag(blob[26])
        .ok_or_else(|| malformed("chat answer kind is not recognized"))?;
    if blob[27] > 1 || blob[28] > 1 {
        return Err(malformed("chat answer flags are not recognized"));
    }
    let answer_text = blob[27] != 0;
    let branch_present = blob[28] != 0;
    if branch_present != (flags & FLAG_HAS_CHOICE != 0) {
        return Err(malformed(
            "chat answer branch did not match its choice flag",
        ));
    }
    let choice_raw = read_u64(blob, 56);
    let branch_raw = read_u64(blob, 64);
    if branch_present {
        if choice_raw != branch_raw {
            return Err(malformed("chat choice did not match the answer branch"));
        }
    } else if choice_raw != 0 || branch_raw != 0 {
        return Err(malformed("absent chat choice carried a value"));
    }
    let choice = branch_present.then_some(choice_raw);
    let answer = ChatAnswerFacts {
        kind: answer_kind,
        text: answer_text,
        branch: branch_present.then_some(branch_raw),
    };

    let finish_present = blob[29];
    if finish_present > 1 {
        return Err(malformed("chat finish flag is not recognized"));
    }
    let finish_class = finish_class_from_tag(blob[30])
        .ok_or_else(|| malformed("chat finish class is not recognized"))?;
    let (finish_offset, finish_len) = (read_u32(blob, 44), read_u32(blob, 48));
    let finish_choice = read_u64(blob, 72);
    let finish = if finish_present == 0 {
        if finish_class.is_some() || finish_offset != 0 || finish_len != 0 || finish_choice != 0 {
            return Err(malformed("absent chat finish carried facts"));
        }
        None
    } else {
        Some(ChatFinishFacts {
            choice: finish_choice,
            value: read_string(strings, finish_offset, finish_len, &mut copied)?,
            class: finish_class,
        })
    };

    let tool_order_finish_present = blob[31];
    let tool_order_field_present = blob[33];
    if tool_order_finish_present > 1 || tool_order_field_present > 1 {
        return Err(malformed("chat tool-order flags are not recognized"));
    }
    let tool_order_finish = finish_class_from_tag(blob[32])
        .ok_or_else(|| malformed("chat tool-order finish is not recognized"))?;
    let tool_order_field = tool_order_field_from_tag(blob[34])
        .ok_or_else(|| malformed("chat tool-order field is not recognized"))?;
    if tool_order_finish_present == 0 && tool_order_finish.is_some() {
        return Err(malformed("absent chat tool-order finish carried a class"));
    }
    if tool_order_finish_present == 1 && tool_order_finish.is_none() {
        return Err(malformed("present chat tool-order finish had no class"));
    }
    if tool_order_field_present == 0 && tool_order_field.is_some() {
        return Err(malformed("absent chat tool-order field carried a value"));
    }
    if tool_order_field_present == 1 && tool_order_field.is_none() {
        return Err(malformed("present chat tool-order field had no value"));
    }
    let tool_order = ChatToolOrderFacts {
        finish: tool_order_finish,
        tool_field: tool_order_field,
    };

    if blob[80] > 1 || blob[81] > 1 {
        return Err(malformed("chat usage flags are not recognized"));
    }
    let usage_bits = blob[83];
    if usage_bits & !USAGE_MASK != 0 {
        return Err(malformed("chat usage presence bits are not recognized"));
    }
    let usage = ChatUsageFacts {
        present: blob[80] != 0,
        null: blob[81] != 0,
        state: usage_state_from_tag(blob[82])
            .ok_or_else(|| malformed("chat usage state is not recognized"))?,
        input: usage_counter(blob, usage_bits, USAGE_INPUT, 88)?,
        output: usage_counter(blob, usage_bits, USAGE_OUTPUT, 96)?,
        cached_read: usage_counter(blob, usage_bits, USAGE_CACHED_READ, 104)?,
        reasoning: usage_counter(blob, usage_bits, USAGE_REASONING, 112)?,
    };
    if !usage.present
        && (usage.input.is_some()
            || usage.output.is_some()
            || usage.cached_read.is_some()
            || usage.reasoning.is_some())
    {
        return Err(malformed("absent chat usage carried counters"));
    }

    if blob[120] > 1 || blob[121] > 1 || blob[122] > 1 || blob[123] > 1 || read_u16(blob, 126) != 0
    {
        return Err(malformed("chat error flags are not recognized"));
    }
    let error_present = blob[120] != 0;
    let error_null = blob[121] != 0;
    let error_object = blob[122] != 0;
    let status_present = blob[123] != 0;
    if !error_present && (error_null || error_object || status_present) {
        return Err(malformed("absent chat error carried facts"));
    }
    if error_null && error_object {
        return Err(malformed("null chat error was an object"));
    }
    if status_present && !error_object {
        return Err(malformed("chat error status appeared without an object"));
    }
    if !status_present && read_u16(blob, 124) != 0 {
        return Err(malformed("absent chat error carried a status"));
    }
    let error = ChatErrorFacts {
        present: error_present,
        null: error_null,
        object: error_object,
        status: status_present.then(|| read_u16(blob, 124)),
    };

    let mut occurrences = Vec::with_capacity(occurrence_count);
    for index in 0..occurrence_count {
        let start = index * CHAT_EVENT_OCCURRENCE_BYTES;
        let record = &occurrences_blob[start..start + CHAT_EVENT_OCCURRENCE_BYTES];
        if read_u32(record, 0) != index as u32 {
            return Err(malformed("chat occurrence id is not stable"));
        }
        if record[7] != 0 || !all_zero(&record[33..40]) || !all_zero(&record[49..56]) {
            return Err(malformed("chat occurrence reserved bytes are not zero"));
        }
        let kind = occurrence_kind_from_tag(record[4])
            .ok_or_else(|| malformed("chat occurrence kind is not recognized"))?;
        let field = occurrence_field_from_tag(record[5])
            .ok_or_else(|| malformed("chat occurrence field is not recognized"))?;
        let container = container_from_tag(record[6])
            .ok_or_else(|| malformed("chat occurrence container is not recognized"))?;
        let field_name = read_string(
            strings,
            read_u32(record, 8),
            read_u32(record, 12),
            &mut copied,
        )?;
        let value = read_string(
            strings,
            read_u32(record, 16),
            read_u32(record, 20),
            &mut copied,
        )?;
        let tool = match record[32] {
            0 => {
                if !all_zero(&record[40..48]) {
                    return Err(malformed("absent chat occurrence tool carried a value"));
                }
                None
            }
            1 => Some(read_u64(record, 40)),
            _ => return Err(malformed("chat occurrence tool flag is not recognized")),
        };
        let call = match record[48] {
            0 => {
                if !all_zero(&record[56..64]) {
                    return Err(malformed("absent chat occurrence call carried a value"));
                }
                None
            }
            1 => Some(
                usize::try_from(read_u64(record, 56))
                    .map_err(|_| too_large("chat occurrence call index exceeds its range"))?,
            ),
            _ => return Err(malformed("chat occurrence call flag is not recognized")),
        };
        occurrences.push(ChatOccurrence {
            kind,
            field,
            field_name,
            container,
            choice: read_u64(record, 24),
            tool,
            call,
            value,
        });
    }

    let output = if flags & FLAG_OUTPUT_UNCHANGED != 0 {
        if rewritten_bytes != 0 {
            return Err(malformed("unchanged chat output carried replacement bytes"));
        }
        ChatOutput::Unchanged
    } else {
        if rewritten_bytes == 0 {
            return Err(malformed("changed chat output carried no bytes"));
        }
        ChatOutput::Rewritten(rewritten.to_vec())
    };

    Ok(ChatResponseEvent {
        source,
        model,
        usage,
        raw_usage,
        error,
        occurrences,
        semantic,
        answer,
        finish,
        tool_order,
        usage_only: flags & FLAG_USAGE_ONLY != 0,
        choice,
        output,
    })
}

/// Serialize the declared-model fact observed before a reasoning collision.
/// The header is a u32 format version, a u8 model state, three reserved zero
/// bytes and a u32 model length; the model bytes follow. The version makes an
/// older sentence payload distinguishable from this typed diagnostic.
pub fn encode_reasoning_collision(model: &ChatModelFact) -> Result<Vec<u8>, ChatEventError> {
    let (state, bytes): (u8, &[u8]) = match model {
        ChatModelFact::Absent => (MODEL_ABSENT, &[]),
        ChatModelFact::Invalid => (MODEL_INVALID, &[]),
        ChatModelFact::Declared(model) => {
            if model.is_empty() {
                return Err(malformed("declared colliding chat model is empty"));
            }
            if model.len() > CHAT_EVENT_MAX_MODEL_BYTES {
                return Err(too_large(
                    "declared colliding chat model exceeds the size limit",
                ));
            }
            (MODEL_DECLARED, model.as_bytes())
        }
    };
    let mut out = vec![0u8; CHAT_EVENT_COLLISION_HEADER_BYTES];
    put_u32(&mut out, 0, CHAT_EVENT_FORMAT_VERSION);
    out[4] = state;
    put_u32(
        &mut out,
        8,
        u32::try_from(bytes.len())
            .map_err(|_| too_large("declared colliding chat model exceeds the size limit"))?,
    );
    out.extend_from_slice(bytes);
    Ok(out)
}

/// Parse one reasoning-collision diagnostic produced by
/// [`encode_reasoning_collision`].
pub fn decode_reasoning_collision(blob: &[u8]) -> Result<ChatModelFact, ChatEventError> {
    if blob.len() < CHAT_EVENT_COLLISION_HEADER_BYTES {
        return Err(malformed("chat collision diagnostic is truncated"));
    }
    if blob.len() > CHAT_EVENT_MAX_COLLISION_BYTES {
        return Err(too_large(
            "chat collision diagnostic exceeds the size limit",
        ));
    }
    if read_u32(blob, 0) != CHAT_EVENT_FORMAT_VERSION {
        return Err(version(
            "chat collision diagnostic version is not supported",
        ));
    }
    if blob[5] != 0 || blob[6] != 0 || blob[7] != 0 {
        return Err(malformed(
            "chat collision diagnostic reserved bytes are not zero",
        ));
    }
    let length = read_u32(blob, 8) as usize;
    if length > CHAT_EVENT_MAX_MODEL_BYTES {
        return Err(too_large(
            "declared colliding chat model exceeds the size limit",
        ));
    }
    if blob.len() != CHAT_EVENT_COLLISION_HEADER_BYTES + length {
        return Err(malformed(
            "chat collision diagnostic length does not match its model",
        ));
    }
    let bytes = &blob[CHAT_EVENT_COLLISION_HEADER_BYTES..];
    match blob[4] {
        MODEL_ABSENT => {
            if length != 0 {
                return Err(malformed("absent colliding chat model carried bytes"));
            }
            Ok(ChatModelFact::Absent)
        }
        MODEL_INVALID => {
            if length != 0 {
                return Err(malformed("invalid colliding chat model carried bytes"));
            }
            Ok(ChatModelFact::Invalid)
        }
        MODEL_DECLARED => {
            if length == 0 {
                return Err(malformed("declared colliding chat model is empty"));
            }
            let model = std::str::from_utf8(bytes)
                .map_err(|_| malformed("declared colliding chat model is not UTF-8"))?;
            Ok(ChatModelFact::Declared(model.to_owned()))
        }
        _ => Err(malformed("chat collision model state is not recognized")),
    }
}

/// Serialize one shape diagnostic. The field name is a fixed protocol member,
/// never an observed value.
pub fn encode_shape_diagnostic(error: &ChatShapeError) -> Result<Vec<u8>, ChatEventError> {
    let field = error.field.unwrap_or("");
    if field.len() > CHAT_EVENT_MAX_FIELD_BYTES {
        return Err(too_large("chat shape field exceeds the size limit"));
    }
    let field_len = u32::try_from(field.len())
        .map_err(|_| too_large("chat shape field exceeds the size limit"))?;
    let mut out = vec![0u8; CHAT_EVENT_DIAGNOSTIC_HEADER_BYTES];
    put_u32(&mut out, 0, CHAT_EVENT_FORMAT_VERSION);
    put_u32(&mut out, 4, shape_issue_code(error.issue));
    put_u32(
        &mut out,
        8,
        error.content.map(content_issue_code).unwrap_or(0),
    );
    put_u32(&mut out, 12, u32::from(error.field_present));
    put_u32(&mut out, 16, u32::from(error.field_null));
    put_u32(&mut out, 20, field_len);
    put_u64(&mut out, 24, error.choice_index.unwrap_or(u64::MAX));
    put_u64(&mut out, 32, error.tool_index.unwrap_or(u64::MAX));
    // 40..48 reserved.
    out.extend_from_slice(field.as_bytes());
    Ok(out)
}

/// Parse one shape diagnostic produced by [`encode_shape_diagnostic`].
pub fn decode_shape_diagnostic(blob: &[u8]) -> Result<ChatShapeDiagnostic, ChatEventError> {
    if blob.len() < CHAT_EVENT_DIAGNOSTIC_HEADER_BYTES {
        return Err(malformed("chat shape diagnostic is truncated"));
    }
    if read_u32(blob, 0) != CHAT_EVENT_FORMAT_VERSION {
        return Err(version("chat shape diagnostic version is not supported"));
    }
    let shape = shape_issue_from_code(read_u32(blob, 4))
        .ok_or_else(|| malformed("chat shape issue is not recognized"))?;
    let content_code = read_u32(blob, 8);
    let content = if content_code == 0 {
        None
    } else {
        Some(
            content_issue_from_code(content_code)
                .ok_or_else(|| malformed("chat content issue is not recognized"))?,
        )
    };
    let field_present = read_u32(blob, 12);
    let field_null = read_u32(blob, 16);
    if field_present > 1 || field_null > 1 {
        return Err(malformed("chat shape field flags are not recognized"));
    }
    let field_present = field_present == 1;
    let field_null = field_null == 1;
    if field_null && !field_present {
        return Err(malformed("null chat shape field was not present"));
    }
    let field_len = read_u32(blob, 20) as usize;
    if field_len > CHAT_EVENT_MAX_FIELD_BYTES {
        return Err(too_large("chat shape field exceeds the size limit"));
    }
    if blob.len() != CHAT_EVENT_DIAGNOSTIC_HEADER_BYTES + field_len {
        return Err(malformed(
            "chat shape diagnostic length does not match its field",
        ));
    }
    if read_u32(blob, 40) != 0 || read_u32(blob, 44) != 0 {
        return Err(malformed(
            "chat shape diagnostic reserved bytes are not zero",
        ));
    }
    let field = if field_len == 0 {
        if field_present || field_null {
            return Err(malformed("absent chat shape field carried flags"));
        }
        None
    } else {
        Some(
            std::str::from_utf8(&blob[CHAT_EVENT_DIAGNOSTIC_HEADER_BYTES..])
                .map_err(|_| malformed("chat shape field is not UTF-8"))?
                .to_owned(),
        )
    };
    let choice_index = match read_u64(blob, 24) {
        u64::MAX => None,
        value => Some(value),
    };
    let tool_index = match read_u64(blob, 32) {
        u64::MAX => None,
        value => Some(value),
    };
    Ok(ChatShapeDiagnostic {
        shape,
        content,
        choice_index,
        tool_index,
        field,
        field_present,
        field_null,
    })
}

// ---------------------------------------------------------------------------
// Bounded edited-occurrence render request (v2)
// ---------------------------------------------------------------------------
//
// This is the Go -> Rust half of the legacy Chat renderer. Go starts from a
// projected set of occurrences, replaces only the occurrence values with the
// final Go-restored text, and sends the complete image back. The edit request
// keeps the immutable occurrence id and every source slot field, so the
// renderer rejects an edit image from another payload instead of silently
// applying values by position. This additive pilot is not wired into the
// gateway. A stream render is frame-local: it renders one source data payload
// and leaves cross-frame policy and SSE framing to the caller.
//
// Layout (v2, little-endian):
//
// ```text
// header (32 bytes)
//   0  u32 format_version = 2
//   4  u32 flags (1 stream)
//   8  u32 occurrence_count
//   12 u32 string_bytes
//   16 u32 base_len
//   20 u32 reasoning_field_len
//   24 u32 source scope offset
//   28 u32 source scope length
//
// occurrences[occurrence_count] (64 bytes each, the projection record layout)
//   0 u32 immutable id, 4 u8 kind, 5 u8 field, 6 u8 container, 7 u8 reserved
//   8 u32 field-name offset, 12 u32 field-name len
//   16 u32 value offset, 20 u32 value len
//   24 u64 choice
//   32 u8 tool present, 40 u64 tool
//   48 u8 call present, 56 u64 call
//
// string section: the 32-byte SHA-256 source scope (required when
// occurrence_count is non-zero), then each edited occurrence's field name and
// value
// base bytes: the exact source body or SSE data payload
// reasoning field: the configured upstream reasoning member, empty for the
//                  canonical reasoning_content
// ```
//
// The renderer re-projects the base bytes under the same `stream` and
// `reasoning_field` inputs. Re-projection is deterministic for an accepted
// source payload and keeps the source frame binding: the request scope must
// equal the scope re-projected from the exact base bytes, and every non-value
// slot must equal the source projection. A mismatch fails with `InvalidBase`
// before any unchanged or rendered output; a patch whose carried slot changed
// fails with `StaleId`. The returned data payload is owned by Rust and copied
// by the caller; no input borrow survives the call.
//
// Result payload (on `issue == 0`):
//
// ```text
// header (16 bytes)
//   0 u32 format_version = 2
//   4 u32 kind (0 unchanged, 1 body, 2 frames)
//   8 u32 count (0, 1, or the number of stream frames)
//   12 u32 reserved = 0
// lengths[count] u32
// payloads: body bytes or stream data payloads in order
// ```
//
// A render failure is reported in `issue` and, for patch-specific issues, the
// offending occurrence id. It never carries an upstream value.

/// Envelope version for the bounded edited-occurrence render request and result.
pub const CHAT_RENDER_FORMAT_VERSION: u32 = 2;

/// Fixed edit-request header.
pub const CHAT_RENDER_HEADER_BYTES: usize = 32;

/// Fixed render-result header.
pub const CHAT_RENDER_RESULT_HEADER_BYTES: usize = 16;

/// Bound on the number of edited occurrences in one request.
pub const CHAT_RENDER_MAX_OCCURRENCES: usize = CHAT_EVENT_MAX_OCCURRENCES;

/// Bound on the edited occurrence string section.
pub const CHAT_RENDER_MAX_STRING_BYTES: usize = CHAT_EVENT_MAX_RETAINED_BYTES;

/// Bound on the frame-length table. A render can split one value into more
/// frames than the source had occurrences; each payload still has its own
/// tighter bound.
pub const CHAT_RENDER_MAX_FRAMES: usize = 1 << 20;

/// Aggregate edit-request bound. Every section still has its own tighter bound.
pub const CHAT_RENDER_MAX_REQUEST_BYTES: usize = CHAT_RENDER_HEADER_BYTES
    + CHAT_RENDER_MAX_OCCURRENCES * CHAT_EVENT_OCCURRENCE_BYTES
    + CHAT_RENDER_MAX_STRING_BYTES
    + CHAT_BODY_LIMIT
    + CHAT_EVENT_MAX_REASONING_FIELD_BYTES;

/// Aggregate render-result bound.
pub const CHAT_RENDER_MAX_RESULT_BYTES: usize =
    CHAT_RENDER_RESULT_HEADER_BYTES + CHAT_RENDER_MAX_FRAMES * 4 + CHAT_BODY_LIMIT;

const RENDER_FLAG_STREAM: u32 = 1;
const RENDER_KIND_UNCHANGED: u32 = 0;
const RENDER_KIND_BODY: u32 = 1;
const RENDER_KIND_FRAMES: u32 = 2;

/// One render call result. `issue` is zero on success; otherwise it is one
/// stable [`ChatRenderIssue`] code. `id_present`/`id` carry the offending
/// occurrence id only for patch-specific issues.
#[repr(C)]
pub struct SluiceChatRenderOutput {
    pub data: *mut u8,
    pub len: usize,
    pub issue: u32,
    pub id_present: u32,
    pub id: u32,
    pub reserved: u32,
}

impl SluiceChatRenderOutput {
    fn empty() -> Self {
        Self {
            data: std::ptr::null_mut(),
            len: 0,
            issue: 0,
            id_present: 0,
            id: 0,
            reserved: 0,
        }
    }
}

fn set_render_body(out: &mut SluiceChatRenderOutput, body: Vec<u8>) {
    let boxed = body.into_boxed_slice();
    out.len = boxed.len();
    out.data = Box::into_raw(boxed) as *mut u8;
}

fn set_render_issue(out: &mut SluiceChatRenderOutput, error: ChatRenderError) {
    out.issue = render_issue_code(error.issue);
    out.id_present = u32::from(error.id.is_some());
    out.id = error.id.unwrap_or(0);
}

/// Stable numeric code for every render failure category. Append-only.
pub const fn render_issue_code(issue: ChatRenderIssue) -> u32 {
    match issue {
        ChatRenderIssue::ForeignId => 1,
        ChatRenderIssue::DuplicateId => 2,
        ChatRenderIssue::StaleId => 3,
        ChatRenderIssue::MissingId => 4,
        ChatRenderIssue::InvalidBase => 5,
        ChatRenderIssue::TooLarge => 6,
    }
}

fn guard_render<F>(out: *mut SluiceChatRenderOutput, body: F) -> u32
where
    F: FnOnce(&mut SluiceChatRenderOutput) -> u32,
{
    if out.is_null() {
        return crate::STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable struct of this exact layout.
    unsafe { *out = SluiceChatRenderOutput::empty() };
    crate::install_panic_hook();
    let inside = crate::INSIDE_FFI.with(|active| active.replace(true));
    let status =
        match std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| body(unsafe { &mut *out })))
        {
            Ok(status) => status,
            Err(_) => {
                // SAFETY: same writable pointer; discard any partially written body.
                unsafe {
                    if !(*out).data.is_null() {
                        let len = (*out).len;
                        drop(Box::from_raw(std::ptr::slice_from_raw_parts_mut(
                            (*out).data,
                            len,
                        )));
                    }
                    *out = SluiceChatRenderOutput::empty();
                }
                crate::STATUS_PANIC
            }
        };
    crate::INSIDE_FFI.with(|active| active.set(inside));
    status
}

struct RenderRequest<'a> {
    stream: bool,
    patches: Vec<ChatOccurrencePatch>,
    source: Option<ChatSourceScope>,
    base: &'a [u8],
    reasoning_field: &'a str,
}

fn decode_render_request(blob: &[u8]) -> Result<RenderRequest<'_>, u32> {
    if blob.len() < CHAT_RENDER_HEADER_BYTES {
        return Err(crate::STATUS_INVALID_ARGUMENT);
    }
    if blob.len() > CHAT_RENDER_MAX_REQUEST_BYTES {
        return Err(crate::STATUS_TOO_LARGE);
    }
    if read_u32(blob, 0) != CHAT_RENDER_FORMAT_VERSION {
        return Err(crate::STATUS_INVALID_ARGUMENT);
    }
    let flags = read_u32(blob, 4);
    if flags & !RENDER_FLAG_STREAM != 0 {
        return Err(crate::STATUS_INVALID_ARGUMENT);
    }
    let source_offset = read_u32(blob, 24);
    let source_len = read_u32(blob, 28);
    let stream = flags & RENDER_FLAG_STREAM != 0;
    let occurrence_count = read_u32(blob, 8) as usize;
    if occurrence_count > CHAT_RENDER_MAX_OCCURRENCES {
        return Err(crate::STATUS_TOO_LARGE);
    }
    let string_bytes = read_u32(blob, 12) as usize;
    if string_bytes > CHAT_RENDER_MAX_STRING_BYTES {
        return Err(crate::STATUS_TOO_LARGE);
    }
    let base_len = read_u32(blob, 16) as usize;
    let base_limit = if stream {
        CHAT_STREAM_DATA_LIMIT
    } else {
        CHAT_BODY_LIMIT
    };
    if base_len > base_limit {
        return Err(crate::STATUS_TOO_LARGE);
    }
    let reasoning_len = read_u32(blob, 20) as usize;
    if reasoning_len > CHAT_EVENT_MAX_REASONING_FIELD_BYTES {
        return Err(crate::STATUS_TOO_LARGE);
    }
    let records_len = occurrence_count
        .checked_mul(CHAT_EVENT_OCCURRENCE_BYTES)
        .ok_or(crate::STATUS_TOO_LARGE)?;
    let strings_start = CHAT_RENDER_HEADER_BYTES
        .checked_add(records_len)
        .ok_or(crate::STATUS_TOO_LARGE)?;
    let base_start = strings_start
        .checked_add(string_bytes)
        .ok_or(crate::STATUS_TOO_LARGE)?;
    let reasoning_start = base_start
        .checked_add(base_len)
        .ok_or(crate::STATUS_TOO_LARGE)?;
    let total = reasoning_start
        .checked_add(reasoning_len)
        .ok_or(crate::STATUS_TOO_LARGE)?;
    if total != blob.len() {
        return Err(crate::STATUS_INVALID_ARGUMENT);
    }
    let records = &blob[CHAT_RENDER_HEADER_BYTES..strings_start];
    let strings = &blob[strings_start..base_start];
    let base = &blob[base_start..reasoning_start];
    let reasoning_field = std::str::from_utf8(&blob[reasoning_start..])
        .map_err(|_| crate::STATUS_INVALID_ARGUMENT)?;
    let mut copied = 0usize;
    let source = if source_len == 0 {
        if source_offset != 0 {
            return Err(crate::STATUS_INVALID_ARGUMENT);
        }
        None
    } else {
        let bytes = read_section_bytes(strings, source_offset, source_len, &mut copied)
            .map_err(|_| crate::STATUS_INVALID_ARGUMENT)?;
        Some(ChatSourceScope::from_bytes(bytes).ok_or(crate::STATUS_INVALID_ARGUMENT)?)
    };
    if occurrence_count > 0 && source.is_none() {
        return Err(crate::STATUS_INVALID_ARGUMENT);
    }
    let mut patches = Vec::with_capacity(occurrence_count);
    for index in 0..occurrence_count {
        let start = index * CHAT_EVENT_OCCURRENCE_BYTES;
        let record = &records[start..start + CHAT_EVENT_OCCURRENCE_BYTES];
        if record[7] != 0 || !all_zero(&record[33..40]) || !all_zero(&record[49..56]) {
            return Err(crate::STATUS_INVALID_ARGUMENT);
        }
        let kind = occurrence_kind_from_tag(record[4]).ok_or(crate::STATUS_INVALID_ARGUMENT)?;
        let field = occurrence_field_from_tag(record[5]).ok_or(crate::STATUS_INVALID_ARGUMENT)?;
        let container = container_from_tag(record[6]).ok_or(crate::STATUS_INVALID_ARGUMENT)?;
        let field_name = read_string(
            strings,
            read_u32(record, 8),
            read_u32(record, 12),
            &mut copied,
        )
        .map_err(|_| crate::STATUS_INVALID_ARGUMENT)?;
        if field_name.len() > CHAT_EVENT_MAX_REASONING_FIELD_BYTES {
            return Err(crate::STATUS_TOO_LARGE);
        }
        let value = read_string(
            strings,
            read_u32(record, 16),
            read_u32(record, 20),
            &mut copied,
        )
        .map_err(|_| crate::STATUS_INVALID_ARGUMENT)?;
        let tool = match record[32] {
            0 => {
                if !all_zero(&record[40..48]) {
                    return Err(crate::STATUS_INVALID_ARGUMENT);
                }
                None
            }
            1 => Some(read_u64(record, 40)),
            _ => return Err(crate::STATUS_INVALID_ARGUMENT),
        };
        let call = match record[48] {
            0 => {
                if !all_zero(&record[56..64]) {
                    return Err(crate::STATUS_INVALID_ARGUMENT);
                }
                None
            }
            1 => Some(usize::try_from(read_u64(record, 56)).map_err(|_| crate::STATUS_TOO_LARGE)?),
            _ => return Err(crate::STATUS_INVALID_ARGUMENT),
        };
        patches.push(ChatOccurrencePatch {
            id: read_u32(record, 0),
            occurrence: ChatOccurrence {
                kind,
                field,
                field_name,
                container,
                choice: read_u64(record, 24),
                tool,
                call,
                value,
            },
            source: source.unwrap_or_default(),
        });
    }
    Ok(RenderRequest {
        stream,
        patches,
        source,
        base,
        reasoning_field,
    })
}

fn render_edited(request: &RenderRequest<'_>) -> Result<ChatRendered, ChatRenderError> {
    let mut codec = ChatResponseCodec::new(request.stream, request.reasoning_field);
    let projection = codec.project(request.base).map_err(|_| ChatRenderError {
        issue: ChatRenderIssue::InvalidBase,
        id: None,
    })?;
    if !request.patches.is_empty() && request.source != Some(projection.source) {
        return Err(ChatRenderError {
            issue: ChatRenderIssue::InvalidBase,
            id: None,
        });
    }
    ChatResponseRenderer::new(request.stream).render(request.base, &projection, &request.patches)
}

fn encode_render_result(rendered: ChatRendered) -> Result<Vec<u8>, ChatRenderIssue> {
    match rendered {
        ChatRendered::Unchanged => {
            let mut out = vec![0u8; CHAT_RENDER_RESULT_HEADER_BYTES];
            put_u32(&mut out, 0, CHAT_RENDER_FORMAT_VERSION);
            put_u32(&mut out, 4, RENDER_KIND_UNCHANGED);
            put_u32(&mut out, 8, 0);
            Ok(out)
        }
        ChatRendered::Body(body) => {
            if body.is_empty() || body.len() > CHAT_BODY_LIMIT {
                return Err(ChatRenderIssue::TooLarge);
            }
            let total = CHAT_RENDER_RESULT_HEADER_BYTES + 4 + body.len();
            if total > CHAT_RENDER_MAX_RESULT_BYTES {
                return Err(ChatRenderIssue::TooLarge);
            }
            let mut out = vec![0u8; CHAT_RENDER_RESULT_HEADER_BYTES + 4];
            put_u32(&mut out, 0, CHAT_RENDER_FORMAT_VERSION);
            put_u32(&mut out, 4, RENDER_KIND_BODY);
            put_u32(&mut out, 8, 1);
            put_u32(&mut out, CHAT_RENDER_RESULT_HEADER_BYTES, body.len() as u32);
            out.extend_from_slice(&body);
            Ok(out)
        }
        ChatRendered::Frames(frames) => {
            if frames.is_empty() || frames.len() > CHAT_RENDER_MAX_FRAMES {
                return Err(ChatRenderIssue::TooLarge);
            }
            let mut total = CHAT_RENDER_RESULT_HEADER_BYTES
                .checked_add(frames.len() * 4)
                .ok_or(ChatRenderIssue::TooLarge)?;
            for frame in &frames {
                if frame.is_empty() {
                    return Err(ChatRenderIssue::TooLarge);
                }
                total = total
                    .checked_add(frame.len())
                    .ok_or(ChatRenderIssue::TooLarge)?;
            }
            if total > CHAT_RENDER_MAX_RESULT_BYTES {
                return Err(ChatRenderIssue::TooLarge);
            }
            let mut out = vec![0u8; CHAT_RENDER_RESULT_HEADER_BYTES + frames.len() * 4];
            put_u32(&mut out, 0, CHAT_RENDER_FORMAT_VERSION);
            put_u32(&mut out, 4, RENDER_KIND_FRAMES);
            put_u32(&mut out, 8, frames.len() as u32);
            for (index, frame) in frames.iter().enumerate() {
                put_u32(
                    &mut out,
                    CHAT_RENDER_RESULT_HEADER_BYTES + index * 4,
                    frame.len() as u32,
                );
            }
            for frame in frames {
                out.extend_from_slice(&frame);
            }
            Ok(out)
        }
    }
}

/// Byte-format version of the bounded render request/result envelope. The Go
/// wrapper checks it before each render because this additive surface is not
/// part of the decision ABI version.
#[no_mangle]
pub extern "C" fn sluice_chat_render_format_v1() -> u32 {
    CHAT_RENDER_FORMAT_VERSION
}

/// Render one complete edited occurrence image back to the same-wire Chat body
/// or stream data payloads. `request` is the fixed format documented above.
///
/// # Safety
/// `request` must describe a readable range for this call, and `out` must be
/// null or writable. The returned `data`/`len` pair is owned by Rust and must
/// be freed once with `sluice_ffi_buffer_free`.
#[no_mangle]
pub unsafe extern "C" fn sluice_chat_response_render_v1(
    request: *const u8,
    request_len: usize,
    out: *mut SluiceChatRenderOutput,
) -> u32 {
    guard_render(out, |out| {
        if let Err(status) =
            crate::check_event_part(request as usize, request_len, CHAT_RENDER_MAX_REQUEST_BYTES)
        {
            return status;
        }
        let blob = unsafe { crate::bytes(request as usize, request_len) };
        let request = match decode_render_request(blob) {
            Ok(request) => request,
            Err(status) => return status,
        };
        match render_edited(&request) {
            Ok(rendered) => match encode_render_result(rendered) {
                Ok(result) => {
                    set_render_body(out, result);
                    crate::STATUS_OK
                }
                Err(issue) => {
                    set_render_issue(out, ChatRenderError { issue, id: None });
                    crate::STATUS_OK
                }
            },
            Err(error) => {
                set_render_issue(out, error);
                crate::STATUS_OK
            }
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn envelope_bounds_are_the_documented_values() {
        assert_eq!(CHAT_EVENT_HEADER_BYTES, 128);
        assert_eq!(CHAT_EVENT_OCCURRENCE_BYTES, 64);
        assert_eq!(CHAT_EVENT_MAX_OCCURRENCES, 65_536);
        assert_eq!(CHAT_EVENT_MAX_RETAINED_BYTES, 64 << 20);
        assert_eq!(CHAT_EVENT_MAX_REWRITTEN_BYTES, 32 << 20);
        assert_eq!(CHAT_EVENT_MAX_MODEL_BYTES, 256);
        assert_eq!(CHAT_EVENT_MAX_REASONING_FIELD_BYTES, 1_024);
        assert_eq!(CHAT_EVENT_DIAGNOSTIC_HEADER_BYTES, 48);
        assert_eq!(CHAT_EVENT_MAX_FIELD_BYTES, 64);
        assert_eq!(CHAT_EVENT_MAX_PROJECTION_BYTES, 138_412_160);
    }

    fn test_render_request(
        stream: bool,
        reasoning: &str,
        base: &[u8],
        edits: &[(u32, ChatOccurrence)],
    ) -> Vec<u8> {
        let mut strings = Vec::new();
        let scope = ChatSourceScope::of(base);
        strings.extend_from_slice(&scope.to_bytes());
        let mut records = Vec::with_capacity(edits.len() * CHAT_EVENT_OCCURRENCE_BYTES);
        for (id, occurrence) in edits {
            let mut record = [0u8; CHAT_EVENT_OCCURRENCE_BYTES];
            put_u32(&mut record, 0, *id);
            record[4] = occurrence_kind_tag(occurrence.kind);
            record[5] = occurrence_field_tag(occurrence.field);
            record[6] = container_tag(occurrence.container);
            let name_offset = strings.len() as u32;
            strings.extend_from_slice(occurrence.field_name.as_bytes());
            let value_offset = strings.len() as u32;
            strings.extend_from_slice(occurrence.value.as_bytes());
            put_u32(&mut record, 8, name_offset);
            put_u32(&mut record, 12, occurrence.field_name.len() as u32);
            put_u32(&mut record, 16, value_offset);
            put_u32(&mut record, 20, occurrence.value.len() as u32);
            put_u64(&mut record, 24, occurrence.choice);
            if let Some(tool) = occurrence.tool {
                record[32] = 1;
                put_u64(&mut record, 40, tool);
            }
            if let Some(call) = occurrence.call {
                record[48] = 1;
                put_u64(&mut record, 56, call as u64);
            }
            records.extend_from_slice(&record);
        }
        let mut out = vec![0u8; CHAT_RENDER_HEADER_BYTES];
        put_u32(&mut out, 0, CHAT_RENDER_FORMAT_VERSION);
        put_u32(&mut out, 4, u32::from(stream));
        put_u32(&mut out, 8, edits.len() as u32);
        put_u32(&mut out, 12, strings.len() as u32);
        put_u32(&mut out, 16, base.len() as u32);
        put_u32(&mut out, 20, reasoning.len() as u32);
        put_u32(&mut out, 24, 0);
        put_u32(
            &mut out,
            28,
            u32::try_from(scope.to_bytes().len()).expect("scope bound"),
        );
        out.extend_from_slice(&records);
        out.extend_from_slice(&strings);
        out.extend_from_slice(base);
        out.extend_from_slice(reasoning.as_bytes());
        out
    }

    fn call_render(request: &[u8]) -> (u32, SluiceChatRenderOutput, Vec<u8>) {
        let mut out = SluiceChatRenderOutput::empty();
        // SAFETY: the request is live for this call and `out` is writable.
        let status =
            unsafe { sluice_chat_response_render_v1(request.as_ptr(), request.len(), &mut out) };
        let body = if out.data.is_null() || out.len == 0 {
            Vec::new()
        } else {
            // SAFETY: the export wrote this exact view; copy before freeing.
            unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
        };
        (status, out, body)
    }

    fn release_render(out: &mut SluiceChatRenderOutput) {
        if !out.data.is_null() {
            // SAFETY: the export wrote this exact pair and it is released once.
            unsafe { crate::sluice_ffi_buffer_free(out.data, out.len) };
            out.data = std::ptr::null_mut();
            out.len = 0;
        }
    }

    fn result_payloads(blob: &[u8]) -> (u32, Vec<Vec<u8>>) {
        assert!(blob.len() >= CHAT_RENDER_RESULT_HEADER_BYTES);
        assert_eq!(read_u32(blob, 0), CHAT_RENDER_FORMAT_VERSION);
        assert_eq!(read_u32(blob, 12), 0);
        let kind = read_u32(blob, 4);
        let count = read_u32(blob, 8) as usize;
        let mut payloads = Vec::with_capacity(count);
        let mut cursor = CHAT_RENDER_RESULT_HEADER_BYTES + count * 4;
        for index in 0..count {
            let start = CHAT_RENDER_RESULT_HEADER_BYTES + index * 4;
            let len = read_u32(blob, start) as usize;
            payloads.push(blob[cursor..cursor + len].to_vec());
            cursor += len;
        }
        assert_eq!(cursor, blob.len());
        (kind, payloads)
    }

    fn image(projection: &ChatProjection) -> Vec<(u32, ChatOccurrence)> {
        projection
            .facts
            .occurrences
            .iter()
            .enumerate()
            .map(|(id, occurrence)| (id as u32, occurrence.clone()))
            .collect()
    }

    #[test]
    fn render_export_renders_body_and_unchanged_passthrough() {
        let body = r#"{"id":"chat_1","choices":[{"index":0,"message":{"role":"assistant","content":"mask"},"finish_reason":"stop"}]}"#;
        let mut codec = ChatResponseCodec::new(false, "");
        let projection = codec.project(body.as_bytes()).expect("projection");
        let unchanged = test_render_request(false, "", body.as_bytes(), &image(&projection));
        let (status, mut out, blob) = call_render(&unchanged);
        assert_eq!(status, crate::STATUS_OK);
        assert_eq!(out.issue, 0);
        assert_eq!(result_payloads(&blob), (RENDER_KIND_UNCHANGED, Vec::new()));
        release_render(&mut out);

        let mut edits = image(&projection);
        edits[0].1.value = "restored".into();
        let request = test_render_request(false, "", body.as_bytes(), &edits);
        let (status, mut out, blob) = call_render(&request);
        assert_eq!(status, crate::STATUS_OK);
        assert_eq!(out.issue, 0);
        let (kind, payloads) = result_payloads(&blob);
        assert_eq!(kind, RENDER_KIND_BODY);
        assert_eq!(payloads.len(), 1);
        let rendered = String::from_utf8(payloads[0].clone()).expect("UTF-8");
        assert!(rendered.contains(r#""content":"restored""#), "{rendered}");
        assert!(!rendered.contains(r#""content":"mask""#), "{rendered}");
        release_render(&mut out);
    }

    #[test]
    fn render_export_reports_patch_failures_and_redacts_values() {
        let body = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":"a","reasoning_content":"b"},"finish_reason":"stop"}]}"#;
        let mut codec = ChatResponseCodec::new(false, "");
        let projection = codec.project(body.as_bytes()).expect("projection");
        let good = image(&projection);

        let mut foreign = good.clone();
        foreign[0].0 = 2;
        let (status, mut out, _) =
            call_render(&test_render_request(false, "", body.as_bytes(), &foreign));
        assert_eq!(status, crate::STATUS_OK);
        assert_eq!(out.issue, render_issue_code(ChatRenderIssue::ForeignId));
        assert_eq!((out.id_present, out.id), (1, 2));
        release_render(&mut out);

        let mut duplicate = good.clone();
        duplicate[1].0 = 0;
        let (status, mut out, _) =
            call_render(&test_render_request(false, "", body.as_bytes(), &duplicate));
        assert_eq!(status, crate::STATUS_OK);
        assert_eq!(out.issue, render_issue_code(ChatRenderIssue::DuplicateId));
        assert_eq!((out.id_present, out.id), (1, 0));
        release_render(&mut out);

        let mut stale = good.clone();
        stale[1].1.field_name = "reasoning".into();
        let (status, mut out, _) =
            call_render(&test_render_request(false, "", body.as_bytes(), &stale));
        assert_eq!(status, crate::STATUS_OK);
        assert_eq!(out.issue, render_issue_code(ChatRenderIssue::StaleId));
        assert_eq!((out.id_present, out.id), (1, 1));
        release_render(&mut out);

        let (status, mut out, _) =
            call_render(&test_render_request(false, "", body.as_bytes(), &good[..1]));
        assert_eq!(status, crate::STATUS_OK);
        assert_eq!(out.issue, render_issue_code(ChatRenderIssue::MissingId));
        assert_eq!((out.id_present, out.id), (1, 1));
        release_render(&mut out);

        let (status, mut out, _) = call_render(&test_render_request(false, "", b"not-json", &good));
        assert_eq!(status, crate::STATUS_OK);
        assert_eq!(out.issue, render_issue_code(ChatRenderIssue::InvalidBase));
        assert_eq!(out.id_present, 0);
        release_render(&mut out);
    }

    #[test]
    fn render_export_emits_stream_data_frames() {
        let frame = r#"{"id":"chunk","model":"wire","choices":[{"index":0,"delta":{"content":"mask"},"finish_reason":null}]}"#;
        let mut codec = ChatResponseCodec::new(true, "");
        let projection = codec.project(frame.as_bytes()).expect("projection");
        let mut edits = image(&projection);
        edits[0].1.value = "restored <&>".into();
        let request = test_render_request(true, "", frame.as_bytes(), &edits);
        let (status, mut out, blob) = call_render(&request);
        assert_eq!(status, crate::STATUS_OK);
        assert_eq!(out.issue, 0);
        let (kind, payloads) = result_payloads(&blob);
        assert_eq!(kind, RENDER_KIND_FRAMES);
        assert_eq!(payloads.len(), 1);
        let rendered = String::from_utf8(payloads[0].clone()).expect("UTF-8");
        assert!(rendered.contains(r#""content":"restored \u003c\u0026\u003e""#));
        assert!(rendered.contains(r#""id":"chunk""#));
        assert!(rendered.contains(r#""finish_reason":null"#));
        release_render(&mut out);
    }

    #[test]
    fn render_export_checks_request_bounds_and_version() {
        let empty = call_render(&[]);
        assert_eq!(empty.0, crate::STATUS_INVALID_ARGUMENT);

        let mut version = vec![0u8; CHAT_RENDER_HEADER_BYTES];
        put_u32(&mut version, 0, CHAT_RENDER_FORMAT_VERSION + 1);
        assert_eq!(call_render(&version).0, crate::STATUS_INVALID_ARGUMENT);

        let mut old = vec![0u8; CHAT_RENDER_HEADER_BYTES];
        put_u32(&mut old, 0, 1);
        assert_eq!(call_render(&old).0, crate::STATUS_INVALID_ARGUMENT);

        let mut count = vec![0u8; CHAT_RENDER_HEADER_BYTES];
        put_u32(&mut count, 0, CHAT_RENDER_FORMAT_VERSION);
        put_u32(&mut count, 8, CHAT_RENDER_MAX_OCCURRENCES as u32 + 1);
        assert_eq!(call_render(&count).0, crate::STATUS_TOO_LARGE);

        let mut reasoning = vec![0u8; CHAT_RENDER_HEADER_BYTES];
        put_u32(&mut reasoning, 0, CHAT_RENDER_FORMAT_VERSION);
        put_u32(
            &mut reasoning,
            20,
            CHAT_EVENT_MAX_REASONING_FIELD_BYTES as u32 + 1,
        );
        assert_eq!(call_render(&reasoning).0, crate::STATUS_TOO_LARGE);

        let mut body = vec![0u8; CHAT_RENDER_HEADER_BYTES];
        put_u32(&mut body, 0, CHAT_RENDER_FORMAT_VERSION);
        put_u32(&mut body, 16, CHAT_BODY_LIMIT as u32 + 1);
        assert_eq!(call_render(&body).0, crate::STATUS_TOO_LARGE);

        let mut stream = vec![0u8; CHAT_RENDER_HEADER_BYTES];
        put_u32(&mut stream, 0, CHAT_RENDER_FORMAT_VERSION);
        put_u32(&mut stream, 4, RENDER_FLAG_STREAM);
        put_u32(&mut stream, 16, CHAT_STREAM_DATA_LIMIT as u32 + 1);
        assert_eq!(call_render(&stream).0, crate::STATUS_TOO_LARGE);

        let mut null_out = SluiceChatRenderOutput::empty();
        // SAFETY: a null output pointer is rejected before any slice is made.
        assert_eq!(
            unsafe {
                sluice_chat_response_render_v1(
                    version.as_ptr(),
                    version.len(),
                    std::ptr::null_mut(),
                )
            },
            crate::STATUS_INVALID_ARGUMENT
        );
        release_render(&mut null_out);
    }

    #[test]
    fn shape_codes_round_trip_every_category() {
        let issues = [
            ChatShapeIssue::InvalidUtf8,
            ChatShapeIssue::InvalidJson,
            ChatShapeIssue::DuplicateKey,
            ChatShapeIssue::JsonDepthExceeded,
            ChatShapeIssue::TopNotObject,
            ChatShapeIssue::ErrorField,
            ChatShapeIssue::ChoicesInvalid,
            ChatShapeIssue::UsageInvalid,
            ChatShapeIssue::ChoicesCount,
            ChatShapeIssue::ChoiceInvalid,
            ChatShapeIssue::ChoiceIndexInvalid,
            ChatShapeIssue::ContainerInvalid,
            ChatShapeIssue::FinishReasonInvalid,
            ChatShapeIssue::RoleInvalid,
            ChatShapeIssue::RoleMissing,
            ChatShapeIssue::ContentInvalid,
            ChatShapeIssue::ContentMissing,
            ChatShapeIssue::ToolCallsInvalid,
            ChatShapeIssue::ToolCallInvalid,
            ChatShapeIssue::ToolIndexInvalid,
            ChatShapeIssue::ToolFieldInvalid,
            ChatShapeIssue::ToolTypeInvalid,
            ChatShapeIssue::ToolFunctionInvalid,
            ChatShapeIssue::ToolFunctionFieldInvalid,
            ChatShapeIssue::ToolIdentityIdConflict,
            ChatShapeIssue::ToolIdentityNameConflict,
            ChatShapeIssue::ToolIdentityBudget,
        ];
        for (index, issue) in issues.into_iter().enumerate() {
            assert_eq!(shape_issue_code(issue), index as u32 + 1);
            assert_eq!(shape_issue_from_code(index as u32 + 1), Some(issue));
        }
        let contents = [
            ChatContentIssue::NotArray,
            ChatContentIssue::PartNotObject,
            ChatContentIssue::PartTypeMissing,
            ChatContentIssue::PartTypeInvalid,
            ChatContentIssue::UnsupportedPartType,
            ChatContentIssue::UnsupportedPartField,
            ChatContentIssue::TextMissing,
            ChatContentIssue::TextInvalid,
            ChatContentIssue::AnnotationsUnsupported,
            ChatContentIssue::ThinkingMissing,
            ChatContentIssue::ThinkingInvalid,
            ChatContentIssue::ThinkingChunk,
            ChatContentIssue::ClosedInvalid,
            ChatContentIssue::SignatureInvalid,
            ChatContentIssue::LegacyRefusalPart,
            ChatContentIssue::TwoReasoningFields,
            ChatContentIssue::ReasoningFieldInvalid,
            ChatContentIssue::ReasoningConflict,
        ];
        for (index, issue) in contents.into_iter().enumerate() {
            assert_eq!(content_issue_code(issue), index as u32 + 1);
            assert_eq!(content_issue_from_code(index as u32 + 1), Some(issue));
        }
    }
}
