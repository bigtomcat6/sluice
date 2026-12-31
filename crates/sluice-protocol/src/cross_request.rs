// SPDX-License-Identifier: Apache-2.0
//! Cross-protocol translation of inbound requests.
//!
//! The codec follows the pinned Sluice request matrix for the three native
//! conversation protocols. It never re-reads the inbound body as a whole: the
//! caller already built one [`RequestSnapshot`], and only the top-level fields
//! this translation needs are decoded here. Nested conversation items are
//! decoded once into a compact [`RequestIr`]. The IR never retains the source
//! JSON document.
//!
//! Sluice's request conversion is strict: a value that the target protocol
//! cannot spell exactly is an error, not a silent drop. The shared OpenAI hint
//! fields are the exception: a target without the member drops the hint rather
//! than reinterpreting it, matching the gateway's recorded loss. This module
//! has no loss list, so the same unrepresentable cases return [`AdapterError`].

use std::borrow::Cow;
use std::cell::{Ref, RefCell};
use std::collections::{HashMap, HashSet};
use std::fmt;

use serde::de::{self, MapAccess, Visitor};
use serde::ser::{SerializeMap, SerializeSeq, Serializer};
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;
use serde_json::{json, Map, Number, Value};

use crate::adapter::{AdapterConversion, AdapterError};
use crate::media::{
    self, AudioPart, DocumentPart, ImagePart, VideoPart, DOCUMENT_PDF, DOCUMENT_TEXT, VIDEO_MP4,
};
use crate::protocol::Protocol;
use crate::snapshot::{
    decode_number_tokens, strict_json_value, BodyOverrides, NumberTokenSource, RequestSnapshot,
    StrictJsonError,
};

mod public;
pub use public::{
    encode_public_request, inspect_public_request, prepare_public_request, BorrowedRequestImage,
    BorrowedRequestPart, BorrowedRequestThinking, PublicRequestOptions, PublicRequestOutcome,
    PublicRequestPlan, RequestView,
};

/// Selected conversion keeps ordinary i64s inline. Other numbers live in a
/// per-call raw token table, indexed by the unsigned range above i64::MAX.
/// That range cannot contain an input integer in the selected IR: even a
/// literal in the reserved range is interned. The typed integer readers and
/// wire serializers below are the only consumers of these handles.
#[derive(Clone, Default)]
struct RequestNumbers {
    tokens: Option<RefCell<Vec<Box<RawValue>>>>,
    admit_source: bool,
}

impl RequestNumbers {
    const FIRST_HANDLE: u64 = i64::MAX as u64 + 1;

    fn exact() -> Self {
        Self {
            tokens: Some(RefCell::new(Vec::new())),
            admit_source: false,
        }
    }

    fn exact_admitted() -> Self {
        Self {
            admit_source: true,
            ..Self::exact()
        }
    }

    fn decode(&self, raw: &str) -> Result<Value, StrictJsonError> {
        let Some(tokens) = &self.tokens else {
            return strict_json_value(raw);
        };
        Self::decode_exact(
            raw,
            tokens,
            NumberTokenSource::SelectedBody,
            self.admit_source,
        )
    }

    fn decode_exact(
        raw: &str,
        tokens: &RefCell<Vec<Box<RawValue>>>,
        source: NumberTokenSource,
        admitted: bool,
    ) -> Result<Value, StrictJsonError> {
        let mut tokens = tokens.borrow_mut();
        let mut invalid_number = false;
        let value = decode_number_tokens(raw, source, |raw| {
            if raw != "-0" {
                if let Ok(integer) = raw.parse::<i64>() {
                    return integer.into();
                }
            }
            if admitted && serde_json::from_str::<Number>(raw).is_err() {
                invalid_number = true;
            }
            let handle = Self::FIRST_HANDLE + tokens.len() as u64;
            let raw = serde_json::from_str::<&RawValue>(raw).expect("validated number token");
            tokens.push(raw.to_owned());
            handle.into()
        })?;
        if invalid_number {
            return Err(StrictJsonError::Invalid);
        }
        Ok(value)
    }

    /// Configured values use the override depth limit, not the client body's.
    /// Exact decoding protects the handle range; legacy decoding keeps
    /// `serde_json` semantics, including last-key-wins for duplicate members.
    fn decode_override(&self, raw: &str) -> Result<Value, StrictJsonError> {
        if let Some(tokens) = &self.tokens {
            Self::decode_exact(raw, tokens, NumberTokenSource::BodyOverride, false)
        } else {
            serde_json::from_str(raw).map_err(|_| StrictJsonError::Invalid)
        }
    }

    fn raw(&self, number: &Number) -> Option<Ref<'_, RawValue>> {
        let index = usize::try_from(number.as_u64()?.checked_sub(Self::FIRST_HANDLE)?).ok()?;
        Ref::filter_map(self.tokens.as_ref()?.borrow(), |tokens| {
            tokens.get(index).map(Box::as_ref)
        })
        .ok()
    }

    fn integer(&self, value: &Value) -> Option<i64> {
        let number = value.as_number()?;
        number.as_i64().or_else(|| {
            let raw = self.raw(number)?;
            if self.admit_source && raw.get() == "-0" {
                return None;
            }
            raw.get().parse().ok()
        })
    }

    // Embedded JSON is serialized as data, not as a protocol envelope.
    fn json_text(&self, value: &Value) -> serde_json::Result<String> {
        if self.tokens.is_some() {
            serde_json::to_string(&RequestWire {
                value,
                numbers: self,
                thinking_order: false,
            })
        } else {
            serde_json::to_string(value)
        }
    }
}

struct RequestFields<'s, 'a> {
    snapshot: &'s RequestSnapshot<'a>,
    numbers: &'s RequestNumbers,
}

impl<'a> std::ops::Deref for RequestFields<'_, 'a> {
    type Target = RequestSnapshot<'a>;

    fn deref(&self) -> &Self::Target {
        self.snapshot
    }
}

/// One user or assistant turn in the shared request representation.
#[derive(Debug, Clone, PartialEq)]
pub struct RequestMessage {
    pub role: RequestRole,
    pub parts: Vec<RequestPart>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RequestRole {
    System,
    User,
    Assistant,
}

/// Responses assistant-message phase replay data. `Null` is an explicit JSON
/// null, `Value` is the exact phase string, and an absent `Option` is an
/// omitted member.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RequestPhase {
    Null,
    Value(String),
}

/// A conversation part. Media parts keep exactly one shared source form; a
/// target that cannot spell that source is rejected rather than stripped.
#[derive(Debug, Clone, PartialEq)]
pub enum RequestPart {
    Text {
        text: String,
        /// Responses assistant-message replay bookkeeping: an explicit JSON
        /// null or a phase string. Absent when None.
        phase: Option<RequestPhase>,
        /// A Gemini `thoughtSignature` attached to this visible part. Only
        /// Gemini can carry it back on the same part; a cross target refuses
        /// rather than dropping it or reclassifying the text as reasoning.
        signature: String,
    },
    Thinking(ThinkingPart),
    ToolCall(ToolCallPart),
    ToolResult(ToolResultPart),
    Image(ImagePart),
    Document(DocumentPart),
    Audio(AudioPart),
    Video(VideoPart),
}

impl RequestPart {
    fn text(text: impl Into<String>) -> Self {
        Self::Text {
            text: text.into(),
            phase: None,
            signature: String::new(),
        }
    }
}

#[derive(Debug, Clone, PartialEq)]
pub struct ThinkingPart {
    pub text: String,
    /// A provider item ID that only a Responses replay can carry.
    pub id: String,
    /// An opaque provider signature that may only return to its origin.
    pub signature: String,
    /// Sealed reasoning bytes that may only return to their origin.
    pub opaque: String,
    pub origin: Option<Protocol>,
}

#[derive(Debug, Clone, PartialEq)]
pub struct ToolCallPart {
    pub id: String,
    pub name: String,
    /// Parsed object arguments, when the source carried a JSON object.
    pub args: Option<Value>,
    /// The exact string a string-argument protocol supplied.
    pub args_text: String,
    /// A Gemini `thoughtSignature` attached to this function-call part.
    pub signature: String,
    /// True when this is a Responses custom tool call. A Chat target still
    /// receives a function tool call; a Messages or other target refuses it
    /// because only Chat has the agreed custom-tool function spelling.
    pub custom: bool,
}

#[derive(Debug, Clone, PartialEq)]
pub struct ToolResultPart {
    pub call_id: String,
    pub name: String,
    pub content: Vec<RequestPart>,
    pub is_error: bool,
    /// A Responses custom result must answer a custom tool call.
    pub custom: bool,
    /// The source spelled its content as an array rather than a string. Only a
    /// Chat source records this, because a same-protocol Chat replay preserves
    /// the array form (including a synthesized tool-image note).
    pub content_is_array: bool,
}

#[derive(Debug, Clone, PartialEq)]
pub struct RequestTool {
    pub name: String,
    pub description: String,
    pub parameters: Value,
    pub strict: Option<bool>,
    /// True when this Chat function declaration exposes a Responses custom
    /// tool. A Chat target accepts it; every other target refuses the source
    /// rather than presenting the custom input as an ordinary JSON schema.
    pub custom: bool,
    /// True when the source custom tool carried a grammar/text format. The
    /// format is not representable on Chat and is counted once as a hint.
    pub custom_format: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RequestToolChoice {
    Auto,
    None,
    Required,
    Tool(String),
}

/// The requested reasoning control, in the protocol-independent form Sluice
/// uses. `Effort("none")` is distinct from `Disabled` because Chat spells the
/// former `reasoning_effort` and Messages maps it to `thinking.disabled`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RequestReasoning {
    Disabled,
    Budget(i64),
    Effort(String),
    Adaptive,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RequestFormatKind {
    Text,
    JsonObject,
    JsonSchema,
}

#[derive(Debug, Clone, PartialEq)]
pub struct RequestFormat {
    pub kind: RequestFormatKind,
    pub name: String,
    pub description: String,
    pub schema: Option<Value>,
    pub strict: Option<bool>,
}

/// One value-free unknown-field location on an accepted request.
///
/// `path` is an RFC 6901 JSON Pointer into the source body. It is built from
/// member names only, never from the member values, and `~`/`/` are escaped.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct UnknownField {
    pub path: String,
}

const MAX_UNKNOWN_PATH_SEGMENTS: usize = 64;

#[derive(Clone, Copy)]
enum UnknownPathSegment {
    Key(&'static str),
    Index(usize),
}

/// Fixed schema positions for a source variant the shared request IR has no
/// recognized form for. A skip is tolerated while another usable sibling
/// remains; the path is reported only when the whole request has no usable
/// payload left. It is a fixed member pattern, never a source key or value.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum RequestSchema {
    ChatMessageRole,
    ChatContentType,
    ChatToolCallType,
    ChatToolType,
    ChatToolChoiceType,
    ChatResponseFormatType,
    ResponsesItemType,
    ResponsesRole,
    ResponsesContentType,
    ResponsesToolType,
    ResponsesTextFormatType,
    ResponsesReasoningType,
    MessagesRole,
    MessagesBlockType,
    MessagesSystemType,
    MessagesToolType,
    MessagesThinkingType,
    MessagesSourceType,
    GeminiContentRole,
    GeminiPartType,
    GeminiToolChoiceMode,
    GeminiResponseMimeType,
    GeminiThinkingLevel,
    OllamaMessageRole,
    OllamaToolCallType,
    OllamaToolType,
    OllamaResponseFormatType,
}

impl RequestSchema {
    fn category(self) -> &'static str {
        match self {
            Self::ChatMessageRole
            | Self::ResponsesRole
            | Self::MessagesRole
            | Self::GeminiContentRole
            | Self::OllamaMessageRole => "message",
            Self::ChatContentType
            | Self::ResponsesContentType
            | Self::ResponsesReasoningType
            | Self::MessagesBlockType
            | Self::MessagesSystemType
            | Self::GeminiPartType => "content",
            Self::ChatToolCallType | Self::ChatToolType | Self::OllamaToolType => {
                "tool declaration"
            }
            Self::ChatToolChoiceType
            | Self::ResponsesToolType
            | Self::MessagesToolType
            | Self::GeminiToolChoiceMode
            | Self::OllamaToolCallType => "tool",
            Self::ChatResponseFormatType
            | Self::ResponsesTextFormatType
            | Self::GeminiResponseMimeType
            | Self::OllamaResponseFormatType => "response format",
            Self::ResponsesItemType => "input item",
            Self::MessagesThinkingType | Self::GeminiThinkingLevel => "configuration",
            Self::MessagesSourceType => "content source",
        }
    }

    fn path(self) -> &'static str {
        match self {
            Self::ChatMessageRole => "messages[].role",
            Self::ChatContentType => "messages[].content[].type",
            Self::ChatToolCallType => "messages[].tool_calls[].type",
            Self::ChatToolType => "tools[].type",
            Self::ChatToolChoiceType => "tool_choice.type",
            Self::ChatResponseFormatType => "response_format.type",
            Self::ResponsesItemType => "input[].type",
            Self::ResponsesRole => "input[].role",
            Self::ResponsesContentType => "input[].content[].type",
            Self::ResponsesReasoningType => "input[].summary[].type",
            Self::ResponsesToolType => "tools[].type",
            Self::ResponsesTextFormatType => "text.format.type",
            Self::MessagesRole => "messages[].role",
            Self::MessagesBlockType => "messages[].content[].type",
            Self::MessagesSystemType => "system[].type",
            Self::MessagesToolType => "tools[].type",
            Self::MessagesThinkingType => "thinking.type",
            Self::MessagesSourceType => "content[].source.type",
            Self::GeminiContentRole => "contents[].role",
            Self::GeminiPartType => "contents[].parts[]",
            Self::GeminiToolChoiceMode => "toolConfig.functionCallingConfig.mode",
            Self::GeminiResponseMimeType => "generationConfig.responseMimeType",
            Self::GeminiThinkingLevel => "generationConfig.thinkingConfig.thinkingLevel",
            Self::OllamaMessageRole => "messages[].role",
            Self::OllamaToolCallType => "messages[].tool_calls[].type",
            Self::OllamaToolType => "tools[].type",
            Self::OllamaResponseFormatType => "format",
        }
    }
}

/// Sorted, deduplicated unknown member paths found while decoding one request.
///
/// The sink is stack-only on a clean request: its path stack is a fixed array
/// and `finish` returns an empty `Vec` without allocating. A path string is
/// built only when an unknown member is actually found.
///
/// It also records the first skipped semantic variant and whether any usable
/// payload survived, so the decoder can fail once with a fixed category and
/// schema path instead of rejecting a future variant beside usable siblings.
struct UnknownFields {
    fields: Vec<UnknownField>,
    segments: [Option<UnknownPathSegment>; MAX_UNKNOWN_PATH_SEGMENTS],
    depth: usize,
    skipped: Option<RequestSchema>,
    usable: bool,
    present: bool,
    strict_image_error: Option<AdapterError>,
}

impl Default for UnknownFields {
    fn default() -> Self {
        Self {
            fields: Vec::new(),
            segments: [None; MAX_UNKNOWN_PATH_SEGMENTS],
            depth: 0,
            skipped: None,
            usable: false,
            present: false,
            strict_image_error: None,
        }
    }
}

impl UnknownFields {
    fn push_key(&mut self, key: &'static str) {
        self.push(UnknownPathSegment::Key(key));
    }

    fn push_index(&mut self, index: usize) {
        self.push(UnknownPathSegment::Index(index));
    }

    fn push(&mut self, segment: UnknownPathSegment) {
        if self.depth < MAX_UNKNOWN_PATH_SEGMENTS {
            self.segments[self.depth] = Some(segment);
        }
        self.depth = self.depth.saturating_add(1);
    }

    fn pop(&mut self) {
        self.depth = self.depth.saturating_sub(1);
    }

    /// One future semantic variant was skipped. Remember the first fixed
    /// schema position in case no usable payload survives.
    fn skip(&mut self, schema: RequestSchema) {
        if self.skipped.is_none() {
            self.skipped = Some(schema);
        }
    }

    /// At least one recognized message, part, item or system field survived.
    fn usable(&mut self) {
        self.usable = true;
    }

    /// One non-null conversation entry was present, even if it was skipped.
    fn present(&mut self) {
        self.present = true;
    }

    fn skip_unknown_variant(&mut self, _object: &Map<String, Value>, schema: RequestSchema) {
        // The whole variant is unknown. Its member names are not sibling
        // diagnostics for a recognized object, so only the schema position is
        // retained for a possible no-usable-payload failure.
        self.skip(schema);
    }

    /// Record one unknown member at the current path.
    fn record(&mut self, key: &str) {
        let mut path = String::with_capacity(32);
        for segment in self.segments[..self.depth.min(MAX_UNKNOWN_PATH_SEGMENTS)]
            .iter()
            .flatten()
        {
            path.push('/');
            match segment {
                UnknownPathSegment::Key(key) => path.push_str(key),
                UnknownPathSegment::Index(index) => {
                    use std::fmt::Write as _;
                    let _ = write!(path, "{index}");
                }
            }
        }
        path.push('/');
        for character in key.chars() {
            match character {
                '~' => path.push_str("~0"),
                '/' => path.push_str("~1"),
                other => path.push(other),
            }
        }
        self.fields.push(UnknownField { path });
    }

    /// Note every member of `object` outside `allowed` as an unknown sibling.
    fn strip(&mut self, object: &Map<String, Value>, allowed: &[&str]) {
        for key in object.keys() {
            if !allowed.contains(&key.as_str()) {
                self.record(key);
            }
        }
    }

    /// Strip unknown siblings while keeping a known-but-unrepresentable member
    /// for the codec's existing explicit refusal.
    fn strip_refused(
        &mut self,
        object: &Map<String, Value>,
        allowed: &[&str],
        refused: &[&str],
        what: &str,
    ) -> Result<(), AdapterError> {
        for key in object.keys() {
            if allowed.contains(&key.as_str()) {
                continue;
            }
            if refused.contains(&key.as_str()) {
                return Err(AdapterError::unsupported(format!(
                    "{what} contains an unsupported field"
                )));
            }
            self.record(key);
        }
        Ok(())
    }

    /// Record only genuinely unknown members, leaving known-but-refused
    /// members for the decoder's explicit refusal.
    fn note(&mut self, object: &Map<String, Value>, allowed: &[&str], refused: &[&str]) {
        for key in object.keys() {
            if allowed.contains(&key.as_str()) || refused.contains(&key.as_str()) {
                continue;
            }
            self.record(key);
        }
    }

    fn finish(mut self) -> Vec<UnknownField> {
        self.fields
            .sort_unstable_by(|left, right| left.path.cmp(&right.path));
        self.fields.dedup_by(|left, right| left.path == right.path);
        self.fields
    }
}

/// A decoded request in the shared representation. It contains only the
/// conversation and request controls a target encoder can use; it does not
/// retain any part of the original body apart from value-free unknown-member
/// paths kept as diagnostics.
#[derive(Debug, Clone, PartialEq, Default)]
pub struct RequestIr {
    pub model: String,
    pub stream: bool,
    pub system: Vec<RequestPart>,
    pub messages: Vec<RequestMessage>,
    pub tools: Vec<RequestTool>,
    pub tool_choice: Option<RequestToolChoice>,
    pub parallel_tool_calls: Option<bool>,
    pub max_tokens: Option<i64>,
    pub temperature: Option<Number>,
    pub top_p: Option<Number>,
    pub top_k: Option<i64>,
    pub stop: Vec<String>,
    pub seed: Option<i64>,
    pub presence_penalty: Option<Number>,
    pub frequency_penalty: Option<Number>,
    pub reasoning: Option<RequestReasoning>,
    /// A Responses reasoning summary. It has no exact Chat or Messages
    /// spelling, so a cross target drops it as a hint.
    pub reasoning_summary: Option<String>,
    /// Responses `reasoning.context`. Responses replays it exactly; the other
    /// conversation protocols cannot express which turns contribute reasoning,
    /// so those targets drop it with a counted observation.
    pub reasoning_context: Option<String>,
    /// Messages `context_management`. A Messages target receives the exact
    /// object; every other target has no equivalent and counts each edit.
    pub context_management: Option<Value>,
    pub response_format: Option<RequestFormat>,
    /// Chat/Responses verbosity hint.
    pub verbosity: Option<String>,
    /// Shared OpenAI hint fields. They are carried where the target spells
    /// them and dropped, never reinterpreted, where it has no member.
    pub prompt_cache_key: Option<String>,
    /// Responses/Chat prompt-cache options object. A Chat target keeps only the
    /// wire-common `mode` and `ttl:"30m"` members; a Responses target keeps the
    /// whole object. Empty objects are omitted from the IR.
    pub prompt_cache_options: Option<Value>,
    /// Deprecated OpenAI prompt-cache retention. Both OpenAI targets that this
    /// codec writes carry it; every other target drops it.
    pub prompt_cache_retention: Option<String>,
    pub safety_identifier: Option<String>,
    pub user: Option<String>,
    pub metadata: Option<Value>,
    /// Codex Responses client metadata; only a Responses target can spell it.
    pub client_metadata: Option<Value>,
    pub service_tier: Option<String>,
    pub store: Option<bool>,
    /// The only Responses `include` member this codec accepts.
    pub include_encrypted: bool,
    /// The reversible flattening map built while decoding Responses namespace
    /// and custom tools. Empty for every request without either.
    pub tool_names: crate::tool_names::ToolNameMap,
    /// Sorted, deduplicated RFC 6901 paths of protocol-owned members dropped
    /// because this codec did not know them. Values are never retained.
    pub unknown_fields: Vec<UnknownField>,
}

impl RequestIr {
    fn from_source(stream: bool, model: String) -> Self {
        Self {
            model,
            stream,
            ..Self::default()
        }
    }

    /// Unknown protocol-owned members stripped from this source request.
    ///
    /// Paths are RFC 6901 JSON Pointers, sorted and deduplicated. They contain
    /// member names only; no source value is retained.
    pub fn unknown_fields(&self) -> &[UnknownField] {
        &self.unknown_fields
    }
}

/// Whether this IR carries an ordinary Messages tool name that the flat Chat
/// or Responses target must shorten. The scan allocates nothing so every
/// request without a long name keeps its existing borrowed/conversion cost.
pub(crate) fn messages_tool_names_need_alias(ir: &RequestIr) -> bool {
    let long = crate::tool_names::plain_tool_name_needs_alias;
    ir.tools.iter().any(|tool| !tool.custom && long(&tool.name))
        || matches!(
            &ir.tool_choice,
            Some(RequestToolChoice::Tool(name)) if long(name)
        )
        || ir
            .messages
            .iter()
            .flat_map(|message| message.parts.iter())
            .any(|part| {
                matches!(
                    part,
                    RequestPart::ToolCall(call) if !call.custom && long(&call.name)
                )
            })
}

/// The one field-shaped refusal for a generated long Messages tool alias
/// that conflicts with another wire tool identity.
pub(crate) fn messages_tool_name_collision() -> AdapterError {
    AdapterError::unsupported_field(
        "tools",
        "long tool names collide with an existing tool name",
    )
}

/// Shorten every long ordinary tool name in one Messages IR exactly once.
/// Declaration, named tool choice and replayed tool_use history share one
/// attempt-local map. A generated alias that matches any other tool identity
/// in the request (including an undeclared history name or a literal named
/// choice) is refused rather than conflating two names.
pub(crate) fn apply_messages_tool_name_aliases(ir: &mut RequestIr) -> Result<(), AdapterError> {
    if !messages_tool_names_need_alias(ir) {
        return Ok(());
    }
    let long = crate::tool_names::plain_tool_name_needs_alias;
    let mut aliases: std::collections::BTreeMap<String, String> = std::collections::BTreeMap::new();
    let mut literals: std::collections::BTreeSet<String> = std::collections::BTreeSet::new();
    {
        let mut collect = |name: &str| {
            if long(name) {
                let alias = crate::tool_names::shorten_plain_tool_name(name)
                    .expect("a long ordinary name has a deterministic alias");
                aliases.insert(name.to_string(), alias);
            } else {
                literals.insert(name.to_string());
            }
        };
        for tool in &ir.tools {
            if !tool.custom {
                collect(&tool.name);
            }
        }
        if let Some(RequestToolChoice::Tool(name)) = &ir.tool_choice {
            collect(name);
        }
        for message in &ir.messages {
            for part in &message.parts {
                if let RequestPart::ToolCall(call) = part {
                    if !call.custom {
                        collect(&call.name);
                    }
                }
            }
        }
    }
    let collision = messages_tool_name_collision;
    let mut seen_aliases: std::collections::BTreeSet<&str> = std::collections::BTreeSet::new();
    for alias in aliases.values() {
        if literals.contains(alias) || !seen_aliases.insert(alias.as_str()) {
            return Err(collision());
        }
    }
    for tool in &mut ir.tools {
        if !tool.custom {
            if let Some(alias) = aliases.get(tool.name.as_str()) {
                tool.name = alias.clone();
            }
        }
    }
    if let Some(RequestToolChoice::Tool(name)) = &mut ir.tool_choice {
        if let Some(alias) = aliases.get(name.as_str()) {
            *name = alias.clone();
        }
    }
    for message in &mut ir.messages {
        for part in &mut message.parts {
            if let RequestPart::ToolCall(call) = part {
                if !call.custom {
                    if let Some(alias) = aliases.get(call.name.as_str()) {
                        call.name = alias.clone();
                    }
                }
            }
        }
    }
    for (original, alias) in &aliases {
        if !ir
            .tool_names
            .insert(alias.clone(), String::new(), original.clone())
            && ir.tool_names.restore(alias) != Some(("", original.as_str()))
        {
            return Err(collision());
        }
    }
    Ok(())
}

/// Top-level members each source codec consumes. The pinned Sluice codecs
/// reject every other top-level member instead of dropping it, so an option
/// that cannot be carried is never silently accepted.
const CHAT_REQUEST_FIELDS: &[&str] = &[
    "model",
    "stream",
    "stream_options",
    "n",
    "messages",
    "tools",
    "tool_choice",
    "parallel_tool_calls",
    "max_tokens",
    "max_completion_tokens",
    "temperature",
    "top_p",
    "presence_penalty",
    "frequency_penalty",
    "top_k",
    "seed",
    "stop",
    "response_format",
    "reasoning_effort",
    "verbosity",
    "textVerbosity",
    "prompt_cache_key",
    "prompt_cache_options",
    "prompt_cache_retention",
    "safety_identifier",
    "user",
    "metadata",
    "service_tier",
    "store",
];

const RESPONSES_REQUEST_FIELDS: &[&str] = &[
    "model",
    "stream",
    "previous_response_id",
    "conversation",
    "prompt",
    "item_reference",
    "store",
    "background",
    "include",
    "stream_options",
    "instructions",
    "input",
    "tools",
    "tool_choice",
    "parallel_tool_calls",
    "max_output_tokens",
    "temperature",
    "top_p",
    "reasoning",
    "text",
    "reasoning_effort",
    "verbosity",
    "textVerbosity",
    "prompt_cache_key",
    "prompt_cache_options",
    "prompt_cache_retention",
    "safety_identifier",
    "user",
    "metadata",
    "client_metadata",
    "service_tier",
];

const MESSAGES_REQUEST_FIELDS: &[&str] = &[
    "model",
    "stream",
    "max_tokens",
    "system",
    "messages",
    "tools",
    "tool_choice",
    "thinking",
    "output_config",
    "context_management",
    "temperature",
    "top_p",
    "top_k",
    "stop_sequences",
    "metadata",
    "safety_identifier",
];

const GEMINI_REQUEST_FIELDS: &[&str] = &[
    "contents",
    "systemInstruction",
    "tools",
    "toolConfig",
    "generationConfig",
    "safetySettings",
];

const OLLAMA_REQUEST_FIELDS: &[&str] = &[
    "model", "stream", "messages", "tools", "format", "options", "think",
];

/// Every request field Go's fixed table may name in a refusal. Anything else is
/// an unknown field and stays anonymous, so a client-chosen extension key never
/// reaches a message or log.
const KNOWN_REQUEST_FIELDS: &[&str] = &[
    "model",
    "stream",
    "messages",
    "input",
    "instructions",
    "system",
    "contents",
    "max_tokens",
    "max_completion_tokens",
    "max_output_tokens",
    "temperature",
    "top_p",
    "top_k",
    "seed",
    "stop",
    "presence_penalty",
    "frequency_penalty",
    "n",
    "tools",
    "tool_choice",
    "parallel_tool_calls",
    "response_format",
    "text",
    "reasoning",
    "reasoning_effort",
    "verbosity",
    "textVerbosity",
    "prompt_cache_key",
    "prompt_cache_options",
    "prompt_cache_retention",
    "safety_identifier",
    "user",
    "metadata",
    "service_tier",
    "store",
    "include",
    "client_metadata",
    "previous_response_id",
    "conversation",
    "prompt",
    "background",
    "item_reference",
    "stream_options",
    "web_search_options",
];

/// Known server-side Chat/Responses tool families. They are not executable
/// client functions; a request that needs them stays an explicit refusal
/// rather than being silently downgraded. A future, unrecognized tool kind is
/// skipped on its own by contrast.
fn server_tool_type(kind: &str) -> bool {
    matches!(
        kind,
        "web_search"
            | "web_search_preview"
            | "file_search"
            | "code_interpreter"
            | "computer_use"
            | "computer_use_preview"
            | "image_generation"
            | "mcp"
            | "local_shell"
    )
}

/// Known hosted Responses output item families. Their content is produced by
/// the provider, not by a client function, so they remain explicit refusals.
fn hosted_responses_item(kind: &str) -> bool {
    matches!(
        kind,
        "web_search_call"
            | "file_search_call"
            | "computer_call"
            | "computer_call_output"
            | "code_interpreter_call"
            | "image_generation_call"
            | "mcp_call"
            | "mcp_list_tools"
            | "mcp_approval_request"
            | "mcp_approval_response"
            | "local_shell_call"
    )
}

/// Known Anthropic server-side blocks are not client conversation content.
fn server_messages_block(kind: &str) -> bool {
    matches!(
        kind,
        "server_tool_use"
            | "web_search_tool_result"
            | "mcp_tool_use"
            | "mcp_tool_result"
            | "container_upload"
            | "bash_code_execution_tool_result"
            | "text_editor_code_execution_tool_result"
    )
}

/// Anthropic server/builtin tool declarations carry a dated or family-prefixed
/// `type` (for example `computer_20241022`). They are not client functions and
/// stay explicit refusals; an arbitrary future `type` is skipped instead.
fn server_messages_tool(kind: &str) -> bool {
    kind.starts_with("computer_")
        || kind.starts_with("bash_")
        || kind.starts_with("text_editor_")
        || kind.starts_with("web_search_")
        || kind.starts_with("code_execution_")
        || kind.starts_with("memory_")
        || matches!(kind, "computer" | "bash" | "text_editor" | "web_search")
}

fn ensure_supported_top_level(
    from: Protocol,
    snapshot: &RequestSnapshot<'_>,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let allowed = match from {
        Protocol::OpenAiChat => CHAT_REQUEST_FIELDS,
        Protocol::OpenAiResponses => RESPONSES_REQUEST_FIELDS,
        Protocol::AnthropicMessages => MESSAGES_REQUEST_FIELDS,
        Protocol::Gemini => GEMINI_REQUEST_FIELDS,
        Protocol::Ollama => OLLAMA_REQUEST_FIELDS,
    };
    for key in snapshot.field_names() {
        if allowed.contains(&key) {
            continue;
        }
        // Target assembly owns these provider-specific Chat thinking controls;
        // they are not inbound source members and are never counted as loss.
        if from == Protocol::OpenAiChat
            && matches!(key, "thinking" | "enable_thinking" | "chat_template_kwargs")
        {
            continue;
        }
        if from == Protocol::OpenAiChat && key == "web_search_options" {
            if snapshot.raw_field(key).is_some_and(raw_is_null) {
                continue;
            }
            return Err(AdapterError::unsupported_field(
                "web_search_options",
                "web_search_options is a semantic tool and cannot be converted",
            ));
        }
        if from == Protocol::Gemini && matches!(key, "model" | "stream" | "cachedContent") {
            // These are refused above when non-null. An explicit null is the
            // omitted form, not a protocol-owned unknown member.
            continue;
        }
        // A known protocol member this source cannot represent stays an
        // explicit refusal. An explicit null is an omitted member, while a
        // genuinely unknown sibling is stripped and reported even when null.
        if KNOWN_REQUEST_FIELDS.contains(&key) {
            if snapshot.raw_field(key).is_some_and(raw_is_null) {
                continue;
            }
            if matches!(from, Protocol::OpenAiChat | Protocol::OpenAiResponses) {
                return Err(AdapterError::unsupported_field(
                    key,
                    format!("request contains an unsupported field: {key}"),
                ));
            }
            return Err(AdapterError::unsupported(
                "request contains an unsupported field",
            ));
        }
        unknown.record(key);
    }
    Ok(())
}

/// The one failure for a request whose every semantic variant was skipped or
/// absent. The diagnostic names the fixed category and schema position only;
/// no source member name or value enters it.
fn request_no_usable_payload(from: Protocol, schema: RequestSchema) -> AdapterError {
    AdapterError::unsupported(format!(
        "{} request has no usable content: unsupported {} at {}",
        from.as_str(),
        schema.category(),
        schema.path()
    ))
}

/// Decode one inbound conversation request from the caller's single snapshot.
///
/// `stream` is the effective mode selected by the caller. It is authoritative
/// for the IR, matching the way the gateway already admits a request once and
/// carries that decision through candidate selection.
pub fn decode_request(
    from: Protocol,
    snapshot: &RequestSnapshot<'_>,
    stream: bool,
) -> Result<RequestIr, AdapterError> {
    let mut losses = RequestLosses::default();
    decode_request_with(
        from,
        &RequestFields {
            snapshot,
            numbers: &RequestNumbers::default(),
        },
        stream,
        true,
        &mut losses,
    )
    .map(|(ir, _)| ir)
}

fn decode_request_with(
    from: Protocol,
    snapshot: &RequestFields<'_, '_>,
    stream: bool,
    admission: bool,
    losses: &mut RequestLosses,
) -> Result<(RequestIr, Option<AdapterError>), AdapterError> {
    let model = snapshot.model().unwrap_or_default();
    let mut ir = RequestIr::from_source(stream, model);
    let mut unknown = UnknownFields::default();
    let responses_input = if from == Protocol::OpenAiResponses {
        if admission {
            Some(
                validate_responses_profile_with(snapshot, responses_stream(snapshot), true)
                    .map_err(AdapterError::invalid_admission)?,
            )
        } else {
            // The gateway already admitted this body; the selected conversion
            // only needs the strictly parsed input value.
            let raw = snapshot
                .raw_field("input")
                .ok_or_else(|| AdapterError::invalid("input is required"))?;
            Some(parse_json_value_with(raw, "input", snapshot.numbers)?)
        }
    } else {
        None
    };
    let fast_validated = match from {
        Protocol::OpenAiChat => decode_chat(snapshot, &mut ir, &mut unknown)?,
        Protocol::OpenAiResponses => {
            decode_responses(
                snapshot,
                &mut ir,
                responses_input.expect("Responses input was read"),
                losses,
                &mut unknown,
            )?;
            false
        }
        Protocol::AnthropicMessages => {
            decode_messages(snapshot, &mut ir, losses, &mut unknown)?;
            false
        }
        Protocol::Gemini => {
            decode_gemini(snapshot, &mut ir, &mut unknown)?;
            false
        }
        Protocol::Ollama => {
            decode_ollama(snapshot, &mut ir, &mut unknown)?;
            false
        }
    };
    ensure_supported_top_level(from, snapshot, &mut unknown)?;
    // Every source form is normalized here. Chat rejects a result that names
    // no earlier call, while the other protocols correlate by name/order. The
    // plain-message fast path has already assigned and validated every ID.
    if !fast_validated {
        assign_tool_call_ids(&mut ir.messages)?;
    }
    if !unknown.usable {
        // A future variant is tolerated only while another usable sibling
        // survives. With nothing usable left, fail once with the fixed schema
        // position instead of forwarding an empty conversation.
        if let Some(schema) = unknown.skipped {
            return Err(request_no_usable_payload(from, schema));
        }
        if !unknown.present {
            return Err(AdapterError::invalid("request has no usable content"));
        }
    }
    let strict_image_error = unknown.strict_image_error.take();
    ir.unknown_fields = unknown.finish();
    losses.add(RequestLoss::UnknownField, ir.unknown_fields.len());
    Ok((ir, strict_image_error))
}

// A reusable source view accepts the cross-wire grammar. Targets outside that
// grammar must see the original admission result, not the normalized MIME.
fn check_original_image_admission(
    source: Protocol,
    target: Protocol,
    error: Option<&AdapterError>,
) -> Result<(), RequestConversionFailure> {
    if let Some(error) = error {
        if source == Protocol::OpenAiResponses && target == source
            || matches!(target, Protocol::Gemini | Protocol::Ollama)
        {
            return Err(RequestConversionError::from_adapter(error.clone()).into());
        }
    }
    Ok(())
}

/// Encode the IR in one of the native conversation protocols.
///
/// The output is deterministic and is serialized as compact JSON. Declarative
/// body overrides are applied last; the model and the stream flag are
/// structural invariants of this codec and cannot be disabled by an override.
/// A Responses target defaults an omitted `store` to `false`, but an explicit
/// client value or override is a real retention control and is preserved. Chat
/// always forces `stream_options.include_usage` when streaming. The OpenAI hint
/// fields (`store` among them) have no Messages member and are omitted there.
pub fn encode_request(
    to: Protocol,
    ir: &RequestIr,
    model: &str,
    overrides: &BodyOverrides,
) -> Result<Vec<u8>, AdapterError> {
    if to == Protocol::OpenAiResponses && overrides.is_empty() {
        if let Some(encoded) =
            encode_responses_direct(ir, model, usize::MAX, &RequestNumbers::default())
        {
            return encoded
                .map_err(|_| AdapterError::invalid("converted request could not be encoded"));
        }
    }
    let value = encode_request_value(to, ir, model, overrides)?;
    let hint = json_size_hint(&value);
    let mut out = Vec::with_capacity(hint.saturating_add(4096));
    write_request_value(&mut out, &value, &RequestNumbers::default())
        .map_err(|_| AdapterError::invalid("converted request could not be encoded"))?;
    Ok(out)
}

/// Write a request value with the one legacy object order the Go seam exposes.
///
/// `serde_json`'s default map is sorted. Its `preserve_order` feature would
/// keep the ordered Go spelling everywhere, but that feature is crate-wide and
/// also changes the stream codecs' allocation profile. Keep the order rule
/// local to request output instead: Go writes the enabled Messages thinking
/// budget as `type` then `budget_tokens`, while every other request object is
/// deterministic by sorted key.
fn write_request_value(
    writer: impl std::io::Write,
    value: &Value,
    numbers: &RequestNumbers,
) -> serde_json::Result<()> {
    serde_json::to_writer(
        writer,
        &RequestWire {
            value,
            numbers,
            thinking_order: true,
        },
    )
}

struct RequestWire<'a> {
    value: &'a Value,
    numbers: &'a RequestNumbers,
    thinking_order: bool,
}

impl<'a> RequestWire<'a> {
    fn member(&self, value: &'a Value) -> Self {
        Self { value, ..*self }
    }
}

impl Serialize for RequestWire<'_> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        match self.value {
            Value::Null => serializer.serialize_unit(),
            Value::Bool(value) => serializer.serialize_bool(*value),
            Value::Number(value) => match self.numbers.raw(value) {
                Some(raw) => raw.serialize(serializer),
                None => value.serialize(serializer),
            },
            Value::String(value) => serializer.serialize_str(value),
            Value::Array(values) => {
                let mut sequence = serializer.serialize_seq(Some(values.len()))?;
                for value in values {
                    sequence.serialize_element(&self.member(value))?;
                }
                sequence.end()
            }
            Value::Object(members) => {
                let mut object = serializer.serialize_map(Some(members.len()))?;
                let budget = members.get("budget_tokens").filter(|_| {
                    self.thinking_order
                        && members.get("type").and_then(Value::as_str) == Some("enabled")
                });
                if let Some(budget) = budget {
                    object.serialize_entry("type", "enabled")?;
                    object.serialize_entry("budget_tokens", &self.member(budget))?;
                    for (key, value) in members {
                        if key != "type" && key != "budget_tokens" {
                            object.serialize_entry(key, &self.member(value))?;
                        }
                    }
                } else {
                    for (key, value) in members {
                        object.serialize_entry(key, &self.member(value))?;
                    }
                }
                object.end()
            }
        }
    }
}

/// Serialize a plain-text/tool Responses request without first building a
/// complete `Value` object tree. Every object in that tree would allocate its
/// own BTreeMap nodes, which dominate the conversion cost for an agent
/// transcript; embedded source subtrees such as tool schemas still arrive as
/// `Value` and are written directly.
/// Returns `None` for media-bearing requests, every refusal, and every shape
/// this focused writer does not cover, so the caller falls back to the general
/// encoder. The general encoder is therefore authoritative for error text and
/// error precedence.
fn encode_responses_direct(
    ir: &RequestIr,
    model: &str,
    limit: usize,
    numbers: &RequestNumbers,
) -> Option<Result<Vec<u8>, RequestConversionError>> {
    if ir_has_media(ir) {
        return None;
    }
    encode_responses_plain(ir, model, limit, numbers)
        .ok()
        .map(LimitedOutput::finish)
}

fn ir_has_media(ir: &RequestIr) -> bool {
    fn has_media(parts: &[RequestPart]) -> bool {
        parts.iter().any(|part| match part {
            RequestPart::Image(_)
            | RequestPart::Document(_)
            | RequestPart::Audio(_)
            | RequestPart::Video(_) => true,
            RequestPart::ToolResult(result) => has_media(&result.content),
            _ => false,
        })
    }
    has_media(&ir.system) || ir.messages.iter().any(|message| has_media(&message.parts))
}

fn encode_responses_plain<'a>(
    ir: &RequestIr,
    model: &str,
    limit: usize,
    numbers: &'a RequestNumbers,
) -> Result<LimitedOutput<'a>, AdapterError> {
    refuse_foreign_signatures(ir, Protocol::OpenAiResponses)?;
    if ir.tools.iter().any(|tool| tool.custom) {
        return Err(AdapterError::unsupported(
            "Responses custom tools cannot be re-emitted on a Responses target",
        ));
    }
    if ir
        .system
        .iter()
        .chain(ir.messages.iter().flat_map(|message| message.parts.iter()))
        .any(|part| matches!(part, RequestPart::Text { phase: Some(_), .. }))
    {
        // A replayed assistant phase changes the message grouping. The general
        // encoder owns that shape.
        return Err(AdapterError::new(
            "a message phase cannot be written directly",
        ));
    }
    if ir
        .system
        .iter()
        .any(|part| !matches!(part, RequestPart::Text { .. }))
    {
        return Err(AdapterError::new("system content cannot be represented"));
    }
    if !ir.stop.is_empty() {
        return Err(AdapterError::new("stop sequences cannot be represented"));
    }
    if ir.top_k.is_some()
        || ir.seed.is_some()
        || ir.presence_penalty.is_some()
        || ir.frequency_penalty.is_some()
    {
        return Err(AdapterError::new("sampling cannot be represented"));
    }

    let mut out = LimitedOutput::new(limit, responses_plain_size_hint(ir, model), numbers);
    out.push(b'{');
    let mut first = true;
    write_direct_field(&mut out, &mut first, "model", |out| {
        write_direct_str(out, model);
        Ok(())
    })?;
    if !ir.system.is_empty() {
        write_direct_field(&mut out, &mut first, "instructions", |out| {
            write_direct_joined(out, &ir.system, "\n\n");
            Ok(())
        })?;
    }
    write_direct_field(&mut out, &mut first, "input", |out| {
        let start = out.out.len();
        out.push(b'[');
        let mut first_item = true;
        for message in &ir.messages {
            match message.role {
                RequestRole::System => direct_system_items(out, &mut first_item, &message.parts)?,
                RequestRole::User => direct_user_items(out, &mut first_item, &message.parts)?,
                RequestRole::Assistant => {
                    direct_assistant_items(out, &mut first_item, &message.parts)?
                }
            }
        }
        if first_item {
            // The general encoder writes `null`, not `[]`, when the source
            // conversation contributes no items.
            out.out.truncate(start);
            out.extend_from_slice(b"null");
        } else {
            out.push(b']');
        }
        Ok(())
    })?;
    if !ir.tools.is_empty() {
        write_direct_field(&mut out, &mut first, "tools", |out| {
            out.push(b'[');
            for (index, tool) in ir.tools.iter().enumerate() {
                if index > 0 {
                    out.push(b',');
                }
                out.extend_from_slice(b"{\"type\":\"function\",\"name\":");
                write_direct_str(out, &tool.name);
                if !tool.description.is_empty() {
                    out.extend_from_slice(b",\"description\":");
                    write_direct_str(out, &tool.description);
                }
                out.extend_from_slice(b",\"parameters\":");
                write_direct_value(out, &tool.parameters)?;
                if let Some(strict) = tool.strict {
                    out.extend_from_slice(b",\"strict\":");
                    out.extend_from_slice(if strict { b"true" } else { b"false" });
                }
                out.push(b'}');
            }
            out.push(b']');
            Ok(())
        })?;
    }
    if let Some(choice) = &ir.tool_choice {
        write_direct_field(&mut out, &mut first, "tool_choice", |out| {
            write_direct_value(out, &responses_tool_choice(choice))
        })?;
    }
    if let Some(parallel) = ir.parallel_tool_calls {
        write_direct_field(&mut out, &mut first, "parallel_tool_calls", |out| {
            out.extend_from_slice(if parallel { b"true" } else { b"false" });
            Ok(())
        })?;
    }
    if let Some(max_tokens) = ir.max_tokens {
        write_direct_field(&mut out, &mut first, "max_output_tokens", |out| {
            out.extend_from_slice(max_tokens.to_string().as_bytes());
            Ok(())
        })?;
    }
    if let Some(number) = &ir.temperature {
        write_direct_field(&mut out, &mut first, "temperature", |out| {
            write_direct_number(out, number)
        })?;
    }
    if let Some(number) = &ir.top_p {
        write_direct_field(&mut out, &mut first, "top_p", |out| {
            write_direct_number(out, number)
        })?;
    }
    if ir.reasoning.is_some() || ir.reasoning_summary.is_some() || ir.reasoning_context.is_some() {
        write_direct_field(&mut out, &mut first, "reasoning", |out| {
            out.push(b'{');
            let mut first_reasoning = true;
            match &ir.reasoning {
                Some(RequestReasoning::Disabled) => {
                    write_direct_field(out, &mut first_reasoning, "effort", |out| {
                        write_direct_str(out, "none");
                        Ok(())
                    })?;
                }
                Some(RequestReasoning::Effort(effort)) if effort == "none" => {
                    write_direct_field(out, &mut first_reasoning, "effort", |out| {
                        write_direct_str(out, "none");
                        Ok(())
                    })?;
                }
                Some(RequestReasoning::Budget(_)) => {
                    return Err(AdapterError::new(
                        "reasoning budget has no exact Responses spelling",
                    ))
                }
                Some(RequestReasoning::Effort(effort)) => {
                    if !matches!(
                        effort.as_str(),
                        "minimal" | "low" | "medium" | "high" | "xhigh"
                    ) {
                        return Err(AdapterError::new(
                            "reasoning effort has no exact Responses spelling",
                        ));
                    }
                    write_direct_field(out, &mut first_reasoning, "effort", |out| {
                        write_direct_str(out, effort);
                        Ok(())
                    })?;
                }
                Some(RequestReasoning::Adaptive) => {
                    return Err(AdapterError::new(
                        "Responses cannot express thinking without a level",
                    ))
                }
                None => {}
            }
            if let Some(summary) = &ir.reasoning_summary {
                write_direct_field(out, &mut first_reasoning, "summary", |out| {
                    write_direct_str(out, summary);
                    Ok(())
                })?;
            }
            if let Some(context) = &ir.reasoning_context {
                write_direct_field(out, &mut first_reasoning, "context", |out| {
                    write_direct_str(out, context);
                    Ok(())
                })?;
            }
            out.push(b'}');
            Ok(())
        })?;
    }
    let mut text = Map::new();
    if let Some(format) = &ir.response_format {
        text.insert("format".into(), responses_format(format));
    }
    if let Some(verbosity) = &ir.verbosity {
        text.insert("verbosity".into(), Value::String(verbosity.clone()));
    }
    if !text.is_empty() {
        write_direct_field(&mut out, &mut first, "text", |out| {
            write_direct_value(out, &Value::Object(text))
        })?;
    }
    if let Some(key) = &ir.prompt_cache_key {
        write_direct_field(&mut out, &mut first, "prompt_cache_key", |out| {
            write_direct_str(out, key);
            Ok(())
        })?;
    }
    if let Some(options) = &ir.prompt_cache_options {
        write_direct_field(&mut out, &mut first, "prompt_cache_options", |out| {
            write_direct_value(out, options)
        })?;
    }
    if let Some(retention) = &ir.prompt_cache_retention {
        write_direct_field(&mut out, &mut first, "prompt_cache_retention", |out| {
            write_direct_str(out, retention);
            Ok(())
        })?;
    }
    if let Some(value) = &ir.safety_identifier {
        write_direct_field(&mut out, &mut first, "safety_identifier", |out| {
            write_direct_str(out, value);
            Ok(())
        })?;
    }
    if let Some(value) = &ir.user {
        write_direct_field(&mut out, &mut first, "user", |out| {
            write_direct_str(out, value);
            Ok(())
        })?;
    }
    if let Some(value) = &ir.metadata {
        write_direct_field(&mut out, &mut first, "metadata", |out| {
            write_direct_value(out, value)
        })?;
    }
    if let Some(value) = &ir.client_metadata {
        write_direct_field(&mut out, &mut first, "client_metadata", |out| {
            write_direct_value(out, value)
        })?;
    }
    if let Some(value) = &ir.service_tier {
        write_direct_field(&mut out, &mut first, "service_tier", |out| {
            write_direct_str(out, value);
            Ok(())
        })?;
    }
    if ir.include_encrypted {
        write_direct_field(&mut out, &mut first, "include", |out| {
            out.extend_from_slice(b"[\"reasoning.encrypted_content\"]");
            Ok(())
        })?;
    }
    write_direct_field(&mut out, &mut first, "stream", |out| {
        out.extend_from_slice(if ir.stream { b"true" } else { b"false" });
        Ok(())
    })?;
    write_direct_field(&mut out, &mut first, "store", |out| {
        out.extend_from_slice(if ir.store.unwrap_or(false) {
            b"true"
        } else {
            b"false"
        });
        Ok(())
    })?;
    out.push(b'}');
    Ok(out)
}

fn direct_system_items(
    out: &mut LimitedOutput<'_>,
    first_item: &mut bool,
    parts: &[RequestPart],
) -> Result<(), AdapterError> {
    if parts
        .iter()
        .any(|part| !matches!(part, RequestPart::Text { .. }))
    {
        return Err(AdapterError::new("system content cannot be represented"));
    }
    write_direct_item_sep(out, first_item);
    out.extend_from_slice(b"{\"type\":\"message\",\"role\":\"system\",\"content\":[");
    let mut first_part = true;
    for part in parts {
        let RequestPart::Text { text, .. } = part else {
            return Err(AdapterError::new("system content cannot be represented"));
        };
        if !first_part {
            out.push(b',');
        }
        first_part = false;
        out.extend_from_slice(b"{\"type\":\"input_text\",\"text\":");
        write_direct_str(out, text);
        out.push(b'}');
    }
    out.extend_from_slice(b"]}");
    Ok(())
}

fn direct_user_items(
    out: &mut LimitedOutput<'_>,
    first_item: &mut bool,
    parts: &[RequestPart],
) -> Result<(), AdapterError> {
    let mut open = false;
    let mut first_part = true;
    for part in parts {
        match part {
            RequestPart::Text { text, .. } => {
                if !open {
                    write_direct_item_sep(out, first_item);
                    out.extend_from_slice(b"{\"type\":\"message\",\"role\":\"user\",\"content\":[");
                    open = true;
                    first_part = true;
                }
                if !first_part {
                    out.push(b',');
                }
                first_part = false;
                out.extend_from_slice(b"{\"type\":\"input_text\",\"text\":");
                write_direct_str(out, text);
                out.push(b'}');
            }
            RequestPart::ToolResult(result) => {
                if result
                    .content
                    .iter()
                    .any(|part| !matches!(part, RequestPart::Text { .. }))
                {
                    return Err(AdapterError::new(
                        "tool result content cannot be represented",
                    ));
                }
                if open {
                    out.extend_from_slice(b"]}");
                    open = false;
                }
                write_direct_item_sep(out, first_item);
                out.extend_from_slice(b"{\"type\":\"function_call_output\",\"call_id\":");
                write_direct_str(out, &result.call_id);
                out.extend_from_slice(b",\"output\":");
                write_direct_joined(out, &result.content, "\n");
                out.push(b'}');
            }
            _ => return Err(AdapterError::new("user content cannot be represented")),
        }
    }
    if open {
        out.extend_from_slice(b"]}");
    }
    Ok(())
}

fn direct_assistant_items(
    out: &mut LimitedOutput<'_>,
    first_item: &mut bool,
    parts: &[RequestPart],
) -> Result<(), AdapterError> {
    let mut open = false;
    let mut first_part = true;
    for part in parts {
        match part {
            RequestPart::Text { text, .. } => {
                if !open {
                    write_direct_item_sep(out, first_item);
                    out.extend_from_slice(
                        b"{\"type\":\"message\",\"role\":\"assistant\",\"content\":[",
                    );
                    open = true;
                    first_part = true;
                }
                if !first_part {
                    out.push(b',');
                }
                first_part = false;
                out.extend_from_slice(b"{\"type\":\"output_text\",\"text\":");
                write_direct_str(out, text);
                out.push(b'}');
            }
            RequestPart::Thinking(thinking) => {
                if thinking.origin == Some(Protocol::OpenAiResponses) && !thinking.opaque.is_empty()
                {
                    if !thinking.signature.is_empty() {
                        return Err(AdapterError::new("signed thinking cannot be converted"));
                    }
                    if open {
                        out.extend_from_slice(b"]}");
                        open = false;
                    }
                    write_direct_item_sep(out, first_item);
                    out.extend_from_slice(b"{\"type\":\"reasoning\"");
                    if !thinking.id.is_empty() {
                        out.extend_from_slice(b",\"id\":");
                        write_direct_str(out, &thinking.id);
                    }
                    out.extend_from_slice(b",\"summary\":[");
                    if !thinking.text.is_empty() {
                        out.extend_from_slice(b"{\"type\":\"summary_text\",\"text\":");
                        write_direct_str(out, &thinking.text);
                        out.push(b'}');
                    }
                    out.extend_from_slice(b"],\"encrypted_content\":");
                    write_direct_str(out, &thinking.opaque);
                    out.push(b'}');
                    continue;
                }
                if thinking.origin == Some(Protocol::OpenAiResponses)
                    && !thinking.signature.is_empty()
                {
                    return Err(AdapterError::new("signed thinking cannot be converted"));
                }
                // Foreign reasoning and text without sealed content have no
                // Responses item shape; they are dropped with a recorded loss.
            }
            RequestPart::ToolCall(call) => {
                if open {
                    out.extend_from_slice(b"]}");
                    open = false;
                }
                write_direct_item_sep(out, first_item);
                out.extend_from_slice(b"{\"type\":\"function_call\",\"call_id\":");
                write_direct_str(out, &call.id);
                out.extend_from_slice(b",\"name\":");
                write_direct_str(out, &call.name);
                out.extend_from_slice(b",\"arguments\":");
                write_direct_str(out, &argument_text(call, out.numbers));
                out.push(b'}');
            }
            _ => return Err(AdapterError::new("assistant content cannot be represented")),
        }
    }
    if open {
        out.extend_from_slice(b"]}");
    }
    Ok(())
}

fn write_direct_item_sep(out: &mut LimitedOutput<'_>, first: &mut bool) {
    if !*first {
        out.push(b',');
    }
    *first = false;
}

fn write_direct_field<'a>(
    out: &mut LimitedOutput<'a>,
    first: &mut bool,
    key: &str,
    write: impl FnOnce(&mut LimitedOutput<'a>) -> Result<(), AdapterError>,
) -> Result<(), AdapterError> {
    if !*first {
        out.push(b',');
    }
    *first = false;
    out.push(b'"');
    out.extend_from_slice(key.as_bytes());
    out.extend_from_slice(b"\":");
    write(out)
}

fn write_direct_str(out: &mut LimitedOutput<'_>, text: &str) {
    serde_json::to_writer(out, text).expect("writing a JSON string cannot fail");
}

fn write_direct_joined(out: &mut LimitedOutput<'_>, parts: &[RequestPart], separator: &str) {
    let mut texts = parts.iter().filter_map(|part| match part {
        RequestPart::Text { text, .. } => Some(text.as_str()),
        _ => None,
    });
    if let (Some(only), None) = (texts.next(), texts.next()) {
        write_direct_str(out, only);
        return;
    }
    write_direct_str(out, &text_of(parts, separator));
}

fn write_direct_value(out: &mut LimitedOutput<'_>, value: &Value) -> Result<(), AdapterError> {
    let numbers = out.numbers;
    serde_json::to_writer(
        out,
        &RequestWire {
            value,
            numbers,
            thinking_order: false,
        },
    )
    .map_err(|_| AdapterError::new("converted request could not be encoded"))
}

/// Write one scalar `Number` without wrapping it in a one-node `Value`. The
/// exact-number table still owns the source token when one exists.
fn write_direct_number(out: &mut LimitedOutput<'_>, number: &Number) -> Result<(), AdapterError> {
    let numbers = out.numbers;
    if let Some(raw) = numbers.raw(number) {
        out.extend_from_slice(raw.get().as_bytes());
    } else {
        out.extend_from_slice(number.to_string().as_bytes());
    }
    Ok(())
}

fn direct_escaped_len(text: &str) -> usize {
    let mut len = 2;
    for byte in text.bytes() {
        len += match byte {
            b'"' | b'\\' | 0x08 | 0x0c | b'\n' | b'\r' | b'\t' => 2,
            0x00..=0x1f => 6,
            _ => 1,
        };
    }
    len
}

fn responses_plain_size_hint(ir: &RequestIr, model: &str) -> usize {
    let mut hint = 4096 + direct_escaped_len(model);
    for part in &ir.system {
        if let RequestPart::Text { text, .. } = part {
            hint += direct_escaped_len(text) + 2;
        }
    }
    for message in &ir.messages {
        hint += 48;
        for part in &message.parts {
            match part {
                RequestPart::Text { text, .. } => hint += direct_escaped_len(text) + 40,
                RequestPart::ToolCall(call) => {
                    hint += direct_escaped_len(&call.id)
                        + direct_escaped_len(&call.name)
                        + direct_escaped_len(&call.args_text)
                        + 96;
                }
                RequestPart::ToolResult(result) => {
                    hint += direct_escaped_len(&result.call_id) + 96;
                    for part in &result.content {
                        if let RequestPart::Text { text, .. } = part {
                            hint += direct_escaped_len(text) + 2;
                        }
                    }
                }
                RequestPart::Thinking(thinking) => {
                    hint += direct_escaped_len(&thinking.text)
                        + direct_escaped_len(&thinking.id)
                        + direct_escaped_len(&thinking.opaque)
                        + 96;
                }
                _ => {}
            }
        }
    }
    for tool in &ir.tools {
        hint += direct_escaped_len(&tool.name)
            + direct_escaped_len(&tool.description)
            + json_size_hint(&tool.parameters)
            + 64;
    }
    if let Some(value) = &ir.metadata {
        hint += json_size_hint(value) + 32;
    }
    if let Some(value) = &ir.client_metadata {
        hint += json_size_hint(value) + 32;
    }
    hint
}

/// Gemini can attach a signature to a visible text or function-call part.
/// No other target has a place for it, so refuse the whole conversion instead
/// of dropping the signature or moving it onto a reasoning block.
fn refuse_foreign_signatures(ir: &RequestIr, target: Protocol) -> Result<(), AdapterError> {
    for part in ir
        .system
        .iter()
        .chain(ir.messages.iter().flat_map(|message| message.parts.iter()))
    {
        refuse_part_signature(part, target)?;
    }
    Ok(())
}

fn refuse_part_signature(part: &RequestPart, target: Protocol) -> Result<(), AdapterError> {
    match part {
        RequestPart::Text { signature, .. } if !signature.is_empty() => {
            Err(AdapterError::unsupported(format!(
                "Gemini text signatures cannot be represented in {}",
                target.as_str()
            )))
        }
        RequestPart::ToolCall(call) if !call.signature.is_empty() => {
            Err(AdapterError::unsupported(format!(
                "Gemini tool signatures cannot be represented in {}",
                target.as_str()
            )))
        }
        RequestPart::ToolResult(result) => {
            for part in &result.content {
                refuse_part_signature(part, target)?;
            }
            Ok(())
        }
        _ => Ok(()),
    }
}

fn json_size_hint(value: &Value) -> usize {
    match value {
        Value::Null => 4,
        Value::Bool(true) => 4,
        Value::Bool(false) => 5,
        Value::Number(number) => number.to_string().len(),
        Value::String(text) => text.len().saturating_add(2),
        Value::Array(items) => items.iter().fold(2usize, |total, item| {
            total.saturating_add(json_size_hint(item) + 1)
        }),
        Value::Object(members) => members.iter().fold(2usize, |total, (key, item)| {
            total
                .saturating_add(key.len() + 3)
                .saturating_add(json_size_hint(item) + 1)
        }),
    }
}

/// Options that are structural facts of one conversion rather than client
/// request fields. The public conformance entry points keep their historical
/// defaults; the gateway passes the exact frozen target policy here.
#[derive(Clone, Copy, Default)]
pub(crate) struct EncodeOptions<'a> {
    /// An empty field means an ordinary Chat target: a native Chat reasoning
    /// history still returns to its own `reasoning_content` member, while
    /// foreign thinking text is dropped with a recorded loss unless a route
    /// names an exact field.
    pub chat_reasoning_field: &'a str,
    pub allow_max_effort: bool,
    pub default_max_tokens: Option<i64>,
}

/// Encode a request for callers that must inspect the effective target
/// fields or bound the allocation before serializing it for upload.
pub fn encode_request_value(
    to: Protocol,
    ir: &RequestIr,
    model: &str,
    overrides: &BodyOverrides,
) -> Result<Value, AdapterError> {
    encode_request_value_with(
        to,
        ir,
        model,
        overrides,
        &EncodeOptions::default(),
        &RequestNumbers::default(),
    )
}

fn encode_request_value_with(
    to: Protocol,
    ir: &RequestIr,
    model: &str,
    overrides: &BodyOverrides,
    options: &EncodeOptions<'_>,
    numbers: &RequestNumbers,
) -> Result<Value, AdapterError> {
    encode_request_value_with_removed(to, ir, model, overrides, &[], options, numbers)
}

fn encode_request_value_with_removed(
    to: Protocol,
    ir: &RequestIr,
    model: &str,
    overrides: &BodyOverrides,
    removed: &[&str],
    options: &EncodeOptions<'_>,
    numbers: &RequestNumbers,
) -> Result<Value, AdapterError> {
    if to != Protocol::Gemini {
        refuse_foreign_signatures(ir, to)?;
    }
    let value = match to {
        Protocol::OpenAiChat => encode_chat(ir, model, options, numbers)?,
        Protocol::OpenAiResponses => encode_responses(ir, model, options, numbers)?,
        Protocol::AnthropicMessages => encode_messages(ir, model, overrides, options, numbers)?,
        Protocol::Gemini => encode_gemini(ir, numbers)?,
        Protocol::Ollama => encode_ollama(ir, model, numbers)?,
    };
    finalize_body(value, to, ir.stream, model, overrides, removed, numbers)
}

/// Build one same-protocol Responses body without decoding it into the shared
/// representation. The stateless profile is validated and the wire model plus
/// an omitted `store:false` default are applied; every known member keeps its
/// exact raw bytes, so sealed reasoning, item IDs, `include` and the shared
/// OpenAI hints are forwarded unchanged. Unknown top-level members are
/// stripped; use [`passthrough_responses_with_report`] to read their paths.
pub fn passthrough_responses(
    snapshot: &RequestSnapshot<'_>,
    upstream_model: &str,
    overrides: &BodyOverrides,
) -> Result<Vec<u8>, AdapterError> {
    passthrough_responses_with_report(snapshot, upstream_model, overrides)
        .map(|response| response.body)
}

/// One sanitized same-wire Responses request.
///
/// `body` preserves every known top-level field exactly as the client sent it,
/// including nested values, item positions, history IDs and numeric lexemes.
/// Unknown top-level members are removed because their meaning is not
/// protocol-owned. Nested unknown siblings stay raw here: this path never
/// re-encodes history, so it cannot remove them without the canonical
/// conversion's placement and lexeme loss.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ResponsesPassthrough {
    pub body: Vec<u8>,
    /// Unknown top-level paths stripped from `body`, sorted and deduplicated.
    pub unknown_fields: Vec<UnknownField>,
}

/// Same-wire Responses passthrough with its unknown top-level field report.
pub fn passthrough_responses_with_report(
    snapshot: &RequestSnapshot<'_>,
    upstream_model: &str,
    overrides: &BodyOverrides,
) -> Result<ResponsesPassthrough, AdapterError> {
    let stream = responses_stream(snapshot);
    validate_responses_profile(snapshot, stream).map_err(AdapterError::invalid_admission)?;
    if upstream_model.is_empty() {
        return Err(AdapterError::invalid("upstream model is required").invalid_admission());
    }
    // The original profile is admitted. Strictly parse only the entries the
    // overlay will write, reusing admission for identical profile values.
    for (key, raw) in overrides.iter().chain(
        overrides
            .defaults_iter()
            .filter(|(key, _)| overrides.get(key).is_none() && snapshot.raw_field(key).is_none()),
    ) {
        if key == "model"
            || ((key == "input" || RESPONSES_CONTROL_FIELDS.contains(&key))
                && snapshot.raw_field(key) == Some(raw))
        {
            continue;
        }
        reject_responses_stateful_field(key).map_err(AdapterError::invalid_admission)?;
        let value = strict_json_value(raw).map_err(|_| {
            AdapterError::invalid("invalid Responses body overlay").invalid_admission()
        })?;
        validate_responses_field(key, &value, stream, false)
            .map_err(AdapterError::invalid_admission)?;
    }

    // A name outside the Responses request vocabulary and the fixed
    // cross-protocol known-field table is not protocol-owned. Remove it from
    // the raw body without touching any sibling or nested bytes.
    let mut unknown = UnknownFields::default();
    let mut removed = Vec::new();
    for key in snapshot.field_names() {
        if RESPONSES_REQUEST_FIELDS.contains(&key) || KNOWN_REQUEST_FIELDS.contains(&key) {
            continue;
        }
        unknown.record(key);
        removed.push(key.to_owned());
    }
    let unknown_fields = unknown.finish();
    let removed: Vec<&str> = removed.iter().map(String::as_str).collect();

    let mut defaults = BodyOverrides::new();
    if overrides.default_value("store").is_none() {
        defaults.insert_default("store", "false".to_owned());
    }
    Ok(ResponsesPassthrough {
        body: snapshot.rewrite_with_layers(upstream_model, overrides, &defaults, &removed),
        unknown_fields,
    })
}

fn responses_stream(snapshot: &RequestSnapshot<'_>) -> bool {
    // RequestSnapshot already validated the inbound stream flag.
    snapshot.raw_field("stream") == Some("true")
}

const RESPONSES_STATEFUL_FIELDS: &[&str] = &[
    "previous_response_id",
    "conversation",
    "prompt",
    "item_reference",
];
const RESPONSES_CONTROL_FIELDS: &[&str] =
    &["store", "background", "include", "stream", "stream_options"];

fn reject_responses_stateful_field(key: &str) -> Result<(), AdapterError> {
    if key == "item_reference" {
        return Err(AdapterError::unsupported_field(
            "item_reference",
            "item_reference requires server state and cannot be converted",
        ));
    }
    if RESPONSES_STATEFUL_FIELDS.contains(&key) {
        return Err(AdapterError::invalid(
            "stateful Responses requests cannot be passed through",
        ));
    }
    Ok(())
}

fn validate_responses_profile(
    snapshot: &RequestSnapshot<'_>,
    stream: bool,
) -> Result<Value, AdapterError> {
    // The raw same-protocol passthrough keeps its historical strict
    // admission; tolerance belongs to the converters only.
    validate_responses_profile_with(
        &RequestFields {
            snapshot,
            numbers: &RequestNumbers::default(),
        },
        stream,
        false,
    )
}

fn validate_responses_profile_with(
    snapshot: &RequestFields<'_, '_>,
    stream: bool,
    liberal: bool,
) -> Result<Value, AdapterError> {
    for key in RESPONSES_STATEFUL_FIELDS {
        if snapshot.raw_field(key).is_some() {
            if liberal && snapshot.raw_field(key).is_some_and(raw_is_null) {
                continue;
            }
            reject_responses_stateful_field(key)?;
        }
    }
    for key in RESPONSES_CONTROL_FIELDS {
        if let Some(raw) = snapshot.raw_field(key) {
            if liberal && raw_is_null(raw) {
                continue;
            }
            validate_responses_field(
                key,
                &parse_json_value_with(raw, key, snapshot.numbers)?,
                stream,
                liberal,
            )?;
        }
    }
    let raw = snapshot
        .raw_field("input")
        .ok_or_else(|| AdapterError::invalid("input is required"))?;
    let input = parse_json_value_with(raw, "input", snapshot.numbers)?;
    validate_responses_turn(&input, liberal)?;
    Ok(input)
}

fn validate_responses_field(
    key: &str,
    value: &Value,
    stream: bool,
    liberal: bool,
) -> Result<(), AdapterError> {
    match key {
        "input" => validate_responses_turn(value, liberal)?,
        "store" => {
            as_bool(value, "store")?;
        }
        "background" => {
            if as_bool(value, "background")? {
                return Err(AdapterError::invalid(
                    "background Responses requests cannot be passed through",
                ));
            }
        }
        "include" => {
            for entry in as_array(value, "include")? {
                if entry.is_null() && liberal {
                    continue;
                }
                let entry = as_str(entry, "include entry")?;
                if entry != "reasoning.encrypted_content" && !liberal {
                    return Err(AdapterError::unsupported(
                        "include only supports reasoning.encrypted_content",
                    ));
                }
            }
        }
        "stream" => {
            if as_bool(value, "stream")? != stream {
                return Err(AdapterError::invalid(
                    "Responses stream mode does not match the frozen mode",
                ));
            }
        }
        "stream_options" => {
            let options = as_object(value, "stream_options")?;
            ensure_only(options, &["include_obfuscation"], "stream_options")?;
            if let Some(value) = options.get("include_obfuscation") {
                as_bool(value, "stream_options include_obfuscation")?;
                if !stream {
                    return Err(AdapterError::invalid("stream_options requires streaming"));
                }
            }
        }
        _ => {}
    }
    Ok(())
}

fn validate_responses_turn(input: &Value, liberal: bool) -> Result<(), AdapterError> {
    if input.is_string() {
        return Ok(());
    }
    let items = as_array(input, "input")?;
    if items.is_empty() {
        return Err(AdapterError::invalid("input must not be empty"));
    }
    let mut seen = std::collections::BTreeSet::new();
    let mut pending = std::collections::BTreeSet::new();
    let unresolved = || AdapterError::invalid_tool_call_id("tool results are unresolved");
    for item in items {
        if item.is_null() && liberal {
            continue;
        }
        let item = as_object(item, "input item")?;
        let kind = match member(item, "type") {
            Some(kind) => as_str(kind, "input item type")?,
            None => "",
        };
        match kind {
            "message" | "" if kind == "message" || item.contains_key("role") => {
                let role = item.get("role").and_then(Value::as_str);
                if !matches!(role, Some("user" | "assistant" | "system" | "developer")) {
                    if liberal {
                        // A future role is skipped by the decoder; admission
                        // keeps the usable items around it.
                        continue;
                    }
                    if !pending.is_empty() {
                        return Err(unresolved());
                    }
                    return Err(AdapterError::unsupported("message role is not supported"));
                }
                if !pending.is_empty() {
                    return Err(unresolved());
                }
                validate_native_responses_content(
                    item.get("content"),
                    role == Some("user"),
                    liberal,
                )?;
            }
            "reasoning" => {
                if !pending.is_empty() {
                    return Err(unresolved());
                }
            }
            "function_call" => {
                let id = item
                    .get("call_id")
                    .and_then(Value::as_str)
                    .filter(|id| !id.is_empty())
                    .ok_or_else(|| {
                        AdapterError::invalid_tool_call_id("function call id is required")
                    })?;
                if item
                    .get("name")
                    .and_then(Value::as_str)
                    .is_none_or(str::is_empty)
                    || !seen.insert(id)
                {
                    return Err(AdapterError::invalid_tool_call_id(
                        "tool call requires a name and a unique id",
                    ));
                }
                if item
                    .get("arguments")
                    .is_some_and(|value| !value.is_string())
                {
                    return Err(AdapterError::invalid(
                        "function call arguments must be a string",
                    ));
                }
                pending.insert(id);
            }
            "function_call_output" => {
                if !item
                    .get("call_id")
                    .and_then(Value::as_str)
                    .is_some_and(|id| pending.remove(id))
                {
                    return Err(AdapterError::invalid_tool_call_id(
                        "tool result matches no outstanding tool call",
                    ));
                }
                validate_native_responses_content(item.get("output"), false, liberal)?;
            }
            "item_reference" => {
                return Err(AdapterError::unsupported_field(
                    "item_reference",
                    "item_reference requires server state and cannot be converted",
                ))
            }
            "additional_tools" => {
                // A mid-conversation tool declaration is not a turn. Its
                // functions become request tools; admission only checks the
                // envelope so the canonical decoder owns the detailed shape.
                if item.get("role").and_then(Value::as_str) != Some("developer") {
                    return Err(AdapterError::unsupported(
                        "additional_tools requires the developer role",
                    ));
                }
                if !item.get("tools").is_some_and(Value::is_array) {
                    return Err(AdapterError::invalid(
                        "additional_tools requires a tools array",
                    ));
                }
                if let Some(id) = item.get("id") {
                    if !id.is_null() && !id.is_string() {
                        return Err(AdapterError::invalid(
                            "additional_tools id must be a string or null",
                        ));
                    }
                }
            }
            "compaction" => {
                let encrypted = item
                    .get("encrypted_content")
                    .and_then(Value::as_str)
                    .ok_or_else(|| {
                        AdapterError::invalid(
                            "compaction item requires an encrypted_content string",
                        )
                    })?;
                if encrypted.is_empty() {
                    return Err(AdapterError::invalid(
                        "compaction item requires a non-empty encrypted_content string",
                    ));
                }
                if let Some(id) = item.get("id") {
                    if !id.is_null() && !id.is_string() {
                        return Err(AdapterError::invalid(
                            "compaction id must be a string or null",
                        ));
                    }
                }
            }
            _ => {
                if liberal {
                    // A future item type is skipped by the decoder. Admission
                    // only requires the recognized items to stay internally
                    // consistent.
                    continue;
                }
                return Err(AdapterError::unsupported(
                    "input contains an unsupported item type",
                ));
            }
        }
    }
    if !pending.is_empty() {
        return Err(unresolved());
    }
    Ok(())
}

fn validate_native_responses_content(
    content: Option<&Value>,
    user: bool,
    liberal: bool,
) -> Result<(), AdapterError> {
    let Some(content) = content else {
        return Err(AdapterError::invalid(
            "Responses content must be a string or an array of typed parts",
        ));
    };
    if content.is_string() {
        return Ok(());
    }
    let parts = as_array(content, "content")?;
    for part in parts {
        if part.is_null() && liberal {
            continue;
        }
        let part = as_object(part, "content part")?;
        let kind = if liberal {
            optional_str(part, "type", "content part type")?
        } else {
            required_str(part, "type", "content part type")?
        };
        if !liberal && kind.is_empty() {
            return Err(AdapterError::unsupported(
                "content part type is not supported",
            ));
        }
        match kind.as_str() {
            "input_image" => {
                if !user {
                    return Err(AdapterError::unsupported(
                        "image content is only supported in a user message",
                    )
                    .unsupported_media());
                }
                validate_native_responses_image(part, liberal)?;
            }
            "input_file" => {
                if !user {
                    return Err(AdapterError::unsupported(
                        "document content is only supported in a user message",
                    )
                    .unsupported_media());
                }
                validate_native_responses_document(part)?;
            }
            "input_audio" | "image" | "file" | "audio" | "video" | "output_image" => {
                return Err(
                    AdapterError::unsupported("media content type is not supported")
                        .unsupported_media(),
                )
            }
            _ => {}
        }
    }
    Ok(())
}

fn validate_native_responses_image(
    part: &Map<String, Value>,
    liberal: bool,
) -> Result<(), AdapterError> {
    if part.contains_key("file_id") {
        return Err(
            AdapterError::unsupported("image file sources cannot be converted").unsupported_media(),
        );
    }
    let Some(raw_reference) = part.get("image_url") else {
        return Err(AdapterError::invalid(
            "image content part source is required",
        ));
    };
    let Some(reference) = raw_reference.as_str() else {
        return Err(AdapterError::invalid("image_url must be a string"));
    };
    let detail = native_image_detail(part)?;
    if liberal {
        media::validate_cross_image_wire_source(reference, &detail)
    } else {
        media::validate_strict_image_wire_source(reference, &detail)
    }
}

fn validate_native_responses_document(part: &Map<String, Value>) -> Result<(), AdapterError> {
    if part.contains_key("file_id") {
        return Err(
            AdapterError::unsupported("document file sources cannot be converted")
                .unsupported_media(),
        );
    }
    let has_data = part.contains_key("file_data");
    let has_url = part.contains_key("file_url");
    if has_data && has_url {
        return Err(AdapterError::invalid(
            "document content part names more than one source",
        ));
    }
    if !has_data && !has_url {
        return Err(AdapterError::invalid(
            "document content part source is required",
        ));
    }
    let filename = native_optional_wire_string(part, "filename", "file filename")?;
    let detail = native_document_detail(part)?;
    if has_data {
        let reference = native_required_wire_string(part, "file_data", "file data")?;
        media::validate_document_wire_data(reference, filename, &detail, false)?;
        let media_type = media::document_wire_media_type(reference)?.unwrap_or_default();
        if !responses_document_media_type(media_type) {
            return Err(
                AdapterError::unsupported("document media type is not supported")
                    .unsupported_media(),
            );
        }
        if !detail.is_empty() && media_type != DOCUMENT_PDF {
            return Err(
                AdapterError::unsupported("document detail applies only to PDF")
                    .unsupported_media(),
            );
        }
    } else {
        let reference = native_required_wire_string(part, "file_url", "file URL")?;
        media::validate_document_values("", "", reference, filename, "", "", &detail, None)?;
        if !detail.is_empty() && document_file_extension(filename).as_deref() != Some("pdf") {
            return Err(
                AdapterError::unsupported("document detail applies only to PDF")
                    .unsupported_media(),
            );
        }
    }
    if let Some(extension) = document_file_extension(filename) {
        if !responses_document_extension(&extension) {
            return Err(
                AdapterError::unsupported("document filename extension is not supported")
                    .unsupported_media(),
            );
        }
    }
    Ok(())
}

fn native_image_detail(part: &Map<String, Value>) -> Result<String, AdapterError> {
    match part.get("detail") {
        None => Ok(String::new()),
        Some(Value::Null) => {
            Err(AdapterError::unsupported("image detail cannot be null").unsupported_media())
        }
        Some(raw) => {
            let detail = as_str(raw, "input_image detail")?;
            if !media::valid_image_detail(detail) {
                return Err(
                    AdapterError::unsupported("image detail is not supported").unsupported_media()
                );
            }
            Ok(detail.to_owned())
        }
    }
}

fn native_document_detail(part: &Map<String, Value>) -> Result<String, AdapterError> {
    match part.get("detail") {
        None => Ok(String::new()),
        Some(Value::Null) => {
            Err(AdapterError::unsupported("document detail cannot be null").unsupported_media())
        }
        Some(raw) => {
            let detail = as_str(raw, "document detail")?;
            if !media::valid_image_detail(detail) {
                return Err(
                    AdapterError::unsupported("document detail is not supported")
                        .unsupported_media(),
                );
            }
            Ok(detail.to_owned())
        }
    }
}

fn native_required_wire_string<'a>(
    part: &'a Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<&'a str, AdapterError> {
    let Some(raw) = part.get(key) else {
        return Err(AdapterError::invalid(format!("{what} is required")));
    };
    if raw.is_null() {
        return Err(AdapterError::unsupported(format!("{what} cannot be null")));
    }
    let value = as_str(raw, what)?;
    if value.is_empty() {
        return Err(AdapterError::invalid(format!("{what} must not be empty")));
    }
    Ok(value)
}

fn native_optional_wire_string<'a>(
    part: &'a Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<&'a str, AdapterError> {
    if part.contains_key(key) {
        native_required_wire_string(part, key, what)
    } else {
        Ok("")
    }
}

// ---------------------------------------------------------------------------
// Decoding

const CHAT_MESSAGE_ROLE_CONTENT: &[&str] = &["role", "content"];
const CHAT_MESSAGE_REFUSED_NAME: &[&str] = &["name"];
const CHAT_ASSISTANT_MEMBERS: &[&str] = &[
    "role",
    "content",
    "reasoning_content",
    "reasoning",
    "refusal",
    "tool_calls",
];
const CHAT_ASSISTANT_REFUSED: &[&str] = &["name", "function_call", "audio", "annotations"];
const CHAT_TOOL_MESSAGE_MEMBERS: &[&str] = &["role", "content", "tool_call_id"];
const CHAT_TEXT_PART_MEMBERS: &[&str] = &["type", "text"];
const CHAT_TEXT_PART_REFUSED: &[&str] = &["annotations", "logprobs"];

/// Record Chat message unknown siblings on the original message array.
///
/// Chat tool-image normalization moves image parts into a synthetic user
/// message, so decoding the normalized array would report shifted indices.
/// This pass keeps the caller's message, content and tool-call positions.
fn discover_chat_messages_unknown(messages: &[Value], unknown: &mut UnknownFields) {
    unknown.push_key("messages");
    for (index, message) in messages.iter().enumerate() {
        unknown.push_index(index);
        if let Some(object) = message.as_object() {
            discover_chat_message_unknown(object, unknown);
        }
        unknown.pop();
    }
    unknown.pop();
}

fn discover_chat_message_unknown(object: &Map<String, Value>, unknown: &mut UnknownFields) {
    let Some(role) = object.get("role").and_then(Value::as_str) else {
        return;
    };
    match role {
        "system" | "developer" | "user" => {
            unknown.note(object, CHAT_MESSAGE_ROLE_CONTENT, CHAT_MESSAGE_REFUSED_NAME);
            if let Some(content) = object.get("content") {
                unknown.push_key("content");
                discover_chat_content_unknown(content, unknown);
                unknown.pop();
            }
        }
        "assistant" => {
            unknown.note(object, CHAT_ASSISTANT_MEMBERS, CHAT_ASSISTANT_REFUSED);
            if let Some(content) = object.get("content") {
                unknown.push_key("content");
                discover_chat_content_unknown(content, unknown);
                unknown.pop();
            }
            if let Some(calls) = object.get("tool_calls").and_then(Value::as_array) {
                unknown.push_key("tool_calls");
                for (index, call) in calls.iter().enumerate() {
                    unknown.push_index(index);
                    if let Some(call) = call.as_object() {
                        unknown.note(call, &["id", "type", "function"], &[]);
                        if let Some(function) = call.get("function").and_then(Value::as_object) {
                            unknown.push_key("function");
                            unknown.note(function, &["name", "arguments"], &[]);
                            unknown.pop();
                        }
                    }
                    unknown.pop();
                }
                unknown.pop();
            }
        }
        "tool" => {
            unknown.note(object, CHAT_TOOL_MESSAGE_MEMBERS, CHAT_MESSAGE_REFUSED_NAME);
            if let Some(content) = object.get("content") {
                unknown.push_key("content");
                discover_chat_content_unknown(content, unknown);
                unknown.pop();
            }
        }
        _ => {}
    }
}

fn discover_chat_content_unknown(raw: &Value, unknown: &mut UnknownFields) {
    let Some(items) = raw.as_array() else {
        return;
    };
    for (index, item) in items.iter().enumerate() {
        unknown.push_index(index);
        if let Some(object) = item.as_object() {
            match object.get("type").and_then(Value::as_str) {
                Some("text") => {
                    unknown.note(object, CHAT_TEXT_PART_MEMBERS, CHAT_TEXT_PART_REFUSED)
                }
                Some("refusal") => unknown.note(object, &["type", "refusal"], &[]),
                Some("image_url") => {
                    unknown.note(object, &["type", "image_url"], &[]);
                    if let Some(image) = object.get("image_url").and_then(Value::as_object) {
                        unknown.push_key("image_url");
                        unknown.note(image, &["url", "detail"], &[]);
                        unknown.pop();
                    }
                }
                Some("file") => {
                    unknown.note(object, &["type", "file"], &[]);
                    if let Some(file) = object.get("file").and_then(Value::as_object) {
                        unknown.push_key("file");
                        unknown.note(file, &["file_data", "filename"], &[]);
                        unknown.pop();
                    }
                }
                Some("input_audio") => {
                    unknown.note(object, &["type", "input_audio"], &[]);
                    if let Some(audio) = object.get("input_audio").and_then(Value::as_object) {
                        unknown.push_key("input_audio");
                        unknown.note(audio, &["data", "format"], &[]);
                        unknown.pop();
                    }
                }
                _ => {}
            }
        }
        unknown.pop();
    }
}

fn decode_chat(
    snapshot: &RequestFields<'_, '_>,
    ir: &mut RequestIr,
    unknown: &mut UnknownFields,
) -> Result<bool, AdapterError> {
    if let Some(options) = json_field(snapshot, "stream_options")? {
        let options = as_object(&options, "stream_options")?;
        unknown.push_key("stream_options");
        unknown.strip(options, &["include_usage"]);
        if let Some(raw) = member(options, "include_usage") {
            as_bool(raw, "stream_options include_usage")?;
        }
        unknown.pop();
    }
    if let Some(n) = json_field(snapshot, "n")? {
        if as_i64(&n, "n", snapshot.numbers)? != 1 {
            return Err(AdapterError::unsupported(
                "only a single choice can be converted",
            ));
        }
    }

    // The common agent transcript is plain role/content/tool_calls JSON. Parse
    // it with borrowed wire structs instead of building a complete `Value`
    // object tree, which costs several BTreeMap nodes per message. Any shape
    // outside this strict subset (media content, reasoning fields, duplicate
    // keys, non-borrowable keys) falls through to the general decoder below.
    let fast_validated = if let Some((system, messages)) = snapshot
        .raw_field("messages")
        .and_then(decode_chat_messages_fast)
    {
        let usable = !system.is_empty() || !messages.is_empty();
        ir.system = system;
        ir.messages = messages;
        if usable {
            unknown.usable();
        }
        true
    } else {
        let raw_messages = json_field(snapshot, "messages")?
            .ok_or_else(|| AdapterError::invalid("messages is required"))?;
        let mut messages = match raw_messages {
            Value::Array(messages) => messages,
            _ => return Err(AdapterError::invalid("messages must be an array")),
        };
        if messages.is_empty() {
            return Err(AdapterError::invalid("messages must not be empty"));
        }
        discover_chat_messages_unknown(&messages, unknown);
        normalize_chat_messages(&mut messages);
        let mut calls = std::collections::BTreeMap::<String, String>::new();
        let mut answered = std::collections::BTreeSet::<String>::new();
        // Message paths were recorded against the original array above.
        let mut normalized_unknown = UnknownFields::default();
        let mut any_usable = false;
        for mut raw in messages {
            if raw.is_null() {
                continue;
            }
            unknown.present();
            any_usable |= decode_chat_message(
                &mut raw,
                ir,
                &mut calls,
                &mut answered,
                &mut normalized_unknown,
            )?;
        }
        if any_usable {
            unknown.usable();
        }
        if let Some(schema) = normalized_unknown.skipped {
            unknown.skip(schema);
        }
        unknown.strict_image_error = normalized_unknown.strict_image_error;
        false
    };

    if let Some(raw) = json_field(snapshot, "tools")? {
        ir.tools = decode_chat_tools(&raw, unknown)?;
    }
    if let Some(raw) = json_field(snapshot, "tool_choice")? {
        unknown.push_key("tool_choice");
        let choice = decode_openai_tool_choice(&raw, true, None, unknown);
        unknown.pop();
        ir.tool_choice = choice?;
    }
    ir.parallel_tool_calls = present_bool(snapshot, "parallel_tool_calls")?;

    let max_tokens = optional_i64(snapshot, "max_tokens")?;
    let max_completion = optional_i64(snapshot, "max_completion_tokens")?;
    if max_tokens.is_some() && max_completion.is_some() {
        return Err(AdapterError::invalid(
            "max_tokens and max_completion_tokens conflict",
        ));
    }
    ir.max_tokens = max_tokens.or(max_completion);
    if ir.max_tokens.is_some_and(|value| value < 0) {
        return Err(AdapterError::invalid("max_tokens must not be negative"));
    }

    ir.temperature = optional_number(snapshot, "temperature")?;
    ir.top_p = optional_number(snapshot, "top_p")?;
    ir.presence_penalty = optional_number(snapshot, "presence_penalty")?;
    ir.frequency_penalty = optional_number(snapshot, "frequency_penalty")?;
    ir.top_k = optional_i64(snapshot, "top_k")?;
    ir.seed = optional_i64(snapshot, "seed")?;
    if let Some(raw) = json_field(snapshot, "stop")? {
        ir.stop = decode_stop(&raw, "stop")?;
    }
    if let Some(raw) = json_field(snapshot, "response_format")? {
        unknown.push_key("response_format");
        let format = decode_chat_response_format(&raw, unknown);
        unknown.pop();
        ir.response_format = format?;
    }
    if let Some(raw) = json_field(snapshot, "reasoning_effort")? {
        let effort = as_str(&raw, "reasoning_effort")?;
        // Effort is a configuration preference. A future level is omitted
        // so the target applies its own default.
        if let Some(effort) = normalize_effort_or_default(effort) {
            ir.reasoning = Some(RequestReasoning::Effort(effort));
        }
    }
    // opencode merges model variants into the body verbatim, so the same
    // verbosity hint can arrive under either spelling.
    ir.verbosity = optional_text(snapshot, "verbosity")?;
    if let Some(value) = optional_text(snapshot, "textVerbosity")? {
        if ir
            .verbosity
            .as_deref()
            .is_some_and(|current| current != value)
        {
            return Err(AdapterError::invalid(
                "verbosity and textVerbosity conflict",
            ));
        }
        ir.verbosity = Some(value);
    }
    ir.prompt_cache_key = optional_text(snapshot, "prompt_cache_key")?;
    ir.prompt_cache_options = decode_prompt_cache_options(snapshot)?;
    ir.prompt_cache_retention = optional_text(snapshot, "prompt_cache_retention")?;
    ir.safety_identifier = optional_text(snapshot, "safety_identifier")?;
    ir.user = optional_text(snapshot, "user")?;
    ir.metadata = optional_object(snapshot, "metadata")?;
    ir.service_tier = optional_text(snapshot, "service_tier")?;
    ir.store = present_bool(snapshot, "store")?;
    Ok(fast_validated)
}

fn decode_chat_message(
    raw: &mut Value,
    ir: &mut RequestIr,
    calls: &mut std::collections::BTreeMap<String, String>,
    answered: &mut std::collections::BTreeSet<String>,
    unknown: &mut UnknownFields,
) -> Result<bool, AdapterError> {
    let message = as_object_mut(raw, "message")?;
    let role = required_str(message, "role", "message role")?;
    let content = message.remove("content").filter(|value| !value.is_null());
    let mut contributed = false;
    match role.as_str() {
        "system" | "developer" => {
            unknown.strip_refused(
                message,
                CHAT_MESSAGE_ROLE_CONTENT,
                CHAT_MESSAGE_REFUSED_NAME,
                "message",
            )?;
            let content = content
                .ok_or_else(|| AdapterError::invalid("system message content is required"))?;
            unknown.push_key("content");
            let decoded = decode_chat_content(content, false, unknown);
            unknown.pop();
            let parts = decoded?.0;
            if parts
                .iter()
                .any(|part| !matches!(part, RequestPart::Text { .. }))
            {
                return Err(AdapterError::invalid("system content must be text"));
            }
            contributed = !parts.is_empty();
            if ir.messages.is_empty() {
                ir.system.extend(parts);
            } else if contributed {
                ir.messages.push(RequestMessage {
                    role: RequestRole::System,
                    parts,
                });
            }
        }
        "user" => {
            unknown.strip_refused(
                message,
                CHAT_MESSAGE_ROLE_CONTENT,
                CHAT_MESSAGE_REFUSED_NAME,
                "message",
            )?;
            let content =
                content.ok_or_else(|| AdapterError::invalid("user message content is required"))?;
            unknown.push_key("content");
            let decoded = decode_chat_content(content, true, unknown);
            unknown.pop();
            let (parts, usable) = decoded?;
            ir.messages.push(RequestMessage {
                role: RequestRole::User,
                parts,
            });
            contributed = usable;
            if usable {
                unknown.usable();
            }
        }
        "assistant" => {
            unknown.strip_refused(
                message,
                CHAT_ASSISTANT_MEMBERS,
                CHAT_ASSISTANT_REFUSED,
                "message",
            )?;
            let mut parts = Vec::new();
            let reasoning_content = member(message, "reasoning_content");
            let reasoning = member(message, "reasoning");
            if reasoning_content.is_some() && reasoning.is_some() {
                return Err(AdapterError::unsupported(
                    "assistant message carries two reasoning fields",
                ));
            }
            if let Some(raw) = reasoning_content.or(reasoning) {
                let text = as_str(raw, "assistant reasoning")?;
                if !text.is_empty() {
                    parts.push(RequestPart::Thinking(ThinkingPart {
                        text: text.to_string(),
                        id: String::new(),
                        signature: String::new(),
                        opaque: String::new(),
                        origin: Some(Protocol::OpenAiChat),
                    }));
                }
            }
            if let Some(reasoning) = content {
                unknown.push_key("content");
                let decoded = decode_chat_content(reasoning, false, unknown);
                unknown.pop();
                parts.extend(decoded?.0);
            }
            let refusal = optional_str(message, "refusal", "assistant refusal")?;
            if !refusal.is_empty() {
                parts.push(RequestPart::text(refusal));
            }
            if let Some(raw_calls) = member(message, "tool_calls") {
                let calls_list = as_array(raw_calls, "tool_calls")?;
                unknown.push_key("tool_calls");
                for (index, raw_call) in calls_list.iter().enumerate() {
                    unknown.push_index(index);
                    if raw_call.is_null() {
                        unknown.pop();
                        continue;
                    }
                    let call = decode_chat_tool_call(raw_call, unknown)?;
                    unknown.pop();
                    let Some(call) = call else {
                        continue;
                    };
                    if !call.id.is_empty()
                        && calls.insert(call.id.clone(), call.name.clone()).is_some()
                    {
                        return Err(AdapterError::invalid_tool_call_id(
                            "tool call ID is duplicated",
                        ));
                    }
                    parts.push(RequestPart::ToolCall(call));
                }
                unknown.pop();
            }
            if !parts.is_empty() {
                contributed = true;
                unknown.usable();
                ir.messages.push(RequestMessage {
                    role: RequestRole::Assistant,
                    parts,
                });
            }
        }
        "tool" => {
            unknown.strip_refused(
                message,
                CHAT_TOOL_MESSAGE_MEMBERS,
                CHAT_MESSAGE_REFUSED_NAME,
                "message",
            )?;
            let call_id = required_str(message, "tool_call_id", "tool_call_id")?;
            let name = calls.get(&call_id).cloned().ok_or_else(|| {
                AdapterError::invalid_tool_call_id("tool result matches no earlier tool call")
            })?;
            if call_id.is_empty() || !answered.insert(call_id.clone()) {
                return Err(AdapterError::invalid_tool_call_id(
                    "tool call has no unique earlier call",
                ));
            }
            let content_is_array = content.as_ref().is_some_and(Value::is_array);
            let content = match content {
                Some(raw) => {
                    unknown.push_key("content");
                    let content = decode_chat_content(raw, false, unknown);
                    unknown.pop();
                    content?.0
                }
                None => Vec::new(),
            };
            let part = RequestPart::ToolResult(ToolResultPart {
                call_id,
                name,
                content,
                is_error: false,
                custom: false,
                content_is_array,
            });
            append_tool_result(ir, part);
            contributed = true;
            unknown.usable();
        }
        "function" => {
            return Err(AdapterError::unsupported(
                "legacy function messages cannot be converted",
            ))
        }
        _ => {
            // A future role carries no recognized semantics. Skip this one
            // message instead of inventing a role for it.
            unknown.skip(RequestSchema::ChatMessageRole);
            return Ok(false);
        }
    }
    Ok(contributed)
}

/// Strict map-only shape of one plain Chat message. It covers the agent
/// transcript the gateway sees most often: text or null content, function
/// tool calls with string arguments, and tool results. Everything else uses
/// the general `Value` decoder.
///
/// The `Deserialize` impls below deliberately call `deserialize_map`, so an
/// array cannot stand in for a message, tool call or function object. They
/// also reject unknown and repeated fields in the same walk; any refusal falls
/// back to the general decoder, which owns the final error.
struct FastChatMessage {
    role: String,
    content: Option<String>,
    tool_calls: Option<Vec<FastChatCall>>,
    tool_calls_present: bool,
    tool_call_id: Option<String>,
    tool_call_id_present: bool,
}

struct FastChatCall {
    id: Option<String>,
    kind: Option<String>,
    function: FastChatFunction,
}

struct FastChatFunction {
    name: String,
    arguments: Option<String>,
}

impl<'de> Deserialize<'de> for FastChatMessage {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: serde::Deserializer<'de>,
    {
        deserializer.deserialize_map(FastChatMessageVisitor)
    }
}

struct FastChatMessageVisitor;

impl<'de> Visitor<'de> for FastChatMessageVisitor {
    type Value = FastChatMessage;

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("a chat message object")
    }

    fn visit_map<A>(self, mut map: A) -> Result<Self::Value, A::Error>
    where
        A: MapAccess<'de>,
    {
        let mut role = None;
        let mut content = None;
        let mut tool_calls = None;
        let mut tool_call_id = None;
        let mut seen = 0u8;
        while let Some(key) = map.next_key::<&str>()? {
            let bit = match key {
                "role" => 1,
                "content" => 2,
                "tool_calls" => 4,
                "tool_call_id" => 8,
                _ => return Err(de::Error::custom("unsupported chat message field")),
            };
            if seen & bit != 0 {
                return Err(de::Error::custom("duplicate chat message field"));
            }
            seen |= bit;
            match key {
                "role" => role = Some(map.next_value::<String>()?),
                "content" => content = map.next_value::<Option<String>>()?,
                "tool_calls" => tool_calls = map.next_value::<Option<Vec<FastChatCall>>>()?,
                _ => tool_call_id = map.next_value::<Option<String>>()?,
            }
        }
        Ok(FastChatMessage {
            role: role.ok_or_else(|| de::Error::missing_field("role"))?,
            content,
            tool_calls,
            tool_calls_present: seen & 4 != 0,
            tool_call_id,
            tool_call_id_present: seen & 8 != 0,
        })
    }
}

impl<'de> Deserialize<'de> for FastChatCall {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: serde::Deserializer<'de>,
    {
        deserializer.deserialize_map(FastChatCallVisitor)
    }
}

struct FastChatCallVisitor;

impl<'de> Visitor<'de> for FastChatCallVisitor {
    type Value = FastChatCall;

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("a function tool call object")
    }

    fn visit_map<A>(self, mut map: A) -> Result<Self::Value, A::Error>
    where
        A: MapAccess<'de>,
    {
        let mut id = None;
        let mut kind = None;
        let mut function = None;
        let mut seen = 0u8;
        while let Some(key) = map.next_key::<&str>()? {
            let bit = match key {
                "id" => 1,
                "type" => 2,
                "function" => 4,
                _ => return Err(de::Error::custom("unsupported tool call field")),
            };
            if seen & bit != 0 {
                return Err(de::Error::custom("duplicate tool call field"));
            }
            seen |= bit;
            match key {
                "id" => id = map.next_value::<Option<String>>()?,
                "type" => kind = map.next_value::<Option<String>>()?,
                _ => function = Some(map.next_value::<FastChatFunction>()?),
            }
        }
        Ok(FastChatCall {
            id,
            kind,
            function: function.ok_or_else(|| de::Error::missing_field("function"))?,
        })
    }
}

impl<'de> Deserialize<'de> for FastChatFunction {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: serde::Deserializer<'de>,
    {
        deserializer.deserialize_map(FastChatFunctionVisitor)
    }
}

struct FastChatFunctionVisitor;

impl<'de> Visitor<'de> for FastChatFunctionVisitor {
    type Value = FastChatFunction;

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("a tool call function object")
    }

    fn visit_map<A>(self, mut map: A) -> Result<Self::Value, A::Error>
    where
        A: MapAccess<'de>,
    {
        let mut name = None;
        let mut arguments = None;
        let mut seen = 0u8;
        while let Some(key) = map.next_key::<&str>()? {
            let bit = match key {
                "name" => 1,
                "arguments" => 2,
                _ => return Err(de::Error::custom("unsupported tool function field")),
            };
            if seen & bit != 0 {
                return Err(de::Error::custom("duplicate tool function field"));
            }
            seen |= bit;
            match key {
                "name" => name = Some(map.next_value::<String>()?),
                _ => arguments = map.next_value::<Option<String>>()?,
            }
        }
        Ok(FastChatFunction {
            name: name.ok_or_else(|| de::Error::missing_field("name"))?,
            arguments,
        })
    }
}

/// Decode the strict plain-message subset of a Chat `messages` array. Returns
/// `None` for any shape the general decoder must handle, so the fast path can
/// never change an error or a less common representation.
fn decode_chat_messages_fast(raw: &str) -> Option<(Vec<RequestPart>, Vec<RequestMessage>)> {
    // One deserializer for the whole array: a per-message `from_str` would
    // allocate a fresh escape scratch buffer for every message and every
    // escaped tool result.
    let messages = serde_json::from_str::<Vec<FastChatMessage>>(raw).ok()?;
    if messages.is_empty() {
        return None;
    }
    let mut ir = RequestIr::default();
    let mut calls = HashMap::<String, String>::new();
    let mut answered = HashSet::<String>::new();
    for message in messages {
        match message.role.as_str() {
            "system" | "developer" => {
                if !ir.messages.is_empty()
                    || message.tool_calls_present
                    || message.tool_call_id_present
                {
                    return None;
                }
                ir.system.push(RequestPart::text(message.content?));
            }
            "user" => {
                if message.tool_calls_present || message.tool_call_id_present {
                    return None;
                }
                ir.messages.push(RequestMessage {
                    role: RequestRole::User,
                    parts: vec![RequestPart::text(message.content?)],
                });
            }
            "assistant" => {
                if message.tool_call_id_present {
                    return None;
                }
                let mut parts = Vec::new();
                if let Some(content) = message.content {
                    parts.push(RequestPart::text(content));
                }
                for call in message.tool_calls.unwrap_or_default() {
                    let id = call.id.unwrap_or_default();
                    if call
                        .kind
                        .as_deref()
                        .is_some_and(|kind| !kind.is_empty() && kind != "function")
                    {
                        return None;
                    }
                    let name = call.function.name;
                    if name.is_empty() || id.is_empty() {
                        return None;
                    }
                    if calls.insert(id.clone(), name.clone()).is_some() {
                        return None;
                    }
                    parts.push(RequestPart::ToolCall(ToolCallPart {
                        id,
                        name,
                        args: None,
                        args_text: call.function.arguments.unwrap_or_default(),
                        signature: String::new(),
                        custom: false,
                    }));
                }
                if !parts.is_empty() {
                    ir.messages.push(RequestMessage {
                        role: RequestRole::Assistant,
                        parts,
                    });
                }
            }
            "tool" => {
                if message.tool_calls_present {
                    return None;
                }
                let call_id = message.tool_call_id?;
                let name = calls.get(&call_id)?.clone();
                if call_id.is_empty() || !answered.insert(call_id.clone()) {
                    return None;
                }
                let content = message
                    .content
                    .map(|text| vec![RequestPart::text(text)])
                    .unwrap_or_default();
                append_tool_result(
                    &mut ir,
                    RequestPart::ToolResult(ToolResultPart {
                        call_id,
                        name,
                        content,
                        is_error: false,
                        custom: false,
                        content_is_array: false,
                    }),
                );
            }
            _ => return None,
        }
    }
    Some((ir.system, ir.messages))
}

fn decode_chat_content(
    raw: Value,
    allow_media: bool,
    unknown: &mut UnknownFields,
) -> Result<(Vec<RequestPart>, bool), AdapterError> {
    if let Value::String(text) = raw {
        return Ok((vec![RequestPart::text(text)], true));
    }
    let mut items = match raw {
        Value::Array(items) => items,
        _ => return Err(AdapterError::invalid("content must be an array")),
    };
    let mut parts = Vec::new();
    // An empty or all-null array is an explicit empty prompt, not a skip.
    let mut all_absent = true;
    for (index, mut raw_item) in items.drain(..).enumerate() {
        unknown.push_index(index);
        if raw_item.is_null() {
            unknown.pop();
            continue;
        }
        all_absent = false;
        let item = as_object_mut(&mut raw_item, "content part")?;
        let kind = optional_str(item, "type", "content part type")?;
        match kind.as_str() {
            "text" => {
                unknown.strip_refused(
                    item,
                    CHAT_TEXT_PART_MEMBERS,
                    CHAT_TEXT_PART_REFUSED,
                    "content part",
                )?;
                parts.push(RequestPart::text(take_required_string(
                    item,
                    "text",
                    "text part",
                )?));
            }
            "refusal" => {
                unknown.strip(item, &["type", "refusal"]);
                parts.push(RequestPart::text(take_required_string(
                    item,
                    "refusal",
                    "refusal part",
                )?));
            }
            "image_url" if allow_media => {
                parts.push(RequestPart::Image(decode_chat_image(item, unknown)?));
            }
            "file" if allow_media => {
                parts.push(RequestPart::Document(decode_chat_document(item, unknown)?));
            }
            "input_audio" if allow_media => {
                parts.push(RequestPart::Audio(decode_chat_audio(item, unknown)?));
            }
            "image_url" | "file" | "input_audio" => {
                return Err(AdapterError::unsupported(
                    "multimodal content cannot be converted",
                ))
            }
            _ => {
                // A future content variant is skipped on its own; recognized
                // siblings on this message still convert.
                unknown.skip_unknown_variant(item, RequestSchema::ChatContentType);
            }
        }
        unknown.pop();
    }
    let usable = !parts.is_empty() || all_absent;
    Ok((parts, usable))
}

fn decode_chat_image(
    item: &mut Map<String, Value>,
    unknown: &mut UnknownFields,
) -> Result<ImagePart, AdapterError> {
    unknown.strip(item, &["type", "image_url"]);
    let Some(Value::Object(mut image)) = item.remove("image_url") else {
        return Err(AdapterError::invalid("image_url part requires image_url"));
    };
    unknown.push_key("image_url");
    unknown.strip(&image, &["url", "detail"]);
    let url = take_required_nonempty_string(&mut image, "url", "image_url url")?;
    let detail = take_optional_detail(&mut image, "image detail")?;
    unknown.pop();
    media::cross_image_from_wire_source_owned(url, detail, &mut unknown.strict_image_error)
}

fn decode_chat_document(
    item: &mut Map<String, Value>,
    unknown: &mut UnknownFields,
) -> Result<DocumentPart, AdapterError> {
    unknown.strip(item, &["type", "file"]);
    let Some(Value::Object(mut file)) = item.remove("file") else {
        return Err(AdapterError::invalid(
            "document content part source is required",
        ));
    };
    unknown.push_key("file");
    unknown.strip(&file, &["file_data", "filename"]);
    let filename = take_optional_string(&mut file, "filename", "file filename")?;
    let reference = take_required_nonempty_string(&mut file, "file_data", "file data")?;
    unknown.pop();
    let document = media::document_from_wire_data_owned(reference, filename, String::new(), true)?;
    if document.media_type != DOCUMENT_PDF && document.media_type != DOCUMENT_TEXT {
        return Err(AdapterError::unsupported(
            "Chat file only supports PDF or text/plain",
        ));
    }
    Ok(document)
}

fn decode_chat_audio(
    item: &mut Map<String, Value>,
    unknown: &mut UnknownFields,
) -> Result<AudioPart, AdapterError> {
    unknown.strip(item, &["type", "input_audio"]);
    let Some(Value::Object(mut audio)) = item.remove("input_audio") else {
        return Err(AdapterError::invalid(
            "input_audio part requires input_audio",
        ));
    };
    unknown.push_key("input_audio");
    unknown.strip(&audio, &["data", "format"]);
    let data = take_required_nonempty_string(&mut audio, "data", "audio data")?;
    let format = take_required_nonempty_string(&mut audio, "format", "audio format")?;
    unknown.pop();
    media::audio_from_chat_owned(data, format)
}

fn decode_chat_tool_call(
    raw: &Value,
    unknown: &mut UnknownFields,
) -> Result<Option<ToolCallPart>, AdapterError> {
    let call = as_object(raw, "tool call")?;
    let kind = optional_str(call, "type", "tool call type")?;
    if !kind.is_empty() && kind != "function" {
        // Do not reinterpret a future call kind as an executable function.
        unknown.skip_unknown_variant(call, RequestSchema::ChatToolCallType);
        return Ok(None);
    }
    unknown.strip(call, &["id", "type", "function"]);
    let id = optional_str(call, "id", "tool call id")?;
    let raw_function = member(call, "function")
        .ok_or_else(|| AdapterError::invalid("tool call function is required"))?;
    let function = as_object(raw_function, "tool call function")?;
    unknown.push_key("function");
    unknown.strip(function, &["name", "arguments"]);
    let name = required_str(function, "name", "tool call name")?;
    if name.is_empty() {
        return Err(AdapterError::invalid("tool call name must not be empty"));
    }
    let arguments = optional_str(function, "arguments", "tool call arguments")?;
    unknown.pop();
    Ok(Some(ToolCallPart {
        id,
        name,
        args: None,
        args_text: arguments,
        signature: String::new(),
        custom: false,
    }))
}

fn decode_chat_tools(
    raw: &Value,
    unknown: &mut UnknownFields,
) -> Result<Vec<RequestTool>, AdapterError> {
    let tools = as_array(raw, "tools")?;
    let mut out = Vec::new();
    unknown.push_key("tools");
    for (index, raw_tool) in tools.iter().enumerate() {
        unknown.push_index(index);
        if raw_tool.is_null() {
            unknown.pop();
            continue;
        }
        let tool = as_object(raw_tool, "tool")?;
        let kind = optional_str(tool, "type", "tool type")?;
        if !kind.is_empty() && kind != "function" {
            if server_tool_type(&kind) {
                return Err(AdapterError::unsupported_field(
                    "tools",
                    "server-side tools cannot be converted",
                ));
            }
            unknown.skip_unknown_variant(tool, RequestSchema::ChatToolType);
            unknown.pop();
            continue;
        }
        unknown.strip(tool, &["type", "function"]);
        let raw_function = member(tool, "function")
            .ok_or_else(|| AdapterError::invalid("function tool requires function"))?;
        let function = as_object(raw_function, "tool function")?;
        unknown.push_key("function");
        unknown.strip(function, &["name", "description", "parameters", "strict"]);
        out.push(decode_tool_definition(function, "parameters")?);
        unknown.pop();
        unknown.pop();
    }
    unknown.pop();
    Ok(out)
}

fn decode_tool_definition(
    function: &Map<String, Value>,
    schema_key: &str,
) -> Result<RequestTool, AdapterError> {
    let name = required_str(function, "name", "tool name")?;
    if name.is_empty() {
        return Err(AdapterError::invalid("tool name must not be empty"));
    }
    let description = optional_str(function, "description", "tool description")?;
    let parameters = match member(function, schema_key) {
        Some(raw) if !raw.is_object() => {
            return Err(AdapterError::invalid("tool parameters must be an object"))
        }
        Some(raw) => raw.clone(),
        None => empty_schema(),
    };
    let strict = optional_bool(function, "strict", "tool strict")?;
    Ok(RequestTool {
        name,
        description,
        parameters,
        strict,
        custom: false,
        custom_format: false,
    })
}

fn decode_openai_tool_choice(
    raw: &Value,
    nested: bool,
    tool_names: Option<&crate::tool_names::ToolNameMap>,
    unknown: &mut UnknownFields,
) -> Result<Option<RequestToolChoice>, AdapterError> {
    if let Some(mode) = raw.as_str() {
        return Ok(match mode {
            "auto" => Some(RequestToolChoice::Auto),
            "none" => Some(RequestToolChoice::None),
            "required" => Some(RequestToolChoice::Required),
            // A future mode takes the target's ordinary automatic choice.
            _ => Some(RequestToolChoice::Auto),
        });
    }
    let choice = as_object(raw, "tool_choice")?;
    if nested {
        unknown.strip(choice, &["type", "function"]);
    } else {
        unknown.strip(choice, &["type", "name", "namespace"]);
    }
    let kind = optional_str(choice, "type", "tool_choice type")?;
    if kind.is_empty() {
        return Ok(None);
    }
    if kind != "function" {
        // Never invent a named callable tool from an unknown discriminator;
        // the ordinary automatic choice is the safe default.
        unknown.skip_unknown_variant(choice, RequestSchema::ChatToolChoiceType);
        return Ok(Some(RequestToolChoice::Auto));
    }
    let name = if nested {
        let function = member(choice, "function")
            .ok_or_else(|| AdapterError::invalid("tool_choice function is required"))?;
        let function = as_object(function, "tool_choice function")?;
        unknown.push_key("function");
        unknown.strip(function, &["name"]);
        let name = required_str(function, "name", "tool_choice name")?;
        unknown.pop();
        name
    } else {
        let namespace = optional_str(choice, "namespace", "tool_choice namespace")?;
        let name = required_str(choice, "name", "tool_choice name")?;
        if namespace.is_empty() {
            name
        } else {
            tool_names
                .and_then(|names| names.alias(&namespace, &name))
                .ok_or_else(|| {
                    AdapterError::unsupported_field(
                        "tool_choice",
                        "namespaced tool_choice names an undeclared function",
                    )
                })?
                .to_string()
        }
    };
    Ok(Some(RequestToolChoice::Tool(name)))
}

fn decode_stop(raw: &Value, what: &str) -> Result<Vec<String>, AdapterError> {
    if let Some(text) = raw.as_str() {
        return Ok(vec![text.to_string()]);
    }
    let items = as_array(raw, what)?;
    let mut out = Vec::new();
    for item in items {
        if item.is_null() {
            continue;
        }
        out.push(as_str(item, what)?.to_string());
    }
    Ok(out)
}

fn decode_chat_response_format(
    raw: &Value,
    unknown: &mut UnknownFields,
) -> Result<Option<RequestFormat>, AdapterError> {
    let format = as_object(raw, "response_format")?;
    let kind = optional_str(format, "type", "response_format type")?;
    match kind.as_str() {
        "text" | "json_object" => {
            unknown.strip(format, &["type"]);
            Ok(Some(RequestFormat {
                kind: if kind == "text" {
                    RequestFormatKind::Text
                } else {
                    RequestFormatKind::JsonObject
                },
                name: String::new(),
                description: String::new(),
                schema: None,
                strict: None,
            }))
        }
        "json_schema" => {
            unknown.strip(format, &["type", "json_schema"]);
            let raw_schema = member(format, "json_schema").ok_or_else(|| {
                AdapterError::invalid("json_schema response format requires json_schema")
            })?;
            unknown.push_key("json_schema");
            let decoded = decode_schema_format(raw_schema, unknown);
            unknown.pop();
            decoded.map(Some)
        }
        "" => Ok(None),
        _ => {
            // Format is a configuration enum. A future value defaults to the
            // protocol's ordinary text response.
            unknown.skip_unknown_variant(format, RequestSchema::ChatResponseFormatType);
            Ok(Some(RequestFormat {
                kind: RequestFormatKind::Text,
                name: String::new(),
                description: String::new(),
                schema: None,
                strict: None,
            }))
        }
    }
}

fn decode_responses(
    snapshot: &RequestFields<'_, '_>,
    ir: &mut RequestIr,
    raw_input: Value,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    for key in ["previous_response_id", "conversation", "prompt"] {
        if snapshot.raw_field(key).is_some_and(|raw| !raw_is_null(raw)) {
            return Err(AdapterError::unsupported_field(
                key,
                format!("stateful Responses field {key} cannot be converted"),
            ));
        }
    }
    if snapshot
        .raw_field("item_reference")
        .is_some_and(|raw| !raw_is_null(raw))
    {
        return Err(AdapterError::unsupported_field(
            "item_reference",
            "item_reference requires server state and cannot be converted",
        ));
    }
    // Tools are decoded first because namespace declarations own the
    // reversible alias map that function-call history and tool choice use.
    if let Some(raw) = json_field(snapshot, "tools")? {
        let (tools, tool_names) = decode_responses_tools(&raw, losses, unknown)?;
        ir.tools = tools;
        ir.tool_names = tool_names;
    }
    if let Some(raw) = snapshot.raw_field("store") {
        // `store` is a retention control, not a state reference: an explicit
        // boolean converts, and the two OpenAI targets keep it exact while
        // Messages drops it with the other hints. Null is an omitted member.
        if !raw_is_null(raw) {
            ir.store = Some(as_bool(&parse_json_value(raw, "store")?, "store")?);
        }
    }
    if let Some(raw) = snapshot.raw_field("background") {
        if !raw_is_null(raw) {
            let background = as_bool(&parse_json_value(raw, "background")?, "background")?;
            if background {
                return Err(AdapterError::unsupported_field(
                    "background",
                    "background Responses requests cannot be converted",
                ));
            }
        }
    }
    if let Some(raw) = snapshot.raw_field("include") {
        if !raw_is_null(raw) {
            let include = parse_json_value(raw, "include")?;
            for entry in as_array(&include, "include")? {
                if entry.is_null() {
                    continue;
                }
                let value = as_str(entry, "include entry")?;
                // `include` is a capability list. Keep recognized values and
                // skip future ones; an unknown entry is not a malformed body.
                if value == "reasoning.encrypted_content" {
                    ir.include_encrypted = true;
                }
            }
        }
    }
    if let Some(raw) = snapshot.raw_field("stream_options") {
        if !raw_is_null(raw) {
            let options = parse_json_value(raw, "stream_options")?;
            if !as_object(&options, "stream_options")?.is_empty() {
                return Err(AdapterError::unsupported_field(
                    "stream_options",
                    "stream_options requests cannot be converted",
                ));
            }
        }
    }

    if let Some(raw) = json_field(snapshot, "instructions")? {
        let text = as_str(&raw, "instructions")?;
        if !text.is_empty() {
            ir.system.push(RequestPart::text(text.to_string()));
            unknown.usable();
        }
    }

    match raw_input {
        Value::String(text) => {
            unknown.usable();
            ir.messages.push(RequestMessage {
                role: RequestRole::User,
                parts: vec![RequestPart::text(text)],
            })
        }
        Value::Array(items) => {
            // Tool declarations inside the turn are request-scoped tools, so
            // merge them before conversation history resolves namespace
            // aliases. This is the one pass that keeps a late declaration from
            // changing how an earlier item is decoded.
            let mut names: std::collections::BTreeSet<String> =
                ir.tools.iter().map(|tool| tool.name.clone()).collect();
            let mut conversation = Vec::with_capacity(items.len());
            unknown.push_key("input");
            for (index, item) in items.into_iter().enumerate() {
                let additional = item
                    .as_object()
                    .and_then(|object| object.get("type"))
                    .and_then(Value::as_str)
                    == Some("additional_tools");
                if additional {
                    unknown.push_index(index);
                    let declared = decode_responses_additional_tools(
                        &item,
                        &mut ir.tools,
                        &mut names,
                        &mut ir.tool_names,
                        losses,
                        unknown,
                    )?;
                    unknown.pop();
                    // A declaration before the first conversation item is
                    // equivalent to a request-level tool and loses no
                    // placement. Only a later declaration moves a position
                    // the shared IR cannot carry.
                    if declared && !conversation.is_empty() {
                        losses.add(RequestLoss::AdditionalTools, 1);
                    }
                } else {
                    conversation.push((index, item));
                }
            }
            let tool_names = ir.tool_names.clone();
            for (index, raw) in conversation {
                unknown.push_index(index);
                decode_responses_item(raw, ir, losses, &tool_names, unknown)?;
                unknown.pop();
            }
            unknown.pop();
        }
        _ => return Err(AdapterError::invalid("input must be an array")),
    }

    if let Some(raw) = json_field(snapshot, "tool_choice")? {
        unknown.push_key("tool_choice");
        let choice = decode_openai_tool_choice(&raw, false, Some(&ir.tool_names), unknown);
        unknown.pop();
        ir.tool_choice = choice?;
    }
    if snapshot.raw_field("parallel_tool_calls").is_some() {
        ir.parallel_tool_calls = present_bool(snapshot, "parallel_tool_calls")?;
    }
    ir.max_tokens = optional_i64(snapshot, "max_output_tokens")?;
    if ir.max_tokens.is_some_and(|value| value < 0) {
        return Err(AdapterError::invalid(
            "max_output_tokens must not be negative",
        ));
    }
    ir.temperature = optional_number(snapshot, "temperature")?;
    ir.top_p = optional_number(snapshot, "top_p")?;
    if let Some(raw) = json_field(snapshot, "reasoning")? {
        unknown.push_key("reasoning");
        let reasoning = decode_responses_reasoning(&raw, unknown);
        unknown.pop();
        let reasoning = reasoning?;
        ir.reasoning = reasoning.intent;
        ir.reasoning_summary = reasoning.summary;
        ir.reasoning_context = reasoning.context;
    }
    if let Some(raw) = json_field(snapshot, "text")? {
        unknown.push_key("text");
        let decoded = decode_responses_text(&raw, unknown);
        unknown.pop();
        let (format, verbosity) = decoded?;
        ir.response_format = format;
        ir.verbosity = verbosity;
    }
    // opencode's Responses builder can leave the equivalent Chat spellings
    // beside the native members. They describe the same two hints; a
    // disagreement is invalid rather than choosing one.
    if let Some(effort) = optional_text(snapshot, "reasoning_effort")? {
        if let Some(effort) = normalize_effort_or_default(&effort) {
            if let Some(RequestReasoning::Effort(current)) = &ir.reasoning {
                if current != &effort {
                    return Err(AdapterError::invalid(
                        "reasoning.effort and reasoning_effort conflict",
                    ));
                }
            }
            ir.reasoning = Some(RequestReasoning::Effort(effort));
        }
    }
    if let Some(value) = optional_text(snapshot, "verbosity")? {
        if ir
            .verbosity
            .as_deref()
            .is_some_and(|current| current != value)
        {
            return Err(AdapterError::invalid(
                "text.verbosity and verbosity conflict",
            ));
        }
        ir.verbosity = Some(value);
    }
    if let Some(value) = optional_text(snapshot, "textVerbosity")? {
        if ir
            .verbosity
            .as_deref()
            .is_some_and(|current| current != value)
        {
            return Err(AdapterError::invalid(
                "text.verbosity and textVerbosity conflict",
            ));
        }
        ir.verbosity = Some(value);
    }
    ir.prompt_cache_key = optional_text(snapshot, "prompt_cache_key")?;
    ir.prompt_cache_options = decode_prompt_cache_options(snapshot)?;
    ir.prompt_cache_retention = optional_text(snapshot, "prompt_cache_retention")?;
    ir.safety_identifier = optional_text(snapshot, "safety_identifier")?;
    ir.user = optional_text(snapshot, "user")?;
    ir.metadata = optional_object(snapshot, "metadata")?;
    ir.client_metadata = optional_object(snapshot, "client_metadata")?;
    ir.service_tier = optional_text(snapshot, "service_tier")?;
    Ok(())
}

/// Decode the optional prompt-cache options object. Empty objects are omitted
/// so a target never materializes an empty member. Unknown members are kept
/// here; the target encoder decides whether they are portable.
fn decode_prompt_cache_options(
    snapshot: &RequestFields<'_, '_>,
) -> Result<Option<Value>, AdapterError> {
    let Some(raw) = snapshot.raw_field("prompt_cache_options") else {
        return Ok(None);
    };
    if raw_is_null(raw) {
        return Err(AdapterError::invalid(
            "prompt_cache_options must be an object",
        ));
    }
    let options = parse_json_value_with(raw, "prompt_cache_options", snapshot.numbers)?;
    if !options.is_object() {
        return Err(AdapterError::invalid(
            "prompt_cache_options must be an object",
        ));
    }
    Ok((!options.as_object().is_some_and(Map::is_empty)).then_some(options))
}

fn decode_responses_item(
    raw: Value,
    ir: &mut RequestIr,
    losses: &mut RequestLosses,
    tool_names: &crate::tool_names::ToolNameMap,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let mut item = match raw {
        Value::Object(item) => {
            unknown.present();
            item
        }
        Value::Null => return Ok(()),
        _ => return Err(AdapterError::invalid("input item must be an object")),
    };
    let mut kind = optional_str(&item, "type", "input item type")?;
    if kind.is_empty() && member(&item, "role").is_some() {
        kind = "message".to_string();
    }
    match kind.as_str() {
        "message" => {
            let usable = decode_responses_message(&mut item, ir, unknown)?;
            if usable {
                unknown.usable();
            }
            Ok(())
        }
        "function_call" => {
            decode_responses_call(&item, ir, tool_names, unknown)?;
            unknown.usable();
            Ok(())
        }
        "custom_tool_call" => {
            decode_responses_custom_call(&item, ir, tool_names, unknown)?;
            unknown.usable();
            Ok(())
        }
        "function_call_output" | "custom_tool_call_output" => {
            decode_responses_call_output(
                &mut item,
                ir,
                unknown,
                kind == "custom_tool_call_output",
            )?;
            unknown.usable();
            Ok(())
        }
        "reasoning" => {
            let part = decode_responses_reasoning_item(&item, unknown)?;
            append_assistant_part(ir, part);
            unknown.usable();
            Ok(())
        }
        "compaction" => {
            unknown.strip(&item, &["type", "encrypted_content", "id"]);
            let encrypted =
                required_str(&item, "encrypted_content", "compaction encrypted_content")?;
            if encrypted.is_empty() {
                return Err(AdapterError::invalid(
                    "compaction encrypted_content must not be empty",
                ));
            }
            if let Some(id) = member(&item, "id") {
                if !id.is_null() {
                    as_str(id, "compaction id")?;
                }
            }
            losses.add(RequestLoss::Compaction, 1);
            unknown.usable();
            Ok(())
        }
        "item_reference" => Err(AdapterError::unsupported_field(
            "item_reference",
            "item_reference requires server state and cannot be converted",
        )),
        "namespace" => Err(AdapterError::unsupported_field(
            "input",
            "namespace input items cannot be converted",
        )),
        _ => {
            if hosted_responses_item(&kind) {
                return Err(AdapterError::unsupported_field(
                    "input",
                    "hosted Responses items cannot be converted",
                ));
            }
            // A future item kind is skipped without inventing a message, call
            // or reasoning item in its place.
            unknown.skip_unknown_variant(&item, RequestSchema::ResponsesItemType);
            Ok(())
        }
    }
}

fn decode_responses_message(
    item: &mut Map<String, Value>,
    ir: &mut RequestIr,
    unknown: &mut UnknownFields,
) -> Result<bool, AdapterError> {
    let role = required_str(item, "role", "message role")?;
    let mut phase = None;
    if role == "assistant" {
        unknown.strip(item, &["type", "role", "content", "id", "status", "phase"]);
        // Status is replay bookkeeping. An incomplete or future status keeps
        // the message content and lets the target carry it as a normal turn.
        if let Some(status) = member(item, "status") {
            as_str(status, "message status")?;
        }
        // An id is Responses replay bookkeeping. No cross target in this
        // matrix can consume it, and Sluice does not treat its omission as
        // loss; validate it and leave it out of the IR. The phase is carried
        // on assistant text so a restored reasoning history replays it.
        if let Some(raw_id) = member(item, "id") {
            as_str(raw_id, "message id")?;
        }
        phase = match item.get("phase") {
            None => None,
            Some(Value::Null) => Some(RequestPhase::Null),
            Some(value) => Some(RequestPhase::Value(
                as_str(value, "message phase")?.to_string(),
            )),
        };
    } else {
        unknown.strip(item, &["type", "role", "content", "id"]);
        // A message id is replay bookkeeping on every role. It is validated
        // and dropped without a loss observation because no target consumes
        // it and the conversation content is unchanged.
        if let Some(raw_id) = member(item, "id") {
            as_str(raw_id, "message id")?;
        }
    }
    let raw_content = item
        .remove("content")
        .filter(|value| !value.is_null())
        .ok_or_else(|| AdapterError::invalid("message content is required"))?;
    unknown.push_key("content");
    let decoded = decode_responses_content(raw_content, role == "user", unknown);
    unknown.pop();
    let (mut parts, content_usable) = decoded?;
    if phase.is_some() {
        for part in &mut parts {
            if let RequestPart::Text { phase: target, .. } = part {
                *target = phase.clone();
            }
        }
    }
    if role == "assistant" {
        let usable = !parts.is_empty();
        append_assistant_parts(ir, parts);
        return Ok(usable);
    }
    match role.as_str() {
        "system" | "developer" => {
            if parts
                .iter()
                .any(|part| !matches!(part, RequestPart::Text { .. }))
            {
                return Err(AdapterError::invalid("system content must be text"));
            }
            let usable = !parts.is_empty();
            if ir.messages.is_empty() {
                ir.system.extend(parts);
            } else if usable {
                ir.messages.push(RequestMessage {
                    role: RequestRole::System,
                    parts,
                });
            }
            Ok(usable)
        }
        "user" => {
            let usable = content_usable;
            ir.messages.push(RequestMessage {
                role: RequestRole::User,
                parts,
            });
            Ok(usable)
        }
        _ => {
            unknown.skip(RequestSchema::ResponsesRole);
            Ok(false)
        }
    }
}

fn decode_responses_content(
    raw: Value,
    allow_media: bool,
    unknown: &mut UnknownFields,
) -> Result<(Vec<RequestPart>, bool), AdapterError> {
    if raw.is_null() {
        return Ok((Vec::new(), true));
    }
    if let Value::String(text) = raw {
        return Ok((vec![RequestPart::text(text)], true));
    }
    let mut items = match raw {
        Value::Array(items) => items,
        _ => return Err(AdapterError::invalid("content must be an array")),
    };
    let mut parts = Vec::new();
    let mut all_absent = true;
    for (index, mut raw_item) in items.drain(..).enumerate() {
        unknown.push_index(index);
        if raw_item.is_null() {
            unknown.pop();
            continue;
        }
        all_absent = false;
        let item = as_object_mut(&mut raw_item, "content part")?;
        let kind = optional_str(item, "type", "content part type")?;
        match kind.as_str() {
            "input_text" | "output_text" => {
                unknown.strip_refused(
                    item,
                    &["type", "text", "annotations"],
                    &["logprobs"],
                    "content part",
                )?;
                if let Some(annotations) = member(item, "annotations") {
                    if !as_array(annotations, "annotations")?.is_empty() {
                        return Err(AdapterError::unsupported(
                            "content citations cannot be converted",
                        ));
                    }
                }
                parts.push(RequestPart::text(take_required_string(
                    item,
                    "text",
                    "text part",
                )?));
            }
            "text" => {
                unknown.strip(item, &["type", "text"]);
                parts.push(RequestPart::text(take_required_string(
                    item,
                    "text",
                    "text part",
                )?));
            }
            "refusal" => {
                unknown.strip(item, &["type", "refusal"]);
                parts.push(RequestPart::text(take_required_string(
                    item,
                    "refusal",
                    "refusal part",
                )?));
            }
            "input_image" if allow_media => {
                parts.push(RequestPart::Image(decode_responses_image(item, unknown)?));
            }
            "input_file" if allow_media => {
                parts.push(RequestPart::Document(decode_responses_document(
                    item, unknown,
                )?));
            }
            "input_image" | "input_file" | "input_audio" | "image" | "file" | "audio" | "video"
            | "output_image" => {
                return Err(AdapterError::unsupported(
                    "multimodal content cannot be converted",
                ))
            }
            _ => {
                unknown.skip_unknown_variant(item, RequestSchema::ResponsesContentType);
            }
        }
        unknown.pop();
    }
    let usable = !parts.is_empty() || all_absent;
    Ok((parts, usable))
}

fn decode_responses_image(
    item: &mut Map<String, Value>,
    unknown: &mut UnknownFields,
) -> Result<ImagePart, AdapterError> {
    if item.contains_key("file_id") {
        return Err(
            AdapterError::unsupported("image file sources cannot be converted").unsupported_media(),
        );
    }
    unknown.strip(item, &["type", "image_url", "detail"]);
    let reference = take_required_nonempty_string(item, "image_url", "input_image image_url")?;
    let detail = take_optional_detail(item, "input_image detail")?;
    media::cross_image_from_wire_source_owned(reference, detail, &mut unknown.strict_image_error)
}

fn decode_responses_document(
    item: &mut Map<String, Value>,
    unknown: &mut UnknownFields,
) -> Result<DocumentPart, AdapterError> {
    if item.contains_key("file_id") {
        return Err(
            AdapterError::unsupported("document file sources cannot be converted")
                .unsupported_media(),
        );
    }
    unknown.strip(
        item,
        &["type", "file_data", "file_url", "filename", "detail"],
    );
    let has_data = item.contains_key("file_data");
    let has_url = item.contains_key("file_url");
    if has_data && has_url {
        return Err(AdapterError::invalid(
            "document content part names more than one source",
        ));
    }
    if !has_data && !has_url {
        return Err(AdapterError::invalid(
            "document content part source is required",
        ));
    }
    let filename = take_optional_string(item, "filename", "file filename")?;
    let detail = take_document_detail(item)?;
    let document = if has_data {
        let reference = take_required_nonempty_string(item, "file_data", "file data")?;
        let document = media::document_from_wire_data_owned(reference, filename, detail, false)?;
        if document.media_type != DOCUMENT_PDF && !document.detail.is_empty() {
            return Err(AdapterError::unsupported(
                "document detail applies only to PDF",
            ));
        }
        document
    } else {
        let reference = take_required_nonempty_string(item, "file_url", "file URL")?;
        DocumentPart {
            url: reference,
            filename,
            detail,
            ..DocumentPart::default()
        }
    };
    document.validate()?;
    validate_responses_document(&document)?;
    Ok(document)
}

/// Responses accepts a broad document media-type and extension guide. The
/// source form still owns the structural checks; this only narrows the target
/// vocabulary a Responses upstream actually speaks.
fn validate_responses_document(document: &DocumentPart) -> Result<(), AdapterError> {
    if document.url.is_empty() && !responses_document_media_type(&document.media_type) {
        return Err(
            AdapterError::unsupported("document media type is not supported").unsupported_media(),
        );
    }
    if let Some(extension) = document_file_extension(&document.filename) {
        if !responses_document_extension(&extension) {
            return Err(
                AdapterError::unsupported("document filename extension is not supported")
                    .unsupported_media(),
            );
        }
    }
    if !document.detail.is_empty() && !document_is_pdf(document) {
        return Err(
            AdapterError::unsupported("document detail applies only to PDF").unsupported_media(),
        );
    }
    Ok(())
}

fn document_is_pdf(document: &DocumentPart) -> bool {
    document.media_type == DOCUMENT_PDF
        || document_file_extension(&document.filename).as_deref() == Some("pdf")
}

fn document_file_extension(name: &str) -> Option<String> {
    let dot = name.rfind('.')?;
    if dot == name.len() - 1 {
        return None;
    }
    if name.rfind(['/', '\\']).is_some_and(|slash| slash > dot) {
        return None;
    }
    Some(name[dot + 1..].to_ascii_lowercase())
}

fn responses_document_media_type(media_type: &str) -> bool {
    const TYPES: &[&str] = &[
        "application/pdf",
        "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
        "application/vnd.ms-excel",
        "text/csv",
        "application/csv",
        "text/tsv",
        "text/x-iif",
        "application/x-iif",
        "application/vnd.google-apps.spreadsheet",
        "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
        "application/msword",
        "application/rtf",
        "text/rtf",
        "application/vnd.oasis.opendocument.text",
        "application/vnd.apple.pages",
        "application/vnd.google-apps.document",
        "application/vnd.apple.iwork",
        "application/vnd.openxmlformats-officedocument.presentationml.presentation",
        "application/vnd.ms-powerpoint",
        "application/vnd.apple.keynote",
        "application/vnd.google-apps.presentation",
        "application/javascript",
        "application/typescript",
        "text/xml",
        "text/x-shellscript",
        "text/x-rst",
        "text/x-makefile",
        "text/x-lisp",
        "text/x-asm",
        "text/vbscript",
        "text/css",
        "message/rfc822",
        "application/x-sql",
        "application/x-scala",
        "application/x-rust",
        "application/x-powershell",
        "text/x-diff",
        "text/x-patch",
        "application/x-patch",
        "text/plain",
        "text/markdown",
        "text/x-java",
        "text/x-script.python",
        "text/x-python",
        "text/x-c",
        "text/x-c++",
        "text/x-golang",
        "text/html",
        "text/x-php",
        "application/x-php",
        "application/x-httpd-php",
        "application/x-httpd-php-source",
        "text/x-ruby",
        "text/x-sh",
        "text/x-bash",
        "application/x-bash",
        "text/x-zsh",
        "text/x-tex",
        "text/x-csharp",
        "application/json",
        "text/x-typescript",
        "text/javascript",
        "text/x-go",
        "text/x-rust",
        "text/x-scala",
        "text/x-kotlin",
        "text/x-swift",
        "text/x-lua",
        "text/x-r",
        "text/x-julia",
        "text/x-perl",
        "text/x-objectivec",
        "text/x-objectivec++",
        "text/x-erlang",
        "text/x-elixir",
        "text/x-haskell",
        "text/x-clojure",
        "text/x-groovy",
        "text/x-dart",
        "text/x-awk",
        "application/x-awk",
        "text/jsx",
        "text/tsx",
        "text/x-handlebars",
        "text/x-mustache",
        "text/x-ejs",
        "text/x-jinja2",
        "text/x-liquid",
        "text/x-erb",
        "text/x-twig",
        "text/x-pug",
        "text/x-jade",
        "text/x-tmpl",
        "text/x-cmake",
        "text/x-dockerfile",
        "text/x-gradle",
        "text/x-ini",
        "text/x-properties",
        "text/x-protobuf",
        "application/x-protobuf",
        "text/x-sql",
        "text/x-sass",
        "text/x-scss",
        "text/x-less",
        "text/x-hcl",
        "text/x-terraform",
        "application/x-terraform",
        "text/x-toml",
        "application/x-toml",
        "application/graphql",
        "application/x-graphql",
        "text/x-graphql",
        "application/x-ndjson",
        "application/json5",
        "application/x-json5",
        "text/x-yaml",
        "application/toml",
        "application/x-yaml",
        "application/yaml",
        "text/x-astro",
        "text/srt",
        "application/x-subrip",
        "text/x-subrip",
        "text/vtt",
        "text/x-vcard",
        "text/calendar",
    ];
    TYPES.contains(&media_type)
}

fn responses_document_extension(extension: &str) -> bool {
    const EXTENSIONS: &[&str] = &[
        "pdf", "xla", "xlb", "xlc", "xlm", "xls", "xlsx", "xlt", "xlw", "csv", "tsv", "iif", "doc",
        "docx", "dot", "odt", "rtf", "pot", "ppa", "pps", "ppt", "pptx", "pwz", "wiz", "asm",
        "bat", "c", "cc", "conf", "cpp", "css", "cxx", "def", "dic", "eml", "h", "hh", "htm",
        "html", "ics", "ifb", "in", "js", "json", "ksh", "list", "log", "markdown", "md", "mht",
        "mhtml", "mime", "mjs", "nws", "pl", "py", "rst", "s", "sql", "srt", "text", "txt", "vcf",
        "vtt", "xml",
    ];
    EXTENSIONS.contains(&extension)
}

fn decode_responses_call(
    item: &Map<String, Value>,
    ir: &mut RequestIr,
    tool_names: &crate::tool_names::ToolNameMap,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    unknown.strip_refused(
        item,
        &[
            "type",
            "id",
            "call_id",
            "name",
            "namespace",
            "arguments",
            "status",
        ],
        &["async", "caller"],
        "function call",
    )?;
    let call_id = required_str(item, "call_id", "function_call call_id")?;
    let name = required_str(item, "name", "function_call name")?;
    let namespace = optional_str(item, "namespace", "function_call namespace")?;
    let name = if namespace.is_empty() {
        name
    } else {
        tool_names
            .alias(&namespace, &name)
            .ok_or_else(|| {
                AdapterError::unsupported_field(
                    "input",
                    "namespaced function call names an undeclared function",
                )
            })?
            .to_string()
    };
    let arguments = optional_str(item, "arguments", "function_call arguments")?;
    append_assistant_part(
        ir,
        RequestPart::ToolCall(ToolCallPart {
            id: call_id,
            name,
            args: arguments.is_empty().then(|| json!({})),
            args_text: arguments,
            signature: String::new(),
            custom: false,
        }),
    );
    Ok(())
}

fn decode_responses_custom_call(
    item: &Map<String, Value>,
    ir: &mut RequestIr,
    tool_names: &crate::tool_names::ToolNameMap,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    unknown.strip_refused(
        item,
        &[
            "type",
            "id",
            "call_id",
            "name",
            "namespace",
            "input",
            "status",
        ],
        &[],
        "custom tool call",
    )?;
    let call_id = required_str(item, "call_id", "custom_tool_call call_id")?;
    let name = required_str(item, "name", "custom_tool_call name")?;
    let namespace = optional_str(item, "namespace", "custom_tool_call namespace")?;
    let name = if namespace.is_empty() {
        name
    } else {
        tool_names
            .alias(&namespace, &name)
            .ok_or_else(|| {
                AdapterError::unsupported_field(
                    "input",
                    "namespaced custom tool call names an undeclared tool",
                )
            })?
            .to_string()
    };
    let input = required_str(item, "input", "custom_tool_call input")?;
    // A Chat function call carries one JSON argument object. The original
    // free-form string is preserved as its single `input` member.
    let args_text = serde_json::to_string(&json!({ "input": input }))
        .map_err(|_| AdapterError::invalid("custom tool input cannot be represented"))?;
    append_assistant_part(
        ir,
        RequestPart::ToolCall(ToolCallPart {
            id: call_id,
            name,
            args: None,
            args_text,
            signature: String::new(),
            custom: true,
        }),
    );
    Ok(())
}

fn decode_responses_call_output(
    item: &mut Map<String, Value>,
    ir: &mut RequestIr,
    unknown: &mut UnknownFields,
    custom: bool,
) -> Result<(), AdapterError> {
    unknown.strip(item, &["type", "id", "call_id", "output", "status"]);
    let call_id = required_str(item, "call_id", "function_call_output call_id")?;
    let output = item
        .remove("output")
        .ok_or_else(|| AdapterError::invalid("function_call_output output is required"))?;
    unknown.push_key("output");
    let content = decode_responses_content(output, false, unknown);
    unknown.pop();
    let content = content?.0;
    let part = RequestPart::ToolResult(ToolResultPart {
        call_id,
        name: String::new(),
        content,
        is_error: false,
        custom,
        content_is_array: false,
    });
    append_tool_result(ir, part);
    Ok(())
}

struct ResponsesReasoning {
    intent: Option<RequestReasoning>,
    summary: Option<String>,
    context: Option<String>,
}

fn decode_responses_reasoning(
    raw: &Value,
    unknown: &mut UnknownFields,
) -> Result<ResponsesReasoning, AdapterError> {
    let reasoning = as_object(raw, "reasoning")?;
    unknown.strip_refused(
        reasoning,
        &["effort", "summary", "context"],
        &["generate_summary"],
        "reasoning",
    )?;
    let effort = match member(reasoning, "effort") {
        None => None,
        Some(Value::Null) => None,
        Some(raw_effort) => {
            let effort = as_str(raw_effort, "reasoning effort")?;
            if effort.is_empty() {
                None
            } else {
                normalize_effort_or_default(effort).map(RequestReasoning::Effort)
            }
        }
    };
    let summary = match member(reasoning, "summary") {
        None => None,
        Some(Value::Null) => None,
        Some(raw_summary) => {
            let summary = as_str(raw_summary, "reasoning summary")?;
            (!summary.is_empty()).then(|| summary.to_owned())
        }
    };
    let context = match member(reasoning, "context") {
        None | Some(Value::Null) => None,
        Some(raw_context) => {
            let context = as_str(raw_context, "reasoning context")?;
            // Context selects a history scope. A future scope takes the
            // protocol's ordinary automatic scope.
            if matches!(context, "auto" | "current_turn" | "all_turns") {
                Some(context.to_owned())
            } else {
                Some("auto".to_owned())
            }
        }
    };
    Ok(ResponsesReasoning {
        intent: effort,
        summary,
        context,
    })
}

fn decode_responses_reasoning_item(
    item: &Map<String, Value>,
    unknown: &mut UnknownFields,
) -> Result<RequestPart, AdapterError> {
    unknown.strip(
        item,
        &[
            "type",
            "id",
            "summary",
            "content",
            "encrypted_content",
            "status",
        ],
    );
    let id = optional_str(item, "id", "reasoning id")?;
    let opaque = optional_str(item, "encrypted_content", "reasoning encrypted_content")?;
    let summary = decode_responses_reasoning_text(item, "summary", "summary_text", unknown)?;
    let content = decode_responses_reasoning_text(item, "content", "reasoning_text", unknown)?;
    if summary.is_some() && content.is_some() && summary != content {
        return Err(AdapterError::unsupported(
            "reasoning summary and content conflict",
        ));
    }
    let text = summary.or(content).unwrap_or_default();
    Ok(RequestPart::Thinking(ThinkingPart {
        text,
        id,
        signature: String::new(),
        opaque,
        origin: Some(Protocol::OpenAiResponses),
    }))
}

fn decode_responses_reasoning_text(
    item: &Map<String, Value>,
    key: &str,
    expected_kind: &str,
    unknown: &mut UnknownFields,
) -> Result<Option<String>, AdapterError> {
    let Some(raw) = member(item, key) else {
        return Ok(None);
    };
    if raw.is_null() {
        return Ok(None);
    }
    let entries = as_array(raw, "reasoning entry")?;
    let mut text = Vec::new();
    unknown.push_key(if key == "summary" {
        "summary"
    } else {
        "content"
    });
    for (index, raw_entry) in entries.iter().enumerate() {
        unknown.push_index(index);
        if raw_entry.is_null() {
            unknown.pop();
            continue;
        }
        let entry = as_object(raw_entry, "reasoning entry")?;
        let kind = optional_str(entry, "type", "reasoning part type")?;
        if kind != expected_kind {
            unknown.skip_unknown_variant(entry, RequestSchema::ResponsesReasoningType);
            unknown.pop();
            continue;
        }
        unknown.strip(entry, &["type", "text"]);
        let value = required_str(entry, "text", "reasoning text")?;
        text.push(RequestPart::text(value));
        unknown.pop();
    }
    unknown.pop();
    Ok(Some(text_of(&text, "\n\n")))
}

fn decode_responses_tools(
    raw: &Value,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<(Vec<RequestTool>, crate::tool_names::ToolNameMap), AdapterError> {
    let tools = as_array(raw, "tools")?;
    let mut out = Vec::new();
    let mut names = std::collections::BTreeSet::new();
    let mut tool_names = crate::tool_names::ToolNameMap::default();
    unknown.push_key("tools");
    for (index, raw_tool) in tools.iter().enumerate() {
        unknown.push_index(index);
        if raw_tool.is_null() {
            unknown.pop();
            continue;
        }
        decode_responses_tool(
            raw_tool,
            &mut out,
            &mut names,
            &mut tool_names,
            losses,
            unknown,
        )?;
        unknown.pop();
    }
    unknown.pop();
    Ok((out, tool_names))
}

fn decode_responses_tool(
    raw_tool: &Value,
    out: &mut Vec<RequestTool>,
    names: &mut std::collections::BTreeSet<String>,
    tool_names: &mut crate::tool_names::ToolNameMap,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let tool = as_object(raw_tool, "tool")?;
    let kind = optional_str(tool, "type", "tool type")?;
    match kind.as_str() {
        "" | "function" => {
            unknown.strip(
                tool,
                &["type", "name", "description", "parameters", "strict"],
            );
            let decoded = decode_tool_definition(tool, "parameters")?;
            if !names.insert(decoded.name.clone()) {
                return Err(AdapterError::unsupported_field(
                    "tools",
                    "duplicate tool names cannot be represented",
                ));
            }
            out.push(decoded);
        }
        "custom" => {
            let decoded = decode_responses_custom_tool(tool, losses, unknown)?;
            if !names.insert(decoded.name.clone()) {
                return Err(AdapterError::unsupported_field(
                    "tools",
                    "duplicate tool names cannot be represented",
                ));
            }
            // The custom alias is the original flat name; the namespace is
            // empty because there is no namespace wrapper.
            if !tool_names.insert_custom(decoded.name.clone(), String::new(), decoded.name.clone())
            {
                return Err(AdapterError::unsupported_field(
                    "tools",
                    "custom tool name cannot be represented",
                ));
            }
            out.push(decoded);
        }
        "namespace" => {
            unknown.strip(tool, &["type", "name", "description", "tools"]);
            let namespace = required_str(tool, "name", "namespace name")?;
            if namespace.is_empty() {
                return Err(AdapterError::invalid("namespace name is required"));
            }
            if let Some(description) = member(tool, "description") {
                as_str(description, "namespace description")?;
            }
            let Some(nested) = tool.get("tools").filter(|value| !value.is_null()) else {
                return Ok(());
            };
            unknown.push_key("tools");
            for (index, raw_nested) in as_array(nested, "namespace tools")?.iter().enumerate() {
                unknown.push_index(index);
                if raw_nested.is_null() {
                    unknown.pop();
                    continue;
                }
                let nested = as_object(raw_nested, "namespace function")?;
                let nested_kind = optional_str(nested, "type", "namespace function type")?;
                let mut decoded = match nested_kind.as_str() {
                    "" | "function" => {
                        unknown.strip(
                            nested,
                            &["type", "name", "description", "parameters", "strict"],
                        );
                        decode_tool_definition(nested, "parameters")?
                    }
                    "custom" => decode_responses_custom_tool(nested, losses, unknown)?,
                    _ => {
                        // Keep the declaration's usable siblings; only this
                        // future nested variant is skipped.
                        unknown.skip_unknown_variant(nested, RequestSchema::ResponsesToolType);
                        unknown.pop();
                        continue;
                    }
                };
                let alias = crate::tool_names::flatten_tool_name(&namespace, &decoded.name)
                    .ok_or_else(|| {
                        AdapterError::unsupported_field(
                            "tools",
                            "namespace tool name cannot be represented in a flat tool name",
                        )
                    })?;
                let inserted = if decoded.custom {
                    tool_names.insert_custom(alias.clone(), namespace.clone(), decoded.name.clone())
                } else {
                    tool_names.insert(alias.clone(), namespace.clone(), decoded.name.clone())
                };
                if !inserted {
                    return Err(AdapterError::unsupported_field(
                        "tools",
                        "namespace functions collapse to duplicate or ambiguous tool names",
                    ));
                }
                if !names.insert(alias.clone()) {
                    return Err(AdapterError::unsupported_field(
                        "tools",
                        "namespace functions collide with an existing tool name",
                    ));
                }
                decoded.name = alias;
                out.push(decoded);
                unknown.pop();
            }
            unknown.pop();
        }
        _ => {
            if server_tool_type(&kind) {
                return Err(AdapterError::unsupported_field(
                    "tools",
                    "server-side tools cannot be converted",
                ));
            }
            // A future tool kind is skipped. It never becomes an executable
            // function from an unrecognized discriminator.
            unknown.skip_unknown_variant(tool, RequestSchema::ResponsesToolType);
        }
    }
    Ok(())
}

/// Decode one Responses custom tool declaration into the Chat function spelling.
/// The free-form input schema is fixed; the original grammar/text format is a
/// source-only control, so an actual format member is dropped and counted once.
fn decode_responses_custom_tool(
    tool: &Map<String, Value>,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<RequestTool, AdapterError> {
    unknown.strip(tool, &["type", "name", "description", "format"]);
    let name = required_str(tool, "name", "custom tool name")?;
    if name.is_empty() {
        return Err(AdapterError::invalid("custom tool name must not be empty"));
    }
    let description = optional_str(tool, "description", "custom tool description")?;
    let has_format = member(tool, "format").is_some();
    if let Some(raw_format) = member(tool, "format") {
        let format = as_object(raw_format, "custom tool format")?;
        unknown.push_key("format");
        let kind = required_str(format, "type", "custom tool format type")?;
        match kind.as_str() {
            "text" => unknown.strip(format, &["type"]),
            "grammar" => {
                let syntax = required_str(format, "syntax", "custom tool grammar syntax")?;
                if matches!(syntax.as_str(), "lark" | "regex") {
                    unknown.strip(format, &["type", "syntax", "definition"]);
                    required_str(format, "definition", "custom tool grammar definition")?;
                } else {
                    // A future grammar syntax defaults to plain text. The
                    // declaration and tool stay usable.
                    unknown.strip(format, &["type", "syntax", "definition"]);
                }
            }
            _ => {
                // Format is a presentation control; a future kind defaults to
                // text instead of failing the tool declaration.
                unknown.strip(format, &["type"]);
            }
        }
        unknown.pop();
        losses.add(RequestLoss::HintField, 1);
    }
    Ok(RequestTool {
        name,
        description,
        parameters: custom_tool_schema(),
        strict: None,
        custom: true,
        custom_format: has_format,
    })
}

/// Merge one mid-conversation `additional_tools` declaration into the request
/// tool set. Returns whether it declared at least one tool. The declaration's
/// position cannot be carried by the shared request representation, so the
/// caller records one placement loss for a nonempty declaration that follows a
/// conversation item; a leading declaration merges with no placement loss.
fn decode_responses_additional_tools(
    item: &Value,
    tools: &mut Vec<RequestTool>,
    names: &mut std::collections::BTreeSet<String>,
    tool_names: &mut crate::tool_names::ToolNameMap,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<bool, AdapterError> {
    let object = as_object(item, "additional_tools item")?;
    unknown.strip(object, &["type", "role", "tools", "id"]);
    if required_str(object, "role", "additional_tools role")? != "developer" {
        return Err(AdapterError::unsupported(
            "additional_tools requires the developer role",
        ));
    }
    if let Some(id) = member(object, "id") {
        if !id.is_null() {
            as_str(id, "additional_tools id")?;
        }
    }
    let entries = member(object, "tools")
        .ok_or_else(|| AdapterError::invalid("additional_tools tools is required"))?;
    let before = tools.len();
    unknown.push_key("tools");
    for (index, raw_tool) in as_array(entries, "additional_tools tools")?
        .iter()
        .enumerate()
    {
        unknown.push_index(index);
        decode_responses_tool(raw_tool, tools, names, tool_names, losses, unknown)?;
        unknown.pop();
    }
    unknown.pop();
    Ok(tools.len() != before)
}

fn decode_responses_text(
    raw: &Value,
    unknown: &mut UnknownFields,
) -> Result<(Option<RequestFormat>, Option<String>), AdapterError> {
    let text = as_object(raw, "text")?;
    unknown.strip(text, &["format", "verbosity"]);
    let verbosity = match member(text, "verbosity") {
        None => None,
        Some(Value::Null) => None,
        Some(raw_verbosity) => {
            let verbosity = as_str(raw_verbosity, "text verbosity")?;
            (!verbosity.is_empty()).then(|| verbosity.to_owned())
        }
    };
    let Some(raw_format) = member(text, "format") else {
        return Ok((None, verbosity));
    };
    unknown.push_key("format");
    let format = as_object(raw_format, "text format")?;
    let kind = optional_str(format, "type", "text format type")?;
    let format = match kind.as_str() {
        "text" | "json_object" => {
            unknown.strip(format, &["type"]);
            Some(RequestFormat {
                kind: if kind == "text" {
                    RequestFormatKind::Text
                } else {
                    RequestFormatKind::JsonObject
                },
                name: String::new(),
                description: String::new(),
                schema: None,
                strict: None,
            })
        }
        "json_schema" => Some(decode_flat_schema_format(raw_format, unknown)?),
        "" => None,
        _ => {
            // A future format defaults to the ordinary text response.
            unknown.skip_unknown_variant(format, RequestSchema::ResponsesTextFormatType);
            Some(RequestFormat {
                kind: RequestFormatKind::Text,
                name: String::new(),
                description: String::new(),
                schema: None,
                strict: None,
            })
        }
    };
    unknown.pop();
    Ok((format, verbosity))
}

fn decode_schema_format(
    raw: &Value,
    unknown: &mut UnknownFields,
) -> Result<RequestFormat, AdapterError> {
    let spec = as_object(raw, "response format")?;
    unknown.strip(spec, &["name", "description", "schema", "strict"]);
    let name = optional_str(spec, "name", "response format name")?;
    let description = optional_str(spec, "description", "response format description")?;
    let schema = match member(spec, "schema") {
        Some(raw) if !raw.is_object() => {
            return Err(AdapterError::invalid(
                "response format schema must be an object",
            ))
        }
        Some(raw) => Some(raw.clone()),
        None => None,
    };
    let strict = optional_bool(spec, "strict", "response format strict")?;
    Ok(RequestFormat {
        kind: RequestFormatKind::JsonSchema,
        name,
        description,
        schema,
        strict,
    })
}

/// The Responses wire spells `text.format` as a flat JSON-schema object
/// (`type` beside `name`/`schema`/`strict`), unlike Chat's nested
/// `response_format.json_schema`. Both spellings describe the same format.
fn decode_flat_schema_format(
    raw: &Value,
    unknown: &mut UnknownFields,
) -> Result<RequestFormat, AdapterError> {
    let spec = as_object(raw, "text format")?;
    unknown.strip(spec, &["type", "name", "description", "schema", "strict"]);
    required_str(spec, "type", "text format type")?;
    let name = optional_str(spec, "name", "text format name")?;
    let description = optional_str(spec, "description", "text format description")?;
    let schema = match member(spec, "schema") {
        Some(raw) if !raw.is_object() => {
            return Err(AdapterError::invalid(
                "text format schema must be an object",
            ))
        }
        Some(raw) => Some(raw.clone()),
        None => None,
    };
    let strict = optional_bool(spec, "strict", "text format strict")?;
    Ok(RequestFormat {
        kind: RequestFormatKind::JsonSchema,
        name,
        description,
        schema,
        strict,
    })
}

fn decode_messages(
    snapshot: &RequestFields<'_, '_>,
    ir: &mut RequestIr,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let raw_max = json_field(snapshot, "max_tokens")?
        .ok_or_else(|| AdapterError::invalid("max_tokens is required"))?;
    let max_tokens = as_i64(&raw_max, "max_tokens", snapshot.numbers)?;
    if max_tokens <= 0 {
        return Err(AdapterError::invalid(
            "max_tokens must be a positive integer",
        ));
    }
    ir.max_tokens = Some(max_tokens);

    // An internal top-level overlay may preapply `safety_identifier` before the
    // Messages source is decoded. A present key, even an explicit null, is the
    // configured control and wins over the client's metadata.user_id.
    let safety_explicit = snapshot.raw_field("safety_identifier").is_some();
    ir.safety_identifier = optional_text(snapshot, "safety_identifier")?;
    if let Some(raw) = json_field(snapshot, "metadata")? {
        // Anthropic metadata is protocol-owned and names only `user_id`.
        // Unknown siblings are accepted, dropped and reported without a value;
        // OpenAI metadata stays opaque and free-form.
        let metadata = as_object(&raw, "metadata")?;
        if let Some(raw_user) = member(metadata, "user_id") {
            let user_id = as_str(raw_user, "metadata user_id")?;
            if user_id.len() > 512 {
                return Err(AdapterError::invalid(
                    "metadata user_id is longer than 512 bytes",
                ));
            }
            if !safety_explicit && ir.safety_identifier.is_none() && !user_id.is_empty() {
                ir.safety_identifier = Some(user_id.to_string());
            }
        }
        unknown.push_key("metadata");
        unknown.strip(metadata, &["user_id"]);
        unknown.pop();
    }

    if let Some(raw) = json_field(snapshot, "system")? {
        ir.system = decode_messages_system(&raw, losses, unknown)?;
    }

    let raw_messages = json_field(snapshot, "messages")?
        .ok_or_else(|| AdapterError::invalid("messages is required"))?;
    let messages = match raw_messages {
        Value::Array(messages) => messages,
        _ => return Err(AdapterError::invalid("messages must be an array")),
    };
    if messages.is_empty() {
        return Err(AdapterError::invalid("messages must not be empty"));
    }
    unknown.push_key("messages");
    for (index, raw) in messages.into_iter().enumerate() {
        unknown.push_index(index);
        if raw.is_null() {
            unknown.pop();
            continue;
        }
        unknown.present();
        let message = decode_messages_message(raw, losses, unknown)?;
        unknown.pop();
        if let Some(message) = message {
            if !message.parts.is_empty() {
                ir.messages.push(message);
            }
        }
    }
    unknown.pop();

    if let Some(raw) = json_field(snapshot, "tools")? {
        ir.tools = decode_messages_tools(&raw, losses, unknown)?;
    }
    if let Some(raw) = json_field(snapshot, "tool_choice")? {
        unknown.push_key("tool_choice");
        let decoded = decode_messages_tool_choice(&raw, ir, unknown);
        unknown.pop();
        decoded?;
    }
    if let Some(raw) = json_field(snapshot, "thinking")? {
        unknown.push_key("thinking");
        let decoded = decode_messages_thinking(&raw, snapshot.numbers, losses, unknown);
        unknown.pop();
        ir.reasoning = decoded?;
    }
    if let Some(raw) = json_field(snapshot, "output_config")? {
        unknown.push_key("output_config");
        let decoded = decode_messages_output_config(&raw, ir, unknown);
        unknown.pop();
        decoded?;
    }
    if let Some(raw) = json_field(snapshot, "context_management")? {
        unknown.push_key("context_management");
        let decoded = decode_messages_context_management(raw, unknown);
        unknown.pop();
        ir.context_management = decoded?;
    }
    ir.temperature = optional_number(snapshot, "temperature")?;
    ir.top_p = optional_number(snapshot, "top_p")?;
    ir.top_k = optional_i64(snapshot, "top_k")?;
    if let Some(raw) = json_field(snapshot, "stop_sequences")? {
        ir.stop = decode_stop(&raw, "stop_sequences")?;
    }
    Ok(())
}

fn decode_messages_system(
    raw: &Value,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<Vec<RequestPart>, AdapterError> {
    if let Some(text) = raw.as_str() {
        unknown.usable();
        return Ok(vec![RequestPart::text(text.to_string())]);
    }
    let blocks = as_array(raw, "system")?;
    let mut parts = Vec::new();
    unknown.push_key("system");
    for (index, raw_block) in blocks.iter().enumerate() {
        unknown.push_index(index);
        if raw_block.is_null() {
            unknown.pop();
            continue;
        }
        let mut block = as_object(raw_block, "system block")?.clone();
        let kind = optional_str(&block, "type", "system block type")?;
        match kind.as_str() {
            "text" | "" => {
                unknown.strip(&block, &["type", "text", "cache_control"]);
                take_cache_control(&mut block, "system block", losses)?;
                let text = required_str(&block, "text", "system text")?;
                parts.push(RequestPart::text(text));
                unknown.usable();
            }
            "image" | "document" | "tool_use" | "tool_result" | "thinking"
            | "redacted_thinking" | "search_result" => {
                return Err(AdapterError::invalid("system blocks must be text"))
            }
            kind if server_messages_block(kind) => {
                return Err(AdapterError::invalid("system blocks must be text"))
            }
            _ => {
                unknown.skip_unknown_variant(&block, RequestSchema::MessagesSystemType);
            }
        }
        unknown.pop();
    }
    unknown.pop();
    Ok(parts)
}

/// Drop one Messages `cache_control` marker, validating only that it is a JSON
/// object. Every target this crate writes treats caching as a hint; the marker
/// is never reinterpreted as content.
fn take_cache_control(
    object: &mut Map<String, Value>,
    what: &str,
    losses: &mut RequestLosses,
) -> Result<(), AdapterError> {
    let Some(raw) = object.remove("cache_control") else {
        return Ok(());
    };
    if raw.is_null() {
        return Ok(());
    }
    if !raw.is_object() {
        return Err(AdapterError::invalid(format!(
            "{what} cache_control must be an object"
        )));
    }
    losses.add(RequestLoss::CacheControl, 1);
    Ok(())
}

fn decode_messages_message(
    raw: Value,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<Option<RequestMessage>, AdapterError> {
    let mut message = match raw {
        Value::Object(message) => message,
        Value::Null => return Ok(None),
        _ => return Err(AdapterError::invalid("message must be an object")),
    };
    unknown.strip(&message, &["role", "content"]);
    let role = required_str(&message, "role", "message role")?;
    let role = match role.as_str() {
        "system" => RequestRole::System,
        "user" => RequestRole::User,
        "assistant" => RequestRole::Assistant,
        _ => {
            // Do not invent a role for a future discriminator.
            unknown.skip(RequestSchema::MessagesRole);
            return Ok(None);
        }
    };
    let raw_content = message
        .remove("content")
        .filter(|value| !value.is_null())
        .ok_or_else(|| AdapterError::invalid("message content is required"))?;
    unknown.push_key("content");
    let decoded = decode_messages_content(raw_content, role == RequestRole::User, losses, unknown);
    unknown.pop();
    let (parts, content_usable) = decoded?;
    if role == RequestRole::System
        && parts
            .iter()
            .any(|part| !matches!(part, RequestPart::Text { .. }))
    {
        return Err(AdapterError::invalid("system content must be text"));
    }
    if content_usable || !parts.is_empty() {
        unknown.usable();
    }
    Ok(Some(RequestMessage { role, parts }))
}

fn decode_messages_content(
    raw: Value,
    allow_media: bool,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<(Vec<RequestPart>, bool), AdapterError> {
    if raw.is_null() {
        return Ok((Vec::new(), true));
    }
    if let Value::String(text) = raw {
        return Ok((vec![RequestPart::text(text)], true));
    }
    let mut blocks = match raw {
        Value::Array(blocks) => blocks,
        _ => return Err(AdapterError::invalid("content must be an array")),
    };
    let mut parts = Vec::new();
    let mut all_absent = true;
    for (index, raw_block) in blocks.drain(..).enumerate() {
        unknown.push_index(index);
        if raw_block.is_null() {
            unknown.pop();
            continue;
        }
        all_absent = false;
        let part = decode_messages_block(raw_block, allow_media, losses, unknown);
        unknown.pop();
        if let Some(part) = part? {
            parts.push(part);
        }
    }
    let usable = !parts.is_empty() || all_absent;
    Ok((parts, usable))
}

fn decode_messages_block(
    raw: Value,
    allow_media: bool,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<Option<RequestPart>, AdapterError> {
    let mut block = match raw {
        Value::Object(block) => block,
        Value::Null => return Ok(None),
        _ => return Err(AdapterError::invalid("content block must be an object")),
    };
    let kind = optional_str(&block, "type", "content block type")?;
    match kind.as_str() {
        "text" => {
            unknown.strip(&block, &["type", "text", "cache_control"]);
            take_cache_control(&mut block, "text block", losses)?;
            Ok(Some(RequestPart::text(take_required_string(
                &mut block,
                "text",
                "text block",
            )?)))
        }
        "tool_use" => {
            unknown.strip(&block, &["type", "id", "name", "input", "cache_control"]);
            take_cache_control(&mut block, "tool_use", losses)?;
            let id = required_str(&block, "id", "tool_use id")?;
            let name = required_str(&block, "name", "tool_use name")?;
            let input = block
                .remove("input")
                .ok_or_else(|| AdapterError::invalid("tool_use input must be an object"))?;
            if !input.is_object() {
                return Err(AdapterError::invalid("tool_use input must be an object"));
            }
            Ok(Some(RequestPart::ToolCall(ToolCallPart {
                id,
                name,
                args: Some(input),
                args_text: String::new(),
                signature: String::new(),
                custom: false,
            })))
        }
        "tool_result" => {
            unknown.strip(
                &block,
                &[
                    "type",
                    "tool_use_id",
                    "content",
                    "is_error",
                    "cache_control",
                ],
            );
            take_cache_control(&mut block, "tool_result", losses)?;
            let call_id = required_str(&block, "tool_use_id", "tool_result tool_use_id")?;
            let content = match block.remove("content") {
                Some(raw) => {
                    unknown.push_key("content");
                    let content = decode_messages_tool_content(raw, losses, unknown);
                    unknown.pop();
                    content?
                }
                None => Vec::new(),
            };
            let is_error =
                optional_bool(&block, "is_error", "tool_result is_error")?.unwrap_or(false);
            Ok(Some(RequestPart::ToolResult(ToolResultPart {
                call_id,
                name: String::new(),
                content,
                is_error,
                custom: false,
                content_is_array: false,
            })))
        }
        "thinking" => {
            unknown.strip(&block, &["type", "thinking", "signature", "cache_control"]);
            take_cache_control(&mut block, "thinking block", losses)?;
            let text = optional_str(&block, "thinking", "thinking text")?;
            let signature = optional_str(&block, "signature", "thinking signature")?;
            Ok(Some(RequestPart::Thinking(ThinkingPart {
                text,
                id: String::new(),
                signature,
                opaque: String::new(),
                origin: Some(Protocol::AnthropicMessages),
            })))
        }
        "redacted_thinking" => {
            unknown.strip(&block, &["type", "data", "cache_control"]);
            take_cache_control(&mut block, "redacted_thinking", losses)?;
            let data = required_str(&block, "data", "redacted_thinking data")?;
            Ok(Some(RequestPart::Thinking(ThinkingPart {
                text: String::new(),
                id: String::new(),
                signature: String::new(),
                opaque: data,
                origin: Some(Protocol::AnthropicMessages),
            })))
        }
        "image" if allow_media => {
            take_cache_control(&mut block, "image block", losses)?;
            Ok(decode_messages_image(&mut block, unknown)?.map(RequestPart::Image))
        }
        "document" if allow_media => {
            take_cache_control(&mut block, "document block", losses)?;
            Ok(decode_messages_document(&mut block, unknown)?.map(RequestPart::Document))
        }
        "image" | "document" | "search_result" => Err(AdapterError::unsupported(
            "multimodal content cannot be converted",
        )),
        kind if server_messages_block(kind) => Err(AdapterError::unsupported(
            "server-side content blocks cannot be converted",
        )),
        _ => {
            unknown.skip_unknown_variant(&block, RequestSchema::MessagesBlockType);
            Ok(None)
        }
    }
}

fn decode_messages_image(
    block: &mut Map<String, Value>,
    unknown: &mut UnknownFields,
) -> Result<Option<ImagePart>, AdapterError> {
    unknown.strip(block, &["type", "source"]);
    let Some(Value::Object(mut source)) = block.remove("source") else {
        return Ok(None);
    };
    unknown.push_key("source");
    let kind = optional_str(&source, "type", "image source type")?;
    let mut part = ImagePart::default();
    match kind.as_str() {
        "base64" => {
            unknown.strip(&source, &["type", "media_type", "data"]);
            part.media_type =
                take_required_nonempty_string(&mut source, "media_type", "image media type")?;
            part.data = take_required_nonempty_string(&mut source, "data", "image data")?;
            if unknown.strict_image_error.is_none() {
                unknown.strict_image_error = part.validate().err();
            }
            part.media_type =
                media::canonical_image_media_type(&part.media_type, &part.data)?.to_owned();
        }
        "url" => {
            unknown.strip(&source, &["type", "url"]);
            part.url = take_required_nonempty_string(&mut source, "url", "image url")?;
        }
        "file" => {
            return Err(AdapterError::unsupported(
                "image file sources cannot be converted",
            ))
        }
        _ => {
            unknown.skip_unknown_variant(&source, RequestSchema::MessagesSourceType);
            unknown.pop();
            return Ok(None);
        }
    }
    unknown.pop();
    part.validate_cross()?;
    Ok(Some(part))
}

fn decode_messages_document(
    block: &mut Map<String, Value>,
    unknown: &mut UnknownFields,
) -> Result<Option<DocumentPart>, AdapterError> {
    unknown.strip(block, &["type", "source", "title", "context", "citations"]);
    // The newly admitted inline text path matches the Go decoder: explicit
    // null title/context are refused when citations are present. Previously
    // admitted source forms keep the historical null-as-absent behavior.
    let text_with_citations = block
        .get("source")
        .and_then(Value::as_object)
        .and_then(|source| source.get("type"))
        .and_then(Value::as_str)
        == Some("text")
        && block.contains_key("citations");
    if text_with_citations {
        for (key, what) in [("title", "document title"), ("context", "document context")] {
            if matches!(block.get(key), Some(Value::Null)) {
                return Err(AdapterError::unsupported(format!("{what} cannot be null")));
            }
        }
    }
    let mut document = DocumentPart {
        title: take_optional_string(block, "title", "document title")?,
        context: take_optional_string(block, "context", "document context")?,
        citations_enabled: document_citations(block, unknown)?,
        ..DocumentPart::default()
    };
    let Some(Value::Object(mut source)) = block.remove("source") else {
        return Ok(None);
    };
    unknown.push_key("source");
    let kind = optional_str(&source, "type", "document source type")?;
    match kind.as_str() {
        "base64" => {
            unknown.strip(&source, &["type", "media_type", "data"]);
            let media_type =
                take_required_nonempty_string(&mut source, "media_type", "document media type")?;
            if media_type != DOCUMENT_PDF {
                return Err(AdapterError::unsupported(
                    "document base64 source only supports PDF",
                ));
            }
            document.media_type = media_type;
            document.data = take_required_nonempty_string(&mut source, "data", "document data")?;
        }
        "text" => {
            unknown.strip(&source, &["type", "media_type", "data"]);
            let media_type =
                take_required_nonempty_string(&mut source, "media_type", "document media type")?;
            if media_type != DOCUMENT_TEXT {
                return Err(AdapterError::unsupported(
                    "document text source only supports text/plain",
                ));
            }
            document.media_type = media_type;
            document.data = take_required_nonempty_string(&mut source, "data", "document text")?;
        }
        "url" => {
            unknown.strip(&source, &["type", "url"]);
            document.url = take_required_nonempty_string(&mut source, "url", "document URL")?;
        }
        _ => {
            unknown.skip_unknown_variant(&source, RequestSchema::MessagesSourceType);
            unknown.pop();
            return Ok(None);
        }
    }
    unknown.pop();
    document.validate()?;
    Ok(Some(document))
}

fn decode_messages_tool_content(
    raw: Value,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<Vec<RequestPart>, AdapterError> {
    if raw.is_null() {
        return Ok(Vec::new());
    }
    if let Value::String(text) = raw {
        return Ok(vec![RequestPart::text(text)]);
    }
    let mut blocks = match raw {
        Value::Array(blocks) => blocks,
        _ => {
            return Err(AdapterError::invalid(
                "tool result content must be an array",
            ))
        }
    };
    let mut parts = Vec::new();
    for (index, mut raw_block) in blocks.drain(..).enumerate() {
        unknown.push_index(index);
        if raw_block.is_null() {
            unknown.pop();
            continue;
        }
        let block = as_object_mut(&mut raw_block, "tool result block")?;
        let kind = optional_str(block, "type", "tool result block type")?;
        match kind.as_str() {
            "text" | "" => {
                unknown.strip(block, &["type", "text", "cache_control"]);
                take_cache_control(block, "tool result block", losses)?;
                parts.push(RequestPart::text(take_required_string(
                    block,
                    "text",
                    "tool result text",
                )?));
            }
            "image" | "document" | "search_result" => {
                return Err(AdapterError::unsupported(
                    "tool result content cannot be represented",
                ))
            }
            kind if server_messages_block(kind) => {
                return Err(AdapterError::unsupported(
                    "tool result content cannot be represented",
                ))
            }
            _ => {
                unknown.skip_unknown_variant(block, RequestSchema::MessagesBlockType);
            }
        }
        unknown.pop();
    }
    Ok(parts)
}

fn decode_messages_tools(
    raw: &Value,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<Vec<RequestTool>, AdapterError> {
    let tools = as_array(raw, "tools")?;
    let mut out = Vec::new();
    unknown.push_key("tools");
    for (index, raw_tool) in tools.iter().enumerate() {
        unknown.push_index(index);
        if raw_tool.is_null() {
            unknown.pop();
            continue;
        }
        let mut tool = as_object(raw_tool, "tool")?.clone();
        let kind = optional_str(&tool, "type", "tool type")?;
        if !kind.is_empty() && kind != "custom" {
            if server_messages_tool(&kind) {
                return Err(AdapterError::unsupported_field(
                    "tools",
                    "server-side tools cannot be converted",
                ));
            }
            unknown.skip_unknown_variant(&tool, RequestSchema::MessagesToolType);
            unknown.pop();
            continue;
        }
        unknown.strip(
            &tool,
            &[
                "type",
                "name",
                "description",
                "input_schema",
                "strict",
                "cache_control",
                "defer_loading",
            ],
        );
        take_cache_control(&mut tool, "tool function", losses)?;
        if optional_bool(&tool, "defer_loading", "tool defer_loading")? == Some(true) {
            // Deferred loading is a tool-search hint. Sending the declaration
            // eagerly keeps the callable tool without silently retaining the
            // hint on a target that cannot schedule the load.
            losses.add(RequestLoss::ToolDeferLoading, 1);
        }
        out.push(decode_tool_definition(&tool, "input_schema")?);
        unknown.pop();
    }
    unknown.pop();
    Ok(out)
}

fn decode_messages_tool_choice(
    raw: &Value,
    ir: &mut RequestIr,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let choice = as_object(raw, "tool_choice")?;
    unknown.strip(choice, &["type", "name", "disable_parallel_tool_use"]);
    let kind = optional_str(choice, "type", "tool_choice type")?;
    let decoded = match kind.as_str() {
        "auto" => Some(RequestToolChoice::Auto),
        "any" => Some(RequestToolChoice::Required),
        "none" => Some(RequestToolChoice::None),
        "tool" => Some(RequestToolChoice::Tool(required_str(
            choice,
            "name",
            "tool_choice name",
        )?)),
        "" => None,
        _ => {
            // A future choice mode takes the ordinary automatic choice instead
            // of inventing a named callable tool.
            Some(RequestToolChoice::Auto)
        }
    };
    if matches!(kind.as_str(), "auto" | "any" | "none") && member(choice, "name").is_some() {
        return Err(AdapterError::unsupported(
            "tool_choice name is not supported",
        ));
    }
    if let Some(disable) = optional_bool(
        choice,
        "disable_parallel_tool_use",
        "disable_parallel_tool_use",
    )? {
        ir.parallel_tool_calls = Some(!disable);
    }
    ir.tool_choice = decoded;
    Ok(())
}

fn decode_messages_thinking(
    raw: &Value,
    numbers: &RequestNumbers,
    losses: &mut RequestLosses,
    unknown: &mut UnknownFields,
) -> Result<Option<RequestReasoning>, AdapterError> {
    let thinking = as_object(raw, "thinking")?;
    let kind = optional_str(thinking, "type", "thinking type")?;
    match kind.as_str() {
        "enabled" => {
            unknown.strip(thinking, &["type", "budget_tokens", "display"]);
            take_thinking_display(thinking, losses)?;
            let budget =
                optional_member_i64(thinking, "budget_tokens", "thinking budget_tokens", numbers)?
                    .ok_or_else(|| {
                        AdapterError::invalid("thinking budget_tokens must be positive")
                    })?;
            if budget < 1 {
                return Err(AdapterError::invalid(
                    "thinking budget_tokens must be positive",
                ));
            }
            Ok(Some(RequestReasoning::Budget(budget)))
        }
        "disabled" => {
            unknown.strip(thinking, &["type"]);
            Ok(Some(RequestReasoning::Disabled))
        }
        "adaptive" => {
            unknown.strip(thinking, &["type", "display"]);
            take_thinking_display(thinking, losses)?;
            Ok(Some(RequestReasoning::Adaptive))
        }
        "" => Ok(None),
        _ => {
            // A future thinking mode is a semantic variant, not a known
            // intent. Skip the control and keep its budget/display siblings
            // from being reinterpreted as a recognized mode.
            unknown.skip(RequestSchema::MessagesThinkingType);
            Ok(None)
        }
    }
}

/// Drop one Messages `thinking.display` value. The field only selects how a
/// response renders reasoning; no conversation target this codec writes carries
/// that presentation choice, so it is an observation, never content.
fn take_thinking_display(
    thinking: &Map<String, Value>,
    losses: &mut RequestLosses,
) -> Result<(), AdapterError> {
    let Some(raw) = member(thinking, "display") else {
        return Ok(());
    };
    // `display` is presentation only. A future label is treated as the
    // source's omitted form: keep the reasoning intent and drop the choice.
    as_str(raw, "thinking display")?;
    losses.add(RequestLoss::ThinkingDisplay, 1);
    Ok(())
}

/// Validate the Messages context-management envelope while retaining its exact
/// edit objects. The edits describe server-side history pruning: a Messages
/// target can replay them, and every foreign target counts one dropped edit.
fn decode_messages_context_management(
    mut raw: Value,
    unknown: &mut UnknownFields,
) -> Result<Option<Value>, AdapterError> {
    {
        let context = as_object(&raw, "context_management")?;
        unknown.strip(context, &["edits"]);
    }
    // The retained object is replayed exactly by a Messages target, so remove
    // the siblings that were just recorded. Edit members stay opaque.
    if let Value::Object(context) = &mut raw {
        context.retain(|key, _| key == "edits");
    }
    let context = as_object(&raw, "context_management")?;
    let Some(raw_edits) = context.get("edits") else {
        return Ok(None);
    };
    if raw_edits.is_null() {
        return Ok(None);
    }
    let edits = as_array(raw_edits, "context_management edits")?;
    if edits.is_empty() {
        return Err(AdapterError::invalid(
            "context_management edits must not be empty",
        ));
    }
    for edit in edits {
        if edit.is_null() {
            continue;
        }
        let edit = as_object(edit, "context management edit")?;
        let kind = required_str(edit, "type", "context management edit type")?;
        if kind.is_empty() {
            return Err(AdapterError::invalid(
                "context management edit type is required",
            ));
        }
    }
    Ok(Some(raw))
}

fn decode_messages_output_config(
    raw: &Value,
    ir: &mut RequestIr,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let output = as_object(raw, "output_config")?;
    unknown.strip(output, &["effort", "format"]);
    if let Some(raw_format) = member(output, "format") {
        unknown.push_key("format");
        let format = decode_messages_output_format(raw_format, unknown);
        unknown.pop();
        ir.response_format = format?;
    }
    let Some(raw_effort) = member(output, "effort") else {
        return Ok(());
    };
    let effort = as_str(raw_effort, "output_config effort")?.to_lowercase();
    if !matches!(effort.as_str(), "low" | "medium" | "high" | "xhigh" | "max") {
        // A future effort level is omitted so an explicit disabled/budget
        // thinking control keeps its meaning.
        return Ok(());
    }
    if matches!(
        ir.reasoning,
        Some(RequestReasoning::Disabled) | Some(RequestReasoning::Budget(_))
    ) {
        return Err(AdapterError::unsupported(
            "thinking and output_config.effort conflict",
        ));
    }
    ir.reasoning = Some(RequestReasoning::Effort(effort));
    Ok(())
}

/// Anthropic's structured-output shape is exactly
/// `{type:"json_schema", schema:<object>}`. It has no name or strict member;
/// Chat and Responses receive the shared deterministic name instead.
fn decode_messages_output_format(
    raw: &Value,
    unknown: &mut UnknownFields,
) -> Result<Option<RequestFormat>, AdapterError> {
    let format = as_object(raw, "output_config format")?;
    unknown.strip(format, &["type", "schema"]);
    let kind = optional_str(format, "type", "output_config format type")?;
    if kind != "json_schema" {
        // A future structured-output kind defaults to plain text.
        return Ok(None);
    }
    let schema = member(format, "schema")
        .ok_or_else(|| AdapterError::invalid("output_config format schema is required"))?;
    if !schema.is_object() {
        return Err(AdapterError::invalid(
            "output_config format schema must be an object",
        ));
    }
    Ok(Some(RequestFormat {
        kind: RequestFormatKind::JsonSchema,
        name: String::new(),
        description: String::new(),
        schema: Some(schema.clone()),
        strict: None,
    }))
}

// ---------------------------------------------------------------------------
// Gemini

fn decode_gemini(
    snapshot: &RequestFields<'_, '_>,
    ir: &mut RequestIr,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    for key in ["model", "stream", "cachedContent"] {
        if snapshot.raw_field(key).is_some_and(|raw| !raw_is_null(raw)) {
            return Err(AdapterError::unsupported(
                "Gemini request carries unsupported state",
            ));
        }
    }
    let raw_contents = json_field(snapshot, "contents")?
        .ok_or_else(|| AdapterError::invalid("contents is required"))?;
    let contents = as_array(&raw_contents, "contents")?;
    unknown.push_key("contents");
    for (index, raw) in contents.iter().enumerate() {
        unknown.push_index(index);
        if raw.is_null() {
            unknown.pop();
            continue;
        }
        unknown.present();
        let content = as_object(raw, "content")?;
        let role = optional_str(content, "role", "content role")?;
        let known_role = matches!(role.as_str(), "" | "user" | "model");
        if known_role {
            unknown.strip(content, &["role", "parts"]);
        }
        let allow_media = role.is_empty() || role == "user";
        let decoded = {
            unknown.push_key("parts");
            let decoded = member(content, "parts")
                .ok_or_else(|| AdapterError::invalid("parts is required"))
                .and_then(|parts| {
                    decode_gemini_parts(parts, allow_media, snapshot.numbers, unknown)
                });
            unknown.pop();
            decoded
        };
        let parts = decoded?;
        unknown.pop();
        if !known_role {
            // A future role carries no recognized turn semantics. Its parts
            // were still validated (media stays a refusal) but the turn itself
            // is skipped beside usable siblings.
            unknown.skip_unknown_variant(content, RequestSchema::GeminiContentRole);
            continue;
        }
        if parts.is_empty() {
            continue;
        }
        match role.as_str() {
            "model" => append_assistant_parts(ir, parts),
            _ => ir.messages.push(RequestMessage {
                role: RequestRole::User,
                parts,
            }),
        }
        unknown.usable();
    }
    unknown.pop();
    if ir.messages.is_empty() && unknown.skipped.is_none() {
        return Err(AdapterError::invalid(
            "contents must contain a conversation turn",
        ));
    }
    if let Some(raw) = json_field(snapshot, "systemInstruction")? {
        unknown.push_key("systemInstruction");
        let decoded = decode_gemini_system(&raw, ir, snapshot.numbers, unknown);
        unknown.pop();
        decoded?;
    }
    if let Some(raw) = json_field(snapshot, "tools")? {
        unknown.push_key("tools");
        let decoded = decode_gemini_tools(&raw, unknown);
        unknown.pop();
        ir.tools = decoded?;
    }
    if let Some(raw) = json_field(snapshot, "toolConfig")? {
        unknown.push_key("toolConfig");
        let decoded = decode_gemini_tool_config(&raw, ir, unknown);
        unknown.pop();
        decoded?;
    }
    if let Some(raw) = json_field(snapshot, "generationConfig")? {
        unknown.push_key("generationConfig");
        let decoded = decode_gemini_generation(&raw, ir, snapshot.numbers, unknown);
        unknown.pop();
        decoded?;
    }
    if let Some(raw) = json_field(snapshot, "safetySettings")? {
        if as_array(&raw, "safetySettings")?
            .iter()
            .any(|setting| !setting.is_null())
        {
            return Err(AdapterError::unsupported(
                "safety settings cannot be converted",
            ));
        }
    }
    Ok(())
}

fn decode_gemini_system(
    raw: &Value,
    ir: &mut RequestIr,
    numbers: &RequestNumbers,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let system = as_object(raw, "systemInstruction")?;
    unknown.strip(system, &["parts"]);
    let raw_parts = member(system, "parts")
        .ok_or_else(|| AdapterError::invalid("systemInstruction parts is required"))?;
    unknown.push_key("parts");
    let parts = decode_gemini_parts(raw_parts, false, numbers, unknown);
    unknown.pop();
    let parts = parts?;
    let mut usable = false;
    for part in parts {
        match part {
            RequestPart::Text {
                text, signature, ..
            } => {
                if !signature.is_empty() {
                    return Err(AdapterError::invalid("systemInstruction must be text"));
                }
                ir.system.push(RequestPart::text(text));
                usable = true;
            }
            _ => return Err(AdapterError::invalid("systemInstruction must be text")),
        }
    }
    if usable {
        unknown.usable();
    }
    Ok(())
}

const GEMINI_PART_MEMBERS: &[&str] = &[
    "text",
    "thought",
    "thoughtSignature",
    "functionCall",
    "functionResponse",
    "inlineData",
    "fileData",
    "videoMetadata",
    "executableCode",
    "codeExecutionResult",
];

/// Keep a known Gemini part variant from being reinterpreted as another one.
/// A null known sibling is the omitted form, not a conflict; genuinely unknown
/// siblings are stripped and reported.
fn strip_gemini_part_members(
    part: &Map<String, Value>,
    allowed: &[&str],
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    for key in GEMINI_PART_MEMBERS {
        if !allowed.contains(key) && member(part, key).is_some() {
            return Err(AdapterError::unsupported(
                "part contains an unsupported field",
            ));
        }
    }
    unknown.note(part, allowed, GEMINI_PART_MEMBERS);
    Ok(())
}

fn decode_gemini_parts(
    raw: &Value,
    allow_media: bool,
    numbers: &RequestNumbers,
    unknown: &mut UnknownFields,
) -> Result<Vec<RequestPart>, AdapterError> {
    let items = as_array(raw, "parts")?;
    let mut parts = Vec::new();
    for (index, raw_part) in items.iter().enumerate() {
        unknown.push_index(index);
        if raw_part.is_null() {
            unknown.pop();
            continue;
        }
        let part = as_object(raw_part, "part")?;
        if let Some(raw_text) = member(part, "text") {
            strip_gemini_part_members(part, &["text", "thought", "thoughtSignature"], unknown)?;
            let text = as_str(raw_text, "text")?.to_string();
            let thought = optional_bool(part, "thought", "thought")?.unwrap_or(false);
            let signature = optional_str(part, "thoughtSignature", "thoughtSignature")?;
            if thought {
                parts.push(RequestPart::Thinking(ThinkingPart {
                    text,
                    id: String::new(),
                    signature,
                    opaque: String::new(),
                    origin: Some(Protocol::Gemini),
                }));
            } else {
                parts.push(RequestPart::Text {
                    text,
                    phase: None,
                    signature,
                });
            }
        } else if let Some(raw_call) = member(part, "functionCall") {
            strip_gemini_part_members(part, &["functionCall", "thoughtSignature"], unknown)?;
            let call = as_object(raw_call, "functionCall")?;
            unknown.strip(call, &["id", "name", "args"]);
            let signature = optional_str(part, "thoughtSignature", "thoughtSignature")?;
            let id = optional_str(call, "id", "functionCall id")?;
            let name = required_str(call, "name", "functionCall name")?;
            let args = match member(call, "args") {
                Some(raw) if raw.is_object() => Some(raw.clone()),
                Some(_) => {
                    return Err(AdapterError::invalid("functionCall args must be an object"))
                }
                None => Some(json!({})),
            };
            parts.push(RequestPart::ToolCall(ToolCallPart {
                id,
                name,
                args,
                args_text: String::new(),
                signature,
                custom: false,
            }));
        } else if let Some(raw_result) = member(part, "functionResponse") {
            strip_gemini_part_members(part, &["functionResponse", "thoughtSignature"], unknown)?;
            if !optional_str(part, "thoughtSignature", "thoughtSignature")?.is_empty() {
                return Err(AdapterError::unsupported(
                    "signed tool results cannot be converted",
                ));
            }
            let result = as_object(raw_result, "functionResponse")?;
            unknown.strip(result, &["id", "name", "response"]);
            let call_id = optional_str(result, "id", "functionResponse id")?;
            let name = required_str(result, "name", "functionResponse name")?;
            let (text, is_error) = match member(result, "response") {
                Some(raw) => gemini_response_text(raw, numbers)?,
                None => (String::new(), false),
            };
            parts.push(RequestPart::ToolResult(ToolResultPart {
                call_id,
                name,
                content: vec![RequestPart::text(text)],
                is_error,
                custom: false,
                content_is_array: false,
            }));
        } else if part.get("inlineData").is_some() {
            if !allow_media {
                return Err(AdapterError::unsupported(
                    "multimodal content cannot be converted",
                ));
            }
            // Media parts stay on their explicit validation surface: unknown
            // media or metadata members are refused rather than stripped, so a
            // server-side media control is never silently ignored.
            ensure_only(part, &["inlineData", "videoMetadata"], "part")?;
            parts.push(decode_gemini_inline_data(part, numbers)?);
        } else if part.get("fileData").is_some() {
            return Err(
                AdapterError::unsupported("Gemini file data cannot be converted")
                    .unsupported_media(),
            );
        } else if part.get("executableCode").is_some() || part.get("codeExecutionResult").is_some()
        {
            return Err(AdapterError::unsupported("part type is not supported"));
        } else {
            // A future part variant is skipped on its own; recognized sibling
            // parts still convert.
            unknown.skip_unknown_variant(part, RequestSchema::GeminiPartType);
        }
        unknown.pop();
    }
    Ok(parts)
}

fn decode_gemini_inline_data(
    part: &Map<String, Value>,
    numbers: &RequestNumbers,
) -> Result<RequestPart, AdapterError> {
    let Some(raw_inline) = part.get("inlineData") else {
        return Err(AdapterError::invalid("inlineData is required"));
    };
    if raw_inline.is_null() {
        return Err(AdapterError::unsupported("inlineData cannot be null").unsupported_media());
    }
    let inline = as_object(raw_inline, "inlineData")?;
    ensure_only(inline, &["mimeType", "data"], "inlineData")?;
    decode_gemini_inline_object(part, inline, numbers)
}

fn decode_gemini_inline_object(
    part: &Map<String, Value>,
    inline: &Map<String, Value>,
    numbers: &RequestNumbers,
) -> Result<RequestPart, AdapterError> {
    let media_type = required_str(inline, "mimeType", "inlineData mimeType")?;
    let data = required_str(inline, "data", "inlineData data")?;
    match media_type.as_str() {
        DOCUMENT_PDF => {
            if member(part, "videoMetadata").is_some() {
                return Err(
                    AdapterError::unsupported("video metadata requires inline video")
                        .unsupported_media(),
                );
            }
            let document = DocumentPart {
                media_type,
                data,
                ..DocumentPart::default()
            };
            document.validate()?;
            Ok(RequestPart::Document(document))
        }
        media::AUDIO_WAV | media::AUDIO_MP3 | media::AUDIO_MPEG => {
            if member(part, "videoMetadata").is_some() {
                return Err(
                    AdapterError::unsupported("video metadata requires inline video")
                        .unsupported_media(),
                );
            }
            let audio = AudioPart {
                media_type,
                data,
                format: String::new(),
            };
            audio.validate()?;
            Ok(RequestPart::Audio(audio))
        }
        VIDEO_MP4 => {
            let video = decode_gemini_video(part, media_type, data, numbers)?;
            Ok(RequestPart::Video(video))
        }
        _ if media_type.starts_with("audio/") => {
            Err(AdapterError::unsupported("audio media type is not supported").unsupported_media())
        }
        _ if media_type.starts_with("video/") => {
            Err(AdapterError::unsupported("video media type is not supported").unsupported_media())
        }
        _ => {
            if member(part, "videoMetadata").is_some() {
                return Err(
                    AdapterError::unsupported("video metadata requires inline video")
                        .unsupported_media(),
                );
            }
            let image = ImagePart {
                media_type,
                data,
                ..ImagePart::default()
            };
            image.validate()?;
            Ok(RequestPart::Image(image))
        }
    }
}

fn decode_gemini_video(
    part: &Map<String, Value>,
    media_type: String,
    data: String,
    numbers: &RequestNumbers,
) -> Result<VideoPart, AdapterError> {
    let mut video = VideoPart {
        media_type,
        data,
        ..VideoPart::default()
    };
    if let Some(raw_meta) = part.get("videoMetadata") {
        if raw_meta.is_null() {
            return Err(
                AdapterError::unsupported("videoMetadata cannot be null").unsupported_media()
            );
        }
        let Some(raw_meta) = member(part, "videoMetadata") else {
            return Err(
                AdapterError::unsupported("videoMetadata cannot be null").unsupported_media()
            );
        };
        let meta = as_object(raw_meta, "videoMetadata")?;
        ensure_only(meta, &["startOffset", "endOffset", "fps"], "videoMetadata")?;
        video.start_offset = video_offset_string(meta, "startOffset", "video start offset")?;
        video.end_offset = video_offset_string(meta, "endOffset", "video end offset")?;
        if let Some(raw_fps) = meta.get("fps") {
            if raw_fps.is_null() {
                return Err(
                    AdapterError::unsupported("video fps cannot be null").unsupported_media()
                );
            }
            let number = raw_fps
                .as_number()
                .ok_or_else(|| AdapterError::invalid("video fps must be a finite number"))?;
            video.fps = numbers
                .raw(number)
                .map_or_else(|| number.to_string(), |raw| raw.get().to_owned());
        }
    }
    video.validate()?;
    Ok(video)
}

fn video_offset_string(
    meta: &Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<String, AdapterError> {
    let Some(raw) = meta.get(key) else {
        return Ok(String::new());
    };
    if raw.is_null() {
        return Err(AdapterError::unsupported(format!("{what} cannot be null")).unsupported_media());
    }
    let value = as_str(raw, what)?;
    if value.is_empty() {
        return Err(AdapterError::invalid(format!("{what} must not be empty")));
    }
    Ok(value.to_string())
}

fn gemini_media_part(
    role: RequestRole,
    part: &RequestPart,
    numbers: &RequestNumbers,
) -> Result<Value, AdapterError> {
    if role != RequestRole::User {
        return Err(AdapterError::unsupported(
            "multimodal content cannot be represented in model history",
        )
        .unsupported_media());
    }
    match part {
        RequestPart::Image(image) => gemini_image_part(image),
        RequestPart::Document(document) => gemini_document_part(document),
        RequestPart::Audio(audio) => gemini_audio_part(audio),
        RequestPart::Video(video) => gemini_video_part(video, numbers),
        _ => unreachable!("only media parts reach the Gemini media encoder"),
    }
}

fn gemini_inline_data(media_type: &str, data: &str) -> Value {
    json!({"inlineData": {"mimeType": media_type, "data": data}})
}

fn gemini_image_part(image: &ImagePart) -> Result<Value, AdapterError> {
    image.validate()?;
    if !image.url.is_empty() || !image.detail.is_empty() {
        return Err(AdapterError::unsupported(
            "image URLs or detail cannot be represented as Gemini inline content",
        )
        .unsupported_media());
    }
    Ok(gemini_inline_data(&image.media_type, &image.data))
}

fn gemini_document_part(document: &DocumentPart) -> Result<Value, AdapterError> {
    document.validate()?;
    if !document.url.is_empty() {
        return Err(AdapterError::unsupported(
            "document URLs cannot be represented as Gemini inline content",
        )
        .unsupported_media());
    }
    if document.media_type != DOCUMENT_PDF {
        return Err(
            AdapterError::unsupported("Gemini inline documents only support PDF")
                .unsupported_media(),
        );
    }
    if !document.filename.is_empty()
        || !document.title.is_empty()
        || !document.context.is_empty()
        || !document.detail.is_empty()
        || document.citations_enabled.is_some()
    {
        return Err(AdapterError::unsupported(
            "document metadata cannot be represented in Gemini inline content",
        )
        .unsupported_media());
    }
    Ok(gemini_inline_data(&document.media_type, &document.data))
}

fn gemini_audio_part(audio: &AudioPart) -> Result<Value, AdapterError> {
    audio.validate()?;
    if !audio.format.is_empty() || audio.media_type.is_empty() {
        return Err(AdapterError::unsupported(
            "audio cannot be represented as Gemini inline content",
        )
        .unsupported_media());
    }
    Ok(gemini_inline_data(&audio.media_type, &audio.data))
}

fn gemini_video_part(video: &VideoPart, numbers: &RequestNumbers) -> Result<Value, AdapterError> {
    video.validate()?;
    let mut part = Map::new();
    part.insert(
        "inlineData".into(),
        json!({"mimeType": video.media_type, "data": video.data}),
    );
    if !video.start_offset.is_empty() || !video.end_offset.is_empty() || !video.fps.is_empty() {
        let mut meta = Map::new();
        if !video.start_offset.is_empty() {
            meta.insert(
                "startOffset".into(),
                Value::String(video.start_offset.clone()),
            );
        }
        if !video.end_offset.is_empty() {
            meta.insert("endOffset".into(), Value::String(video.end_offset.clone()));
        }
        if !video.fps.is_empty() {
            let fps = numbers
                .decode(&video.fps)
                .map_err(|_| AdapterError::invalid("video fps must be a finite number"))?;
            meta.insert("fps".into(), fps);
        }
        part.insert("videoMetadata".into(), Value::Object(meta));
    }
    Ok(Value::Object(part))
}

fn gemini_response_text(
    raw: &Value,
    numbers: &RequestNumbers,
) -> Result<(String, bool), AdapterError> {
    let response = as_object(raw, "functionResponse response")?;
    if response.len() == 1 {
        for key in ["output", "result", "content", "error"] {
            if let Some(value) = response.get(key) {
                if let Some(text) = value.as_str() {
                    return Ok((text.to_string(), key == "error"));
                }
            }
        }
    }
    numbers
        .json_text(raw)
        .map(|text| (text, false))
        .map_err(|_| AdapterError::invalid("functionResponse response must be an object"))
}

const GEMINI_SERVER_TOOLS: &[&str] = &[
    "googleSearch",
    "googleSearchRetrieval",
    "codeExecution",
    "urlContext",
    "retrieval",
    "computerUse",
    "mcpServers",
];

fn decode_gemini_tools(
    raw: &Value,
    unknown: &mut UnknownFields,
) -> Result<Vec<RequestTool>, AdapterError> {
    let items = as_array(raw, "tools")?;
    let mut tools = Vec::new();
    for (index, raw_tool) in items.iter().enumerate() {
        unknown.push_index(index);
        if raw_tool.is_null() {
            unknown.pop();
            continue;
        }
        let item = as_object(raw_tool, "tool")?;
        for key in GEMINI_SERVER_TOOLS {
            if member(item, key).is_some() {
                return Err(AdapterError::unsupported(
                    "tool contains an unsupported field",
                ));
            }
        }
        unknown.note(item, &["functionDeclarations"], GEMINI_SERVER_TOOLS);
        let Some(raw_decls) = member(item, "functionDeclarations") else {
            unknown.pop();
            continue;
        };
        unknown.push_key("functionDeclarations");
        for (decl_index, raw_decl) in as_array(raw_decls, "functionDeclarations")?
            .iter()
            .enumerate()
        {
            unknown.push_index(decl_index);
            if raw_decl.is_null() {
                unknown.pop();
                continue;
            }
            let decl = as_object(raw_decl, "function declaration")?;
            unknown.strip(
                decl,
                &["name", "description", "parameters", "parametersJsonSchema"],
            );
            let name = required_str(decl, "name", "function declaration name")?;
            let description =
                optional_str(decl, "description", "function declaration description")?;
            let parameters = match (
                member(decl, "parametersJsonSchema"),
                member(decl, "parameters"),
            ) {
                (Some(_), Some(_)) => {
                    return Err(AdapterError::invalid(
                        "function declaration carries two schemas",
                    ))
                }
                (Some(raw), None) => raw.clone(),
                (None, Some(raw)) => openapi_schema(raw)?,
                (None, None) => empty_schema(),
            };
            tools.push(RequestTool {
                name,
                description,
                parameters,
                strict: None,
                custom: false,
                custom_format: false,
            });
            unknown.pop();
        }
        unknown.pop();
        unknown.pop();
    }
    Ok(tools)
}

fn decode_gemini_tool_config(
    raw: &Value,
    ir: &mut RequestIr,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let config = as_object(raw, "toolConfig")?;
    unknown.strip(config, &["functionCallingConfig"]);
    let Some(raw_calling) = member(config, "functionCallingConfig") else {
        return Ok(());
    };
    let calling = as_object(raw_calling, "functionCallingConfig")?;
    unknown.push_key("functionCallingConfig");
    let decoded = decode_gemini_function_calling(calling, ir, unknown);
    unknown.pop();
    decoded
}

fn decode_gemini_function_calling(
    calling: &Map<String, Value>,
    ir: &mut RequestIr,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    unknown.strip(calling, &["mode", "allowedFunctionNames"]);
    let mode = optional_str(calling, "mode", "functionCallingConfig mode")?;
    let names = match member(calling, "allowedFunctionNames") {
        Some(raw) => {
            let mut names = Vec::new();
            for name in as_array(raw, "allowedFunctionNames")? {
                if name.is_null() {
                    continue;
                }
                names.push(as_str(name, "allowedFunctionNames")?.to_string());
            }
            names
        }
        None => Vec::new(),
    };
    let mode = mode.to_uppercase();
    ir.tool_choice = Some(match mode.as_str() {
        "" | "AUTO" => RequestToolChoice::Auto,
        "NONE" => RequestToolChoice::None,
        "ANY" => match names.as_slice() {
            [] => RequestToolChoice::Required,
            [name] => RequestToolChoice::Tool(name.clone()),
            _ => return Err(AdapterError::invalid("ANY allows more than one function")),
        },
        "VALIDATED" => RequestToolChoice::Required,
        _ => {
            // A future mode takes the target's ordinary automatic choice
            // instead of inventing a named callable tool.
            unknown.skip(RequestSchema::GeminiToolChoiceMode);
            RequestToolChoice::Auto
        }
    });
    Ok(())
}

fn decode_gemini_generation(
    raw: &Value,
    ir: &mut RequestIr,
    numbers: &RequestNumbers,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let config = as_object(raw, "generationConfig")?;
    unknown.strip(
        config,
        &[
            "maxOutputTokens",
            "temperature",
            "topP",
            "topK",
            "seed",
            "presencePenalty",
            "frequencyPenalty",
            "stopSequences",
            "candidateCount",
            "responseMimeType",
            "responseSchema",
            "responseJsonSchema",
            "thinkingConfig",
            "responseModalities",
        ],
    );
    ir.max_tokens = optional_member_i64(config, "maxOutputTokens", "maxOutputTokens", numbers)?;
    if ir.max_tokens.is_some_and(|value| value < 0) {
        return Err(AdapterError::invalid(
            "maxOutputTokens must not be negative",
        ));
    }
    ir.temperature = optional_member_number(config, "temperature", "temperature")?;
    ir.top_p = optional_member_number(config, "topP", "topP")?;
    ir.top_k = optional_member_i64(config, "topK", "topK", numbers)?;
    ir.seed = optional_member_i64(config, "seed", "seed", numbers)?;
    ir.presence_penalty = optional_member_number(config, "presencePenalty", "presencePenalty")?;
    ir.frequency_penalty = optional_member_number(config, "frequencyPenalty", "frequencyPenalty")?;
    if let Some(raw) = member(config, "stopSequences") {
        ir.stop = decode_stop(raw, "stopSequences")?;
    }
    if let Some(raw) = member(config, "candidateCount") {
        if as_i64(raw, "candidateCount", numbers)? != 1 {
            return Err(AdapterError::unsupported(
                "only a single candidate can be converted",
            ));
        }
    }
    let mime = optional_str(config, "responseMimeType", "responseMimeType")?;
    let schema = match (
        member(config, "responseJsonSchema"),
        member(config, "responseSchema"),
    ) {
        (Some(_), Some(_)) => {
            return Err(AdapterError::unsupported(
                "generationConfig carries two schemas",
            ))
        }
        (Some(raw), None) => Some(raw.clone()),
        (None, Some(raw)) => Some(openapi_schema(raw)?),
        (None, None) => None,
    };
    let known_mime = matches!(mime.as_str(), "" | "text/plain" | "application/json");
    if !known_mime && schema.is_none() {
        // A future MIME type is a configuration enum: treat it as the omitted
        // form and let the target apply its ordinary text response.
        unknown.skip(RequestSchema::GeminiResponseMimeType);
    } else if let Some(schema) = schema {
        let mime = if known_mime { mime } else { String::new() };
        match mime.as_str() {
            "" | "application/json" => {
                ir.response_format = Some(RequestFormat {
                    kind: RequestFormatKind::JsonSchema,
                    name: String::new(),
                    description: String::new(),
                    schema: Some(schema),
                    strict: None,
                });
            }
            "text/plain" => {
                return Err(AdapterError::unsupported(
                    "response schema conflicts with its MIME type",
                ))
            }
            _ => unreachable!("known MIME types are matched above"),
        }
    } else if !mime.is_empty() {
        let kind = match mime.as_str() {
            "text/plain" => RequestFormatKind::Text,
            "application/json" => RequestFormatKind::JsonObject,
            _ => unreachable!("known MIME types are matched above"),
        };
        ir.response_format = Some(RequestFormat {
            kind,
            name: String::new(),
            description: String::new(),
            schema: None,
            strict: None,
        });
    }
    if let Some(raw) = member(config, "thinkingConfig") {
        let thinking = as_object(raw, "thinkingConfig")?;
        unknown.push_key("thinkingConfig");
        let decoded = decode_gemini_thinking(thinking, numbers, unknown);
        unknown.pop();
        ir.reasoning = decoded?;
    }
    if let Some(raw) = member(config, "responseModalities") {
        let modalities = as_array(raw, "responseModalities")?;
        for modality in modalities {
            if modality.is_null() {
                continue;
            }
            let value = as_str(modality, "responseModalities")?;
            match value.to_uppercase().as_str() {
                "TEXT" => {}
                "IMAGE" | "AUDIO" => {
                    return Err(AdapterError::unsupported(
                        "only text response modalities can be converted",
                    ))
                }
                // A future modality is a capability preference. Keep the
                // request and let a target that supports it apply its default.
                _ => {}
            }
        }
    }
    Ok(())
}

fn decode_gemini_thinking(
    thinking: &Map<String, Value>,
    numbers: &RequestNumbers,
    unknown: &mut UnknownFields,
) -> Result<Option<RequestReasoning>, AdapterError> {
    unknown.strip(thinking, &["thinkingLevel", "thinkingBudget"]);
    let level = optional_str(thinking, "thinkingLevel", "thinkingLevel")?;
    if !level.is_empty() {
        let level = level.to_lowercase();
        if matches!(level.as_str(), "low" | "medium" | "high") {
            return Ok(Some(RequestReasoning::Effort(level)));
        }
        // A future level is a configuration enum: omit it and keep a usable
        // budget sibling rather than failing the turn.
        unknown.skip(RequestSchema::GeminiThinkingLevel);
    }
    let Some(budget) = member(thinking, "thinkingBudget") else {
        return Ok(None);
    };
    let budget = as_i64(budget, "thinkingBudget", numbers)?;
    Ok(Some(match budget {
        0 => RequestReasoning::Disabled,
        value if value < 0 => RequestReasoning::Adaptive,
        value => RequestReasoning::Budget(value),
    }))
}

fn encode_gemini(ir: &RequestIr, numbers: &RequestNumbers) -> Result<Value, AdapterError> {
    let mut contents = Vec::new();
    for message in merge_turns(&ir.messages) {
        let role = match message.role {
            RequestRole::System => {
                return Err(AdapterError::unsupported(
                    "mid-history system content cannot be represented in Gemini",
                ))
            }
            RequestRole::User => "user",
            RequestRole::Assistant => "model",
        };
        let mut parts = Vec::new();
        for part in &message.parts {
            match part {
                RequestPart::Text {
                    text, signature, ..
                } => {
                    if !text.is_empty() || !signature.is_empty() {
                        let mut value = json!({"text": text});
                        if !signature.is_empty() {
                            value["thoughtSignature"] = Value::String(signature.clone());
                        }
                        parts.push(value);
                    }
                }
                RequestPart::Thinking(thinking) => {
                    if thinking.origin == Some(Protocol::Gemini) {
                        let mut value = json!({"text": thinking.text, "thought": true});
                        if !thinking.signature.is_empty() {
                            value["thoughtSignature"] = Value::String(thinking.signature.clone());
                        }
                        parts.push(value);
                    }
                    // A foreign signature or sealed payload was dropped before
                    // the strict signature guard. Gemini keeps thinking text
                    // only when Gemini itself issued it; other text is dropped
                    // with a recorded loss.
                }
                RequestPart::ToolCall(call) => {
                    if call.custom {
                        return Err(AdapterError::unsupported(
                            "Responses custom tool calls cannot be represented in Gemini",
                        ));
                    }
                    let mut function = Map::new();
                    if !call.id.is_empty() {
                        function.insert("id".into(), Value::String(call.id.clone()));
                    }
                    function.insert("name".into(), Value::String(call.name.clone()));
                    function.insert("args".into(), object_args(call, numbers)?);
                    let mut value = json!({"functionCall": function});
                    if !call.signature.is_empty() {
                        value["thoughtSignature"] = Value::String(call.signature.clone());
                    }
                    parts.push(value);
                }
                RequestPart::ToolResult(result) => {
                    if result.name.is_empty() {
                        return Err(AdapterError::invalid_tool_call_id(
                            "tool result names no tool call",
                        ));
                    }
                    let mut content = Vec::new();
                    for part in &result.content {
                        match part {
                            RequestPart::Text {
                                text, signature, ..
                            } => {
                                if !signature.is_empty() {
                                    return Err(AdapterError::unsupported(
                                        "Gemini tool result signatures cannot be represented",
                                    ));
                                }
                                content.push(text.as_str());
                            }
                            _ => {
                                return Err(AdapterError::unsupported(
                                    "tool result content cannot be represented",
                                ))
                            }
                        }
                    }
                    let key = if result.is_error { "error" } else { "output" };
                    let mut response = Map::new();
                    response.insert(key.into(), Value::String(content.join("\n")));
                    let mut function = Map::new();
                    if !result.call_id.is_empty() {
                        function.insert("id".into(), Value::String(result.call_id.clone()));
                    }
                    function.insert("name".into(), Value::String(result.name.clone()));
                    function.insert("response".into(), Value::Object(response));
                    parts.push(json!({"functionResponse": function}));
                }
                RequestPart::Image(_)
                | RequestPart::Document(_)
                | RequestPart::Audio(_)
                | RequestPart::Video(_) => {
                    parts.push(gemini_media_part(message.role, part, numbers)?);
                }
            }
        }
        if !parts.is_empty() {
            contents.push(json!({"role": role, "parts": parts}));
        }
    }
    let mut out = Map::new();
    out.insert(
        "contents".into(),
        if contents.is_empty() {
            Value::Null
        } else {
            Value::Array(contents)
        },
    );
    if !ir.system.is_empty() {
        let mut text = Vec::new();
        for part in &ir.system {
            match part {
                RequestPart::Text { text: value, .. } => text.push(value.as_str()),
                _ => {
                    return Err(AdapterError::unsupported(
                        "system content cannot be represented",
                    ))
                }
            }
        }
        out.insert(
            "systemInstruction".into(),
            json!({"parts": [{"text": text.join("\n\n")}]}),
        );
    }
    if !ir.tools.is_empty() {
        let mut declarations = Vec::new();
        for tool in &ir.tools {
            if tool.custom {
                return Err(AdapterError::unsupported(
                    "Responses custom tools cannot be represented in Gemini",
                ));
            }
            if tool.strict == Some(true) {
                return Err(AdapterError::unsupported(
                    "tool strict has no exact Gemini spelling",
                ));
            }
            let mut decl = Map::new();
            decl.insert("name".into(), Value::String(tool.name.clone()));
            if !tool.description.is_empty() {
                decl.insert(
                    "description".into(),
                    Value::String(tool.description.clone()),
                );
            }
            decl.insert("parametersJsonSchema".into(), tool.parameters.clone());
            declarations.push(Value::Object(decl));
        }
        out.insert(
            "tools".into(),
            json!([{"functionDeclarations": declarations}]),
        );
    }
    if let Some(choice) = &ir.tool_choice {
        let mut calling = Map::new();
        match choice {
            RequestToolChoice::Auto => {
                calling.insert("mode".into(), Value::String("AUTO".into()));
            }
            RequestToolChoice::None => {
                calling.insert("mode".into(), Value::String("NONE".into()));
            }
            RequestToolChoice::Required => {
                calling.insert("mode".into(), Value::String("ANY".into()));
            }
            RequestToolChoice::Tool(name) => {
                calling.insert("mode".into(), Value::String("ANY".into()));
                calling.insert("allowedFunctionNames".into(), json!([name]));
            }
        }
        out.insert(
            "toolConfig".into(),
            json!({"functionCallingConfig": calling}),
        );
    }
    if ir.parallel_tool_calls == Some(false) {
        return Err(AdapterError::unsupported(
            "parallel tool calls cannot be represented",
        ));
    }
    let mut generation = Map::new();
    if let Some(max) = ir.max_tokens {
        generation.insert("maxOutputTokens".into(), Value::from(max));
    }
    set_number(&mut generation, "temperature", &ir.temperature);
    set_number(&mut generation, "topP", &ir.top_p);
    if let Some(top_k) = ir.top_k {
        generation.insert("topK".into(), Value::from(top_k));
    }
    if !ir.stop.is_empty() {
        generation.insert("stopSequences".into(), json!(ir.stop));
    }
    if let Some(seed) = ir.seed {
        generation.insert("seed".into(), Value::from(seed));
    }
    set_number(&mut generation, "presencePenalty", &ir.presence_penalty);
    set_number(&mut generation, "frequencyPenalty", &ir.frequency_penalty);
    if let Some(format) = &ir.response_format {
        if format.kind != RequestFormatKind::Text {
            generation.insert(
                "responseMimeType".into(),
                Value::String("application/json".into()),
            );
            if let Some(schema) = &format.schema {
                generation.insert("responseJsonSchema".into(), schema.clone());
            }
        }
    }
    if let Some(reasoning) = &ir.reasoning {
        let mut thinking = Map::new();
        match reasoning {
            RequestReasoning::Disabled => {
                thinking.insert("thinkingBudget".into(), Value::from(0));
            }
            RequestReasoning::Budget(value) => {
                if *value < 0 {
                    return Err(AdapterError::unsupported(
                        "thinking budget is not a non-negative integer",
                    ));
                }
                thinking.insert("thinkingBudget".into(), Value::from(*value));
            }
            RequestReasoning::Effort(effort) if effort == "none" => {
                thinking.insert("thinkingBudget".into(), Value::from(0));
            }
            RequestReasoning::Effort(effort) => {
                if !matches!(effort.as_str(), "low" | "medium" | "high") {
                    return Err(AdapterError::unsupported(
                        "reasoning effort has no exact Gemini spelling",
                    ));
                }
                thinking.insert("thinkingLevel".into(), Value::String(effort.clone()));
            }
            RequestReasoning::Adaptive => {
                thinking.insert("thinkingBudget".into(), Value::from(-1));
            }
        }
        generation.insert("thinkingConfig".into(), Value::Object(thinking));
    }
    if !generation.is_empty() {
        out.insert("generationConfig".into(), Value::Object(generation));
    }
    Ok(Value::Object(out))
}

// ---------------------------------------------------------------------------
// Ollama

fn decode_ollama(
    snapshot: &RequestFields<'_, '_>,
    ir: &mut RequestIr,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let raw_messages = json_field(snapshot, "messages")?
        .ok_or_else(|| AdapterError::invalid("messages is required"))?;
    let messages = as_array(&raw_messages, "messages")?;
    if messages.is_empty() {
        return Err(AdapterError::invalid("messages must not be empty"));
    }
    unknown.push_key("messages");
    for (index, raw) in messages.iter().enumerate() {
        unknown.push_index(index);
        if raw.is_null() {
            unknown.pop();
            continue;
        }
        unknown.present();
        decode_ollama_message(raw, ir, snapshot.numbers, unknown)?;
        unknown.pop();
    }
    unknown.pop();
    if let Some(raw) = json_field(snapshot, "tools")? {
        unknown.push_key("tools");
        let decoded = decode_ollama_tools(&raw, unknown);
        unknown.pop();
        ir.tools = decoded?;
    }
    if let Some(raw) = json_field(snapshot, "format")? {
        if let Some(text) = raw.as_str() {
            if text == "json" {
                ir.response_format = Some(RequestFormat {
                    kind: RequestFormatKind::JsonObject,
                    name: String::new(),
                    description: String::new(),
                    schema: None,
                    strict: None,
                });
            } else if text.is_empty() {
                return Err(AdapterError::invalid("format is not recognized"));
            } else {
                // A future format name is a configuration enum: treat it as
                // the omitted form and keep the ordinary text response.
                unknown.skip(RequestSchema::OllamaResponseFormatType);
            }
        } else if raw.is_object() {
            ir.response_format = Some(RequestFormat {
                kind: RequestFormatKind::JsonSchema,
                name: String::new(),
                description: String::new(),
                schema: Some(raw),
                strict: None,
            });
        } else {
            return Err(AdapterError::invalid(
                "format must be a string or a schema object",
            ));
        }
    }
    if let Some(raw) = json_field(snapshot, "options")? {
        let options = as_object(&raw, "options")?;
        unknown.push_key("options");
        unknown.strip(
            options,
            &[
                "temperature",
                "top_p",
                "top_k",
                "num_predict",
                "stop",
                "seed",
                "presence_penalty",
                "frequency_penalty",
            ],
        );
        let decoded = decode_ollama_options(options, ir, snapshot.numbers);
        unknown.pop();
        decoded?;
    }
    if let Some(raw) = json_field(snapshot, "think")? {
        ir.reasoning = match raw {
            Value::Bool(true) => Some(RequestReasoning::Adaptive),
            Value::Bool(false) => Some(RequestReasoning::Disabled),
            Value::String(level) => {
                let level = level.to_lowercase();
                if level.is_empty() {
                    return Err(AdapterError::unsupported("think level is not recognized"));
                }
                if !matches!(level.as_str(), "low" | "medium" | "high") {
                    // A future level is a configuration enum: omit it and let
                    // the target apply its own default.
                    None
                } else {
                    Some(RequestReasoning::Effort(level))
                }
            }
            _ => return Err(AdapterError::invalid("think must be a boolean or a level")),
        };
    }
    Ok(())
}

fn decode_ollama_options(
    options: &Map<String, Value>,
    ir: &mut RequestIr,
    numbers: &RequestNumbers,
) -> Result<(), AdapterError> {
    ir.temperature = optional_member_number(options, "temperature", "temperature")?;
    ir.top_p = optional_member_number(options, "top_p", "top_p")?;
    ir.top_k = optional_member_i64(options, "top_k", "top_k", numbers)?;
    ir.max_tokens = optional_member_i64(options, "num_predict", "num_predict", numbers)?;
    if ir.max_tokens.is_some_and(|value| value < 0) {
        return Err(AdapterError::invalid("num_predict must not be negative"));
    }
    if let Some(raw) = member(options, "stop") {
        ir.stop = decode_stop(raw, "stop")?;
    }
    ir.seed = optional_member_i64(options, "seed", "seed", numbers)?;
    ir.presence_penalty = optional_member_number(options, "presence_penalty", "presence_penalty")?;
    ir.frequency_penalty =
        optional_member_number(options, "frequency_penalty", "frequency_penalty")?;
    Ok(())
}

fn decode_ollama_message(
    raw: &Value,
    ir: &mut RequestIr,
    numbers: &RequestNumbers,
    unknown: &mut UnknownFields,
) -> Result<(), AdapterError> {
    let message = as_object(raw, "message")?;
    let role = required_str(message, "role", "message role")?;
    match role.as_str() {
        "system" => {
            unknown.strip(message, &["role", "content"]);
            if !ir.messages.is_empty() {
                return Err(AdapterError::unsupported(
                    "system content after a conversation turn cannot be converted",
                ));
            }
            let text = required_str(message, "content", "system content")?;
            ir.system.push(RequestPart::text(text));
            unknown.usable();
        }
        "user" => {
            unknown.strip(message, &["role", "content", "images"]);
            if let Some(images) = member(message, "images") {
                if !as_array(images, "images")?.is_empty() {
                    return Err(AdapterError::unsupported(
                        "multimodal content cannot be converted",
                    ));
                }
            }
            let text = required_str(message, "content", "user content")?;
            if !text.is_empty() {
                ir.messages.push(RequestMessage {
                    role: RequestRole::User,
                    parts: vec![RequestPart::text(text)],
                });
            }
            unknown.usable();
        }
        "assistant" => {
            unknown.strip(message, &["role", "content", "thinking", "tool_calls"]);
            let mut parts = Vec::new();
            if let Some(raw) = member(message, "thinking") {
                let text = as_str(raw, "thinking")?;
                if !text.is_empty() {
                    parts.push(RequestPart::Thinking(ThinkingPart {
                        text: text.to_string(),
                        id: String::new(),
                        signature: String::new(),
                        opaque: String::new(),
                        origin: None,
                    }));
                }
            }
            if let Some(raw) = member(message, "content") {
                let text = as_str(raw, "assistant content")?;
                if !text.is_empty() {
                    parts.push(RequestPart::text(text.to_string()));
                }
            }
            if let Some(raw_calls) = member(message, "tool_calls") {
                unknown.push_key("tool_calls");
                for (index, raw_call) in as_array(raw_calls, "tool_calls")?.iter().enumerate() {
                    unknown.push_index(index);
                    if raw_call.is_null() {
                        unknown.pop();
                        continue;
                    }
                    let call = as_object(raw_call, "tool call")?;
                    let kind = optional_str(call, "type", "tool call type")?;
                    if !kind.is_empty() && kind != "function" {
                        // A future call kind carries no recognized semantics.
                        // Skip this call instead of presenting it as a
                        // function call.
                        unknown.skip_unknown_variant(call, RequestSchema::OllamaToolCallType);
                        unknown.pop();
                        continue;
                    }
                    unknown.strip(call, &["id", "type", "function"]);
                    let id = optional_str(call, "id", "tool call id")?;
                    let function = as_object(
                        member(call, "function").ok_or_else(|| {
                            AdapterError::invalid("tool call function is required")
                        })?,
                        "tool call function",
                    )?;
                    unknown.push_key("function");
                    unknown.strip(function, &["name", "arguments"]);
                    let decoded = decode_ollama_tool_call(id, function, numbers);
                    unknown.pop();
                    parts.push(decoded?);
                    unknown.pop();
                }
                unknown.pop();
            }
            if !parts.is_empty() {
                ir.messages.push(RequestMessage {
                    role: RequestRole::Assistant,
                    parts,
                });
            }
            unknown.usable();
        }
        "tool" => {
            unknown.strip(message, &["role", "content", "tool_name", "tool_call_id"]);
            let content = optional_str(message, "content", "tool content")?;
            let name = optional_str(message, "tool_name", "tool_name")?;
            let call_id = optional_str(message, "tool_call_id", "tool_call_id")?;
            append_tool_result(
                ir,
                RequestPart::ToolResult(ToolResultPart {
                    call_id,
                    name,
                    content: vec![RequestPart::text(content)],
                    is_error: false,
                    custom: false,
                    content_is_array: false,
                }),
            );
            unknown.usable();
        }
        _ if role.is_empty() => {
            return Err(AdapterError::unsupported("message role is not recognized"))
        }
        _ => {
            // A future role carries no recognized semantics. Skip this one
            // message instead of inventing a role for it.
            unknown.skip_unknown_variant(message, RequestSchema::OllamaMessageRole);
        }
    }
    Ok(())
}

fn decode_ollama_tool_call(
    id: String,
    function: &Map<String, Value>,
    numbers: &RequestNumbers,
) -> Result<RequestPart, AdapterError> {
    let name = required_str(function, "name", "tool call name")?;
    let arguments = member(function, "arguments");
    let (args, args_text) = match arguments {
        Some(Value::Object(_)) => (
            arguments.cloned(),
            arguments
                .map(|value| numbers.json_text(value).unwrap_or_default())
                .unwrap_or_default(),
        ),
        Some(Value::String(text)) => {
            if text.trim().is_empty() {
                (Some(json!({})), text.clone())
            } else if let Some(object) = numbers.decode(text).ok().filter(Value::is_object) {
                (Some(object), text.clone())
            } else {
                return Err(AdapterError::invalid(
                    "tool call arguments must be one JSON object",
                ));
            }
        }
        Some(_) => {
            return Err(AdapterError::invalid(
                "tool call arguments must be an object",
            ))
        }
        None => (Some(json!({})), String::new()),
    };
    Ok(RequestPart::ToolCall(ToolCallPart {
        id,
        name,
        args,
        args_text,
        signature: String::new(),
        custom: false,
    }))
}

const OLLAMA_SERVER_TOOLS: &[&str] = &["web_search", "web_fetch"];

fn decode_ollama_tools(
    raw: &Value,
    unknown: &mut UnknownFields,
) -> Result<Vec<RequestTool>, AdapterError> {
    let items = as_array(raw, "tools")?;
    let mut tools = Vec::new();
    for (index, raw_tool) in items.iter().enumerate() {
        unknown.push_index(index);
        if raw_tool.is_null() {
            unknown.pop();
            continue;
        }
        let item = as_object(raw_tool, "tool")?;
        // The Go Ollama decoder requires the type before it checks the member
        // set, so a missing type stays invalid_body even with an unknown key.
        let kind = required_str(item, "type", "tool type")?;
        if kind.is_empty() || OLLAMA_SERVER_TOOLS.contains(&kind.as_str()) {
            return Err(AdapterError::unsupported(
                "only client function tools can be converted",
            ));
        }
        if kind != "function" {
            // A future tool kind is skipped on its own; recognized sibling
            // declarations still convert.
            unknown.skip_unknown_variant(item, RequestSchema::OllamaToolType);
            unknown.pop();
            continue;
        }
        unknown.strip(item, &["type", "function"]);
        let function = as_object(
            member(item, "function")
                .ok_or_else(|| AdapterError::invalid("function tool requires function"))?,
            "tool function",
        )?;
        unknown.push_key("function");
        unknown.strip(function, &["name", "description", "parameters", "strict"]);
        let decoded = decode_tool_definition(function, "parameters");
        unknown.pop();
        tools.push(decoded?);
        unknown.pop();
    }
    Ok(tools)
}

fn encode_ollama(
    ir: &RequestIr,
    model: &str,
    numbers: &RequestNumbers,
) -> Result<Value, AdapterError> {
    let mut messages = Vec::new();
    if !ir.system.is_empty() {
        let mut text = Vec::new();
        for part in &ir.system {
            match part {
                RequestPart::Text { text: value, .. } => text.push(value.as_str()),
                _ => {
                    return Err(AdapterError::unsupported(
                        "system content cannot be represented",
                    ))
                }
            }
        }
        messages.push(json!({"role": "system", "content": text.join("\n\n")}));
    }
    for message in &ir.messages {
        match message.role {
            RequestRole::System => {
                let mut text = Vec::new();
                for part in &message.parts {
                    match part {
                        RequestPart::Text { text: value, .. } => text.push(value.as_str()),
                        _ => {
                            return Err(AdapterError::unsupported(
                                "system content cannot be represented",
                            ))
                        }
                    }
                }
                messages.push(json!({"role": "system", "content": text.join("\n\n")}));
            }
            RequestRole::User => {
                let mut text = Vec::new();
                for part in &message.parts {
                    match part {
                        RequestPart::Text { text: value, .. } => text.push(value.clone()),
                        RequestPart::ToolResult(result) => {
                            let mut content = Vec::new();
                            for part in &result.content {
                                match part {
                                    RequestPart::Text { text: value, .. } => {
                                        content.push(value.as_str())
                                    }
                                    _ => {
                                        return Err(AdapterError::unsupported(
                                            "tool result content cannot be represented",
                                        ))
                                    }
                                }
                            }
                            let mut tool = json!({"role": "tool", "content": content.join("\n")});
                            if !result.name.is_empty() {
                                tool["tool_name"] = Value::String(result.name.clone());
                            }
                            if !result.call_id.is_empty() {
                                tool["tool_call_id"] = Value::String(result.call_id.clone());
                            }
                            messages.push(tool);
                        }
                        RequestPart::Image(image) => {
                            image.validate()?;
                            return Err(AdapterError::unsupported(
                                "image cannot be represented in Ollama",
                            )
                            .unsupported_media());
                        }
                        RequestPart::Document(document) => {
                            document.validate()?;
                            return Err(AdapterError::unsupported(
                                "document cannot be represented in Ollama",
                            )
                            .unsupported_media());
                        }
                        RequestPart::Video(video) => {
                            video.validate()?;
                            return Err(AdapterError::unsupported(
                                "video cannot be represented in Ollama",
                            )
                            .unsupported_media());
                        }
                        _ => {
                            return Err(AdapterError::unsupported(
                                "user content cannot be represented",
                            ))
                        }
                    }
                }
                if !text.is_empty() {
                    messages.push(json!({"role": "user", "content": text.join("\n\n")}));
                }
            }
            RequestRole::Assistant => {
                let mut text = Vec::new();
                let mut thinking = Vec::new();
                let mut calls = Vec::new();
                for part in &message.parts {
                    match part {
                        RequestPart::Text { text: value, .. } => text.push(value.as_str()),
                        RequestPart::Thinking(reasoning) => {
                            // A foreign signature or sealed payload was dropped
                            // before the strict signature guard. Ollama keeps
                            // the thinking text in its own `thinking` member.
                            if !reasoning.text.is_empty() {
                                thinking.push(reasoning.text.as_str());
                            }
                        }
                        RequestPart::ToolCall(call) => {
                            if call.custom {
                                return Err(AdapterError::unsupported(
                                    "Responses custom tool calls cannot be represented in Ollama",
                                ));
                            }
                            calls.push(json!({
                                "id": call.id,
                                "function": {
                                    "name": call.name,
                                    "arguments": object_args(call, numbers)?,
                                }
                            }));
                        }
                        RequestPart::ToolResult(_) => {
                            return Err(AdapterError::unsupported(
                                "assistant content cannot be represented",
                            ))
                        }
                        _ => {
                            return Err(AdapterError::unsupported(
                                "assistant content cannot be represented",
                            ))
                        }
                    }
                }
                let mut assistant = Map::new();
                assistant.insert("role".into(), Value::String("assistant".into()));
                assistant.insert("content".into(), Value::String(text.concat()));
                if !thinking.is_empty() {
                    assistant.insert("thinking".into(), Value::String(thinking.join("\n\n")));
                }
                if !calls.is_empty() {
                    assistant.insert("tool_calls".into(), Value::Array(calls));
                }
                messages.push(Value::Object(assistant));
            }
        }
    }
    let mut out = Map::new();
    out.insert("model".into(), Value::String(model.to_string()));
    out.insert(
        "messages".into(),
        if messages.is_empty() {
            Value::Null
        } else {
            Value::Array(messages)
        },
    );
    if !ir.tools.is_empty() {
        if ir.tools.iter().any(|tool| tool.custom) {
            return Err(AdapterError::unsupported(
                "Responses custom tools cannot be represented in Ollama",
            ));
        }
        if ir.tools.iter().any(|tool| tool.strict == Some(true)) {
            return Err(AdapterError::unsupported(
                "tool strict has no exact Ollama spelling",
            ));
        }
        out.insert("tools".into(), Value::Array(chat_tools(&ir.tools)));
    }
    if ir
        .tool_choice
        .as_ref()
        .is_some_and(|choice| !matches!(choice, RequestToolChoice::Auto))
    {
        return Err(AdapterError::unsupported(
            "tool choice has no exact Ollama spelling",
        ));
    }
    if ir.parallel_tool_calls == Some(false) {
        return Err(AdapterError::unsupported(
            "parallel tool calls cannot be represented",
        ));
    }
    if let Some(format) = &ir.response_format {
        match format.kind {
            RequestFormatKind::Text => {}
            RequestFormatKind::JsonObject => {
                out.insert("format".into(), Value::String("json".into()));
            }
            RequestFormatKind::JsonSchema => {
                if let Some(schema) = &format.schema {
                    out.insert("format".into(), schema.clone());
                }
            }
        }
    }
    let mut options = Map::new();
    set_number(&mut options, "temperature", &ir.temperature);
    set_number(&mut options, "top_p", &ir.top_p);
    if let Some(top_k) = ir.top_k {
        options.insert("top_k".into(), Value::from(top_k));
    }
    if let Some(max) = ir.max_tokens {
        options.insert("num_predict".into(), Value::from(max));
    }
    if !ir.stop.is_empty() {
        options.insert("stop".into(), json!(ir.stop));
    }
    if let Some(seed) = ir.seed {
        options.insert("seed".into(), Value::from(seed));
    }
    set_number(&mut options, "presence_penalty", &ir.presence_penalty);
    set_number(&mut options, "frequency_penalty", &ir.frequency_penalty);
    if !options.is_empty() {
        out.insert("options".into(), Value::Object(options));
    }
    if let Some(reasoning) = &ir.reasoning {
        match reasoning {
            RequestReasoning::Disabled => {
                out.insert("think".into(), Value::Bool(false));
            }
            RequestReasoning::Budget(_) => {
                return Err(AdapterError::unsupported(
                    "reasoning budget has no exact Ollama spelling",
                ))
            }
            RequestReasoning::Effort(effort) if effort == "none" => {
                out.insert("think".into(), Value::Bool(false));
            }
            RequestReasoning::Effort(effort) => {
                if !matches!(effort.as_str(), "low" | "medium" | "high") {
                    return Err(AdapterError::unsupported(
                        "reasoning effort has no exact Ollama spelling",
                    ));
                }
                out.insert("think".into(), Value::String(effort.clone()));
            }
            RequestReasoning::Adaptive => {
                out.insert("think".into(), Value::Bool(true));
            }
        }
    }
    out.insert("stream".into(), Value::Bool(ir.stream));
    Ok(Value::Object(out))
}

// ---------------------------------------------------------------------------
// Media and document field helpers

/// Citations admit only the omitted form or an explicit `{"enabled":false}`.
/// `true` is refused before send, never rewritten to false.
fn document_citations(
    object: &Map<String, Value>,
    unknown: &mut UnknownFields,
) -> Result<Option<bool>, AdapterError> {
    let Some(raw) = object.get("citations") else {
        return Ok(None);
    };
    if raw.is_null() {
        return Err(AdapterError::unsupported(
            "document citations cannot be null",
        ));
    }
    let citations = as_object(raw, "document citations")?;
    unknown.push_key("citations");
    unknown.strip(citations, &["enabled"]);
    unknown.pop();
    let Some(raw_enabled) = citations.get("enabled") else {
        return Err(AdapterError::invalid("document citations require enabled"));
    };
    if raw_enabled.is_null() {
        return Err(AdapterError::unsupported(
            "document citations enabled cannot be null",
        ));
    }
    let enabled = as_bool(raw_enabled, "document citations enabled")?;
    Ok(Some(enabled))
}

// ---------------------------------------------------------------------------
// Chat tool-image normalization

/// Move Chat tool-result images into one user message after the complete
/// tool-result run. The shared strict request decode calls this only after the
/// messages array has been parsed once; values move instead of being copied.
fn normalize_chat_messages(messages: &mut Vec<Value>) {
    let mut out = Vec::with_capacity(messages.len() + 1);
    let mut pending: Vec<Value> = Vec::new();

    let flush = |out: &mut Vec<Value>, pending: &mut Vec<Value>| {
        if pending.is_empty() {
            return;
        }
        let mut user = Map::new();
        user.insert("role".into(), Value::String("user".into()));
        user.insert("content".into(), Value::Array(std::mem::take(pending)));
        out.push(Value::Object(user));
    };

    for mut message in std::mem::take(messages) {
        let role = message
            .get("role")
            .and_then(Value::as_str)
            .unwrap_or_default();
        if role != "tool" {
            // Only a completed non-tool turn ends the whole tool-result run.
            flush(&mut out, &mut pending);
            out.push(message);
            continue;
        }
        let Some(object) = message.as_object_mut() else {
            out.push(message);
            continue;
        };
        let Some(content) = object.remove("content") else {
            out.push(message);
            continue;
        };
        let Value::Array(parts) = content else {
            object.insert("content".into(), content);
            out.push(message);
            continue;
        };
        let mut images = Vec::new();
        let mut rest = Vec::new();
        for part in parts {
            let kind = part.get("type").and_then(Value::as_str).unwrap_or_default();
            if kind == "image_url" {
                images.push(part);
            } else {
                rest.push(part);
            }
        }
        if images.is_empty() {
            object.insert("content".into(), Value::Array(rest));
            out.push(message);
            continue;
        }
        pending.extend(images);
        if rest.is_empty() {
            rest.push(json!({"type": "text", "text": "Images from this tool result follow."}));
        }
        object.insert("content".into(), Value::Array(rest));
        out.push(message);
    }
    flush(&mut out, &mut pending);
    *messages = out;
}

// ---------------------------------------------------------------------------
// Encoding

fn encode_chat(
    ir: &RequestIr,
    model: &str,
    options: &EncodeOptions<'_>,
    numbers: &RequestNumbers,
) -> Result<Value, AdapterError> {
    let mut messages = Vec::new();
    if !ir.system.is_empty() {
        let mut system = Vec::new();
        for part in &ir.system {
            match part {
                RequestPart::Text { text, .. } => system.push(RequestPart::text(text.clone())),
                _ => {
                    return Err(AdapterError::unsupported(
                        "system content cannot be represented",
                    ))
                }
            }
        }
        messages.push(json!({
            "role": "system",
            "content": text_of(&system, "\n\n"),
        }));
    }

    for message in &ir.messages {
        match message.role {
            RequestRole::System => {
                if message
                    .parts
                    .iter()
                    .any(|part| !matches!(part, RequestPart::Text { .. }))
                {
                    return Err(AdapterError::unsupported(
                        "system content cannot be represented",
                    ));
                }
                messages.push(json!({
                    "role": "system",
                    "content": text_of(&message.parts, "\n\n"),
                }));
            }
            RequestRole::User => {
                let mut content = Vec::new();
                let mut text = String::new();
                let mut has_media = false;
                for part in &message.parts {
                    if let RequestPart::ToolResult(result) = part {
                        messages.push(chat_tool_message(result)?);
                        continue;
                    }
                    match part {
                        RequestPart::Text { text: value, .. } => {
                            text.push_str(value);
                            content.push(json!({"type": "text", "text": value}));
                        }
                        RequestPart::Image(image) => {
                            has_media = true;
                            content.push(chat_image_content(image)?);
                        }
                        RequestPart::Document(document) => {
                            has_media = true;
                            content.extend(chat_document_parts(document)?);
                        }
                        RequestPart::Audio(audio) => {
                            has_media = true;
                            content.push(chat_audio_content(audio)?);
                        }
                        RequestPart::Video(video) => {
                            video.validate()?;
                            return Err(AdapterError::unsupported(
                                "video cannot be represented in Chat",
                            )
                            .unsupported_media());
                        }
                        _ => {
                            return Err(AdapterError::unsupported(
                                "user content cannot be represented",
                            ))
                        }
                    }
                }
                if !content.is_empty() {
                    let wire = if has_media {
                        Value::Array(content)
                    } else {
                        Value::String(text)
                    };
                    let mut message = Map::new();
                    message.insert("role".into(), Value::String("user".into()));
                    message.insert("content".into(), wire);
                    messages.push(Value::Object(message));
                }
            }
            RequestRole::Assistant => {
                messages.push(chat_assistant_message(&message.parts, options, numbers)?);
            }
        }
    }

    let mut out = Map::new();
    out.insert("model".into(), Value::String(model.to_string()));
    out.insert(
        "messages".into(),
        if messages.is_empty() {
            Value::Null
        } else {
            Value::Array(messages)
        },
    );
    if !ir.tools.is_empty() {
        out.insert("tools".into(), Value::Array(chat_tools(&ir.tools)));
    }
    if let Some(choice) = &ir.tool_choice {
        out.insert("tool_choice".into(), chat_tool_choice(choice));
    }
    if let Some(parallel) = ir.parallel_tool_calls {
        out.insert("parallel_tool_calls".into(), Value::Bool(parallel));
    }
    if let Some(max_tokens) = ir.max_tokens {
        out.insert("max_tokens".into(), Value::from(max_tokens));
    }
    set_number(&mut out, "temperature", &ir.temperature);
    set_number(&mut out, "top_p", &ir.top_p);
    if ir.top_k.is_some() {
        return Err(AdapterError::unsupported("sampling cannot be represented"));
    }
    if !ir.stop.is_empty() {
        out.insert("stop".into(), json!(ir.stop));
    }
    if let Some(seed) = ir.seed {
        out.insert("seed".into(), Value::from(seed));
    }
    set_number(&mut out, "presence_penalty", &ir.presence_penalty);
    set_number(&mut out, "frequency_penalty", &ir.frequency_penalty);
    if let Some(format) = &ir.response_format {
        out.insert("response_format".into(), chat_format(format));
    }
    match &ir.reasoning {
        Some(RequestReasoning::Disabled) => {
            out.insert("reasoning_effort".into(), Value::String("none".into()));
        }
        Some(RequestReasoning::Effort(effort)) if effort == "none" => {
            out.insert("reasoning_effort".into(), Value::String("none".into()));
        }
        Some(RequestReasoning::Budget(_)) => {
            return Err(AdapterError::unsupported(
                "reasoning budget has no exact Chat spelling",
            ))
        }
        Some(RequestReasoning::Effort(effort)) => {
            out.insert("reasoning_effort".into(), Value::String(effort.clone()));
        }
        Some(RequestReasoning::Adaptive) => {
            out.insert("thinking".into(), json!({"type": "enabled"}));
        }
        None => {}
    }
    if let Some(verbosity) = &ir.verbosity {
        out.insert("verbosity".into(), Value::String(verbosity.clone()));
    }
    if let Some(key) = &ir.prompt_cache_key {
        out.insert("prompt_cache_key".into(), Value::String(key.clone()));
    }
    if let Some(options) = &ir.prompt_cache_options {
        if let Some(options) = portable_prompt_cache_options(options) {
            out.insert("prompt_cache_options".into(), options);
        }
    }
    if let Some(retention) = &ir.prompt_cache_retention {
        out.insert(
            "prompt_cache_retention".into(),
            Value::String(retention.clone()),
        );
    }
    if let Some(value) = &ir.safety_identifier {
        out.insert("safety_identifier".into(), Value::String(value.clone()));
    }
    if let Some(value) = &ir.user {
        out.insert("user".into(), Value::String(value.clone()));
    }
    if let Some(value) = &ir.metadata {
        out.insert("metadata".into(), value.clone());
    }
    if let Some(value) = &ir.service_tier {
        out.insert("service_tier".into(), Value::String(value.clone()));
    }
    if let Some(value) = ir.store {
        out.insert("store".into(), Value::Bool(value));
    }
    // `include`, a reasoning summary and Responses client metadata have no
    // Chat member; they stay hints for a Responses target and are dropped here.
    out.insert("stream".into(), Value::Bool(ir.stream));
    if ir.stream {
        out.insert("stream_options".into(), json!({"include_usage": true}));
    }
    Ok(Value::Object(out))
}

fn chat_assistant_message(
    parts: &[RequestPart],
    options: &EncodeOptions<'_>,
    numbers: &RequestNumbers,
) -> Result<Value, AdapterError> {
    let mut text = Vec::new();
    let mut reasoning = Vec::new();
    let mut calls = Vec::new();
    for part in parts {
        match part {
            RequestPart::Text { text: value, .. } => text.push(RequestPart::text(value.clone())),
            RequestPart::Thinking(thinking) => {
                if thinking.text.is_empty() {
                    continue;
                }
                // A native Chat reasoning history keeps its own member. Foreign
                // thinking text is carried only when the route names the exact
                // Chat field; otherwise it is dropped with a recorded loss.
                if thinking.origin == Some(Protocol::OpenAiChat)
                    || !options.chat_reasoning_field.is_empty()
                {
                    reasoning.push(thinking.text.clone());
                }
            }
            RequestPart::ToolCall(call) => calls.push(chat_tool_call(call, numbers)),
            RequestPart::ToolResult(_) => {
                return Err(AdapterError::unsupported(
                    "assistant content cannot be represented",
                ))
            }
            _ => {
                return Err(AdapterError::unsupported(
                    "assistant content cannot be represented",
                ))
            }
        }
    }
    let content = if !text.is_empty() || calls.is_empty() {
        Value::String(text_of(&text, ""))
    } else {
        Value::Null
    };
    let mut message = Map::new();
    message.insert("role".into(), Value::String("assistant".into()));
    message.insert("content".into(), content);
    if !reasoning.is_empty() {
        // A configured field owns every reasoning part. Without one, only a
        // native Chat history reached `reasoning` and keeps its own member.
        let field = if options.chat_reasoning_field.is_empty() {
            "reasoning_content"
        } else {
            options.chat_reasoning_field
        };
        message.insert(field.into(), Value::String(reasoning.join("\n\n")));
    }
    if !calls.is_empty() {
        message.insert("tool_calls".into(), Value::Array(calls));
    }
    Ok(Value::Object(message))
}

fn chat_image_content(image: &ImagePart) -> Result<Value, AdapterError> {
    image.validate_cross()?;
    let url = if image.url.is_empty() {
        format!("data:{};base64,{}", image.media_type, image.data)
    } else {
        image.url.clone()
    };
    let mut source = Map::new();
    source.insert("url".into(), Value::String(url));
    if !image.detail.is_empty() {
        source.insert("detail".into(), Value::String(image.detail.clone()));
    }
    let mut out = Map::new();
    out.insert("type".into(), Value::String("image_url".into()));
    out.insert("image_url".into(), Value::Object(source));
    Ok(Value::Object(out))
}

/// The Chat filename for a PDF document. Chat always carries one: an explicit
/// source filename wins, a Messages title becomes `<title>.pdf`, and the
/// synthetic fallback is `document.pdf`.
fn chat_pdf_filename(document: &DocumentPart) -> String {
    if !document.filename.is_empty() {
        return document.filename.clone();
    }
    if document.title.is_empty() {
        return "document.pdf".to_owned();
    }
    append_pdf_extension(&document.title)
}

fn append_pdf_extension(title: &str) -> String {
    if title.to_ascii_lowercase().ends_with(".pdf") {
        title.to_owned()
    } else {
        format!("{title}.pdf")
    }
}

/// The Chat text spelling of a plain-text document: its filename or title,
/// then a newline, then the body. Messages has no filename, so its title names
/// the text when no explicit filename exists.
fn chat_text_document_text(document: &DocumentPart) -> String {
    let name = if !document.filename.is_empty() {
        &document.filename
    } else {
        &document.title
    };
    if name.is_empty() {
        document.data.clone()
    } else {
        format!("{name}\n{}", document.data)
    }
}

fn chat_document_parts(document: &DocumentPart) -> Result<Vec<Value>, AdapterError> {
    document.validate()?;
    if !document.url.is_empty() {
        return Err(
            AdapterError::unsupported("Chat file does not support a URL").unsupported_media(),
        );
    }
    if !document.detail.is_empty() {
        return Err(
            AdapterError::unsupported("document detail cannot be represented").unsupported_media(),
        );
    }
    // Messages context has no Chat field; it leads the file as its own text
    // part. Citations are a server behavior hint, not request content, so they
    // are ignored on a cross-protocol target.
    let mut parts = Vec::with_capacity(2);
    if !document.context.is_empty() {
        parts.push(json!({"type": "text", "text": document.context}));
    }
    if document.media_type == DOCUMENT_TEXT {
        parts.push(json!({"type": "text", "text": chat_text_document_text(document)}));
        return Ok(parts);
    }
    if document.media_type != DOCUMENT_PDF {
        return Err(
            AdapterError::unsupported("Chat file only supports PDF or text/plain")
                .unsupported_media(),
        );
    }
    let mut file = Map::new();
    file.insert(
        "file_data".into(),
        Value::String(format!("data:{DOCUMENT_PDF};base64,{}", document.data)),
    );
    file.insert(
        "filename".into(),
        Value::String(chat_pdf_filename(document)),
    );
    let mut out = Map::new();
    out.insert("type".into(), Value::String("file".into()));
    out.insert("file".into(), Value::Object(file));
    parts.push(Value::Object(out));
    Ok(parts)
}

fn chat_audio_content(audio: &AudioPart) -> Result<Value, AdapterError> {
    audio.validate()?;
    if audio.format.is_empty() || !audio.media_type.is_empty() {
        return Err(
            AdapterError::unsupported("audio cannot be represented in Chat").unsupported_media(),
        );
    }
    Ok(json!({
        "type": "input_audio",
        "input_audio": {"data": audio.data, "format": audio.format},
    }))
}

fn chat_tool_message(result: &ToolResultPart) -> Result<Value, AdapterError> {
    if result.call_id.is_empty() {
        return Err(AdapterError::unsupported("tool result has no call ID"));
    }
    if result
        .content
        .iter()
        .any(|part| !matches!(part, RequestPart::Text { .. }))
    {
        return Err(AdapterError::unsupported(
            "tool result content cannot be represented",
        ));
    }
    let content = if result.content_is_array {
        let mut parts = Vec::new();
        for part in &result.content {
            match part {
                RequestPart::Text { text, .. } => {
                    parts.push(json!({"type": "text", "text": text}));
                }
                _ => {
                    return Err(AdapterError::unsupported(
                        "tool result content cannot be represented",
                    ))
                }
            }
        }
        Value::Array(parts)
    } else {
        Value::String(text_of(&result.content, "\n"))
    };
    Ok(json!({
        "role": "tool",
        "tool_call_id": result.call_id,
        "content": content,
    }))
}

fn chat_tool_call(call: &ToolCallPart, numbers: &RequestNumbers) -> Value {
    json!({
        "id": call.id,
        "type": "function",
        "function": {
            "name": call.name,
            "arguments": argument_text(call, numbers),
        },
    })
}

fn argument_text(call: &ToolCallPart, numbers: &RequestNumbers) -> String {
    if !call.args_text.is_empty() || call.args.is_none() {
        return call.args_text.clone();
    }
    call.args
        .as_ref()
        .map(|args| numbers.json_text(args).unwrap_or_default())
        .unwrap_or_default()
}

fn chat_tools(tools: &[RequestTool]) -> Vec<Value> {
    tools
        .iter()
        .map(|tool| {
            let mut function = Map::new();
            function.insert("name".into(), Value::String(tool.name.clone()));
            if !tool.description.is_empty() {
                function.insert(
                    "description".into(),
                    Value::String(tool.description.clone()),
                );
            }
            function.insert("parameters".into(), tool.parameters.clone());
            if let Some(strict) = tool.strict {
                function.insert("strict".into(), Value::Bool(strict));
            }
            json!({"type": "function", "function": function})
        })
        .collect()
}

fn chat_tool_choice(choice: &RequestToolChoice) -> Value {
    match choice {
        RequestToolChoice::Auto => Value::String("auto".into()),
        RequestToolChoice::None => Value::String("none".into()),
        RequestToolChoice::Required => Value::String("required".into()),
        RequestToolChoice::Tool(name) => {
            json!({"type": "function", "function": {"name": name}})
        }
    }
}

fn chat_format(format: &RequestFormat) -> Value {
    let kind = match format.kind {
        RequestFormatKind::Text => "text",
        RequestFormatKind::JsonObject => "json_object",
        RequestFormatKind::JsonSchema => "json_schema",
    };
    let mut out = Map::new();
    out.insert("type".into(), Value::String(kind.into()));
    if format.kind == RequestFormatKind::JsonSchema {
        let mut spec = Map::new();
        spec.insert("name".into(), Value::String(schema_name(format)));
        if !format.description.is_empty() {
            spec.insert(
                "description".into(),
                Value::String(format.description.clone()),
            );
        }
        if let Some(schema) = &format.schema {
            spec.insert("schema".into(), schema.clone());
        }
        if let Some(strict) = format.strict {
            spec.insert("strict".into(), Value::Bool(strict));
        }
        out.insert("json_schema".into(), Value::Object(spec));
    }
    Value::Object(out)
}

fn encode_responses(
    ir: &RequestIr,
    model: &str,
    options: &EncodeOptions<'_>,
    numbers: &RequestNumbers,
) -> Result<Value, AdapterError> {
    if ir.tools.iter().any(|tool| tool.custom) {
        return Err(AdapterError::unsupported(
            "Responses custom tools cannot be re-emitted on a Responses target",
        ));
    }
    let mut input = Vec::new();
    for message in &ir.messages {
        match message.role {
            RequestRole::System => responses_system_items(&mut input, &message.parts)?,
            RequestRole::User => responses_user_items(&mut input, &message.parts)?,
            RequestRole::Assistant => {
                responses_assistant_items(&mut input, &message.parts, numbers)?
            }
        }
    }

    let mut out = Map::new();
    out.insert("model".into(), Value::String(model.to_string()));
    if !ir.system.is_empty() {
        if ir
            .system
            .iter()
            .any(|part| !matches!(part, RequestPart::Text { .. }))
        {
            return Err(AdapterError::unsupported(
                "system content cannot be represented",
            ));
        }
        out.insert(
            "instructions".into(),
            Value::String(text_of(&ir.system, "\n\n")),
        );
    }
    out.insert(
        "input".into(),
        if input.is_empty() {
            Value::Null
        } else {
            Value::Array(input)
        },
    );
    if !ir.tools.is_empty() {
        out.insert("tools".into(), Value::Array(responses_tools(&ir.tools)));
    }
    if let Some(choice) = &ir.tool_choice {
        out.insert("tool_choice".into(), responses_tool_choice(choice));
    }
    if let Some(parallel) = ir.parallel_tool_calls {
        out.insert("parallel_tool_calls".into(), Value::Bool(parallel));
    }
    if let Some(max_tokens) = ir.max_tokens {
        out.insert("max_output_tokens".into(), Value::from(max_tokens));
    }
    set_number(&mut out, "temperature", &ir.temperature);
    set_number(&mut out, "top_p", &ir.top_p);
    if !ir.stop.is_empty() {
        return Err(AdapterError::unsupported(
            "stop sequences cannot be represented",
        ));
    }
    if ir.top_k.is_some()
        || ir.seed.is_some()
        || ir.presence_penalty.is_some()
        || ir.frequency_penalty.is_some()
    {
        return Err(AdapterError::unsupported("sampling cannot be represented"));
    }
    if ir.reasoning.is_some() || ir.reasoning_summary.is_some() || ir.reasoning_context.is_some() {
        let mut reasoning = Map::new();
        match &ir.reasoning {
            Some(RequestReasoning::Disabled) => {
                reasoning.insert("effort".into(), Value::String("none".into()));
            }
            Some(RequestReasoning::Effort(effort)) if effort == "none" => {
                reasoning.insert("effort".into(), Value::String("none".into()));
            }
            Some(RequestReasoning::Budget(_)) => {
                return Err(AdapterError::unsupported(
                    "reasoning budget has no exact Responses spelling",
                ))
            }
            Some(RequestReasoning::Effort(effort)) => {
                if !responses_effort_exact(effort, options.allow_max_effort) {
                    return Err(AdapterError::unsupported(
                        "reasoning effort has no exact Responses spelling",
                    ));
                }
                reasoning.insert("effort".into(), Value::String(effort.clone()));
            }
            Some(RequestReasoning::Adaptive) => {
                return Err(AdapterError::unsupported(
                    "Responses cannot express thinking without a level",
                ))
            }
            None => {}
        }
        if let Some(summary) = &ir.reasoning_summary {
            reasoning.insert("summary".into(), Value::String(summary.clone()));
        }
        if let Some(context) = &ir.reasoning_context {
            reasoning.insert("context".into(), Value::String(context.clone()));
        }
        out.insert("reasoning".into(), Value::Object(reasoning));
    }
    let mut text = Map::new();
    if let Some(format) = &ir.response_format {
        text.insert("format".into(), responses_format(format));
    }
    if let Some(verbosity) = &ir.verbosity {
        text.insert("verbosity".into(), Value::String(verbosity.clone()));
    }
    if !text.is_empty() {
        out.insert("text".into(), Value::Object(text));
    }
    if let Some(key) = &ir.prompt_cache_key {
        out.insert("prompt_cache_key".into(), Value::String(key.clone()));
    }
    if let Some(options) = &ir.prompt_cache_options {
        out.insert("prompt_cache_options".into(), options.clone());
    }
    if let Some(retention) = &ir.prompt_cache_retention {
        out.insert(
            "prompt_cache_retention".into(),
            Value::String(retention.clone()),
        );
    }
    if let Some(value) = &ir.safety_identifier {
        out.insert("safety_identifier".into(), Value::String(value.clone()));
    }
    if let Some(value) = &ir.user {
        out.insert("user".into(), Value::String(value.clone()));
    }
    if let Some(value) = &ir.metadata {
        out.insert("metadata".into(), value.clone());
    }
    if let Some(value) = &ir.client_metadata {
        out.insert("client_metadata".into(), value.clone());
    }
    if let Some(value) = &ir.service_tier {
        out.insert("service_tier".into(), Value::String(value.clone()));
    }
    if ir.include_encrypted {
        out.insert("include".into(), json!(["reasoning.encrypted_content"]));
    }
    out.insert("stream".into(), Value::Bool(ir.stream));
    out.insert("store".into(), Value::Bool(ir.store.unwrap_or(false)));
    Ok(Value::Object(out))
}

fn responses_system_items(
    input: &mut Vec<Value>,
    parts: &[RequestPart],
) -> Result<(), AdapterError> {
    if parts
        .iter()
        .any(|part| !matches!(part, RequestPart::Text { .. }))
    {
        return Err(AdapterError::unsupported(
            "system content cannot be represented",
        ));
    }
    let content: Vec<Value> = parts
        .iter()
        .filter_map(|part| match part {
            RequestPart::Text { text, .. } => Some(json!({"type": "input_text", "text": text})),
            _ => None,
        })
        .collect();
    input.push(json!({
        "type": "message",
        "role": "system",
        "content": content,
    }));
    Ok(())
}

fn responses_user_items(input: &mut Vec<Value>, parts: &[RequestPart]) -> Result<(), AdapterError> {
    let mut content = Vec::new();
    for part in parts {
        match part {
            RequestPart::Text { text, .. } => {
                content.push(json!({"type": "input_text", "text": text}));
            }
            RequestPart::Image(image) => content.push(responses_image_item(image)?),
            RequestPart::Document(document) => {
                document.validate()?;
                if document.url.is_empty() && !document.context.is_empty() {
                    content.push(json!({"type": "input_text", "text": document.context}));
                }
                content.push(responses_document_item(document)?);
            }
            RequestPart::Audio(audio) => {
                audio.validate()?;
                return Err(
                    AdapterError::unsupported("audio cannot be represented in Responses")
                        .unsupported_media(),
                );
            }
            RequestPart::Video(video) => {
                video.validate()?;
                return Err(
                    AdapterError::unsupported("video cannot be represented in Responses")
                        .unsupported_media(),
                );
            }
            RequestPart::ToolResult(result) => {
                if result
                    .content
                    .iter()
                    .any(|part| !matches!(part, RequestPart::Text { .. }))
                {
                    return Err(AdapterError::unsupported(
                        "tool result content cannot be represented",
                    ));
                }
                if !content.is_empty() {
                    input.push(json!({
                        "type": "message",
                        "role": "user",
                        "content": std::mem::take(&mut content),
                    }));
                }
                input.push(json!({
                    "type": "function_call_output",
                    "call_id": result.call_id,
                    "output": text_of(&result.content, "\n"),
                }));
            }
            _ => {
                return Err(AdapterError::unsupported(
                    "user content cannot be represented",
                ))
            }
        }
    }
    if !content.is_empty() {
        input.push(json!({"type": "message", "role": "user", "content": content}));
    }
    Ok(())
}

fn responses_image_item(image: &ImagePart) -> Result<Value, AdapterError> {
    image.validate_cross()?;
    let url = if image.url.is_empty() {
        format!("data:{};base64,{}", image.media_type, image.data)
    } else {
        image.url.clone()
    };
    let mut item = Map::new();
    item.insert("type".into(), Value::String("input_image".into()));
    item.insert("image_url".into(), Value::String(url));
    if !image.detail.is_empty() {
        item.insert("detail".into(), Value::String(image.detail.clone()));
    }
    Ok(Value::Object(item))
}

fn responses_document_item(document: &DocumentPart) -> Result<Value, AdapterError> {
    document.validate()?;
    validate_responses_document(document)?;
    // A URL document keeps its old metadata guard: Responses cannot carry a
    // Messages title or context, and neither source may add citations there.
    // Inline PDF and plain-text documents may drop the citations hint.
    if !document.url.is_empty()
        && (!document.title.is_empty()
            || !document.context.is_empty()
            || document.citations_enabled.is_some())
    {
        return Err(
            AdapterError::unsupported("document metadata cannot be represented")
                .unsupported_media(),
        );
    }
    // Responses has no title or context. A title names the inline file like a
    // Chat filename; context was emitted as a preceding input_text part.
    // Citations are a server behavior hint and are dropped for inline files.
    let filename = if !document.filename.is_empty() {
        document.filename.clone()
    } else if !document.title.is_empty() {
        if document.media_type == DOCUMENT_PDF {
            append_pdf_extension(&document.title)
        } else {
            document.title.clone()
        }
    } else {
        String::new()
    };
    let mut item = Map::new();
    item.insert("type".into(), Value::String("input_file".into()));
    if !document.url.is_empty() {
        item.insert("file_url".into(), Value::String(document.url.clone()));
    } else if document.media_type == DOCUMENT_TEXT {
        item.insert(
            "file_data".into(),
            Value::String(format!(
                "data:{};base64,{}",
                document.media_type,
                media::base64_encode(document.data.as_bytes())
            )),
        );
    } else {
        item.insert(
            "file_data".into(),
            Value::String(format!(
                "data:{};base64,{}",
                document.media_type, document.data
            )),
        );
    }
    if !filename.is_empty() {
        item.insert("filename".into(), Value::String(filename));
    }
    if !document.detail.is_empty() {
        item.insert("detail".into(), Value::String(document.detail.clone()));
    }
    Ok(Value::Object(item))
}

fn responses_assistant_items(
    input: &mut Vec<Value>,
    parts: &[RequestPart],
    numbers: &RequestNumbers,
) -> Result<(), AdapterError> {
    let mut content = Vec::new();
    let mut phase: Option<RequestPhase> = None;
    let flush = |input: &mut Vec<Value>, content: &mut Vec<Value>, phase: &Option<RequestPhase>| {
        if content.is_empty() {
            return;
        }
        let mut item = Map::new();
        item.insert("type".into(), Value::String("message".into()));
        item.insert("role".into(), Value::String("assistant".into()));
        if let Some(phase) = phase {
            item.insert(
                "phase".into(),
                match phase {
                    RequestPhase::Null => Value::Null,
                    RequestPhase::Value(value) => Value::String(value.clone()),
                },
            );
        }
        item.insert("content".into(), Value::Array(std::mem::take(content)));
        input.push(Value::Object(item));
    };
    for part in parts {
        match part {
            RequestPart::Text {
                text,
                phase: part_phase,
                ..
            } => {
                if !content.is_empty() && *part_phase != phase {
                    flush(input, &mut content, &phase);
                }
                phase = part_phase.clone();
                content.push(json!({"type": "output_text", "text": text}));
            }
            RequestPart::Thinking(thinking) => {
                if thinking.origin == Some(Protocol::OpenAiResponses) && !thinking.opaque.is_empty()
                {
                    if !thinking.signature.is_empty() {
                        return Err(AdapterError::unsupported(
                            "signed thinking cannot be converted",
                        ));
                    }
                    flush(input, &mut content, &phase);
                    let mut summary = Vec::new();
                    if !thinking.text.is_empty() {
                        summary.push(json!({"type": "summary_text", "text": thinking.text}));
                    }
                    let mut item = Map::new();
                    item.insert("type".into(), Value::String("reasoning".into()));
                    if !thinking.id.is_empty() {
                        item.insert("id".into(), Value::String(thinking.id.clone()));
                    }
                    item.insert("summary".into(), Value::Array(summary));
                    item.insert(
                        "encrypted_content".into(),
                        Value::String(thinking.opaque.clone()),
                    );
                    input.push(Value::Object(item));
                    continue;
                }
                if thinking.origin == Some(Protocol::OpenAiResponses)
                    && !thinking.signature.is_empty()
                {
                    return Err(AdapterError::unsupported(
                        "signed thinking cannot be converted",
                    ));
                }
                // A foreign signature or sealed payload was dropped before the
                // strict signature guard. Without a sealed native item there is
                // no Responses history shape, so the text is dropped with a
                // recorded loss rather than refused.
            }
            RequestPart::ToolCall(call) => {
                flush(input, &mut content, &phase);
                input.push(json!({
                    "type": "function_call",
                    "call_id": call.id,
                    "name": call.name,
                    "arguments": argument_text(call, numbers),
                }));
            }
            RequestPart::ToolResult(_) => {
                return Err(AdapterError::unsupported(
                    "assistant content cannot be represented",
                ))
            }
            _ => {
                return Err(AdapterError::unsupported(
                    "assistant content cannot be represented",
                ))
            }
        }
    }
    flush(input, &mut content, &phase);
    Ok(())
}

fn responses_tools(tools: &[RequestTool]) -> Vec<Value> {
    tools
        .iter()
        .map(|tool| {
            let mut out = Map::new();
            out.insert("type".into(), Value::String("function".into()));
            out.insert("name".into(), Value::String(tool.name.clone()));
            if !tool.description.is_empty() {
                out.insert(
                    "description".into(),
                    Value::String(tool.description.clone()),
                );
            }
            out.insert("parameters".into(), tool.parameters.clone());
            if let Some(strict) = tool.strict {
                out.insert("strict".into(), Value::Bool(strict));
            }
            Value::Object(out)
        })
        .collect()
}

fn responses_tool_choice(choice: &RequestToolChoice) -> Value {
    match choice {
        RequestToolChoice::Auto => Value::String("auto".into()),
        RequestToolChoice::None => Value::String("none".into()),
        RequestToolChoice::Required => Value::String("required".into()),
        RequestToolChoice::Tool(name) => {
            json!({"type": "function", "name": name})
        }
    }
}

fn responses_format(format: &RequestFormat) -> Value {
    let kind = match format.kind {
        RequestFormatKind::Text => "text",
        RequestFormatKind::JsonObject => "json_object",
        RequestFormatKind::JsonSchema => "json_schema",
    };
    let mut out = Map::new();
    out.insert("type".into(), Value::String(kind.into()));
    if format.kind == RequestFormatKind::JsonSchema {
        out.insert("name".into(), Value::String(schema_name(format)));
        if !format.description.is_empty() {
            out.insert(
                "description".into(),
                Value::String(format.description.clone()),
            );
        }
        if let Some(schema) = &format.schema {
            out.insert("schema".into(), schema.clone());
        }
        if let Some(strict) = format.strict {
            out.insert("strict".into(), Value::Bool(strict));
        }
    }
    Value::Object(out)
}

fn encode_messages(
    ir: &RequestIr,
    model: &str,
    overrides: &BodyOverrides,
    options: &EncodeOptions<'_>,
    numbers: &RequestNumbers,
) -> Result<Value, AdapterError> {
    let max_tokens = match options.default_max_tokens {
        Some(default) => ir.max_tokens.or(Some(default)).unwrap_or(0),
        None => resolve_messages_max_tokens(ir.max_tokens, overrides)?,
    };
    if max_tokens <= 0 {
        return Err(AdapterError::missing_max_tokens(
            "Anthropic Messages requires a positive output token limit",
        ));
    }

    let mut out = Map::new();
    out.insert("model".into(), Value::String(model.to_string()));
    out.insert("max_tokens".into(), Value::from(max_tokens));
    if !ir.system.is_empty() {
        if ir
            .system
            .iter()
            .any(|part| !matches!(part, RequestPart::Text { .. }))
        {
            return Err(AdapterError::unsupported(
                "system content cannot be represented",
            ));
        }
        out.insert("system".into(), Value::String(text_of(&ir.system, "\n\n")));
    }

    let mut messages = Vec::new();
    for message in merge_turns(&ir.messages) {
        if message.role == RequestRole::System
            && message
                .parts
                .iter()
                .any(|part| !matches!(part, RequestPart::Text { .. }))
        {
            return Err(AdapterError::unsupported(
                "system content cannot be represented",
            ));
        }
        let blocks = messages_blocks(&message, numbers)?;
        if !blocks.is_empty() {
            messages.push(json!({
                "role": match message.role {
                    RequestRole::System => "system",
                    RequestRole::User => "user",
                    RequestRole::Assistant => "assistant",
                },
                "content": blocks,
            }));
        }
    }
    out.insert(
        "messages".into(),
        if messages.is_empty() {
            Value::Null
        } else {
            Value::Array(messages)
        },
    );

    if !ir.tools.is_empty() {
        let mut tools = Vec::new();
        for tool in &ir.tools {
            if tool.custom {
                return Err(AdapterError::unsupported(
                    "Responses custom tools cannot be represented in Messages",
                ));
            }
            let mut item = Map::new();
            item.insert("name".into(), Value::String(tool.name.clone()));
            if !tool.description.is_empty() {
                item.insert(
                    "description".into(),
                    Value::String(tool.description.clone()),
                );
            }
            item.insert("input_schema".into(), tool.parameters.clone());
            if let Some(strict) = tool.strict {
                if strict {
                    return Err(AdapterError::unsupported(
                        "tool strict has no exact Messages spelling",
                    ));
                }
            }
            tools.push(Value::Object(item));
        }
        out.insert("tools".into(), Value::Array(tools));
    }
    if let Some(choice) = messages_tool_choice(ir) {
        out.insert("tool_choice".into(), choice);
    }

    let mut thinking_on = false;
    let mut output_config = Map::new();
    match &ir.reasoning {
        Some(RequestReasoning::Disabled) => {
            out.insert("thinking".into(), json!({"type": "disabled"}));
        }
        Some(RequestReasoning::Effort(effort)) if effort == "none" => {
            out.insert("thinking".into(), json!({"type": "disabled"}));
        }
        Some(RequestReasoning::Budget(budget)) => {
            if *budget < 1024 {
                return Err(AdapterError::unsupported(
                    "thinking budget is below the target minimum",
                ));
            }
            out.insert(
                "thinking".into(),
                json!({"type": "enabled", "budget_tokens": budget}),
            );
            thinking_on = true;
        }
        Some(RequestReasoning::Effort(effort)) => {
            if !matches!(effort.as_str(), "low" | "medium" | "high" | "xhigh" | "max") {
                return Err(AdapterError::unsupported(
                    "reasoning effort has no exact Messages spelling",
                ));
            }
            out.insert("thinking".into(), json!({"type": "adaptive"}));
            output_config.insert("effort".into(), Value::String(effort.clone()));
            thinking_on = true;
        }
        Some(RequestReasoning::Adaptive) => {
            out.insert("thinking".into(), json!({"type": "adaptive"}));
            thinking_on = true;
        }
        None => {}
    }
    if let Some(format) = &ir.response_format {
        match format.kind {
            RequestFormatKind::Text => {}
            RequestFormatKind::JsonSchema => {
                let mut spec = Map::new();
                spec.insert("type".into(), Value::String("json_schema".into()));
                if let Some(schema) = &format.schema {
                    spec.insert("schema".into(), schema.clone());
                }
                output_config.insert("format".into(), Value::Object(spec));
            }
            RequestFormatKind::JsonObject => {
                return Err(AdapterError::unsupported(
                    "response format cannot be represented",
                ))
            }
        }
    }
    if !output_config.is_empty() {
        out.insert("output_config".into(), Value::Object(output_config));
    }

    if thinking_on && (ir.temperature.is_some() || ir.top_p.is_some() || ir.top_k.is_some()) {
        return Err(AdapterError::unsupported("sampling cannot be represented"));
    }
    set_number(&mut out, "temperature", &ir.temperature);
    set_number(&mut out, "top_p", &ir.top_p);
    if let Some(top_k) = ir.top_k {
        out.insert("top_k".into(), Value::from(top_k));
    }
    if !ir.stop.is_empty() {
        out.insert("stop_sequences".into(), json!(ir.stop));
    }
    if ir.seed.is_some() || ir.presence_penalty.is_some() || ir.frequency_penalty.is_some() {
        return Err(AdapterError::unsupported("sampling cannot be represented"));
    }
    if let Some(context_management) = &ir.context_management {
        out.insert("context_management".into(), context_management.clone());
    }
    out.insert("stream".into(), Value::Bool(ir.stream));
    Ok(Value::Object(out))
}

fn resolve_messages_max_tokens(
    source: Option<i64>,
    overrides: &BodyOverrides,
) -> Result<i64, AdapterError> {
    if let Some(raw) = overrides.get("max_tokens") {
        return parse_optional_i64(raw).map(|value| value.unwrap_or(0));
    }
    if let Some(value) = source {
        return Ok(value);
    }
    if let Some(raw) = overrides.get_default("max_tokens") {
        return parse_optional_i64(raw).map(|value| value.unwrap_or(0));
    }
    Err(AdapterError::missing_max_tokens(
        "Anthropic Messages requires an output token limit",
    ))
}

fn messages_tool_choice(ir: &RequestIr) -> Option<Value> {
    let mut choice = match &ir.tool_choice {
        Some(RequestToolChoice::Auto) => Some(json!({"type": "auto"})),
        Some(RequestToolChoice::None) => Some(json!({"type": "none"})),
        Some(RequestToolChoice::Required) => Some(json!({"type": "any"})),
        Some(RequestToolChoice::Tool(name)) => Some(json!({"type": "tool", "name": name})),
        None => None,
    };
    if ir.parallel_tool_calls == Some(false) && !ir.tools.is_empty() {
        let choice = choice.get_or_insert_with(|| json!({"type": "auto"}));
        if let Some(object) = choice.as_object_mut() {
            object.insert("disable_parallel_tool_use".into(), Value::Bool(true));
        }
    }
    choice
}

fn messages_blocks(
    message: &RequestMessage,
    numbers: &RequestNumbers,
) -> Result<Vec<Value>, AdapterError> {
    let mut results = Vec::new();
    let mut blocks = Vec::new();
    for part in &message.parts {
        match part {
            RequestPart::Text { text, .. } => {
                if !text.is_empty() {
                    blocks.push(json!({"type": "text", "text": text}));
                }
            }
            RequestPart::ToolResult(result) => {
                if result.call_id.is_empty() {
                    return Err(AdapterError::unsupported("tool result has no call ID"));
                }
                if result
                    .content
                    .iter()
                    .any(|part| !matches!(part, RequestPart::Text { .. }))
                {
                    return Err(AdapterError::unsupported(
                        "tool result content cannot be represented",
                    ));
                }
                let mut block = Map::new();
                block.insert("type".into(), Value::String("tool_result".into()));
                block.insert(
                    "tool_use_id".into(),
                    Value::String(anthropic_tool_id(&result.call_id)),
                );
                block.insert(
                    "content".into(),
                    Value::String(text_of(&result.content, "\n")),
                );
                if result.is_error {
                    block.insert("is_error".into(), Value::Bool(true));
                }
                results.push(Value::Object(block));
            }
            RequestPart::Image(image) => {
                if message.role != RequestRole::User {
                    image.validate_cross()?;
                    return Err(
                        AdapterError::unsupported("image content cannot be represented")
                            .unsupported_media(),
                    );
                }
                blocks.push(anthropic_image_block(image)?);
            }
            RequestPart::Document(document) => {
                if message.role != RequestRole::User {
                    document.validate()?;
                    return Err(AdapterError::unsupported(
                        "document content cannot be represented",
                    )
                    .unsupported_media());
                }
                blocks.push(anthropic_document_block(document)?);
            }
            RequestPart::Audio(audio) => {
                audio.validate()?;
                return Err(AdapterError::unsupported(
                    "audio content cannot be represented in Messages",
                )
                .unsupported_media());
            }
            RequestPart::Video(video) => {
                video.validate()?;
                return Err(AdapterError::unsupported(
                    "video content cannot be represented in Messages",
                )
                .unsupported_media());
            }
            RequestPart::ToolCall(call) => {
                if call.custom {
                    return Err(AdapterError::unsupported(
                        "Responses custom tool calls cannot be represented in Messages",
                    ));
                }
                let args = object_args(call, numbers)?;
                blocks.push(json!({
                    "type": "tool_use",
                    "id": anthropic_tool_id(&call.id),
                    "name": call.name,
                    "input": args,
                }));
            }
            RequestPart::Thinking(thinking) => {
                if thinking.origin == Some(Protocol::AnthropicMessages)
                    && !thinking.opaque.is_empty()
                {
                    blocks.push(json!({
                        "type": "redacted_thinking",
                        "data": thinking.opaque,
                    }));
                } else if thinking.origin == Some(Protocol::AnthropicMessages) {
                    blocks.push(json!({
                        "type": "thinking",
                        "thinking": thinking.text,
                        "signature": thinking.signature,
                    }));
                }
                // A foreign signature or sealed payload was dropped before the
                // strict signature guard. Messages has no history shape for
                // another protocol's thinking text, so it is dropped with a
                // recorded loss rather than refused.
            }
        }
    }
    results.extend(blocks);
    Ok(results)
}

fn anthropic_image_block(image: &ImagePart) -> Result<Value, AdapterError> {
    image.validate_cross()?;
    if !image.detail.is_empty() {
        return Err(
            AdapterError::unsupported("image detail cannot be represented").unsupported_media(),
        );
    }
    let mut source = Map::new();
    if !image.url.is_empty() {
        source.insert("type".into(), Value::String("url".into()));
        source.insert("url".into(), Value::String(image.url.clone()));
    } else {
        source.insert("type".into(), Value::String("base64".into()));
        source.insert("media_type".into(), Value::String(image.media_type.clone()));
        source.insert("data".into(), Value::String(image.data.clone()));
    }
    let mut block = Map::new();
    block.insert("type".into(), Value::String("image".into()));
    block.insert("source".into(), Value::Object(source));
    Ok(Value::Object(block))
}

fn anthropic_document_block(document: &DocumentPart) -> Result<Value, AdapterError> {
    document.validate()?;
    if !document.detail.is_empty() {
        return Err(
            AdapterError::unsupported("document detail cannot be represented").unsupported_media(),
        );
    }
    if !document.url.is_empty() && !document.filename.is_empty() {
        // A URL document keeps the old guard: Messages cannot carry a Chat or
        // Responses filename. Only inline files map a filename to a title.
        return Err(
            AdapterError::unsupported("document filename cannot be represented")
                .unsupported_media(),
        );
    }
    if document.citations_enabled == Some(true) {
        // Same-wire Messages keeps its old refusal; only Chat/Responses targets
        // drop an inline PDF or text document's enabled-citations hint.
        return Err(
            AdapterError::unsupported("document citations cannot be enabled").unsupported_media(),
        );
    }
    let mut source = Map::new();
    if !document.url.is_empty() {
        source.insert("type".into(), Value::String("url".into()));
        source.insert("url".into(), Value::String(document.url.clone()));
    } else if document.media_type == DOCUMENT_TEXT {
        source.insert("type".into(), Value::String("text".into()));
        source.insert("media_type".into(), Value::String(DOCUMENT_TEXT.into()));
        source.insert("data".into(), Value::String(document.data.clone()));
    } else if document.media_type == DOCUMENT_PDF {
        source.insert("type".into(), Value::String("base64".into()));
        source.insert("media_type".into(), Value::String(DOCUMENT_PDF.into()));
        source.insert("data".into(), Value::String(document.data.clone()));
    } else {
        return Err(
            AdapterError::unsupported("document media type cannot be represented")
                .unsupported_media(),
        );
    }
    let mut block = Map::new();
    block.insert("type".into(), Value::String("document".into()));
    block.insert("source".into(), Value::Object(source));
    // Chat and Responses carry a filename; Messages names an inline document
    // with a title instead. An explicit title wins when both exist, while a URL
    // keeps only the title the source actually carried.
    let title = if !document.title.is_empty() {
        Some(document.title.clone())
    } else if document.url.is_empty() && !document.filename.is_empty() {
        Some(document.filename.clone())
    } else {
        None
    };
    if let Some(title) = title {
        block.insert("title".into(), Value::String(title));
    }
    if !document.context.is_empty() {
        block.insert("context".into(), Value::String(document.context.clone()));
    }
    if document.citations_enabled.is_some() {
        block.insert("citations".into(), json!({"enabled": false}));
    }
    Ok(Value::Object(block))
}

fn object_args(call: &ToolCallPart, numbers: &RequestNumbers) -> Result<Value, AdapterError> {
    if let Some(args) = &call.args {
        if args.is_object() {
            return Ok(args.clone());
        }
        return Err(AdapterError::invalid(
            "tool call arguments must be one JSON object",
        ));
    }
    if call.args_text.trim().is_empty() {
        return Ok(json!({}));
    }
    match numbers.decode(&call.args_text) {
        Ok(value @ Value::Object(_)) => Ok(value),
        Err(StrictJsonError::DuplicateKey) => Err(AdapterError::invalid(
            "tool call arguments repeat an object key",
        )),
        _ => Err(AdapterError::invalid(
            "tool call arguments must be one JSON object",
        )),
    }
}

fn anthropic_tool_id(id: &str) -> String {
    let valid = !id.is_empty()
        && id
            .bytes()
            .all(|byte| byte == b'_' || byte == b'-' || byte.is_ascii_alphanumeric());
    if valid {
        return id.to_string();
    }
    let mut out = String::with_capacity(id.len());
    for byte in id.bytes() {
        out.push(
            if byte == b'_' || byte == b'-' || byte.is_ascii_alphanumeric() {
                char::from(byte)
            } else {
                '_'
            },
        );
    }
    if out.is_empty() {
        "toolu_empty".into()
    } else {
        out
    }
}

// ---------------------------------------------------------------------------
// Shared request mechanics and JSON helpers

fn assign_tool_call_ids(messages: &mut [RequestMessage]) -> Result<(), AdapterError> {
    let mut next_id = 0usize;
    let mut calls = std::collections::BTreeMap::<String, (String, bool)>::new();
    let mut open = Vec::<String>::new();
    for message in messages {
        for part in &mut message.parts {
            match part {
                RequestPart::ToolCall(call) => {
                    if call.id.is_empty() {
                        call.id = format!("call_{next_id}");
                    }
                    if calls
                        .insert(call.id.clone(), (call.name.clone(), call.custom))
                        .is_some()
                    {
                        return Err(AdapterError::invalid_tool_call_id(
                            "tool call ID is duplicated",
                        ));
                    }
                    next_id += 1;
                    open.push(call.id.clone());
                }
                RequestPart::ToolResult(result) => {
                    if result.call_id.is_empty() {
                        if result.name.is_empty() {
                            return Err(AdapterError::invalid_tool_call_id(
                                "tool result matches no earlier tool call",
                            ));
                        }
                        let found = open
                            .iter()
                            .position(|id| {
                                calls.get(id).is_some_and(|(name, _)| name == &result.name)
                            })
                            .ok_or_else(|| {
                                AdapterError::invalid_tool_call_id(
                                    "tool result matches no earlier tool call",
                                )
                            })?;
                        result.call_id = open.remove(found);
                        continue;
                    }
                    let found = open
                        .iter()
                        .position(|id| id == &result.call_id)
                        .ok_or_else(|| {
                            AdapterError::invalid_tool_call_id(
                                "tool result matches no earlier tool call",
                            )
                        })?;
                    let (call_name, custom) = calls.get(&result.call_id).ok_or_else(|| {
                        AdapterError::invalid_tool_call_id(
                            "tool result matches no earlier tool call",
                        )
                    })?;
                    if result.custom != *custom {
                        return Err(AdapterError::unsupported_field(
                            "input",
                            "tool result kind does not match its tool call",
                        ));
                    }
                    if result.name.is_empty() {
                        result.name.clone_from(call_name);
                    } else if &result.name != call_name {
                        return Err(AdapterError::invalid_tool_call_id(
                            "tool result conflicts with its tool call",
                        ));
                    }
                    open.remove(found);
                }
                _ => {}
            }
        }
    }
    Ok(())
}

fn append_assistant_part(ir: &mut RequestIr, part: RequestPart) {
    if let Some(last) = ir.messages.last_mut() {
        if last.role == RequestRole::Assistant {
            last.parts.push(part);
            return;
        }
    }
    ir.messages.push(RequestMessage {
        role: RequestRole::Assistant,
        parts: vec![part],
    });
}

fn append_assistant_parts(ir: &mut RequestIr, parts: Vec<RequestPart>) {
    if let Some(last) = ir.messages.last_mut() {
        if last.role == RequestRole::Assistant {
            last.parts.extend(parts);
            return;
        }
    }
    ir.messages.push(RequestMessage {
        role: RequestRole::Assistant,
        parts,
    });
}

fn append_tool_result(ir: &mut RequestIr, part: RequestPart) {
    if let Some(last) = ir.messages.last_mut() {
        if ends_with_tool_result(last) {
            last.parts.push(part);
            return;
        }
    }
    ir.messages.push(RequestMessage {
        role: RequestRole::User,
        parts: vec![part],
    });
}

fn ends_with_tool_result(message: &RequestMessage) -> bool {
    message.role == RequestRole::User
        && matches!(message.parts.last(), Some(RequestPart::ToolResult(_)))
}

fn merge_turns(messages: &[RequestMessage]) -> Vec<RequestMessage> {
    let mut out: Vec<RequestMessage> = Vec::new();
    for message in messages {
        if let Some(last) = out.last_mut() {
            if last.role == message.role {
                last.parts.extend(message.parts.clone());
                continue;
            }
        }
        out.push(message.clone());
    }
    out
}

fn text_of(parts: &[RequestPart], separator: &str) -> String {
    let mut out = String::new();
    let mut first = true;
    for part in parts {
        let RequestPart::Text { text, .. } = part else {
            continue;
        };
        if !first {
            out.push_str(separator);
        }
        out.push_str(text);
        first = false;
    }
    out
}

fn openapi_schema(raw: &Value) -> Result<Value, AdapterError> {
    if !raw.is_object() {
        return Err(AdapterError::invalid("tool parameters must be an object"));
    }
    let mut value = raw.clone();
    lowercase_schema_types(&mut value);
    Ok(value)
}

fn lowercase_schema_types(value: &mut Value) {
    match value {
        Value::Object(members) => {
            if let Some(Value::String(kind)) = members.get_mut("type") {
                *kind = kind.to_ascii_lowercase();
            }
            for member in members.values_mut() {
                lowercase_schema_types(member);
            }
        }
        Value::Array(items) => {
            for item in items {
                lowercase_schema_types(item);
            }
        }
        _ => {}
    }
}

fn optional_member_number(
    object: &Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<Option<Number>, AdapterError> {
    member(object, key)
        .map(|value| as_number(value, what))
        .transpose()
}

fn empty_schema() -> Value {
    json!({"type": "object", "properties": {}})
}

/// The one Chat function schema a Responses custom tool exposes. The free-form
/// input travels as a single string member; the original grammar/text format is
/// a source-only control and is counted as a hint when dropped.
fn custom_tool_schema() -> Value {
    json!({
        "type": "object",
        "properties": {"input": {"type": "string"}},
        "required": ["input"],
    })
}

fn schema_name(format: &RequestFormat) -> String {
    if format.name.is_empty() {
        "response".into()
    } else {
        format.name.clone()
    }
}

fn normalize_effort(effort: &str) -> Result<String, AdapterError> {
    let effort = effort.to_lowercase();
    if !matches!(
        effort.as_str(),
        "none" | "minimal" | "low" | "medium" | "high" | "xhigh"
    ) {
        return Err(AdapterError::invalid("reasoning effort is not recognized"));
    }
    Ok(effort)
}

/// A future reasoning level is a configuration preference: keep the request
/// and let the target apply its own default instead of failing the turn.
fn normalize_effort_or_default(effort: &str) -> Option<String> {
    normalize_effort(effort).ok()
}

fn set_number(out: &mut Map<String, Value>, key: &str, value: &Option<Number>) {
    if let Some(number) = value {
        out.insert(key.to_string(), Value::Number(number.clone()));
    }
}

fn json_field(snapshot: &RequestFields<'_, '_>, name: &str) -> Result<Option<Value>, AdapterError> {
    let Some(raw) = snapshot.raw_field(name) else {
        return Ok(None);
    };
    if raw_is_null(raw) {
        return Ok(None);
    }
    parse_json_value_with(raw, name, snapshot.numbers).map(Some)
}

fn parse_json_value(raw: &str, name: &str) -> Result<Value, AdapterError> {
    parse_json_value_with(raw, name, &RequestNumbers::default())
}

fn parse_json_value_with(
    raw: &str,
    name: &str,
    numbers: &RequestNumbers,
) -> Result<Value, AdapterError> {
    numbers.decode(raw).map_err(|error| match error {
        StrictJsonError::DuplicateKey => {
            AdapterError::invalid(format!("{name} repeats an object key"))
        }
        StrictJsonError::Invalid => AdapterError::invalid(format!("{name} is not valid JSON")),
    })
}

fn raw_is_null(raw: &str) -> bool {
    raw.trim() == "null"
}

fn optional_text(
    snapshot: &RequestFields<'_, '_>,
    name: &str,
) -> Result<Option<String>, AdapterError> {
    json_field(snapshot, name)?
        .map(|value| as_str(&value, name).map(str::to_owned))
        .transpose()
}

fn optional_object(
    snapshot: &RequestFields<'_, '_>,
    name: &str,
) -> Result<Option<Value>, AdapterError> {
    match json_field(snapshot, name)? {
        Some(value) if value.is_object() => Ok(Some(value)),
        Some(_) => Err(AdapterError::invalid(format!("{name} must be an object"))),
        None => Ok(None),
    }
}

fn optional_i64(snapshot: &RequestFields<'_, '_>, name: &str) -> Result<Option<i64>, AdapterError> {
    json_field(snapshot, name)?
        .map(|value| as_i64(&value, name, snapshot.numbers))
        .transpose()
}

fn optional_number(
    snapshot: &RequestFields<'_, '_>,
    name: &str,
) -> Result<Option<Number>, AdapterError> {
    json_field(snapshot, name)?
        .map(|value| as_number(&value, name))
        .transpose()
}

fn present_bool(snapshot: &RequestSnapshot<'_>, name: &str) -> Result<Option<bool>, AdapterError> {
    let Some(raw) = snapshot.raw_field(name) else {
        return Ok(None);
    };
    if raw_is_null(raw) {
        return Ok(None);
    }
    let value = parse_json_value(raw, name)?;
    Ok(Some(as_bool(&value, name)?))
}

fn parse_optional_i64(raw: &str) -> Result<Option<i64>, AdapterError> {
    let value: Value = serde_json::from_str(raw)
        .map_err(|_| AdapterError::invalid("body override is not valid JSON"))?;
    if value.is_null() {
        return Ok(None);
    }
    as_i64(&value, "body override", &RequestNumbers::default()).map(Some)
}

fn as_object<'a>(value: &'a Value, what: &str) -> Result<&'a Map<String, Value>, AdapterError> {
    value
        .as_object()
        .ok_or_else(|| AdapterError::invalid(format!("{what} must be an object")))
}

fn as_object_mut<'a>(
    value: &'a mut Value,
    what: &str,
) -> Result<&'a mut Map<String, Value>, AdapterError> {
    value
        .as_object_mut()
        .ok_or_else(|| AdapterError::invalid(format!("{what} must be an object")))
}

fn take_required_string(
    object: &mut Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<String, AdapterError> {
    match object.remove(key) {
        None | Some(Value::Null) => Err(AdapterError::invalid(format!("{what} is required"))),
        Some(Value::String(value)) => Ok(value),
        Some(_) => Err(AdapterError::invalid(format!("{what} must be a string"))),
    }
}

fn take_required_nonempty_string(
    object: &mut Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<String, AdapterError> {
    let value = take_required_string(object, key, what)?;
    if value.is_empty() {
        return Err(AdapterError::invalid(format!("{what} must not be empty")));
    }
    Ok(value)
}

fn take_optional_string(
    object: &mut Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<String, AdapterError> {
    match object.remove(key) {
        None | Some(Value::Null) => Ok(String::new()),
        Some(Value::String(value)) if value.is_empty() => {
            Err(AdapterError::invalid(format!("{what} must not be empty")))
        }
        Some(Value::String(value)) => Ok(value),
        Some(_) => Err(AdapterError::invalid(format!("{what} must be a string"))),
    }
}

fn take_optional_detail(
    object: &mut Map<String, Value>,
    _what: &str,
) -> Result<String, AdapterError> {
    match object.remove("detail") {
        None | Some(Value::Null) => Ok(String::new()),
        Some(Value::String(value)) => {
            // Detail is a presentation preference. A future label keeps the
            // image and takes the protocol's ordinary automatic detail.
            if media::valid_image_detail(&value) {
                Ok(value)
            } else {
                Ok("auto".to_owned())
            }
        }
        Some(_) => Err(AdapterError::invalid("image detail must be a string")),
    }
}

fn take_document_detail(object: &mut Map<String, Value>) -> Result<String, AdapterError> {
    match object.remove("detail") {
        None | Some(Value::Null) => Ok(String::new()),
        Some(Value::String(value)) => {
            // A future detail label is omitted: it may describe a media type
            // this target does not support and must not make the document
            // unusable.
            if media::valid_image_detail(&value) {
                Ok(value)
            } else {
                Ok(String::new())
            }
        }
        Some(_) => Err(AdapterError::invalid("document detail must be a string")),
    }
}

fn as_array<'a>(value: &'a Value, what: &str) -> Result<&'a Vec<Value>, AdapterError> {
    value
        .as_array()
        .ok_or_else(|| AdapterError::invalid(format!("{what} must be an array")))
}

fn as_str<'a>(value: &'a Value, what: &str) -> Result<&'a str, AdapterError> {
    value
        .as_str()
        .ok_or_else(|| AdapterError::invalid(format!("{what} must be a string")))
}

fn as_bool(value: &Value, what: &str) -> Result<bool, AdapterError> {
    value
        .as_bool()
        .ok_or_else(|| AdapterError::invalid(format!("{what} must be a boolean")))
}

fn as_i64(value: &Value, what: &str, numbers: &RequestNumbers) -> Result<i64, AdapterError> {
    numbers
        .integer(value)
        .ok_or_else(|| AdapterError::invalid(format!("{what} must be an integer")))
}

fn as_number(value: &Value, what: &str) -> Result<Number, AdapterError> {
    value
        .as_number()
        .cloned()
        .ok_or_else(|| AdapterError::invalid(format!("{what} must be a number")))
}

fn member<'a>(object: &'a Map<String, Value>, key: &str) -> Option<&'a Value> {
    object.get(key).filter(|value| !value.is_null())
}

fn required_str(
    object: &Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<String, AdapterError> {
    let value =
        member(object, key).ok_or_else(|| AdapterError::invalid(format!("{what} is required")))?;
    Ok(as_str(value, what)?.to_string())
}

fn optional_str(
    object: &Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<String, AdapterError> {
    match member(object, key) {
        Some(value) if value.is_string() => Ok(as_str(value, what)?.to_string()),
        Some(_) => Err(AdapterError::invalid(format!("{what} must be a string"))),
        None => Ok(String::new()),
    }
}

fn optional_bool(
    object: &Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<Option<bool>, AdapterError> {
    member(object, key)
        .map(|value| as_bool(value, what))
        .transpose()
}

fn optional_member_i64(
    object: &Map<String, Value>,
    key: &str,
    what: &str,
    numbers: &RequestNumbers,
) -> Result<Option<i64>, AdapterError> {
    member(object, key)
        .map(|value| as_i64(value, what, numbers))
        .transpose()
}

fn only_keys(object: &Map<String, Value>, allowed: &[&str]) -> bool {
    object.keys().all(|key| allowed.contains(&key.as_str()))
}

fn ensure_only(
    object: &Map<String, Value>,
    allowed: &[&str],
    what: &str,
) -> Result<(), AdapterError> {
    for key in object.keys() {
        if !allowed.contains(&key.as_str()) {
            return Err(AdapterError::unsupported(format!(
                "{what} contains an unsupported field"
            )));
        }
    }
    Ok(())
}

// ---------------------------------------------------------------------------
// Final assembly and declarative overrides

const DEFAULT_FIELDS: &[&str] = &[
    "model",
    "stream",
    "stream_options",
    "store",
    "instructions",
    "system",
    "input",
    "messages",
    "tools",
    "tool_choice",
    "parallel_tool_calls",
    "max_tokens",
    "max_completion_tokens",
    "max_output_tokens",
    "temperature",
    "top_p",
    "top_k",
    "stop",
    "stop_sequences",
    "seed",
    "presence_penalty",
    "frequency_penalty",
    "response_format",
    "reasoning_effort",
    "reasoning",
    "thinking",
    "output_config",
    "text",
    "contents",
    "systemInstruction",
    "toolConfig",
    "generationConfig",
    "safetySettings",
    "options",
    "format",
    "think",
];

fn finalize_body(
    mut value: Value,
    to: Protocol,
    stream: bool,
    model: &str,
    overrides: &BodyOverrides,
    removed: &[&str],
    numbers: &RequestNumbers,
) -> Result<Value, AdapterError> {
    {
        let map = value
            .as_object_mut()
            .ok_or_else(|| AdapterError::invalid("encoded request must be a JSON object"))?;
        for key in removed {
            if *key != "model" && *key != "stream" {
                map.remove(*key);
            }
        }
        for (key, raw) in overrides.iter() {
            let value = numbers
                .decode_override(raw)
                .map_err(|_| AdapterError::invalid("body override is not valid JSON"))?;
            map.insert(key.to_string(), value);
        }
        for key in DEFAULT_FIELDS {
            if map.contains_key(*key) || (removed.contains(key) && overrides.get(key).is_none()) {
                continue;
            }
            let Some(raw) = overrides.get_default(key) else {
                continue;
            };
            let value = numbers
                .decode_override(raw)
                .map_err(|_| AdapterError::invalid("body default is not valid JSON"))?;
            map.insert((*key).to_string(), value);
        }
        if to == Protocol::Gemini {
            // Gemini carries the model and streaming mode in the path; a body
            // copy would be a second, conflicting source of truth.
            map.remove("model");
            map.remove("stream");
        } else {
            map.insert("model".into(), Value::String(model.to_string()));
            map.insert("stream".into(), Value::Bool(stream));
        }
        match to {
            Protocol::OpenAiChat => {
                if stream {
                    let keep_stream_options = !removed.contains(&"stream_options")
                        || overrides.get("stream_options").is_some();
                    if !keep_stream_options {
                        map.remove("stream_options");
                    } else {
                        match map.get_mut("stream_options") {
                            Some(Value::Object(options)) => {
                                options.insert("include_usage".into(), Value::Bool(true));
                            }
                            Some(_) => {
                                return Err(AdapterError::invalid(
                                    "stream_options must be an object for Chat",
                                ))
                            }
                            None => {
                                map.insert("stream_options".into(), json!({"include_usage": true}));
                            }
                        }
                    }
                } else {
                    map.remove("stream_options");
                }
            }
            Protocol::OpenAiResponses => {
                // `store` is a real Responses control: an explicit client or
                // override value is preserved, and the encoder already wrote
                // the stateless false default when it was omitted.
                let keep_store = !removed.contains(&"store") || overrides.get("store").is_some();
                if keep_store && !map.contains_key("store") {
                    map.insert("store".into(), Value::Bool(false));
                }
            }
            Protocol::AnthropicMessages => {
                let max_tokens = map
                    .get("max_tokens")
                    .and_then(Value::as_i64)
                    .ok_or_else(|| AdapterError::invalid("max_tokens must be an integer"))?;
                if max_tokens <= 0 {
                    return Err(AdapterError::missing_max_tokens(
                        "Anthropic Messages requires a positive output token limit",
                    ));
                }
            }
            Protocol::Gemini | Protocol::Ollama => {}
        }
    }
    Ok(value)
}

// ---------------------------------------------------------------------------
// One-shot request operation
//
// The gateway wraps the decode -> adjust -> carry restore -> encode sequence in
// one call so the request body is parsed exactly once and the target policy is
// applied inside the codec. The caller owns admission, overlays and every
// byte-level check before and after this operation.

/// One admitted reasoning-carry record, projected by the caller. It contains no
/// store, owner, issuer or endpoint authority: those were already verified by
/// the caller, and this crate only restores the exact recorded material.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CarryRecord {
    /// The replacement tool-call ID the client replayed.
    pub replacement: String,
    /// The upstream call ID that must be sent again.
    pub original: String,
    /// The upstream round that groups the record's calls.
    pub round: String,
    /// Zero-based tool-call position in its assistant turn.
    pub before_call: usize,
    /// Whether the upstream turn carried assistant text before this call.
    pub has_text: bool,
    /// Whether this exact target may receive the record's sealed material and
    /// original call IDs. A foreign record contributes only its summaries and
    /// keeps the client's replacement IDs.
    pub sealed: bool,
    /// The assistant text phase captured before this call. `None` applies no
    /// phase; the caller's admitted record decides this, not the crate.
    pub phase: Option<RequestPhase>,
    /// Ordered reasoning items for this call. `ciphertext` is present only on a
    /// sealed record.
    pub items: Vec<CarryItem>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CarryItem {
    pub id: String,
    pub summary: String,
    pub ciphertext: String,
}

/// Frozen facts of one request conversion.
#[derive(Clone)]
pub struct RequestOptions<'a> {
    /// The effective wire model.
    pub model: &'a str,
    /// The stream mode frozen at admission.
    pub stream: bool,
    /// The body's own stream flag, as validated by [`RequestSnapshot::parse`].
    pub body_stream: bool,
    /// Output limit used only when the target requires one and the source has
    /// none. `None` means no default was determined.
    pub default_max_tokens: Option<i64>,
    /// An exact account override; it replaces the source value.
    pub max_tokens_override: Option<i64>,
    /// The resolved thinking intent. `None` clears any source value.
    pub intent: Option<RequestReasoning>,
    /// Admit the official target's `max` reasoning level.
    pub allow_max_effort: bool,
    /// The caller always uses strict conversion here; a non-strict request is
    /// rejected rather than silently dropping data.
    pub strict: bool,
    /// Assistant reasoning field on a Chat target. Empty means the target
    /// cannot carry reasoning history, so strict conversion refuses it.
    pub chat_reasoning_field: &'a str,
    /// The admitted output bound when the caller checks it.
    pub output_limit: Option<i64>,
    /// The admitted decoded size bound for the serialized target body.
    pub hard_cap: usize,
    /// Restore material, used only when the caller froze a carry replay.
    pub carry: &'a [CarryRecord],
}

/// Stable conversion outcomes the gateway maps onto its existing categories.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RequestConversionError {
    /// The target cannot represent the request. Only `detail` on a field-shaped
    /// refusal is shown to the client; it always names a fixed known field.
    UnsupportedFeature {
        field_shaped: bool,
        field: Option<String>,
        detail: String,
    },
    InvalidToolCallId,
    /// The effective output limit is absent, non-positive or over the bound.
    MissingMaxTokens,
    InvalidBody,
    /// The serialized target body exceeds the admitted hard cap.
    TooLarge,
    /// A replayed record does not match the admitted call history.
    CarryState,
    /// The body's own stream flag disagrees with the frozen stream.
    StreamChanged,
}

impl RequestConversionError {
    fn from_adapter(error: AdapterError) -> Self {
        match error.conversion() {
            AdapterConversion::Unsupported => Self::UnsupportedFeature {
                field_shaped: false,
                field: None,
                // The codec's fixed diagnostic names a category and, for a
                // skipped request, a static schema path. It never contains a
                // source key or value.
                detail: error.detail().to_owned(),
            },
            AdapterConversion::UnsupportedField => Self::UnsupportedFeature {
                field_shaped: true,
                field: error.field().map(str::to_owned),
                detail: error.detail().to_owned(),
            },
            AdapterConversion::InvalidToolCallId => Self::InvalidToolCallId,
            AdapterConversion::MissingMaxTokens => Self::MissingMaxTokens,
            AdapterConversion::Invalid => Self::InvalidBody,
        }
    }
}

/// One exact request-loss category. Counts are occurrences of the named
/// member or source marker, never bytes or tokens.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum RequestLoss {
    /// Thinking text the target has no exact history member for.
    Thinking,
    /// Reasoning signature or sealed bytes the target cannot receive.
    ThinkingSignature,
    /// Top-level hint members the target drops.
    HintField,
    /// Messages `cache_control` markers dropped from system, content, nested
    /// tool-result content or tool definitions.
    CacheControl,
    /// `tool_result.is_error` flags a target cannot spell.
    ToolError,
    /// Responses compaction items dropped from a cross-target history.
    Compaction,
    /// `prompt_cache_options` members a target cannot express. The count is
    /// the number of dropped option members.
    PromptCacheOptions,
    /// A dropped `prompt_cache_retention` field, counted once.
    PromptCacheRetention,
    /// A Messages tool `defer_loading:true` hint dropped while the tool itself
    /// is sent eagerly.
    ToolDeferLoading,
    /// A dropped Messages `thinking.display` presentation choice.
    ThinkingDisplay,
    /// A Messages `context_management` edit dropped on a target without that
    /// server-side history control.
    ContextManagement,
    /// One nonempty Responses `additional_tools` input declaration that
    /// followed a conversation item and was merged into the request tool set,
    /// losing its in-conversation position.
    AdditionalTools,
    /// A dropped Responses `reasoning.context` selection.
    ReasoningContext,
    /// One unknown member removed from a protocol-owned source object. The
    /// matching [`UnknownField`] paths are carried on the result.
    UnknownField,
}

/// Exact per-category counts carried by [`RequestLosses`].
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct RequestLossCounts {
    pub thinking: u32,
    pub thinking_signature: u32,
    pub hint_field: u32,
    pub cache_control: u32,
    pub tool_error: u32,
    pub compaction: u32,
    pub prompt_cache_options: u32,
    pub prompt_cache_retention: u32,
    pub tool_defer_loading: u32,
    pub thinking_display: u32,
    pub context_management: u32,
    pub additional_tools: u32,
    pub reasoning_context: u32,
    pub unknown_field: u32,
}

impl RequestLossCounts {
    fn get(self, loss: RequestLoss) -> u32 {
        match loss {
            RequestLoss::Thinking => self.thinking,
            RequestLoss::ThinkingSignature => self.thinking_signature,
            RequestLoss::HintField => self.hint_field,
            RequestLoss::CacheControl => self.cache_control,
            RequestLoss::ToolError => self.tool_error,
            RequestLoss::Compaction => self.compaction,
            RequestLoss::PromptCacheOptions => self.prompt_cache_options,
            RequestLoss::PromptCacheRetention => self.prompt_cache_retention,
            RequestLoss::ToolDeferLoading => self.tool_defer_loading,
            RequestLoss::ThinkingDisplay => self.thinking_display,
            RequestLoss::ContextManagement => self.context_management,
            RequestLoss::AdditionalTools => self.additional_tools,
            RequestLoss::ReasoningContext => self.reasoning_context,
            RequestLoss::UnknownField => self.unknown_field,
        }
    }

    fn get_mut(&mut self, loss: RequestLoss) -> &mut u32 {
        match loss {
            RequestLoss::Thinking => &mut self.thinking,
            RequestLoss::ThinkingSignature => &mut self.thinking_signature,
            RequestLoss::HintField => &mut self.hint_field,
            RequestLoss::CacheControl => &mut self.cache_control,
            RequestLoss::ToolError => &mut self.tool_error,
            RequestLoss::Compaction => &mut self.compaction,
            RequestLoss::PromptCacheOptions => &mut self.prompt_cache_options,
            RequestLoss::PromptCacheRetention => &mut self.prompt_cache_retention,
            RequestLoss::ToolDeferLoading => &mut self.tool_defer_loading,
            RequestLoss::ThinkingDisplay => &mut self.thinking_display,
            RequestLoss::ContextManagement => &mut self.context_management,
            RequestLoss::AdditionalTools => &mut self.additional_tools,
            RequestLoss::ReasoningContext => &mut self.reasoning_context,
            RequestLoss::UnknownField => &mut self.unknown_field,
        }
    }

    fn iter(self) -> impl Iterator<Item = (RequestLoss, u32)> {
        [
            RequestLoss::Thinking,
            RequestLoss::ThinkingSignature,
            RequestLoss::HintField,
            RequestLoss::CacheControl,
            RequestLoss::ToolError,
            RequestLoss::Compaction,
            RequestLoss::PromptCacheOptions,
            RequestLoss::PromptCacheRetention,
            RequestLoss::ToolDeferLoading,
            RequestLoss::ThinkingDisplay,
            RequestLoss::ContextManagement,
            RequestLoss::AdditionalTools,
            RequestLoss::ReasoningContext,
            RequestLoss::UnknownField,
        ]
        .into_iter()
        .map(move |loss| (loss, self.get(loss)))
        .filter(|(_, count)| *count != 0)
    }
}

/// Fixed request-loss observations. They are never failures: a target may drop
/// another protocol's reasoning signature, a caching hint or a client shape
/// that its wire cannot spell. The three public flags keep the v1 conversion
/// ABI stable; [`RequestLosses::counts`] and [`RequestLosses::iter`] expose the
/// exact occurrence counts.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct RequestLosses {
    pub thinking: bool,
    pub thinking_signature: bool,
    pub hint_field: bool,
    counts: RequestLossCounts,
}

impl RequestLosses {
    /// Add `count` new observations of one category.
    pub fn add(&mut self, loss: RequestLoss, count: usize) {
        if count == 0 {
            return;
        }
        let count = u32::try_from(count).unwrap_or(u32::MAX);
        let slot = self.counts.get_mut(loss);
        *slot = slot.saturating_add(count);
        self.sync_flag(loss);
    }

    /// The exact number of observations of one category.
    pub fn count(&self, loss: RequestLoss) -> u32 {
        self.counts.get(loss)
    }

    /// Iterate non-zero categories with their exact counts.
    pub fn iter(&self) -> impl Iterator<Item = (RequestLoss, u32)> {
        self.counts.iter()
    }

    pub fn counts(&self) -> RequestLossCounts {
        self.counts
    }

    pub fn is_empty(&self) -> bool {
        self.iter().next().is_none()
    }

    /// Merge independent observations. The same item can be observed by the
    /// restore layer and the target encoder, so each category keeps the
    /// larger count instead of double-counting it.
    fn union(self, other: Self) -> Self {
        let mut counts = self.counts;
        for (loss, count) in other.iter() {
            let slot = counts.get_mut(loss);
            *slot = (*slot).max(count);
        }
        let mut merged = Self {
            counts,
            ..Self::default()
        };
        for loss in [
            RequestLoss::Thinking,
            RequestLoss::ThinkingSignature,
            RequestLoss::HintField,
        ] {
            merged.sync_flag(loss);
        }
        merged.hint_field |= self.hint_field || other.hint_field;
        merged
    }

    fn set_exact(&mut self, loss: RequestLoss, count: usize) {
        *self.counts.get_mut(loss) = u32::try_from(count).unwrap_or(u32::MAX);
        self.sync_flag(loss);
    }

    fn sync_flag(&mut self, loss: RequestLoss) {
        let count = self.counts.get(loss);
        match loss {
            RequestLoss::Thinking => self.thinking = count != 0,
            RequestLoss::ThinkingSignature => self.thinking_signature = count != 0,
            RequestLoss::HintField => self.hint_field = count != 0,
            RequestLoss::ToolDeferLoading
            | RequestLoss::ThinkingDisplay
            | RequestLoss::ContextManagement
            | RequestLoss::ReasoningContext => {
                // The v1 boolean reports any dropped request hint. The exact
                // category remains separate, so the legacy bit does not
                // double-count it. A lost tool-declaration position is a
                // semantic relocation, not a dropped hint, so AdditionalTools
                // stays exact-only.
                self.hint_field = true;
            }
            RequestLoss::CacheControl
            | RequestLoss::ToolError
            | RequestLoss::Compaction
            | RequestLoss::PromptCacheOptions
            | RequestLoss::PromptCacheRetention
            | RequestLoss::AdditionalTools
            | RequestLoss::UnknownField => {}
        }
    }
}

/// One successful conversion. `dropped_hints` records the fixed observation
/// the gateway's request log reports as `hint_field`; `losses` carries every
/// completed observation once the output was bounded and encoded.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ConvertedRequest {
    pub body: Vec<u8>,
    pub dropped_hints: bool,
    pub losses: RequestLosses,
    /// Reversible tool-name aliases used by this conversion: namespace or
    /// custom flattening and shortened long ordinary Messages names. Empty
    /// for every request that declared none.
    pub tool_names: crate::tool_names::ToolNameMap,
    /// Value-free paths of unknown source members stripped by the decoder.
    /// Sorted and deduplicated RFC 6901 pointers.
    pub unknown_fields: Vec<UnknownField>,
}

/// A conversion failure plus the restore losses that were already completed.
/// A restore failure itself carries none; a later output-bound or encode
/// failure keeps the completed restore losses.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RequestConversionFailure {
    pub error: RequestConversionError,
    pub restore_losses: RequestLosses,
}

impl From<RequestConversionError> for RequestConversionFailure {
    fn from(error: RequestConversionError) -> Self {
        Self {
            error,
            restore_losses: RequestLosses::default(),
        }
    }
}

/// Decode, apply the frozen target policy, restore admitted carry material and
/// encode one request. The returned bytes are compact JSON bounded by the
/// caller's hard cap.
pub fn convert_request(
    source: Protocol,
    target: Protocol,
    snapshot: &RequestSnapshot<'_>,
    options: &RequestOptions<'_>,
) -> Result<ConvertedRequest, RequestConversionFailure> {
    convert_request_with_policy(
        source,
        target,
        snapshot,
        options,
        &BodyOverrides::default(),
        &[],
    )
}

/// Convert a request and expose the pre-encoder losses for callers that bound
/// the alias table separately. The companion counts are only needed when the
/// table is nonempty; borrowed writers never produce aliases.
pub fn convert_request_with_alias_restore_losses(
    source: Protocol,
    target: Protocol,
    snapshot: &RequestSnapshot<'_>,
    options: &RequestOptions<'_>,
) -> Result<(ConvertedRequest, RequestLosses), RequestConversionFailure> {
    convert_request_with_policy_inner(
        source,
        target,
        snapshot,
        options,
        &BodyOverrides::default(),
        &[],
        true,
    )
}

/// Pre-v2 conversation request spelling for the legacy FFI v1 export, which
/// discards the attempt alias table. It behaves exactly like
/// [`convert_request`] except long ordinary Messages tool names on a Chat or
/// Responses target keep their pre-shortening spelling and produce no plain
/// alias map. Responses namespace aliasing is unchanged.
pub fn convert_request_legacy(
    source: Protocol,
    target: Protocol,
    snapshot: &RequestSnapshot<'_>,
    options: &RequestOptions<'_>,
) -> Result<ConvertedRequest, RequestConversionFailure> {
    convert_request_with_policy_inner(
        source,
        target,
        snapshot,
        options,
        &BodyOverrides::default(),
        &[],
        false,
    )
    .map(|(converted, _)| converted)
}

/// Internal conversion entry shared by the old public API and the public
/// request writer. `overrides` and `removed` are target top-level mutations;
/// when they are empty the borrowed lanes keep their exact old behavior.
pub(crate) fn convert_request_with_policy(
    source: Protocol,
    target: Protocol,
    snapshot: &RequestSnapshot<'_>,
    options: &RequestOptions<'_>,
    overrides: &BodyOverrides,
    removed: &[&str],
) -> Result<ConvertedRequest, RequestConversionFailure> {
    convert_request_with_policy_inner(source, target, snapshot, options, overrides, removed, true)
        .map(|(converted, _)| converted)
}

fn convert_request_with_policy_inner(
    source: Protocol,
    target: Protocol,
    snapshot: &RequestSnapshot<'_>,
    options: &RequestOptions<'_>,
    overrides: &BodyOverrides,
    removed: &[&str],
    plain_tool_aliases: bool,
) -> Result<(ConvertedRequest, RequestLosses), RequestConversionFailure> {
    if !options.strict || options.model.is_empty() {
        return Err(RequestConversionError::InvalidBody.into());
    }
    if overrides.is_empty() && removed.is_empty() {
        if let Some(result) =
            convert_request_borrowed(source, target, snapshot, options, plain_tool_aliases)
        {
            return result.map(|converted| (converted, RequestLosses::default()));
        }
    }
    let numbers = RequestNumbers::exact();
    let (mut ir, restore_losses) = prepare_request_ir(
        source,
        target,
        snapshot,
        options,
        &numbers,
        plain_tool_aliases,
    )?;
    if removed.contains(&"safety_identifier") {
        // A configured removal owns the field; never revive the Messages
        // metadata.user_id fallback for this target.
        ir.safety_identifier = None;
    }
    let encode_options = EncodeOptions {
        chat_reasoning_field: options.chat_reasoning_field,
        allow_max_effort: options.allow_max_effort,
        default_max_tokens: options.default_max_tokens,
    };
    let direct =
        if target == Protocol::OpenAiResponses && overrides.is_empty() && removed.is_empty() {
            encode_responses_direct(&ir, options.model, options.hard_cap, &numbers)
        } else {
            None
        };
    let body = match direct {
        Some(result) => result,
        None => {
            let value = encode_request_value_with_removed(
                target,
                &ir,
                options.model,
                overrides,
                removed,
                &encode_options,
                &numbers,
            )
            .map_err(|error| RequestConversionFailure {
                error: RequestConversionError::from_adapter(error),
                restore_losses,
            })?;
            serialize_bounded(&value, options.hard_cap, &numbers)
        }
    }
    .map_err(|error| RequestConversionFailure {
        error,
        restore_losses,
    })?;
    // Encoder observations exist only after the output was bounded and encoded.
    let losses = completed_request_losses(target, &ir, &encode_options, restore_losses);
    Ok((
        ConvertedRequest {
            body,
            dropped_hints: losses.hint_field,
            losses,
            tool_names: ir.tool_names.clone(),
            unknown_fields: ir.unknown_fields.clone(),
        },
        restore_losses,
    ))
}

fn prepare_request_ir(
    source: Protocol,
    target: Protocol,
    snapshot: &RequestSnapshot<'_>,
    options: &RequestOptions<'_>,
    numbers: &RequestNumbers,
    plain_tool_aliases: bool,
) -> Result<(RequestIr, RequestLosses), RequestConversionFailure> {
    let fields = RequestFields { snapshot, numbers };
    let mut source_losses = RequestLosses::default();
    let (mut ir, strict_image_error) =
        decode_request_with(source, &fields, options.stream, false, &mut source_losses).map_err(
            |error| RequestConversionFailure::from(RequestConversionError::from_adapter(error)),
        )?;
    check_original_image_admission(source, target, strict_image_error.as_ref())?;
    // Every conversation source except Gemini carries its stream flag in the
    // body, and the decoded request is compared against the frozen mode after
    // the source shape is accepted. Gemini selects the mode in the path.
    if source != Protocol::Gemini && options.body_stream != options.stream {
        return Err(RequestConversionError::StreamChanged.into());
    }
    if let Some(override_max) = options.max_tokens_override {
        ir.max_tokens = Some(override_max);
    }
    ir.reasoning = options.intent.clone();
    let mut restore_losses = source_losses;
    restore_carry(&mut ir, options.carry, &mut restore_losses)
        .map_err(RequestConversionFailure::from)?;
    if plain_tool_aliases
        && source == Protocol::AnthropicMessages
        && matches!(target, Protocol::OpenAiChat | Protocol::OpenAiResponses)
    {
        apply_messages_tool_name_aliases(&mut ir).map_err(|error| RequestConversionFailure {
            error: RequestConversionError::from_adapter(error),
            restore_losses,
        })?;
    }
    if let Some(max) = ir.max_tokens {
        if max < 1 || options.output_limit.is_some_and(|limit| max > limit) {
            return Err(RequestConversionFailure {
                error: RequestConversionError::MissingMaxTokens,
                restore_losses,
            });
        }
    }
    Ok((ir, restore_losses))
}

fn completed_request_losses(
    target: Protocol,
    ir: &RequestIr,
    options: &EncodeOptions<'_>,
    restore_losses: RequestLosses,
) -> RequestLosses {
    let mut losses = restore_losses.union(encoder_losses(target, ir, options));
    losses.set_exact(RequestLoss::HintField, hint_loss_count(target, ir));
    if losses.count(RequestLoss::PromptCacheOptions) != 0
        || losses.count(RequestLoss::PromptCacheRetention) != 0
        || losses.count(RequestLoss::ToolDeferLoading) != 0
        || losses.count(RequestLoss::ThinkingDisplay) != 0
        || losses.count(RequestLoss::ContextManagement) != 0
        || losses.count(RequestLoss::ReasoningContext) != 0
    {
        // The v1 flag historically reported any dropped hint, including the
        // prompt-cache fields that now have their own exact counters.
        losses.hint_field = true;
    }
    losses
}

/// Fixed losses a target encoder records. Foreign thinking signatures and
/// sealed bytes are dropped before the strict signature guard, and historically
/// dropped when the target has no exact wire spelling. Unrelated signed text,
/// tool calls and nested tool content stay a strict refusal in the encoders.
fn encoder_losses(target: Protocol, ir: &RequestIr, options: &EncodeOptions<'_>) -> RequestLosses {
    let mut losses = RequestLosses::default();
    for message in &ir.messages {
        for part in &message.parts {
            match part {
                RequestPart::Thinking(thinking) => {
                    if thinking.origin != Some(target)
                        && (!thinking.signature.is_empty() || !thinking.opaque.is_empty())
                    {
                        losses.add(RequestLoss::ThinkingSignature, 1);
                    }
                    if !thinking_text_representable(target, thinking, options) {
                        losses.add(RequestLoss::Thinking, 1);
                    }
                }
                RequestPart::ToolResult(result)
                    if result.is_error && target != Protocol::AnthropicMessages =>
                {
                    losses.add(RequestLoss::ToolError, 1);
                }
                _ => {}
            }
        }
    }
    let (options, retention) = prompt_cache_loss_counts(target, ir);
    losses.add(RequestLoss::PromptCacheOptions, options);
    losses.add(RequestLoss::PromptCacheRetention, retention);
    if target != Protocol::OpenAiResponses {
        losses.add(
            RequestLoss::ReasoningContext,
            usize::from(ir.reasoning_context.is_some()),
        );
    }
    if target != Protocol::AnthropicMessages {
        losses.add(
            RequestLoss::ContextManagement,
            ir.context_management
                .as_ref()
                .and_then(Value::as_object)
                .and_then(|context| context.get("edits"))
                .and_then(Value::as_array)
                .map_or(0, Vec::len),
        );
    }
    losses
}

/// Prompt-cache controls the target cannot express. A whole dropped
/// `prompt_cache_retention` counts one; a dropped `prompt_cache_options`
/// counts each option member it carried.
fn prompt_cache_loss_counts(target: Protocol, ir: &RequestIr) -> (usize, usize) {
    match target {
        Protocol::OpenAiChat => (
            ir.prompt_cache_options
                .as_ref()
                .map(prompt_cache_options_loss_count)
                .unwrap_or(0),
            0,
        ),
        Protocol::OpenAiResponses => (0, 0),
        Protocol::AnthropicMessages | Protocol::Gemini | Protocol::Ollama => (
            ir.prompt_cache_options
                .as_ref()
                .and_then(Value::as_object)
                .map(Map::len)
                .unwrap_or(0),
            usize::from(ir.prompt_cache_retention.is_some()),
        ),
    }
}

fn prompt_cache_options_loss_count(options: &Value) -> usize {
    let Some(options) = options.as_object() else {
        return 0;
    };
    options
        .iter()
        .filter(|(key, value)| !prompt_cache_option_portable(key, value))
        .count()
}

fn prompt_cache_option_portable(key: &str, value: &Value) -> bool {
    match key {
        "mode" => matches!(value.as_str(), Some("implicit" | "explicit")),
        "ttl" => value.as_str() == Some("30m"),
        _ => false,
    }
}

/// The wire-common subset of `prompt_cache_options` a Chat destination can
/// carry. An object with no portable member is omitted entirely.
fn portable_prompt_cache_options(options: &Value) -> Option<Value> {
    let options = options.as_object()?;
    let mut out = Map::new();
    for (key, value) in options {
        if prompt_cache_option_portable(key, value) {
            out.insert(key.clone(), value.clone());
        }
    }
    (!out.is_empty()).then_some(Value::Object(out))
}

/// Whether a target can spell this thinking part's text without losing it.
/// Only a target with its own historical member keeps text: Ollama's
/// `thinking`, a native Chat `reasoning_content`, or a configured Chat
/// reasoning field. A native Messages/Responses/Gemini part is representable
/// only in its own shape.
fn thinking_text_representable(
    target: Protocol,
    thinking: &ThinkingPart,
    options: &EncodeOptions<'_>,
) -> bool {
    if thinking.text.is_empty() {
        return true;
    }
    match target {
        Protocol::Ollama => true,
        Protocol::OpenAiChat => {
            thinking.origin == Some(Protocol::OpenAiChat)
                || !options.chat_reasoning_field.is_empty()
        }
        Protocol::AnthropicMessages => thinking.origin == Some(Protocol::AnthropicMessages),
        Protocol::OpenAiResponses => {
            thinking.origin == Some(Protocol::OpenAiResponses) && !thinking.opaque.is_empty()
        }
        Protocol::Gemini => thinking.origin == Some(Protocol::Gemini),
    }
}

/// Restore one admitted reasoning history. The records are keyed by the
/// replacement tool-call IDs the client replayed. Every record must match its
/// exact call position and round; a missing or extra record fails the whole
/// conversion, and the caller never receives a partial body.
fn restore_carry(
    ir: &mut RequestIr,
    records: &[CarryRecord],
    losses: &mut RequestLosses,
) -> Result<(), RequestConversionError> {
    if records.is_empty() {
        return Ok(());
    }
    let mut by_replacement: std::collections::BTreeMap<&str, &CarryRecord> =
        std::collections::BTreeMap::new();
    for record in records {
        by_replacement.insert(record.replacement.as_str(), record);
    }
    let mut restored = 0usize;
    for message in &mut ir.messages {
        let mut text_position: Option<usize> = None;
        for part in &message.parts {
            if let RequestPart::ToolCall(call) = part {
                if let Some(record) = by_replacement.get(call.id.as_str()) {
                    if record.has_text {
                        text_position = Some(record.before_call);
                        break;
                    }
                }
            }
        }
        let mut out: Vec<RequestPart> = Vec::with_capacity(message.parts.len());
        let mut text: Vec<RequestPart> = Vec::new();
        let mut round = String::new();
        let mut position = 0usize;
        for part in std::mem::take(&mut message.parts) {
            match part {
                RequestPart::Text {
                    text: value,
                    phase,
                    signature,
                } => {
                    if message.role == RequestRole::Assistant {
                        text.push(RequestPart::Text {
                            text: value,
                            phase,
                            signature,
                        });
                        continue;
                    }
                    out.push(RequestPart::Text {
                        text: value,
                        phase,
                        signature,
                    });
                }
                RequestPart::ToolCall(mut call) => {
                    if let Some(record) = by_replacement.get(call.id.as_str()) {
                        if position != record.before_call
                            || !round.is_empty() && round != record.round
                        {
                            return Err(RequestConversionError::CarryState);
                        }
                        round.clone_from(&record.round);
                        if !record.sealed && !record.items.is_empty() {
                            // The summaries remain representable, but this
                            // target can never receive the sealed ciphertext.
                            losses.add(RequestLoss::ThinkingSignature, 1);
                        }
                        for item in &record.items {
                            out.push(RequestPart::Thinking(ThinkingPart {
                                text: item.summary.clone(),
                                id: item.id.clone(),
                                signature: String::new(),
                                opaque: if record.sealed {
                                    item.ciphertext.clone()
                                } else {
                                    String::new()
                                },
                                origin: Some(Protocol::OpenAiResponses),
                            }));
                        }
                        if record.has_text && Some(position) == text_position {
                            for part in &mut text {
                                if let RequestPart::Text { phase, .. } = part {
                                    *phase = record.phase.clone();
                                }
                            }
                        }
                        // A foreign record keeps the client's replacement ID.
                        if record.sealed {
                            call.id = record.original.clone();
                        }
                        restored += 1;
                        if text_position.is_none() || Some(position) == text_position {
                            out.append(&mut text);
                        }
                        position += 1;
                        out.push(RequestPart::ToolCall(call));
                        continue;
                    }
                    if text_position.is_none() || Some(position) == text_position {
                        out.append(&mut text);
                    }
                    position += 1;
                    out.push(RequestPart::ToolCall(call));
                }
                RequestPart::ToolResult(mut result) => {
                    if let Some(record) = by_replacement.get(result.call_id.as_str()) {
                        // A foreign record keeps the client's replacement ID;
                        // only its issuer may receive the original call ID.
                        if record.sealed {
                            result.call_id = record.original.clone();
                        }
                    }
                    out.push(RequestPart::ToolResult(result));
                }
                other => out.push(other),
            }
        }
        out.append(&mut text);
        message.parts = out;
    }
    if restored != records.len() {
        return Err(RequestConversionError::CarryState);
    }
    Ok(())
}

struct LimitedOutput<'a> {
    out: Vec<u8>,
    limit: usize,
    exceeded: bool,
    numbers: &'a RequestNumbers,
}

impl<'a> LimitedOutput<'a> {
    fn new(limit: usize, hint: usize, numbers: &'a RequestNumbers) -> Self {
        Self {
            out: Vec::with_capacity(hint.min(limit)),
            limit,
            exceeded: false,
            numbers,
        }
    }

    fn push(&mut self, byte: u8) {
        self.extend_from_slice(&[byte]);
    }

    fn extend_from_slice(&mut self, bytes: &[u8]) {
        // Continue semantic validation after overflow, but never grow the buffer.
        if self.exceeded || bytes.len() > self.limit - self.out.len() {
            self.exceeded = true;
        } else {
            let needed = self.out.len() + bytes.len();
            if needed > self.out.capacity() {
                let capacity = self
                    .out
                    .capacity()
                    .saturating_mul(2)
                    .max(needed)
                    .min(self.limit);
                self.out.reserve_exact(capacity - self.out.len());
            }
            self.out.extend_from_slice(bytes);
        }
    }

    fn finish(self) -> Result<Vec<u8>, RequestConversionError> {
        if self.exceeded {
            Err(RequestConversionError::TooLarge)
        } else {
            Ok(self.out)
        }
    }
}

impl std::io::Write for LimitedOutput<'_> {
    fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
        self.extend_from_slice(bytes);
        Ok(bytes.len())
    }

    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

fn serialize_bounded(
    value: &Value,
    limit: usize,
    numbers: &RequestNumbers,
) -> Result<Vec<u8>, RequestConversionError> {
    let mut writer = LimitedOutput::new(limit, json_size_hint(value).saturating_add(4096), numbers);
    write_request_value(&mut writer, value, numbers)
        .map_err(|_| RequestConversionError::InvalidBody)?;
    writer.finish()
}

/// Number of top-level OpenAI hint members the target drops. These are
/// observational losses, not failures, even in strict mode.
fn hint_loss_count(target: Protocol, ir: &RequestIr) -> usize {
    let mut count = 0usize;
    match target {
        Protocol::AnthropicMessages | Protocol::Gemini | Protocol::Ollama => {
            count += usize::from(ir.verbosity.is_some());
            count += usize::from(ir.prompt_cache_key.is_some());
            count += usize::from(ir.safety_identifier.is_some());
            count += usize::from(ir.user.is_some());
            count += usize::from(ir.metadata.is_some());
            count += usize::from(ir.service_tier.is_some());
            count += usize::from(ir.store.is_some());
            count += usize::from(ir.include_encrypted);
            count += usize::from(ir.client_metadata.is_some());
            count += usize::from(ir.reasoning_summary.is_some());
        }
        Protocol::OpenAiChat => {
            count += usize::from(ir.reasoning_summary.is_some());
            count += usize::from(ir.include_encrypted);
            count += usize::from(ir.client_metadata.is_some());
        }
        Protocol::OpenAiResponses => {}
    }
    count += ir
        .tools
        .iter()
        .filter(|tool| tool.custom && tool.custom_format)
        .count();
    count
}

// ---------------------------------------------------------------------------
// Borrowed one-shot conversion
//
// The gateway's selected request path reaches `convert_request` with the body
// already indexed by one `RequestSnapshot`. For the common directed pairs
// below, this section forwards the exact spans of text, tool results and tool
// schemas into a pre-sized output buffer. Stringified Messages tool inputs are
// canonicalized through the exact-number decoder so the embedded string keeps
// the general encoder's key order, escaping and number tokens. The shared IR
// and its owned strings are skipped entirely. Every shape outside the
// carefully checked subset returns `None`, so the general decoder remains the
// single authority for every refusal and for every less common representation.

#[derive(Clone, Copy, PartialEq, Eq)]
enum RawField<'a> {
    Missing,
    Null,
    String(&'a str),
    Array(&'a str),
    Object(&'a str),
    Other,
}

impl<'a> RawField<'a> {
    fn parse(raw: Option<&'a str>) -> Self {
        match raw {
            None => Self::Missing,
            Some("null") => Self::Null,
            Some(raw) if raw.starts_with('"') => Self::String(raw),
            Some(raw) if raw.starts_with('[') => Self::Array(raw),
            Some(raw) if raw.starts_with('{') => Self::Object(raw),
            Some(_) => Self::Other,
        }
    }

    fn present(self) -> bool {
        !matches!(self, Self::Missing)
    }
}

/// Bounds-safe scanner for one already-validated JSON value. It never decodes
/// a string: the returned spans stay borrowed from the admitted body.
struct RawJsonCursor<'a> {
    rest: &'a str,
}

// Skip whole words of plain text; escape, quote and control handling stays in
// the scalar parser. Borrow can cause false positives, not missed bytes.
fn json_plain_prefix(bytes: &[u8]) -> usize {
    const ONE: u64 = 0x0101_0101_0101_0101;
    const HIGH: u64 = ONE * 128;
    let mut prefix = 0;
    for chunk in bytes.chunks_exact(8) {
        let word = u64::from_le_bytes(chunk.try_into().expect("eight-byte chunk"));
        let quotes = word ^ (ONE * u64::from(b'"'));
        let escapes = word ^ (ONE * u64::from(b'\\'));
        let special = (quotes.wrapping_sub(ONE) & !quotes)
            | (escapes.wrapping_sub(ONE) & !escapes)
            | (word.wrapping_sub(ONE * 32) & !word);
        if special & HIGH != 0 {
            break;
        }
        prefix += 8;
    }
    prefix
}

impl<'a> RawJsonCursor<'a> {
    fn new(raw: &'a str) -> Self {
        Self { rest: raw }
    }

    fn skip_space(&mut self) {
        let bytes = self.rest.as_bytes();
        let mut index = 0;
        while index < bytes.len() && matches!(bytes[index], b' ' | b'\t' | b'\r' | b'\n') {
            index += 1;
        }
        self.rest = &self.rest[index..];
    }

    fn peek(&self) -> Option<u8> {
        self.rest.as_bytes().first().copied()
    }

    fn eat(&mut self, byte: u8) -> bool {
        if self.peek() == Some(byte) {
            self.rest = &self.rest[1..];
            true
        } else {
            false
        }
    }

    fn expect(&mut self, byte: u8) -> Option<()> {
        self.eat(byte).then_some(())
    }

    fn at_end(&mut self) -> bool {
        self.skip_space();
        self.rest.is_empty()
    }

    fn take_string(&mut self) -> Option<&'a str> {
        self.skip_space();
        if self.peek() != Some(b'"') {
            return None;
        }
        let start = self.rest;
        let bytes = start.as_bytes();
        let mut index = 1;
        while index < bytes.len() {
            index += json_plain_prefix(&bytes[index..]);
            let &byte = bytes.get(index)?;
            index += 1;
            match byte {
                b'"' => {
                    self.rest = &start[index..];
                    return Some(&start[..index]);
                }
                b'\\' => match bytes.get(index)? {
                    b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => index += 1,
                    b'u' if bytes
                        .get(index + 1..index + 5)
                        .is_some_and(|hex| hex.iter().all(u8::is_ascii_hexdigit)) =>
                    {
                        index += 5
                    }
                    _ => return None,
                },
                0..=0x1f => return None,
                _ => {}
            }
        }
        None
    }

    fn parse_value(&mut self) -> Option<&'a str> {
        self.skip_space();
        let start = self.rest;
        self.skip_value()?;
        Some(&start[..start.len() - self.rest.len()])
    }

    fn skip_value(&mut self) -> Option<()> {
        self.skip_space();
        match self.peek()? {
            b'{' => self.skip_container(b'}'),
            b'[' => self.skip_container(b']'),
            b'"' => {
                self.take_string()?;
                Some(())
            }
            b't' => self.skip_word("true"),
            b'f' => self.skip_word("false"),
            b'n' => self.skip_word("null"),
            b'-' | b'0'..=b'9' => self.skip_number(),
            _ => None,
        }
    }

    fn skip_container(&mut self, end: u8) -> Option<()> {
        self.expect(if end == b'}' { b'{' } else { b'[' })?;
        self.skip_space();
        if self.eat(end) {
            return Some(());
        }
        loop {
            self.skip_space();
            if end == b'}' {
                self.take_string()?;
                self.skip_space();
                self.expect(b':')?;
            }
            self.skip_value()?;
            self.skip_space();
            if self.eat(b',') {
                continue;
            }
            self.expect(end)?;
            return Some(());
        }
    }

    fn skip_word(&mut self, word: &str) -> Option<()> {
        self.rest = self.rest.strip_prefix(word)?;
        Some(())
    }

    fn skip_number(&mut self) -> Option<()> {
        self.eat(b'-');
        if !self.eat(b'0') {
            self.skip_digits()?;
        }
        if self.eat(b'.') {
            self.skip_digits()?;
        }
        if self.eat(b'e') || self.eat(b'E') {
            if !self.eat(b'+') {
                self.eat(b'-');
            }
            self.skip_digits()?;
        }
        Some(())
    }

    fn skip_digits(&mut self) -> Option<()> {
        let end = self.rest.bytes().take_while(u8::is_ascii_digit).count();
        if end == 0 {
            return None;
        }
        self.rest = &self.rest[end..];
        Some(())
    }
}

const INLINE_OBJECT_MEMBERS: usize = 16;

fn for_each_member<'a>(
    raw: &'a str,
    mut member: impl FnMut(&'a str, &'a str) -> Option<()>,
) -> Option<()> {
    let mut cursor = RawJsonCursor::new(raw);
    let mut seen = [""; INLINE_OBJECT_MEMBERS];
    let mut count = 0usize;
    cursor.skip_space();
    cursor.expect(b'{')?;
    cursor.skip_space();
    if cursor.eat(b'}') {
        return cursor.at_end().then_some(());
    }
    loop {
        cursor.skip_space();
        let key = cursor.take_string()?;
        // An escaped key has to be decoded before comparison. The common agent
        // shape has no escaped member names, and the general decoder owns the
        // rarer form.
        if key.contains('\\') || seen[..count].contains(&key) {
            return None;
        }
        if count == INLINE_OBJECT_MEMBERS {
            return None;
        }
        seen[count] = key;
        count += 1;
        cursor.skip_space();
        cursor.expect(b':')?;
        let value = cursor.parse_value()?;
        member(key, value)?;
        cursor.skip_space();
        if cursor.eat(b',') {
            continue;
        }
        cursor.expect(b'}')?;
        break;
    }
    cursor.at_end().then_some(())
}

fn for_each_element<'a>(
    raw: &'a str,
    mut element: impl FnMut(&'a str) -> Option<()>,
) -> Option<()> {
    let mut cursor = RawJsonCursor::new(raw);
    cursor.skip_space();
    cursor.expect(b'[')?;
    cursor.skip_space();
    if cursor.eat(b']') {
        return cursor.at_end().then_some(());
    }
    loop {
        let value = cursor.parse_value()?;
        element(value)?;
        cursor.skip_space();
        if cursor.eat(b',') {
            continue;
        }
        cursor.expect(b']')?;
        break;
    }
    cursor.at_end().then_some(())
}

fn hex_digit(byte: u8) -> Option<u16> {
    match byte {
        b'0'..=b'9' => Some(u16::from(byte - b'0')),
        b'a'..=b'f' => Some(u16::from(byte - b'a') + 10),
        b'A'..=b'F' => Some(u16::from(byte - b'A') + 10),
        _ => None,
    }
}

fn hex4(bytes: &[u8], start: usize, end: usize) -> Option<u16> {
    let digits = bytes.get(start..start + 4)?;
    if start + 4 > end {
        return None;
    }
    let mut value = 0u16;
    for &digit in digits {
        value = value.checked_mul(16)?.checked_add(hex_digit(digit)?)?;
    }
    Some(value)
}

/// Whether a raw string literal decodes to a valid Rust/JSON string. The
/// selected index validates escape syntax but leaves surrogate pairing to the
/// codec; forwarding an unpaired surrogate would emit a value the general
/// decoder refuses, so the borrowed path falls back for it.
fn json_string_literal_valid(raw: &str) -> bool {
    let bytes = raw.as_bytes();
    let Some(end) = bytes.len().checked_sub(1) else {
        return false;
    };
    if bytes.first() != Some(&b'"') || bytes.get(end) != Some(&b'"') {
        return false;
    }
    let mut index = 1;
    while index < end {
        index += json_plain_prefix(&bytes[index..end]);
        if index == end {
            break;
        }
        match bytes[index] {
            b'\\' => {
                index += 1;
                if index >= end {
                    return false;
                }
                match bytes[index] {
                    b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => index += 1,
                    b'u' => {
                        let Some(code) = hex4(bytes, index + 1, end) else {
                            return false;
                        };
                        index += 5;
                        if (0xd800..=0xdbff).contains(&code) {
                            if index + 1 >= end || bytes[index] != b'\\' || bytes[index + 1] != b'u'
                            {
                                return false;
                            }
                            let Some(low) = hex4(bytes, index + 2, end) else {
                                return false;
                            };
                            if !(0xdc00..=0xdfff).contains(&low) {
                                return false;
                            }
                            index += 6;
                        } else if (0xdc00..=0xdfff).contains(&code) {
                            return false;
                        }
                    }
                    _ => return false,
                }
            }
            0..=0x1f => return false,
            _ => index += 1,
        }
    }
    index == end
}

/// Whether one validated raw JSON string literal decodes to a long ordinary
/// Messages tool name that needs shortening. The scan keeps the common
/// unescaped path allocation-free and never slices a UTF-8 code point.
fn raw_plain_tool_name_needs_alias(raw: &str) -> bool {
    let bytes = raw.as_bytes();
    if bytes.len() < 2 || bytes[0] != b'"' || bytes[bytes.len() - 1] != b'"' {
        return false;
    }
    let end = bytes.len() - 1;
    let mut index = 1usize;
    let mut count = 0usize;
    while index < end {
        let byte = bytes[index];
        if byte == b'\\' {
            let Some(&escaped) = bytes.get(index + 1) else {
                return false;
            };
            index += 2;
            match escaped {
                b'u' => {
                    let Some(code) = hex4(bytes, index, end) else {
                        return false;
                    };
                    index += 4;
                    if code > 0x7f || !valid_plain_name_byte(code as u8) {
                        return false;
                    }
                }
                _ => return false,
            }
        } else {
            if !valid_plain_name_byte(byte) {
                return false;
            }
            index += 1;
        }
        count += 1;
        if count > 128 {
            return false;
        }
    }
    (65..=128).contains(&count)
}

fn valid_plain_name_byte(byte: u8) -> bool {
    byte.is_ascii_alphanumeric() || byte == b'_' || byte == b'-'
}

fn simple_string_value(raw: &str) -> Option<&str> {
    let bytes = raw.as_bytes();
    if bytes.len() < 2 || bytes[0] != b'"' || bytes[bytes.len() - 1] != b'"' {
        return None;
    }
    let inner = &raw[1..raw.len() - 1];
    (!inner.contains('\\')).then_some(inner)
}

/// Validate the string values anywhere inside one raw JSON value. Numeric,
/// boolean and null tokens are already bounded by the selected index; this
/// only catches unpaired surrogate escapes before their bytes are forwarded.
fn validate_json_strings(raw: &str) -> bool {
    let mut cursor = RawJsonCursor::new(raw);
    if validate_json_strings_value(&mut cursor).is_none() {
        return false;
    }
    cursor.at_end()
}

fn validate_json_strings_value(cursor: &mut RawJsonCursor<'_>) -> Option<()> {
    cursor.skip_space();
    match cursor.peek()? {
        b'{' => {
            cursor.eat(b'{');
            cursor.skip_space();
            if cursor.eat(b'}') {
                return Some(());
            }
            let mut seen = [""; INLINE_OBJECT_MEMBERS];
            let mut count = 0usize;
            loop {
                cursor.skip_space();
                let key = cursor.take_string()?;
                if !json_string_literal_valid(key)
                    || key.contains('\\')
                    || seen[..count].contains(&key)
                    || count == INLINE_OBJECT_MEMBERS
                {
                    return None;
                }
                seen[count] = key;
                count += 1;
                cursor.skip_space();
                cursor.expect(b':')?;
                validate_json_strings_value(cursor)?;
                cursor.skip_space();
                if cursor.eat(b',') {
                    continue;
                }
                cursor.expect(b'}')?;
                return Some(());
            }
        }
        b'[' => {
            cursor.eat(b'[');
            cursor.skip_space();
            if cursor.eat(b']') {
                return Some(());
            }
            loop {
                validate_json_strings_value(cursor)?;
                cursor.skip_space();
                if cursor.eat(b',') {
                    continue;
                }
                cursor.expect(b']')?;
                return Some(());
            }
        }
        b'"' => {
            let raw = cursor.take_string()?;
            json_string_literal_valid(raw).then_some(())
        }
        b'-' | b'0'..=b'9' => {
            let raw = cursor.parse_value()?;
            // Match the canonical decoder's number range: a token that
            // serde_json cannot represent (for example `1e999`) is a source
            // invalid body, not a value to pass through unchanged.
            serde_json::from_str::<Value>(raw).ok().map(|_| ())
        }
        _ => cursor.skip_value(),
    }
}

fn raw_i64(raw: Option<&str>) -> Result<Option<i64>, ()> {
    match raw {
        None | Some("null") => Ok(None),
        // `-0` is valid JSON but the canonical decoder reads it as a float
        // value, not an integer. Keep that source-admission behavior instead
        // of accepting it through the exact-number borrowing path.
        Some("-0") => Err(()),
        Some(raw) => raw.parse::<i64>().map(Some).map_err(|_| ()),
    }
}

fn raw_number(raw: Option<&str>) -> Result<Option<&str>, ()> {
    match raw {
        None | Some("null") => Ok(None),
        Some(raw)
            if raw
                .as_bytes()
                .first()
                .is_some_and(|byte| *byte == b'-' || byte.is_ascii_digit()) =>
        {
            let value: Value = serde_json::from_str(raw).map_err(|_| ())?;
            if value.is_number() {
                Ok(Some(raw))
            } else {
                Err(())
            }
        }
        Some(_) => Err(()),
    }
}

fn raw_bool(raw: &str) -> Option<bool> {
    match raw {
        "true" => Some(true),
        "false" => Some(false),
        _ => None,
    }
}

/// Preallocate the output to the admitted input size, then grow with a small
/// headroom instead of doubling. A slightly larger target therefore needs one
/// reservation, and the cumulative positive growth stays near the final size.
struct RawOutput {
    out: Vec<u8>,
    hint: usize,
    limit: usize,
    exceeded: bool,
}

impl RawOutput {
    fn new(input_len: usize, limit: usize) -> Self {
        Self {
            out: Vec::new(),
            hint: input_len.min(limit),
            limit,
            exceeded: false,
        }
    }

    fn finish(self) -> Option<Vec<u8>> {
        (!self.exceeded).then_some(self.out)
    }
}

impl std::io::Write for RawOutput {
    fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
        if self.exceeded || bytes.len() > self.limit - self.out.len() {
            self.exceeded = true;
            return Ok(bytes.len());
        }
        let needed = self.out.len() + bytes.len();
        if needed > self.out.capacity() {
            // Grow with headroom so a slightly larger target needs one exact
            // reservation instead of a reallocation per small write. The cap
            // still bounds both growth and a runaway output.
            let initial = self.out.capacity() == 0 && needed <= self.hint;
            let reserve_to = if initial {
                self.hint
            } else {
                let headroom = (self.out.capacity() / 16).max(4096);
                needed.max(self.out.capacity() + headroom).min(self.limit)
            };
            self.out.reserve_exact(reserve_to - self.out.len());
        }
        self.out.extend_from_slice(bytes);
        Ok(bytes.len())
    }

    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

/// Frozen target policy for a direct request writer. It carries only the
/// fields the borrowed writers need; the canonical converter still receives the
/// full public option record.
#[derive(Clone, Copy)]
struct TargetPolicy<'a> {
    model: &'a str,
    stream: bool,
    body_stream: bool,
    max_tokens_override: Option<i64>,
    default_max_tokens: Option<i64>,
    intent: Option<&'a RequestReasoning>,
    allow_max_effort: bool,
    chat_reasoning_field: &'a str,
    output_limit: Option<i64>,
    overrides: Option<&'a BodyOverrides>,
    removed: &'a [&'a str],
    hard_cap: usize,
    /// The public path resolves the exact target output limit after the source
    /// shape is known and stores `Some(value)` so validation and output cannot
    /// disagree. The legacy one-shot API leaves this `None` and keeps each
    /// writer's historical resolution.
    resolved_max_tokens: Option<Option<i64>>,
}

impl<'a> TargetPolicy<'a> {
    fn from_request_options<'b>(options: &'a RequestOptions<'b>) -> Self
    where
        'b: 'a,
    {
        Self {
            model: options.model,
            stream: options.stream,
            body_stream: options.body_stream,
            max_tokens_override: options.max_tokens_override,
            default_max_tokens: options.default_max_tokens,
            intent: options.intent.as_ref(),
            allow_max_effort: options.allow_max_effort,
            chat_reasoning_field: options.chat_reasoning_field,
            output_limit: options.output_limit,
            overrides: None,
            removed: &[],
            hard_cap: options.hard_cap,
            resolved_max_tokens: None,
        }
    }

    fn override_raw(&self, key: &str) -> Option<&'a str> {
        self.overrides.and_then(|overrides| overrides.get(key))
    }

    fn override_default_raw(&self, key: &str) -> Option<&'a str> {
        self.overrides
            .and_then(|overrides| overrides.get_default(key))
    }

    fn is_removed(&self, key: &str) -> bool {
        self.removed.contains(&key)
    }

    fn default_if_missing(&self, key: &str, generated: bool) -> Option<&'a str> {
        if generated || self.is_removed(key) || self.override_raw(key).is_some() {
            return None;
        }
        self.override_default_raw(key)
    }
}

/// Freeze the exact output limit a target will emit from the typed, default,
/// removal and raw override layers. The public path calls this once after the
/// source shape is known and stores the result in `TargetPolicy`, so the same
/// number drives validation and the final field. A raw override wins over the
/// typed/source value and the removal; a typed `max_tokens_override` wins over
/// the source; the typed default supplies a missing Messages limit before a
/// raw default does.
///
/// `Ok(None)` means the public path does not need to replace the writer's
/// legacy resolution (a raw non-integer Chat/Responses override is forwarded
/// as before). `Ok(Some(None))` means the target will not emit a limit.
fn resolve_target_max_tokens(
    target: Protocol,
    source: Option<i64>,
    policy: &TargetPolicy<'_>,
) -> Result<Option<Option<i64>>, RequestConversionError> {
    let key = match target {
        Protocol::OpenAiChat | Protocol::AnthropicMessages => "max_tokens",
        Protocol::OpenAiResponses => "max_output_tokens",
        _ => return Ok(None),
    };
    if target == Protocol::OpenAiChat {
        // The merge can emit either or both Chat spellings. Even an alias
        // added by a default must obey the cap when it reaches the wire.
        let alias = "max_completion_tokens";
        if let Some(raw) = policy
            .override_raw(alias)
            .or_else(|| policy.default_if_missing(alias, false))
        {
            validate_raw_target_max(raw, policy.output_limit, false)?;
        }
    }
    let base = policy.max_tokens_override.or(source).or_else(|| {
        (target == Protocol::AnthropicMessages)
            .then_some(policy.default_max_tokens)
            .flatten()
    });
    let raw = policy.override_raw(key);
    if raw.is_none() && policy.is_removed(key) {
        return match target {
            // The canonical finalizer removes the member and then cannot read
            // the positive Messages limit it requires.
            Protocol::AnthropicMessages => Err(RequestConversionError::InvalidBody),
            _ => Ok(Some(None)),
        };
    }
    if let Some(raw) = raw.or_else(|| policy.default_if_missing(key, base.is_some())) {
        return Ok(validate_raw_target_max(
            raw,
            policy.output_limit,
            target == Protocol::AnthropicMessages,
        )?
        .map(Some));
    }
    if target == Protocol::AnthropicMessages && base.is_none() {
        return Err(RequestConversionError::MissingMaxTokens);
    }
    validate_target_max(base, policy.output_limit)?;
    Ok(Some(base))
}

fn validate_target_max(value: Option<i64>, cap: Option<i64>) -> Result<(), RequestConversionError> {
    if value.is_some_and(|value| value < 1 || cap.is_some_and(|cap| value > cap)) {
        return Err(RequestConversionError::MissingMaxTokens);
    }
    Ok(())
}

fn validate_raw_target_max(
    raw: &str,
    cap: Option<i64>,
    required: bool,
) -> Result<Option<i64>, RequestConversionError> {
    let raw = raw.trim();
    if let Ok(Some(value)) = raw_i64(Some(raw)) {
        validate_target_max(Some(value), cap)?;
        return Ok(Some(value));
    }
    if required || cap.is_some() {
        return Err(RequestConversionError::InvalidBody);
    }
    // Keep the existing opaque raw-overlay contract for optional, uncapped
    // OpenAI controls. A cap cannot be enforced on such a spelling.
    Ok(None)
}

/// Freeze the stream and output-limit policy for one public direct plan. The
/// stream check keeps the canonical order: a changed stream is refused before
/// any output-limit category.
fn apply_target_policy(
    target: Protocol,
    source: Option<i64>,
    policy: &mut TargetPolicy<'_>,
) -> Result<(), RequestConversionError> {
    if policy.body_stream != policy.stream {
        return Err(RequestConversionError::StreamChanged);
    }
    policy.resolved_max_tokens = resolve_target_max_tokens(target, source, policy)?;
    Ok(())
}

/// Top-level keys a Chat writer may emit. It bounds the "already written"
/// bitmap so an override for an absent field is appended exactly once.
const CHAT_TARGET_KEYS: &[&str] = &[
    "model",
    "messages",
    "tools",
    "tool_choice",
    "parallel_tool_calls",
    "max_tokens",
    "temperature",
    "top_p",
    "top_k",
    "stop",
    "seed",
    "presence_penalty",
    "frequency_penalty",
    "response_format",
    "reasoning_effort",
    "thinking",
    "verbosity",
    "prompt_cache_key",
    "safety_identifier",
    "user",
    "metadata",
    "service_tier",
    "store",
    "stream",
    "stream_options",
];

const MESSAGES_TARGET_KEYS: &[&str] = &[
    "model",
    "system",
    "messages",
    "tools",
    "tool_choice",
    "max_tokens",
    "thinking",
    "output_config",
    "temperature",
    "top_p",
    "top_k",
    "stop_sequences",
    "stream",
];

const RESPONSES_TARGET_KEYS: &[&str] = &[
    "model",
    "instructions",
    "input",
    "tools",
    "tool_choice",
    "parallel_tool_calls",
    "max_output_tokens",
    "temperature",
    "top_p",
    "reasoning",
    "text",
    "prompt_cache_key",
    "safety_identifier",
    "user",
    "metadata",
    "client_metadata",
    "service_tier",
    "include",
    "stream",
    "store",
];

/// Policy-aware top-level writer shared by the borrowed request lanes.
///
/// A generated field is written unless `removed` names it; a raw override
/// wins over both, and the structural model/stream fields are always the
/// frozen policy values. Defaults use the same known-field list as
/// `finalize_body`, so a borrowed writer and the canonical value path agree.
struct TargetWriter<'a, 'p, W: std::io::Write> {
    out: &'a mut W,
    first: bool,
    policy: &'a TargetPolicy<'p>,
    keys: &'static [&'static str],
    written: u64,
}

impl<'a, 'p, W: std::io::Write> TargetWriter<'a, 'p, W> {
    fn new(out: &'a mut W, policy: &'a TargetPolicy<'p>, keys: &'static [&'static str]) -> Self {
        debug_assert!(keys.len() <= 64, "the written bitmap is 64 keys wide");
        Self {
            out,
            first: true,
            policy,
            keys,
            written: 0,
        }
    }

    fn mark(&mut self, key: &str) {
        if let Some(index) = self.keys.iter().position(|candidate| *candidate == key) {
            self.written |= 1u64 << index;
        }
    }

    fn was_written(&self, key: &str) -> bool {
        self.keys
            .iter()
            .position(|candidate| *candidate == key)
            .is_some_and(|index| self.written & (1u64 << index) != 0)
    }

    /// Write one generated field, unless an override replaces it or a removal
    /// drops it. The override always wins over the removal.
    fn generated(
        &mut self,
        key: &'static str,
        write: impl FnOnce(&mut W) -> Option<()>,
    ) -> Option<()> {
        self.mark(key);
        if let Some(raw) = self.policy.override_raw(key) {
            write_key(self.out, &mut self.first, key)?;
            self.out.write_all(raw.as_bytes()).ok()?;
            return Some(());
        }
        if self.policy.is_removed(key) {
            return Some(());
        }
        write_key(self.out, &mut self.first, key)?;
        write(self.out)
    }

    fn generated_raw(&mut self, key: &'static str, raw: &str) -> Option<()> {
        self.generated(key, |out| out.write_all(raw.as_bytes()).ok())
    }

    /// Write a structural field. `model` and `stream` are owned by the frozen
    /// policy and cannot be replaced or removed.
    fn required(
        &mut self,
        key: &'static str,
        write: impl FnOnce(&mut W) -> Option<()>,
    ) -> Option<()> {
        self.mark(key);
        write_key(self.out, &mut self.first, key)?;
        write(self.out)
    }

    /// Write a field whose override has already been merged into the generated
    /// bytes. Removals still suppress it when no override exists.
    fn merged(
        &mut self,
        key: &'static str,
        write: impl FnOnce(&mut W) -> Option<()>,
    ) -> Option<()> {
        self.mark(key);
        if self.policy.is_removed(key) && self.policy.override_raw(key).is_none() {
            return Some(());
        }
        write_key(self.out, &mut self.first, key)?;
        write(self.out)
    }

    /// Prevent an override/default for a field the target normalization would
    /// remove. The key is marked as handled without emitting it.
    fn suppress(&mut self, key: &'static str) {
        self.mark(key);
    }

    fn write_max(&mut self, key: &'static str, legacy: Option<i64>) -> Option<()> {
        match self.policy.resolved_max_tokens {
            Some(Some(value)) => self.merged(key, |out| write_i64(out, value)),
            Some(None) => {
                self.suppress(key);
                Some(())
            }
            None => match legacy {
                Some(value) => self.generated(key, |out| write_i64(out, value)),
                None => Some(()),
            },
        }
    }

    fn finish(&mut self) -> Option<()> {
        let Some(overrides) = self.policy.overrides else {
            return Some(());
        };
        for (key, raw) in overrides.iter() {
            if key == "model" || key == "stream" || self.was_written(key) {
                continue;
            }
            write_key(self.out, &mut self.first, key)?;
            self.out.write_all(raw.as_bytes()).ok()?;
        }
        for &key in DEFAULT_FIELDS {
            if key == "model" || key == "stream" {
                continue;
            }
            let Some(raw) = self.policy.default_if_missing(key, self.was_written(key)) else {
                continue;
            };
            write_key(self.out, &mut self.first, key)?;
            self.out.write_all(raw.as_bytes()).ok()?;
        }
        Some(())
    }
}

fn write_json_string<W: std::io::Write>(out: &mut W, value: &str) -> Option<()> {
    serde_json::to_writer(out, value).ok()
}

fn write_key<W: std::io::Write>(out: &mut W, first: &mut bool, key: &str) -> Option<()> {
    if !*first {
        out.write_all(b",").ok()?;
    }
    *first = false;
    write_json_string(out, key)?;
    out.write_all(b":").ok()?;
    Some(())
}

fn write_i64<W: std::io::Write>(out: &mut W, value: i64) -> Option<()> {
    write!(out, "{value}").ok()
}

fn write_bool<W: std::io::Write>(out: &mut W, value: bool) -> Option<()> {
    out.write_all(if value { b"true" } else { b"false" }).ok()
}

/// One validated image source, kept as borrowed wire spans. The admitted body
/// already proved the data URL/media-type pairing, so projection and every
/// target writer reuse these spans instead of scanning and validating the raw
/// part again.
#[derive(Clone, Copy)]
struct OpenAiImagePart<'a> {
    media_type: &'a str,
    data: &'a str,
    url: &'a str,
    detail: &'a str,
}

/// One validated user document. `data` is the bare base64 payload for a data
/// URL (or the bare PDF reference admitted from Chat) and `url` is an HTTPS
/// reference. Chat/Responses differ in which source form they admit; both
/// keep the exact admitted spans here.
#[derive(Clone, Copy)]
struct OpenAiDocumentPart<'a> {
    media_type: &'a str,
    data: &'a str,
    url: &'a str,
    filename: &'a str,
    detail: &'a str,
}

#[derive(Clone, Copy)]
enum OpenAiUserPart<'a> {
    Text(&'a str),
    Image(OpenAiImagePart<'a>),
    Document(OpenAiDocumentPart<'a>),
}

fn parse_openai_image<'a>(reference: &'a str, detail: &'a str) -> Option<OpenAiImagePart<'a>> {
    media::validate_cross_image_wire_source(reference, detail).ok()?;
    if let Some(rest) = reference.strip_prefix("data:") {
        let (media_type, data) = rest.split_once(";base64,")?;
        let media_type = media::canonical_image_media_type(media_type, data).ok()?;
        Some(OpenAiImagePart {
            media_type,
            data,
            url: "",
            detail,
        })
    } else {
        Some(OpenAiImagePart {
            media_type: "",
            data: "",
            url: reference,
            detail,
        })
    }
}

fn parse_openai_document<'a>(
    reference: &'a str,
    filename: &'a str,
    detail: &'a str,
    allow_bare: bool,
) -> Option<OpenAiDocumentPart<'a>> {
    media::validate_document_wire_data(reference, filename, detail, allow_bare).ok()?;
    if let Some(rest) = reference.strip_prefix("data:") {
        let (media_type, data) = rest.split_once(";base64,")?;
        Some(OpenAiDocumentPart {
            media_type,
            data,
            url: "",
            filename,
            detail,
        })
    } else if allow_bare {
        Some(OpenAiDocumentPart {
            media_type: DOCUMENT_PDF,
            data: reference,
            url: "",
            filename,
            detail,
        })
    } else {
        None
    }
}

fn parse_openai_document_url<'a>(
    url: &'a str,
    filename: &'a str,
    detail: &'a str,
) -> Option<OpenAiDocumentPart<'a>> {
    media::validate_document_values("", "", url, filename, "", "", detail, None).ok()?;
    Some(OpenAiDocumentPart {
        media_type: "",
        data: "",
        url,
        filename,
        detail,
    })
}

fn parse_openai_user_part(raw: &str, responses: bool) -> Option<OpenAiUserPart<'_>> {
    let (mut kind, mut value, mut detail, mut annotations) = (None, None, None, None);
    let (mut file, mut file_data, mut file_url, mut filename) = (None, None, None, None);
    for_each_member(raw, |key, raw| {
        match key {
            "\"type\"" => kind = Some(simple_string_value(raw)?),
            "\"image_url\"" if value.is_none() => value = Some(("image", raw)),
            "\"text\"" if value.is_none() => value = Some(("text", raw)),
            "\"refusal\"" if value.is_none() => value = Some(("refusal", raw)),
            "\"file\"" if !responses && file.is_none() => file = Some(raw),
            "\"file_data\"" if responses && file_data.is_none() => file_data = Some(raw),
            "\"file_url\"" if responses && file_url.is_none() => file_url = Some(raw),
            "\"filename\"" if responses => filename = Some(raw),
            "\"detail\"" => detail = Some(raw),
            "\"annotations\"" if responses => annotations = Some(raw),
            _ => return None,
        }
        Some(())
    })?;
    let kind = kind?;
    if !responses && kind == "file" {
        if value.is_some() || annotations.is_some() || file_data.is_some() || file_url.is_some() {
            return None;
        }
        let mut data = None;
        let mut name = None;
        for_each_member(file?, |key, raw| {
            match key {
                "\"file_data\"" => data = Some(raw),
                "\"filename\"" => name = Some(raw),
                _ => return None,
            }
            Some(())
        })?;
        let reference = simple_string_value(data?)?;
        let filename = match name {
            Some(raw) => simple_string_value(raw)?,
            None => "",
        };
        let document = parse_openai_document(reference, filename, "", true)?;
        if document.media_type != media::DOCUMENT_PDF {
            return None;
        }
        return Some(OpenAiUserPart::Document(document));
    }
    if responses && kind == "input_file" {
        if value.is_some() || annotations.is_some() || file.is_some() {
            return None;
        }
        let filename = match filename {
            Some(raw) => simple_string_value(raw)?,
            None => "",
        };
        let detail = match detail {
            Some(raw) => simple_string_value(raw)?,
            None => "",
        };
        return match (file_data, file_url) {
            (Some(data), None) => {
                parse_openai_document(simple_string_value(data)?, filename, detail, false)
                    .map(OpenAiUserPart::Document)
            }
            (None, Some(url)) => {
                parse_openai_document_url(simple_string_value(url)?, filename, detail)
                    .map(OpenAiUserPart::Document)
            }
            _ => None,
        };
    }
    let (field, raw) = value?;
    match (responses, kind, field) {
        (false, "text", "text") => {
            (detail.is_none() && annotations.is_none() && json_string_literal_valid(raw))
                .then_some(OpenAiUserPart::Text(raw))
        }
        (false, "refusal", "refusal") if detail.is_none() && annotations.is_none() => {
            json_string_literal_valid(raw).then_some(OpenAiUserPart::Text(raw))
        }
        (true, "input_text" | "output_text", "text") => {
            if detail.is_some() {
                return None;
            }
            if let Some(annotations) = annotations {
                empty_array_raw(annotations)?;
            }
            json_string_literal_valid(raw).then_some(OpenAiUserPart::Text(raw))
        }
        // The canonical decoder accepts a Responses `text` part only with
        // `type` and `text`; any annotations member is a refusal.
        (true, "text", "text") => {
            (detail.is_none() && annotations.is_none() && json_string_literal_valid(raw))
                .then_some(OpenAiUserPart::Text(raw))
        }
        (true, "refusal", "refusal") if detail.is_none() && annotations.is_none() => {
            json_string_literal_valid(raw).then_some(OpenAiUserPart::Text(raw))
        }
        (false, "image_url", "image") => {
            let mut url = None;
            for_each_member(raw, |key, raw| {
                match key {
                    "\"url\"" => url = Some(raw),
                    "\"detail\"" => detail = Some(raw),
                    _ => return None,
                }
                Some(())
            })?;
            let reference = simple_string_value(url?)?;
            let detail = match detail {
                Some(raw) => simple_string_value(raw)?,
                None => "",
            };
            parse_openai_image(reference, detail).map(OpenAiUserPart::Image)
        }
        (true, "input_image", "image") if annotations.is_none() => {
            let reference = simple_string_value(raw)?;
            let detail = match detail {
                Some(raw) => simple_string_value(raw)?,
                None => "",
            };
            parse_openai_image(reference, detail).map(OpenAiUserPart::Image)
        }
        _ => None,
    }
}

fn write_text_part(out: &mut impl std::io::Write, raw: &str, responses: bool) -> Option<()> {
    out.write_all(if responses {
        b"{\"type\":\"input_text\",\"text\":"
    } else {
        b"{\"type\":\"text\",\"text\":"
    })
    .ok()?;
    out.write_all(raw.as_bytes()).ok()?;
    out.write_all(b"}").ok()
}

fn write_openai_user_parts(
    out: &mut impl std::io::Write,
    parts: &[OpenAiUserPart<'_>],
    source_responses: bool,
) -> Option<()> {
    let mut first = true;
    for part in parts {
        if !first {
            out.write_all(b",").ok()?;
        }
        first = false;
        match part {
            OpenAiUserPart::Text(raw) => write_text_part(out, raw, !source_responses)?,
            OpenAiUserPart::Image(image) => {
                write_openai_image(out, image, source_responses)?;
            }
            OpenAiUserPart::Document(document) => {
                write_openai_document(out, document, source_responses)?;
            }
        }
    }
    Some(())
}

fn write_openai_image(
    out: &mut impl std::io::Write,
    image: &OpenAiImagePart<'_>,
    source_responses: bool,
) -> Option<()> {
    out.write_all(if source_responses {
        b"{\"type\":\"image_url\",\"image_url\":{\"url\":"
    } else {
        b"{\"type\":\"input_image\",\"image_url\":"
    })
    .ok()?;
    out.write_all(b"\"").ok()?;
    if image.url.is_empty() {
        out.write_all(b"data:").ok()?;
        out.write_all(image.media_type.as_bytes()).ok()?;
        out.write_all(b";base64,").ok()?;
        out.write_all(image.data.as_bytes()).ok()?;
    } else {
        out.write_all(image.url.as_bytes()).ok()?;
    }
    out.write_all(b"\"").ok()?;
    if !image.detail.is_empty() {
        out.write_all(b",\"detail\":").ok()?;
        write_json_string(out, image.detail)?;
    }
    out.write_all(if source_responses { b"}}" } else { b"}" })
        .ok()
}

fn write_openai_document(
    out: &mut impl std::io::Write,
    document: &OpenAiDocumentPart<'_>,
    source_responses: bool,
) -> Option<()> {
    if source_responses {
        // Chat has no URL document and no document detail. The canonical
        // writer also keeps only filename plus the inline data URL; a
        // plain-text file becomes a text part there, so this borrowed writer
        // leaves it to the canonical path.
        if !document.url.is_empty() || !document.detail.is_empty() {
            return None;
        }
        if document.media_type != DOCUMENT_PDF {
            return None;
        }
        out.write_all(b"{\"type\":\"file\",\"file\":{\"file_data\":\"data:")
            .ok()?;
        out.write_all(document.media_type.as_bytes()).ok()?;
        out.write_all(b";base64,").ok()?;
        out.write_all(document.data.as_bytes()).ok()?;
        out.write_all(b"\",\"filename\":").ok()?;
        if document.filename.is_empty() {
            write_json_string(out, "document.pdf")?;
        } else {
            write_json_string(out, document.filename)?;
        }
        out.write_all(b"}}").ok()
    } else {
        out.write_all(b"{\"type\":\"input_file\",\"").ok()?;
        if !document.url.is_empty() {
            out.write_all(b"file_url\":").ok()?;
            write_json_string(out, document.url)?;
        } else {
            out.write_all(b"file_data\":\"data:").ok()?;
            out.write_all(document.media_type.as_bytes()).ok()?;
            out.write_all(b";base64,").ok()?;
            out.write_all(document.data.as_bytes()).ok()?;
            out.write_all(b"\"").ok()?;
        }
        if !document.filename.is_empty() {
            out.write_all(b",\"filename\":").ok()?;
            write_json_string(out, document.filename)?;
        }
        if !document.detail.is_empty() {
            out.write_all(b",\"detail\":").ok()?;
            write_json_string(out, document.detail)?;
        }
        out.write_all(b"}").ok()
    }
}

const EMPTY_SCHEMA: &[u8] = b"{\"type\":\"object\",\"properties\":{}}";

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
enum ChatMessageRole {
    System,
    User,
    Assistant,
    Tool,
}

struct ChatMessageView<'a> {
    role: ChatMessageRole,
    content: Option<&'a str>,
    content_other: bool,
    has_thinking: bool,
    /// The raw reasoning string literal, when the source carried one. The
    /// public request view exposes this span without decoding it again.
    thinking: Option<&'a str>,
    tool_calls: Option<&'a str>,
    tool_calls_present: bool,
    tool_calls_other: bool,
    tool_call_id: Option<&'a str>,
    tool_call_id_present: bool,
    tool_call_id_other: bool,
    calls: std::ops::Range<usize>,
    /// Start and length of a parsed user content array in
    /// `ChatResponsesShape::user_parts`. Two `u32`s keep the per-message
    /// struct at its previous allocation size.
    parts_start: u32,
    parts_len: u32,
}

#[derive(Clone, Copy)]
struct ChatCallView<'a> {
    id: &'a str,
    name: &'a str,
    arguments: Option<&'a str>,
}

#[derive(Clone)]
enum ToolChoiceView<'a> {
    Auto,
    None,
    Required,
    Tool(Cow<'a, str>),
}

fn raw_text_value<'a>(raw: &'a str) -> Option<Cow<'a, str>> {
    match simple_string_value(raw) {
        Some(value) => Some(Cow::Borrowed(value)),
        None => serde_json::from_str::<String>(raw).ok().map(Cow::Owned),
    }
}

fn parse_chat_tool_choice(raw: &str) -> Option<ToolChoiceView<'_>> {
    if let Some(mode) = simple_string_value(raw) {
        return match mode {
            "auto" => Some(ToolChoiceView::Auto),
            "none" => Some(ToolChoiceView::None),
            "required" => Some(ToolChoiceView::Required),
            _ => None,
        };
    }
    let mut kind = None;
    let mut function = None;
    for_each_member(raw, |key, value| {
        match key {
            "\"type\"" => kind = Some(raw_text_value(value)?),
            "\"function\"" => function = Some(value),
            _ => return None,
        }
        Some(())
    })?;
    if kind.as_deref() != Some("function") {
        return None;
    }
    let mut name = None;
    for_each_member(function?, |key, value| {
        if key != "\"name\"" {
            return None;
        }
        name = Some(raw_text_value(value)?);
        Some(())
    })?;
    Some(ToolChoiceView::Tool(name?))
}

struct OpenAiFormat<'a> {
    kind: RequestFormatKind,
    name: Cow<'a, str>,
    description: Cow<'a, str>,
    schema: Option<&'a str>,
    strict: Option<bool>,
}

fn parse_schema_format<'a>(raw: &'a str) -> Option<OpenAiFormat<'a>> {
    let (mut name, mut description, mut schema, mut strict) = (None, None, None, None);
    for_each_member(raw, |key, value| {
        match key {
            "\"name\"" => name = Some(raw_text_value(value)?),
            "\"description\"" => description = Some(raw_text_value(value)?),
            "\"schema\"" => {
                if !value.starts_with('{') || !validate_json_strings(value) {
                    return None;
                }
                schema = Some(value);
            }
            "\"strict\"" => strict = Some(raw_bool(value)?),
            _ => return None,
        }
        Some(())
    })?;
    Some(OpenAiFormat {
        kind: RequestFormatKind::JsonSchema,
        name: name.unwrap_or(Cow::Borrowed("")),
        description: description.unwrap_or(Cow::Borrowed("")),
        schema,
        strict,
    })
}

fn parse_chat_response_format(raw: &str) -> Option<OpenAiFormat<'_>> {
    let mut kind = None;
    let mut spec = None;
    for_each_member(raw, |key, value| {
        match key {
            "\"type\"" => kind = Some(raw_text_value(value)?),
            "\"json_schema\"" => {
                if !value.starts_with('{') {
                    return None;
                }
                spec = Some(value);
            }
            _ => return None,
        }
        Some(())
    })?;
    match kind.as_deref()? {
        "text" if spec.is_none() => Some(OpenAiFormat {
            kind: RequestFormatKind::Text,
            name: Cow::Borrowed(""),
            description: Cow::Borrowed(""),
            schema: None,
            strict: None,
        }),
        "json_object" if spec.is_none() => Some(OpenAiFormat {
            kind: RequestFormatKind::JsonObject,
            name: Cow::Borrowed(""),
            description: Cow::Borrowed(""),
            schema: None,
            strict: None,
        }),
        "json_schema" => parse_schema_format(spec?),
        _ => None,
    }
}

fn parse_chat_message(raw: &str, rich: bool) -> Option<(ChatMessageView<'_>, Option<&'_ str>)> {
    let mut role = None;
    let mut content = RawField::Missing;
    let mut tool_calls = RawField::Missing;
    let mut tool_call_id = RawField::Missing;
    let mut thinking = None;
    let mut refusal = None;
    let mut reasoning_fields = 0u8;
    for_each_member(raw, |key, value| {
        match key {
            "\"role\"" => {
                let RawField::String(raw_role) = RawField::parse(Some(value)) else {
                    return None;
                };
                role = Some(match simple_string_value(raw_role)? {
                    "system" | "developer" => ChatMessageRole::System,
                    "user" => ChatMessageRole::User,
                    "assistant" => ChatMessageRole::Assistant,
                    "tool" => ChatMessageRole::Tool,
                    _ => return None,
                });
            }
            "\"content\"" => content = RawField::parse(Some(value)),
            "\"tool_calls\"" => tool_calls = RawField::parse(Some(value)),
            "\"tool_call_id\"" => tool_call_id = RawField::parse(Some(value)),
            "\"refusal\"" if rich => {
                let RawField::String(raw) = RawField::parse(Some(value)) else {
                    return None;
                };
                refusal = Some(raw);
            }
            "\"reasoning\"" | "\"reasoning_content\"" if rich => {
                // The canonical Chat decoder refuses an assistant message that
                // names both reasoning members, even when one is empty.
                reasoning_fields += 1;
                if reasoning_fields > 1 {
                    return None;
                }
                thinking = Some(value);
            }
            _ => return None,
        }
        Some(())
    })?;
    let role = role?;
    if thinking.is_some() && role != ChatMessageRole::Assistant {
        return None;
    }
    let (content, content_other) = match content {
        RawField::String(raw) => (Some(raw), false),
        RawField::Array(raw)
            if rich && matches!(role, ChatMessageRole::User | ChatMessageRole::Assistant) =>
        {
            (Some(raw), false)
        }
        RawField::Missing | RawField::Null => (None, false),
        RawField::Array(_) | RawField::Object(_) | RawField::Other => (None, true),
    };
    let tool_calls_present = tool_calls.present();
    let (tool_calls, tool_calls_other) = match tool_calls {
        RawField::Array(raw) => (Some(raw), false),
        RawField::Other | RawField::String(_) | RawField::Object(_) => (None, true),
        RawField::Missing | RawField::Null => (None, false),
    };
    let tool_call_id_present = tool_call_id.present();
    let (tool_call_id, tool_call_id_other) = match tool_call_id {
        RawField::String(raw) => (Some(raw), false),
        RawField::Other | RawField::Array(_) | RawField::Object(_) => (None, true),
        RawField::Missing | RawField::Null => (None, false),
    };
    let thinking = nonempty_literal(thinking)?;
    let refusal = nonempty_literal(refusal)?;
    Some((
        ChatMessageView {
            role,
            content,
            content_other,
            has_thinking: thinking.is_some(),
            thinking,
            tool_calls,
            tool_calls_present,
            tool_calls_other,
            tool_call_id,
            tool_call_id_present,
            tool_call_id_other,
            calls: 0..0,
            parts_start: 0,
            parts_len: 0,
        },
        refusal,
    ))
}

fn chat_assistant_part(raw: &str) -> Option<OpenAiUserPart<'_>> {
    let mut kind = None;
    let mut text = None;
    let mut refusal = None;
    for_each_member(raw, |key, value| {
        match key {
            "\"type\"" => kind = simple_string_value(value),
            "\"text\"" => text = Some(value),
            "\"refusal\"" => refusal = Some(value),
            _ => return None,
        }
        Some(())
    })?;
    let raw = match kind? {
        "text" if refusal.is_none() => text?,
        "refusal" if text.is_none() => refusal?,
        _ => return None,
    };
    json_string_literal_valid(raw).then_some(OpenAiUserPart::Text(raw))
}

fn chat_assistant_texts<'a, 's>(
    message: &ChatMessageView<'a>,
    parts: &'s [OpenAiUserPart<'a>],
) -> impl Iterator<Item = &'a str> + 's
where
    'a: 's,
{
    let start = message.parts_start as usize;
    let scalar = message.content.filter(|raw| !raw.starts_with('['));
    scalar.into_iter().chain(
        parts[start..start + message.parts_len as usize]
            .iter()
            .filter_map(|part| match part {
                OpenAiUserPart::Text(raw) => Some(*raw),
                _ => None,
            }),
    )
}

fn for_each_chat_message<'a>(
    raw: &'a str,
    rich: bool,
    mut visit: impl FnMut(ChatMessageView<'a>, Option<&'a str>) -> Option<()>,
) -> Option<()> {
    let mut any = false;
    for_each_element(raw, |element| {
        any = true;
        let (message, refusal) = parse_chat_message(element, rich)?;
        visit(message, refusal)
    })?;
    any.then_some(())
}

fn parse_chat_call(raw: &str) -> Option<ChatCallView<'_>> {
    let mut id = None;
    let mut kind = None;
    let mut function = None;
    for_each_member(raw, |key, value| {
        match key {
            "\"id\"" => {
                let RawField::String(raw_id) = RawField::parse(Some(value)) else {
                    return None;
                };
                let id_value = simple_string_value(raw_id)?;
                if id_value.is_empty() {
                    return None;
                }
                id = Some(id_value);
            }
            "\"type\"" => kind = Some(value),
            "\"function\"" => {
                if !value.starts_with('{') {
                    return None;
                }
                function = Some(value);
            }
            _ => return None,
        }
        Some(())
    })?;
    if let Some(kind) = kind {
        if kind != "null" {
            let value = simple_string_value(kind)?;
            if !value.is_empty() && value != "function" {
                return None;
            }
        }
    }
    let mut name = None;
    let mut arguments = None;
    for_each_member(function?, |key, value| {
        match key {
            "\"name\"" => {
                let RawField::String(raw_name) = RawField::parse(Some(value)) else {
                    return None;
                };
                if raw_name.len() <= 2 {
                    return None;
                }
                name = Some(raw_name);
            }
            "\"arguments\"" => match RawField::parse(Some(value)) {
                RawField::Missing | RawField::Null => arguments = None,
                RawField::String(raw) => arguments = Some(raw),
                _ => return None,
            },
            _ => return None,
        }
        Some(())
    })?;
    Some(ChatCallView {
        id: id?,
        name: name?,
        arguments,
    })
}

fn for_each_chat_call<'a>(
    raw: &'a str,
    mut call: impl FnMut(ChatCallView<'a>) -> Option<()>,
) -> Option<()> {
    for_each_element(raw, |element| call(parse_chat_call(element)?))
}

struct ChatResponsesShape<'a> {
    messages: Vec<ChatMessageView<'a>>,
    calls: Vec<ChatCallView<'a>>,
    /// Validated user content parts, indexed by each message's `parts_start`.
    user_parts: Vec<OpenAiUserPart<'a>>,
    /// Assistant refusals, keyed by message index. Only the uncommon shape
    /// allocates this list.
    refusals: Vec<(usize, &'a str)>,
    input_items: usize,
    system_parts: usize,
    has_tools: bool,
    tool_choice: Option<ToolChoiceView<'a>>,
    parallel_tool_calls: Option<bool>,
    max_tokens: Option<i64>,
    temperature: Option<&'a str>,
    top_p: Option<&'a str>,
    top_k: Option<i64>,
    stop: Option<Vec<Cow<'a, str>>>,
    seed: Option<i64>,
    presence_penalty: Option<&'a str>,
    frequency_penalty: Option<&'a str>,
    response_format: Option<OpenAiFormat<'a>>,
    verbosity: Option<Cow<'a, str>>,
    prompt_cache_key: Option<Cow<'a, str>>,
    prompt_cache_options: Option<Value>,
    prompt_cache_retention: Option<Cow<'a, str>>,
    safety_identifier: Option<Cow<'a, str>>,
    user: Option<Cow<'a, str>>,
    metadata: Option<&'a str>,
    service_tier: Option<Cow<'a, str>>,
    store: Option<bool>,
    has_thinking: bool,
}

type ChatShapeParts<'a> = (
    Vec<ChatMessageView<'a>>,
    Vec<ChatCallView<'a>>,
    Vec<OpenAiUserPart<'a>>,
    Vec<(usize, &'a str)>,
    usize,
    usize,
);

fn validate_chat_messages<'a>(raw: &'a str, rich: bool) -> Option<ChatShapeParts<'a>> {
    let mut messages = Vec::new();
    let mut call_views = Vec::new();
    let mut user_parts = Vec::new();
    let mut refusals = Vec::new();
    let mut calls: Vec<(&str, bool)> = Vec::new();
    let mut conversation = false;
    let mut input_items = 0usize;
    let mut system_parts = 0usize;
    for_each_chat_message(raw, rich, |mut message, refusal| {
        let call_start = call_views.len();
        let part_start = user_parts.len();
        let message_index = messages.len();
        match message.role {
            ChatMessageRole::System => {
                if message.tool_calls_present || message.tool_call_id_present || refusal.is_some() {
                    return None;
                }
                if message.content_other {
                    return None;
                }
                let raw = message.content?;
                if !json_string_literal_valid(raw) {
                    return None;
                }
                if conversation {
                    input_items += 1;
                } else {
                    system_parts += 1;
                }
            }
            ChatMessageRole::User => {
                if message.tool_calls_present || message.tool_call_id_present || refusal.is_some() {
                    return None;
                }
                if message.content_other {
                    return None;
                }
                let raw = message.content?;
                if raw.starts_with('[') {
                    let mut any = false;
                    for_each_element(raw, |part| {
                        user_parts.push(parse_openai_user_part(part, false)?);
                        any = true;
                        Some(())
                    })?;
                    if !any {
                        return None;
                    }
                } else if !json_string_literal_valid(raw) {
                    return None;
                }
                conversation = true;
                input_items += 1;
            }
            ChatMessageRole::Assistant => {
                if message.tool_call_id_present {
                    return None;
                }
                if message.content_other || message.tool_calls_other {
                    return None;
                }
                conversation |= message.has_thinking || refusal.is_some();
                if let Some(raw) = message.content {
                    let has_parts = if raw.starts_with('[') {
                        for_each_element(raw, |part| {
                            user_parts.push(chat_assistant_part(part)?);
                            Some(())
                        })?;
                        part_start != user_parts.len()
                    } else if json_string_literal_valid(raw) {
                        true
                    } else {
                        return None;
                    };
                    conversation |= has_parts;
                    input_items += usize::from(has_parts);
                }
                if let Some(refusal) = refusal {
                    conversation = true;
                    input_items += 1;
                    refusals.push((message_index, refusal));
                }
                if let Some(raw) = message.tool_calls {
                    for_each_chat_call(raw, |call| {
                        if !json_string_literal_valid(call.name)
                            || call
                                .arguments
                                .is_some_and(|raw| !json_string_literal_valid(raw))
                        {
                            return None;
                        }
                        if calls.iter().any(|(id, _)| *id == call.id) {
                            return None;
                        }
                        call_views.push(call);
                        calls.push((call.id, false));
                        conversation = true;
                        input_items += 1;
                        Some(())
                    })?;
                }
            }
            ChatMessageRole::Tool => {
                if message.tool_calls_present || message.tool_call_id_other || refusal.is_some() {
                    return None;
                }
                let raw_id = message.tool_call_id?;
                let id = simple_string_value(raw_id)?;
                if id.is_empty() || message.content_other {
                    return None;
                }
                if let Some(raw) = message.content {
                    if !json_string_literal_valid(raw) {
                        return None;
                    }
                }
                let position = calls
                    .iter()
                    .position(|(call_id, answered)| *call_id == id && !*answered)?;
                calls[position].1 = true;
                conversation = true;
                input_items += 1;
            }
        }
        if part_start != user_parts.len() {
            message.parts_start = u32::try_from(part_start).ok()?;
            message.parts_len = u32::try_from(user_parts.len() - part_start).ok()?;
        }
        message.calls = call_start..call_views.len();
        messages.push(message);
        Some(())
    })?;
    Some((
        messages,
        call_views,
        user_parts,
        refusals,
        input_items,
        system_parts,
    ))
}

fn validate_chat_stream_options(raw: &str) -> Option<()> {
    for_each_member(raw, |key, value| {
        if key != "\"include_usage\"" {
            return None;
        }
        raw_bool(value)?;
        Some(())
    })
}

fn validate_chat_tools(raw: &str) -> Option<usize> {
    let mut count = 0usize;
    for_each_element(raw, |element| {
        let mut kind = RawField::Missing;
        let mut function = None;
        for_each_member(element, |key, value| {
            match key {
                "\"type\"" => kind = RawField::parse(Some(value)),
                "\"function\"" => {
                    if !value.starts_with('{') {
                        return None;
                    }
                    function = Some(value);
                }
                _ => return None,
            }
            Some(())
        })?;
        let RawField::String(raw_kind) = kind else {
            return None;
        };
        if simple_string_value(raw_kind)? != "function" {
            return None;
        }
        let mut name = None;
        let mut description = RawField::Missing;
        let mut parameters = RawField::Missing;
        let mut strict = None;
        for_each_member(function?, |key, value| {
            match key {
                "\"name\"" => {
                    let RawField::String(raw_name) = RawField::parse(Some(value)) else {
                        return None;
                    };
                    if raw_name.len() <= 2 || !json_string_literal_valid(raw_name) {
                        return None;
                    }
                    name = Some(raw_name);
                }
                "\"description\"" => {
                    description = RawField::parse(Some(value));
                    if let RawField::String(raw) = description {
                        if !json_string_literal_valid(raw) {
                            return None;
                        }
                    }
                }
                "\"parameters\"" => {
                    parameters = RawField::parse(Some(value));
                }
                "\"strict\"" => strict = Some(raw_bool(value)?),
                _ => return None,
            }
            Some(())
        })?;
        name?;
        if !matches!(description, RawField::Missing | RawField::String(_)) {
            return None;
        }
        match parameters {
            RawField::Missing => {}
            RawField::Object(raw) => {
                if !validate_json_strings(raw) {
                    return None;
                }
            }
            _ => return None,
        }
        count += 1;
        Some(())
    })?;
    Some(count)
}

fn validate_chat_responses<'a>(
    snapshot: &'a RequestSnapshot<'_>,
    rich: bool,
) -> Option<ChatResponsesShape<'a>> {
    if !snapshot.field_names().all(|key| {
        matches!(
            key,
            "model"
                | "stream"
                | "stream_options"
                | "n"
                | "messages"
                | "tools"
                | "tool_choice"
                | "parallel_tool_calls"
                | "max_tokens"
                | "max_completion_tokens"
                | "temperature"
                | "top_p"
                | "top_k"
                | "stop"
                | "seed"
                | "presence_penalty"
                | "frequency_penalty"
                | "response_format"
                | "reasoning_effort"
                | "verbosity"
                | "textVerbosity"
                | "prompt_cache_key"
                | "prompt_cache_options"
                | "prompt_cache_retention"
                | "safety_identifier"
                | "user"
                | "metadata"
                | "service_tier"
                | "store"
        )
    }) {
        return None;
    }
    if snapshot.raw_field("max_tokens").is_some()
        && snapshot.raw_field("max_completion_tokens").is_some()
    {
        return None;
    }
    if matches!(snapshot.raw_field("max_tokens"), Some("null"))
        || matches!(snapshot.raw_field("max_completion_tokens"), Some("null"))
        || matches!(snapshot.raw_field("temperature"), Some("null"))
        || matches!(snapshot.raw_field("top_p"), Some("null"))
    {
        return None;
    }
    let max_tokens = raw_i64(
        snapshot
            .raw_field("max_tokens")
            .or_else(|| snapshot.raw_field("max_completion_tokens")),
    )
    .ok()?;
    if max_tokens.is_some_and(|value| value < 0) {
        return None;
    }
    if let Some(raw) = snapshot.raw_field("stream_options") {
        if raw != "null" {
            validate_chat_stream_options(raw)?;
        }
    }
    if let Some(raw) = snapshot.raw_field("n") {
        if raw != "null" && raw_i64(Some(raw)).ok()? != Some(1) {
            return None;
        }
    }
    let tool_choice = match snapshot.raw_field("tool_choice") {
        None | Some("null") => None,
        Some(raw) => Some(parse_chat_tool_choice(raw)?),
    };
    let parallel_tool_calls = match snapshot.raw_field("parallel_tool_calls") {
        None => None,
        Some("null") => return None,
        Some(raw) => Some(raw_bool(raw)?),
    };
    let temperature = raw_number(snapshot.raw_field("temperature")).ok()?;
    let top_p = raw_number(snapshot.raw_field("top_p")).ok()?;
    let top_k = raw_i64(snapshot.raw_field("top_k")).ok()?;
    let stop = match snapshot.raw_field("stop") {
        None | Some("null") => None,
        Some(raw) => Some(parse_stop_view(raw)?),
    };
    let seed = raw_i64(snapshot.raw_field("seed")).ok()?;
    let presence_penalty = raw_number(snapshot.raw_field("presence_penalty")).ok()?;
    let frequency_penalty = raw_number(snapshot.raw_field("frequency_penalty")).ok()?;
    let response_format = match snapshot.raw_field("response_format") {
        None | Some("null") => None,
        Some(raw) => Some(parse_chat_response_format(raw)?),
    };
    if let Some(raw) = snapshot.raw_field("reasoning_effort") {
        if raw != "null" {
            let effort = raw_text_value(raw)?;
            normalize_effort(&effort).ok()?;
        }
    }
    let mut verbosity = match snapshot.raw_field("verbosity") {
        None | Some("null") => None,
        Some(raw) => Some(raw_text_value(raw)?),
    };
    if let Some(raw) = snapshot.raw_field("textVerbosity") {
        if raw != "null" {
            let value = raw_text_value(raw)?;
            if verbosity.as_ref().is_some_and(|current| current != &value) {
                return None;
            }
            verbosity = Some(value);
        }
    }
    let prompt_cache_key = optional_raw_text(snapshot.raw_field("prompt_cache_key"))?;
    let (prompt_cache_options, prompt_cache_retention) = validate_prompt_cache_views(snapshot)?;
    let safety_identifier = optional_raw_text(snapshot.raw_field("safety_identifier"))?;
    let user = optional_raw_text(snapshot.raw_field("user"))?;
    let metadata = match snapshot.raw_field("metadata") {
        None | Some("null") => None,
        Some(raw) if raw.starts_with('{') && validate_json_strings(raw) => Some(raw),
        Some(_) => return None,
    };
    let service_tier = optional_raw_text(snapshot.raw_field("service_tier"))?;
    let store = match snapshot.raw_field("store") {
        None => None,
        Some("null") => return None,
        Some(raw) => Some(raw_bool(raw)?),
    };
    let has_tools = match RawField::parse(snapshot.raw_field("tools")) {
        RawField::Missing => false,
        RawField::Array(raw) => validate_chat_tools(raw)? > 0,
        _ => return None,
    };
    let (messages, calls, user_parts, refusals, input_items, system_parts) =
        validate_chat_messages(snapshot.raw_field("messages")?, rich)?;
    let has_thinking = rich && messages.iter().any(|message| message.has_thinking);
    Some(ChatResponsesShape {
        messages,
        calls,
        user_parts,
        refusals,
        input_items,
        system_parts,
        has_tools,
        tool_choice,
        parallel_tool_calls,
        max_tokens,
        temperature,
        top_p,
        top_k,
        stop,
        seed,
        presence_penalty,
        frequency_penalty,
        response_format,
        verbosity,
        prompt_cache_key,
        prompt_cache_options,
        prompt_cache_retention,
        safety_identifier,
        user,
        metadata,
        service_tier,
        store,
        has_thinking,
    })
}

fn optional_raw_text<'a>(raw: Option<&'a str>) -> Option<Option<Cow<'a, str>>> {
    match raw {
        None | Some("null") => Some(None),
        Some(raw) => Some(Some(raw_text_value(raw)?)),
    }
}

/// Validate the two OpenAI prompt-cache controls for a borrowed shape. Empty
/// options are omitted, matching the canonical IR.
fn validate_prompt_cache_views<'a>(
    snapshot: &'a RequestSnapshot<'a>,
) -> Option<(Option<Value>, Option<Cow<'a, str>>)> {
    let options = match snapshot.raw_field("prompt_cache_options") {
        None | Some("null") => None,
        Some(raw) => {
            let value = parse_json_value(raw, "prompt_cache_options").ok()?;
            if !value.is_object() {
                return None;
            }
            (!value.as_object().is_some_and(Map::is_empty)).then_some(value)
        }
    };
    let retention = optional_raw_text(snapshot.raw_field("prompt_cache_retention"))?;
    Some((options, retention))
}

fn parse_stop_view(raw: &str) -> Option<Vec<Cow<'_, str>>> {
    if let Some(text) = simple_string_value(raw) {
        return Some(vec![Cow::Borrowed(text)]);
    }
    if !raw.starts_with('[') {
        return None;
    }
    let mut stops = Vec::new();
    for_each_element(raw, |element| {
        stops.push(raw_text_value(element)?);
        Some(())
    })?;
    Some(stops)
}

fn write_chat_system_instructions<W: std::io::Write>(
    out: &mut W,
    messages: &[ChatMessageView<'_>],
) -> Option<()> {
    let mut first = true;
    out.write_all(b"\"").ok()?;
    for message in messages {
        if message.role != ChatMessageRole::System {
            break;
        }
        let raw = message.content?;
        if !first {
            out.write_all(b"\\n\\n").ok()?;
        }
        first = false;
        out.write_all(&raw.as_bytes()[1..raw.len() - 1]).ok()?;
    }
    out.write_all(b"\"").ok()
}

fn write_chat_response_items<W: std::io::Write>(
    out: &mut W,
    messages: &[ChatMessageView<'_>],
    calls: &[ChatCallView<'_>],
    user_parts: &[OpenAiUserPart<'_>],
    refusals: &[(usize, &str)],
) -> Option<()> {
    out.write_all(b"[").ok()?;
    let mut first_item = true;
    let mut seen_conversation = false;
    for (index, message) in messages.iter().enumerate() {
        match message.role {
            ChatMessageRole::System => {
                if !seen_conversation {
                    continue;
                }
                let raw = message.content?;
                if !first_item {
                    out.write_all(b",").ok()?;
                }
                first_item = false;
                out.write_all(b"{\"type\":\"message\",\"role\":\"system\",\"content\":[")
                    .ok()?;
                write_text_part(out, raw, true)?;
                out.write_all(b"]}").ok()?;
            }
            ChatMessageRole::User => {
                seen_conversation = true;
                let raw = message.content?;
                if !first_item {
                    out.write_all(b",").ok()?;
                }
                first_item = false;
                out.write_all(b"{\"type\":\"message\",\"role\":\"user\",\"content\":[")
                    .ok()?;
                if raw.starts_with('[') {
                    let start = message.parts_start as usize;
                    let end = start + message.parts_len as usize;
                    write_openai_user_parts(out, &user_parts[start..end], false)?;
                } else {
                    write_text_part(out, raw, true)?;
                }
                out.write_all(b"]}").ok()?;
            }
            ChatMessageRole::Assistant => {
                seen_conversation = true;
                let refusal = refusals
                    .iter()
                    .find_map(|(message, text)| (*message == index).then_some(*text));
                let mut texts = chat_assistant_texts(message, user_parts)
                    .chain(refusal)
                    .peekable();
                if texts.peek().is_some() {
                    if !first_item {
                        out.write_all(b",").ok()?;
                    }
                    first_item = false;
                    out.write_all(b"{\"type\":\"message\",\"role\":\"assistant\",\"content\":[")
                        .ok()?;
                    for (index, raw) in texts.enumerate() {
                        if index != 0 {
                            out.write_all(b",").ok()?;
                        }
                        out.write_all(b"{\"type\":\"output_text\",\"text\":").ok()?;
                        out.write_all(raw.as_bytes()).ok()?;
                        out.write_all(b"}").ok()?;
                    }
                    out.write_all(b"]}").ok()?;
                }
                if message.tool_calls.is_some() {
                    for call in &calls[message.calls.clone()] {
                        if !first_item {
                            out.write_all(b",").ok()?;
                        }
                        first_item = false;
                        out.write_all(b"{\"type\":\"function_call\",\"call_id\":\"")
                            .ok()?;
                        out.write_all(call.id.as_bytes()).ok()?;
                        out.write_all(b"\",\"name\":").ok()?;
                        out.write_all(call.name.as_bytes()).ok()?;
                        out.write_all(b",\"arguments\":").ok()?;
                        // A Chat source keeps its own argument string, including
                        // the empty spelling; the canonical decoder does not
                        // materialize an object for Chat.
                        match call.arguments {
                            Some(raw) => out.write_all(raw.as_bytes()).ok()?,
                            None => out.write_all(b"\"\"").ok()?,
                        }
                        out.write_all(b"}").ok()?;
                    }
                }
            }
            ChatMessageRole::Tool => {
                seen_conversation = true;
                let raw_id = message.tool_call_id?;
                if !first_item {
                    out.write_all(b",").ok()?;
                }
                first_item = false;
                out.write_all(b"{\"type\":\"function_call_output\",\"call_id\":")
                    .ok()?;
                out.write_all(raw_id.as_bytes()).ok()?;
                out.write_all(b",\"output\":").ok()?;
                match message.content {
                    None => out.write_all(b"\"\"").ok()?,
                    Some(raw) => out.write_all(raw.as_bytes()).ok()?,
                }
                out.write_all(b"}").ok()?;
            }
        }
    }
    out.write_all(b"]").ok()
}

fn write_chat_tools<W: std::io::Write>(out: &mut W, raw_tools: &str) -> Option<()> {
    out.write_all(b"[").ok()?;
    let mut first = true;
    for_each_element(raw_tools, |element| {
        let mut kind = RawField::Missing;
        let mut function = None;
        for_each_member(element, |key, value| {
            match key {
                "\"type\"" => kind = RawField::parse(Some(value)),
                "\"function\"" => {
                    if !value.starts_with('{') {
                        return None;
                    }
                    function = Some(value);
                }
                _ => return None,
            }
            Some(())
        })?;
        let RawField::String(raw_kind) = kind else {
            return None;
        };
        if simple_string_value(raw_kind)? != "function" {
            return None;
        }
        let mut name = None;
        let mut description = RawField::Missing;
        let mut parameters = RawField::Missing;
        let mut strict = None;
        for_each_member(function?, |key, value| {
            match key {
                "\"name\"" => {
                    let RawField::String(raw_name) = RawField::parse(Some(value)) else {
                        return None;
                    };
                    name = Some(raw_name);
                }
                "\"description\"" => description = RawField::parse(Some(value)),
                "\"parameters\"" => parameters = RawField::parse(Some(value)),
                "\"strict\"" => strict = Some(raw_bool(value)?),
                _ => return None,
            }
            Some(())
        })?;
        if !first {
            out.write_all(b",").ok()?;
        }
        first = false;
        out.write_all(b"{\"type\":\"function\",\"name\":").ok()?;
        out.write_all(name?.as_bytes()).ok()?;
        if let RawField::String(raw) = description {
            if raw.len() > 2 {
                out.write_all(b",\"description\":").ok()?;
                out.write_all(raw.as_bytes()).ok()?;
            }
        }
        out.write_all(b",\"parameters\":").ok()?;
        match parameters {
            RawField::Missing => out.write_all(EMPTY_SCHEMA).ok()?,
            RawField::Object(raw) => out.write_all(raw.as_bytes()).ok()?,
            _ => return None,
        }
        if let Some(strict) = strict {
            out.write_all(b",\"strict\":").ok()?;
            write_bool(out, strict)?;
        }
        out.write_all(b"}").ok()?;
        Some(())
    })?;
    out.write_all(b"]").ok()
}

fn write_chat_responses<W: std::io::Write>(
    out: &mut W,
    snapshot: &RequestSnapshot<'_>,
    policy: &TargetPolicy<'_>,
    shape: &ChatResponsesShape<'_>,
) -> Option<()> {
    // These accepted Chat controls have no exact Responses member. The
    // canonical encoder refuses the target combination; decline the borrowed
    // writer so that refusal stays authoritative.
    if shape.stop.is_some()
        || shape.seed.is_some()
        || shape.presence_penalty.is_some()
        || shape.frequency_penalty.is_some()
        || shape.top_k.is_some()
    {
        return None;
    }
    out.write_all(b"{").ok()?;
    let mut fields = TargetWriter::new(out, policy, RESPONSES_TARGET_KEYS);
    fields.required("model", |out| write_json_string(out, policy.model))?;
    if shape.system_parts > 0 {
        fields.generated("instructions", |out| {
            write_chat_system_instructions(out, &shape.messages)
        })?;
    }
    fields.generated("input", |out| {
        if shape.input_items == 0 {
            out.write_all(b"null").ok()?;
        } else {
            write_chat_response_items(
                out,
                &shape.messages,
                &shape.calls,
                &shape.user_parts,
                &shape.refusals,
            )?;
        }
        Some(())
    })?;
    if shape.has_tools {
        fields.generated("tools", |out| {
            write_chat_tools(out, snapshot.raw_field("tools")?)
        })?;
    }
    if let Some(choice) = &shape.tool_choice {
        fields.generated("tool_choice", |out| {
            write_tool_choice_responses(out, choice)
        })?;
    }
    if let Some(parallel) = shape.parallel_tool_calls {
        fields.generated("parallel_tool_calls", |out| write_bool(out, parallel))?;
    }
    fields.write_max(
        "max_output_tokens",
        policy.max_tokens_override.or(shape.max_tokens),
    )?;
    if let Some(raw) = shape.temperature {
        fields.generated_raw("temperature", raw)?;
    }
    if let Some(raw) = shape.top_p {
        fields.generated_raw("top_p", raw)?;
    }
    write_responses_reasoning(&mut fields, policy)?;
    if shape.response_format.is_some() || shape.verbosity.is_some() {
        fields.generated("text", |out| {
            out.write_all(b"{").ok()?;
            let mut first = true;
            if let Some(format) = &shape.response_format {
                write_key(out, &mut first, "format")?;
                write_responses_format(out, format)?;
            }
            if let Some(verbosity) = &shape.verbosity {
                write_key(out, &mut first, "verbosity")?;
                write_json_string(out, verbosity)?;
            }
            out.write_all(b"}").ok()
        })?;
    }
    if let Some(value) = &shape.prompt_cache_key {
        fields.generated("prompt_cache_key", |out| write_json_string(out, value))?;
    }
    if let Some(options) = &shape.prompt_cache_options {
        fields.generated("prompt_cache_options", |out| {
            serde_json::to_writer(&mut *out, options).ok()?;
            Some(())
        })?;
    }
    if let Some(value) = &shape.prompt_cache_retention {
        fields.generated("prompt_cache_retention", |out| {
            write_json_string(out, value)
        })?;
    }
    if let Some(value) = &shape.safety_identifier {
        fields.generated("safety_identifier", |out| write_json_string(out, value))?;
    }
    if let Some(value) = &shape.user {
        fields.generated("user", |out| write_json_string(out, value))?;
    }
    if let Some(raw) = shape.metadata {
        fields.generated_raw("metadata", raw)?;
    }
    if let Some(value) = &shape.service_tier {
        fields.generated("service_tier", |out| write_json_string(out, value))?;
    }
    fields.required("stream", |out| write_bool(out, policy.stream))?;
    fields.generated("store", |out| write_bool(out, shape.store.unwrap_or(false)))?;
    fields.finish()?;
    out.write_all(b"}").ok()
}

fn write_tool_choice_responses(
    out: &mut impl std::io::Write,
    choice: &ToolChoiceView<'_>,
) -> Option<()> {
    match choice {
        ToolChoiceView::Auto => out.write_all(b"\"auto\"").ok(),
        ToolChoiceView::None => out.write_all(b"\"none\"").ok(),
        ToolChoiceView::Required => out.write_all(b"\"required\"").ok(),
        ToolChoiceView::Tool(name) => {
            out.write_all(b"{\"type\":\"function\",\"name\":").ok()?;
            write_json_string(out, name)?;
            out.write_all(b"}").ok()
        }
    }
}

fn write_responses_format(out: &mut impl std::io::Write, format: &OpenAiFormat<'_>) -> Option<()> {
    out.write_all(b"{\"type\":").ok()?;
    write_json_string(
        out,
        match format.kind {
            RequestFormatKind::Text => "text",
            RequestFormatKind::JsonObject => "json_object",
            RequestFormatKind::JsonSchema => "json_schema",
        },
    )?;
    if format.kind == RequestFormatKind::JsonSchema {
        let name = if format.name.is_empty() {
            "response"
        } else {
            &format.name
        };
        out.write_all(b",\"name\":").ok()?;
        write_json_string(out, name)?;
        if !format.description.is_empty() {
            out.write_all(b",\"description\":").ok()?;
            write_json_string(out, &format.description)?;
        }
        if let Some(schema) = format.schema {
            out.write_all(b",\"schema\":").ok()?;
            public::raw::write_compact_value(out, schema)?;
        }
        if let Some(strict) = format.strict {
            out.write_all(b",\"strict\":").ok()?;
            write_bool(out, strict)?;
        }
    }
    out.write_all(b"}").ok()
}

fn write_responses_reasoning<W: std::io::Write>(
    fields: &mut TargetWriter<'_, '_, W>,
    policy: &TargetPolicy<'_>,
) -> Option<()> {
    let Some(intent) = policy.intent else {
        return Some(());
    };
    // Validate before `generated` consults overrides/removals: the canonical
    // encoder refuses the typed intent regardless of the later merge.
    if reasoning_refusal(Protocol::OpenAiResponses, intent, policy.allow_max_effort).is_some() {
        return None;
    }
    fields.generated("reasoning", |out| {
        out.write_all(b"{").ok()?;
        let mut first = true;
        match intent {
            RequestReasoning::Disabled => {
                write_key(out, &mut first, "effort")?;
                write_json_string(out, "none")?;
            }
            RequestReasoning::Effort(effort) if effort == "none" => {
                write_key(out, &mut first, "effort")?;
                write_json_string(out, "none")?;
            }
            RequestReasoning::Budget(_) | RequestReasoning::Adaptive => return None,
            RequestReasoning::Effort(effort) => {
                if !responses_effort_exact(effort, policy.allow_max_effort) {
                    return None;
                }
                write_key(out, &mut first, "effort")?;
                write_json_string(out, effort)?;
            }
        }
        out.write_all(b"}").ok()
    })
}

fn chat_to_responses_shape<'a>(
    snapshot: &'a RequestSnapshot<'_>,
    policy: &TargetPolicy<'_>,
) -> Option<Result<ChatResponsesShape<'a>, RequestConversionError>> {
    let shape = validate_chat_responses(snapshot, false)?;
    if policy.body_stream != policy.stream {
        return Some(Err(RequestConversionError::StreamChanged));
    }
    if let Some(max_tokens) = policy.max_tokens_override.or(shape.max_tokens) {
        if max_tokens < 1 || policy.output_limit.is_some_and(|limit| max_tokens > limit) {
            return Some(Err(RequestConversionError::MissingMaxTokens));
        }
    }
    Some(Ok(shape))
}

fn convert_chat_to_responses_raw(
    snapshot: &RequestSnapshot<'_>,
    policy: &TargetPolicy<'_>,
) -> Option<Result<ConvertedRequest, RequestConversionFailure>> {
    let shape = match chat_to_responses_shape(snapshot, policy)? {
        Ok(shape) => shape,
        Err(error) => return Some(Err(error.into())),
    };
    let mut body = RawOutput::new(snapshot.body_len(), policy.hard_cap);
    write_chat_responses(&mut body, snapshot, policy, &shape)?;
    // The borrowed writer forwards escapes and padded schemas verbatim, so it
    // can be longer than the canonical encoder. Let the general converter
    // decide whether the encoded output actually exceeds the cap.
    let body = body.finish()?;
    let mut losses = RequestLosses::default();
    if shape.has_thinking {
        losses.add(RequestLoss::Thinking, 1);
    }
    Some(Ok(ConvertedRequest {
        body,
        dropped_hints: losses.hint_field,
        losses,
        tool_names: crate::tool_names::ToolNameMap::default(),
        unknown_fields: Vec::new(),
    }))
}

fn convert_request_borrowed(
    source: Protocol,
    target: Protocol,
    snapshot: &RequestSnapshot<'_>,
    options: &RequestOptions<'_>,
    plain_tool_aliases: bool,
) -> Option<Result<ConvertedRequest, RequestConversionFailure>> {
    // The historical `convert_request` entry keeps its exact path selection:
    // an explicit intent or token override already forced the general
    // converter before the public snapshot API existed, and Responses → Chat
    // stays on the general path as well. The public writer uses the same
    // borrowed writers directly with a `TargetPolicy`, so it can apply those
    // overrides and the Responses → Chat lane without moving the old API's
    // measured baseline.
    if !options.carry.is_empty()
        || options.intent.is_some()
        || options.max_tokens_override.is_some()
    {
        return None;
    }
    let policy = TargetPolicy::from_request_options(options);
    match (source, target) {
        (Protocol::OpenAiChat, Protocol::OpenAiResponses) => {
            convert_chat_to_responses_raw(snapshot, &policy)
        }
        (Protocol::AnthropicMessages, Protocol::OpenAiChat) => {
            convert_messages_to_chat_raw(snapshot, &policy, plain_tool_aliases)
        }
        _ => None,
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum MessagesRole {
    System,
    User,
    Assistant,
}

struct MessagesMessageView {
    role: MessagesRole,
    blocks: std::ops::Range<usize>,
}

#[derive(Clone, Copy)]
enum MessagesBlockKind<'a> {
    Text(&'a str),
    Image {
        source: &'a str,
        media_type: Option<&'a str>,
    },
    Document {
        source: &'a str,
        media_type: Option<&'a str>,
    },
    Thinking {
        text: Option<&'a str>,
        signature: Option<&'a str>,
        opaque: Option<&'a str>,
        sealed: bool,
    },
    ToolCall {
        id: &'a str,
        name: &'a str,
        input: &'a str,
    },
    ToolResult {
        id: &'a str,
        content: RawField<'a>,
        is_error: bool,
    },
}

#[derive(Clone, Copy)]
struct MessagesBlockView<'a> {
    kind: MessagesBlockKind<'a>,
}

fn parse_messages_text_block(raw: &str) -> Option<(&str, bool)> {
    let mut kind = None;
    let mut text = RawField::Missing;
    let mut cache_control = false;
    for_each_member(raw, |key, value| {
        match key {
            "\"type\"" => {
                let RawField::String(raw_kind) = RawField::parse(Some(value)) else {
                    return None;
                };
                kind = Some(raw_kind);
            }
            "\"text\"" => text = RawField::parse(Some(value)),
            "\"cache_control\"" => {
                if !value.starts_with('{') {
                    return None;
                }
                cache_control = true;
            }
            _ => return None,
        }
        Some(())
    })?;
    if simple_string_value(kind?)? != "text" {
        return None;
    }
    let RawField::String(text) = text else {
        return None;
    };
    Some((text, cache_control))
}

fn validate_messages_text_blocks(raw: &str) -> Option<usize> {
    let mut cache_control = 0usize;
    for_each_element(raw, |element| {
        let (text, cached) = parse_messages_text_block(element)?;
        cache_control += usize::from(cached);
        if !json_string_literal_valid(text) {
            return None;
        }
        Some(())
    })?;
    Some(cache_control)
}

fn parse_messages_message(raw: &str) -> Option<(MessagesRole, RawField<'_>)> {
    let mut role = None;
    let mut content = RawField::Missing;
    for_each_member(raw, |key, value| {
        match key {
            "\"role\"" => {
                let RawField::String(raw_role) = RawField::parse(Some(value)) else {
                    return None;
                };
                role = Some(match simple_string_value(raw_role)? {
                    "system" => MessagesRole::System,
                    "user" => MessagesRole::User,
                    "assistant" => MessagesRole::Assistant,
                    _ => return None,
                });
            }
            "\"content\"" => content = RawField::parse(Some(value)),
            _ => return None,
        }
        Some(())
    })?;
    if matches!(content, RawField::Missing | RawField::Null) {
        return None;
    }
    Some((role?, content))
}

fn parse_messages_block(raw: &str, rich: bool) -> Option<(MessagesBlockView<'_>, usize)> {
    let mut kind = None;
    let mut text = RawField::Missing;
    let mut id = RawField::Missing;
    let mut name = RawField::Missing;
    let mut input = RawField::Missing;
    let mut tool_use_id = RawField::Missing;
    let mut content = RawField::Missing;
    let mut is_error = None;
    let mut history = None;
    let mut signature = None;
    let mut source = None;
    let mut data = None;
    let mut cache_control = 0usize;
    for_each_member(raw, |key, value| {
        match key {
            "\"type\"" => {
                let RawField::String(raw_kind) = RawField::parse(Some(value)) else {
                    return None;
                };
                kind = Some(raw_kind);
            }
            "\"text\"" => text = RawField::parse(Some(value)),
            "\"id\"" => id = RawField::parse(Some(value)),
            "\"name\"" => name = RawField::parse(Some(value)),
            "\"input\"" => input = RawField::parse(Some(value)),
            "\"tool_use_id\"" => tool_use_id = RawField::parse(Some(value)),
            "\"content\"" => content = RawField::parse(Some(value)),
            "\"is_error\"" => is_error = Some(raw_bool(value)?),
            "\"cache_control\"" => {
                if !value.starts_with('{') {
                    return None;
                }
                cache_control += 1;
            }
            "\"thinking\"" if rich => history = Some(value),
            "\"signature\"" if rich => signature = Some(value),
            "\"source\"" if rich => source = Some(value),
            "\"data\"" if rich => data = Some(value),
            _ => return None,
        }
        Some(())
    })?;
    let kind = simple_string_value(kind?)?;
    if kind == "document" {
        if text.present()
            || id.present()
            || name.present()
            || input.present()
            || tool_use_id.present()
            || content.present()
            || is_error.is_some()
            || history.is_some()
            || signature.is_some()
            || data.is_some()
        {
            return None;
        }
        return Some((
            MessagesBlockView {
                kind: parse_direct_messages_document(source?)?,
            },
            cache_control,
        ));
    }
    if matches!(kind, "image" | "thinking" | "redacted_thinking") {
        if text.present()
            || id.present()
            || name.present()
            || input.present()
            || tool_use_id.present()
            || content.present()
            || is_error.is_some()
        {
            return None;
        }
        let kind = match kind {
            "image" if history.is_none() && signature.is_none() && data.is_none() => {
                parse_direct_messages_image(source?)?
            }
            "thinking" if source.is_none() && data.is_none() => {
                let signature = nonempty_literal(signature)?;
                MessagesBlockKind::Thinking {
                    text: nonempty_literal(history)?,
                    signature,
                    opaque: None,
                    sealed: signature.is_some(),
                }
            }
            "redacted_thinking" if history.is_none() && signature.is_none() && source.is_none() => {
                let data = data?;
                if !json_string_literal_valid(data) {
                    return None;
                }
                let opaque = (data.len() > 2).then_some(data);
                MessagesBlockKind::Thinking {
                    text: None,
                    signature: None,
                    opaque,
                    sealed: opaque.is_some(),
                }
            }
            _ => return None,
        };
        return Some((MessagesBlockView { kind }, cache_control));
    }
    if history.is_some() || signature.is_some() || source.is_some() || data.is_some() {
        return None;
    }
    match kind {
        "text" => {
            if id.present()
                || name.present()
                || input.present()
                || tool_use_id.present()
                || content.present()
                || is_error.is_some()
            {
                return None;
            }
            let RawField::String(text) = text else {
                return None;
            };
            Some((
                MessagesBlockView {
                    kind: MessagesBlockKind::Text(text),
                },
                cache_control,
            ))
        }
        "tool_use" => {
            if text.present() || tool_use_id.present() || content.present() || is_error.is_some() {
                return None;
            }
            let RawField::String(raw_id) = id else {
                return None;
            };
            if simple_string_value(raw_id)?.is_empty() {
                return None;
            }
            let RawField::String(name) = name else {
                return None;
            };
            let RawField::Object(input) = input else {
                return None;
            };
            Some((
                MessagesBlockView {
                    kind: MessagesBlockKind::ToolCall {
                        id: raw_id,
                        name,
                        input,
                    },
                },
                cache_control,
            ))
        }
        "tool_result" => {
            if text.present() || id.present() || name.present() || input.present() {
                return None;
            }
            let RawField::String(raw_id) = tool_use_id else {
                return None;
            };
            if simple_string_value(raw_id)?.is_empty() {
                return None;
            }
            match content {
                RawField::Missing | RawField::String(_) => {}
                RawField::Array(raw) => {
                    cache_control += validate_messages_text_blocks(raw)?;
                }
                _ => return None,
            }
            Some((
                MessagesBlockView {
                    kind: MessagesBlockKind::ToolResult {
                        id: raw_id,
                        content,
                        is_error: is_error.unwrap_or(false),
                    },
                },
                cache_control,
            ))
        }
        _ => None,
    }
}

fn nonempty_literal(raw: Option<&str>) -> Option<Option<&str>> {
    match raw {
        None | Some("null" | "\"\"") => Some(None),
        Some(raw) => json_string_literal_valid(raw).then_some(Some(raw)),
    }
}

fn parse_direct_messages_image(raw: &str) -> Option<MessagesBlockKind<'_>> {
    let (mut kind, mut media_type, mut data, mut url) = (None, None, None, None);
    for_each_member(raw, |key, value| {
        match key {
            "\"type\"" => kind = Some(simple_string_value(value)?),
            "\"media_type\"" => media_type = Some(simple_string_value(value)?),
            "\"data\"" => data = Some(simple_string_value(value)?),
            "\"url\"" => url = Some(simple_string_value(value)?),
            _ => return None,
        }
        Some(())
    })?;
    match (kind?, media_type, data, url) {
        ("url", None, None, Some(source)) => {
            media::validate_cross_image_values("", "", source, "").ok()?;
            Some(MessagesBlockKind::Image {
                source,
                media_type: None,
            })
        }
        ("base64", Some(media_type), Some(source), None) => {
            let media_type = media::canonical_image_media_type(media_type, source).ok()?;
            Some(MessagesBlockKind::Image {
                source,
                media_type: Some(media_type),
            })
        }
        _ => None,
    }
}

fn parse_direct_messages_document(raw: &str) -> Option<MessagesBlockKind<'_>> {
    let (mut kind, mut media_type, mut data, mut url) = (None, None, None, None);
    for_each_member(raw, |key, value| {
        match key {
            "\"type\"" => kind = Some(simple_string_value(value)?),
            "\"media_type\"" => media_type = Some(simple_string_value(value)?),
            "\"data\"" => data = Some(simple_string_value(value)?),
            "\"url\"" => url = Some(simple_string_value(value)?),
            _ => return None,
        }
        Some(())
    })?;
    match (kind?, media_type, data, url) {
        ("url", None, None, Some(source)) => {
            media::validate_media_reference(source).ok()?;
            Some(MessagesBlockKind::Document {
                source,
                media_type: None,
            })
        }
        ("base64", Some(media_type), Some(source), None) if media_type == DOCUMENT_PDF => {
            media::validate_document_values(media_type, source, "", "", "", "", "", None).ok()?;
            Some(MessagesBlockKind::Document {
                source,
                media_type: Some(media_type),
            })
        }
        _ => None,
    }
}

fn for_each_messages_block<'a>(
    content: RawField<'a>,
    rich: bool,
    mut block: impl FnMut(MessagesBlockView<'a>, usize) -> Option<()>,
) -> Option<()> {
    match content {
        RawField::String(raw) => {
            if !json_string_literal_valid(raw) {
                return None;
            }
            block(
                MessagesBlockView {
                    kind: MessagesBlockKind::Text(raw),
                },
                0,
            )
        }
        RawField::Array(raw) => {
            let mut any = false;
            for_each_element(raw, |element| {
                any = true;
                let (view, cache_control) = parse_messages_block(element, rich)?;
                block(view, cache_control)
            })?;
            any.then_some(())
        }
        _ => None,
    }
}

fn validate_messages_system(raw: Option<&str>, losses: &mut RequestLosses) -> Option<usize> {
    match raw {
        None => Some(0),
        Some(raw) if raw.starts_with('"') => json_string_literal_valid(raw).then_some(1),
        Some(raw) if raw.starts_with('[') => {
            let mut count = 0usize;
            for_each_element(raw, |element| {
                let (text, cache_control) = parse_messages_text_block(element)?;
                if cache_control {
                    losses.add(RequestLoss::CacheControl, 1);
                }
                if !json_string_literal_valid(text) {
                    return None;
                }
                count += 1;
                Some(())
            })?;
            Some(count)
        }
        Some(_) => None,
    }
}

fn validate_messages_tools(raw: &str, losses: &mut RequestLosses) -> Option<(bool, bool)> {
    let mut count = 0usize;
    let mut needs_aliases = false;
    for_each_element(raw, |element| {
        let mut kind = RawField::Missing;
        let mut name = RawField::Missing;
        let mut description = RawField::Missing;
        let mut input_schema = RawField::Missing;
        for_each_member(element, |key, value| {
            match key {
                "\"type\"" => kind = RawField::parse(Some(value)),
                "\"name\"" => name = RawField::parse(Some(value)),
                "\"description\"" => description = RawField::parse(Some(value)),
                "\"input_schema\"" => input_schema = RawField::parse(Some(value)),
                "\"strict\"" => {
                    raw_bool(value)?;
                }
                "\"cache_control\"" => {
                    if !value.starts_with('{') {
                        return None;
                    }
                    losses.add(RequestLoss::CacheControl, 1);
                }
                _ => return None,
            }
            Some(())
        })?;
        match kind {
            RawField::Missing => {}
            RawField::String(raw_kind) => {
                let kind = simple_string_value(raw_kind)?;
                if !kind.is_empty() && kind != "custom" {
                    return None;
                }
            }
            _ => return None,
        }
        let RawField::String(raw_name) = name else {
            return None;
        };
        if raw_name.len() <= 2 || !json_string_literal_valid(raw_name) {
            return None;
        }
        needs_aliases |= raw_plain_tool_name_needs_alias(raw_name);
        match description {
            RawField::Missing => {}
            RawField::String(raw) if json_string_literal_valid(raw) => {}
            _ => return None,
        }
        match input_schema {
            RawField::Missing => {}
            RawField::Object(raw) => {
                if !validate_json_strings(raw) {
                    return None;
                }
            }
            _ => return None,
        }
        count += 1;
        Some(())
    })?;
    Some((count > 0, needs_aliases))
}

#[derive(Clone)]
enum MessagesToolChoiceView<'a> {
    Auto,
    None,
    Required,
    Tool(Cow<'a, str>),
}

struct MessagesChatShape<'a> {
    messages: Vec<MessagesMessageView>,
    blocks: Vec<MessagesBlockView<'a>>,
    system_parts: usize,
    source_losses: RequestLosses,
    safety_identifier: Option<Cow<'a, str>>,
    response_format: Option<RequestFormat>,
    has_tools: bool,
    /// True when one declaration, selected choice or tool_use name needs the
    /// canonical long-name alias pass. Direct writers fall back only then.
    needs_tool_aliases: bool,
    tool_choice: Option<MessagesToolChoiceView<'a>>,
    parallel_tool_calls: Option<bool>,
    max_tokens: i64,
    top_k: Option<i64>,
    stop: Option<Vec<Cow<'a, str>>>,
    has_thinking_text: bool,
    has_sealed_thinking: bool,
    tool_error_count: usize,
    temperature: Option<&'a str>,
    top_p: Option<&'a str>,
}

fn parse_messages_tool_choice(raw: &str) -> Option<(MessagesToolChoiceView<'_>, Option<bool>)> {
    let (mut kind, mut name, mut disable) = (None, None, None);
    for_each_member(raw, |key, value| {
        match key {
            "\"type\"" => kind = Some(raw_text_value(value)?),
            "\"name\"" => name = Some(raw_text_value(value)?),
            "\"disable_parallel_tool_use\"" => disable = Some(raw_bool(value)?),
            _ => return None,
        }
        Some(())
    })?;
    let kind = kind?;
    if kind != "tool" && name.is_some() {
        return None;
    }
    let choice = match kind.as_ref() {
        "auto" => MessagesToolChoiceView::Auto,
        "none" => MessagesToolChoiceView::None,
        "any" => MessagesToolChoiceView::Required,
        "tool" => MessagesToolChoiceView::Tool(name?),
        _ => return None,
    };
    Some((choice, disable.map(|disable| !disable)))
}

fn validate_messages_chat<'a>(
    snapshot: &'a RequestSnapshot<'_>,
    rich: bool,
) -> Option<MessagesChatShape<'a>> {
    if !snapshot.field_names().all(|key| {
        matches!(
            key,
            "model"
                | "stream"
                | "max_tokens"
                | "system"
                | "messages"
                | "tools"
                | "tool_choice"
                | "thinking"
                | "output_config"
                | "temperature"
                | "top_p"
                | "top_k"
                | "stop_sequences"
                | "metadata"
                | "safety_identifier"
        )
    }) {
        return None;
    }
    let max_tokens = raw_i64(snapshot.raw_field("max_tokens")).ok()??;
    if max_tokens <= 0 {
        return None;
    }
    let mut source_losses = RequestLosses::default();
    let system_parts = validate_messages_system(snapshot.raw_field("system"), &mut source_losses)?;
    let (has_tools, mut needs_tool_aliases) = match RawField::parse(snapshot.raw_field("tools")) {
        RawField::Missing => (false, false),
        RawField::Array(raw) => validate_messages_tools(raw, &mut source_losses)?,
        _ => return None,
    };
    let (tool_choice, parallel_tool_calls) = match snapshot.raw_field("tool_choice") {
        None | Some("null") => (None, None),
        Some(raw) => {
            let (choice, parallel) = parse_messages_tool_choice(raw)?;
            if let MessagesToolChoiceView::Tool(name) = &choice {
                needs_tool_aliases |= crate::tool_names::plain_tool_name_needs_alias(name);
            }
            (Some(choice), parallel)
        }
    };
    let mut thinking = None;
    let mut unknown = UnknownFields::default();
    if let Some(raw) = snapshot.raw_field("thinking") {
        if raw != "null" {
            let value = parse_json_value(raw, "thinking").ok()?;
            thinking = decode_messages_thinking(
                &value,
                &RequestNumbers::exact(),
                &mut source_losses,
                &mut unknown,
            )
            .ok()?;
            if !unknown.finish().is_empty() {
                return None;
            }
        }
    }
    let mut response_format = None;
    if let Some(raw) = snapshot.raw_field("output_config") {
        if raw != "null" {
            let value = parse_json_value(raw, "output_config").ok()?;
            let mut ir = RequestIr {
                reasoning: thinking,
                ..RequestIr::default()
            };
            let mut probe = UnknownFields::default();
            decode_messages_output_config(&value, &mut ir, &mut probe).ok()?;
            if !probe.finish().is_empty() {
                return None;
            }
            response_format = ir.response_format;
        }
    }
    let safety_explicit = snapshot.raw_field("safety_identifier").is_some();
    let mut safety_identifier = optional_raw_text(snapshot.raw_field("safety_identifier"))?;
    if let Some(raw) = snapshot.raw_field("metadata") {
        if raw != "null" {
            let metadata = parse_json_value(raw, "metadata").ok()?;
            let metadata = metadata.as_object()?;
            if !only_keys(metadata, &["user_id"]) {
                return None;
            }
            if let Some(user_id) = metadata.get("user_id") {
                let user_id = user_id.as_str()?;
                if user_id.len() > 512 {
                    return None;
                }
                // The metadata member is validated even when an explicit
                // top-level overlay value already won. A present top-level key,
                // including null, always wins over this fallback.
                if !safety_explicit && safety_identifier.is_none() && !user_id.is_empty() {
                    safety_identifier = Some(Cow::Owned(user_id.to_string()));
                }
            }
        }
    }
    let top_k = raw_i64(snapshot.raw_field("top_k")).ok()?;
    let stop = match snapshot.raw_field("stop_sequences") {
        None | Some("null") => None,
        Some(raw) => Some(parse_stop_view(raw)?),
    };
    if matches!(snapshot.raw_field("temperature"), Some("null"))
        || matches!(snapshot.raw_field("top_p"), Some("null"))
    {
        return None;
    }
    let temperature = raw_number(snapshot.raw_field("temperature")).ok()?;
    let top_p = raw_number(snapshot.raw_field("top_p")).ok()?;
    let raw_messages = snapshot.raw_field("messages")?;
    let mut seen_calls: Vec<&str> = Vec::new();
    let mut open_calls: Vec<&str> = Vec::new();
    let mut messages = Vec::new();
    let mut blocks = Vec::new();
    let mut any = false;
    let (mut has_thinking_text, mut has_sealed_thinking) = (false, false);
    let mut tool_error_count = 0usize;
    for_each_element(raw_messages, |element| {
        any = true;
        let (role, content) = parse_messages_message(element)?;
        let block_start = blocks.len();
        match role {
            MessagesRole::System => {
                let mut parts = 0usize;
                for_each_messages_block(content, rich, |block, cache_control| {
                    blocks.push(block);
                    source_losses.add(RequestLoss::CacheControl, cache_control);
                    match block.kind {
                        MessagesBlockKind::Text(raw) => {
                            if !json_string_literal_valid(raw) {
                                return None;
                            }
                            parts += 1;
                        }
                        _ => return None,
                    }
                    Some(())
                })?;
                if parts == 0 {
                    return None;
                }
            }
            MessagesRole::User => {
                for_each_messages_block(content, rich, |block, cache_control| {
                    blocks.push(block);
                    source_losses.add(RequestLoss::CacheControl, cache_control);
                    match block.kind {
                        MessagesBlockKind::Text(raw) => {
                            if !json_string_literal_valid(raw) {
                                return None;
                            }
                        }
                        MessagesBlockKind::ToolResult {
                            id,
                            content,
                            is_error,
                        } => {
                            tool_error_count += usize::from(is_error);
                            let id = simple_string_value(id)?;
                            let position = open_calls.iter().position(|open| *open == id)?;
                            open_calls.remove(position);
                            match content {
                                RawField::Missing => {}
                                RawField::String(raw) => {
                                    if !json_string_literal_valid(raw) {
                                        return None;
                                    }
                                }
                                RawField::Array(_) => {}
                                _ => return None,
                            }
                        }
                        MessagesBlockKind::Image { .. } | MessagesBlockKind::Document { .. } => {}
                        MessagesBlockKind::ToolCall { .. } | MessagesBlockKind::Thinking { .. } => {
                            return None
                        }
                    }
                    Some(())
                })?;
            }
            MessagesRole::Assistant => {
                let mut parts = 0usize;
                for_each_messages_block(content, rich, |block, cache_control| {
                    blocks.push(block);
                    source_losses.add(RequestLoss::CacheControl, cache_control);
                    match block.kind {
                        MessagesBlockKind::Text(raw) => {
                            if !json_string_literal_valid(raw) {
                                return None;
                            }
                            parts += 1;
                        }
                        MessagesBlockKind::ToolCall { id, name, input } => {
                            if !json_string_literal_valid(name)
                                || !(validate_json_strings(input)
                                    || (rich
                                        && input.contains('\\')
                                        && public::raw::valid_override(input)))
                            {
                                return None;
                            }
                            needs_tool_aliases |= raw_plain_tool_name_needs_alias(name);
                            let id = simple_string_value(id)?;
                            if seen_calls.contains(&id) {
                                return None;
                            }
                            seen_calls.push(id);
                            open_calls.push(id);
                            parts += 1;
                        }
                        MessagesBlockKind::Thinking { text, sealed, .. } => {
                            has_thinking_text |= text.is_some();
                            has_sealed_thinking |= sealed;
                            parts += 1;
                        }
                        MessagesBlockKind::Image { .. }
                        | MessagesBlockKind::Document { .. }
                        | MessagesBlockKind::ToolResult { .. } => return None,
                    }
                    Some(())
                })?;
                if parts == 0 {
                    return None;
                }
            }
        }
        messages.push(MessagesMessageView {
            role,
            blocks: block_start..blocks.len(),
        });
        Some(())
    })?;
    if !any {
        return None;
    }
    Some(MessagesChatShape {
        messages,
        blocks,
        system_parts,
        source_losses,
        safety_identifier,
        response_format,
        has_tools,
        needs_tool_aliases,
        tool_choice,
        parallel_tool_calls,
        max_tokens,
        top_k,
        stop,
        has_thinking_text,
        has_sealed_thinking,
        tool_error_count,
        temperature,
        top_p,
    })
}

fn write_messages_text_value<W: std::io::Write>(out: &mut W, raw: &str) -> Option<()> {
    out.write_all(raw.as_bytes()).ok()
}

fn write_messages_text_blocks_joined<W: std::io::Write>(
    out: &mut W,
    raw: &str,
    separator: &[u8],
) -> Option<()> {
    out.write_all(b"\"").ok()?;
    let mut first = true;
    for_each_element(raw, |element| {
        let (raw, _) = parse_messages_text_block(element)?;
        if !first {
            out.write_all(separator).ok()?;
        }
        first = false;
        out.write_all(&raw.as_bytes()[1..raw.len() - 1]).ok()?;
        Some(())
    })?;
    out.write_all(b"\"").ok()
}

fn write_messages_tool_result_content<W: std::io::Write>(
    out: &mut W,
    content: RawField<'_>,
) -> Option<()> {
    match content {
        RawField::Missing => out.write_all(b"\"\"").ok(),
        RawField::String(raw) => write_messages_text_value(out, raw),
        RawField::Array(raw) => write_messages_text_blocks_joined(out, raw, b"\\n"),
        _ => None,
    }
}

fn write_messages_system<W: std::io::Write>(
    out: &mut W,
    snapshot: &RequestSnapshot<'_>,
    shape: &MessagesChatShape<'_>,
    first_message: &mut bool,
) -> Option<()> {
    if shape.system_parts == 0 {
        return Some(());
    }
    match RawField::parse(snapshot.raw_field("system")) {
        RawField::String(raw) => {
            if !*first_message {
                out.write_all(b",").ok()?;
            }
            *first_message = false;
            out.write_all(b"{\"role\":\"system\",\"content\":").ok()?;
            write_messages_text_value(out, raw)?;
            out.write_all(b"}").ok()?;
        }
        RawField::Array(raw) => {
            if !*first_message {
                out.write_all(b",").ok()?;
            }
            *first_message = false;
            out.write_all(b"{\"role\":\"system\",\"content\":").ok()?;
            write_messages_text_blocks_joined(out, raw, b"\\n\\n")?;
            out.write_all(b"}").ok()?;
        }
        _ => return None,
    }
    Some(())
}

fn write_messages_system_turn<W: std::io::Write>(
    out: &mut W,
    blocks: &[MessagesBlockView<'_>],
    first_message: &mut bool,
) -> Option<()> {
    if !*first_message {
        out.write_all(b",").ok()?;
    }
    *first_message = false;
    out.write_all(b"{\"role\":\"system\",\"content\":\"").ok()?;
    let mut first = true;
    for block in blocks {
        let MessagesBlockKind::Text(raw) = block.kind else {
            return None;
        };
        if !first {
            out.write_all(b"\\n\\n").ok()?;
        }
        first = false;
        out.write_all(&raw.as_bytes()[1..raw.len() - 1]).ok()?;
    }
    out.write_all(b"\"}").ok()
}

fn write_messages_user<W: std::io::Write>(
    out: &mut W,
    blocks: &[MessagesBlockView<'_>],
    first_message: &mut bool,
) -> Option<()> {
    let mut has_text = false;
    let mut has_media = false;
    for block in blocks {
        match block.kind {
            MessagesBlockKind::ToolResult {
                id,
                content,
                is_error: _,
            } => {
                if !*first_message {
                    out.write_all(b",").ok()?;
                }
                *first_message = false;
                out.write_all(b"{\"role\":\"tool\",\"tool_call_id\":")
                    .ok()?;
                out.write_all(id.as_bytes()).ok()?;
                out.write_all(b",\"content\":").ok()?;
                write_messages_tool_result_content(out, content)?;
                out.write_all(b"}").ok()?;
            }
            MessagesBlockKind::Image { .. } | MessagesBlockKind::Document { .. } => {
                has_media = true
            }
            MessagesBlockKind::Thinking { .. } | MessagesBlockKind::ToolCall { .. } => return None,
            MessagesBlockKind::Text(_) => has_text = true,
        }
    }
    if has_media || has_text {
        if !*first_message {
            out.write_all(b",").ok()?;
        }
        *first_message = false;
        out.write_all(b"{\"role\":\"user\",\"content\":").ok()?;
        if has_media {
            out.write_all(b"[").ok()?;
            let mut first = true;
            for block in blocks {
                if !matches!(
                    block.kind,
                    MessagesBlockKind::Image { .. }
                        | MessagesBlockKind::Document { .. }
                        | MessagesBlockKind::Text(_)
                ) {
                    continue;
                }
                if !first {
                    out.write_all(b",").ok()?;
                }
                first = false;
                match block.kind {
                    MessagesBlockKind::Image { source, media_type } => {
                        out.write_all(b"{\"type\":\"image_url\",\"image_url\":{\"url\":")
                            .ok()?;
                        if let Some(media_type) = media_type {
                            out.write_all(b"\"data:").ok()?;
                            out.write_all(media_type.as_bytes()).ok()?;
                            out.write_all(b";base64,").ok()?;
                            out.write_all(source.as_bytes()).ok()?;
                            out.write_all(b"\"").ok()?;
                        } else {
                            write_json_string(out, source)?;
                        }
                        out.write_all(b"}}").ok()?;
                    }
                    MessagesBlockKind::Document { source, media_type } => {
                        let Some(media_type) = media_type else {
                            // Chat has no URL document source.
                            return None;
                        };
                        if media_type != DOCUMENT_PDF {
                            // A plain-text document becomes a Chat text part.
                            return None;
                        }
                        out.write_all(b"{\"type\":\"file\",\"file\":{\"file_data\":\"data:")
                            .ok()?;
                        out.write_all(media_type.as_bytes()).ok()?;
                        out.write_all(b";base64,").ok()?;
                        out.write_all(source.as_bytes()).ok()?;
                        out.write_all(b"\",\"filename\":\"document.pdf\"}}").ok()?;
                    }
                    MessagesBlockKind::Text(raw) => {
                        out.write_all(b"{\"type\":\"text\",\"text\":").ok()?;
                        out.write_all(raw.as_bytes()).ok()?;
                        out.write_all(b"}").ok()?;
                    }
                    _ => return None,
                }
            }
            out.write_all(b"]").ok()?;
        } else {
            out.write_all(b"\"").ok()?;
            for block in blocks {
                if let MessagesBlockKind::Text(raw) = block.kind {
                    out.write_all(&raw.as_bytes()[1..raw.len() - 1]).ok()?;
                }
            }
            out.write_all(b"\"").ok()?;
        }
        out.write_all(b"}").ok()?;
    }
    Some(())
}

/// Whether a raw JSON value is already in the canonical form the general
/// encoder would produce: every object has strictly increasing, unescaped
/// member names and no string or key contains an escape that serde_json might
/// normalize. Numbers keep their exact source tokens through `RequestNumbers`,
/// so they do not block the fast path.
fn canonical_json_text(raw: &str) -> bool {
    if raw.contains('\\') {
        return false;
    }
    let mut cursor = RawJsonCursor::new(raw);
    canonical_json_value(&mut cursor).is_some() && cursor.at_end()
}

fn canonical_json_value(cursor: &mut RawJsonCursor<'_>) -> Option<()> {
    cursor.skip_space();
    match cursor.peek()? {
        b'{' => {
            cursor.expect(b'{')?;
            cursor.skip_space();
            if cursor.eat(b'}') {
                return Some(());
            }
            let mut previous: Option<&str> = None;
            loop {
                cursor.skip_space();
                let key = cursor.take_string()?;
                let name = &key[1..key.len() - 1];
                if previous.is_some_and(|previous| previous >= name) {
                    return None;
                }
                previous = Some(name);
                cursor.skip_space();
                cursor.expect(b':')?;
                canonical_json_value(cursor)?;
                cursor.skip_space();
                if cursor.eat(b',') {
                    continue;
                }
                cursor.expect(b'}')?;
                return Some(());
            }
        }
        b'[' => {
            cursor.expect(b'[')?;
            cursor.skip_space();
            if cursor.eat(b']') {
                return Some(());
            }
            loop {
                canonical_json_value(cursor)?;
                cursor.skip_space();
                if cursor.eat(b',') {
                    continue;
                }
                cursor.expect(b']')?;
                return Some(());
            }
        }
        b'"' => {
            let raw = cursor.take_string()?;
            json_string_literal_valid(raw).then_some(())
        }
        _ => cursor.skip_value(),
    }
}

/// Write `text` as the contents of a JSON string, escaping only the quote and
/// backslash bytes. The caller has already proved the text contains no
/// backslash, but keeping the branch makes the helper locally correct.
fn write_messages_assistant<W: std::io::Write>(
    out: &mut W,
    blocks: &[MessagesBlockView<'_>],
    numbers: &RequestNumbers,
    policy: &TargetPolicy<'_>,
    first_message: &mut bool,
) -> Option<()> {
    let mut has_text = false;
    let mut has_calls = false;
    let mut has_thinking_text = false;
    for block in blocks {
        match block.kind {
            MessagesBlockKind::Text(_) => has_text = true,
            MessagesBlockKind::ToolCall { .. } => has_calls = true,
            MessagesBlockKind::Thinking { text, .. } => has_thinking_text |= text.is_some(),
            MessagesBlockKind::Image { .. }
            | MessagesBlockKind::Document { .. }
            | MessagesBlockKind::ToolResult { .. } => return None,
        }
    }
    if !*first_message {
        out.write_all(b",").ok()?;
    }
    *first_message = false;
    out.write_all(b"{\"role\":\"assistant\",\"content\":")
        .ok()?;
    if has_text || !has_calls {
        out.write_all(b"\"").ok()?;
        for block in blocks {
            if let MessagesBlockKind::Text(raw) = block.kind {
                out.write_all(&raw.as_bytes()[1..raw.len() - 1]).ok()?;
            }
        }
        out.write_all(b"\"").ok()?;
    } else {
        out.write_all(b"null").ok()?;
    }
    if has_thinking_text && !policy.chat_reasoning_field.is_empty() {
        let mut first = false;
        write_key(out, &mut first, policy.chat_reasoning_field)?;
        out.write_all(b"\"").ok()?;
        let mut first = true;
        for block in blocks {
            if let MessagesBlockKind::Thinking {
                text: Some(raw), ..
            } = block.kind
            {
                if !first {
                    out.write_all(b"\\n\\n").ok()?;
                }
                first = false;
                out.write_all(&raw.as_bytes()[1..raw.len() - 1]).ok()?;
            }
        }
        out.write_all(b"\"").ok()?;
    }
    if has_calls {
        out.write_all(b",\"tool_calls\":[").ok()?;
        let mut first_call = true;
        for block in blocks {
            let MessagesBlockKind::ToolCall { id, name, input } = block.kind else {
                continue;
            };
            if !first_call {
                out.write_all(b",").ok()?;
            }
            first_call = false;
            out.write_all(b"{\"id\":").ok()?;
            out.write_all(id.as_bytes()).ok()?;
            out.write_all(b",\"type\":\"function\",\"function\":{\"name\":")
                .ok()?;
            out.write_all(name.as_bytes()).ok()?;
            out.write_all(b",\"arguments\":").ok()?;
            // The Chat shape carries arguments as a JSON string. The compact
            // raw writer sorts object keys, drops insignificant whitespace
            // (including a pretty-printed source object) and keeps exact number
            // tokens without building a `Value`. Wide objects can still use
            // the exact decoder for this subtree.
            if let Some(()) = public::raw::write_tool_arguments(out, input) {
                // Already written.
            } else {
                let input = numbers.decode(input).ok()?;
                let input = numbers.json_text(&input).ok()?;
                serde_json::to_writer(&mut *out, &input).ok()?;
            }
            out.write_all(b"}}").ok()?;
        }
        out.write_all(b"]").ok()?;
    }
    out.write_all(b"}").ok()
}

fn write_messages_tools<W: std::io::Write>(out: &mut W, raw_tools: &str) -> Option<()> {
    out.write_all(b"[").ok()?;
    let mut first = true;
    for_each_element(raw_tools, |element| {
        let mut name = RawField::Missing;
        let mut description = RawField::Missing;
        let mut input_schema = RawField::Missing;
        let mut strict = None;
        for_each_member(element, |key, value| {
            match key {
                "\"type\"" => {
                    let RawField::String(raw_kind) = RawField::parse(Some(value)) else {
                        return None;
                    };
                    let kind = simple_string_value(raw_kind)?;
                    if !kind.is_empty() && kind != "custom" {
                        return None;
                    }
                }
                "\"name\"" => name = RawField::parse(Some(value)),
                "\"description\"" => description = RawField::parse(Some(value)),
                "\"input_schema\"" => input_schema = RawField::parse(Some(value)),
                "\"strict\"" => strict = Some(raw_bool(value)?),
                "\"cache_control\"" => {
                    if !value.starts_with('{') {
                        return None;
                    }
                }
                _ => return None,
            }
            Some(())
        })?;
        let RawField::String(name) = name else {
            return None;
        };
        if !first {
            out.write_all(b",").ok()?;
        }
        first = false;
        out.write_all(b"{\"type\":\"function\",\"function\":{\"name\":")
            .ok()?;
        out.write_all(name.as_bytes()).ok()?;
        if let RawField::String(raw) = description {
            if raw.len() > 2 {
                out.write_all(b",\"description\":").ok()?;
                out.write_all(raw.as_bytes()).ok()?;
            }
        }
        out.write_all(b",\"parameters\":").ok()?;
        match input_schema {
            RawField::Missing => out.write_all(EMPTY_SCHEMA).ok()?,
            RawField::Object(raw) => out.write_all(raw.as_bytes()).ok()?,
            _ => return None,
        }
        if let Some(strict) = strict {
            out.write_all(b",\"strict\":").ok()?;
            write_bool(out, strict)?;
        }
        out.write_all(b"}}").ok()?;
        Some(())
    })?;
    out.write_all(b"]").ok()
}

/// Whether a Responses target can spell this typed reasoning effort. The
/// public writer and the canonical encoder share this predicate so an
/// override or removal cannot hide a refused intent.
fn responses_effort_exact(effort: &str, allow_max_effort: bool) -> bool {
    matches!(effort, "minimal" | "low" | "medium" | "high" | "xhigh")
        || (allow_max_effort && effort == "max")
}

/// The typed reasoning refusal for one target, independent of any top-level
/// override or removal. `None` means the target can spell the intent.
fn reasoning_refusal(
    target: Protocol,
    intent: &RequestReasoning,
    allow_max_effort: bool,
) -> Option<&'static str> {
    match (target, intent) {
        (Protocol::OpenAiChat, RequestReasoning::Budget(_)) => {
            Some("reasoning budget has no exact Chat spelling")
        }
        (Protocol::OpenAiResponses, RequestReasoning::Budget(_)) => {
            Some("reasoning budget has no exact Responses spelling")
        }
        (Protocol::OpenAiResponses, RequestReasoning::Adaptive) => {
            Some("Responses cannot express thinking without a level")
        }
        (Protocol::OpenAiResponses, RequestReasoning::Effort(effort))
            if effort != "none" && !responses_effort_exact(effort, allow_max_effort) =>
        {
            Some("reasoning effort has no exact Responses spelling")
        }
        _ => None,
    }
}

fn write_chat_reasoning<W: std::io::Write>(
    fields: &mut TargetWriter<'_, '_, W>,
    policy: &TargetPolicy<'_>,
) -> Option<()> {
    let Some(intent) = policy.intent else {
        return Some(());
    };
    if reasoning_refusal(Protocol::OpenAiChat, intent, policy.allow_max_effort).is_some() {
        return None;
    }
    match intent {
        RequestReasoning::Disabled => {
            fields.generated("reasoning_effort", |out| write_json_string(out, "none"))
        }
        RequestReasoning::Effort(effort) if effort == "none" => {
            fields.generated("reasoning_effort", |out| write_json_string(out, "none"))
        }
        RequestReasoning::Effort(effort) => {
            fields.generated("reasoning_effort", |out| write_json_string(out, effort))
        }
        RequestReasoning::Budget(_) => None,
        RequestReasoning::Adaptive => fields.generated("thinking", |out| {
            out.write_all(b"{\"type\":\"enabled\"}").ok()
        }),
    }
}

fn write_chat_stream_options<W: std::io::Write>(
    fields: &mut TargetWriter<'_, '_, W>,
    policy: &TargetPolicy<'_>,
) -> Option<()> {
    let Some(raw) = policy.override_raw("stream_options") else {
        return fields.generated("stream_options", |out| {
            out.write_all(b"{\"include_usage\":true}").ok()
        });
    };
    let mut cursor = RawJsonCursor::new(raw);
    cursor.skip_space();
    if cursor.peek() != Some(b'{') {
        // The canonical assembler owns this error category.
        return None;
    }
    fields.merged("stream_options", |out| {
        out.write_all(b"{\"include_usage\":true").ok()?;
        public::raw::members(raw, |key, value| {
            if key != "include_usage" {
                out.write_all(b",").ok()?;
                write_json_string(out, &key)?;
                out.write_all(b":").ok()?;
                out.write_all(value.as_bytes()).ok()?;
            }
            Some(())
        })?;
        out.write_all(b"}").ok()
    })
}

fn write_messages_tools_to_responses<W: std::io::Write>(
    out: &mut W,
    raw_tools: &str,
) -> Option<()> {
    out.write_all(b"[").ok()?;
    let mut first = true;
    for_each_element(raw_tools, |element| {
        let mut name = RawField::Missing;
        let mut description = RawField::Missing;
        let mut parameters = RawField::Missing;
        let mut strict = None;
        for_each_member(element, |key, value| {
            match key {
                "\"type\"" => {
                    if !matches!(simple_string_value(value)?, "" | "custom") {
                        return None;
                    }
                }
                "\"name\"" => name = RawField::parse(Some(value)),
                "\"description\"" => description = RawField::parse(Some(value)),
                "\"input_schema\"" => parameters = RawField::parse(Some(value)),
                "\"strict\"" => strict = Some(raw_bool(value)?),
                "\"cache_control\"" => {
                    if !value.starts_with('{') {
                        return None;
                    }
                }
                _ => return None,
            }
            Some(())
        })?;
        let RawField::String(name) = name else {
            return None;
        };
        if !first {
            out.write_all(b",").ok()?;
        }
        first = false;
        out.write_all(b"{\"type\":\"function\",\"name\":").ok()?;
        out.write_all(name.as_bytes()).ok()?;
        if let RawField::String(raw) = description {
            if raw.len() > 2 {
                out.write_all(b",\"description\":").ok()?;
                out.write_all(raw.as_bytes()).ok()?;
            }
        }
        out.write_all(b",\"parameters\":").ok()?;
        match parameters {
            RawField::Missing => out.write_all(EMPTY_SCHEMA).ok()?,
            RawField::Object(raw) => public::raw::write_compact_value(out, raw)?,
            _ => return None,
        }
        if let Some(strict) = strict {
            out.write_all(b",\"strict\":").ok()?;
            write_bool(out, strict)?;
        }
        out.write_all(b"}").ok()?;
        Some(())
    })?;
    out.write_all(b"]").ok()
}

fn write_arguments_string_from_object<W: std::io::Write>(out: &mut W, input: &str) -> Option<()> {
    // The borrowed scanner already validated this object (including unique
    // keys). Keep the writable raw spans instead of materializing a `Value` in
    // both the count and the write pass; non-canonical member order is sorted
    // by the compact writer, matching the exact-number fallback.
    if let Some(()) = public::raw::write_tool_arguments(out, input) {
        return Some(());
    }
    let numbers = RequestNumbers::exact();
    let value = numbers.decode(input).ok()?;
    if !value.is_object() {
        return None;
    }
    let text = numbers.json_text(&value).ok()?;
    write_json_string(out, &text)
}

fn write_messages_system_responses<W: std::io::Write>(
    out: &mut W,
    snapshot: &RequestSnapshot<'_>,
    shape: &MessagesChatShape<'_>,
) -> Option<()> {
    if shape.system_parts == 0 {
        return out.write_all(b"null").ok();
    }
    match RawField::parse(snapshot.raw_field("system")) {
        RawField::String(raw) => out.write_all(raw.as_bytes()).ok(),
        RawField::Array(raw) => write_messages_text_blocks_joined(out, raw, b"\\n\\n"),
        _ => None,
    }
}

fn write_messages_responses_input<W: std::io::Write>(
    out: &mut W,
    shape: &MessagesChatShape<'_>,
) -> Option<()> {
    out.write_all(b"[").ok()?;
    let mut first_item = true;
    for message in &shape.messages {
        let blocks = &shape.blocks[message.blocks.clone()];
        match message.role {
            MessagesRole::System => {
                if !first_item {
                    out.write_all(b",").ok()?;
                }
                first_item = false;
                out.write_all(b"{\"type\":\"message\",\"role\":\"system\",\"content\":[")
                    .ok()?;
                let mut first_part = true;
                for block in blocks {
                    let MessagesBlockKind::Text(raw) = block.kind else {
                        return None;
                    };
                    if !first_part {
                        out.write_all(b",").ok()?;
                    }
                    first_part = false;
                    out.write_all(b"{\"type\":\"input_text\",\"text\":").ok()?;
                    out.write_all(raw.as_bytes()).ok()?;
                    out.write_all(b"}").ok()?;
                }
                out.write_all(b"]}").ok()?;
            }
            MessagesRole::User => {
                let mut content_open = false;
                for block in blocks {
                    match block.kind {
                        MessagesBlockKind::Text(raw) => {
                            if !content_open {
                                if !first_item {
                                    out.write_all(b",").ok()?;
                                }
                                first_item = false;
                                content_open = true;
                                out.write_all(
                                    b"{\"type\":\"message\",\"role\":\"user\",\"content\":[",
                                )
                                .ok()?;
                            } else {
                                out.write_all(b",").ok()?;
                            }
                            out.write_all(b"{\"type\":\"input_text\",\"text\":").ok()?;
                            out.write_all(raw.as_bytes()).ok()?;
                            out.write_all(b"}").ok()?;
                        }
                        MessagesBlockKind::Image { source, media_type } => {
                            if !content_open {
                                if !first_item {
                                    out.write_all(b",").ok()?;
                                }
                                first_item = false;
                                content_open = true;
                                out.write_all(
                                    b"{\"type\":\"message\",\"role\":\"user\",\"content\":[",
                                )
                                .ok()?;
                            } else {
                                out.write_all(b",").ok()?;
                            }
                            out.write_all(b"{\"type\":\"input_image\",\"image_url\":")
                                .ok()?;
                            if let Some(media_type) = media_type {
                                out.write_all(b"\"data:").ok()?;
                                out.write_all(media_type.as_bytes()).ok()?;
                                out.write_all(b";base64,").ok()?;
                                out.write_all(source.as_bytes()).ok()?;
                                out.write_all(b"\"").ok()?;
                            } else {
                                write_json_string(out, source)?;
                            }
                            out.write_all(b"}").ok()?;
                        }
                        MessagesBlockKind::Document { source, media_type } => {
                            if !content_open {
                                if !first_item {
                                    out.write_all(b",").ok()?;
                                }
                                first_item = false;
                                content_open = true;
                                out.write_all(
                                    b"{\"type\":\"message\",\"role\":\"user\",\"content\":[",
                                )
                                .ok()?;
                            } else {
                                out.write_all(b",").ok()?;
                            }
                            out.write_all(b"{\"type\":\"input_file\",\"").ok()?;
                            if let Some(media_type) = media_type {
                                out.write_all(b"file_data\":\"data:").ok()?;
                                out.write_all(media_type.as_bytes()).ok()?;
                                out.write_all(b";base64,").ok()?;
                                out.write_all(source.as_bytes()).ok()?;
                                out.write_all(b"\"").ok()?;
                            } else {
                                out.write_all(b"file_url\":").ok()?;
                                write_json_string(out, source)?;
                            }
                            out.write_all(b"}").ok()?;
                        }
                        MessagesBlockKind::ToolResult { .. } => {
                            if content_open {
                                out.write_all(b"]}").ok()?;
                                content_open = false;
                            }
                            let MessagesBlockKind::ToolResult { id, content, .. } = block.kind
                            else {
                                unreachable!()
                            };
                            if !first_item {
                                out.write_all(b",").ok()?;
                            }
                            first_item = false;
                            out.write_all(b"{\"type\":\"function_call_output\",\"call_id\":")
                                .ok()?;
                            write_json_string(out, simple_string_value(id)?)?;
                            out.write_all(b",\"output\":").ok()?;
                            write_messages_tool_result_content(out, content)?;
                            out.write_all(b"}").ok()?;
                        }
                        MessagesBlockKind::Thinking { .. } | MessagesBlockKind::ToolCall { .. } => {
                            return None
                        }
                    }
                }
                if content_open {
                    out.write_all(b"]}").ok()?;
                }
            }
            MessagesRole::Assistant => {
                let mut content_open = false;
                for block in blocks {
                    match block.kind {
                        MessagesBlockKind::Text(raw) => {
                            if !content_open {
                                if !first_item {
                                    out.write_all(b",").ok()?;
                                }
                                first_item = false;
                                content_open = true;
                                out.write_all(
                                    b"{\"type\":\"message\",\"role\":\"assistant\",\"content\":[",
                                )
                                .ok()?;
                            } else {
                                out.write_all(b",").ok()?;
                            }
                            out.write_all(b"{\"type\":\"output_text\",\"text\":").ok()?;
                            out.write_all(raw.as_bytes()).ok()?;
                            out.write_all(b"}").ok()?;
                        }
                        MessagesBlockKind::Thinking { .. } => {}
                        MessagesBlockKind::ToolCall { id, name, input } => {
                            if content_open {
                                out.write_all(b"]}").ok()?;
                                content_open = false;
                            }
                            if !first_item {
                                out.write_all(b",").ok()?;
                            }
                            first_item = false;
                            out.write_all(b"{\"type\":\"function_call\",\"call_id\":")
                                .ok()?;
                            write_json_string(out, simple_string_value(id)?)?;
                            out.write_all(b",\"name\":").ok()?;
                            write_json_string(out, simple_string_value(name)?)?;
                            out.write_all(b",\"arguments\":").ok()?;
                            write_arguments_string_from_object(out, input)?;
                            out.write_all(b"}").ok()?;
                        }
                        MessagesBlockKind::Image { .. }
                        | MessagesBlockKind::Document { .. }
                        | MessagesBlockKind::ToolResult { .. } => return None,
                    }
                }
                if content_open {
                    out.write_all(b"]}").ok()?;
                }
            }
        }
    }
    out.write_all(b"]").ok()
}

fn write_messages_responses<W: std::io::Write>(
    out: &mut W,
    snapshot: &RequestSnapshot<'_>,
    policy: &TargetPolicy<'_>,
    shape: &MessagesChatShape<'_>,
) -> Option<()> {
    if shape.top_k.is_some() || shape.stop.is_some() {
        return None;
    }
    out.write_all(b"{").ok()?;
    let mut fields = TargetWriter::new(out, policy, RESPONSES_TARGET_KEYS);
    fields.required("model", |out| write_json_string(out, policy.model))?;
    if shape.system_parts > 0 {
        fields.generated("instructions", |out| {
            write_messages_system_responses(out, snapshot, shape)
        })?;
    }
    fields.generated("input", |out| write_messages_responses_input(out, shape))?;
    if shape.has_tools {
        fields.generated("tools", |out| {
            write_messages_tools_to_responses(out, snapshot.raw_field("tools")?)
        })?;
    }
    if let Some(choice) = &shape.tool_choice {
        fields.generated("tool_choice", |out| {
            write_responses_tool_choice_view(out, choice)
        })?;
    }
    if let Some(parallel) = shape.parallel_tool_calls {
        fields.generated("parallel_tool_calls", |out| write_bool(out, parallel))?;
    }
    fields.write_max(
        "max_output_tokens",
        Some(policy.max_tokens_override.unwrap_or(shape.max_tokens)),
    )?;
    if let Some(value) = &shape.safety_identifier {
        fields.generated("safety_identifier", |out| write_json_string(out, value))?;
    }
    if let Some(format) = &shape.response_format {
        fields.generated("text", |out| {
            out.write_all(b"{\"format\":").ok()?;
            write_request_format_responses(out, format)?;
            out.write_all(b"}").ok()
        })?;
    }
    if let Some(raw) = shape.temperature {
        fields.generated_raw("temperature", raw)?;
    }
    if let Some(raw) = shape.top_p {
        fields.generated_raw("top_p", raw)?;
    }
    write_responses_reasoning(&mut fields, policy)?;
    fields.required("stream", |out| write_bool(out, policy.stream))?;
    fields.generated("store", |out| out.write_all(b"false").ok())?;
    fields.finish()?;
    out.write_all(b"}").ok()
}

fn write_request_format_chat<W: std::io::Write>(out: &mut W, format: &RequestFormat) -> Option<()> {
    out.write_all(b"{\"type\":\"json_schema\",\"json_schema\":{\"name\":")
        .ok()?;
    write_json_string(out, &schema_name(format))?;
    if !format.description.is_empty() {
        out.write_all(b",\"description\":").ok()?;
        write_json_string(out, &format.description)?;
    }
    if let Some(schema) = &format.schema {
        out.write_all(b",\"schema\":").ok()?;
        serde_json::to_writer(&mut *out, schema).ok()?;
    }
    if let Some(strict) = format.strict {
        out.write_all(b",\"strict\":").ok()?;
        write_bool(out, strict)?;
    }
    out.write_all(b"}}").ok()
}

fn write_request_format_responses<W: std::io::Write>(
    out: &mut W,
    format: &RequestFormat,
) -> Option<()> {
    out.write_all(b"{\"type\":\"json_schema\",\"name\":").ok()?;
    write_json_string(out, &schema_name(format))?;
    if !format.description.is_empty() {
        out.write_all(b",\"description\":").ok()?;
        write_json_string(out, &format.description)?;
    }
    if let Some(schema) = &format.schema {
        out.write_all(b",\"schema\":").ok()?;
        serde_json::to_writer(&mut *out, schema).ok()?;
    }
    if let Some(strict) = format.strict {
        out.write_all(b",\"strict\":").ok()?;
        write_bool(out, strict)?;
    }
    out.write_all(b"}").ok()
}

fn write_messages_chat<W: std::io::Write>(
    out: &mut W,
    snapshot: &RequestSnapshot<'_>,
    policy: &TargetPolicy<'_>,
    numbers: &RequestNumbers,
    shape: &MessagesChatShape<'_>,
) -> Option<()> {
    // Chat has no exact spelling for top-k sampling.
    if shape.top_k.is_some() {
        return None;
    }
    out.write_all(b"{").ok()?;
    let mut fields = TargetWriter::new(out, policy, CHAT_TARGET_KEYS);
    fields.required("model", |out| write_json_string(out, policy.model))?;
    fields.generated("messages", |out| {
        out.write_all(b"[").ok()?;
        let mut first_message = true;
        write_messages_system(out, snapshot, shape, &mut first_message)?;
        for message in &shape.messages {
            let blocks = &shape.blocks[message.blocks.clone()];
            match message.role {
                MessagesRole::System => {
                    write_messages_system_turn(out, blocks, &mut first_message)?;
                }
                MessagesRole::User => {
                    write_messages_user(out, blocks, &mut first_message)?;
                }
                MessagesRole::Assistant => {
                    write_messages_assistant(out, blocks, numbers, policy, &mut first_message)?;
                }
            }
        }
        out.write_all(b"]").ok()?;
        Some(())
    })?;
    if shape.has_tools {
        fields.generated("tools", |out| {
            write_messages_tools(out, snapshot.raw_field("tools")?)
        })?;
    }
    if let Some(choice) = &shape.tool_choice {
        fields.generated("tool_choice", |out| {
            write_chat_tool_choice_view(out, choice)
        })?;
    }
    if let Some(parallel) = shape.parallel_tool_calls {
        fields.generated("parallel_tool_calls", |out| write_bool(out, parallel))?;
    }
    fields.write_max(
        "max_tokens",
        Some(policy.max_tokens_override.unwrap_or(shape.max_tokens)),
    )?;
    if let Some(value) = &shape.safety_identifier {
        fields.generated("safety_identifier", |out| write_json_string(out, value))?;
    }
    if let Some(format) = &shape.response_format {
        fields.generated("response_format", |out| {
            write_request_format_chat(out, format)
        })?;
    }
    if let Some(raw) = shape.temperature {
        fields.generated_raw("temperature", raw)?;
    }
    if let Some(raw) = shape.top_p {
        fields.generated_raw("top_p", raw)?;
    }
    if let Some(stop) = &shape.stop {
        fields.generated("stop", |out| {
            out.write_all(b"[").ok()?;
            let mut first = true;
            for value in stop {
                if !first {
                    out.write_all(b",").ok()?;
                }
                first = false;
                write_json_string(out, value)?;
            }
            out.write_all(b"]").ok()
        })?;
    }
    write_chat_reasoning(&mut fields, policy)?;
    fields.required("stream", |out| write_bool(out, policy.stream))?;
    if policy.stream {
        write_chat_stream_options(&mut fields, policy)?;
    } else {
        fields.suppress("stream_options");
    }
    fields.finish()?;
    out.write_all(b"}").ok()
}

fn write_chat_tools_to_messages<W: std::io::Write>(out: &mut W, raw_tools: &str) -> Option<()> {
    out.write_all(b"[").ok()?;
    let mut first = true;
    for_each_element(raw_tools, |element| {
        let mut function = None;
        for_each_member(element, |key, value| {
            match key {
                "\"type\"" => {
                    if simple_string_value(value)? != "function" {
                        return None;
                    }
                }
                "\"function\"" => function = Some(value),
                _ => return None,
            }
            Some(())
        })?;
        let mut name = RawField::Missing;
        let mut description = RawField::Missing;
        let mut parameters = RawField::Missing;
        let mut strict = None;
        for_each_member(function?, |key, value| {
            match key {
                "\"name\"" => name = RawField::parse(Some(value)),
                "\"description\"" => description = RawField::parse(Some(value)),
                "\"parameters\"" => parameters = RawField::parse(Some(value)),
                "\"strict\"" => strict = Some(raw_bool(value)?),
                _ => return None,
            }
            Some(())
        })?;
        // Messages has no spelling for a strict function tool.
        if strict == Some(true) {
            return None;
        }
        let RawField::String(name) = name else {
            return None;
        };
        if !first {
            out.write_all(b",").ok()?;
        }
        first = false;
        out.write_all(b"{\"name\":").ok()?;
        out.write_all(name.as_bytes()).ok()?;
        if let RawField::String(raw) = description {
            if raw.len() > 2 {
                out.write_all(b",\"description\":").ok()?;
                out.write_all(raw.as_bytes()).ok()?;
            }
        }
        out.write_all(b",\"input_schema\":").ok()?;
        match parameters {
            RawField::Missing => out.write_all(EMPTY_SCHEMA).ok()?,
            RawField::Object(raw) => public::raw::write_compact_value(out, raw)?,
            _ => return None,
        }
        out.write_all(b"}").ok()?;
        Some(())
    })?;
    out.write_all(b"]").ok()
}

fn decode_json_string_into(raw: &str, out: &mut Vec<u8>) -> Option<()> {
    let bytes = raw.as_bytes();
    let end = bytes.len().checked_sub(1)?;
    if bytes.first() != Some(&b'"') || bytes.get(end) != Some(&b'"') {
        return None;
    }
    out.clear();
    let mut index = 1usize;
    while index < end {
        match bytes[index] {
            b'\\' => {
                index += 1;
                let escaped = *bytes.get(index)?;
                index += 1;
                match escaped {
                    b'"' => out.push(b'"'),
                    b'\\' => out.push(b'\\'),
                    b'/' => out.push(b'/'),
                    b'b' => out.push(0x08),
                    b'f' => out.push(0x0c),
                    b'n' => out.push(b'\n'),
                    b'r' => out.push(b'\r'),
                    b't' => out.push(b'\t'),
                    b'u' => {
                        let code = hex4(bytes, index, end)?;
                        index += 4;
                        let code = if (0xd800..=0xdbff).contains(&code) {
                            if bytes.get(index) != Some(&b'\\')
                                || bytes.get(index + 1) != Some(&b'u')
                            {
                                return None;
                            }
                            let low = hex4(bytes, index + 2, end)?;
                            if !(0xdc00..=0xdfff).contains(&low) {
                                return None;
                            }
                            index += 6;
                            0x10000 + ((u32::from(code) - 0xd800) << 10) + (u32::from(low) - 0xdc00)
                        } else if (0xdc00..=0xdfff).contains(&code) {
                            return None;
                        } else {
                            u32::from(code)
                        };
                        let mut encoded = [0u8; 4];
                        out.extend_from_slice(
                            char::from_u32(code)?.encode_utf8(&mut encoded).as_bytes(),
                        );
                    }
                    _ => return None,
                }
            }
            byte if byte < 0x20 => return None,
            byte => {
                out.push(byte);
                index += 1;
            }
        }
    }
    Some(())
}

fn write_chat_arguments_object<W: std::io::Write>(
    out: &mut W,
    arguments: Option<&str>,
    scratch: &mut Vec<u8>,
) -> Option<()> {
    let Some(raw) = arguments else {
        return out.write_all(b"{}").ok();
    };
    // Chat/Responses carry tool arguments as a JSON string, so the admissible
    // object bytes are the decoded string contents, not the escaped literal.
    decode_json_string_into(raw, scratch)?;
    let content = std::str::from_utf8(scratch).ok()?;
    if content.trim().is_empty() {
        return out.write_all(b"{}").ok();
    }
    if canonical_json_text(content) {
        return public::raw::write_compact_value(out, content);
    }
    let numbers = RequestNumbers::exact();
    let value = numbers.decode(content).ok()?;
    if !value.is_object() {
        return None;
    }
    write_request_value(out, &value, &numbers).ok()
}

fn write_chat_tool_choice_view<W: std::io::Write>(
    out: &mut W,
    choice: &MessagesToolChoiceView<'_>,
) -> Option<()> {
    match choice {
        MessagesToolChoiceView::Auto => out.write_all(b"\"auto\"").ok(),
        MessagesToolChoiceView::None => out.write_all(b"\"none\"").ok(),
        MessagesToolChoiceView::Required => out.write_all(b"\"required\"").ok(),
        MessagesToolChoiceView::Tool(name) => {
            out.write_all(b"{\"type\":\"function\",\"function\":{\"name\":")
                .ok()?;
            write_json_string(out, name)?;
            out.write_all(b"}}").ok()
        }
    }
}

fn write_chat_tool_choice_openai<W: std::io::Write>(
    out: &mut W,
    choice: &ToolChoiceView<'_>,
) -> Option<()> {
    match choice {
        ToolChoiceView::Auto => out.write_all(b"\"auto\"").ok(),
        ToolChoiceView::None => out.write_all(b"\"none\"").ok(),
        ToolChoiceView::Required => out.write_all(b"\"required\"").ok(),
        ToolChoiceView::Tool(name) => {
            out.write_all(b"{\"type\":\"function\",\"function\":{\"name\":")
                .ok()?;
            write_json_string(out, name)?;
            out.write_all(b"}}").ok()
        }
    }
}

fn write_chat_format_view<W: std::io::Write>(out: &mut W, format: &OpenAiFormat<'_>) -> Option<()> {
    out.write_all(b"{\"type\":").ok()?;
    write_json_string(
        out,
        match format.kind {
            RequestFormatKind::Text => "text",
            RequestFormatKind::JsonObject => "json_object",
            RequestFormatKind::JsonSchema => "json_schema",
        },
    )?;
    if format.kind == RequestFormatKind::JsonSchema {
        let name = if format.name.is_empty() {
            "response"
        } else {
            &format.name
        };
        out.write_all(b",\"json_schema\":{\"name\":").ok()?;
        write_json_string(out, name)?;
        if !format.description.is_empty() {
            out.write_all(b",\"description\":").ok()?;
            write_json_string(out, &format.description)?;
        }
        if let Some(schema) = format.schema {
            out.write_all(b",\"schema\":").ok()?;
            public::raw::write_compact_value(out, schema)?;
        }
        if let Some(strict) = format.strict {
            out.write_all(b",\"strict\":").ok()?;
            write_bool(out, strict)?;
        }
        out.write_all(b"}").ok()?;
    }
    out.write_all(b"}").ok()
}

fn write_responses_tool_choice_view<W: std::io::Write>(
    out: &mut W,
    choice: &MessagesToolChoiceView<'_>,
) -> Option<()> {
    match choice {
        MessagesToolChoiceView::Auto => out.write_all(b"\"auto\"").ok(),
        MessagesToolChoiceView::None => out.write_all(b"\"none\"").ok(),
        MessagesToolChoiceView::Required => out.write_all(b"\"required\"").ok(),
        MessagesToolChoiceView::Tool(name) => {
            out.write_all(b"{\"type\":\"function\",\"name\":").ok()?;
            write_json_string(out, name)?;
            out.write_all(b"}").ok()
        }
    }
}

fn write_messages_choice<W: std::io::Write>(
    out: &mut W,
    kind: &str,
    name: Option<&str>,
    disable_parallel: bool,
) -> Option<()> {
    out.write_all(b"{").ok()?;
    let mut first = true;
    write_key(out, &mut first, "type")?;
    write_json_string(out, kind)?;
    if let Some(name) = name {
        write_key(out, &mut first, "name")?;
        write_json_string(out, name)?;
    }
    if disable_parallel {
        write_key(out, &mut first, "disable_parallel_tool_use")?;
        out.write_all(b"true").ok()?;
    }
    out.write_all(b"}").ok()
}

fn write_messages_tool_choice<W: std::io::Write>(
    out: &mut W,
    choice: &ToolChoiceView<'_>,
    disable_parallel: bool,
) -> Option<()> {
    let (kind, name) = match choice {
        ToolChoiceView::Auto => ("auto", None),
        ToolChoiceView::None => ("none", None),
        ToolChoiceView::Required => ("any", None),
        ToolChoiceView::Tool(name) => ("tool", Some(name.as_ref())),
    };
    write_messages_choice(out, kind, name, disable_parallel)
}

fn write_messages_reasoning<W: std::io::Write>(
    fields: &mut TargetWriter<'_, '_, W>,
    policy: &TargetPolicy<'_>,
    format: Option<&OpenAiFormat<'_>>,
) -> Option<()> {
    let mut needs_output_config = false;
    match policy.intent {
        Some(RequestReasoning::Disabled) => {
            fields.generated("thinking", |out| {
                out.write_all(b"{\"type\":\"disabled\"}").ok()
            })?;
        }
        Some(RequestReasoning::Budget(budget)) => {
            if *budget < 1024 {
                return None;
            }
            fields.generated("thinking", |out| {
                out.write_all(b"{\"type\":\"enabled\",\"budget_tokens\":")
                    .ok()?;
                write_i64(out, *budget)?;
                out.write_all(b"}").ok()
            })?;
        }
        Some(RequestReasoning::Effort(effort)) if effort == "none" => {
            fields.generated("thinking", |out| {
                out.write_all(b"{\"type\":\"disabled\"}").ok()
            })?;
        }
        Some(RequestReasoning::Effort(effort)) => {
            if !matches!(effort.as_str(), "low" | "medium" | "high" | "xhigh" | "max") {
                return None;
            }
            fields.generated("thinking", |out| {
                out.write_all(b"{\"type\":\"adaptive\"}").ok()
            })?;
            needs_output_config = true;
        }
        Some(RequestReasoning::Adaptive) => {
            fields.generated("thinking", |out| {
                out.write_all(b"{\"type\":\"adaptive\"}").ok()
            })?;
        }
        None => {}
    }
    let format = match format {
        Some(format) if format.kind == RequestFormatKind::JsonSchema => Some(format),
        Some(format) if format.kind == RequestFormatKind::Text => None,
        Some(_) => return None,
        None => None,
    };
    if !needs_output_config && format.is_none() {
        return Some(());
    }
    fields.generated("output_config", |out| {
        out.write_all(b"{").ok()?;
        let mut first = true;
        if let Some(RequestReasoning::Effort(effort)) = policy.intent {
            write_key(out, &mut first, "effort")?;
            write_json_string(out, effort)?;
        }
        if let Some(format) = format {
            write_key(out, &mut first, "format")?;
            out.write_all(b"{\"type\":\"json_schema\"").ok()?;
            if let Some(schema) = format.schema {
                out.write_all(b",\"schema\":").ok()?;
                public::raw::write_compact_value(out, schema)?;
            }
            out.write_all(b"}").ok()?;
        }
        out.write_all(b"}").ok()
    })
}

fn messages_reasoning_on(policy: &TargetPolicy<'_>) -> bool {
    match policy.intent {
        Some(RequestReasoning::Disabled) => false,
        Some(RequestReasoning::Effort(effort)) => effort != "none",
        Some(RequestReasoning::Budget(_) | RequestReasoning::Adaptive) => true,
        None => false,
    }
}

struct ChatMessagesWriter<'a, W: std::io::Write> {
    out: &'a mut W,
    first_message: bool,
    open: Option<MessagesRole>,
}

impl<'a, W: std::io::Write> ChatMessagesWriter<'a, W> {
    fn begin(&mut self, role: MessagesRole) -> Option<()> {
        if self.open == Some(role) {
            return self.out.write_all(b",").ok();
        }
        self.end();
        if !self.first_message {
            self.out.write_all(b",").ok()?;
        }
        self.first_message = false;
        self.out.write_all(b"{\"role\":").ok()?;
        write_json_string(
            self.out,
            match role {
                MessagesRole::System => "system",
                MessagesRole::User => "user",
                MessagesRole::Assistant => "assistant",
            },
        )?;
        self.out.write_all(b",\"content\":[").ok()?;
        self.open = Some(role);
        Some(())
    }

    fn end(&mut self) {
        if self.open.take().is_some() {
            let _ = self.out.write_all(b"]}");
        }
    }

    fn finish(mut self) -> Option<()> {
        self.end();
        self.out.write_all(b"]").ok()
    }
}

fn write_chat_to_messages_messages<W: std::io::Write>(
    out: &mut W,
    shape: &ChatResponsesShape<'_>,
) -> Option<()> {
    out.write_all(b"[").ok()?;
    let mut scratch = Vec::new();
    let mut writer = ChatMessagesWriter {
        out,
        first_message: true,
        open: None,
    };
    for (index, message) in shape.messages.iter().enumerate() {
        let seen_conversation = shape.messages[..index]
            .iter()
            .any(|message| message.role != ChatMessageRole::System);
        match message.role {
            ChatMessageRole::System => {
                if !seen_conversation {
                    continue;
                }
                let raw = message.content?;
                if !json_string_literal_valid(raw) {
                    return None;
                }
                writer.begin(MessagesRole::System)?;
                writer.out.write_all(b"{\"type\":\"text\",\"text\":").ok()?;
                writer.out.write_all(raw.as_bytes()).ok()?;
                writer.out.write_all(b"}").ok()?;
            }
            ChatMessageRole::User => {
                let raw = message.content?;
                let start = message.parts_start as usize;
                let end = start + message.parts_len as usize;
                let has_block = if raw.starts_with('[') {
                    shape.user_parts[start..end]
                        .iter()
                        .any(|part| !matches!(part, OpenAiUserPart::Text(text) if *text == "\"\""))
                } else {
                    raw != "\"\""
                };
                if !has_block {
                    continue;
                }
                writer.begin(MessagesRole::User)?;
                let mut first_block = true;
                let mut open_block = |writer: &mut ChatMessagesWriter<'_, W>| -> Option<()> {
                    if !std::mem::take(&mut first_block) {
                        writer.out.write_all(b",").ok()?;
                    }
                    Some(())
                };
                if raw.starts_with('[') {
                    for part in &shape.user_parts[start..end] {
                        match part {
                            OpenAiUserPart::Text(raw) if raw.len() > 2 => {
                                open_block(&mut writer)?;
                                writer.out.write_all(b"{\"type\":\"text\",\"text\":").ok()?;
                                writer.out.write_all(raw.as_bytes()).ok()?;
                                writer.out.write_all(b"}").ok()?;
                            }
                            OpenAiUserPart::Text(_) => {}
                            OpenAiUserPart::Image(image) => {
                                if !image.detail.is_empty() {
                                    return None;
                                }
                                open_block(&mut writer)?;
                                writer
                                    .out
                                    .write_all(b"{\"type\":\"image\",\"source\":{")
                                    .ok()?;
                                if !image.url.is_empty() {
                                    writer.out.write_all(b"\"type\":\"url\",\"url\":").ok()?;
                                    write_json_string(writer.out, image.url)?;
                                } else {
                                    writer
                                        .out
                                        .write_all(b"\"type\":\"base64\",\"media_type\":")
                                        .ok()?;
                                    write_json_string(writer.out, image.media_type)?;
                                    writer.out.write_all(b",\"data\":").ok()?;
                                    write_json_string(writer.out, image.data)?;
                                }
                                writer.out.write_all(b"}}").ok()?;
                            }
                            OpenAiUserPart::Document(document) => {
                                if !document.detail.is_empty() {
                                    return None;
                                }
                                open_block(&mut writer)?;
                                writer
                                    .out
                                    .write_all(b"{\"type\":\"document\",\"source\":{")
                                    .ok()?;
                                if !document.url.is_empty() {
                                    writer.out.write_all(b"\"type\":\"url\",\"url\":").ok()?;
                                    write_json_string(writer.out, document.url)?;
                                } else {
                                    writer
                                        .out
                                        .write_all(b"\"type\":\"base64\",\"media_type\":")
                                        .ok()?;
                                    write_json_string(writer.out, document.media_type)?;
                                    writer.out.write_all(b",\"data\":").ok()?;
                                    write_json_string(writer.out, document.data)?;
                                }
                                writer.out.write_all(b"}").ok()?;
                                if !document.filename.is_empty() {
                                    writer.out.write_all(b",\"title\":").ok()?;
                                    write_json_string(writer.out, document.filename)?;
                                }
                                writer.out.write_all(b"}").ok()?;
                            }
                        }
                    }
                } else {
                    writer.out.write_all(b"{\"type\":\"text\",\"text\":").ok()?;
                    writer.out.write_all(raw.as_bytes()).ok()?;
                    writer.out.write_all(b"}").ok()?;
                }
            }
            ChatMessageRole::Assistant => {
                let refusal = shape
                    .refusals
                    .iter()
                    .find_map(|(message, text)| (*message == index).then_some(*text));
                let mut texts = chat_assistant_texts(message, &shape.user_parts)
                    .chain(refusal)
                    .filter(|raw| *raw != "\"\"")
                    .peekable();
                if texts.peek().is_none() && message.calls.is_empty() {
                    continue;
                }
                writer.begin(MessagesRole::Assistant)?;
                let mut first_block = true;
                let mut open_block = |writer: &mut ChatMessagesWriter<'_, W>| -> Option<()> {
                    if !std::mem::take(&mut first_block) {
                        writer.out.write_all(b",").ok()?;
                    }
                    Some(())
                };
                for raw in texts {
                    open_block(&mut writer)?;
                    writer.out.write_all(b"{\"type\":\"text\",\"text\":").ok()?;
                    writer.out.write_all(raw.as_bytes()).ok()?;
                    writer.out.write_all(b"}").ok()?;
                }
                if message.tool_calls.is_some() {
                    for call in &shape.calls[message.calls.clone()] {
                        open_block(&mut writer)?;
                        writer
                            .out
                            .write_all(b"{\"type\":\"tool_use\",\"id\":")
                            .ok()?;
                        write_json_string(writer.out, call.id)?;
                        writer.out.write_all(b",\"name\":").ok()?;
                        writer.out.write_all(call.name.as_bytes()).ok()?;
                        writer.out.write_all(b",\"input\":").ok()?;
                        write_chat_arguments_object(writer.out, call.arguments, &mut scratch)?;
                        writer.out.write_all(b"}").ok()?;
                    }
                }
            }
            ChatMessageRole::Tool => {
                writer.begin(MessagesRole::User)?;
                writer
                    .out
                    .write_all(b"{\"type\":\"tool_result\",\"tool_use_id\":")
                    .ok()?;
                write_json_string(writer.out, simple_string_value(message.tool_call_id?)?)?;
                writer.out.write_all(b",\"content\":").ok()?;
                match message.content {
                    Some(raw) => writer.out.write_all(raw.as_bytes()).ok()?,
                    None => writer.out.write_all(b"\"\"").ok()?,
                }
                writer.out.write_all(b"}").ok()?;
            }
        }
    }
    writer.finish()
}

fn write_chat_messages<W: std::io::Write>(
    out: &mut W,
    snapshot: &RequestSnapshot<'_>,
    policy: &TargetPolicy<'_>,
    shape: &ChatResponsesShape<'_>,
) -> Option<()> {
    if shape.seed.is_some()
        || shape.presence_penalty.is_some()
        || shape.frequency_penalty.is_some()
        || shape
            .response_format
            .as_ref()
            .is_some_and(|format| format.kind != RequestFormatKind::Text)
        || (messages_reasoning_on(policy)
            && (shape.temperature.is_some() || shape.top_p.is_some() || shape.top_k.is_some()))
    {
        return None;
    }
    let max_tokens = policy
        .max_tokens_override
        .or(shape.max_tokens)
        .or(policy.default_max_tokens);
    out.write_all(b"{").ok()?;
    let mut fields = TargetWriter::new(out, policy, MESSAGES_TARGET_KEYS);
    fields.required("model", |out| write_json_string(out, policy.model))?;
    if shape.system_parts > 0 {
        fields.generated("system", |out| {
            write_chat_system_instructions(out, &shape.messages)
        })?;
    }
    fields.generated("messages", |out| {
        write_chat_to_messages_messages(out, shape)
    })?;
    if shape.has_tools {
        fields.generated("tools", |out| {
            write_chat_tools_to_messages(out, snapshot.raw_field("tools")?)
        })?;
    }
    let disable_parallel = shape.parallel_tool_calls == Some(false) && shape.has_tools;
    if let Some(choice) = &shape.tool_choice {
        fields.generated("tool_choice", |out| {
            write_messages_tool_choice(out, choice, disable_parallel)
        })?;
    } else if disable_parallel {
        fields.generated("tool_choice", |out| {
            write_messages_tool_choice(out, &ToolChoiceView::Auto, true)
        })?;
    }
    fields.write_max("max_tokens", max_tokens)?;
    if let Some(raw) = shape.temperature {
        fields.generated_raw("temperature", raw)?;
    }
    if let Some(raw) = shape.top_p {
        fields.generated_raw("top_p", raw)?;
    }
    if let Some(top_k) = shape.top_k {
        fields.generated("top_k", |out| write_i64(out, top_k))?;
    }
    if let Some(stop) = &shape.stop {
        fields.generated("stop_sequences", |out| {
            out.write_all(b"[").ok()?;
            let mut first = true;
            for value in stop {
                if !first {
                    out.write_all(b",").ok()?;
                }
                first = false;
                write_json_string(out, value)?;
            }
            out.write_all(b"]").ok()
        })?;
    }
    write_messages_reasoning(&mut fields, policy, shape.response_format.as_ref())?;
    fields.required("stream", |out| write_bool(out, policy.stream))?;
    fields.finish()?;
    out.write_all(b"}").ok()
}

fn messages_to_chat_shape<'a>(
    snapshot: &'a RequestSnapshot<'_>,
    policy: &TargetPolicy<'_>,
) -> Option<Result<MessagesChatShape<'a>, RequestConversionError>> {
    let shape = validate_messages_chat(snapshot, false)?;
    if policy.body_stream != policy.stream {
        return Some(Err(RequestConversionError::StreamChanged));
    }
    let max_tokens = policy.max_tokens_override.unwrap_or(shape.max_tokens);
    if max_tokens < 1 || policy.output_limit.is_some_and(|limit| max_tokens > limit) {
        return Some(Err(RequestConversionError::MissingMaxTokens));
    }
    Some(Ok(shape))
}

fn convert_messages_to_chat_raw(
    snapshot: &RequestSnapshot<'_>,
    policy: &TargetPolicy<'_>,
    plain_tool_aliases: bool,
) -> Option<Result<ConvertedRequest, RequestConversionFailure>> {
    let shape = match messages_to_chat_shape(snapshot, policy)? {
        Ok(shape) => shape,
        Err(error) => return Some(Err(error.into())),
    };
    if plain_tool_aliases && shape.needs_tool_aliases {
        // Long ordinary Messages names need the canonical reversible alias
        // pass; short requests keep the borrowed allocation profile.
        return None;
    }
    let mut body = RawOutput::new(snapshot.body_len(), policy.hard_cap);
    let numbers = RequestNumbers::exact();
    write_messages_chat(&mut body, snapshot, policy, &numbers, &shape)?;
    // See the Chat writer: only the general encoder may decide TooLarge once
    // the canonical form is shorter than the borrowed spans.
    let body = body.finish()?;
    let mut losses = shape.source_losses;
    if shape.has_thinking_text && policy.chat_reasoning_field.is_empty() {
        losses.add(RequestLoss::Thinking, 1);
    }
    if shape.has_sealed_thinking {
        losses.add(RequestLoss::ThinkingSignature, 1);
    }
    losses.add(RequestLoss::ToolError, shape.tool_error_count);
    Some(Ok(ConvertedRequest {
        body,
        dropped_hints: losses.hint_field,
        losses,
        tool_names: crate::tool_names::ToolNameMap::default(),
        unknown_fields: Vec::new(),
    }))
}

#[derive(Clone)]
struct BorrowedFunctionTool<'a> {
    name: Cow<'a, str>,
    description: Option<&'a str>,
    parameters: Option<&'a str>,
    strict: Option<bool>,
}

#[derive(Clone)]
enum ResponsesTools<'a> {
    /// Ordinary function tools keep their admitted raw array. This is the
    /// zero-allocation fast lane; the flattened representation is used only
    /// when a namespace declaration requires an alias mapping.
    Raw(&'a str),
    Flattened(Vec<BorrowedFunctionTool<'a>>),
}

impl ResponsesTools<'_> {
    fn is_empty(&self) -> bool {
        match self {
            Self::Raw(raw) => raw.is_empty(),
            Self::Flattened(tools) => tools.is_empty(),
        }
    }
}

#[derive(Clone)]
enum ResponsesChatItem<'a> {
    System(&'a str),
    /// A user message and the range of its validated parts in
    /// `ResponsesChatShape::user_parts`. String content has an empty range.
    User(&'a str, std::ops::Range<usize>),
    Assistant(&'a str),
    Thinking {
        text: Option<Cow<'a, str>>,
        id: Option<&'a str>,
        opaque: Option<&'a str>,
        sealed: bool,
    },
    Call {
        id: &'a str,
        name: Cow<'a, str>,
        arguments: Option<&'a str>,
    },
    Output {
        call_id: &'a str,
        output: &'a str,
    },
    /// A compaction item. It is dropped and counted, and stays invisible to
    /// every message writer.
    Compaction,
}

struct ResponsesChatShape<'a> {
    items: Vec<ResponsesChatItem<'a>>,
    /// Parsed user content parts, indexed by each `User` item's range.
    user_parts: Vec<OpenAiUserPart<'a>>,
    instructions: Option<&'a str>,
    tools: Option<ResponsesTools<'a>>,
    tool_choice: Option<ToolChoiceView<'a>>,
    max_tokens: Option<i64>,
    temperature: Option<&'a str>,
    top_p: Option<&'a str>,
    parallel_tool_calls: Option<bool>,
    store: Option<bool>,
    reasoning_summary: Option<Cow<'a, str>>,
    response_format: Option<OpenAiFormat<'a>>,
    verbosity: Option<Cow<'a, str>>,
    prompt_cache_key: Option<Cow<'a, str>>,
    prompt_cache_options: Option<Value>,
    prompt_cache_retention: Option<Cow<'a, str>>,
    safety_identifier: Option<Cow<'a, str>>,
    user: Option<Cow<'a, str>>,
    metadata: Option<&'a str>,
    client_metadata: Option<&'a str>,
    service_tier: Option<Cow<'a, str>>,
    include_encrypted: bool,
    has_thinking_text: bool,
    has_sealed_thinking: bool,
    tool_names: crate::tool_names::ToolNameMap,
    source_losses: RequestLosses,
}

fn empty_array_raw(raw: &str) -> Option<()> {
    let mut cursor = RawJsonCursor::new(raw);
    cursor.skip_space();
    cursor.expect(b'[')?;
    cursor.skip_space();
    cursor.eat(b']').then_some(())?;
    cursor.at_end().then_some(())
}

fn parse_responses_chat_text_part(raw: &str) -> Option<&str> {
    let mut kind = RawField::Missing;
    for_each_member(raw, |key, value| {
        if key == "\"type\"" {
            kind = RawField::parse(Some(value));
        }
        Some(())
    })?;
    let RawField::String(raw_kind) = kind else {
        return None;
    };
    let kind = simple_string_value(raw_kind)?;
    let mut text = RawField::Missing;
    for_each_member(raw, |key, value| {
        match (kind, key) {
            ("input_text" | "output_text", "\"type\"") => {}
            ("input_text" | "output_text", "\"annotations\"") => empty_array_raw(value)?,
            ("input_text" | "output_text", "\"text\"") => text = RawField::parse(Some(value)),
            // The canonical decoder accepts `text` only with `type` and
            // `text`; an annotations member, even empty, is a refusal.
            ("text", "\"type\"") => {}
            ("text", "\"text\"") => text = RawField::parse(Some(value)),
            ("refusal", "\"type\"") => {}
            ("refusal", "\"refusal\"") => text = RawField::parse(Some(value)),
            _ => return None,
        }
        Some(())
    })?;
    let RawField::String(text) = text else {
        return None;
    };
    json_string_literal_valid(text).then_some(text)
}

fn validate_responses_chat_content(raw: &str) -> Option<()> {
    if raw.starts_with('"') {
        return json_string_literal_valid(raw).then_some(());
    }
    if !raw.starts_with('[') {
        return None;
    }
    for_each_element(raw, |element| {
        parse_responses_chat_text_part(element).map(|_| ())
    })
}

fn parse_responses_chat_item<'a>(
    raw: &'a str,
    rich: bool,
    user_parts: &mut Vec<OpenAiUserPart<'a>>,
    tool_names: &crate::tool_names::ToolNameMap,
) -> Option<ResponsesChatItem<'a>> {
    let mut kind = RawField::Missing;
    let mut role = RawField::Missing;
    for_each_member(raw, |key, value| {
        match key {
            "\"type\"" => kind = RawField::parse(Some(value)),
            "\"role\"" => role = RawField::parse(Some(value)),
            _ => {}
        }
        Some(())
    })?;
    let kind = match kind {
        RawField::Missing if role.present() => "message",
        RawField::String(raw_kind) => simple_string_value(raw_kind)?,
        _ => return None,
    };
    let role_name = match role {
        RawField::String(raw_role) => Some(simple_string_value(raw_role)?),
        _ => None,
    };
    match kind {
        "message" => {
            let role_name = role_name?;
            let assistant = role_name == "assistant";
            let system = matches!(role_name, "system" | "developer");
            if !matches!(role_name, "user" | "assistant" | "system" | "developer") {
                return None;
            }
            let mut content = RawField::Missing;
            for_each_member(raw, |key, value| {
                match key {
                    "\"type\"" | "\"role\"" | "\"content\"" => {}
                    "\"id\"" | "\"status\"" | "\"phase\"" if assistant => {}
                    _ => return None,
                }
                if key == "\"content\"" {
                    content = RawField::parse(Some(value));
                }
                if key == "\"status\"" && assistant {
                    let value = RawField::parse(Some(value));
                    let RawField::String(raw_status) = value else {
                        return None;
                    };
                    if simple_string_value(raw_status)? != "completed" {
                        return None;
                    }
                }
                if key == "\"phase\"" && assistant {
                    match RawField::parse(Some(value)) {
                        RawField::Null => {}
                        RawField::String(raw) if json_string_literal_valid(raw) => {}
                        _ => return None,
                    }
                }
                if key == "\"id\"" && assistant {
                    let RawField::String(raw_id) = RawField::parse(Some(value)) else {
                        return None;
                    };
                    if !json_string_literal_valid(raw_id) {
                        return None;
                    }
                }
                Some(())
            })?;
            let content = match content {
                RawField::String(raw) | RawField::Array(raw) => raw,
                _ => return None,
            };
            if rich && role_name == "user" && content.starts_with('[') {
                let start = user_parts.len();
                for_each_element(content, |element| {
                    user_parts.push(parse_openai_user_part(element, true)?);
                    Some(())
                })?;
                return Some(ResponsesChatItem::User(content, start..user_parts.len()));
            }
            validate_responses_chat_content(content)?;
            if system {
                Some(ResponsesChatItem::System(content))
            } else if assistant {
                Some(ResponsesChatItem::Assistant(content))
            } else {
                Some(ResponsesChatItem::User(content, 0..0))
            }
        }
        "reasoning" if rich && !role.present() => {
            let (mut summary, mut content, mut opaque, mut id) = (None, None, None, None);
            for_each_member(raw, |key, value| {
                match key {
                    "\"type\"" => {}
                    "\"summary\"" => summary = Some(value),
                    "\"content\"" => content = Some(value),
                    "\"encrypted_content\"" => opaque = Some(value),
                    "\"id\"" => {
                        id = nonempty_literal(Some(value))?;
                    }
                    "\"status\"" => {
                        if !validate_json_strings(value) {
                            return None;
                        }
                    }
                    _ => return None,
                }
                Some(())
            })?;
            let summary = summary.filter(|value| *value != "null");
            let content = content.filter(|value| *value != "null");
            // The canonical codec joins several summary entries with two
            // newlines. Keep the same joined JSON string literal so every
            // writer can forward it without decoding the history again.
            let text = match (summary, content) {
                (Some(raw), None) => parse_reasoning_text_join(raw, "summary_text")?,
                (None, Some(raw)) => parse_reasoning_text_join(raw, "reasoning_text")?,
                (None, None) => None,
                _ => return None,
            };
            let opaque = nonempty_literal(opaque)?;
            Some(ResponsesChatItem::Thinking {
                text,
                id,
                opaque,
                sealed: opaque.is_some(),
            })
        }
        "function_call" => {
            let mut call_id = RawField::Missing;
            let mut name = RawField::Missing;
            let mut namespace = RawField::Missing;
            let mut arguments = RawField::Missing;
            for_each_member(raw, |key, value| {
                match key {
                    "\"type\"" => {}
                    // `id` and `status` are ignored replay bookkeeping, but the
                    // canonical decoder still parses the whole item, so an
                    // unpaired surrogate here must fall back to it.
                    "\"id\"" | "\"status\"" => {
                        if !validate_json_strings(value) {
                            return None;
                        }
                    }
                    "\"call_id\"" => call_id = RawField::parse(Some(value)),
                    "\"name\"" => name = RawField::parse(Some(value)),
                    "\"namespace\"" => namespace = RawField::parse(Some(value)),
                    "\"arguments\"" => arguments = RawField::parse(Some(value)),
                    _ => return None,
                }
                Some(())
            })?;
            let RawField::String(call_id) = call_id else {
                return None;
            };
            let RawField::String(name) = name else {
                return None;
            };
            if !json_string_literal_valid(call_id)
                || !json_string_literal_valid(name)
                || simple_string_value(name)?.is_empty()
            {
                return None;
            }
            let name = match namespace {
                RawField::Missing | RawField::Null => Cow::Borrowed(simple_string_value(name)?),
                RawField::String(namespace) => {
                    let namespace = simple_string_value(namespace)?;
                    Cow::Owned(
                        tool_names
                            .alias(namespace, simple_string_value(name)?)?
                            .to_string(),
                    )
                }
                _ => return None,
            };
            let arguments = match arguments {
                RawField::Missing => None,
                RawField::String(raw) if json_string_literal_valid(raw) => Some(raw),
                _ => return None,
            };
            Some(ResponsesChatItem::Call {
                id: call_id,
                name,
                arguments,
            })
        }
        "function_call_output" => {
            let mut call_id = RawField::Missing;
            let mut output = RawField::Missing;
            for_each_member(raw, |key, value| {
                match key {
                    "\"type\"" => {}
                    // See the function call arm: the canonical decoder parses
                    // ignored bookkeeping members too.
                    "\"id\"" | "\"status\"" => {
                        if !validate_json_strings(value) {
                            return None;
                        }
                    }
                    "\"call_id\"" => call_id = RawField::parse(Some(value)),
                    "\"output\"" => output = RawField::parse(Some(value)),
                    _ => return None,
                }
                Some(())
            })?;
            let RawField::String(call_id) = call_id else {
                return None;
            };
            if !json_string_literal_valid(call_id) || simple_string_value(call_id)?.is_empty() {
                return None;
            }
            let output = match output {
                RawField::String(raw) | RawField::Array(raw) => raw,
                _ => return None,
            };
            validate_responses_chat_content(output)?;
            Some(ResponsesChatItem::Output { call_id, output })
        }
        "compaction" => {
            for_each_member(raw, |key, value| {
                match key {
                    "\"type\"" => {}
                    "\"encrypted_content\"" => {
                        if !json_string_literal_valid(value)
                            || simple_string_value(value)?.is_empty()
                        {
                            return None;
                        }
                    }
                    "\"id\"" => {
                        if value != "null" && !json_string_literal_valid(value) {
                            return None;
                        }
                    }
                    _ => return None,
                }
                Some(())
            })?;
            Some(ResponsesChatItem::Compaction)
        }
        _ => None,
    }
}

fn parse_reasoning_text_join<'a>(raw: &'a str, kind: &str) -> Option<Option<Cow<'a, str>>> {
    let mut texts = Vec::new();
    for_each_element(raw, |raw| {
        let (mut value, mut entry_kind) = (None, None);
        for_each_member(raw, |key, raw| {
            match key {
                "\"type\"" => entry_kind = Some(simple_string_value(raw)?),
                "\"text\"" => value = Some(raw),
                _ => return None,
            }
            Some(())
        })?;
        if entry_kind? != kind || !json_string_literal_valid(value?) {
            return None;
        }
        texts.push(value?);
        Some(())
    })?;
    match texts.as_slice() {
        [] => Some(None),
        [text] => nonempty_literal(Some(*text)).map(|text| text.map(Cow::Borrowed)),
        texts => {
            let mut joined = String::from("\"");
            for (index, text) in texts.iter().enumerate() {
                if index != 0 {
                    joined.push_str("\\n\\n");
                }
                joined.push_str(&text[1..text.len() - 1]);
            }
            joined.push('"');
            Some((joined.len() > 2).then_some(Cow::Owned(joined)))
        }
    }
}

fn validate_responses_chat_input<'a>(
    raw: &'a str,
    rich: bool,
    tool_names: &crate::tool_names::ToolNameMap,
) -> Option<(Vec<ResponsesChatItem<'a>>, Vec<OpenAiUserPart<'a>>)> {
    if raw.starts_with('"') {
        if !json_string_literal_valid(raw) {
            return None;
        }
        return Some((vec![ResponsesChatItem::User(raw, 0..0)], Vec::new()));
    }
    if !raw.starts_with('[') {
        return None;
    }
    let mut items = Vec::new();
    let mut user_parts = Vec::new();
    let mut conversation = false;
    let mut seen_calls: Vec<&str> = Vec::new();
    let mut open_calls: Vec<&str> = Vec::new();
    for_each_element(raw, |element| {
        let item = parse_responses_chat_item(element, rich, &mut user_parts, tool_names)?;
        // The admission profile requires every open call to be closed before
        // a message or reasoning item. Only another call may follow a call.
        if !open_calls.is_empty()
            && !matches!(
                item,
                ResponsesChatItem::Call { .. }
                    | ResponsesChatItem::Output { .. }
                    | ResponsesChatItem::Compaction
            )
        {
            return None;
        }
        match &item {
            ResponsesChatItem::System(_) => {
                // Leading system/developer messages become `instructions`;
                // later ones stay in the item stream and are placed back at
                // their original position by the target writers.
            }
            ResponsesChatItem::Compaction => {}
            ResponsesChatItem::Call { id, .. } => {
                let id = simple_string_value(id)?;
                if id.is_empty() || seen_calls.contains(&id) {
                    return None;
                }
                seen_calls.push(id);
                open_calls.push(id);
                conversation = true;
            }
            ResponsesChatItem::Output { call_id, .. } => {
                let call_id = simple_string_value(call_id)?;
                let position = open_calls.iter().position(|open| *open == call_id)?;
                open_calls.remove(position);
                conversation = true;
            }
            _ => conversation = true,
        }
        items.push(item);
        Some(())
    })?;
    // A turn cannot end with an unanswered function call.
    if !open_calls.is_empty() {
        return None;
    }
    conversation.then_some((items, user_parts))
}

fn parse_borrowed_function_tool<'a>(element: &'a str) -> Option<BorrowedFunctionTool<'a>> {
    let mut kind = RawField::Missing;
    let mut name = RawField::Missing;
    let mut description = RawField::Missing;
    let mut parameters = RawField::Missing;
    let mut strict = None;
    for_each_member(element, |key, value| {
        match key {
            "\"type\"" => kind = RawField::parse(Some(value)),
            "\"name\"" => name = RawField::parse(Some(value)),
            "\"description\"" => description = RawField::parse(Some(value)),
            "\"parameters\"" => parameters = RawField::parse(Some(value)),
            "\"strict\"" => strict = Some(raw_bool(value)?),
            _ => return None,
        }
        Some(())
    })?;
    let RawField::String(raw_kind) = kind else {
        return None;
    };
    if simple_string_value(raw_kind)? != "function" {
        return None;
    }
    let RawField::String(raw_name) = name else {
        return None;
    };
    if !json_string_literal_valid(raw_name) || simple_string_value(raw_name)?.is_empty() {
        return None;
    }
    let description = match description {
        RawField::Missing => None,
        RawField::String(raw) if json_string_literal_valid(raw) => Some(raw),
        _ => return None,
    };
    let parameters = match parameters {
        RawField::Missing => None,
        RawField::Object(raw) if validate_json_strings(raw) => Some(raw),
        _ => return None,
    };
    Some(BorrowedFunctionTool {
        name: Cow::Borrowed(simple_string_value(raw_name)?),
        description,
        parameters,
        strict,
    })
}

fn validate_responses_plain_tools(raw: &str) -> Option<()> {
    let mut any = false;
    for_each_element(raw, |element| {
        any = true;
        parse_borrowed_function_tool(element)?;
        Some(())
    })?;
    any.then_some(())
}

fn has_namespace_tool(raw: &str) -> Option<bool> {
    let mut found = false;
    for_each_element(raw, |element| {
        let mut kind = None;
        for_each_member(element, |key, value| {
            if key == "\"type\"" {
                kind = Some(simple_string_value(value)?);
            }
            Some(())
        })?;
        found |= kind == Some("namespace");
        // Keep scanning so a malformed later element still falls to the
        // authoritative validator.
        Some(())
    })?;
    Some(found)
}

fn validate_responses_chat_tools<'a>(
    raw: &'a str,
) -> Option<(ResponsesTools<'a>, crate::tool_names::ToolNameMap)> {
    if !has_namespace_tool(raw)? {
        validate_responses_plain_tools(raw)?;
        return Some((
            ResponsesTools::Raw(raw),
            crate::tool_names::ToolNameMap::default(),
        ));
    }
    let mut tools = Vec::new();
    let mut names = std::collections::BTreeSet::new();
    let mut tool_names = crate::tool_names::ToolNameMap::default();
    for_each_element(raw, |element| {
        let mut kind = None;
        for_each_member(element, |key, value| {
            if key == "\"type\"" {
                kind = Some(simple_string_value(value)?);
            }
            Some(())
        })?;
        match kind? {
            "function" => {
                let tool = parse_borrowed_function_tool(element)?;
                if !names.insert(tool.name.to_string()) {
                    return None;
                }
                tools.push(tool);
            }
            "namespace" => {
                let mut namespace = None;
                let mut nested = None;
                for_each_member(element, |key, value| {
                    match key {
                        "\"type\"" => {}
                        "\"name\"" => namespace = Some(simple_string_value(value)?),
                        "\"description\"" => {
                            if !validate_json_strings(value) {
                                return None;
                            }
                        }
                        "\"tools\"" => {
                            if !value.starts_with('[') {
                                return None;
                            }
                            nested = Some(value);
                        }
                        _ => return None,
                    }
                    Some(())
                })?;
                let namespace = namespace?;
                if namespace.is_empty() {
                    return None;
                }
                for_each_element(nested?, |nested| {
                    let tool = parse_borrowed_function_tool(nested)?;
                    let alias = crate::tool_names::flatten_tool_name(namespace, &tool.name)?;
                    if !tool_names.insert(
                        alias.clone(),
                        namespace.to_string(),
                        tool.name.to_string(),
                    ) {
                        return None;
                    }
                    if !names.insert(alias.clone()) {
                        return None;
                    }
                    tools.push(BorrowedFunctionTool {
                        name: Cow::Owned(alias),
                        ..tool
                    });
                    Some(())
                })?;
            }
            _ => return None,
        }
        Some(())
    })?;
    Some((ResponsesTools::Flattened(tools), tool_names))
}

fn parse_responses_tool_choice<'a>(
    raw: &'a str,
    tool_names: &crate::tool_names::ToolNameMap,
) -> Option<ToolChoiceView<'a>> {
    if let Some(mode) = simple_string_value(raw) {
        return match mode {
            "auto" => Some(ToolChoiceView::Auto),
            "none" => Some(ToolChoiceView::None),
            "required" => Some(ToolChoiceView::Required),
            _ => None,
        };
    }
    let (mut kind, mut name, mut namespace) = (None, None, None);
    for_each_member(raw, |key, value| {
        match key {
            "\"type\"" => kind = Some(raw_text_value(value)?),
            "\"name\"" => name = Some(raw_text_value(value)?),
            "\"namespace\"" => namespace = Some(raw_text_value(value)?),
            _ => return None,
        }
        Some(())
    })?;
    if kind.as_deref() != Some("function") {
        return None;
    }
    let name = name?;
    match namespace {
        Some(namespace) => tool_names
            .alias(&namespace, &name)
            .map(|alias| ToolChoiceView::Tool(Cow::Owned(alias.to_string()))),
        None => Some(ToolChoiceView::Tool(name)),
    }
}

fn parse_responses_reasoning_view(raw: &str) -> Option<Option<Cow<'_, str>>> {
    let mut summary: Option<Cow<'_, str>> = None;
    for_each_member(raw, |key, value| {
        match key {
            "\"effort\"" => {
                if value != "null" {
                    let value = raw_text_value(value)?;
                    if !value.is_empty() {
                        normalize_effort(&value).ok()?;
                    }
                }
            }
            "\"summary\"" => {
                if value != "null" {
                    let value = raw_text_value(value)?;
                    summary = (!value.is_empty()).then_some(value);
                }
            }
            _ => return None,
        }
        Some(())
    })?;
    Some(summary)
}

fn parse_responses_text_view(
    raw: &str,
) -> Option<(Option<OpenAiFormat<'_>>, Option<Cow<'_, str>>)> {
    let (mut format, mut verbosity) = (None, None);
    for_each_member(raw, |key, value| {
        match key {
            "\"format\"" => {
                if value != "null" {
                    let (mut kind, mut extra) = (None, false);
                    for_each_member(value, |key, value| {
                        match key {
                            "\"type\"" => kind = Some(raw_text_value(value)?),
                            _ => {
                                extra = true;
                            }
                        }
                        Some(())
                    })?;
                    // Flat Responses JSON-schema formats stay on the canonical
                    // fallback; the compact writer covers only plain text and
                    // json_object formats.
                    if extra {
                        return None;
                    }
                    format = match kind.as_deref()? {
                        "text" => Some(OpenAiFormat {
                            kind: RequestFormatKind::Text,
                            name: Cow::Borrowed(""),
                            description: Cow::Borrowed(""),
                            schema: None,
                            strict: None,
                        }),
                        "json_object" => Some(OpenAiFormat {
                            kind: RequestFormatKind::JsonObject,
                            name: Cow::Borrowed(""),
                            description: Cow::Borrowed(""),
                            schema: None,
                            strict: None,
                        }),
                        _ => return None,
                    };
                }
            }
            "\"verbosity\"" => {
                if value != "null" {
                    let value = raw_text_value(value)?;
                    verbosity = (!value.is_empty()).then_some(value);
                }
            }
            _ => return None,
        }
        Some(())
    })?;
    Some((format, verbosity))
}

fn validate_responses_chat<'a>(
    snapshot: &'a RequestSnapshot<'_>,
    rich: bool,
) -> Option<ResponsesChatShape<'a>> {
    if !snapshot.field_names().all(|key| {
        matches!(
            key,
            "model"
                | "stream"
                | "input"
                | "instructions"
                | "tools"
                | "tool_choice"
                | "max_output_tokens"
                | "temperature"
                | "top_p"
                | "parallel_tool_calls"
                | "store"
                | "reasoning"
                | "reasoning_effort"
                | "text"
                | "verbosity"
                | "textVerbosity"
                | "prompt_cache_key"
                | "prompt_cache_options"
                | "prompt_cache_retention"
                | "safety_identifier"
                | "user"
                | "metadata"
                | "client_metadata"
                | "service_tier"
                | "include"
        )
    }) {
        return None;
    }
    let instructions = match RawField::parse(snapshot.raw_field("instructions")) {
        RawField::Missing => None,
        RawField::String(raw) if json_string_literal_valid(raw) => Some(raw),
        _ => return None,
    };
    let (tools, tool_names) = match RawField::parse(snapshot.raw_field("tools")) {
        RawField::Missing => (None, crate::tool_names::ToolNameMap::default()),
        RawField::Array(raw) => {
            if has_namespace_tool(raw)? {
                // Namespace flattening is canonical-only in this batch. The
                // borrowed writer deliberately falls back so the reversible
                // map and alias validation have one authority.
                return None;
            }
            let (tools, names) = validate_responses_chat_tools(raw)?;
            (Some(tools), names)
        }
        _ => return None,
    };
    let tool_choice = match snapshot.raw_field("tool_choice") {
        None | Some("null") => None,
        Some(raw) => Some(parse_responses_tool_choice(raw, &tool_names)?),
    };
    if matches!(snapshot.raw_field("max_output_tokens"), Some("null"))
        || matches!(snapshot.raw_field("temperature"), Some("null"))
        || matches!(snapshot.raw_field("top_p"), Some("null"))
    {
        return None;
    }
    let max_tokens = raw_i64(snapshot.raw_field("max_output_tokens")).ok()?;
    if max_tokens.is_some_and(|value| value < 0) {
        return None;
    }
    let temperature = raw_number(snapshot.raw_field("temperature")).ok()?;
    let top_p = raw_number(snapshot.raw_field("top_p")).ok()?;
    let parallel_tool_calls = match snapshot.raw_field("parallel_tool_calls") {
        None => None,
        Some(raw) => Some(raw_bool(raw)?),
    };
    let store = match snapshot.raw_field("store") {
        None => None,
        Some("null") | Some("") => return None,
        Some(raw) => Some(raw_bool(raw)?),
    };
    let mut reasoning_summary = match snapshot.raw_field("reasoning") {
        None | Some("null") => None,
        Some(raw) => parse_responses_reasoning_view(raw)?,
    };
    if let Some(raw) = snapshot.raw_field("reasoning_effort") {
        if raw != "null" {
            let effort = raw_text_value(raw)?;
            normalize_effort(&effort).ok()?;
        }
    }
    let (mut response_format, mut verbosity) = match snapshot.raw_field("text") {
        None | Some("null") => (None, None),
        Some(raw) => parse_responses_text_view(raw)?,
    };
    if let Some(raw) = snapshot.raw_field("verbosity") {
        if raw != "null" {
            let value = raw_text_value(raw)?;
            if verbosity.as_ref().is_some_and(|current| current != &value) {
                return None;
            }
            verbosity = Some(value);
        }
    }
    if let Some(raw) = snapshot.raw_field("textVerbosity") {
        if raw != "null" {
            let value = raw_text_value(raw)?;
            if verbosity.as_ref().is_some_and(|current| current != &value) {
                return None;
            }
            verbosity = Some(value);
        }
    }
    let prompt_cache_key = optional_raw_text(snapshot.raw_field("prompt_cache_key"))?;
    let (prompt_cache_options, prompt_cache_retention) = validate_prompt_cache_views(snapshot)?;
    let safety_identifier = optional_raw_text(snapshot.raw_field("safety_identifier"))?;
    let user = optional_raw_text(snapshot.raw_field("user"))?;
    let metadata = match snapshot.raw_field("metadata") {
        None | Some("null") => None,
        Some(raw) if raw.starts_with('{') && validate_json_strings(raw) => Some(raw),
        Some(_) => return None,
    };
    let client_metadata = match snapshot.raw_field("client_metadata") {
        None | Some("null") => None,
        Some(raw) if raw.starts_with('{') && validate_json_strings(raw) => Some(raw),
        Some(_) => return None,
    };
    let service_tier = optional_raw_text(snapshot.raw_field("service_tier"))?;
    let include_encrypted = match snapshot.raw_field("include") {
        None | Some("null") => false,
        Some(raw) if raw.starts_with('[') => {
            let mut encrypted = false;
            for_each_element(raw, |element| {
                if simple_string_value(element)? != "reasoning.encrypted_content" {
                    return None;
                }
                encrypted = true;
                Some(())
            })?;
            encrypted
        }
        Some(_) => return None,
    };
    let (items, user_parts) =
        validate_responses_chat_input(snapshot.raw_field("input")?, rich, &tool_names)?;
    let mut has_thinking_text = false;
    let mut has_sealed_thinking = false;
    let mut source_losses = RequestLosses::default();
    if rich {
        for item in &items {
            if let ResponsesChatItem::Thinking { text, sealed, .. } = item {
                has_thinking_text |= text.is_some();
                has_sealed_thinking |= sealed;
            }
        }
    }
    for item in &items {
        if matches!(item, ResponsesChatItem::Compaction) {
            source_losses.add(RequestLoss::Compaction, 1);
        }
    }
    Some(ResponsesChatShape {
        items,
        user_parts,
        instructions,
        tools,
        tool_choice,
        max_tokens,
        temperature,
        top_p,
        parallel_tool_calls,
        store,
        reasoning_summary: reasoning_summary.take(),
        response_format: response_format.take(),
        verbosity,
        prompt_cache_key,
        prompt_cache_options,
        prompt_cache_retention,
        safety_identifier,
        user,
        metadata,
        client_metadata,
        service_tier,
        include_encrypted,
        has_thinking_text,
        has_sealed_thinking,
        tool_names,
        source_losses,
    })
}

fn write_responses_chat_text_contents<W: std::io::Write>(
    out: &mut W,
    content: &str,
    separator: &[u8],
    first: &mut bool,
) -> Option<()> {
    if content.starts_with('"') {
        if !json_string_literal_valid(content) {
            return None;
        }
        if !*first {
            out.write_all(separator).ok()?;
        }
        *first = false;
        out.write_all(&content.as_bytes()[1..content.len() - 1])
            .ok()?;
        return Some(());
    }
    for_each_element(content, |element| {
        let text = parse_responses_chat_text_part(element)?;
        if !*first {
            out.write_all(separator).ok()?;
        }
        *first = false;
        out.write_all(&text.as_bytes()[1..text.len() - 1]).ok()?;
        Some(())
    })
}

fn responses_chat_content_has_parts(content: &str) -> bool {
    if content.starts_with('"') {
        return true;
    }
    let mut any = false;
    let _ = for_each_element(content, |_| {
        any = true;
        Some(())
    });
    any
}

fn responses_text_content_nonempty(content: &str) -> bool {
    if content.starts_with('"') {
        return content != "\"\"";
    }
    let mut any = false;
    let _ = for_each_element(content, |element| {
        if let Some(text) = parse_responses_chat_text_part(element) {
            any |= text != "\"\"";
        }
        Some(())
    });
    any
}

fn responses_user_parts_nonempty(content: &str, parts: &[OpenAiUserPart<'_>]) -> bool {
    if content.starts_with('"') {
        return responses_text_content_nonempty(content);
    }
    parts.iter().any(|part| match part {
        OpenAiUserPart::Text(raw) => *raw != "\"\"",
        OpenAiUserPart::Image(_) | OpenAiUserPart::Document(_) => true,
    })
}

fn write_responses_chat_messages<W: std::io::Write>(
    out: &mut W,
    shape: &ResponsesChatShape<'_>,
    reasoning_field: &str,
) -> Option<()> {
    let mut has_system = shape
        .instructions
        .is_some_and(|instructions| instructions.len() > 2);
    let mut leading = true;
    for item in &shape.items {
        match item {
            ResponsesChatItem::System(content) => {
                if leading && responses_chat_content_has_parts(content) {
                    has_system = true;
                }
            }
            ResponsesChatItem::Compaction => {}
            _ => leading = false,
        }
    }
    let has_message = has_system
        || shape.items.iter().any(|item| match item {
            ResponsesChatItem::System(content) => responses_chat_content_has_parts(content),
            ResponsesChatItem::User(content, _) => responses_chat_content_has_parts(content),
            ResponsesChatItem::Assistant(_)
            | ResponsesChatItem::Thinking { .. }
            | ResponsesChatItem::Call { .. }
            | ResponsesChatItem::Output { .. } => true,
            ResponsesChatItem::Compaction => false,
        });
    if !has_message {
        // The Chat encoder writes a null messages member when no user,
        // assistant or tool turn survives the source normalization.
        out.write_all(b"null").ok()?;
        return Some(());
    }
    out.write_all(b"[").ok()?;
    let mut first_message = true;
    let mut first_system = true;
    if has_system {
        if !first_message {
            out.write_all(b",").ok()?;
        }
        first_message = false;
        out.write_all(b"{\"role\":\"system\",\"content\":\"").ok()?;
        if let Some(instructions) = shape.instructions {
            if instructions.len() > 2 {
                out.write_all(&instructions.as_bytes()[1..instructions.len() - 1])
                    .ok()?;
                first_system = false;
            }
        }
        let mut leading = true;
        for item in &shape.items {
            match item {
                ResponsesChatItem::System(content) if leading => {
                    if responses_chat_content_has_parts(content) {
                        write_responses_chat_text_contents(
                            out,
                            content,
                            b"\\n\\n",
                            &mut first_system,
                        )?;
                    }
                }
                ResponsesChatItem::System(_) => {}
                ResponsesChatItem::Compaction => {}
                _ => leading = false,
            }
        }
        out.write_all(b"\"}").ok()?;
    }
    let mut index = 0usize;
    let mut seen_conversation = false;
    while index < shape.items.len() {
        match &shape.items[index] {
            ResponsesChatItem::System(content) => {
                if seen_conversation && responses_chat_content_has_parts(content) {
                    if !first_message {
                        out.write_all(b",").ok()?;
                    }
                    first_message = false;
                    out.write_all(b"{\"role\":\"system\",\"content\":\"").ok()?;
                    let mut first = true;
                    write_responses_chat_text_contents(out, content, b"\\n\\n", &mut first)?;
                    out.write_all(b"\"}").ok()?;
                }
                index += 1;
            }
            ResponsesChatItem::Compaction => index += 1,
            ResponsesChatItem::User(content, parts) => {
                seen_conversation = true;
                if !responses_chat_content_has_parts(content) {
                    index += 1;
                    continue;
                }
                if !first_message {
                    out.write_all(b",").ok()?;
                }
                first_message = false;
                let parts = &shape.user_parts[parts.clone()];
                let has_media = parts.iter().any(|part| {
                    matches!(part, OpenAiUserPart::Image(_) | OpenAiUserPart::Document(_))
                });
                if has_media {
                    out.write_all(b"{\"role\":\"user\",\"content\":[").ok()?;
                    write_openai_user_parts(out, parts, true)?;
                    out.write_all(b"]}").ok()?;
                } else {
                    out.write_all(b"{\"role\":\"user\",\"content\":\"").ok()?;
                    let mut first = true;
                    write_responses_chat_text_contents(out, content, b"", &mut first)?;
                    out.write_all(b"\"}").ok()?;
                }
                index += 1;
            }
            ResponsesChatItem::Output { call_id, output } => {
                seen_conversation = true;
                if !first_message {
                    out.write_all(b",").ok()?;
                }
                first_message = false;
                out.write_all(b"{\"role\":\"tool\",\"tool_call_id\":")
                    .ok()?;
                out.write_all(call_id.as_bytes()).ok()?;
                out.write_all(b",\"content\":\"").ok()?;
                let mut first = true;
                write_responses_chat_text_contents(out, output, b"\\n", &mut first)?;
                out.write_all(b"\"}").ok()?;
                index += 1;
            }
            ResponsesChatItem::Assistant(_)
            | ResponsesChatItem::Thinking { .. }
            | ResponsesChatItem::Call { .. } => {
                seen_conversation = true;
                let start = index;
                while index < shape.items.len()
                    && matches!(
                        shape.items[index],
                        ResponsesChatItem::Assistant(_)
                            | ResponsesChatItem::Thinking { .. }
                            | ResponsesChatItem::Call { .. }
                    )
                {
                    index += 1;
                }
                if !first_message {
                    out.write_all(b",").ok()?;
                }
                first_message = false;
                out.write_all(b"{\"role\":\"assistant\",\"content\":")
                    .ok()?;
                let mut has_text = false;
                let mut has_calls = false;
                for item in &shape.items[start..index] {
                    match item {
                        ResponsesChatItem::Assistant(content)
                            if responses_chat_content_has_parts(content) =>
                        {
                            has_text = true;
                        }
                        ResponsesChatItem::Call { .. } => has_calls = true,
                        _ => {}
                    }
                }
                if has_text || !has_calls {
                    out.write_all(b"\"").ok()?;
                    let mut first = true;
                    for item in &shape.items[start..index] {
                        if let ResponsesChatItem::Assistant(content) = item {
                            write_responses_chat_text_contents(out, content, b"", &mut first)?;
                        }
                    }
                    out.write_all(b"\"").ok()?;
                } else {
                    out.write_all(b"null").ok()?;
                }
                if !reasoning_field.is_empty() {
                    let mut first_text = true;
                    for item in &shape.items[start..index] {
                        if let ResponsesChatItem::Thinking {
                            text: Some(raw), ..
                        } = item
                        {
                            if first_text {
                                write_key(out, &mut false, reasoning_field)?;
                                out.write_all(b"\"").ok()?;
                                first_text = false;
                            } else {
                                out.write_all(b"\\n\\n").ok()?;
                            }
                            out.write_all(&raw.as_bytes()[1..raw.len() - 1]).ok()?;
                        }
                    }
                    if !first_text {
                        out.write_all(b"\"").ok()?;
                    }
                }
                let mut first_call = true;
                for item in &shape.items[start..index] {
                    let ResponsesChatItem::Call {
                        id,
                        name,
                        arguments,
                    } = item
                    else {
                        continue;
                    };
                    if first_call {
                        out.write_all(b",\"tool_calls\":[").ok()?;
                    } else {
                        out.write_all(b",").ok()?;
                    }
                    first_call = false;
                    out.write_all(b"{\"id\":").ok()?;
                    out.write_all(id.as_bytes()).ok()?;
                    out.write_all(b",\"type\":\"function\",\"function\":{\"name\":")
                        .ok()?;
                    write_json_string(out, name)?;
                    out.write_all(b",\"arguments\":").ok()?;
                    // The canonical decoder materializes an empty or absent
                    // Responses argument string as an empty object.
                    match arguments {
                        Some(raw) if raw.len() > 2 => out.write_all(raw.as_bytes()).ok()?,
                        _ => out.write_all(b"\"{}\"").ok()?,
                    }
                    out.write_all(b"}}").ok()?;
                }
                if !first_call {
                    out.write_all(b"]").ok()?;
                }
                out.write_all(b"}").ok()?;
            }
        }
    }
    out.write_all(b"]").ok()
}

fn write_responses_chat_tools<W: std::io::Write>(
    out: &mut W,
    tools: &ResponsesTools<'_>,
) -> Option<()> {
    out.write_all(b"[").ok()?;
    let mut first = true;
    let mut write_tool = |tool: &BorrowedFunctionTool<'_>| -> Option<()> {
        if !first {
            out.write_all(b",").ok()?;
        }
        first = false;
        out.write_all(b"{\"type\":\"function\",\"function\":{\"name\":")
            .ok()?;
        write_json_string(out, &tool.name)?;
        if let Some(raw) = tool.description {
            if raw.len() > 2 {
                out.write_all(b",\"description\":").ok()?;
                out.write_all(raw.as_bytes()).ok()?;
            }
        }
        out.write_all(b",\"parameters\":").ok()?;
        match tool.parameters {
            None => out.write_all(EMPTY_SCHEMA).ok()?,
            Some(raw) => out.write_all(raw.as_bytes()).ok()?,
        }
        if let Some(strict) = tool.strict {
            out.write_all(b",\"strict\":").ok()?;
            write_bool(out, strict)?;
        }
        out.write_all(b"}}").ok()
    };
    match tools {
        ResponsesTools::Raw(raw) => {
            for_each_element(raw, |element| {
                let tool = parse_borrowed_function_tool(element)?;
                write_tool(&tool)
            })?;
        }
        ResponsesTools::Flattened(tools) => {
            for tool in tools {
                write_tool(tool)?;
            }
        }
    }
    out.write_all(b"]").ok()
}

fn write_responses_chat<W: std::io::Write>(
    out: &mut W,
    policy: &TargetPolicy<'_>,
    shape: &ResponsesChatShape<'_>,
) -> Option<()> {
    out.write_all(b"{").ok()?;
    let mut fields = TargetWriter::new(out, policy, CHAT_TARGET_KEYS);
    fields.required("model", |out| write_json_string(out, policy.model))?;
    fields.generated("messages", |out| {
        write_responses_chat_messages(out, shape, policy.chat_reasoning_field)
    })?;
    if let Some(tools) = &shape.tools {
        fields.generated("tools", |out| write_responses_chat_tools(out, tools))?;
    }
    if let Some(choice) = &shape.tool_choice {
        fields.generated("tool_choice", |out| {
            write_chat_tool_choice_openai(out, choice)
        })?;
    }
    fields.write_max(
        "max_tokens",
        policy.max_tokens_override.or(shape.max_tokens),
    )?;
    if let Some(raw) = shape.temperature {
        fields.generated_raw("temperature", raw)?;
    }
    if let Some(raw) = shape.top_p {
        fields.generated_raw("top_p", raw)?;
    }
    if let Some(parallel) = shape.parallel_tool_calls {
        fields.generated("parallel_tool_calls", |out| write_bool(out, parallel))?;
    }
    if shape.response_format.is_some() {
        fields.generated("response_format", |out| {
            write_chat_format_view(out, shape.response_format.as_ref()?)
        })?;
    }
    if let Some(verbosity) = &shape.verbosity {
        fields.generated("verbosity", |out| write_json_string(out, verbosity))?;
    }
    if let Some(value) = &shape.prompt_cache_key {
        fields.generated("prompt_cache_key", |out| write_json_string(out, value))?;
    }
    if let Some(options) = &shape.prompt_cache_options {
        if let Some(options) = portable_prompt_cache_options(options) {
            fields.generated("prompt_cache_options", |out| {
                serde_json::to_writer(&mut *out, &options).ok()?;
                Some(())
            })?;
        }
    }
    if let Some(value) = &shape.prompt_cache_retention {
        fields.generated("prompt_cache_retention", |out| {
            write_json_string(out, value)
        })?;
    }
    if let Some(value) = &shape.safety_identifier {
        fields.generated("safety_identifier", |out| write_json_string(out, value))?;
    }
    if let Some(value) = &shape.user {
        fields.generated("user", |out| write_json_string(out, value))?;
    }
    if let Some(raw) = shape.metadata {
        fields.generated_raw("metadata", raw)?;
    }
    if let Some(value) = &shape.service_tier {
        fields.generated("service_tier", |out| write_json_string(out, value))?;
    }
    if let Some(store) = shape.store {
        fields.generated("store", |out| write_bool(out, store))?;
    }
    write_chat_reasoning(&mut fields, policy)?;
    fields.required("stream", |out| write_bool(out, policy.stream))?;
    if policy.stream {
        write_chat_stream_options(&mut fields, policy)?;
    } else {
        fields.suppress("stream_options");
    }
    fields.finish()?;
    out.write_all(b"}").ok()
}

fn write_responses_text_blocks<W: std::io::Write>(
    out: &mut W,
    content: &str,
    first_block: &mut bool,
) -> Option<()> {
    if content.starts_with('"') {
        if !json_string_literal_valid(content) {
            return None;
        }
        if content == "\"\"" {
            return Some(());
        }
        if !std::mem::take(first_block) {
            out.write_all(b",").ok()?;
        }
        out.write_all(b"{\"type\":\"text\",\"text\":").ok()?;
        out.write_all(content.as_bytes()).ok()?;
        out.write_all(b"}").ok()?;
        return Some(());
    }
    for_each_element(content, |element| {
        let text = parse_responses_chat_text_part(element)?;
        if text == "\"\"" {
            return Some(());
        }
        if !std::mem::take(first_block) {
            out.write_all(b",").ok()?;
        }
        out.write_all(b"{\"type\":\"text\",\"text\":").ok()?;
        out.write_all(text.as_bytes()).ok()?;
        out.write_all(b"}").ok()?;
        Some(())
    })
}

fn write_responses_user_messages_blocks<W: std::io::Write>(
    out: &mut W,
    content: &str,
    parts: &[OpenAiUserPart<'_>],
    first_block: &mut bool,
) -> Option<()> {
    if content.starts_with('"') {
        return write_responses_text_blocks(out, content, first_block);
    }
    for part in parts {
        match part {
            OpenAiUserPart::Text(raw) if raw.len() > 2 => {
                if !std::mem::take(first_block) {
                    out.write_all(b",").ok()?;
                }
                out.write_all(b"{\"type\":\"text\",\"text\":").ok()?;
                out.write_all(raw.as_bytes()).ok()?;
                out.write_all(b"}").ok()?;
            }
            OpenAiUserPart::Text(_) => {}
            OpenAiUserPart::Image(image) => {
                if !image.detail.is_empty() {
                    return None;
                }
                if !std::mem::take(first_block) {
                    out.write_all(b",").ok()?;
                }
                out.write_all(b"{\"type\":\"image\",\"source\":{").ok()?;
                if !image.url.is_empty() {
                    out.write_all(b"\"type\":\"url\",\"url\":").ok()?;
                    write_json_string(out, image.url)?;
                } else {
                    out.write_all(b"\"type\":\"base64\",\"media_type\":").ok()?;
                    write_json_string(out, image.media_type)?;
                    out.write_all(b",\"data\":").ok()?;
                    write_json_string(out, image.data)?;
                }
                out.write_all(b"}}").ok()?;
            }
            OpenAiUserPart::Document(document) => {
                if !document.detail.is_empty() {
                    return None;
                }
                // A URL document keeps the old guard: Messages cannot carry a
                // Responses filename. Only inline files map it to a title.
                if !document.url.is_empty() && !document.filename.is_empty() {
                    return None;
                }
                // Messages has an explicit text source form; the borrowed
                // span is still the base64 payload, so the canonical path owns
                // the plain-text case.
                if document.media_type != DOCUMENT_PDF && !document.media_type.is_empty() {
                    return None;
                }
                if !std::mem::take(first_block) {
                    out.write_all(b",").ok()?;
                }
                out.write_all(b"{\"type\":\"document\",\"source\":{").ok()?;
                if !document.url.is_empty() {
                    out.write_all(b"\"type\":\"url\",\"url\":").ok()?;
                    write_json_string(out, document.url)?;
                } else {
                    out.write_all(b"\"type\":\"base64\",\"media_type\":").ok()?;
                    write_json_string(out, document.media_type)?;
                    out.write_all(b",\"data\":").ok()?;
                    write_json_string(out, document.data)?;
                }
                out.write_all(b"}").ok()?;
                if !document.filename.is_empty() {
                    out.write_all(b",\"title\":").ok()?;
                    write_json_string(out, document.filename)?;
                }
                out.write_all(b"}").ok()?;
            }
        }
    }
    Some(())
}

fn write_responses_tools_to_messages<W: std::io::Write>(
    out: &mut W,
    tools: &ResponsesTools<'_>,
) -> Option<()> {
    out.write_all(b"[").ok()?;
    let mut first = true;
    let mut write_tool = |tool: &BorrowedFunctionTool<'_>| -> Option<()> {
        if tool.strict == Some(true) {
            return None;
        }
        if !first {
            out.write_all(b",").ok()?;
        }
        first = false;
        out.write_all(b"{\"name\":").ok()?;
        write_json_string(out, &tool.name)?;
        if let Some(raw) = tool.description {
            if raw.len() > 2 {
                out.write_all(b",\"description\":").ok()?;
                out.write_all(raw.as_bytes()).ok()?;
            }
        }
        out.write_all(b",\"input_schema\":").ok()?;
        match tool.parameters {
            None => out.write_all(EMPTY_SCHEMA).ok()?,
            Some(raw) => public::raw::write_compact_value(out, raw)?,
        }
        out.write_all(b"}").ok()
    };
    match tools {
        ResponsesTools::Raw(raw) => {
            for_each_element(raw, |element| {
                let tool = parse_borrowed_function_tool(element)?;
                write_tool(&tool)
            })?;
        }
        ResponsesTools::Flattened(tools) => {
            for tool in tools {
                write_tool(tool)?;
            }
        }
    }
    out.write_all(b"]").ok()
}

fn write_responses_system_messages<W: std::io::Write>(
    out: &mut W,
    shape: &ResponsesChatShape<'_>,
) -> Option<()> {
    let mut first = true;
    out.write_all(b"\"").ok()?;
    if let Some(instructions) = shape.instructions {
        if instructions.len() > 2 {
            out.write_all(&instructions.as_bytes()[1..instructions.len() - 1])
                .ok()?;
            first = false;
        }
    }
    let mut leading = true;
    for item in &shape.items {
        match item {
            ResponsesChatItem::System(content) if leading => {
                if !responses_chat_content_has_parts(content) {
                    continue;
                }
                if !first {
                    out.write_all(b"\\n\\n").ok()?;
                }
                first = false;
                let mut part_first = true;
                write_responses_chat_text_contents(out, content, b"\\n\\n", &mut part_first)?;
            }
            ResponsesChatItem::System(_) => {}
            ResponsesChatItem::Compaction => {}
            _ => leading = false,
        }
    }
    out.write_all(b"\"").ok()
}

fn write_responses_to_messages_messages<W: std::io::Write>(
    out: &mut W,
    shape: &ResponsesChatShape<'_>,
) -> Option<()> {
    out.write_all(b"[").ok()?;
    let mut scratch = Vec::new();
    let mut writer = ChatMessagesWriter {
        out,
        first_message: true,
        open: None,
    };
    let mut seen_conversation = false;
    for item in &shape.items {
        match item {
            ResponsesChatItem::System(content) => {
                if seen_conversation && responses_chat_content_has_parts(content) {
                    writer.begin(MessagesRole::System)?;
                    let mut first_block = true;
                    write_responses_text_blocks(writer.out, content, &mut first_block)?;
                }
            }
            ResponsesChatItem::Compaction => {}
            ResponsesChatItem::User(content, parts) => {
                seen_conversation = true;
                let parts = &shape.user_parts[parts.clone()];
                if !responses_user_parts_nonempty(content, parts) {
                    continue;
                }
                writer.begin(MessagesRole::User)?;
                let mut first_block = true;
                write_responses_user_messages_blocks(writer.out, content, parts, &mut first_block)?;
            }
            ResponsesChatItem::Output { call_id, output } => {
                seen_conversation = true;
                writer.begin(MessagesRole::User)?;
                writer
                    .out
                    .write_all(b"{\"type\":\"tool_result\",\"tool_use_id\":")
                    .ok()?;
                write_json_string(writer.out, simple_string_value(call_id)?)?;
                writer.out.write_all(b",\"content\":\"").ok()?;
                let mut first = true;
                write_responses_chat_text_contents(writer.out, output, b"\\n", &mut first)?;
                writer.out.write_all(b"\"}").ok()?;
            }
            ResponsesChatItem::Assistant(content) => {
                seen_conversation = true;
                if !responses_text_content_nonempty(content) {
                    continue;
                }
                writer.begin(MessagesRole::Assistant)?;
                let mut first_block = true;
                write_responses_text_blocks(writer.out, content, &mut first_block)?;
            }
            ResponsesChatItem::Thinking { .. } => {}
            ResponsesChatItem::Call {
                id,
                name,
                arguments,
            } => {
                seen_conversation = true;
                writer.begin(MessagesRole::Assistant)?;
                writer
                    .out
                    .write_all(b"{\"type\":\"tool_use\",\"id\":")
                    .ok()?;
                write_json_string(writer.out, simple_string_value(id)?)?;
                writer.out.write_all(b",\"name\":").ok()?;
                write_json_string(writer.out, name)?;
                writer.out.write_all(b",\"input\":").ok()?;
                write_chat_arguments_object(writer.out, *arguments, &mut scratch)?;
                writer.out.write_all(b"}").ok()?;
            }
        }
    }
    writer.finish()
}

fn write_responses_messages<W: std::io::Write>(
    out: &mut W,
    _snapshot: &RequestSnapshot<'_>,
    policy: &TargetPolicy<'_>,
    shape: &ResponsesChatShape<'_>,
) -> Option<()> {
    if messages_reasoning_on(policy) && (shape.temperature.is_some() || shape.top_p.is_some()) {
        return None;
    }
    let max_tokens = policy
        .max_tokens_override
        .or(shape.max_tokens)
        .or(policy.default_max_tokens);
    out.write_all(b"{").ok()?;
    let mut fields = TargetWriter::new(out, policy, MESSAGES_TARGET_KEYS);
    fields.required("model", |out| write_json_string(out, policy.model))?;
    let mut leading_system = shape.instructions.is_some();
    let mut leading = true;
    for item in &shape.items {
        match item {
            ResponsesChatItem::System(content) if leading => {
                leading_system |= responses_chat_content_has_parts(content);
            }
            ResponsesChatItem::System(_) => {}
            ResponsesChatItem::Compaction => {}
            _ => leading = false,
        }
    }
    if leading_system {
        fields.generated("system", |out| write_responses_system_messages(out, shape))?;
    }
    fields.generated("messages", |out| {
        write_responses_to_messages_messages(out, shape)
    })?;
    if let Some(tools) = &shape.tools {
        fields.generated("tools", |out| write_responses_tools_to_messages(out, tools))?;
    }
    if let Some(choice) = &shape.tool_choice {
        fields.generated("tool_choice", |out| {
            write_messages_tool_choice_from_responses(out, choice, shape)
        })?;
    } else if shape.parallel_tool_calls == Some(false) && shape.tools.is_some() {
        fields.generated("tool_choice", |out| {
            write_messages_tool_choice_from_responses(out, &ToolChoiceView::Auto, shape)
        })?;
    }
    fields.write_max("max_tokens", max_tokens)?;
    if let Some(raw) = shape.temperature {
        fields.generated_raw("temperature", raw)?;
    }
    if let Some(raw) = shape.top_p {
        fields.generated_raw("top_p", raw)?;
    }
    write_messages_reasoning(&mut fields, policy, shape.response_format.as_ref())?;
    fields.required("stream", |out| write_bool(out, policy.stream))?;
    fields.finish()?;
    out.write_all(b"}").ok()
}

fn write_messages_tool_choice_from_responses<W: std::io::Write>(
    out: &mut W,
    choice: &ToolChoiceView<'_>,
    shape: &ResponsesChatShape<'_>,
) -> Option<()> {
    let disable_parallel = shape.parallel_tool_calls == Some(false)
        && shape.tools.as_ref().is_some_and(|tools| !tools.is_empty());
    let (kind, name) = match choice {
        ToolChoiceView::Auto => ("auto", None),
        ToolChoiceView::None => ("none", None),
        ToolChoiceView::Required => ("any", None),
        ToolChoiceView::Tool(name) => ("tool", Some(name.as_ref())),
    };
    write_messages_choice(out, kind, name, disable_parallel)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn protocol(name: &str) -> Protocol {
        match name {
            "openai-chat" => Protocol::OpenAiChat,
            "openai-responses" => Protocol::OpenAiResponses,
            "anthropic-messages" => Protocol::AnthropicMessages,
            _ => panic!("unknown protocol {name}"),
        }
    }

    /// The conformance fixture describes the final vendor wire. Sluice's Go
    /// preparation strips the standalone identity hints after conversion, so
    /// codec fixture comparisons apply the same egress boundary.
    fn strip_vendor_identity(mut value: Value) -> Value {
        if let Some(object) = value.as_object_mut() {
            for key in ["prompt_cache_key", "safety_identifier", "user"] {
                object.remove(key);
            }
            if let Some(metadata) = object.get_mut("metadata").and_then(Value::as_object_mut) {
                metadata.remove("user_id");
            }
        }
        value
    }

    fn parse_snapshot(body: &Value, source: Protocol, _stream: bool) -> RequestSnapshot<'static> {
        // The fixtures are leaked in this test module so the snapshot can use
        // the borrowed RawValue form exactly as the production caller does.
        let bytes: &'static [u8] = Box::leak(
            serde_json::to_vec(body)
                .expect("fixture body is serializable")
                .into_boxed_slice(),
        );
        let (snapshot, _, _) =
            RequestSnapshot::parse(bytes, source).expect("fixture body must parse");
        if source != Protocol::Gemini {
            assert!(snapshot.model().is_some(), "fixture model");
        }
        snapshot
    }

    fn decode_fixture(raw: &str) -> (Value, RequestIr, Protocol, bool) {
        let fixture: Value = serde_json::from_str(raw).expect("fixture JSON");
        let source = protocol(fixture["inbound"].as_str().expect("inbound"));
        let target = protocol(fixture["target"].as_str().expect("target"));
        let stream = fixture["stream"].as_bool().expect("stream");
        let snapshot = parse_snapshot(&fixture["client_body"], source, stream);
        let ir = decode_request(source, &snapshot, stream).expect("fixture request decodes");
        (fixture, ir, target, stream)
    }

    fn convert(body: Value, source: Protocol, target: Protocol, stream: bool) -> Value {
        let snapshot = parse_snapshot(&body, source, stream);
        let ir = decode_request(source, &snapshot, stream).expect("source decodes");
        let encoded = encode_request(target, &ir, "wire-large", &BodyOverrides::default())
            .expect("target encodes");
        serde_json::from_slice(&encoded).expect("target body is JSON")
    }

    fn decode_raw(body: &str, source: Protocol, stream: bool) -> Result<RequestIr, AdapterError> {
        let bytes: &'static [u8] = Box::leak(body.as_bytes().to_vec().into_boxed_slice());
        let (snapshot, _, _) = RequestSnapshot::parse(bytes, source).map_err(AdapterError::new)?;
        decode_request(source, &snapshot, stream)
    }

    fn decode_value(
        body: Value,
        source: Protocol,
        stream: bool,
    ) -> Result<RequestIr, AdapterError> {
        let snapshot = parse_snapshot(&body, source, stream);
        decode_request(source, &snapshot, stream)
    }

    fn unknown_field(path: &str) -> UnknownField {
        UnknownField {
            path: path.to_owned(),
        }
    }

    #[test]
    fn supported_cross_request_corpus_matches_pinned_fixtures() {
        let corpus = [
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-anthropic-messages-text.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-anthropic-messages-text-stream.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-anthropic-messages-tools.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-anthropic-messages-tool-history.json"),
            include_str!("../../../testdata/conformance/request/request-cross-anthropic-messages-to-openai-chat-text.json"),
            include_str!("../../../testdata/conformance/request/request-cross-anthropic-messages-to-openai-chat-text-stream.json"),
            include_str!("../../../testdata/conformance/request/request-cross-anthropic-messages-to-openai-chat-tools.json"),
            include_str!("../../../testdata/conformance/request/request-cross-anthropic-messages-to-openai-chat-tool-history.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-openai-responses-text.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-openai-responses-text-stream.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-openai-responses-tools.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-openai-responses-tool-history.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-openai-chat-text.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-openai-chat-text-stream.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-openai-chat-tools.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-openai-chat-tool-history.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-openai-responses-hints.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-anthropic-messages-hints.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-openai-chat-hints.json"),
            include_str!("../../../testdata/conformance/request/request-same-openai-chat-hints.json"),
        ];
        for raw in corpus {
            let (fixture, ir, target, _) = decode_fixture(raw);
            let encoded = encode_request(target, &ir, "wire-large", &BodyOverrides::default())
                .unwrap_or_else(|error| panic!("{}: {error}", fixture["id"]));
            let actual: Value = serde_json::from_slice(&encoded).expect("encoded JSON");
            assert_eq!(
                strip_vendor_identity(actual),
                fixture["expect"]["body"],
                "{}",
                fixture["id"]
            );
        }
    }

    #[test]
    fn messages_to_responses_text_stream_preserves_limits_and_stream() {
        let body = json!({
            "model": "build",
            "max_tokens": 256,
            "stream": true,
            "system": [
                {"type": "text", "text": "system alpha"},
                {"type": "text", "text": "system tail"}
            ],
            "messages": [
                {"role": "user", "content": [{"type": "text", "text": "user beta"}]}
            ]
        });
        let target = convert(
            body,
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            true,
        );
        assert_eq!(
            target,
            json!({
                "model": "wire-large",
                "instructions": "system alpha\n\nsystem tail",
                "input": [{
                    "type": "message",
                    "role": "user",
                    "content": [{"type": "input_text", "text": "user beta"}]
                }],
                "max_output_tokens": 256,
                "stream": true,
                "store": false
            })
        );
    }

    #[test]
    fn messages_to_responses_tools_and_tool_history_pair_ids() {
        let body = json!({
            "model": "build",
            "max_tokens": 128,
            "system": "system alpha",
            "messages": [
                {"role": "user", "content": "use the tools"},
                {"role": "assistant", "content": [
                    {"type": "tool_use", "id": "call_a", "name": "read_file", "input": {"path": "alpha.txt"}},
                    {"type": "tool_use", "id": "call_b", "name": "list_dir", "input": {"path": "/"}}
                ]},
                {"role": "user", "content": [
                    {"type": "tool_result", "tool_use_id": "call_a", "content": "alpha file contents"},
                    {"type": "tool_result", "tool_use_id": "call_b", "content": "beta directory listing"},
                    {"type": "text", "text": "finish"}
                ]}
            ],
            "tools": [
                {"name": "read_file", "description": "Read a file", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}},
                {"name": "list_dir", "description": "List a directory", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}}
            ]
        });
        let target = convert(
            body,
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            false,
        );
        assert_eq!(
            target,
            json!({
                "model": "wire-large",
                "instructions": "system alpha",
                "input": [
                    {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "use the tools"}]},
                    {"type": "function_call", "call_id": "call_a", "name": "read_file", "arguments": "{\"path\":\"alpha.txt\"}"},
                    {"type": "function_call", "call_id": "call_b", "name": "list_dir", "arguments": "{\"path\":\"/\"}"},
                    {"type": "function_call_output", "call_id": "call_a", "output": "alpha file contents"},
                    {"type": "function_call_output", "call_id": "call_b", "output": "beta directory listing"},
                    {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "finish"}]}
                ],
                "tools": [
                    {"type": "function", "name": "read_file", "description": "Read a file", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}},
                    {"type": "function", "name": "list_dir", "description": "List a directory", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}
                ],
                "max_output_tokens": 128,
                "stream": false,
                "store": false
            })
        );
    }

    #[test]
    fn responses_to_messages_tool_history_keeps_distinct_calls_and_results() {
        let body = json!({
            "model": "build",
            "instructions": "system alpha",
            "max_output_tokens": 128,
            "input": [
                {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "use the tools"}]},
                {"type": "function_call", "call_id": "call_a", "name": "read_file", "arguments": "{\"path\":\"alpha.txt\"}"},
                {"type": "function_call", "call_id": "call_b", "name": "list_dir", "arguments": "{\"path\":\"/\"}"},
                {"type": "function_call_output", "call_id": "call_a", "output": "alpha file contents"},
                {"type": "function_call_output", "call_id": "call_b", "output": "beta directory listing"},
                {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "finish"}]}
            ],
            "tools": [
                {"type": "function", "name": "read_file", "description": "Read a file", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}},
                {"type": "function", "name": "list_dir", "description": "List a directory", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}
            ]
        });
        let target = convert(
            body,
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            false,
        );
        assert_eq!(
            target,
            json!({
                "model": "wire-large",
                "max_tokens": 128,
                "system": "system alpha",
                "messages": [
                    {"role": "user", "content": [{"type": "text", "text": "use the tools"}]},
                    {"role": "assistant", "content": [
                        {"type": "tool_use", "id": "call_a", "name": "read_file", "input": {"path": "alpha.txt"}},
                        {"type": "tool_use", "id": "call_b", "name": "list_dir", "input": {"path": "/"}}
                    ]},
                    {"role": "user", "content": [
                        {"type": "tool_result", "tool_use_id": "call_a", "content": "alpha file contents"},
                        {"type": "tool_result", "tool_use_id": "call_b", "content": "beta directory listing"},
                        {"type": "text", "text": "finish"}
                    ]}
                ],
                "tools": [
                    {"name": "read_file", "description": "Read a file", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}},
                    {"name": "list_dir", "description": "List a directory", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}}
                ],
                "stream": false
            })
        );
    }

    #[test]
    fn reasoning_effort_crosses_exactly_and_round_trips() {
        let chat = json!({
            "model": "build",
            "reasoning_effort": "high",
            "max_tokens": 128,
            "messages": [{"role": "user", "content": "Q"}]
        });
        let messages = convert(
            chat.clone(),
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            false,
        );
        assert_eq!(
            messages,
            json!({
                "model": "wire-large",
                "max_tokens": 128,
                "messages": [{"role": "user", "content": [{"type": "text", "text": "Q"}]}],
                "thinking": {"type": "adaptive"},
                "output_config": {"effort": "high"},
                "stream": false
            })
        );
    }

    #[test]
    fn reasoning_controls_follow_sluice_target_spellings() {
        let chat = json!({
            "model": "build",
            "reasoning_effort": "medium",
            "max_tokens": 128,
            "messages": [{"role": "user", "content": "Q"}]
        });
        let responses = convert(chat, Protocol::OpenAiChat, Protocol::OpenAiResponses, false);
        assert_eq!(responses["reasoning"], json!({"effort": "medium"}));
        assert_eq!(responses["store"], json!(false));

        let messages = json!({
            "model": "build",
            "max_tokens": 128,
            "thinking": {"type": "adaptive"},
            "output_config": {"effort": "low"},
            "messages": [{"role": "user", "content": "Q"}]
        });
        let chat = convert(
            messages,
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            false,
        );
        assert_eq!(chat["reasoning_effort"], json!("low"));

        let responses = json!({
            "model": "build",
            "reasoning": {"effort": "xhigh"},
            "max_output_tokens": 128,
            "input": "Q"
        });
        let messages = convert(
            responses,
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            false,
        );
        assert_eq!(messages["max_tokens"], json!(128));
        assert_eq!(messages["thinking"], json!({"type": "adaptive"}));
        assert_eq!(messages["output_config"], json!({"effort": "xhigh"}));
    }

    #[test]
    fn thinking_budget_and_foreign_thinking_history_are_not_approximated() {
        let messages = json!({
            "model": "build",
            "max_tokens": 128,
            "thinking": {"type": "enabled", "budget_tokens": 2048},
            "messages": [{"role": "user", "content": "Q"}]
        });
        let snapshot = parse_snapshot(&messages, Protocol::AnthropicMessages, false);
        let ir = decode_request(Protocol::AnthropicMessages, &snapshot, false).expect("decode");
        for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
            assert!(
                encode_request(target, &ir, "wire-large", &BodyOverrides::default()).is_err(),
                "budget must not be approximated for {target:?}"
            );
        }

        let signed = json!({
            "model": "build",
            "max_tokens": 128,
            "messages": [
                {"role": "assistant", "content": [
                    {"type": "thinking", "thinking": "secret", "signature": "sig"}
                ]},
                {"role": "user", "content": "Q"}
            ]
        });
        let snapshot = parse_snapshot(&signed, Protocol::AnthropicMessages, false);
        let ir = decode_request(Protocol::AnthropicMessages, &snapshot, false).expect("decode");
        // A foreign signed thinking block drops its signature and text instead of
        // refusing the whole conversion; the same-origin signed content stays
        // strict. Other signed content is exercised by the guard tests.
        for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
            assert!(
                encode_request(target, &ir, "wire-large", &BodyOverrides::default()).is_ok(),
                "signed thinking history is dropped, not refused, for {target:?}"
            );
        }
    }

    #[test]
    fn chat_and_responses_thinking_controls_are_distinct_from_history() {
        let chat = json!({
            "model": "build",
            "reasoning_effort": "none",
            "max_tokens": 128,
            "messages": [{"role": "user", "content": "Q"}]
        });
        let messages = convert(
            chat.clone(),
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            false,
        );
        assert_eq!(messages["thinking"], json!({"type": "disabled"}));
        let responses = convert(chat, Protocol::OpenAiChat, Protocol::OpenAiResponses, false);
        assert_eq!(responses["reasoning"], json!({"effort": "none"}));

        let responses = json!({
            "model": "build",
            "reasoning": {"effort": "low"},
            "max_output_tokens": 128,
            "input": "Q"
        });
        let chat = convert(
            responses,
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            false,
        );
        assert_eq!(chat["reasoning_effort"], json!("low"));
    }

    #[test]
    fn overrides_apply_but_stream_and_model_shape_win() {
        let chat = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}]
        });
        let snapshot = parse_snapshot(&chat, Protocol::OpenAiChat, true);
        let ir = decode_request(Protocol::OpenAiChat, &snapshot, true).expect("decode");
        let mut overrides = BodyOverrides::new();
        overrides.insert("temperature", "0.4".into());
        overrides.insert(
            "stream_options",
            "{\"include_usage\":false,\"future\":1}".into(),
        );
        let encoded =
            encode_request(Protocol::OpenAiChat, &ir, "wire-large", &overrides).expect("encode");
        let value: Value = serde_json::from_slice(&encoded).expect("JSON");
        assert_eq!(value["temperature"], json!(0.4));
        assert_eq!(value["stream"], json!(true));
        assert_eq!(value["stream_options"]["include_usage"], json!(true));
        assert_eq!(value["stream_options"]["future"], json!(1));

        let responses = json!({
            "model": "build",
            "input": "Q",
            "max_output_tokens": 64
        });
        let snapshot = parse_snapshot(&responses, Protocol::OpenAiResponses, false);
        let ir = decode_request(Protocol::OpenAiResponses, &snapshot, false).expect("decode");
        let mut overrides = BodyOverrides::new();
        overrides.insert("store", "true".into());
        let encoded = encode_request(Protocol::OpenAiResponses, &ir, "wire-large", &overrides)
            .expect("encode");
        let value: Value = serde_json::from_slice(&encoded).expect("JSON");
        assert_eq!(
            value["store"],
            json!(true),
            "an explicit Responses store is a real control, not a structural default"
        );

        let encoded = encode_request(
            Protocol::OpenAiResponses,
            &ir,
            "wire-large",
            &BodyOverrides::default(),
        )
        .expect("encode");
        let value: Value = serde_json::from_slice(&encoded).expect("JSON");
        assert_eq!(value["store"], json!(false), "an omitted store stays false");
    }

    #[test]
    fn native_decode_rejects_repeated_snapshot_keys_after_decoding_escapes() {
        for (source, body, field) in [
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","messages":[{"role":"user","content":"Q"}],"temperature":0.2,"temperature":0.3}"#,
                "\"temperature\"",
            ),
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","messages":[{"role":"user","content":"Q"}],"temper\u0061ture":0.2,"temperature":0.3}"#,
                "\"temperature\"",
            ),
            (
                Protocol::OpenAiResponses,
                r#"{"model":"build","input":"Q","input":"Q2"}"#,
                "\"input\"",
            ),
            (
                Protocol::AnthropicMessages,
                r#"{"model":"build","max_tokens":8,"messages":[{"role":"user","content":"Q"}],"messages":[]}"#,
                "\"messages\"",
            ),
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","stream":true,"messages":[{"role":"user","content":"Q"}],"stream_options":{"include_usage":false,"include_\u0075sage":true}}"#,
                "stream_options.\"include_usage\"",
            ),
        ] {
            let error = RequestSnapshot::parse(body.as_bytes(), source)
                .expect_err("snapshot rejects duplicate keys");
            assert!(
                error.contains(&format!("duplicate field {field}")),
                "{source:?}: {body}: {error}"
            );
        }
    }

    #[test]
    fn string_tool_arguments_reject_duplicate_keys_only_for_object_target() {
        for (arguments, expected_object) in [
            (r#"{"x":1,"\u0078":2}"#, None),
            (r#"{ "x": 1, "\u0079": 2 }"#, Some(json!({"x": 1, "y": 2}))),
        ] {
            let chat = json!({
                "model": "build", "max_tokens": 8,
                "messages": [{"role": "assistant", "tool_calls": [
                    {"id": "call_a", "type": "function", "function": {"name": "f", "arguments": arguments}}
                ]}]
            });
            let responses = json!({
                "model": "build", "max_output_tokens": 8,
                "input": [
                    {"type": "function_call", "call_id": "call_a", "name": "f", "arguments": arguments},
                    {"type": "function_call_output", "call_id": "call_a", "output": "ok"}
                ]
            });
            for (body, source, string_target) in [
                (chat, Protocol::OpenAiChat, Protocol::OpenAiResponses),
                (responses, Protocol::OpenAiResponses, Protocol::OpenAiChat),
            ] {
                let ir = decode_value(body, source, false).expect("arguments stay opaque");
                let overrides = BodyOverrides::default();
                let out = encode_request(string_target, &ir, "wire-large", &overrides).unwrap();
                let out: Value = serde_json::from_slice(&out).unwrap();
                let kept = match string_target {
                    Protocol::OpenAiResponses => &out["input"][0]["arguments"],
                    Protocol::OpenAiChat => {
                        &out["messages"][0]["tool_calls"][0]["function"]["arguments"]
                    }
                    Protocol::AnthropicMessages => unreachable!(),
                    Protocol::Gemini | Protocol::Ollama => unreachable!(),
                };
                assert_eq!(kept.as_str(), Some(arguments), "{source:?}");

                let out =
                    encode_request(Protocol::AnthropicMessages, &ir, "wire-large", &overrides);
                if let Some(expected) = &expected_object {
                    let out: Value = serde_json::from_slice(&out.unwrap()).unwrap();
                    assert_eq!(
                        &out["messages"][0]["content"][0]["input"], expected,
                        "{source:?}"
                    );
                } else {
                    assert!(
                        out.unwrap_err()
                            .to_string()
                            .contains("repeat an object key"),
                        "{source:?}"
                    );
                }
            }
        }
    }

    #[test]
    fn rejects_nested_repeated_keys_on_field_decode() {
        for (source, body) in [
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","messages":[{"role":"user","r\u006fle":"assistant","content":"Q"}]}"#,
            ),
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","messages":[{"role":"user","content":"Q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","type":"object"}}}]}"#,
            ),
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","messages":[{"role":"user","content":"Q"}],"stream_options":{"include_usage":false,"include_usage":true}}"#,
            ),
            (
                Protocol::OpenAiResponses,
                r#"{"model":"build","input":[{"type":"message","role":"user","content":"Q","role":"assistant"}]}"#,
            ),
            (
                Protocol::OpenAiResponses,
                r#"{"model":"build","reasoning":{"effort":"low","effort":"low"},"input":"Q"}"#,
            ),
            (
                Protocol::AnthropicMessages,
                r#"{"model":"build","max_tokens":8,"messages":[{"role":"user","content":[{"type":"text","type":"text","text":"Q"}]}]}"#,
            ),
        ] {
            let error = decode_raw(body, source, false).unwrap_err().to_string();
            assert!(
                error.contains("repeats an object key"),
                "{source:?}: {body}: {error}"
            );
        }
    }

    #[test]
    fn nested_escaped_keys_that_are_distinct_still_decode() {
        let body = r#"{"model":"build","messages":[{"role":"user","content":"Q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"m\u006fdel":{"type":"string"},"a":{"type":"number"}}}}}]}"#;
        assert!(decode_raw(body, Protocol::OpenAiChat, false).is_ok());
    }

    #[test]
    fn generic_top_level_names_are_stripped_while_known_refusals_stay() {
        let chat = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}],
            "logprobs": true
        });
        let ir = decode_value(chat, Protocol::OpenAiChat, false).expect("generic name");
        assert_eq!(ir.unknown_fields(), &[unknown_field("/logprobs")]);

        let responses = json!({
            "model": "build",
            "input": "Q",
            "logprobs": true
        });
        let ir = decode_value(responses, Protocol::OpenAiResponses, false).expect("generic name");
        assert_eq!(ir.unknown_fields(), &[unknown_field("/logprobs")]);

        // Messages metadata is protocol-owned: it names only `user_id`, so an
        // unknown sibling is reported by path without its value. Chat metadata
        // stays opaque and is never reported.
        let messages = json!({
            "model": "build",
            "max_tokens": 8,
            "messages": [{"role": "user", "content": "Q"}],
            "metadata": {"trace": "x"}
        });
        let ir =
            decode_value(messages, Protocol::AnthropicMessages, false).expect("metadata sibling");
        assert_eq!(ir.unknown_fields(), &[unknown_field("/metadata/trace")]);

        let chat = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}],
            "metadata": {"trace": "x"}
        });
        let ir = decode_value(chat, Protocol::OpenAiChat, false).expect("opaque metadata");
        assert!(ir.unknown_fields().is_empty());

        for body in [
            json!({"model": "build", "messages": [{"role": "user", "content": "Q"}],
                "web_search_options": {}}),
            json!({"model": "build", "messages": [{"role": "user", "content": "Q"}],
                "n": 2}),
            json!({"model": "build", "input": "Q", "item_reference": "r1"}),
        ] {
            let source = if body.get("messages").is_some() {
                Protocol::OpenAiChat
            } else {
                Protocol::OpenAiResponses
            };
            assert!(decode_value(body, source, false).is_err());
        }
    }

    #[test]
    fn ignored_envelope_options_and_supported_options_are_accepted() {
        // Chat validates and ignores `n:1` and `stream_options`, and keeps the
        // supported sampling controls in the IR.
        let chat = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}],
            "n": 1,
            "stream_options": {"include_usage": false}
        });
        assert!(decode_value(chat, Protocol::OpenAiChat, false).is_ok());
        assert!(decode_value(
            json!({
                "model": "build",
                "messages": [{"role": "user", "content": "Q"}],
                "n": 2
            }),
            Protocol::OpenAiChat,
            false,
        )
        .is_err());
        let ir = decode_value(
            json!({
                "model": "build",
                "messages": [{"role": "user", "content": "Q"}],
                "stream_options": {"unknown": true}
            }),
            Protocol::OpenAiChat,
            false,
        )
        .expect("a generic stream_options sibling is stripped");
        assert_eq!(
            ir.unknown_fields(),
            &[unknown_field("/stream_options/unknown")]
        );

        // Responses validates and ignores the stateless envelope; a truthy or
        // non-empty value is not ignorable.
        for body in [
            json!({"model": "build", "input": "Q", "store": false}),
            json!({"model": "build", "input": "Q", "background": false}),
            json!({"model": "build", "input": "Q", "include": []}),
            json!({"model": "build", "input": "Q",
                "include": ["reasoning.encrypted_content"]}),
            json!({"model": "build", "input": "Q", "stream_options": {}}),
            json!({"model": "build", "input": "Q", "store": null}),
            json!({"model": "build", "input": "Q", "include": null}),
            json!({"model": "build", "input": "Q", "include": ["reasoning.summary"]}),
            json!({"model": "build", "input": "Q", "include": ["reasoning.encrypted_content", "future.scope"]}),
            json!({"model": "build", "input": "Q", "previous_response_id": null}),
        ] {
            assert!(
                decode_value(body.clone(), Protocol::OpenAiResponses, false).is_ok(),
                "{body}"
            );
        }

        for body in [
            json!({"model": "build", "input": "Q", "background": true}),
            json!({"model": "build", "input": "Q", "stream_options": {"include_usage": true}}),
        ] {
            assert!(
                decode_value(body.clone(), Protocol::OpenAiResponses, false).is_err(),
                "{body}"
            );
        }

        // Messages accepts the supported stop list and keeps it in the IR.
        let messages = json!({
            "model": "build",
            "max_tokens": 8,
            "messages": [{"role": "user", "content": "Q"}],
            "stop_sequences": ["END"]
        });
        let ir = decode_value(messages, Protocol::AnthropicMessages, false).expect("decode");
        assert_eq!(ir.stop, vec!["END"]);
    }

    #[test]
    fn accepted_chat_options_are_carried_into_the_ir() {
        let body = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}],
            "max_tokens": 64,
            "temperature": 0.2,
            "top_p": 0.9,
            "top_k": 5,
            "seed": 7,
            "stop": ["END"],
            "parallel_tool_calls": true
        });
        let ir = decode_value(body, Protocol::OpenAiChat, false).expect("accepted options decode");
        assert_eq!(ir.max_tokens, Some(64));
        assert!(ir.temperature.is_some());
        assert!(ir.top_p.is_some());
        assert_eq!(ir.top_k, Some(5));
        assert_eq!(ir.seed, Some(7));
        assert_eq!(ir.stop, vec!["END"]);
        assert_eq!(ir.parallel_tool_calls, Some(true));
    }

    #[test]
    fn responses_store_and_include_treat_null_as_omitted() {
        for body in [
            json!({"model": "build", "store": null, "input": "Q"}),
            json!({"model": "build", "include": ["reasoning.summary"], "input": "Q"}),
            json!({"model": "build", "include": null, "input": "Q"}),
        ] {
            let bytes = serde_json::to_vec(&body).expect("JSON");
            let (snapshot, _, _) =
                RequestSnapshot::parse(&bytes, Protocol::OpenAiResponses).expect("snapshot");
            assert!(
                decode_request(Protocol::OpenAiResponses, &snapshot, false).is_ok(),
                "{body}"
            );
        }
        let body = json!({"model": "build", "previous_response_id": "r1", "input": "Q"});
        let bytes = serde_json::to_vec(&body).expect("JSON");
        let (snapshot, _, _) =
            RequestSnapshot::parse(&bytes, Protocol::OpenAiResponses).expect("snapshot");
        assert!(
            decode_request(Protocol::OpenAiResponses, &snapshot, false).is_err(),
            "{body}"
        );

        // An explicit `store` is a retention control, not a state reference:
        // both OpenAI targets keep it and Messages drops it as a hint.
        let body = json!({
            "model": "build",
            "store": true,
            "max_output_tokens": 128,
            "input": "Q"
        });
        let ir = decode_value(body, Protocol::OpenAiResponses, false).expect("store true converts");
        assert_eq!(ir.store, Some(true));
        for (target, kept) in [
            (Protocol::OpenAiResponses, true),
            (Protocol::OpenAiChat, true),
            (Protocol::AnthropicMessages, false),
        ] {
            let encoded = encode_request(target, &ir, "wire-large", &BodyOverrides::default())
                .expect("hint target encodes");
            let value: Value = serde_json::from_slice(&encoded).expect("JSON");
            assert_eq!(
                value.get("store").is_some(),
                kept,
                "{target:?} must {} the store hint",
                if kept { "keep" } else { "omit" }
            );
            if kept {
                assert_eq!(value["store"], json!(true), "{target:?}");
            }
        }

        let body = json!({
            "model": "build",
            "include": ["reasoning.encrypted_content"],
            "input": "Q"
        });
        let ir = decode_value(body, Protocol::OpenAiResponses, false)
            .expect("the only supported include entry converts");
        assert!(ir.include_encrypted);
    }

    #[test]
    fn missing_messages_max_tokens_is_an_error_without_an_override() {
        let chat = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}]
        });
        let snapshot = parse_snapshot(&chat, Protocol::OpenAiChat, false);
        let ir = decode_request(Protocol::OpenAiChat, &snapshot, false).expect("decode");
        assert!(encode_request(
            Protocol::AnthropicMessages,
            &ir,
            "wire-large",
            &BodyOverrides::default()
        )
        .is_err());

        let mut overrides = BodyOverrides::new();
        overrides.insert("max_tokens", "64".into());
        let encoded = encode_request(Protocol::AnthropicMessages, &ir, "wire-large", &overrides)
            .expect("override supplies the required limit");
        let value: Value = serde_json::from_slice(&encoded).expect("JSON");
        assert_eq!(value["max_tokens"], json!(64));
    }

    #[test]
    fn stateless_responses_passthrough_keeps_replay_fields_and_defaults_store() {
        let raw = include_str!(
            "../../../testdata/conformance/request/request-same-openai-responses-encrypted-replay.json"
        );
        let fixture: Value = serde_json::from_str(raw).expect("fixture JSON");
        let snapshot = parse_snapshot(&fixture["client_body"], Protocol::OpenAiResponses, true);
        let encoded = passthrough_responses(&snapshot, "wire-large", &BodyOverrides::default())
            .expect("a stateless Responses body passes through");
        let actual: Value = serde_json::from_slice(&encoded).expect("encoded JSON");
        assert_eq!(strip_vendor_identity(actual), fixture["expect"]["body"]);

        let body = json!({"model": "build", "input": "Q"});
        let snapshot = parse_snapshot(&body, Protocol::OpenAiResponses, false);
        let encoded = passthrough_responses(&snapshot, "wire-large", &BodyOverrides::default())
            .expect("an omitted store is a stateless default");
        let actual: Value = serde_json::from_slice(&encoded).expect("encoded JSON");
        assert_eq!(actual["store"], json!(false));
    }

    #[test]
    fn stateless_responses_overrides_cannot_repair_invalid_original_fields() {
        for (raw, field, replacement) in [
            (
                r#"{"model":"build","input":[{"role":"user","content":[{"type":"input_text","text":"one","text":"two"}]}]}"#,
                "input",
                r#""replacement""#,
            ),
            (r#"{"model":"build"}"#, "input", r#""replacement""#),
            (
                r#"{"model":"build","input":"Q","store":null}"#,
                "store",
                "false",
            ),
        ] {
            let (snapshot, _, _) =
                RequestSnapshot::parse(raw.as_bytes(), Protocol::OpenAiResponses).unwrap();
            let mut overrides = BodyOverrides::new();
            overrides.insert(field, replacement.into());
            let error = passthrough_responses(&snapshot, "wire", &overrides)
                .expect_err("original admission must run before considering overlays");
            assert!(error.is_invalid_admission(), "{error}");
        }
    }

    #[test]
    fn stateless_responses_validates_the_effective_turn_and_controls() {
        let raw = r#"{"model":"build","stream":true,"input":[ {"role":"user","content":[{"type":"input_image","image_url":"https://example.test/image.png"}]} ],"metadata":{ "id" : "keep" }}"#;
        let (snapshot, _, stream) =
            RequestSnapshot::parse(raw.as_bytes(), Protocol::OpenAiResponses).unwrap();
        for (field, value) in [
            ("input", "null"),
            ("input", "{}"),
            ("input", "[]"),
            ("input", r#"[{"role":"user","role":"user","content":"Q"}]"#),
            ("input", r#""Q" "trailing""#),
            ("input", "[1]"),
            ("input", r#"[{"role":"assistant","content":7}]"#),
            (
                "input",
                r#"[{"type":"function_call_output","call_id":"x","output":"orphan"}]"#,
            ),
            (
                "input",
                r#"[{"type":"item_reference","id":"account-bound"}]"#,
            ),
            ("previous_response_id", "null"),
            ("conversation", "null"),
            ("prompt", "null"),
            ("item_reference", "null"),
            ("store", "null"),
            ("background", "true"),
            ("include", r#"["reasoning.summary"]"#),
            ("stream", "false"),
            ("stream_options", r#"{"include_obfuscation":"yes"}"#),
            ("metadata", "not-json"),
        ] {
            let mut overrides = BodyOverrides::new();
            overrides.insert(field, value.into());
            assert!(
                passthrough_responses(&snapshot, "wire", &overrides).is_err(),
                "{field}={value}"
            );
        }
        let mut defaults = BodyOverrides::new();
        defaults.insert_default("background", "true".into());
        assert!(passthrough_responses(&snapshot, "wire", &defaults).is_err());

        let mut overrides = BodyOverrides::new();
        overrides.insert("input", r#""replacement""#.into());
        overrides.insert_default("input", "not-json".into());
        let encoded = passthrough_responses(&snapshot, "wire", &overrides).unwrap();
        let value: Value = serde_json::from_slice(&encoded).unwrap();
        assert_eq!(value["input"], "replacement");

        let encoded = passthrough_responses(&snapshot, "wire", &BodyOverrides::new()).unwrap();
        let encoded = std::str::from_utf8(&encoded).unwrap();
        for field in ["input", "metadata"] {
            assert!(encoded.contains(snapshot.raw_field(field).unwrap()));
        }
        assert!(
            decode_request(Protocol::OpenAiResponses, &snapshot, stream).is_ok(),
            "a supported input_image is a valid admission"
        );
        let (invalid, _, _) =
            RequestSnapshot::parse(br#"{"model":"build"}"#, Protocol::OpenAiResponses).unwrap();
        assert!(
            passthrough_responses(&invalid, "wire", &BodyOverrides::new())
                .unwrap_err()
                .is_invalid_admission()
        );
        assert!(decode_request(Protocol::OpenAiResponses, &invalid, false)
            .unwrap_err()
            .is_invalid_admission());
    }

    #[test]
    fn chat_plain_text_documents_are_text_and_require_utf8() {
        let raw = r#"{"model":"build","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/plain;base64,SGVsbG8=","filename":"a.txt"}}]}]}"#;
        let ir = decode_raw(raw, Protocol::OpenAiChat, false).expect("plain text file is valid");
        let overrides = BodyOverrides::new();
        let chat = encode_request_value(Protocol::OpenAiChat, &ir, "wire", &overrides).unwrap();
        assert_eq!(
            chat["messages"][0]["content"],
            json!([{"type":"text","text":"a.txt\nHello"}])
        );
        let invalid = r#"{"model":"build","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/plain;base64,/w=="}}]}]}"#;
        assert!(
            decode_raw(invalid, Protocol::OpenAiChat, false).is_err(),
            "invalid UTF-8 stays a typed rejection"
        );
    }

    #[test]
    fn empty_text_with_image_survives_chat_and_responses_conversion() {
        let raw = r#"{"model":"build","messages":[{"role":"user","content":[{"type":"text","text":""},{"type":"image_url","image_url":{"url":"https://example.test/image.png"}}]}]}"#;
        let ir = decode_raw(raw, Protocol::OpenAiChat, false).expect("empty text is valid");
        let overrides = BodyOverrides::new();
        let chat = encode_request_value(Protocol::OpenAiChat, &ir, "wire", &overrides).unwrap();
        assert_eq!(
            chat["messages"][0]["content"][0],
            json!({"type":"text","text":""})
        );
        let responses =
            encode_request_value(Protocol::OpenAiResponses, &ir, "wire", &overrides).unwrap();
        assert_eq!(
            responses["input"][0]["content"][0],
            json!({"type":"input_text","text":""})
        );
        let ir = decode_value(responses, Protocol::OpenAiResponses, false).unwrap();
        assert!(
            matches!(ir.messages[0].parts.as_slice(), [RequestPart::Text { text, .. }, RequestPart::Image(_)] if text.is_empty())
        );
    }

    #[test]
    fn well_formed_media_that_a_target_cannot_encode_is_unsupported_media() {
        let chat_audio = include_str!(
            "../../../testdata/conformance/request/request-same-openai-chat-audio-wav.json"
        );
        let fixture: Value = serde_json::from_str(chat_audio).unwrap();
        let ir = decode_value(fixture["client_body"].clone(), Protocol::OpenAiChat, false).unwrap();
        for target in [Protocol::OpenAiResponses, Protocol::AnthropicMessages] {
            let error =
                encode_request_value(target, &ir, "wire", &BodyOverrides::new()).unwrap_err();
            assert!(error.is_unsupported_media(), "{target:?}: {error}");
        }
        let mut malformed = fixture["client_body"].clone();
        malformed["messages"][0]["content"][1]["input_audio"]["data"] = json!("not base64");
        let error = decode_value(malformed, Protocol::OpenAiChat, false).unwrap_err();
        assert!(!error.is_unsupported_media(), "{error}");

        let text_file = json!({"type":"input_file","file_data":"data:text/plain;base64,SGVsbG8="});
        let ir = decode_value(
            json!({"model":"build","input":[{"role":"user","content":[text_file]}]}),
            Protocol::OpenAiResponses,
            false,
        )
        .unwrap();
        let chat =
            encode_request_value(Protocol::OpenAiChat, &ir, "wire", &BodyOverrides::new()).unwrap();
        assert_eq!(
            chat["messages"][0]["content"],
            json!([{"type":"text","text":"Hello"}])
        );

        let url_file = json!({"type":"input_file","file_url":"https://example.test/report.pdf"});
        let ir = decode_value(
            json!({"model":"build","input":[{"role":"user","content":[url_file]}]}),
            Protocol::OpenAiResponses,
            false,
        )
        .unwrap();
        let error = encode_request_value(Protocol::OpenAiChat, &ir, "wire", &BodyOverrides::new())
            .unwrap_err();
        assert!(error.is_unsupported_media(), "{error}");
    }

    #[test]
    fn stateless_responses_passthrough_rejects_stateful_and_unsupported_members() {
        for body in [
            json!({"model": "build", "input": "Q", "previous_response_id": "r1"}),
            json!({"model": "build", "input": "Q", "conversation": "c1"}),
            json!({"model": "build", "input": "Q", "prompt": "p1"}),
            json!({"model": "build", "input": "Q", "background": true}),
            json!({"model": "build", "input": "Q", "store": null}),
            json!({"model": "build", "input": "Q", "include": ["reasoning.summary"]}),
            json!({"model": "build", "input": "Q", "include": null}),
            json!({"model": "build", "input": "Q", "item_reference": "i1"}),
            json!({"model": "build", "input": [
                {"type": "item_reference", "id": "i1"}
            ]}),
        ] {
            let snapshot = parse_snapshot(&body, Protocol::OpenAiResponses, false);
            assert!(
                passthrough_responses(&snapshot, "wire-large", &BodyOverrides::default()).is_err(),
                "{body}"
            );
        }
    }

    #[test]
    fn chat_tool_images_move_only_after_the_full_parallel_batch() {
        let raw = r#"{"model":"build","stream":false,"messages":[{"role":"user","content":"use the tools"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_img","type":"function","function":{"name":"read_image","arguments":"{}"}},{"id":"call_text","type":"function","function":{"name":"read_text","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_img","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}}]},{"role":"tool","tool_call_id":"call_text","content":"second result"},{"role":"user","content":"describe"}]}"#;
        let ir = decode_raw(raw, Protocol::OpenAiChat, false).expect("tool history decodes");
        assert_eq!(ir.messages.len(), 5, "{:?}", ir.messages);
        match ir.messages[2].parts.as_slice() {
            [RequestPart::ToolResult(first), RequestPart::ToolResult(second)] => {
                assert!(matches!(
                    first.content.as_slice(),
                    [RequestPart::Text { .. }]
                ));
                assert!(matches!(
                    second.content.as_slice(),
                    [RequestPart::Text { .. }]
                ));
            }
            other => panic!("both tool results must stay together: {other:?}"),
        }
        assert!(matches!(
            ir.messages[3].parts.as_slice(),
            [RequestPart::Image(_)]
        ));
        assert!(matches!(
            ir.messages[4].parts.as_slice(),
            [RequestPart::Text { text, .. }] if text == "describe"
        ));
    }

    #[test]
    fn chat_tool_images_are_not_normalized_before_strict_validation() {
        let raw = r#"{"model":"build","messages":[{"role":"user","content":[{"type":"image_url","type":"image_url","image_url":{"url":"https://example.test/image.png"}}]}]}"#;
        let error = decode_raw(raw, Protocol::OpenAiChat, false)
            .expect_err("a duplicate content-part key must fail strict validation");
        assert!(
            error.to_string().contains("repeats an object key"),
            "unexpected error: {error}"
        );
    }

    #[test]
    fn gemini_keeps_strict_image_media_while_cross_boundaries_sniff() {
        const GIF: &str = "R0lGODlhAQABAAAAACw=";
        const JPEG: &str = "/9j/4A==";
        let chat_gif = format!(
            r#"{{"model":"build","messages":[{{"role":"user","content":[{{"type":"image_url","image_url":{{"url":"data:image/gif;base64,{GIF}"}}}}]}}]}}"#
        );
        let ir = decode_raw(&chat_gif, Protocol::OpenAiChat, false)
            .expect("Chat accepts GIF across the conversation boundary");
        assert!(matches!(
            ir.messages[0].parts.as_slice(),
            [RequestPart::Image(image)] if image.media_type == "image/gif"
        ));
        let error = encode_request_value(Protocol::Gemini, &ir, "gemini", &BodyOverrides::new())
            .expect_err("Gemini keeps its strict inline image grammar");
        assert!(error.is_unsupported_media(), "{error}");

        let messages_gif = format!(
            r#"{{"model":"build","max_tokens":1,"messages":[{{"role":"user","content":[{{"type":"image","source":{{"type":"base64","media_type":"image/gif","data":"{GIF}"}}}}]}}]}}"#
        );
        let ir = decode_raw(&messages_gif, Protocol::AnthropicMessages, false)
            .expect("Messages accepts GIF across the conversation boundary");
        assert!(matches!(
            ir.messages[0].parts.as_slice(),
            [RequestPart::Image(image)] if image.media_type == "image/gif"
        ));

        for (mime, data) in [("image/gif", GIF), ("image/jpg", JPEG)] {
            let gemini = format!(
                r#"{{"contents":[{{"role":"user","parts":[{{"inlineData":{{"mimeType":"{mime}","data":"{data}"}}}}]}}]}}"#
            );
            let error = decode_raw(&gemini, Protocol::Gemini, false)
                .expect_err("Gemini rejects GIF and image/jpg");
            assert!(error.is_unsupported_media(), "{mime}: {error}");
        }
    }

    #[test]
    fn responses_native_media_uses_shared_admission() {
        let missing_source = br#"{"model":"build","input":[{"role":"user","content":[{"type":"input_image","file_id":"file-1"}]}]}"#;
        let (snapshot, _, _) =
            RequestSnapshot::parse(missing_source, Protocol::OpenAiResponses).unwrap();
        let error = decode_request(Protocol::OpenAiResponses, &snapshot, false)
            .expect_err("input_image with only file_id is rejected");
        assert!(error.is_unsupported_media(), "{error}");
        assert!(!error.is_invalid_admission(), "{error}");

        let unsupported = br#"{"model":"build","input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"x","format":"wav"}}]}]}"#;
        let (snapshot, _, _) =
            RequestSnapshot::parse(unsupported, Protocol::OpenAiResponses).unwrap();
        let error = decode_request(Protocol::OpenAiResponses, &snapshot, false)
            .expect_err("input_audio is outside the Responses matrix");
        assert!(error.is_unsupported_media(), "{error}");
        assert!(!error.is_invalid_admission(), "{error}");

        let bad_base64 = br#"{"model":"build","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,not-base64"}]}]}"#;
        let (snapshot, _, _) =
            RequestSnapshot::parse(bad_base64, Protocol::OpenAiResponses).unwrap();
        let error = decode_request(Protocol::OpenAiResponses, &snapshot, false)
            .expect_err("malformed image bytes are an invalid payload");
        assert!(error.is_invalid_admission(), "{error}");

        let gif = br#"{"model":"build","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/gif;base64,R0lGODlhAQABAAAAACw="}]}]}"#;
        let (snapshot, _, _) = RequestSnapshot::parse(gif, Protocol::OpenAiResponses).unwrap();
        let ir = decode_request(Protocol::OpenAiResponses, &snapshot, false)
            .expect("GIF is accepted among the OpenAI conversation protocols");
        assert!(matches!(
            ir.messages[0].parts.as_slice(),
            [RequestPart::Image(image)] if image.media_type == "image/gif"
        ));
        assert!(
            passthrough_responses(&snapshot, "wire", &BodyOverrides::default()).is_err(),
            "same-protocol Responses passthrough keeps its original image grammar"
        );

        let unsupported_mime = br#"{"model":"build","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/avif;base64,AAAA"}]}]}"#;
        let (snapshot, _, _) =
            RequestSnapshot::parse(unsupported_mime, Protocol::OpenAiResponses).unwrap();
        let error = decode_request(Protocol::OpenAiResponses, &snapshot, false)
            .expect_err("AVIF is outside the supported image media types");
        assert!(
            error.is_unsupported_media(),
            "unsupported={} invalid={} {error}",
            error.is_unsupported_media(),
            error.is_invalid_admission()
        );
        assert!(!error.is_invalid_admission(), "{error}");

        let unknown_header = br#"{"model":"build","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/jpeg;base64,AAAA"}]}]}"#;
        let (snapshot, _, _) =
            RequestSnapshot::parse(unknown_header, Protocol::OpenAiResponses).unwrap();
        let error = decode_request(Protocol::OpenAiResponses, &snapshot, false)
            .expect_err("a header outside JPEG, PNG, GIF and WebP is refused");
        assert!(error.is_invalid_admission(), "{error}");
    }

    #[test]
    fn responses_document_extension_guide_matches_the_shared_table() {
        let body = json!({
            "model": "build",
            "max_output_tokens": 128,
            "input": [{
                "type": "message",
                "role": "user",
                "content": [{
                    "type": "input_file",
                    "file_data": "data:application/pdf;base64,JVBERi0xLjQK",
                    "filename": "report.log"
                }]
            }]
        });
        let target = convert(body, Protocol::OpenAiResponses, Protocol::OpenAiChat, false);
        assert_eq!(target["messages"][0]["content"][0]["type"], "file");
        assert_eq!(
            target["messages"][0]["content"][0]["file"]["file_data"],
            "data:application/pdf;base64,JVBERi0xLjQK"
        );
        assert_eq!(
            target["messages"][0]["content"][0]["file"]["filename"],
            "report.log"
        );
    }

    #[test]
    fn gemini_request_signatures_stay_on_their_visible_or_tool_part() {
        let text_body = json!({
            "contents": [
                {"role": "user", "parts": [{"text": "go"}]},
                {"role": "model", "parts": [
                    {"text": "visible", "thoughtSignature": "TEXT_SIG"}
                ]},
                {"role": "user", "parts": [{"text": "next"}]}
            ]
        });
        let converted = convert(text_body.clone(), Protocol::Gemini, Protocol::Gemini, false);
        assert_eq!(
            converted["contents"][1]["parts"][0],
            json!({"text": "visible", "thoughtSignature": "TEXT_SIG"})
        );
        let ir = decode_value(text_body, Protocol::Gemini, false).unwrap();
        for target in [
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            Protocol::Ollama,
        ] {
            let error = encode_request_value(target, &ir, "wire", &BodyOverrides::new())
                .expect_err("a text signature cannot cross protocols");
            assert!(
                error.to_string().contains("signature") && error.to_string().contains("text"),
                "{target:?}: {error}"
            );
        }

        let tool_body = json!({
            "contents": [
                {"role": "user", "parts": [{"text": "go"}]},
                {"role": "model", "parts": [{
                    "functionCall": {"id": "c1", "name": "echo", "args": {"text": "hi"}},
                    "thoughtSignature": "CALL_SIG"
                }]},
                {"role": "user", "parts": [{
                    "functionResponse": {"id": "c1", "name": "echo", "response": {"output": "hi"}}
                }]}
            ]
        });
        let converted = convert(tool_body.clone(), Protocol::Gemini, Protocol::Gemini, false);
        let part = &converted["contents"][1]["parts"][0];
        assert_eq!(part["functionCall"]["name"], "echo");
        assert_eq!(part["thoughtSignature"], "CALL_SIG");
        let ir = decode_value(tool_body, Protocol::Gemini, false).unwrap();
        for target in [
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            Protocol::Ollama,
        ] {
            let error = encode_request_value(target, &ir, "wire", &BodyOverrides::new())
                .expect_err("a tool signature cannot cross protocols");
            assert!(
                error.to_string().contains("signature") && error.to_string().contains("tool"),
                "{target:?}: {error}"
            );
        }
    }

    #[test]
    fn gemini_file_data_and_ollama_media_are_typed_unsupported_media() {
        for (name, fixture) in [
            (
                "image",
                include_str!(
                    "../../../testdata/conformance/request/request-same-gemini-image-inline.json"
                ),
            ),
            (
                "document",
                include_str!(
                    "../../../testdata/conformance/request/request-same-gemini-document-pdf.json"
                ),
            ),
        ] {
            let fixture: Value = serde_json::from_str(fixture).unwrap();
            let ir = decode_value(fixture["client_body"].clone(), Protocol::Gemini, false).unwrap();
            let error = encode_request_value(Protocol::Ollama, &ir, "wire", &BodyOverrides::new())
                .expect_err("Ollama cannot spell this inline media");
            assert!(error.is_unsupported_media(), "{name}: {error}");
            assert!(
                error.to_string().contains("Ollama"),
                "{name}: the refusal must name the target: {error}"
            );
        }

        let file_data = json!({
            "contents": [{"role": "user", "parts": [{
                "fileData": {
                    "mimeType": "image/png",
                    "fileUri": "https://relay-a.example/image.png"
                }
            }]}]
        });
        let error = decode_value(file_data, Protocol::Gemini, false)
            .expect_err("Gemini fileData is not a client conversation part");
        assert!(error.is_unsupported_media(), "{error}");
        assert!(error.to_string().contains("file"), "{error}");

        let tool_turn = json!({
            "contents": [
                {"role": "user", "parts": [{"text": "go"}]},
                {"role": "model", "parts": [{
                    "functionCall": {"id": "c1", "name": "echo", "args": {"text": "hi"}}
                }]},
                {"role": "user", "parts": [{
                    "functionResponse": {"id": "c1", "name": "echo", "response": {"output": "hi"}}
                }]}
            ]
        });
        let ir = decode_value(tool_turn, Protocol::Gemini, false).unwrap();
        encode_request_value(Protocol::Ollama, &ir, "wire", &BodyOverrides::new())
            .expect("an unsigned Gemini tool turn still reaches Ollama");
    }

    #[test]
    fn gemini_native_media_round_trips_through_the_shared_ir() {
        // The conformance relay keeps a same-Gemini body byte-for-byte, so the
        // text round trip is asserted against the genuine decoder/encoder here:
        // a regression in either direction must fail even though replay passes.
        for (name, fixture) in [
            (
                "image",
                include_str!(
                    "../../../testdata/conformance/request/request-same-gemini-image-inline.json"
                ),
            ),
            (
                "document",
                include_str!(
                    "../../../testdata/conformance/request/request-same-gemini-document-pdf.json"
                ),
            ),
            (
                "audio/wav",
                include_str!(
                    "../../../testdata/conformance/request/request-same-gemini-audio-wav.json"
                ),
            ),
            (
                "audio/mp3",
                include_str!(
                    "../../../testdata/conformance/request/request-same-gemini-audio-mp3.json"
                ),
            ),
            (
                "audio/mpeg",
                include_str!(
                    "../../../testdata/conformance/request/request-same-gemini-audio-mpeg.json"
                ),
            ),
            (
                "video",
                include_str!(
                    "../../../testdata/conformance/request/request-same-gemini-video-mp4.json"
                ),
            ),
        ] {
            let fixture: Value = serde_json::from_str(fixture).expect("fixture is JSON");
            let body = fixture["client_body"].clone();
            let encoded = convert(body.clone(), Protocol::Gemini, Protocol::Gemini, false);
            assert_eq!(encoded, fixture["expect"]["body"], "{name}");

            let ir = decode_value(body, Protocol::Gemini, false).expect("media decodes");
            let media = ir.messages[0]
                .parts
                .iter()
                .find(|part| {
                    matches!(
                        part,
                        RequestPart::Image(_)
                            | RequestPart::Document(_)
                            | RequestPart::Audio(_)
                            | RequestPart::Video(_)
                    )
                })
                .unwrap_or_else(|| panic!("{name} carries one media part"));
            match (name, media) {
                ("image", RequestPart::Image(image)) => {
                    assert_eq!(image.media_type, "image/png");
                }
                ("document", RequestPart::Document(document)) => {
                    assert_eq!(document.media_type, DOCUMENT_PDF);
                }
                ("audio/wav", RequestPart::Audio(audio)) => {
                    assert_eq!(audio.media_type, "audio/wav");
                }
                ("audio/mp3", RequestPart::Audio(audio)) => {
                    assert_eq!(audio.media_type, "audio/mp3");
                }
                ("audio/mpeg", RequestPart::Audio(audio)) => {
                    assert_eq!(audio.media_type, "audio/mpeg");
                }
                ("video", RequestPart::Video(video)) => {
                    assert_eq!(video.media_type, VIDEO_MP4);
                    assert_eq!(video.start_offset, "1s");
                    assert_eq!(video.end_offset, "2.5s");
                    assert_eq!(video.fps, "1.5");
                }
                (_, other) => panic!("{name} decoded the wrong part: {other:?}"),
            }
        }
    }

    #[test]
    fn gemini_video_metadata_keeps_offsets_and_fps_and_refuses_invalid_forms() {
        let video = |metadata: Value| {
            json!({
                "contents": [{"role": "user", "parts": [{
                    "inlineData": {"mimeType": "video/mp4", "data": "AAAAIGZ0eXBpc29t"},
                    "videoMetadata": metadata,
                }]}]
            })
        };
        for metadata in [
            json!(null),
            json!({"startOffset": null}),
            json!({"endOffset": null}),
            json!({"fps": null}),
            json!({"startOffset": 1}),
            json!({"fps": "1"}),
            json!({"startOffset": "2s", "endOffset": "1s"}),
            json!({"startOffset": "1"}),
            json!({"startOffset": "-1s"}),
            json!({"startOffset": "01s"}),
            json!({"fps": 0}),
            json!({"fps": 25}),
            json!({"unit": "s"}),
        ] {
            let result = decode_value(video(metadata.clone()), Protocol::Gemini, false);
            if result.is_ok() {
                panic!("accepted invalid metadata: {metadata}");
            }
        }

        let bad_media = json!({
            "contents": [{"role": "user", "parts": [{
                "inlineData": {"mimeType": "video/webm", "data": "AAAAIGZ0eXBpc29t"}
            }]}]
        });
        let error = decode_value(bad_media, Protocol::Gemini, false).unwrap_err();
        assert!(error.is_unsupported_media(), "{error}");

        let audio_metadata = json!({
            "contents": [{"role": "user", "parts": [{
                "inlineData": {"mimeType": "audio/wav", "data": "UklGRjQAAABXQVZFZm10IBAAAAABAAEAoA8AAEAfAAACABAAZGF0YRAAAAAAAOgDGPzQBzD4sATg/JAB"},
                "videoMetadata": {"startOffset": "1s"}
            }]}]
        });
        let error = decode_value(audio_metadata, Protocol::Gemini, false).unwrap_err();
        assert!(error.is_unsupported_media(), "{error}");

        let mut body = video(json!({"startOffset": "1s", "endOffset": "2.5s", "fps": 2}));
        body["generationConfig"] = json!({"maxOutputTokens": 128});
        let ir = decode_value(body.clone(), Protocol::Gemini, false).unwrap();
        let RequestPart::Video(part) = ir.messages[0].parts.first().unwrap() else {
            panic!("first part must be video");
        };
        assert_eq!(part.start_offset, "1s");
        assert_eq!(part.end_offset, "2.5s");
        assert_eq!(part.fps, "2");

        let overrides = BodyOverrides::new();
        let encoded = encode_request_value(Protocol::Gemini, &ir, "wire", &overrides).unwrap();
        assert_eq!(encoded, body);

        for target in [
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            Protocol::Ollama,
        ] {
            let error = encode_request_value(target, &ir, "wire", &overrides).unwrap_err();
            assert!(error.is_unsupported_media(), "{target:?}: {error}");
        }
    }

    #[test]
    fn gemini_media_is_only_admitted_in_user_content() {
        for role in ["model", "system"] {
            let body = json!({
                "contents": [{"role": role, "parts": [
                    {"inlineData": {"mimeType": "image/png", "data": "iVBORw0KGgo="}}
                ]}]
            });
            let error = decode_value(body, Protocol::Gemini, false).unwrap_err();
            assert!(
                error.to_string().contains("multimodal content"),
                "{role}: {error}"
            );
        }
        let system = json!({
            "contents": [{"role": "user", "parts": [{"text": "hello"}]}],
            "systemInstruction": {"parts": [
                {"inlineData": {"mimeType": "image/png", "data": "iVBORw0KGgo="}}
            ]}
        });
        let error = decode_value(system, Protocol::Gemini, false).unwrap_err();
        assert!(
            error.to_string().contains("systemInstruction must be text")
                || error.to_string().contains("multimodal content"),
            "{error}"
        );
    }

    #[test]
    fn legacy_convert_request_borrowed_selection_excludes_responses_to_chat() {
        let chat = parse_snapshot(
            &json!({"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}]}),
            Protocol::OpenAiChat,
            false,
        );
        let messages = parse_snapshot(
            &json!({"model":"wire","max_tokens":7,"messages":[{"role":"user","content":"q"}]}),
            Protocol::AnthropicMessages,
            false,
        );
        let responses = parse_snapshot(
            &json!({"model":"wire","stream":false,"input":"q"}),
            Protocol::OpenAiResponses,
            false,
        );
        let options = RequestOptions {
            model: "wire-large",
            stream: false,
            body_stream: false,
            default_max_tokens: Some(4096),
            max_tokens_override: None,
            intent: None,
            allow_max_effort: false,
            strict: true,
            chat_reasoning_field: "",
            output_limit: None,
            hard_cap: crate::snapshot::SELECTED_REQUEST_MAX_BYTES,
            carry: &[],
        };
        assert!(convert_request_borrowed(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat,
            &options,
            true
        )
        .is_some());
        assert!(convert_request_borrowed(
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            &messages,
            &options,
            true
        )
        .is_some());
        assert!(convert_request_borrowed(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &responses,
            &options,
            true
        )
        .is_none());
    }
}
