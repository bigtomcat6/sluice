// SPDX-License-Identifier: Apache-2.0

#[allow(dead_code)]
#[path = "support/alloc.rs"]
mod alloc;
#[allow(dead_code)]
#[path = "support/fixture.rs"]
mod fixture;

use alloc::measure;
use serde_json::value::RawValue;
use serde_json::Value;
use sluice_protocol::cross_request::{
    convert_request, decode_request, encode_request_value, RequestConversionError, RequestOptions,
};
use sluice_protocol::snapshot::{BodyOverrides, RequestSnapshot, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::Protocol;

#[global_allocator]
static ALLOC: alloc::CountingAlloc = alloc::CountingAlloc;

const MODEL: &str = "wire";

fn options<'a>(stream: bool, hard_cap: usize) -> RequestOptions<'a> {
    RequestOptions {
        model: MODEL,
        stream,
        body_stream: stream,
        default_max_tokens: Some(4096),
        max_tokens_override: None,
        intent: None,
        allow_max_effort: false,
        strict: true,
        chat_reasoning_field: "",
        output_limit: None,
        hard_cap,
        carry: &[],
    }
}

fn fixture_conversion(from: Protocol, to: Protocol) -> Result<Vec<u8>, String> {
    let body = fixture::source_body(from);
    let (snapshot, _, stream) =
        RequestSnapshot::parse_selected(body, from, SELECTED_REQUEST_MAX_BYTES)
            .map_err(|error| format!("parse: {error}"))?;
    let mut options = options(stream, SELECTED_REQUEST_MAX_BYTES);
    options.model = fixture::MODEL;
    convert_request(from, to, &snapshot, &options)
        .map(|converted| converted.body)
        .map_err(|failure| format!("convert: {:?}", failure.error))
}

fn convert_body(
    source: Protocol,
    target: Protocol,
    body: &[u8],
) -> Result<Vec<u8>, RequestConversionError> {
    let (snapshot, _, stream) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES)
            .map_err(|_| RequestConversionError::InvalidBody)?;
    let options = options(stream, SELECTED_REQUEST_MAX_BYTES);
    convert_request(source, target, &snapshot, &options)
        .map(|converted| converted.body)
        .map_err(|failure| failure.error)
}

fn convert(
    source: Protocol,
    target: Protocol,
    body: &[u8],
) -> Result<Value, RequestConversionError> {
    let (snapshot, _, stream) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES)
            .map_err(|_| RequestConversionError::InvalidBody)?;
    let options = options(stream, SELECTED_REQUEST_MAX_BYTES);
    convert_request(source, target, &snapshot, &options)
        .map(|converted| serde_json::from_slice(&converted.body).expect("JSON"))
        .map_err(|failure| failure.error)
}

fn convert_at_cap(
    source: Protocol,
    target: Protocol,
    body: &[u8],
    hard_cap: usize,
) -> Result<Vec<u8>, RequestConversionError> {
    let (snapshot, _, stream) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES)
            .map_err(|_| RequestConversionError::InvalidBody)?;
    let options = options(stream, hard_cap);
    convert_request(source, target, &snapshot, &options)
        .map(|converted| converted.body)
        .map_err(|failure| failure.error)
}

/// The conformance path is the reference shape: decode into the owned IR and
/// encode it with the value encoder. Both direct writers and the borrowed path
/// are required to stay equivalent to it.
fn reference(
    source: Protocol,
    target: Protocol,
    body: &[u8],
) -> Result<Value, RequestConversionError> {
    reference_model(source, target, body, MODEL)
}

fn reference_model(
    source: Protocol,
    target: Protocol,
    body: &[u8],
    model: &str,
) -> Result<Value, RequestConversionError> {
    let (snapshot, _, stream) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES)
            .map_err(|_| RequestConversionError::InvalidBody)?;
    let mut ir = decode_request(source, &snapshot, stream)
        .map_err(|_| RequestConversionError::InvalidBody)?;
    // convert_request installs the frozen intent; this harness leaves it None.
    ir.reasoning = None;
    let value = encode_request_value(target, &ir, model, &BodyOverrides::default())
        .map_err(|_| RequestConversionError::InvalidBody)?;
    Ok(serde_json::to_value(value).expect("JSON"))
}

fn assert_equivalent(source: Protocol, target: Protocol, body: &str) {
    let actual = convert(source, target, body.as_bytes()).unwrap_or_else(|error| {
        panic!(
            "{}->{} conversion failed for {body}: {error:?}",
            source.as_str(),
            target.as_str()
        )
    });
    let expected = reference(source, target, body.as_bytes()).unwrap_or_else(|error| {
        panic!(
            "{}->{} reference failed for {body}: {error:?}",
            source.as_str(),
            target.as_str()
        )
    });
    assert_eq!(
        actual,
        expected,
        "{}->{} output drifted for {body}",
        source.as_str(),
        target.as_str()
    );
}

fn raw_at<'a>(body: &'a str, path: &[&str]) -> &'a str {
    let mut raw = body;
    for member in path {
        raw = if raw.trim_start().starts_with('[') {
            serde_json::from_str::<Vec<&RawValue>>(raw).unwrap()[member.parse::<usize>().unwrap()]
                .get()
        } else {
            serde_json::from_str::<std::collections::BTreeMap<String, &RawValue>>(raw).unwrap()
                [*member]
                .get()
        };
    }
    raw
}

const INTEGER: &str = "1234567890123456789012345";
const DECIMAL: &str = "0.1000000000000000000001";

#[test]
fn chat_to_responses_borrows_the_agent_request_shape() {
    let body = fixture::source_body(Protocol::OpenAiChat);
    let (converted, stats) =
        measure(|| fixture_conversion(Protocol::OpenAiChat, Protocol::OpenAiResponses));
    let converted = converted.expect("fixture converts");
    // Measured growth is 1.33x the source body; keep the round-two 1.5x bound.
    assert!(
        stats.growth_bytes <= body.len() as u64 * 3 / 2,
        "Chat->Responses growth {} exceeds 1.5x input {}",
        stats.growth_bytes,
        body.len()
    );
    let (snapshot, _, stream) =
        RequestSnapshot::parse_selected(body, Protocol::OpenAiChat, SELECTED_REQUEST_MAX_BYTES)
            .expect("fixture parses");
    let ir = decode_request(Protocol::OpenAiChat, &snapshot, stream).expect("fixture decodes");
    let expected = encode_request_value(
        Protocol::OpenAiResponses,
        &ir,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect("reference encodes");
    let actual: Value = serde_json::from_slice(&converted).expect("JSON");
    assert_eq!(actual, serde_json::to_value(expected).expect("JSON"));
}

#[test]
fn messages_to_chat_borrows_the_agent_request_shape() {
    let body = fixture::source_body(Protocol::AnthropicMessages);
    // This direction grows 2.14x its source body. The round-two request target
    // only bounds Chat -> Responses at 1.5x; the exact bytes and operations for
    // this pair are pinned by allocation_budget.rs.
    let converted = fixture_conversion(Protocol::AnthropicMessages, Protocol::OpenAiChat)
        .expect("fixture converts");
    let expected = reference_model(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        body,
        fixture::MODEL,
    )
    .expect("reference converts");
    let actual: Value = serde_json::from_slice(&converted).expect("JSON");
    assert_eq!(actual, expected);
}

#[test]
fn chat_text_arguments_results_schemas_and_numbers_keep_their_tokens() {
    let body = r#"{"model":"wire","stream":false,"max_tokens":7,"temperature":__DEC__,"top_p":-0,
        "messages":[
          {"role":"system","content":"sys \u00e9\nline"},
          {"role":"user","content":"q \" \\ \uD83D\uDE80"},
          {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"n\":__INT__,\"d\":0.1000000000000000000001}"}}]},
          {"role":"tool","tool_call_id":"call_1","content":"line one\nline two\nline three"},
          {"role":"assistant","content":"done"}
        ],
        "tools":[{"type":"function","function":{"name":"read_file","description":"read","parameters":{"type":"object","properties":{"n":{"minimum":__INT__}}}}}]}"#
        .replace("__INT__", INTEGER)
        .replace("__DEC__", DECIMAL);
    let raw = convert_body(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        body.as_bytes(),
    )
    .expect("conversion succeeds");
    let output = String::from_utf8(raw).expect("UTF-8");
    let actual: Value = serde_json::from_str(&output).expect("JSON");
    assert_eq!(raw_at(&output, &["temperature"]), DECIMAL);
    assert_eq!(raw_at(&output, &["top_p"]), "-0");
    assert_eq!(
        raw_at(
            &output,
            &["tools", "0", "parameters", "properties", "n", "minimum"]
        ),
        INTEGER
    );
    assert_eq!(actual["instructions"], "sys \u{e9}\nline");
    assert_eq!(
        actual["input"][0]["content"][0]["text"],
        "q \" \\ \u{1f680}"
    );
    let arguments: String =
        serde_json::from_value(actual["input"][1]["arguments"].clone()).expect("string");
    assert_eq!(raw_at(&arguments, &["n"]), INTEGER);
    assert_eq!(raw_at(&arguments, &["d"]), DECIMAL);
    assert_eq!(
        actual["input"][2]["output"],
        "line one\nline two\nline three"
    );
}

#[test]
fn chat_null_arguments_and_tool_calls_keep_the_established_contract() {
    for body in [
        r#"{"model":"wire","stream":false,"messages":[{"role":"assistant","content":null,"tool_calls":null},{"role":"user","content":"q"}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"assistant","content":"","tool_calls":[{"id":"c","type":null,"function":{"name":"f","arguments":null}}]},{"role":"tool","tool_call_id":"c","content":null}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"system","content":""},{"role":"system","content":"two"}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"tools":[],"stream_options":null}"#,
        r#"{"model":"wire","stream":false,"max_completion_tokens":9,"messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"},"strict":false}}]}"#,
    ] {
        assert_equivalent(Protocol::OpenAiChat, Protocol::OpenAiResponses, body);
    }
}

#[test]
fn chat_unsupported_shapes_still_use_the_general_conversion() {
    for body in [
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"q"}]}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"assistant","content":[{"type":"text","text":"part"}],"tool_calls":[{"id":"c","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":[{"type":"text","text":"array result"}]}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":[]}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"assistant","content":"answer","reasoning_content":"plan"}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"tool_choice":"auto","parallel_tool_calls":true,"metadata":{"n":1}}"#,
        r#"{"model":"wire","stream":true,"messages":[{"role":"user","content":"q"}],"response_format":{"type":"text"}}"#,
    ] {
        assert_equivalent(Protocol::OpenAiChat, Protocol::OpenAiResponses, body);
    }
}

#[test]
fn chat_refusals_do_not_change_category_or_priority() {
    let cases = [
        (
            r#"{"model":"wire","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"g","arguments":"{}"}}]}]}"#,
            RequestConversionError::InvalidToolCallId,
        ),
        (
            r#"{"model":"wire","messages":[{"role":"tool","tool_call_id":"c","content":"x"}]}"#,
            RequestConversionError::InvalidToolCallId,
        ),
        (
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"max_tokens":1.5}"#,
            RequestConversionError::InvalidBody,
        ),
        (
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"max_tokens":1234567890123456789012345}"#,
            RequestConversionError::InvalidBody,
        ),
        (
            r#"{"model":"wire","messages":[{"role":"function","content":"q"}]}"#,
            RequestConversionError::UnsupportedFeature {
                field_shaped: false,
                field: None,
                detail: String::new(),
            },
        ),
        (
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f","parameters":[]}}]}"#,
            RequestConversionError::InvalidBody,
        ),
        (
            r#"{"model":"wire","messages":[{"role":"user","content":"\ud800"}]}"#,
            RequestConversionError::InvalidBody,
        ),
        (
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"unknown":1}"#,
            RequestConversionError::UnsupportedFeature {
                field_shaped: true,
                field: None,
                detail: "request contains an unknown field".into(),
            },
        ),
    ];
    for (body, expected) in cases {
        let error = convert(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            body.as_bytes(),
        )
        .expect_err(body);
        assert_eq!(error, expected, "{body}");
    }
}

#[test]
fn messages_text_tools_results_and_numbers_keep_their_tokens() {
    let body = r#"{"model":"wire","stream":false,"max_tokens":7,"temperature":__DEC__,"top_p":-0,
        "system":[{"type":"text","text":"sys\none"},{"type":"text","text":"sys two"}],
        "messages":[
          {"role":"assistant","content":[{"type":"text","text":"answer"},{"type":"tool_use","id":"call_1","name":"read_file","input":{"n":__INT__,"d":0.1000000000000000000001}}]},
          {"role":"user","content":[{"type":"text","text":"q \u00e9"},{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"line one"},{"type":"text","text":"line two"}]}]},
          {"role":"user","content":"tail"}
        ],
        "tools":[{"name":"read_file","description":"read","input_schema":{"type":"object","properties":{"n":{"minimum":__INT__}}},"strict":false}]}"#
        .replace("__INT__", INTEGER)
        .replace("__DEC__", DECIMAL);
    let raw = convert_body(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        body.as_bytes(),
    )
    .expect("conversion succeeds");
    let output = String::from_utf8(raw).expect("UTF-8");
    let actual: Value = serde_json::from_str(&output).expect("JSON");
    assert_eq!(raw_at(&output, &["temperature"]), DECIMAL);
    assert_eq!(raw_at(&output, &["top_p"]), "-0");
    assert_eq!(
        raw_at(
            &output,
            &[
                "tools",
                "0",
                "function",
                "parameters",
                "properties",
                "n",
                "minimum"
            ]
        ),
        INTEGER
    );
    assert_eq!(actual["messages"][0]["content"], "sys\none\n\nsys two");
    let arguments: String = serde_json::from_value(
        actual["messages"][1]["tool_calls"][0]["function"]["arguments"].clone(),
    )
    .expect("string");
    assert_eq!(raw_at(&arguments, &["n"]), INTEGER);
    assert_eq!(raw_at(&arguments, &["d"]), DECIMAL);
    assert_eq!(actual["messages"][2]["role"], "tool");
    assert_eq!(actual["messages"][2]["content"], "line one\nline two");
    assert_eq!(actual["messages"][3]["role"], "user");
    assert_eq!(actual["messages"][3]["content"], "q \u{e9}");
    assert_eq!(actual["messages"][4]["content"], "tail");
}

#[test]
fn messages_empty_or_missing_tool_content_and_system_shapes_match() {
    for body in [
        r#"{"model":"wire","stream":true,"max_tokens":7,"system":"","messages":[{"role":"user","content":""}]}"#,
        r#"{"model":"wire","stream":false,"max_tokens":7,"system":[],"messages":[{"role":"assistant","content":[{"type":"text","text":""}]}]}"#,
        r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c"}]}]}"#,
        r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":""}]}]}"#,
        r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"q"}],"tools":[{"type":"custom","name":"f"}]}"#,
        r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"q"}],"tools":[{"name":"f","input_schema":{"type":"object"},"strict":true}]}"#,
    ] {
        assert_equivalent(Protocol::AnthropicMessages, Protocol::OpenAiChat, body);
    }
}

#[test]
fn messages_unsupported_shapes_still_use_the_general_conversion() {
    for body in [
        r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":""},{"type":"text","text":"answer"}]}]}"#,
        r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"q"}],"tool_choice":{"type":"any"},"thinking":{"type":"disabled"}}"#,
        r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"q"}],"stop_sequences":["x"]}"#,
    ] {
        assert_equivalent(Protocol::AnthropicMessages, Protocol::OpenAiChat, body);
    }
}

#[test]
fn messages_refusals_do_not_change_category_or_priority() {
    let cases = [
        (
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}]}"#,
            RequestConversionError::InvalidBody,
        ),
        (
            r#"{"model":"wire","stream":false,"max_tokens":0,"messages":[{"role":"user","content":"q"}]}"#,
            RequestConversionError::InvalidBody,
        ),
        (
            r#"{"model":"wire","stream":false,"max_tokens":1234567890123456789012345,"messages":[{"role":"user","content":"q"}]}"#,
            RequestConversionError::InvalidBody,
        ),
        (
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"x"}]}]}"#,
            RequestConversionError::InvalidToolCallId,
        ),
        (
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"q"}],"unknown":1}"#,
            RequestConversionError::UnsupportedFeature {
                field_shaped: false,
                field: None,
                detail: String::new(),
            },
        ),
        (
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"\ud800"}]}"#,
            RequestConversionError::InvalidBody,
        ),
    ];
    for (body, expected) in cases {
        let error = convert(
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            body.as_bytes(),
        )
        .expect_err(body);
        assert_eq!(error, expected, "{body}");
    }
}

#[test]
fn chat_mid_history_system_keeps_its_turn_in_responses() {
    let body = br#"{"model":"wire","messages":[{"role":"user","content":"q"},{"role":"system","content":"late"}]}"#;
    let value = convert(Protocol::OpenAiChat, Protocol::OpenAiResponses, body)
        .expect("mid-history system converts");
    let input = value["input"].as_array().expect("input array");
    assert_eq!(input.len(), 2, "the system entry keeps its own turn");
    assert_eq!(input[0]["role"], "user");
    assert_eq!(input[0]["content"][0]["type"], "input_text");
    assert_eq!(input[0]["content"][0]["text"], "q");
    assert_eq!(input[1]["type"], "message");
    assert_eq!(input[1]["role"], "system");
    assert_eq!(input[1]["content"][0]["type"], "input_text");
    assert_eq!(input[1]["content"][0]["text"], "late");
}

#[test]
fn messages_mid_history_system_keeps_its_turn_in_chat() {
    let body = br#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"q"},{"role":"system","content":"late"}]}"#;
    let value = convert(Protocol::AnthropicMessages, Protocol::OpenAiChat, body)
        .expect("mid-history system converts");
    let messages = value["messages"].as_array().expect("messages array");
    assert_eq!(messages.len(), 2, "the system entry keeps its own turn");
    assert_eq!(messages[0]["role"], "user");
    assert_eq!(messages[0]["content"], "q");
    assert_eq!(messages[1]["role"], "system");
    assert_eq!(messages[1]["content"], "late");
}

#[test]
fn messages_failed_tool_result_keeps_tool_order_and_counts() {
    let body = br#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"x","is_error":true}]}]}"#;
    let value = convert(Protocol::AnthropicMessages, Protocol::OpenAiChat, body)
        .expect("failed tool result converts");
    let messages = value["messages"].as_array().expect("messages array");
    assert_eq!(messages.len(), 2);
    assert_eq!(messages[0]["role"], "assistant");
    assert_eq!(messages[0]["tool_calls"][0]["id"], "c");
    assert_eq!(messages[1]["role"], "tool");
    assert_eq!(messages[1]["tool_call_id"], "c");
    assert_eq!(messages[1]["content"], "x");
    assert!(
        messages[1].get("is_error").is_none(),
        "Chat has no is_error member"
    );

    let (snapshot, _, stream) = RequestSnapshot::parse_selected(
        body,
        Protocol::AnthropicMessages,
        SELECTED_REQUEST_MAX_BYTES,
    )
    .expect("snapshot");
    let converted = convert_request(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        &snapshot,
        &options(stream, SELECTED_REQUEST_MAX_BYTES),
    )
    .expect("conversion");
    assert_eq!(converted.losses.counts().tool_error, 1);
}

#[test]
fn chat_multi_call_order_and_tool_shapes_match_the_general_encoder() {
    for body in [
        r#"{"model":"wire","stream":true,"messages":[{"role":"assistant","content":"before","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"not an object"}},{"id":"b","function":{"name":"g","arguments":"{\"x\":1}"}}]},{"role":"tool","tool_call_id":"a","content":"first"},{"role":"tool","tool_call_id":"b","content":null},{"role":"assistant","content":null}]}"#,
        r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f"}},{"type":"function","function":{"name":"g","description":"","parameters":{"type":"object"},"strict":true}}],"stream_options":{"include_usage":true},"n":1,"store":true}"#,
        r#"{"model":"wire","messages":[{"role":"user","content":"q \/ \u0061 \b \f \u0000"}]}"#,
    ] {
        assert_equivalent(Protocol::OpenAiChat, Protocol::OpenAiResponses, body);
    }
}

#[test]
fn messages_multi_turn_order_and_tool_shapes_match_the_general_encoder() {
    for body in [
        r#"{"model":"wire","stream":true,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"text","text":"before"},{"type":"tool_use","id":"a","name":"f","input":{"b":2}},{"type":"tool_use","id":"b","name":"g","input":{}}]},{"role":"user","content":[{"type":"text","text":"first"},{"type":"tool_result","tool_use_id":"a","content":"one"},{"type":"tool_result","tool_use_id":"b","content":"two","is_error":false}]},{"role":"user","content":"tail"}]}"#,
        r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c"}]},{"role":"assistant","content":""}]}"#,
        r#"{"model":"wire","stream":false,"max_tokens":7,"system":"sys","messages":[{"role":"user","content":"q"}],"tools":[],"top_p":0.5}"#,
    ] {
        assert_equivalent(Protocol::AnthropicMessages, Protocol::OpenAiChat, body);
    }
}

#[test]
fn escaped_object_keys_and_duplicate_keys_follow_the_snapshot_contract() {
    // An escaped but unique key is still a valid field; both paths decode it.
    for body in [
        r#"{"model":"wire","messages":[{"r\u006fle":"user","content":"q"}]}"#,
        r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"n\u0061me":"f","parameters":{"type":"object"}}}]}"#,
    ] {
        assert_equivalent(Protocol::OpenAiChat, Protocol::OpenAiResponses, body);
    }
    // Duplicate decoded keys are rejected while indexing, before either path.
    for body in [
        r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"messages":[]}"#,
        r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{},"properties":{}}}}]}"#,
    ] {
        assert!(convert(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            body.as_bytes()
        )
        .is_err());
    }
}

#[test]
fn borrowed_stream_mode_and_bounds_keep_the_existing_errors() {
    for (source, target, body) in [
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"q"}]}"#,
        ),
    ] {
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(body.as_bytes(), source, SELECTED_REQUEST_MAX_BYTES)
                .expect("body parses");
        let mut changed = options(false, SELECTED_REQUEST_MAX_BYTES);
        changed.stream = true;
        assert_eq!(
            convert_request(source, target, &snapshot, &changed)
                .unwrap_err()
                .error,
            RequestConversionError::StreamChanged
        );
        let mut limited = options(false, SELECTED_REQUEST_MAX_BYTES);
        limited.output_limit = Some(6);
        assert_eq!(
            convert_request(source, target, &snapshot, &limited)
                .unwrap_err()
                .error,
            RequestConversionError::MissingMaxTokens
        );
        let exact = convert_request(
            source,
            target,
            &snapshot,
            &options(false, SELECTED_REQUEST_MAX_BYTES),
        )
        .expect("conversion succeeds")
        .body
        .len();
        let mut bounded = options(false, exact);
        assert!(convert_request(source, target, &snapshot, &bounded).is_ok());
        bounded.hard_cap = exact - 1;
        assert_eq!(
            convert_request(source, target, &snapshot, &bounded)
                .unwrap_err()
                .error,
            RequestConversionError::TooLarge
        );
    }
}

#[test]
fn messages_object_arguments_use_the_canonical_string() {
    let body = "{\"model\":\"wire\",\"stream\":false,\"max_tokens\":7,\"messages\":[{\"role\":\"assistant\",\"content\":[{\"type\":\"tool_use\",\"id\":\"c\",\"name\":\"f\",\"input\":{\n  \"b\" : 2,\n\t\"a\" : 1\n}}]},{\"role\":\"user\",\"content\":[{\"type\":\"tool_result\",\"tool_use_id\":\"c\",\"content\":\"ok\"}]}]}";
    let converted = convert_body(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        body.as_bytes(),
    )
    .expect("conversion succeeds");
    let value: Value = serde_json::from_slice(&converted).expect("JSON");
    let arguments = value["messages"][0]["tool_calls"][0]["function"]["arguments"]
        .as_str()
        .expect("arguments string");
    assert_eq!(arguments, r#"{"a":1,"b":2}"#);
    assert_equivalent(Protocol::AnthropicMessages, Protocol::OpenAiChat, body);
}

#[test]
fn messages_object_arguments_keep_escapes_nested_keys_and_exact_tokens() {
    // The embedded arguments string is canonical JSON: sorted keys, JSON
    // string escaping, and the source number tokens, matching the general
    // encoder instead of forwarding the whitespace from the source object.
    let body = r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{"z":{"b": 2, "a":"q\"\\\n"},"n":-0,"e":1E+309,"a":1}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"ok"}]}]}"#;
    let converted = convert_body(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        body.as_bytes(),
    )
    .expect("conversion succeeds");
    let value: Value = serde_json::from_slice(&converted).expect("JSON");
    let arguments = value["messages"][0]["tool_calls"][0]["function"]["arguments"]
        .as_str()
        .expect("arguments string");
    assert_eq!(
        arguments,
        r#"{"a":1,"e":1E+309,"n":-0,"z":{"a":"q\"\\\n","b":2}}"#
    );
}

#[test]
fn borrowed_overflow_falls_back_to_the_canonical_bounded_encoder() {
    // The borrowed writer forwards escaped text and padded schemas verbatim,
    // so its size can exceed the canonical encoder's output. A borrowed
    // overflow must fall back and let the canonical encoder decide TooLarge.
    let cases: &[(Protocol, Protocol, &str)] = &[
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"\u0061"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{ "type" : "object" , "properties" : { } }}}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"\u0061"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"q"}],"tools":[{"name":"f","input_schema":{ "type" : "object" }}]}"#,
        ),
    ];
    for (source, target, body) in cases {
        let canonical = serde_json::to_vec(
            &reference_model(*source, *target, body.as_bytes(), MODEL).unwrap_or_else(|error| {
                panic!(
                    "{}->{} reference failed for {body}: {error:?}",
                    source.as_str(),
                    target.as_str()
                )
            }),
        )
        .expect("canonical JSON");
        let borrowed = convert_at_cap(
            *source,
            *target,
            body.as_bytes(),
            SELECTED_REQUEST_MAX_BYTES,
        )
        .unwrap_or_else(|error| {
            panic!(
                "{}->{} baseline failed for {body}: {error:?}",
                source.as_str(),
                target.as_str()
            )
        });
        assert!(
            borrowed.len() > canonical.len(),
            "{}->{} no longer exercises an overflowing borrowed span for {body}",
            source.as_str(),
            target.as_str()
        );
        let at_cap = convert_at_cap(*source, *target, body.as_bytes(), canonical.len())
            .unwrap_or_else(|error| {
                panic!(
                    "{}->{} rejected its canonical output at the exact cap for {body}: {error:?}",
                    source.as_str(),
                    target.as_str()
                )
            });
        assert_eq!(at_cap.len(), canonical.len());
        assert_eq!(
            serde_json::from_slice::<Value>(&at_cap).expect("converted JSON"),
            serde_json::from_slice::<Value>(&canonical).expect("canonical JSON")
        );
        assert_eq!(
            convert_at_cap(*source, *target, body.as_bytes(), canonical.len() - 1),
            Err(RequestConversionError::TooLarge),
            "{}->{} cap-1 must stay TooLarge for {body}",
            source.as_str(),
            target.as_str()
        );
    }
}

#[test]
fn nested_duplicate_keys_fall_back_and_keep_the_strict_refusal() {
    for (source, target, body) in [
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"n":{"minimum":1},"n":{"minimum":2}}}}}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":"q","content":"r"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{"x":1,"x":2}}]}]}"#,
        ),
    ] {
        let (snapshot, _, stream) =
            RequestSnapshot::parse(body.as_bytes(), source).expect("body parses");
        let mut options = options(stream, SELECTED_REQUEST_MAX_BYTES);
        options.model = MODEL;
        assert_eq!(
            convert_request(source, target, &snapshot, &options)
                .unwrap_err()
                .error,
            RequestConversionError::InvalidBody,
            "{body}"
        );
    }
}

#[test]
fn raw_string_surrogate_pairing_matches_the_general_decoder() {
    for content in [r#""\ud83d\ude80""#, r#""\u00e9""#, r#""ok""#] {
        let body =
            format!(r#"{{"model":"wire","messages":[{{"role":"user","content":{content}}}]}}"#);
        assert_equivalent(Protocol::OpenAiChat, Protocol::OpenAiResponses, &body);
    }
    for content in [r#""\ud800""#, r#""\udfff""#, r#""\ud800\u0041""#] {
        let body =
            format!(r#"{{"model":"wire","messages":[{{"role":"user","content":{content}}}]}}"#);
        assert_eq!(
            convert(
                Protocol::OpenAiChat,
                Protocol::OpenAiResponses,
                body.as_bytes()
            ),
            Err(RequestConversionError::InvalidBody)
        );
    }
}
