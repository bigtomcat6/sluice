// SPDX-License-Identifier: Apache-2.0
//! Non-stream response events.
//!
//! A complete successful response is decoded once into owned, ordered and
//! mutable [`ResponsePart`] values plus separate [`ResponseFacts`]. Encoding
//! consumes that event representation and never re-reads the source body. This
//! separation is what lets the runtime restore privacy replacements on the
//! parts while preserving the original identifiers, model, finish, stop and
//! usage observations.
//!
//! Every string is owned by the decoded value. No provider sentence, field key
//! chosen by a client, request value or private transformation identifier
//! crosses a failure boundary: [`ResponseEventError`] carries only a fixed
//! issue and fixed diagnostic.
//!
//! Responses bypass information is returned beside the events. `Some` means
//! the input was a strictly validated native Responses body that the caller
//! may relay without semantic encoding. `cleaned_body` is `Some` only when
//! private `input_transformations` diagnostics were removed; otherwise the
//! caller's exact input bytes are already clean. Transport and privacy policy
//! remain with the caller.
//!
//! Source identities are preserved when the target wire can carry them: the
//! envelope `id`/`responseId` comes from [`ResponseFacts::id`], a Responses
//! message item keeps its source item ID, and tool-call IDs and reasoning item
//! IDs are never re-generated while the source supplied one. Missing
//! identities use deterministic fallbacks so fixture translation is
//! reproducible. Clock fields are always generated target values.
//! [`encode_response_events_with_context`] lets a runtime caller supply the
//! unique identities and observed clock it generated, while
//! [`encode_response_events`] keeps the deterministic fixture defaults.
//!
//! Signatures and sealed reasoning are never migrated across protocol
//! families. Gemini assistant output outside the semantic model is rejected by
//! the strict non-stream decoder, matching the strict Go output boundary; a
//! caller may still construct a [`ResponsePartKind::GeminiOpaque`] raw part
//! explicitly, and it can then only be emitted back to Gemini.
//!
//! A plain Chat `reasoning_content` value has no exact Messages or Responses
//! member. Those targets may omit it with one counted
//! [`ResponseLoss::ChatReasoningContent`] only when the same message still
//! carries emitted nonempty text, refusal text, or a valid tool call; a
//! reasoning-only message stays a typed [`ResponseEventIssue::Unrepresentable`]
//! failure. The legacy `reasoning` alias is the same plain member; the
//! canonical `reasoning_content` wins when both are non-null. Same-wire Chat,
//! Ollama and structured or legacy reasoning keep their existing behavior.
//!
//! [`decode_response_events`] keeps the strict same-wire rules.
//! [`decode_response_events_tolerant`] is the cross-wire entry: unknown object
//! members are ignored, null is an omitted member, an unknown presentation enum
//! takes its finite default, and one unknown role, tool or content variant is
//! skipped without inventing a replacement. If every content variant was
//! skipped, the failure names one fixed schema position and never an upstream
//! key or value. Malformed input, duplicate keys, genuine upstream failures and
//! the resource bounds stay unchanged.

use std::borrow::Cow;
use std::cell::RefCell;
use std::collections::{BTreeMap, HashSet};
use std::fmt;
use std::marker::PhantomData;

use serde::de::{self, DeserializeSeed, MapAccess, SeqAccess, Visitor};
use serde_json::value::RawValue;

use crate::adapter::AdapterError;
use crate::protocol::Protocol;
use crate::tool_names::ToolNameMap;

/// Largest source body accepted by [`decode_response_events`].
pub const RESPONSE_EVENT_MAX_BODY_BYTES: usize = 32 << 20;

/// Largest number of semantic part events one response may decode into.
pub const RESPONSE_EVENT_MAX_PARTS: usize = 4096;

/// Bound on one serialized target response produced by
/// [`encode_response_events`].
pub const RESPONSE_EVENT_MAX_ENCODED_BYTES: usize = 32 << 20;

/// Bound on owned part payload retained by one decoded response.
pub const RESPONSE_EVENT_MAX_RETAINED_BYTES: usize = 64 << 20;

/// The one fixed English notice a target that cannot return an assistant image
/// receives instead. It never contains a payload or a source URL.
pub const OUTPUT_IMAGE_NOTICE: &str =
    "An image was generated, but this interface cannot return it.";

// Leave room for metadata and nested arguments on each ordinary part, but
// bound map entries even when every name and value takes only a few bytes.
const RESPONSE_JSON_MAX_MEMBERS: usize = 64 * RESPONSE_EVENT_MAX_PARTS;

type RawObject = BTreeMap<String, Box<RawValue>>;

/// Why a non-stream response event operation failed.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ResponseEventIssue {
    /// The body is not one valid JSON value (including truncation).
    Malformed,
    /// One JSON object repeated a key.
    DuplicateKey,
    /// The body, JSON member count, part count or retained payload exceeded its bound.
    TooLarge,
    /// The source or target shape is recognized but not representable.
    Unsupported,
    /// The source reported its own failure, incomplete or failed terminal.
    UpstreamFailed,
    /// The source finished with a value outside the finite finish vocabulary.
    UnmappedFinish,
    /// A Chat tool-call list repeats a non-empty identity. Other conversation
    /// sources permit duplicate tool IDs, matching their strict decoders.
    InvalidToolCallId,
    /// A target cannot represent an otherwise valid event.
    Unrepresentable,
}

/// Bounded, non-textual failure facts. `detail` is a fixed diagnostic chosen by
/// this module; it never contains an upstream value.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct ResponseEventError {
    pub issue: ResponseEventIssue,
    pub detail: &'static str,
}

impl ResponseEventError {
    pub const fn new(issue: ResponseEventIssue, detail: &'static str) -> Self {
        Self { issue, detail }
    }

    pub const fn detail(self) -> &'static str {
        self.detail
    }

    /// Map the fixed facts onto the conversation adapter's stable conversion
    /// categories. The message is always one of this module's fixed details.
    pub fn into_adapter_error(self) -> AdapterError {
        match self.issue {
            ResponseEventIssue::Unsupported | ResponseEventIssue::Unrepresentable => {
                AdapterError::unsupported(self.detail)
            }
            ResponseEventIssue::InvalidToolCallId => {
                AdapterError::invalid_tool_call_id(self.detail)
            }
            ResponseEventIssue::UpstreamFailed => AdapterError::upstream_failed(self.detail),
            _ => AdapterError::new(self.detail),
        }
    }
}

impl fmt::Display for ResponseEventError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str(self.detail)
    }
}

impl std::error::Error for ResponseEventError {}

fn malformed(detail: &'static str) -> ResponseEventError {
    ResponseEventError::new(ResponseEventIssue::Malformed, detail)
}

fn unsupported(detail: &'static str) -> ResponseEventError {
    ResponseEventError::new(ResponseEventIssue::Unsupported, detail)
}

fn unrepresentable(detail: &'static str) -> ResponseEventError {
    ResponseEventError::new(ResponseEventIssue::Unrepresentable, detail)
}

fn too_large(detail: &'static str) -> ResponseEventError {
    ResponseEventError::new(ResponseEventIssue::TooLarge, detail)
}

fn upstream_failed(detail: &'static str) -> ResponseEventError {
    ResponseEventError::new(ResponseEventIssue::UpstreamFailed, detail)
}

fn unmapped_finish(detail: &'static str) -> ResponseEventError {
    ResponseEventError::new(ResponseEventIssue::UnmappedFinish, detail)
}

/// Shared finish reason. A decoded successful response always has one.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ResponseFinish {
    Stop,
    Length,
    ToolCalls,
    ContentFilter,
    Refusal,
}

impl ResponseFinish {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Stop => "stop",
            Self::Length => "length",
            Self::ToolCalls => "tool_calls",
            Self::ContentFilter => "content_filter",
            Self::Refusal => "refusal",
        }
    }
}

/// One finite Responses `input_transformations` reason. Unknown upstream values
/// collapse to [`InputTransformation::Unknown`]; ids and free text are dropped.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum InputTransformation {
    OrganizationMismatch,
    EndUserMismatch,
    ModelMismatch,
    PrefixMismatch,
    TurnBoundary,
    Unknown,
}

impl InputTransformation {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::OrganizationMismatch => "organization_mismatch",
            Self::EndUserMismatch => "end_user_mismatch",
            Self::ModelMismatch => "model_mismatch",
            Self::PrefixMismatch => "prefix_mismatch",
            Self::TurnBoundary => "turn_boundary",
            Self::Unknown => "unknown",
        }
    }

    fn from_reason(reason: &str) -> Self {
        match reason {
            "organization_mismatch" => Self::OrganizationMismatch,
            "end_user_mismatch" => Self::EndUserMismatch,
            "model_mismatch" => Self::ModelMismatch,
            "prefix_mismatch" => Self::PrefixMismatch,
            "turn_boundary" => Self::TurnBoundary,
            _ => Self::Unknown,
        }
    }
}

/// One usage observation. `None` is unknown; it is never replaced by zero.
/// `present` distinguishes an absent usage member from a present empty or zero
/// report. `invalid` means a present counter was malformed; all counters are
/// then unknown.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ResponseUsage {
    pub input: Option<u64>,
    pub cached: Option<u64>,
    pub cache_write: Option<u64>,
    pub output: Option<u64>,
    pub reasoning: Option<u64>,
    pub present: bool,
    pub invalid: bool,
}

impl ResponseUsage {
    pub fn is_known(self) -> bool {
        self.input.is_some()
            || self.cached.is_some()
            || self.cache_write.is_some()
            || self.output.is_some()
            || self.reasoning.is_some()
    }

    fn invalid_present() -> Self {
        Self {
            present: true,
            invalid: true,
            ..Self::default()
        }
    }

    fn checked(mut self) -> Result<Self, ()> {
        if let (Some(input), Some(cached)) = (self.input, self.cached) {
            if cached > input {
                return Err(());
            }
        }
        self.present = true;
        Ok(self)
    }
}

/// The Responses assistant-message phase. An absent member, an explicit JSON
/// null and a string value are three distinct states.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ResponsePhase {
    pub value: String,
    pub present: bool,
    pub null: bool,
}

impl ResponsePhase {
    pub fn absent() -> Self {
        Self::default()
    }

    pub fn null() -> Self {
        Self {
            value: String::new(),
            present: true,
            null: true,
        }
    }

    pub fn value(value: impl Into<String>) -> Self {
        Self {
            value: value.into(),
            present: true,
            null: false,
        }
    }
}

/// A tool call's argument payload. `text` is the exact JSON-encoded string a
/// string-argument protocol carried (including an intentionally empty one).
/// `json` is exact object JSON when the source carried an object or when the
/// string was one bounded JSON object with unique keys. When both forms are
/// present, encoding requires identical JSON tokens apart from whitespace
/// (the empty string can also denote `{}`). An object-member target writes it
/// with Go's `json.RawMessage` compaction: insignificant whitespace is removed
/// while every string and number lexeme is retained.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ResponseArguments {
    pub text: Option<String>,
    pub json: Option<String>,
}

impl ResponseArguments {
    pub fn from_text(text: impl Into<String>) -> Self {
        let text = text.into();
        let json = valid_json_object(&text).then(|| text.clone());
        Self {
            text: Some(text),
            json,
        }
    }

    /// Like [`Self::from_text`], but an empty string also denotes the empty
    /// object. Responses function-call bookkeeping uses this spelling.
    pub fn from_text_with_empty_object(text: impl Into<String>) -> Self {
        let mut arguments = Self::from_text(text);
        if arguments.text.as_deref() == Some("") {
            arguments.json = Some("{}".into());
        }
        arguments
    }

    pub fn from_object_json(json: impl Into<String>) -> Self {
        Self {
            text: None,
            json: Some(json.into()),
        }
    }

    /// Exact string form a string-member target emits. Go's rule is: a
    /// non-empty text member wins; otherwise a known object spelling wins;
    /// otherwise the exact empty text survives. Responses' empty function-call
    /// argument therefore becomes `{}`, while Chat's empty string stays empty.
    pub fn wire_text(&self) -> &str {
        match (&self.text, &self.json) {
            (Some(text), _) if !text.is_empty() => text,
            (_, Some(json)) => json,
            (Some(text), None) => text,
            (None, None) => "",
        }
    }

    /// One exact JSON object for an object-member target. An empty string is
    /// the parameterless tool's `{}`.
    pub fn object_json(&self) -> Result<&str, ResponseEventError> {
        if let Some(json) = &self.json {
            if valid_json_object(json) {
                return Ok(json);
            }
            return Err(malformed("tool call arguments must be one JSON object"));
        }
        let Some(text) = self.text.as_deref() else {
            return Ok("{}");
        };
        if text.trim().is_empty() {
            return Ok("{}");
        }
        if valid_json_object(text) {
            Ok(text)
        } else {
            Err(malformed("tool call arguments must be one JSON object"))
        }
    }

    /// Reject two spellings that a privacy rewrite left describing different
    /// argument objects. An event decoded from a wire may carry both exact
    /// forms, so changing only one of them must not silently let a target
    /// choose the stale one. A lone string form stays able to carry a partial
    /// non-object payload for string-member targets.
    fn checked_forms(&self) -> Result<(), ResponseEventError> {
        let (Some(text), Some(json)) = (&self.text, &self.json) else {
            return Ok(());
        };
        let text = if text.trim().is_empty() { "{}" } else { text };
        if !valid_json_object(json) || (text != json && !valid_json_object(text)) {
            return Err(malformed("tool call arguments must be one JSON object"));
        }
        // Normalizing a Value can hide stale bytes (repeated keys, rounded
        // numbers). Only insignificant JSON whitespace may differ.
        if text == json || significant_json_bytes(text).eq(significant_json_bytes(json)) {
            Ok(())
        } else {
            Err(malformed("tool call argument forms disagree"))
        }
    }
}

fn valid_json_object(text: &str) -> bool {
    text.trim_start().starts_with('{') && validate_response_json(text).is_ok()
}

/// Decode the fixed Chat function envelope a Responses custom tool exposes.
/// The Chat wire always carries one object with a string `input`; missing,
/// non-string or non-object arguments are the ordinary malformed tool-argument
/// failure rather than a fallback to a plain function call.
fn custom_tool_input(arguments: &ResponseArguments) -> Result<String, ResponseEventError> {
    let object = arguments.object_json()?;
    let value: serde_json::Value = serde_json::from_str(object)
        .map_err(|_| malformed("custom tool call input must be one JSON object"))?;
    let input = value
        .as_object()
        .and_then(|object| object.get("input"))
        .and_then(serde_json::Value::as_str)
        .ok_or_else(|| malformed("custom tool call input must be a string"))?;
    Ok(input.to_string())
}

/// Compare already validated JSON without altering string or number tokens.
fn significant_json_bytes(text: &str) -> impl Iterator<Item = u8> + '_ {
    let mut in_string = false;
    let mut escaped = false;
    text.bytes().filter(move |&byte| {
        if in_string {
            if escaped {
                escaped = false;
            } else if byte == b'\\' {
                escaped = true;
            } else if byte == b'"' {
                in_string = false;
            }
            true
        } else {
            in_string = byte == b'"';
            !matches!(byte, b' ' | b'\n' | b'\r' | b'\t')
        }
    })
}

/// What one ordered response part carries.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum ResponsePartKind {
    #[default]
    Text,
    Thinking,
    ToolCall,
    /// One assistant output image. `text` carries the bare base64 payload of an
    /// inline `data:` source and `name` its media type; `id` carries the exact
    /// HTTPS source when the image is a URL reference. Exactly one source is
    /// set, or all three are empty for the fixed notice an unsupported source
    /// (an unlisted inline format, `http://` or an HTTPS reference) becomes. A
    /// Responses target returns the inline payload as an
    /// `image_generation_call`; Messages and an empty or URL source use one
    /// fixed notice because neither wire can return the image itself.
    Image,
    /// A caller-constructed Gemini part outside the semantic model.
    /// `gemini_raw` is its exact JSON object and may only be emitted to
    /// Gemini. The strict non-stream decoder never produces this variant.
    GeminiOpaque,
}

/// One owned, mutable response part event. `index` is its source order. The
/// original `id` is a Responses message/reasoning item id or a tool call id.
/// A missing or empty source ID stays empty; the encoder generates the target
/// wire identity in Go's `prefix` plus 24 lowercase hex digit shape. A present
/// id is preserved where Go preserves one (tool calls and Responses reasoning
/// items), except for the target's own required sanitization.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ResponsePart {
    pub kind: ResponsePartKind,
    pub index: u64,
    pub text: String,
    pub id: String,
    pub name: String,
    /// Original Responses function-call namespace. A native Responses source
    /// keeps it so re-encoding to Responses restores it ahead of any alias
    /// lookup. A flat alias from another source leaves it `None`.
    pub namespace: Option<String>,
    pub arguments: ResponseArguments,
    /// A Gemini `thoughtSignature` (any part) or Anthropic thinking signature.
    pub signature: String,
    /// Anthropic redacted-thinking data or Responses `encrypted_content`.
    pub opaque: String,
    /// The protocol family that produced `signature` or `opaque`. A plain Chat
    /// `reasoning_content` part instead carries `Some(OpenAiChat)` so a
    /// Messages or Responses target can omit that exact field with a counted
    /// loss when the same message still carries assistant output. The FFI part
    /// record preserves this tag unchanged.
    pub origin: Option<Protocol>,
    pub phase: ResponsePhase,
    /// Exact native Gemini part JSON for [`ResponsePartKind::GeminiOpaque`].
    pub gemini_raw: Option<String>,
}

impl ResponsePart {
    fn retained_bytes(&self) -> usize {
        std::mem::size_of::<Self>().saturating_add(
            self.text.len()
                + self.id.len()
                + self.name.len()
                + self.namespace.as_ref().map_or(0, String::len)
                + self.arguments.text.as_ref().map_or(0, String::len)
                + self.arguments.json.as_ref().map_or(0, String::len)
                + self.signature.len()
                + self.opaque.len()
                + self.phase.value.len()
                + self.gemini_raw.as_ref().map_or(0, String::len),
        )
    }

    fn text_event(text: impl Into<String>) -> Self {
        Self {
            kind: ResponsePartKind::Text,
            text: text.into(),
            ..Self::default()
        }
    }

    fn thinking_event(text: impl Into<String>) -> Self {
        Self {
            kind: ResponsePartKind::Thinking,
            text: text.into(),
            ..Self::default()
        }
    }

    fn tool_event(id: String, name: String, arguments: ResponseArguments) -> Self {
        Self {
            kind: ResponsePartKind::ToolCall,
            id,
            name,
            arguments,
            ..Self::default()
        }
    }

    fn image_event(media_type: String, data: String, url: String) -> Self {
        Self {
            kind: ResponsePartKind::Image,
            name: media_type,
            text: data,
            id: url,
            ..Self::default()
        }
    }

    /// The fixed notice an unsupported assistant image becomes. It carries no
    /// source payload, media type or URL.
    fn image_notice_event() -> Self {
        Self {
            kind: ResponsePartKind::Image,
            ..Self::default()
        }
    }

    /// Whether this part carries recognized semantic content rather than a
    /// known empty placeholder. An empty text or thinking block is still a
    /// valid native answer on its own, but it cannot stand in for a skipped
    /// variant that carried unrepresentable content. A signature or sealed
    /// reasoning value is retained provider state, and an accepted tool call
    /// always has a non-empty name.
    fn carries_usable_content(&self) -> bool {
        match self.kind {
            ResponsePartKind::ToolCall | ResponsePartKind::GeminiOpaque => true,
            // Inline bytes, a URL source and the empty-source fixed notice are
            // all represented output; only the target chooses what it can send.
            ResponsePartKind::Image => true,
            ResponsePartKind::Text | ResponsePartKind::Thinking => {
                !self.text.is_empty() || !self.signature.is_empty() || !self.opaque.is_empty()
            }
        }
    }
}

/// Original observations that privacy restoration must not rewrite.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ResponseFacts {
    pub source: Protocol,
    pub id: String,
    pub model: String,
    pub finish: ResponseFinish,
    pub stop_sequence: Option<String>,
    pub usage: ResponseUsage,
    /// Finite Responses diagnostics only; never re-emitted.
    pub input_transformations: Vec<InputTransformation>,
}

/// Validated same-wire Responses bypass information. `cleaned_body` is `Some`
/// only when the private diagnostic member had to be removed; otherwise the
/// caller's exact input bytes can be reused.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RawResponsesBypass {
    pub cleaned_body: Option<Vec<u8>>,
}

/// One strict decoded response: separate original facts and ordered mutable
/// part events. `raw_responses` is present only for a validated Responses body.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ResponseEvents {
    pub facts: ResponseFacts,
    pub parts: Vec<ResponsePart>,
    pub raw_responses: Option<RawResponsesBypass>,
}

/// Caller-supplied wire identity and clock values.
///
/// The encoder never reads a random source or the system clock. Its default
/// values are fixed so fixture translation is reproducible. A production
/// caller supplies its own generated identities and observed time instead:
///
/// - `response_id` is the complete target envelope identity. The caller picks
///   the target's prefix and uniqueness; empty generates the target's Go-shaped
///   identity from [`Self::id_seed`], never from the source identity.
/// - `created_unix` is Chat's `created` and Responses' `created_at`.
/// - `created_at` is Ollama's RFC 3339 `created_at`. Production callers pass
///   Go's exact `time.Time.UTC().Format(time.RFC3339Nano)` shape; empty keeps
///   the fixed valid fixture timestamp.
/// - `id_seed` seeds every identity this encoder generates: the target
///   envelope when `response_id` is empty, Responses message and function-call
///   item IDs, and a reasoning-item or tool-call ID whose source value is
///   empty. A non-empty source reasoning-item or tool-call ID is preserved
///   rather than regenerated (the target's existing sanitization still
///   applies), while a Responses message item ID is always regenerated even
///   when the source value already has the generated shape. Generated values
///   keep Go's target prefix and 24 lowercase hex digits. Empty uses the fixed
///   default sequence; a production caller that needs fresh identities passes a
///   per-response seed.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ResponseEncodeContext {
    pub response_id: String,
    pub created_unix: i64,
    pub created_at: String,
    pub id_seed: String,
}

/// One exact complete-response loss category. Counts are occurrences of the
/// named source member, never bytes or tokens.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum ResponseLoss {
    /// A plain Chat `reasoning_content` value the target wire cannot carry.
    ChatReasoningContent,
}

impl ResponseLoss {
    /// Stable public label for this loss. It never carries a source value.
    pub const fn label(self) -> &'static str {
        match self {
            Self::ChatReasoningContent => "reasoning_content",
        }
    }
}

/// Exact per-category counts carried by [`ResponseLosses`].
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ResponseLossCounts {
    pub chat_reasoning_content: u32,
}

impl ResponseLossCounts {
    fn get(self, loss: ResponseLoss) -> u32 {
        match loss {
            ResponseLoss::ChatReasoningContent => self.chat_reasoning_content,
        }
    }

    fn get_mut(&mut self, loss: ResponseLoss) -> &mut u32 {
        match loss {
            ResponseLoss::ChatReasoningContent => &mut self.chat_reasoning_content,
        }
    }

    fn iter(self) -> impl Iterator<Item = (ResponseLoss, u32)> {
        [(
            ResponseLoss::ChatReasoningContent,
            self.chat_reasoning_content,
        )]
        .into_iter()
        .filter(|(_, count)| *count != 0)
    }
}

/// Exact response-loss observations. They are never failures: a target may
/// omit plain Chat reasoning text that it has no exact member for when the same
/// message still carries assistant output. Counts are only produced by the
/// counted encode entries; the historical entries return the same body without
/// the observation.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ResponseLosses {
    counts: ResponseLossCounts,
}

impl ResponseLosses {
    /// Add `count` new observations of one category.
    pub fn add(&mut self, loss: ResponseLoss, count: usize) {
        if count == 0 {
            return;
        }
        let count = u32::try_from(count).unwrap_or(u32::MAX);
        let slot = self.counts.get_mut(loss);
        *slot = slot.saturating_add(count);
    }

    /// The exact number of observations of one category.
    pub fn count(&self, loss: ResponseLoss) -> u32 {
        self.counts.get(loss)
    }

    /// Iterate non-zero categories with their exact counts.
    pub fn iter(&self) -> impl Iterator<Item = (ResponseLoss, u32)> {
        self.counts.iter()
    }

    pub fn counts(&self) -> ResponseLossCounts {
        self.counts
    }

    pub fn is_empty(&self) -> bool {
        self.iter().next().is_none()
    }
}

/// One successful event encode plus the exact loss observations it made.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct EncodedResponse {
    pub body: Vec<u8>,
    pub losses: ResponseLosses,
}

/// Strictly decode one bounded successful response body for same-wire callers.
pub fn decode_response_events(
    source: Protocol,
    body: &[u8],
) -> Result<ResponseEvents, ResponseEventError> {
    decode_response_events_with_mode(source, body, DecodeMode::Strict)
}

/// Decode one bounded successful response body for a cross-wire conversion.
///
/// Unknown object members are ignored, an explicit null is treated as an
/// omitted member, an unknown presentation enum falls back to its finite
/// default, and one unknown role, tool or content variant is skipped without
/// inventing a replacement. When every content variant was skipped the failure
/// names a fixed schema position and never an upstream key or value. Malformed
/// input, duplicate keys, genuine upstream failures and the resource bounds stay
/// unchanged.
pub fn decode_response_events_tolerant(
    source: Protocol,
    body: &[u8],
) -> Result<ResponseEvents, ResponseEventError> {
    decode_response_events_with_mode(source, body, DecodeMode::Tolerant)
}

/// Decode one bounded successful response body for the exact Chat-to-
/// Responses/Messages pairs. The ordinary cross-wire tolerant rules apply,
/// plus Chat's `message.images` and `image_url` output-image extension.
pub fn decode_response_events_cross(
    source: Protocol,
    body: &[u8],
) -> Result<ResponseEvents, ResponseEventError> {
    decode_response_events_with_mode(source, body, DecodeMode::CrossImages)
}

/// Decode with the gateway's strict rules, admitting Chat output images on
/// the designated Chat-to-Responses/Messages pairs only.
pub fn decode_response_events_with_chat_images(
    source: Protocol,
    body: &[u8],
) -> Result<ResponseEvents, ResponseEventError> {
    decode_response_events_with_mode(source, body, DecodeMode::StrictImages)
}

fn decode_response_events_with_mode(
    source: Protocol,
    body: &[u8],
    mode: DecodeMode,
) -> Result<ResponseEvents, ResponseEventError> {
    if body.len() > RESPONSE_EVENT_MAX_BODY_BYTES {
        return Err(too_large("response body exceeds the size limit"));
    }
    let text = std::str::from_utf8(body).map_err(|_| malformed("response body is not UTF-8"))?;
    validate_response_json(text)?;
    let top: RawObject =
        serde_json::from_str(text).map_err(|_| malformed("response must be an object"))?;

    let mut parts = PartBuilder::new(mode);
    let facts = match source {
        Protocol::OpenAiChat => decode_chat(&top, &mut parts)?,
        Protocol::OpenAiResponses => decode_responses(&top, &mut parts)?,
        Protocol::AnthropicMessages => decode_messages(&top, &mut parts)?,
        Protocol::Gemini => decode_gemini(&top, &mut parts)?,
        Protocol::Ollama => decode_ollama(&top, &mut parts)?,
    };
    if let Some(error) = parts.no_usable_content() {
        return Err(error);
    }
    let raw_responses = (source == Protocol::OpenAiResponses)
        .then(|| responses_bypass(&top))
        .transpose()?;
    Ok(ResponseEvents {
        facts: ResponseFacts {
            source,
            id: facts.id,
            model: facts.model,
            finish: facts.finish,
            stop_sequence: facts.stop_sequence,
            usage: facts.usage,
            input_transformations: facts.input_transformations,
        },
        parts: parts.parts,
        raw_responses,
    })
}

/// Encode one event response in a target conversation protocol with the
/// deterministic identity and clock defaults.
pub fn encode_response_events(
    target: Protocol,
    events: &ResponseEvents,
) -> Result<Vec<u8>, ResponseEventError> {
    encode_response_events_counted(target, events).map(|encoded| encoded.body)
}

/// Encode one event response and report the exact source content the target
/// wire omitted.
pub fn encode_response_events_counted(
    target: Protocol,
    events: &ResponseEvents,
) -> Result<EncodedResponse, ResponseEventError> {
    encode_response_events_with_context_counted(target, events, &ResponseEncodeContext::default())
}

/// Encode one event response using caller-supplied wire identities and clock
/// values. The events themselves are never mutated.
pub fn encode_response_events_with_context(
    target: Protocol,
    events: &ResponseEvents,
    context: &ResponseEncodeContext,
) -> Result<Vec<u8>, ResponseEventError> {
    encode_response_events_with_context_counted(target, events, context).map(|encoded| encoded.body)
}

/// Encode one event response with caller-supplied identities and clock values
/// and report the exact source content the target wire omitted.
pub fn encode_response_events_with_context_counted(
    target: Protocol,
    events: &ResponseEvents,
    context: &ResponseEncodeContext,
) -> Result<EncodedResponse, ResponseEventError> {
    encode_response_events_with_context_and_tool_names_counted(
        target,
        events,
        context,
        &ToolNameMap::default(),
    )
}

/// Encode one event response with deterministic identity and clock defaults,
/// restoring mapped tool names from the selected attempt's alias map.
pub fn encode_response_events_with_tool_names(
    target: Protocol,
    events: &ResponseEvents,
    tool_names: &ToolNameMap,
) -> Result<Vec<u8>, ResponseEventError> {
    encode_response_events_with_tool_names_counted(target, events, tool_names)
        .map(|encoded| encoded.body)
}

/// Encode one event response with deterministic identity and clock defaults,
/// restoring mapped tool names from the selected attempt's alias map, and
/// report the exact source content the target wire omitted.
pub fn encode_response_events_with_tool_names_counted(
    target: Protocol,
    events: &ResponseEvents,
    tool_names: &ToolNameMap,
) -> Result<EncodedResponse, ResponseEventError> {
    encode_response_events_with_context_and_tool_names_counted(
        target,
        events,
        &ResponseEncodeContext::default(),
        tool_names,
    )
}

/// Encode one event response using caller-supplied wire identities and clock
/// values plus the selected attempt's tool-name alias map. The events
/// themselves are never mutated.
pub fn encode_response_events_with_context_and_tool_names(
    target: Protocol,
    events: &ResponseEvents,
    context: &ResponseEncodeContext,
    tool_names: &ToolNameMap,
) -> Result<Vec<u8>, ResponseEventError> {
    encode_response_events_with_context_and_tool_names_counted(target, events, context, tool_names)
        .map(|encoded| encoded.body)
}

/// Encode one event response using caller-supplied wire identities and clock
/// values plus the selected attempt's tool-name alias map, and report the exact
/// source content the target wire omitted. The events themselves are never
/// mutated.
pub fn encode_response_events_with_context_and_tool_names_counted(
    target: Protocol,
    events: &ResponseEvents,
    context: &ResponseEncodeContext,
    tool_names: &ToolNameMap,
) -> Result<EncodedResponse, ResponseEventError> {
    ensure_part_limits(&events.parts)?;
    ensure_arguments(&events.parts)?;
    ensure_signatures(target, &events.parts)?;
    let mut losses = ResponseLosses::default();
    let encoded = match target {
        Protocol::OpenAiChat => encode_chat(events, context),
        Protocol::OpenAiResponses => encode_responses(events, context, tool_names, &mut losses),
        Protocol::AnthropicMessages => encode_messages(events, context, tool_names, &mut losses),
        Protocol::Gemini => encode_gemini(events, context),
        Protocol::Ollama => encode_ollama(events, context),
    }?;
    if encoded.len() > RESPONSE_EVENT_MAX_ENCODED_BYTES {
        return Err(too_large("encoded response exceeds the size limit"));
    }
    Ok(EncodedResponse {
        body: encoded,
        losses,
    })
}

fn ensure_part_limits(parts: &[ResponsePart]) -> Result<(), ResponseEventError> {
    if parts.len() > RESPONSE_EVENT_MAX_PARTS {
        return Err(too_large("response has too many parts"));
    }
    let retained = parts.iter().fold(0usize, |total, part| {
        total.saturating_add(part.retained_bytes())
    });
    if retained > RESPONSE_EVENT_MAX_RETAINED_BYTES {
        return Err(too_large("response retained too much part payload"));
    }
    Ok(())
}

fn ensure_arguments(parts: &[ResponsePart]) -> Result<(), ResponseEventError> {
    for part in parts {
        if part.kind == ResponsePartKind::ToolCall {
            part.arguments.checked_forms()?;
        }
    }
    Ok(())
}

fn ensure_signatures(target: Protocol, parts: &[ResponsePart]) -> Result<(), ResponseEventError> {
    for part in parts {
        match part.kind {
            ResponsePartKind::GeminiOpaque => {
                if target != Protocol::Gemini {
                    return Err(unrepresentable(
                        "opaque Gemini parts cannot be represented outside Gemini",
                    ));
                }
            }
            ResponsePartKind::Text
            | ResponsePartKind::Thinking
            | ResponsePartKind::ToolCall
            | ResponsePartKind::Image => {
                if !part_representable(target, part) {
                    return Err(signature_error(part));
                }
            }
        }
    }
    Ok(())
}

fn part_representable(target: Protocol, part: &ResponsePart) -> bool {
    if part.signature.is_empty() && part.opaque.is_empty() {
        return true;
    }
    match target {
        Protocol::AnthropicMessages => {
            part.kind == ResponsePartKind::Thinking
                && part.origin == Some(Protocol::AnthropicMessages)
                && ((!part.signature.is_empty() && part.opaque.is_empty())
                    || (part.signature.is_empty() && !part.opaque.is_empty()))
        }
        Protocol::OpenAiResponses => {
            part.kind == ResponsePartKind::Thinking
                && part.origin == Some(Protocol::OpenAiResponses)
                && part.signature.is_empty()
                && !part.opaque.is_empty()
        }
        Protocol::Gemini => {
            part.origin == Some(Protocol::Gemini)
                && !part.signature.is_empty()
                && part.opaque.is_empty()
                && matches!(
                    part.kind,
                    ResponsePartKind::Text
                        | ResponsePartKind::Thinking
                        | ResponsePartKind::ToolCall
                )
        }
        Protocol::OpenAiChat | Protocol::Ollama => false,
    }
}

fn signature_error(part: &ResponsePart) -> ResponseEventError {
    match part.kind {
        ResponsePartKind::Text if !part.signature.is_empty() => {
            unsupported("text signature cannot be represented")
        }
        ResponsePartKind::ToolCall if !part.signature.is_empty() => {
            unsupported("tool signature cannot be represented")
        }
        ResponsePartKind::Thinking if !part.opaque.is_empty() => {
            unsupported("sealed reasoning cannot be converted")
        }
        _ => unsupported("thinking signatures cannot be converted"),
    }
}

/// A plain Chat `reasoning_content` value has no exact member on the Messages
/// or Responses wire. It may be omitted only when the same single decoded
/// message still carries emitted assistant output: nonempty text, refusal text,
/// or a valid tool call. The FFI part record carries `origin` unchanged, so a
/// decode, Go restore and re-encode keep this marker.
fn omittable_plain_chat_reasoning(events: &ResponseEvents, part: &ResponsePart) -> bool {
    events.facts.source == Protocol::OpenAiChat
        && part.kind == ResponsePartKind::Thinking
        && part.origin == Some(Protocol::OpenAiChat)
        && !part.text.is_empty()
        && events.parts.iter().any(|companion| match companion.kind {
            ResponsePartKind::Text => !companion.text.is_empty(),
            ResponsePartKind::ToolCall | ResponsePartKind::Image => true,
            ResponsePartKind::Thinking | ResponsePartKind::GeminiOpaque => false,
        })
}

// ---------------------------------------------------------------------------
// Raw JSON helpers
// ---------------------------------------------------------------------------

/// Validate with serde's syntax and depth checks without building a `Value`
/// tree. Charge all members, including ignored metadata, before retaining keys
/// for duplicate detection or projecting any owned envelope maps.
fn validate_response_json(text: &str) -> Result<(), ResponseEventError> {
    let (issue, error) = match walk_response_json(text) {
        Ok(()) => return Ok(()),
        Err(failure) => failure,
    };
    // `deserialize_any` can reject valid numbers such as `1e400` on f64
    // conversion. Check the original syntax without converting numbers before
    // rewriting: replacing tokens can otherwise join invalid adjacent numbers.
    if issue.issue != ResponseEventIssue::Malformed
        || !error.is_syntax()
        || serde_json::from_str::<&RawValue>(text).is_err()
    {
        return Err(issue);
    }
    let Some(validation_copy) = response_json_without_number_overflow(text) else {
        return Err(issue);
    };
    // RawValue alone does not enforce duplicate keys, Unicode or depth. The
    // strict walk still checks those and the member budget on the copy, while
    // projection continues to read the original lexemes.
    walk_response_json(&validation_copy).map_err(|(issue, _)| issue)
}

fn walk_response_json(input: &str) -> Result<(), (ResponseEventError, serde_json::Error)> {
    let mut walk = StrictResponseJson {
        remaining_members: RESPONSE_JSON_MAX_MEMBERS,
        error: malformed("response body is not JSON"),
    };
    let mut deserializer = serde_json::Deserializer::from_str(input);
    (&mut walk)
        .deserialize(&mut deserializer)
        .and_then(|()| deserializer.end())
        .map_err(|error| (walk.error, error))
}

/// Rewrite response JSON number tokens that serde could reject while converting
/// through `f64` (`1e400`, a 400-digit integer). Each candidate becomes `0`, so
/// the strict walk still checks syntax, depth, duplicate keys and the member
/// budget without converting a user number. Returns `None` when no rewrite is
/// needed or when a token is malformed, leaving the original text for serde.
fn response_json_without_number_overflow(text: &str) -> Option<String> {
    let bytes = text.as_bytes();
    let mut out: Option<String> = None;
    let mut copied = 0;
    let mut index = 0;
    while index < bytes.len() {
        match bytes[index] {
            b'"' => {
                // The string's own syntax is still serde's responsibility.
                index += 1;
                loop {
                    match bytes.get(index) {
                        Some(b'\\') => index += 2,
                        Some(b'"') => {
                            index += 1;
                            break;
                        }
                        Some(_) => index += 1,
                        None => return None,
                    }
                }
            }
            b'-' | b'0'..=b'9' => {
                let start = index;
                let end = response_json_number_end(bytes, start)?;
                if response_json_number_may_overflow(&text[start..end]) {
                    if !matches!(
                        bytes.get(end),
                        None | Some(b' ' | b'\t' | b'\r' | b'\n' | b',' | b']' | b'}')
                    ) {
                        // Replacing a token before a non-delimiter could turn a
                        // malformed sequence such as `1e400.5` into valid JSON.
                        return None;
                    }
                    let out = out.get_or_insert_with(|| String::with_capacity(text.len()));
                    out.push_str(&text[copied..start]);
                    out.push('0');
                    copied = end;
                }
                index = end;
            }
            _ => index += 1,
        }
    }
    let mut out = out?;
    out.push_str(&text[copied..]);
    Some(out)
}

/// Return the end of one JSON number token, or `None` when the bytes at `start`
/// are not a complete JSON number.
fn response_json_number_end(bytes: &[u8], start: usize) -> Option<usize> {
    let mut index = start;
    if bytes.get(index) == Some(&b'-') {
        index += 1;
    }
    match bytes.get(index) {
        Some(b'0') => index += 1,
        Some(b'1'..=b'9') => {
            index += 1;
            while matches!(bytes.get(index), Some(b'0'..=b'9')) {
                index += 1;
            }
        }
        _ => return None,
    }
    if bytes.get(index) == Some(&b'.') {
        index += 1;
        let digits = index;
        while matches!(bytes.get(index), Some(b'0'..=b'9')) {
            index += 1;
        }
        if index == digits {
            return None;
        }
    }
    if matches!(bytes.get(index), Some(b'e' | b'E')) {
        index += 1;
        if matches!(bytes.get(index), Some(b'+' | b'-')) {
            index += 1;
        }
        let digits = index;
        while matches!(bytes.get(index), Some(b'0'..=b'9')) {
            index += 1;
        }
        if index == digits {
            return None;
        }
    }
    Some(index)
}

/// Whether this valid number token should be rewritten before serde converts
/// it through `f64`. Floats and very long integers are rewritten; ordinary
/// counters are not.
fn response_json_number_may_overflow(token: &str) -> bool {
    token.bytes().any(|byte| matches!(byte, b'.' | b'e' | b'E'))
        || token.trim_start_matches('-').len() > 19
}

struct StrictResponseJson {
    remaining_members: usize,
    error: ResponseEventError,
}

impl<'de> DeserializeSeed<'de> for &mut StrictResponseJson {
    type Value = ();

    fn deserialize<D: serde::Deserializer<'de>>(self, deserializer: D) -> Result<(), D::Error> {
        deserializer.deserialize_any(self)
    }
}

impl<'de> Visitor<'de> for &mut StrictResponseJson {
    type Value = ();

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("one JSON value")
    }

    fn visit_bool<E>(self, _: bool) -> Result<(), E> {
        Ok(())
    }

    fn visit_i64<E>(self, _: i64) -> Result<(), E> {
        Ok(())
    }

    fn visit_u64<E>(self, _: u64) -> Result<(), E> {
        Ok(())
    }

    fn visit_f64<E>(self, _: f64) -> Result<(), E> {
        Ok(())
    }

    fn visit_str<E>(self, _: &str) -> Result<(), E> {
        Ok(())
    }

    fn visit_unit<E>(self) -> Result<(), E> {
        Ok(())
    }

    fn visit_seq<A: SeqAccess<'de>>(self, mut sequence: A) -> Result<(), A::Error> {
        while sequence.next_element_seed(&mut *self)?.is_some() {}
        Ok(())
    }

    fn visit_map<A: MapAccess<'de>>(self, mut object: A) -> Result<(), A::Error> {
        #[derive(serde::Deserialize)]
        struct Key<'a>(#[serde(borrow)] Cow<'a, str>);

        let mut seen = HashSet::new();
        while let Some(Key(key)) = object.next_key()? {
            if self.remaining_members == 0 {
                self.error = too_large("response JSON has too many object members");
                return Err(de::Error::custom("object member budget exceeded"));
            }
            self.remaining_members -= 1;
            if !seen.insert(key) {
                self.error = ResponseEventError::new(
                    ResponseEventIssue::DuplicateKey,
                    "body repeats an object key",
                );
                return Err(de::Error::custom("duplicate object key"));
            }
            object.next_value_seed(&mut *self)?;
        }
        Ok(())
    }
}

fn is_null(raw: &RawValue) -> bool {
    raw.get().trim() == "null"
}

fn nonnull<'a>(object: &'a RawObject, key: &str) -> Option<&'a RawValue> {
    object
        .get(key)
        .filter(|raw| !is_null(raw))
        .map(|raw| raw.as_ref())
}

fn has_nonnull(object: &RawObject, key: &str) -> bool {
    nonnull(object, key).is_some()
}

fn raw_object(raw: &RawValue, detail: &'static str) -> Result<RawObject, ResponseEventError> {
    serde_json::from_str(raw.get()).map_err(|_| malformed(detail))
}

/// Visit one array's entries while the body is already validated, without
/// retaining every entry first. `visit` returns `false` to stop early. This is
/// what lets a semantic part bound such as 4096 stop a huge tool-call or
/// content array while it is still being read instead of after the whole
/// array has been materialized.
fn visit_array_entries<'de>(
    raw: &'de RawValue,
    detail: &'static str,
    visit: impl FnMut(&'de RawValue) -> Result<bool, ResponseEventError>,
) -> Result<(), ResponseEventError> {
    struct ArrayVisitor<'de, 'failure, F> {
        visit: F,
        failure: &'failure RefCell<Option<ResponseEventError>>,
        marker: PhantomData<&'de ()>,
    }

    impl<'de, F> serde::de::Visitor<'de> for ArrayVisitor<'de, '_, F>
    where
        F: FnMut(&'de RawValue) -> Result<bool, ResponseEventError>,
    {
        type Value = ();

        fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
            formatter.write_str("an array")
        }

        fn visit_seq<A>(mut self, mut sequence: A) -> Result<Self::Value, A::Error>
        where
            A: serde::de::SeqAccess<'de>,
        {
            while let Some(entry) = sequence.next_element::<&'de RawValue>()? {
                match (self.visit)(entry) {
                    Ok(true) => {}
                    Ok(false) => {
                        // An early semantic stop must still consume the
                        // remaining syntax so the JSON parser can close the
                        // array; nothing beyond this point is retained.
                        while sequence.next_element::<serde::de::IgnoredAny>()?.is_some() {}
                        return Ok(());
                    }
                    Err(error) => {
                        *self.failure.borrow_mut() = Some(error);
                        return Err(serde::de::Error::custom("array entry was refused"));
                    }
                }
            }
            Ok(())
        }
    }

    let failure = RefCell::new(None);
    let mut deserializer = serde_json::Deserializer::from_str(raw.get());
    let result = serde::Deserializer::deserialize_seq(
        &mut deserializer,
        ArrayVisitor {
            visit,
            failure: &failure,
            marker: PhantomData,
        },
    );
    if let Some(error) = failure.into_inner() {
        return Err(error);
    }
    result.map_err(|_| malformed(detail))
}

/// Read at most two entries to distinguish "exactly one" from "none or many"
/// without retaining a leading run of unrelated items.
fn single_array_entry<'de>(
    raw: &'de RawValue,
    detail: &'static str,
    extra_detail: &'static str,
) -> Result<Option<&'de RawValue>, ResponseEventError> {
    let mut first = None;
    let mut extra = false;
    visit_array_entries(raw, detail, |entry| {
        if first.is_none() {
            first = Some(entry);
            Ok(true)
        } else {
            extra = true;
            Ok(false)
        }
    })?;
    if extra {
        return Err(unsupported(extra_detail));
    }
    Ok(first)
}

fn opt_string(
    object: &RawObject,
    key: &str,
    detail: &'static str,
) -> Result<Option<String>, ResponseEventError> {
    match nonnull(object, key) {
        None => Ok(None),
        Some(raw) => serde_json::from_str(raw.get())
            .map(Some)
            .map_err(|_| malformed(detail)),
    }
}

fn required_string(
    object: &RawObject,
    key: &str,
    detail: &'static str,
) -> Result<String, ResponseEventError> {
    opt_string(object, key, detail)?.ok_or_else(|| malformed(detail))
}

fn opt_bool(
    object: &RawObject,
    key: &str,
    detail: &'static str,
) -> Result<Option<bool>, ResponseEventError> {
    match nonnull(object, key) {
        None => Ok(None),
        Some(raw) => serde_json::from_str(raw.get())
            .map(Some)
            .map_err(|_| malformed(detail)),
    }
}

fn opt_i64(
    object: &RawObject,
    key: &str,
    detail: &'static str,
) -> Result<Option<i64>, ResponseEventError> {
    match nonnull(object, key) {
        None => Ok(None),
        Some(raw) => parse_i64(raw).map(Some).map_err(|_| malformed(detail)),
    }
}

fn parse_i64(raw: &RawValue) -> Result<i64, ()> {
    let text = raw.get().trim();
    let digits = text.strip_prefix('-').unwrap_or(text);
    if digits.is_empty() || !digits.bytes().all(|byte| byte.is_ascii_digit()) {
        return Err(());
    }
    text.parse::<i64>().map_err(|_| ())
}

// ---------------------------------------------------------------------------
// Usage observation
// ---------------------------------------------------------------------------

fn usage_for(source: Protocol, top: &RawObject) -> ResponseUsage {
    let member_key = match source {
        Protocol::Gemini => Some("usageMetadata"),
        Protocol::Ollama => None,
        Protocol::OpenAiChat | Protocol::OpenAiResponses | Protocol::AnthropicMessages => {
            Some("usage")
        }
    };
    let member = member_key.and_then(|key| nonnull(top, key));
    let counters: &[&str] = match source {
        Protocol::OpenAiChat => &[
            "prompt_tokens",
            "completion_tokens",
            "prompt_cache_hit_tokens",
        ],
        Protocol::OpenAiResponses => &["input_tokens", "output_tokens"],
        Protocol::AnthropicMessages => &[
            "input_tokens",
            "cache_creation_input_tokens",
            "cache_read_input_tokens",
            "output_tokens",
        ],
        Protocol::Gemini => &[
            "promptTokenCount",
            "candidatesTokenCount",
            "thoughtsTokenCount",
            "cachedContentTokenCount",
        ],
        Protocol::Ollama => &["prompt_eval_count", "eval_count"],
    };
    let any_counter = counters.iter().any(|key| has_nonnull(top, key));
    if member.is_none() && !any_counter {
        return ResponseUsage::default();
    }
    if let Some(raw) = member {
        let Ok(fields) = raw_object(raw, "usage must be an object") else {
            return ResponseUsage::invalid_present();
        };
        return parse_usage(source, &fields);
    }
    parse_usage(source, top)
}

fn parse_usage(source: Protocol, fields: &RawObject) -> ResponseUsage {
    let parsed = match source {
        Protocol::OpenAiChat => chat_usage(fields),
        Protocol::OpenAiResponses => responses_usage(fields),
        Protocol::AnthropicMessages => messages_usage(fields),
        Protocol::Gemini => gemini_usage(fields),
        Protocol::Ollama => ollama_usage(fields),
    };
    match parsed.and_then(ResponseUsage::checked) {
        Ok(usage) => usage,
        Err(()) => ResponseUsage::invalid_present(),
    }
}

fn add_tokens(a: u64, b: u64) -> Option<u64> {
    a.checked_add(b).filter(|sum| *sum <= i64::MAX as u64)
}

fn counter_raw(object: &RawObject, key: &str) -> Result<Option<u64>, ()> {
    match nonnull(object, key) {
        None => Ok(None),
        Some(raw) => {
            let value = parse_i64(raw)?;
            if value < 0 {
                Err(())
            } else {
                Ok(Some(value as u64))
            }
        }
    }
}

fn detail_counter_raw(object: &RawObject, details_key: &str, key: &str) -> Result<Option<u64>, ()> {
    match nonnull(object, details_key) {
        None => Ok(None),
        Some(raw) => {
            let details = raw_object(raw, "usage details").map_err(|_| ())?;
            counter_raw(&details, key)
        }
    }
}

/// New optional usage details are unusable when malformed; they do not
/// invalidate the rest of the usage or fail the response.
fn optional_detail_counter_raw(object: &RawObject, details_key: &str, key: &str) -> Option<u64> {
    detail_counter_raw(object, details_key, key).ok().flatten()
}

fn chat_usage(fields: &RawObject) -> Result<ResponseUsage, ()> {
    let input = counter_raw(fields, "prompt_tokens")?;
    let output = counter_raw(fields, "completion_tokens")?;
    let primary = detail_counter_raw(fields, "prompt_tokens_details", "cached_tokens")?;
    let cached = match primary {
        Some(value) => Some(value),
        None => counter_raw(fields, "prompt_cache_hit_tokens")?,
    };
    let prompt_details = match nonnull(fields, "prompt_tokens_details") {
        None => None,
        Some(raw) => Some(raw_object(raw, "usage details").map_err(|_| ())?),
    };
    let cache_write = match counter_raw(fields, "cache_creation_input_tokens")? {
        Some(value) => Some(value),
        None => match prompt_details {
            None => None,
            Some(details) => match counter_raw(&details, "cache_creation_input_tokens")
                .ok()
                .flatten()
            {
                Some(value) => Some(value),
                None => counter_raw(&details, "cache_write_tokens").ok().flatten(),
            },
        },
    };
    let reasoning = detail_counter_raw(fields, "completion_tokens_details", "reasoning_tokens")?;
    Ok(ResponseUsage {
        input,
        cached,
        cache_write,
        output,
        reasoning,
        ..ResponseUsage::default()
    })
}

fn responses_usage(fields: &RawObject) -> Result<ResponseUsage, ()> {
    Ok(ResponseUsage {
        input: counter_raw(fields, "input_tokens")?,
        cached: detail_counter_raw(fields, "input_tokens_details", "cached_tokens")?,
        cache_write: optional_detail_counter_raw(
            fields,
            "input_tokens_details",
            "cache_write_tokens",
        ),
        output: counter_raw(fields, "output_tokens")?,
        reasoning: detail_counter_raw(fields, "output_tokens_details", "reasoning_tokens")?,
        ..ResponseUsage::default()
    })
}

fn messages_usage(fields: &RawObject) -> Result<ResponseUsage, ()> {
    let direct = counter_raw(fields, "input_tokens")?;
    let cached = counter_raw(fields, "cache_read_input_tokens")?;
    let cache_write = counter_raw(fields, "cache_creation_input_tokens")?;
    let output = counter_raw(fields, "output_tokens")?;
    let input = match (direct, cached, cache_write) {
        (Some(direct), Some(cached), Some(cache_write)) => {
            let sum = add_tokens(direct, cached).ok_or(())?;
            Some(add_tokens(sum, cache_write).ok_or(())?)
        }
        _ => None,
    };
    Ok(ResponseUsage {
        input,
        cached,
        cache_write,
        output,
        reasoning: None,
        ..ResponseUsage::default()
    })
}

fn gemini_usage(fields: &RawObject) -> Result<ResponseUsage, ()> {
    let input = counter_raw(fields, "promptTokenCount")?;
    let candidates = counter_raw(fields, "candidatesTokenCount")?;
    let reasoning = counter_raw(fields, "thoughtsTokenCount")?;
    let output = match (candidates, reasoning) {
        (Some(candidates), Some(reasoning)) => Some(add_tokens(candidates, reasoning).ok_or(())?),
        _ => None,
    };
    Ok(ResponseUsage {
        input,
        cached: counter_raw(fields, "cachedContentTokenCount")?,
        cache_write: None,
        output,
        reasoning,
        ..ResponseUsage::default()
    })
}

fn ollama_usage(fields: &RawObject) -> Result<ResponseUsage, ()> {
    Ok(ResponseUsage {
        input: counter_raw(fields, "prompt_eval_count")?,
        output: counter_raw(fields, "eval_count")?,
        ..ResponseUsage::default()
    })
}

// ---------------------------------------------------------------------------
// Decoding
// ---------------------------------------------------------------------------

/// How one complete response body is decoded. Same-wire callers keep the
/// historical strict rules; a cross-wire conversion opts into tolerance.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
enum DecodeMode {
    #[default]
    Strict,
    Tolerant,
    /// Cross-wire tolerant rules plus Chat's output-image extension.
    CrossImages,
    /// Keep the gateway's ordinary strict checks when admitting Chat images.
    StrictImages,
}

// Fixed schema positions for a skipped variant that carried no convertible
// content. The text is a member-name pattern only: it never includes an
// upstream key, enum spelling or value.
const CHAT_NO_USABLE_CONTENT_PART: &str = "openai-chat response has no usable content: unsupported content part at choices[].message.content[].type";
const CHAT_NO_USABLE_TOOL_TYPE: &str = "openai-chat response has no usable content: unsupported tool call at choices[].message.tool_calls[].type";
const CHAT_NO_USABLE_TOOL_NAME: &str = "openai-chat response has no usable content: unsupported tool call at choices[].message.tool_calls[].function.name";
const CHAT_NO_USABLE_FUNCTION_CALL: &str = "openai-chat response has no usable content: unsupported tool call at choices[].message.function_call";
const CHAT_NO_USABLE_ROLE: &str =
    "openai-chat response has no usable content: unsupported role at choices[].message.role";
const RESPONSES_NO_USABLE_ITEM: &str =
    "openai-responses response has no usable content: unsupported output item at output[].type";
const RESPONSES_NO_USABLE_PART: &str = "openai-responses response has no usable content: unsupported content part at output[].content[].type";
const RESPONSES_NO_USABLE_REASONING: &str = "openai-responses response has no usable content: unsupported reasoning part at output[].summary[].type";
const RESPONSES_NO_USABLE_REASONING_CONTENT: &str = "openai-responses response has no usable content: unsupported reasoning part at output[].content[].type";
const RESPONSES_NO_USABLE_CALL: &str =
    "openai-responses response has no usable content: unsupported tool call at output[].caller";
const RESPONSES_NO_USABLE_TOOL_NAME: &str =
    "openai-responses response has no usable content: unsupported tool call at output[].name";
const RESPONSES_NO_USABLE_ROLE: &str =
    "openai-responses response has no usable content: unsupported role at output[].role";
const MESSAGES_NO_USABLE_BLOCK: &str = "anthropic-messages response has no usable content: unsupported content block at content[].type";
const MESSAGES_NO_USABLE_TOOL: &str =
    "anthropic-messages response has no usable content: unsupported tool call at content[].name";
const MESSAGES_NO_USABLE_ROLE: &str =
    "anthropic-messages response has no usable content: unsupported role at message.role";
const GEMINI_NO_USABLE_PART: &str = "gemini response has no usable content: unsupported content part at candidates[].content.parts[]";
const GEMINI_NO_USABLE_TOOL: &str = "gemini response has no usable content: unsupported tool call at candidates[].content.parts[].functionCall.name";
const GEMINI_NO_USABLE_ROLE: &str =
    "gemini response has no usable content: unsupported role at candidates[].content.role";
const OLLAMA_NO_USABLE_TOOL_TYPE: &str =
    "ollama response has no usable content: unsupported tool call at message.tool_calls[].type";
const OLLAMA_NO_USABLE_TOOL_NAME: &str = "ollama response has no usable content: unsupported tool call at message.tool_calls[].function.name";
const OLLAMA_NO_USABLE_ROLE: &str =
    "ollama response has no usable content: unsupported role at message.role";

// Known provider-run Responses output item families. Their content is produced
// by the provider, not by a client function, so a cross-wire conversion cannot
// carry them; unlike a future variant, they stay an explicit refusal even when
// a usable text sibling exists. This mirrors the request-side classification.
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

// Known Anthropic server-side content blocks are not assistant client output,
// so they cannot be skipped like a future block. This mirrors the request-side
// classification.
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

struct PartBuilder {
    parts: Vec<ResponsePart>,
    retained: usize,
    mode: DecodeMode,
    /// First fixed no-usable-content position reached by a skipped variant.
    skipped: Option<&'static str>,
    skipped_count: usize,
}

impl PartBuilder {
    fn new(mode: DecodeMode) -> Self {
        Self {
            parts: Vec::new(),
            retained: 0,
            mode,
            skipped: None,
            skipped_count: 0,
        }
    }

    fn tolerant(&self) -> bool {
        matches!(self.mode, DecodeMode::Tolerant | DecodeMode::CrossImages)
    }

    fn chat_images(&self) -> bool {
        matches!(
            self.mode,
            DecodeMode::CrossImages | DecodeMode::StrictImages
        )
    }

    /// Record one skipped semantic variant. Unknown object members alone never
    /// reach here: they are omitted without a loss. A skipped variant still
    /// consumes one semantic part slot so a large unknown array cannot bypass
    /// the same bound as accepted content.
    fn skip(&mut self, detail: &'static str) -> Result<(), ResponseEventError> {
        self.skipped_count = self.skipped_count.saturating_add(1);
        if self.parts.len().saturating_add(self.skipped_count) > RESPONSE_EVENT_MAX_PARTS {
            return Err(too_large("response has too many parts"));
        }
        if self.skipped.is_none() {
            self.skipped = Some(detail);
        }
        Ok(())
    }

    /// In tolerant mode an unknown member is ignored. Structural members stay
    /// validated by their own callers.
    fn check_fields(
        &self,
        object: &RawObject,
        allowed: &[&str],
        detail: &'static str,
    ) -> Result<(), ResponseEventError> {
        if !self.tolerant() && object.keys().any(|key| !allowed.contains(&key.as_str())) {
            return Err(unsupported(detail));
        }
        Ok(())
    }

    fn push(&mut self, mut part: ResponsePart) -> Result<(), ResponseEventError> {
        if self.parts.len().saturating_add(self.skipped_count) >= RESPONSE_EVENT_MAX_PARTS {
            return Err(too_large("response has too many parts"));
        }
        part.index = self.parts.len() as u64;
        self.retained = self.retained.saturating_add(part.retained_bytes());
        if self.retained > RESPONSE_EVENT_MAX_RETAINED_BYTES {
            return Err(too_large("response retained too much part payload"));
        }
        self.parts.push(part);
        Ok(())
    }

    fn no_usable_content(&self) -> Option<ResponseEventError> {
        let skipped = self.skipped?;
        if !self.parts.iter().any(ResponsePart::carries_usable_content) {
            return Some(unsupported(skipped));
        }
        None
    }
}

struct DecodedFacts {
    id: String,
    model: String,
    finish: ResponseFinish,
    stop_sequence: Option<String>,
    usage: ResponseUsage,
    input_transformations: Vec<InputTransformation>,
}

impl DecodedFacts {
    fn new(
        id: String,
        model: String,
        finish: ResponseFinish,
        stop_sequence: Option<String>,
        usage: ResponseUsage,
    ) -> Self {
        Self {
            id,
            model,
            finish,
            stop_sequence,
            usage,
            input_transformations: Vec::new(),
        }
    }
}

fn decode_chat(
    top: &RawObject,
    parts: &mut PartBuilder,
) -> Result<DecodedFacts, ResponseEventError> {
    if has_nonnull(top, "error") {
        return Err(upstream_failed("upstream reported an error"));
    }
    // The native strict decoder normalizes a Chat content array before any
    // other envelope field is validated. Only a non-refusal array that joins
    // text and thinking is replaced; every other shape keeps the original
    // path below so legacy refusal arrays retain their strict per-part rules.
    let normalized = normalize_chat_content(top, parts)?;
    parts.check_fields(
        top,
        &[
            "id",
            "object",
            "created",
            "model",
            "choices",
            "usage",
            "system_fingerprint",
            "service_tier",
        ],
        "response contains an unsupported field",
    )?;
    let id = opt_string(top, "id", "response id must be a string")?.unwrap_or_default();
    let model = opt_string(top, "model", "response model must be a string")?.unwrap_or_default();
    let raw_choices = nonnull(top, "choices").ok_or_else(|| malformed("choices is required"))?;
    let Some(raw_choice) = single_array_entry(
        raw_choices,
        "choices must be an array",
        "only a single choice can be converted",
    )?
    else {
        return Err(unsupported("only a single choice can be converted"));
    };
    let choice = raw_object(raw_choice, "choice must be an object")?;
    parts.check_fields(
        &choice,
        &["index", "message", "finish_reason", "logprobs"],
        "choice contains an unsupported field",
    )?;
    let _ = opt_i64(&choice, "index", "choice index must be an integer")?;
    let raw_message =
        nonnull(&choice, "message").ok_or_else(|| malformed("choice message is required"))?;
    let message = raw_object(raw_message, "choice message must be an object")?;
    if !parts.tolerant() && !parts.chat_images() && message.contains_key("images") {
        return Err(unsupported("message contains an unsupported field"));
    }
    parts.check_fields(
        &message,
        &[
            "role",
            "content",
            "reasoning_content",
            "reasoning",
            "refusal",
            "tool_calls",
            "annotations",
            "images",
        ],
        "message contains an unsupported field",
    )?;
    if let Some(annotations) = nonnull(&message, "annotations") {
        if !parts.tolerant() && !empty_or_null_array(annotations) {
            return Err(unsupported("message annotations cannot be converted"));
        }
    }
    // Go treats an empty optional role as absent; only a non-empty value that
    // names another role is a strict failure. A cross-wire response cannot use
    // that other role as the assistant answer, so it skips the message content
    // and lets the no-usable-content failure name the fixed role position.
    let role_usable = match opt_string(&message, "role", "message role must be a string")? {
        None => true,
        Some(role) if role.is_empty() || role == "assistant" => true,
        Some(_) => {
            if parts.tolerant() {
                parts.skip(CHAT_NO_USABLE_ROLE)?;
                false
            } else {
                return Err(unsupported("message role is not recognized"));
            }
        }
    };
    if parts.tolerant() && has_nonnull(&message, "function_call") {
        // The legacy single call has no runnable tool-call list for the
        // cross-wire target. It is omitted rather than promoted to a call.
        parts.skip(CHAT_NO_USABLE_FUNCTION_CALL)?;
    }

    if role_usable {
        if let Some(normalized) = normalized {
            if !normalized.reasoning.is_empty() {
                let mut part = ResponsePart::thinking_event(normalized.reasoning);
                if normalized.reasoning_from_content {
                    // The marker survives the FFI part record unchanged. Encoding
                    // consults it only when a target has no exact member for this
                    // plain Chat field.
                    part.origin = Some(Protocol::OpenAiChat);
                }
                parts.push(part)?;
            }
            if !normalized.text.is_empty() {
                parts.push(ResponsePart::text_event(normalized.text))?;
            }
        } else {
            if let Some(reasoning) = chat_message_reasoning(&message, parts.tolerant())? {
                if !reasoning.text.is_empty() {
                    let mut part = ResponsePart::thinking_event(reasoning.text);
                    // Both plain Chat reasoning members have no exact member on
                    // a foreign target; either form may use the counted loss.
                    part.origin = Some(Protocol::OpenAiChat);
                    parts.push(part)?;
                }
            }
            if let Some(content) = nonnull(&message, "content") {
                decode_chat_content(content, parts)?;
            }
        }
        let refusal = opt_string(&message, "refusal", "message refusal must be a string")?;
        if let Some(text) = refusal.as_deref().filter(|text| !text.is_empty()) {
            parts.push(ResponsePart::text_event(text))?;
        }

        if let Some(raw_images) = message.get("images").filter(|_| parts.chat_images()) {
            let before = parts.parts.len();
            if !is_null(raw_images) {
                decode_chat_images(raw_images, parts)?;
            }
            if !parts.tolerant() && parts.parts.len() == before {
                return Err(unsupported("message contains an unsupported field"));
            }
        }

        if let Some(raw_calls) = nonnull(&message, "tool_calls") {
            decode_chat_calls(raw_calls, parts)?;
        }
    } else {
        // The finish and usage observations still belong to this response.
        let _ = opt_string(&message, "refusal", "message refusal must be a string")?;
    }

    let reason =
        opt_string(&choice, "finish_reason", "finish_reason must be a string")?.unwrap_or_default();
    let has_tool_calls = parts
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::ToolCall);
    let mut finish = if parts.tolerant() {
        chat_finish_tolerant(&reason, has_tool_calls)
    } else {
        chat_finish(&reason)?
    };
    let refusal = opt_string(&message, "refusal", "message refusal must be a string")?;
    if refusal.as_deref().is_some_and(|text| !text.is_empty()) && finish == ResponseFinish::Stop {
        finish = ResponseFinish::Refusal;
    }
    Ok(DecodedFacts::new(
        id,
        model,
        finish,
        None,
        usage_for(Protocol::OpenAiChat, top),
    ))
}

/// One Chat content array after the strict decoder's joinable normalization.
struct ChatJoinedContent {
    text: String,
    reasoning: String,
    /// The content array carried a structured thinking block, even when the
    /// block joined to empty text. Presence alone keeps the joined reasoning
    /// structured rather than the plain `reasoning_content` field.
    structured_thinking: bool,
    /// The joined reasoning value came from a nonempty plain
    /// `reasoning_content` member rather than structured thinking or the
    /// legacy `reasoning` alias.
    reasoning_from_content: bool,
}

/// One non-null message reasoning member.
struct ChatReasoning {
    text: String,
}

/// Apply the Chat content-array normalization before the envelope fields are
/// validated, matching the native `DecodeResponse` path.
///
/// A single-choice message content array carrying only text and thinking parts
/// is collapsed exactly like the Go decoder: text parts join into one text
/// value, thinking parts (string or text chunks) join into one reasoning value,
/// and existing `reasoning_content`/`reasoning` members are reconciled with the
/// joined thinking. `closed` and `signature` are validated and then dropped
/// because the canonical string form has no place for them. A legacy refusal
/// part instead leaves the original array for the strict per-part decoder,
/// which keeps that shape's narrower field rules and separate text parts.
fn normalize_chat_content(
    top: &RawObject,
    parts: &mut PartBuilder,
) -> Result<Option<ChatJoinedContent>, ResponseEventError> {
    let Some(raw_choices) = top.get("choices") else {
        return Ok(None);
    };
    let Ok(Some(raw_choice)) = single_array_entry(
        raw_choices,
        "choices must be an array",
        "only a single choice can be converted",
    ) else {
        return Ok(None);
    };
    let Ok(choice) = raw_object(raw_choice, "choice must be an object") else {
        return Ok(None);
    };
    let Some(raw_message) = nonnull(&choice, "message") else {
        return Ok(None);
    };
    let Ok(message) = raw_object(raw_message, "choice message must be an object") else {
        return Ok(None);
    };
    let Some(raw_content) = nonnull(&message, "content") else {
        return Ok(None);
    };
    if !raw_content.get().trim_start().starts_with('[') {
        return Ok(None);
    }
    let Some(mut joined) = decode_chat_joinable_content(raw_content, parts)? else {
        return Ok(None);
    };
    if let Some(existing) = chat_message_reasoning(&message, parts.tolerant())? {
        // A structured thinking block in the same content array is not the
        // plain field, even when its text equals it or is empty. Only a field
        // that did not accompany any structured thinking is safe to omit.
        let from_content = !existing.text.is_empty() && !joined.structured_thinking;
        joined.reasoning = reconcile_chat_reasoning(existing.text, joined.reasoning)?;
        joined.reasoning_from_content = from_content;
    }
    Ok(Some(joined))
}

/// Read the single non-null message reasoning member. `reasoning_content` is
/// canonical; the legacy `reasoning` alias applies only when the canonical
/// member is absent or null. A strict same-wire decode keeps rejecting two
/// non-null members because their precedence is ambiguous there.
fn chat_message_reasoning(
    message: &RawObject,
    tolerant: bool,
) -> Result<Option<ChatReasoning>, ResponseEventError> {
    let reasoning_content = has_nonnull(message, "reasoning_content");
    let reasoning = has_nonnull(message, "reasoning");
    if reasoning_content && reasoning && !tolerant {
        return Err(unsupported("message carries two reasoning fields"));
    }
    if !(reasoning_content || reasoning) {
        return Ok(None);
    }
    let key = if reasoning_content {
        "reasoning_content"
    } else {
        "reasoning"
    };
    let text = required_string(message, key, "message reasoning must be a string")?;
    Ok(Some(ChatReasoning { text }))
}

/// Reconcile joined thinking with an existing message reasoning value. A
/// non-empty existing value wins when the thinking is empty or equal; a
/// differing non-empty thinking keeps the native conflict rejection.
fn reconcile_chat_reasoning(
    existing: String,
    thinking: String,
) -> Result<String, ResponseEventError> {
    if existing.is_empty() {
        return Ok(thinking);
    }
    if !thinking.is_empty() && thinking != existing {
        return Err(unsupported(
            "message thinking conflicts with its reasoning field",
        ));
    }
    Ok(existing)
}

/// Decode the joinable Chat content array shape. `None` means a legacy refusal
/// part was reached, so the caller must keep the original array and its strict
/// decoder instead.
fn decode_chat_joinable_content(
    raw: &RawValue,
    parts: &mut PartBuilder,
) -> Result<Option<ChatJoinedContent>, ResponseEventError> {
    let mut text = String::new();
    let mut reasoning = String::new();
    let mut structured_thinking = false;
    let mut legacy_refusal = false;
    let mut image_part = false;
    visit_array_entries(raw, "message content must be an array", |raw_entry| {
        let part = raw_object(raw_entry, "content part must be an object")?;
        let Some(kind) = opt_string(&part, "type", "content part type must be a string")? else {
            if parts.tolerant() {
                parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                return Ok(true);
            }
            return Err(malformed("content part type is required"));
        };
        match kind.as_str() {
            "text" => {
                parts.check_fields(
                    &part,
                    &["type", "text", "annotations"],
                    "content part contains an unsupported field",
                )?;
                // Official Chat attaches an empty or null annotation list to
                // text parts. Citations are presentation metadata this
                // conversion cannot carry, so a cross-wire decode drops them
                // while a strict same-wire decode keeps refusing them.
                if let Some(annotations) = nonnull(&part, "annotations") {
                    if !parts.tolerant() && !empty_or_null_array(annotations) {
                        return Err(unsupported("content citations cannot be converted"));
                    }
                }
                let Some(value) = opt_string(&part, "text", "text part must be a string")? else {
                    if parts.tolerant() {
                        parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                        return Ok(true);
                    }
                    return Err(malformed("text part is required"));
                };
                text.push_str(&value);
            }
            "thinking" => {
                parts.check_fields(
                    &part,
                    &["type", "thinking", "closed", "signature"],
                    "thinking block contains an unsupported field",
                )?;
                if let Some(closed) = nonnull(&part, "closed") {
                    serde_json::from_str::<bool>(closed.get())
                        .map_err(|_| malformed("thinking part closed must be a boolean"))?;
                }
                if let Some(signature) = nonnull(&part, "signature") {
                    serde_json::from_str::<String>(signature.get())
                        .map_err(|_| malformed("thinking part signature must be a string"))?;
                }
                let Some(raw_thinking) = nonnull(&part, "thinking") else {
                    if parts.tolerant() {
                        parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                        return Ok(true);
                    }
                    return Err(malformed("thinking part is required"));
                };
                // A block is structured even when its joined text is empty.
                structured_thinking = true;
                if let Ok(value) = serde_json::from_str::<String>(raw_thinking.get()) {
                    reasoning.push_str(&value);
                    return Ok(true);
                }
                let mut chunks = String::new();
                visit_array_entries(
                    raw_thinking,
                    "thinking part must be a string or an array",
                    |raw_chunk| {
                        let chunk = raw_object(raw_chunk, "thinking part must be an object")?;
                        parts.check_fields(
                            &chunk,
                            &["type", "text"],
                            "thinking part contains an unsupported field",
                        )?;
                        let kind =
                            opt_string(&chunk, "type", "thinking part type must be a string")?;
                        if kind.as_deref() != Some("text") {
                            if parts.tolerant() {
                                parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                                return Ok(true);
                            }
                            return Err(unsupported("thinking part type is not supported"));
                        }
                        let Some(value) =
                            opt_string(&chunk, "text", "thinking part text must be a string")?
                        else {
                            if parts.tolerant() {
                                parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                                return Ok(true);
                            }
                            return Err(malformed("thinking part text is required"));
                        };
                        chunks.push_str(&value);
                        Ok(true)
                    },
                )?;
                reasoning.push_str(&chunks);
            }
            "refusal" => {
                legacy_refusal = true;
                return Ok(false);
            }
            "image_url" => {
                if parts.chat_images() {
                    // The joined form has no place for an image. The targeted
                    // per-part decoder keeps the original array and its image.
                    image_part = true;
                    return Ok(false);
                }
                if parts.tolerant() {
                    // Full cross-wire tolerance keeps its previous behavior:
                    // an image part is skipped while text siblings join.
                    parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                    return Ok(true);
                }
                return Err(unsupported("content part type is not supported"));
            }
            _ => {
                if parts.tolerant() {
                    parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                    return Ok(true);
                }
                return Err(unsupported("content part type is not supported"));
            }
        }
        Ok(true)
    })?;
    if legacy_refusal || image_part {
        return Ok(None);
    }
    Ok(Some(ChatJoinedContent {
        text,
        reasoning,
        structured_thinking,
        reasoning_from_content: false,
    }))
}

/// Decoder for a Chat content string or a legacy refusal array. The request
/// decoder owns this shape: text parts stay separate, annotations and thinking
/// parts are not admitted, and a refusal part remains a text part. A tolerant
/// cross-wire decode skips an unknown part and keeps its siblings.
fn decode_chat_content(raw: &RawValue, parts: &mut PartBuilder) -> Result<(), ResponseEventError> {
    if let Ok(text) = serde_json::from_str::<String>(raw.get()) {
        if !text.is_empty() {
            parts.push(ResponsePart::text_event(text))?;
        }
        return Ok(());
    }
    let first_part = parts.parts.len();
    let mut annotated = false;
    visit_array_entries(raw, "content must be a string or an array", |entry| {
        let part = raw_object(entry, "content part must be an object")?;
        let Some(kind) = opt_string(&part, "type", "content part type must be a string")? else {
            if parts.tolerant() {
                parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                return Ok(true);
            }
            return Err(malformed("content part type is required"));
        };
        match kind.as_str() {
            "text" => {
                let fields: &[&str] = if parts.chat_images() {
                    &["type", "text", "annotations"]
                } else {
                    &["type", "text"]
                };
                parts.check_fields(&part, fields, "content part contains an unsupported field")?;
                if let Some(annotations) = part.get("annotations").filter(|_| !parts.tolerant()) {
                    annotated = true;
                    if !empty_or_null_array(annotations) {
                        return Err(unsupported("content citations cannot be converted"));
                    }
                }
                let Some(text) = opt_string(&part, "text", "text part must be a string")? else {
                    if parts.tolerant() {
                        parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                        return Ok(true);
                    }
                    return Err(malformed("text part is required"));
                };
                if !text.is_empty() {
                    parts.push(ResponsePart::text_event(text))?;
                }
            }
            "refusal" => {
                parts.check_fields(
                    &part,
                    &["type", "refusal"],
                    "content part contains an unsupported field",
                )?;
                let Some(text) = opt_string(&part, "refusal", "refusal part must be a string")?
                else {
                    if parts.tolerant() {
                        parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                        return Ok(true);
                    }
                    return Err(malformed("refusal part is required"));
                };
                if !text.is_empty() {
                    parts.push(ResponsePart::text_event(text))?;
                }
            }
            "image_url" => {
                if !parts.chat_images() {
                    if parts.tolerant() {
                        parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                        return Ok(true);
                    }
                    return Err(unsupported("content part type is not supported"));
                }
                match decode_chat_image_part(&part, parts)? {
                    Some(image) => parts.push(image)?,
                    None => parts.skip(CHAT_NO_USABLE_CONTENT_PART)?,
                }
            }
            _ => {
                if parts.tolerant() {
                    parts.skip(CHAT_NO_USABLE_CONTENT_PART)?;
                    return Ok(true);
                }
                return Err(unsupported("content part type is not supported"));
            }
        }
        Ok(true)
    })?;
    // Empty annotations are admitted here only for the new image-array shape.
    if annotated
        && !parts.parts[first_part..]
            .iter()
            .any(|part| part.kind == ResponsePartKind::Image)
    {
        return Err(unsupported("content part contains an unsupported field"));
    }
    Ok(())
}

/// Decode Chat's `message.images` extension. Each element is the same
/// `{"type":"image_url","image_url":{"url":...}}` shape a content part uses.
fn decode_chat_images(raw: &RawValue, parts: &mut PartBuilder) -> Result<(), ResponseEventError> {
    visit_array_entries(raw, "message images must be an array", |raw_image| {
        let image = raw_object(raw_image, "message image must be an object")?;
        if let Some(part) = decode_chat_image_part(&image, parts)? {
            parts.push(part)?;
        }
        Ok(true)
    })
}

/// Decode one Chat image part. An inline `data:image/...` source and an
/// ordinary HTTPS reference are recognized. An unsupported but well-formed
/// source (an unlisted inline image format, `http://` or an HTTPS reference)
/// becomes the fixed notice without retaining the payload or URL. Malformed
/// image sources and non-image parts keep the previous fallback: skipped on a
/// tolerant cross-wire decode and rejected on the strict gateway path.
fn decode_chat_image_part(
    part: &RawObject,
    parts: &mut PartBuilder,
) -> Result<Option<ResponsePart>, ResponseEventError> {
    parts.check_fields(
        part,
        &["type", "image_url", "index"],
        "image part contains an unsupported field",
    )?;
    if !parts.tolerant()
        && opt_i64(part, "index", "image index must be an integer")?.is_some_and(|i| i < 0)
    {
        return Err(malformed("image index must not be negative"));
    }
    let Some(kind) = opt_string(part, "type", "image part type must be a string")? else {
        if parts.tolerant() {
            return Ok(None);
        }
        return Err(malformed("image part type is required"));
    };
    if kind != "image_url" {
        if parts.tolerant() {
            return Ok(None);
        }
        return Err(unsupported("image part type is not supported"));
    }
    let Some(raw_image) = nonnull(part, "image_url") else {
        if parts.tolerant() {
            return Ok(None);
        }
        return Err(malformed("image part source is required"));
    };
    // Official Chat uses an object with `url`; a plain string is the same
    // reference in a smaller shape.
    let reference = match serde_json::from_str::<String>(raw_image.get()) {
        Ok(reference) => reference,
        Err(_) => {
            let image = raw_object(raw_image, "image part source must be an object")?;
            parts.check_fields(
                &image,
                &["url", "detail"],
                "image source contains an unsupported field",
            )?;
            let _ = opt_string(&image, "detail", "image detail must be a string")?;
            required_string(&image, "url", "image part url must be a string")?
        }
    };
    if reference.is_empty() {
        if parts.tolerant() {
            return Ok(None);
        }
        return Err(malformed("image part url must not be empty"));
    }
    match crate::media::chat_response_image_from_wire_source_owned(reference) {
        Ok(None) => Ok(Some(ResponsePart::image_notice_event())),
        Ok(Some(image)) => Ok(Some(ResponsePart::image_event(
            image.media_type,
            image.data,
            image.url,
        ))),
        Err(_) if parts.tolerant() => Ok(None),
        Err(_) => Err(unsupported("image source is not supported")),
    }
}

fn decode_chat_calls(raw: &RawValue, parts: &mut PartBuilder) -> Result<(), ResponseEventError> {
    let mut seen = HashSet::new();
    visit_array_entries(raw, "tool_calls must be an array", |raw_call| {
        let call = raw_object(raw_call, "tool call must be an object")?;
        parts.check_fields(
            &call,
            &["id", "type", "function"],
            "tool call contains an unsupported field",
        )?;
        // Go treats an empty optional type as absent.
        let kind = opt_string(&call, "type", "tool call type must be a string")?;
        if kind
            .as_deref()
            .is_some_and(|kind| !kind.is_empty() && kind != "function")
        {
            if parts.tolerant() {
                parts.skip(CHAT_NO_USABLE_TOOL_TYPE)?;
                return Ok(true);
            }
            return Err(unsupported("only function tool calls can be converted"));
        }
        let id = opt_string(&call, "id", "tool call id must be a string")?.unwrap_or_default();
        let Some(raw_function) = nonnull(&call, "function") else {
            if parts.tolerant() {
                parts.skip(CHAT_NO_USABLE_TOOL_NAME)?;
                return Ok(true);
            }
            return Err(malformed("tool call function is required"));
        };
        let function = raw_object(raw_function, "tool call function must be an object")?;
        parts.check_fields(
            &function,
            &["name", "arguments"],
            "tool call function contains an unsupported field",
        )?;
        let Some(name) = opt_string(&function, "name", "tool call name must be a string")? else {
            if parts.tolerant() {
                parts.skip(CHAT_NO_USABLE_TOOL_NAME)?;
                return Ok(true);
            }
            return Err(malformed("tool call name is required"));
        };
        if name.is_empty() {
            if parts.tolerant() {
                parts.skip(CHAT_NO_USABLE_TOOL_NAME)?;
                return Ok(true);
            }
            return Err(malformed("tool call name must not be empty"));
        }
        if !id.is_empty() && !seen.insert(id.clone()) {
            return Err(ResponseEventError::new(
                ResponseEventIssue::InvalidToolCallId,
                "tool call ID is duplicated",
            ));
        }
        let text = opt_string(
            &function,
            "arguments",
            "tool call arguments must be a string",
        )?
        .unwrap_or_default();
        parts.push(ResponsePart::tool_event(
            id,
            name,
            ResponseArguments::from_text(text),
        ))?;
        Ok(true)
    })
}

fn chat_finish(reason: &str) -> Result<ResponseFinish, ResponseEventError> {
    match reason {
        "stop" => Ok(ResponseFinish::Stop),
        "length" => Ok(ResponseFinish::Length),
        "tool_calls" | "function_call" => Ok(ResponseFinish::ToolCalls),
        "content_filter" => Ok(ResponseFinish::ContentFilter),
        "" => Err(upstream_failed("response has no finish reason")),
        _ => Err(unmapped_finish("finish reason is not recognized")),
    }
}

/// Cross-wire Chat finish mapping. Mixed relay vocabularies are accepted and an
/// unknown value falls back to a normal stop, or to tool completion while a
/// runnable tool call remains.
fn chat_finish_tolerant(reason: &str, tool_calls: bool) -> ResponseFinish {
    match reason {
        "stop" | "end_turn" | "stop_sequence" => ResponseFinish::Stop,
        "length" | "max_tokens" | "model_context_window_exceeded" => ResponseFinish::Length,
        "tool_calls" | "function_call" | "tool_use" => ResponseFinish::ToolCalls,
        "content_filter" => ResponseFinish::ContentFilter,
        "refusal" => ResponseFinish::Refusal,
        _ => {
            if tool_calls {
                ResponseFinish::ToolCalls
            } else {
                ResponseFinish::Stop
            }
        }
    }
}

fn decode_responses(
    top: &RawObject,
    parts: &mut PartBuilder,
) -> Result<DecodedFacts, ResponseEventError> {
    if has_nonnull(top, "error") {
        return Err(upstream_failed("upstream reported an error"));
    }
    let input_transformations = responses_input_transformations(top)?;
    if let Some(object) = opt_string(top, "object", "response object must be a string")? {
        if !parts.tolerant() && !object.is_empty() && object != "response" {
            return Err(malformed("response object is not recognized"));
        }
    }
    let id = opt_string(top, "id", "response id must be a string")?.unwrap_or_default();
    let model = opt_string(top, "model", "response model must be a string")?.unwrap_or_default();
    let status = match opt_string(top, "status", "response status must be a string")? {
        Some(status) => status,
        None if parts.tolerant() => String::new(),
        None => return Err(malformed("response status is required")),
    };
    let mut refusal = false;
    if let Some(raw_output) = nonnull(top, "output") {
        visit_array_entries(raw_output, "output must be an array", |raw_item| {
            let item = raw_object(raw_item, "output item must be an object")?;
            let Some(kind) = opt_string(&item, "type", "output item type must be a string")? else {
                if parts.tolerant() {
                    parts.skip(RESPONSES_NO_USABLE_ITEM)?;
                    return Ok(true);
                }
                return Err(malformed("output item type is required"));
            };
            match kind.as_str() {
                "message" => decode_responses_message(&item, parts, &mut refusal)?,
                "function_call" => decode_responses_call(&item, parts)?,
                "reasoning" => decode_responses_reasoning(&item, parts)?,
                _ => {
                    if parts.tolerant() {
                        if hosted_responses_item(&kind) {
                            return Err(unsupported("hosted Responses items cannot be converted"));
                        }
                        parts.skip(RESPONSES_NO_USABLE_ITEM)?;
                        return Ok(true);
                    }
                    return Err(unsupported("output item type is not supported"));
                }
            }
            Ok(true)
        })?;
    }
    let has_tool_calls = parts
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::ToolCall);
    let finish = responses_finish(&status, top, parts, has_tool_calls, refusal)?;
    let mut facts = DecodedFacts::new(
        id,
        model,
        finish,
        None,
        usage_for(Protocol::OpenAiResponses, top),
    );
    facts.input_transformations = input_transformations;
    Ok(facts)
}

fn decode_responses_message(
    item: &RawObject,
    parts: &mut PartBuilder,
    refusal: &mut bool,
) -> Result<(), ResponseEventError> {
    parts.check_fields(
        item,
        &["type", "id", "status", "role", "content", "phase"],
        "output message contains an unsupported field",
    )?;
    let role = if parts.tolerant() {
        opt_string(item, "role", "message role must be a string")?
    } else {
        None
    };
    if role
        .as_deref()
        .is_some_and(|role| !role.is_empty() && role != "assistant")
    {
        // An output message for another role is not assistant answer content.
        parts.skip(RESPONSES_NO_USABLE_ROLE)?;
        return Ok(());
    }
    let item_id = opt_string(item, "id", "message id must be a string")?.unwrap_or_default();
    let phase = response_phase(item)?;
    let Some(raw_content) = nonnull(item, "content") else {
        return Ok(());
    };
    visit_array_entries(
        raw_content,
        "message content must be an array",
        |raw_entry| {
            let entry = raw_object(raw_entry, "message content part must be an object")?;
            let Some(kind) = opt_string(&entry, "type", "content part type must be a string")?
            else {
                if parts.tolerant() {
                    parts.skip(RESPONSES_NO_USABLE_PART)?;
                    return Ok(true);
                }
                return Err(malformed("content part type is required"));
            };
            match kind.as_str() {
                "output_text" | "text" => {
                    parts.check_fields(
                        &entry,
                        &["type", "text", "annotations", "logprobs"],
                        "content part contains an unsupported field",
                    )?;
                    if !parts.tolerant() {
                        if let Some(annotations) = nonnull(&entry, "annotations") {
                            if !empty_or_null_array(annotations) {
                                return Err(unsupported("content citations cannot be converted"));
                            }
                        }
                        if let Some(logprobs) = nonnull(&entry, "logprobs") {
                            if !empty_or_null_array(logprobs) {
                                return Err(unsupported("content logprobs cannot be converted"));
                            }
                        }
                    }
                    let Some(text) =
                        opt_string(&entry, "text", "output_text text must be a string")?
                    else {
                        if parts.tolerant() {
                            parts.skip(RESPONSES_NO_USABLE_PART)?;
                            return Ok(true);
                        }
                        return Err(malformed("output_text text is required"));
                    };
                    parts.push(ResponsePart {
                        id: item_id.clone(),
                        phase: phase.clone(),
                        ..ResponsePart::text_event(text)
                    })?;
                }
                "refusal" => {
                    parts.check_fields(
                        &entry,
                        &["type", "refusal"],
                        "content part contains an unsupported field",
                    )?;
                    let Some(text) =
                        opt_string(&entry, "refusal", "refusal text must be a string")?
                    else {
                        if parts.tolerant() {
                            parts.skip(RESPONSES_NO_USABLE_PART)?;
                            return Ok(true);
                        }
                        return Err(malformed("refusal text is required"));
                    };
                    *refusal = true;
                    parts.push(ResponsePart {
                        id: item_id.clone(),
                        phase: phase.clone(),
                        ..ResponsePart::text_event(text)
                    })?;
                }
                _ => {
                    if parts.tolerant() {
                        parts.skip(RESPONSES_NO_USABLE_PART)?;
                        return Ok(true);
                    }
                    return Err(unsupported("output content cannot be converted"));
                }
            }
            Ok(true)
        },
    )
}

fn decode_responses_call(
    item: &RawObject,
    parts: &mut PartBuilder,
) -> Result<(), ResponseEventError> {
    parts.check_fields(
        item,
        &[
            "type",
            "id",
            "call_id",
            "name",
            "namespace",
            "arguments",
            "status",
            "async",
            "caller",
        ],
        "function call contains an unsupported field",
    )?;
    if !responses_call_usable(item, parts)? {
        return Ok(());
    }
    let call_id = if parts.tolerant() {
        opt_string(item, "call_id", "function_call call_id must be a string")?.unwrap_or_default()
    } else {
        required_string(item, "call_id", "function_call call_id is required")?
    };
    let name = if parts.tolerant() {
        match opt_string(item, "name", "function_call name must be a string")? {
            Some(name) if !name.is_empty() => name,
            _ => {
                parts.skip(RESPONSES_NO_USABLE_TOOL_NAME)?;
                return Ok(());
            }
        }
    } else {
        required_string(item, "name", "function_call name is required")?
    };
    let namespace = opt_string(
        item,
        "namespace",
        "function_call namespace must be a string",
    )?;
    let text = opt_string(
        item,
        "arguments",
        "function_call arguments must be a string",
    )?
    .unwrap_or_default();
    let mut part = ResponsePart::tool_event(
        call_id,
        name,
        ResponseArguments::from_text_with_empty_object(text),
    );
    part.namespace = namespace;
    parts.push(part)
}

fn decode_responses_reasoning(
    item: &RawObject,
    parts: &mut PartBuilder,
) -> Result<(), ResponseEventError> {
    parts.check_fields(
        item,
        &[
            "type",
            "id",
            "summary",
            "content",
            "encrypted_content",
            "status",
        ],
        "reasoning item contains an unsupported field",
    )?;
    let id = opt_string(item, "id", "reasoning id must be a string")?.unwrap_or_default();
    let (summary, summary_skipped) =
        responses_reasoning_text(item, "summary", "summary_text", parts)?;
    let (content, content_skipped) =
        responses_reasoning_text(item, "content", "reasoning_text", parts)?;
    if let (Some(summary), Some(content)) = (&summary, &content) {
        if summary != content {
            return Err(unsupported("reasoning summary and content conflict"));
        }
    }
    let text = summary.or(content).unwrap_or_default();
    let opaque = opt_string(
        item,
        "encrypted_content",
        "reasoning encrypted_content must be a string",
    )?
    .unwrap_or_default();
    if (summary_skipped || content_skipped) && text.is_empty() && opaque.is_empty() {
        // Every reasoning variant was unknown. Do not emit an empty thinking
        // part that would hide the no-usable-content failure.
        return Ok(());
    }
    parts.push(ResponsePart {
        id,
        text,
        opaque,
        origin: Some(Protocol::OpenAiResponses),
        ..ResponsePart::thinking_event(String::new())
    })
}

fn responses_reasoning_text(
    item: &RawObject,
    key: &str,
    expected: &str,
    parts: &mut PartBuilder,
) -> Result<(Option<String>, bool), ResponseEventError> {
    let Some(raw) = nonnull(item, key) else {
        return Ok((None, false));
    };
    let skipped_detail = if key == "content" {
        RESPONSES_NO_USABLE_REASONING_CONTENT
    } else {
        RESPONSES_NO_USABLE_REASONING
    };
    let mut skipped = false;
    let mut text = String::new();
    let mut first = true;
    visit_array_entries(raw, "reasoning text must be an array", |raw_entry| {
        let entry = raw_object(raw_entry, "reasoning entry must be an object")?;
        parts.check_fields(
            &entry,
            &["type", "text"],
            "reasoning entry contains an unsupported field",
        )?;
        let Some(kind) = opt_string(&entry, "type", "reasoning part type must be a string")? else {
            if parts.tolerant() {
                skipped = true;
                parts.skip(skipped_detail)?;
                return Ok(true);
            }
            return Err(malformed("reasoning part type is required"));
        };
        if kind != expected {
            if parts.tolerant() {
                skipped = true;
                parts.skip(skipped_detail)?;
                return Ok(true);
            }
            return Err(unsupported("reasoning part type is not supported"));
        }
        let Some(value) = opt_string(&entry, "text", "reasoning text must be a string")? else {
            if parts.tolerant() {
                skipped = true;
                parts.skip(skipped_detail)?;
                return Ok(true);
            }
            return Err(malformed("reasoning text is required"));
        };
        if !first {
            text.push_str("\n\n");
        }
        first = false;
        text.push_str(&value);
        Ok(true)
    })?;
    Ok((Some(text), skipped))
}

fn responses_call_usable(
    item: &RawObject,
    parts: &mut PartBuilder,
) -> Result<bool, ResponseEventError> {
    if let Some(asynchronous) = opt_bool(item, "async", "function_call async must be a boolean")? {
        if asynchronous {
            if parts.tolerant() {
                parts.skip(RESPONSES_NO_USABLE_CALL)?;
                return Ok(false);
            }
            return Err(unsupported(
                "asynchronous function calls cannot be converted",
            ));
        }
    }
    if let Some(raw_caller) = nonnull(item, "caller") {
        let caller = raw_object(raw_caller, "function_call caller must be an object")?;
        parts.check_fields(
            &caller,
            &["type"],
            "function call caller contains an unsupported field",
        )?;
        let kind = opt_string(
            &caller,
            "type",
            "function_call caller type must be a string",
        )?;
        if kind.as_deref() != Some("direct") {
            if parts.tolerant() {
                parts.skip(RESPONSES_NO_USABLE_CALL)?;
                return Ok(false);
            }
            if kind.is_none() {
                return Err(malformed("function_call caller type is required"));
            }
            return Err(unsupported(
                "only a direct function call caller can be converted",
            ));
        }
    }
    Ok(true)
}

fn response_phase(item: &RawObject) -> Result<ResponsePhase, ResponseEventError> {
    let Some(raw) = item.get("phase") else {
        return Ok(ResponsePhase::absent());
    };
    if is_null(raw) {
        return Ok(ResponsePhase::null());
    }
    serde_json::from_str::<String>(raw.get())
        .map(ResponsePhase::value)
        .map_err(|_| malformed("message phase must be a string"))
}

fn responses_finish(
    status: &str,
    top: &RawObject,
    parts: &PartBuilder,
    has_tool_calls: bool,
    has_refusal: bool,
) -> Result<ResponseFinish, ResponseEventError> {
    match status {
        "completed" => {
            if has_tool_calls {
                Ok(ResponseFinish::ToolCalls)
            } else if has_refusal {
                Ok(ResponseFinish::Refusal)
            } else {
                Ok(ResponseFinish::Stop)
            }
        }
        "incomplete" => {
            let reason = match nonnull(top, "incomplete_details") {
                None => String::new(),
                Some(raw) => {
                    let details = raw_object(raw, "incomplete_details must be an object")?;
                    parts.check_fields(
                        &details,
                        &["reason"],
                        "incomplete details contain an unsupported field",
                    )?;
                    opt_string(&details, "reason", "incomplete reason must be a string")?
                        .unwrap_or_default()
                }
            };
            if parts.tolerant() {
                return Ok(match reason.as_str() {
                    "content_filter" => ResponseFinish::ContentFilter,
                    _ => ResponseFinish::Length,
                });
            }
            match reason.as_str() {
                "max_output_tokens" => Ok(ResponseFinish::Length),
                "content_filter" => Ok(ResponseFinish::ContentFilter),
                _ => Err(unmapped_finish("incomplete reason is not recognized")),
            }
        }
        "failed" => Err(upstream_failed("upstream response failed")),
        _ if parts.tolerant() => Ok(ResponseFinish::Length),
        _ => Err(upstream_failed("upstream response is not complete")),
    }
}

fn responses_input_transformations(
    top: &RawObject,
) -> Result<Vec<InputTransformation>, ResponseEventError> {
    let Some(raw) = nonnull(top, "input_transformations") else {
        return Ok(Vec::new());
    };
    let mut reasons = Vec::new();
    visit_array_entries(raw, "input_transformations must be an array", |raw_entry| {
        let entry = raw_object(raw_entry, "input transformation must be an object")?;
        let reason = opt_string(
            &entry,
            "reason",
            "input transformation reason must be a string",
        )?
        .unwrap_or_default();
        if !reason.is_empty() {
            reasons.push(InputTransformation::from_reason(&reason));
        }
        Ok(true)
    })?;
    Ok(reasons)
}

fn responses_bypass(top: &RawObject) -> Result<RawResponsesBypass, ResponseEventError> {
    if !top.contains_key("input_transformations") {
        return Ok(RawResponsesBypass { cleaned_body: None });
    }
    let mut clean = top.clone();
    clean.remove("input_transformations");
    let body = serde_json::to_vec(&clean)
        .map_err(|_| malformed("response could not be rewritten without diagnostics"))?;
    if body.len() > RESPONSE_EVENT_MAX_BODY_BYTES {
        return Err(too_large("response body exceeds the size limit"));
    }
    Ok(RawResponsesBypass {
        cleaned_body: Some(body),
    })
}

fn decode_messages(
    top: &RawObject,
    parts: &mut PartBuilder,
) -> Result<DecodedFacts, ResponseEventError> {
    if let Some(kind) = opt_string(top, "type", "response type must be a string")? {
        match kind.as_str() {
            "error" => return Err(upstream_failed("upstream returned an error")),
            "" | "message" => {}
            _ if parts.tolerant() => {}
            _ => return Err(unsupported("response type is not supported")),
        }
    }
    parts.check_fields(
        top,
        &[
            "id",
            "type",
            "role",
            "model",
            "content",
            "stop_reason",
            "stop_sequence",
            "usage",
        ],
        "response contains an unsupported field",
    )?;
    let id = opt_string(top, "id", "response id must be a string")?.unwrap_or_default();
    let model = opt_string(top, "model", "response model must be a string")?.unwrap_or_default();
    let role_usable = if parts.tolerant() {
        match opt_string(top, "role", "response role must be a string")? {
            None => true,
            Some(role) if role.is_empty() || role == "assistant" => true,
            Some(_) => {
                parts.skip(MESSAGES_NO_USABLE_ROLE)?;
                false
            }
        }
    } else {
        true
    };
    let raw_content = nonnull(top, "content").ok_or_else(|| malformed("content is required"))?;
    if role_usable {
        decode_messages_content(raw_content, parts)?;
    }
    let reason =
        opt_string(top, "stop_reason", "stop_reason must be a string")?.unwrap_or_default();
    let has_tool_calls = parts
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::ToolCall);
    let finish = if parts.tolerant() {
        messages_finish_tolerant(&reason, has_tool_calls)
    } else {
        messages_finish(&reason)?
    };
    let stop_sequence = opt_string(top, "stop_sequence", "stop_sequence must be a string")?
        .filter(|sequence| !sequence.is_empty());
    Ok(DecodedFacts::new(
        id,
        model,
        finish,
        stop_sequence,
        usage_for(Protocol::AnthropicMessages, top),
    ))
}

fn decode_messages_content(
    raw: &RawValue,
    parts: &mut PartBuilder,
) -> Result<(), ResponseEventError> {
    if let Ok(text) = serde_json::from_str::<String>(raw.get()) {
        parts.push(ResponsePart::text_event(text))?;
        return Ok(());
    }
    visit_array_entries(raw, "content must be a string or an array", |raw_block| {
        let block = raw_object(raw_block, "content block must be an object")?;
        let Some(kind) = opt_string(&block, "type", "content block type must be a string")? else {
            if parts.tolerant() {
                parts.skip(MESSAGES_NO_USABLE_BLOCK)?;
                return Ok(true);
            }
            return Err(malformed("content block type is required"));
        };
        match kind.as_str() {
            "text" => {
                parts.check_fields(
                    &block,
                    &["type", "text"],
                    "text block contains an unsupported field",
                )?;
                let Some(text) = opt_string(&block, "text", "text block text must be a string")?
                else {
                    if parts.tolerant() {
                        parts.skip(MESSAGES_NO_USABLE_BLOCK)?;
                        return Ok(true);
                    }
                    return Err(malformed("text block is required"));
                };
                parts.push(ResponsePart::text_event(text))?;
            }
            "tool_use" => {
                parts.check_fields(
                    &block,
                    &["type", "id", "name", "input"],
                    "tool_use contains an unsupported field",
                )?;
                let id = if parts.tolerant() {
                    opt_string(&block, "id", "tool_use id must be a string")?.unwrap_or_default()
                } else {
                    required_string(&block, "id", "tool_use id is required")?
                };
                let name = if parts.tolerant() {
                    match opt_string(&block, "name", "tool_use name must be a string")? {
                        Some(name) if !name.is_empty() => name,
                        _ => {
                            parts.skip(MESSAGES_NO_USABLE_TOOL)?;
                            return Ok(true);
                        }
                    }
                } else {
                    required_string(&block, "name", "tool_use name is required")?
                };
                let json = if parts.tolerant() {
                    match nonnull(&block, "input") {
                        None => "{}".to_string(),
                        Some(raw_input) => {
                            if !raw_input.get().trim_start().starts_with('{') {
                                return Err(malformed("tool_use input must be an object"));
                            }
                            raw_input.get().to_string()
                        }
                    }
                } else {
                    let raw_input = nonnull(&block, "input")
                        .ok_or_else(|| malformed("tool_use input must be an object"))?;
                    if !raw_input.get().trim_start().starts_with('{') {
                        return Err(malformed("tool_use input must be an object"));
                    }
                    raw_input.get().to_string()
                };
                parts.push(ResponsePart::tool_event(
                    id,
                    name,
                    ResponseArguments::from_object_json(json),
                ))?;
            }
            "thinking" => {
                parts.check_fields(
                    &block,
                    &["type", "thinking", "signature"],
                    "thinking block contains an unsupported field",
                )?;
                let text = opt_string(&block, "thinking", "thinking text must be a string")?
                    .unwrap_or_default();
                let signature =
                    opt_string(&block, "signature", "thinking signature must be a string")?
                        .unwrap_or_default();
                parts.push(ResponsePart {
                    text,
                    signature,
                    origin: Some(Protocol::AnthropicMessages),
                    ..ResponsePart::thinking_event(String::new())
                })?;
            }
            "redacted_thinking" => {
                parts.check_fields(
                    &block,
                    &["type", "data"],
                    "redacted_thinking contains an unsupported field",
                )?;
                let Some(data) =
                    opt_string(&block, "data", "redacted_thinking data must be a string")?
                else {
                    if parts.tolerant() {
                        parts.skip(MESSAGES_NO_USABLE_BLOCK)?;
                        return Ok(true);
                    }
                    return Err(malformed("redacted_thinking data is required"));
                };
                parts.push(ResponsePart {
                    opaque: data,
                    origin: Some(Protocol::AnthropicMessages),
                    ..ResponsePart::thinking_event(String::new())
                })?;
            }
            _ => {
                if parts.tolerant() {
                    if server_messages_block(&kind) {
                        return Err(unsupported(
                            "server-side content blocks cannot be converted",
                        ));
                    }
                    parts.skip(MESSAGES_NO_USABLE_BLOCK)?;
                    return Ok(true);
                }
                return Err(unsupported("response content is not assistant output"));
            }
        }
        Ok(true)
    })
}

fn messages_finish(reason: &str) -> Result<ResponseFinish, ResponseEventError> {
    match reason {
        "end_turn" | "stop_sequence" => Ok(ResponseFinish::Stop),
        "max_tokens" | "model_context_window_exceeded" => Ok(ResponseFinish::Length),
        "tool_use" => Ok(ResponseFinish::ToolCalls),
        "refusal" => Ok(ResponseFinish::Refusal),
        "" => Err(upstream_failed("response has no stop reason")),
        _ => Err(unmapped_finish("stop reason is not recognized")),
    }
}

/// Cross-wire Messages stop mapping. An unknown value defaults to a normal stop,
/// or to tool completion while a runnable tool call remains.
fn messages_finish_tolerant(reason: &str, tool_calls: bool) -> ResponseFinish {
    match reason {
        "end_turn" | "stop_sequence" | "stop" => ResponseFinish::Stop,
        "max_tokens" | "model_context_window_exceeded" | "length" => ResponseFinish::Length,
        "tool_use" | "tool_calls" | "function_call" => ResponseFinish::ToolCalls,
        "refusal" | "content_filter" => ResponseFinish::Refusal,
        _ => {
            if tool_calls {
                ResponseFinish::ToolCalls
            } else {
                ResponseFinish::Stop
            }
        }
    }
}

fn decode_gemini(
    top: &RawObject,
    parts: &mut PartBuilder,
) -> Result<DecodedFacts, ResponseEventError> {
    if has_nonnull(top, "error") {
        return Err(upstream_failed("upstream returned an error"));
    }
    parts.check_fields(
        top,
        &[
            "candidates",
            "promptFeedback",
            "usageMetadata",
            "modelVersion",
            "responseId",
        ],
        "response contains an unsupported field",
    )?;
    let id = opt_string(top, "responseId", "responseId must be a string")?.unwrap_or_default();
    let model =
        opt_string(top, "modelVersion", "modelVersion must be a string")?.unwrap_or_default();
    let candidate = match nonnull(top, "candidates") {
        None => None,
        Some(raw) => single_array_entry(
            raw,
            "candidates must be an array",
            "only a single candidate can be converted",
        )?,
    };
    let finish = if let Some(raw_candidate) = candidate {
        let candidate = raw_object(raw_candidate, "candidate must be an object")?;
        parts.check_fields(
            &candidate,
            &[
                "content",
                "finishReason",
                "index",
                "safetyRatings",
                "citationMetadata",
                "groundingMetadata",
                "finishMessage",
            ],
            "candidate contains an unsupported field",
        )?;
        if !parts.tolerant() {
            if has_nonnull(&candidate, "citationMetadata") {
                return Err(unsupported("response citations cannot be converted"));
            }
            if has_nonnull(&candidate, "groundingMetadata") {
                return Err(unsupported("response grounding cannot be converted"));
            }
        }
        let mut content_usable = true;
        if let Some(raw_content) = nonnull(&candidate, "content") {
            let content = raw_object(raw_content, "candidate content must be an object")?;
            let role = if parts.tolerant() {
                opt_string(&content, "role", "candidate content role must be a string")?
            } else {
                None
            };
            if role
                .as_deref()
                .is_some_and(|role| !role.is_empty() && role != "model")
            {
                parts.skip(GEMINI_NO_USABLE_ROLE)?;
                content_usable = false;
            }
            if content_usable {
                if let Some(raw_parts) = nonnull(&content, "parts") {
                    decode_gemini_parts(raw_parts, parts)?;
                }
            }
        }
        let reason = opt_string(&candidate, "finishReason", "finishReason must be a string")?
            .unwrap_or_default();
        let tool_calls = parts
            .parts
            .iter()
            .any(|part| part.kind == ResponsePartKind::ToolCall);
        if parts.tolerant() {
            gemini_finish_tolerant(&reason, tool_calls)
        } else {
            gemini_finish(&reason, tool_calls)?
        }
    } else {
        let mut blocked = false;
        if let Some(raw_feedback) = nonnull(top, "promptFeedback") {
            let feedback = raw_object(raw_feedback, "promptFeedback must be an object")?;
            parts.check_fields(
                &feedback,
                &["blockReason", "safetyRatings"],
                "promptFeedback contains an unsupported field",
            )?;
            blocked = opt_string(&feedback, "blockReason", "blockReason must be a string")?
                .is_some_and(|reason| !reason.is_empty());
        }
        if blocked {
            ResponseFinish::ContentFilter
        } else {
            gemini_finish("", false)?
        }
    };
    Ok(DecodedFacts::new(
        id,
        model,
        finish,
        None,
        usage_for(Protocol::Gemini, top),
    ))
}

fn decode_gemini_parts(raw: &RawValue, parts: &mut PartBuilder) -> Result<(), ResponseEventError> {
    visit_array_entries(raw, "parts must be an array", |raw_part| {
        decode_gemini_part(raw_part, parts)?;
        Ok(true)
    })
}

fn decode_gemini_part(
    raw_part: &RawValue,
    parts: &mut PartBuilder,
) -> Result<(), ResponseEventError> {
    let part = raw_object(raw_part, "part must be an object")?;
    let signature = opt_string(
        &part,
        "thoughtSignature",
        "thoughtSignature must be a string",
    )?
    .unwrap_or_default();
    let thought = opt_bool(&part, "thought", "thought must be a boolean")?;
    if let Some(raw_text) = nonnull(&part, "text") {
        parts.check_fields(
            &part,
            &["text", "thought", "thoughtSignature"],
            "part contains an unsupported field",
        )?;
        let text: String =
            serde_json::from_str(raw_text.get()).map_err(|_| malformed("text is required"))?;
        if thought == Some(true) {
            parts.push(ResponsePart {
                text,
                signature,
                origin: Some(Protocol::Gemini),
                ..ResponsePart::thinking_event(String::new())
            })?;
        } else {
            parts.push(ResponsePart {
                text,
                signature: signature.clone(),
                origin: (!signature.is_empty()).then_some(Protocol::Gemini),
                ..ResponsePart::text_event(String::new())
            })?;
        }
        return Ok(());
    }
    if let Some(raw_call) = nonnull(&part, "functionCall") {
        parts.check_fields(
            &part,
            &["functionCall", "thoughtSignature"],
            "part contains an unsupported field",
        )?;
        let call = raw_object(raw_call, "functionCall must be an object")?;
        parts.check_fields(
            &call,
            &["id", "name", "args"],
            "functionCall contains an unsupported field",
        )?;
        let id = opt_string(&call, "id", "functionCall id must be a string")?.unwrap_or_default();
        let name = if parts.tolerant() {
            match opt_string(&call, "name", "functionCall name must be a string")? {
                Some(name) if !name.is_empty() => name,
                _ => {
                    parts.skip(GEMINI_NO_USABLE_TOOL)?;
                    return Ok(());
                }
            }
        } else {
            required_string(&call, "name", "functionCall name is required")?
        };
        let json = match nonnull(&call, "args") {
            None => "{}".to_string(),
            Some(raw) => {
                if !raw.get().trim_start().starts_with('{') {
                    return Err(malformed("functionCall args must be an object"));
                }
                raw.get().to_string()
            }
        };
        parts.push(ResponsePart {
            signature: signature.clone(),
            origin: (!signature.is_empty()).then_some(Protocol::Gemini),
            ..ResponsePart::tool_event(id, name, ResponseArguments::from_object_json(json))
        })?;
        return Ok(());
    }
    if parts.tolerant() {
        // A signature without visible text is still the known empty-text part.
        // Known media/server-tool variants and an empty unknown part carry no
        // assistant answer this conversion can express; skip them and keep
        // their usable siblings.
        if !signature.is_empty() {
            parts.push(ResponsePart {
                signature,
                origin: Some(Protocol::Gemini),
                ..ResponsePart::text_event(String::new())
            })?;
        } else {
            parts.skip(GEMINI_NO_USABLE_PART)?;
        }
        return Ok(());
    }
    if has_nonnull(&part, "functionResponse") {
        return Err(unsupported("response content is not assistant output"));
    }
    // The strict Go output boundary rejects known media/server-tool parts
    // instead of retaining them for a same-protocol replay. A part with only
    // thoughtSignature is a visible empty text part; any other shape is
    // unsupported.
    for (key, detail) in [
        (
            "inlineData",
            "inline media is only accepted in user content",
        ),
        (
            "fileData",
            "multimodal or server tool content cannot be converted",
        ),
        (
            "executableCode",
            "multimodal or server tool content cannot be converted",
        ),
        (
            "codeExecutionResult",
            "multimodal or server tool content cannot be converted",
        ),
        (
            "media_resolution",
            "multimodal or server tool content cannot be converted",
        ),
    ] {
        if part.contains_key(key) {
            return Err(unsupported(detail));
        }
    }
    if !signature.is_empty() {
        parts.push(ResponsePart {
            signature,
            origin: Some(Protocol::Gemini),
            ..ResponsePart::text_event(String::new())
        })?;
        return Ok(());
    }
    Err(unsupported("part type is not supported"))
}

fn gemini_finish(reason: &str, tool_calls: bool) -> Result<ResponseFinish, ResponseEventError> {
    match reason {
        "STOP" => Ok(if tool_calls {
            ResponseFinish::ToolCalls
        } else {
            ResponseFinish::Stop
        }),
        "MAX_TOKENS" => Ok(ResponseFinish::Length),
        "SAFETY"
        | "RECITATION"
        | "BLOCKLIST"
        | "PROHIBITED_CONTENT"
        | "SPII"
        | "IMAGE_SAFETY"
        | "IMAGE_PROHIBITED_CONTENT"
        | "IMAGE_RECITATION" => Ok(ResponseFinish::ContentFilter),
        "" => Err(upstream_failed("response has no finish reason")),
        _ => Err(unmapped_finish("finish reason is not recognized")),
    }
}

/// Cross-wire Gemini finish mapping. An unknown value defaults to a normal stop,
/// or to tool completion while a runnable call remains.
fn gemini_finish_tolerant(reason: &str, tool_calls: bool) -> ResponseFinish {
    match reason {
        "MAX_TOKENS" => ResponseFinish::Length,
        "SAFETY"
        | "RECITATION"
        | "BLOCKLIST"
        | "PROHIBITED_CONTENT"
        | "SPII"
        | "IMAGE_SAFETY"
        | "IMAGE_PROHIBITED_CONTENT"
        | "IMAGE_RECITATION" => ResponseFinish::ContentFilter,
        _ => {
            if tool_calls {
                ResponseFinish::ToolCalls
            } else {
                ResponseFinish::Stop
            }
        }
    }
}

fn decode_ollama(
    top: &RawObject,
    parts: &mut PartBuilder,
) -> Result<DecodedFacts, ResponseEventError> {
    if has_nonnull(top, "error") {
        return Err(upstream_failed("upstream returned an error"));
    }
    parts.check_fields(
        top,
        &[
            "model",
            "created_at",
            "message",
            "done",
            "done_reason",
            "total_duration",
            "load_duration",
            "prompt_eval_count",
            "prompt_eval_duration",
            "eval_count",
            "eval_duration",
        ],
        "response contains an unsupported field",
    )?;
    let done = opt_bool(top, "done", "done must be a boolean")?.unwrap_or(false);
    if !done {
        return Err(upstream_failed("response is not complete"));
    }
    let model = opt_string(top, "model", "response model must be a string")?.unwrap_or_default();
    if let Some(raw_message) = nonnull(top, "message") {
        let message = raw_object(raw_message, "response message must be an object")?;
        parts.check_fields(
            &message,
            &["role", "content", "thinking", "tool_calls"],
            "response message contains an unsupported field",
        )?;
        let role_usable = if parts.tolerant() {
            match opt_string(&message, "role", "message role must be a string")? {
                None => true,
                Some(role) if role.is_empty() || role == "assistant" => true,
                Some(_) => {
                    parts.skip(OLLAMA_NO_USABLE_ROLE)?;
                    false
                }
            }
        } else {
            true
        };
        if role_usable {
            let thinking = opt_string(&message, "thinking", "thinking must be a string")?;
            if let Some(text) = thinking.filter(|text| !text.is_empty()) {
                parts.push(ResponsePart::thinking_event(text))?;
            }
            let content = opt_string(&message, "content", "content must be a string")?;
            if let Some(text) = content.filter(|text| !text.is_empty()) {
                parts.push(ResponsePart::text_event(text))?;
            }
            if let Some(raw_calls) = nonnull(&message, "tool_calls") {
                decode_ollama_calls(raw_calls, parts)?;
            }
        }
    }
    let reason =
        opt_string(top, "done_reason", "done_reason must be a string")?.unwrap_or_default();
    let tool_calls = parts
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::ToolCall);
    let finish = if parts.tolerant() {
        match reason.as_str() {
            "length" | "max_tokens" => ResponseFinish::Length,
            "stop" | "end_turn" | "stop_sequence" | "tool_calls" | "tool_use" | "" => {
                if tool_calls {
                    ResponseFinish::ToolCalls
                } else {
                    ResponseFinish::Stop
                }
            }
            _ => {
                if tool_calls {
                    ResponseFinish::ToolCalls
                } else {
                    ResponseFinish::Stop
                }
            }
        }
    } else {
        match reason.as_str() {
            "stop" | "" => {
                if tool_calls {
                    ResponseFinish::ToolCalls
                } else {
                    ResponseFinish::Stop
                }
            }
            "length" => ResponseFinish::Length,
            _ => return Err(unmapped_finish("done reason is not recognized")),
        }
    };
    Ok(DecodedFacts::new(
        String::new(),
        model,
        finish,
        None,
        usage_for(Protocol::Ollama, top),
    ))
}

fn decode_ollama_calls(raw: &RawValue, parts: &mut PartBuilder) -> Result<(), ResponseEventError> {
    visit_array_entries(raw, "tool_calls must be an array", |raw_call| {
        let call = raw_object(raw_call, "tool call must be an object")?;
        parts.check_fields(
            &call,
            &["id", "type", "function"],
            "tool call contains an unsupported field",
        )?;
        // Go treats an empty optional type as absent.
        let kind = opt_string(&call, "type", "tool call type must be a string")?;
        if kind
            .as_deref()
            .is_some_and(|kind| !kind.is_empty() && kind != "function")
        {
            if parts.tolerant() {
                parts.skip(OLLAMA_NO_USABLE_TOOL_TYPE)?;
                return Ok(true);
            }
            return Err(unsupported("only function tool calls can be converted"));
        }
        let id = opt_string(&call, "id", "tool call id must be a string")?.unwrap_or_default();
        let Some(raw_function) = nonnull(&call, "function") else {
            if parts.tolerant() {
                parts.skip(OLLAMA_NO_USABLE_TOOL_NAME)?;
                return Ok(true);
            }
            return Err(malformed("tool call function is required"));
        };
        let function = raw_object(raw_function, "tool call function must be an object")?;
        parts.check_fields(
            &function,
            &["name", "arguments"],
            "tool call function contains an unsupported field",
        )?;
        let name = if parts.tolerant() {
            match opt_string(&function, "name", "tool call name must be a string")? {
                Some(name) if !name.is_empty() => name,
                _ => {
                    parts.skip(OLLAMA_NO_USABLE_TOOL_NAME)?;
                    return Ok(true);
                }
            }
        } else {
            required_string(&function, "name", "tool call name is required")?
        };
        let arguments = match nonnull(&function, "arguments") {
            // Go stores the empty object for an absent or null arguments
            // member, so a string-argument target receives `{}` rather than
            // an empty string.
            None => ResponseArguments::from_text_with_empty_object(""),
            Some(raw) => {
                let text = raw.get().trim_start();
                if text.starts_with('{') {
                    ResponseArguments::from_object_json(raw.get().to_string())
                } else if text.starts_with('"') {
                    let value: String = serde_json::from_str(raw.get())
                        .map_err(|_| malformed("tool call arguments must be a string"))?;
                    let arguments = ResponseArguments::from_text_with_empty_object(value);
                    if arguments.object_json().is_err() {
                        return Err(malformed("tool call arguments must be one JSON object"));
                    }
                    arguments
                } else {
                    return Err(malformed("tool call arguments must be an object"));
                }
            }
        };
        parts.push(ResponsePart::tool_event(id, name, arguments))?;
        Ok(true)
    })
}

fn empty_or_null_array(raw: &RawValue) -> bool {
    if is_null(raw) {
        return true;
    }
    let mut empty = true;
    let parsed = visit_array_entries(raw, "array", |_| {
        empty = false;
        Ok(false)
    });
    parsed.is_ok() && empty
}

// ---------------------------------------------------------------------------
// Encoding
// ---------------------------------------------------------------------------

/// One bounded JSON response writer. Every append checks the fixed output
/// bound before it reserves or copies bytes, so a caller-supplied seed, id or
/// argument payload cannot make the encoder materialize a larger value first.
struct ResponseWriter {
    bytes: Vec<u8>,
}

impl ResponseWriter {
    fn new() -> Self {
        Self { bytes: Vec::new() }
    }

    fn check(&self, additional: usize) -> Result<(), ResponseEventError> {
        let total = self
            .bytes
            .len()
            .checked_add(additional)
            .ok_or_else(|| too_large("encoded response exceeds the size limit"))?;
        if total > RESPONSE_EVENT_MAX_ENCODED_BYTES {
            return Err(too_large("encoded response exceeds the size limit"));
        }
        Ok(())
    }

    fn push(&mut self, byte: u8) -> Result<(), ResponseEventError> {
        self.check(1)?;
        self.bytes.push(byte);
        Ok(())
    }

    fn extend(&mut self, bytes: &[u8]) -> Result<(), ResponseEventError> {
        self.check(bytes.len())?;
        self.bytes.extend_from_slice(bytes);
        Ok(())
    }

    fn push_string(&mut self, value: &str) -> Result<(), ResponseEventError> {
        self.push_joined_string([value], "")
    }

    /// Write one JSON string from fragments without retaining a joined copy.
    /// JSON escaping is character-local, so fragmenting the source preserves
    /// the exact bytes of the joined value, including the empty string.
    fn push_joined_string<'a>(
        &mut self,
        fragments: impl IntoIterator<Item = &'a str>,
        separator: &str,
    ) -> Result<(), ResponseEventError> {
        self.push(b'"')?;
        {
            let mut serializer = serde_json::Serializer::with_formatter(
                BoundedSink {
                    bytes: &mut self.bytes,
                },
                FragmentFormatter,
            );
            let mut first = true;
            for fragment in fragments {
                if !first {
                    serde::Serializer::serialize_str(&mut serializer, separator)
                        .map_err(|_| too_large("encoded response exceeds the size limit"))?;
                }
                first = false;
                serde::Serializer::serialize_str(&mut serializer, fragment)
                    .map_err(|_| too_large("encoded response exceeds the size limit"))?;
            }
        }
        self.push(b'"')
    }

    fn push_field(&mut self, key: &str, value: &str) -> Result<(), ResponseEventError> {
        self.push_string(key)?;
        self.push(b':')?;
        self.push_string(value)
    }

    fn push_raw(&mut self, raw: &str) -> Result<(), ResponseEventError> {
        // A borrowed RawValue validates the bytes without copying them into an
        // owned box only to write the same bytes back out.
        if serde_json::from_str::<&RawValue>(raw).is_err() {
            return Err(malformed("response event carries invalid JSON"));
        }
        self.extend(raw.as_bytes())
    }

    /// Write one validated JSON object exactly as Go's `encoding/json` writes
    /// a `json.RawMessage` with HTML escaping disabled: insignificant ASCII
    /// whitespace outside strings is removed, while every string byte and
    /// number lexeme is retained. Object-member targets receive tool
    /// arguments this way, so a source's spaces are not preserved by Go's
    /// final wire and must not be preserved here either.
    fn push_compact_object(&mut self, raw: &str) -> Result<(), ResponseEventError> {
        if serde_json::from_str::<&RawValue>(raw).is_err() || !raw.trim_start().starts_with('{') {
            return Err(malformed("tool call arguments must be one JSON object"));
        }
        let bytes = raw.as_bytes();
        let mut in_string = false;
        let mut escaped = false;
        let mut start = 0;
        for (index, &byte) in bytes.iter().enumerate() {
            if in_string {
                if escaped {
                    escaped = false;
                } else if byte == b'\\' {
                    escaped = true;
                } else if byte == b'"' {
                    in_string = false;
                }
            } else if byte == b'"' {
                in_string = true;
            } else if matches!(byte, b' ' | b'\t' | b'\n' | b'\r') {
                self.extend(&bytes[start..index])?;
                start = index + 1;
            }
        }
        self.extend(&bytes[start..])
    }

    fn raw_number(&mut self, number: u64) -> Result<(), ResponseEventError> {
        let text = number.to_string();
        self.extend(text.as_bytes())
    }

    fn raw_i64(&mut self, number: i64) -> Result<(), ResponseEventError> {
        let text = number.to_string();
        self.extend(text.as_bytes())
    }

    fn raw_null(&mut self) -> Result<(), ResponseEventError> {
        self.extend(b"null")
    }

    fn into_bytes(self) -> Vec<u8> {
        self.bytes
    }
}

struct BoundedSink<'a> {
    bytes: &'a mut Vec<u8>,
}

impl std::io::Write for BoundedSink<'_> {
    fn write(&mut self, buffer: &[u8]) -> std::io::Result<usize> {
        let total = self
            .bytes
            .len()
            .checked_add(buffer.len())
            .ok_or_else(|| std::io::Error::other("encoded response exceeds the size limit"))?;
        if total > RESPONSE_EVENT_MAX_ENCODED_BYTES {
            return Err(std::io::Error::other(
                "encoded response exceeds the size limit",
            ));
        }
        self.bytes.extend_from_slice(buffer);
        Ok(buffer.len())
    }

    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

/// Emit JSON string fragments without the surrounding quote characters.
struct FragmentFormatter;

impl serde_json::ser::Formatter for FragmentFormatter {
    fn begin_string<W>(&mut self, _writer: &mut W) -> std::io::Result<()>
    where
        W: ?Sized + std::io::Write,
    {
        Ok(())
    }

    fn end_string<W>(&mut self, _writer: &mut W) -> std::io::Result<()>
    where
        W: ?Sized + std::io::Write,
    {
        Ok(())
    }

    /// Go's `encoding/json` always escapes U+2028 and U+2029, even with
    /// `SetEscapeHTML(false)`. serde writes them as raw UTF-8, so a response
    /// text or signature containing either code point would not keep Go's
    /// exact wire lexeme.
    fn write_string_fragment<W>(&mut self, writer: &mut W, fragment: &str) -> std::io::Result<()>
    where
        W: ?Sized + std::io::Write,
    {
        // U+2028 and U+2029 are the three-byte UTF-8 sequences E2 80 A8 and
        // E2 80 A9. A byte scan keeps ordinary text on one contiguous write.
        let bytes = fragment.as_bytes();
        let mut start = 0;
        let mut index = 0;
        while index + 2 < bytes.len() {
            if bytes[index] == 0xe2 && bytes[index + 1] == 0x80 {
                let escaped = match bytes[index + 2] {
                    0xa8 => &b"\\u2028"[..],
                    0xa9 => &b"\\u2029"[..],
                    _ => {
                        index += 1;
                        continue;
                    }
                };
                std::io::Write::write_all(writer, &bytes[start..index])?;
                std::io::Write::write_all(writer, escaped)?;
                index += 3;
                start = index;
                continue;
            }
            index += 1;
        }
        std::io::Write::write_all(writer, &bytes[start..])
    }
}

fn chat_finish_reason(finish: ResponseFinish) -> &'static str {
    match finish {
        ResponseFinish::Length => "length",
        ResponseFinish::ToolCalls => "tool_calls",
        ResponseFinish::ContentFilter | ResponseFinish::Refusal => "content_filter",
        ResponseFinish::Stop => "stop",
    }
}

/// Deterministic 24-hex-digit suffix in the same shape as Go's `newID` values.
/// Generated identities never reuse a source identity: Go always creates a
/// target identity when it generates one, and this keeps every fixture and
/// differential replay reproducible without a random source.
fn generated_id_bytes(seed: u64, index: u64) -> [u8; 12] {
    let mut state = seed ^ index.wrapping_add(1).wrapping_mul(0x9e37_79b9_7f4a_7c15);
    let first = splitmix64(&mut state);
    let second = splitmix64(&mut state);
    let mut bytes = [0u8; 12];
    bytes[..8].copy_from_slice(&first.to_le_bytes());
    bytes[8..].copy_from_slice(&second.to_le_bytes()[..4]);
    bytes
}

fn splitmix64(state: &mut u64) -> u64 {
    *state = state.wrapping_add(0x9e37_79b9_7f4a_7c15);
    let mut value = *state;
    value = (value ^ (value >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
    value = (value ^ (value >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
    value ^ (value >> 31)
}

fn hex_digit(value: u8) -> u8 {
    if value < 10 {
        b'0' + value
    } else {
        b'a' + value - 10
    }
}

/// One response's generated-identity sequence. Each identity has a distinct
/// 24-hex-digit suffix; `id_seed` only changes the deterministic values.
struct GeneratedIds {
    seed: u64,
    next: u64,
}

impl GeneratedIds {
    fn new(context: &ResponseEncodeContext) -> Self {
        let mut seed = 0xcbf2_9ce4_8422_2325u64;
        for byte in context.id_seed.bytes() {
            seed ^= u64::from(byte);
            seed = seed.wrapping_mul(0x100_0000_01b3);
        }
        Self { seed, next: 0 }
    }

    fn next_string(&mut self, prefix: &str) -> String {
        let index = self.next;
        self.next = self.next.saturating_add(1);
        let mut id = String::with_capacity(prefix.len() + 24);
        id.push_str(prefix);
        for byte in generated_id_bytes(self.seed, index) {
            id.push(char::from(hex_digit(byte >> 4)));
            id.push(char::from(hex_digit(byte & 0x0f)));
        }
        id
    }

    fn write(&mut self, out: &mut ResponseWriter, prefix: &str) -> Result<(), ResponseEventError> {
        let value = self.next_string(prefix);
        out.push_string(&value)
    }
}

/// Write an envelope identity. A caller-supplied identity is exact; otherwise
/// the target's Go-shaped identity is generated even when the source carried
/// one.
fn write_envelope_id(
    out: &mut ResponseWriter,
    context: &ResponseEncodeContext,
    generated: &mut GeneratedIds,
    prefix: &str,
) -> Result<(), ResponseEventError> {
    if context.response_id.is_empty() {
        generated.write(out, prefix)
    } else {
        out.push_string(&context.response_id)
    }
}

fn encode_chat(
    events: &ResponseEvents,
    context: &ResponseEncodeContext,
) -> Result<Vec<u8>, ResponseEventError> {
    if events
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::GeminiOpaque)
    {
        return Err(unrepresentable(
            "opaque Gemini parts cannot be represented outside Gemini",
        ));
    }
    let has_text = events
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::Text);
    let has_thinking = events
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::Thinking && !part.text.is_empty());
    let has_calls = events
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::ToolCall);
    let has_images = events
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::Image && !part.text.is_empty());
    let mut out = ResponseWriter::new();
    out.push(b'{')?;
    out.extend(br#""id":"#)?;
    let mut generated = GeneratedIds::new(context);
    write_envelope_id(&mut out, context, &mut generated, "chatcmpl-")?;
    out.extend(br#","object":"chat.completion","created":"#)?;
    out.raw_i64(context.created_unix)?;
    out.push(b',')?;
    out.push_field("model", &events.facts.model)?;
    out.extend(br#","choices":[{"index":0,"message":{"role":"assistant","#)?;
    out.extend(br#""content":"#)?;
    if has_text || !has_calls {
        out.push_joined_string(
            events
                .parts
                .iter()
                .filter(|part| part.kind == ResponsePartKind::Text)
                .map(|part| part.text.as_str()),
            "",
        )?;
    } else {
        out.raw_null()?;
    }
    if has_thinking {
        out.extend(br#","reasoning_content":"#)?;
        out.push_joined_string(
            events
                .parts
                .iter()
                .filter(|part| part.kind == ResponsePartKind::Thinking && !part.text.is_empty())
                .map(|part| part.text.as_str()),
            "\n\n",
        )?;
    }
    if has_calls {
        out.extend(br#","tool_calls":["#)?;
        let mut ids = tool_ids(events, context);
        let mut first = true;
        for call in events
            .parts
            .iter()
            .filter(|part| part.kind == ResponsePartKind::ToolCall)
        {
            if !first {
                out.push(b',')?;
            }
            first = false;
            out.extend(br#"{"id":"#)?;
            ids.write(&call.id, &mut out)?;
            out.extend(br#","type":"function","function":{"name":"#)?;
            out.push_string(&call.name)?;
            out.extend(br#","arguments":"#)?;
            out.push_string(call.arguments.wire_text())?;
            out.extend(b"}}")?;
        }
        out.push(b']')?;
    }
    if has_images {
        out.extend(br#","images":["#)?;
        let mut first = true;
        for image in events
            .parts
            .iter()
            .filter(|part| part.kind == ResponsePartKind::Image && !part.text.is_empty())
        {
            if !first {
                out.push(b',')?;
            }
            first = false;
            out.extend(br#"{"type":"image_url","image_url":{"url":"data:"#)?;
            out.push_string(&image.name)?;
            out.extend(br#";base64,"#)?;
            out.push_string(&image.text)?;
            out.extend(br#""}}"#)?;
        }
        out.push(b']')?;
    }
    out.extend(br#"},"finish_reason":"#)?;
    out.push_string(chat_finish_reason(events.facts.finish))?;
    out.extend(br#","logprobs":null}]"#)?;
    if events.facts.usage.is_known() {
        out.extend(br#","usage":{"#)?;
        write_chat_usage(&mut out, events.facts.usage)?;
        out.push(b'}')?;
    }
    out.push(b'}')?;
    Ok(out.into_bytes())
}

fn write_chat_usage(
    out: &mut ResponseWriter,
    usage: ResponseUsage,
) -> Result<(), ResponseEventError> {
    let mut first = true;
    let field =
        |out: &mut ResponseWriter, key: &str, first: &mut bool| -> Result<(), ResponseEventError> {
            if !*first {
                out.push(b',')?;
            }
            *first = false;
            out.push_string(key)?;
            out.push(b':')
        };
    if let Some(input) = usage.input {
        field(out, "prompt_tokens", &mut first)?;
        out.raw_number(input)?;
    }
    if let Some(output) = usage.output {
        field(out, "completion_tokens", &mut first)?;
        out.raw_number(output)?;
    }
    if let (Some(input), Some(output)) = (usage.input, usage.output) {
        if let Some(total) = add_tokens(input, output) {
            field(out, "total_tokens", &mut first)?;
            out.raw_number(total)?;
        }
    }
    if let Some(cached) = usage.cached {
        field(out, "prompt_tokens_details", &mut first)?;
        out.extend(br#"{"cached_tokens":"#)?;
        out.raw_number(cached)?;
        out.push(b'}')?;
    }
    if let Some(reasoning) = usage.reasoning {
        field(out, "completion_tokens_details", &mut first)?;
        out.extend(br#"{"reasoning_tokens":"#)?;
        out.raw_number(reasoning)?;
        out.push(b'}')?;
    }
    Ok(())
}

fn tool_ids<'a>(events: &'a ResponseEvents, context: &'a ResponseEncodeContext) -> ToolIds<'a> {
    ToolIds {
        used: events
            .parts
            .iter()
            .filter(|part| part.kind == ResponsePartKind::ToolCall)
            .filter(|part| !part.id.is_empty())
            .map(|part| part.id.as_str())
            .collect(),
        generated: GeneratedIds::new(context),
    }
}

struct ToolIds<'a> {
    used: HashSet<&'a str>,
    generated: GeneratedIds,
}

impl ToolIds<'_> {
    /// Write a tool identity. A missing source identity is generated in the
    /// Go target shape (`call_` plus 24 hex digits); a present one is exact.
    fn write(&mut self, id: &str, out: &mut ResponseWriter) -> Result<(), ResponseEventError> {
        if !id.is_empty() {
            return out.push_string(id);
        }
        let generated = self.next_generated();
        out.push_string(&generated)
    }

    fn next_generated(&mut self) -> String {
        loop {
            let value = self.generated.next_string("call_");
            if !self.used.contains(value.as_str()) {
                return value;
            }
        }
    }
}

fn write_anthropic_tool_id(
    ids: &mut ToolIds<'_>,
    id: &str,
    out: &mut ResponseWriter,
) -> Result<(), ResponseEventError> {
    if id.is_empty() {
        let generated = ids.next_generated();
        return write_anthropic_tool_id_text(out, &generated);
    }
    write_anthropic_tool_id_text(out, id)
}

fn write_anthropic_tool_id_text(
    out: &mut ResponseWriter,
    id: &str,
) -> Result<(), ResponseEventError> {
    if id.bytes().all(anthropic_id_byte_is_valid) {
        return out.push_string(id);
    }
    out.push(b'"')?;
    for byte in id.bytes() {
        out.push(anthropic_id_byte(byte))?;
    }
    out.push(b'"')
}

fn anthropic_id_byte(byte: u8) -> u8 {
    if anthropic_id_byte_is_valid(byte) {
        byte
    } else {
        b'_'
    }
}

fn anthropic_id_byte_is_valid(byte: u8) -> bool {
    byte == b'_' || byte == b'-' || byte.is_ascii_alphanumeric()
}

fn encode_responses(
    events: &ResponseEvents,
    context: &ResponseEncodeContext,
    tool_names: &ToolNameMap,
    losses: &mut ResponseLosses,
) -> Result<Vec<u8>, ResponseEventError> {
    let mut ids = tool_ids(events, context);
    let mut generated = GeneratedIds::new(context);
    let mut out = ResponseWriter::new();
    out.extend(br#"{"id":"#)?;
    write_envelope_id(&mut out, context, &mut generated, "resp_")?;
    out.extend(br#","object":"response","created_at":"#)?;
    out.raw_i64(context.created_unix)?;
    out.extend(br#","status":"#)?;
    let (status, reason) = match events.facts.finish {
        ResponseFinish::Length => ("incomplete", Some("max_output_tokens")),
        ResponseFinish::ContentFilter => ("incomplete", Some("content_filter")),
        ResponseFinish::Stop | ResponseFinish::ToolCalls | ResponseFinish::Refusal => {
            ("completed", None)
        }
    };
    out.push_string(status)?;
    out.extend(br#","model":"#)?;
    out.push_string(&events.facts.model)?;
    out.extend(br#","output":["#)?;
    let mut text: Vec<&ResponsePart> = Vec::new();
    let mut first_output = true;
    let mut image_notice = false;
    for part in &events.parts {
        match part.kind {
            ResponsePartKind::Text => {
                if !text.is_empty() && !responses_message_continues(text[0], part) {
                    write_responses_message(
                        &mut out,
                        &mut text,
                        &mut generated,
                        &mut first_output,
                        events.facts.finish,
                    )?;
                }
                text.push(part);
            }
            ResponsePartKind::Thinking => {
                write_responses_message(
                    &mut out,
                    &mut text,
                    &mut generated,
                    &mut first_output,
                    events.facts.finish,
                )?;
                write_responses_reasoning_item(
                    &mut out,
                    part,
                    &mut generated,
                    &mut first_output,
                    events,
                    losses,
                )?;
            }
            ResponsePartKind::ToolCall => {
                write_responses_message(
                    &mut out,
                    &mut text,
                    &mut generated,
                    &mut first_output,
                    events.facts.finish,
                )?;
                if !first_output {
                    out.push(b',')?;
                }
                first_output = false;
                // A Chat function call that exposed a request custom tool is
                // returned as the original custom item. The Chat arguments are
                // the fixed `{"input": "..."}` wrapper; any other shape follows
                // the ordinary malformed-tool-argument failure.
                let custom = if part.namespace.is_none() {
                    tool_names.restore_custom(&part.name)
                } else {
                    None
                };
                if let Some((namespace, name)) = custom {
                    let input = custom_tool_input(&part.arguments)?;
                    out.extend(br#"{"type":"custom_tool_call","id":"#)?;
                    generated.write(&mut out, "ctc_")?;
                    out.extend(br#","call_id":"#)?;
                    ids.write(&part.id, &mut out)?;
                    out.extend(br#","name":"#)?;
                    out.push_string(name)?;
                    if !namespace.is_empty() {
                        out.extend(br#","namespace":"#)?;
                        out.push_string(namespace)?;
                    }
                    out.extend(br#","input":"#)?;
                    out.push_string(&input)?;
                    out.extend(br#","status":"completed"}"#)?;
                    continue;
                }
                out.extend(br#"{"type":"function_call","id":"#)?;
                generated.write(&mut out, "fc_")?;
                out.extend(br#","call_id":"#)?;
                ids.write(&part.id, &mut out)?;
                // A native Responses namespace came with the source item and
                // wins over the attempt map. Otherwise a flattened alias is
                // restored from the selected attempt, and an ordinary or
                // unknown name stays unchanged.
                if let Some(namespace) = &part.namespace {
                    out.extend(br#","name":"#)?;
                    out.push_string(&part.name)?;
                    out.extend(br#","namespace":"#)?;
                    out.push_string(namespace)?;
                } else if let Some((namespace, name)) = tool_names.restore(&part.name) {
                    out.extend(br#","name":"#)?;
                    out.push_string(name)?;
                    if !namespace.is_empty() {
                        out.extend(br#","namespace":"#)?;
                        out.push_string(namespace)?;
                    }
                } else {
                    out.extend(br#","name":"#)?;
                    out.push_string(&part.name)?;
                }
                out.extend(br#","arguments":"#)?;
                out.push_string(part.arguments.wire_text())?;
                out.extend(br#","status":"completed"}"#)?;
            }
            ResponsePartKind::Image => {
                write_responses_message(
                    &mut out,
                    &mut text,
                    &mut generated,
                    &mut first_output,
                    events.facts.finish,
                )?;
                if !part.text.is_empty() {
                    if !first_output {
                        out.push(b',')?;
                    }
                    first_output = false;
                    out.extend(br#"{"type":"image_generation_call","id":"#)?;
                    generated.write(&mut out, "ig_")?;
                    out.extend(br#","status":"completed","result":"#)?;
                    out.push_string(&part.text)?;
                    out.push(b'}')?;
                } else if !image_notice {
                    // A URL source and the empty-source fixed notice both take
                    // this branch: neither the source URL nor an unsupported
                    // payload may reach the Responses wire.
                    image_notice = true;
                    if !first_output {
                        out.push(b',')?;
                    }
                    first_output = false;
                    write_responses_notice(&mut out, &mut generated)?;
                }
            }
            ResponsePartKind::GeminiOpaque => {
                return Err(unrepresentable(
                    "opaque Gemini parts cannot be represented outside Gemini",
                ))
            }
        }
    }
    write_responses_message(
        &mut out,
        &mut text,
        &mut generated,
        &mut first_output,
        events.facts.finish,
    )?;
    out.extend(br#"],"#)?;
    if events.facts.usage.is_known() {
        out.extend(br#""usage":"#)?;
        out.push(b'{')?;
        write_responses_usage(&mut out, events.facts.usage)?;
        out.push(b'}')?;
        out.push(b',')?;
    }
    out.extend(br#""incomplete_details":"#)?;
    match reason {
        Some(reason) => {
            out.extend(br#"{"reason":"#)?;
            out.push_string(reason)?;
            out.push(b'}')?;
        }
        None => out.raw_null()?,
    }
    out.extend(br#","error":null}"#)?;
    Ok(out.into_bytes())
}

/// Adjacent text parts continue one Responses message only when both the
/// source item identity and the phase agree. Different item IDs stay separate
/// even when a rewrite left the same phase, so a source message boundary is
/// never merged away.
fn responses_message_continues(current: &ResponsePart, next: &ResponsePart) -> bool {
    current.id == next.id
        && current.phase.present == next.phase.present
        && current.phase.null == next.phase.null
        && current.phase.value == next.phase.value
}

/// Write the one fixed notice used when Responses cannot return the source
/// image, either because the target is another wire, because the source was
/// an HTTPS/http reference that must not be fetched or forwarded, or because
/// its inline format is unsupported.
fn write_responses_notice(
    out: &mut ResponseWriter,
    generated: &mut GeneratedIds,
) -> Result<(), ResponseEventError> {
    out.extend(br#"{"type":"message","id":"#)?;
    generated.write(out, "msg_")?;
    out.extend(
        br#","status":"completed","role":"assistant","content":[{"type":"output_text","text":"#,
    )?;
    out.push_string(OUTPUT_IMAGE_NOTICE)?;
    out.extend(br#","annotations":[]}]}"#)?;
    Ok(())
}

fn write_responses_message(
    out: &mut ResponseWriter,
    text: &mut Vec<&ResponsePart>,
    generated: &mut GeneratedIds,
    first_output: &mut bool,
    finish: ResponseFinish,
) -> Result<(), ResponseEventError> {
    if text.is_empty() {
        return Ok(());
    }
    if !*first_output {
        out.push(b',')?;
    }
    *first_output = false;
    out.extend(br#"{"type":"message","id":"#)?;
    generated.write(out, "msg_")?;
    out.extend(br#","status":"completed","role":"assistant""#)?;
    if text[0].phase.present {
        out.extend(br#","phase":"#)?;
        if text[0].phase.null {
            out.raw_null()?;
        } else {
            out.push_string(&text[0].phase.value)?;
        }
    }
    out.extend(br#","content":["#)?;
    for (index, part) in text.iter().enumerate() {
        if index > 0 {
            out.push(b',')?;
        }
        if finish == ResponseFinish::Refusal {
            out.extend(br#"{"type":"refusal","refusal":"#)?;
            out.push_string(&part.text)?;
            out.push(b'}')?;
        } else {
            out.extend(br#"{"type":"output_text","text":"#)?;
            out.push_string(&part.text)?;
            out.extend(br#","annotations":[]}"#)?;
        }
    }
    out.extend(b"]}")?;
    text.clear();
    Ok(())
}

fn write_responses_reasoning_item(
    out: &mut ResponseWriter,
    part: &ResponsePart,
    generated: &mut GeneratedIds,
    first_output: &mut bool,
    events: &ResponseEvents,
    losses: &mut ResponseLosses,
) -> Result<(), ResponseEventError> {
    if !part.signature.is_empty() {
        return Err(unsupported(
            "thinking signatures cannot be represented in Responses",
        ));
    }
    if !part.opaque.is_empty() {
        if part.origin != Some(Protocol::OpenAiResponses) {
            return Err(unsupported("sealed reasoning cannot be converted"));
        }
    } else if part.origin != Some(Protocol::OpenAiResponses) {
        if !part.text.is_empty() {
            if omittable_plain_chat_reasoning(events, part) {
                losses.add(ResponseLoss::ChatReasoningContent, 1);
                return Ok(());
            }
            return Err(unrepresentable(
                "thinking cannot be represented in Responses",
            ));
        }
        return Ok(());
    }
    if part.text.is_empty() && part.opaque.is_empty() {
        return Ok(());
    }
    if !*first_output {
        out.push(b',')?;
    }
    *first_output = false;
    out.extend(br#"{"type":"reasoning","id":"#)?;
    if part.id.is_empty() {
        generated.write(out, "rs_")?;
    } else {
        out.push_string(&part.id)?;
    }
    out.extend(br#","summary":["#)?;
    if !part.text.is_empty() {
        out.extend(br#"{"type":"summary_text","text":"#)?;
        out.push_string(&part.text)?;
        out.push(b'}')?;
    }
    out.extend(b"]")?;
    if !part.opaque.is_empty() {
        out.extend(br#","encrypted_content":"#)?;
        out.push_string(&part.opaque)?;
    }
    out.push(b'}')?;
    Ok(())
}

fn write_responses_usage(
    out: &mut ResponseWriter,
    usage: ResponseUsage,
) -> Result<(), ResponseEventError> {
    let mut first = true;
    let field =
        |out: &mut ResponseWriter, key: &str, first: &mut bool| -> Result<(), ResponseEventError> {
            if !*first {
                out.push(b',')?;
            }
            *first = false;
            out.push_string(key)?;
            out.push(b':')
        };
    if let Some(input) = usage.input {
        field(out, "input_tokens", &mut first)?;
        out.raw_number(input)?;
    }
    if let Some(cached) = usage.cached {
        field(out, "input_tokens_details", &mut first)?;
        out.extend(br#"{"cached_tokens":"#)?;
        out.raw_number(cached)?;
        out.push(b'}')?;
    }
    if let Some(output) = usage.output {
        field(out, "output_tokens", &mut first)?;
        out.raw_number(output)?;
    }
    if let Some(reasoning) = usage.reasoning {
        field(out, "output_tokens_details", &mut first)?;
        out.extend(br#"{"reasoning_tokens":"#)?;
        out.raw_number(reasoning)?;
        out.push(b'}')?;
    }
    if let (Some(input), Some(output)) = (usage.input, usage.output) {
        if let Some(total) = add_tokens(input, output) {
            field(out, "total_tokens", &mut first)?;
            out.raw_number(total)?;
        }
    }
    Ok(())
}

fn encode_messages(
    events: &ResponseEvents,
    context: &ResponseEncodeContext,
    tool_names: &ToolNameMap,
    losses: &mut ResponseLosses,
) -> Result<Vec<u8>, ResponseEventError> {
    let mut ids = tool_ids(events, context);
    let mut generated = GeneratedIds::new(context);
    let mut out = ResponseWriter::new();
    out.extend(br#"{"id":"#)?;
    write_envelope_id(&mut out, context, &mut generated, "msg_")?;
    out.extend(br#","type":"message","role":"assistant","model":"#)?;
    out.push_string(&events.facts.model)?;
    out.extend(br#","content":["#)?;
    let mut first = true;
    let mut image_notice = false;
    for part in &events.parts {
        if part.kind == ResponsePartKind::Image {
            if image_notice {
                continue;
            }
            image_notice = true;
            if !first {
                out.push(b',')?;
            }
            first = false;
            out.extend(br#"{"type":"text","text":"#)?;
            out.push_string(OUTPUT_IMAGE_NOTICE)?;
            out.push(b'}')?;
            continue;
        }
        if !messages_part_emits(events, part, losses)? {
            continue;
        }
        if !first {
            out.push(b',')?;
        }
        first = false;
        match part.kind {
            ResponsePartKind::Text => {
                out.extend(br#"{"type":"text","text":"#)?;
                out.push_string(&part.text)?;
                out.push(b'}')?;
            }
            ResponsePartKind::Thinking => {
                if !part.opaque.is_empty() {
                    out.extend(br#"{"type":"redacted_thinking","data":"#)?;
                    out.push_string(&part.opaque)?;
                    out.push(b'}')?;
                } else {
                    out.extend(br#"{"type":"thinking","thinking":"#)?;
                    out.push_string(&part.text)?;
                    out.extend(br#","signature":"#)?;
                    out.push_string(&part.signature)?;
                    out.push(b'}')?;
                }
            }
            ResponsePartKind::ToolCall => {
                out.extend(br#"{"type":"tool_use","id":"#)?;
                write_anthropic_tool_id(&mut ids, &part.id, &mut out)?;
                out.extend(br#","name":"#)?;
                // A native Responses namespace keeps the wire name exact;
                // only an unnamespaced ordinary call restores a plain alias.
                let name = if part.namespace.as_deref().is_none_or(str::is_empty) {
                    tool_names.restore_plain(&part.name).unwrap_or(&part.name)
                } else {
                    &part.name
                };
                out.push_string(name)?;
                out.extend(br#","input":"#)?;
                out.push_compact_object(part.arguments.object_json()?)?;
                out.push(b'}')?;
            }
            ResponsePartKind::Image => unreachable!("image parts are written by the notice branch"),
            ResponsePartKind::GeminiOpaque => {
                return Err(unrepresentable(
                    "opaque Gemini parts cannot be represented outside Gemini",
                ))
            }
        }
    }
    out.extend(br#"],"stop_reason":"#)?;
    out.push_string(messages_stop_reason(
        events.facts.finish,
        events.facts.stop_sequence.as_deref(),
    ))?;
    out.extend(br#","stop_sequence":"#)?;
    match events
        .facts
        .stop_sequence
        .as_deref()
        .filter(|sequence| !sequence.is_empty())
    {
        Some(sequence) => out.push_string(sequence)?,
        None => out.raw_null()?,
    }
    out.extend(br#","usage":"#)?;
    out.push(b'{')?;
    write_messages_usage(&mut out, events.facts.usage)?;
    out.push(b'}')?;
    out.push(b'}')?;
    Ok(out.into_bytes())
}

fn messages_part_emits(
    events: &ResponseEvents,
    part: &ResponsePart,
    losses: &mut ResponseLosses,
) -> Result<bool, ResponseEventError> {
    match part.kind {
        ResponsePartKind::Text => Ok(!part.text.is_empty()),
        ResponsePartKind::Thinking => {
            if part.origin == Some(Protocol::AnthropicMessages) {
                Ok(true)
            } else if part.text.is_empty() {
                Ok(false)
            } else if omittable_plain_chat_reasoning(events, part) {
                losses.add(ResponseLoss::ChatReasoningContent, 1);
                Ok(false)
            } else {
                Err(unrepresentable(
                    "thinking cannot be represented in Messages",
                ))
            }
        }
        ResponsePartKind::ToolCall => Ok(true),
        ResponsePartKind::Image => Ok(false),
        ResponsePartKind::GeminiOpaque => Err(unrepresentable(
            "opaque Gemini parts cannot be represented outside Gemini",
        )),
    }
}

fn messages_stop_reason(finish: ResponseFinish, stop_sequence: Option<&str>) -> &'static str {
    match finish {
        ResponseFinish::Length => "max_tokens",
        ResponseFinish::ToolCalls => "tool_use",
        ResponseFinish::ContentFilter | ResponseFinish::Refusal => "refusal",
        ResponseFinish::Stop => {
            if stop_sequence.is_some_and(|sequence| !sequence.is_empty()) {
                "stop_sequence"
            } else {
                "end_turn"
            }
        }
    }
}

/// A cache-write split is usable only when the inclusive input can carry the
/// read and write counters. An incompatible split falls back to the pre-write
/// behavior: the write is ignored rather than inflating the source total.
fn compatible_cache_write(usage: ResponseUsage) -> Option<u64> {
    let write = usage.cache_write?;
    if let Some(input) = usage.input {
        if usage.cached.unwrap_or(0).saturating_add(write) > input {
            return None;
        }
    }
    Some(write)
}

fn write_messages_usage(
    out: &mut ResponseWriter,
    usage: ResponseUsage,
) -> Result<(), ResponseEventError> {
    let mut first = true;
    let cache_write = compatible_cache_write(usage);
    let field =
        |out: &mut ResponseWriter, key: &str, first: &mut bool| -> Result<(), ResponseEventError> {
            if !*first {
                out.push(b',')?;
            }
            *first = false;
            out.push_string(key)?;
            out.push(b':')
        };
    if let Some(input) = usage.input {
        let uncached = input
            .saturating_sub(usage.cached.unwrap_or(0))
            .saturating_sub(cache_write.unwrap_or(0));
        field(out, "input_tokens", &mut first)?;
        out.raw_number(uncached)?;
    }
    if let Some(cache_write) = cache_write {
        field(out, "cache_creation_input_tokens", &mut first)?;
        out.raw_number(cache_write)?;
    }
    if let Some(cached) = usage.cached {
        field(out, "cache_read_input_tokens", &mut first)?;
        out.raw_number(cached)?;
    }
    if let Some(output) = usage.output {
        field(out, "output_tokens", &mut first)?;
        out.raw_number(output)?;
    }
    Ok(())
}

fn encode_gemini(
    events: &ResponseEvents,
    context: &ResponseEncodeContext,
) -> Result<Vec<u8>, ResponseEventError> {
    let mut ids = tool_ids(events, context);
    let mut generated = GeneratedIds::new(context);
    let mut out = ResponseWriter::new();
    out.extend(br#"{"candidates":[{"content":{"role":"model","parts":["#)?;
    let mut first = true;
    for part in &events.parts {
        match part.kind {
            ResponsePartKind::Text => {
                if part.text.is_empty() && part.signature.is_empty() {
                    continue;
                }
            }
            ResponsePartKind::Thinking => {
                if part.origin != Some(Protocol::Gemini) {
                    if !part.text.is_empty() {
                        return Err(unrepresentable("thinking cannot be represented in Gemini"));
                    }
                    continue;
                }
            }
            ResponsePartKind::ToolCall => {}
            // Gemini output media is outside this slice; keep the previous
            // lossy behavior instead of failing a mixed response.
            ResponsePartKind::Image => continue,
            ResponsePartKind::GeminiOpaque => {}
        }
        if !first {
            out.push(b',')?;
        }
        first = false;
        match part.kind {
            ResponsePartKind::Text => {
                out.extend(br#"{"text":"#)?;
                out.push_string(&part.text)?;
                if !part.signature.is_empty() {
                    out.extend(br#","thoughtSignature":"#)?;
                    out.push_string(&part.signature)?;
                }
                out.push(b'}')?;
            }
            ResponsePartKind::Thinking => {
                out.extend(br#"{"text":"#)?;
                out.push_string(&part.text)?;
                out.extend(br#","thought":true"#)?;
                if !part.signature.is_empty() {
                    out.extend(br#","thoughtSignature":"#)?;
                    out.push_string(&part.signature)?;
                }
                out.push(b'}')?;
            }
            ResponsePartKind::ToolCall => {
                out.extend(br#"{"functionCall":{"id":"#)?;
                ids.write(&part.id, &mut out)?;
                out.extend(br#","name":"#)?;
                out.push_string(&part.name)?;
                out.extend(br#","args":"#)?;
                out.push_compact_object(part.arguments.object_json()?)?;
                out.push(b'}')?;
                if !part.signature.is_empty() {
                    out.extend(br#","thoughtSignature":"#)?;
                    out.push_string(&part.signature)?;
                }
                out.push(b'}')?;
            }
            ResponsePartKind::Image => unreachable!("image parts are skipped above"),
            ResponsePartKind::GeminiOpaque => {
                let raw = part
                    .gemini_raw
                    .as_deref()
                    .ok_or_else(|| unrepresentable("opaque Gemini part has no raw JSON"))?;
                let value = serde_json::from_str::<&RawValue>(raw)
                    .map_err(|_| malformed("opaque Gemini part is not one JSON object"))?;
                if !value.get().trim_start().starts_with('{') {
                    return Err(malformed("opaque Gemini part is not one JSON object"));
                }
                out.push_raw(raw)?;
            }
        }
    }
    if first {
        out.extend(br#"{"text":""}"#)?;
    }
    out.extend(br#"]},"finishReason":"#)?;
    out.push_string(gemini_finish_reason(events.facts.finish))?;
    out.extend(br#","index":0}]"#)?;
    if events.facts.usage.is_known() {
        out.extend(br#","usageMetadata":"#)?;
        out.push(b'{')?;
        write_gemini_usage(&mut out, events.facts.usage)?;
        out.push(b'}')?;
    }
    if !events.facts.model.is_empty() {
        out.extend(br#","modelVersion":"#)?;
        out.push_string(&events.facts.model)?;
    }
    out.extend(br#","responseId":"#)?;
    write_envelope_id(&mut out, context, &mut generated, "")?;
    out.push(b'}')?;
    Ok(out.into_bytes())
}

fn gemini_finish_reason(finish: ResponseFinish) -> &'static str {
    match finish {
        ResponseFinish::Length => "MAX_TOKENS",
        ResponseFinish::ContentFilter | ResponseFinish::Refusal => "SAFETY",
        ResponseFinish::Stop | ResponseFinish::ToolCalls => "STOP",
    }
}

fn write_gemini_usage(
    out: &mut ResponseWriter,
    usage: ResponseUsage,
) -> Result<(), ResponseEventError> {
    let mut first = true;
    let field =
        |out: &mut ResponseWriter, key: &str, first: &mut bool| -> Result<(), ResponseEventError> {
            if !*first {
                out.push(b',')?;
            }
            *first = false;
            out.push_string(key)?;
            out.push(b':')
        };
    if let Some(input) = usage.input {
        field(out, "promptTokenCount", &mut first)?;
        out.raw_number(input)?;
    }
    if let Some(output) = usage.output {
        field(out, "candidatesTokenCount", &mut first)?;
        out.raw_number(output.saturating_sub(usage.reasoning.unwrap_or(0)))?;
    }
    if let Some(reasoning) = usage.reasoning {
        field(out, "thoughtsTokenCount", &mut first)?;
        out.raw_number(reasoning)?;
    }
    if let Some(cached) = usage.cached {
        field(out, "cachedContentTokenCount", &mut first)?;
        out.raw_number(cached)?;
    }
    if let (Some(input), Some(output)) = (usage.input, usage.output) {
        if let Some(total) = add_tokens(input, output) {
            field(out, "totalTokenCount", &mut first)?;
            out.raw_number(total)?;
        }
    }
    Ok(())
}

fn encode_ollama(
    events: &ResponseEvents,
    context: &ResponseEncodeContext,
) -> Result<Vec<u8>, ResponseEventError> {
    let mut ids = tool_ids(events, context);
    let done_reason = match events.facts.finish {
        ResponseFinish::Length => "length",
        ResponseFinish::Stop | ResponseFinish::ToolCalls => "stop",
        ResponseFinish::ContentFilter | ResponseFinish::Refusal => {
            return Err(unrepresentable("finish reason cannot be represented"));
        }
    };
    if events
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::GeminiOpaque)
    {
        return Err(unrepresentable(
            "opaque Gemini parts cannot be represented outside Gemini",
        ));
    }
    let has_thinking = events
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::Thinking && !part.text.is_empty());
    let has_calls = events
        .parts
        .iter()
        .any(|part| part.kind == ResponsePartKind::ToolCall);
    let mut out = ResponseWriter::new();
    out.extend(br#"{"model":"#)?;
    out.push_string(&events.facts.model)?;
    out.extend(br#","created_at":"#)?;
    out.push_string(if context.created_at.is_empty() {
        "1970-01-01T00:00:00Z"
    } else {
        &context.created_at
    })?;
    out.extend(br#","message":{"role":"assistant","content":"#)?;
    out.push_joined_string(
        events
            .parts
            .iter()
            .filter(|part| part.kind == ResponsePartKind::Text)
            .map(|part| part.text.as_str()),
        "",
    )?;
    if has_thinking {
        out.extend(br#","thinking":"#)?;
        out.push_joined_string(
            events
                .parts
                .iter()
                .filter(|part| part.kind == ResponsePartKind::Thinking && !part.text.is_empty())
                .map(|part| part.text.as_str()),
            "\n\n",
        )?;
    }
    if has_calls {
        out.extend(br#","tool_calls":["#)?;
        let mut first = true;
        for call in events
            .parts
            .iter()
            .filter(|part| part.kind == ResponsePartKind::ToolCall)
        {
            if !first {
                out.push(b',')?;
            }
            first = false;
            out.extend(br#"{"id":"#)?;
            ids.write(&call.id, &mut out)?;
            out.extend(br#","function":{"name":"#)?;
            out.push_string(&call.name)?;
            out.extend(br#","arguments":"#)?;
            out.push_compact_object(call.arguments.object_json()?)?;
            out.extend(b"}}")?;
        }
        out.push(b']')?;
    }
    out.extend(br#"},"done":true,"done_reason":"#)?;
    out.push_string(done_reason)?;
    if let Some(input) = events.facts.usage.input {
        out.extend(br#","prompt_eval_count":"#)?;
        out.raw_number(input)?;
    }
    if let Some(output) = events.facts.usage.output {
        out.extend(br#","eval_count":"#)?;
        out.raw_number(output)?;
    }
    out.push(b'}')?;
    Ok(out.into_bytes())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn array_entry_walk_stops_before_materializing_the_rest() {
        let entries = vec!["0"; RESPONSE_EVENT_MAX_PARTS + 8].join(",");
        let raw =
            serde_json::value::RawValue::from_string(format!("[{entries}]")).expect("array JSON");
        let mut seen = 0usize;
        visit_array_entries(&raw, "array", |_| {
            seen += 1;
            Ok(seen < RESPONSE_EVENT_MAX_PARTS)
        })
        .expect("bounded walk");
        assert_eq!(seen, RESPONSE_EVENT_MAX_PARTS);
    }
}
