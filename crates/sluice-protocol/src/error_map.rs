// SPDX-License-Identifier: Apache-2.0
//! Client-visible projection of a classified upstream failure.
//!
//! [`Outcome`] owns the classification only. The status, stable code and
//! protocol-native error type a client receives are a caller policy, passed as
//! an [`ErrorMapping`]. This crate ships two mappings:
//!
//! - [`DefaultErrorMapping`] follows the shared conversation fixtures and the
//!   gateway's native client envelopes.
//! - [`ImportedErrorMapping`] reproduces the single-protocol error surface this
//!   crate exposed at import, kept for callers that already depend on it.
//!
//! Callers may implement [`ErrorMapping`] to supply their own policy without
//! changing the classification.

use crate::adapter::Outcome;
use crate::protocol::Protocol;

/// One client-visible error surface. `code` is the stable machine code; for
/// OpenAI Responses it is also the native `error.type`. `error_type` is the
/// protocol-native type where the protocol uses a separate one, such as
/// Anthropic Messages `authentication_error`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ClientError {
    pub status: u16,
    pub code: String,
    pub error_type: Option<String>,
    pub message: String,
    pub retry_after_ms: Option<u64>,
}

/// Where the classified failure was observed. The origin is part of the
/// mapping input because a 200 body or stream failure is not an HTTP error
/// status even though it carries one on the wire.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FailureOrigin {
    /// A non-2xx upstream HTTP response.
    HttpResponse,
    /// A 2xx upstream body carrying a provider error envelope.
    SuccessBody,
    /// A recognized failure frame inside a 200 stream.
    StreamFrame,
}

/// One mapping input. `upstream_status` is the original HTTP status; it
/// preserves distinctions such as 400 vs 422 and 401 vs 403 that the
/// classification intentionally does not fold.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ErrorContext {
    pub client: Protocol,
    pub upstream_status: u16,
    pub origin: FailureOrigin,
}

/// Caller-supplied client error policy applied after classification.
pub trait ErrorMapping {
    fn map(&self, outcome: &Outcome, context: &ErrorContext) -> ClientError;
}

/// The shared conversation policy: status and code match the gateway's native
/// client envelopes, and Anthropic Messages receives its own documented error
/// type for the mapped status.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct DefaultErrorMapping;

/// The single-protocol error surface exposed at import. It is preserved for
/// callers that need the exact earlier `Outcome` accessors through a mapping.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct ImportedErrorMapping;

impl ErrorMapping for ImportedErrorMapping {
    fn map(&self, outcome: &Outcome, _context: &ErrorContext) -> ClientError {
        let code = outcome.code();
        ClientError {
            status: outcome.client_status(),
            code: code.to_owned(),
            error_type: Some(code.to_owned()),
            message: outcome.message().to_owned(),
            retry_after_ms: outcome.retry_after_ms(),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Category {
    Success,
    Auth,
    RateLimited,
    Rejected,
    Quota,
    Unavailable,
    ProtocolMismatch,
    StreamFailed,
}

impl ErrorMapping for DefaultErrorMapping {
    fn map(&self, outcome: &Outcome, context: &ErrorContext) -> ClientError {
        let category = category(outcome, context);
        let (status, code, message) = match category {
            Category::Success => (200, "ok", "ok"),
            Category::Auth => (
                auth_status(context.upstream_status),
                "upstream_auth_failed",
                "the upstream credential is invalid or expired; contact the operator",
            ),
            Category::RateLimited => (
                429,
                "upstream_rate_limited",
                "the upstream rate limit was reached; retry later",
            ),
            Category::Rejected => (
                rejected_status(context.upstream_status),
                "upstream_rejected",
                "the upstream rejected the request as invalid",
            ),
            Category::Quota => (
                402,
                "upstream_rejected",
                "the upstream account has insufficient quota; contact the operator",
            ),
            Category::Unavailable => (
                502,
                "upstream_unavailable",
                "the upstream is temporarily unavailable; retry shortly",
            ),
            Category::ProtocolMismatch => (
                502,
                "upstream_protocol_mismatch",
                "the upstream returned a response that does not conform to the protocol",
            ),
            Category::StreamFailed => (502, "stream_failed", "upstream reported a stream error"),
        };
        let error_type = match context.client {
            Protocol::OpenAiChat => None,
            Protocol::OpenAiResponses => Some(code.to_owned()),
            Protocol::AnthropicMessages => Some(messages_error_type(status).to_owned()),
        };
        ClientError {
            status,
            code: code.to_owned(),
            error_type,
            message: message.to_owned(),
            retry_after_ms: outcome.retry_after_ms(),
        }
    }
}

fn category(outcome: &Outcome, context: &ErrorContext) -> Category {
    match outcome {
        Outcome::Success => Category::Success,
        Outcome::AuthExpired => Category::Auth,
        Outcome::RateLimited { .. } => Category::RateLimited,
        Outcome::ClientError | Outcome::ContentBlocked => Category::Rejected,
        Outcome::QuotaExhausted | Outcome::QuotaAmbiguous => Category::Quota,
        Outcome::Retryable => {
            // A retryable 4xx keeps the request-rejection status; a redirect or
            // transient 5xx is the gateway's 502.
            if (400..=499).contains(&context.upstream_status) {
                Category::Rejected
            } else {
                Category::Unavailable
            }
        }
        Outcome::UpstreamProtocol => Category::ProtocolMismatch,
        Outcome::UpstreamInternal { .. } => match context.origin {
            FailureOrigin::SuccessBody => Category::ProtocolMismatch,
            FailureOrigin::StreamFrame => Category::StreamFailed,
            FailureOrigin::HttpResponse => Category::Unavailable,
        },
    }
}

fn auth_status(upstream_status: u16) -> u16 {
    match upstream_status {
        401 | 403 => upstream_status,
        _ => 401,
    }
}

fn rejected_status(upstream_status: u16) -> u16 {
    if (400..=499).contains(&upstream_status) {
        upstream_status
    } else {
        400
    }
}

/// Anthropic Messages derives the error type from the client status, matching
/// the protocol's documented envelope rather than the gateway code.
fn messages_error_type(status: u16) -> &'static str {
    match status {
        401 => "authentication_error",
        403 => "permission_error",
        404 => "not_found_error",
        413 => "request_too_large",
        429 => "rate_limit_error",
        529 => "overloaded_error",
        status if status >= 500 => "api_error",
        _ => "invalid_request_error",
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::adapter::{classify, classify_body, classify_event, UpstreamResponse};
    use http::{HeaderMap, HeaderValue};
    use serde_json::{json, Value};

    fn response(status: u16, body: &'static str) -> UpstreamResponse<'static> {
        let headers = Box::leak(Box::new(HeaderMap::new()));
        UpstreamResponse {
            status,
            headers,
            body: Some(body.as_bytes()),
        }
    }

    fn response_with_retry_after(status: u16, body: &'static str) -> UpstreamResponse<'static> {
        let headers = Box::leak(Box::new(HeaderMap::new()));
        headers.insert(http::header::RETRY_AFTER, HeaderValue::from_static("7"));
        UpstreamResponse {
            status,
            headers,
            body: Some(body.as_bytes()),
        }
    }

    fn classify_http(upstream: Protocol, status: u16, body: &'static str) -> Outcome {
        match classify(&response(status, body)) {
            Outcome::Success if (200..300).contains(&status) => {
                classify_body(upstream, &response(status, body))
                    .expect("a 2xx fixture carries a failure envelope")
            }
            outcome => outcome,
        }
    }

    fn origin_for(status: u16) -> FailureOrigin {
        if (200..300).contains(&status) {
            FailureOrigin::SuccessBody
        } else {
            FailureOrigin::HttpResponse
        }
    }

    fn context(client: Protocol, status: u16) -> ErrorContext {
        ErrorContext {
            client,
            upstream_status: status,
            origin: origin_for(status),
        }
    }

    #[test]
    fn default_mapping_matches_the_shared_conversation_error_surfaces() {
        let chat_body = r#"{"error":{"message":"synthetic upstream error"}}"#;
        let message_cases = [
            (
                Protocol::AnthropicMessages,
                Protocol::OpenAiChat,
                401,
                chat_body,
                401,
                "upstream_auth_failed",
                None,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::AnthropicMessages,
                401,
                chat_body,
                401,
                "upstream_auth_failed",
                Some("authentication_error"),
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                200,
                r#"{"error":{"message":"synthetic envelope","type":"api_error"}}"#,
                502,
                "upstream_protocol_mismatch",
                None,
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::AnthropicMessages,
                400,
                chat_body,
                400,
                "upstream_rejected",
                Some("invalid_request_error"),
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::AnthropicMessages,
                401,
                chat_body,
                401,
                "upstream_auth_failed",
                Some("authentication_error"),
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::AnthropicMessages,
                500,
                chat_body,
                502,
                "upstream_unavailable",
                Some("api_error"),
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                400,
                chat_body,
                400,
                "upstream_rejected",
                None,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                401,
                chat_body,
                401,
                "upstream_auth_failed",
                None,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                422,
                chat_body,
                422,
                "upstream_rejected",
                None,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                429,
                chat_body,
                429,
                "upstream_rate_limited",
                None,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                500,
                chat_body,
                502,
                "upstream_unavailable",
                None,
            ),
            (
                Protocol::OpenAiResponses,
                Protocol::OpenAiResponses,
                401,
                chat_body,
                401,
                "upstream_auth_failed",
                Some("upstream_auth_failed"),
            ),
            (
                Protocol::OpenAiResponses,
                Protocol::OpenAiResponses,
                429,
                chat_body,
                429,
                "upstream_rate_limited",
                Some("upstream_rate_limited"),
            ),
            (
                Protocol::OpenAiResponses,
                Protocol::OpenAiResponses,
                500,
                chat_body,
                502,
                "upstream_unavailable",
                Some("upstream_unavailable"),
            ),
        ];
        for (upstream, client, status, body, want_status, want_code, want_type) in message_cases {
            let outcome = classify_http(upstream, status, body);
            let surface = DefaultErrorMapping.map(&outcome, &context(client, status));
            assert_eq!(surface.status, want_status, "{client:?} {status}");
            assert_eq!(surface.code, want_code, "{client:?} {status}");
            assert_eq!(
                surface.error_type.as_deref(),
                want_type,
                "{client:?} {status}"
            );
            assert!(!surface.message.trim().is_empty());
        }

        let stream_error: Value = json!({
            "type": "error",
            "error": {"type": "api_error", "message": "synthetic stream error"}
        });
        let outcome = classify_event(Protocol::AnthropicMessages, &stream_error, Some("error"))
            .expect("the stream error frame is a failure");
        let surface = DefaultErrorMapping.map(
            &outcome,
            &ErrorContext {
                client: Protocol::OpenAiChat,
                upstream_status: 200,
                origin: FailureOrigin::StreamFrame,
            },
        );
        assert_eq!(surface.status, 502);
        assert_eq!(surface.code, "stream_failed");

        let bom = DefaultErrorMapping.map(
            &Outcome::UpstreamProtocol,
            &ErrorContext {
                client: Protocol::OpenAiResponses,
                upstream_status: 200,
                origin: FailureOrigin::StreamFrame,
            },
        );
        assert_eq!(bom.status, 502);
        assert_eq!(bom.code, "upstream_protocol_mismatch");
        assert_eq!(
            bom.error_type.as_deref(),
            Some("upstream_protocol_mismatch")
        );

        // A classification that is retryable but carries a request-shaped 4xx
        // keeps the rejection status instead of becoming a 502.
        let timeout = DefaultErrorMapping.map(
            &Outcome::Retryable,
            &ErrorContext {
                client: Protocol::OpenAiChat,
                upstream_status: 408,
                origin: FailureOrigin::HttpResponse,
            },
        );
        assert_eq!(
            (timeout.status, timeout.code.as_str()),
            (408, "upstream_rejected")
        );
    }

    #[test]
    fn imported_mapping_reproduces_the_imported_surfaces_exactly() {
        let body = r#"{"error":{"message":"synthetic upstream error"}}"#;
        let cases = [
            (
                Protocol::AnthropicMessages,
                Protocol::OpenAiChat,
                401,
                body,
                502,
                "upstream_auth_error",
            ),
            (
                Protocol::OpenAiChat,
                Protocol::AnthropicMessages,
                401,
                body,
                502,
                "upstream_auth_error",
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                200,
                r#"{"error":{"message":"synthetic envelope","type":"api_error"}}"#,
                502,
                "upstream_error",
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::AnthropicMessages,
                400,
                body,
                400,
                "invalid_request",
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::AnthropicMessages,
                401,
                body,
                502,
                "upstream_auth_error",
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::AnthropicMessages,
                500,
                body,
                502,
                "upstream_error",
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                400,
                body,
                400,
                "invalid_request",
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                401,
                body,
                502,
                "upstream_auth_error",
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                422,
                body,
                400,
                "invalid_request",
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                429,
                body,
                429,
                "rate_limit_error",
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiChat,
                500,
                body,
                502,
                "upstream_error",
            ),
            (
                Protocol::OpenAiResponses,
                Protocol::OpenAiResponses,
                401,
                body,
                502,
                "upstream_auth_error",
            ),
            (
                Protocol::OpenAiResponses,
                Protocol::OpenAiResponses,
                429,
                body,
                429,
                "rate_limit_error",
            ),
            (
                Protocol::OpenAiResponses,
                Protocol::OpenAiResponses,
                500,
                body,
                502,
                "upstream_error",
            ),
        ];
        for (upstream, client, status, body, want_status, want_code) in cases {
            let outcome = classify_http(upstream, status, body);
            let surface = ImportedErrorMapping.map(&outcome, &context(client, status));
            assert_eq!(
                (surface.status, surface.code.as_str()),
                (want_status, want_code),
                "{client:?} {status}"
            );
            assert_eq!(
                surface.error_type.as_deref(),
                Some(want_code),
                "{client:?} {status}"
            );
            assert!(!surface.message.trim().is_empty());
        }

        let retained = classify(&response_with_retry_after(429, body));
        let surface = ImportedErrorMapping.map(
            &retained,
            &ErrorContext {
                client: Protocol::OpenAiChat,
                upstream_status: 429,
                origin: FailureOrigin::HttpResponse,
            },
        );
        assert_eq!(surface.retry_after_ms, Some(7_000));

        let stream_error: Value = json!({
            "type": "error",
            "error": {"type": "api_error", "message": "synthetic stream error"}
        });
        let outcome = classify_event(Protocol::AnthropicMessages, &stream_error, Some("error"))
            .expect("the stream error frame is a failure");
        let surface = ImportedErrorMapping.map(
            &outcome,
            &ErrorContext {
                client: Protocol::OpenAiChat,
                upstream_status: 200,
                origin: FailureOrigin::StreamFrame,
            },
        );
        assert_eq!(surface.status, 502);
        assert_eq!(surface.code, "upstream_error");

        // The pre-import accessors remain the frozen reference for the
        // imported mapping; every variant keeps its exact earlier surface.
        let samples = [
            Outcome::Success,
            Outcome::Retryable,
            Outcome::RateLimited {
                retry_after: Some(1_500),
            },
            Outcome::QuotaExhausted,
            Outcome::QuotaAmbiguous,
            Outcome::AuthExpired,
            Outcome::ContentBlocked,
            Outcome::ClientError,
            Outcome::UpstreamProtocol,
            Outcome::UpstreamInternal { status: 500 },
        ];
        for outcome in samples {
            let surface = ImportedErrorMapping.map(
                &outcome,
                &ErrorContext {
                    client: Protocol::OpenAiChat,
                    upstream_status: 500,
                    origin: FailureOrigin::HttpResponse,
                },
            );
            assert_eq!(surface.status, outcome.client_status(), "{outcome:?}");
            assert_eq!(surface.code, outcome.code(), "{outcome:?}");
            assert_eq!(surface.error_type.as_deref(), Some(outcome.code()));
            assert_eq!(surface.message, outcome.message(), "{outcome:?}");
            assert_eq!(surface.retry_after_ms, outcome.retry_after_ms());
        }
    }
}
