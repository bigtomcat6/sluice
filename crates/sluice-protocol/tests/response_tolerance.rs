// SPDX-License-Identifier: Apache-2.0
//! Cross-wire tolerance for non-stream response conversion.
//!
//! A cross-wire conversion ignores unknown members, treats an explicit null as
//! an omitted member, defaults an unknown presentation enum, and skips one
//! unknown role, tool or content variant while preserving usable siblings.
//! When every content variant was skipped, the failure names one fixed schema
//! position and never an upstream key, type or value. Same-wire decoding stays
//! strict, and malformed input, duplicate keys and resource bounds stay intact.

use serde_json::{json, Value};
use sluice_protocol::cross_response::{translate_response, translate_response_counted};
use sluice_protocol::response_events::{
    decode_response_events, decode_response_events_tolerant, encode_response_events,
    encode_response_events_counted, ResponseEventError, ResponseEventIssue, ResponseEvents,
    ResponseFinish, ResponseLoss, ResponsePartKind,
};
use sluice_protocol::Protocol;

fn protocol(id: &str) -> Protocol {
    Protocol::from_id(id).unwrap_or_else(|| panic!("unknown conversation protocol {id}"))
}

fn tolerant(source: &str, body: &str) -> ResponseEvents {
    decode_response_events_tolerant(protocol(source), body.as_bytes())
        .unwrap_or_else(|error| panic!("{source} tolerant decode: {error}"))
}

fn tolerant_body(source: &str, body: &Value) -> ResponseEvents {
    tolerant(source, &body.to_string())
}

fn tolerant_error(source: &str, body: &str) -> ResponseEventError {
    decode_response_events_tolerant(protocol(source), body.as_bytes())
        .expect_err("tolerant decode accepted a body with no usable content")
}

fn encoded(target: &str, events: &ResponseEvents) -> Value {
    let bytes = encode_response_events(protocol(target), events).expect("event encode");
    serde_json::from_slice(&bytes).expect("encoded response is JSON")
}

fn chat_body(reason: Value, message: Value) -> Value {
    json!({
        "id": "chat_1",
        "object": "chat.completion",
        "model": "wire-model",
        "choices": [{"index": 0, "message": message, "finish_reason": reason}]
    })
}

fn chat_message(content: Value) -> Value {
    json!({"role": "assistant", "content": content})
}

#[test]
fn chat_known_regressions_accept_extension_and_null_members() {
    let body = json!({
        "id": "chat_extension",
        "object": "chat.completion",
        "created": 1,
        "model": "wire-model",
        "provider": "relay-a",
        "system_fingerprint": "fp",
        "service_tier": null,
        "future_top": {"nested": [1, 2]},
        "choices": [{
            "index": 0,
            "native_finish_reason": "stop",
            "future_choice": {"nested": true},
            "message": {
                "role": "assistant",
                "content": "hello",
                "reasoning_content": null,
                "reasoning": "plan",
                "reasoning_details": [
                    {"type": "reasoning.text", "text": "OPAQUE_DETAIL"}
                ],
                "future_message": {"nested": true},
                "function_call": null,
                "tool_calls": null
            },
            "finish_reason": "end_turn"
        }],
        "usage": {
            "prompt_tokens": 5,
            "completion_tokens": 2,
            "total_tokens": 7,
            "cost": 0.001,
            "prompt_tokens_details": {"cached_tokens": 1, "image_tokens": 2},
            "completion_tokens_details": {"reasoning_tokens": 1, "text_tokens": 1}
        }
    });

    let events = tolerant_body("openai-chat", &body);
    assert_eq!(events.facts.finish, ResponseFinish::Stop);
    assert_eq!(events.facts.usage.input, Some(5));
    assert_eq!(events.facts.usage.cached, Some(1));
    assert_eq!(events.facts.usage.output, Some(2));
    assert_eq!(events.facts.usage.reasoning, Some(1));
    assert_eq!(events.parts.len(), 2);
    assert_eq!(events.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(events.parts[0].text, "plan");
    assert_eq!(events.parts[0].origin, Some(Protocol::OpenAiChat));
    assert_eq!(events.parts[1].kind, ResponsePartKind::Text);
    assert_eq!(events.parts[1].text, "hello");

    let chat = encoded("openai-chat", &events);
    assert_eq!(chat["choices"][0]["message"]["content"], "hello");
    assert_eq!(chat["choices"][0]["message"]["reasoning_content"], "plan");
    assert_eq!(chat["choices"][0]["finish_reason"], "stop");
    assert!(chat["usage"].get("cost").is_none());
    let chat_text = chat.to_string();
    for ignored in ["relay-a", "OPAQUE_DETAIL", "future_top", "future_choice"] {
        assert!(!chat_text.contains(ignored), "{ignored}: {chat_text}");
    }

    let messages = encode_response_events_counted(Protocol::AnthropicMessages, &events)
        .expect("Messages conversion");
    assert_eq!(messages.losses.count(ResponseLoss::ChatReasoningContent), 1);
    let messages: Value = serde_json::from_slice(&messages.body).expect("Messages JSON");
    assert_eq!(messages["content"][0]["text"], "hello");
    assert_eq!(messages["stop_reason"], "end_turn");
    assert!(!messages.to_string().contains("plan"));

    // The strict decode stays available for same-wire callers and still
    // rejects extension members and the legacy alias alone.
    assert!(decode_response_events(Protocol::OpenAiChat, body.to_string().as_bytes()).is_err());
}

#[test]
fn chat_finish_vocabulary_defaults_to_stop_or_tool_completion() {
    let finish = |reason: Value, with_tool: bool| {
        let mut message = chat_message(json!("answer"));
        if with_tool {
            message["tool_calls"] = json!([{
                "id": "call_a",
                "type": "function",
                "function": {"name": "lookup", "arguments": "{\"q\":1}"}
            }]);
        }
        let body = chat_body(reason, message);
        tolerant_body("openai-chat", &body).facts.finish
    };

    for reason in [json!("stop"), json!("end_turn"), json!("stop_sequence")] {
        assert_eq!(
            finish(reason.clone(), false),
            ResponseFinish::Stop,
            "{reason}"
        );
    }
    for reason in [json!("length"), json!("max_tokens")] {
        assert_eq!(
            finish(reason.clone(), false),
            ResponseFinish::Length,
            "{reason}"
        );
    }
    assert_eq!(finish(json!("tool_calls"), true), ResponseFinish::ToolCalls);
    assert_eq!(
        finish(json!("content_filter"), false),
        ResponseFinish::ContentFilter
    );
    assert_eq!(
        finish(Value::Null, false),
        ResponseFinish::Stop,
        "null finish reason defaults to stop"
    );
    assert_eq!(
        finish(json!("future_finish"), false),
        ResponseFinish::Stop,
        "unknown finish reason defaults to stop"
    );
    assert_eq!(
        finish(json!("future_finish"), true),
        ResponseFinish::ToolCalls,
        "unknown finish reason defaults to tool completion while a runnable tool remains"
    );

    // A skipped unknown tool variant leaves no runnable tool, so the same
    // unknown finish reason defaults to stop rather than inventing completion.
    let body = chat_body(
        json!("future_finish"),
        json!({
            "role": "assistant",
            "content": "answer",
            "tool_calls": [{
                "id": "call_future",
                "type": "future_tool",
                "function": {"name": "lookup", "arguments": "{}"}
            }]
        }),
    );
    let events = tolerant_body("openai-chat", &body);
    assert_eq!(events.facts.finish, ResponseFinish::Stop);
    assert_eq!(events.parts.len(), 1);
    assert_eq!(events.parts[0].kind, ResponsePartKind::Text);
}

#[test]
fn chat_unknown_variants_keep_siblings_and_never_invent_tools() {
    let opaque = r#"{"z":1,   "n":9007199254740993, "future":{"nested":true}}"#;
    let body = chat_body(
        json!("future_finish"),
        json!({
            "role": "assistant",
            "content": [
                {"type": "vendor_media", "vendor": {"secret": "SECRET_MEDIA"}},
                {"type": "text", "text": "answer", "future": true},
                {"type": "text", "text": " now"}
            ],
            "reasoning_content": "plan",
            "tool_calls": [
                {
                    "id": "call_unknown",
                    "type": "vendor_tool",
                    "function": {"name": "avoid", "arguments": "{\"secret\":\"SECRET_ARGS\"}"}
                },
                {
                    "id": "call_known",
                    "type": "function",
                    "future_call": {"nested": true},
                    "function": {"name": "lookup", "arguments": opaque, "future_function": true}
                }
            ]
        }),
    );

    let events = tolerant_body("openai-chat", &body);
    assert_eq!(events.parts.len(), 3);
    assert_eq!(events.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(events.parts[0].text, "plan");
    assert_eq!(events.parts[1].kind, ResponsePartKind::Text);
    assert_eq!(events.parts[1].text, "answer now");
    assert_eq!(events.parts[2].kind, ResponsePartKind::ToolCall);
    assert_eq!(events.parts[2].id, "call_known");
    assert_eq!(events.parts[2].name, "lookup");
    assert_eq!(events.parts[2].arguments.text.as_deref(), Some(opaque));

    let chat = encoded("openai-chat", &events);
    let calls = chat["choices"][0]["message"]["tool_calls"]
        .as_array()
        .expect("tool calls");
    assert_eq!(calls.len(), 1);
    assert_eq!(calls[0]["function"]["name"], "lookup");
    assert_eq!(calls[0]["function"]["arguments"], opaque);
    let text = chat.to_string();
    for absent in ["SECRET_MEDIA", "SECRET_ARGS", "avoid", "vendor_tool"] {
        assert!(!text.contains(absent), "{absent}: {text}");
    }

    let messages = encode_response_events_counted(Protocol::AnthropicMessages, &events)
        .expect("Messages conversion");
    assert_eq!(messages.losses.count(ResponseLoss::ChatReasoningContent), 1);
    let messages: Value = serde_json::from_slice(&messages.body).expect("Messages JSON");
    assert_eq!(messages["content"][0]["text"], "answer now");
    assert_eq!(messages["content"][1]["type"], "tool_use");
    assert_eq!(messages["content"][1]["name"], "lookup");
    assert_eq!(
        messages["content"][1]["input"],
        json!({"z":1,"n":9007199254740993u64,"future":{"nested":true}})
    );
}

#[test]
fn unknown_only_variants_report_fixed_schema_paths_without_input() {
    let cases: Vec<(&str, Value, &str, Vec<&str>)> = vec![
        (
            "openai-chat",
            chat_body(
                json!("stop"),
                json!({"role": "assistant", "content": [
                    {"type": "vendor_magic", "vendor_payload": "SECRET_VALUE"}
                ]}),
            ),
            "choices[].message.content[].type",
            vec!["vendor_magic", "vendor_payload", "SECRET_VALUE"],
        ),
        (
            "openai-chat",
            chat_body(
                json!("tool_calls"),
                json!({"role": "assistant", "content": null, "tool_calls": [{
                    "id": "call_secret",
                    "type": "vendor_magic",
                    "function": {"name": "SECRET_NAME", "arguments": "SECRET_ARGS"}
                }]}),
            ),
            "choices[].message.tool_calls[].type",
            vec!["vendor_magic", "SECRET_NAME", "SECRET_ARGS"],
        ),
        (
            "openai-chat",
            chat_body(
                json!("function_call"),
                json!({"role": "assistant", "content": null,
                    "function_call": {"name": "SECRET_NAME", "arguments": "SECRET_ARGS"}}),
            ),
            "choices[].message.function_call",
            vec!["SECRET_NAME", "SECRET_ARGS"],
        ),
        (
            "openai-responses",
            json!({
                "id": "resp_bad",
                "status": "completed",
                "output": [{"type": "vendor_item", "vendor_payload": "SECRET_VALUE"}]
            }),
            "output[].type",
            vec!["vendor_item", "vendor_payload", "SECRET_VALUE"],
        ),
        (
            "openai-responses",
            json!({
                "id": "resp_bad",
                "status": "completed",
                "output": [{
                    "type": "message",
                    "role": "assistant",
                    "content": [{"type": "vendor_part", "vendor_payload": "SECRET_VALUE"}]
                }]
            }),
            "output[].content[].type",
            vec!["vendor_part", "vendor_payload", "SECRET_VALUE"],
        ),
        (
            "openai-responses",
            json!({
                "id": "resp_bad",
                "status": "completed",
                "output": [{
                    "type": "reasoning",
                    "summary": [{"type": "future_reasoning", "text": "SECRET_VALUE"}]
                }]
            }),
            "output[].summary[].type",
            vec!["future_reasoning", "SECRET_VALUE"],
        ),
        (
            "anthropic-messages",
            json!({
                "id": "msg_bad",
                "type": "message",
                "role": "assistant",
                "model": "m",
                "content": [{"type": "vendor_block", "vendor_payload": "SECRET_VALUE"}],
                "stop_reason": "end_turn"
            }),
            "content[].type",
            vec!["vendor_block", "vendor_payload", "SECRET_VALUE"],
        ),
        (
            "gemini",
            json!({
                "candidates": [{
                    "content": {"role": "model", "parts": [
                        {"vendorPart": {"payload": "SECRET_VALUE"}}
                    ]},
                    "finishReason": "STOP"
                }],
                "modelVersion": "m"
            }),
            "candidates[].content.parts[]",
            vec!["vendorPart", "payload", "SECRET_VALUE"],
        ),
        (
            "ollama",
            json!({
                "model": "m",
                "done": true,
                "done_reason": "stop",
                "message": {"role": "assistant", "content": "", "tool_calls": [{
                    "id": "call_secret",
                    "type": "vendor_tool",
                    "function": {"name": "SECRET_NAME", "arguments": {}}
                }]}
            }),
            "message.tool_calls[].type",
            vec!["vendor_tool", "SECRET_NAME"],
        ),
    ];

    for (source, body, path, forbidden) in cases {
        let error = tolerant_error(source, &body.to_string());
        assert_eq!(error.issue, ResponseEventIssue::Unsupported, "{source}");
        assert!(
            error.detail().contains("no usable content"),
            "{source}: {error}"
        );
        assert!(error.detail().contains(path), "{source}: {error:?}");
        for value in forbidden {
            assert!(
                !error.detail().contains(value),
                "{source} leaked {value}: {error}"
            );
        }
    }

    // The same contract reaches the public AdapterError without an input key.
    let body = chat_body(
        json!("stop"),
        json!({"role": "assistant", "content": [
            {"type": "vendor_magic", "vendor_payload": "SECRET_VALUE"}
        ]}),
    );
    let error = translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &body)
        .expect_err("no usable content");
    assert!(error.detail().contains("choices[].message.content[].type"));
    assert!(!error.detail().contains("vendor_magic"));
    assert!(!error.detail().contains("SECRET_VALUE"));
}

#[test]
fn recognized_hosted_operations_are_explicit_refusals_with_usable_siblings() {
    // These finite families mirror the request-side recognized classification:
    // a known provider-run operation cannot be skipped like a future variant.
    let hosted_items = [
        "web_search_call",
        "file_search_call",
        "computer_call",
        "computer_call_output",
        "code_interpreter_call",
        "image_generation_call",
        "mcp_call",
        "mcp_list_tools",
        "mcp_approval_request",
        "mcp_approval_response",
        "local_shell_call",
    ];
    for kind in hosted_items {
        let body = json!({
            "id": "resp_hosted",
            "status": "completed",
            "model": "m",
            "output": [
                {"type": "message", "role": "assistant",
                    "content": [{"type": "output_text", "text": "answer"}]},
                {"type": kind, "secret": "SECRET_HOSTED"}
            ]
        });
        let error =
            decode_response_events_tolerant(Protocol::OpenAiResponses, body.to_string().as_bytes())
                .expect_err("a recognized hosted item must not be skipped");
        assert_eq!(error.issue, ResponseEventIssue::Unsupported, "{kind}");
        assert!(
            error.detail().contains("hosted Responses items"),
            "{kind}: {error}"
        );
        assert!(!error.detail().contains("SECRET_HOSTED"), "{kind}: {error}");
    }

    let server_blocks = [
        "server_tool_use",
        "web_search_tool_result",
        "mcp_tool_use",
        "mcp_tool_result",
        "container_upload",
        "bash_code_execution_tool_result",
        "text_editor_code_execution_tool_result",
    ];
    for kind in server_blocks {
        let body = json!({
            "id": "msg_hosted",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "text", "text": "answer"},
                {"type": kind, "secret": "SECRET_SERVER"}
            ],
            "stop_reason": "end_turn"
        });
        let error = decode_response_events_tolerant(
            Protocol::AnthropicMessages,
            body.to_string().as_bytes(),
        )
        .expect_err("a recognized server block must not be skipped");
        assert_eq!(error.issue, ResponseEventIssue::Unsupported, "{kind}");
        assert!(
            error.detail().contains("server-side content blocks"),
            "{kind}: {error}"
        );
        assert!(!error.detail().contains("SECRET_SERVER"), "{kind}: {error}");
    }

    // The public conversion follows the same guard instead of completing an
    // empty or text-only answer that silently dropped the hosted operation.
    let responses = json!({
        "id": "resp_hosted",
        "status": "completed",
        "model": "m",
        "output": [
            {"type": "message", "role": "assistant",
                "content": [{"type": "output_text", "text": "answer"}]},
            {"type": "web_search_call", "secret": "SECRET_HOSTED"}
        ]
    });
    let error = translate_response(Protocol::OpenAiResponses, Protocol::OpenAiChat, &responses)
        .expect_err("hosted Responses items must not be dropped");
    assert!(error.detail().contains("hosted Responses items"));
    assert!(!error.detail().contains("SECRET_HOSTED"));

    let messages = json!({
        "id": "msg_hosted",
        "type": "message",
        "role": "assistant",
        "model": "m",
        "content": [
            {"type": "text", "text": "answer"},
            {"type": "server_tool_use", "secret": "SECRET_SERVER"}
        ],
        "stop_reason": "end_turn"
    });
    let error = translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &messages)
        .expect_err("server-side content blocks must not be dropped");
    assert!(error.detail().contains("server-side content blocks"));
    assert!(!error.detail().contains("SECRET_SERVER"));

    // A genuinely future variant still skips and keeps the usable sibling.
    let responses = json!({
        "id": "resp_future",
        "status": "completed",
        "model": "m",
        "output": [
            {"type": "message", "role": "assistant",
                "content": [{"type": "output_text", "text": "answer"}]},
            {"type": "future_hosted_call", "secret": "SECRET_FUTURE"}
        ]
    });
    let events = decode_response_events_tolerant(
        Protocol::OpenAiResponses,
        responses.to_string().as_bytes(),
    )
    .expect("an unknown future item is skipped");
    assert_eq!(events.parts.len(), 1);
    assert_eq!(events.parts[0].text, "answer");
    assert!(!events
        .parts
        .iter()
        .any(|part| part.text.contains("SECRET_FUTURE")));
}

#[test]
fn empty_placeholders_do_not_hide_skipped_unknown_content() {
    let messages = json!({
        "id": "msg_empty",
        "type": "message",
        "role": "assistant",
        "model": "m",
        "content": [
            {"type": "text", "text": ""},
            {"type": "future_block", "secret": "SECRET_BLOCK"}
        ],
        "stop_reason": "end_turn"
    });
    let error = decode_response_events_tolerant(
        Protocol::AnthropicMessages,
        messages.to_string().as_bytes(),
    )
    .expect_err("an empty text placeholder must not hide the skipped block");
    assert_eq!(error.issue, ResponseEventIssue::Unsupported);
    assert!(error.detail().contains("no usable content"), "{error}");
    assert!(error.detail().contains("content[].type"), "{error}");
    assert!(!error.detail().contains("SECRET_BLOCK"), "{error}");

    let error = translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &messages)
        .expect_err("the public conversion must refuse the empty result");
    assert!(error.detail().contains("content[].type"), "{error}");
    assert!(!error.detail().contains("SECRET_BLOCK"), "{error}");

    let cases: Vec<(&str, Value, &str)> = vec![
        (
            "openai-responses",
            json!({
                "id": "resp_empty",
                "status": "completed",
                "model": "m",
                "output": [{
                    "type": "message",
                    "role": "assistant",
                    "content": [
                        {"type": "output_text", "text": ""},
                        {"type": "future_part", "secret": "SECRET_PART"}
                    ]
                }]
            }),
            "output[].content[].type",
        ),
        (
            "openai-responses",
            json!({
                "id": "resp_empty",
                "status": "completed",
                "model": "m",
                "output": [
                    {"type": "reasoning",
                        "summary": [{"type": "summary_text", "text": ""}]},
                    {"type": "future_item", "secret": "SECRET_ITEM"}
                ]
            }),
            "output[].type",
        ),
        (
            "anthropic-messages",
            json!({
                "id": "msg_empty",
                "type": "message",
                "role": "assistant",
                "model": "m",
                "content": [
                    {"type": "thinking", "thinking": "", "signature": ""},
                    {"type": "future_block", "secret": "SECRET_BLOCK"}
                ],
                "stop_reason": "end_turn"
            }),
            "content[].type",
        ),
        (
            "gemini",
            json!({
                "candidates": [{
                    "content": {"role": "model", "parts": [
                        {"text": ""},
                        {"futurePart": {"secret": "SECRET_PART"}}
                    ]},
                    "finishReason": "STOP"
                }],
                "modelVersion": "m"
            }),
            "candidates[].content.parts[]",
        ),
    ];
    for (source, body, path) in cases {
        let error = decode_response_events_tolerant(protocol(source), body.to_string().as_bytes())
            .expect_err("an empty placeholder must not hide a skipped variant");
        assert_eq!(error.issue, ResponseEventIssue::Unsupported, "{source}");
        assert!(
            error.detail().contains("no usable content"),
            "{source}: {error}"
        );
        assert!(error.detail().contains(path), "{source}: {error}");
        assert!(
            !error.detail().contains("SECRET_"),
            "{source} leaked a source value: {error}"
        );
    }
}

#[test]
fn empty_containers_without_skipped_variants_stay_valid() {
    let cases = [
        (
            "openai-chat",
            chat_body(json!("stop"), chat_message(Value::Null)),
        ),
        (
            "openai-chat",
            chat_body(json!("stop"), chat_message(json!(""))),
        ),
        (
            "openai-chat",
            chat_body(json!("stop"), chat_message(json!([]))),
        ),
        (
            "openai-responses",
            json!({"id": "r", "status": "completed", "output": []}),
        ),
        (
            "anthropic-messages",
            json!({
                "id": "msg", "type": "message", "role": "assistant",
                "model": "m", "content": [], "stop_reason": "end_turn"
            }),
        ),
        (
            "gemini",
            json!({
                "candidates": [{"content": {"role": "model", "parts": []}, "finishReason": "STOP"}],
                "modelVersion": "m"
            }),
        ),
        (
            "ollama",
            json!({"model": "m", "done": true, "done_reason": "stop",
                "message": {"role": "assistant", "content": ""}}),
        ),
    ];
    for (source, body) in cases {
        let events = tolerant_body(source, &body);
        assert!(events.parts.is_empty(), "{source}");
        encode_response_events(Protocol::OpenAiChat, &events)
            .unwrap_or_else(|error| panic!("{source}: {error}"));
    }
}

#[test]
fn empty_placeholders_without_skipped_variants_stay_valid() {
    // A known empty content variant is still the native empty answer. Only a
    // skipped sibling that carries unrepresentable semantics makes the empty
    // placeholder a failure.
    let cases = [
        (
            "openai-responses",
            json!({
                "id": "r", "status": "completed", "model": "m",
                "output": [{
                    "type": "message", "role": "assistant",
                    "content": [{"type": "output_text", "text": ""}]
                }]
            }),
        ),
        (
            "anthropic-messages",
            json!({
                "id": "msg", "type": "message", "role": "assistant",
                "model": "m", "content": [{"type": "text", "text": ""}],
                "stop_reason": "end_turn"
            }),
        ),
        (
            "anthropic-messages",
            json!({
                "id": "msg", "type": "message", "role": "assistant",
                "model": "m",
                "content": [{"type": "thinking", "thinking": "", "signature": ""}],
                "stop_reason": "end_turn"
            }),
        ),
        (
            "gemini",
            json!({
                "candidates": [{
                    "content": {"role": "model", "parts": [{"text": ""}]},
                    "finishReason": "STOP"
                }],
                "modelVersion": "m"
            }),
        ),
    ];
    for (source, body) in cases {
        let events = tolerant_body(source, &body);
        assert!(!events.parts.is_empty(), "{source}");
        assert!(
            events.parts.iter().all(|part| part.text.is_empty()
                && part.signature.is_empty()
                && part.opaque.is_empty()),
            "{source}: {events:?}"
        );
        encode_response_events(Protocol::OpenAiChat, &events)
            .unwrap_or_else(|error| panic!("{source}: {error}"));
    }
}

#[test]
fn unknown_enum_matches_explicit_default() {
    let chat = |reason: Value| {
        let events = tolerant_body(
            "openai-chat",
            &chat_body(reason, chat_message(json!("answer"))),
        );
        serde_json::to_value(encoded("openai-chat", &events)).unwrap()
    };
    assert_eq!(chat(json!("future_finish")), chat(json!("stop")));

    let messages = |reason: Value| {
        let events = tolerant_body(
            "anthropic-messages",
            &json!({
                "id": "msg", "type": "message", "role": "assistant", "model": "m",
                "content": [{"type": "text", "text": "answer"}],
                "stop_reason": reason
            }),
        );
        serde_json::to_value(encoded("openai-chat", &events)).unwrap()
    };
    assert_eq!(
        messages(json!("future_reason")),
        messages(json!("end_turn"))
    );

    let gemini = |reason: Value| {
        let events = tolerant_body(
            "gemini",
            &json!({
                "candidates": [{
                    "content": {"role": "model", "parts": [{"text": "answer"}]},
                    "finishReason": reason
                }],
                "modelVersion": "m"
            }),
        );
        serde_json::to_value(encoded("openai-chat", &events)).unwrap()
    };
    assert_eq!(gemini(json!("FUTURE_REASON")), gemini(json!("STOP")));

    let ollama = |reason: Value| {
        let events = tolerant_body(
            "ollama",
            &json!({
                "model": "m", "done": true, "done_reason": reason,
                "message": {"role": "assistant", "content": "answer"}
            }),
        );
        serde_json::to_value(encoded("openai-chat", &events)).unwrap()
    };
    assert_eq!(ollama(json!("future_reason")), ollama(json!("stop")));

    let responses = |status: Value, details: Value| {
        let events = tolerant_body(
            "openai-responses",
            &json!({
                "id": "r", "model": "m", "status": status,
                "incomplete_details": details,
                "output": [{"type": "message", "role": "assistant",
                    "content": [{"type": "output_text", "text": "answer"}]}]
            }),
        );
        serde_json::to_value(encoded("openai-chat", &events)).unwrap()
    };
    assert_eq!(
        responses(json!("future_status"), Value::Null),
        responses(json!("incomplete"), json!({"reason": "max_output_tokens"})),
        "an unknown status is incomplete, not success"
    );
    assert_eq!(
        responses(json!("incomplete"), json!({"reason": "future_reason"})),
        responses(json!("incomplete"), json!({"reason": "max_output_tokens"}))
    );
}

#[test]
fn responses_unknown_status_defaults_incomplete() {
    let body = |status: Value| {
        json!({
            "id": "r",
            "model": "m",
            "status": status,
            "output": [{
                "type": "message",
                "role": "assistant",
                "content": [{"type": "output_text", "text": "answer"}]
            }]
        })
    };
    for status in [
        json!("in_progress"),
        json!("queued"),
        json!("future_status"),
        Value::Null,
    ] {
        let events = tolerant_body("openai-responses", &body(status.clone()));
        assert_eq!(
            events.facts.finish,
            ResponseFinish::Length,
            "status {status}"
        );
        let chat = encoded("openai-chat", &events);
        assert_eq!(
            chat["choices"][0]["finish_reason"], "length",
            "status {status}"
        );
        let responses = encoded("openai-responses", &events);
        assert_eq!(responses["status"], "incomplete", "status {status}");
    }

    let completed = tolerant_body("openai-responses", &body(json!("completed")));
    assert_eq!(completed.facts.finish, ResponseFinish::Stop);

    let failed = decode_response_events_tolerant(
        Protocol::OpenAiResponses,
        body(json!("failed")).to_string().as_bytes(),
    )
    .expect_err("a failed status remains an upstream failure");
    assert_eq!(failed.issue, ResponseEventIssue::UpstreamFailed);
}

#[test]
fn chat_reasoning_alias_uses_canonical_and_existing_loss() {
    for (message, expected, loss) in [
        (
            json!({"role": "assistant", "reasoning_content": "canonical",
                "reasoning": "alias", "content": "answer"}),
            "canonical",
            1,
        ),
        (
            json!({"role": "assistant", "reasoning_content": null,
                "reasoning": "alias", "content": "answer"}),
            "alias",
            1,
        ),
        (
            json!({"role": "assistant", "reasoning_content": "",
                "reasoning": "alias", "content": "answer"}),
            "",
            0,
        ),
    ] {
        let body = chat_body(json!("stop"), message.clone());
        let events = tolerant_body("openai-chat", &body);
        let thinking: Vec<_> = events
            .parts
            .iter()
            .filter(|part| part.kind == ResponsePartKind::Thinking)
            .collect();
        if expected.is_empty() {
            assert!(thinking.is_empty(), "{message}: {events:?}");
        } else {
            assert_eq!(thinking.len(), 1, "{message}");
            assert_eq!(thinking[0].text, expected, "{message}");
            assert_eq!(thinking[0].origin, Some(Protocol::OpenAiChat), "{message}");
        }
        assert_eq!(
            encoded("openai-chat", &events)["choices"][0]["message"]["content"],
            "answer"
        );

        let messages = encode_response_events_counted(Protocol::AnthropicMessages, &events)
            .expect("Messages omit");
        assert_eq!(
            messages.losses.count(ResponseLoss::ChatReasoningContent),
            loss,
            "{message}"
        );
        let messages: Value = serde_json::from_slice(&messages.body).unwrap();
        assert_eq!(messages["content"][0]["text"], "answer", "{message}");
        assert!(
            !messages.to_string().contains("canonical") && !messages.to_string().contains("alias"),
            "{message}: {messages}"
        );
    }
}

#[test]
fn unknown_variants_skip_individually_across_protocols() {
    let responses = tolerant_body(
        "openai-responses",
        &json!({
            "id": "r", "status": "completed", "model": "m",
            "output": [
                {"type": "future_item", "secret": "SECRET_ITEM"},
                {"type": "message", "role": "assistant",
                    "content": [
                        {"type": "future_part", "secret": "SECRET_PART"},
                        {"type": "output_text", "text": "answer", "future": true}
                    ]},
                {"type": "function_call", "call_id": "call_a", "name": "lookup",
                    "arguments": "{\"q\":1}"}
            ]
        }),
    );
    assert_eq!(responses.parts.len(), 2);
    assert_eq!(responses.parts[0].kind, ResponsePartKind::Text);
    assert_eq!(responses.parts[0].text, "answer");
    assert_eq!(responses.parts[1].kind, ResponsePartKind::ToolCall);
    assert_eq!(responses.parts[1].name, "lookup");

    let responses_role = tolerant_body(
        "openai-responses",
        &json!({
            "id": "r", "status": "completed",
            "output": [
                {"type": "message", "role": "user",
                    "content": [{"type": "output_text", "text": "USER_TEXT"}]},
                {"type": "message", "role": "assistant",
                    "content": [{"type": "output_text", "text": "answer"}]}
            ]
        }),
    );
    assert_eq!(responses_role.parts.len(), 1);
    assert_eq!(responses_role.parts[0].text, "answer");
    assert!(!encoded("openai-chat", &responses_role)
        .to_string()
        .contains("USER_TEXT"));

    let messages = tolerant_body(
        "anthropic-messages",
        &json!({
            "id": "msg", "type": "message", "role": "assistant", "model": "m",
            "content": [
                {"type": "future_block", "secret": "SECRET_BLOCK"},
                {"type": "text", "text": "answer", "future": true},
                {"type": "tool_use", "id": "call_a", "name": "lookup", "input": {"q": 1}}
            ],
            "stop_reason": "end_turn"
        }),
    );
    assert_eq!(messages.parts.len(), 2);
    assert_eq!(messages.parts[0].text, "answer");
    assert_eq!(messages.parts[1].name, "lookup");

    let gemini = tolerant_body(
        "gemini",
        &json!({
            "candidates": [{
                "content": {"role": "model", "parts": [
                    {"futurePart": {"secret": "SECRET_PART"}},
                    {"text": "answer", "future": true},
                    {"functionCall": {"id": "call_a", "name": "lookup", "args": {"q": 1}}}
                ]},
                "finishReason": "STOP"
            }],
            "modelVersion": "m"
        }),
    );
    assert_eq!(gemini.parts.len(), 2);
    assert_eq!(gemini.parts[0].text, "answer");
    assert_eq!(gemini.parts[1].name, "lookup");

    let ollama = tolerant_body(
        "ollama",
        &json!({
            "model": "m", "done": true, "done_reason": "stop",
            "message": {"role": "assistant", "content": "answer", "tool_calls": [
                {"id": "call_unknown", "type": "future_tool",
                    "function": {"name": "avoid", "arguments": {}}},
                {"id": "call_known", "type": "function",
                    "function": {"name": "lookup", "arguments": {"q": 1}}}
            ]}
        }),
    );
    assert_eq!(ollama.parts.len(), 2);
    assert_eq!(ollama.parts[0].text, "answer");
    assert_eq!(ollama.parts[1].name, "lookup");
    let ollama_wire = encoded("openai-chat", &ollama).to_string();
    assert!(!ollama_wire.contains("avoid"));
}

#[test]
fn unknown_role_variants_skip_without_using_their_content() {
    for (source, body) in [
        (
            "openai-chat",
            chat_body(
                json!("stop"),
                json!({"role": "user", "content": "USER_TEXT"}),
            ),
        ),
        (
            "anthropic-messages",
            json!({
                "id": "msg", "type": "message", "role": "user", "model": "m",
                "content": [{"type": "text", "text": "USER_TEXT"}],
                "stop_reason": "end_turn"
            }),
        ),
        (
            "gemini",
            json!({
                "candidates": [{
                    "content": {"role": "user", "parts": [{"text": "USER_TEXT"}]},
                    "finishReason": "STOP"
                }]
            }),
        ),
        (
            "ollama",
            json!({"model": "m", "done": true, "done_reason": "stop",
                "message": {"role": "user", "content": "USER_TEXT"}}),
        ),
    ] {
        let error = tolerant_error(source, &body.to_string());
        assert_eq!(error.issue, ResponseEventIssue::Unsupported, "{source}");
        assert!(error.detail().contains("role"), "{source}: {error}");
        assert!(!error.detail().contains("USER_TEXT"), "{source}: {error}");
    }

    // A null or empty role is an omitted member and keeps the content.
    let events = tolerant_body(
        "openai-chat",
        &chat_body(json!("stop"), json!({"role": null, "content": "answer"})),
    );
    assert_eq!(events.parts[0].text, "answer");
    let events = tolerant_body(
        "openai-chat",
        &chat_body(json!("stop"), json!({"role": "", "content": "answer"})),
    );
    assert_eq!(events.parts[0].text, "answer");
}

#[test]
fn tolerant_null_members_are_omitted() {
    let chat = tolerant_body(
        "openai-chat",
        &chat_body(
            Value::Null,
            json!({
                "role": null,
                "content": null,
                "reasoning_content": null,
                "reasoning": null,
                "refusal": null,
                "function_call": null,
                "tool_calls": null,
                "annotations": null
            }),
        ),
    );
    assert!(chat.parts.is_empty());
    assert_eq!(chat.facts.finish, ResponseFinish::Stop);

    let responses = tolerant_body(
        "openai-responses",
        &json!({
            "id": null, "status": "completed", "model": null,
            "output": [
                {"type": "message", "role": "assistant",
                    "content": [{"type": "output_text", "text": "answer"}]},
                {"type": "function_call", "id": null, "call_id": null,
                    "name": null, "namespace": null, "arguments": null,
                    "async": null, "caller": null, "status": null}
            ]
        }),
    );
    assert_eq!(responses.parts.len(), 1, "a null name is not a usable tool");
    assert_eq!(responses.parts[0].kind, ResponsePartKind::Text);
    assert_eq!(responses.parts[0].text, "answer");

    let messages = tolerant_body(
        "anthropic-messages",
        &json!({
            "id": null, "type": "message", "role": null, "model": "m",
            "content": [
                {"type": "tool_use", "id": null, "name": "lookup", "input": null},
                {"type": "thinking", "thinking": null, "signature": null},
                {"type": "text", "text": null}
            ],
            "stop_reason": "tool_use", "stop_sequence": null
        }),
    );
    assert_eq!(messages.parts.len(), 2);
    assert_eq!(messages.parts[0].kind, ResponsePartKind::ToolCall);
    assert_eq!(messages.parts[0].arguments.object_json().unwrap(), "{}");
    assert_eq!(messages.parts[1].kind, ResponsePartKind::Thinking);
    assert_eq!(messages.parts[1].text, "");

    let gemini = tolerant_body(
        "gemini",
        &json!({
            "candidates": [{
                "content": {"role": null, "parts": [
                    {"functionCall": {"id": null, "name": "lookup", "args": null}},
                    {"text": null},
                    {"thoughtSignature": null}
                ]},
                "finishReason": null
            }],
            "modelVersion": null
        }),
    );
    assert_eq!(gemini.parts.len(), 1);
    assert_eq!(gemini.parts[0].name, "lookup");
    assert_eq!(gemini.parts[0].arguments.object_json().unwrap(), "{}");

    let ollama = tolerant_body(
        "ollama",
        &json!({
            "model": "m", "done": true, "done_reason": null,
            "message": {"role": null, "content": null, "thinking": null,
                "tool_calls": [
                    {"id": null, "type": null,
                     "function": {"name": "lookup", "arguments": null}}
                ]}
        }),
    );
    assert_eq!(ollama.parts.len(), 1);
    assert_eq!(ollama.parts[0].kind, ResponsePartKind::ToolCall);
    assert_eq!(ollama.parts[0].arguments.object_json().unwrap(), "{}");
}

struct SeededFields {
    state: u64,
    sentinel: String,
    keys: Vec<String>,
}

impl SeededFields {
    fn new(seed: u64) -> Self {
        Self {
            state: seed,
            sentinel: format!("SEEDED_SENTINEL_{seed}"),
            keys: Vec::new(),
        }
    }

    fn next_key(&mut self) -> String {
        self.state = self
            .state
            .wrapping_mul(6_364_136_223_846_793_005)
            .wrapping_add(1_442_695_040_888_963_407);
        let key = format!("future_{:016x}", self.state);
        self.keys.push(key.clone());
        key
    }

    fn add(&mut self, value: &mut Value) {
        match value {
            Value::Object(object) => {
                let keys: Vec<String> = object.keys().cloned().collect();
                for key in keys {
                    if let Some(child) = object.get_mut(&key) {
                        self.add(child);
                    }
                }
                let key = self.next_key();
                object.insert(
                    key,
                    json!({
                        "unknown": self.sentinel,
                        "number": 9007199254740993u64,
                        "nested": {"value": self.sentinel}
                    }),
                );
            }
            Value::Array(items) => {
                for item in items {
                    self.add(item);
                }
            }
            _ => {}
        }
    }
}

fn seeded_body(source: &str, seed: u64) -> (Value, SeededFields, &'static str) {
    let opaque = r#"{"z":1,   "n":9007199254740993, "future":{"nested":true}}"#;
    let mut body = match source {
        "openai-chat" => json!({
            "id": "chat_seed", "object": "chat.completion", "model": "m",
            "choices": [{
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": [{"type": "text", "text": "answer"}],
                    "reasoning_content": "plan",
                    "tool_calls": [{
                        "id": "call_a", "type": "function",
                        "function": {"name": "lookup", "arguments": opaque}
                    }]
                },
                "finish_reason": "future_finish"
            }],
            "usage": {"prompt_tokens": 3, "completion_tokens": 2,
                "prompt_tokens_details": {"cached_tokens": 1}}
        }),
        "openai-responses" => json!({
            "id": "resp_seed", "object": "response", "status": "future_status",
            "model": "m",
            "incomplete_details": {"reason": "future_reason"},
            "output": [
                {"type": "reasoning", "id": "rs_1",
                    "summary": [{"type": "summary_text", "text": "plan"}]},
                {"type": "message", "role": "assistant",
                    "content": [{"type": "output_text", "text": "answer"}]},
                {"type": "function_call", "call_id": "call_a", "name": "lookup",
                    "arguments": opaque}
            ],
            "usage": {"input_tokens": 3, "output_tokens": 2}
        }),
        "anthropic-messages" => json!({
            "id": "msg_seed", "type": "message", "role": "assistant", "model": "m",
            "content": [
                {"type": "thinking", "thinking": "plan"},
                {"type": "text", "text": "answer"},
                {"type": "tool_use", "id": "call_a", "name": "lookup",
                    "input": {"z": 1, "n": 9007199254740993u64, "future": {"nested": true}}}
            ],
            "stop_reason": "future_reason",
            "usage": {"input_tokens": 3, "output_tokens": 2}
        }),
        "gemini" => json!({
            "candidates": [{
                "content": {"role": "model", "parts": [
                    {"text": "plan", "thought": true},
                    {"text": "answer"},
                    {"functionCall": {"id": "call_a", "name": "lookup",
                        "args": {"z": 1, "n": 9007199254740993u64, "future": {"nested": true}}}}
                ]},
                "finishReason": "FUTURE_REASON"
            }],
            "modelVersion": "m",
            "usageMetadata": {"promptTokenCount": 3, "candidatesTokenCount": 2}
        }),
        "ollama" => json!({
            "model": "m", "done": true, "done_reason": "future_reason",
            "message": {"role": "assistant", "content": "answer", "thinking": "plan",
                "tool_calls": [{
                    "id": "call_a", "type": "function",
                    "function": {"name": "lookup", "arguments": {"z": 1, "n": 9007199254740993u64, "future": {"nested": true}}}
                }]
            },
            "prompt_eval_count": 3, "eval_count": 2
        }),
        other => panic!("unhandled source {other}"),
    };
    let mut fields = SeededFields::new(seed);
    fields.add(&mut body);
    let expected_args = opaque;
    (body, fields, expected_args)
}

#[test]
fn seeded_future_fields_at_every_level_are_ignored_and_args_stay_opaque() {
    for source in [
        "openai-chat",
        "openai-responses",
        "anthropic-messages",
        "gemini",
        "ollama",
    ] {
        let (body, fields, _) = seeded_body(source, 0x5eed);
        let text = body.to_string();
        for key in &fields.keys {
            assert!(text.contains(key), "{source} did not seed {key}");
        }
        let events = tolerant(source, &text);
        assert!(
            events
                .parts
                .iter()
                .any(|part| part.kind == ResponsePartKind::Text && part.text == "answer"),
            "{source}: {events:?}"
        );
        let tool = events
            .parts
            .iter()
            .find(|part| part.kind == ResponsePartKind::ToolCall)
            .unwrap_or_else(|| panic!("{source}: missing tool"));
        assert_eq!(tool.name, "lookup", "{source}");
        assert!(
            tool.arguments
                .text
                .as_deref()
                .or(tool.arguments.json.as_deref())
                .is_some_and(|args| args.contains("9007199254740993")),
            "{source}: arguments were not kept opaque: {events:?}"
        );
        assert!(
            !events
                .parts
                .iter()
                .any(|part| part.text.contains(&fields.sentinel)
                    || part.name.contains(&fields.sentinel)),
            "{source}: a seeded value became part content"
        );
    }
}

#[test]
fn tolerant_guards_and_same_wire_strictness_stay() {
    assert_eq!(
        decode_response_events_tolerant(Protocol::OpenAiChat, br#"{"choices":"#)
            .unwrap_err()
            .issue,
        ResponseEventIssue::Malformed
    );
    assert_eq!(
        decode_response_events_tolerant(Protocol::OpenAiChat, br#"{"choices":[],"choices":[]}"#)
            .unwrap_err()
            .issue,
        ResponseEventIssue::DuplicateKey
    );
    assert_eq!(
        decode_response_events_tolerant(
            Protocol::OpenAiChat,
            br#"{"error":{"message":"private"},"choices":[]}"#
        )
        .unwrap_err()
        .issue,
        ResponseEventIssue::UpstreamFailed
    );

    let invalid_usage = tolerant(
        "openai-chat",
        &chat_body(json!("stop"), chat_message(json!("answer"))).to_string(),
    );
    assert!(!invalid_usage.facts.usage.invalid);

    let invalid_usage = tolerant_body(
        "openai-chat",
        &json!({
            "model": "m",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "answer"},
                "finish_reason": "stop"}],
            "usage": {"prompt_tokens": -1, "completion_tokens": 1}
        }),
    );
    assert!(invalid_usage.facts.usage.invalid);

    // Same-wire conversion keeps the native strict finish vocabulary.
    let messages = json!({
        "id": "msg_x", "type": "message", "role": "assistant", "model": "m",
        "content": [{"type": "text", "text": "partial"}],
        "stop_reason": "sparkle"
    });
    assert!(translate_response(
        Protocol::AnthropicMessages,
        Protocol::AnthropicMessages,
        &messages
    )
    .is_err());
    assert!(
        translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &messages).is_ok(),
        "the same body is tolerated across protocols"
    );

    // Cross-wire output keeps the genuine upstream failure even with tolerance.
    let error = translate_response(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        &json!({
            "choices": [{"index": 0, "message": {"content": "x"}, "finish_reason": "stop"}],
            "error": {"message": "PRIVATE"}
        }),
    )
    .expect_err("upstream error must not become success");
    assert!(!error.detail().contains("PRIVATE"));
}

#[test]
fn skipped_variants_still_consume_the_part_bound() {
    let limit = sluice_protocol::response_events::RESPONSE_EVENT_MAX_PARTS;
    let body = |skipped: usize| {
        let mut content = vec![json!({"type": "future_part"}); skipped];
        content.push(json!({"type": "text", "text": "answer"}));
        chat_body(
            json!("stop"),
            json!({"role": "assistant", "content": content}),
        )
    };
    let events = tolerant_body("openai-chat", &body(limit - 1));
    assert_eq!(events.parts.len(), 1);
    assert_eq!(events.parts[0].text, "answer");
    assert_eq!(
        decode_response_events_tolerant(Protocol::OpenAiChat, body(limit).to_string().as_bytes())
            .unwrap_err()
            .issue,
        ResponseEventIssue::TooLarge
    );
}

#[test]
fn cross_wire_counts_the_plain_reasoning_loss_but_same_wire_keeps_it() {
    let body = chat_body(
        json!("stop"),
        json!({"role": "assistant", "reasoning": "alias", "content": "answer"}),
    );
    let translated =
        translate_response_counted(Protocol::OpenAiChat, Protocol::AnthropicMessages, &body)
            .expect("alias omission");
    assert_eq!(
        translated.losses.count(ResponseLoss::ChatReasoningContent),
        1
    );
    assert!(!translated.body.to_string().contains("alias"));
    assert_eq!(translated.body["content"][0]["text"], "answer");

    let same = translate_response(Protocol::OpenAiChat, Protocol::OpenAiChat, &body)
        .expect("same-wire Chat");
    assert_eq!(same["choices"][0]["message"]["reasoning_content"], "alias");
    assert_eq!(same["choices"][0]["message"]["content"], "answer");
}
