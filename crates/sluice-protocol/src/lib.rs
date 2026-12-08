// SPDX-License-Identifier: Apache-2.0
//! Sluice protocol layer.
//!
//! This crate is intentionally self-contained: it must never depend on any
//! other workspace crate. It owns inbound request parsing (a single immutable
//! snapshot), SSE framing, usage extraction, and the upstream adapter traits.

pub mod adapter;
pub mod cross_events;
pub mod cross_request;
pub mod cross_response;
pub mod cross_stream;
pub mod error_map;
pub mod media;
pub mod ndjson;
pub mod observer;
pub mod protocol;
pub mod response_events;
pub mod responses_relay;
pub mod snapshot;
pub mod sse;
pub mod tool_names;
pub mod usage;

pub use adapter::{
    classify, classify_body, classify_event, Adapter, AdapterError, AdapterRequest, AuthKind,
    Capabilities, DeclarativeAdapter, Outcome, UpstreamResponse,
};
pub use error_map::{
    render_http_error, render_stream_error, ClientError, DefaultErrorMapping, ErrorContext,
    ErrorMapping, FailureOrigin, HttpErrorResponse, ImportedErrorMapping,
};
pub use observer::{observe_bytes, BodyKind, UsageObserver};
pub use protocol::Protocol;
pub use snapshot::{BodyOverrides, RequestSnapshot};
pub use sse::{SseDecoder, SseEvent};
pub use tool_names::{ToolName, ToolNameMap};
pub use usage::{usage_from_event, usage_from_value, Usage};
