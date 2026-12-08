// SPDX-License-Identifier: Apache-2.0
//! C2 request compatibility regressions.

use serde_json::{json, Value};
use sluice_protocol::adapter::AdapterConversion;
use sluice_protocol::cross_request::{
    convert_request, decode_request, encode_public_request, PublicRequestOptions,
    RequestConversionError, RequestIr, RequestLossCounts, RequestOptions, RequestView,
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
    decode_request(source, &snapshot, stream).unwrap()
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
    request: &RequestOptions<'_>,
) -> sluice_protocol::cross_request::ConvertedRequest {
    let (snapshot, _) = snapshot(source, body);
    convert_request(source, target, &snapshot, request).unwrap()
}

fn public(
    source: Protocol,
    target: Protocol,
    body: &str,
    request: &PublicRequestOptions<'_>,
) -> (
    Value,
    bool,
    sluice_protocol::cross_request::PublicRequestOutcome,
) {
    let (snapshot, _) = snapshot(source, body);
    let mut out = Vec::new();
    let outcome = encode_public_request(source, target, &snapshot, request, &mut out).unwrap();
    (
        serde_json::from_slice(&out).unwrap(),
        outcome.direct,
        outcome,
    )
}

fn roles(value: &Value, path: &str) -> Vec<String> {
    value[path]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(|item| item["role"].as_str().map(str::to_owned))
        .collect()
}

#[test]
fn messages_cache_control_drops_and_counts_on_direct_targets() {
    let body = r#"{"model":"wire","max_tokens":64,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"r","cache_control":{"type":"ephemeral"}}],"cache_control":{"type":"ephemeral"}}]}]}"#;
    let overrides = BodyOverrides::new();
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let stream = false;
        let (request, public_options) = options(stream, &overrides);
        let converted = convert(Protocol::AnthropicMessages, target, body, &request);
        let (view_value, direct, outcome) =
            public(Protocol::AnthropicMessages, target, body, &public_options);
        assert!(direct);
        assert_eq!(converted.losses.counts(), outcome.losses.counts());
        assert_eq!(converted.losses.counts().cache_control, 5);
        assert_eq!(
            serde_json::from_slice::<Value>(&converted.body).unwrap(),
            view_value
        );
    }
}

#[test]
fn metadata_user_id_is_an_overlay_fallback_only() {
    let body = r#"{"model":"wire","max_tokens":64,"metadata":{"user_id":"user-1"},"messages":[{"role":"user","content":"q"}]}"#;
    let ir = decode(Protocol::AnthropicMessages, body);
    assert_eq!(ir.safety_identifier.as_deref(), Some("user-1"));

    let overlaid = r#"{"model":"wire","max_tokens":64,"safety_identifier":"overlay","metadata":{"user_id":"user-1"},"messages":[{"role":"user","content":"q"}]}"#;
    let ir = decode(Protocol::AnthropicMessages, overlaid);
    assert_eq!(ir.safety_identifier.as_deref(), Some("overlay"));

    let explicit_null = r#"{"model":"wire","max_tokens":64,"safety_identifier":null,"metadata":{"user_id":"user-1"},"messages":[{"role":"user","content":"q"}]}"#;
    let ir = decode(Protocol::AnthropicMessages, explicit_null);
    assert_eq!(ir.safety_identifier, None);

    let invalid = r#"{"model":"wire","max_tokens":64,"safety_identifier":"overlay","metadata":{"user_id":7},"messages":[{"role":"user","content":"q"}]}"#;
    let (invalid_snapshot, stream) = snapshot(Protocol::AnthropicMessages, invalid);
    assert!(decode_request(Protocol::AnthropicMessages, &invalid_snapshot, stream).is_err());
    let overrides = BodyOverrides::new();
    let (_, public_options) = options(stream, &overrides);
    assert!(encode_public_request(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        &invalid_snapshot,
        &public_options,
        &mut Vec::new(),
    )
    .is_err());

    let (body_snapshot, stream) = snapshot(Protocol::AnthropicMessages, body);
    let mut removal = public_options.clone();
    let removed: &[&str] = &["safety_identifier"];
    removal.removed = removed;
    let mut out = Vec::new();
    encode_public_request(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        &body_snapshot,
        &removal,
        &mut out,
    )
    .unwrap();
    let value: Value = serde_json::from_slice(&out).unwrap();
    assert!(value.get("safety_identifier").is_none());
    let _ = stream;
}

#[test]
fn mid_history_system_stays_at_its_turn_boundary() {
    let body = r#"{"model":"wire","max_tokens":64,"messages":[{"role":"user","content":"one"},{"role":"system","content":"reminder"},{"role":"user","content":"two"}]}"#;
    let overrides = BodyOverrides::new();
    let stream = false;
    let (request, public_options) = options(stream, &overrides);
    let chat = convert(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        body,
        &request,
    );
    let chat_value: Value = serde_json::from_slice(&chat.body).unwrap();
    assert_eq!(chat_value["messages"][0]["role"], "user");
    assert_eq!(chat_value["messages"][1]["role"], "system");
    assert_eq!(chat_value["messages"][2]["role"], "user");

    let responses = convert(
        Protocol::AnthropicMessages,
        Protocol::OpenAiResponses,
        body,
        &request,
    );
    let responses_value: Value = serde_json::from_slice(&responses.body).unwrap();
    assert_eq!(roles(&responses_value, "input"), ["user", "system", "user"]);

    let (_, direct, _) = public(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        body,
        &public_options,
    );
    assert!(direct);
}

#[test]
fn output_config_format_maps_to_both_openai_wires() {
    let body = r#"{"model":"wire","max_tokens":64,"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}},"messages":[{"role":"user","content":"q"}]}"#;
    let overrides = BodyOverrides::new();
    let (request, public_options) = options(false, &overrides);
    let chat = convert(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        body,
        &request,
    );
    let chat_value: Value = serde_json::from_slice(&chat.body).unwrap();
    assert_eq!(chat_value["response_format"]["type"], "json_schema");
    assert_eq!(
        chat_value["response_format"]["json_schema"]["schema"]["type"],
        "object"
    );
    let responses = convert(
        Protocol::AnthropicMessages,
        Protocol::OpenAiResponses,
        body,
        &request,
    );
    let responses_value: Value = serde_json::from_slice(&responses.body).unwrap();
    assert_eq!(responses_value["text"]["format"]["type"], "json_schema");
    assert_eq!(
        responses_value["text"]["format"]["schema"]["type"],
        "object"
    );
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let (_, direct, _) = public(Protocol::AnthropicMessages, target, body, &public_options);
        assert!(direct);
    }
}

#[test]
fn codex_flat_text_format_is_accepted_and_round_trips() {
    let body = r#"{"model":"wire","stream":false,"input":"q","text":{"format":{"type":"json_schema","strict":true,"schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]},"name":"synthetic_result"}}}"#;
    let ir = decode(Protocol::OpenAiResponses, body);
    let format = ir.response_format.unwrap();
    assert_eq!(format.name, "synthetic_result");
    assert_eq!(format.strict, Some(true));
    let overrides = BodyOverrides::new();
    let (request, _) = options(false, &overrides);
    let chat = convert(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        body,
        &request,
    );
    let chat_value: Value = serde_json::from_slice(&chat.body).unwrap();
    assert_eq!(
        chat_value["response_format"]["json_schema"]["name"],
        "synthetic_result"
    );

    let emitted = convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"response_format":{"type":"json_schema","json_schema":{"name":"synthetic_result","schema":{"type":"object"},"strict":true}}}"#,
        &request,
    );
    let emitted_value: Value = serde_json::from_slice(&emitted.body).unwrap();
    let round_trip_body = json!({
        "model": "wire",
        "input": "q",
        "text": {"format": emitted_value["text"]["format"].clone()},
    });
    assert_eq!(
        decode(
            Protocol::OpenAiResponses,
            &serde_json::to_string(&round_trip_body).unwrap()
        )
        .response_format
        .unwrap()
        .name,
        "synthetic_result"
    );
}

#[test]
fn tool_result_error_flag_is_stripped_and_counted() {
    let body = r#"{"model":"wire","max_tokens":64,"messages":[{"role":"user","content":"use it"},{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"not found","is_error":true}]}]}"#;
    let overrides = BodyOverrides::new();
    let (request, public_options) = options(false, &overrides);
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let converted = convert(Protocol::AnthropicMessages, target, body, &request);
        assert_eq!(converted.losses.counts().tool_error, 1);
        assert!(!String::from_utf8_lossy(&converted.body).contains("is_error"));
        let (value, direct, outcome) =
            public(Protocol::AnthropicMessages, target, body, &public_options);
        assert!(direct);
        assert_eq!(outcome.losses.counts().tool_error, 1);
        assert_eq!(
            serde_json::from_slice::<Value>(&converted.body).unwrap(),
            value
        );
    }
}

#[test]
fn namespace_tools_flatten_with_a_reversible_map() {
    let body = r#"{"model":"wire","input":[{"type":"function_call","call_id":"c1","namespace":"synthetic_namespace","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"ok"}],"tools":[{"type":"namespace","name":"synthetic_namespace","description":"Synthetic namespace.","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}]}"#;
    let ir = decode(Protocol::OpenAiResponses, body);
    assert_eq!(
        ir.tool_names.restore("synthetic_namespace__lookup"),
        Some(("synthetic_namespace", "lookup"))
    );
    assert_eq!(ir.tools[0].name, "synthetic_namespace__lookup");
    let overrides = BodyOverrides::new();
    let (request, _) = options(false, &overrides);
    let chat = convert(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        body,
        &request,
    );
    assert_eq!(
        chat.tool_names.alias("synthetic_namespace", "lookup"),
        Some("synthetic_namespace__lookup")
    );
    let chat_value: Value = serde_json::from_slice(&chat.body).unwrap();
    assert_eq!(
        chat_value["messages"][0]["tool_calls"][0]["function"]["name"],
        "synthetic_namespace__lookup"
    );
}

#[test]
fn compaction_is_dropped_counted_and_keeps_system_order() {
    let body = r#"{"model":"wire","input":[{"type":"compaction","id":null,"encrypted_content":"synthetic-ciphertext"},{"type":"message","role":"system","content":"sys"},{"type":"message","role":"user","content":"q"}]}"#;
    let ir = decode(Protocol::OpenAiResponses, body);
    assert_eq!(ir.system.len(), 1);
    assert_eq!(ir.messages.len(), 1);
    let overrides = BodyOverrides::new();
    let (request, public_options) = options(false, &overrides);
    for target in [Protocol::OpenAiChat, Protocol::AnthropicMessages] {
        let converted = convert(Protocol::OpenAiResponses, target, body, &request);
        assert_eq!(converted.losses.counts().compaction, 1);
        let (value, direct, outcome) =
            public(Protocol::OpenAiResponses, target, body, &public_options);
        assert!(direct);
        assert_eq!(outcome.losses.counts().compaction, 1);
        assert_eq!(
            serde_json::from_slice::<Value>(&converted.body).unwrap(),
            value
        );
        match target {
            Protocol::OpenAiChat => {
                assert!(value["messages"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .any(|message| message["role"] == "system" && message["content"] == "sys"));
            }
            Protocol::AnthropicMessages => {
                assert_eq!(value["system"], "sys");
            }
            _ => unreachable!(),
        }
        assert!(value["messages"]
            .as_array()
            .unwrap()
            .iter()
            .any(|message| message["role"] == "user"));
    }
}

#[test]
fn prompt_cache_controls_preserve_or_drop_by_wire() {
    let body = r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"prompt_cache_options":{"mode":"explicit","ttl":"30m"},"prompt_cache_retention":"24h"}"#;
    let overrides = BodyOverrides::new();
    let (request, _) = options(false, &overrides);
    let responses = convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        body,
        &request,
    );
    let responses_value: Value = serde_json::from_slice(&responses.body).unwrap();
    assert_eq!(responses_value["prompt_cache_options"]["mode"], "explicit");
    assert_eq!(responses_value["prompt_cache_options"]["ttl"], "30m");
    assert_eq!(responses_value["prompt_cache_retention"], "24h");
    assert!(responses.losses.is_empty());

    let messages = convert(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        body,
        &request,
    );
    let expected = RequestLossCounts {
        prompt_cache_options: 2,
        prompt_cache_retention: 1,
        ..RequestLossCounts::default()
    };
    assert_eq!(messages.losses.counts(), expected);
    assert!(messages.losses.hint_field);
}

#[test]
fn semantic_unsupported_fields_stay_field_shaped() {
    let overrides = BodyOverrides::new();
    let (_, public_options) = options(false, &overrides);
    let web =
        r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"web_search_options":{}}"#;
    let (web_snapshot, _) = snapshot(Protocol::OpenAiChat, web);
    let error = decode_request(Protocol::OpenAiChat, &web_snapshot, false).unwrap_err();
    assert_eq!(error.conversion(), AdapterConversion::UnsupportedField);
    assert_eq!(error.field(), Some("web_search_options"));
    assert!(encode_public_request(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        &web_snapshot,
        &public_options,
        &mut Vec::new(),
    )
    .is_err());

    let reference = r#"{"model":"wire","item_reference":"item-1","input":"q"}"#;
    let (reference_snapshot, _) = snapshot(Protocol::OpenAiResponses, reference);
    let error = decode_request(Protocol::OpenAiResponses, &reference_snapshot, false).unwrap_err();
    assert_eq!(error.conversion(), AdapterConversion::UnsupportedField);
    assert_eq!(error.field(), Some("item_reference"));
}

#[test]
fn public_negative_metadata_parity_matches_the_owned_decoder() {
    let body = r#"{"model":"wire","max_tokens":64,"safety_identifier":"overlay","metadata":{"user_id":{}},"messages":[{"role":"user","content":"q"}]}"#;
    let (snapshot, stream) = snapshot(Protocol::AnthropicMessages, body);
    let owned = decode_request(Protocol::AnthropicMessages, &snapshot, stream).unwrap_err();
    assert_eq!(owned.conversion(), AdapterConversion::Invalid);
    let overrides = BodyOverrides::new();
    let (_, public_options) = options(stream, &overrides);
    let failure = encode_public_request(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        &snapshot,
        &public_options,
        &mut Vec::new(),
    )
    .unwrap_err();
    assert_eq!(failure.error, RequestConversionError::InvalidBody);
    let view = RequestView::build(Protocol::AnthropicMessages, &snapshot);
    assert!(view.is_err());
}

#[test]
fn prompt_cache_options_count_is_per_dropped_member() {
    let body = r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"prompt_cache_options":{"mode":"explicit","ttl":"12h","comparison_response_id":"r1"}}"#;
    let overrides = BodyOverrides::new();
    let (request, _) = options(false, &overrides);
    let chat = convert(Protocol::OpenAiChat, Protocol::OpenAiChat, body, &request);
    let counts = chat.losses.counts();
    // Chat carries mode and 30m only; the other two members are dropped.
    assert_eq!(counts.prompt_cache_options, 2);
    let value: Value = serde_json::from_slice(&chat.body).unwrap();
    assert_eq!(value["prompt_cache_options"]["mode"], "explicit");
    assert!(value["prompt_cache_options"].get("ttl").is_none());
}
