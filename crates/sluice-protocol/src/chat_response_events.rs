// SPDX-License-Identifier: Apache-2.0
//! Legacy same-wire Chat response projection.
//!
//! The legacy Chat-to-Chat relay (`r.native == false`) forwards the upstream
//! body byte-for-byte unless two bounded rewrites change it: the scoped
//! content-part normalization and the configured reasoning-field mapping. The
//! Go relay currently re-parses that envelope several times to validate shape,
//! read text/refusal/thinking/tool-argument occurrences, observe finish,
//! usage and the declared model, and feed its answer-timing and tool-frame
//! diagnostics.
//!
//! This module is a standalone projection of those facts. It deliberately does
//! **not** decide routing, privacy, fallback, cooldown or timing policy. It
//! never restores a privacy replacement and never writes a client body. It
//! only:
//!
//! - validates one bounded Chat SSE data payload or complete body with the
//!   structural rules of the legacy `validateChatResponse` path;
//! - applies the scoped content-part normalization and the configured
//!   reasoning alias mapping with the same collision rules;
//! - returns typed facts for the envelope readers named above;
//! - keeps the original bytes as an opaque passthrough when neither rewrite
//!   changed the payload.
//!
//! The caller owns SSE framing. For a stream, `[DONE]`, blank data fields and
//! comment-only frames are handled by the caller, exactly as the Go event
//! scanner handles them. `ChatProjection::output` is the replacement JSON data
//! payload only; a caller that receives `ChatOutput::Unchanged` forwards the
//! original frame or body bytes unchanged.
//!
//! This is a pending, executable slice. It is not wired into Go, the FFI, or a
//! production response path yet. The deliberate remaining boundaries are:
//!
//! - the caller still owns SSE framing, event names, comments/blank data and
//!   the `[DONE]` marker;
//! - privacy restoration, reasoning carry, failure classification/fallback and
//!   the answer-timing/thinking policy stay in Go;
//! - an error envelope is recognized after strict JSON validation, so a caller
//!   that must preserve the legacy error-before-validation precedence should
//!   classify a declared error before projecting;
//! - the output is a data payload rather than a whole SSE frame, so the final
//!   full-frame bound remains the caller's;
//! - changed objects preserve their original member order (the legacy Go map
//!   marshal sorts keys); values and numbers are preserved/compacted, while
//!   the normalization rewrite keeps HTML characters literal and the
//!   reasoning-mapping rewrite applies Go's default HTML escaping;
//! - `usage` is the typed native projection; the raw usage bytes and the later
//!   lenient `usage.NormalizeChat` pass stay with Go;
//! - legacy `function_call` and `custom.input` appear only as presence/tool
//!   facts, not as privacy-restorable occurrences.

use std::collections::{BTreeMap, HashSet};
use std::fmt;

use serde::de::{MapAccess, Visitor};
use serde::Deserializer;
use serde_json::value::RawValue;

/// Bound for one stream data payload. The relay's SSE scanner already rejects a
/// frame above this bound; the projection repeats the check so a caller cannot
/// bypass it.
pub const CHAT_STREAM_DATA_LIMIT: usize = 1 << 20;
/// Bound for one complete Chat response body.
pub const CHAT_BODY_LIMIT: usize = 32 << 20;
/// The structural depth contract shared with the strict JSON scanner.
pub const CHAT_JSON_DEPTH_LIMIT: usize = 64;
/// Bound for the streaming tool identity state copied from a valid response.
pub const CHAT_TOOL_IDENTITY_LIMIT: usize = 1 << 20;
/// Diagnostic tool-frame-order budget for one logical data frame.
pub const CHAT_TOOL_ORDER_FRAME_LIMIT: usize = 32 << 10;
/// Diagnostic tool-frame-order choice budget.
pub const CHAT_TOOL_ORDER_MAX_CHOICES: usize = 64;

/// The local reasoning member the legacy Go relay emits.
pub const LOCAL_REASONING_FIELD: &str = "reasoning_content";
/// The alternate reasoning member the legacy Go relay recognizes during
/// normalization.
pub const ALTERNATE_REASONING_FIELD: &str = "reasoning";

/// Fixed structural rejection categories. The names match the Go gateway's
/// memory-only diagnostic reasons so a caller can keep its existing evidence.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ChatShapeIssue {
    InvalidUtf8,
    InvalidJson,
    DuplicateKey,
    JsonDepthExceeded,
    TopNotObject,
    ErrorField,
    ChoicesInvalid,
    UsageInvalid,
    ChoicesCount,
    ChoiceInvalid,
    ChoiceIndexInvalid,
    ContainerInvalid,
    FinishReasonInvalid,
    RoleInvalid,
    RoleMissing,
    ContentInvalid,
    ContentMissing,
    ToolCallsInvalid,
    ToolCallInvalid,
    ToolIndexInvalid,
    ToolFieldInvalid,
    ToolTypeInvalid,
    ToolFunctionInvalid,
    ToolFunctionFieldInvalid,
    ToolIdentityIdConflict,
    ToolIdentityNameConflict,
    ToolIdentityBudget,
}

impl ChatShapeIssue {
    /// Stable reason vocabulary; this never includes an observed value.
    pub const fn reason(self) -> &'static str {
        match self {
            Self::InvalidUtf8 => "invalid_utf8",
            Self::InvalidJson => "invalid_json",
            Self::DuplicateKey => "duplicate_key",
            Self::JsonDepthExceeded => "json_depth_exceeded",
            Self::TopNotObject => "top_not_object",
            Self::ErrorField => "error_field",
            Self::ChoicesInvalid => "choices_invalid",
            Self::UsageInvalid => "usage_invalid",
            Self::ChoicesCount => "choices_count",
            Self::ChoiceInvalid => "choice_invalid",
            Self::ChoiceIndexInvalid => "choice_index_invalid",
            Self::ContainerInvalid => "container_invalid",
            Self::FinishReasonInvalid => "finish_reason_invalid",
            Self::RoleInvalid => "role_invalid",
            Self::RoleMissing => "role_missing",
            Self::ContentInvalid => "content_invalid",
            Self::ContentMissing => "content_missing",
            Self::ToolCallsInvalid => "tool_calls_invalid",
            Self::ToolCallInvalid => "tool_call_invalid",
            Self::ToolIndexInvalid => "tool_index_invalid",
            Self::ToolFieldInvalid => "tool_field_invalid",
            Self::ToolTypeInvalid => "tool_type_invalid",
            Self::ToolFunctionInvalid => "tool_function_invalid",
            Self::ToolFunctionFieldInvalid => "tool_function_field_invalid",
            Self::ToolIdentityIdConflict => "tool_identity_id_conflict",
            Self::ToolIdentityNameConflict => "tool_identity_name_conflict",
            Self::ToolIdentityBudget => "tool_identity_budget",
        }
    }
}

/// Additional fixed detail for a rejected content-part normalization. The Go
/// relay records the enclosing `content_invalid` reason; this detail is for
/// tests and bounded diagnostics and never carries an observed value.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ChatContentIssue {
    NotArray,
    PartNotObject,
    PartTypeMissing,
    PartTypeInvalid,
    UnsupportedPartType,
    UnsupportedPartField,
    TextMissing,
    TextInvalid,
    AnnotationsUnsupported,
    ThinkingMissing,
    ThinkingInvalid,
    ThinkingChunk,
    ClosedInvalid,
    SignatureInvalid,
    LegacyRefusalPart,
    TwoReasoningFields,
    ReasoningFieldInvalid,
    ReasoningConflict,
}

/// One bounded shape rejection. `field` is a fixed protocol member name;
/// `choice_index`/`tool_index` are absent when the frame did not reach that
/// element. No observed value is retained.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChatShapeError {
    pub issue: ChatShapeIssue,
    pub content: Option<ChatContentIssue>,
    pub choice_index: Option<u64>,
    pub tool_index: Option<u64>,
    pub field: Option<&'static str>,
    pub field_present: bool,
    pub field_null: bool,
}

impl ChatShapeError {
    fn new(issue: ChatShapeIssue) -> Self {
        Self {
            issue,
            content: None,
            choice_index: None,
            tool_index: None,
            field: None,
            field_present: false,
            field_null: false,
        }
    }

    fn at_choice(mut self, index: u64) -> Self {
        self.choice_index = Some(index);
        self
    }

    fn at_tool(mut self, index: u64) -> Self {
        self.tool_index = Some(index);
        self
    }

    fn with_field(mut self, field: &'static str, present: bool, null: bool) -> Self {
        self.field = Some(field);
        self.field_present = present;
        self.field_null = null;
        self
    }

    fn with_content(mut self, issue: ChatContentIssue) -> Self {
        self.content = Some(issue);
        self
    }
}

/// Failure of one projection. Shape errors carry the Go-compatible diagnostic;
/// a reasoning collision is the transform error the legacy relay maps to its
/// transform-failed code; `TooLarge` is the pre/post-rewrite bound.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ChatCodecError {
    Shape(ChatShapeError),
    ReasoningFieldCollision,
    TooLarge,
}

impl From<ChatShapeError> for ChatCodecError {
    fn from(error: ChatShapeError) -> Self {
        Self::Shape(error)
    }
}

fn shape(issue: ChatShapeIssue) -> ChatShapeError {
    ChatShapeError::new(issue)
}

fn content_shape(issue: ChatContentIssue) -> ChatShapeError {
    ChatShapeError::new(ChatShapeIssue::ContentInvalid)
        .with_field("content", true, false)
        .with_content(issue)
}

/// Presence, null and string facts for one JSON member. A non-null, non-string
/// value reports `present = true`, `null = false`, `string = None`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ChatValueFacts {
    pub present: bool,
    pub null: bool,
    pub string: Option<String>,
}

impl ChatValueFacts {
    pub fn non_empty(&self) -> bool {
        self.string
            .as_deref()
            .is_some_and(|value| !value.is_empty())
    }

    pub fn present_non_null(&self) -> bool {
        self.present && !self.null
    }
}

/// All reasoning-like members present on one normalized container. The list
/// includes the canonical member, the alternate member, and the configured
/// member when it is distinct, whether or not each is present.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChatReasoningFacts {
    pub configured_field: String,
    pub fields: Vec<ChatReasoningFieldFacts>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChatReasoningFieldFacts {
    pub name: String,
    pub configured: bool,
    pub facts: ChatValueFacts,
}

impl ChatReasoningFacts {
    pub fn configured(&self) -> Option<&ChatValueFacts> {
        self.fields
            .iter()
            .find(|field| field.configured)
            .map(|field| &field.facts)
    }

    pub fn named(&self, name: &str) -> Option<&ChatValueFacts> {
        self.fields
            .iter()
            .find(|field| field.name == name)
            .map(|field| &field.facts)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ChatFinishClass {
    Stop,
    Length,
    ToolCalls,
    ContentFilter,
    FunctionCall,
    Other,
}

impl ChatFinishClass {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Stop => "stop",
            Self::Length => "length",
            Self::ToolCalls => "tool_calls",
            Self::ContentFilter => "content_filter",
            Self::FunctionCall => "function_call",
            Self::Other => "other",
        }
    }
}

/// One choice's observed finish field. `facts` distinguishes absent, null and
/// string; `class` is the bounded diagnostic class and is absent for an empty
/// string.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ChatFinishFieldFacts {
    pub facts: ChatValueFacts,
    pub class: Option<ChatFinishClass>,
}

/// One valid finish observation. The raw value is retained as an observation
/// only; the fixed `class` is what diagnostics and policy may consume.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChatFinishFacts {
    pub choice: u64,
    pub value: String,
    pub class: Option<ChatFinishClass>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ChatToolCallFacts {
    pub index: Option<u64>,
    pub index_field: ChatValueFacts,
    pub id: ChatValueFacts,
    pub type_field: ChatValueFacts,
    pub function: ChatValueFacts,
    pub name: ChatValueFacts,
    pub arguments: ChatValueFacts,
    pub custom: ChatValueFacts,
    pub custom_input: ChatValueFacts,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ChatToolCallsFacts {
    pub field: ChatValueFacts,
    pub calls: Vec<ChatToolCallFacts>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ChatContainerKind {
    Message,
    Delta,
}

/// Facts read from one choice's message/delta container.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChatChoiceFacts {
    pub index: Option<u64>,
    pub index_field: ChatValueFacts,
    pub container: ChatContainerKind,
    pub role: ChatValueFacts,
    pub content: ChatValueFacts,
    pub refusal: ChatValueFacts,
    pub reasoning: ChatReasoningFacts,
    pub tool_calls: ChatToolCallsFacts,
    pub finish_reason: ChatFinishFieldFacts,
    pub function_call: ChatValueFacts,
    pub audio: ChatValueFacts,
}

/// How one streaming attempt classifies an upstream payload for the answer
/// window. This mirrors `inspectChatAnswer`; the policy decision stays in Go.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum ChatAnswerKind {
    #[default]
    None,
    Text,
    Reasoning,
    Tool,
    Unsupported,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ChatAnswerFacts {
    pub kind: ChatAnswerKind,
    pub text: bool,
    pub branch: Option<u64>,
}

/// Semantic-output facts from the normalized pre-transform payload.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ChatSemanticFacts {
    pub content: bool,
    pub reasoning: bool,
    pub tool: bool,
    pub refusal: bool,
}

impl ChatSemanticFacts {
    pub fn has_output(self) -> bool {
        self.content || self.reasoning || self.tool
    }

    pub fn answer_or_tool(self) -> bool {
        self.content || self.tool || self.refusal
    }
}

/// The exact effective member that carried one text occurrence. The caller can
/// use the container, choice, tool and call positions to address the wire path
/// without re-parsing the envelope.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ChatOccurrenceField {
    Content,
    Refusal,
    ReasoningContent,
    ToolArguments,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ChatOccurrenceKind {
    Text,
    Refusal,
    Thinking,
    ToolArguments,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChatOccurrence {
    pub kind: ChatOccurrenceKind,
    pub field: ChatOccurrenceField,
    /// The exact JSON member name. For reasoning this is the effective local
    /// member after normalization and mapping.
    pub field_name: String,
    pub container: ChatContainerKind,
    pub choice: u64,
    /// The wire tool-call index, when the source carried one.
    pub tool: Option<u64>,
    /// The zero-based position of the tool call in the `tool_calls` array.
    pub call: Option<usize>,
    pub value: String,
}

/// One added observation about the declared model. Missing, null and empty are
/// absent; a non-string or invalid declaration is `Invalid` and retains no value.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub enum ChatModelFact {
    #[default]
    Absent,
    Declared(String),
    Invalid,
}

/// Cumulative model observation compatible with `responsemodel.Observation`:
/// the first valid declaration wins, the first different valid declaration is
/// remembered as a conflict, and invalid declarations only set the flag.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ChatModelObservation {
    pub returned: Option<String>,
    pub conflicting: Option<String>,
    pub invalid: bool,
}

impl ChatModelObservation {
    pub fn observe(&mut self, fact: &ChatModelFact) {
        match fact {
            ChatModelFact::Absent => {}
            ChatModelFact::Invalid => self.invalid = true,
            ChatModelFact::Declared(model) => {
                if self.returned.is_none() {
                    self.returned = Some(model.clone());
                } else if self.returned.as_deref() != Some(model) && self.conflicting.is_none() {
                    self.conflicting = Some(model.clone());
                }
            }
        }
    }
}

/// Native Chat usage projection. `Invalid` clears every count; `Missing` keeps
/// an explicitly reported reasoning count, as the Go native projection does.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum ChatUsageState {
    #[default]
    Missing,
    Partial,
    Complete,
    Invalid,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ChatUsageFacts {
    pub present: bool,
    pub null: bool,
    pub state: ChatUsageState,
    pub input: Option<u64>,
    pub output: Option<u64>,
    pub cached_read: Option<u64>,
    pub reasoning: Option<u64>,
}

/// Declared top-level error facts. Message text and failure classification stay
/// with the Go policy layer; `status` only recognizes an exact three-digit
/// numeric or quoted string code so the caller has a bounded finite fact.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ChatErrorFacts {
    pub present: bool,
    pub null: bool,
    pub object: bool,
    pub status: Option<u16>,
}

impl ChatErrorFacts {
    pub fn is_upstream_error(&self) -> bool {
        self.present && !self.null
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ChatToolOrderField {
    Id,
    Name,
    Arguments,
    CustomInput,
}

impl ChatToolOrderField {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Id => "id",
            Self::Name => "name",
            Self::Arguments => "arguments",
            Self::CustomInput => "custom_input",
        }
    }
}

/// The two per-frame facts `chatToolFrameOrderTracker` reads: a bounded finish
/// class and the first meaningful tool-delta field. Frame ordinals stay with
/// the caller/tracker.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ChatToolOrderFacts {
    pub finish: Option<ChatFinishClass>,
    pub tool_field: Option<ChatToolOrderField>,
}

/// One diagnostic side. Absent indices/fields mirror the Go `-1` sentinel by
/// being `None`; `complete` is only true after a DONE that did not cross the
/// frame budget.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ChatToolOrderStatus {
    pub anomaly: bool,
    pub complete: bool,
    pub choice_index: Option<u64>,
    pub finish_frame: Option<u64>,
    pub late_frame: Option<u64>,
    pub field: Option<ChatToolOrderField>,
    pub finish_reason: Option<ChatFinishClass>,
}

/// Bounded, passive tool-frame-order tracker over projected facts. It keeps the
/// first late meaningful field per side and retains no names, ids or argument
/// text. A frame over the diagnostic budget stops tracking and never reports a
/// completed side, matching the Go diagnostic.
#[derive(Clone, Debug, Default)]
pub struct ChatToolOrderTracker {
    frame: u64,
    finishes: BTreeMap<u64, (u64, ChatFinishClass)>,
    anomaly: Option<ChatToolOrderStatus>,
    complete: bool,
    budget_exceeded: bool,
}

impl ChatToolOrderTracker {
    /// Observe one non-empty logical data frame. Callers must not call this for
    /// `[DONE]`, comment frames, or blank data fields.
    pub fn observe_frame(&mut self, data_len: usize, facts: &ChatFacts) {
        if self.budget_exceeded {
            return;
        }
        if data_len > CHAT_TOOL_ORDER_FRAME_LIMIT {
            self.budget_exceeded = true;
            return;
        }
        if self.anomaly.is_some() {
            return;
        }
        self.frame = self.frame.saturating_add(1);
        let Some(choice) = facts.choice.as_ref() else {
            return;
        };
        let Some(index) = choice.index else {
            return;
        };
        if let Some((finish_frame, finish_reason)) = self.finishes.get(&index).copied() {
            if finish_frame < self.frame {
                if let Some(field) = facts.tool_order.tool_field {
                    self.anomaly = Some(ChatToolOrderStatus {
                        anomaly: true,
                        complete: false,
                        choice_index: Some(index),
                        finish_frame: Some(finish_frame),
                        late_frame: Some(self.frame),
                        field: Some(field),
                        finish_reason: Some(finish_reason),
                    });
                    return;
                }
            }
        }
        if let Some(reason) = facts.tool_order.finish {
            if self.finishes.len() < CHAT_TOOL_ORDER_MAX_CHOICES
                && !self.finishes.contains_key(&index)
            {
                self.finishes.insert(index, (self.frame, reason));
            }
        }
    }

    /// Observe the genuine DONE marker. A DONE after the diagnostic budget does
    /// not claim complete coverage.
    pub fn observe_done(&mut self) {
        if self.budget_exceeded {
            return;
        }
        self.complete = true;
    }

    pub fn status(&self) -> ChatToolOrderStatus {
        match self.anomaly {
            Some(mut status) => {
                status.complete = self.complete;
                status
            }
            None => ChatToolOrderStatus {
                complete: self.complete,
                ..ChatToolOrderStatus::default()
            },
        }
    }
}

/// Facts extracted from one normalized, shape-validated Chat payload.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ChatFacts {
    pub choice: Option<ChatChoiceFacts>,
    /// A stream frame with zero choices and a non-null usage object.
    pub usage_only: bool,
    pub usage: ChatUsageFacts,
    pub model: ChatModelFact,
    pub error: ChatErrorFacts,
    /// Non-empty logical text occurrences from the effective post-transform
    /// payload, in content/refusal/reasoning/tool-argument order.
    pub occurrences: Vec<ChatOccurrence>,
    pub semantic: ChatSemanticFacts,
    pub answer: ChatAnswerFacts,
    pub finish: Option<ChatFinishFacts>,
    pub tool_order: ChatToolOrderFacts,
}

/// Opaque passthrough versus a minimal replacement JSON data payload.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ChatOutput {
    Unchanged,
    Rewritten(Vec<u8>),
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChatProjection {
    pub facts: ChatFacts,
    pub output: ChatOutput,
}

impl ChatProjection {
    /// The exact data payload to forward: the caller's original buffer when the
    /// projection is opaque, otherwise the replacement payload.
    pub fn data<'a>(&'a self, original: &'a [u8]) -> &'a [u8] {
        match &self.output {
            ChatOutput::Unchanged => original,
            ChatOutput::Rewritten(data) => data,
        }
    }

    pub fn rewritten(&self) -> Option<&[u8]> {
        match &self.output {
            ChatOutput::Unchanged => None,
            ChatOutput::Rewritten(data) => Some(data),
        }
    }
}

/// One same-wire Chat response projector. A streaming handle owns the
/// cross-frame tool identity state; a non-stream handle validates one body.
pub struct ChatResponseCodec {
    stream: bool,
    reasoning_field: String,
    tool_identity: ChatToolIdentityState,
}

impl ChatResponseCodec {
    /// `configured_reasoning_field` is the upstream reasoning member the relay
    /// would map to `reasoning_content`; an empty value means the canonical
    /// `reasoning_content` member.
    pub fn new(stream: bool, configured_reasoning_field: &str) -> Self {
        let reasoning_field = if configured_reasoning_field.is_empty() {
            LOCAL_REASONING_FIELD.to_string()
        } else {
            configured_reasoning_field.to_string()
        };
        Self {
            stream,
            reasoning_field,
            tool_identity: ChatToolIdentityState::default(),
        }
    }

    pub fn stream(&self) -> bool {
        self.stream
    }

    pub fn reasoning_field(&self) -> &str {
        &self.reasoning_field
    }

    pub fn project(&mut self, data: &[u8]) -> Result<ChatProjection, ChatCodecError> {
        let limit = if self.stream {
            CHAT_STREAM_DATA_LIMIT
        } else {
            CHAT_BODY_LIMIT
        };
        self.project_with_limit(data, limit)
    }

    fn project_with_limit(
        &mut self,
        data: &[u8],
        limit: usize,
    ) -> Result<ChatProjection, ChatCodecError> {
        if data.len() > limit {
            return Err(ChatCodecError::TooLarge);
        }
        let text = std::str::from_utf8(data).map_err(|_| shape(ChatShapeIssue::InvalidUtf8))?;
        match scan_json(data) {
            Ok(()) => {}
            Err(ChatJsonScanError::DuplicateKey) => {
                return Err(shape(ChatShapeIssue::DuplicateKey).into())
            }
            Err(ChatJsonScanError::TooDeep) => {
                return Err(shape(ChatShapeIssue::JsonDepthExceeded).into())
            }
            Err(ChatJsonScanError::Invalid | ChatJsonScanError::TooLarge) => {
                return Err(shape(ChatShapeIssue::InvalidJson).into())
            }
        }
        if !text.trim_start().starts_with('{') {
            return Err(shape(ChatShapeIssue::TopNotObject).into());
        }
        let unicode_valid = valid_unicode(data);
        let mut top = parse_object(text).ok_or_else(|| shape(ChatShapeIssue::InvalidJson))?;
        let error = read_error(&top);
        if error.is_upstream_error() {
            return Ok(ChatProjection {
                facts: ChatFacts {
                    error,
                    ..ChatFacts::default()
                },
                output: ChatOutput::Unchanged,
            });
        }

        let normalized =
            normalize_content_parts(&mut top, self.stream, &self.reasoning_field, unicode_valid)?;
        // The legacy relay applies the non-stream bound to the normalized body
        // before shape validation, and the per-frame bound to the normalized
        // frame. The projection owns the data payload, so it repeats the same
        // stage bound on the payload.
        let normalized_bytes = if normalized {
            let bytes = top.to_bytes(false);
            if bytes.len() > limit {
                return Err(ChatCodecError::TooLarge);
            }
            Some(bytes)
        } else {
            None
        };
        let outcome = validate_shape(
            &top,
            self.stream,
            &self.reasoning_field,
            &mut self.tool_identity,
        )?;

        let tool_semantic = tool_semantic_output(&top, self.stream, normalized);
        let semantic = semantic_facts(
            outcome.choice.as_ref(),
            &self.reasoning_field,
            tool_semantic,
        );
        let answer = answer_facts(outcome.choice.as_ref(), &self.reasoning_field);
        let finish = outcome.choice.as_ref().and_then(|choice| {
            choice
                .finish_reason
                .facts
                .string
                .as_ref()
                .map(|value| ChatFinishFacts {
                    choice: choice.index.unwrap_or(0),
                    value: value.clone(),
                    class: finish_class(value),
                })
        });
        let tool_order = tool_order_facts(self.stream, outcome.choice.as_ref());
        let usage = read_usage(&top, unicode_valid);
        let model = read_model(&top);

        let mapped = apply_reasoning_mapping(&mut top, self.stream, &self.reasoning_field)?;
        let occurrences = read_occurrences(&top, self.stream);

        let facts = ChatFacts {
            choice: outcome.choice,
            usage_only: outcome.usage_only,
            usage,
            model,
            error,
            occurrences,
            semantic,
            answer,
            finish,
            tool_order,
        };

        if !normalized && !mapped {
            return Ok(ChatProjection {
                facts,
                output: ChatOutput::Unchanged,
            });
        }
        // The legacy transform re-encodes with the default Go encoder, so a
        // reasoning mapping applies HTML escaping at that stage. The bound
        // after that stage is checked only when normalization also ran.
        let bytes = if mapped {
            let bytes = top.to_bytes(true);
            if normalized && bytes.len() > limit {
                return Err(ChatCodecError::TooLarge);
            }
            bytes
        } else {
            normalized_bytes.expect("a rewrite without mapping is a normalization")
        };
        let output = if bytes == data {
            ChatOutput::Unchanged
        } else {
            ChatOutput::Rewritten(bytes)
        };
        Ok(ChatProjection { facts, output })
    }
}

/// One bounded diagnostic tool identity state. Only the first non-empty name and
/// the first present id per wire index are retained; a changed value is rejected.
#[derive(Default)]
struct ChatToolIdentityState {
    tools: BTreeMap<u64, ChatToolIdentity>,
    bytes: usize,
}

#[derive(Default)]
struct ChatToolIdentity {
    id: Option<String>,
    name: Option<String>,
}

enum ChatToolIdentityOutcome {
    Ok,
    IdConflict,
    NameConflict,
    Budget,
}

impl ChatToolIdentityState {
    fn observe(
        &mut self,
        index: u64,
        id: Option<&str>,
        name: Option<&str>,
    ) -> ChatToolIdentityOutcome {
        if id.is_none() && name.is_none() {
            return ChatToolIdentityOutcome::Ok;
        }
        let current = self.tools.get(&index);
        let mut updated = ChatToolIdentity {
            id: current.and_then(|tool| tool.id.clone()),
            name: current.and_then(|tool| tool.name.clone()),
        };
        let mut added = if current.is_some() {
            0
        } else {
            CHAT_TOOL_IDENTITY_ENTRY_BYTES
        };
        if let Some(id) = id {
            match current.and_then(|tool| tool.id.as_deref()) {
                Some(existing) if existing != id => return ChatToolIdentityOutcome::IdConflict,
                Some(_) => {}
                None => {
                    added = added.saturating_add(id.len());
                    updated.id = Some(id.to_string());
                }
            }
        }
        if let Some(name) = name {
            match current.and_then(|tool| tool.name.as_deref()) {
                Some(existing) if existing != name => return ChatToolIdentityOutcome::NameConflict,
                Some(_) => {}
                None => {
                    added = added.saturating_add(name.len());
                    updated.name = Some(name.to_string());
                }
            }
        }
        if self.bytes.saturating_add(added) > CHAT_TOOL_IDENTITY_LIMIT {
            return ChatToolIdentityOutcome::Budget;
        }
        self.bytes = self.bytes.saturating_add(added);
        self.tools.insert(index, updated);
        ChatToolIdentityOutcome::Ok
    }
}

const CHAT_TOOL_IDENTITY_ENTRY_BYTES: usize = 64;

struct ShapeOutcome {
    choice: Option<ChatChoiceFacts>,
    usage_only: bool,
}

fn validate_shape(
    top: &RawObject,
    stream: bool,
    configured_reasoning: &str,
    identity: &mut ChatToolIdentityState,
) -> Result<ShapeOutcome, ChatShapeError> {
    let Some(choices_raw) = top.get("choices") else {
        return Err(shape(ChatShapeIssue::ChoicesInvalid).with_field("choices", false, false));
    };
    let choices_field = value_facts(Some(choices_raw));
    if choices_field.null {
        return Err(shape(ChatShapeIssue::ChoicesInvalid).with_field("choices", true, true));
    }
    let Some(choices) = parse_array(choices_raw.get()) else {
        return Err(shape(ChatShapeIssue::ChoicesInvalid).with_field("choices", true, false));
    };
    if stream && choices.is_empty() {
        let usage_raw = top.get("usage");
        let usage = usage_raw.and_then(|raw| {
            if is_null_raw(raw) {
                None
            } else {
                parse_object(raw.get())
            }
        });
        if usage.is_none() {
            return Err(shape(ChatShapeIssue::UsageInvalid).with_field(
                "usage",
                usage_raw.is_some(),
                usage_raw.map(is_null_raw).unwrap_or(false),
            ));
        }
        return Ok(ShapeOutcome {
            choice: None,
            usage_only: true,
        });
    }
    if choices.len() != 1 {
        return Err(shape(ChatShapeIssue::ChoicesCount).with_field("choices", true, false));
    }
    let Some(choice) = parse_object(choices[0].get()) else {
        return Err(shape(ChatShapeIssue::ChoiceInvalid));
    };
    let index_raw = choice.get("index");
    let index = index_raw.and_then(nonnegative_int);
    if index != Some(0) {
        return Err(shape(ChatShapeIssue::ChoiceIndexInvalid).with_field(
            "index",
            index_raw.is_some(),
            index_raw.map(is_null_raw).unwrap_or(false),
        ));
    }

    let container_name = if stream { "delta" } else { "message" };
    let container_raw = choice.get(container_name);
    let Some(container) = container_raw.and_then(|raw| {
        if is_null_raw(raw) {
            None
        } else {
            parse_object(raw.get())
        }
    }) else {
        return Err(shape(ChatShapeIssue::ContainerInvalid)
            .with_field(
                container_name,
                container_raw.is_some(),
                container_raw.map(is_null_raw).unwrap_or(false),
            )
            .at_choice(0));
    };

    let finish_raw = choice.get("finish_reason");
    let finish = value_facts(finish_raw);
    let finish_invalid = if stream {
        finish.present && !finish.null && finish.string.is_none()
    } else {
        finish.string.is_none()
    };
    if finish_invalid {
        return Err(shape(ChatShapeIssue::FinishReasonInvalid)
            .with_field(
                "finish_reason",
                finish_raw.is_some(),
                finish_raw.map(is_null_raw).unwrap_or(false),
            )
            .at_choice(0));
    }

    let role_raw = container.get("role");
    let role = value_facts(role_raw);
    if role.present {
        let allowed_null = stream && role.null;
        if !allowed_null && role.string.as_deref() != Some("assistant") {
            return Err(shape(ChatShapeIssue::RoleInvalid)
                .with_field("role", true, role.null)
                .at_choice(0));
        }
    } else if !stream {
        return Err(shape(ChatShapeIssue::RoleMissing)
            .with_field("role", false, false)
            .at_choice(0));
    }

    let content_raw = container.get("content");
    let content = value_facts(content_raw);
    if content.present {
        if !content.null && content.string.is_none() {
            return Err(shape(ChatShapeIssue::ContentInvalid)
                .with_field("content", true, false)
                .at_choice(0));
        }
    } else if !stream {
        return Err(shape(ChatShapeIssue::ContentMissing)
            .with_field("content", false, false)
            .at_choice(0));
    }

    let tool_calls = read_tool_calls(
        &container,
        stream,
        0,
        if stream { Some(identity) } else { None },
    )?;
    let reasoning = read_reasoning(&container, configured_reasoning);
    let finish_class = finish.string.as_deref().and_then(finish_class);

    Ok(ShapeOutcome {
        choice: Some(ChatChoiceFacts {
            index: Some(0),
            index_field: value_facts(index_raw),
            container: if stream {
                ChatContainerKind::Delta
            } else {
                ChatContainerKind::Message
            },
            role,
            content,
            refusal: value_facts(container.get("refusal")),
            reasoning,
            tool_calls,
            finish_reason: ChatFinishFieldFacts {
                facts: finish,
                class: finish_class,
            },
            function_call: value_facts(container.get("function_call")),
            audio: value_facts(container.get("audio")),
        }),
        usage_only: false,
    })
}

fn read_reasoning(container: &RawObject, configured: &str) -> ChatReasoningFacts {
    let mut names = vec![LOCAL_REASONING_FIELD, ALTERNATE_REASONING_FIELD];
    if configured != LOCAL_REASONING_FIELD && configured != ALTERNATE_REASONING_FIELD {
        names.push(configured);
    }
    ChatReasoningFacts {
        configured_field: configured.to_string(),
        fields: names
            .into_iter()
            .map(|name| ChatReasoningFieldFacts {
                name: name.to_string(),
                configured: name == configured,
                facts: value_facts(container.get(name)),
            })
            .collect(),
    }
}

fn read_tool_calls(
    container: &RawObject,
    stream: bool,
    choice_index: u64,
    mut identity: Option<&mut ChatToolIdentityState>,
) -> Result<ChatToolCallsFacts, ChatShapeError> {
    let field = value_facts(container.get("tool_calls"));
    let Some(raw_calls) = container.get("tool_calls") else {
        return Ok(ChatToolCallsFacts {
            field,
            calls: Vec::new(),
        });
    };
    if is_null_raw(raw_calls) {
        return Ok(ChatToolCallsFacts {
            field,
            calls: Vec::new(),
        });
    }
    let Some(calls) = parse_array(raw_calls.get()) else {
        return Err(shape(ChatShapeIssue::ToolCallsInvalid)
            .with_field("tool_calls", true, false)
            .at_choice(choice_index));
    };
    let mut facts = Vec::with_capacity(calls.len());
    for raw_call in &calls {
        let Some(call) = parse_object(raw_call.get()) else {
            return Err(shape(ChatShapeIssue::ToolCallInvalid).at_choice(choice_index));
        };
        let index_raw = call.get("index");
        let mut tool_index = index_raw.and_then(nonnegative_int);
        if stream {
            let Some(index) = tool_index else {
                return Err(shape(ChatShapeIssue::ToolIndexInvalid)
                    .with_field(
                        "index",
                        index_raw.is_some(),
                        index_raw.map(is_null_raw).unwrap_or(false),
                    )
                    .at_choice(choice_index));
            };
            tool_index = Some(index);
        }

        let mut id_value = None;
        let mut type_facts = ChatValueFacts::default();
        for name in ["id", "type"] {
            let raw = call.get(name);
            let value = value_facts(raw);
            if name == "type" {
                type_facts = value.clone();
            }
            if stream && (!value.present || value.null) {
                continue;
            }
            let Some(text) = value.string else {
                return Err(shape(ChatShapeIssue::ToolFieldInvalid)
                    .with_field(name, value.present, value.null)
                    .at_choice(choice_index)
                    .at_tool(tool_index.unwrap_or(0)));
            };
            if name == "id" {
                id_value = Some(text);
            } else if text != "function" {
                return Err(shape(ChatShapeIssue::ToolTypeInvalid)
                    .with_field("type", true, false)
                    .at_choice(choice_index)
                    .at_tool(tool_index.unwrap_or(0)));
            }
        }

        let function_raw = call.get("function");
        let function_facts = value_facts(function_raw);
        let mut name_value = None;
        let mut name_facts = ChatValueFacts::default();
        let mut arguments_facts = ChatValueFacts::default();
        let function_skipped =
            stream && (function_raw.is_none() || function_raw.map(is_null_raw).unwrap_or(false));
        if !function_skipped {
            let Some(function) = function_raw.and_then(|raw| {
                if is_null_raw(raw) {
                    None
                } else {
                    parse_object(raw.get())
                }
            }) else {
                return Err(shape(ChatShapeIssue::ToolFunctionInvalid)
                    .with_field(
                        "function",
                        function_raw.is_some(),
                        function_raw.map(is_null_raw).unwrap_or(false),
                    )
                    .at_choice(choice_index)
                    .at_tool(tool_index.unwrap_or(0)));
            };
            for name in ["name", "arguments"] {
                let raw = function.get(name);
                let value = value_facts(raw);
                match name {
                    "name" => name_facts = value.clone(),
                    _ => arguments_facts = value.clone(),
                }
                if stream && (!value.present || value.null) {
                    continue;
                }
                let Some(text) = value.string else {
                    return Err(shape(ChatShapeIssue::ToolFunctionFieldInvalid)
                        .with_field(name, value.present, value.null)
                        .at_choice(choice_index)
                        .at_tool(tool_index.unwrap_or(0)));
                };
                if name == "name" && !text.is_empty() {
                    name_value = Some(text);
                }
            }
        }

        if let (Some(state), Some(index)) = (identity.as_deref_mut(), tool_index) {
            let outcome = state.observe(index, id_value.as_deref(), name_value.as_deref());
            match outcome {
                ChatToolIdentityOutcome::Ok => {}
                ChatToolIdentityOutcome::IdConflict => {
                    return Err(shape(ChatShapeIssue::ToolIdentityIdConflict)
                        .with_field("id", true, false)
                        .at_choice(choice_index)
                        .at_tool(index))
                }
                ChatToolIdentityOutcome::NameConflict => {
                    return Err(shape(ChatShapeIssue::ToolIdentityNameConflict)
                        .with_field("name", true, false)
                        .at_choice(choice_index)
                        .at_tool(index))
                }
                ChatToolIdentityOutcome::Budget => {
                    return Err(shape(ChatShapeIssue::ToolIdentityBudget)
                        .at_choice(choice_index)
                        .at_tool(index))
                }
            }
        }

        let custom_raw = call.get("custom");
        let custom_facts = value_facts(custom_raw);
        let custom_input = parse_object(
            custom_raw
                .filter(|raw| !is_null_raw(raw))
                .map(RawValue::get)
                .unwrap_or("null"),
        )
        .map(|custom| value_facts(custom.get("input")))
        .unwrap_or_default();

        facts.push(ChatToolCallFacts {
            index: tool_index,
            index_field: value_facts(index_raw),
            id: value_facts(call.get("id")),
            type_field: type_facts,
            function: function_facts,
            name: name_facts,
            arguments: arguments_facts,
            custom: custom_facts,
            custom_input,
        });
    }
    Ok(ChatToolCallsFacts {
        field,
        calls: facts,
    })
}

fn semantic_facts(
    choice: Option<&ChatChoiceFacts>,
    configured_reasoning: &str,
    tool: bool,
) -> ChatSemanticFacts {
    let Some(choice) = choice else {
        return ChatSemanticFacts {
            tool,
            ..ChatSemanticFacts::default()
        };
    };
    let reasoning = choice
        .reasoning
        .named(configured_reasoning)
        .is_some_and(ChatValueFacts::non_empty);
    ChatSemanticFacts {
        content: choice.content.non_empty(),
        reasoning,
        tool,
        refusal: choice.refusal.non_empty(),
    }
}

/// Go's legacy `toolSemanticOutput` decodes struct members case-insensitively,
/// in order, and rejects a decode on the first type error. Shape validation and
/// privacy keep their exact lookups; the choice container is also an exact map
/// lookup here.
fn tool_semantic_output(top: &RawObject, stream: bool, normalized: bool) -> bool {
    let container = if stream { "delta" } else { "message" };
    let Some(choices) = decode_go_slice(top, "choices", normalized, |slot, raw, key| {
        if is_null_raw(raw) {
            *slot = None;
        } else if let Some(value) = parse_object(raw.get())?.remove(container) {
            // Go re-marshals only the exact choices' container as a map.
            *slot = Some((value, normalized && key == "choices"));
        }
        Some(())
    }) else {
        return false;
    };
    choices
        .into_iter()
        .flatten()
        .any(|(raw, sorted)| tool_semantic_choice(&raw, sorted) == Some(true))
}

fn tool_semantic_choice(raw: &RawValue, sorted: bool) -> Option<bool> {
    let container = parse_object(raw.get())?;
    let calls = decode_go_slice(&container, "tool_calls", sorted, |slot, raw, _| {
        merge_tool_call(slot, raw)
    })?;
    Some(calls.into_iter().any(|(name, arguments)| name || arguments))
}

fn merge_tool_call(fields: &mut (bool, bool), raw: &RawValue) -> Option<()> {
    if is_null_raw(raw) {
        return Some(()); // Null does not overwrite a Go struct slice element.
    }
    for (key, raw) in parse_object(raw.get())?.0 {
        if !json_name_eq(&key, "function") {
            continue;
        }
        if is_null_raw(&raw) {
            *fields = (false, false); // Null clears the function pointer.
            continue;
        }
        // A function object merges into the existing pointee. Its RawMessage
        // fields replace only the members present, even with null or non-strings.
        for (key, value) in parse_object(raw.get())?.0 {
            if json_name_eq(&key, "name") {
                fields.0 = non_empty_string(&value);
            } else if json_name_eq(&key, "arguments") {
                fields.1 = non_empty_string(&value);
            }
        }
    }
    Some(())
}

/// Non-empty Go slice members decode into the same backing slots. A shorter
/// array only changes the visible length; null and empty arrays reset the slots.
fn decode_go_slice<T: Default>(
    object: &RawObject,
    name: &str,
    sorted: bool,
    mut merge: impl FnMut(&mut T, &RawValue, &str) -> Option<()>,
) -> Option<Vec<T>> {
    let mut members: Vec<_> = object
        .0
        .iter()
        .filter(|(key, _)| json_name_eq(key, name))
        .collect();
    if sorted {
        // Go's normalizer orders re-marshaled maps by key; raw values stay ordered.
        members.sort_unstable_by(|(left, _), (right, _)| left.cmp(right));
    }
    let mut slots = Vec::new();
    let mut used = 0;
    for (key, raw) in members {
        if is_null_raw(raw) {
            slots.clear();
            used = 0;
            continue;
        }
        let entries: Vec<&RawValue> = serde_json::from_str(raw.get()).ok()?;
        used = entries.len();
        if used == 0 {
            slots.clear();
        }
        slots.resize_with(slots.len().max(used), T::default);
        for (slot, entry) in slots.iter_mut().zip(entries) {
            merge(slot, entry, key)?;
        }
    }
    slots.truncate(used);
    Some(slots)
}

fn non_empty_string(raw: &RawValue) -> bool {
    string_of(raw).is_some_and(|value| !value.is_empty())
}

/// The Go struct decoder's field-name fold, restricted to the ASCII tag names
/// used above. Unicode simple-fold orbits that include an ASCII letter are the
/// Kelvin sign and the long s.
fn json_name_eq(value: &str, name: &str) -> bool {
    let mut characters = value.chars();
    for expected in name.chars() {
        let Some(character) = characters.next() else {
            return false;
        };
        let matches = character.eq_ignore_ascii_case(&expected)
            || (expected == 'k' && character == '\u{212a}')
            || (expected == 's' && character == '\u{17f}');
        if !matches {
            return false;
        }
    }
    characters.next().is_none()
}

fn answer_facts(choice: Option<&ChatChoiceFacts>, configured_reasoning: &str) -> ChatAnswerFacts {
    let Some(choice) = choice else {
        return ChatAnswerFacts::default();
    };
    let text = choice.content.non_empty() || choice.refusal.non_empty();
    let reasoning = choice
        .reasoning
        .named(configured_reasoning)
        .is_some_and(ChatValueFacts::non_empty);
    let kind = if choice.audio.present_non_null() {
        ChatAnswerKind::Unsupported
    } else if choice.function_call.present_non_null()
        || (choice.tool_calls.field.present_non_null() && !choice.tool_calls.calls.is_empty())
    {
        ChatAnswerKind::Tool
    } else if text {
        ChatAnswerKind::Text
    } else if reasoning {
        ChatAnswerKind::Reasoning
    } else {
        ChatAnswerKind::None
    };
    ChatAnswerFacts {
        kind,
        text,
        branch: choice.index,
    }
}

fn tool_order_facts(stream: bool, choice: Option<&ChatChoiceFacts>) -> ChatToolOrderFacts {
    if !stream {
        return ChatToolOrderFacts::default();
    }
    let Some(choice) = choice else {
        return ChatToolOrderFacts::default();
    };
    let mut tool_field = None;
    for call in &choice.tool_calls.calls {
        if call.id.non_empty() {
            tool_field = Some(ChatToolOrderField::Id);
            break;
        }
        if call.name.non_empty() {
            tool_field = Some(ChatToolOrderField::Name);
            break;
        }
        if call.arguments.non_empty() {
            tool_field = Some(ChatToolOrderField::Arguments);
            break;
        }
        if call.custom_input.non_empty() {
            tool_field = Some(ChatToolOrderField::CustomInput);
            break;
        }
    }
    ChatToolOrderFacts {
        finish: choice.finish_reason.class,
        tool_field,
    }
}

fn read_occurrences(top: &RawObject, stream: bool) -> Vec<ChatOccurrence> {
    let container_name = if stream { "delta" } else { "message" };
    let Some(choices) = top.get("choices").and_then(|raw| parse_array(raw.get())) else {
        return Vec::new();
    };
    let Some(choice_raw) = choices.first() else {
        return Vec::new();
    };
    let Some(choice) = parse_object(choice_raw.get()) else {
        return Vec::new();
    };
    let Some(index) = choice.get("index").and_then(nonnegative_int) else {
        return Vec::new();
    };
    let Some(container) = choice
        .get(container_name)
        .and_then(|raw| parse_object(raw.get()))
    else {
        return Vec::new();
    };
    let kind = if stream {
        ChatContainerKind::Delta
    } else {
        ChatContainerKind::Message
    };
    let mut occurrences = Vec::new();
    let content = value_facts(container.get("content"));
    if let Some(value) = content.string.filter(|value| !value.is_empty()) {
        occurrences.push(ChatOccurrence {
            kind: ChatOccurrenceKind::Text,
            field: ChatOccurrenceField::Content,
            field_name: "content".to_string(),
            container: kind,
            choice: index,
            tool: None,
            call: None,
            value,
        });
    }
    let refusal = value_facts(container.get("refusal"));
    if let Some(value) = refusal.string.filter(|value| !value.is_empty()) {
        occurrences.push(ChatOccurrence {
            kind: ChatOccurrenceKind::Refusal,
            field: ChatOccurrenceField::Refusal,
            field_name: "refusal".to_string(),
            container: kind,
            choice: index,
            tool: None,
            call: None,
            value,
        });
    }
    let reasoning = value_facts(container.get(LOCAL_REASONING_FIELD));
    if let Some(value) = reasoning.string.filter(|value| !value.is_empty()) {
        occurrences.push(ChatOccurrence {
            kind: ChatOccurrenceKind::Thinking,
            field: ChatOccurrenceField::ReasoningContent,
            field_name: LOCAL_REASONING_FIELD.to_string(),
            container: kind,
            choice: index,
            tool: None,
            call: None,
            value,
        });
    }
    let calls = container
        .get("tool_calls")
        .filter(|raw| !is_null_raw(raw))
        .and_then(|raw| parse_array(raw.get()))
        .unwrap_or_default();
    for (position, raw_call) in calls.iter().enumerate() {
        let Some(call) = parse_object(raw_call.get()) else {
            continue;
        };
        let Some(function) = call.get("function").and_then(|raw| parse_object(raw.get())) else {
            continue;
        };
        let arguments = value_facts(function.get("arguments"));
        if let Some(value) = arguments.string.filter(|value| !value.is_empty()) {
            occurrences.push(ChatOccurrence {
                kind: ChatOccurrenceKind::ToolArguments,
                field: ChatOccurrenceField::ToolArguments,
                field_name: "arguments".to_string(),
                container: kind,
                choice: index,
                tool: call.get("index").and_then(nonnegative_int),
                call: Some(position),
                value,
            });
        }
    }
    occurrences
}

fn normalize_content_parts(
    top: &mut RawObject,
    stream: bool,
    reasoning_field: &str,
    unicode_valid: bool,
) -> Result<bool, ChatCodecError> {
    // The legacy preflight leaves a document with an unpaired escape untouched;
    // the shape validator then owns the classification.
    if !unicode_valid {
        return Ok(false);
    }
    let Some(choices_raw) = top.get("choices") else {
        return Ok(false);
    };
    let Some(mut choices) = parse_array(choices_raw.get()) else {
        return Ok(false);
    };
    if choices.len() != 1 {
        return Ok(false);
    }
    let Some(mut choice) = parse_object(choices[0].get()) else {
        return Ok(false);
    };
    let container_name = if stream { "delta" } else { "message" };
    let Some(mut container) = choice
        .get(container_name)
        .and_then(|raw| parse_object(raw.get()))
    else {
        return Ok(false);
    };
    let Some(content_raw) = container.get("content") else {
        return Ok(false);
    };
    if !content_raw.get().trim_start().starts_with('[') {
        return Ok(false);
    }
    let (text, thinking) = decode_content_parts(content_raw).map_err(content_shape)?;

    if !text.is_empty() || !stream {
        container.set("content", raw_string(&text));
    } else {
        container.remove("content");
    }
    normalize_reasoning(&mut container, &thinking, reasoning_field).map_err(content_shape)?;

    choice.set(container_name, raw_from_bytes(container.to_bytes(false)));
    choices[0] = raw_from_bytes(choice.to_bytes(false));
    top.set("choices", raw_from_bytes(raw_array_bytes(&choices, false)));
    Ok(true)
}

fn decode_content_parts(raw: &RawValue) -> Result<(String, String), ChatContentIssue> {
    let parts = parse_array(raw.get()).ok_or(ChatContentIssue::NotArray)?;
    let mut text = String::new();
    let mut thinking = String::new();
    for raw_part in &parts {
        let part = parse_object(raw_part.get()).ok_or(ChatContentIssue::PartNotObject)?;
        let type_raw = part.get("type");
        let kind = match type_raw {
            Some(raw) if !is_null_raw(raw) => {
                string_of(raw).ok_or(ChatContentIssue::PartTypeInvalid)?
            }
            _ => return Err(ChatContentIssue::PartTypeMissing),
        };
        match kind.as_str() {
            "text" => {
                if has_unexpected_fields(&part, &["type", "text", "annotations"]) {
                    return Err(ChatContentIssue::UnsupportedPartField);
                }
                if let Some(annotations) = part.get("annotations") {
                    if !is_null_raw(annotations) {
                        let items = parse_array(annotations.get())
                            .ok_or(ChatContentIssue::AnnotationsUnsupported)?;
                        if !items.is_empty() {
                            return Err(ChatContentIssue::AnnotationsUnsupported);
                        }
                    }
                }
                let Some(value) = part.get("text").and_then(string_of) else {
                    return Err(
                        if part.get("text").is_none()
                            || part.get("text").map(is_null_raw).unwrap_or(false)
                        {
                            ChatContentIssue::TextMissing
                        } else {
                            ChatContentIssue::TextInvalid
                        },
                    );
                };
                text.push_str(&value);
            }
            "thinking" => {
                if has_unexpected_fields(&part, &["type", "thinking", "closed", "signature"]) {
                    return Err(ChatContentIssue::UnsupportedPartField);
                }
                if let Some(closed) = part.get("closed") {
                    if !is_null_raw(closed) && parse_bool(closed).is_none() {
                        return Err(ChatContentIssue::ClosedInvalid);
                    }
                }
                if let Some(signature) = part.get("signature") {
                    if !is_null_raw(signature) && string_of(signature).is_none() {
                        return Err(ChatContentIssue::SignatureInvalid);
                    }
                }
                let Some(raw_thinking) = part.get("thinking") else {
                    return Err(ChatContentIssue::ThinkingMissing);
                };
                if is_null_raw(raw_thinking) {
                    return Err(ChatContentIssue::ThinkingMissing);
                }
                if raw_thinking.get().trim_start().starts_with('"') {
                    thinking.push_str(
                        &string_of(raw_thinking).ok_or(ChatContentIssue::ThinkingInvalid)?,
                    );
                } else {
                    let chunks =
                        parse_array(raw_thinking.get()).ok_or(ChatContentIssue::ThinkingInvalid)?;
                    for raw_chunk in &chunks {
                        let chunk =
                            parse_object(raw_chunk.get()).ok_or(ChatContentIssue::ThinkingChunk)?;
                        if has_unexpected_fields(&chunk, &["type", "text"]) {
                            return Err(ChatContentIssue::UnsupportedPartField);
                        }
                        let chunk_kind = chunk
                            .get("type")
                            .and_then(string_of)
                            .ok_or(ChatContentIssue::ThinkingChunk)?;
                        if chunk_kind != "text" {
                            return Err(ChatContentIssue::ThinkingChunk);
                        }
                        let chunk_text = chunk
                            .get("text")
                            .and_then(string_of)
                            .ok_or(ChatContentIssue::ThinkingChunk)?;
                        thinking.push_str(&chunk_text);
                    }
                }
            }
            "refusal" => return Err(ChatContentIssue::LegacyRefusalPart),
            _ => return Err(ChatContentIssue::UnsupportedPartType),
        }
    }
    Ok((text, thinking))
}

fn normalize_reasoning(
    container: &mut RawObject,
    thinking: &str,
    configured: &str,
) -> Result<(), ChatContentIssue> {
    if configured != LOCAL_REASONING_FIELD
        && container.has(configured)
        && container.has(LOCAL_REASONING_FIELD)
    {
        return Err(ChatContentIssue::TwoReasoningFields);
    }
    let mut candidates = vec![LOCAL_REASONING_FIELD, ALTERNATE_REASONING_FIELD];
    if configured != LOCAL_REASONING_FIELD && configured != ALTERNATE_REASONING_FIELD {
        candidates.push(configured);
    }
    let mut existing = None;
    let mut found = 0usize;
    for name in &candidates {
        let Some(raw) = container.get(name) else {
            continue;
        };
        if is_null_raw(raw) {
            continue;
        }
        found += 1;
        if found > 1 {
            return Err(ChatContentIssue::TwoReasoningFields);
        }
        let text = string_of(raw).ok_or(ChatContentIssue::ReasoningFieldInvalid)?;
        let raw = RawValue::from_string(raw.get().to_string())
            .expect("an observed raw value stays valid JSON");
        existing = Some((raw, text));
    }
    let chosen = match (existing, thinking.is_empty()) {
        (Some((raw, _)), true) => Some(raw),
        (Some((raw, current)), false) => {
            if current.is_empty() {
                Some(raw_string(thinking))
            } else if current == thinking {
                Some(raw)
            } else {
                return Err(ChatContentIssue::ReasoningConflict);
            }
        }
        (None, false) => Some(raw_string(thinking)),
        (None, true) => None,
    };
    if let Some(chosen) = chosen {
        for name in &candidates {
            container.remove(name);
        }
        container.set(configured, chosen);
    }
    Ok(())
}

fn apply_reasoning_mapping(
    top: &mut RawObject,
    stream: bool,
    configured: &str,
) -> Result<bool, ChatCodecError> {
    if configured == LOCAL_REASONING_FIELD {
        return Ok(false);
    }
    let Some(choices_raw) = top.get("choices") else {
        return Ok(false);
    };
    let Some(mut choices) = parse_array(choices_raw.get()) else {
        return Ok(false);
    };
    let container_name = if stream { "delta" } else { "message" };
    let mut changed = false;
    for raw_choice in &mut choices {
        let Some(mut choice) = parse_object(raw_choice.get()) else {
            continue;
        };
        let Some(mut container) = choice
            .get(container_name)
            .and_then(|raw| parse_object(raw.get()))
        else {
            continue;
        };
        if container.get(configured).is_none() {
            continue;
        }
        if container.get(LOCAL_REASONING_FIELD).is_some() {
            return Err(ChatCodecError::ReasoningFieldCollision);
        }
        let value = container
            .remove(configured)
            .expect("the configured reasoning field was just observed");
        container.set(LOCAL_REASONING_FIELD, value);
        choice.set(container_name, raw_from_bytes(container.to_bytes(true)));
        *raw_choice = raw_from_bytes(choice.to_bytes(true));
        changed = true;
    }
    if changed {
        top.set("choices", raw_from_bytes(raw_array_bytes(&choices, true)));
    }
    Ok(changed)
}

fn read_model(top: &RawObject) -> ChatModelFact {
    let Some(raw) = top.get("model") else {
        return ChatModelFact::Absent;
    };
    if is_null_raw(raw) {
        return ChatModelFact::Absent;
    }
    let Some(model) = string_of(raw) else {
        return ChatModelFact::Invalid;
    };
    if model.is_empty() {
        return ChatModelFact::Absent;
    }
    if valid_model(&model) {
        ChatModelFact::Declared(model)
    } else {
        ChatModelFact::Invalid
    }
}

fn valid_model(model: &str) -> bool {
    model.len() <= 256
        && model.trim() == model
        && model.bytes().all(|byte| (0x20..=0x7e).contains(&byte))
}

fn read_error(top: &RawObject) -> ChatErrorFacts {
    let Some(raw) = top.get("error") else {
        return ChatErrorFacts::default();
    };
    let null = is_null_raw(raw);
    let object = if null { None } else { parse_object(raw.get()) };
    let status = object.as_ref().and_then(error_status);
    ChatErrorFacts {
        present: true,
        null,
        object: object.is_some(),
        status,
    }
}

fn error_status(error: &RawObject) -> Option<u16> {
    let code = error.get("code")?;
    if is_null_raw(code) {
        return None;
    }
    let text = code.get().trim();
    let text = if text.len() == 5 && text.starts_with('"') && text.ends_with('"') {
        &text[1..4]
    } else {
        text
    };
    if text.len() != 3 || !text.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    text.parse().ok()
}

fn read_usage(top: &RawObject, unicode_valid: bool) -> ChatUsageFacts {
    if !unicode_valid {
        return ChatUsageFacts {
            state: ChatUsageState::Invalid,
            ..ChatUsageFacts::default()
        };
    }
    let usage_raw = top.get("usage");
    let null = usage_raw.map(is_null_raw).unwrap_or(false);
    if let Some(raw) = usage_raw {
        if is_null_raw(raw) {
            if has_chat_counters(top) {
                return usage_fields(&top.0, true, true);
            }
            return ChatUsageFacts {
                null: true,
                ..ChatUsageFacts::default()
            };
        }
        return match parse_object(raw.get()) {
            Some(usage) => usage_fields(&usage.0, true, null),
            None => ChatUsageFacts {
                present: true,
                null,
                state: ChatUsageState::Invalid,
                ..ChatUsageFacts::default()
            },
        };
    }
    if has_chat_counters(top) {
        return usage_fields(&top.0, true, false);
    }
    ChatUsageFacts::default()
}

fn has_chat_counters(top: &RawObject) -> bool {
    [
        "prompt_tokens",
        "completion_tokens",
        "prompt_cache_hit_tokens",
    ]
    .iter()
    .any(|name| top.get(name).is_some_and(|raw| !is_null_raw(raw)))
}

fn usage_fields(fields: &[(String, Box<RawValue>)], present: bool, null: bool) -> ChatUsageFacts {
    let input = counter_in(fields, &["prompt_tokens"]);
    let output = counter_in(fields, &["completion_tokens"]);
    let nested_cached = counter_in(fields, &["prompt_tokens_details", "cached_tokens"]);
    let legacy_cached = counter_in(fields, &["prompt_cache_hit_tokens"]);
    // The legacy reader validates both cache counters before choosing the
    // primary one, so an invalid fallback invalidates a valid primary.
    let cached = if matches!(nested_cached, Counter::Absent) {
        legacy_cached
    } else {
        nested_cached
    };
    let reasoning = counter_in(fields, &["completion_tokens_details", "reasoning_tokens"]);
    let invalid = input.is_invalid()
        || output.is_invalid()
        || nested_cached.is_invalid()
        || legacy_cached.is_invalid()
        || cached.is_invalid()
        || reasoning.is_invalid();
    if invalid {
        return ChatUsageFacts {
            present,
            null,
            state: ChatUsageState::Invalid,
            ..ChatUsageFacts::default()
        };
    }
    let input = input.value();
    let output = output.value();
    let cached = cached.value();
    let reasoning = reasoning.value();
    if input.is_some() && cached.is_some() && cached > input {
        return ChatUsageFacts {
            present,
            null,
            state: ChatUsageState::Invalid,
            ..ChatUsageFacts::default()
        };
    }
    let known = usize::from(input.is_some())
        + usize::from(cached.is_some())
        + usize::from(output.is_some());
    let state = match known {
        0 => ChatUsageState::Missing,
        3 => ChatUsageState::Complete,
        _ => ChatUsageState::Partial,
    };
    ChatUsageFacts {
        present,
        null,
        state,
        input,
        output,
        cached_read: cached,
        reasoning,
    }
}

#[derive(Clone, Copy)]
enum Counter {
    Absent,
    Invalid,
    Valid(u64),
}

impl Counter {
    fn value(self) -> Option<u64> {
        match self {
            Self::Valid(value) => Some(value),
            _ => None,
        }
    }

    fn is_invalid(self) -> bool {
        matches!(self, Self::Invalid)
    }
}

fn counter_in(fields: &[(String, Box<RawValue>)], path: &[&str]) -> Counter {
    let Some((name, rest)) = path.split_first() else {
        return Counter::Absent;
    };
    let Some(raw) = find_raw(fields, name) else {
        return Counter::Absent;
    };
    if is_null_raw(raw) {
        return Counter::Absent;
    }
    if rest.is_empty() {
        let Some(value) = integral_i64(raw) else {
            return Counter::Invalid;
        };
        return if value >= 0 {
            Counter::Valid(value as u64)
        } else {
            Counter::Invalid
        };
    }
    let Some(object) = parse_object(raw.get()) else {
        return Counter::Invalid;
    };
    counter_in(&object.0, rest)
}

fn finish_class(reason: &str) -> Option<ChatFinishClass> {
    if reason.is_empty() {
        return None;
    }
    Some(match reason {
        "stop" => ChatFinishClass::Stop,
        "length" => ChatFinishClass::Length,
        "tool_calls" => ChatFinishClass::ToolCalls,
        "content_filter" => ChatFinishClass::ContentFilter,
        "function_call" => ChatFinishClass::FunctionCall,
        _ => ChatFinishClass::Other,
    })
}

fn has_unexpected_fields(object: &RawObject, allowed: &[&str]) -> bool {
    object
        .0
        .iter()
        .any(|(name, _)| !allowed.contains(&name.as_str()))
}

/// The legacy strict scanner's aggregate budgets. They stay fixed at the
/// values sized for an 8 MiB document; enlarging the response bound does not
/// enlarge the structural scan.
const CHAT_JSON_MEMBER_BUDGET: usize = (8 << 20) / 4;
const CHAT_JSON_TOKEN_BUDGET: usize = 8 << 20;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum ChatJsonScanError {
    Invalid,
    DuplicateKey,
    TooDeep,
    TooLarge,
}

/// A bounded, allocation-light port of the Go `jsonstrict` scanner. It
/// validates JSON syntax and string escapes in place, detects duplicate decoded
/// object keys at every depth, and enforces the same depth/member/token budgets.
/// Unlike a `Value` parse it does not reject an unpaired UTF-16 escape in a
/// value; the legacy validator does not reject it either. Keys are decoded with
/// the same U+FFFD replacement rule used by Go's duplicate check.
struct ChatJsonScanner<'a> {
    raw: &'a [u8],
    pos: usize,
    members: usize,
    tokens: usize,
    depth_limit: usize,
    member_limit: usize,
    token_limit: usize,
}

impl<'a> ChatJsonScanner<'a> {
    fn scan(raw: &'a [u8]) -> Result<(), ChatJsonScanError> {
        Self::scan_with_limits(
            raw,
            CHAT_JSON_DEPTH_LIMIT,
            CHAT_JSON_MEMBER_BUDGET,
            CHAT_JSON_TOKEN_BUDGET,
        )
    }

    fn scan_with_limits(
        raw: &'a [u8],
        depth_limit: usize,
        member_limit: usize,
        token_limit: usize,
    ) -> Result<(), ChatJsonScanError> {
        let mut scanner = Self {
            raw,
            pos: 0,
            members: 0,
            tokens: 0,
            depth_limit,
            member_limit,
            token_limit,
        };
        scanner.value(1)?;
        scanner.skip_space();
        if scanner.pos < raw.len() {
            return Err(ChatJsonScanError::Invalid);
        }
        Ok(())
    }

    fn value(&mut self, depth: usize) -> Result<(), ChatJsonScanError> {
        self.begin_token()?;
        self.container(depth)
    }

    fn member_value(&mut self, depth: usize) -> Result<(), ChatJsonScanError> {
        self.begin_token()?;
        if self.raw.get(self.pos) != Some(&b':') {
            return Err(ChatJsonScanError::Invalid);
        }
        self.pos += 1;
        self.skip_space();
        if self.pos >= self.raw.len() {
            return Err(ChatJsonScanError::Invalid);
        }
        self.container(depth)
    }

    fn begin_token(&mut self) -> Result<(), ChatJsonScanError> {
        self.tokens = self.tokens.saturating_add(1);
        if self.tokens > self.token_limit {
            return Err(ChatJsonScanError::TooLarge);
        }
        self.skip_space();
        if self.pos >= self.raw.len() {
            return Err(ChatJsonScanError::Invalid);
        }
        Ok(())
    }

    fn skip_space(&mut self) {
        while let Some(byte) = self.raw.get(self.pos) {
            match byte {
                b' ' | b'\t' | b'\n' | b'\r' => self.pos += 1,
                _ => return,
            }
        }
    }

    fn more(&mut self) -> bool {
        self.skip_space();
        matches!(self.raw.get(self.pos), Some(byte) if *byte != b'}' && *byte != b']')
    }

    fn container(&mut self, depth: usize) -> Result<(), ChatJsonScanError> {
        let Some(byte) = self.raw.get(self.pos).copied() else {
            return Err(ChatJsonScanError::Invalid);
        };
        match byte {
            b'{' => {
                self.pos += 1;
                if depth > self.depth_limit {
                    return Err(ChatJsonScanError::TooDeep);
                }
                self.object(depth)
            }
            b'[' => {
                self.pos += 1;
                if depth > self.depth_limit {
                    return Err(ChatJsonScanError::TooDeep);
                }
                self.array(depth)
            }
            b'"' => {
                self.scan_string()?;
                Ok(())
            }
            b't' => self.literal(b"true"),
            b'f' => self.literal(b"false"),
            b'n' => self.literal(b"null"),
            b'-' => self.number(),
            byte if byte.is_ascii_digit() => self.number(),
            _ => Err(ChatJsonScanError::Invalid),
        }
    }

    fn object(&mut self, depth: usize) -> Result<(), ChatJsonScanError> {
        let mut seen = HashSet::new();
        let mut first = true;
        while self.more() {
            self.begin_token()?;
            if !first {
                if self.raw.get(self.pos) != Some(&b',') {
                    return Err(ChatJsonScanError::Invalid);
                }
                self.pos += 1;
                self.skip_space();
                if self.pos >= self.raw.len() {
                    return Err(ChatJsonScanError::Invalid);
                }
            }
            let key = self.key()?;
            self.members = self.members.saturating_add(1);
            if self.members > self.member_limit {
                return Err(ChatJsonScanError::TooLarge);
            }
            if !seen.insert(key) {
                return Err(ChatJsonScanError::DuplicateKey);
            }
            self.member_value(depth + 1)?;
            first = false;
        }
        self.begin_token()?;
        if self.raw.get(self.pos) != Some(&b'}') {
            return Err(ChatJsonScanError::Invalid);
        }
        self.pos += 1;
        Ok(())
    }

    fn array(&mut self, depth: usize) -> Result<(), ChatJsonScanError> {
        let mut first = true;
        while self.more() {
            self.begin_token()?;
            if !first {
                if self.raw.get(self.pos) != Some(&b',') {
                    return Err(ChatJsonScanError::Invalid);
                }
                self.pos += 1;
                self.skip_space();
                if self.pos >= self.raw.len() {
                    return Err(ChatJsonScanError::Invalid);
                }
            }
            self.container(depth + 1)?;
            first = false;
        }
        self.begin_token()?;
        if self.raw.get(self.pos) != Some(&b']') {
            return Err(ChatJsonScanError::Invalid);
        }
        self.pos += 1;
        Ok(())
    }

    fn literal(&mut self, want: &[u8]) -> Result<(), ChatJsonScanError> {
        if self.raw.len().saturating_sub(self.pos) < want.len() {
            return Err(ChatJsonScanError::Invalid);
        }
        if &self.raw[self.pos..self.pos + want.len()] != want {
            return Err(ChatJsonScanError::Invalid);
        }
        self.pos += want.len();
        Ok(())
    }

    fn number(&mut self) -> Result<(), ChatJsonScanError> {
        if self.raw.get(self.pos) == Some(&b'-') {
            self.pos += 1;
            if self.pos >= self.raw.len() {
                return Err(ChatJsonScanError::Invalid);
            }
        }
        match self.raw.get(self.pos).copied() {
            Some(b'0') => self.pos += 1,
            Some(byte) if byte.is_ascii_digit() => {
                self.pos += 1;
                self.skip_digits();
            }
            _ => return Err(ChatJsonScanError::Invalid),
        }
        if self.raw.get(self.pos) == Some(&b'.') {
            self.pos += 1;
            if !matches!(self.raw.get(self.pos), Some(byte) if byte.is_ascii_digit()) {
                return Err(ChatJsonScanError::Invalid);
            }
            self.skip_digits();
        }
        if matches!(self.raw.get(self.pos), Some(b'e' | b'E')) {
            self.pos += 1;
            if matches!(self.raw.get(self.pos), Some(b'+' | b'-')) {
                self.pos += 1;
            }
            if !matches!(self.raw.get(self.pos), Some(byte) if byte.is_ascii_digit()) {
                return Err(ChatJsonScanError::Invalid);
            }
            self.skip_digits();
        }
        Ok(())
    }

    fn skip_digits(&mut self) {
        while matches!(self.raw.get(self.pos), Some(byte) if byte.is_ascii_digit()) {
            self.pos += 1;
        }
    }

    /// Consume one validated string token and report its content bounds.
    fn scan_string(&mut self) -> Result<(usize, usize, bool), ChatJsonScanError> {
        self.pos += 1;
        let start = self.pos;
        let mut escaped = false;
        while let Some(byte) = self.raw.get(self.pos).copied() {
            match byte {
                b'"' => {
                    let end = self.pos;
                    self.pos += 1;
                    return Ok((start, end, escaped));
                }
                b'\\' => {
                    escaped = true;
                    self.pos += 1;
                    let Some(escape) = self.raw.get(self.pos).copied() else {
                        return Err(ChatJsonScanError::Invalid);
                    };
                    match escape {
                        b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => {
                            self.pos += 1;
                        }
                        b'u' => {
                            if self.pos + 4 >= self.raw.len() {
                                return Err(ChatJsonScanError::Invalid);
                            }
                            for byte in &self.raw[self.pos + 1..=self.pos + 4] {
                                if !is_hex(*byte) {
                                    return Err(ChatJsonScanError::Invalid);
                                }
                            }
                            self.pos += 5;
                        }
                        _ => return Err(ChatJsonScanError::Invalid),
                    }
                }
                byte if byte < 0x20 => return Err(ChatJsonScanError::Invalid),
                _ => self.pos += 1,
            }
        }
        Err(ChatJsonScanError::Invalid)
    }

    fn key(&mut self) -> Result<String, ChatJsonScanError> {
        if self.raw.get(self.pos) != Some(&b'"') {
            return Err(ChatJsonScanError::Invalid);
        }
        let (start, end, escaped) = self.scan_string()?;
        let content = &self.raw[start..end];
        if !escaped {
            if let Ok(text) = std::str::from_utf8(content) {
                return Ok(text.to_string());
            }
        }
        Ok(decode_json_string_bytes(content))
    }
}

fn scan_json(raw: &[u8]) -> Result<(), ChatJsonScanError> {
    ChatJsonScanner::scan(raw)
}

fn is_hex(byte: u8) -> bool {
    byte.is_ascii_hexdigit()
}

fn hex4(bytes: &[u8]) -> Option<u16> {
    if bytes.len() < 4 {
        return None;
    }
    let mut value = 0u16;
    for byte in &bytes[..4] {
        value = value.checked_mul(16)? + u16::from(hex_value(*byte)?);
    }
    Some(value)
}

fn hex_value(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}

/// The legacy `jsonstrict.ValidUnicode` contract: paired UTF-16 escapes only.
/// The caller has already proved the bytes are valid UTF-8.
fn valid_unicode(data: &[u8]) -> bool {
    let mut index = 0usize;
    while index < data.len() {
        if data[index] != b'\\' {
            index += 1;
            continue;
        }
        index += 1;
        if index >= data.len() {
            return false;
        }
        if data[index] != b'u' {
            index += 1;
            continue;
        }
        if index + 5 > data.len() {
            return false;
        }
        let Some(code) = hex4(&data[index + 1..index + 5]) else {
            return false;
        };
        index += 4;
        if (0xdc00..=0xdfff).contains(&code) {
            return false;
        }
        if (0xd800..=0xdbff).contains(&code) {
            if index + 7 > data.len() || data[index + 1] != b'\\' || data[index + 2] != b'u' {
                return false;
            }
            let Some(low) = hex4(&data[index + 3..index + 7]) else {
                return false;
            };
            if !(0xdc00..=0xdfff).contains(&low) {
                return false;
            }
            index += 6;
        }
        index += 1;
    }
    true
}

/// Decode one JSON string token with Go's `encoding/json` replacement rules.
/// Invalid escapes cannot reach here after the scanner; unpaired UTF-16 escapes
/// become U+FFFD, exactly as the legacy decoder sees them.
fn decode_json_string(text: &str) -> Option<String> {
    let text = text.trim();
    if text.len() < 2 || !text.starts_with('"') || !text.ends_with('"') {
        return None;
    }
    Some(decode_json_string_bytes(
        &text.as_bytes()[1..text.len() - 1],
    ))
}

fn decode_json_string_bytes(source: &[u8]) -> String {
    let mut out = String::new();
    append_decoded_string(&mut out, source);
    out
}

fn append_decoded_string(out: &mut String, source: &[u8]) {
    let mut index = 0usize;
    while index < source.len() {
        if source[index] != b'\\' {
            // Copy the whole literal run in one bounded UTF-8 decode instead
            // of validating the remaining suffix once per character.
            let start = index;
            while index < source.len() && source[index] != b'\\' {
                index += 1;
            }
            append_decoded_literal(out, &source[start..index]);
            continue;
        }
        index += 1;
        let Some(escape) = source.get(index).copied() else {
            out.push('\u{fffd}');
            break;
        };
        match escape {
            b'"' => {
                out.push('"');
                index += 1;
            }
            b'\\' => {
                out.push('\\');
                index += 1;
            }
            b'/' => {
                out.push('/');
                index += 1;
            }
            b'b' => {
                out.push('\u{08}');
                index += 1;
            }
            b'f' => {
                out.push('\u{0c}');
                index += 1;
            }
            b'n' => {
                out.push('\n');
                index += 1;
            }
            b'r' => {
                out.push('\r');
                index += 1;
            }
            b't' => {
                out.push('\t');
                index += 1;
            }
            b'u' => {
                let Some(code) = hex4(source.get(index + 1..index + 5).unwrap_or(&[])) else {
                    out.push('\u{fffd}');
                    index += 1;
                    continue;
                };
                index += 5;
                let code = u32::from(code);
                if (0xd800..=0xdbff).contains(&code) {
                    let mut combined = None;
                    if index + 6 <= source.len()
                        && source[index] == b'\\'
                        && source[index + 1] == b'u'
                    {
                        if let Some(low) = hex4(&source[index + 2..index + 6]) {
                            let low = u32::from(low);
                            if (0xdc00..=0xdfff).contains(&low) {
                                combined = Some(0x10000 + ((code - 0xd800) << 10) + (low - 0xdc00));
                                index += 6;
                            }
                        }
                    }
                    out.push(combined.and_then(char::from_u32).unwrap_or('\u{fffd}'));
                } else if (0xdc00..=0xdfff).contains(&code) {
                    out.push('\u{fffd}');
                } else {
                    out.push(char::from_u32(code).unwrap_or('\u{fffd}'));
                }
            }
            _ => {
                out.push('\u{fffd}');
                index += 1;
            }
        }
    }
}

/// Append one literal run. The surrounding document is already valid UTF-8, so
/// this is a single decode; the lossy path only covers callers that bypass that
/// precondition.
fn append_decoded_literal(out: &mut String, literal: &[u8]) {
    match std::str::from_utf8(literal) {
        Ok(text) => out.push_str(text),
        Err(_) => out.push_str(&String::from_utf8_lossy(literal)),
    }
}

/// One order-preserving object of raw JSON values. Values are copied as
/// `RawValue` so an unmodified sibling keeps its exact number and string bytes;
/// serialization compacts the object like Go's `encoding/json` map encoder.
struct RawObject(Vec<(String, Box<RawValue>)>);

impl RawObject {
    fn parse(text: &str) -> Option<Self> {
        struct ObjectVisitor;
        impl<'de> Visitor<'de> for ObjectVisitor {
            type Value = RawObject;

            fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
                formatter.write_str("a JSON object")
            }

            fn visit_map<A>(self, mut map: A) -> Result<Self::Value, A::Error>
            where
                A: MapAccess<'de>,
            {
                let mut fields = Vec::new();
                while let Some(raw_key) = map.next_key::<&RawValue>()? {
                    let Some(name) = decode_json_string(raw_key.get()) else {
                        return Err(serde::de::Error::custom("object key is not a JSON string"));
                    };
                    let value = map.next_value::<Box<RawValue>>()?;
                    fields.push((name, value));
                }
                Ok(RawObject(fields))
            }
        }

        let mut deserializer = serde_json::Deserializer::from_str(text);
        let object = deserializer.deserialize_map(ObjectVisitor).ok()?;
        deserializer.end().ok()?;
        Some(object)
    }

    fn get(&self, name: &str) -> Option<&RawValue> {
        self.0
            .iter()
            .find(|(key, _)| key == name)
            .map(|(_, value)| value.as_ref())
    }

    fn has(&self, name: &str) -> bool {
        self.0.iter().any(|(key, _)| key == name)
    }

    fn remove(&mut self, name: &str) -> Option<Box<RawValue>> {
        let index = self.0.iter().position(|(key, _)| key == name)?;
        Some(self.0.remove(index).1)
    }

    fn set(&mut self, name: &str, value: Box<RawValue>) {
        if let Some((_, slot)) = self.0.iter_mut().find(|(key, _)| key == name) {
            *slot = value;
        } else {
            self.0.push((name.to_string(), value));
        }
    }

    fn to_bytes(&self, escape_html: bool) -> Vec<u8> {
        let mut out = Vec::new();
        out.push(b'{');
        for (index, (name, value)) in self.0.iter().enumerate() {
            if index > 0 {
                out.push(b',');
            }
            write_json_string(&mut out, name, escape_html);
            out.push(b':');
            compact_into(value.get(), &mut out, escape_html);
        }
        out.push(b'}');
        out
    }
}

fn parse_object(text: &str) -> Option<RawObject> {
    RawObject::parse(text)
}

fn parse_array(text: &str) -> Option<Vec<Box<RawValue>>> {
    serde_json::from_str::<Vec<Box<RawValue>>>(text).ok()
}

fn find_raw<'a>(fields: &'a [(String, Box<RawValue>)], name: &str) -> Option<&'a RawValue> {
    fields
        .iter()
        .find(|(key, _)| key == name)
        .map(|(_, value)| value.as_ref())
}

fn value_facts(raw: Option<&RawValue>) -> ChatValueFacts {
    let Some(raw) = raw else {
        return ChatValueFacts::default();
    };
    let text = raw.get().trim();
    if text == "null" {
        return ChatValueFacts {
            present: true,
            null: true,
            string: None,
        };
    }
    ChatValueFacts {
        present: true,
        null: false,
        string: if text.starts_with('"') {
            decode_json_string(text)
        } else {
            None
        },
    }
}

fn string_of(raw: &RawValue) -> Option<String> {
    decode_json_string(raw.get())
}

fn nonnegative_int(raw: &RawValue) -> Option<u64> {
    let value = integral_i64(raw)?;
    (value >= 0).then_some(value as u64)
}

/// Go's integer decode: an integral JSON number token only. Unlike a floating
/// parse, `-0` is the integer zero; fractions, exponents, strings and `null`
/// do not count.
fn integral_i64(raw: &RawValue) -> Option<i64> {
    let text = raw.get().trim();
    let digits = text.strip_prefix('-').unwrap_or(text);
    if digits.is_empty() || !digits.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    text.parse().ok()
}

fn parse_bool(raw: &RawValue) -> Option<bool> {
    serde_json::from_str::<bool>(raw.get()).ok()
}

fn is_null_raw(raw: &RawValue) -> bool {
    raw.get().trim() == "null"
}

fn raw_string(value: &str) -> Box<RawValue> {
    let mut out = Vec::new();
    write_json_string(&mut out, value, false);
    RawValue::from_string(String::from_utf8(out).expect("JSON output is UTF-8"))
        .expect("serialized JSON is a valid raw value")
}

/// Encode one JSON string the way Go's `encoding/json` does. U+2028/U+2029 are
/// always escaped; `<`, `>` and `&` only at the reasoning-mapping stage, whose
/// legacy transform uses the default encoder. The normalization stage disables
/// HTML escaping like the protocol marshaler.
fn write_json_string(out: &mut Vec<u8>, value: &str, escape_html: bool) {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    out.push(b'"');
    for character in value.chars() {
        match character {
            '"' => out.extend_from_slice(b"\\\""),
            '\\' => out.extend_from_slice(b"\\\\"),
            '\u{08}' => out.extend_from_slice(b"\\b"),
            '\u{0c}' => out.extend_from_slice(b"\\f"),
            '\n' => out.extend_from_slice(b"\\n"),
            '\r' => out.extend_from_slice(b"\\r"),
            '\t' => out.extend_from_slice(b"\\t"),
            '<' if escape_html => out.extend_from_slice(b"\\u003c"),
            '>' if escape_html => out.extend_from_slice(b"\\u003e"),
            '&' if escape_html => out.extend_from_slice(b"\\u0026"),
            '\u{2028}' => out.extend_from_slice(b"\\u2028"),
            '\u{2029}' => out.extend_from_slice(b"\\u2029"),
            character if (character as u32) < 0x20 => {
                let code = character as u32;
                out.extend_from_slice(b"\\u00");
                out.push(HEX[(code >> 4) as usize]);
                out.push(HEX[(code & 0xf) as usize]);
            }
            character => {
                let mut buffer = [0u8; 4];
                out.extend_from_slice(character.encode_utf8(&mut buffer).as_bytes());
            }
        }
    }
    out.push(b'"');
}

fn raw_from_bytes(bytes: Vec<u8>) -> Box<RawValue> {
    RawValue::from_string(String::from_utf8(bytes).expect("JSON output is UTF-8"))
        .expect("serialized JSON is a valid raw value")
}

fn compact_into(raw: &str, out: &mut Vec<u8>, escape_html: bool) {
    let bytes = raw.as_bytes();
    let mut in_string = false;
    let mut escaped = false;
    let mut index = 0usize;
    while index < bytes.len() {
        let byte = bytes[index];
        if in_string {
            if escaped {
                out.push(byte);
                escaped = false;
                index += 1;
                continue;
            }
            match byte {
                b'\\' => {
                    out.push(byte);
                    escaped = true;
                }
                b'"' => {
                    out.push(byte);
                    in_string = false;
                }
                b'<' if escape_html => out.extend_from_slice(b"\\u003c"),
                b'>' if escape_html => out.extend_from_slice(b"\\u003e"),
                b'&' if escape_html => out.extend_from_slice(b"\\u0026"),
                0xE2 if escape_html
                    && index + 2 < bytes.len()
                    && bytes[index + 1] == 0x80
                    && matches!(bytes[index + 2], 0xA8 | 0xA9) =>
                {
                    out.extend_from_slice(if bytes[index + 2] == 0xA8 {
                        b"\\u2028"
                    } else {
                        b"\\u2029"
                    });
                    index += 3;
                    continue;
                }
                _ => out.push(byte),
            }
            index += 1;
        } else {
            match byte {
                b'"' => {
                    in_string = true;
                    out.push(byte);
                }
                b' ' | b'\t' | b'\r' | b'\n' => {}
                _ => out.push(byte),
            }
            index += 1;
        }
    }
}

fn raw_array_bytes(values: &[Box<RawValue>], escape_html: bool) -> Vec<u8> {
    let mut out = Vec::new();
    out.push(b'[');
    for (index, value) in values.iter().enumerate() {
        if index > 0 {
            out.push(b',');
        }
        compact_into(value.get(), &mut out, escape_html);
    }
    out.push(b']');
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::Value;

    fn new_codec(stream: bool) -> ChatResponseCodec {
        ChatResponseCodec::new(stream, "")
    }

    fn project(codec: &mut ChatResponseCodec, body: &str) -> ChatProjection {
        codec.project(body.as_bytes()).expect("projection")
    }

    fn output_value(projection: &ChatProjection, original: &str) -> Value {
        serde_json::from_slice(projection.data(original.as_bytes())).expect("output is JSON")
    }

    fn shape_error(result: Result<ChatProjection, ChatCodecError>) -> ChatShapeError {
        match result {
            Err(ChatCodecError::Shape(error)) => error,
            other => panic!("expected shape error, got {other:?}"),
        }
    }

    fn reasoning<'a>(facts: &'a ChatChoiceFacts, name: &str) -> &'a ChatValueFacts {
        facts
            .reasoning
            .named(name)
            .unwrap_or_else(|| panic!("missing reasoning field {name}"))
    }

    fn stream_frame(delta: &str, finish: &str) -> String {
        format!(
            r#"{{"id":"chunk","object":"chat.completion.chunk","model":"wire","choices":[{{"index":0,"delta":{delta},"finish_reason":{finish}}}]}}"#
        )
    }

    // The legacy relay joins text and thinking parts in order and drops the
    // part metadata. This is the non-stream case from the Go
    // chat_inbound_parts test.
    #[test]
    fn nonstream_joins_thinking_and_text_parts_and_rewrites() {
        let body = r#"{"id":"chatcmpl-1","object":"chat.completion","model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","closed":true,"signature":"synthetic-signature","thinking":[{"type":"text","text":"plan "},{"type":"text","text":"carefully"}]},{"type":"text","text":"answer "},{"type":"text","text":"now"}]},"finish_reason":"stop"}]}"#;
        let mut codec = new_codec(false);
        let projection = project(&mut codec, body);
        let out = output_value(&projection, body);
        assert_eq!(
            out.pointer("/choices/0/message/content")
                .and_then(Value::as_str),
            Some("answer now")
        );
        assert_eq!(
            out.pointer("/choices/0/message/reasoning_content")
                .and_then(Value::as_str),
            Some("plan carefully")
        );
        let serialized = out.to_string();
        for dropped in ["\"thinking\"", "\"closed\"", "\"signature\""] {
            assert!(
                !serialized.contains(dropped),
                "normalized output retained {dropped}: {serialized}"
            );
        }
        let facts = &projection.facts;
        let choice = facts.choice.as_ref().expect("choice facts");
        assert_eq!(choice.content.string.as_deref(), Some("answer now"));
        assert_eq!(
            reasoning(choice, "reasoning_content").string.as_deref(),
            Some("plan carefully")
        );
        assert!(facts.semantic.content);
        assert!(facts.semantic.reasoning);
        assert!(facts.semantic.has_output());
        assert_eq!(facts.model, ChatModelFact::Declared("wire".to_string()));
        assert_eq!(
            facts.finish.as_ref().and_then(|finish| finish.class),
            Some(ChatFinishClass::Stop)
        );
        assert_eq!(facts.occurrences.len(), 2);
        assert_eq!(facts.occurrences[0].kind, ChatOccurrenceKind::Text);
        assert_eq!(facts.occurrences[0].value, "answer now");
        assert_eq!(facts.occurrences[1].kind, ChatOccurrenceKind::Thinking);
        assert_eq!(facts.occurrences[1].value, "plan carefully");
        assert_eq!(
            facts.occurrences[1].field,
            ChatOccurrenceField::ReasoningContent
        );
    }

    // A string-only body with unusual whitespace must stay byte-for-byte
    // forwards-compatible. This mirrors the Go `plain` passthrough assertion.
    #[test]
    fn plain_body_is_opaque_passthrough() {
        let body = r#"{ "id":"chatcmpl-2", "choices" : [{"index":0,"message":{"role":"assistant","content":"kept","reasoning":"original alias"},"finish_reason":"stop"}] }"#;
        let mut codec = new_codec(false);
        let projection = project(&mut codec, body);
        assert_eq!(projection.output, ChatOutput::Unchanged);
        assert_eq!(projection.data(body.as_bytes()), body.as_bytes());
        let choice = projection.facts.choice.as_ref().expect("choice facts");
        assert_eq!(choice.content.string.as_deref(), Some("kept"));
        assert!(reasoning(choice, "reasoning_content").string.is_none());
        assert_eq!(
            reasoning(choice, "reasoning").string.as_deref(),
            Some("original alias")
        );
        assert!(!projection.facts.semantic.reasoning);
        assert!(projection.facts.semantic.content);
    }

    #[test]
    fn configured_reasoning_alias_is_normalized_and_mapped() {
        let body = r#"{"choices":[{"index":0,"message":{"role":"assistant","thinking":null,"content":[{"type":"thinking","thinking":"why"}]},"finish_reason":"stop"}]}"#;
        let mut codec = ChatResponseCodec::new(false, "thinking");
        let projection = project(&mut codec, body);
        let out = output_value(&projection, body);
        let message = out.pointer("/choices/0/message").expect("message");
        assert_eq!(
            message.get("reasoning_content").and_then(Value::as_str),
            Some("why")
        );
        assert_eq!(message.get("content").and_then(Value::as_str), Some(""));
        assert!(message.get("thinking").is_none());
        let choice = projection.facts.choice.as_ref().expect("choice facts");
        assert_eq!(reasoning(choice, "thinking").string.as_deref(), Some("why"));
        assert!(projection.facts.semantic.reasoning);

        let text_only = r#"{"choices":[{"index":0,"message":{"role":"assistant","thinking":"keep","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]},"finish_reason":"stop"}]}"#;
        let projection = project(&mut codec, text_only);
        let out = output_value(&projection, text_only);
        let message = out.pointer("/choices/0/message").expect("message");
        assert_eq!(
            message.get("reasoning_content").and_then(Value::as_str),
            Some("keep")
        );
        assert_eq!(message.get("content").and_then(Value::as_str), Some("ab"));
        assert!(message.get("thinking").is_none());

        let conflict = r#"{"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"different","content":[{"type":"thinking","thinking":"thought"}]},"finish_reason":"stop"}]}"#;
        assert_eq!(
            shape_error(codec.project(conflict.as_bytes()))
                .content
                .expect("content detail"),
            ChatContentIssue::ReasoningConflict
        );
        let two_fields = r#"{"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":null,"thinking":"same","content":[{"type":"thinking","thinking":"same"}]},"finish_reason":"stop"}]}"#;
        assert_eq!(
            shape_error(codec.project(two_fields.as_bytes()))
                .content
                .expect("content detail"),
            ChatContentIssue::TwoReasoningFields
        );
    }

    #[test]
    fn normalization_reconciles_existing_reasoning_aliases() {
        let body = r#"{"choices":[{"index":0,"message":{"role":"assistant","reasoning":"thought","content":[{"type":"thinking","thinking":"thought"}]},"finish_reason":"stop"}]}"#;
        let projection = project(&mut new_codec(false), body);
        let out = output_value(&projection, body);
        let message = out.pointer("/choices/0/message").expect("message");
        assert_eq!(
            message.get("reasoning_content").and_then(Value::as_str),
            Some("thought")
        );
        assert!(message.get("reasoning").is_none());

        let null_canonical = r#"{"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":null,"reasoning":"thought","content":[{"type":"thinking","thinking":"thought"}]},"finish_reason":"stop"}]}"#;
        let projection = project(&mut new_codec(false), null_canonical);
        let out = output_value(&projection, null_canonical);
        let message = out.pointer("/choices/0/message").expect("message");
        assert_eq!(
            message.get("reasoning_content").and_then(Value::as_str),
            Some("thought")
        );
        assert!(message.get("reasoning").is_none());

        let null_alone = r#"{"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":null,"content":[{"type":"text","text":"a"}]},"finish_reason":"stop"}]}"#;
        let projection = project(&mut new_codec(false), null_alone);
        let out = output_value(&projection, null_alone);
        let message = out.pointer("/choices/0/message").expect("message");
        assert!(message.get("reasoning_content").is_some_and(Value::is_null));
    }

    #[test]
    fn content_part_rejections_match_legacy_scope() {
        let refusal = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"refusal","refusal":"cannot"}]},"finish_reason":"stop"}]}"#;
        let mut codec = new_codec(false);
        let error = shape_error(codec.project(refusal.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ContentInvalid);
        assert_eq!(error.field, Some("content"));
        assert_eq!(error.content, Some(ChatContentIssue::LegacyRefusalPart));

        let image = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"https://relay-a.example/x"}}]},"finish_reason":"stop"}]}"#;
        assert_eq!(
            shape_error(codec.project(image.as_bytes())).content,
            Some(ChatContentIssue::UnsupportedPartType)
        );
        let field = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"x","vendor":true}]},"finish_reason":"stop"}]}"#;
        assert_eq!(
            shape_error(codec.project(field.as_bytes())).content,
            Some(ChatContentIssue::UnsupportedPartField)
        );
        let thinking = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":42}]}]},"finish_reason":"stop"}]}"#;
        assert_eq!(
            shape_error(codec.project(thinking.as_bytes())).content,
            Some(ChatContentIssue::ThinkingChunk)
        );
    }

    #[test]
    fn stream_normalizes_only_content_array_frames() {
        let role = stream_frame(r#"{"role":"assistant"}"#, "null");
        let mut codec = ChatResponseCodec::new(true, "");
        let projection = project(&mut codec, &role);
        assert_eq!(projection.output, ChatOutput::Unchanged);
        assert_eq!(
            projection
                .facts
                .choice
                .as_ref()
                .expect("choice")
                .role
                .string
                .as_deref(),
            Some("assistant")
        );
        assert!(
            projection
                .facts
                .choice
                .as_ref()
                .expect("choice")
                .finish_reason
                .facts
                .null
        );

        let thinking = stream_frame(
            r#"{"content":[{"type":"thinking","thinking":[{"type":"text","text":"t1"}]}]}"#,
            "null",
        );
        let projection = project(&mut codec, &thinking);
        let out = output_value(&projection, &thinking);
        let delta = out.pointer("/choices/0/delta").expect("delta");
        assert!(delta.get("content").is_none());
        assert_eq!(
            delta.get("reasoning_content").and_then(Value::as_str),
            Some("t1")
        );
        assert_eq!(out.get("id").and_then(Value::as_str), Some("chunk"));
        assert_eq!(out.get("model").and_then(Value::as_str), Some("wire"));
        assert_eq!(projection.facts.occurrences.len(), 1);
        assert_eq!(
            projection.facts.occurrences[0].kind,
            ChatOccurrenceKind::Thinking
        );

        let both = stream_frame(
            r#"{"content":[{"type":"thinking","thinking":[{"type":"text","text":"t2"}]},{"type":"text","text":"a"}]}"#,
            "null",
        );
        let projection = project(&mut codec, &both);
        let out = output_value(&projection, &both);
        let delta = out.pointer("/choices/0/delta").expect("delta");
        assert_eq!(delta.get("content").and_then(Value::as_str), Some("a"));
        assert_eq!(
            delta.get("reasoning_content").and_then(Value::as_str),
            Some("t2")
        );
        assert_eq!(projection.facts.occurrences.len(), 2);

        let plain = stream_frame(r#"{"content":"b"}"#, "null");
        let projection = project(&mut codec, &plain);
        assert_eq!(projection.output, ChatOutput::Unchanged);
        assert_eq!(
            projection
                .facts
                .choice
                .as_ref()
                .expect("choice")
                .content
                .string
                .as_deref(),
            Some("b")
        );
    }

    #[test]
    fn shape_issue_names_match_the_legacy_diagnostic() {
        for (issue, reason) in [
            (ChatShapeIssue::InvalidUtf8, "invalid_utf8"),
            (ChatShapeIssue::DuplicateKey, "duplicate_key"),
            (ChatShapeIssue::JsonDepthExceeded, "json_depth_exceeded"),
            (ChatShapeIssue::TopNotObject, "top_not_object"),
            (ChatShapeIssue::ErrorField, "error_field"),
            (ChatShapeIssue::ChoicesInvalid, "choices_invalid"),
            (ChatShapeIssue::UsageInvalid, "usage_invalid"),
            (ChatShapeIssue::ContentInvalid, "content_invalid"),
            (
                ChatShapeIssue::ToolIdentityIdConflict,
                "tool_identity_id_conflict",
            ),
            (ChatShapeIssue::ToolIdentityBudget, "tool_identity_budget"),
        ] {
            assert_eq!(issue.reason(), reason);
        }
    }

    #[test]
    fn presence_and_null_facts_are_explicit() {
        let body = r#"{"choices":[{"index":0,"delta":{"role":null,"content":null},"finish_reason":null}]}"#;
        let mut codec = ChatResponseCodec::new(true, "");
        let projection = project(&mut codec, body);
        let choice = projection.facts.choice.as_ref().expect("choice");
        assert_eq!(choice.index, Some(0));
        assert!(choice.role.present && choice.role.null);
        assert!(choice.content.present && choice.content.null);
        assert!(choice.finish_reason.facts.present && choice.finish_reason.facts.null);
        assert_eq!(projection.output, ChatOutput::Unchanged);

        let nonstream = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"stop"}]}"#;
        let projection = project(&mut new_codec(false), nonstream);
        assert!(
            projection
                .facts
                .choice
                .as_ref()
                .expect("choice")
                .content
                .null
        );
        let missing =
            r#"{"choices":[{"index":0,"message":{"role":"assistant"},"finish_reason":"stop"}]}"#;
        let error = shape_error(new_codec(false).project(missing.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ContentMissing);
        assert_eq!(error.field, Some("content"));
        let missing_role =
            r#"{"choices":[{"index":0,"message":{"content":""},"finish_reason":"stop"}]}"#;
        let error = shape_error(new_codec(false).project(missing_role.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::RoleMissing);
        assert_eq!(error.field, Some("role"));
        let bad_finish = r#"{"choices":[{"index":0,"delta":{},"finish_reason":42}]}"#;
        let error = shape_error(new_codec(true).project(bad_finish.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::FinishReasonInvalid);
        assert_eq!(error.field, Some("finish_reason"));
        let bad_role = r#"{"choices":[{"index":0,"delta":{"role":"user"},"finish_reason":null}]}"#;
        let error = shape_error(new_codec(true).project(bad_role.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::RoleInvalid);
        let bad_calls =
            r#"{"choices":[{"index":0,"delta":{"tool_calls":{}},"finish_reason":null}]}"#;
        let error = shape_error(new_codec(true).project(bad_calls.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ToolCallsInvalid);
        assert_eq!(error.field, Some("tool_calls"));
        let bad_index = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":null,"id":"call-a","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":null}]}"#;
        let error = shape_error(new_codec(true).project(bad_index.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ToolIndexInvalid);
        assert_eq!(error.field, Some("index"));
        assert_eq!(error.tool_index, None);
        let missing_id = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}"#;
        let error = shape_error(new_codec(false).project(missing_id.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ToolFieldInvalid);
        assert_eq!(error.field, Some("id"));
        assert!(!error.field_present);
        let null_function = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-a","type":"function","function":null}]},"finish_reason":"tool_calls"}]}"#;
        let error = shape_error(new_codec(false).project(null_function.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ToolFunctionInvalid);
        assert_eq!(error.field, Some("function"));
        let index_one = r#"{"choices":[{"index":1,"delta":{},"finish_reason":null}]}"#;
        let error = shape_error(new_codec(true).project(index_one.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ChoiceIndexInvalid);
        let null_choices = r#"{"choices":null}"#;
        let error = shape_error(new_codec(true).project(null_choices.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ChoicesInvalid);
        assert!(error.field_present && error.field_null);
    }

    #[test]
    fn strict_json_rejections_are_typed() {
        let mut codec = new_codec(true);
        assert_eq!(
            shape_error(codec.project(b"\xff")).issue,
            ChatShapeIssue::InvalidUtf8
        );
        assert_eq!(
            shape_error(codec.project(br#"{"choices":[],"choices":[]}"#)).issue,
            ChatShapeIssue::DuplicateKey
        );
        assert_eq!(
            shape_error(codec.project(br#"{"choices":[],"cho\u0069ces":[]}"#)).issue,
            ChatShapeIssue::DuplicateKey
        );
        let mut deep = String::from(r#"{"x":"#);
        deep.push_str(&"[".repeat(CHAT_JSON_DEPTH_LIMIT + 1));
        deep.push('0');
        deep.push_str(&"]".repeat(CHAT_JSON_DEPTH_LIMIT + 1));
        deep.push('}');
        assert_eq!(
            shape_error(codec.project(deep.as_bytes())).issue,
            ChatShapeIssue::JsonDepthExceeded
        );
        assert_eq!(
            shape_error(codec.project(b"[]")).issue,
            ChatShapeIssue::TopNotObject
        );
        assert_eq!(
            shape_error(codec.project(b"{")).issue,
            ChatShapeIssue::InvalidJson
        );
        assert_eq!(
            shape_error(codec.project(br#"{"choices":[]}{"choices":[]}"#)).issue,
            ChatShapeIssue::InvalidJson
        );

        assert_eq!(
            ChatJsonScanner::scan_with_limits(br#"{"a":{"b":1}}"#, 1, 10, 10),
            Err(ChatJsonScanError::TooDeep)
        );
        assert_eq!(
            ChatJsonScanner::scan_with_limits(br#"{"a":1,"b":2}"#, 10, 1, 10),
            Err(ChatJsonScanError::TooLarge)
        );
        assert_eq!(
            ChatJsonScanner::scan_with_limits(br#"{"a":1}"#, 10, 10, 1),
            Err(ChatJsonScanError::TooLarge)
        );
        assert_eq!(
            ChatJsonScanner::scan_with_limits(br#"{"a":1,"a":2}"#, 10, 10, 10),
            Err(ChatJsonScanError::DuplicateKey)
        );
    }

    #[test]
    fn stream_usage_only_frame_requires_an_object() {
        let mut codec = new_codec(true);
        let projection = project(&mut codec, r#"{"choices":[],"usage":{}}"#);
        assert!(projection.facts.usage_only);
        assert!(projection.facts.choice.is_none());
        assert!(projection.facts.usage.present);
        assert_eq!(projection.facts.usage.state, ChatUsageState::Missing);
        let error = shape_error(codec.project(br#"{"choices":[]}"#));
        assert_eq!(error.issue, ChatShapeIssue::UsageInvalid);
        assert_eq!(error.field, Some("usage"));
        assert!(!error.field_present);
        let error = shape_error(codec.project(br#"{"choices":[],"usage":null}"#));
        assert_eq!(error.issue, ChatShapeIssue::UsageInvalid);
        assert!(error.field_present && error.field_null);
        let error = shape_error(new_codec(false).project(br#"{"choices":[]}"#));
        assert_eq!(error.issue, ChatShapeIssue::ChoicesCount);
    }

    #[test]
    fn usage_facts_match_native_chat_observation() {
        let mut codec = new_codec(true);
        let frame = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":3},"completion_tokens_details":{"reasoning_tokens":2}}}"#;
        let facts = project(&mut codec, frame).facts;
        assert_eq!(facts.usage.state, ChatUsageState::Complete);
        assert_eq!(facts.usage.input, Some(10));
        assert_eq!(facts.usage.output, Some(4));
        assert_eq!(facts.usage.cached_read, Some(3));
        assert_eq!(facts.usage.reasoning, Some(2));

        let invalid = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":4,"completion_tokens_details":{"reasoning_tokens":-1}}}"#;
        let usage = project(&mut codec, invalid).facts.usage;
        assert_eq!(usage.state, ChatUsageState::Invalid);
        assert_eq!(usage.input, None);
        assert_eq!(usage.output, None);
        assert_eq!(usage.reasoning, None);

        let inconsistent = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":2,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":3}}}"#;
        assert_eq!(
            project(&mut codec, inconsistent).facts.usage.state,
            ChatUsageState::Invalid
        );

        let null = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":null}"#;
        let usage = project(&mut codec, null).facts.usage;
        assert!(!usage.present);
        assert!(usage.null);
        assert_eq!(usage.state, ChatUsageState::Missing);

        let sibling = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"prompt_tokens":5,"completion_tokens":1}"#;
        let usage = project(&mut codec, sibling).facts.usage;
        assert!(usage.present);
        assert_eq!(usage.state, ChatUsageState::Partial);
        assert_eq!(usage.input, Some(5));
        assert_eq!(usage.output, Some(1));

        let reasoning_only = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"completion_tokens_details":{"reasoning_tokens":2}}}"#;
        let usage = project(&mut codec, reasoning_only).facts.usage;
        assert_eq!(usage.state, ChatUsageState::Missing);
        assert_eq!(usage.reasoning, Some(2));
    }

    #[test]
    fn model_facts_and_cumulative_observation() {
        let valid = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}]}"#;
        let with_model = |model: &str| {
            format!(
                r#"{{"model":{model},"choices":[{{"index":0,"delta":{{}},"finish_reason":null}}]}}"#
            )
        };
        let mut codec = new_codec(true);
        assert_eq!(
            project(&mut codec, &with_model(r#""vendor/chat""#))
                .facts
                .model,
            ChatModelFact::Declared("vendor/chat".to_string())
        );
        assert_eq!(
            project(&mut codec, &with_model("null")).facts.model,
            ChatModelFact::Absent
        );
        assert_eq!(
            project(&mut codec, &with_model(r#""""#)).facts.model,
            ChatModelFact::Absent
        );
        assert_eq!(
            project(&mut codec, valid).facts.model,
            ChatModelFact::Absent
        );
        assert_eq!(
            project(&mut codec, &with_model(r#""  ""#)).facts.model,
            ChatModelFact::Invalid
        );
        assert_eq!(
            project(&mut codec, &with_model("123")).facts.model,
            ChatModelFact::Invalid
        );
        let long = format!("\"{}\"", "x".repeat(257));
        assert_eq!(
            project(&mut codec, &with_model(&long)).facts.model,
            ChatModelFact::Invalid
        );

        let error = project(
            &mut codec,
            r#"{"error":{"message":"synthetic"},"model":"untrusted"}"#,
        );
        assert!(error.facts.error.is_upstream_error());
        assert_eq!(error.facts.model, ChatModelFact::Absent);

        let mut observation = ChatModelObservation::default();
        observation.observe(&ChatModelFact::Declared("model-a".to_string()));
        observation.observe(&ChatModelFact::Declared("model-b".to_string()));
        observation.observe(&ChatModelFact::Declared("model-c".to_string()));
        observation.observe(&ChatModelFact::Invalid);
        assert_eq!(observation.returned.as_deref(), Some("model-a"));
        assert_eq!(observation.conflicting.as_deref(), Some("model-b"));
        assert!(observation.invalid);
    }

    #[test]
    fn error_envelopes_are_bounded_facts_not_shape_failures() {
        let mut codec = new_codec(true);
        let projection = project(
            &mut codec,
            r#"{"error":{"code":"429","message":"synthetic"},"model":"untrusted"}"#,
        );
        assert!(projection.facts.error.present);
        assert!(!projection.facts.error.null);
        assert!(projection.facts.error.object);
        assert_eq!(projection.facts.error.status, Some(429));
        assert!(projection.facts.choice.is_none());
        assert_eq!(projection.output, ChatOutput::Unchanged);
        assert!(projection.facts.occurrences.is_empty());
        assert_eq!(projection.facts.model, ChatModelFact::Absent);

        let numeric = project(&mut codec, r#"{"error":{"code":503}}"#);
        assert_eq!(numeric.facts.error.status, Some(503));
        let string = project(&mut codec, r#"{"error":"failed","model":"wire"}"#);
        assert!(!string.facts.error.object);
        assert_eq!(string.facts.error.status, None);
        assert_eq!(string.facts.model, ChatModelFact::Absent);
        let null = project(
            &mut codec,
            r#"{"error":null,"choices":[{"index":0,"delta":{},"finish_reason":null}]}"#,
        );
        assert!(null.facts.error.present && null.facts.error.null);
        assert!(null.facts.choice.is_some());
    }

    #[test]
    fn finish_and_tool_order_facts_use_the_fixed_vocabulary() {
        let finish = project(
            &mut new_codec(true),
            r#"{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}"#,
        );
        assert_eq!(
            finish
                .facts
                .finish
                .as_ref()
                .map(|finish| finish.value.as_str()),
            Some("tool_calls")
        );
        assert_eq!(
            finish.facts.tool_order.finish,
            Some(ChatFinishClass::ToolCalls)
        );
        assert_eq!(finish.facts.tool_order.tool_field, None);

        let other = project(
            &mut new_codec(true),
            r#"{"choices":[{"index":0,"delta":{},"finish_reason":"SYNTHETIC_OTHER"}]}"#,
        );
        assert_eq!(
            other.facts.finish.as_ref().and_then(|finish| finish.class),
            Some(ChatFinishClass::Other)
        );
        assert_eq!(
            other.facts.tool_order.finish.map(ChatFinishClass::as_str),
            Some("other")
        );

        let id = project(
            &mut new_codec(true),
            r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-a","function":{"name":"","arguments":""}},{"index":1,"function":{"name":"later"}}]},"finish_reason":null}]}"#,
        );
        assert_eq!(id.facts.tool_order.tool_field, Some(ChatToolOrderField::Id));
        let arguments = project(
            &mut new_codec(true),
            r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"","function":{"name":"","arguments":"{}"}}]},"finish_reason":null}]}"#,
        );
        assert_eq!(
            arguments.facts.tool_order.tool_field,
            Some(ChatToolOrderField::Arguments)
        );
        let custom = project(
            &mut new_codec(true),
            r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"","function":{"name":"","arguments":""},"custom":{"input":"x"}}]},"finish_reason":null}]}"#,
        );
        assert_eq!(
            custom.facts.tool_order.tool_field,
            Some(ChatToolOrderField::CustomInput)
        );
        let empty = project(
            &mut new_codec(true),
            r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"","function":{"name":"","arguments":""}}]},"finish_reason":null}]}"#,
        );
        assert_eq!(empty.facts.tool_order.tool_field, None);
    }

    #[test]
    fn tool_order_tracker_matches_the_go_diagnostic() {
        let finish_body = r#"{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}"#;
        let late_body =
            r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"late-id"}]}}]}"#;
        let finish = project(&mut new_codec(true), finish_body);
        let late = project(&mut new_codec(true), late_body);
        let mut tracker = ChatToolOrderTracker::default();
        tracker.observe_frame(finish_body.len(), &finish.facts);
        tracker.observe_frame(late_body.len(), &late.facts);
        tracker.observe_done();
        let status = tracker.status();
        assert!(status.anomaly);
        assert!(status.complete);
        assert_eq!(status.choice_index, Some(0));
        assert_eq!(status.finish_frame, Some(1));
        assert_eq!(status.late_frame, Some(2));
        assert_eq!(status.field, Some(ChatToolOrderField::Id));
        assert_eq!(status.finish_reason, Some(ChatFinishClass::ToolCalls));

        let same = project(
            &mut new_codec(true),
            r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-a"}]},"finish_reason":"tool_calls"}]}"#,
        );
        let mut tracker = ChatToolOrderTracker::default();
        tracker.observe_frame(64, &same.facts);
        let usage = project(&mut new_codec(true), r#"{"choices":[],"usage":{}}"#);
        tracker.observe_frame(32, &usage.facts);
        tracker.observe_done();
        assert!(!tracker.status().anomaly);
        assert!(tracker.status().complete);

        let mut tracker = ChatToolOrderTracker::default();
        tracker.observe_frame(CHAT_TOOL_ORDER_FRAME_LIMIT + 1, &same.facts);
        tracker.observe_done();
        assert!(!tracker.status().complete);
    }

    #[test]
    fn tool_identity_state_spans_frames() {
        let first = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-a","type":"function","function":{"name":"ping","arguments":""}}]},"finish_reason":null}]}"#;
        let repeat = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-a","type":"function","function":{"name":"ping","arguments":"{"}}]},"finish_reason":null}]}"#;
        let changed_id = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-b","function":{"name":"ping"}}]},"finish_reason":null}]}"#;
        let empty_name = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"","arguments":"x"}}]},"finish_reason":null}]}"#;
        let changed_name = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"pong"}}]},"finish_reason":null}]}"#;
        let mut codec = new_codec(true);
        assert_eq!(project(&mut codec, first).output, ChatOutput::Unchanged);
        assert_eq!(project(&mut codec, repeat).output, ChatOutput::Unchanged);
        let error = shape_error(codec.project(changed_id.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ToolIdentityIdConflict);
        assert_eq!(error.choice_index, Some(0));
        assert_eq!(error.tool_index, Some(0));
        assert_eq!(error.field, Some("id"));
        assert_eq!(
            project(&mut codec, empty_name).output,
            ChatOutput::Unchanged
        );
        let error = shape_error(codec.project(changed_name.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ToolIdentityNameConflict);
        assert_eq!(error.field, Some("name"));

        let big_id = "x".repeat(600_000);
        let first = format!(
            r#"{{"choices":[{{"index":0,"delta":{{"tool_calls":[{{"index":0,"id":"{big_id}"}}]}},"finish_reason":null}}]}}"#
        );
        let second = format!(
            r#"{{"choices":[{{"index":0,"delta":{{"tool_calls":[{{"index":1,"id":"{big_id}"}}]}},"finish_reason":null}}]}}"#
        );
        let mut codec = new_codec(true);
        assert!(matches!(
            codec.project(first.as_bytes()),
            Ok(ChatProjection {
                output: ChatOutput::Unchanged,
                ..
            })
        ));
        let error = shape_error(codec.project(second.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ToolIdentityBudget);
        assert_eq!(error.tool_index, Some(1));
    }

    #[test]
    fn unchanged_reasoning_value_keeps_its_raw_bytes() {
        let body = r#"{"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"\u0074hought","content":[{"type":"thinking","thinking":"thought"}]},"finish_reason":"stop"}]}"#;
        let projection = project(&mut new_codec(false), body);
        let rewritten =
            String::from_utf8(projection.rewritten().expect("rewrite").to_vec()).expect("utf8");
        assert!(
            rewritten.contains(r#""reasoning_content":"\u0074hought""#),
            "existing reasoning bytes changed: {rewritten}"
        );
    }

    #[test]
    fn rewritten_output_preserves_untouched_raw_values() {
        let body = r#"{"id":"x","vendor":{"n": 1e2 ,"s":"a  b"},"choices":[{"index":0,"message":{"role":"assistant","vendor2": { "z" : true },"content":[{"type":"text","text":"a"}]},"finish_reason":"stop"}]}"#;
        let projection = project(&mut new_codec(false), body);
        let rewritten =
            String::from_utf8(projection.rewritten().expect("rewrite").to_vec()).expect("utf8");
        assert!(rewritten.contains(r#""vendor":{"n":1e2,"s":"a  b"}"#));
        assert!(rewritten.contains(r#""vendor2":{"z":true}"#));
        assert!(!rewritten.contains("1e2 "));
        let out = output_value(&projection, body);
        assert_eq!(
            out.pointer("/vendor/n").and_then(Value::as_f64),
            Some(100.0)
        );
    }

    #[test]
    fn lone_surrogate_values_follow_the_legacy_validator() {
        let body = r#"{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":"\ud800"},"finish_reason":"stop"}]}"#;
        let projection = project(&mut new_codec(false), body);
        assert_eq!(projection.output, ChatOutput::Unchanged);
        let choice = projection.facts.choice.as_ref().expect("choice");
        assert_eq!(choice.content.string.as_deref(), Some("\u{fffd}"));
        assert!(projection.facts.semantic.content);
        assert_eq!(projection.facts.usage.state, ChatUsageState::Invalid);

        let array = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"\ud800"}]},"finish_reason":"stop"}]}"#;
        let error = shape_error(new_codec(false).project(array.as_bytes()));
        assert_eq!(error.issue, ChatShapeIssue::ContentInvalid);

        let keyed = r#"{"\ud800":1,"choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"stop"}]}"#;
        let projection = project(&mut new_codec(false), keyed);
        assert_eq!(projection.output, ChatOutput::Unchanged);
        let duplicate_keys =
            r#"{"\ud800":1,"\ud801":2,"choices":[{"index":0,"delta":{},"finish_reason":null}]}"#;
        assert_eq!(
            shape_error(new_codec(true).project(duplicate_keys.as_bytes())).issue,
            ChatShapeIssue::DuplicateKey
        );
    }

    #[test]
    fn changed_strings_use_go_line_separator_escaping_and_bounds() {
        assert_eq!(raw_string("a\u{2028}b").get(), r#""a\u2028b""#);
        assert_eq!(raw_string("a\u{2029}b").get(), r#""a\u2029b""#);
        let text = "\u{2028}".repeat(20);
        let body = format!(
            r#"{{"choices":[{{"index":0,"message":{{"role":"assistant","content":[{{"type":"text","text":"{text}"}}]}},"finish_reason":"stop"}}]}}"#
        );
        let limit = body.len() + 20;
        let mut codec = new_codec(false);
        assert!(matches!(
            codec.project_with_limit(body.as_bytes(), limit),
            Err(ChatCodecError::TooLarge)
        ));
        assert!(matches!(
            codec.project_with_limit(b"{}", 1),
            Err(ChatCodecError::TooLarge)
        ));
    }

    #[test]
    fn go_string_escaping_is_one_pass_and_stage_specific() {
        let tricky = "a<b&c>d\u{2028}e\u{2029}f中文\u{1f600}g\"h\\i\n";
        let mut plain = Vec::new();
        write_json_string(&mut plain, tricky, false);
        let plain = String::from_utf8(plain).expect("utf8");
        assert!(plain.contains("<b&c>"));
        assert!(plain.contains(r"\u2028"));
        assert!(plain.contains(r"\u2029"));
        assert!(plain.contains("中文"));
        assert!(plain.contains(r#"\""#) && plain.contains(r"\\"));
        assert!(plain.contains(r"\n"));

        let mut html = Vec::new();
        write_json_string(&mut html, tricky, true);
        let html = String::from_utf8(html).expect("utf8");
        assert!(html.contains(r"\u003cb\u0026c\u003e"));
        assert!(!html.contains('<') && !html.contains('&') && !html.contains('>'));
        assert_eq!(decode_json_string(&html).as_deref(), Some(tricky));
        assert_eq!(decode_json_string(&plain).as_deref(), Some(tricky));

        // A run of separators is escaped without repeated splicing.
        let separators = "\u{2028}\u{2029}".repeat(50_000);
        let raw = raw_string(&separators);
        assert_eq!(raw.get().len(), 2 + separators.len() * 2);
        assert_eq!(
            decode_json_string(raw.get()).as_deref(),
            Some(separators.as_str())
        );

        // A long non-ASCII literal is decoded with one suffix validation.
        let literal = "中文".repeat(20_000);
        assert_eq!(decode_json_string_bytes(literal.as_bytes()), literal);
        assert_eq!(
            decode_json_string_bytes(br#"a\u003cb\\c\"d\u4e2d\uD83D\uDE00"#),
            "a<b\\c\"d中😀"
        );
    }

    #[test]
    fn reasoning_mapping_uses_go_html_escaping() {
        let body = r#"{"choices":[{"index":0,"message":{"role":"assistant","thinking":"a<b&c\u2028d","content":"x<y"},"finish_reason":"stop"}]}"#;
        let mut codec = ChatResponseCodec::new(false, "thinking");
        let projection = project(&mut codec, body);
        let rewritten =
            String::from_utf8(projection.rewritten().expect("rewrite").to_vec()).expect("utf8");
        assert!(
            rewritten.contains(r#""reasoning_content":"a\u003cb\u0026c\u2028d""#),
            "reasoning escape mismatch: {rewritten}"
        );
        assert!(
            rewritten.contains(r#""content":"x\u003cy""#),
            "re-encoded value escape mismatch: {rewritten}"
        );

        // Normalization alone keeps the protocol marshaler's no-HTML policy.
        let normalized = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"a<b&c\u2028d"}]},"finish_reason":"stop"}]}"#;
        let projection = project(&mut new_codec(false), normalized);
        let rewritten =
            String::from_utf8(projection.rewritten().expect("rewrite").to_vec()).expect("utf8");
        assert!(
            rewritten.contains(r#""content":"a<b&c\u2028d""#),
            "{rewritten}"
        );
    }

    #[test]
    fn rewrite_bounds_follow_the_legacy_stage_rules() {
        // A mapping-only rewrite has no post-transform bound in the legacy
        // relay; only the original body was bounded.
        let body = format!(
            r#"{{"choices":[{{"index":0,"message":{{"role":"assistant","thinking":"why","content":"{}"}},"finish_reason":"stop"}}]}}"#,
            "<".repeat(10)
        );
        let limit = body.len();
        let mut codec = ChatResponseCodec::new(false, "thinking");
        let projection = codec
            .project_with_limit(body.as_bytes(), limit)
            .expect("a mapping-only rewrite is not bounded again");
        assert!(projection.rewritten().expect("rewrite").len() > limit);

        // Normalization is bounded, and a later mapping is bounded again only
        // because normalization ran; the choice of limit proves both stages.
        let body = format!(
            r#"{{"choices":[{{"index":0,"message":{{"role":"assistant","content":[{{"type":"text","text":"{}"}},{{"type":"thinking","thinking":"why"}}]}},"finish_reason":"stop"}}]}}"#,
            "<".repeat(10)
        );
        let normalized_len = new_codec(false)
            .project(body.as_bytes())
            .expect("normalization")
            .rewritten()
            .expect("normalization rewrite")
            .len();
        assert!(normalized_len < body.len());
        let limit = body.len() + 10;
        let mut mapped = ChatResponseCodec::new(false, "thinking");
        assert!(matches!(
            mapped.project_with_limit(body.as_bytes(), limit),
            Err(ChatCodecError::TooLarge)
        ));
        assert!(
            new_codec(false)
                .project_with_limit(body.as_bytes(), limit)
                .is_ok(),
            "the normalization stage alone fits"
        );
        assert!(normalized_len < limit);
    }

    #[test]
    fn negative_zero_is_integral_for_indexes_and_counters() {
        let frame = r#"{"choices":[{"index":-0,"delta":{"tool_calls":[{"index":-0,"function":{"name":"f","arguments":"{}"}}]},"finish_reason":null}]}"#;
        let mut codec = new_codec(true);
        let facts = project(&mut codec, frame).facts;
        let choice = facts.choice.as_ref().expect("choice");
        assert_eq!(choice.index, Some(0));
        assert_eq!(choice.tool_calls.calls[0].index, Some(0));
        assert_eq!(facts.occurrences[0].tool, Some(0));

        let usage = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":-0,"completion_tokens":-0,"prompt_cache_hit_tokens":-0}}"#;
        let usage = project(&mut codec, usage).facts.usage;
        assert_eq!(usage.state, ChatUsageState::Complete);
        assert_eq!(usage.input, Some(0));
        assert_eq!(usage.output, Some(0));
        assert_eq!(usage.cached_read, Some(0));

        let fraction = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":1.0}}"#;
        assert_eq!(
            project(&mut codec, fraction).facts.usage.state,
            ChatUsageState::Invalid
        );
    }

    #[test]
    fn both_cache_counters_are_validated_before_precedence() {
        let mut codec = new_codec(true);
        let invalid_fallback = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":3},"prompt_cache_hit_tokens":-1}}"#;
        assert_eq!(
            project(&mut codec, invalid_fallback).facts.usage.state,
            ChatUsageState::Invalid
        );
        let exponent_fallback = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":3},"prompt_cache_hit_tokens":1e2}}"#;
        assert_eq!(
            project(&mut codec, exponent_fallback).facts.usage.state,
            ChatUsageState::Invalid
        );
        let invalid_primary = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":-1},"prompt_cache_hit_tokens":3}}"#;
        assert_eq!(
            project(&mut codec, invalid_primary).facts.usage.state,
            ChatUsageState::Invalid
        );
        let both_valid = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":3},"prompt_cache_hit_tokens":8}}"#;
        let usage = project(&mut codec, both_valid).facts.usage;
        assert_eq!(usage.state, ChatUsageState::Complete);
        assert_eq!(usage.cached_read, Some(3));
    }

    #[test]
    fn semantic_tool_observation_follows_the_go_struct_decoder() {
        let folded = r#"{"choices":[{"index":0,"delta":{"Tool_Calls":[{"index":0,"Function":{"Name":"f","Arguments":"{}"}}]},"finish_reason":null}]}"#;
        let projection = project(&mut new_codec(true), folded);
        assert!(projection.facts.semantic.tool);
        assert_eq!(projection.facts.answer.kind, ChatAnswerKind::None);
        assert!(projection.facts.occurrences.is_empty());
        assert!(projection
            .facts
            .choice
            .as_ref()
            .expect("choice")
            .tool_calls
            .calls
            .is_empty());

        let exact = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":""}}]},"finish_reason":null}]}"#;
        assert!(project(&mut new_codec(true), exact).facts.semantic.tool);

        // The last case-insensitive name replaces the earlier raw name value.
        let shadowed = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"f","Name":""}}]},"finish_reason":null}]}"#;
        assert!(!project(&mut new_codec(true), shadowed).facts.semantic.tool);
        let restored = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"Name":"","name":"f"}}]},"finish_reason":null}]}"#;
        assert!(project(&mut new_codec(true), restored).facts.semantic.tool);

        // A malformed folded member fails the struct decode and claims nothing.
        let malformed = r#"{"choices":[{"index":0,"delta":{"Tool_Calls":[{"Function":42}]},"finish_reason":null}]}"#;
        let projection = project(&mut new_codec(true), malformed);
        assert!(!projection.facts.semantic.tool);
        assert!(projection.facts.choice.is_some());
    }

    #[test]
    fn semantic_tool_function_aliases_merge_in_wire_order() {
        for (members, want) in [
            (
                r#""function":{"name":"f"},"Function":{"arguments":""}"#,
                true,
            ),
            (r#""Function":{"Name":"f"},"function":{}"#, true),
            (r#""function":{"name":"f"},"Function":{"Name":null}"#, false),
            (
                r#""function":{"name":"f"},"Function":null,"FUNCTION":{}"#,
                false,
            ),
            (r#""function":null,"Function":{"Name":"f"}"#, true),
            (r#""Function":42,"function":{"name":"f"}"#, false),
            (
                r#""function":{"name":"f"},"Function":{"Name":42,"Arguments":"{}"}"#,
                true,
            ),
            (r#""function":{"name":"f"},"Function":{"Name":42}"#, false),
            (r#""function":{}"#, false),
        ] {
            let frame = format!(
                r#"{{"choices":[{{"index":0,"delta":{{"tool_calls":[{{"index":0,{members}}}]}}}}]}}"#
            );
            let projection = project(&mut new_codec(true), &frame);
            assert_eq!(projection.facts.semantic.tool, want, "{members}");
            assert!(projection.facts.occurrences.is_empty());
            assert_eq!(projection.output, ChatOutput::Unchanged);
        }
    }

    #[test]
    fn semantic_tool_call_aliases_reuse_nonempty_slice_slots() {
        for (aliases, want) in [
            (r#""Tool_Calls":[{"Function":{"Arguments":""}}]"#, true),
            (r#""Tool_Calls":[null]"#, true),
            (r#""Tool_Calls":[],"TOOL_CALLS":[{}]"#, false),
            (r#""Tool_Calls":null,"TOOL_CALLS":[{}]"#, false),
            (r#""Tool_Calls":[false],"TOOL_CALLS":[{}]"#, false),
            (
                r#""Tool_Calls":false,"TOOL_CALLS":[{"Function":{"Name":"f"}}]"#,
                false,
            ),
        ] {
            let frame = format!(
                r#"{{"choices":[{{"index":0,"delta":{{"tool_calls":[{{"index":0,"function":{{"name":"f"}}}}],{aliases}}}}}]}}"#
            );
            assert_eq!(
                project(&mut new_codec(true), &frame).facts.semantic.tool,
                want,
                "{aliases}"
            );
        }
        let regrown = r#"{"choices":[{"index":0,"delta":{"Tool_Calls":[{},{"Function":{"Name":"f"}}],"TOOL_CALLS":[{}],"tool_Calls":[{},{}]}}]}"#;
        assert!(project(&mut new_codec(true), regrown).facts.semantic.tool);
    }

    #[test]
    fn semantic_tool_choices_aliases_merge_map_slots_and_validate_all_choices() {
        let choice = r#"{"index":0,"delta":{"Tool_Calls":[{"Function":{"Name":"f"}}]}}"#;
        for (members, want) in [
            (format!(r#""choices":[{choice}],"Choices":[{{}}]"#), true),
            (format!(r#""choices":[{choice}],"Choices":[null]"#), false),
            (format!(r#""Choices":[false],"choices":[{choice}]"#), false),
            (
                format!(r#""choices":[],"Choices":[{choice}],"usage":{{}}"#),
                true,
            ),
            (
                format!(
                    r#""choices":[{{"index":0,"delta":{{}}}}],"Choices":[{{"delta":{{"Tool_Calls":false}}}},{choice}]"#
                ),
                true,
            ),
        ] {
            let frame = format!("{{{members}}}");
            assert_eq!(
                project(&mut new_codec(true), &frame).facts.semantic.tool,
                want,
                "{members}"
            );
        }
    }

    #[test]
    fn semantic_tool_aliases_follow_go_map_order_after_normalization() {
        for delta in [
            r#""choices":[{"index":0,"delta":{"content":[],"tool_calls":[{"index":0,"function":{"name":"f"}}],"Tool_Calls":null}}]"#,
            r#""choices":[{"index":0,"delta":{"content":[],"tool_calls":[{"index":0,"function":{"name":"f"}}]}}],"Choices":null"#,
        ] {
            let frame = format!("{{{delta}}}");
            let projection = project(&mut new_codec(true), &frame);
            assert!(projection.facts.semantic.tool, "{delta}");
            assert!(projection.rewritten().is_some());
        }
    }

    #[test]
    fn answer_timing_marks_legacy_tool_and_audio_shapes() {
        let legacy_tool = r#"{"choices":[{"index":0,"delta":{"content":"x","function_call":{"name":"f","arguments":"{}"}},"finish_reason":null}]}"#;
        let facts = project(&mut new_codec(true), legacy_tool).facts;
        assert!(facts.answer.text);
        assert_eq!(facts.answer.kind, ChatAnswerKind::Tool);
        assert!(facts.semantic.content);
        assert!(!facts.semantic.tool);

        let audio = r#"{"choices":[{"index":0,"delta":{"content":"x","audio":{"data":"y"}},"finish_reason":null}]}"#;
        let facts = project(&mut new_codec(true), audio).facts;
        assert_eq!(facts.answer.kind, ChatAnswerKind::Unsupported);
        assert!(facts.answer.text);
    }

    #[test]
    fn refusal_text_is_answer_evidence_but_not_semantic_output() {
        let body =
            r#"{"choices":[{"index":0,"delta":{"refusal":"cannot"},"finish_reason":"stop"}]}"#;
        let projection = project(&mut new_codec(true), body);
        let facts = &projection.facts;
        assert!(facts.answer.text);
        assert_eq!(facts.answer.kind, ChatAnswerKind::Text);
        assert!(facts.semantic.refusal);
        assert!(!facts.semantic.has_output());
        assert!(facts.semantic.answer_or_tool());
        let occurrence = facts
            .occurrences
            .iter()
            .find(|occurrence| occurrence.kind == ChatOccurrenceKind::Refusal)
            .expect("refusal occurrence");
        assert_eq!(occurrence.field, ChatOccurrenceField::Refusal);
        assert_eq!(occurrence.field_name, "refusal");
        assert_eq!(occurrence.value, "cannot");
        assert_eq!(projection.output, ChatOutput::Unchanged);
    }

    #[test]
    fn occurrences_carry_exact_field_identities() {
        let frame = r#"{"choices":[{"index":0,"delta":{"content":"a","reasoning_content":"b","tool_calls":[{"index":0,"id":"call-a","function":{"name":"f","arguments":"{}"}},{"index":1,"function":{"name":"g","arguments":""}}]},"finish_reason":null}]}"#;
        let mut codec = new_codec(true);
        let facts = project(&mut codec, frame).facts;
        assert_eq!(facts.occurrences.len(), 3);
        let text = &facts.occurrences[0];
        assert_eq!(text.kind, ChatOccurrenceKind::Text);
        assert_eq!(text.field, ChatOccurrenceField::Content);
        assert_eq!(text.field_name, "content");
        assert_eq!(text.container, ChatContainerKind::Delta);
        assert_eq!(text.choice, 0);
        assert_eq!(text.value, "a");
        let thinking = &facts.occurrences[1];
        assert_eq!(thinking.kind, ChatOccurrenceKind::Thinking);
        assert_eq!(thinking.field, ChatOccurrenceField::ReasoningContent);
        assert_eq!(thinking.field_name, "reasoning_content");
        assert_eq!(thinking.value, "b");
        let arguments = &facts.occurrences[2];
        assert_eq!(arguments.kind, ChatOccurrenceKind::ToolArguments);
        assert_eq!(arguments.field, ChatOccurrenceField::ToolArguments);
        assert_eq!(arguments.field_name, "arguments");
        assert_eq!(arguments.tool, Some(0));
        assert_eq!(arguments.call, Some(0));
        assert_eq!(arguments.value, "{}");

        let nonstream = r#"{"choices":[{"index":0,"message":{"role":"assistant","content":"a","tool_calls":[{"id":"call-a","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}"#;
        let facts = project(&mut new_codec(false), nonstream).facts;
        let arguments = facts
            .occurrences
            .iter()
            .find(|occurrence| occurrence.kind == ChatOccurrenceKind::ToolArguments)
            .expect("argument occurrence");
        assert_eq!(arguments.tool, None);
        assert_eq!(arguments.call, Some(0));
    }

    #[test]
    fn choice_and_tool_index_rules_match_the_legacy_validator() {
        let mut codec = new_codec(true);
        let multiple = r#"{"choices":[{"index":0,"delta":{},"finish_reason":null},{"index":0,"delta":{},"finish_reason":null}]}"#;
        assert_eq!(
            shape_error(codec.project(multiple.as_bytes())).issue,
            ChatShapeIssue::ChoicesCount
        );
        let negative = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":-1,"function":{"name":"f"}}]},"finish_reason":null}]}"#;
        assert_eq!(
            shape_error(codec.project(negative.as_bytes())).issue,
            ChatShapeIssue::ToolIndexInvalid
        );
        let index_one = r#"{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"name":"f"}}]},"finish_reason":null}]}"#;
        let facts = project(&mut codec, index_one).facts;
        assert_eq!(
            facts.choice.as_ref().expect("choice").tool_calls.calls[0].index,
            Some(1)
        );
    }
}
