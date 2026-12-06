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
use crate::cross_stream::stream_error_frame;
use crate::protocol::Protocol;
use crate::sse::encode_event;
use http::{header, HeaderMap, HeaderValue};
use serde_json::json;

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

    /// Select the wire header independently of the scheduler's cooldown.
    fn retry_after_header(
        &self,
        observed: Option<&HeaderValue>,
        error: &ClientError,
        context: &ErrorContext,
    ) -> Option<HeaderValue> {
        if error.status != 429
            || context.upstream_status != 429
            || context.origin != FailureOrigin::HttpResponse
        {
            return None;
        }
        observed.cloned()
    }

    /// Render the terminal frame after downstream data has committed. The
    /// status and headers are no longer writable. `None` means missing terminal.
    fn render_stream(&self, outcome: Option<&Outcome>, context: &ErrorContext) -> Vec<u8> {
        let error = self.map(outcome.unwrap_or(&Outcome::UpstreamProtocol), context);
        render_stream_error(context.client, &error)
    }
}

/// The sanitized HTTP response to write before any client data is committed.
pub struct HttpErrorResponse {
    pub status: u16,
    pub headers: HeaderMap,
    pub body: Vec<u8>,
}

/// Apply the selected policy and serialize a native error. This accepts only
/// classified evidence and HTTP headers, never upstream error text or JSON.
pub fn render_http_error(
    mapping: &dyn ErrorMapping,
    outcome: &Outcome,
    context: &ErrorContext,
    observed: &HeaderMap,
) -> HttpErrorResponse {
    let error = mapping.map(outcome, context);
    let mut headers = HeaderMap::new();
    headers.insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("application/json"),
    );
    let observed = observed
        .get(header::RETRY_AFTER)
        .filter(|value| valid_retry_after(value));
    if let Some(value) = mapping
        .retry_after_header(observed, &error, context)
        .filter(valid_retry_after)
    {
        headers.insert(header::RETRY_AFTER, value);
    }
    HttpErrorResponse {
        status: error.status,
        headers,
        body: json_error(context.client, &error).to_string().into_bytes(),
    }
}

fn json_error(client: Protocol, error: &ClientError) -> serde_json::Value {
    let kind = error.error_type.as_deref();
    match client {
        Protocol::OpenAiChat | Protocol::OpenAiResponses => sorted(&json!({"error": {
            "message": error.message, "type": kind.unwrap_or(&error.code), "param": null, "code": error.code,
        }})),
        Protocol::AnthropicMessages => sorted(&json!({"type": "error", "error": {
            "type": kind.unwrap_or_else(|| messages_error_type(error.status)), "message": error.message,
        }})),
        Protocol::Gemini => sorted(&json!({"error": {
            "code": error.status,
            "message": error.message,
            "status": gemini_status(error.status),
        }})),
        Protocol::Ollama => json!({"error": error.message}),
    }
}

/// Rebuild one value with sorted object members. The imported error mapping's
/// wire was pinned before the request encoder opted into insertion order; this
/// keeps that surface byte-identical without changing its content.
fn sorted(value: &serde_json::Value) -> serde_json::Value {
    match value {
        serde_json::Value::Object(map) => {
            let mut keys: Vec<&String> = map.keys().collect();
            keys.sort();
            let mut out = serde_json::Map::new();
            for key in keys {
                out.insert(key.clone(), sorted(&map[key]));
            }
            serde_json::Value::Object(out)
        }
        serde_json::Value::Array(items) => {
            serde_json::Value::Array(items.iter().map(sorted).collect())
        }
        other => other.clone(),
    }
}

/// Serialize a caller-mapped failure as one native SSE/NDJSON error frame, without a
/// success terminal. The caller's policy must supply sanitized text and code.
pub fn render_stream_error(client: Protocol, error: &ClientError) -> Vec<u8> {
    match client {
        Protocol::OpenAiChat => encode_event(None, &json_error(client, error).to_string()),
        Protocol::OpenAiResponses => encode_event(
            Some("error"),
            &sorted(&json!({
                "type": "error", "code": error.code, "message": error.message, "param": null,
            }))
            .to_string(),
        ),
        Protocol::AnthropicMessages => {
            encode_event(Some("error"), &json_error(client, error).to_string())
        }
        Protocol::Gemini => encode_event(None, &json_error(client, error).to_string()),
        Protocol::Ollama => {
            serde_json::to_vec(&json_error(client, error)).expect("JSON always serializes")
        }
    }
}

fn gemini_status(status: u16) -> &'static str {
    match status {
        401 => "UNAUTHENTICATED",
        403 => "PERMISSION_DENIED",
        404 => "NOT_FOUND",
        429 => "RESOURCE_EXHAUSTED",
        503 => "UNAVAILABLE",
        504 => "DEADLINE_EXCEEDED",
        _ if status >= 500 => "INTERNAL",
        _ => "INVALID_ARGUMENT",
    }
}

fn valid_http_date(text: &str) -> bool {
    use time::{format_description::parse_borrowed, PrimitiveDateTime};

    let expanded;
    let mut text = text;
    let format = if text.len() == 29
        && text.ends_with(" GMT")
        && text.as_bytes().get(3) == Some(&b',')
    {
        "[weekday repr:short], [day] [month repr:short] [year] [hour]:[minute]:[second] GMT"
    } else if text.contains(',') && text.ends_with(" GMT") && text.contains('-') {
        // Expand the RFC 850 year for syntax validation only. The original
        // header, not this parsing representation, is forwarded.
        let Some((prefix, rest)) = text.rsplit_once('-') else {
            return false;
        };
        let Some(year) = rest
            .get(..2)
            .filter(|year| year.bytes().all(|b| b.is_ascii_digit()))
        else {
            return false;
        };
        let century = if year >= "69" { "19" } else { "20" };
        expanded = format!("{prefix}-{century}{rest}");
        text = &expanded;
        "[weekday repr:long], [day]-[month repr:short]-[year] [hour]:[minute]:[second] GMT"
    } else if text.len() == 24 {
        "[weekday repr:short] [month repr:short] [day padding:space] [hour]:[minute]:[second] [year]"
    } else {
        return false;
    };
    parse_borrowed::<2>(format).is_ok_and(|format| PrimitiveDateTime::parse(text, &format).is_ok())
}

fn valid_retry_after(value: &HeaderValue) -> bool {
    value.to_str().is_ok_and(|text| {
        !text.is_empty() && (text.bytes().all(|b| b.is_ascii_digit()) || valid_http_date(text))
    })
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

    fn retry_after_header(
        &self,
        _: Option<&HeaderValue>,
        error: &ClientError,
        _: &ErrorContext,
    ) -> Option<HeaderValue> {
        HeaderValue::from_str(&(error.retry_after_ms? / 1_000).to_string()).ok()
    }

    fn render_stream(&self, outcome: Option<&Outcome>, context: &ErrorContext) -> Vec<u8> {
        // The import used the original stream renderer with these fixed
        // runtime codes, independently of the precommit Outcome surface.
        let (code, message) = if outcome.is_some() {
            ("stream_failed", "stream failed")
        } else {
            ("stream_truncated", "stream truncated")
        };
        stream_error_frame(context.client, code, message)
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
            Protocol::OpenAiChat | Protocol::OpenAiResponses => Some(code.to_owned()),
            Protocol::AnthropicMessages => Some(messages_error_type(status).to_owned()),
            Protocol::Gemini => None,
            // Ollama's native error envelope carries only a message string, so
            // the stable gateway code never reaches the client wire.
            Protocol::Ollama => None,
        };
        ClientError {
            status,
            code: code.to_owned(),
            error_type,
            message: message.to_owned(),
            retry_after_ms: outcome.retry_after_ms(),
        }
    }

    fn render_stream(&self, outcome: Option<&Outcome>, context: &ErrorContext) -> Vec<u8> {
        let (code, message) = match outcome {
            None => (
                "stream_truncated",
                "upstream stream ended before its native terminal",
            ),
            Some(Outcome::UpstreamProtocol) => (
                "upstream_protocol_mismatch",
                "upstream stream is not a supported native representation",
            ),
            Some(_) => ("stream_failed", "upstream reported a stream failure"),
        };
        render_stream_error(
            context.client,
            &ClientError {
                status: 502,
                code: code.to_owned(),
                error_type: Some(
                    if context.client == Protocol::AnthropicMessages {
                        "api_error"
                    } else {
                        code
                    }
                    .to_owned(),
                ),
                message: message.to_owned(),
                retry_after_ms: None,
            },
        )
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
    fn renders_native_http_and_committed_stream_errors_without_provider_text() {
        let source = response(401, r#"{"error":{"message":"private diagnostic"}}"#);
        let outcome = classify(&source);
        let message = "the upstream credential is invalid or expired; contact the operator";
        let upstream_failure = classify_event(
            Protocol::OpenAiResponses,
            &json!({"type":"error", "message":"private diagnostic"}),
            Some("error"),
        )
        .unwrap();
        for (client, body, event, stream) in [
            (
                Protocol::OpenAiChat,
                json!({"error":{"type":"upstream_auth_failed","code":"upstream_auth_failed","message":message,"param":null}}),
                None,
                json!({"error":{"type":"stream_failed","code":"stream_failed","message":"upstream reported a stream failure","param":null}}),
            ),
            (
                Protocol::OpenAiResponses,
                json!({"error":{"type":"upstream_auth_failed","code":"upstream_auth_failed","message":message,"param":null}}),
                Some("error"),
                json!({"type":"error","code":"stream_failed","message":"upstream reported a stream failure","param":null}),
            ),
            (
                Protocol::AnthropicMessages,
                json!({"type":"error","error":{"type":"authentication_error","message":message}}),
                Some("error"),
                json!({"type":"error","error":{"type":"api_error","message":"upstream reported a stream failure"}}),
            ),
        ] {
            let wire = render_http_error(
                &DefaultErrorMapping,
                &outcome,
                &context(client, 401),
                source.headers,
            );
            assert_eq!(wire.status, 401);
            assert_eq!(wire.headers[header::CONTENT_TYPE], "application/json");
            assert_eq!(serde_json::from_slice::<Value>(&wire.body).unwrap(), body);
            let frame = DefaultErrorMapping.render_stream(
                Some(&upstream_failure),
                &ErrorContext {
                    client,
                    upstream_status: 200,
                    origin: FailureOrigin::StreamFrame,
                },
            );
            let events = crate::SseDecoder::new_relay().feed(&frame);
            assert_eq!(events.len(), 1);
            assert_eq!(events[0].event.as_deref(), event);
            assert_eq!(
                serde_json::from_str::<Value>(&events[0].data).unwrap(),
                stream
            );
            assert!(frame.ends_with(b"\n\n"));
        }
    }

    #[test]
    fn gemini_and_ollama_render_their_native_error_envelopes() {
        let cases = [
            (401, 401, "UNAUTHENTICATED"),
            (429, 429, "RESOURCE_EXHAUSTED"),
            (500, 502, "INTERNAL"),
        ];
        for (upstream_status, client_status, wire_status) in cases {
            for client in [Protocol::Gemini, Protocol::Ollama] {
                let source = response(upstream_status, r#"{"error":{"message":"private"}}"#);
                let outcome = classify(&source);
                let wire = render_http_error(
                    &DefaultErrorMapping,
                    &outcome,
                    &context(client, upstream_status),
                    source.headers,
                );
                assert_eq!(wire.status, client_status, "{client:?} {upstream_status}");
                let body: Value = serde_json::from_slice(&wire.body).unwrap();
                assert!(!wire.body.windows(7).any(|window| window == b"private"));
                match client {
                    Protocol::Gemini => assert_eq!(
                        body,
                        json!({"error": {
                            "code": client_status,
                            "message": outcome_message(&outcome),
                            "status": wire_status,
                        }}),
                        "{upstream_status}"
                    ),
                    Protocol::Ollama => assert_eq!(
                        body,
                        json!({"error": outcome_message(&outcome)}),
                        "{upstream_status}"
                    ),
                    _ => unreachable!(),
                }
            }
        }

        let failure = Outcome::UpstreamInternal { status: 200 };
        let stream_context = |client| ErrorContext {
            client,
            upstream_status: 200,
            origin: FailureOrigin::StreamFrame,
        };
        let gemini =
            DefaultErrorMapping.render_stream(Some(&failure), &stream_context(Protocol::Gemini));
        assert_eq!(
            gemini,
            b"data: {\"error\":{\"code\":502,\"message\":\"upstream reported a stream failure\",\"status\":\"INTERNAL\"}}\n\n"
        );
        let ollama =
            DefaultErrorMapping.render_stream(Some(&failure), &stream_context(Protocol::Ollama));
        assert_eq!(ollama, br#"{"error":"upstream reported a stream failure"}"#);

        let mut observed = HeaderMap::new();
        observed.insert(header::RETRY_AFTER, HeaderValue::from_static("7"));
        let limited = classify(&UpstreamResponse {
            status: 429,
            headers: &observed,
            body: None,
        });
        let wire = render_http_error(
            &DefaultErrorMapping,
            &limited,
            &context(Protocol::Gemini, 429),
            &observed,
        );
        assert_eq!(wire.headers[header::RETRY_AFTER], "7");
    }

    fn outcome_message(outcome: &Outcome) -> &'static str {
        match outcome {
            Outcome::AuthExpired => {
                "the upstream credential is invalid or expired; contact the operator"
            }
            Outcome::RateLimited { .. } => "the upstream rate limit was reached; retry later",
            Outcome::UpstreamInternal { .. } => {
                "the upstream is temporarily unavailable; retry shortly"
            }
            _ => unreachable!("this test covers auth, rate limit and server failure"),
        }
    }

    #[test]
    fn retry_after_wire_value_is_not_a_cooldown_or_an_unvalidated_header() {
        let context = context(Protocol::OpenAiChat, 429);
        for (raw, expected, cooldown) in [
            ("007", Some("007"), Some(7_000)),
            (
                "Sun, 06 Nov 1994 08:49:37 GMT",
                Some("Sun, 06 Nov 1994 08:49:37 GMT"),
                Some(0),
            ),
            (
                "Sunday, 06-Nov-94 08:49:37 GMT",
                Some("Sunday, 06-Nov-94 08:49:37 GMT"),
                None,
            ),
            (
                "Sun Nov  6 08:49:37 1994",
                Some("Sun Nov  6 08:49:37 1994"),
                None,
            ),
            ("1.5", None, Some(1_500)),
            ("private diagnostic", None, None),
            ("Sun, 06 Nov 1994 08:49:37 +0000", None, Some(0)),
        ] {
            let mut observed = HeaderMap::new();
            observed.insert(header::RETRY_AFTER, HeaderValue::from_static(raw));
            observed.insert(
                "x-provider-diagnostic",
                HeaderValue::from_static("private diagnostic"),
            );
            let outcome = classify(&UpstreamResponse {
                status: 429,
                headers: &observed,
                body: None,
            });
            let wire = render_http_error(&DefaultErrorMapping, &outcome, &context, &observed);
            assert_eq!(outcome.retry_after_ms(), cooldown, "{raw}");
            assert_eq!(
                wire.headers
                    .get(header::RETRY_AFTER)
                    .map(|value| value.to_str().unwrap()),
                expected,
                "{raw}"
            );
            assert!(!wire.headers.contains_key("x-provider-diagnostic"));
        }
    }

    #[test]
    fn imported_mapping_preserves_the_87c7d92_wire_and_error_values() {
        let source =
            response_with_retry_after(429, r#"{"error":{"message":"private diagnostic"}}"#);
        let reported = classify_event(
            Protocol::OpenAiChat,
            &json!({"error":{"message":"private diagnostic"}}),
            None,
        )
        .unwrap();
        for (client, json_body, stream_frame) in [
            (Protocol::OpenAiChat,
                r#"{"error":{"code":"rate_limit_error","message":"the upstream rate limit was reached; retry later","param":null,"type":"rate_limit_error"}}"#,
                "data: {\"error\":{\"code\":\"stream_failed\",\"message\":\"stream failed\",\"param\":null,\"type\":\"api_error\"}}\n\n"),
            (Protocol::OpenAiResponses,
                r#"{"error":{"code":"rate_limit_error","message":"the upstream rate limit was reached; retry later","param":null,"type":"rate_limit_error"}}"#,
                "event: error\ndata: {\"code\":\"stream_failed\",\"message\":\"stream failed\",\"param\":null,\"type\":\"error\"}\n\n"),
            (Protocol::AnthropicMessages,
                r#"{"error":{"message":"the upstream rate limit was reached; retry later","type":"rate_limit_error"},"type":"error"}"#,
                "event: error\ndata: {\"error\":{\"code\":\"stream_failed\",\"message\":\"stream failed\",\"type\":\"api_error\"},\"type\":\"error\"}\n\n"),
        ] {
            // The import exposed status/code/message/delay before commit, not
            // a JSON renderer. The SSE literals come from its stream renderer.
            let wire = render_http_error(&ImportedErrorMapping, &classify(&source), &context(client, 429), source.headers);
            assert_eq!(wire.status, 429);
            assert_eq!(wire.headers[header::RETRY_AFTER], "7");
            assert_eq!(wire.body, json_body.as_bytes());
            let frame = ImportedErrorMapping.render_stream(Some(&reported), &ErrorContext { client, upstream_status: 200, origin: FailureOrigin::StreamFrame });
            assert_eq!(frame, stream_frame.as_bytes());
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
                want_type.or(Some(want_code)),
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
