// SPDX-License-Identifier: Apache-2.0
//! Cross-wire stream tolerance regressions.
//!
//! The source decoders ignore unknown object members, treat null as omitted,
//! default an unknown enum, and skip an unknown content/tool/role/event
//! variant without inventing a replacement. These tests pin the listed Chat
//! compatibility members, each structured level's future-field mutation,
//! enum defaults, no-usable-content failures, and the rejected shapes that
//! must stay rejected.

use serde_json::{json, Value};
use sluice_protocol::adapter::{AdapterConversion, AdapterError};
use sluice_protocol::cross_stream::{ParsedFrame, StreamTranslator};
use sluice_protocol::responses_relay::ResponsesStreamRelay;
use sluice_protocol::sse::SseDecoder;
use sluice_protocol::Protocol;

type Frame = (Option<&'static str>, Value);

fn push(
    translator: &mut StreamTranslator,
    event: Option<&str>,
    value: &Value,
    out: &mut Vec<Vec<u8>>,
) -> Result<(), AdapterError> {
    let step = translator.push(ParsedFrame::Json { event, value })?;
    out.extend(step.into_frames().map(|frame| frame.to_vec()));
    while let Some(step) = translator.drain()? {
        out.extend(step.into_frames().map(|frame| frame.to_vec()));
    }
    Ok(())
}

fn run(source: Protocol, target: Protocol, frames: &[Frame]) -> Result<Vec<Vec<u8>>, AdapterError> {
    let mut translator = StreamTranslator::new(source, target, "build", "resp_test");
    let mut out = Vec::new();
    for (event, value) in frames {
        push(&mut translator, *event, value, &mut out)?;
    }
    match source {
        Protocol::OpenAiChat => {
            let step = translator.push(ParsedFrame::Done)?;
            out.extend(step.into_frames().map(|frame| frame.to_vec()));
            while let Some(step) = translator.drain()? {
                out.extend(step.into_frames().map(|frame| frame.to_vec()));
            }
        }
        Protocol::Gemini => {
            let step = translator.push(ParsedFrame::CleanEof)?;
            out.extend(step.into_frames().map(|frame| frame.to_vec()));
            while let Some(step) = translator.drain()? {
                out.extend(step.into_frames().map(|frame| frame.to_vec()));
            }
        }
        _ => {}
    }
    Ok(out)
}

/// Parse the target stream into values and drop the wall-clock `created`
/// member so two runs remain comparable across a second boundary.
fn normalized(frames: &[Vec<u8>]) -> Vec<Value> {
    let mut decoder = SseDecoder::new();
    let mut values = Vec::new();
    let mut take = |event: sluice_protocol::sse::SseEvent| {
        if event.data.trim() == "[DONE]" {
            values.push(Value::String("[DONE]".to_string()));
        } else {
            let mut value: Value = serde_json::from_str(&event.data).expect("target event JSON");
            strip_created(&mut value);
            values.push(value);
        }
    };
    for frame in frames {
        for event in decoder.feed(frame) {
            take(event);
        }
    }
    for event in decoder.finish() {
        take(event);
    }
    values
}

fn strip_created(value: &mut Value) {
    match value {
        Value::Object(map) => {
            map.remove("created");
            for value in map.values_mut() {
                strip_created(value);
            }
        }
        Value::Array(items) => {
            for value in items {
                strip_created(value);
            }
        }
        _ => {}
    }
}

fn convert(source: Protocol, target: Protocol, frames: &[Frame]) -> Vec<Value> {
    normalized(&run(source, target, frames).expect("the liberal stream converts"))
}

fn insert_member(value: &mut Value, path: &[&str], key: &str, seed: Value) -> bool {
    let mut current = value;
    for segment in path {
        current = match current {
            Value::Object(map) => match map.get_mut(*segment) {
                Some(next) => next,
                None => return false,
            },
            Value::Array(items) => {
                match segment.parse::<usize>().ok().and_then(|i| items.get_mut(i)) {
                    Some(next) => next,
                    None => return false,
                }
            }
            _ => return false,
        };
    }
    match current {
        Value::Object(map) => {
            map.insert(key.to_string(), seed);
            true
        }
        _ => false,
    }
}

/// Insert a future member at every named structured level and require the
/// exact same target stream as the untouched source.
fn assert_mutations_ignored(
    source: Protocol,
    target: Protocol,
    frames: &[Frame],
    mutations: &[(usize, &[&str])],
) {
    let baseline = convert(source, target, frames);
    for (index, path) in mutations {
        let mut mutated = frames.to_vec();
        assert!(
            insert_member(
                &mut mutated[*index].1,
                path,
                "future_member",
                json!({"nested": [1, 2, 3]})
            ),
            "the fixture is missing frame {index} path {path:?}"
        );
        assert_eq!(
            convert(source, target, &mutated),
            baseline,
            "a future member at frame {index} path {path:?} changed the conversion"
        );
    }
}

fn chat_finish(reason: &str) -> Frame {
    (
        None,
        json!({"choices": [{"index": 0, "delta": {}, "finish_reason": reason}]}),
    )
}

fn chat_delta(delta: Value, finish: Value) -> Frame {
    (
        None,
        json!({"choices": [{"index": 0, "delta": delta, "finish_reason": finish}]}),
    )
}

fn chat_base() -> Vec<Frame> {
    vec![
        (
            None,
            json!({
                "id": "c1", "object": "chat.completion.chunk", "created": 1,
                "model": "wire",
                "choices": [{
                    "index": 0,
                    "delta": {"role": "assistant"},
                    "finish_reason": null,
                }],
            }),
        ),
        chat_delta(json!({"content": "he"}), Value::Null),
        chat_delta(json!({"reasoning_content": "think"}), Value::Null),
        (
            None,
            json!({
                "choices": [{
                    "index": 0,
                    "delta": {"tool_calls": [{
                        "index": 0, "id": "call_a", "type": "function",
                        "function": {"name": "alpha", "arguments": ""},
                    }]},
                    "finish_reason": null,
                }],
            }),
        ),
        (
            None,
            json!({
                "choices": [{
                    "index": 0,
                    "delta": {"tool_calls": [{
                        "index": 0,
                        "function": {"arguments": "{\"x\":1}"},
                    }]},
                    "finish_reason": null,
                }],
            }),
        ),
        chat_delta(json!({"content": "llo"}), Value::Null),
        (
            None,
            json!({
                "choices": [],
                "usage": {
                    "prompt_tokens": 3,
                    "completion_tokens": 2,
                    "prompt_tokens_details": {"cached_tokens": 1},
                    "completion_tokens_details": {"reasoning_tokens": 1},
                },
            }),
        ),
        chat_finish("tool_calls"),
    ]
}

fn messages_start() -> Frame {
    (
        Some("message_start"),
        json!({
            "type": "message_start",
            "message": {
                "id": "m1", "model": "wire", "role": "assistant", "content": [],
                "usage": {
                    "input_tokens": 3,
                    "cache_creation_input_tokens": 0,
                    "cache_read_input_tokens": 0,
                    "output_tokens": 0,
                },
            },
        }),
    )
}

fn messages_block_start(index: usize, block: Value) -> Frame {
    (
        Some("content_block_start"),
        json!({"type": "content_block_start", "index": index, "content_block": block}),
    )
}

fn messages_block_delta(index: usize, delta: Value) -> Frame {
    (
        Some("content_block_delta"),
        json!({"type": "content_block_delta", "index": index, "delta": delta}),
    )
}

fn messages_block_stop(index: usize) -> Frame {
    (
        Some("content_block_stop"),
        json!({"type": "content_block_stop", "index": index}),
    )
}

fn messages_finish(reason: &str) -> Frame {
    (
        Some("message_delta"),
        json!({
            "type": "message_delta",
            "delta": {"stop_reason": reason, "stop_sequence": null},
            "usage": {"output_tokens": 2},
        }),
    )
}

fn messages_stop() -> Frame {
    (Some("message_stop"), json!({"type": "message_stop"}))
}

fn messages_base() -> Vec<Frame> {
    vec![
        messages_start(),
        messages_block_start(0, json!({"type": "text", "text": ""})),
        messages_block_delta(0, json!({"type": "text_delta", "text": "hi"})),
        messages_block_stop(0),
        messages_block_start(
            1,
            json!({"type": "tool_use", "id": "call_a", "name": "alpha", "input": {}}),
        ),
        messages_block_delta(1, json!({"type": "input_json_delta", "partial_json": "{}"})),
        messages_block_stop(1),
        messages_finish("tool_use"),
        messages_stop(),
    ]
}

fn response_created() -> Frame {
    (
        Some("response.created"),
        json!({
            "type": "response.created",
            "response": {
                "id": "r", "object": "response", "model": "wire",
                "status": "in_progress", "output": [],
            },
        }),
    )
}

fn response_message_item(text: &str) -> Value {
    json!({
        "type": "message", "id": "msg_0", "status": "completed",
        "role": "assistant",
        "content": [{"type": "output_text", "text": text, "annotations": []}],
    })
}

fn responses_base() -> Vec<Frame> {
    vec![
        response_created(),
        (
            Some("response.output_item.added"),
            json!({
                "type": "response.output_item.added",
                "output_index": 0,
                "item": {
                    "type": "message", "id": "msg_0", "role": "assistant",
                    "status": "in_progress", "content": [],
                },
            }),
        ),
        (
            Some("response.content_part.added"),
            json!({
                "type": "response.content_part.added",
                "item_id": "msg_0", "output_index": 0, "content_index": 0,
                "part": {"type": "output_text", "text": "", "annotations": []},
            }),
        ),
        (
            Some("response.output_text.delta"),
            json!({
                "type": "response.output_text.delta",
                "item_id": "msg_0", "output_index": 0, "content_index": 0,
                "delta": "hi",
            }),
        ),
        (
            Some("response.output_text.done"),
            json!({
                "type": "response.output_text.done",
                "item_id": "msg_0", "output_index": 0, "content_index": 0,
                "text": "hi",
            }),
        ),
        (
            Some("response.output_item.done"),
            json!({
                "type": "response.output_item.done",
                "output_index": 0,
                "item": response_message_item("hi"),
            }),
        ),
        (
            Some("response.completed"),
            json!({
                "type": "response.completed",
                "response": {
                    "id": "r", "object": "response", "status": "completed",
                    "model": "wire", "output": [response_message_item("hi")],
                    "usage": {
                        "input_tokens": 3,
                        "output_tokens": 2,
                        "input_tokens_details": {"cached_tokens": 1},
                        "output_tokens_details": {"reasoning_tokens": 1},
                    },
                },
            }),
        ),
    ]
}

fn gemini_chunk(parts: Value) -> Frame {
    (
        None,
        json!({
            "candidates": [{"index": 0, "content": {"role": "model", "parts": parts}}],
            "modelVersion": "wire",
        }),
    )
}

fn gemini_finish(reason: &str) -> Frame {
    (
        None,
        json!({
            "candidates": [{"index": 0, "finishReason": reason}],
            "usageMetadata": {"promptTokenCount": 3, "candidatesTokenCount": 2},
            "modelVersion": "wire",
        }),
    )
}

fn ollama_line(message: Value, done: bool, reason: &str) -> Frame {
    let mut object = json!({
        "model": "wire",
        "message": message,
        "done": done,
    });
    if done {
        object["done_reason"] = json!(reason);
        object["prompt_eval_count"] = json!(3);
        object["eval_count"] = json!(2);
    }
    (None, object)
}

fn ollama_base() -> Vec<Frame> {
    vec![
        ollama_line(json!({"role": "assistant", "content": "hi"}), false, ""),
        ollama_line(
            json!({
                "role": "assistant",
                "content": "",
                "tool_calls": [{
                    "id": "call_a",
                    "function": {"name": "alpha", "arguments": {"x": 1}},
                }],
            }),
            false,
            "",
        ),
        ollama_line(json!({"role": "assistant", "content": ""}), true, "stop"),
    ]
}

#[test]
fn chat_ignores_provider_native_finish_reason_and_reasoning_details() {
    let baseline = chat_base();
    let mut frames = chat_base();
    let top = frames[0].1.as_object_mut().unwrap();
    top.insert("provider".into(), json!("relay-a"));
    top.insert("native_finish_reason".into(), json!("stop"));
    top.insert(
        "reasoning_details".into(),
        json!([{"type": "reasoning.text"}]),
    );
    let choice = frames[0].1["choices"][0].as_object_mut().unwrap();
    choice.insert("native_finish_reason".into(), json!("stop"));
    choice.insert("provider".into(), json!("relay-a"));
    let delta = frames[1].1["choices"][0]["delta"].as_object_mut().unwrap();
    delta.insert(
        "reasoning_details".into(),
        json!([{"type": "reasoning.text"}]),
    );
    delta.insert("provider".into(), json!("relay-a"));
    delta.insert("native_finish_reason".into(), json!(null));
    assert_eq!(
        convert(Protocol::OpenAiChat, Protocol::AnthropicMessages, &frames),
        convert(Protocol::OpenAiChat, Protocol::AnthropicMessages, &baseline)
    );
}

#[test]
fn chat_null_function_call_and_tool_calls_are_omitted() {
    let baseline = chat_base();
    let mut frames = chat_base();
    for index in [1, 2, 5] {
        let delta = frames[index].1["choices"][0]["delta"]
            .as_object_mut()
            .unwrap();
        delta.insert("function_call".into(), Value::Null);
        delta.insert("tool_calls".into(), Value::Null);
    }
    assert_eq!(
        convert(Protocol::OpenAiChat, Protocol::AnthropicMessages, &frames),
        convert(Protocol::OpenAiChat, Protocol::AnthropicMessages, &baseline)
    );
}

#[test]
fn chat_reasoning_alias_matches_the_canonical_channel() {
    let target = Protocol::AnthropicMessages;
    let canonical = vec![
        chat_delta(json!({"reasoning_content": "canonical"}), Value::Null),
        chat_delta(json!({"content": "answer"}), Value::Null),
        chat_finish("stop"),
    ];
    let alias = vec![
        chat_delta(json!({"reasoning": "canonical"}), Value::Null),
        chat_delta(json!({"content": "answer"}), Value::Null),
        chat_finish("stop"),
    ];
    assert_eq!(
        convert(Protocol::OpenAiChat, target, &alias),
        convert(Protocol::OpenAiChat, target, &canonical),
        "the alias is read when the canonical member is absent"
    );

    let both = vec![
        chat_delta(
            json!({"reasoning_content": "canonical", "reasoning": "alias"}),
            Value::Null,
        ),
        chat_delta(json!({"content": "answer"}), Value::Null),
        chat_finish("stop"),
    ];
    let both_output = convert(Protocol::OpenAiChat, target, &both);
    assert_eq!(
        both_output,
        convert(Protocol::OpenAiChat, target, &canonical)
    );
    assert!(
        !format!("{both_output:?}").contains("alias"),
        "the canonical non-null reasoning wins"
    );

    let canonical_null = vec![
        chat_delta(
            json!({"reasoning_content": null, "reasoning": "canonical"}),
            Value::Null,
        ),
        chat_delta(json!({"content": "answer"}), Value::Null),
        chat_finish("stop"),
    ];
    assert_eq!(
        convert(Protocol::OpenAiChat, target, &canonical_null),
        convert(Protocol::OpenAiChat, target, &canonical),
        "an explicit null canonical member falls back to the alias"
    );
}

#[test]
fn chat_finish_reasons_default_to_stop_or_tool_completion() {
    let target = Protocol::AnthropicMessages;
    for (alias, default) in [("end_turn", "stop"), ("max_tokens", "length")] {
        let aliased = vec![
            chat_delta(json!({"content": "hi"}), Value::Null),
            chat_finish(alias),
        ];
        let plain = vec![
            chat_delta(json!({"content": "hi"}), Value::Null),
            chat_finish(default),
        ];
        assert_eq!(
            convert(Protocol::OpenAiChat, target, &aliased),
            convert(Protocol::OpenAiChat, target, &plain),
            "{alias} maps to the {default} outcome"
        );
    }

    let unknown = vec![
        chat_delta(json!({"content": "hi"}), Value::Null),
        chat_finish("future_finish"),
    ];
    let stop = vec![
        chat_delta(json!({"content": "hi"}), Value::Null),
        chat_finish("stop"),
    ];
    assert_eq!(
        convert(Protocol::OpenAiChat, target, &unknown),
        convert(Protocol::OpenAiChat, target, &stop),
        "an unknown finish without a tool call defaults to stop"
    );

    let tool = |reason: &str| {
        vec![
            chat_delta(
                json!({"tool_calls": [{
                    "index": 0, "id": "call_a", "type": "function",
                    "function": {"name": "alpha", "arguments": "{}"},
                }]}),
                Value::Null,
            ),
            chat_finish(reason),
        ]
    };
    assert_eq!(
        convert(Protocol::OpenAiChat, target, &tool("future_finish")),
        convert(Protocol::OpenAiChat, target, &tool("tool_calls")),
        "an unknown finish with a usable call completes as a tool call"
    );
}

#[test]
fn known_tool_finish_without_a_usable_call_defaults_to_stop() {
    // Chat: a skipped tool variant plus usable text must not finish with
    // tool_calls while no tool block exists.
    let skipped_tool = vec![
        chat_delta(
            json!({"tool_calls": [{
                "index": 0, "id": "call_a", "type": "future_tool",
                "function": {"name": "alpha", "arguments": "{}"},
            }]}),
            Value::Null,
        ),
        chat_delta(json!({"content": "hi"}), Value::Null),
        chat_finish("tool_calls"),
    ];
    let plain_stop = vec![
        chat_delta(json!({"content": "hi"}), Value::Null),
        chat_finish("stop"),
    ];
    assert_eq!(
        convert(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &skipped_tool
        ),
        convert(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &plain_stop
        ),
        "a skipped tool call does not leave a dangling tool completion"
    );

    // Messages: the same rule for a known tool_use stop with no usable block.
    let skipped_block = vec![
        messages_start(),
        messages_block_start(0, json!({"type": "future_block"})),
        messages_block_delta(0, json!({"type": "future_delta"})),
        messages_block_stop(0),
        messages_block_start(1, json!({"type": "text", "text": ""})),
        messages_block_delta(1, json!({"type": "text_delta", "text": "hi"})),
        messages_block_stop(1),
        messages_finish("tool_use"),
        messages_stop(),
    ];
    let text_stop = vec![
        messages_start(),
        messages_block_start(0, json!({"type": "text", "text": ""})),
        messages_block_delta(0, json!({"type": "text_delta", "text": "hi"})),
        messages_block_stop(0),
        messages_finish("end_turn"),
        messages_stop(),
    ];
    assert_eq!(
        convert(
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            &skipped_block
        ),
        convert(
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            &text_stop
        ),
        "a skipped content block does not leave a dangling tool_use completion"
    );
}

#[test]
fn chat_future_members_at_every_structured_level_are_ignored() {
    assert_mutations_ignored(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        &chat_base(),
        &[
            (0, &[]),
            (0, &["choices", "0"]),
            (0, &["choices", "0", "delta"]),
            (1, &["choices", "0", "delta"]),
            (3, &["choices", "0", "delta", "tool_calls", "0"]),
            (3, &["choices", "0", "delta", "tool_calls", "0", "function"]),
            (6, &["usage"]),
            (6, &["usage", "prompt_tokens_details"]),
            (6, &["usage", "completion_tokens_details"]),
            (7, &["choices", "0"]),
        ],
    );
}

fn messages_mutations() -> Vec<Frame> {
    let mut frames = messages_base();
    frames.insert(
        1,
        (
            Some("future_event"),
            json!({"type": "future_event", "future_member": {"nested": true}}),
        ),
    );
    frames
}

#[test]
fn messages_future_members_and_extension_events_are_ignored() {
    assert_mutations_ignored(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        &messages_mutations(),
        &[
            (0, &[]),
            (0, &["message"]),
            (0, &["message", "usage"]),
            (2, &["content_block"]),
            (3, &["delta"]),
            (1, &[]),
            (5, &["content_block"]),
            (8, &["delta"]),
            (8, &["usage"]),
        ],
    );
}

#[test]
fn messages_unknown_stop_reason_defaults_to_stop_or_tool_use() {
    let target = Protocol::OpenAiChat;
    let plain_unknown = vec![
        messages_start(),
        messages_block_start(0, json!({"type": "text", "text": ""})),
        messages_block_delta(0, json!({"type": "text_delta", "text": "hi"})),
        messages_block_stop(0),
        messages_finish("future_reason"),
        messages_stop(),
    ];
    let plain_stop = vec![
        messages_start(),
        messages_block_start(0, json!({"type": "text", "text": ""})),
        messages_block_delta(0, json!({"type": "text_delta", "text": "hi"})),
        messages_block_stop(0),
        messages_finish("end_turn"),
        messages_stop(),
    ];
    assert_eq!(
        convert(Protocol::AnthropicMessages, target, &plain_unknown),
        convert(Protocol::AnthropicMessages, target, &plain_stop),
        "an unknown stop reason without a tool defaults to end_turn"
    );

    let mut tool_unknown = messages_base();
    tool_unknown[7] = messages_finish("future_reason");
    let mut tool_use = messages_base();
    tool_use[7] = messages_finish("tool_use");
    assert_eq!(
        convert(Protocol::AnthropicMessages, target, &tool_unknown),
        convert(Protocol::AnthropicMessages, target, &tool_use),
        "an unknown stop reason with a usable tool completes as tool_use"
    );
}

#[test]
fn messages_skip_unknown_blocks_and_deltas_but_keep_text() {
    let mut frames = vec![
        messages_start(),
        messages_block_start(0, json!({"type": "future_block", "text": "ignored"})),
        messages_block_delta(0, json!({"type": "future_delta", "text": "ignored"})),
        messages_block_delta(0, json!({"type": "citations_delta", "citation": "ignored"})),
        messages_block_stop(0),
        messages_block_start(1, json!({"type": "text", "text": ""})),
        messages_block_delta(1, json!({"type": "text_delta", "text": "hi"})),
        messages_block_stop(1),
        messages_finish("end_turn"),
        messages_stop(),
    ];
    let output = convert(Protocol::AnthropicMessages, Protocol::OpenAiChat, &frames);
    assert!(
        format!("{output:?}").contains("hi"),
        "the usable text sibling converts"
    );
    assert!(
        !format!("{output:?}").contains("ignored"),
        "no unknown block or delta content is invented"
    );

    // A null input and missing id on a supported tool remain representable.
    frames = vec![
        messages_start(),
        messages_block_start(
            0,
            json!({"type": "tool_use", "name": "alpha", "input": null}),
        ),
        messages_block_delta(0, json!({"type": "input_json_delta", "partial_json": "{}"})),
        messages_block_stop(0),
        messages_finish("tool_use"),
        messages_stop(),
    ];
    let output = convert(Protocol::AnthropicMessages, Protocol::OpenAiChat, &frames);
    assert!(format!("{output:?}").contains("alpha"));
}

#[test]
fn responses_future_members_and_extension_events_are_ignored() {
    let mut frames = responses_base();
    frames.insert(
        1,
        (
            Some("response.future"),
            json!({"type": "response.future", "future_member": {"nested": true}}),
        ),
    );
    frames.insert(
        3,
        (
            Some("response.output_text.annotation.added"),
            json!({
                "type": "response.output_text.annotation.added",
                "item_id": "msg_0", "output_index": 0, "content_index": 0,
                "annotation": {"type": "url_citation", "url": "https://relay-a.example"},
            }),
        ),
    );
    assert_mutations_ignored(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        &frames,
        &[
            (0, &[]),
            (0, &["response"]),
            (2, &[]),
            (2, &["item"]),
            (4, &["part"]),
            (5, &[]),
            (7, &["item"]),
            (7, &["item", "content", "0"]),
            (8, &["response"]),
            (8, &["response", "usage"]),
            (8, &["response", "usage", "input_tokens_details"]),
            (8, &["response", "usage", "output_tokens_details"]),
            (8, &["response", "output", "0"]),
            (8, &["response", "output", "0", "content", "0"]),
            (1, &[]),
            (3, &[]),
        ],
    );
}

#[test]
fn responses_unknown_status_and_reason_default_to_incomplete_length() {
    let target = Protocol::OpenAiChat;
    let output = response_message_item("hi");
    let terminal = |kind: &'static str, status: Value, reason: Value| {
        vec![
            response_created(),
            (
                Some("response.output_item.added"),
                json!({
                    "type": "response.output_item.added",
                    "output_index": 0,
                    "item": {
                        "type": "message", "id": "msg_0", "role": "assistant",
                        "status": "in_progress", "content": [],
                    },
                }),
            ),
            (
                Some("response.output_text.delta"),
                json!({
                    "type": "response.output_text.delta",
                    "item_id": "msg_0", "output_index": 0, "content_index": 0,
                    "delta": "hi",
                }),
            ),
            (
                Some(kind),
                json!({
                    "type": kind,
                    "response": {
                        "id": "r", "object": "response", "status": status,
                        "model": "wire", "output": [output.clone()],
                        "incomplete_details": reason,
                    },
                }),
            ),
        ]
    };
    let unknown = terminal("response.completed", json!("future_status"), Value::Null);
    let incomplete = terminal(
        "response.incomplete",
        json!("incomplete"),
        json!({"reason": "max_output_tokens"}),
    );
    assert_eq!(
        convert(Protocol::OpenAiResponses, target, &unknown),
        convert(Protocol::OpenAiResponses, target, &incomplete),
        "an unknown terminal status is an incomplete length outcome"
    );

    let unknown_reason = terminal(
        "response.incomplete",
        json!("incomplete"),
        json!({"reason": "future_reason"}),
    );
    assert_eq!(
        convert(Protocol::OpenAiResponses, target, &unknown_reason),
        convert(Protocol::OpenAiResponses, target, &incomplete),
        "an unknown incomplete reason defaults to length"
    );
}

#[test]
fn responses_missing_or_null_terminal_status_defaults_to_incomplete() {
    let target = Protocol::OpenAiChat;
    let mut null_status = responses_base();
    null_status.last_mut().unwrap().1["response"]
        .as_object_mut()
        .unwrap()
        .insert("status".into(), Value::Null);
    let expected = convert(Protocol::OpenAiResponses, target, &null_status);
    assert!(
        expected
            .iter()
            .any(|value| { value.pointer("/choices/0/finish_reason") == Some(&json!("length")) }),
        "a missing status is not presented as a complete stop"
    );

    let mut missing_status = responses_base();
    missing_status.last_mut().unwrap().1["response"]
        .as_object_mut()
        .unwrap()
        .remove("status");
    assert_eq!(
        convert(Protocol::OpenAiResponses, target, &missing_status),
        expected,
        "an absent status matches an explicit null"
    );
}

#[test]
fn responses_known_status_contradiction_and_malformed_reason_stay_errors() {
    let mut wrong_status = responses_base();
    wrong_status.last_mut().unwrap().1["response"]
        .as_object_mut()
        .unwrap()
        .insert("status".into(), json!("in_progress"));
    let error = run(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        &wrong_status,
    )
    .expect_err("a completed event with an in-progress status must not complete");
    assert!(
        error
            .detail()
            .contains("completed event did not carry a completed response"),
        "{error}"
    );

    let mut bad_reason = responses_base();
    let terminal = bad_reason.last_mut().unwrap();
    terminal.0 = Some("response.incomplete");
    let event = terminal.1.as_object_mut().unwrap();
    event.insert("type".into(), json!("response.incomplete"));
    let response = event["response"].as_object_mut().unwrap();
    response.insert("status".into(), json!("incomplete"));
    response.insert("incomplete_details".into(), json!({"reason": 42}));
    let error = run(Protocol::OpenAiResponses, Protocol::OpenAiChat, &bad_reason)
        .expect_err("a consumed non-string incomplete reason must stay malformed");
    assert!(
        error
            .detail()
            .contains("incomplete_details.reason must be a string"),
        "{error}"
    );
}

#[test]
fn responses_hosted_items_and_messages_server_blocks_stay_explicit_refusals() {
    let responses = vec![
        response_created(),
        (
            Some("response.output_item.added"),
            json!({
                "type": "response.output_item.added", "output_index": 0,
                "item": {
                    "type": "message", "id": "msg_0", "role": "assistant",
                    "status": "in_progress", "content": [],
                },
            }),
        ),
        (
            Some("response.output_text.delta"),
            json!({
                "type": "response.output_text.delta",
                "item_id": "msg_0", "output_index": 0, "content_index": 0,
                "delta": "hi",
            }),
        ),
        (
            Some("response.output_item.added"),
            json!({
                "type": "response.output_item.added", "output_index": 1,
                "item": {"type": "web_search_call", "id": "search_0"},
            }),
        ),
    ];
    let error = run(Protocol::OpenAiResponses, Protocol::OpenAiChat, &responses)
        .expect_err("a known hosted Responses item must not convert with its text");
    assert!(
        error
            .detail()
            .contains("openai-responses output item type is not supported"),
        "{error}"
    );

    let done = vec![
        response_created(),
        (
            Some("response.output_item.done"),
            json!({
                "type": "response.output_item.done", "output_index": 0,
                "item": {"type": "web_search_call", "id": "search_0"},
            }),
        ),
    ];
    let error = run(Protocol::OpenAiResponses, Protocol::OpenAiChat, &done)
        .expect_err("a hosted item in output_item.done stays refused");
    assert!(
        error
            .detail()
            .contains("openai-responses output item type is not supported"),
        "{error}"
    );

    let terminal = vec![
        response_created(),
        (
            Some("response.completed"),
            json!({
                "type": "response.completed",
                "response": {
                    "id": "r", "object": "response", "status": "completed",
                    "model": "wire",
                    "output": [{"type": "web_search_call", "id": "search_0"}],
                },
            }),
        ),
    ];
    let error = run(Protocol::OpenAiResponses, Protocol::OpenAiChat, &terminal)
        .expect_err("a hosted item in the terminal snapshot stays refused");
    assert!(
        error
            .detail()
            .contains("openai-responses output item type is not supported"),
        "{error}"
    );

    let messages = vec![
        messages_start(),
        messages_block_start(0, json!({"type": "text", "text": ""})),
        messages_block_delta(0, json!({"type": "text_delta", "text": "hi"})),
        messages_block_stop(0),
        messages_block_start(
            1,
            json!({"type": "server_tool_use", "id": "srv_0", "name": "web_search", "input": {}}),
        ),
    ];
    let error = run(Protocol::AnthropicMessages, Protocol::OpenAiChat, &messages)
        .expect_err("a known server-side Messages block must not convert with its text");
    assert!(
        error
            .detail()
            .contains("anthropic-messages content block type is not supported"),
        "{error}"
    );
}

#[test]
fn responses_skips_unknown_items_and_parts_but_keeps_text_at_another_part() {
    let frames = vec![
        response_created(),
        (
            Some("response.output_item.added"),
            json!({
                "type": "response.output_item.added", "output_index": 0,
                "item": {"type": "future_item", "id": "future_0"},
            }),
        ),
        (
            Some("response.output_item.added"),
            json!({
                "type": "response.output_item.added", "output_index": 1,
                "item": {
                    "type": "message", "id": "msg_0", "role": "assistant",
                    "status": "in_progress",
                    "content": [
                        {"type": "future_part", "text": "ignored"},
                        {"type": "output_text", "text": "", "annotations": []},
                    ],
                },
            }),
        ),
        (
            Some("response.output_text.delta"),
            json!({
                "type": "response.output_text.delta",
                "item_id": "msg_0", "output_index": 1, "content_index": 1,
                "delta": "hi",
            }),
        ),
        (
            Some("response.completed"),
            json!({
                "type": "response.completed",
                "response": {
                    "id": "r", "object": "response", "status": "completed",
                    "model": "wire",
                    "output": [
                        {"type": "future_item", "id": "future_0"},
                        {
                            "type": "message", "id": "msg_0", "status": "completed",
                            "role": "assistant",
                            "content": [
                                {"type": "future_part", "text": "ignored"},
                                {"type": "output_text", "text": "hi", "annotations": []},
                            ],
                        },
                    ],
                },
            }),
        ),
    ];
    let output = convert(Protocol::OpenAiResponses, Protocol::OpenAiChat, &frames);
    let text = format!("{output:?}");
    assert!(text.contains("hi"), "the usable text sibling converts");
    assert!(
        !text.contains("ignored"),
        "no unknown part content is invented"
    );
}

#[test]
fn responses_skipped_content_part_suppresses_its_text_and_refusal_frames() {
    let frames = vec![
        response_created(),
        (
            Some("response.content_part.added"),
            json!({
                "type": "response.content_part.added",
                "item_id": "msg_text", "output_index": 0, "content_index": 0,
                "part": {"type": "future_part"},
            }),
        ),
        (
            Some("response.output_text.delta"),
            json!({
                "type": "response.output_text.delta",
                "item_id": "msg_text", "output_index": 0, "content_index": 0,
                "delta": "leak-text",
            }),
        ),
        (
            Some("response.output_text.done"),
            json!({
                "type": "response.output_text.done",
                "item_id": "msg_text", "output_index": 0, "content_index": 0,
                "text": "leak-text",
            }),
        ),
        (
            Some("response.content_part.added"),
            json!({
                "type": "response.content_part.added",
                "item_id": "msg_refusal", "output_index": 1, "content_index": 0,
                "part": {"type": "future_part"},
            }),
        ),
        (
            Some("response.refusal.delta"),
            json!({
                "type": "response.refusal.delta",
                "item_id": "msg_refusal", "output_index": 1, "content_index": 0,
                "delta": "leak-refusal",
            }),
        ),
        (
            Some("response.refusal.done"),
            json!({
                "type": "response.refusal.done",
                "item_id": "msg_refusal", "output_index": 1, "content_index": 0,
                "refusal": "leak-refusal",
            }),
        ),
        (
            Some("response.content_part.added"),
            json!({
                "type": "response.content_part.added",
                "item_id": "msg_ok", "output_index": 2, "content_index": 0,
                "part": {"type": "output_text", "text": "", "annotations": []},
            }),
        ),
        (
            Some("response.output_text.delta"),
            json!({
                "type": "response.output_text.delta",
                "item_id": "msg_ok", "output_index": 2, "content_index": 0,
                "delta": "hi",
            }),
        ),
        (
            Some("response.output_text.done"),
            json!({
                "type": "response.output_text.done",
                "item_id": "msg_ok", "output_index": 2, "content_index": 0,
                "text": "hi",
            }),
        ),
        (
            Some("response.completed"),
            json!({
                "type": "response.completed",
                "response": {
                    "id": "r", "object": "response", "status": "completed",
                    "model": "wire",
                    "output": [{
                        "type": "message", "id": "msg_ok", "status": "completed",
                        "role": "assistant",
                        "content": [{"type": "output_text", "text": "hi", "annotations": []}],
                    }],
                },
            }),
        ),
    ];
    let output = convert(Protocol::OpenAiResponses, Protocol::OpenAiChat, &frames);
    let text = format!("{output:?}");
    assert!(text.contains("hi"), "the usable sibling part converts");
    assert!(
        !text.contains("leak"),
        "text and refusal fragments of a skipped part stay suppressed"
    );
    assert!(
        !text.contains("refusal"),
        "a suppressed refusal does not change the finish reason"
    );
}

#[test]
fn gemini_unknown_finish_defaults_and_future_members_are_ignored() {
    let target = Protocol::OpenAiChat;
    let frames = |finish: &str| {
        vec![
            gemini_chunk(json!([{"text": "hi"}])),
            (
                None,
                json!({
                    "candidates": [{"index": 0, "content": {"role": "model", "parts": [
                        {"text": "ignored", "inlineData": {"mimeType": "image/png"}},
                    ]}}],
                    "modelVersion": "wire",
                }),
            ),
            gemini_chunk(json!([{
                "functionCall": {"id": "call_a", "name": "alpha", "args": {"x": 1}},
            }])),
            gemini_finish(finish),
        ]
    };
    assert_eq!(
        convert(Protocol::Gemini, target, &frames("future_finish")),
        convert(Protocol::Gemini, target, &frames("STOP")),
        "an unknown finish reason with a usable call completes as a tool call"
    );

    let plain_unknown = vec![
        gemini_chunk(json!([{"text": "hi"}])),
        gemini_finish("future_finish"),
    ];
    let plain_stop = vec![gemini_chunk(json!([{"text": "hi"}])), gemini_finish("STOP")];
    assert_eq!(
        convert(Protocol::Gemini, target, &plain_unknown),
        convert(Protocol::Gemini, target, &plain_stop),
        "an unknown finish reason without a call defaults to stop"
    );
}

#[test]
fn gemini_future_members_at_every_structured_level_are_ignored() {
    let frames = vec![
        gemini_chunk(json!([{"text": "hi"}])),
        (
            None,
            json!({
                "candidates": [{"index": 0, "content": {"role": "model", "parts": [
                    {"text": "ignored", "inlineData": {"mimeType": "image/png"}},
                ]}}],
                "modelVersion": "wire",
            }),
        ),
        gemini_chunk(json!([{
            "functionCall": {"id": "call_a", "name": "alpha", "args": {"x": 1}},
        }])),
        gemini_finish("future_finish"),
    ];
    assert_mutations_ignored(
        Protocol::Gemini,
        Protocol::OpenAiChat,
        &frames,
        &[
            (0, &[]),
            (0, &["candidates", "0"]),
            (0, &["candidates", "0", "content"]),
            (0, &["candidates", "0", "content", "parts", "0"]),
            (1, &[]),
            (1, &["candidates", "0"]),
            (1, &["candidates", "0", "content", "parts", "0"]),
            (2, &[]),
            (2, &["candidates", "0"]),
            (2, &["candidates", "0", "content", "parts", "0"]),
            (
                2,
                &["candidates", "0", "content", "parts", "0", "functionCall"],
            ),
            (3, &[]),
            (3, &["candidates", "0"]),
            (3, &["usageMetadata"]),
        ],
    );
}

#[test]
fn ollama_unknown_done_reason_defaults_and_future_members_are_ignored() {
    let target = Protocol::OpenAiChat;
    let mut unknown = ollama_base();
    unknown[2] = ollama_line(json!({"role": "assistant", "content": ""}), true, "future");
    let mut stop = ollama_base();
    stop[2] = ollama_line(json!({"role": "assistant", "content": ""}), true, "stop");
    assert_eq!(
        convert(Protocol::Ollama, target, &unknown),
        convert(Protocol::Ollama, target, &stop),
        "an unknown done reason with a usable call completes as a tool call"
    );

    let plain_unknown = vec![
        ollama_line(json!({"role": "assistant", "content": "hi"}), false, ""),
        ollama_line(json!({"role": "assistant", "content": ""}), true, "future"),
    ];
    let plain_stop = vec![
        ollama_line(json!({"role": "assistant", "content": "hi"}), false, ""),
        ollama_line(json!({"role": "assistant", "content": ""}), true, "stop"),
    ];
    assert_eq!(
        convert(Protocol::Ollama, target, &plain_unknown),
        convert(Protocol::Ollama, target, &plain_stop),
        "an unknown done reason without a call defaults to stop"
    );

    assert_mutations_ignored(
        Protocol::Ollama,
        Protocol::OpenAiChat,
        &ollama_base(),
        &[
            (0, &[]),
            (0, &["message"]),
            (1, &[]),
            (1, &["message"]),
            (1, &["message", "tool_calls", "0"]),
            (1, &["message", "tool_calls", "0", "function"]),
            (2, &[]),
        ],
    );
}

#[test]
fn ollama_skips_untooled_calls_and_unknown_roles_but_keeps_text() {
    let frames = vec![
        ollama_line(json!({"role": "future_role", "content": "hi"}), false, ""),
        ollama_line(
            json!({
                "role": "assistant",
                "content": "",
                "tool_calls": [
                    {"id": "call_a", "function": {"arguments": "{}"}},
                    {"id": "call_b", "function": {"name": "beta", "arguments": null}},
                ],
            }),
            false,
            "",
        ),
        ollama_line(json!({"role": "assistant", "content": ""}), true, "stop"),
    ];
    let output = convert(Protocol::Ollama, Protocol::OpenAiChat, &frames);
    let text = format!("{output:?}");
    assert!(text.contains("hi"), "the usable text converts");
    assert!(text.contains("beta"), "the named tool converts");
    assert!(
        !text.contains("call_a"),
        "the nameless tool is not invented"
    );
}

#[test]
fn no_usable_content_fails_with_category_and_schema_path() {
    let expect = |source: Protocol,
                  target: Protocol,
                  frames: &[Frame],
                  category: &str,
                  path: &str,
                  forbidden: &[&str]| {
        let error = run(source, target, frames).expect_err("no usable content must fail");
        assert_eq!(error.conversion(), AdapterConversion::Unsupported);
        let detail = error.detail();
        assert!(detail.contains("no usable content"), "{detail}");
        assert!(detail.contains(category), "{detail}");
        assert!(detail.contains(path), "{detail}");
        for value in forbidden {
            assert!(
                !detail.contains(value),
                "the diagnostic leaked the input value {value:?}: {detail}"
            );
        }
    };

    expect(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        &[
            chat_delta(
                json!({"tool_calls": [{
                    "index": 0, "id": "secret_call", "type": "future_tool",
                    "function": {"name": "secret_name", "arguments": "{}"},
                }]}),
                Value::Null,
            ),
            chat_finish("tool_calls"),
        ],
        "tool call",
        "tool_calls[].type",
        &["future_tool", "secret_call", "secret_name"],
    );

    expect(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        &[
            messages_start(),
            messages_block_start(0, json!({"type": "future_block", "text": "secret"})),
            messages_block_stop(0),
            messages_finish("end_turn"),
            messages_stop(),
        ],
        "content block",
        "content_block.type",
        &["future_block", "secret"],
    );

    expect(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        &[
            response_created(),
            (
                Some("response.output_item.added"),
                json!({
                    "type": "response.output_item.added", "output_index": 0,
                    "item": {"type": "future_item", "id": "secret_item"},
                }),
            ),
            (
                Some("response.completed"),
                json!({
                    "type": "response.completed",
                    "response": {
                        "id": "r", "object": "response", "status": "completed",
                        "model": "wire", "output": [],
                    },
                }),
            ),
        ],
        "output item",
        "output[].type",
        &["future_item", "secret_item"],
    );

    expect(
        Protocol::Gemini,
        Protocol::OpenAiChat,
        &[
            gemini_chunk(json!([{"inlineData": {"mimeType": "secret/type"}}])),
            gemini_finish("STOP"),
        ],
        "content part",
        "candidates[].content.parts[]",
        &["inlineData", "secret/type"],
    );

    expect(
        Protocol::Ollama,
        Protocol::OpenAiChat,
        &[
            ollama_line(
                json!({
                    "role": "assistant", "content": "",
                    "tool_calls": [{"id": "secret_call", "function": {"arguments": {}}}],
                }),
                false,
                "",
            ),
            ollama_line(json!({"role": "assistant", "content": ""}), true, "stop"),
        ],
        "tool call",
        "message.tool_calls[].function.name",
        &["secret_call"],
    );
}

#[test]
fn same_protocol_streams_keep_their_strict_acceptance_and_defaults() {
    // Valid same-protocol streams continue to convert.
    assert!(run(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        &[
            chat_delta(json!({"content": "hi"}), Value::Null),
            chat_finish("stop"),
        ],
    )
    .is_ok());
    assert!(run(
        Protocol::AnthropicMessages,
        Protocol::AnthropicMessages,
        &[
            messages_start(),
            messages_block_start(0, json!({"type": "text", "text": ""})),
            messages_block_delta(0, json!({"type": "text_delta", "text": "hi"})),
            messages_block_stop(0),
            messages_finish("end_turn"),
            messages_stop(),
        ],
    )
    .is_ok());
    assert!(run(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        &responses_base(),
    )
    .is_ok());
    assert!(run(
        Protocol::Gemini,
        Protocol::Gemini,
        &[gemini_chunk(json!([{"text": "hi"}])), gemini_finish("STOP"),],
    )
    .is_ok());
    assert!(run(
        Protocol::Ollama,
        Protocol::Ollama,
        &[
            ollama_line(json!({"role": "assistant", "content": "hi"}), false, ""),
            ollama_line(json!({"role": "assistant", "content": ""}), true, "stop"),
        ],
    )
    .is_ok());

    let expect_error = |source: Protocol, frames: &[Frame], needle: &str, label: &str| {
        let error = run(source, source, frames).expect_err(label);
        assert!(
            error.detail().contains(needle),
            "{label}: expected {needle:?}, got {error}"
        );
    };

    // ChatGPT/OpenAI-chat same-wire keeps its strict gates.
    expect_error(
        Protocol::OpenAiChat,
        &[
            chat_delta(json!({"content": "hi"}), Value::Null),
            chat_finish("future"),
        ],
        "finish reason is not recognized",
        "an unknown same-protocol Chat finish stays an error",
    );
    expect_error(
        Protocol::OpenAiChat,
        &[chat_delta(json!({"role": "user"}), Value::Null)],
        "role is not assistant",
        "a non-assistant same-protocol Chat role stays an error",
    );
    expect_error(
        Protocol::OpenAiChat,
        &[chat_delta(json!({"tool_calls": null}), Value::Null)],
        "tool_calls is not a JSON array",
        "a null same-protocol Chat tool_calls stays an error",
    );
    expect_error(
        Protocol::OpenAiChat,
        &[(Some("message"), json!({"choices": []}))],
        "unexpected event name",
        "a named same-protocol Chat frame stays an error",
    );
    expect_error(
        Protocol::OpenAiChat,
        &[chat_delta(
            json!({"reasoning_content": "a", "reasoning": "b"}),
            Value::Null,
        )],
        "two reasoning fields",
        "both same-protocol Chat reasoning members stay an error",
    );

    // Anthropic Messages same-wire keeps its strict gates.
    expect_error(
        Protocol::AnthropicMessages,
        &[
            messages_start(),
            (Some("future_event"), json!({"type": "future_event"})),
        ],
        "event type is not supported",
        "an unknown same-protocol Messages event stays an error",
    );
    expect_error(
        Protocol::AnthropicMessages,
        &[
            messages_start(),
            messages_block_start(0, json!({"type": "future_block"})),
        ],
        "content block type is not supported",
        "an unknown same-protocol Messages block stays an error",
    );
    expect_error(
        Protocol::AnthropicMessages,
        &[
            messages_start(),
            messages_block_start(
                0,
                json!({"type": "tool_use", "id": "call_a", "name": "alpha", "input": null}),
            ),
        ],
        "tool_use input is not a JSON object",
        "a null same-protocol tool_use input stays an error",
    );
    expect_error(
        Protocol::AnthropicMessages,
        &[
            messages_start(),
            messages_block_start(0, json!({"type": "text", "text": ""})),
            messages_block_stop(0),
            messages_finish("future"),
        ],
        "stop reason is not recognized",
        "an unknown same-protocol Messages stop stays an error",
    );

    // OpenAI Responses same-wire keeps its strict gates.
    expect_error(
        Protocol::OpenAiResponses,
        &[
            response_created(),
            (Some("response.magic"), json!({"type": "response.magic"})),
        ],
        "event type is not supported",
        "an unknown same-protocol Responses event stays an error",
    );
    expect_error(
        Protocol::OpenAiResponses,
        &[
            response_created(),
            (
                Some("response.content_part.added"),
                json!({
                    "type": "response.content_part.added",
                    "item_id": "msg_0", "output_index": 0, "content_index": 0,
                    "part": {"type": "future_part"},
                }),
            ),
        ],
        "content part type is not supported",
        "an unknown same-protocol Responses part stays an error",
    );

    // Gemini same-wire keeps its strict gates.
    expect_error(
        Protocol::Gemini,
        &[(Some("message"), json!({"candidates": []}))],
        "unexpected event name",
        "a named same-protocol Gemini frame stays an error",
    );
    expect_error(
        Protocol::Gemini,
        &[gemini_chunk(
            json!([{"inlineData": {"mimeType": "image/png"}}]),
        )],
        "part type is not supported",
        "an unknown same-protocol Gemini part stays an error",
    );
    expect_error(
        Protocol::Gemini,
        &[
            gemini_chunk(json!([{"text": "hi"}])),
            gemini_finish("future"),
        ],
        "finish reason is not recognized",
        "an unknown same-protocol Gemini finish stays an error",
    );

    // Ollama same-wire keeps its strict gates.
    expect_error(
        Protocol::Ollama,
        &[ollama_line(
            json!({"role": "user", "content": "hi"}),
            false,
            "",
        )],
        "message role is not recognized",
        "a non-assistant same-protocol Ollama role stays an error",
    );
    expect_error(
        Protocol::Ollama,
        &[
            ollama_line(json!({"role": "assistant", "content": "hi"}), false, ""),
            ollama_line(json!({"role": "assistant", "content": ""}), true, "future"),
        ],
        "done reason is not recognized",
        "an unknown same-protocol Ollama done reason stays an error",
    );
    expect_error(
        Protocol::Ollama,
        &[ollama_line(
            json!({"role": "assistant", "content": "", "tool_calls": null}),
            false,
            "",
        )],
        "tool_calls is not a JSON array",
        "a null same-protocol Ollama tool_calls stays an error",
    );
}

#[test]
fn old_rejections_stay_strict() {
    // Wrong-typed consumed values are still malformed.
    let error = run(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        &[chat_delta(json!({"content": 7}), Value::Null)],
    )
    .expect_err("non-string content stays rejected");
    assert!(error.detail().contains("content must be a string"));

    let error = run(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        &[
            response_created(),
            (
                Some("response.output_text.delta"),
                json!({
                    "type": "response.output_text.delta",
                    "item_id": "msg_0", "output_index": 0, "delta": 1,
                }),
            ),
        ],
    )
    .expect_err("non-string text stays rejected");
    assert!(error.detail().contains("delta must be a string"));

    // A named event that disagrees with its data type is still a source
    // disagreement, not an unknown member.
    let error = run(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        &[(
            Some("response.completed"),
            json!({
                "type": "response.created",
                "response": {
                    "id": "r", "object": "response", "model": "wire",
                    "status": "in_progress", "output": [],
                },
            }),
        )],
    )
    .expect_err("a named event mismatch stays rejected");
    assert!(error.detail().contains("does not match"));

    // Content blocks must stay ordered and a terminal must not invent a stop.
    let error = run(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        &[
            messages_start(),
            messages_block_start(1, json!({"type": "text", "text": ""})),
        ],
    )
    .expect_err("a non-contiguous block stays rejected");
    assert!(error.detail().contains("not contiguous"));

    let error = run(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        &[messages_start(), messages_stop()],
    )
    .expect_err("message_stop before a stop reason stays rejected");
    assert!(error.detail().contains("before a stop reason"));

    // A repeated completion is still an order failure.
    let error = run(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        &[
            chat_finish("stop"),
            chat_delta(json!({"content": "late"}), Value::Null),
        ],
    )
    .expect_err("content after the finish reason stays rejected");
    assert!(error.detail().contains("after its finish reason"));

    // A source EOF without its genuine terminal is still truncated.
    let error = run(
        Protocol::Gemini,
        Protocol::OpenAiChat,
        &[gemini_chunk(json!([{"text": "hi"}]))],
    )
    .expect_err("a missing Gemini finish reason stays truncated");
    assert!(error.detail().contains("without a finish reason"));

    // A source protocol with a typed terminal still refuses a bare EOF.
    let mut translator =
        StreamTranslator::new(Protocol::Ollama, Protocol::OpenAiChat, "build", "resp_test");
    let mut out = Vec::new();
    push(
        &mut translator,
        None,
        &json!({"message": {"role": "assistant", "content": "hi"}, "done": false}),
        &mut out,
    )
    .expect("the content line converts");
    let error = translator
        .push(ParsedFrame::CleanEof)
        .expect_err("a missing Ollama done line stays truncated");
    assert!(error.detail().contains("requires an explicit terminal"));
}

#[test]
fn same_wire_responses_relay_keeps_every_strict_gate() {
    let unknown = concat!(
        "event: response.created\n",
        "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"model\":\"wire\",\"status\":\"in_progress\",\"output\":[]}}\n\n",
        "event: response.magic\n",
        "data: {\"type\":\"response.magic\"}\n\n"
    );
    let mut relay = ResponsesStreamRelay::new();
    let mut failed = false;
    for record in unknown.split_inclusive("\n\n") {
        if record.is_empty() {
            continue;
        }
        if relay.push(record.as_bytes()).is_err() {
            failed = true;
            break;
        }
    }
    assert!(
        failed,
        "the same-wire relay still rejects an unknown native event"
    );

    // The cross-wire decoder skips the same extension event.
    let frames = vec![
        response_created(),
        (Some("response.magic"), json!({"type": "response.magic"})),
    ];
    assert!(run(Protocol::OpenAiResponses, Protocol::OpenAiChat, &frames).is_ok());

    let annotated = concat!(
        "event: response.created\n",
        "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"object\":\"response\",\"model\":\"wire\",\"status\":\"in_progress\",\"output\":[]}}\n\n",
        "event: response.content_part.added\n",
        "data: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_0\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[{\"type\":\"url_citation\",\"url\":\"https://relay-a.example\"}]}}\n\n"
    );
    let mut relay = ResponsesStreamRelay::new();
    let mut failed = false;
    for record in annotated.split_inclusive("\n\n") {
        if record.is_empty() {
            continue;
        }
        if relay.push(record.as_bytes()).is_err() {
            failed = true;
            break;
        }
    }
    assert!(
        failed,
        "the same-wire relay still rejects unconvertible citations"
    );
}
