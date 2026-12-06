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
use sluice_protocol::snapshot::BodyOverrides;
use sluice_protocol::{Protocol, RequestSnapshot};

pub const MODEL: &str = "wire-large";
pub const MESSAGE_COUNT: usize = 442;
pub const TOOL_COUNT: usize = 4;
pub const TOOL_CALL_COUNT: usize = 220;
pub const STREAM_DELTAS: usize = 160;
pub const DELTA_BYTES: usize = 96;
pub const RESULT_BYTES: usize = 692;
pub const INPUT_TOKENS: u64 = 100;
pub const OUTPUT_TOKENS: u64 = 1600;

const TOOL_NAMES: [&str; TOOL_COUNT] = ["read_file", "list_dir", "run_check", "write_note"];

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
    match call % TOOL_COUNT {
        0 => format!(
            r#"{{"path":"crates/core/src/module_{call:03}.rs","limit":{}}}"#,
            40 + call % 20
        ),
        1 => format!(
            r#"{{"directory":"crates","depth":{},"include_hidden":false}}"#,
            1 + call % 3
        ),
        2 => format!(
            r#"{{"command":"cargo check -p module_{:03}","timeout_seconds":120}}"#,
            call % 100
        ),
        _ => format!(r#"{{"path":"docs/note_{call:03}.md","summary":"synthetic note {call}"}}"#),
    }
}

/// Exactly `RESULT_BYTES` ASCII bytes of synthetic tool output.
fn tool_result(call: usize) -> String {
    let mut out = String::with_capacity(RESULT_BYTES);
    let mut line = 0;
    while out.len() < RESULT_BYTES {
        let row =
            format!("line {line:04}: tool call {call:03} produced synthetic output status=ok\n");
        let remaining = RESULT_BYTES - out.len();
        if row.len() <= remaining {
            out.push_str(&row);
        } else {
            out.extend(std::iter::repeat_n('.', remaining));
        }
        line += 1;
    }
    debug_assert_eq!(out.len(), RESULT_BYTES);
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
        "list_dir" => json!({
            "name": name,
            "description": "List a directory tree with a bounded depth.",
            "parameters": {
                "type": "object",
                "properties": {
                    "directory": {"type": "string"},
                    "depth": {"type": "integer"},
                    "include_hidden": {"type": "boolean"}
                },
                "required": ["directory"]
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
            "description": "Write a short synthetic maintenance note.",
            "parameters": {
                "type": "object",
                "properties": {
                    "path": {"type": "string"},
                    "summary": {"type": "string"}
                },
                "required": ["path", "summary"]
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
            "content": Value::Null,
            "tool_calls": [{
                "id": format!("call_{call:03}"),
                "type": "function",
                "function": {
                    "name": tool_name(call),
                    "arguments": tool_arguments(call),
                }
            }]
        }));
        messages.push(json!({
            "role": "tool",
            "tool_call_id": format!("call_{call:03}"),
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

fn chat_stream() -> Vec<Frame> {
    let mut frames = Vec::with_capacity(STREAM_DELTAS + 4);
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
    for index in 0..STREAM_DELTAS {
        frames.push(Frame::Json(SourceFrame {
            event: None,
            value: json!({
                "choices": [{
                    "index": 0,
                    "delta": {"content": text_delta(index)},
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

fn responses_stream() -> Vec<Frame> {
    let full = full_text();
    let mut frames = Vec::with_capacity(STREAM_DELTAS + 8);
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
    for index in 0..STREAM_DELTAS {
        frames.push(Frame::Json(SourceFrame {
            event: Some("response.output_text.delta"),
            value: json!({
                "type": "response.output_text.delta",
                "item_id": "msg_fixture",
                "output_index": 0,
                "content_index": 0,
                "delta": text_delta(index)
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

fn messages_stream() -> Vec<Frame> {
    let mut frames = Vec::with_capacity(STREAM_DELTAS + 6);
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
    for index in 0..STREAM_DELTAS {
        frames.push(Frame::Json(SourceFrame {
            event: Some("content_block_delta"),
            value: json!({
                "type": "content_block_delta",
                "index": 0,
                "delta": {"type": "text_delta", "text": text_delta(index)}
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

fn gemini_stream() -> Vec<Frame> {
    let mut frames = Vec::with_capacity(STREAM_DELTAS + 1);
    for index in 0..STREAM_DELTAS {
        frames.push(Frame::Json(SourceFrame {
            event: None,
            value: json!({
                "candidates": [{
                    "index": 0,
                    "content": {"role": "model", "parts": [{"text": text_delta(index)}]}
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

fn ollama_stream() -> Vec<Frame> {
    let mut frames = Vec::with_capacity(STREAM_DELTAS + 1);
    for index in 0..STREAM_DELTAS {
        frames.push(Frame::Json(SourceFrame {
            event: None,
            value: json!({
                "model": MODEL,
                "created_at": "2026-01-01T00:00:00Z",
                "message": {"role": "assistant", "content": text_delta(index)},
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
        protocols()
            .iter()
            .map(|protocol| match protocol {
                Protocol::OpenAiChat => chat_stream(),
                Protocol::OpenAiResponses => responses_stream(),
                Protocol::AnthropicMessages => messages_stream(),
                Protocol::Gemini => gemini_stream(),
                Protocol::Ollama => ollama_stream(),
            })
            .collect()
    });
    &all[index(protocol)]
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
    (Protocol::OpenAiChat, 211_569, 0x08b0_78fb_8b67_7a89, 164),
    (
        Protocol::OpenAiResponses,
        201_850,
        0x81cf_e54e_e492_d5a1,
        167,
    ),
    (
        Protocol::AnthropicMessages,
        209_219,
        0xea1f_3594_c2f8_60c1,
        165,
    ),
    (Protocol::Gemini, 211_925, 0xacc4_caf0_5dad_c7c8, 162),
    (Protocol::Ollama, 210_442, 0x4114_e9de_38d4_1772, 161),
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
