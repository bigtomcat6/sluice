// SPDX-License-Identifier: Apache-2.0
//! C4b unknown sibling handling for the three conversation request protocols.
//!
//! Every body is synthetic: model `wire`, made-up text, tool names and IDs.
//! No captured request, account, endpoint or provider data is used.

use serde_json::{json, Value};
use sluice_protocol::adapter::AdapterConversion;
use sluice_protocol::cross_request::{
    convert_request, decode_request, encode_public_request, passthrough_responses,
    passthrough_responses_with_report, PublicRequestOptions, RequestConversionError, RequestIr,
    RequestLoss, RequestLossCounts, RequestOptions, RequestView, UnknownField,
};
use sluice_protocol::snapshot::{BodyOverrides, RequestSnapshot};
use sluice_protocol::Protocol;

const MODEL: &str = "wire";
const CAP: usize = 1 << 20;

fn snapshot(source: Protocol, body: &str) -> (RequestSnapshot<'static>, bool) {
    let bytes: &'static [u8] = Box::leak(body.as_bytes().to_vec().into_boxed_slice());
    let (snapshot, _, stream) = RequestSnapshot::parse_selected(bytes, source, CAP).unwrap();
    (snapshot, stream)
}

fn decode(source: Protocol, body: &str) -> RequestIr {
    let (snapshot, stream) = snapshot(source, body);
    decode_request(source, &snapshot, stream).expect("unknown siblings are tolerated")
}

fn options<'a>(
    stream: bool,
    overrides: &'a BodyOverrides,
) -> (RequestOptions<'a>, PublicRequestOptions<'a>) {
    (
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
            hard_cap: CAP,
            carry: &[],
        },
        PublicRequestOptions {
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
            overrides,
            removed: &[],
            carry: &[],
            hard_cap: CAP,
        },
    )
}

fn convert(
    source: Protocol,
    target: Protocol,
    body: &str,
) -> sluice_protocol::cross_request::ConvertedRequest {
    let (snapshot, stream) = snapshot(source, body);
    let overrides = BodyOverrides::new();
    let (request, _) = options(stream, &overrides);
    convert_request(source, target, &snapshot, &request).expect("conversion accepts the body")
}

fn public_outcome(
    source: Protocol,
    target: Protocol,
    body: &str,
) -> (Value, sluice_protocol::cross_request::PublicRequestOutcome) {
    let (snapshot, stream) = snapshot(source, body);
    let overrides = BodyOverrides::new();
    let (_, public) = options(stream, &overrides);
    let view = RequestView::build(source, &snapshot).expect("view accepts the body");
    let plan = view.prepare(target, &public).expect("plan");
    let mut out = Vec::new();
    let outcome = plan.encode_into(&mut out, CAP).expect("encode");
    (serde_json::from_slice(&out).unwrap(), outcome)
}

fn one_shot_outcome(
    source: Protocol,
    target: Protocol,
    body: &str,
) -> (Value, sluice_protocol::cross_request::PublicRequestOutcome) {
    let (snapshot, stream) = snapshot(source, body);
    let overrides = BodyOverrides::new();
    let (_, public) = options(stream, &overrides);
    let mut out = Vec::new();
    let outcome = encode_public_request(source, target, &snapshot, &public, &mut out).unwrap();
    (serde_json::from_slice(&out).unwrap(), outcome)
}

fn paths(ir: &RequestIr) -> Vec<String> {
    ir.unknown_fields()
        .iter()
        .map(|field| field.path.clone())
        .collect()
}

fn assert_sorted_unique(fields: &[UnknownField]) {
    let mut paths: Vec<&str> = fields.iter().map(|field| field.path.as_str()).collect();
    let sorted = paths.clone();
    paths.sort_unstable();
    paths.dedup();
    assert_eq!(sorted, paths, "paths must be sorted and unique");
}

fn assert_unknown_parity(source: Protocol, target: Protocol, body: &str, expected: &[&str]) {
    let ir = decode(source, body);
    let decoded = paths(&ir);
    assert_eq!(decoded, expected, "{source:?} decode paths");
    assert_sorted_unique(ir.unknown_fields());

    let converted = convert(source, target, body);
    assert_eq!(converted.unknown_fields, ir.unknown_fields());
    assert_eq!(
        converted.losses.count(RequestLoss::UnknownField),
        expected.len() as u32,
        "{source:?} exact loss count"
    );
    let canonical: Value = serde_json::from_slice(&converted.body).unwrap();

    let (view_value, view_outcome) = public_outcome(source, target, body);
    assert_eq!(view_value, canonical, "{source:?} view bytes");
    assert!(
        !view_outcome.direct,
        "{source:?} unknown fields force canonical"
    );
    assert_eq!(view_outcome.unknown_fields, ir.unknown_fields());
    assert_eq!(
        view_outcome.losses.count(RequestLoss::UnknownField),
        expected.len() as u32
    );

    let (one_shot_value, one_shot) = one_shot_outcome(source, target, body);
    assert_eq!(one_shot_value, canonical, "{source:?} one-shot bytes");
    assert!(!one_shot.direct, "{source:?} one-shot canonical");
    assert_eq!(one_shot.unknown_fields, ir.unknown_fields());
    assert_eq!(
        one_shot.losses.count(RequestLoss::UnknownField),
        expected.len() as u32
    );
}

#[test]
fn three_protocols_strip_unknown_members_at_four_locations() {
    assert_unknown_parity(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        r#"{
            "model":"wire","stream":false,
            "messages":[
                {"role":"user","content":[{"type":"text","text":"q","x_part":1}]},
                {"role":"assistant","content":"a","tool_calls":[
                    {"id":"c","type":"function","function":{"name":"lookup","arguments":"{\"x\":1}","x_fn":2},"x_call":3}
                ]},
                {"role":"tool","tool_call_id":"c","content":[{"type":"text","text":"ok","x_res":5}],"x_msg":4}
            ],
            "tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"x":{"type":"string"}}},"x_tool_fn":5},"x_tool":6}],
            "tool_choice":{"type":"function","function":{"name":"lookup","x_choice_fn":7},"x_choice":8},
            "response_format":{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"object"},"x_format":9},"x_rf":10},
            "x_top":11
        }"#,
        &[
            "/messages/0/content/0/x_part",
            "/messages/1/tool_calls/0/function/x_fn",
            "/messages/1/tool_calls/0/x_call",
            "/messages/2/content/0/x_res",
            "/messages/2/x_msg",
            "/response_format/json_schema/x_format",
            "/response_format/x_rf",
            "/tool_choice/function/x_choice_fn",
            "/tool_choice/x_choice",
            "/tools/0/function/x_tool_fn",
            "/tools/0/x_tool",
            "/x_top",
        ],
    );

    assert_unknown_parity(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        r#"{
            "model":"wire","stream":false,
            "input":[
                {"role":"user","content":[{"type":"input_text","text":"q","x_part":1}],"x_item":2},
                {"type":"function_call","call_id":"c","name":"lookup","arguments":"{\"x\":1}","x_call":3},
                {"type":"function_call_output","call_id":"c","output":[{"type":"output_text","text":"ok","x_res":5}],"x_out":4},
                {"type":"reasoning","summary":[{"type":"summary_text","text":"s","x_entry":5}],"x_reason":6}
            ],
            "tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"x":{"type":"string"}}},"x_tool":7}],
            "text":{"format":{"type":"json_schema","name":"r","schema":{"type":"object"},"x_format":8},"x_text":9},
            "reasoning":{"effort":"high","x_reasoning":10},
            "x_top":11
        }"#,
        &[
            "/input/0/content/0/x_part",
            "/input/0/x_item",
            "/input/1/x_call",
            "/input/2/output/0/x_res",
            "/input/2/x_out",
            "/input/3/summary/0/x_entry",
            "/input/3/x_reason",
            "/reasoning/x_reasoning",
            "/text/format/x_format",
            "/text/x_text",
            "/tools/0/x_tool",
            "/x_top",
        ],
    );

    assert_unknown_parity(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        r#"{
            "model":"wire","stream":false,"max_tokens":64,
            "system":[{"type":"text","text":"s","x_sys":1}],
            "messages":[
                {"role":"user","content":[{"type":"text","text":"q","x_part":2}],"x_msg":3},
                {"role":"assistant","content":[{"type":"tool_use","id":"c","name":"lookup","input":{"x":1},"x_use":4}]},
                {"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"text","text":"ok","x_res":5}],"x_result":6}]}
            ],
            "tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"x":{"type":"string"}}},"x_tool":7}],
            "thinking":{"type":"adaptive","x_think":8},
            "output_config":{"effort":"high","x_outcfg":9},
            "x_top":10
        }"#,
        &[
            "/messages/0/content/0/x_part",
            "/messages/0/x_msg",
            "/messages/1/content/0/x_use",
            "/messages/2/content/0/content/0/x_res",
            "/messages/2/content/0/x_result",
            "/output_config/x_outcfg",
            "/system/0/x_sys",
            "/thinking/x_think",
            "/tools/0/x_tool",
            "/x_top",
        ],
    );
}

#[test]
fn chat_tool_image_normalization_keeps_original_pointer_indices() {
    // The tool image is moved into a synthetic user message before decoding.
    // Paths must still name the caller's original message and part positions.
    let body = r#"{
        "model":"wire",
        "messages":[
            {"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
            {"role":"tool","tool_call_id":"c","content":[
                {"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="},"x_image":1},
                {"type":"text","text":"ok","x_text":2}
            ]},
            {"role":"user","content":"next","x_user":3}
        ]
    }"#;
    let expected = [
        "/messages/1/content/0/x_image",
        "/messages/1/content/1/x_text",
        "/messages/2/x_user",
    ];
    let ir = decode(Protocol::OpenAiChat, body);
    assert_eq!(paths(&ir), expected);

    let converted = convert(Protocol::OpenAiChat, Protocol::OpenAiResponses, body);
    assert_eq!(
        converted
            .unknown_fields
            .iter()
            .map(|field| field.path.as_str())
            .collect::<Vec<_>>(),
        expected
    );
    let canonical: Value = serde_json::from_slice(&converted.body).unwrap();
    assert!(
        !serde_json::to_string(&canonical)
            .unwrap()
            .contains("x_image"),
        "unknown members are not emitted"
    );

    let (snapshot, stream) = snapshot(Protocol::OpenAiChat, body);
    let overrides = BodyOverrides::new();
    let (_, public) = options(stream, &overrides);
    let view = RequestView::build(Protocol::OpenAiChat, &snapshot).expect("view");
    let plan = view
        .prepare(Protocol::OpenAiResponses, &public)
        .expect("plan");
    let mut out = Vec::new();
    let outcome = plan.encode_into(&mut out, CAP).expect("encode");
    assert!(!outcome.direct, "normalization uses the canonical fallback");
    assert_eq!(
        outcome
            .unknown_fields
            .iter()
            .map(|field| field.path.as_str())
            .collect::<Vec<_>>(),
        expected
    );
}

#[test]
fn unknown_paths_escape_rfc6901_and_never_include_values() {
    for (source, body) in [
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"text","text":"SECRET_VALUE","a~/b":1}]}],"a~/b":2}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"role":"user","content":[{"type":"input_text","text":"SECRET_VALUE","a~/b":1}],"a~/b":2}],"a~/b":3}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":[{"type":"text","text":"SECRET_VALUE","a~/b":1}],"a~/b":2}],"a~/b":3}"#,
        ),
    ] {
        let ir = decode(source, body);
        let paths = paths(&ir);
        let nested = match source {
            Protocol::OpenAiChat => "/messages/0/content/0/a~0~1b",
            Protocol::OpenAiResponses => "/input/0/content/0/a~0~1b",
            Protocol::AnthropicMessages => "/messages/0/content/0/a~0~1b",
            Protocol::Gemini | Protocol::Ollama => unreachable!(),
        };
        assert!(paths.contains(&nested.to_owned()), "{source:?}: {paths:?}");
        assert!(
            paths.contains(&"/a~0~1b".to_owned()),
            "{source:?}: {paths:?}"
        );
        assert_sorted_unique(ir.unknown_fields());
        for path in paths {
            assert!(!path.contains("SECRET_VALUE"), "values never enter paths");
        }
    }
}

#[test]
fn unknown_discriminators_skip_usable_variants_but_known_refusals_stay() {
    // A future discriminator alone leaves no usable payload, so the request
    // fails once with a fixed category and path.
    for (source, body, path) in [
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"video","text":"q"}]}]}"#,
            "messages[].content[].type",
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"custom","name":"c"}]}"#,
            "input[].type",
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":[{"type":"future_block","text":"q"}]}]}"#,
            "messages[].content[].type",
        ),
    ] {
        let (snapshot, stream) = snapshot(source, body);
        let error = decode_request(source, &snapshot, stream).unwrap_err();
        assert_eq!(
            error.conversion(),
            sluice_protocol::adapter::AdapterConversion::Unsupported,
            "{source:?}"
        );
        assert!(
            error.detail().contains(path),
            "{source:?} error must name {path}: {}",
            error.detail()
        );
    }

    // A future variant beside a usable sibling is skipped on its own.
    for (source, body) in [
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"future_tool"},{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"custom","name":"c"},{"role":"user","content":"q"}],"tools":[{"type":"future_tool"},{"type":"function","name":"f","parameters":{"type":"object"}}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"message","role":"critic","content":"skip"},{"type":"function_call_output","call_id":"c","output":"ok"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}],"tools":[{"type":"x"},{"name":"f","input_schema":{"type":"object"}}]}"#,
        ),
    ] {
        let (snapshot, stream) = snapshot(source, body);
        decode_request(source, &snapshot, stream).expect("usable siblings keep the request");
    }

    // Known multimodal/server variants remain explicit downstream refusals.
    for (source, body) in [
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"web_search"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"web_search_call","id":"s"}],"tools":[{"type":"web_search"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"role":"user","content":[{"type":"input_audio","input_audio":{}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":[{"type":"search_result","source":{}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":[{"type":"server_tool_use","id":"s","name":"web_search","input":{}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}],"tools":[{"type":"computer_20241022","name":"computer"}]}"#,
        ),
    ] {
        let (snapshot, stream) = snapshot(source, body);
        assert!(
            decode_request(source, &snapshot, stream).is_err(),
            "{source:?} accepted a known unsupported variant: {body}"
        );
    }
}

fn canonical(source: Protocol, target: Protocol, body: &str) -> (Value, RequestLossCounts) {
    let converted = convert(source, target, body);
    let value = serde_json::from_slice(&converted.body).unwrap();
    (value, converted.losses.counts())
}

fn assert_same_conversion(source: Protocol, target: Protocol, left: &str, right: &str) {
    let (left_value, left_counts) = canonical(source, target, left);
    let (right_value, right_counts) = canonical(source, target, right);
    assert_eq!(left_value, right_value, "{source:?}->{target:?}");
    assert_eq!(left_counts, right_counts, "{source:?}->{target:?} losses");
    assert_eq!(
        left_counts.unknown_field, 0,
        "{source:?}->{target:?} no unknown loss"
    );

    // The view-plan and one-shot public entry points must accept the same
    // futures as the canonical converter.
    let (left_public, _) = public_outcome(source, target, left);
    let (right_public, _) = public_outcome(source, target, right);
    assert_eq!(left_public, left_value, "{source:?}->{target:?} view");
    assert_eq!(right_public, right_value, "{source:?}->{target:?} view");
    let (left_one_shot, _) = one_shot_outcome(source, target, left);
    let (right_one_shot, _) = one_shot_outcome(source, target, right);
    assert_eq!(left_one_shot, left_value, "{source:?}->{target:?} one-shot");
    assert_eq!(
        right_one_shot, right_value,
        "{source:?}->{target:?} one-shot"
    );
}

#[test]
fn null_members_match_omitted_members() {
    for (source, target, omitted, with_null) in [
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}]}"#,
            r#"{"model":"wire","temperature":null,"top_p":null,"max_tokens":null,"response_format":null,"tool_choice":null,"parallel_tool_calls":null,"metadata":null,"stop":null,"store":null,"reasoning_effort":null,"stream_options":null,"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"text","text":"q"}]}]}"#,
            r#"{"model":"wire","messages":[{"role":"user","content":[null,{"type":"text","text":"q"},null]}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}"#,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[null,{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":[{"role":"user","content":"q"}]}"#,
            r#"{"model":"wire","reasoning":null,"text":null,"store":null,"include":null,"background":null,"stream_options":null,"previous_response_id":null,"item_reference":null,"parallel_tool_calls":null,"metadata":null,"input":[null,{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":[{"role":"user","content":[{"type":"input_text","text":"q"}]}]}"#,
            r#"{"model":"wire","input":[{"role":"user","content":[null,{"type":"input_text","text":"q"}]}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":[{"role":"user","content":"q"}],"tools":[{"type":"function","name":"f","parameters":{"type":"object"}}]}"#,
            r#"{"model":"wire","input":[{"role":"user","content":"q"}],"tools":[null,{"type":"function","name":"f","parameters":{"type":"object"}}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}]}"#,
            r#"{"model":"wire","max_tokens":8,"system":null,"thinking":null,"output_config":null,"context_management":null,"tool_choice":null,"temperature":null,"top_p":null,"top_k":null,"stop_sequences":null,"metadata":null,"tools":null,"messages":[null,{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":[{"type":"text","text":"q"}]}]}"#,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":[null,{"type":"text","text":"q"},null]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}],"tools":[{"name":"f","input_schema":{"type":"object"}}]}"#,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}],"tools":[null,{"name":"f","input_schema":{"type":"object"}}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}]}"#,
            r#"{"model":"wire","response_format":{"type":null},"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":"q"}"#,
            r#"{"model":"wire","text":{"format":{"type":null}},"input":"q"}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}]}"#,
            r#"{"model":"wire","max_tokens":8,"thinking":{"type":null},"output_config":{"format":{"type":null}},"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"system":[{"type":"text","text":"s"}],"messages":[{"role":"user","content":[{"type":"text","text":"q"}]}]}"#,
            r#"{"model":"wire","max_tokens":8,"system":[null,{"type":"text","text":"s","cache_control":null}],"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":null}]}]}"#,
        ),
    ] {
        assert_same_conversion(source, target, omitted, with_null);
    }
}

#[test]
fn future_enum_values_use_the_default_behavior() {
    let (_, future_display) = canonical(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        r#"{"model":"wire","max_tokens":8,"thinking":{"type":"adaptive","display":"future"},"messages":[{"role":"user","content":"q"}]}"#,
    );
    assert_eq!(
        future_display.thinking_display, 1,
        "a future display is observed as the omitted presentation drop"
    );
    assert_same_conversion(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        r#"{"model":"wire","max_tokens":8,"thinking":{"type":"adaptive","display":"omitted"},"messages":[{"role":"user","content":"q"}]}"#,
        r#"{"model":"wire","max_tokens":8,"thinking":{"type":"adaptive","display":"future"},"messages":[{"role":"user","content":"q"}]}"#,
    );
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        assert_same_conversion(
            Protocol::AnthropicMessages,
            target,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}]}"#,
            r#"{"model":"wire","max_tokens":8,"thinking":{"type":"future","budget_tokens":100},"messages":[{"role":"user","content":"q"}]}"#,
        );
    }
    assert_same_conversion(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}]}"#,
        r#"{"model":"wire","max_tokens":8,"output_config":{"effort":"future"},"messages":[{"role":"user","content":"q"}]}"#,
    );
    // A future effort spelling must not turn an explicit disabled thinking
    // control into the old conflict refusal.
    assert_same_conversion(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        r#"{"model":"wire","max_tokens":8,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"q"}]}"#,
        r#"{"model":"wire","max_tokens":8,"thinking":{"type":"disabled"},"output_config":{"effort":"future"},"messages":[{"role":"user","content":"q"}]}"#,
    );
    assert_same_conversion(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}]}"#,
        r#"{"model":"wire","max_tokens":8,"output_config":{"format":{"type":"future"}},"messages":[{"role":"user","content":"q"}]}"#,
    );
    assert_same_conversion(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}],"tool_choice":{"type":"auto"}}"#,
        r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}],"tool_choice":{"type":"future"}}"#,
    );
    assert_same_conversion(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        r#"{"model":"wire","response_format":{"type":"text"},"messages":[{"role":"user","content":"q"}]}"#,
        r#"{"model":"wire","response_format":{"type":"future"},"reasoning_effort":"future","messages":[{"role":"user","content":"q"}]}"#,
    );
    assert_same_conversion(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/image.png","detail":"auto"}}]}]}"#,
        r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/image.png","detail":"future"}}]}]}"#,
    );
    assert_same_conversion(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        r#"{"model":"wire","reasoning":{"context":"auto"},"input":"q"}"#,
        r#"{"model":"wire","reasoning":{"context":"future"},"input":"q"}"#,
    );
    assert_same_conversion(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        r#"{"model":"wire","input":"q"}"#,
        r#"{"model":"wire","reasoning":{"effort":"future"},"input":"q"}"#,
    );
    assert_same_conversion(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        r#"{"model":"wire","text":{"format":{"type":"text"}},"input":"q"}"#,
        r#"{"model":"wire","text":{"format":{"type":"future"}},"include":["future.scope"],"input":"q"}"#,
    );
    assert_same_conversion(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        r#"{"model":"wire","input":[{"role":"user","content":"q"}],"tools":[{"type":"custom","name":"f","format":{"type":"text"}}]}"#,
        r#"{"model":"wire","input":[{"role":"user","content":"q"}],"tools":[{"type":"custom","name":"f","format":{"type":"future"}}]}"#,
    );
    assert_same_conversion(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        r#"{"model":"wire","input":[{"role":"user","content":"q"},{"role":"assistant","content":"a","status":"completed"}]}"#,
        r#"{"model":"wire","input":[{"role":"user","content":"q"},{"role":"assistant","content":"a","status":"future"}]}"#,
    );
}

#[test]
fn future_display_and_effort_keep_explicit_disabled_semantics() {
    // A future display label is the omitted presentation form.
    let (_, display) = canonical(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        r#"{"model":"wire","max_tokens":8,"thinking":{"type":"adaptive","display":"future"},"messages":[{"role":"user","content":"q"}]}"#,
    );
    assert_eq!(display.thinking_display, 1);
    assert_same_conversion(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        r#"{"model":"wire","max_tokens":8,"thinking":{"type":"adaptive","display":"omitted"},"messages":[{"role":"user","content":"q"}]}"#,
        r#"{"model":"wire","max_tokens":8,"thinking":{"type":"adaptive","display":"future"},"messages":[{"role":"user","content":"q"}]}"#,
    );

    // An unknown effort spelling is omitted, so an explicit disabled thinking
    // control keeps its meaning instead of tripping the old conflict guard.
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        assert_same_conversion(
            Protocol::AnthropicMessages,
            target,
            r#"{"model":"wire","max_tokens":8,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"q"}]}"#,
            r#"{"model":"wire","max_tokens":8,"thinking":{"type":"disabled"},"output_config":{"effort":"future"},"messages":[{"role":"user","content":"q"}]}"#,
        );
    }
    assert_same_conversion(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}]}"#,
        r#"{"model":"wire","max_tokens":8,"output_config":{"effort":"future"},"messages":[{"role":"user","content":"q"}]}"#,
    );
}

#[test]
fn future_variants_keep_usable_siblings() {
    for (source, target, without, with_future) in [
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"text","text":"keep"}]}]}"#,
            r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"future","text":"skip"},{"type":"text","text":"keep"}]}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"keep","parameters":{"type":"object"}}}]}"#,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"future","name":"skip"},{"type":"function","function":{"name":"keep","parameters":{"type":"object"}}}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"},{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"keep","arguments":"{}"}}]}]}"#,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"},{"role":"assistant","content":null,"tool_calls":[{"id":"x","type":"future","function":{"name":"skip"}},{"id":"c","type":"function","function":{"name":"keep","arguments":"{}"}}]}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":"one"},{"role":"user","content":"two"}]}"#,
            r#"{"model":"wire","messages":[{"role":"user","content":"one"},{"role":"future","content":"skip"},{"role":"user","content":"two"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":[{"role":"user","content":"keep"}]}"#,
            r#"{"model":"wire","input":[{"type":"future","role":"user","content":"skip"},{"role":"user","content":"keep"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":[{"role":"user","content":[{"type":"input_text","text":"keep"}]}]}"#,
            r#"{"model":"wire","input":[{"role":"user","content":[{"type":"future","text":"skip"},{"type":"input_text","text":"keep"}]}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":[{"role":"user","content":"q"}],"tools":[{"type":"function","name":"keep","parameters":{"type":"object"}}]}"#,
            r#"{"model":"wire","input":[{"role":"user","content":"q"}],"tools":[{"type":"future","name":"skip"},{"type":"function","name":"keep","parameters":{"type":"object"}}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"keep"}]},{"role":"user","content":"q"}]}"#,
            r#"{"model":"wire","input":[{"type":"reasoning","summary":[{"type":"future","text":"skip"},{"type":"summary_text","text":"keep"}]},{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":[{"role":"user","content":"q"}],"tools":[{"type":"namespace","name":"repo","tools":[{"type":"function","name":"keep","parameters":{"type":"object"}}]}]}"#,
            r#"{"model":"wire","input":[{"role":"user","content":"q"}],"tools":[{"type":"namespace","name":"repo","tools":[{"type":"future","name":"skip"},{"type":"function","name":"keep","parameters":{"type":"object"}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":[{"type":"text","text":"keep"}]}]}"#,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":[{"type":"future","text":"skip"},{"type":"text","text":"keep"}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}],"tools":[{"name":"keep","input_schema":{"type":"object"}}]}"#,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}],"tools":[{"type":"future","name":"skip"},{"name":"keep","input_schema":{"type":"object"}}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"text","text":"keep"}]}]}]}"#,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"future","text":"skip"},{"type":"text","text":"keep"}]}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"system":[{"type":"text","text":"keep"}],"messages":[{"role":"user","content":"q"}]}"#,
            r#"{"model":"wire","max_tokens":8,"system":[{"type":"future","text":"skip"},{"type":"text","text":"keep"}],"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"one"},{"role":"user","content":"two"}]}"#,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"one"},{"role":"future","content":"skip"},{"role":"user","content":"two"}]}"#,
        ),
    ] {
        assert_same_conversion(source, target, without, with_future);
    }
}

#[test]
fn no_usable_payload_reports_category_and_static_path_without_source_text() {
    for (source, body, path) in [
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"SECRET_TYPE","x_SECRET":"SECRET_VALUE"}]}]}"#,
            "messages[].content[].type",
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"SECRET_TYPE","x_SECRET":"SECRET_VALUE"}]}"#,
            "input[].type",
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":[{"type":"SECRET_TYPE","x_SECRET":"SECRET_VALUE"}]}]}"#,
            "messages[].content[].type",
        ),
    ] {
        let (snapshot, stream) = snapshot(source, body);
        let error = decode_request(source, &snapshot, stream).unwrap_err();
        assert_eq!(
            error.conversion(),
            sluice_protocol::adapter::AdapterConversion::Unsupported,
            "{source:?}"
        );
        assert!(
            error.detail().contains(path),
            "{source:?}: {}",
            error.detail()
        );
        assert!(!error.detail().contains("SECRET_TYPE"), "{source:?}");
        assert!(!error.detail().contains("x_SECRET"), "{source:?}");
        assert!(!error.detail().contains("SECRET_VALUE"), "{source:?}");

        let overrides = BodyOverrides::new();
        let (request, _) = options(stream, &overrides);
        let failure =
            convert_request(source, Protocol::OpenAiChat, &snapshot, &request).unwrap_err();
        match failure.error {
            RequestConversionError::UnsupportedFeature {
                field_shaped: false,
                detail,
                ..
            } => {
                assert!(detail.contains(path), "{source:?}: {detail}");
                assert!(!detail.contains("SECRET_TYPE"), "{source:?}");
                assert!(!detail.contains("SECRET_VALUE"), "{source:?}");
            }
            other => panic!("{source:?}: {other:?}"),
        }
    }
}

/// Deterministic unknown-member injection across every structured request
/// layer. Each iteration must produce exactly the baseline target body.
#[test]
fn deterministic_future_member_injection_keeps_target_bytes() {
    struct Lcg(u64);
    impl Lcg {
        fn next(&mut self) -> usize {
            self.0 = self
                .0
                .wrapping_mul(6_364_136_223_846_793_005)
                .wrapping_add(1_442_695_040_888_963_407);
            (self.0 >> 33) as usize
        }
    }

    fn insert(value: &mut Value, path: &[&str], key: &str, future: Value) {
        let mut node = value;
        for segment in path {
            node = match segment.parse::<usize>() {
                Ok(index) => &mut node[index],
                Err(_) => &mut node[*segment],
            };
        }
        node.as_object_mut()
            .expect("injection path is an object")
            .insert(key.to_owned(), future);
    }

    let chat = r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"text","text":"q"}]},{"role":"assistant","content":"a","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"tool_choice":{"type":"function","function":{"name":"f"}},"response_format":{"type":"json_schema","json_schema":{"name":"r","schema":{"type":"object"}}}}"#;
    let responses = r#"{"model":"wire","input":[{"role":"user","content":[{"type":"input_text","text":"q"}]},{"type":"reasoning","summary":[{"type":"summary_text","text":"s"}]},{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"ok"}],"tools":[{"type":"function","name":"f","parameters":{"type":"object"}}],"text":{"format":{"type":"text"}},"reasoning":{"effort":"high"}}"#;
    let messages = r#"{"model":"wire","max_tokens":8,"system":[{"type":"text","text":"s"}],"messages":[{"role":"user","content":[{"type":"text","text":"q"}]},{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"text","text":"ok"}]}]}],"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto"},"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}"#;

    let cases: &[(Protocol, Protocol, &str, &[&[&str]])] = &[
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            chat,
            &[
                &[],
                &["messages", "0"],
                &["messages", "0", "content", "0"],
                &["messages", "1"],
                &["messages", "1", "tool_calls", "0"],
                &["messages", "1", "tool_calls", "0", "function"],
                &["tools", "0"],
                &["tools", "0", "function"],
                &["tool_choice"],
                &["tool_choice", "function"],
                &["response_format"],
                &["response_format", "json_schema"],
            ],
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            responses,
            &[
                &[],
                &["input", "0"],
                &["input", "0", "content", "0"],
                &["input", "1"],
                &["input", "1", "summary", "0"],
                &["input", "2"],
                &["input", "3"],
                &["tools", "0"],
                &["text"],
                &["text", "format"],
                &["reasoning"],
            ],
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            messages,
            &[
                &[],
                &["system", "0"],
                &["messages", "0"],
                &["messages", "0", "content", "0"],
                &["messages", "1"],
                &["messages", "1", "content", "0"],
                &["messages", "2"],
                &["messages", "2", "content", "0"],
                &["messages", "2", "content", "0", "content", "0"],
                &["tools", "0"],
                &["tool_choice"],
                &["thinking"],
                &["output_config"],
            ],
        ),
    ];

    let futures = [json!("future"), json!(1), json!(true), json!(null)];
    let mut random = Lcg(0x5eed_f00d_1234_5678);
    for (source, target, body, paths) in cases {
        let baseline = canonical(*source, *target, body).0;
        for round in 0..24 {
            let path = paths[random.next() % paths.len()];
            let future = futures[random.next() % futures.len()].clone();
            let mut injected: Value = serde_json::from_str(body).unwrap();
            insert(&mut injected, path, &format!("x_future_{round}"), future);
            let (actual, counts) = canonical(*source, *target, &injected.to_string());
            assert_eq!(actual, baseline, "{source:?}->{target:?} at {path:?}");
            assert_eq!(
                counts.unknown_field, 1,
                "{source:?}->{target:?} at {path:?}"
            );
        }
    }
}

#[test]
fn known_malformed_types_and_limits_stay_strict() {
    let cases: &[(Protocol, &str)] = &[
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"n":2}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":true,"stream_options":{"include_usage":"yes"},"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f","parameters":[]}}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"role":"user","content":"q"}],"background":true}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"role":"user","content":"q"}],"stream_options":{"x":1}}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}],"tools":[{"name":"f","input_schema":{"type":"object"},"defer_loading":"yes"}]}"#,
        ),
    ];
    for (source, body) in cases {
        let (snapshot, stream) = snapshot(*source, body);
        assert!(
            decode_request(*source, &snapshot, stream).is_err(),
            "{source:?} accepted a malformed known type: {body}"
        );
    }
}

#[test]
fn explicit_semantic_refusals_keep_their_classification() {
    let chat_web =
        r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"web_search_options":{}}"#;
    let (parsed, _) = snapshot(Protocol::OpenAiChat, chat_web);
    let error = decode_request(Protocol::OpenAiChat, &parsed, false).unwrap_err();
    assert_eq!(error.conversion(), AdapterConversion::UnsupportedField);
    assert_eq!(error.field(), Some("web_search_options"));

    for (body, expected) in [
        (
            r#"{"model":"wire","input":"q","item_reference":"r1"}"#,
            AdapterConversion::UnsupportedField,
        ),
        (
            r#"{"model":"wire","input":"q","previous_response_id":"r1"}"#,
            AdapterConversion::Invalid,
        ),
        (
            r#"{"model":"wire","input":"q","conversation":"c1"}"#,
            AdapterConversion::Invalid,
        ),
        (
            r#"{"model":"wire","input":"q","prompt":"p1"}"#,
            AdapterConversion::Invalid,
        ),
        (
            r#"{"model":"wire","input":[{"type":"item_reference","id":"r1"},{"role":"user","content":"q"}]}"#,
            AdapterConversion::UnsupportedField,
        ),
    ] {
        let (parsed, stream) = snapshot(Protocol::OpenAiResponses, body);
        let error = decode_request(Protocol::OpenAiResponses, &parsed, stream).unwrap_err();
        assert_eq!(error.conversion(), expected, "{body}");
    }

    // A known field from another conversation protocol is not an unknown
    // client extension: it keeps the explicit refused-field classification.
    let (parsed, _) = snapshot(
        Protocol::OpenAiChat,
        r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"input":"q"}"#,
    );
    let error = decode_request(Protocol::OpenAiChat, &parsed, false).unwrap_err();
    assert_eq!(error.conversion(), AdapterConversion::UnsupportedField);
    assert_eq!(error.field(), Some("input"));

    let (parsed, _) = snapshot(
        Protocol::OpenAiResponses,
        r#"{"model":"wire","input":"q","max_tokens":8}"#,
    );
    let error = decode_request(Protocol::OpenAiResponses, &parsed, false).unwrap_err();
    assert_eq!(error.conversion(), AdapterConversion::UnsupportedField);
    assert_eq!(error.field(), Some("max_tokens"));

    let (parsed, _) = snapshot(
        Protocol::AnthropicMessages,
        r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}],"stream_options":{}}"#,
    );
    let error = decode_request(Protocol::AnthropicMessages, &parsed, false).unwrap_err();
    assert_eq!(error.conversion(), AdapterConversion::Unsupported);
}

#[test]
fn context_management_siblings_are_stripped_from_the_replayed_object() {
    let body = r#"{"model":"wire","max_tokens":8,"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":{"type":"thinking_turns","value":2}}],"x_ctx":1},"messages":[{"role":"user","content":"q"}]}"#;
    let ir = decode(Protocol::AnthropicMessages, body);
    assert_eq!(
        paths(&ir),
        vec!["/context_management/x_ctx".to_owned()],
        "the edit members stay opaque"
    );
    let converted = convert(
        Protocol::AnthropicMessages,
        Protocol::AnthropicMessages,
        body,
    );
    let value: Value = serde_json::from_slice(&converted.body).unwrap();
    assert!(value["context_management"].get("x_ctx").is_none());
    assert_eq!(value["context_management"]["edits"][0]["keep"]["value"], 2);
}

#[test]
fn opaque_payloads_stay_raw_and_messages_metadata_reports_siblings() {
    let chat = r#"{"model":"wire","messages":[
        {"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{\"x_unknown\":1}"}}]},
        {"role":"tool","tool_call_id":"c","content":"ok"}
    ],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"x_unknown":{"type":"string"}}}}}],"metadata":{"x_unknown":1}}"#;
    let ir = decode(Protocol::OpenAiChat, chat);
    assert!(
        ir.unknown_fields().is_empty(),
        "opaque values and opaque Chat metadata are not protocol-owned"
    );
    let converted = convert(Protocol::OpenAiChat, Protocol::OpenAiResponses, chat);
    assert_eq!(
        converted.losses.count(RequestLoss::UnknownField),
        0,
        "no synthetic unknown loss"
    );
    let value: Value = serde_json::from_slice(&converted.body).unwrap();
    assert_eq!(
        value["input"][0]["arguments"],
        Value::String("{\"x_unknown\":1}".into())
    );
    assert_eq!(
        value["tools"][0]["parameters"]["properties"]["x_unknown"]["type"],
        "string"
    );
    assert_eq!(value["metadata"]["x_unknown"], 1);

    // Messages metadata is protocol-owned: it names only `user_id`. Unknown
    // siblings are accepted, dropped and reported without a value.
    let messages = r#"{"model":"wire","max_tokens":8,"metadata":{"user_id":"u1","configured":{"x_secret":"SECRET_VALUE"},"x_free":1},"messages":[
        {"role":"assistant","content":[{"type":"tool_use","id":"c","name":"lookup","input":{"x_unknown":1}}]},
        {"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"ok"}]}
    ]}"#;
    assert_unknown_parity(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        messages,
        &["/metadata/configured", "/metadata/x_free"],
    );
    let ir = decode(Protocol::AnthropicMessages, messages);
    assert_eq!(ir.safety_identifier.as_deref(), Some("u1"));
    for path in paths(&ir) {
        assert!(!path.contains("SECRET_VALUE"), "values never enter paths");
    }
    let converted = convert(Protocol::AnthropicMessages, Protocol::OpenAiChat, messages);
    let value: Value = serde_json::from_slice(&converted.body).unwrap();
    let arguments = value["messages"][0]["tool_calls"][0]["function"]["arguments"]
        .as_str()
        .unwrap();
    assert_eq!(
        serde_json::from_str::<Value>(arguments).unwrap(),
        serde_json::json!({"x_unknown": 1})
    );
    assert_eq!(value["safety_identifier"], "u1");
    assert!(value.get("metadata").is_none(), "siblings are not emitted");
}

#[test]
fn target_overlays_are_not_counted_as_inbound_unknown_fields() {
    let body = r#"{"model":"wire","messages":[{"role":"user","content":"q"}]}"#;
    let (snapshot, stream) = snapshot(Protocol::OpenAiChat, body);
    let mut overrides = BodyOverrides::new();
    overrides.insert("x_overlay", "1".into());
    let (_, public) = options(stream, &overrides);
    let mut out = Vec::new();
    let outcome = encode_public_request(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        &snapshot,
        &public,
        &mut out,
    )
    .expect("overlay converts");
    assert!(outcome.unknown_fields.is_empty());
    assert_eq!(outcome.losses.count(RequestLoss::UnknownField), 0);
    let value: Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(value["x_overlay"], 1);
}

#[test]
fn unknown_members_do_not_mask_malformed_known_shapes() {
    for (source, body) in [
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","x_top":1,"messages":[{"role":"user"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}},{"type":"text"}]}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","x_top":1,"input":[{"role":"user","content":7}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","x_top":1,"max_tokens":8,"messages":[{"role":"user","content":7}]}"#,
        ),
    ] {
        let (snapshot, stream) = snapshot(source, body);
        assert!(
            decode_request(source, &snapshot, stream).is_err(),
            "{source:?} accepted a malformed known member: {body}"
        );
    }
}

#[test]
fn clean_requests_keep_the_direct_lane_and_no_unknown_loss() {
    for (source, target, body) in [
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":8,"metadata":{"user_id":"u1"},"messages":[{"role":"user","content":"q"}]}"#,
        ),
    ] {
        let (snapshot, stream) = snapshot(source, body);
        let overrides = BodyOverrides::new();
        let (_, public) = options(stream, &overrides);
        let mut out = Vec::new();
        let outcome =
            encode_public_request(source, target, &snapshot, &public, &mut out).expect("clean");
        assert!(outcome.direct, "{source:?} stayed on the direct lane");
        assert!(outcome.unknown_fields.is_empty());
        assert_eq!(outcome.losses.count(RequestLoss::UnknownField), 0);
    }
}

#[test]
fn responses_raw_passthrough_strips_only_unknown_top_level_names() {
    let body = r#"{"model":"build","stream":false,"temperature":1.0000000000000000000001,"input":[{"role":"user","content":[{"type":"input_text","text":"q"}],"x_nested":1}],"x_vendor":{"a":1},"metadata":{"n":1}}"#;
    let (snapshot, _) = snapshot(Protocol::OpenAiResponses, body);
    let response =
        passthrough_responses_with_report(&snapshot, "wire-large", &BodyOverrides::new())
            .expect("passthrough");
    let text = std::str::from_utf8(&response.body).unwrap();
    assert!(!text.contains("x_vendor"), "{text}");
    assert!(
        text.contains("\"x_nested\":1"),
        "nested raw bytes stay: {text}"
    );
    assert!(
        text.contains("1.0000000000000000000001"),
        "numeric lexemes stay raw: {text}"
    );
    assert_eq!(response.unknown_fields.len(), 1);
    assert_eq!(response.unknown_fields[0].path, "/x_vendor");
    assert_eq!(
        passthrough_responses(&snapshot, "wire-large", &BodyOverrides::new()).unwrap(),
        response.body
    );
}
