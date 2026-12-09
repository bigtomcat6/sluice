// SPDX-License-Identifier: Apache-2.0
//! CX1: Responses custom tools through the Chat function lane.
//!
//! Every body is synthetic: model `wire`, made-up names and plain text. The
//! tests cover top-level, `additional_tools` and namespace custom declarations,
//! a full custom call/output/next-turn replay, mixed function/custom calls, and
//! malformed custom input. Streaming assertions check that text and reasoning
//! still emit on each source frame while custom input is decoded only when its
//! call completes.

use serde_json::{json, Value};
use sluice_protocol::adapter::AdapterConversion;
use sluice_protocol::cross_request::{
    convert_request, ConvertedRequest, RequestConversionError, RequestOptions,
};
use sluice_protocol::cross_response::translate_response_with_tool_names;
use sluice_protocol::cross_stream::{ParsedFrame, StreamTranslator};
use sluice_protocol::snapshot::{RequestSnapshot, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::tool_names::ToolNameMap;
use sluice_protocol::Protocol;

const MODEL: &str = "wire";
const HARD_CAP: usize = 1 << 20;

fn convert(source: Protocol, target: Protocol, body: &str) -> ConvertedRequest {
    let (snapshot, _, stream) =
        RequestSnapshot::parse_selected(body.as_bytes(), source, SELECTED_REQUEST_MAX_BYTES)
            .unwrap_or_else(|error| panic!("synthetic fixture did not parse: {error}"));
    let options = RequestOptions {
        model: MODEL,
        stream,
        body_stream: stream,
        default_max_tokens: Some(64),
        max_tokens_override: None,
        intent: None,
        allow_max_effort: false,
        strict: true,
        chat_reasoning_field: "",
        output_limit: None,
        hard_cap: HARD_CAP,
        carry: &[],
    };
    convert_request(source, target, &snapshot, &options)
        .unwrap_or_else(|failure| panic!("synthetic conversion failed: {:?}", failure.error))
}

fn conversion_error(source: Protocol, target: Protocol, body: &str) -> RequestConversionError {
    let (snapshot, _, stream) =
        RequestSnapshot::parse_selected(body.as_bytes(), source, SELECTED_REQUEST_MAX_BYTES)
            .unwrap_or_else(|error| panic!("synthetic fixture did not parse: {error}"));
    let options = RequestOptions {
        model: MODEL,
        stream,
        body_stream: stream,
        default_max_tokens: Some(64),
        max_tokens_override: None,
        intent: None,
        allow_max_effort: false,
        strict: true,
        chat_reasoning_field: "",
        output_limit: None,
        hard_cap: HARD_CAP,
        carry: &[],
    };
    convert_request(source, target, &snapshot, &options)
        .expect_err("conversion was expected to fail")
        .error
}

fn value_of(converted: &ConvertedRequest) -> Value {
    serde_json::from_slice(&converted.body).expect("converted body is JSON")
}

fn function_tool(value: &Value) -> &Value {
    &value["tools"][0]["function"]
}

#[test]
fn custom_declarations_become_chat_functions_with_the_fixed_schema() {
    let top_level = r#"{"model":"wire","input":"Synthetic question.","tools":[{"type":"custom","name":"synthetic_custom","description":"Synthetic custom tool.","format":{"type":"text"}}]}"#;
    let converted = convert(Protocol::OpenAiResponses, Protocol::OpenAiChat, top_level);
    let value = value_of(&converted);
    assert_eq!(value["tools"][0]["type"], "function");
    let function = function_tool(&value);
    assert_eq!(function["name"], "synthetic_custom");
    assert_eq!(function["description"], "Synthetic custom tool.");
    assert_eq!(
        function["parameters"],
        json!({
            "type": "object",
            "properties": {"input": {"type": "string"}},
            "required": ["input"],
        })
    );
    assert!(function.get("format").is_none());
    assert!(converted.losses.hint_field);
    assert_eq!(converted.losses.counts().hint_field, 1);
    assert_eq!(converted.tool_names.len(), 1);
    assert_eq!(
        converted.tool_names.restore_custom("synthetic_custom"),
        Some(("", "synthetic_custom"))
    );

    let additional = r#"{"model":"wire","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"synthetic_late","description":"Late custom tool.","format":{"type":"grammar","syntax":"lark","definition":"start: /[a-z]+/"}}]},{"role":"user","content":"Synthetic question."}]}"#;
    let converted = convert(Protocol::OpenAiResponses, Protocol::OpenAiChat, additional);
    let value = value_of(&converted);
    let function = function_tool(&value);
    assert_eq!(function["name"], "synthetic_late");
    assert_eq!(function["description"], "Late custom tool.");
    assert_eq!(converted.losses.counts().hint_field, 1);
    assert_eq!(converted.losses.counts().additional_tools, 0);

    let namespace = r#"{"model":"wire","input":"Synthetic question.","tools":[{"type":"namespace","name":"synthetic_namespace","tools":[{"type":"custom","name":"synthetic_child","description":"Namespaced custom child.","format":{"type":"text"}}]}]}"#;
    let converted = convert(Protocol::OpenAiResponses, Protocol::OpenAiChat, namespace);
    let value = value_of(&converted);
    let function = function_tool(&value);
    assert_eq!(function["name"], "synthetic_namespace__synthetic_child");
    assert_eq!(function["description"], "Namespaced custom child.");
    assert_eq!(
        converted
            .tool_names
            .restore_custom("synthetic_namespace__synthetic_child"),
        Some(("synthetic_namespace", "synthetic_child"))
    );
    assert_eq!(converted.losses.counts().hint_field, 1);

    // Only Chat has the agreed custom-function lane. Messages keeps refusing
    // the source rather than presenting the wrapper input as an ordinary tool.
    assert!(matches!(
        conversion_error(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            top_level
        ),
        RequestConversionError::UnsupportedFeature { .. }
    ));
}

#[test]
fn custom_call_output_and_next_turn_use_the_chat_function_envelope() {
    let body = r#"{"model":"wire","input":[
        {"role":"user","content":"Synthetic question."},
        {"type":"custom_tool_call","call_id":"call_custom","name":"synthetic_custom","input":"line one\n\"quoted\" text"},
        {"type":"custom_tool_call_output","call_id":"call_custom","output":"tool result"},
        {"role":"user","content":"Synthetic follow-up."}
    ],"tools":[{"type":"custom","name":"synthetic_custom","description":"Synthetic custom tool.","format":{"type":"text"}}]}"#;
    let converted = convert(Protocol::OpenAiResponses, Protocol::OpenAiChat, body);
    let value = value_of(&converted);
    let messages = value["messages"].as_array().expect("messages");
    assert_eq!(messages[0]["role"], "user");
    assert_eq!(messages[1]["role"], "assistant");
    let call = &messages[1]["tool_calls"][0];
    assert_eq!(call["type"], "function");
    assert_eq!(call["function"]["name"], "synthetic_custom");
    assert_eq!(
        call["function"]["arguments"],
        "{\"input\":\"line one\\n\\\"quoted\\\" text\"}"
    );
    assert_eq!(messages[2]["role"], "tool");
    assert_eq!(messages[2]["tool_call_id"], "call_custom");
    assert_eq!(messages[2]["content"], "tool result");
    assert_eq!(messages[3]["role"], "user");
    assert_eq!(messages[3]["content"], "Synthetic follow-up.");
    assert_eq!(converted.losses.counts().hint_field, 1);

    // The namespace custom replay uses the reversible flat alias.
    let namespaced = r#"{"model":"wire","input":[
        {"type":"custom_tool_call","call_id":"call_custom","namespace":"synthetic_namespace","name":"child","input":"free form"},
        {"type":"custom_tool_call_output","call_id":"call_custom","output":"ok"}
    ],"tools":[{"type":"namespace","name":"synthetic_namespace","tools":[{"type":"custom","name":"child","description":"Synthetic child."}]}]}"#;
    let converted = convert(Protocol::OpenAiResponses, Protocol::OpenAiChat, namespaced);
    let value = value_of(&converted);
    assert_eq!(
        value["messages"][0]["tool_calls"][0]["function"]["name"],
        "synthetic_namespace__child"
    );
    assert_eq!(value["messages"][1]["role"], "tool");
}

#[test]
fn custom_result_cannot_replay_an_ordinary_call_to_messages() {
    let body = r#"{"model":"wire","input":[{"role":"user","content":"q"},
        {"type":"function_call","call_id":"call_1","name":"tool_1","arguments":"{}"},
        {"type":"custom_tool_call_output","call_id":"call_1","output":"x"}]}"#;
    assert!(matches!(
        conversion_error(Protocol::OpenAiResponses, Protocol::AnthropicMessages, body),
        RequestConversionError::UnsupportedFeature { .. }
    ));
}

#[test]
fn chat_custom_tool_call_becomes_a_responses_custom_item_while_functions_stay() {
    let body = json!({
        "id": "chatcmpl_synthetic",
        "object": "chat.completion",
        "created": 1,
        "model": MODEL,
        "choices": [{
            "index": 0,
            "message": {
                "role": "assistant",
                "content": null,
                "tool_calls": [
                    {
                        "id": "call_custom",
                        "type": "function",
                        "function": {
                            "name": "synthetic_namespace__child",
                            "arguments": "{\"input\":\"line one\\n\\\"quoted\\\" text\"}"
                        }
                    },
                    {
                        "id": "call_function",
                        "type": "function",
                        "function": {
                            "name": "synthetic_namespace__lookup",
                            "arguments": "{\"id\":\"r1\"}"
                        }
                    }
                ]
            },
            "finish_reason": "tool_calls"
        }]
    });
    let mut names = ToolNameMap::default();
    assert!(names.insert_custom(
        "synthetic_namespace__child".into(),
        "synthetic_namespace".into(),
        "child".into()
    ));
    assert!(names.insert(
        "synthetic_namespace__lookup".into(),
        "synthetic_namespace".into(),
        "lookup".into()
    ));
    let translated = translate_response_with_tool_names(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        &body,
        &names,
    )
    .expect("synthetic custom response converts");
    let output = translated["output"].as_array().expect("output");
    assert_eq!(output.len(), 2);
    assert_eq!(output[0]["type"], "custom_tool_call");
    assert_eq!(output[0]["name"], "child");
    assert_eq!(output[0]["namespace"], "synthetic_namespace");
    assert_eq!(output[0]["call_id"], "call_custom");
    assert_eq!(output[0]["input"], "line one\n\"quoted\" text");
    assert!(output[0].get("arguments").is_none());
    assert_eq!(output[1]["type"], "function_call");
    assert_eq!(output[1]["name"], "lookup");
    assert_eq!(output[1]["namespace"], "synthetic_namespace");
    assert_eq!(output[1]["arguments"], "{\"id\":\"r1\"}");
}

#[test]
fn malformed_custom_arguments_fail_like_an_ordinary_tool_argument() {
    for arguments in ["not json", "{}", "{\"input\":1}", "{\"other\":\"x\"}"] {
        let body = json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion",
            "created": 1,
            "model": MODEL,
            "choices": [{
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": null,
                    "tool_calls": [{
                        "id": "call_custom",
                        "type": "function",
                        "function": {"name": "synthetic_custom", "arguments": arguments}
                    }]
                },
                "finish_reason": "tool_calls"
            }]
        });
        let mut names = ToolNameMap::default();
        assert!(names.insert_custom(
            "synthetic_custom".into(),
            String::new(),
            "synthetic_custom".into()
        ));
        let error = translate_response_with_tool_names(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &body,
            &names,
        )
        .expect_err("malformed custom input must fail");
        assert_eq!(error.conversion(), AdapterConversion::Invalid);
    }
}

fn encoded_step(translator: &mut StreamTranslator, value: &Value) -> Vec<String> {
    let mut frames: Vec<String> = translator
        .push(ParsedFrame::Json { event: None, value })
        .expect("synthetic frame converts")
        .into_frames()
        .map(|frame| String::from_utf8(frame.to_vec()).expect("UTF-8 frame"))
        .collect();
    while let Some(step) = translator.drain().expect("drain converts") {
        frames.extend(
            step.into_frames()
                .map(|frame| String::from_utf8(frame.to_vec()).expect("UTF-8 frame")),
        );
    }
    frames
}

fn encoded_done(translator: &mut StreamTranslator) -> Vec<String> {
    let mut frames: Vec<String> = translator
        .push(ParsedFrame::Done)
        .expect("synthetic [DONE] converts")
        .into_frames()
        .map(|frame| String::from_utf8(frame.to_vec()).expect("UTF-8 frame"))
        .collect();
    while let Some(step) = translator.drain().expect("drain converts") {
        frames.extend(
            step.into_frames()
                .map(|frame| String::from_utf8(frame.to_vec()).expect("UTF-8 frame")),
        );
    }
    frames
}

#[test]
fn streaming_text_and_reasoning_emit_per_frame_while_custom_input_closes_on_completion() {
    let mut names = ToolNameMap::default();
    assert!(names.insert_custom(
        "synthetic_custom".into(),
        String::new(),
        "synthetic_custom".into()
    ));
    let mut translator = StreamTranslator::new_with_tool_names(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        MODEL,
        "resp_synthetic",
        names,
    );

    let text = encoded_step(
        &mut translator,
        &json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": MODEL,
            "choices": [{"index": 0, "delta": {"content": "first text"}, "finish_reason": null}]
        }),
    );
    assert!(
        text.iter()
            .any(|frame| frame.contains("response.output_text.delta")
                && frame.contains("first text")),
        "text delta was not emitted on its own frame: {text:?}"
    );

    let reasoning = encoded_step(
        &mut translator,
        &json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": MODEL,
            "choices": [{"index": 0, "delta": {"reasoning_content": "first reasoning"}, "finish_reason": null}]
        }),
    );
    assert!(
        reasoning.iter().any(
            |frame| frame.contains("response.reasoning_summary_text.delta")
                && frame.contains("first reasoning")
        ),
        "reasoning delta was not emitted on its own frame: {reasoning:?}"
    );

    let tool = encoded_step(
        &mut translator,
        &json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": MODEL,
            "choices": [{"index": 0, "delta": {"tool_calls": [{
                "index": 0,
                "id": "call_custom",
                "type": "function",
                "function": {
                    "name": "synthetic_custom",
                    "arguments": "{\"input\":\"free form\"}"
                }
            }]}, "finish_reason": null}]
        }),
    );
    let finish = encoded_step(
        &mut translator,
        &json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": MODEL,
            "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}]
        }),
    );
    let done = encoded_done(&mut translator);
    let joined = format!("{}{}{}", tool.join(""), finish.join(""), done.join(""));
    assert!(joined.contains("\"type\":\"custom_tool_call\""));
    assert!(!joined.contains("function_call_arguments"));
    assert!(joined.contains("response.custom_tool_call_input.delta"));
    assert!(joined.contains("response.custom_tool_call_input.done"));
    assert!(joined.contains("\"input\":\"free form\""));
}

#[test]
fn streaming_custom_wrapper_survives_interleaved_text_and_reasoning() {
    let mut names = ToolNameMap::default();
    assert!(names.insert_custom(
        "synthetic_custom".into(),
        String::new(),
        "synthetic_custom".into()
    ));
    let mut translator = StreamTranslator::new_with_tool_names(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        MODEL,
        "resp_synthetic",
        names,
    );

    let tool = encoded_step(
        &mut translator,
        &json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": MODEL,
            "choices": [{"index": 0, "delta": {"tool_calls": [{
                "index": 0,
                "id": "call_custom",
                "type": "function",
                "function": {"name": "synthetic_custom", "arguments": "{\"input\":\"free "}
            }]}, "finish_reason": null}]
        }),
    );
    let text = encoded_step(
        &mut translator,
        &json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": MODEL,
            "choices": [{"index": 0, "delta": {"content": "interleaved text"}, "finish_reason": null}]
        }),
    );
    assert!(
        text.iter()
            .any(|frame| frame.contains("response.output_text.delta")
                && frame.contains("interleaved text")),
        "text after a custom tool start did not emit on its frame: {text:?}"
    );
    let reasoning = encoded_step(
        &mut translator,
        &json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": MODEL,
            "choices": [{"index": 0, "delta": {"reasoning_content": "interleaved reasoning"}, "finish_reason": null}]
        }),
    );
    assert!(
        reasoning.iter().any(
            |frame| frame.contains("response.reasoning_summary_text.delta")
                && frame.contains("interleaved reasoning")
        ),
        "reasoning after a custom tool start did not emit on its frame: {reasoning:?}"
    );
    let tail = encoded_step(
        &mut translator,
        &json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": MODEL,
            "choices": [{"index": 0, "delta": {"tool_calls": [{
                "index": 0,
                "function": {"arguments": "form\"}"}
            }]}, "finish_reason": null}]
        }),
    );
    let finish = encoded_step(
        &mut translator,
        &json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": MODEL,
            "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}]
        }),
    );
    let done = encoded_done(&mut translator);
    let joined = format!(
        "{}{}{}{}{}",
        tool.join(""),
        text.join(""),
        reasoning.join(""),
        tail.join(""),
        finish.join("") + &done.join("")
    );
    assert!(joined.contains("\"type\":\"custom_tool_call\""));
    assert!(joined.contains("\"input\":\"free form\""));
    assert!(!joined.contains("function_call_arguments"));
}
