// SPDX-License-Identifier: Apache-2.0
//! Wire protocols Sluice speaks, inbound and outbound.

use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
pub enum Protocol {
    #[serde(rename = "openai-chat")]
    OpenAiChat,
    #[serde(rename = "openai-responses")]
    OpenAiResponses,
    #[serde(rename = "anthropic-messages")]
    AnthropicMessages,
    #[serde(rename = "gemini")]
    Gemini,
    #[serde(rename = "ollama")]
    Ollama,
}

impl Protocol {
    /// Parse one conversation protocol id. The decision protocols are outside
    /// this conversation crate and return `None`.
    pub fn from_id(id: &str) -> Option<Self> {
        match id {
            "openai-chat" => Some(Protocol::OpenAiChat),
            "openai-responses" => Some(Protocol::OpenAiResponses),
            "anthropic-messages" => Some(Protocol::AnthropicMessages),
            "gemini" => Some(Protocol::Gemini),
            "ollama" => Some(Protocol::Ollama),
            _ => None,
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Protocol::OpenAiChat => "openai-chat",
            Protocol::OpenAiResponses => "openai-responses",
            Protocol::AnthropicMessages => "anthropic-messages",
            Protocol::Gemini => "gemini",
            Protocol::Ollama => "ollama",
        }
    }

    /// The path this protocol serves when the model is not part of the path.
    /// Gemini uses [`Protocol::request_path`] instead.
    pub fn endpoint(self) -> &'static str {
        match self {
            Protocol::OpenAiChat => "/v1/chat/completions",
            Protocol::OpenAiResponses => "/v1/responses",
            Protocol::AnthropicMessages => "/v1/messages",
            Protocol::Gemini => "/v1beta/models",
            Protocol::Ollama => "/api/chat",
        }
    }

    /// Upstream path for one model and streaming mode. Gemini carries both in
    /// the path; every other conversation protocol carries only a fixed path.
    /// A model that could add a method, query or path segment is refused.
    pub fn request_path(self, model: &str, stream: bool) -> Option<String> {
        match self {
            Protocol::Gemini => {
                let wire = gemini_wire_model(model)?;
                if stream {
                    Some(format!(
                        "/v1beta/models/{wire}:streamGenerateContent?alt=sse"
                    ))
                } else {
                    Some(format!("/v1beta/models/{wire}:generateContent"))
                }
            }
            _ => Some(self.endpoint().to_string()),
        }
    }

    /// Whether the protocol's streaming responses are server-sent events.
    pub fn uses_sse(self) -> bool {
        !matches!(self, Protocol::Ollama)
    }

    /// Whether the protocol defaults to streaming when the body omits the
    /// field. Ollama streams unless the client explicitly says otherwise.
    pub fn default_stream(self) -> bool {
        matches!(self, Protocol::Ollama)
    }

    /// Whether the model travels in the request path rather than the body.
    pub fn model_in_path(self) -> bool {
        matches!(self, Protocol::Gemini)
    }

    /// Whether streaming is selected by the request path rather than a body
    /// field.
    pub fn stream_in_path(self) -> bool {
        matches!(self, Protocol::Gemini)
    }

    /// Event names a client may receive. Framing names are bounded by length
    /// and character set; a provider cannot smuggle an arbitrary event name
    /// through the normalizer.
    pub fn known_event(self, name: &str) -> bool {
        let safe = name.len() <= 64
            && name
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'-'));
        if !safe {
            return false;
        }
        match self {
            Protocol::AnthropicMessages => {
                name == "ping"
                    || name == "error"
                    || name.starts_with("message_")
                    || name.starts_with("content_block_")
            }
            Protocol::OpenAiResponses => name == "error" || name.starts_with("response."),
            // Chat, Gemini and Ollama streams are untyped data frames (SSE or
            // NDJSON).
            Protocol::OpenAiChat | Protocol::Gemini | Protocol::Ollama => false,
        }
    }
}

/// Percent-encode a Gemini wire model. Exactly one optional `models/` prefix
/// is accepted; every byte outside the unreserved set is escaped, so the model
/// cannot introduce a method, query or extra path segment.
pub fn gemini_wire_model(model: &str) -> Option<String> {
    let wire = model.strip_prefix("models/").unwrap_or(model);
    if wire.is_empty() || wire == "." || wire == ".." || wire.contains(['/', '\\']) {
        return None;
    }
    let mut out = String::with_capacity(wire.len());
    for byte in wire.bytes() {
        let allowed = byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'.' | b'_' | b'~');
        if allowed {
            out.push(char::from(byte));
        } else {
            out.push('%');
            out.push(char::from(b"0123456789ABCDEF"[(byte >> 4) as usize]));
            out.push(char::from(b"0123456789ABCDEF"[(byte & 0x0f) as usize]));
        }
    }
    Some(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn gemini_model_is_percent_encoded_without_path_injection() {
        assert_eq!(
            gemini_wire_model("wire-large").as_deref(),
            Some("wire-large")
        );
        assert_eq!(
            gemini_wire_model("models/a#b%c").as_deref(),
            Some("a%23b%25c")
        );
        assert_eq!(
            gemini_wire_model("模 型:1?").as_deref(),
            Some("%E6%A8%A1%20%E5%9E%8B%3A1%3F")
        );
        for bad in ["", ".", "..", "a/b", "a\\b", "models/"] {
            assert_eq!(gemini_wire_model(bad), None, "{bad}");
        }
    }

    #[test]
    fn framing_facts_are_protocol_specific() {
        assert!(Protocol::Ollama.default_stream());
        assert!(!Protocol::Ollama.uses_sse());
        assert!(Protocol::Gemini.model_in_path());
        assert!(Protocol::Gemini.stream_in_path());
        assert_eq!(
            Protocol::Gemini.request_path("wire", true).as_deref(),
            Some("/v1beta/models/wire:streamGenerateContent?alt=sse")
        );
        assert_eq!(
            Protocol::Ollama.request_path("wire", true).as_deref(),
            Some("/api/chat")
        );
    }
}
