// SPDX-License-Identifier: Apache-2.0
//! Bounded, protocol-aware usage observation of response bytes.
//!
//! The relay itself never buffers a full response: only a fixed-size observer
//! window is kept for non-stream JSON, and SSE is decoded incrementally. Bytes
//! are always passed to the client untouched; this module only *reads* them.

use bytes::Bytes;
use serde_json::Value;

use crate::ndjson::{NdjsonDecoder, NdjsonItem};
use crate::protocol::Protocol;
use crate::sse::{SseDecoder, SseEvent};
use crate::usage::{usage_from_event, usage_from_value, Usage};

/// Fixed non-stream observation cap. Bodies larger than this are still relayed
/// in full, but usage is reported as unknown (a conservative ledger hold).
pub const MAX_NONSTREAM_BYTES: usize = 256 * 1024;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum BodyKind {
    NonStream,
    Stream,
}

impl BodyKind {
    /// The actual response content type decides how bytes are observed; a
    /// client that asked for a stream but got JSON is parsed as JSON.
    pub fn from_content_type(content_type: Option<&str>) -> Self {
        match content_type {
            Some(ct)
                if ct.to_ascii_lowercase().starts_with("text/event-stream")
                    || ct.to_ascii_lowercase().starts_with("application/x-ndjson") =>
            {
                BodyKind::Stream
            }
            _ => BodyKind::NonStream,
        }
    }
}

/// Observes a relayed response and extracts normalized usage.
pub struct UsageObserver {
    protocol: Protocol,
    kind: BodyKind,
    usage: Usage,
    nonstream: Vec<u8>,
    nonstream_truncated: bool,
    sse: SseDecoder,
    ndjson: NdjsonDecoder,
    finished: bool,
}

impl UsageObserver {
    pub fn new(protocol: Protocol, kind: BodyKind) -> Self {
        Self {
            protocol,
            kind,
            usage: Usage::default(),
            nonstream: Vec::new(),
            nonstream_truncated: false,
            sse: SseDecoder::new(),
            ndjson: NdjsonDecoder::new(),
            finished: false,
        }
    }

    pub fn on_chunk(&mut self, chunk: &[u8]) {
        match self.kind {
            BodyKind::NonStream => {
                if self.nonstream_truncated {
                    return;
                }
                let remaining = MAX_NONSTREAM_BYTES.saturating_sub(self.nonstream.len());
                let take = remaining.min(chunk.len());
                self.nonstream.extend_from_slice(&chunk[..take]);
                if take < chunk.len() {
                    self.nonstream_truncated = true;
                }
            }
            BodyKind::Stream => {
                if self.protocol == Protocol::Ollama {
                    for item in self.ndjson.feed(chunk) {
                        self.parse_line(item);
                    }
                } else {
                    let events = self.sse.feed(chunk);
                    for event in events {
                        self.parse_event(&event);
                    }
                }
            }
        }
    }

    /// Called exactly once, at EOF, upstream error, timeout, or cancellation.
    pub fn finish(&mut self) {
        if self.finished {
            return;
        }
        self.finished = true;
        match self.kind {
            BodyKind::NonStream => {
                if !self.nonstream_truncated && !self.nonstream.is_empty() {
                    if let Ok(value) = serde_json::from_slice::<Value>(&self.nonstream) {
                        self.parse_json(&value);
                    }
                }
            }
            BodyKind::Stream => {
                if self.protocol == Protocol::Ollama {
                    for item in self.ndjson.finish() {
                        self.parse_line(item);
                    }
                } else {
                    let events = self.sse.finish();
                    for event in events {
                        self.parse_event(&event);
                    }
                }
            }
        }
    }

    pub fn usage(&self) -> Usage {
        self.usage
    }

    fn parse_event(&mut self, event: &SseEvent) {
        if event.data.is_empty() || event.data == "[DONE]" {
            return;
        }
        self.parse_data(&event.data, event.event.as_deref());
    }

    fn parse_line(&mut self, item: NdjsonItem) {
        if let NdjsonItem::Line(line) = item {
            self.parse_data(&line, None);
        }
    }

    fn parse_data(&mut self, data: &str, event: Option<&str>) {
        let Ok(value) = serde_json::from_str::<Value>(data) else {
            // Non-JSON stream payloads are legal for some providers; ignore.
            return;
        };
        let usage = if self.protocol == Protocol::Ollama {
            usage_from_value(self.protocol, &value)
        } else {
            usage_from_event(self.protocol, &value, event)
        };
        if let Some(usage) = usage {
            self.usage.merge(usage);
        }
    }

    fn parse_json(&mut self, value: &Value) {
        if let Some(usage) = usage_from_value(self.protocol, value) {
            self.usage.merge(usage);
        }
    }
}

/// Convenience used by tests and by the relay when the response kind is known.
pub fn observe_bytes(protocol: Protocol, kind: BodyKind, bytes: &Bytes) -> Usage {
    let mut observer = UsageObserver::new(protocol, kind);
    observer.on_chunk(bytes);
    observer.finish();
    observer.usage()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn usage_json(s: &str) -> Value {
        serde_json::from_str(s).unwrap()
    }

    #[test]
    fn chat_nonstream_inclusive_input() {
        let body = usage_json(
            r#"{"usage":{"prompt_tokens":120,"completion_tokens":8,"total_tokens":128,"prompt_tokens_details":{"cached_tokens":40}}}"#,
        );
        let mut observer = UsageObserver::new(Protocol::OpenAiChat, BodyKind::NonStream);
        observer.parse_json(&body);
        let u = observer.usage();
        assert_eq!(u.input, Some(120));
        assert_eq!(u.output, Some(8));
        assert_eq!(u.cached_read, Some(40));
        assert_eq!(u.cache_write, None);
    }

    #[test]
    fn messages_nonstream_input_includes_cache() {
        let body = usage_json(
            r#"{"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":100,"cache_read_input_tokens":950}}"#,
        );
        let mut observer = UsageObserver::new(Protocol::AnthropicMessages, BodyKind::NonStream);
        observer.parse_json(&body);
        let u = observer.usage();
        assert_eq!(u.input, Some(1060));
        assert_eq!(u.output, Some(5));
        assert_eq!(u.cached_read, Some(950));
        assert_eq!(u.cache_write, Some(100));
        assert_eq!(u.input.unwrap() + u.output.unwrap(), 1065);
    }

    #[test]
    fn responses_nonstream_usage() {
        let body = usage_json(
            r#"{"id":"r","usage":{"input_tokens":100,"output_tokens":50,"input_tokens_details":{"cached_tokens":25}}}"#,
        );
        let mut observer = UsageObserver::new(Protocol::OpenAiResponses, BodyKind::NonStream);
        observer.parse_json(&body);
        let u = observer.usage();
        assert_eq!(u.input, Some(100));
        assert_eq!(u.output, Some(50));
        assert_eq!(u.cached_read, Some(25));
    }

    #[test]
    fn responses_sse_completed_reads_the_cache_write_counter() {
        let mut observer = UsageObserver::new(Protocol::OpenAiResponses, BodyKind::Stream);
        observer.on_chunk(b"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":50,\"input_tokens_details\":{\"cached_tokens\":25,\"cache_write_tokens\":40}}}}\n\n");
        observer.finish();
        let u = observer.usage();
        assert_eq!(u.input, Some(100));
        assert_eq!(u.output, Some(50));
        assert_eq!(u.cached_read, Some(25));
        assert_eq!(u.cache_write, Some(40));
    }

    #[test]
    fn chat_sse_final_usage_reads_the_nested_cache_write_aliases() {
        let mut observer = UsageObserver::new(Protocol::OpenAiChat, BodyKind::Stream);
        observer.on_chunk(b"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50,\"prompt_tokens_details\":{\"cached_tokens\":25,\"cache_write_tokens\":40}}}\n\n");
        observer.on_chunk(b"data: [DONE]\n\n");
        observer.finish();
        let u = observer.usage();
        assert_eq!(u.input, Some(100));
        assert_eq!(u.cache_write, Some(40));
        assert!(u.cache_write_breakdown.is_empty());
    }

    #[test]
    fn messages_sse_keeps_the_cache_creation_breakdown_across_the_delta() {
        let mut observer = UsageObserver::new(Protocol::AnthropicMessages, BodyKind::Stream);
        observer.on_chunk(b"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3,\"cache_read_input_tokens\":100,\"cache_creation_input_tokens\":200,\"cache_creation\":{\"ephemeral_5m_input_tokens\":120,\"ephemeral_1h_input_tokens\":80},\"output_tokens\":1}}}\n\n");
        observer.on_chunk(b"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":42}}\n\n");
        observer.finish();
        let u = observer.usage();
        assert_eq!(u.input, Some(303));
        assert_eq!(u.cache_write, Some(200));
        assert_eq!(u.output, Some(42));
        let mut breakdown: Vec<(u64, u64)> = u
            .cache_write_breakdown
            .iter()
            .map(|entry| (entry.seconds, entry.tokens))
            .collect();
        breakdown.sort_unstable();
        assert_eq!(breakdown, vec![(300, 120), (3600, 80)]);
    }

    #[test]
    fn responses_sse_completed_keeps_the_cache_write_breakdown() {
        let mut observer = UsageObserver::new(Protocol::OpenAiResponses, BodyKind::Stream);
        observer.on_chunk(b"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":50,\"input_tokens_details\":{\"cached_tokens\":25,\"cache_write_tokens\":40,\"cache_write_tokens_details\":{\"ttl_5m_tokens\":30,\"ttl_1h_tokens\":10}}}}}\n\n");
        observer.finish();
        let u = observer.usage();
        assert_eq!(u.cache_write, Some(40));
        let mut breakdown: Vec<(u64, u64)> = u
            .cache_write_breakdown
            .iter()
            .map(|entry| (entry.seconds, entry.tokens))
            .collect();
        breakdown.sort_unstable();
        assert_eq!(breakdown, vec![(300, 30), (3600, 10)]);
    }

    #[test]
    fn messages_sse_delta_cache_aware_usage_reconstructs_the_inclusive_total() {
        let mut observer = UsageObserver::new(Protocol::AnthropicMessages, BodyKind::Stream);
        // Chat->Messages conversion emits the first assistant frame before the
        // final usage is known and puts the complete final usage on
        // message_delta.
        observer.on_chunk(b"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{}}}\n\n");
        observer.on_chunk(b"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":35,\"cache_read_input_tokens\":25,\"cache_creation_input_tokens\":40,\"cache_creation\":{\"ephemeral_5m_input_tokens\":30,\"ephemeral_1h_input_tokens\":10},\"output_tokens\":9}}\n\n");
        observer.finish();
        let u = observer.usage();
        assert_eq!(u.input, Some(100));
        assert_eq!(u.cached_read, Some(25));
        assert_eq!(u.cache_write, Some(40));
        assert_eq!(u.output, Some(9));
        let mut breakdown: Vec<(u64, u64)> = u
            .cache_write_breakdown
            .iter()
            .map(|entry| (entry.seconds, entry.tokens))
            .collect();
        breakdown.sort_unstable();
        assert_eq!(breakdown, vec![(300, 30), (3600, 10)]);
        assert!(!u.has_invalid());
    }

    #[test]
    fn messages_sse_legacy_delta_still_ignores_input_and_cache_read() {
        let mut observer = UsageObserver::new(Protocol::AnthropicMessages, BodyKind::Stream);
        observer.on_chunk(b"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{}}}\n\n");
        observer.on_chunk(b"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":35,\"cache_read_input_tokens\":25,\"output_tokens\":9}}\n\n");
        observer.finish();
        let u = observer.usage();
        assert_eq!(u.input, None);
        assert_eq!(u.cached_read, None);
        assert_eq!(u.cache_write, None);
        assert_eq!(u.output, Some(9));
    }

    #[test]
    fn messages_sse_sparse_cache_write_delta_keeps_the_prior_inclusive_total() {
        let mut observer = UsageObserver::new(Protocol::AnthropicMessages, BodyKind::Stream);
        observer.on_chunk(b"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3,\"cache_read_input_tokens\":100,\"cache_creation_input_tokens\":200,\"output_tokens\":1}}}\n\n");
        observer.on_chunk(b"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"cache_creation_input_tokens\":40,\"output_tokens\":9}}\n\n");
        observer.finish();
        let u = observer.usage();
        assert_eq!(
            u.input,
            Some(303),
            "a partial split must not replace the complete inclusive total"
        );
        assert_eq!(u.cached_read, Some(100));
        assert_eq!(u.cache_write, Some(40));
        assert_eq!(u.output, Some(9));
    }

    #[test]
    fn messages_sse_start_and_delta() {
        let mut observer = UsageObserver::new(Protocol::AnthropicMessages, BodyKind::Stream);
        observer.on_chunk(b"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3,\"cache_read_input_tokens\":100,\"cache_creation_input_tokens\":200,\"output_tokens\":1}}}\n\n");
        observer.on_chunk(b"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":42}}\n\n");
        observer.on_chunk(b"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n");
        observer.finish();
        let u = observer.usage();
        assert_eq!(u.input, Some(303));
        assert_eq!(u.output, Some(42));
        assert_eq!(u.cached_read, Some(100));
        assert_eq!(u.cache_write, Some(200));
    }

    #[test]
    fn ollama_ndjson_split_chunks_and_final_counts() {
        let mut observer = UsageObserver::new(Protocol::Ollama, BodyKind::Stream);
        let wire = b"{\"message\":{\"content\":\"hi\"},\"done\":false}\n{\"done\":true,\"prompt_eval_count\":11,\"eval_count\":7}\n";
        for chunk in wire.chunks(5) {
            observer.on_chunk(chunk);
        }
        observer.finish();
        let u = observer.usage();
        assert_eq!(u.input, Some(11));
        assert_eq!(u.output, Some(7));
        assert_eq!(
            BodyKind::from_content_type(Some("application/x-ndjson")),
            BodyKind::Stream
        );
    }

    #[test]
    fn chat_sse_usage_last_chunk_and_done() {
        let mut observer = UsageObserver::new(Protocol::OpenAiChat, BodyKind::Stream);
        observer.on_chunk(b"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n");
        observer.on_chunk(
            b"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":4}}\n\n",
        );
        observer.on_chunk(b"data: [DONE]\n\n");
        observer.finish();
        let u = observer.usage();
        assert_eq!(u.input, Some(20));
        assert_eq!(u.output, Some(4));
    }

    #[test]
    fn chat_sse_split_chunks_and_crlf() {
        let mut observer = UsageObserver::new(Protocol::OpenAiChat, BodyKind::Stream);
        observer.on_chunk(b"data: {\"choices\":[],\"usa");
        observer.on_chunk(b"ge\":{\"prompt_tokens\":7,\"completion_tokens\":1}}\r\n\r");
        observer.on_chunk(b"\ndata: [DONE]\r\n\r\n");
        observer.finish();
        assert_eq!(observer.usage().input, Some(7));
        assert_eq!(observer.usage().output, Some(1));
    }

    #[test]
    fn chat_sse_multiline_data_and_comments() {
        let mut observer = UsageObserver::new(Protocol::OpenAiChat, BodyKind::Stream);
        observer.on_chunk(b": keepalive\n\n");
        observer.on_chunk(b"data: {\"choices\":[],\ndata: \"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2}}\n\n");
        observer.finish();
        assert_eq!(observer.usage().input, Some(9));
        assert_eq!(observer.usage().output, Some(2));
    }

    #[test]
    fn responses_sse_completed() {
        let mut observer = UsageObserver::new(Protocol::OpenAiResponses, BodyKind::Stream);
        observer.on_chunk(b"event: response.created\ndata: {\"type\":\"response.created\"}\n\n");
        observer.on_chunk(b"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":30,\"output_tokens\":12,\"input_tokens_details\":{\"cached_tokens\":4}}}}\n\n");
        observer.finish();
        let u = observer.usage();
        assert_eq!(u.input, Some(30));
        assert_eq!(u.output, Some(12));
        assert_eq!(u.cached_read, Some(4));
    }

    #[test]
    fn null_usage_does_not_erase_known_values() {
        let mut observer = UsageObserver::new(Protocol::OpenAiChat, BodyKind::Stream);
        observer.on_chunk(b"data: {\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1}}\n\n");
        observer.on_chunk(b"data: {\"usage\":null}\n\n");
        observer.finish();
        assert_eq!(observer.usage().input, Some(5));
        assert_eq!(observer.usage().output, Some(1));
    }

    #[test]
    fn truncated_nonstream_has_no_usage() {
        let mut observer = UsageObserver::new(Protocol::OpenAiChat, BodyKind::NonStream);
        let mut body = vec![b'{'; MAX_NONSTREAM_BYTES + 10];
        body[0] = b'{';
        observer.on_chunk(&body);
        observer.finish();
        assert!(observer.usage().input.is_none());
        assert!(observer.usage().output.is_none());
    }

    #[test]
    fn sse_final_event_without_blank_line_is_still_flushed() {
        let mut observer = UsageObserver::new(Protocol::AnthropicMessages, BodyKind::Stream);
        observer.on_chunk(b"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":3}}");
        observer.finish();
        assert_eq!(observer.usage().output, Some(3));
    }

    #[test]
    fn rejects_non_json_bodies_without_panicking() {
        let mut observer = UsageObserver::new(Protocol::OpenAiChat, BodyKind::NonStream);
        observer.on_chunk(b"<html>bad</html>");
        observer.finish();
        assert_eq!(observer.usage(), Usage::default());
    }

    #[test]
    fn event_cap_is_bounded() {
        let mut observer = UsageObserver::new(Protocol::OpenAiChat, BodyKind::Stream);
        observer.on_chunk(b"data: ");
        let big = vec![b'x'; crate::sse::MAX_SSE_EVENT_BYTES + 10];
        observer.on_chunk(&big);
        observer.on_chunk(b"\n\n");
        observer.finish();
        assert_eq!(observer.usage(), Usage::default());
    }

    #[test]
    fn content_type_detection() {
        assert_eq!(
            BodyKind::from_content_type(Some("text/event-stream; charset=utf-8")),
            BodyKind::Stream
        );
        assert_eq!(
            BodyKind::from_content_type(Some("application/json")),
            BodyKind::NonStream
        );
        assert_eq!(BodyKind::from_content_type(None), BodyKind::NonStream);
    }
}
