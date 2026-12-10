// SPDX-License-Identifier: Apache-2.0
//! Typed projection of one bounded upstream error unit.
//!
//! This is an independent evidence layer, not a failure policy. It accepts one
//! complete bounded payload plus the frozen upstream protocol and the transport
//! position that carried it, validates the strict JSON shape, and projects only
//! the finite evidence the existing Go failure reader and error-frame observer
//! consume:
//!
//! - the finite [`FailureClass`] and the [`FailureEvidence`] that established
//!   it from the selected protocol's status / fixed error vocabulary;
//! - `context`, `rate_limit`, `quota`, image-refusal, invalid-encrypted-content,
//!   verified insufficient-credit denial-shape and unknown-field evidence, the
//!   exact Chat status candidate, and the protocol-owned transient message;
//! - the raw top-level `usage` member of a non-2xx error body, without
//!   normalization;
//! - whether the source declared its own failure and whether the caller
//!   observed it on a still-provisional response.
//!
//! It deliberately carries no fallback eligibility, health scope, cooldown or
//! penalty, no configured-provider or vendor-rule recognition, no timing, no
//! transient sink, and no sent-request comparison. Those stay with the existing
//! caller policy. The upstream protocol is always an input: a body can never
//! select a protocol for itself. The transient message is returned as a value
//! (bounded by [`MAX_ERROR_UNIT_BYTES`]) and must not be persisted, logged,
//! snapshotted or returned to a client without the caller's existing
//! sanitization and transient-sink rules. Its [`std::fmt::Debug`] rendering is
//! redacted for the same reason.
//!
//! The root object is validated once and then read as raw members; each typed
//! field is decoded locally. A valid numeric token outside those fields that
//! exceeds the JSON value's number range therefore never discards the rest of
//! the observation.
//!
//! Usage follows the existing non-2xx error-body projection exactly: only the
//! top-level `usage` member is preserved and only for an actual HTTP rejection.
//! An absent member stays absent, an explicit null stays explicit, and missing
//! or invalid counters are never rewritten as zero. A failing 2xx body/frame
//! currently projects no usage because the existing Go native error paths do
//! not observe it there.
//!
//! The verified insufficient-credit denial shape is provider-independent: it
//! proves only that one owning object carries the exact code, type and message.
//! The caller keeps its official-provider, status and veto/quota gates.
//!
//! Vendor-rule classification and the existing caller-owned aggregate
//! "declared upstream failure" decision remain outside this module. Callers may
//! derive that decision from [`ErrorUnitEvidence::class`] together with
//! [`ErrorUnitEvidence::chat_status_candidate`], but this module intentionally
//! does not decide it: for a stream frame the aggregate additionally requires a
//! non-`None` class and, only for a Chat source, a `408`, `429` or `5xx` status
//! candidate; for a success body it requires a non-`None` class; an actual HTTP
//! rejection keeps the existing status path. A caller that overlays
//! configured-provider rules must do so before applying that aggregate.

use std::collections::{BTreeMap, HashSet};
use std::fmt;

use serde_json::value::RawValue;

use super::FailureOrigin;
use crate::protocol::Protocol;

/// Complete observation bound for one error unit. This mirrors the existing Go
/// failure reader: exactly this many bytes are accepted, one more is rejected.
pub const MAX_ERROR_UNIT_BYTES: usize = 64 << 10;

/// Strict JSON depth bound shared with the existing strict failure object
/// checks. Only objects and arrays consume it, matching the Go scanner.
const MAX_JSON_DEPTH: usize = 64;

const VALUE_ERROR_DISCRIMINATORS: &[&str] = &[
    "value_error",
    "invalid_value",
    "unsupported_value",
    "invalid_parameter_value",
];

const QUOTA_MARKERS: &[&str] = &[
    "insufficient_quota",
    "insufficient_balance",
    "insufficient_credits",
    "billing_error",
    "billing_hard_limit_reached",
];

const RATE_MARKERS: &[&str] = &["rate_limit_exceeded", "rate_limit_error"];

const RATE429_QUOTA_MARKERS: &[&str] = &[
    "insufficient_quota",
    "quota_exceeded",
    "insufficient_balance",
    "insufficient_credits",
    "billing_error",
    "billing_hard_limit_reached",
];

const IMAGE_REFUSAL_MARKERS: &[&str] = &[
    "content_policy_violation",
    "content_filter",
    "insufficient_quota",
    "quota_exceeded",
    "insufficient_balance",
    "insufficient_credits",
];

const BODY_SIZE_MARKERS: &[&str] = &[
    "request_too_large",
    "request_entity_too_large",
    "payload_too_large",
    "body_too_large",
    "entity_too_large",
];

const BODY_SIZE_PROSE: &[&str] = &[
    "request too large",
    "request body too large",
    "request entity too large",
    "payload too large",
    "body too large",
    "entity too large",
];

const CONTEXT_PROSE: &[&str] = &[
    "maximum context length",
    "context length exceeded",
    "context_length_exceeded",
    "prompt is too long",
    "exceeds the context window",
    "too many tokens",
];

/// The exact request-shaped insufficient-credit denial triple. One owning object
/// must carry all three members; the code and type are case-sensitive and the
/// message is compared exactly, as the existing Go reader does.
const INSUFFICIENT_CREDITS_CODE: &str = "BAD_REQUEST";
const INSUFFICIENT_CREDITS_TYPE: &str = "invalid_request_error";
const INSUFFICIENT_CREDITS_MESSAGE: &str =
    "You have insufficient credits to make this request. Please purchase more credits to continue using the service.";

/// Finite failure class vocabulary. This projection can emit every ordinary
/// status / Chat / native class. The vendor-only classes are reserved for the
/// caller's existing configured-provider rule overlay, which this module does
/// not evaluate.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum FailureClass {
    #[default]
    None,
    Request,
    Context,
    Content,
    Unknown401,
    Unknown402,
    Unknown403,
    Unknown404,
    Temporary,
    RateLimit,
    Model,
    Capability,
    Credential,
    Account,
    Quota,
}

/// How one finite class was established. `VendorRule` is intentionally absent:
/// configured-provider recognition is caller policy, not payload evidence.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum FailureEvidence {
    #[default]
    None,
    HttpStatus,
    ChatProtocol,
    NativeProtocol,
}

/// One finite wire field whose explicit rejection may inform a later
/// caller-owned decision. Only exact allowlisted spellings are represented.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum UnknownField {
    #[default]
    None,
    PromptCacheKey,
    SafetyIdentifier,
    Store,
    PromptCacheRetention,
    StreamOptions,
    Thinking,
    Reasoning,
    ReasoningEffort,
    ChatTemplateKwargs,
    EnableThinking,
    ReasoningContent,
    ReasoningDetails,
}

impl UnknownField {
    /// The exact wire spelling, or the empty string for [`UnknownField::None`].
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::None => "",
            Self::PromptCacheKey => "prompt_cache_key",
            Self::SafetyIdentifier => "safety_identifier",
            Self::Store => "store",
            Self::PromptCacheRetention => "prompt_cache_retention",
            Self::StreamOptions => "stream_options",
            Self::Thinking => "thinking",
            Self::Reasoning => "reasoning",
            Self::ReasoningEffort => "reasoning_effort",
            Self::ChatTemplateKwargs => "chat_template_kwargs",
            Self::EnableThinking => "enable_thinking",
            Self::ReasoningContent => "reasoning_content",
            Self::ReasoningDetails => "reasoning_details",
        }
    }

    fn from_str(name: &str) -> Option<Self> {
        [
            Self::PromptCacheKey,
            Self::SafetyIdentifier,
            Self::Store,
            Self::PromptCacheRetention,
            Self::StreamOptions,
            Self::Thinking,
            Self::Reasoning,
            Self::ReasoningEffort,
            Self::ChatTemplateKwargs,
            Self::EnableThinking,
            Self::ReasoningContent,
            Self::ReasoningDetails,
        ]
        .into_iter()
        .find(|field| field.as_str() == name)
    }

    /// The field names whose only real wire location is a direct member of one
    /// assistant message. `reasoning` is handled separately because it is also
    /// a genuine top-level control.
    const fn assistant_located(self) -> bool {
        matches!(self, Self::ReasoningContent | Self::ReasoningDetails)
    }

    const fn assistant_history(self) -> bool {
        self.assistant_located() || matches!(self, Self::Reasoning)
    }

    const fn top_level_located(self) -> bool {
        !matches!(self, Self::None) && !self.assistant_located()
    }
}

/// The finite wire location class one exact unknown-field rejection proves.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum UnknownFieldLocation {
    /// No usable structured location exists.
    #[default]
    None,
    /// The request body's own member.
    TopLevel,
    /// A direct member of the exact assistant message index.
    AssistantMessage,
    /// The unit names only the field. A caller must decide whether the sent
    /// body has exactly one owning location; this module never sees that body.
    Bare,
}

/// One exact unknown-field observation. It never carries a value, a message, a
/// path string or an echoed body fragment.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct UnknownFieldSignal {
    pub field: UnknownField,
    pub location: UnknownFieldLocation,
    /// The exact assistant message index for [`UnknownFieldLocation::AssistantMessage`].
    pub message_index: Option<usize>,
}

impl UnknownFieldSignal {
    pub const fn is_zero(self) -> bool {
        matches!(self.field, UnknownField::None)
    }
}

/// One complete bounded error unit and the transport position that carried it.
#[derive(Clone, Copy)]
pub struct ErrorUnit<'a> {
    /// The frozen upstream protocol selected by saved configuration. The body
    /// must never select this itself.
    pub protocol: Protocol,
    /// Where the unit was observed. A success body or stream frame carries a
    /// success status; its failure status, if any, is only a declared candidate.
    pub origin: FailureOrigin,
    /// The actual HTTP status.
    pub status: u16,
    /// The SSE event name, when the caller has one. It participates only in the
    /// shape declaration; classification still uses the payload as the existing
    /// observer does. Debug rendering omits its contents.
    pub event: Option<&'a str>,
    /// Whether the caller observed this unit while the downstream response was
    /// still provisional. It is source metadata, never a switch decision here.
    pub provisional: bool,
    /// The complete bounded payload. This module performs its own strict shape
    /// checks; callers must not pass an already-unvalidated prefix. Debug
    /// rendering keeps only its length.
    pub body: &'a [u8],
}

/// Typed evidence extracted from one validated error unit. No field is a
/// fallback, cooldown, health-scope, timing or client-rendering decision.
#[derive(Clone, PartialEq)]
pub struct ErrorUnitEvidence {
    /// The frozen upstream protocol supplied by the caller.
    pub protocol: Protocol,
    /// Where the unit was observed.
    pub origin: FailureOrigin,
    /// The actual HTTP status supplied by the caller.
    pub status: u16,
    /// The finite class. [`FailureClass::None`] means no finite evidence.
    pub class: FailureClass,
    /// The evidence that established [`Self::class`].
    pub evidence: FailureEvidence,
    /// A 403 whose finite meaning does not prove a shared credential or account
    /// failure. Callers keep their existing client-scoped treatment.
    pub ambiguous_403: bool,
    /// The unit itself declared a failure shape (error event, failed response
    /// envelope, or non-null owned `error` member).
    pub declared: bool,
    /// The caller's provisional-source fact, echoed unchanged for the existing
    /// caller-owned decision.
    pub provisional: bool,
    /// The exact Chat `error.code` status candidate, when one was present. It is
    /// never promoted to [`Self::status`] and never means fallback authority.
    pub chat_status_candidate: Option<u16>,
    /// The protocol-owned transient error message. Bounded by the unit and never
    /// sanitized here; the caller's existing transient sink rules still apply.
    /// Debug rendering omits the contents.
    pub upstream_message: Option<String>,
    /// The raw top-level `usage` member of a non-2xx error body, including an
    /// explicit null. It is not normalized and is never fabricated when absent.
    /// Debug rendering omits its contents.
    pub raw_usage: Option<RawErrorUsage>,
    /// Genuine context evidence within the legacy 400/413/422 mapping statuses.
    pub context_overflow: bool,
    /// Independent structured request/token throttling evidence on a real 429.
    pub rate_limit_signal: bool,
    /// Exact structured quota/billing exhaustion evidence on a complete 402/429.
    pub quota_signal: bool,
    /// Evidence that an explicit rejection wins over an image-capability phrase.
    /// The caller applies the existing veto; this field is only its input.
    pub image_refusal_veto: bool,
    /// The exact structured request-body-size marker (`request_too_large` and
    /// its finite synonyms). It is separate from `image_refusal_veto`: the
    /// caller keeps this narrow signal terminal and health-neutral without
    /// treating content, context or quota vetoes as body size.
    pub request_body_too_large: bool,
    /// The exact provider-independent request-shaped insufficient-credit denial
    /// shape. It is true only when one owning object, the top level or its
    /// recognized nested `error` object, carries all of `BAD_REQUEST`,
    /// `invalid_request_error` and the fixed message. Members never combine
    /// across objects. The caller still applies its official-provider, actual
    /// 400-status and veto/quota gates.
    pub insufficient_credits_shape: bool,
    /// The exact unknown-field observation appropriate to this source. A non-2xx
    /// body uses the 400/422 rule; a stream frame uses the exact 200
    /// `unsupported_parameter` rule. A success body projects no field here.
    pub unknown_field: UnknownFieldSignal,
    /// The exact 400 sealed-reasoning decryption code. The caller's existing
    /// pre-commit retry gate still owns the decision.
    pub invalid_encrypted_content: bool,
}

/// A validated JSON `usage` member, before typed accounting interprets it.
#[derive(Clone)]
pub struct RawErrorUsage(Box<RawValue>);

impl RawErrorUsage {
    /// The exact JSON token, which can contain arbitrary upstream data.
    pub fn as_raw(&self) -> &RawValue {
        &self.0
    }
}

impl PartialEq for RawErrorUsage {
    fn eq(&self, other: &Self) -> bool {
        self.0.get() == other.0.get()
    }
}

impl fmt::Debug for RawErrorUsage {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("RawErrorUsage([redacted])")
    }
}

impl fmt::Debug for ErrorUnit<'_> {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("ErrorUnit")
            .field("protocol", &self.protocol)
            .field("origin", &self.origin)
            .field("status", &self.status)
            .field("has_event", &self.event.is_some())
            .field("provisional", &self.provisional)
            .field("body_bytes", &self.body.len())
            .finish()
    }
}

impl fmt::Debug for ErrorUnitEvidence {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("ErrorUnitEvidence")
            .field("protocol", &self.protocol)
            .field("origin", &self.origin)
            .field("status", &self.status)
            .field("class", &self.class)
            .field("evidence", &self.evidence)
            .field("ambiguous_403", &self.ambiguous_403)
            .field("declared", &self.declared)
            .field("provisional", &self.provisional)
            .field("chat_status_candidate", &self.chat_status_candidate)
            .field(
                "upstream_message",
                &self.upstream_message.as_ref().map(|_| "[redacted]"),
            )
            .field("has_raw_usage", &self.raw_usage.is_some())
            .field("context_overflow", &self.context_overflow)
            .field("rate_limit_signal", &self.rate_limit_signal)
            .field("quota_signal", &self.quota_signal)
            .field("image_refusal_veto", &self.image_refusal_veto)
            .field("request_body_too_large", &self.request_body_too_large)
            .field(
                "insufficient_credits_shape",
                &self.insufficient_credits_shape,
            )
            .field("unknown_field", &self.unknown_field)
            .field("invalid_encrypted_content", &self.invalid_encrypted_content)
            .finish()
    }
}

/// One bounded projection failure that has no semantic prefix.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ErrorUnitError {
    /// The supplied payload exceeds [`MAX_ERROR_UNIT_BYTES`]. No prefix may be
    /// interpreted.
    TooLarge,
}

impl std::fmt::Display for ErrorUnitError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::TooLarge => formatter.write_str("error unit exceeds the 65536-byte limit"),
        }
    }
}

impl std::error::Error for ErrorUnitError {}

/// Project one complete bounded error unit. A malformed, duplicate-key,
/// invalid-Unicode, non-object or otherwise unusable payload yields no typed
/// semantic evidence; an actual HTTP rejection still keeps its status-only class
/// exactly as the existing reader does, and the legacy Chat raw-text
/// context-phrase mapping remains available where Go uses it. The whole unit is
/// rejected only when it exceeds [`MAX_ERROR_UNIT_BYTES`].
pub fn project_error_unit(unit: ErrorUnit<'_>) -> Result<ErrorUnitEvidence, ErrorUnitError> {
    if unit.body.len() > MAX_ERROR_UNIT_BYTES {
        return Err(ErrorUnitError::TooLarge);
    }

    let allow_raw_text = unit.origin == FailureOrigin::HttpResponse
        && unit.protocol == Protocol::OpenAiChat
        && legacy_context_status(unit.status);
    let parsed = strict_top(unit.body, allow_raw_text);
    let top = match &parsed {
        StrictTop::Object(object) => Some(object),
        StrictTop::RawText(_) | StrictTop::Invalid => None,
    };
    let envelope = top.and_then(error_object);
    let envelope = envelope.as_ref();

    let classified = classify(unit, top, envelope);
    let class = classified.class;
    let evidence = classified.evidence;
    let ambiguous_403 = classified.ambiguous_403
        && class == FailureClass::Unknown403
        && matches!(
            evidence,
            FailureEvidence::HttpStatus | FailureEvidence::NativeProtocol
        )
        && unit.status == 403;

    let chat_status_candidate =
        if unit.origin == FailureOrigin::StreamFrame && unit.protocol == Protocol::OpenAiChat {
            envelope.and_then(|envelope| declared_error_code(raw_field(envelope, "code")))
        } else {
            None
        };

    let upstream_message = top.and_then(upstream_message);
    let text = upstream_message.as_deref().unwrap_or("");
    let explicit_body_size = top.is_some_and(|top| request_body_size_signal(top, envelope));
    let context_overflow = match &parsed {
        StrictTop::Object(_) => context_overflow(unit, class, envelope, text, explicit_body_size),
        StrictTop::RawText(text) => legacy_context_overflow(unit.status, "", text),
        StrictTop::Invalid => false,
    };

    let raw_usage = if unit.origin == FailureOrigin::HttpResponse {
        top.and_then(|object| object.get("usage"))
            .cloned()
            .map(RawErrorUsage)
    } else {
        None
    };
    let rate_limit_signal =
        top.is_some_and(|top| rate_limit_429_signal(unit.status, top, envelope));
    let quota_signal = top
        .is_some_and(|top| quota_429_signal(unit.status, top, envelope) && !is_veto_class(class));
    let image_refusal_veto = unit.origin == FailureOrigin::HttpResponse
        && top.is_some_and(|top| image_refusal_veto(top, envelope, class));
    let request_body_too_large = unit.origin == FailureOrigin::HttpResponse
        && top.is_some_and(|top| request_body_size_signal(top, envelope));
    let insufficient_credits_shape = unit.origin == FailureOrigin::HttpResponse
        && top.is_some_and(|top| insufficient_credits_shape(top, envelope));
    let unknown_field = match (unit.origin, top) {
        (FailureOrigin::HttpResponse, Some(top)) => unknown_field_signal(unit.status, top),
        (FailureOrigin::StreamFrame, Some(top)) => stream_unknown_field(top),
        _ => UnknownFieldSignal::default(),
    };
    let invalid_encrypted_content = unit.origin == FailureOrigin::HttpResponse
        && top.is_some_and(|top| invalid_encrypted_content(unit.status, top, envelope));
    let declared = body_declares_error(unit.protocol, top, unit.event);

    Ok(ErrorUnitEvidence {
        protocol: unit.protocol,
        origin: unit.origin,
        status: unit.status,
        class,
        evidence,
        ambiguous_403,
        declared,
        provisional: unit.provisional,
        chat_status_candidate,
        upstream_message,
        raw_usage,
        context_overflow,
        rate_limit_signal,
        quota_signal,
        image_refusal_veto,
        request_body_too_large,
        insufficient_credits_shape,
        unknown_field,
        invalid_encrypted_content,
    })
}

#[derive(Clone, Copy, Default)]
struct Classified {
    class: FailureClass,
    evidence: FailureEvidence,
    ambiguous_403: bool,
}

fn classify(
    unit: ErrorUnit<'_>,
    top: Option<&RawObject>,
    envelope: Option<&RawObject>,
) -> Classified {
    let found = if unit.protocol == Protocol::OpenAiChat {
        chat_protocol_failure(unit.origin, envelope)
    } else {
        native_failure(unit.protocol, unit.origin, unit.status, top, envelope)
    };
    if let Some(classified) = found {
        return classified;
    }
    if unit.origin == FailureOrigin::HttpResponse {
        if let Some(classified) = status_failure(unit.status) {
            return classified;
        }
    }
    Classified::default()
}

fn status_failure(status: u16) -> Option<Classified> {
    let class = match status {
        401 => FailureClass::Unknown401,
        402 => FailureClass::Unknown402,
        403 => FailureClass::Unknown403,
        404 => FailureClass::Unknown404,
        408 => FailureClass::Temporary,
        429 => FailureClass::RateLimit,
        500..=599 => FailureClass::Temporary,
        _ => return None,
    };
    Some(Classified {
        class,
        evidence: FailureEvidence::HttpStatus,
        ambiguous_403: class == FailureClass::Unknown403,
    })
}

fn chat_protocol_failure(
    origin: FailureOrigin,
    envelope: Option<&RawObject>,
) -> Option<Classified> {
    let envelope = envelope?;
    if raw_string(raw_field(envelope, "code")) == "context_length_exceeded" {
        return Some(Classified {
            class: FailureClass::Context,
            evidence: FailureEvidence::ChatProtocol,
            ..Classified::default()
        });
    }
    if origin != FailureOrigin::StreamFrame {
        return None;
    }
    let status = declared_error_code(raw_field(envelope, "code"))?;
    if status != 408 && status != 429 && !(500..=599).contains(&status) {
        return None;
    }
    let classified = status_failure(status)?;
    Some(Classified {
        class: classified.class,
        evidence: FailureEvidence::ChatProtocol,
        ..Classified::default()
    })
}

fn native_failure(
    protocol: Protocol,
    origin: FailureOrigin,
    status: u16,
    top: Option<&RawObject>,
    envelope: Option<&RawObject>,
) -> Option<Classified> {
    let top = top?;
    match protocol {
        Protocol::OpenAiResponses => {
            if !valid_optional_string(raw_field(top, "type")) {
                return None;
            }
            let top_type = raw_string(raw_field(top, "type"));
            let failed;
            let object: &RawObject = if envelope.is_some() && top_type == "error" {
                // A combined top-level error type and owned error object is
                // another protocol's envelope, not a Responses shape.
                return None;
            } else if let Some(envelope) = envelope {
                envelope
            } else if top_type == "error" {
                top
            } else if top_type == "response.failed" {
                failed = responses_failed_error(top)?;
                &failed
            } else {
                return None;
            };
            responses_native_failure(
                object,
                origin == FailureOrigin::HttpResponse && status == 403,
            )
        }
        Protocol::AnthropicMessages => {
            if raw_string(raw_field(top, "type")) != "error" {
                return None;
            }
            messages_native_failure(envelope?)
        }
        Protocol::Gemini => gemini_native_failure(envelope?),
        // Chat is handled by `chat_protocol_failure`; Ollama has no finite
        // native class and keeps only its status mapping (and message).
        Protocol::OpenAiChat | Protocol::Ollama => None,
    }
}

fn responses_failed_error(top: &RawObject) -> Option<RawObject> {
    let response = raw_object(raw_field(top, "response")?)?;
    error_object(&response)
}

fn responses_native_failure(object: &RawObject, http_403: bool) -> Option<Classified> {
    if !valid_optional_string(raw_field(object, "code"))
        || !valid_optional_string(raw_field(object, "type"))
    {
        return None;
    }
    let type_failure = responses_native_type(&raw_string(raw_field(object, "type")));
    let code_failure = responses_native_code(&raw_string(raw_field(object, "code")));
    if let Some(failure) = type_failure {
        if failure.class != FailureClass::Request && is_veto_class(failure.class) {
            return Some(failure);
        }
    }
    if let Some(failure) = code_failure {
        if is_veto_class(failure.class) {
            return Some(failure);
        }
    }
    if http_403 {
        if let (Some(type_failure), Some(code_failure)) = (type_failure, code_failure) {
            if type_failure.ambiguous_403
                && matches!(
                    code_failure.class,
                    FailureClass::Unknown401 | FailureClass::Unknown403
                )
            {
                return Some(code_failure);
            }
        }
    }
    if let Some(type_failure) = type_failure {
        if type_failure.class == FailureClass::Request {
            return Some(code_failure.unwrap_or(type_failure));
        }
        return Some(type_failure);
    }
    code_failure
}

fn responses_native_code(code: &str) -> Option<Classified> {
    let class = match code {
        "invalid_api_key" | "authentication_error" => FailureClass::Unknown401,
        "insufficient_quota" => FailureClass::Quota,
        "rate_limit_exceeded" => FailureClass::RateLimit,
        "model_not_found" => FailureClass::Model,
        "context_length_exceeded" => FailureClass::Context,
        "content_policy_violation" | "content_filter" => FailureClass::Content,
        "account_deactivated" => FailureClass::Unknown403,
        "server_error" => FailureClass::Temporary,
        _ => return None,
    };
    Some(Classified {
        class,
        evidence: FailureEvidence::NativeProtocol,
        ..Classified::default()
    })
}

fn responses_native_type(kind: &str) -> Option<Classified> {
    let (class, ambiguous_403) = match kind {
        "invalid_request_error" => (FailureClass::Request, false),
        "invalid_api_key" | "authentication_error" => (FailureClass::Unknown401, false),
        "permission_error" => (FailureClass::Unknown403, true),
        "account_deactivated" => (FailureClass::Unknown403, false),
        "not_found_error" => (FailureClass::Unknown404, false),
        "rate_limit_error" => (FailureClass::RateLimit, false),
        "insufficient_quota" | "billing_error" => (FailureClass::Quota, false),
        "api_error" | "server_error" | "overloaded_error" => (FailureClass::Temporary, false),
        "content_policy_violation" | "content_filter" => (FailureClass::Content, false),
        "context_length_exceeded" => (FailureClass::Context, false),
        _ => return None,
    };
    Some(Classified {
        class,
        evidence: FailureEvidence::NativeProtocol,
        ambiguous_403,
    })
}

fn messages_native_failure(object: &RawObject) -> Option<Classified> {
    if !valid_optional_string(raw_field(object, "type")) {
        return None;
    }
    let (class, ambiguous_403) = match raw_string(raw_field(object, "type")).as_str() {
        "invalid_request_error" | "request_too_large" => (FailureClass::Request, false),
        "authentication_error" => (FailureClass::Unknown401, false),
        "permission_error" => (FailureClass::Unknown403, true),
        "not_found_error" => (FailureClass::Unknown404, false),
        "billing_error" => (FailureClass::Quota, false),
        "rate_limit_error" => (FailureClass::RateLimit, false),
        "api_error" | "overloaded_error" | "timeout_error" => (FailureClass::Temporary, false),
        _ => return None,
    };
    Some(Classified {
        class,
        evidence: FailureEvidence::NativeProtocol,
        ambiguous_403,
    })
}

fn gemini_native_failure(object: &RawObject) -> Option<Classified> {
    if !valid_optional_string(raw_field(object, "status")) {
        return None;
    }
    let (class, ambiguous_403) = match raw_string(raw_field(object, "status")).as_str() {
        "INVALID_ARGUMENT" | "OUT_OF_RANGE" => (FailureClass::Request, false),
        "UNAUTHENTICATED" => (FailureClass::Unknown401, false),
        "PERMISSION_DENIED" => (FailureClass::Unknown403, true),
        "NOT_FOUND" => (FailureClass::Unknown404, false),
        "RESOURCE_EXHAUSTED" => (FailureClass::RateLimit, false),
        "ABORTED" | "INTERNAL" | "UNAVAILABLE" | "DEADLINE_EXCEEDED" => {
            (FailureClass::Temporary, false)
        }
        _ => return None,
    };
    Some(Classified {
        class,
        evidence: FailureEvidence::NativeProtocol,
        ambiguous_403,
    })
}

fn is_veto_class(class: FailureClass) -> bool {
    matches!(
        class,
        FailureClass::Request | FailureClass::Context | FailureClass::Content
    )
}

fn is_image_refusal_class(class: FailureClass) -> bool {
    matches!(
        class,
        FailureClass::Context | FailureClass::Content | FailureClass::Quota
    )
}

fn context_overflow(
    unit: ErrorUnit<'_>,
    class: FailureClass,
    envelope: Option<&RawObject>,
    text: &str,
    explicit_body_size: bool,
) -> bool {
    if unit.origin != FailureOrigin::HttpResponse || !legacy_context_status(unit.status) {
        return false;
    }
    if class == FailureClass::Context {
        return true;
    }
    if explicit_body_size || unit.protocol != Protocol::OpenAiChat {
        return false;
    }
    let code = envelope.map_or_else(String::new, |envelope| {
        raw_string(raw_field(envelope, "code"))
    });
    legacy_context_overflow(unit.status, &code, text.as_bytes())
}

fn legacy_context_status(status: u16) -> bool {
    matches!(status, 400 | 413 | 422)
}

fn legacy_context_overflow(status: u16, code: &str, text: &[u8]) -> bool {
    if !legacy_context_status(status) {
        return false;
    }
    if code == "context_length_exceeded" {
        return true;
    }
    if BODY_SIZE_PROSE
        .iter()
        .any(|phrase| contains_go_lowercase_phrase(text, phrase))
    {
        return false;
    }
    CONTEXT_PROSE
        .iter()
        .any(|phrase| contains_go_lowercase_phrase(text, phrase))
}

/// Match only the fixed lowercase ASCII phrases as Go's `strings.ToLower`
/// followed by `strings.Contains` would, without copying or decoding the body.
fn contains_go_lowercase_phrase(text: &[u8], phrase: &str) -> bool {
    let Some(last_start) = text.len().checked_sub(phrase.len()) else {
        return false;
    };
    (0..=last_start).any(|start| {
        phrase
            .bytes()
            .try_fold(&text[start..], match_go_lowercase_byte)
            .is_some()
    })
}

/// Consume one expected ASCII phrase byte from `rest` as Go's simple lowercase
/// would. Malformed bytes break a match, just like Go's RuneError.
fn match_go_lowercase_byte(rest: &[u8], expected: u8) -> Option<&[u8]> {
    let (&byte, tail) = rest.split_first()?;
    if byte.to_ascii_lowercase() == expected {
        return Some(tail);
    }
    // Go's simple lowercase maps only these two non-ASCII runes to ASCII. None
    // of the matches can start at a continuation byte.
    match expected {
        b'i' => rest.strip_prefix("İ".as_bytes()),
        b'k' => rest.strip_prefix("K".as_bytes()),
        _ => None,
    }
}

/// Compare one decoded value to a fixed lowercase ASCII marker exactly as Go's
/// simple `strings.ToLower` and lookup would. Go maps one rune to one rune, so
/// `İ` becomes plain `i`; Rust's full `to_lowercase` instead expands it to `i`
/// plus a combining dot. Other non-ASCII runes cannot match an ASCII marker.
fn matches_go_lowercase_marker(value: &str, marker: &str) -> bool {
    marker
        .bytes()
        .try_fold(value.as_bytes(), match_go_lowercase_byte)
        .is_some_and(|rest| rest.is_empty())
}

fn request_body_size_signal(top: &RawObject, envelope: Option<&RawObject>) -> bool {
    for object in [Some(top), envelope].into_iter().flatten() {
        for field in ["code", "type"] {
            let value = raw_string(raw_field(object, field));
            if BODY_SIZE_MARKERS
                .iter()
                .any(|marker| matches_go_lowercase_marker(&value, marker))
            {
                return true;
            }
        }
    }
    false
}

fn rate_limit_429_signal(status: u16, top: &RawObject, envelope: Option<&RawObject>) -> bool {
    if status != 429 {
        return false;
    }
    let mut rate = false;
    let mut quota = false;
    for object in [Some(top), envelope].into_iter().flatten() {
        for field in ["code", "type", "status"] {
            let value = raw_string(raw_field(object, field));
            if RATE_MARKERS.contains(&value.as_str()) {
                rate = true;
            } else if RATE429_QUOTA_MARKERS.contains(&value.as_str()) {
                quota = true;
            }
        }
    }
    rate && !quota
}

fn quota_429_signal(status: u16, top: &RawObject, envelope: Option<&RawObject>) -> bool {
    if status != 402 && status != 429 {
        return false;
    }
    for object in [Some(top), envelope].into_iter().flatten() {
        for field in ["code", "type", "status"] {
            let value = raw_string(raw_field(object, field));
            if QUOTA_MARKERS.contains(&value.as_str()) {
                return true;
            }
        }
    }
    false
}

fn image_refusal_veto(top: &RawObject, envelope: Option<&RawObject>, class: FailureClass) -> bool {
    if is_image_refusal_class(class) {
        return true;
    }
    for object in [Some(top), envelope].into_iter().flatten() {
        for field in ["code", "type"] {
            let value = raw_string(raw_field(object, field));
            if IMAGE_REFUSAL_MARKERS.contains(&value.as_str()) {
                return true;
            }
        }
    }
    request_body_size_signal(top, envelope)
}

fn invalid_encrypted_content(status: u16, top: &RawObject, envelope: Option<&RawObject>) -> bool {
    if status != 400 {
        return false;
    }
    if envelope.is_some_and(|envelope| {
        raw_string(raw_field(envelope, "code")) == "invalid_encrypted_content"
    }) {
        return true;
    }
    raw_string(raw_field(top, "code")) == "invalid_encrypted_content"
}

/// Match the verified request-shaped insufficient-credit denial without any
/// provider, status or class policy. Every member is read from one owning object:
/// the top level or the recognized nested `error` object. A top-level member is
/// never combined with a nested one, and nested locations the Go reader does not
/// inspect (such as `response.error` or `detail`) never participate.
fn insufficient_credits_shape(top: &RawObject, envelope: Option<&RawObject>) -> bool {
    [Some(top), envelope].into_iter().flatten().any(|object| {
        raw_field(object, "code")
            .and_then(decoded_string)
            .as_deref()
            == Some(INSUFFICIENT_CREDITS_CODE)
            && raw_field(object, "type")
                .and_then(decoded_string)
                .as_deref()
                == Some(INSUFFICIENT_CREDITS_TYPE)
            && raw_field(object, "message")
                .and_then(decoded_string)
                .as_deref()
                == Some(INSUFFICIENT_CREDITS_MESSAGE)
    })
}

fn upstream_message(top: &RawObject) -> Option<String> {
    if let Some(error) = non_null(top, "error") {
        if let Some(message) = decoded_string(error) {
            return (!message.is_empty()).then_some(message);
        }
        let error = raw_object(error)?;
        return message_member(&error);
    }
    if let Some(response) = non_null(top, "response") {
        let response = raw_object(response)?;
        if let Some(error) = non_null(&response, "error") {
            let error = raw_object(error)?;
            if let Some(message) = message_member(&error) {
                return Some(message);
            }
            // A valid nested error without a usable message falls through to
            // the typed Responses error-event message, exactly like Go.
        }
    }
    if raw_string(raw_field(top, "type")) == "error" {
        return message_member(top);
    }
    None
}

fn message_member(object: &RawObject) -> Option<String> {
    let message = decoded_string(raw_field(object, "message")?)?;
    (!message.is_empty()).then_some(message)
}

fn body_declares_error(protocol: Protocol, top: Option<&RawObject>, event: Option<&str>) -> bool {
    if event == Some("error")
        || protocol == Protocol::OpenAiResponses && event == Some("response.failed")
    {
        return true;
    }
    let Some(top) = top else {
        return false;
    };
    let kind = raw_string(raw_field(top, "type"));
    if kind == "error" || non_null(top, "error").is_some() {
        return true;
    }
    if protocol != Protocol::OpenAiResponses {
        return false;
    }
    if kind == "response.failed" || raw_string(raw_field(top, "status")) == "failed" {
        return true;
    }
    raw_field(top, "response")
        .and_then(raw_object)
        .is_some_and(|response| {
            non_null(&response, "error").is_some()
                || raw_string(raw_field(&response, "status")) == "failed"
        })
}

fn declared_error_code(value: Option<&RawValue>) -> Option<u16> {
    // The Go rule reads the raw token spelling: either exactly three numeric
    // bytes or exactly three digits quoted, never an escape-decoded string.
    let text = value?.get().trim();
    let bytes = text.as_bytes();
    let digits: &[u8] = if bytes.len() == 5 && bytes[0] == b'"' && bytes[4] == b'"' {
        &bytes[1..4]
    } else {
        bytes
    };
    if digits.len() != 3 || !digits.iter().all(u8::is_ascii_digit) {
        return None;
    }
    Some(
        u16::from(digits[0] - b'0') * 100
            + u16::from(digits[1] - b'0') * 10
            + u16::from(digits[2] - b'0'),
    )
}

fn unknown_field_signal(status: u16, top: &RawObject) -> UnknownFieldSignal {
    if status != 400 && status != 422 {
        return UnknownFieldSignal::default();
    }
    let mut prose = UnknownFieldSignal::default();
    if let Some(envelope) = error_object(top) {
        let (signal, authoritative) = unknown_field_from_object(&envelope);
        if authoritative {
            return signal;
        }
        prose = signal;
    } else if let Some(message) = raw_field(top, "error").and_then(decoded_string) {
        if let Some(field) = unknown_field_from_prose(&message) {
            prose = bare_unknown_field(field);
        }
    }
    let Some(detail) = raw_field(top, "detail") else {
        return prose;
    };
    if is_null(detail) {
        return prose;
    }
    let Some(entries) = raw_array(detail) else {
        return UnknownFieldSignal::default();
    };
    for entry in &entries {
        let Some(object) = raw_object(entry) else {
            continue;
        };
        let (signal, authoritative) = unknown_field_from_object(&object);
        if authoritative {
            return signal;
        }
        if prose.is_zero() {
            prose = signal;
        }
    }
    prose
}

fn stream_unknown_field(top: &RawObject) -> UnknownFieldSignal {
    let mut matched = UnknownFieldSignal::default();
    let envelope = error_object(top);
    for object in [Some(top), envelope.as_ref()].into_iter().flatten() {
        let (signal, structured) = unknown_field_from_object(object);
        if !structured {
            continue;
        }
        let kind = raw_string(raw_field(object, "type"));
        let code = raw_string(raw_field(object, "code"));
        if (kind != "unsupported_parameter" && code != "unsupported_parameter")
            || signal.is_zero()
            || signal.location != UnknownFieldLocation::Bare
            || !matched.is_zero()
        {
            return UnknownFieldSignal::default();
        }
        matched = signal;
    }
    matched
}

fn unknown_field_from_object(object: &RawObject) -> (UnknownFieldSignal, bool) {
    let kind = raw_string(raw_field(object, "type"));
    let code = raw_string(raw_field(object, "code"));
    let location = raw_field(object, "loc");
    let has_location = location.is_some();
    let parameter = raw_field(object, "param");
    let has_parameter = parameter.is_some();

    for discriminator in [kind.as_str(), code.as_str()] {
        if VALUE_ERROR_DISCRIMINATORS.contains(&discriminator) {
            return (UnknownFieldSignal::default(), true);
        }
    }

    let extra_forbidden = kind == "extra_forbidden";
    let unsupported = kind == "unsupported_parameter" || code == "unsupported_parameter";
    if extra_forbidden {
        let Some(location) = location else {
            return (UnknownFieldSignal::default(), true);
        };
        return (signal_from_location(location), true);
    }
    if has_location {
        // A location without the extra_forbidden discriminator is a value or
        // other structured complaint, never an unknown field.
        return (UnknownFieldSignal::default(), true);
    }
    if unsupported {
        return match UnknownField::from_str(&raw_string(parameter)) {
            Some(field) => (bare_unknown_field(field), true),
            None => (UnknownFieldSignal::default(), true),
        };
    }
    if has_parameter && !parameter.is_some_and(is_null) {
        // A named parameter without the unsupported_parameter discriminator is
        // a contradictory or value-level claim.
        return (UnknownFieldSignal::default(), true);
    }
    for message in [
        raw_string(raw_field(object, "message")),
        raw_string(raw_field(object, "msg")),
    ] {
        if let Some(field) = unknown_field_from_prose(&message) {
            return (bare_unknown_field(field), false);
        }
    }
    (UnknownFieldSignal::default(), false)
}

fn signal_from_location(location: &RawValue) -> UnknownFieldSignal {
    let Some(items) = raw_array(location) else {
        return UnknownFieldSignal::default();
    };
    let items: &[Box<RawValue>] = match items.len() {
        1 => &items,
        2 | 4 => {
            if decoded_string(&items[0]).as_deref() != Some("body") {
                return UnknownFieldSignal::default();
            }
            &items[1..]
        }
        _ => return UnknownFieldSignal::default(),
    };
    if items.len() == 1 {
        let Some(field) = decoded_string(&items[0]).and_then(|name| UnknownField::from_str(&name))
        else {
            return UnknownFieldSignal::default();
        };
        if !field.top_level_located() {
            return UnknownFieldSignal::default();
        }
        return UnknownFieldSignal {
            field,
            location: UnknownFieldLocation::TopLevel,
            message_index: None,
        };
    }
    if items.len() != 3 || decoded_string(&items[0]).as_deref() != Some("messages") {
        return UnknownFieldSignal::default();
    }
    let Some(index) = decoded_go_int(&items[1]).and_then(|index| usize::try_from(index).ok())
    else {
        return UnknownFieldSignal::default();
    };
    let Some(field) = decoded_string(&items[2]).and_then(|name| UnknownField::from_str(&name))
    else {
        return UnknownFieldSignal::default();
    };
    if !field.assistant_history() {
        return UnknownFieldSignal::default();
    }
    UnknownFieldSignal {
        field,
        location: UnknownFieldLocation::AssistantMessage,
        message_index: Some(index),
    }
}

fn unknown_field_from_prose(message: &str) -> Option<UnknownField> {
    for prefix in [
        "Unknown parameter: ",
        "Unrecognized parameter: ",
        "Unsupported parameter: ",
    ] {
        if let Some(name) = message.strip_prefix(prefix) {
            if let Some(field) = UnknownField::from_str(name) {
                return Some(field);
            }
        }
    }
    None
}

const fn bare_unknown_field(field: UnknownField) -> UnknownFieldSignal {
    UnknownFieldSignal {
        field,
        location: UnknownFieldLocation::Bare,
        message_index: None,
    }
}

fn valid_optional_string(value: Option<&RawValue>) -> bool {
    match value {
        None => true,
        Some(raw) => is_null(raw) || decoded_string(raw).is_some(),
    }
}

fn decoded_string(raw: &RawValue) -> Option<String> {
    serde_json::from_str::<String>(raw.get()).ok()
}

/// Decode one JSON number exactly as Go's `encoding/json` decodes into `int`:
/// an optional `-`, decimal digits only, no fraction or exponent, and a value
/// that fits in `i64`. Go's `strconv.ParseInt("-0", 10, 64)` is integer zero, so
/// `-0` is accepted as zero; a typed floating parse would reject it.
fn decoded_go_int(raw: &RawValue) -> Option<i64> {
    let bytes = raw.get().trim().as_bytes();
    let (negative, digits) = match bytes {
        [b'-', digits @ ..] => (true, digits),
        digits => (false, digits),
    };
    if digits.is_empty() || !digits.iter().all(u8::is_ascii_digit) {
        return None;
    }
    let mut magnitude = 0_u64;
    for &digit in digits {
        magnitude = magnitude
            .checked_mul(10)?
            .checked_add(u64::from(digit - b'0'))?;
    }
    if !negative {
        return i64::try_from(magnitude).ok();
    }
    if magnitude == 0 {
        return Some(0);
    }
    if magnitude == (i64::MAX as u64) + 1 {
        return Some(i64::MIN);
    }
    i64::try_from(magnitude).ok().map(|value| -value)
}

fn raw_string(value: Option<&RawValue>) -> String {
    value.and_then(decoded_string).unwrap_or_default()
}

fn raw_field<'a>(object: &'a RawObject, name: &str) -> Option<&'a RawValue> {
    object.get(name).map(|value| value.as_ref())
}

fn non_null<'a>(object: &'a RawObject, name: &str) -> Option<&'a RawValue> {
    raw_field(object, name).filter(|value| !is_null(value))
}

fn is_null(raw: &RawValue) -> bool {
    raw.get().trim() == "null"
}

fn raw_object(raw: &RawValue) -> Option<RawObject> {
    serde_json::from_str::<RawObject>(raw.get()).ok()
}

fn raw_array(raw: &RawValue) -> Option<Vec<Box<RawValue>>> {
    serde_json::from_str::<Vec<Box<RawValue>>>(raw.get()).ok()
}

type RawObject = BTreeMap<String, Box<RawValue>>;

fn error_object(top: &RawObject) -> Option<RawObject> {
    let error = non_null(top, "error")?;
    raw_object(error)
}

enum StrictTop<'a> {
    Object(RawObject),
    /// Syntactically invalid JSON, or syntactically valid JSON that is not a
    /// root object. The existing reader keeps this raw text only for the legacy
    /// Chat context-phrase mapping, never as a message. It may be invalid UTF-8,
    /// exactly because Go's strict reader falls back on its byte-level
    /// `json.Valid` check.
    RawText(&'a [u8]),
    /// No strict object or applicable legacy raw text.
    Invalid,
}

fn strict_top(body: &[u8], allow_raw_text: bool) -> StrictTop<'_> {
    let Ok(text) = std::str::from_utf8(body) else {
        // Go's strict reader runs its duplicate/syntax scanner and `json.Valid`
        // on bytes: an invalid-UTF-8 body that is not valid JSON still reaches
        // the legacy phrase mapping. A syntactically valid JSON object stays
        // rejected because it is not valid Unicode, exactly like `ValidUnicode`.
        return if allow_raw_text && !go_json_valid(body) {
            StrictTop::RawText(body)
        } else {
            StrictTop::Invalid
        };
    };
    match StrictScanner::new(text).document() {
        Ok(()) => {}
        Err(_) => {
            // Go's strict reader keeps raw text for any strict rejection only
            // when the whole body is not valid JSON. Duplicate keys, invalid
            // Unicode escapes and excessive depth in an otherwise valid
            // document never become prose evidence.
            return if allow_raw_text && !go_json_valid(body) {
                StrictTop::RawText(body)
            } else {
                StrictTop::Invalid
            };
        }
    }
    let trimmed = text.trim_start_matches([' ', '\t', '\r', '\n']);
    if !trimmed.starts_with('{') {
        return if allow_raw_text {
            StrictTop::RawText(body)
        } else {
            StrictTop::Invalid
        };
    }
    match serde_json::from_str::<RawObject>(text) {
        Ok(object) => StrictTop::Object(object),
        Err(_) => {
            if allow_raw_text {
                StrictTop::RawText(body)
            } else {
                StrictTop::Invalid
            }
        }
    }
}

/// Byte-level JSON syntax check with the same accept/reject result as Go's
/// `encoding/json.Valid` for the legacy raw-text decision. Unlike the strict
/// evidence scanner it accepts invalid UTF-8 and unpaired `\u` escapes inside
/// strings, allows Go's 10000-container nesting bound, and never decodes a
/// value. Duplicate keys are valid JSON and stay valid here.
fn go_json_valid(raw: &[u8]) -> bool {
    let mut scanner = JsonValidity {
        raw,
        pos: 0,
        stack: Vec::new(),
    };
    scanner.document()
}

/// Go's `encoding/json` scanner bound. This is deliberately larger than the
/// evidence scanner's depth: at this point only syntactic JSON validity decides
/// whether a strict rejection may be interpreted as prose.
const GO_JSON_MAX_DEPTH: usize = 10_000;

struct JsonValidity<'a> {
    raw: &'a [u8],
    pos: usize,
    /// Expected closing bytes, innermost last. Only the length is meaningful as
    /// a depth bound; parsing itself is iterative so a hostile body cannot
    /// consume the thread stack.
    stack: Vec<u8>,
}

enum ValueStep {
    /// A container opened and its first member/key or element is next.
    Nested,
    /// One complete scalar or empty container was consumed.
    Complete,
}

impl<'a> JsonValidity<'a> {
    fn document(&mut self) -> bool {
        loop {
            match self.begin_value() {
                Some(ValueStep::Nested) => continue,
                Some(ValueStep::Complete) => {}
                None => return false,
            }
            // Close every container this value completed, stopping only for a
            // comma that introduces the next member or element.
            loop {
                self.space();
                let Some(close) = self.stack.last().copied() else {
                    return self.pos == self.raw.len();
                };
                match self.peek() {
                    Some(b',') => {
                        self.pos += 1;
                        self.space();
                        if close == b'}' && !self.key_colon() {
                            return false;
                        }
                        break;
                    }
                    Some(byte) if byte == close => {
                        self.pos += 1;
                        self.stack.pop();
                    }
                    _ => return false,
                }
            }
        }
    }

    fn begin_value(&mut self) -> Option<ValueStep> {
        self.space();
        match self.peek()? {
            b'{' => {
                if self.stack.len() >= GO_JSON_MAX_DEPTH {
                    return None;
                }
                self.pos += 1;
                self.stack.push(b'}');
                self.space();
                if self.peek() == Some(b'}') {
                    self.pos += 1;
                    self.stack.pop();
                    return Some(ValueStep::Complete);
                }
                self.key_colon().then_some(ValueStep::Nested)
            }
            b'[' => {
                if self.stack.len() >= GO_JSON_MAX_DEPTH {
                    return None;
                }
                self.pos += 1;
                self.stack.push(b']');
                self.space();
                if self.peek() == Some(b']') {
                    self.pos += 1;
                    self.stack.pop();
                    return Some(ValueStep::Complete);
                }
                Some(ValueStep::Nested)
            }
            b'"' => self.string().then_some(ValueStep::Complete),
            b't' => self.literal(b"true").then_some(ValueStep::Complete),
            b'f' => self.literal(b"false").then_some(ValueStep::Complete),
            b'n' => self.literal(b"null").then_some(ValueStep::Complete),
            b'-' | b'0'..=b'9' => self.number().then_some(ValueStep::Complete),
            _ => None,
        }
    }

    fn key_colon(&mut self) -> bool {
        self.space();
        if !self.string() {
            return false;
        }
        self.space();
        if self.peek() != Some(b':') {
            return false;
        }
        self.pos += 1;
        true
    }

    fn space(&mut self) {
        while matches!(self.peek(), Some(b' ' | b'\t' | b'\r' | b'\n')) {
            self.pos += 1;
        }
    }

    fn peek(&self) -> Option<u8> {
        self.raw.get(self.pos).copied()
    }

    fn string(&mut self) -> bool {
        if self.peek() != Some(b'"') {
            return false;
        }
        self.pos += 1;
        while let Some(byte) = self.peek() {
            match byte {
                b'"' => {
                    self.pos += 1;
                    return true;
                }
                b'\\' => {
                    self.pos += 1;
                    match self.peek() {
                        Some(b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't') => {
                            self.pos += 1;
                        }
                        Some(b'u') => {
                            self.pos += 1;
                            for _ in 0..4 {
                                if !matches!(
                                    self.peek(),
                                    Some(b'0'..=b'9' | b'a'..=b'f' | b'A'..=b'F')
                                ) {
                                    return false;
                                }
                                self.pos += 1;
                            }
                        }
                        _ => return false,
                    }
                }
                0x00..=0x1f => return false,
                // Go's scanner accepts any other byte, including invalid UTF-8.
                _ => self.pos += 1,
            }
        }
        false
    }

    fn literal(&mut self, text: &[u8]) -> bool {
        let Some(rest) = self.raw.get(self.pos..self.pos + text.len()) else {
            return false;
        };
        if rest != text {
            return false;
        }
        self.pos += text.len();
        true
    }

    fn number(&mut self) -> bool {
        if self.peek() == Some(b'-') {
            self.pos += 1;
        }
        match self.peek() {
            Some(b'0') => self.pos += 1,
            Some(b'1'..=b'9') => {
                self.pos += 1;
                while matches!(self.peek(), Some(b'0'..=b'9')) {
                    self.pos += 1;
                }
            }
            _ => return false,
        }
        if self.peek() == Some(b'.') {
            self.pos += 1;
            if !matches!(self.peek(), Some(b'0'..=b'9')) {
                return false;
            }
            while matches!(self.peek(), Some(b'0'..=b'9')) {
                self.pos += 1;
            }
        }
        if matches!(self.peek(), Some(b'e' | b'E')) {
            self.pos += 1;
            if matches!(self.peek(), Some(b'+' | b'-')) {
                self.pos += 1;
            }
            if !matches!(self.peek(), Some(b'0'..=b'9')) {
                return false;
            }
            while matches!(self.peek(), Some(b'0'..=b'9')) {
                self.pos += 1;
            }
        }
        true
    }
}

/// Why strict validation rejected one document. Only a syntax failure opens
/// the existing legacy raw-text branch for a rejected document.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum ScanFailure {
    Syntax,
    DuplicateKey,
    TooDeep,
    InvalidUnicode,
}

/// Strict syntax and duplicate-key scanner matching the existing bounded
/// failure reader. Keys are compared after escape decoding, so an escaped alias
/// cannot hide a duplicate.
struct StrictScanner<'a> {
    rest: &'a str,
}

impl<'a> StrictScanner<'a> {
    fn new(text: &'a str) -> Self {
        Self { rest: text }
    }

    fn document(mut self) -> Result<(), ScanFailure> {
        self.value(1)?;
        self.space();
        if self.rest.is_empty() {
            Ok(())
        } else {
            Err(ScanFailure::Syntax)
        }
    }

    fn space(&mut self) {
        self.rest = self.rest.trim_start_matches([' ', '\t', '\r', '\n']);
    }

    fn peek(&self) -> Option<u8> {
        self.rest.as_bytes().first().copied()
    }

    fn take(&mut self, byte: u8) -> bool {
        if self.peek() == Some(byte) {
            self.rest = &self.rest[1..];
            true
        } else {
            false
        }
    }

    fn value(&mut self, depth: usize) -> Result<(), ScanFailure> {
        self.space();
        match self.peek() {
            Some(b'{') => self.object(depth),
            Some(b'[') => self.array(depth),
            Some(b'"') => self.string().map(|_| ()),
            Some(b't') => self.literal("true"),
            Some(b'f') => self.literal("false"),
            Some(b'n') => self.literal("null"),
            Some(b'-' | b'0'..=b'9') => self.number(),
            _ => Err(ScanFailure::Syntax),
        }
    }

    fn object(&mut self, depth: usize) -> Result<(), ScanFailure> {
        // Only containers consume the shared nesting bound. A scalar in the
        // innermost allowed container must still be accepted.
        if depth > MAX_JSON_DEPTH {
            return Err(ScanFailure::TooDeep);
        }
        if !self.take(b'{') {
            return Err(ScanFailure::Syntax);
        }
        self.space();
        if self.take(b'}') {
            return Ok(());
        }
        let mut keys = HashSet::new();
        loop {
            self.space();
            let key = self.string()?;
            if !keys.insert(key) {
                return Err(ScanFailure::DuplicateKey);
            }
            self.space();
            if !self.take(b':') {
                return Err(ScanFailure::Syntax);
            }
            self.value(depth + 1)?;
            self.space();
            if self.take(b',') {
                continue;
            }
            if self.take(b'}') {
                return Ok(());
            }
            return Err(ScanFailure::Syntax);
        }
    }

    fn array(&mut self, depth: usize) -> Result<(), ScanFailure> {
        if depth > MAX_JSON_DEPTH {
            return Err(ScanFailure::TooDeep);
        }
        if !self.take(b'[') {
            return Err(ScanFailure::Syntax);
        }
        self.space();
        if self.take(b']') {
            return Ok(());
        }
        loop {
            self.value(depth + 1)?;
            self.space();
            if self.take(b',') {
                continue;
            }
            if self.take(b']') {
                return Ok(());
            }
            return Err(ScanFailure::Syntax);
        }
    }

    fn literal(&mut self, text: &str) -> Result<(), ScanFailure> {
        let Some(rest) = self.rest.strip_prefix(text) else {
            return Err(ScanFailure::Syntax);
        };
        self.rest = rest;
        Ok(())
    }

    fn number(&mut self) -> Result<(), ScanFailure> {
        let bytes = self.rest.as_bytes();
        let mut index = 0;
        if bytes.first() == Some(&b'-') {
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
            _ => return Err(ScanFailure::Syntax),
        }
        if bytes.get(index) == Some(&b'.') {
            index += 1;
            let start = index;
            while matches!(bytes.get(index), Some(b'0'..=b'9')) {
                index += 1;
            }
            if index == start {
                return Err(ScanFailure::Syntax);
            }
        }
        if matches!(bytes.get(index), Some(b'e' | b'E')) {
            index += 1;
            if matches!(bytes.get(index), Some(b'+' | b'-')) {
                index += 1;
            }
            let start = index;
            while matches!(bytes.get(index), Some(b'0'..=b'9')) {
                index += 1;
            }
            if index == start {
                return Err(ScanFailure::Syntax);
            }
        }
        self.rest = &self.rest[index..];
        Ok(())
    }

    fn string(&mut self) -> Result<String, ScanFailure> {
        if !self.take(b'"') {
            return Err(ScanFailure::Syntax);
        }
        let mut out = String::new();
        let mut raw_start = 0;
        let mut index = 0;
        let bytes = self.rest.as_bytes();
        while index < bytes.len() {
            match bytes[index] {
                b'"' => {
                    if raw_start < index {
                        out.push_str(self.rest.get(raw_start..index).ok_or(ScanFailure::Syntax)?);
                    }
                    self.rest = self.rest.get(index + 1..).ok_or(ScanFailure::Syntax)?;
                    return Ok(out);
                }
                b'\\' => {
                    if raw_start < index {
                        out.push_str(self.rest.get(raw_start..index).ok_or(ScanFailure::Syntax)?);
                    }
                    let escape = *bytes.get(index + 1).ok_or(ScanFailure::Syntax)?;
                    match escape {
                        b'"' => {
                            out.push('"');
                            index += 2;
                        }
                        b'\\' => {
                            out.push('\\');
                            index += 2;
                        }
                        b'/' => {
                            out.push('/');
                            index += 2;
                        }
                        b'b' => {
                            out.push('\u{8}');
                            index += 2;
                        }
                        b'f' => {
                            out.push('\u{c}');
                            index += 2;
                        }
                        b'n' => {
                            out.push('\n');
                            index += 2;
                        }
                        b'r' => {
                            out.push('\r');
                            index += 2;
                        }
                        b't' => {
                            out.push('\t');
                            index += 2;
                        }
                        b'u' => {
                            let (character, consumed) = decode_unicode_escape(
                                self.rest.get(index..).ok_or(ScanFailure::Syntax)?,
                            )?;
                            out.push(character);
                            index += consumed;
                        }
                        _ => return Err(ScanFailure::Syntax),
                    }
                    raw_start = index;
                }
                0x00..=0x1f => return Err(ScanFailure::Syntax),
                _ => index += 1,
            }
        }
        Err(ScanFailure::Syntax)
    }
}

fn decode_unicode_escape(text: &str) -> Result<(char, usize), ScanFailure> {
    let bytes = text.as_bytes();
    if bytes.first() != Some(&b'\\') || bytes.get(1) != Some(&b'u') {
        return Err(ScanFailure::Syntax);
    }
    let high =
        decode_hex4(text.get(2..6).ok_or(ScanFailure::Syntax)?).ok_or(ScanFailure::Syntax)?;
    if (0xd800..=0xdbff).contains(&high) {
        if bytes.get(6) != Some(&b'\\') || bytes.get(7) != Some(&b'u') {
            return Err(ScanFailure::InvalidUnicode);
        }
        let low =
            decode_hex4(text.get(8..12).ok_or(ScanFailure::Syntax)?).ok_or(ScanFailure::Syntax)?;
        if !(0xdc00..=0xdfff).contains(&low) {
            return Err(ScanFailure::InvalidUnicode);
        }
        let scalar = 0x1_0000 + ((high - 0xd800) << 10) + (low - 0xdc00);
        char::from_u32(scalar)
            .map(|character| (character, 12))
            .ok_or(ScanFailure::InvalidUnicode)
    } else if (0xdc00..=0xdfff).contains(&high) {
        Err(ScanFailure::InvalidUnicode)
    } else {
        char::from_u32(high)
            .map(|character| (character, 6))
            .ok_or(ScanFailure::InvalidUnicode)
    }
}

fn decode_hex4(text: &str) -> Option<u32> {
    let bytes = text.as_bytes();
    if bytes.len() < 4 {
        return None;
    }
    let mut value = 0_u32;
    for &byte in &bytes[..4] {
        value = (value << 4)
            | match byte {
                b'0'..=b'9' => u32::from(byte - b'0'),
                b'a'..=b'f' => u32::from(byte - b'a') + 10,
                b'A'..=b'F' => u32::from(byte - b'A') + 10,
                _ => return None,
            };
    }
    Some(value)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::Value;

    fn raw_usage_text(evidence: &ErrorUnitEvidence) -> Option<&str> {
        evidence
            .raw_usage
            .as_ref()
            .map(|usage| usage.as_raw().get())
    }

    fn unit<'a>(
        protocol: Protocol,
        origin: FailureOrigin,
        status: u16,
        body: &'a [u8],
    ) -> ErrorUnit<'a> {
        ErrorUnit {
            protocol,
            origin,
            status,
            event: None,
            provisional: false,
            body,
        }
    }

    fn http(protocol: Protocol, status: u16, body: &str) -> ErrorUnitEvidence {
        project_error_unit(unit(
            protocol,
            FailureOrigin::HttpResponse,
            status,
            body.as_bytes(),
        ))
        .expect("bounded body")
    }

    fn frame(protocol: Protocol, event: Option<&str>, body: &str) -> ErrorUnitEvidence {
        project_error_unit(ErrorUnit {
            protocol,
            origin: FailureOrigin::StreamFrame,
            status: 200,
            event,
            provisional: false,
            body: body.as_bytes(),
        })
        .expect("bounded frame")
    }

    fn success_body(protocol: Protocol, body: &str) -> ErrorUnitEvidence {
        project_error_unit(unit(
            protocol,
            FailureOrigin::SuccessBody,
            200,
            body.as_bytes(),
        ))
        .expect("bounded body")
    }

    fn assert_class(evidence: &ErrorUnitEvidence, class: FailureClass, kind: FailureEvidence) {
        assert_eq!((evidence.class, evidence.evidence), (class, kind));
    }

    #[test]
    fn http_status_matrix_matches_the_go_baseline() {
        let body = r#"{"error":{"message":"synthetic unrelated"}}"#;
        for (status, class) in [
            (400, FailureClass::None),
            (401, FailureClass::Unknown401),
            (402, FailureClass::Unknown402),
            (403, FailureClass::Unknown403),
            (404, FailureClass::Unknown404),
            (408, FailureClass::Temporary),
            (409, FailureClass::None),
            (422, FailureClass::None),
            (429, FailureClass::RateLimit),
            (500, FailureClass::Temporary),
            (529, FailureClass::Temporary),
            (599, FailureClass::Temporary),
        ] {
            let evidence = http(Protocol::OpenAiChat, status, body);
            let kind = if class == FailureClass::None {
                FailureEvidence::None
            } else {
                FailureEvidence::HttpStatus
            };
            assert_class(&evidence, class, kind);
            assert_eq!(status, evidence.status);
            assert_eq!(evidence.origin, FailureOrigin::HttpResponse);
            assert_eq!(
                evidence.ambiguous_403,
                status == 403,
                "only an actual 403 is ambiguous: {status}"
            );
            assert!(evidence.upstream_message.is_some());
        }
    }

    #[test]
    fn chat_context_and_declared_stream_frames_keep_candidate_and_message() {
        let context = http(
            Protocol::OpenAiChat,
            413,
            r#"{"error":{"code":"context_length_exceeded","message":"synthetic context"}}"#,
        );
        assert_class(
            &context,
            FailureClass::Context,
            FailureEvidence::ChatProtocol,
        );
        assert!(context.context_overflow);
        assert_eq!(
            context.upstream_message.as_deref(),
            Some("synthetic context")
        );

        let phrase = http(
            Protocol::OpenAiChat,
            413,
            r#"{"error":{"message":"maximum context length synthetic"}}"#,
        );
        assert_class(&phrase, FailureClass::None, FailureEvidence::None);
        assert!(phrase.context_overflow);

        let body_size = http(
            Protocol::OpenAiChat,
            413,
            r#"{"error":{"code":"request_too_large","message":"Request body too large: too many tokens"}}"#,
        );
        assert_class(&body_size, FailureClass::None, FailureEvidence::None);
        assert!(!body_size.context_overflow);

        let string_error = http(
            Protocol::OpenAiChat,
            413,
            r#"{"error":"maximum context length","prompt":"unrelated"}"#,
        );
        assert!(string_error.context_overflow);
        assert_eq!(
            string_error.upstream_message.as_deref(),
            Some("maximum context length")
        );

        let non_string = http(
            Protocol::OpenAiChat,
            413,
            r#"{"error":{"message":7},"prompt":"maximum context length"}"#,
        );
        assert!(!non_string.context_overflow);

        let rate = frame(
            Protocol::OpenAiChat,
            None,
            r#"{"error":{"code":429,"message":"synthetic rate"}}"#,
        );
        assert_class(
            &rate,
            FailureClass::RateLimit,
            FailureEvidence::ChatProtocol,
        );
        assert_eq!(rate.chat_status_candidate, Some(429));
        assert!(rate.declared);
        assert_eq!(rate.upstream_message.as_deref(), Some("synthetic rate"));

        let string_code = frame(Protocol::OpenAiChat, None, r#"{"error":{"code":"503"}}"#);
        assert_class(
            &string_code,
            FailureClass::Temporary,
            FailureEvidence::ChatProtocol,
        );
        assert_eq!(string_code.chat_status_candidate, Some(503));

        let ordinary_400 = frame(Protocol::OpenAiChat, None, r#"{"error":{"code":400}}"#);
        assert_class(&ordinary_400, FailureClass::None, FailureEvidence::None);
        assert_eq!(ordinary_400.chat_status_candidate, Some(400));
        assert!(ordinary_400.declared);

        for rejected in [
            r#"{"error":{"code":"opaque","message":"503 synthetic"}}"#,
            r#"{"error":{"code":503.0}}"#,
            r#"{"error":{"code":5.03e2}}"#,
            r#"{"error":{"code":"503 unavailable"}}"#,
            r#"{"error":{"message":"429"}}"#,
            r#"{"code":503,"error":{}}"#,
            r#"{"error":{"status":503}}"#,
            r#"{"error":"503"}"#,
        ] {
            let evidence = frame(Protocol::OpenAiChat, None, rejected);
            assert_class(&evidence, FailureClass::None, FailureEvidence::None);
            assert_eq!(evidence.chat_status_candidate, None, "{rejected}");
        }

        // The exact candidate survives even when it is outside the finite
        // Chat declaration set; the caller still owns that decision.
        let out_of_range = frame(Protocol::OpenAiChat, None, r#"{"error":{"code":600}}"#);
        assert_class(&out_of_range, FailureClass::None, FailureEvidence::None);
        assert_eq!(out_of_range.chat_status_candidate, Some(600));

        let duplicate = frame(
            Protocol::OpenAiChat,
            None,
            r#"{"error":{"code":400,"code":503}}"#,
        );
        assert_class(&duplicate, FailureClass::None, FailureEvidence::None);
        assert_eq!(duplicate.chat_status_candidate, None);
    }

    #[test]
    fn native_shape_rules_and_veto_precedence_match_the_go_baseline() {
        let responses_context = http(
            Protocol::OpenAiResponses,
            400,
            r#"{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"synthetic"}}"#,
        );
        assert_class(
            &responses_context,
            FailureClass::Context,
            FailureEvidence::NativeProtocol,
        );
        assert!(responses_context.context_overflow);

        let content_beats_generic = http(
            Protocol::OpenAiResponses,
            400,
            r#"{"error":{"code":"server_error","type":"content_policy_violation","message":"synthetic"}}"#,
        );
        assert_class(
            &content_beats_generic,
            FailureClass::Content,
            FailureEvidence::NativeProtocol,
        );

        let request_type_falls_to_code = http(
            Protocol::OpenAiResponses,
            400,
            r#"{"error":{"type":"invalid_request_error","code":"model_not_found"}}"#,
        );
        assert_class(
            &request_type_falls_to_code,
            FailureClass::Model,
            FailureEvidence::NativeProtocol,
        );

        let response_403 = http(
            Protocol::OpenAiResponses,
            403,
            r#"{"error":{"type":"permission_error","code":"invalid_api_key"}}"#,
        );
        assert_class(
            &response_403,
            FailureClass::Unknown401,
            FailureEvidence::NativeProtocol,
        );
        assert!(!response_403.ambiguous_403);

        let account_type_with_auth_code = http(
            Protocol::OpenAiResponses,
            403,
            r#"{"error":{"type":"account_deactivated","code":"invalid_api_key"}}"#,
        );
        assert_class(
            &account_type_with_auth_code,
            FailureClass::Unknown403,
            FailureEvidence::NativeProtocol,
        );
        assert!(!account_type_with_auth_code.ambiguous_403);

        let account_403 = http(
            Protocol::OpenAiResponses,
            403,
            r#"{"error":{"type":"account_deactivated"}}"#,
        );
        assert_class(
            &account_403,
            FailureClass::Unknown403,
            FailureEvidence::NativeProtocol,
        );
        assert!(!account_403.ambiguous_403);

        let messages_permission = http(
            Protocol::AnthropicMessages,
            403,
            r#"{"type":"error","error":{"type":"permission_error"}}"#,
        );
        assert_class(
            &messages_permission,
            FailureClass::Unknown403,
            FailureEvidence::NativeProtocol,
        );
        assert!(messages_permission.ambiguous_403);

        let messages_200 = frame(
            Protocol::AnthropicMessages,
            Some("error"),
            r#"{"type":"error","error":{"type":"permission_error"}}"#,
        );
        assert_class(
            &messages_200,
            FailureClass::Unknown403,
            FailureEvidence::NativeProtocol,
        );
        assert!(!messages_200.ambiguous_403);

        let gemini_failed_precondition = http(
            Protocol::Gemini,
            400,
            r#"{"error":{"code":400,"status":"FAILED_PRECONDITION"}}"#,
        );
        assert_class(
            &gemini_failed_precondition,
            FailureClass::None,
            FailureEvidence::None,
        );

        let gemini_body_status = http(
            Protocol::Gemini,
            500,
            r#"{"error":{"code":200,"status":"UNAVAILABLE"}}"#,
        );
        assert_class(
            &gemini_body_status,
            FailureClass::Temporary,
            FailureEvidence::NativeProtocol,
        );

        let ollama = http(Protocol::Ollama, 401, r#"{"error":"synthetic ollama"}"#);
        assert_class(
            &ollama,
            FailureClass::Unknown401,
            FailureEvidence::HttpStatus,
        );
        assert_eq!(ollama.upstream_message.as_deref(), Some("synthetic ollama"));

        let invalid_top_type = http(
            Protocol::OpenAiResponses,
            401,
            r#"{"type":[],"error":{"code":"content_policy_violation"}}"#,
        );
        assert_class(
            &invalid_top_type,
            FailureClass::Unknown401,
            FailureEvidence::HttpStatus,
        );

        let invalid_code = http(
            Protocol::OpenAiResponses,
            401,
            r#"{"error":{"type":"authentication_error","code":[]}}"#,
        );
        assert_class(
            &invalid_code,
            FailureClass::Unknown401,
            FailureEvidence::HttpStatus,
        );

        let messages_without_type = http(
            Protocol::AnthropicMessages,
            401,
            r#"{"error":{"type":"authentication_error"}}"#,
        );
        assert_class(
            &messages_without_type,
            FailureClass::Unknown401,
            FailureEvidence::HttpStatus,
        );

        let gemini_with_messages_shape = http(
            Protocol::Gemini,
            401,
            r#"{"type":"error","error":{"type":"authentication_error"}}"#,
        );
        assert_class(
            &gemini_with_messages_shape,
            FailureClass::Unknown401,
            FailureEvidence::HttpStatus,
        );

        let ollama_with_gemini_shape = http(
            Protocol::Ollama,
            401,
            r#"{"error":{"code":401,"status":"UNAUTHENTICATED"}}"#,
        );
        assert_class(
            &ollama_with_gemini_shape,
            FailureClass::Unknown401,
            FailureEvidence::HttpStatus,
        );

        let combined = success_body(
            Protocol::OpenAiResponses,
            r#"{"type":"error","error":{"code":"server_error"}}"#,
        );
        assert_class(&combined, FailureClass::None, FailureEvidence::None);
        assert!(combined.declared);
    }

    #[test]
    fn context_and_body_size_evidence_keep_the_legacy_boundaries() {
        for (protocol, status, body, class, want) in [
            (
                Protocol::OpenAiChat,
                413,
                r#"{"error":{"code":"request_too_large","message":"synthetic"}}"#,
                FailureClass::None,
                false,
            ),
            (
                Protocol::OpenAiChat,
                413,
                r#"{"error":{"type":"request_too_large","message":"maximum context length"}}"#,
                FailureClass::None,
                false,
            ),
            (
                Protocol::OpenAiChat,
                413,
                r#"{"error":{"message":"Request body too large: too many tokens in uploaded payload"}}"#,
                FailureClass::None,
                false,
            ),
            (
                Protocol::OpenAiResponses,
                413,
                r#"{"error":{"type":"invalid_request_error","code":"request_too_large","message":"synthetic"}}"#,
                FailureClass::Request,
                false,
            ),
            (
                Protocol::OpenAiResponses,
                413,
                r#"{"error":{"code":"context_length_exceeded","message":"synthetic"}}"#,
                FailureClass::Context,
                true,
            ),
            (
                Protocol::AnthropicMessages,
                413,
                r#"{"type":"error","error":{"type":"request_too_large","message":"synthetic"}}"#,
                FailureClass::Request,
                false,
            ),
        ] {
            let evidence = http(protocol, status, body);
            assert_class(
                &evidence,
                class,
                if class == FailureClass::None {
                    FailureEvidence::None
                } else {
                    FailureEvidence::NativeProtocol
                },
            );
            assert_eq!(evidence.context_overflow, want, "{body}");
        }

        let context_on_402 = http(
            Protocol::OpenAiChat,
            402,
            r#"{"error":{"code":"context_length_exceeded"}}"#,
        );
        assert_class(
            &context_on_402,
            FailureClass::Context,
            FailureEvidence::ChatProtocol,
        );
        assert!(!context_on_402.context_overflow);

        let non_object = http(Protocol::OpenAiChat, 413, r#""maximum context length""#);
        assert_class(&non_object, FailureClass::None, FailureEvidence::None);
        assert!(non_object.context_overflow);

        let malformed = http(Protocol::OpenAiChat, 413, "maximum context length");
        assert_class(&malformed, FailureClass::None, FailureEvidence::None);
        assert!(malformed.context_overflow);
        assert_eq!(malformed.upstream_message, None);
    }

    #[test]
    fn quota_and_rate_signals_never_change_the_ordinary_class() {
        let quota = http(
            Protocol::OpenAiChat,
            429,
            r#"{"error":{"code":"insufficient_quota"}}"#,
        );
        assert_class(&quota, FailureClass::RateLimit, FailureEvidence::HttpStatus);
        assert!(quota.quota_signal);
        assert!(!quota.rate_limit_signal);

        let mixed = http(
            Protocol::OpenAiChat,
            429,
            r#"{"error":{"code":"rate_limit_exceeded","type":"insufficient_quota"}}"#,
        );
        assert!(mixed.quota_signal);
        assert!(!mixed.rate_limit_signal);

        let nested_quota = http(
            Protocol::OpenAiChat,
            429,
            r#"{"code":"rate_limit_exceeded","error":{"code":"billing_hard_limit_reached"}}"#,
        );
        assert!(nested_quota.quota_signal);
        assert!(!nested_quota.rate_limit_signal);

        let context_veto = http(
            Protocol::OpenAiChat,
            429,
            r#"{"error":{"code":"context_length_exceeded","type":"billing_error"}}"#,
        );
        assert_class(
            &context_veto,
            FailureClass::Context,
            FailureEvidence::ChatProtocol,
        );
        assert!(!context_veto.quota_signal);

        let payment = http(
            Protocol::OpenAiChat,
            402,
            r#"{"error":{"code":"insufficient_quota"}}"#,
        );
        assert_class(
            &payment,
            FailureClass::Unknown402,
            FailureEvidence::HttpStatus,
        );
        assert!(payment.quota_signal);

        let request_status = http(
            Protocol::OpenAiChat,
            400,
            r#"{"error":{"code":"insufficient_quota"}}"#,
        );
        assert_class(&request_status, FailureClass::None, FailureEvidence::None);
        assert!(!request_status.quota_signal);

        let server_status = http(
            Protocol::OpenAiChat,
            500,
            r#"{"error":{"code":"insufficient_quota"}}"#,
        );
        assert_class(
            &server_status,
            FailureClass::Temporary,
            FailureEvidence::HttpStatus,
        );
        assert!(!server_status.quota_signal);

        let plain_rate = http(
            Protocol::OpenAiChat,
            429,
            r#"{"error":{"code":"rate_limit_exceeded"}}"#,
        );
        assert!(plain_rate.rate_limit_signal);
        assert!(!plain_rate.quota_signal);
    }

    #[test]
    fn insufficient_credits_shape_requires_one_owning_object() {
        let exact = format!(
            r#"{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"{INSUFFICIENT_CREDITS_TYPE}","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}"#
        );
        let nested = format!(
            r#"{{"error":{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"{INSUFFICIENT_CREDITS_TYPE}","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}}}"#
        );
        for body in [exact.as_str(), nested.as_str()] {
            let evidence = http(Protocol::OpenAiChat, 400, body);
            assert!(evidence.insufficient_credits_shape, "{body}");
            assert_class(&evidence, FailureClass::None, FailureEvidence::None);
        }

        // The payload shape is independent of the caller's status gate: the
        // actual 429 status keeps its ordinary rate-limit class and evidence.
        let wrong_status = http(Protocol::OpenAiChat, 429, &exact);
        assert!(wrong_status.insufficient_credits_shape);
        assert_class(
            &wrong_status,
            FailureClass::RateLimit,
            FailureEvidence::HttpStatus,
        );

        // A nested object the Go reader does not inspect never participates.
        for body in [
            format!(
                r#"{{"response":{{"error":{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"{INSUFFICIENT_CREDITS_TYPE}","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}}}}}"#
            ),
            format!(
                r#"{{"detail":[{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"{INSUFFICIENT_CREDITS_TYPE}","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}]}}"#
            ),
        ] {
            assert!(!http(Protocol::OpenAiChat, 400, &body).insufficient_credits_shape);
        }

        // Split objects never combine members.
        for body in [
            format!(
                r#"{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"{INSUFFICIENT_CREDITS_TYPE}","error":{{"message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}}}"#
            ),
            format!(
                r#"{{"message":"{INSUFFICIENT_CREDITS_MESSAGE}","error":{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"{INSUFFICIENT_CREDITS_TYPE}"}}}}"#
            ),
            format!(
                r#"{{"code":"{INSUFFICIENT_CREDITS_CODE}","error":{{"type":"{INSUFFICIENT_CREDITS_TYPE}","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}}}"#
            ),
        ] {
            assert!(
                !http(Protocol::OpenAiChat, 400, &body).insufficient_credits_shape,
                "{body}"
            );
        }

        // Every member is required exactly; a near miss, a non-string, a null
        // or an empty message proves nothing.
        for body in [
            format!(
                r#"{{"code":"INVALID","type":"{INSUFFICIENT_CREDITS_TYPE}","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}"#
            ),
            format!(
                r#"{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"other","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}"#
            ),
            format!(
                r#"{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"{INSUFFICIENT_CREDITS_TYPE}","message":"other"}}"#
            ),
            format!(
                r#"{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"{INSUFFICIENT_CREDITS_TYPE}"}}"#
            ),
            format!(
                r#"{{"code":null,"type":"{INSUFFICIENT_CREDITS_TYPE}","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}"#
            ),
            format!(
                r#"{{"code":7,"type":"{INSUFFICIENT_CREDITS_TYPE}","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}"#
            ),
            format!(
                r#"{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":["{INSUFFICIENT_CREDITS_TYPE}"],"message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}"#
            ),
            format!(
                r#"{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"{INSUFFICIENT_CREDITS_TYPE}","message":""}}"#
            ),
        ] {
            assert!(
                !http(Protocol::OpenAiChat, 400, &body).insufficient_credits_shape,
                "{body}"
            );
        }

        // Only an actual HTTP rejection owns this non-2xx evidence.
        assert!(!success_body(Protocol::OpenAiChat, &exact).insufficient_credits_shape);
        assert!(!frame(Protocol::OpenAiChat, Some("error"), &exact).insufficient_credits_shape);

        // Escaped spellings are decoded strings, exactly like the Go reader.
        let escaped = format!(
            r#"{{"code":"\u0042AD_REQUEST","type":"{INSUFFICIENT_CREDITS_TYPE}","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}"#
        );
        assert!(http(Protocol::OpenAiChat, 400, &escaped).insufficient_credits_shape);

        // The strict reader rejects duplicate keys before any shape evidence.
        let duplicate = format!(
            r#"{{"code":"{INSUFFICIENT_CREDITS_CODE}","type":"{INSUFFICIENT_CREDITS_TYPE}","type":"{INSUFFICIENT_CREDITS_TYPE}","message":"{INSUFFICIENT_CREDITS_MESSAGE}"}}"#
        );
        assert!(!http(Protocol::OpenAiChat, 400, &duplicate).insufficient_credits_shape);
    }

    #[test]
    fn unknown_field_signal_keeps_only_the_allowlisted_name_and_location() {
        for (status, body, field, location, index) in [
            (
                422,
                r#"{"detail":[{"type":"extra_forbidden","loc":["body","store"],"msg":"Extra inputs are not permitted","input":false}]}"#,
                UnknownField::Store,
                UnknownFieldLocation::TopLevel,
                None,
            ),
            (
                422,
                r#"{"detail":[{"type":"extra_forbidden","loc":["prompt_cache_key"]}]}"#,
                UnknownField::PromptCacheKey,
                UnknownFieldLocation::TopLevel,
                None,
            ),
            (
                400,
                r#"{"error":{"type":"extra_forbidden","loc":["body","safety_identifier"]}}"#,
                UnknownField::SafetyIdentifier,
                UnknownFieldLocation::TopLevel,
                None,
            ),
            (
                400,
                r#"{"error":{"code":"unsupported_parameter","param":"stream_options"}}"#,
                UnknownField::StreamOptions,
                UnknownFieldLocation::Bare,
                None,
            ),
            (
                422,
                r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",3,"reasoning_content"]}]}"#,
                UnknownField::ReasoningContent,
                UnknownFieldLocation::AssistantMessage,
                Some(3),
            ),
            (
                422,
                r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"reasoning"]}]}"#,
                UnknownField::Reasoning,
                UnknownFieldLocation::AssistantMessage,
                Some(0),
            ),
            (
                422,
                r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",-0,"reasoning_content"]}]}"#,
                UnknownField::ReasoningContent,
                UnknownFieldLocation::AssistantMessage,
                Some(0),
            ),
            (
                422,
                r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",9223372036854775807,"reasoning_content"]}]}"#,
                UnknownField::ReasoningContent,
                UnknownFieldLocation::AssistantMessage,
                Some(9_223_372_036_854_775_807),
            ),
        ] {
            let evidence = http(Protocol::OpenAiChat, status, body);
            assert_eq!(
                evidence.unknown_field,
                UnknownFieldSignal {
                    field,
                    location,
                    message_index: index,
                },
                "{body}"
            );
            assert_class(&evidence, FailureClass::None, FailureEvidence::None);
            assert_eq!(evidence.raw_usage, None);
        }

        for body in [
            r#"{"error":{"type":"extra_forbidden","loc":["body","reasoning_content"]}}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"safety_identifier"]}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages","zero","reasoning_content"]}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",-1,"reasoning_content"]}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",1.0,"reasoning_content"]}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",1e2,"reasoning_content"]}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",-0.0,"reasoning_content"]}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",9223372036854775808,"reasoning_content"]}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"tool_calls",1,"reasoning_content"]}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body","body","store"]}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body",7]}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","msg":"Extra inputs are not permitted"}]}"#,
            r#"{"error":{"message":"Unsupported parameter: service_tier"}}"#,
            r#"{"error":{"type":"value_error","loc":["body","store"],"msg":"Input should be a valid boolean"}}"#,
            r#"{"detail":[{"type":"value_error","loc":["body","store"],"msg":"Unsupported parameter: store"}]}"#,
            r#"{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"store"],"msg":"Unsupported parameter: store"}]}"#,
            r#"{"error":{"code":"unsupported_parameter","param":"service_tier"}}"#,
            r#"{"error":{"type":"extra_forbidden","loc":["body","store"]},"error":{}}"#,
        ] {
            let status = 400;
            assert!(
                http(Protocol::OpenAiChat, status, body)
                    .unknown_field
                    .is_zero(),
                "{body}"
            );
        }

        let unknown_status = http(
            Protocol::OpenAiChat,
            429,
            r#"{"error":{"type":"extra_forbidden","loc":["body","store"]}}"#,
        );
        assert!(unknown_status.unknown_field.is_zero());

        let stream = frame(
            Protocol::OpenAiChat,
            None,
            r#"{"error":{"code":"unsupported_parameter","param":"stream_options"}}"#,
        );
        assert_eq!(
            stream.unknown_field,
            UnknownFieldSignal {
                field: UnknownField::StreamOptions,
                location: UnknownFieldLocation::Bare,
                message_index: None,
            }
        );

        for body in [
            r#"{"error":{"type":"invalid_value","code":"unsupported_parameter","param":"stream_options"}}"#,
            r#"{"error":{"code":"unsupported_parameter","param":"stream_options","loc":["body","nested","stream_options"]}}"#,
        ] {
            assert!(
                frame(Protocol::OpenAiChat, None, body)
                    .unknown_field
                    .is_zero(),
                "{body}"
            );
        }
        assert!(frame(
            Protocol::OpenAiChat,
            None,
            r#"{"error":{"code":"unsupported_parameter","param":"service_tier"}}"#,
        )
        .unknown_field
        .is_zero());
    }

    #[test]
    fn bounded_transient_message_uses_only_protocol_owned_shapes() {
        for (body, want) in [
            (
                r#"{"error":{"message":"chat boom","type":"invalid_request_error"}}"#,
                Some("chat boom"),
            ),
            (r#"{"error":"ollama boom"}"#, Some("ollama boom")),
            (
                r#"{"type":"response.failed","response":{"error":{"message":"responses boom"}}}"#,
                Some("responses boom"),
            ),
            (
                r#"{"type":"error","message":"responses event boom"}"#,
                Some("responses event boom"),
            ),
            (
                r#"{"type":"error","error":{"type":"overloaded_error","message":"messages boom"}}"#,
                Some("messages boom"),
            ),
            (
                r#"{"error":{"code":429,"message":"gemini boom","status":"RESOURCE_EXHAUSTED"}}"#,
                Some("gemini boom"),
            ),
            (
                r#"{"response":{"error":{"message":"nested boom"}}}"#,
                Some("nested boom"),
            ),
            (r#"{"message":"not a protocol error object"}"#, None),
            (r#"{"error":{"code":400}}"#, None),
            (r#"{"error":{"message":""}}"#, None),
            (r#"{"error":{"message":12}}"#, None),
            (r#"{"error":null}"#, None),
            (r#""boom""#, None),
            (r#"[{"error":{"message":"boom"}}]"#, None),
            (r#"{"error":{"message":"boom"}"#, None),
            (r#"{"error":{"message":"a"},"error":{"message":"b"}}"#, None),
            (r#"{"error":{"message":"boom\ud800"}}"#, None),
            ("", None),
        ] {
            let evidence = http(Protocol::OpenAiChat, 401, body);
            assert_eq!(evidence.upstream_message.as_deref(), want, "{body}");
        }

        let usage = http(
            Protocol::OpenAiChat,
            429,
            r#"{"error":{"message":"synthetic"},"usage":{"prompt_tokens":3}}"#,
        );
        assert_eq!(raw_usage_text(&usage), Some(r#"{"prompt_tokens":3}"#));
        assert_eq!(
            raw_usage_text(&http(
                Protocol::OpenAiChat,
                429,
                r#"{"error":{"message":"synthetic"},"usage":null}"#,
            )),
            Some("null"),
            "an explicit null stays explicit, never absent or zero"
        );
        assert_eq!(
            raw_usage_text(&http(
                Protocol::OpenAiChat,
                429,
                r#"{"error":{"message":"synthetic"},"usage":"raw"}"#,
            )),
            Some(r#""raw""#)
        );
        assert_eq!(
            frame(
                Protocol::OpenAiChat,
                None,
                r#"{"error":{"code":429},"usage":{"prompt_tokens":3}}"#,
            )
            .raw_usage,
            None,
            "the existing success-frame error path observes no usage"
        );

        let at_limit = format!(
            r#"{{"error":{{"message":"{}"}}}}"#,
            "a".repeat(MAX_ERROR_UNIT_BYTES - r#"{"error":{"message":""}}"#.len())
        );
        assert_eq!(at_limit.len(), MAX_ERROR_UNIT_BYTES);
        let evidence = http(Protocol::OpenAiChat, 401, &at_limit);
        assert_eq!(
            evidence.upstream_message.as_deref().map(str::len),
            Some(MAX_ERROR_UNIT_BYTES - r#"{"error":{"message":""}}"#.len())
        );

        let over = format!("{at_limit} ");
        let error = project_error_unit(unit(
            Protocol::OpenAiChat,
            FailureOrigin::HttpResponse,
            401,
            over.as_bytes(),
        ))
        .expect_err("over-bound body");
        assert_eq!(error, ErrorUnitError::TooLarge);
    }

    #[test]
    fn invalid_encrypted_content_and_image_refusal_inputs_are_exact() {
        for (status, body, want) in [
            (
                400,
                r#"{"error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"synthetic"}}"#,
                true,
            ),
            (400, r#"{"code":"invalid_encrypted_content"}"#, true),
            (
                422,
                r#"{"error":{"code":"invalid_encrypted_content"}}"#,
                false,
            ),
            (
                400,
                r#"{"error":{"type":"invalid_request_error","code":"invalid_request"}}"#,
                false,
            ),
            (
                400,
                r#"{"error":{"message":"invalid_encrypted_content"}}"#,
                false,
            ),
            (400, "not json", false),
        ] {
            let evidence = http(Protocol::OpenAiResponses, status, body);
            assert_eq!(
                evidence.invalid_encrypted_content, want,
                "status={status} body={body}"
            );
        }

        let content = http(
            Protocol::OpenAiChat,
            400,
            r#"{"error":{"code":"content_policy_violation"}}"#,
        );
        assert!(content.image_refusal_veto);

        let quota_marker = http(
            Protocol::OpenAiChat,
            429,
            r#"{"error":{"code":"insufficient_quota"}}"#,
        );
        assert!(quota_marker.image_refusal_veto);

        let body_size = http(
            Protocol::OpenAiChat,
            413,
            r#"{"error":{"type":"request_too_large"}}"#,
        );
        assert!(body_size.image_refusal_veto);
        assert!(body_size.request_body_too_large);
        assert!(!content.request_body_too_large);

        let unrelated = http(
            Protocol::OpenAiChat,
            400,
            r#"{"error":{"message":"unrelated synthetic"}}"#,
        );
        assert!(!unrelated.image_refusal_veto);
        assert!(!unrelated.request_body_too_large);
    }

    #[test]
    fn declared_and_provisional_source_facts_stay_separate_from_policy() {
        let bare = http(
            Protocol::OpenAiChat,
            401,
            r#"{"message":"synthetic unrelated"}"#,
        );
        assert!(!bare.declared);
        assert!(!bare.provisional);

        let declared_http = http(
            Protocol::OpenAiChat,
            429,
            r#"{"error":{"message":"synthetic"}}"#,
        );
        assert!(declared_http.declared);
        assert!(!declared_http.provisional);

        let declared_success =
            success_body(Protocol::OpenAiChat, r#"{"error":{"message":"synthetic"}}"#);
        assert!(declared_success.declared);
        assert_class(&declared_success, FailureClass::None, FailureEvidence::None);

        let provisional = project_error_unit(ErrorUnit {
            protocol: Protocol::OpenAiResponses,
            origin: FailureOrigin::StreamFrame,
            status: 200,
            event: Some("error"),
            provisional: true,
            body: br#"{"type":"error","code":"server_error"}"#,
        })
        .expect("bounded frame");
        assert!(provisional.declared);
        assert!(provisional.provisional);
        assert_class(
            &provisional,
            FailureClass::Temporary,
            FailureEvidence::NativeProtocol,
        );
        assert_eq!(provisional.chat_status_candidate, None);

        let failed_event = frame(
            Protocol::OpenAiResponses,
            Some("response.failed"),
            r#"{"type":"response.failed","response":{"error":{"code":"server_error"}}}"#,
        );
        assert!(failed_event.declared);
        assert_class(
            &failed_event,
            FailureClass::Temporary,
            FailureEvidence::NativeProtocol,
        );
    }

    #[test]
    fn strict_shape_rejects_duplicates_and_invalid_unicode_everywhere() {
        for body in [
            r#"{"error":{"code":429},"error":{"code":429}}"#,
            r#"{"error":{"code":429,"code":429}}"#,
            r#"{"error":{"message":"boom\ud800"}}"#,
            r#"{"error":{"message":"boom"}"#,
            r#"{"error":{"message":"boom"}} trailing"#,
        ] {
            let evidence = http(Protocol::OpenAiChat, 429, body);
            assert_class(
                &evidence,
                FailureClass::RateLimit,
                FailureEvidence::HttpStatus,
            );
            assert_eq!(evidence.upstream_message, None, "{body}");
            assert!(!evidence.rate_limit_signal, "{body}");
            assert!(!evidence.quota_signal, "{body}");
            assert!(evidence.unknown_field.is_zero(), "{body}");
        }

        // Escaped duplicate keys are compared after decoding, as in the strict
        // Go scanner.
        let escaped = http(
            Protocol::OpenAiChat,
            429,
            r#"{"error":{"message":"a","m\u0065ssage":"b"}}"#,
        );
        assert_eq!(escaped.upstream_message, None);
    }

    #[test]
    fn huge_numeric_member_preserves_finite_evidence() {
        // The Go reader decodes only the root object into raw members. A
        // numeric token it never reads must not discard the evidence it does
        // read, even when that token cannot become a serde_json number.
        let huge = "9".repeat(400);
        for token in [huge.as_str(), "1e999"] {
            assert!(
                serde_json::from_str::<Value>(token).is_err(),
                "the regression token must exceed the Value number range"
            );
        }
        let body = format!(
            r#"{{"error":{{"message":"synthetic","code":"invalid_encrypted_content"}},"usage":{{"prompt_tokens":7}},"unrelated":{huge}}}"#
        );
        assert!(
            serde_json::from_str::<Value>(&body).is_err(),
            "the old whole-body Value decode must fail on the unrelated token"
        );
        let evidence = http(Protocol::OpenAiResponses, 400, &body);
        assert_class(&evidence, FailureClass::None, FailureEvidence::None);
        assert_eq!(evidence.upstream_message.as_deref(), Some("synthetic"));
        assert!(evidence.invalid_encrypted_content);
        assert_eq!(raw_usage_text(&evidence), Some(r#"{"prompt_tokens":7}"#));

        let detail = format!(
            r#"{{"error":{{"message":"synthetic"}},"detail":[{{"type":"extra_forbidden","loc":["body","store"],"input":{huge}}}]}}"#
        );
        let evidence = http(Protocol::OpenAiChat, 422, &detail);
        assert_class(&evidence, FailureClass::None, FailureEvidence::None);
        assert_eq!(evidence.upstream_message.as_deref(), Some("synthetic"));
        assert_eq!(
            evidence.unknown_field,
            UnknownFieldSignal {
                field: UnknownField::Store,
                location: UnknownFieldLocation::TopLevel,
                message_index: None,
            }
        );

        let frame_body = format!(
            r#"{{"error":{{"code":429,"message":"synthetic","input":{huge}}},"unrelated":{huge}}}"#
        );
        let evidence = frame(Protocol::OpenAiChat, None, &frame_body);
        assert_class(
            &evidence,
            FailureClass::RateLimit,
            FailureEvidence::ChatProtocol,
        );
        assert_eq!(evidence.chat_status_candidate, Some(429));
        assert_eq!(evidence.upstream_message.as_deref(), Some("synthetic"));
    }

    #[test]
    fn http_usage_retains_present_out_of_range_numbers() {
        let huge = "9".repeat(400);
        for raw in [
            "1e999".to_owned(),
            format!(r#"{{"prompt_tokens": {huge}}}"#),
        ] {
            let body = format!(r#"{{"error":{{"message":"synthetic"}},"usage":{raw}}}"#);
            let evidence = http(Protocol::OpenAiChat, 429, &body);
            assert_eq!(raw_usage_text(&evidence), Some(raw.as_str()));
            assert_eq!(evidence.upstream_message.as_deref(), Some("synthetic"));
        }
    }

    #[test]
    fn chat_declared_status_requires_literal_token_spelling() {
        let literal = frame(Protocol::OpenAiChat, None, r#"{"error":{"code":"503"}}"#);
        assert_class(
            &literal,
            FailureClass::Temporary,
            FailureEvidence::ChatProtocol,
        );
        assert_eq!(literal.chat_status_candidate, Some(503));

        // The Go rule reads the raw token: a quoted or numeric literal only.
        // Escapes that decode to three digits are a different spelling.
        for body in [
            r#"{"error":{"code":"\u0035\u0030\u0033"}}"#,
            r#"{"error":{"code":"\u00350\u0033"}}"#,
            r#"{"error":{"code":" 503"}}"#,
        ] {
            let evidence = frame(Protocol::OpenAiChat, None, body);
            assert_class(&evidence, FailureClass::None, FailureEvidence::None);
            assert_eq!(evidence.chat_status_candidate, None, "{body}");
        }
    }

    #[test]
    fn raw_text_context_overflow_matches_the_go_reader() {
        // A malformed or non-object body still reaches the legacy Chat
        // context-phrase mapping through the raw text. The raw text never
        // becomes an upstream message.
        for (status, body) in [
            (400, "maximum context length"),
            (413, "<html>maximum context length</html>"),
            (422, r#"{"error":{"message":"prompt is too long""#),
            (400, r#""maximum context length""#),
        ] {
            let evidence = http(Protocol::OpenAiChat, status, body);
            assert!(evidence.context_overflow, "{body}");
            assert_eq!(evidence.upstream_message, None, "{body}");
        }

        for (status, body) in [
            (400, "null"),
            (400, "unrelated"),
            (401, "maximum context length"),
        ] {
            let evidence = http(Protocol::OpenAiChat, status, body);
            assert!(!evidence.context_overflow, "{body}");
            assert_eq!(evidence.upstream_message, None, "{body}");
        }

        for (protocol, status, body) in [
            (
                Protocol::OpenAiChat,
                400,
                "Request body too large: maximum context length",
            ),
            (Protocol::OpenAiResponses, 400, "maximum context length"),
            (Protocol::Ollama, 413, "maximum context length"),
        ] {
            let evidence = http(protocol, status, body);
            assert!(!evidence.context_overflow, "{body}");
            assert_eq!(evidence.upstream_message, None, "{body}");
        }

        // A non-JSON body that carries invalid UTF-8 still reaches Go's
        // byte-level raw-text mapping at every legacy status.
        for status in [400, 413, 422] {
            let evidence = project_error_unit(unit(
                Protocol::OpenAiChat,
                FailureOrigin::HttpResponse,
                status,
                b"maximum context length \xff",
            ))
            .expect("bounded body");
            assert!(evidence.context_overflow, "status {status}");
            assert_eq!(evidence.upstream_message, None, "status {status}");
        }

        // Strict rejections never scan prompt text, exactly like Go.
        for body in [
            r#"{"error":{"message":"a","message":"b"},"prompt":"maximum context length"}"#,
            r#"{"error":{"message":"a"},"prompt":"maximum context length \ud800"}"#,
        ] {
            let evidence = http(Protocol::OpenAiChat, 400, body);
            assert!(!evidence.context_overflow, "{body}");
            assert_eq!(evidence.upstream_message, None, "{body}");
        }
        // Malformed Unicode inside a syntactically valid JSON object is not
        // legacy prose evidence even though the raw bytes contain the phrase:
        // Go's `json.Valid` accepts the syntax, so only `ValidUnicode` rejects
        // it, and that rejection never becomes raw text.
        for body in [
            b"{\"error\":{\"message\":\"a\"},\"prompt\":\"maximum context length \xff\"}"
                .as_slice(),
            br#"{"error":{"message":"a"},"prompt":"maximum context length \ud800"}"#.as_slice(),
        ] {
            let evidence = project_error_unit(unit(
                Protocol::OpenAiChat,
                FailureOrigin::HttpResponse,
                413,
                body,
            ))
            .expect("bounded body");
            assert!(!evidence.context_overflow, "{body:?}");
            assert_eq!(evidence.upstream_message, None, "{body:?}");
        }
    }

    #[test]
    fn chat_context_phrases_match_go_simple_lowercase() {
        // Expectations checked against Go's ReadHTTPFailureMessage.
        let cases: &[(&[u8], bool, Option<&str>)] = &[
            (
                br#"{"error":{"message":"too many to\u212Aens"}}"#,
                true,
                Some("too many toKens"),
            ),
            ("PROMPT İS TOO LONG".as_bytes(), true, None),
            (b"\xff TOO MANY TO\xe2\x84\xaaENS", true, None),
            (b"TOO MANY TO\xff\xe2\x84\xaaENS", false, None),
            (
                "request entİty too large: too many toKens".as_bytes(),
                false,
                None,
            ),
            ("prompt ıs too long".as_bytes(), false, None),
            ("too many tokenſ".as_bytes(), false, None),
            (
                b"{\"error\":{\"message\":\"too many to\xe2\x84\xaaens \xff\"}}",
                false,
                None,
            ),
        ];
        for status in [400, 413, 422] {
            for (case, &(body, overflow, message)) in cases.iter().enumerate() {
                let evidence = project_error_unit(unit(
                    Protocol::OpenAiChat,
                    FailureOrigin::HttpResponse,
                    status,
                    body,
                ))
                .expect("bounded body");
                assert_eq!(
                    evidence.context_overflow, overflow,
                    "status {status}, case {case}"
                );
                assert!(
                    evidence.upstream_message.as_deref() == message,
                    "status {status}, case {case}"
                );
            }
        }
    }

    #[test]
    fn body_size_markers_match_go_simple_lowercase() {
        // Go lowercases the structured code/type with its simple mapping
        // (`İ` -> `i`) before the exact marker lookup. Rust's full lowercase
        // would expand `İ` to `i` plus a combining dot and miss the marker,
        // wrongly mapping the context phrase to an overflow.
        for (body, message) in [
            (
                r#"{"error":{"code":"ENTİTY_TOO_LARGE","message":"maximum context length"}}"#,
                "maximum context length",
            ),
            (
                r#"{"error":{"type":"ENTİTY_TOO_LARGE","message":"maximum context length"}}"#,
                "maximum context length",
            ),
            (
                r#"{"error":{"code":"ENTITY_TOO_LARGE","message":"maximum context length"}}"#,
                "maximum context length",
            ),
        ] {
            for status in [400, 413, 422] {
                let evidence = http(Protocol::OpenAiChat, status, body);
                assert!(!evidence.context_overflow, "status {status}: {body}");
                assert_eq!(
                    evidence.upstream_message.as_deref(),
                    Some(message),
                    "status {status}: {body}"
                );
            }
        }

        // The marker must match exactly, and without a context phrase there is
        // nothing for the veto to suppress.
        for (body, overflow) in [
            (
                r#"{"error":{"code":"ENTİTY_TOO_LARGER","message":"maximum context length"}}"#,
                true,
            ),
            (
                r#"{"error":{"code":"ENTİTY_TOO_LARGE","message":"unrelated"}}"#,
                false,
            ),
        ] {
            for status in [400, 413, 422] {
                let evidence = http(Protocol::OpenAiChat, status, body);
                assert_eq!(
                    evidence.context_overflow, overflow,
                    "status {status}: {body}"
                );
            }
        }
    }

    #[test]
    fn duplicate_with_malformed_syntax_keeps_only_legacy_http_context_evidence() {
        let valid = r#"{"error":{"code":"context_length_exceeded","message":"maximum context length"},"x":1,"x":1e999,"usage":null}"#;
        let trailing = format!("{valid} trailing");
        let truncated = valid.strip_suffix('}').unwrap();

        for (body, want_context) in [(valid, false), (trailing.as_str(), true), (truncated, true)] {
            for status in [400, 413, 422] {
                let observation = http(Protocol::OpenAiChat, status, body);
                assert_eq!(observation.context_overflow, want_context, "{body}");
                assert_class(&observation, FailureClass::None, FailureEvidence::None);
                assert_eq!(observation.upstream_message, None);
                assert!(observation.raw_usage.is_none());
                assert!(!observation.declared);
            }
        }

        assert!(!http(Protocol::OpenAiChat, 429, &trailing).context_overflow);
        assert!(!http(Protocol::OpenAiResponses, 400, &trailing).context_overflow);
        assert!(!frame(Protocol::OpenAiChat, None, &trailing).context_overflow);
        assert!(!success_body(Protocol::OpenAiChat, &trailing).context_overflow);
    }

    #[test]
    fn nesting_limit_counts_containers_not_scalars() {
        let accepted = format!(
            r#"{{"error":{{"message":"synthetic"}},"deep":{}0{}}}"#,
            "[".repeat(63),
            "]".repeat(63)
        );
        let evidence = http(Protocol::OpenAiChat, 401, &accepted);
        assert_class(
            &evidence,
            FailureClass::Unknown401,
            FailureEvidence::HttpStatus,
        );
        assert_eq!(evidence.upstream_message.as_deref(), Some("synthetic"));

        let rejected = format!(
            r#"{{"error":{{"message":"synthetic"}},"deep":{}0{}}}"#,
            "[".repeat(64),
            "]".repeat(64)
        );
        let evidence = http(Protocol::OpenAiChat, 401, &rejected);
        assert_class(
            &evidence,
            FailureClass::Unknown401,
            FailureEvidence::HttpStatus,
        );
        assert_eq!(evidence.upstream_message, None);
    }

    #[test]
    fn valid_no_message_nested_error_continues_to_type_error_message() {
        for body in [
            r#"{"response":{"error":{}},"type":"error","message":"top level"}"#,
            r#"{"response":{"error":{"message":""}},"type":"error","message":"top level"}"#,
            r#"{"response":{"error":{"message":7}},"type":"error","message":"top level"}"#,
            r#"{"response":{"error":null},"type":"error","message":"top level"}"#,
        ] {
            assert_eq!(
                http(Protocol::OpenAiChat, 401, body)
                    .upstream_message
                    .as_deref(),
                Some("top level"),
                "{body}"
            );
        }

        // A malformed nested response or error still stops the search, and a
        // top-level error member always owns the result.
        for body in [
            r#"{"response":{"error":"not-an-object"},"type":"error","message":"top level"}"#,
            r#"{"response":7,"type":"error","message":"top level"}"#,
            r#"{"error":{},"type":"error","message":"top level"}"#,
            r#"{"error":"","type":"error","message":"top level"}"#,
            r#"{"error":[],"type":"error","message":"top level"}"#,
        ] {
            assert_eq!(
                http(Protocol::OpenAiChat, 401, body).upstream_message,
                None,
                "{body}"
            );
        }
    }

    #[test]
    fn unit_debug_omits_transient_body_and_event() {
        let unit = ErrorUnit {
            event: Some("SYNTHETIC_EVENT_MARKER"),
            ..unit(
                Protocol::OpenAiChat,
                FailureOrigin::StreamFrame,
                200,
                b"SYNTHETIC_BODY_MARKER",
            )
        };
        let debug = format!("{unit:?}");
        assert!(!debug.contains("SYNTHETIC_EVENT_MARKER"));
        assert!(!debug.contains("SYNTHETIC_BODY_MARKER"));
        assert!(debug.contains("StreamFrame"));
    }

    #[test]
    fn debug_omits_transient_body_message_and_usage_but_keeps_typed_evidence() {
        let body = br#"{"error":{"message":"SYNTHETIC_MESSAGE_MARKER"},"usage":{"SYNTHETIC_USAGE_KEY":"SYNTHETIC_USAGE_VALUE"}}"#;
        let unit = unit(Protocol::OpenAiChat, FailureOrigin::HttpResponse, 429, body);
        let debug = format!("{unit:?}");
        assert!(!debug.contains("SYNTHETIC_MESSAGE_MARKER"));
        assert!(!debug.contains("SYNTHETIC_USAGE_KEY"));
        assert!(!debug.contains("SYNTHETIC_USAGE_VALUE"));
        assert!(debug.contains("body_bytes"));
        assert!(debug.contains("HttpResponse"));
        assert!(debug.contains("429"));

        let evidence = project_error_unit(unit).expect("bounded body");
        assert!(evidence.raw_usage.is_some());
        let debug = format!("{evidence:?}");
        assert!(!debug.contains("SYNTHETIC_MESSAGE_MARKER"));
        assert!(!debug.contains("SYNTHETIC_USAGE_KEY"));
        assert!(!debug.contains("SYNTHETIC_USAGE_VALUE"));
        assert!(debug.contains("RateLimit"));
        assert!(debug.contains("HttpStatus"));
        let debug = format!("{:?}", evidence.raw_usage);
        assert!(!debug.contains("SYNTHETIC_USAGE_KEY"));
        assert!(!debug.contains("SYNTHETIC_USAGE_VALUE"));
    }

    #[test]
    fn empty_and_non_object_success_sources_project_no_failure() {
        assert_class(
            &success_body(Protocol::OpenAiChat, ""),
            FailureClass::None,
            FailureEvidence::None,
        );
        assert_class(
            &success_body(Protocol::OpenAiChat, "null"),
            FailureClass::None,
            FailureEvidence::None,
        );
        assert_class(
            &success_body(Protocol::OpenAiChat, r#""boom""#),
            FailureClass::None,
            FailureEvidence::None,
        );
        assert_eq!(
            project_error_unit(unit(
                Protocol::OpenAiChat,
                FailureOrigin::StreamFrame,
                200,
                b"",
            ))
            .expect("empty frame")
            .class,
            FailureClass::None
        );
    }
}
