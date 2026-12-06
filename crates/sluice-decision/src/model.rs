//! Public value types shared by the decision codecs.

/// One of the four decision wires. These are the vendor wire protocols, not
/// chat protocols and not a routing configuration.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Protocol {
    SystemOne,
    OpenAiDecisions,
    GeminiDecisions,
    OpenRouterDecisions,
}

impl Protocol {
    pub fn id(self) -> &'static str {
        match self {
            Protocol::SystemOne => "system-one",
            Protocol::OpenAiDecisions => "openai-decisions",
            Protocol::GeminiDecisions => "gemini-decisions",
            Protocol::OpenRouterDecisions => "openrouter-decisions",
        }
    }

    pub fn from_id(value: &str) -> Option<Self> {
        match value {
            "system-one" => Some(Protocol::SystemOne),
            "openai-decisions" => Some(Protocol::OpenAiDecisions),
            "gemini-decisions" => Some(Protocol::GeminiDecisions),
            "openrouter-decisions" => Some(Protocol::OpenRouterDecisions),
            _ => None,
        }
    }

    /// The vendor wire path, relative to the configured base.
    pub fn wire_path(self) -> &'static str {
        match self {
            Protocol::SystemOne => "/v1/systemone",
            Protocol::OpenAiDecisions => "/v1/decisions",
            Protocol::GeminiDecisions => "/v1beta/decisions",
            Protocol::OpenRouterDecisions => "/api/alpha/decisions",
        }
    }
}

/// Stable adapter outcomes. The codes are the contract; vendor text never is.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ErrorCode {
    InvalidJson,
    InvalidBody,
    UnsupportedFeature,
    UpstreamFailed,
    ContentBlocked,
    UpstreamRejected,
}

impl ErrorCode {
    pub fn as_str(self) -> &'static str {
        match self {
            ErrorCode::InvalidJson => "invalid_json",
            ErrorCode::InvalidBody => "invalid_body",
            ErrorCode::UnsupportedFeature => "unsupported_feature",
            ErrorCode::UpstreamFailed => "upstream_failed",
            ErrorCode::ContentBlocked => "content_blocked",
            ErrorCode::UpstreamRejected => "upstream_rejected",
        }
    }
}

/// A local rejection or a representability failure.
///
/// `diagnostic` is optional public context for the client: a fixed-vocabulary
/// sentence naming the question, field and limit or constraint at fault. It
/// never carries a request value, an upstream body, a credential or vendor
/// text. A caller may render it as the client error message; a nil diagnostic
/// keeps the existing stable code-only surface.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CodecError {
    pub status: u16,
    pub code: ErrorCode,
    pub diagnostic: Option<String>,
}

impl CodecError {
    pub(crate) const fn invalid_json() -> Self {
        Self {
            status: 400,
            code: ErrorCode::InvalidJson,
            diagnostic: None,
        }
    }

    pub(crate) const fn invalid_body() -> Self {
        Self {
            status: 400,
            code: ErrorCode::InvalidBody,
            diagnostic: None,
        }
    }

    pub(crate) const fn unsupported() -> Self {
        Self {
            status: 400,
            code: ErrorCode::UnsupportedFeature,
            diagnostic: None,
        }
    }

    pub(crate) const fn upstream_failed() -> Self {
        Self {
            status: 502,
            code: ErrorCode::UpstreamFailed,
            diagnostic: None,
        }
    }

    pub(crate) const fn content_blocked() -> Self {
        Self {
            status: 400,
            code: ErrorCode::ContentBlocked,
            diagnostic: None,
        }
    }

    /// Attach one public diagnostic sentence. Call sites pass fixed package
    /// text, limit numbers and (at most) a safe client question name.
    pub(crate) fn explain(mut self, message: impl Into<String>) -> Self {
        self.diagnostic = Some(message.into());
        self
    }
}

/// Capabilities the router already established for the selected target. The
/// codec trusts these facts and never infers them from a fixture, a model name
/// or an incoming lookalike field.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Capabilities {
    /// The target independently accepts JSON image media/assets.
    pub images: bool,
    /// Structured state/instructions/criteria may pass through unchanged.
    pub structured: bool,
    /// The target supports `box` questions.
    pub boxes: bool,
    /// The route's model is the exact pinned serving model at this endpoint,
    /// not a public alias or an inferred revision.
    pub exact_model: bool,
}

impl Capabilities {
    /// The conservative native text profile. An exact serving model is a
    /// separately established fact, so it is not assumed here.
    pub const TEXT: Self = Self {
        images: false,
        structured: false,
        boxes: false,
        exact_model: false,
    };
}

impl Default for Capabilities {
    fn default() -> Self {
        Self::TEXT
    }
}

/// The selected upstream route for this request.
#[derive(Debug, Clone, Copy)]
pub struct TargetRoute<'a> {
    pub protocol: Protocol,
    pub model: &'a str,
    pub capabilities: Capabilities,
}

impl<'a> TargetRoute<'a> {
    pub fn new(protocol: Protocol, model: &'a str) -> Self {
        Self {
            protocol,
            model,
            capabilities: Capabilities::default(),
        }
    }

    pub fn with_capabilities(mut self, capabilities: Capabilities) -> Self {
        self.capabilities = capabilities;
        self
    }
}

/// A translated outbound request.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TranslatedRequest {
    pub body: Vec<u8>,
    /// The TypeSafe Danger Zone image opt-in must be added by the transport.
    pub danger_zone_images: bool,
}

/// Usage counters observed on the upstream response with equivalent names.
/// Absent counters stay absent; this type never guesses or derives a total.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Usage {
    pub input_tokens: Option<u64>,
    pub output_tokens: Option<u64>,
    pub total_tokens: Option<u64>,
    pub cached_tokens: Option<u64>,
    pub cache_write_tokens: Option<u64>,
    pub reasoning_tokens: Option<u64>,
    /// OpenRouter cost is an observation, kept as its exact JSON number text.
    pub cost: Option<String>,
}

impl Usage {
    pub fn is_empty(&self) -> bool {
        self.input_tokens.is_none()
            && self.output_tokens.is_none()
            && self.total_tokens.is_none()
            && self.cached_tokens.is_none()
            && self.cache_write_tokens.is_none()
            && self.reasoning_tokens.is_none()
            && self.cost.is_none()
    }
}

/// A translated client response.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TranslatedResponse {
    pub body: Vec<u8>,
    pub usage: Option<Usage>,
}

/// The client-visible classification of a non-2xx upstream reply. The status is
/// the authoritative eligible HTTP status; the body is never echoed.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct UpstreamError {
    pub status: u16,
    pub code: ErrorCode,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn exact_model_is_not_assumed_by_default() {
        let text = Capabilities::TEXT;
        assert!(!text.exact_model);
        assert!(!Capabilities::default().exact_model);
        assert!(
            !TargetRoute::new(Protocol::SystemOne, "jev-latest")
                .capabilities
                .exact_model
        );
    }
}
