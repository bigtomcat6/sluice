// SPDX-License-Identifier: Apache-2.0
//! Deterministic agent-shaped fixture shared by the conversion-cost tests.
//!
//! The request has 442 Chat messages (system, user, 220 assistant tool calls,
//! 220 tool results), four function tools, and a 160-delta streaming response.
//! It is built in process so the shape stays reviewable and no large opaque
//! blob is committed. Source bodies for the other protocols are produced by
//! the public codec from the same conversation, which is exactly the shape a
//! gateway forwards after an earlier conversion.

use std::sync::OnceLock;

use serde_json::{json, Map, Value};
use sluice_protocol::cross_request::{decode_request, encode_request_value};
use sluice_protocol::snapshot::{BodyOverrides, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::{Protocol, RequestSnapshot};

pub const MODEL: &str = "wire-large";
pub const MESSAGE_COUNT: usize = 442;
pub const TOOL_COUNT: usize = 4;
pub const TOOL_CALL_COUNT: usize = 220;
pub const STREAM_DELTAS: usize = 160;
pub const DELTA_BYTES: usize = 96;
pub const RESULT_BYTES: usize = 664;
pub const RESULT_BYTES_LONG: usize = 694;
pub const INPUT_TOKENS: u64 = 100;
pub const OUTPUT_TOKENS: u64 = 1600;

const TOOL_NAMES: [&str; TOOL_COUNT] = ["read_file", "grep", "run_check", "edit_file"];

pub fn protocols() -> [Protocol; 5] {
    [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Protocol::Gemini,
        Protocol::Ollama,
    ]
}

/// Every supported directed cross-protocol pair.
pub fn pairs() -> Vec<(Protocol, Protocol)> {
    let mut out = Vec::new();
    for from in protocols() {
        for to in protocols() {
            if from != to {
                out.push((from, to));
            }
        }
    }
    out
}

fn index(protocol: Protocol) -> usize {
    match protocol {
        Protocol::OpenAiChat => 0,
        Protocol::OpenAiResponses => 1,
        Protocol::AnthropicMessages => 2,
        Protocol::Gemini => 3,
        Protocol::Ollama => 4,
    }
}

fn tool_name(call: usize) -> &'static str {
    TOOL_NAMES[call % TOOL_COUNT]
}

fn tool_arguments(call: usize) -> String {
    // Aggregate shape of a private local agent request: every call carries a
    // 70-byte stringified JSON object with a 42-byte path and a 4-byte pattern.
    // On the Chat wire this field is itself a JSON string, so every member
    // quote is escaped.
    let path = format!("crates/sluice-protocol/src/module_{:05}.rs", call % 100_000);
    debug_assert_eq!(path.len(), 42);
    let pattern = format!("p{:03}", call % 1000);
    debug_assert_eq!(pattern.len(), 4);
    let arguments = format!(r#"{{"path":"{path}","pattern":"{pattern}"}}"#);
    debug_assert_eq!(arguments.len(), 70);
    arguments
}

/// Synthetic multiline tool output. The aggregate local fixture has 192 results
/// of 664 bytes / 13 newlines and 28 of 694 bytes / 14 newlines.
fn tool_result(call: usize) -> String {
    let (bytes, lines) = if call % 8 == 0 {
        (RESULT_BYTES_LONG, 14)
    } else {
        (RESULT_BYTES, 13)
    };
    let mut out = String::with_capacity(bytes);
    for line in 0..lines {
        let remaining_lines = lines - line;
        let row_len = (bytes - out.len()) / remaining_lines;
        let mut row = format!("line {line:02} call {call:03} synthetic output ");
        let padding = row_len.saturating_sub(row.len() + 1);
        row.extend(std::iter::repeat_n('x', padding));
        row.push('\n');
        debug_assert_eq!(row.len(), row_len);
        out.push_str(&row);
    }
    debug_assert_eq!(out.len(), bytes);
    out
}

fn tool_schema(name: &str) -> Value {
    match name {
        "read_file" => json!({
            "name": name,
            "description": "Read a bounded range from one repository file.",
            "parameters": {
                "type": "object",
                "properties": {
                    "path": {"type": "string"},
                    "limit": {"type": "integer"}
                },
                "required": ["path"]
            }
        }),
        "grep" => json!({
            "name": name,
            "description": "Search the repository for a bounded pattern.",
            "parameters": {
                "type": "object",
                "properties": {
                    "path": {"type": "string"},
                    "pattern": {"type": "string"}
                },
                "required": ["path", "pattern"]
            }
        }),
        "run_check" => json!({
            "name": name,
            "description": "Run one bounded workspace check command.",
            "parameters": {
                "type": "object",
                "properties": {
                    "command": {"type": "string"},
                    "timeout_seconds": {"type": "integer"}
                },
                "required": ["command"]
            }
        }),
        _ => json!({
            "name": name,
            "description": "Apply a small synthetic edit to one repository file.",
            "parameters": {
                "type": "object",
                "properties": {
                    "path": {"type": "string"},
                    "pattern": {"type": "string"}
                },
                "required": ["path", "pattern"]
            }
        }),
    }
}

fn chat_body() -> Vec<u8> {
    let mut messages = Vec::with_capacity(MESSAGE_COUNT);
    messages.push(json!({
        "role": "system",
        "content": "You are a careful coding assistant. Inspect the repository with the provided tools, keep every change small, and report exactly what you verified.",
    }));
    messages.push(json!({
        "role": "user",
        "content": "Please review the affected modules, run the bounded checks, and summarize the results with concrete evidence.",
    }));
    for call in 0..TOOL_CALL_COUNT {
        messages.push(json!({
            "role": "assistant",
            "content": "",
            "tool_calls": [{
                "id": format!("call_{call:06}"),
                "type": "function",
                "function": {
                    "name": tool_name(call),
                    "arguments": tool_arguments(call),
                }
            }]
        }));
        messages.push(json!({
            "role": "tool",
            "tool_call_id": format!("call_{call:06}"),
            "content": tool_result(call),
        }));
    }
    debug_assert_eq!(messages.len(), MESSAGE_COUNT);

    let mut body = Map::new();
    body.insert("model".into(), Value::String(MODEL.into()));
    body.insert("stream".into(), Value::Bool(true));
    body.insert("stream_options".into(), json!({"include_usage": true}));
    body.insert("max_tokens".into(), Value::from(4096));
    body.insert("temperature".into(), Value::from(0.2));
    body.insert(
        "tools".into(),
        Value::Array(
            TOOL_NAMES
                .iter()
                .map(|name| {
                    let mut tool = Map::new();
                    tool.insert("type".into(), Value::String("function".into()));
                    tool.insert("function".into(), tool_schema(name));
                    Value::Object(tool)
                })
                .collect(),
        ),
    );
    body.insert("messages".into(), Value::Array(messages));
    serialize_source_fixture(Value::Object(body))
}

pub fn chat_request_body() -> &'static [u8] {
    static BODY: OnceLock<Vec<u8>> = OnceLock::new();
    BODY.get_or_init(chat_body)
}

/// The three public request lanes with one inline image and one reasoning
/// turn appended to the agent-shaped body. The payload is synthetic and
/// deterministic; the extra turns make `inspect_public_request` observe both
/// media and thinking history. Gemini and Ollama have no public direct request
/// lane and return `None`.
fn rich_body(source: Protocol) -> Option<Vec<u8>> {
    let mut value: Value = serde_json::from_slice(source_body(source)).ok()?;
    let data = format!("iVBORw0KGgo{}=", "A".repeat(4096));
    let url = format!("data:image/png;base64,{data}");
    let thought = "Synthetic planning history with no user data. ".repeat(24);
    let (key, user, assistant) = match source {
        Protocol::OpenAiChat => (
            "messages",
            json!({"role":"user","content":[{"type":"text","text":"Inspect test image"},{"type":"image_url","image_url":{"url":url}}]}),
            json!({"role":"assistant","content":"synthetic output","reasoning_content":thought}),
        ),
        Protocol::AnthropicMessages => (
            "messages",
            json!({"role":"user","content":[{"type":"text","text":"Inspect test image"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":data}}]}),
            json!({"role":"assistant","content":[{"type":"thinking","thinking":thought,"signature":"test-only"},{"type":"text","text":"synthetic output"}]}),
        ),
        Protocol::OpenAiResponses => (
            "input",
            json!({"role":"user","content":[{"type":"input_text","text":"Inspect test image"},{"type":"input_image","image_url":url}]}),
            json!({"type":"reasoning","summary":[{"type":"summary_text","text":thought}],"encrypted_content":"test-only"}),
        ),
        Protocol::Gemini | Protocol::Ollama => return None,
    };
    let turns = value[key].as_array_mut()?;
    turns.push(user);
    turns.push(assistant);
    serde_json::to_vec(&value).ok()
}

/// One rich source body per public request lane, built once.
pub fn rich_source_body(protocol: Protocol) -> &'static [u8] {
    static BODIES: OnceLock<Vec<Option<Vec<u8>>>> = OnceLock::new();
    let bodies = BODIES.get_or_init(|| {
        protocols()
            .iter()
            .map(|&protocol| rich_body(protocol))
            .collect()
    });
    bodies[index(protocol)].as_deref().unwrap_or_else(|| {
        panic!("rich request fixture covers the three public request lanes only")
    })
}

/// Optional real request body for a local-only comparison. Set
/// `SLUICE_PROTOCOL_BENCH_REQUEST` to a Chat request path when running the
/// ignored `report_external_request_cost` harness. No path is built in.
///
/// An unset variable skips the comparison. A set variable must name a readable,
/// Unicode path containing a valid Chat request; every failure is reported
/// without the path or the captured content.
pub fn external_request_body() -> Option<&'static [u8]> {
    static BODY: OnceLock<Option<Vec<u8>>> = OnceLock::new();
    BODY.get_or_init(|| {
        std::env::var_os("SLUICE_PROTOCOL_BENCH_REQUEST")?;
        let path = std::env::var("SLUICE_PROTOCOL_BENCH_REQUEST")
            .unwrap_or_else(|_| panic!("SLUICE_PROTOCOL_BENCH_REQUEST is not valid Unicode"));
        let body = std::fs::read(path)
            .unwrap_or_else(|error| panic!("SLUICE_PROTOCOL_BENCH_REQUEST is unreadable: {error}"));
        let (snapshot, _, stream) = RequestSnapshot::parse_selected(
            &body,
            Protocol::OpenAiChat,
            SELECTED_REQUEST_MAX_BYTES,
        )
        .unwrap_or_else(|error| {
            panic!("SLUICE_PROTOCOL_BENCH_REQUEST is not a valid selected Chat request: {error}")
        });
        decode_request(Protocol::OpenAiChat, &snapshot, stream).unwrap_or_else(|error| {
            panic!("SLUICE_PROTOCOL_BENCH_REQUEST does not decode as Chat: {error}")
        });
        Some(body)
    })
    .as_deref()
}

/// Index range of the text-delta burst inside `stream_frames`. The frames
/// before it are lifecycle setup; the frames after it are terminal/usage.
pub fn stream_delta_scope(protocol: Protocol) -> (usize, usize) {
    let start = match protocol {
        Protocol::OpenAiChat => 1,
        Protocol::OpenAiResponses => 3,
        Protocol::AnthropicMessages => 2,
        Protocol::Gemini | Protocol::Ollama => 0,
    };
    (start, STREAM_DELTAS)
}

/// Compact JSON bytes represented by one decoded source frame, excluding SSE
/// framing. The runtime already parsed this payload; it is an input-volume
/// reference for the per-increment report, not part of the measured path.
pub fn source_frame_bytes(frame: &Frame) -> usize {
    match frame {
        Frame::Json(frame) => {
            let event = frame
                .event
                .map(|event| "event: ".len() + event.len() + 1)
                .unwrap_or(0);
            event + frame.value.to_string().len()
        }
        Frame::Done => "[DONE]".len(),
        Frame::CleanEof => 0,
    }
}

/// A request body in the protocol's own native shape. Chat is the canonical
/// body; the others are encoded once from the same conversation.
pub fn source_body(protocol: Protocol) -> &'static [u8] {
    static BODIES: OnceLock<Vec<Vec<u8>>> = OnceLock::new();
    let bodies = BODIES.get_or_init(|| {
        let chat = chat_request_body();
        let (snapshot, _, stream) =
            RequestSnapshot::parse(chat, Protocol::OpenAiChat).expect("fixture parses");
        let ir = decode_request(Protocol::OpenAiChat, &snapshot, stream)
            .expect("fixture decodes to the shared representation");
        protocols()
            .iter()
            .map(|protocol| {
                if *protocol == Protocol::OpenAiChat {
                    chat.to_vec()
                } else {
                    let value =
                        encode_request_value(*protocol, &ir, MODEL, &BodyOverrides::default())
                            .unwrap_or_else(|error| {
                                panic!("fixture encodes as {}: {error}", protocol.as_str())
                            });
                    serialize_source_fixture(value)
                }
            })
            .collect()
    });
    &bodies[index(protocol)]
}

fn serialize_source_fixture(mut value: Value) -> Vec<u8> {
    // Match the original sorted-map fixture bytes even when production JSON
    // preserves member order. Fixture construction is outside the probe.
    value.sort_all_objects();
    serde_json::to_vec(&value).expect("fixture source body serializes")
}

fn text_delta(index: usize) -> String {
    let mut out = format!("token-{index:03} ");
    out.extend(std::iter::repeat_n('x', DELTA_BYTES - out.len()));
    debug_assert_eq!(out.len(), DELTA_BYTES);
    out
}

pub fn full_text() -> String {
    let mut out = String::with_capacity(STREAM_DELTAS * DELTA_BYTES);
    for index in 0..STREAM_DELTAS {
        out.push_str(&text_delta(index));
    }
    out
}

fn usage_json(protocol: Protocol) -> Value {
    match protocol {
        Protocol::OpenAiChat => json!({
            "prompt_tokens": INPUT_TOKENS,
            "completion_tokens": OUTPUT_TOKENS,
            "total_tokens": INPUT_TOKENS + OUTPUT_TOKENS,
        }),
        Protocol::OpenAiResponses | Protocol::AnthropicMessages => json!({
            "input_tokens": INPUT_TOKENS,
            "output_tokens": OUTPUT_TOKENS,
        }),
        Protocol::Gemini => json!({
            "promptTokenCount": INPUT_TOKENS,
            "candidatesTokenCount": OUTPUT_TOKENS,
            "totalTokenCount": INPUT_TOKENS + OUTPUT_TOKENS,
        }),
        Protocol::Ollama => json!({
            "prompt_eval_count": INPUT_TOKENS,
            "eval_count": OUTPUT_TOKENS,
        }),
    }
}

/// One decoded source frame, mirroring what the runtime passes to the
/// translator after SSE/NDJSON framing and one JSON parse.
pub struct SourceFrame {
    pub event: Option<&'static str>,
    pub value: Value,
}

pub enum Frame {
    Json(SourceFrame),
    Done,
    CleanEof,
}

fn text_chunks() -> Vec<String> {
    (0..STREAM_DELTAS).map(text_delta).collect()
}

fn chat_stream(chunks: &[String]) -> Vec<Frame> {
    let mut frames = Vec::with_capacity(chunks.len() + 4);
    frames.push(Frame::Json(SourceFrame {
        event: None,
        value: json!({
            "id": "chatcmpl-fixture",
            "object": "chat.completion.chunk",
            "created": 1735689600,
            "model": MODEL,
            "choices": [{"index": 0, "delta": {"role": "assistant", "content": ""}, "finish_reason": null}]
        }),
    }));
    for text in chunks {
        frames.push(Frame::Json(SourceFrame {
            event: None,
            value: json!({
                "choices": [{
                    "index": 0,
                    "delta": {"content": text},
                    "finish_reason": null
                }]
            }),
        }));
    }
    frames.push(Frame::Json(SourceFrame {
        event: None,
        value: json!({
            "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]
        }),
    }));
    frames.push(Frame::Json(SourceFrame {
        event: None,
        value: json!({"choices": [], "usage": usage_json(Protocol::OpenAiChat)}),
    }));
    frames.push(Frame::Done);
    frames
}

fn responses_stream(chunks: &[String]) -> Vec<Frame> {
    let full = chunks.concat();
    let mut frames = Vec::with_capacity(chunks.len() + 8);
    frames.push(Frame::Json(SourceFrame {
        event: Some("response.created"),
        value: json!({
            "type": "response.created",
            "response": {
                "id": "resp_fixture",
                "object": "response",
                "model": MODEL,
                "status": "in_progress",
                "output": []
            }
        }),
    }));
    frames.push(Frame::Json(SourceFrame {
        event: Some("response.output_item.added"),
        value: json!({
            "type": "response.output_item.added",
            "output_index": 0,
            "item": {
                "type": "message",
                "id": "msg_fixture",
                "status": "in_progress",
                "role": "assistant",
                "content": []
            }
        }),
    }));
    frames.push(Frame::Json(SourceFrame {
        event: Some("response.content_part.added"),
        value: json!({
            "type": "response.content_part.added",
            "item_id": "msg_fixture",
            "output_index": 0,
            "content_index": 0,
            "part": {"type": "output_text", "text": "", "annotations": []}
        }),
    }));
    for text in chunks {
        frames.push(Frame::Json(SourceFrame {
            event: Some("response.output_text.delta"),
            value: json!({
                "type": "response.output_text.delta",
                "item_id": "msg_fixture",
                "output_index": 0,
                "content_index": 0,
                "delta": text
            }),
        }));
    }
    frames.push(Frame::Json(SourceFrame {
        event: Some("response.output_text.done"),
        value: json!({
            "type": "response.output_text.done",
            "item_id": "msg_fixture",
            "output_index": 0,
            "content_index": 0,
            "text": full
        }),
    }));
    frames.push(Frame::Json(SourceFrame {
        event: Some("response.content_part.done"),
        value: json!({
            "type": "response.content_part.done",
            "item_id": "msg_fixture",
            "output_index": 0,
            "content_index": 0,
            "part": {"type": "output_text", "text": full, "annotations": []}
        }),
    }));
    frames.push(Frame::Json(SourceFrame {
        event: Some("response.output_item.done"),
        value: json!({
            "type": "response.output_item.done",
            "output_index": 0,
            "item": {
                "type": "message",
                "id": "msg_fixture",
                "status": "completed",
                "role": "assistant",
                "content": [{"type": "output_text", "text": full, "annotations": []}]
            }
        }),
    }));
    frames.push(Frame::Json(SourceFrame {
        event: Some("response.completed"),
        value: json!({
            "type": "response.completed",
            "response": {
                "id": "resp_fixture",
                "object": "response",
                "status": "completed",
                "model": MODEL,
                "output": [{
                    "type": "message",
                    "id": "msg_fixture",
                    "status": "completed",
                    "role": "assistant",
                    "content": [{"type": "output_text", "text": full, "annotations": []}]
                }],
                "usage": usage_json(Protocol::OpenAiResponses)
            }
        }),
    }));
    frames
}

fn messages_stream(chunks: &[String]) -> Vec<Frame> {
    let mut frames = Vec::with_capacity(chunks.len() + 6);
    frames.push(Frame::Json(SourceFrame {
        event: Some("message_start"),
        value: json!({
            "type": "message_start",
            "message": {
                "id": "msg_fixture",
                "model": MODEL,
                "role": "assistant",
                "content": [],
                "usage": {"input_tokens": INPUT_TOKENS, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 1}
            }
        }),
    }));
    frames.push(Frame::Json(SourceFrame {
        event: Some("content_block_start"),
        value: json!({
            "type": "content_block_start",
            "index": 0,
            "content_block": {"type": "text", "text": ""}
        }),
    }));
    for text in chunks {
        frames.push(Frame::Json(SourceFrame {
            event: Some("content_block_delta"),
            value: json!({
                "type": "content_block_delta",
                "index": 0,
                "delta": {"type": "text_delta", "text": text}
            }),
        }));
    }
    frames.push(Frame::Json(SourceFrame {
        event: Some("content_block_stop"),
        value: json!({"type": "content_block_stop", "index": 0}),
    }));
    frames.push(Frame::Json(SourceFrame {
        event: Some("message_delta"),
        value: json!({
            "type": "message_delta",
            "delta": {"stop_reason": "end_turn"},
            "usage": {"input_tokens": INPUT_TOKENS, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": OUTPUT_TOKENS}
        }),
    }));
    frames.push(Frame::Json(SourceFrame {
        event: Some("message_stop"),
        value: json!({"type": "message_stop"}),
    }));
    frames
}

fn gemini_stream(chunks: &[String]) -> Vec<Frame> {
    let mut frames = Vec::with_capacity(chunks.len() + 1);
    for text in chunks {
        frames.push(Frame::Json(SourceFrame {
            event: None,
            value: json!({
                "candidates": [{
                    "index": 0,
                    "content": {"role": "model", "parts": [{"text": text}]}
                }]
            }),
        }));
    }
    frames.push(Frame::Json(SourceFrame {
        event: None,
        value: json!({
            "candidates": [{
                "index": 0,
                "content": {"role": "model", "parts": []},
                "finishReason": "STOP"
            }],
            "usageMetadata": usage_json(Protocol::Gemini)
        }),
    }));
    frames.push(Frame::CleanEof);
    frames
}

fn ollama_stream(chunks: &[String]) -> Vec<Frame> {
    let mut frames = Vec::with_capacity(chunks.len() + 1);
    for text in chunks {
        frames.push(Frame::Json(SourceFrame {
            event: None,
            value: json!({
                "model": MODEL,
                "created_at": "2026-01-01T00:00:00Z",
                "message": {"role": "assistant", "content": text},
                "done": false
            }),
        }));
    }
    let mut final_line = Map::new();
    final_line.insert("model".into(), Value::String(MODEL.into()));
    final_line.insert(
        "created_at".into(),
        Value::String("2026-01-01T00:00:01Z".into()),
    );
    final_line.insert(
        "message".into(),
        json!({"role": "assistant", "content": ""}),
    );
    final_line.insert("done".into(), Value::Bool(true));
    final_line.insert("done_reason".into(), Value::String("stop".into()));
    final_line.insert("prompt_eval_count".into(), Value::from(INPUT_TOKENS));
    final_line.insert("eval_count".into(), Value::from(OUTPUT_TOKENS));
    frames.push(Frame::Json(SourceFrame {
        event: None,
        value: Value::Object(final_line),
    }));
    frames
}

/// Decoded source frames for one protocol. Parsing/framing is outside the
/// conversion, matching the runtime boundary documented by `ParsedFrame`.
pub fn stream_frames(protocol: Protocol) -> &'static [Frame] {
    static FRAMES: OnceLock<Vec<Vec<Frame>>> = OnceLock::new();
    let all = FRAMES.get_or_init(|| {
        let chunks = text_chunks();
        protocols()
            .iter()
            .map(|protocol| stream_frames_with(*protocol, &chunks))
            .collect()
    });
    &all[index(protocol)]
}

fn stream_frames_with(protocol: Protocol, chunks: &[String]) -> Vec<Frame> {
    match protocol {
        Protocol::OpenAiChat => chat_stream(chunks),
        Protocol::OpenAiResponses => responses_stream(chunks),
        Protocol::AnthropicMessages => messages_stream(chunks),
        Protocol::Gemini => gemini_stream(chunks),
        Protocol::Ollama => ollama_stream(chunks),
    }
}

/// The same protocol stream with the reply text repartitioned into chunks of
/// at most `chunk_bytes` bytes. Only the text-carrying source frames change;
/// lifecycle and terminal frames keep their exact default shape. The fixture
/// is ASCII, so byte boundaries are also character boundaries.
pub fn stream_frames_chunked(protocol: Protocol, chunk_bytes: usize) -> Vec<Frame> {
    assert!(chunk_bytes > 0, "chunk size must be positive");
    let full = full_text();
    let mut chunks = Vec::with_capacity(full.len().div_ceil(chunk_bytes));
    let bytes = full.as_bytes();
    let mut start = 0;
    while start < bytes.len() {
        let end = (start + chunk_bytes).min(bytes.len());
        chunks.push(full[start..end].to_string());
        start = end;
    }
    stream_frames_with(protocol, &chunks)
}

/// Number of source frames before the first text delta.
pub fn stream_lifecycle_frames(protocol: Protocol) -> usize {
    stream_delta_scope(protocol).0
}

/// Number of source frames after the last text delta.
pub fn stream_terminal_frames(protocol: Protocol) -> usize {
    stream_frames(protocol).len() - stream_lifecycle_frames(protocol) - STREAM_DELTAS
}

/// FNV-1a over the exact fixture bytes. The allocation guard pins these
/// values so a codec change cannot quietly shrink the workload it measures.
pub fn fingerprint(bytes: &[u8]) -> u64 {
    let mut hash = 0xcbf2_9ce4_8422_2325u64;
    for byte in bytes {
        hash ^= u64::from(*byte);
        hash = hash.wrapping_mul(0x0000_0100_0000_01b3);
    }
    hash
}

pub fn source_fingerprint(protocol: Protocol) -> (usize, u64) {
    let body = source_body(protocol);
    (body.len(), fingerprint(body))
}

pub fn stream_frame_count(protocol: Protocol) -> usize {
    stream_frames(protocol).len()
}

/// Base-code fingerprint of every generated source body and the hand-built
/// event count. The allocation guard asserts these before measuring, so a
/// codec change cannot shrink or replace the probe workload without an
/// explicit recalibration.
pub const FROZEN_INPUTS: [(Protocol, usize, u64, usize); 5] = [
    (Protocol::OpenAiChat, 210_566, 0xf132_0ee6_5e50_fe0b, 164),
    (
        Protocol::OpenAiResponses,
        219_547,
        0x1669_8b78_a546_5e63,
        167,
    ),
    (
        Protocol::AnthropicMessages,
        208_436,
        0x6bea_4158_cdfa_706d,
        165,
    ),
    (Protocol::Gemini, 210_867, 0xebba_042d_ad7a_a8f1, 162),
    (Protocol::Ollama, 209_384, 0xa306_d880_fc34_8671, 161),
];

pub fn assert_frozen_inputs() {
    for (protocol, length, hash, stream_frames) in FROZEN_INPUTS {
        let (actual_length, actual_hash) = source_fingerprint(protocol);
        assert_eq!(
            (actual_length, actual_hash),
            (length, hash),
            "{} source body drifted from its frozen base fixture",
            protocol.as_str()
        );
        assert_eq!(
            stream_frame_count(protocol),
            stream_frames,
            "{} stream frame count drifted",
            protocol.as_str()
        );
    }
}
