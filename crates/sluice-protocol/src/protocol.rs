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
}

impl Protocol {
    pub fn as_str(self) -> &'static str {
        match self {
            Protocol::OpenAiChat => "openai-chat",
            Protocol::OpenAiResponses => "openai-responses",
            Protocol::AnthropicMessages => "anthropic-messages",
        }
    }

    /// The only path this protocol serves. Used for both directions so a client
    /// request to /v1/messages reaches /v1/messages on the upstream side.
    pub fn endpoint(self) -> &'static str {
        match self {
            Protocol::OpenAiChat => "/v1/chat/completions",
            Protocol::OpenAiResponses => "/v1/responses",
            Protocol::AnthropicMessages => "/v1/messages",
        }
    }

    /// Whether the protocol's streaming responses are server-sent events.
    pub fn uses_sse(self) -> bool {
        matches!(
            self,
            Protocol::OpenAiChat | Protocol::OpenAiResponses | Protocol::AnthropicMessages
        )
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
            // Chat streams are untyped `data:` frames.
            Protocol::OpenAiChat => false,
        }
    }
}
