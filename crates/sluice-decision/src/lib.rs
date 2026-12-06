//! Pure decision-protocol codecs for the four Sluice decision wires.
//!
//! The crate knows the wire shapes and the documented conversion rules, but it
//! deliberately owns no HTTP client, server, routing configuration or auth.
//! Callers pass the selected route and its already-established capabilities;
//! the codec never inspects a fixture ID or an expected value.
//!
//! One request is one complete JSON document and one response is one complete
//! JSON result. Streaming controls are rejected rather than ignored.

#![forbid(unsafe_code)]

mod budget;
mod error;
mod json;
mod model;
mod request;
mod response;

#[cfg(test)]
mod property_tests;

pub use budget::{limit_output, OutputBudget};
pub use model::{
    Capabilities, CodecError, ErrorCode, Protocol, TargetRoute, TranslatedRequest,
    TranslatedResponse, UpstreamError, Usage,
};

/// Translate one client decision request for the selected upstream route.
///
/// Local validation and representability failures return a [`CodecError`] with
/// a stable 400 status; no upstream send should follow. `danger_zone_images`
/// tells the transport to add the TypeSafe image opt-in header.
pub fn translate_request(
    source: Protocol,
    source_body: &[u8],
    target: &TargetRoute<'_>,
) -> Result<TranslatedRequest, CodecError> {
    request::translate_request(source, source_body, target)
}

/// Translate one complete upstream 2xx decision response back to the client.
///
/// `client_body` is the original admitted client request; it supplies the
/// expected question names, order, option IDs and score width. A malformed,
/// uncorrelated or unrepresentable success fails closed. Documented HTTP 200
/// safety blocks return [`ErrorCode::ContentBlocked`].
pub fn translate_response(
    upstream: Protocol,
    upstream_body: &[u8],
    client: Protocol,
    client_body: &[u8],
    target: &TargetRoute<'_>,
) -> Result<TranslatedResponse, CodecError> {
    response::translate_response(upstream, upstream_body, client, client_body, target)
}

/// Classify a non-2xx upstream reply. The returned status is authoritative and
/// the upstream body is never echoed.
pub fn translate_error(
    upstream: Protocol,
    client: Protocol,
    upstream_status: u16,
    upstream_body: &[u8],
) -> UpstreamError {
    error::translate_error(upstream, client, upstream_status, upstream_body)
}
