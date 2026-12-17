// SPDX-License-Identifier: Apache-2.0
//! Upstream adapter contract and the declarative OpenAI/Anthropic adapter.

use std::collections::BTreeMap;

use http::{header, HeaderMap, HeaderName, HeaderValue};

use crate::protocol::Protocol;
use crate::snapshot::{BodyOverrides, RequestSnapshot};
use crate::usage::{usage_from_event, usage_from_value, Usage};
use serde_json::Value;

/// Everything a scheduler or operator may need to know about an upstream
/// without knowing its wire protocol.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Capabilities {
    pub protocol: Protocol,
    /// Public model names this adapter can serve.
    pub models: Vec<String>,
    pub context_length: Option<u64>,
    pub supports_tools: bool,
    pub supports_vision: bool,
    pub supports_cache: bool,
    pub max_concurrency: Option<u32>,
}

impl Capabilities {
    /// Conservative protocol defaults. Every field can be overridden in TOML.
    pub fn default_for(protocol: Protocol, models: Vec<String>) -> Self {
        let (tools, vision, cache) = match protocol {
            Protocol::OpenAiChat | Protocol::OpenAiResponses => (true, true, true),
            Protocol::AnthropicMessages => (true, true, true),
            Protocol::Gemini => (true, true, true),
            // Ollama's native chat API supports tools; image input is a
            // per-request `images` field, not a declared model capability.
            Protocol::Ollama => (true, true, false),
        };
        Self {
            protocol,
            models,
            context_length: None,
            supports_tools: tools,
            supports_vision: vision,
            supports_cache: cache,
            max_concurrency: None,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum AuthKind {
    Bearer,
    XApiKey,
    /// A non-standard header (for future signed or expiring credentials).
    Header(String),
    None,
}

impl AuthKind {
    pub fn parse(value: &str) -> Result<Self, AdapterError> {
        match value {
            "bearer" => Ok(Self::Bearer),
            "x-api-key" | "x_api_key" => Ok(Self::XApiKey),
            "none" => Ok(Self::None),
            other => {
                let name = HeaderName::from_bytes(other.as_bytes()).map_err(|_| {
                    AdapterError::new(format!("auth header {other:?} is not a valid header name"))
                })?;
                Ok(Self::Header(name.to_string()))
            }
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum AdapterErrorKind {
    InvalidAdmission,
    /// A malformed, unsupported or otherwise invalid protocol shape.
    Protocol,
    /// A source form the target protocol can recognize but cannot accept.
    UnsupportedMedia,
    /// A bounded interleaving buffer could not accept more retained bytes.
    InterleaveBufferOverflow,
    /// A recognized native upstream failure frame, not a malformed source.
    UpstreamFailed,
}

/// The conversion-facing classification of an adapter failure. It separates
/// the gateway's stable categories without inspecting any message text.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AdapterConversion {
    /// The source or target shape is malformed (the gateway's invalid_body).
    Invalid,
    /// The target cannot represent the source value.
    Unsupported,
    /// A field-shaped refusal carrying one safe known field name.
    UnsupportedField,
    /// A tool call/result history that cannot be matched.
    InvalidToolCallId,
    /// The target requires a positive output token limit.
    MissingMaxTokens,
}

/// Fixed schema positions for a source variant that no recognized conversion
/// can carry. A cross-wire stream reports one of these only when it skipped
/// such a variant and produced no usable content at all; the path is a fixed
/// member name pattern, never an upstream value.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum AdapterSchema {
    ChatContentPart,
    ChatToolType,
    ChatToolName,
    MessagesBlockType,
    MessagesToolName,
    MessagesDeltaType,
    ResponsesPartType,
    ResponsesItemType,
    ResponsesReasoningType,
    ResponsesToolName,
    GeminiPartType,
    GeminiFunctionName,
    OllamaFunctionName,
}

impl AdapterSchema {
    pub(crate) fn category(self) -> &'static str {
        match self {
            Self::ChatContentPart => "content part",
            Self::ChatToolType | Self::ChatToolName => "tool call",
            Self::MessagesBlockType => "content block",
            Self::MessagesToolName => "tool call",
            Self::MessagesDeltaType => "content delta",
            Self::ResponsesPartType => "content part",
            Self::ResponsesItemType => "output item",
            Self::ResponsesReasoningType => "reasoning part",
            Self::ResponsesToolName => "tool call",
            Self::GeminiPartType => "content part",
            Self::GeminiFunctionName | Self::OllamaFunctionName => "tool call",
        }
    }

    pub(crate) fn path(self) -> &'static str {
        match self {
            Self::ChatContentPart => "choices[].delta.content[].type",
            Self::ChatToolType => "choices[].delta.tool_calls[].type",
            Self::ChatToolName => "choices[].delta.tool_calls[].function.name",
            Self::MessagesBlockType => "content_block.type",
            Self::MessagesToolName => "content_block.name",
            Self::MessagesDeltaType => "delta.type",
            Self::ResponsesPartType => "content[].type",
            Self::ResponsesItemType => "output[].type",
            Self::ResponsesReasoningType => "summary[].type",
            Self::ResponsesToolName => "output[].name",
            Self::GeminiPartType => "candidates[].content.parts[]",
            Self::GeminiFunctionName => "candidates[].content.parts[].functionCall.name",
            Self::OllamaFunctionName => "message.tool_calls[].function.name",
        }
    }
}

#[derive(Debug, Clone)]
pub struct AdapterError {
    message: String,
    kind: AdapterErrorKind,
    conversion: AdapterConversion,
    field: Option<String>,
    schema: Option<AdapterSchema>,
}

impl AdapterError {
    pub fn new(message: impl Into<String>) -> Self {
        Self {
            message: message.into(),
            kind: AdapterErrorKind::Protocol,
            conversion: AdapterConversion::Invalid,
            field: None,
            schema: None,
        }
    }

    /// A malformed source or target shape (the gateway's invalid_body).
    pub(crate) fn invalid(message: impl Into<String>) -> Self {
        Self::new(message)
    }

    /// A target cannot represent an otherwise valid source value.
    pub(crate) fn unsupported(message: impl Into<String>) -> Self {
        Self {
            conversion: AdapterConversion::Unsupported,
            ..Self::new(message)
        }
    }

    /// A field-shaped refusal. `field` is always one fixed known request
    /// field, never a client-chosen extension key.
    pub(crate) fn unsupported_field(field: &str, message: impl Into<String>) -> Self {
        Self {
            conversion: AdapterConversion::UnsupportedField,
            field: Some(field.to_string()),
            ..Self::new(message)
        }
    }

    pub(crate) fn invalid_tool_call_id(message: impl Into<String>) -> Self {
        Self {
            conversion: AdapterConversion::InvalidToolCallId,
            ..Self::new(message)
        }
    }

    pub(crate) fn missing_max_tokens(message: impl Into<String>) -> Self {
        Self {
            conversion: AdapterConversion::MissingMaxTokens,
            ..Self::new(message)
        }
    }

    /// A source stream skipped one unknown semantic variant and produced no
    /// usable content. The diagnostic names the category and the fixed schema
    /// path only; the upstream value itself never enters the message.
    pub(crate) fn no_usable_content(schema: AdapterSchema, protocol: &'static str) -> Self {
        Self {
            message: format!(
                "{protocol} stream has no usable content: unsupported {} at {}",
                schema.category(),
                schema.path()
            ),
            conversion: AdapterConversion::Unsupported,
            schema: Some(schema),
            ..Self::new("no usable stream content")
        }
    }

    /// The fixed schema position behind a no-usable-content stream failure.
    pub(crate) fn schema(&self) -> Option<AdapterSchema> {
        self.schema
    }

    /// A source stream frame the protocol recognizes as its own upstream
    /// failure envelope. It is not a malformed or unsupported source shape.
    pub(crate) fn upstream_failed(message: impl Into<String>) -> Self {
        Self {
            kind: AdapterErrorKind::UpstreamFailed,
            ..Self::new(message)
        }
    }

    pub fn conversion(&self) -> AdapterConversion {
        self.conversion
    }

    /// The safe fixed field named by a field-shaped refusal, if any.
    pub fn field(&self) -> Option<&str> {
        self.field.as_deref()
    }

    /// The fixed diagnostic text. It never contains a request value.
    pub fn detail(&self) -> &str {
        &self.message
    }

    /// A retained interleaving payload exceeded a per-stream or shared limit.
    /// Callers use [`Self::is_interleave_buffer_overflow`] to distinguish this
    /// resource failure from a malformed source stream without inspecting the
    /// human-readable message.
    pub(crate) fn interleave_overflow(message: impl Into<String>) -> Self {
        Self {
            message: message.into(),
            kind: AdapterErrorKind::InterleaveBufferOverflow,
            conversion: AdapterConversion::Invalid,
            field: None,
            schema: None,
        }
    }

    pub fn is_interleave_buffer_overflow(&self) -> bool {
        self.kind == AdapterErrorKind::InterleaveBufferOverflow
    }

    pub(crate) fn invalid_admission(mut self) -> Self {
        if self.kind != AdapterErrorKind::UnsupportedMedia {
            self.kind = AdapterErrorKind::InvalidAdmission;
        }
        self
    }

    pub(crate) fn unsupported_media(mut self) -> Self {
        self.kind = AdapterErrorKind::UnsupportedMedia;
        if self.conversion == AdapterConversion::Invalid {
            self.conversion = AdapterConversion::Unsupported;
        }
        self
    }

    /// The Responses request failed native admission, not just cross-wire conversion.
    pub fn is_invalid_admission(&self) -> bool {
        self.kind == AdapterErrorKind::InvalidAdmission
    }

    /// The source names media the target protocol recognizes but cannot accept.
    pub fn is_unsupported_media(&self) -> bool {
        self.kind == AdapterErrorKind::UnsupportedMedia
    }

    /// The source frame is the protocol's own recognized upstream failure
    /// envelope. Callers must not treat it as an unsupported source shape.
    pub fn is_upstream_failed(&self) -> bool {
        self.kind == AdapterErrorKind::UpstreamFailed
    }
}

impl std::fmt::Display for AdapterError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for AdapterError {}

/// Everything an adapter needs from the gateway to build one upstream request.
pub struct AdapterRequest<'a> {
    /// Resolved credential value. Never logged; only placed in sensitive
    /// headers.
    pub credential: Option<&'a str>,
    pub inbound_headers: &'a HeaderMap,
}

#[derive(Debug, Clone)]
pub struct UpstreamResponse<'a> {
    pub status: u16,
    pub headers: &'a HeaderMap,
    /// Bounded error body view. `None` means the body was unavailable or over
    /// the cap, which classification treats as opaque.
    pub body: Option<&'a [u8]>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Outcome {
    Success,
    /// A transient upstream condition; safe to retry only before dispatch.
    Retryable,
    RateLimited {
        retry_after: Option<u64>,
    },
    /// The upstream returned a definitive, machine-readable quota-exhaustion
    /// signal. It is trusted for route cooling and affinity invalidation, but
    /// it is **not by itself** proof that the request was unexecuted or
    /// uncharged. A post-send replay additionally requires the adapter's
    /// [`Adapter::replay_after_quota`] contract for the exact response.
    QuotaExhausted,
    /// The upstream reported a quota/payment problem without a documented,
    /// structured classification. It must never be replayed.
    QuotaAmbiguous,
    AuthExpired,
    ContentBlocked,
    /// The caller's request was invalid.
    ClientError,
    /// The upstream returned a success status with a body that cannot be
    /// forwarded faithfully under its own protocol (for example an Anthropic
    /// message with an unknown `stop_reason`).
    UpstreamProtocol,
    UpstreamInternal {
        status: u16,
    },
}

impl Outcome {
    pub fn is_success(&self) -> bool {
        matches!(self, Outcome::Success)
    }

    /// A definitive, machine-readable quota-exhaustion classification. This
    /// alone never authorizes replay: the route may be cooled, but a post-send
    /// retry needs [`Adapter::replay_after_quota`].
    pub fn is_definitive_quota(&self) -> bool {
        matches!(self, Outcome::QuotaExhausted)
    }

    /// The imported single-protocol status. Client error policy is now
    /// caller-supplied; [`crate::error_map::ImportedErrorMapping`] preserves
    /// this exact surface and [`crate::error_map::DefaultErrorMapping`] is the
    /// shared conversation policy.
    pub fn client_status(&self) -> u16 {
        match self {
            Outcome::Success => 200,
            Outcome::Retryable => 503,
            Outcome::RateLimited { .. } => 429,
            Outcome::QuotaExhausted => 402,
            Outcome::QuotaAmbiguous => 402,
            Outcome::AuthExpired => 502,
            Outcome::ContentBlocked => 400,
            Outcome::ClientError => 400,
            Outcome::UpstreamProtocol => 502,
            Outcome::UpstreamInternal { .. } => 502,
        }
    }

    /// Stable client-visible code. Each cause has its own code so callers can
    /// tell what to do next; raw upstream text is never used.
    pub fn code(&self) -> &'static str {
        match self {
            Outcome::Success => "ok",
            Outcome::Retryable => "upstream_unavailable",
            Outcome::RateLimited { .. } => "rate_limit_error",
            Outcome::QuotaExhausted => "insufficient_quota",
            Outcome::QuotaAmbiguous => "upstream_quota_error",
            Outcome::AuthExpired => "upstream_auth_error",
            Outcome::ContentBlocked => "content_filter",
            Outcome::ClientError => "invalid_request",
            // The provider's own protocol-level server error type, so a native
            // client receives a valid error envelope instead of upstream data.
            Outcome::UpstreamProtocol => "api_error",
            Outcome::UpstreamInternal { .. } => "upstream_error",
        }
    }

    /// Safe, fixed client message.
    pub fn message(&self) -> &'static str {
        match self {
            Outcome::Success => "ok",
            Outcome::Retryable => "the upstream is temporarily unavailable; retry shortly",
            Outcome::RateLimited { .. } => "the upstream rate limit was reached; retry later",
            Outcome::QuotaExhausted => {
                "the upstream account has insufficient quota; contact the operator"
            }
            Outcome::QuotaAmbiguous => {
                "the upstream reported a quota problem without a safe no-charge guarantee; contact the operator"
            }
            Outcome::AuthExpired => {
                "the upstream credential is invalid or expired; contact the operator"
            }
            Outcome::ContentBlocked => "the request was blocked by the upstream content policy",
            Outcome::ClientError => "the upstream rejected the request as invalid",
            Outcome::UpstreamProtocol => {
                "the upstream returned a response that does not conform to the protocol"
            }
            Outcome::UpstreamInternal { .. } => "the upstream failed to process the request",
        }
    }

    pub fn retry_after_ms(&self) -> Option<u64> {
        match self {
            Outcome::RateLimited { retry_after } => *retry_after,
            _ => None,
        }
    }
}

/// The adapter contract. A declarative adapter is enough for OpenAI- and
/// Anthropic-compatible upstreams; a future interhub adapter can implement
/// non-standard auth, bodies and usage without touching the gateway core.
pub trait Adapter: std::fmt::Debug + Send + Sync {
    fn capabilities(&self) -> &Capabilities;
    fn protocol(&self) -> Protocol;

    /// Upstream path for this inbound protocol.
    fn upstream_path(&self, inbound: Protocol) -> String;

    /// Map the public model name to the upstream one.
    fn upstream_model<'a>(&'a self, public: &'a str, configured: &'a str) -> &'a str;

    fn body_overrides(&self) -> &BodyOverrides;

    /// The Chat output-cap field this candidate speaks on the wire. Legacy
    /// OpenAI-compatible servers use `max_tokens`; newer reasoning servers
    /// use `max_completion_tokens`. The quota rewrite sends exactly this field
    /// so the reserved cap is the cap the upstream sees.
    fn chat_max_tokens_field(&self) -> &'static str {
        "max_tokens"
    }

    /// Produce the upstream body from the one request snapshot. The default
    /// preserves the client bytes and applies declarative overrides. A future
    /// adapter with a non-standard body can override this, but must keep
    /// deriving from the same snapshot so the body is never parsed twice.
    fn rewrite_body(&self, snapshot: &RequestSnapshot<'_>, upstream_model: &str) -> Vec<u8> {
        snapshot.rewrite_with(upstream_model, self.body_overrides())
    }

    /// Produce the upstream body with the quota validator's enforced cap layer.
    /// The default keeps the one-pass snapshot and only adds a final top-level
    /// overwrite layer; it never deserializes the client body again.
    fn rewrite_body_with(
        &self,
        snapshot: &RequestSnapshot<'_>,
        upstream_model: &str,
        enforced: &BodyOverrides,
        removed: &[&str],
    ) -> Vec<u8> {
        snapshot.rewrite_with_layers(upstream_model, self.body_overrides(), enforced, removed)
    }

    /// Checked size bound for [`Adapter::rewrite_body_with`].
    fn outgoing_size_bound(
        &self,
        snapshot: &RequestSnapshot<'_>,
        upstream_model: &str,
        enforced: &BodyOverrides,
        removed: &[&str],
    ) -> Option<usize> {
        snapshot.rewrite_size_bound(upstream_model, self.body_overrides(), enforced, removed)
    }

    /// Body field that carries a per-tenant prompt cache key, when the
    /// upstream protocol defines one (for example OpenAI's
    /// `prompt_cache_key`). The gateway injects its own namespaced value so
    /// two tenants can never share an upstream cache entry. `None` means the
    /// protocol has no such field.
    fn prompt_cache_key_field(&self) -> Option<&'static str> {
        None
    }

    fn build_headers(&self, request: &AdapterRequest<'_>) -> Result<HeaderMap, AdapterError>;

    fn classify(&self, response: &UpstreamResponse<'_>) -> Outcome {
        classify_http(Some(self.protocol()), response)
    }

    /// Whether this exact adapter/provider/endpoint/protocol/status/body shape
    /// carries a documented contract that the rejected request was neither
    /// executed nor charged. The adapter instance pins the provider, endpoint
    /// and protocol; `response` supplies the status, headers and bounded body
    /// shape. A definitive `QuotaExhausted` classification only cools the
    /// route; the gateway replays a non-success response after bytes reached
    /// the wire **only** when this returns `true`.
    ///
    /// The default is `false`. A production adapter must not return `true`
    /// unless its provider documents both no execution and no charge for the
    /// exact shape; the generic `insufficient_quota` code alone is not such a
    /// guarantee. Tests may install a deliberately test-scoped adapter.
    fn replay_after_quota(&self, _response: &UpstreamResponse<'_>) -> bool {
        false
    }

    /// Classify a body that arrived with a success status but may itself be a
    /// provider failure. `None` means the body is a normal success. The default
    /// recognition is protocol- and shape-aware: a normal OpenAI Responses
    /// object carries `"error": null`, which is a success, while a non-null
    /// error object or a failed response status is not.
    fn classify_body(&self, response: &UpstreamResponse<'_>) -> Option<Outcome> {
        classify_body(self.protocol(), response)
    }

    /// Classify one decoded SSE event. `None` means "forward this event"; the
    /// gateway replaces a recognized failure with its own safe terminal event.
    fn classify_event(&self, value: &Value, event: Option<&str>) -> Option<Outcome> {
        classify_event(self.protocol(), value, event)
    }

    /// Usage carried by a non-stream body. `None` means "missing", never zero:
    /// the gateway must keep a conservative hold rather than bill 0.
    fn extract_usage(&self, value: &Value) -> Option<Usage> {
        usage_from_value(self.protocol(), value)
    }

    /// Usage carried by one SSE event. `None` means "missing" for this event.
    fn extract_event_usage(&self, value: &Value, event: Option<&str>) -> Option<Usage> {
        usage_from_event(self.protocol(), value, event)
    }
}

/// Generic OpenAI/Anthropic-compatible adapter. All provider-dependent values
/// (path, auth style, extra headers, body defaults, model mapping) are data.
#[derive(Debug, Clone)]
pub struct DeclarativeAdapter {
    pub id: String,
    pub protocol: Protocol,
    /// Overrides the protocol default endpoint when set.
    pub path: Option<String>,
    pub auth: AuthKind,
    /// Headers sent verbatim with every request.
    pub fixed_headers: Vec<(String, String)>,
    /// Inbound headers copied to the upstream when present (for example the
    /// Anthropic version/beta headers). Never a full HeaderMap copy.
    pub pass_headers: Vec<String>,
    pub body_overrides: BodyOverrides,
    /// Chat output-cap dialect on the wire: `max_tokens` (legacy) or
    /// `max_completion_tokens` (modern reasoning models).
    pub chat_max_tokens_field: &'static str,
    /// Public model name to upstream model name. Falls back to the candidate's
    /// configured `model`.
    pub model_map: BTreeMap<String, String>,
    pub capabilities: Capabilities,
}

impl DeclarativeAdapter {
    pub fn path_for(&self, inbound: Protocol) -> String {
        self.path
            .clone()
            .unwrap_or_else(|| inbound.endpoint().to_string())
    }

    /// Inherent alias so callers do not need the trait in scope.
    pub fn upstream_path(&self, inbound: Protocol) -> String {
        self.path_for(inbound)
    }

    /// Inherent alias so callers do not need the trait in scope.
    pub fn upstream_model<'a>(&'a self, public: &'a str, configured: &'a str) -> &'a str {
        self.model_map
            .get(public)
            .map(String::as_str)
            .unwrap_or(configured)
    }
}

impl Adapter for DeclarativeAdapter {
    fn capabilities(&self) -> &Capabilities {
        &self.capabilities
    }

    fn protocol(&self) -> Protocol {
        self.protocol
    }

    fn upstream_path(&self, inbound: Protocol) -> String {
        self.path_for(inbound)
    }

    fn upstream_model<'a>(&'a self, public: &'a str, configured: &'a str) -> &'a str {
        self.model_map
            .get(public)
            .map(String::as_str)
            .unwrap_or(configured)
    }

    fn body_overrides(&self) -> &BodyOverrides {
        &self.body_overrides
    }

    fn chat_max_tokens_field(&self) -> &'static str {
        self.chat_max_tokens_field
    }

    fn prompt_cache_key_field(&self) -> Option<&'static str> {
        // Only the OpenAI protocols have an explicit prompt cache key. The
        // Anthropic Messages API expresses caching through content blocks.
        if self.capabilities.supports_cache
            && matches!(
                self.protocol,
                Protocol::OpenAiChat | Protocol::OpenAiResponses
            )
        {
            Some("prompt_cache_key")
        } else {
            None
        }
    }

    fn build_headers(&self, request: &AdapterRequest<'_>) -> Result<HeaderMap, AdapterError> {
        let mut out = HeaderMap::new();
        out.insert(
            header::CONTENT_TYPE,
            HeaderValue::from_static("application/json"),
        );
        out.insert(
            header::USER_AGENT,
            HeaderValue::from_static(concat!(
                env!("CARGO_PKG_NAME"),
                "/",
                env!("CARGO_PKG_VERSION")
            )),
        );
        if let Some(credential) = request.credential {
            let mut value = HeaderValue::from_str(credential)
                .map_err(|_| AdapterError::new("credential cannot form a header"))?;
            value.set_sensitive(true);
            match &self.auth {
                AuthKind::Bearer => {
                    let mut value = HeaderValue::from_str(&format!("Bearer {credential}"))
                        .map_err(|_| AdapterError::new("credential cannot form a header"))?;
                    value.set_sensitive(true);
                    out.insert(header::AUTHORIZATION, value);
                }
                AuthKind::XApiKey => {
                    out.insert(HeaderName::from_static("x-api-key"), value);
                }
                AuthKind::Header(name) => {
                    let name = HeaderName::from_bytes(name.as_bytes())
                        .map_err(|_| AdapterError::new("auth header name is invalid"))?;
                    out.insert(name, value);
                }
                AuthKind::None => {}
            }
        }
        // Fixed headers establish defaults; passed inbound headers may
        // override them explicitly. The caller adds the Accept header from the
        // actual client request shape.
        for (name, value) in &self.fixed_headers {
            insert_fixed(&mut out, name, value)?;
        }
        for name in &self.pass_headers {
            copy_inbound(request, name, &mut out);
        }
        Ok(out)
    }
}

fn copy_inbound(request: &AdapterRequest<'_>, name: &str, out: &mut HeaderMap) {
    let Ok(name) = HeaderName::from_bytes(name.as_bytes()) else {
        return;
    };
    if let Some(value) = request.inbound_headers.get(&name) {
        out.insert(name, value.clone());
    }
}

fn insert_fixed(out: &mut HeaderMap, name: &str, value: &str) -> Result<(), AdapterError> {
    let name = HeaderName::from_bytes(name.as_bytes())
        .map_err(|_| AdapterError::new(format!("header name {name:?} is invalid")))?;
    let value = HeaderValue::from_str(value)
        .map_err(|_| AdapterError::new(format!("header value for {name} is invalid")))?;
    out.insert(name, value);
    Ok(())
}

/// Classify an upstream response using only bounded, trusted structure. The
/// raw body is never forwarded; unknown or oversized bodies fall back to the
/// HTTP status class.
pub fn classify(response: &UpstreamResponse<'_>) -> Outcome {
    classify_http(None, response)
}

fn classify_http(protocol: Option<Protocol>, response: &UpstreamResponse<'_>) -> Outcome {
    let status = response.status;
    if (200..300).contains(&status) {
        return Outcome::Success;
    }
    let retry_after = retry_after(response.headers);
    let value = response
        .body
        .and_then(|body| serde_json::from_slice::<Value>(body).ok());
    if value
        .as_ref()
        .is_some_and(|value| structured_quota_code(protocol, value))
    {
        // A machine-readable code is a definitive exhaustion classification.
        // Replay after the response is a separate adapter contract: the
        // generic code is not by itself a no-execution/no-charge guarantee.
        return Outcome::QuotaExhausted;
    }
    let marked = value
        .as_ref()
        .and_then(|value| classify_markers(value, retry_after));
    // Responses nests the provider error under `response.error`; preserve that
    // classification before falling back to the HTTP status.
    let marked = if protocol == Some(Protocol::OpenAiResponses) {
        value
            .as_ref()
            .and_then(nested_response_error)
            .and_then(|error| classify_markers(error, retry_after))
            .or(marked)
    } else {
        marked
    };
    if let Some(outcome) = &marked {
        match outcome {
            // Quota text is never a structured guarantee. A bare 402 is
            // handled below as ambiguous; all other statuses keep their
            // classification (auth/rate/client).
            Outcome::QuotaAmbiguous | Outcome::QuotaExhausted => {}
            Outcome::ContentBlocked => return Outcome::ContentBlocked,
            // A nested/body rate-limit classification is more specific than a
            // 5xx status; 402 keeps the ambiguous treatment below.
            Outcome::RateLimited { .. } if status != 402 && status != 429 => {
                return outcome.clone()
            }
            _ => {}
        }
    }
    match status {
        // A bare 402, or quota-ish text without the structured code, may mean
        // the request was already executed: never replay it.
        402 => Outcome::QuotaAmbiguous,
        // A 429 is rate limiting unless the structured quota code above fired.
        // Text such as "quota" must not turn a rate limit into a quota verdict.
        429 => Outcome::RateLimited { retry_after },
        401 | 403 => Outcome::AuthExpired,
        408 | 425 | 502 | 503 | 504 | 529 => Outcome::Retryable,
        300..=399 => Outcome::Retryable,
        400..=499 => match marked {
            // Quota text without the structured code is not a quota verdict;
            // this status says the request itself was bad.
            Some(Outcome::QuotaExhausted) | Some(Outcome::QuotaAmbiguous) => Outcome::ClientError,
            Some(other) => other,
            None => Outcome::ClientError,
        },
        _ => Outcome::UpstreamInternal { status },
    }
}

/// A structured quota rejection (`error.code = "insufficient_quota"` in the
/// OpenAI shape). It is a definitive exhaustion classification, not proof of
/// no execution or no charge. Message text and bare status codes are never
/// enough.
fn structured_quota_code(protocol: Option<Protocol>, value: &Value) -> bool {
    let mut codes = Vec::new();
    if let Some(error) = value.get("error") {
        codes.push(error.get("code"));
    }
    codes.push(value.get("code"));
    if protocol == Some(Protocol::OpenAiResponses) {
        codes.push(value.pointer("/response/error/code"));
    }
    codes.into_iter().flatten().any(|code| {
        code.as_str()
            .is_some_and(|code| code.eq_ignore_ascii_case("insufficient_quota"))
    })
}

/// Classify a success-status (2xx) body that may carry a provider failure.
///
/// This is deliberately separate from [`classify`], which is HTTP-status
/// driven: a normal Responses object has `"error": null` and must stay a
/// success, while a 2xx body with a real error object must never be forwarded.
pub fn classify_body(protocol: Protocol, response: &UpstreamResponse<'_>) -> Option<Outcome> {
    if !(200..300).contains(&response.status) {
        return None;
    }
    let body = response.body?;
    let value: Value = serde_json::from_slice(body).ok()?;
    if !value.is_object() {
        return None;
    }
    if body_error_shaped(protocol, &value) {
        // A parsed provider error/quota envelope keeps its classification even
        // when the same body also carries a non-conformant stop reason: an
        // upstream-declared quota failure must still map to 402 and cool the
        // route rather than degrade into a generic protocol error.
        return Some(classify_failure_value(
            protocol,
            response.status,
            retry_after(response.headers),
            &value,
        ));
    }
    if protocol == Protocol::AnthropicMessages && anthropic_unknown_stop_reason(&value) {
        return Some(Outcome::UpstreamProtocol);
    }
    None
}

/// Anthropic Messages `stop_reason` values documented by the protocol. A
/// non-null value outside this set cannot be normalized faithfully: forwarding
/// it with a success status would leak an upstream payload the gateway does not
/// understand, so the body is a protocol failure instead.
const ANTHROPIC_STOP_REASONS: &[&str] = &[
    "end_turn",
    "max_tokens",
    "stop_sequence",
    "tool_use",
    "pause_turn",
    "refusal",
    "model_context_window_exceeded",
];

fn anthropic_unknown_stop_reason(value: &Value) -> bool {
    if value.get("type").and_then(Value::as_str) != Some("message") {
        return false;
    }
    match value.get("stop_reason") {
        None | Some(Value::Null) => false,
        Some(Value::String(reason)) => {
            !reason.is_empty() && !ANTHROPIC_STOP_REASONS.contains(&reason.as_str())
        }
        Some(_) => true,
    }
}

/// Classify one SSE event. `None` means it is not a recognized failure and may
/// be forwarded after normalization. `error: null` is never a failure.
pub fn classify_event(protocol: Protocol, value: &Value, event: Option<&str>) -> Option<Outcome> {
    if !event_error_shaped(protocol, value, event) {
        return None;
    }
    Some(classify_failure_value(protocol, 200, None, value))
}

fn non_null_error(value: &Value) -> Option<&Value> {
    value.get("error").filter(|error| !error.is_null())
}

fn nested_response_error(value: &Value) -> Option<&Value> {
    value.get("response").and_then(non_null_error)
}

/// Recognize a non-stream provider failure without confusing absent/null error
/// fields for one. The Responses protocol uses `error: null` on every normal
/// response, and `status: "failed"` for a failed one.
fn body_error_shaped(protocol: Protocol, value: &Value) -> bool {
    let kind = value.get("type").and_then(Value::as_str);
    kind == Some("error")
        || non_null_error(value).is_some()
        || (protocol == Protocol::OpenAiResponses
            && (kind == Some("response.failed")
                || nested_response_error(value).is_some()
                || std::iter::once(value)
                    .chain(value.get("response"))
                    .any(|response| {
                        response.get("status").and_then(Value::as_str) == Some("failed")
                    })))
}

fn event_error_shaped(protocol: Protocol, value: &Value, event: Option<&str>) -> bool {
    event == Some("error")
        || (protocol == Protocol::OpenAiResponses && event == Some("response.failed"))
        || body_error_shaped(protocol, value)
}

/// The error payload to derive classification markers from. Responses failures
/// nest the provider error under `response.error`; never forward that object.
fn failure_payload(protocol: Protocol, value: &Value) -> &Value {
    let direct = non_null_error(value);
    if protocol == Protocol::OpenAiResponses {
        nested_response_error(value).or(direct).unwrap_or(value)
    } else {
        direct.unwrap_or(value)
    }
}

fn classify_failure_value(
    protocol: Protocol,
    status: u16,
    retry_after: Option<u64>,
    value: &Value,
) -> Outcome {
    if structured_quota_code(Some(protocol), value) {
        return Outcome::QuotaExhausted;
    }
    // A body-level failure with a 2xx status has no meaningful HTTP status to
    // preserve; the client sees a stable gateway error instead.
    classify_markers(failure_payload(protocol, value), retry_after).unwrap_or(
        Outcome::UpstreamInternal {
            status: if (200..300).contains(&status) {
                502
            } else {
                status
            },
        },
    )
}

fn classify_markers(value: &Value, retry_after: Option<u64>) -> Option<Outcome> {
    let markers = markers_from_value(value);
    if contains_any(
        &markers,
        &[
            "insufficient_quota",
            "quota",
            "billing",
            "credit",
            "payment",
            "balance",
            "out of funds",
            "exceeded your current quota",
        ],
    ) {
        return Some(Outcome::QuotaAmbiguous);
    }
    if contains_any(
        &markers,
        &[
            "content_policy",
            "content-filter",
            "content_filter",
            "content filter",
            "safety",
            "responsible_ai",
            "blocked by policy",
        ],
    ) {
        return Some(Outcome::ContentBlocked);
    }
    if contains_any(
        &markers,
        &[
            "rate_limit",
            "rate limit",
            "too many requests",
            "resource_exhausted",
        ],
    ) {
        return Some(Outcome::RateLimited { retry_after });
    }
    if contains_any(
        &markers,
        &[
            "invalid_api_key",
            "invalid api key",
            "authentication",
            "unauthorized",
            "api key",
        ],
    ) {
        return Some(Outcome::AuthExpired);
    }
    None
}

fn markers_from_value(value: &Value) -> String {
    let mut markers = String::new();
    fn walk(value: &Value, out: &mut String, depth: usize) {
        if depth > 4 {
            return;
        }
        match value {
            Value::String(s) => {
                if out.len() + s.len() <= 4096 {
                    out.push_str(s);
                    out.push(' ');
                }
            }
            Value::Array(items) => {
                for item in items {
                    walk(item, out, depth + 1);
                }
            }
            Value::Object(map) => {
                for (key, child) in map {
                    if matches!(
                        key.as_str(),
                        "code" | "type" | "message" | "status" | "reason" | "error"
                    ) {
                        walk(child, out, depth + 1);
                    }
                }
            }
            _ => {}
        }
    }
    walk(value, &mut markers, 0);
    markers.make_ascii_lowercase();
    markers
}

fn contains_any(haystack: &str, needles: &[&str]) -> bool {
    needles.iter().any(|needle| haystack.contains(needle))
}

/// `Retry-After` as milliseconds. Accepts integer seconds and an HTTP-date
/// (IMF-fixdate); invalid values are ignored so the default cooldown applies.
/// A date in the past yields zero, which the breaker clamps to a minimal
/// cooldown. Fractional seconds are tolerated for compatibility.
fn retry_after(headers: &HeaderMap) -> Option<u64> {
    let raw = headers
        .get(header::RETRY_AFTER)
        .and_then(|v| v.to_str().ok())?
        .trim();
    if let Ok(seconds) = raw.parse::<u64>() {
        return Some(seconds.saturating_mul(1_000));
    }
    if let Ok(seconds) = raw.parse::<f64>() {
        if seconds.is_finite() && seconds >= 0.0 {
            return Some((seconds * 1_000.0).min(u64::MAX as f64) as u64);
        }
    }
    let date =
        time::OffsetDateTime::parse(raw, &time::format_description::well_known::Rfc2822).ok()?;
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .ok()?
        .as_secs() as i64;
    let delay = date.unix_timestamp().saturating_sub(now);
    Some((delay.max(0) as u64).saturating_mul(1_000))
}

#[path = "native_frame_evidence.rs"]
pub mod native_frame_evidence;

pub use native_frame_evidence::{
    project_native_frame, NativeFrameContext, NativeFrameEvidence, TerminalReasoning,
};

#[cfg(test)]
mod tests {
    use super::*;

    fn response(status: u16, body: &'static str) -> UpstreamResponse<'static> {
        // Leak the header map for the classification test lifetime.
        let headers = Box::leak(Box::new(HeaderMap::new()));
        UpstreamResponse {
            status,
            headers,
            body: Some(body.as_bytes()),
        }
    }

    fn response_borrowed(status: u16, body: &str) -> UpstreamResponse<'_> {
        let headers = Box::leak(Box::new(HeaderMap::new()));
        UpstreamResponse {
            status,
            headers,
            body: Some(body.as_bytes()),
        }
    }

    #[test]
    fn anthropic_stop_reason_is_validated_before_forwarding() {
        for reason in ANTHROPIC_STOP_REASONS {
            let body = format!(
                r#"{{"id":"msg_1","type":"message","content":[],"stop_reason":"{reason}","usage":{{"input_tokens":1,"output_tokens":1}}}}"#
            );
            assert_eq!(
                classify_body(Protocol::AnthropicMessages, &response_borrowed(200, &body)),
                None,
                "documented reason {reason} must stay a success"
            );
        }

        // Absent, null, and empty reasons are not "unknown nonempty" values.
        for body in [
            r#"{"id":"msg_1","type":"message","content":[]}"#,
            r#"{"id":"msg_1","type":"message","content":[],"stop_reason":null}"#,
            r#"{"id":"msg_1","type":"message","content":[],"stop_reason":""}"#,
        ] {
            assert_eq!(
                classify_body(Protocol::AnthropicMessages, &response(200, body)),
                None,
                "{body}"
            );
        }

        // An unknown nonempty reason is a protocol failure, so the content is
        // never forwarded. A malformed non-string reason is equally invalid.
        let unknown = r#"{"id":"msg_x","type":"message","role":"assistant","content":[{"type":"text","text":"CANARY"}],"stop_reason":"sparkle","stop_sequence":null,"usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}"#;
        assert_eq!(
            classify_body(Protocol::AnthropicMessages, &response(200, unknown)),
            Some(Outcome::UpstreamProtocol)
        );
        assert_eq!(
            classify_body(
                Protocol::AnthropicMessages,
                &response(200, r#"{"type":"message","stop_reason":7}"#)
            ),
            Some(Outcome::UpstreamProtocol)
        );

        // Non-2xx bodies and other upstream protocols are not touched by this
        // success-body check.
        assert_eq!(
            classify_body(Protocol::AnthropicMessages, &response(500, unknown)),
            None
        );
        assert_eq!(
            classify_body(Protocol::OpenAiChat, &response(200, unknown)),
            None
        );

        // The native Anthropic envelope must use its own api_error type at 502.
        let outcome = Outcome::UpstreamProtocol;
        assert_eq!(outcome.client_status(), 502);
        assert_eq!(outcome.code(), "api_error");
        assert!(!outcome.is_success());
    }

    #[test]
    fn model_context_window_exceeded_is_a_documented_stop_reason() {
        // This literal is intentionally not derived from the allowlist
        // constant: losing the value from the constant must fail this test.
        let body = r#"{"id":"msg_1","type":"message","content":[],"stop_reason":"model_context_window_exceeded","usage":{"input_tokens":1,"output_tokens":1}}"#;
        assert_eq!(
            classify_body(Protocol::AnthropicMessages, &response(200, body)),
            None,
            "the published context-window stop reason must stay a success"
        );
    }

    #[test]
    fn parsed_error_envelope_takes_priority_over_an_unknown_stop_reason() {
        // A provider can report a structured quota failure in a message body
        // whose stop reason the gateway does not recognize. The parsed error
        // envelope must keep its definitive classification (402 + route
        // cooling) instead of being replaced by a generic protocol error.
        let body = r#"{"id":"msg_x","type":"message","role":"assistant","content":[{"type":"text","text":"CANARY"}],"stop_reason":"sparkle","error":{"type":"insufficient_quota","code":"insufficient_quota","message":"quota CANARY"}}"#;
        let outcome = classify_body(Protocol::AnthropicMessages, &response(200, body));
        assert_eq!(outcome, Some(Outcome::QuotaExhausted));
        assert_eq!(
            outcome.as_ref().map(Outcome::client_status),
            Some(402),
            "a structured quota envelope keeps its actionable status"
        );

        let auth = r#"{"type":"message","stop_reason":"sparkle","error":{"type":"authentication_error","message":"bad key CANARY"}}"#;
        assert_eq!(
            classify_body(Protocol::AnthropicMessages, &response(200, auth)),
            Some(Outcome::AuthExpired)
        );
    }

    #[test]
    fn quota_is_definitive_with_a_structured_code_but_replay_is_not_default() {
        // The structured code is a definitive classification, but no generic
        // adapter contract authorizes replay on it alone.
        assert_eq!(
            classify(&response(
                429,
                r#"{"error":{"code":"insufficient_quota","message":"no credit"}}"#
            )),
            Outcome::QuotaExhausted
        );
        assert_eq!(
            classify(&response(
                402,
                r#"{"error":{"code":"insufficient_quota","message":"no credit"}}"#
            )),
            Outcome::QuotaExhausted
        );
        // Bare 402 and quota text are ambiguous: never replay them.
        assert_eq!(classify(&response(402, "")), Outcome::QuotaAmbiguous);
        assert_eq!(
            classify(&response(402, "payment required")),
            Outcome::QuotaAmbiguous
        );
        assert_eq!(
            classify(&response(402, r#"{"error":{"message":"quota exceeded"}}"#)),
            Outcome::QuotaAmbiguous
        );
        // A mere 429 with quota-ish text stays a rate limit, not a no-charge
        // guarantee.
        assert_eq!(
            classify(&response(429, r#"{"error":{"message":"quota"}}"#)),
            Outcome::RateLimited { retry_after: None }
        );
    }

    #[test]
    fn generic_quota_classification_does_not_authorize_replay_by_default() {
        let adapter = DeclarativeAdapter {
            id: "x".into(),
            protocol: Protocol::OpenAiChat,
            path: None,
            auth: AuthKind::None,
            fixed_headers: Vec::new(),
            pass_headers: Vec::new(),
            body_overrides: BodyOverrides::default(),
            chat_max_tokens_field: "max_tokens",
            model_map: BTreeMap::new(),
            capabilities: Capabilities::default_for(Protocol::OpenAiChat, Vec::new()),
        };
        let response = response(
            429,
            r#"{"error":{"code":"insufficient_quota","message":"no credit"}}"#,
        );
        assert_eq!(adapter.classify(&response), Outcome::QuotaExhausted);
        assert!(
            !adapter.replay_after_quota(&response),
            "the generic structured code is not a documented no-execution/no-charge contract"
        );
    }

    #[test]
    fn quota_and_rate_and_auth_are_distinct() {
        assert_eq!(
            classify(&response(
                429,
                r#"{"error":{"code":"insufficient_quota","message":"no credit"}}"#
            )),
            Outcome::QuotaExhausted
        );
        assert_eq!(
            classify(&response(
                429,
                r#"{"error":{"code":"rate_limit_exceeded","message":"slow down"}}"#
            )),
            Outcome::RateLimited { retry_after: None }
        );
        assert_eq!(
            classify(&response(
                401,
                r#"{"error":{"type":"authentication_error","message":"bad key"}}"#
            )),
            Outcome::AuthExpired
        );
        assert_eq!(
            classify(&response(403, r#"{"error":{"message":"forbidden"}}"#)),
            Outcome::AuthExpired
        );
    }

    #[test]
    fn content_filter_and_client_error_are_distinct() {
        assert_eq!(
            classify(&response(
                400,
                r#"{"error":{"code":"content_policy_violation","message":"blocked"}}"#
            )),
            Outcome::ContentBlocked
        );
        assert_eq!(
            classify(&response(
                400,
                r#"{"error":{"code":"invalid_request","message":"max_tokens"}}"#
            )),
            Outcome::ClientError
        );
    }

    #[test]
    fn transient_and_internal_5xx_are_distinct() {
        assert_eq!(classify(&response(502, "")), Outcome::Retryable);
        assert_eq!(classify(&response(529, "")), Outcome::Retryable);
        assert_eq!(
            classify(&response(500, "")),
            Outcome::UpstreamInternal { status: 500 }
        );
    }

    #[test]
    fn opaque_or_oversized_bodies_fall_back_to_status() {
        assert_eq!(
            classify(&response(429, "<html>rate limit</html>")),
            Outcome::RateLimited { retry_after: None }
        );
        // A 401 with quota-ish text is an auth failure, not a quota guarantee.
        assert_eq!(
            classify(&response(401, r#"{"error":{"message":"quota"}}"#)),
            Outcome::AuthExpired
        );
    }

    #[test]
    fn retry_after_parses_seconds_dates_and_rejects_invalid_values() {
        fn at(value: &'static str) -> UpstreamResponse<'static> {
            let headers = Box::leak(Box::new(HeaderMap::new()));
            headers.insert(header::RETRY_AFTER, HeaderValue::from_static(value));
            UpstreamResponse {
                status: 429,
                headers,
                body: None,
            }
        }
        assert_eq!(
            classify(&at("7")),
            Outcome::RateLimited {
                retry_after: Some(7_000)
            }
        );
        assert_eq!(
            classify(&at("1.5")),
            Outcome::RateLimited {
                retry_after: Some(1_500)
            }
        );
        // HTTP-date (IMF-fixdate) in the past parses to an immediate retry, not
        // "invalid": Some(0) distinguishes it from a rejected header (None).
        assert_eq!(
            classify(&at("Wed, 21 Oct 2015 07:28:00 GMT")),
            Outcome::RateLimited {
                retry_after: Some(0)
            }
        );
        // IMF-fixdate in the future parses; the breaker applies its own cap.
        let future = (time::OffsetDateTime::now_utc() + time::Duration::seconds(60))
            .format(&time::format_description::well_known::Rfc2822)
            .unwrap();
        let outcome = classify(&at(Box::leak(future.into_boxed_str())));
        let Outcome::RateLimited {
            retry_after: Some(ms),
        } = outcome
        else {
            panic!("expected a parsed date, got {outcome:?}");
        };
        assert!(
            (55_000..=60_000).contains(&ms),
            "a date about a minute ahead must yield a bounded delay: {ms}"
        );
        // Invalid values are ignored and the default cooldown applies.
        assert_eq!(
            classify(&at("not-a-date")),
            Outcome::RateLimited { retry_after: None }
        );
        assert_eq!(
            classify(&at("-3")),
            Outcome::RateLimited { retry_after: None }
        );
    }

    #[test]
    fn retry_after_is_parsed_from_headers() {
        let headers = Box::leak(Box::new(HeaderMap::new()));
        headers.insert(header::RETRY_AFTER, HeaderValue::from_static("7"));
        let response = UpstreamResponse {
            status: 429,
            headers,
            body: None,
        };
        assert_eq!(
            classify(&response),
            Outcome::RateLimited {
                retry_after: Some(7_000)
            }
        );
    }

    #[test]
    fn responses_error_null_is_success_but_a_failed_body_is_not() {
        // A normal Responses body always has `error: null`.
        let normal = response(
            200,
            r#"{"id":"resp_1","object":"response","status":"completed","error":null,"output":[]}"#,
        );
        assert_eq!(
            classify_body(Protocol::OpenAiResponses, &normal),
            None,
            "error:null must not be recognized as a failure"
        );

        let failed = response(
            200,
            r#"{"id":"resp_1","object":"response","status":"failed","error":{"code":"insufficient_quota","message":"CANARY"}}"#,
        );
        assert_eq!(
            classify_body(Protocol::OpenAiResponses, &failed),
            Some(Outcome::QuotaExhausted)
        );

        // A non-null top-level error is a failure even without status=failed.
        let direct = response(
            200,
            r#"{"error":{"type":"invalid_request_error","message":"CANARY"}}"#,
        );
        assert_eq!(
            classify_body(Protocol::OpenAiResponses, &direct),
            Some(Outcome::UpstreamInternal { status: 502 })
        );
    }

    #[test]
    fn body_failure_recognition_is_protocol_aware() {
        let chat_ok = response(200, r#"{"id":"x","error":null,"choices":[]}"#);
        assert_eq!(classify_body(Protocol::OpenAiChat, &chat_ok), None);
        let chat_bad = response(200, r#"{"error":{"code":"content_policy_violation"}}"#);
        assert_eq!(
            classify_body(Protocol::OpenAiChat, &chat_bad),
            Some(Outcome::ContentBlocked)
        );
        let anthropic_ok = response(200, r#"{"type":"message","error":null}"#);
        assert_eq!(
            classify_body(Protocol::AnthropicMessages, &anthropic_ok),
            None
        );
        let anthropic_bad = response(
            200,
            r#"{"type":"error","error":{"type":"authentication_error"}}"#,
        );
        assert_eq!(
            classify_body(Protocol::AnthropicMessages, &anthropic_bad),
            Some(Outcome::AuthExpired)
        );
    }

    #[test]
    fn explicit_markers_and_non_null_errors_survive_protocol_dispatch() {
        let explicit = response(200, r#"{"type":"error","message":"provider failed"}"#);
        assert_eq!(
            classify_body(Protocol::OpenAiChat, &explicit),
            Some(Outcome::UpstreamInternal { status: 502 })
        );

        for (protocol, event, value, want) in [
            (
                Protocol::OpenAiChat,
                Some("error"),
                serde_json::json!({"message":"provider failed"}),
                Outcome::UpstreamInternal { status: 502 },
            ),
            (
                Protocol::OpenAiChat,
                Some("message"),
                serde_json::json!({"type":"error"}),
                Outcome::UpstreamInternal { status: 502 },
            ),
            (
                Protocol::AnthropicMessages,
                Some("message_delta"),
                serde_json::json!({"error":{"type":"authentication_error"}}),
                Outcome::AuthExpired,
            ),
            (
                Protocol::OpenAiResponses,
                Some("message"),
                serde_json::json!({"type":"error"}),
                Outcome::UpstreamInternal { status: 502 },
            ),
            (
                Protocol::OpenAiResponses,
                Some("message"),
                serde_json::json!({"type":"response.failed","response":{"error":null}}),
                Outcome::UpstreamInternal { status: 502 },
            ),
            (
                Protocol::OpenAiResponses,
                None,
                serde_json::json!({"status":"failed","error":null}),
                Outcome::UpstreamInternal { status: 502 },
            ),
        ] {
            assert_eq!(
                classify_event(protocol, &value, event),
                Some(want),
                "{protocol:?}: {event:?} {value}"
            );
        }
    }

    #[test]
    fn responses_event_failure_is_shape_aware() {
        let completed: Value = serde_json::from_str(
            r#"{"type":"response.completed","response":{"id":"r","status":"completed","error":null}}"#,
        )
        .unwrap();
        assert_eq!(
            classify_event(
                Protocol::OpenAiResponses,
                &completed,
                Some("response.completed")
            ),
            None
        );

        let failed: Value = serde_json::from_str(
            r#"{"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":"insufficient_quota","message":"CANARY"}}}"#,
        )
        .unwrap();
        assert_eq!(
            classify_event(Protocol::OpenAiResponses, &failed, Some("response.failed")),
            Some(Outcome::QuotaExhausted)
        );

        let error_null: Value =
            serde_json::from_str(r#"{"type":"response.completed","error":null}"#).unwrap();
        assert_eq!(
            classify_event(Protocol::OpenAiResponses, &error_null, None),
            None
        );
    }

    #[test]
    fn chat_and_messages_event_failure_recognition() {
        let chat_ok: Value = serde_json::from_str(r#"{"choices":[],"error":null}"#).unwrap();
        assert_eq!(classify_event(Protocol::OpenAiChat, &chat_ok, None), None);
        let chat_bad: Value =
            serde_json::from_str(r#"{"error":{"message":"rate limit CANARY"}}"#).unwrap();
        assert_eq!(
            classify_event(Protocol::OpenAiChat, &chat_bad, None),
            Some(Outcome::RateLimited { retry_after: None })
        );

        let messages_error: Value = serde_json::from_str(
            r#"{"type":"error","error":{"type":"overloaded_error","message":"CANARY"}}"#,
        )
        .unwrap();
        assert_eq!(
            classify_event(Protocol::AnthropicMessages, &messages_error, Some("error")),
            Some(Outcome::UpstreamInternal { status: 502 })
        );
        let messages_ok: Value = serde_json::from_str(r#"{"type":"message_stop"}"#).unwrap();
        assert_eq!(
            classify_event(
                Protocol::AnthropicMessages,
                &messages_ok,
                Some("message_stop")
            ),
            None
        );
    }

    #[test]
    fn declarative_adapter_applies_auth_headers_and_model_mapping() {
        let mut map = BTreeMap::new();
        map.insert("alias".to_string(), "real-model".to_string());
        let adapter = DeclarativeAdapter {
            id: "x".into(),
            protocol: Protocol::AnthropicMessages,
            path: None,
            auth: AuthKind::XApiKey,
            fixed_headers: vec![("anthropic-version".into(), "2023-06-01".into())],
            pass_headers: vec!["anthropic-beta".into()],
            body_overrides: BodyOverrides::default(),
            chat_max_tokens_field: "max_tokens",
            model_map: map,
            capabilities: Capabilities::default_for(
                Protocol::AnthropicMessages,
                vec!["alias".into()],
            ),
        };
        let mut inbound = HeaderMap::new();
        inbound.insert("anthropic-beta", HeaderValue::from_static("beta-x"));
        inbound.insert("cookie", HeaderValue::from_static("secret"));
        let request = AdapterRequest {
            credential: Some("key-123"),
            inbound_headers: &inbound,
        };
        let headers = adapter.build_headers(&request).unwrap();
        assert_eq!(headers.get("x-api-key").unwrap(), "key-123");
        assert!(headers.get("x-api-key").unwrap().is_sensitive());
        assert_eq!(headers.get("anthropic-beta").unwrap(), "beta-x");
        assert_eq!(headers.get("cookie"), None);
        assert_eq!(adapter.upstream_model("alias", "configured"), "real-model");
        assert_eq!(adapter.upstream_model("other", "configured"), "configured");
        assert_eq!(
            adapter.upstream_path(Protocol::AnthropicMessages),
            "/v1/messages"
        );
    }

    #[test]
    fn prompt_cache_key_field_is_openai_only_and_cache_capable() {
        let base = DeclarativeAdapter {
            id: "x".into(),
            protocol: Protocol::OpenAiChat,
            path: None,
            auth: AuthKind::None,
            fixed_headers: Vec::new(),
            pass_headers: Vec::new(),
            body_overrides: BodyOverrides::default(),
            chat_max_tokens_field: "max_tokens",
            model_map: BTreeMap::new(),
            capabilities: Capabilities::default_for(Protocol::OpenAiChat, vec!["alias".into()]),
        };
        assert_eq!(
            base.prompt_cache_key_field(),
            Some("prompt_cache_key"),
            "OpenAI protocols carry an explicit prompt cache key"
        );
        let mut responses = base.clone();
        responses.protocol = Protocol::OpenAiResponses;
        assert_eq!(responses.prompt_cache_key_field(), Some("prompt_cache_key"));
        let mut anthropic = base.clone();
        anthropic.protocol = Protocol::AnthropicMessages;
        anthropic.capabilities = Capabilities::default_for(Protocol::AnthropicMessages, Vec::new());
        assert_eq!(
            anthropic.prompt_cache_key_field(),
            None,
            "Anthropic expresses caching through content blocks"
        );
        let mut no_cache = base;
        no_cache.capabilities.supports_cache = false;
        assert_eq!(
            no_cache.prompt_cache_key_field(),
            None,
            "an upstream without cache support must not receive the field"
        );
    }
}
