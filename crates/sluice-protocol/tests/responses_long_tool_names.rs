// SPDX-License-Identifier: Apache-2.0
//! Responses namespace tools whose flattened alias exceeds 64 bytes keep the
//! shared deterministic shortening and restore their exact namespace/name pair.
//! Every body here is synthetic: model `wire`, made-up names and plain text.

use serde_json::{json, Value};
use sluice_protocol::cross_request::{
    convert_request, decode_request, encode_public_request, prepare_public_request,
    PublicRequestOptions, RequestConversionError, RequestOptions, RequestPart, RequestToolChoice,
    RequestView,
};
use sluice_protocol::cross_response::translate_response_with_tool_names;
use sluice_protocol::response_events::{
    decode_response_events, encode_response_events_with_tool_names,
};
use sluice_protocol::snapshot::{BodyOverrides, RequestSnapshot, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::tool_names::{flatten_tool_name, valid_tool_name, ToolNameMap};
use sluice_protocol::Protocol;

const MODEL: &str = "wire";
const CAP: usize = SELECTED_REQUEST_MAX_BYTES;

fn long_namespace() -> String {
    "a".repeat(60)
}

fn long_prefix() -> String {
    "a".repeat(46)
}

fn request_options<'a>(
    overrides: &'a BodyOverrides,
) -> (RequestOptions<'a>, PublicRequestOptions<'a>) {
    (
        RequestOptions {
            model: MODEL,
            stream: false,
            body_stream: false,
            default_max_tokens: Some(64),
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
            stream: false,
            body_stream: false,
            default_max_tokens: Some(64),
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

#[test]
fn long_namespace_aliases_match_the_shared_known_answers() {
    let namespace = long_namespace();
    let prefix = long_prefix();

    assert_eq!(
        flatten_tool_name(&namespace, "bc"),
        Some(format!("{namespace}__bc")),
        "a 64-byte joined alias stays unchanged"
    );
    assert_eq!(
        flatten_tool_name(&namespace, "bcd"),
        Some(format!("{prefix}__6fa401d15eecb7e8")),
        "65-byte joined alias is prefix + __ + first 16 hex digits of sha256(namespace\\0name)"
    );
    assert_eq!(
        flatten_tool_name(&namespace, "bcdef"),
        Some(format!("{prefix}__86f606e732a4c3d5"))
    );
    assert_eq!(
        flatten_tool_name(&namespace, "bcdeg"),
        Some(format!("{prefix}__e0016b08efc368a0"))
    );

    // Same joined prefix, different suffix: the digest disambiguates them.
    let left = flatten_tool_name(&namespace, "bcdef").expect("left long alias");
    let right = flatten_tool_name(&namespace, "bcdeg").expect("right long alias");
    assert_ne!(left, right);
    assert_eq!(left.len(), 64);
    assert_eq!(right.len(), 64);
    assert_eq!(left[..46], right[..46]);
    assert!(valid_tool_name(&left));
    assert!(valid_tool_name(&right));

    // Component validation is unchanged: >64 joined names are shortened, but
    // an empty or >64 component or a non-function byte is still refused.
    assert_eq!(flatten_tool_name("", "lookup"), None);
    assert_eq!(flatten_tool_name("namespace", ""), None);
    assert_eq!(flatten_tool_name("bad namespace", "lookup"), None);
    assert_eq!(flatten_tool_name("namespace", "bad.name"), None);
    assert_eq!(flatten_tool_name(&"a".repeat(65), "bc"), None);
    assert_eq!(flatten_tool_name("namespace", &"b".repeat(65)), None);
    assert_eq!(
        flatten_tool_name(&"a".repeat(64), "bc"),
        Some(format!("{prefix}__40cef0f47863d2c4"))
    );
    assert_eq!(
        flatten_tool_name("namespace", "ok-name_1"),
        Some("namespace__ok-name_1".to_owned())
    );
}

#[test]
fn long_namespace_declarations_use_the_same_alias_on_every_request_path() {
    let namespace = long_namespace();
    let alias = format!("{}__6fa401d15eecb7e8", long_prefix());
    let body = json!({
        "model": MODEL,
        "input": "Use the synthetic long tool.",
        "tools": [{
            "type": "namespace",
            "name": namespace,
            "description": "Synthetic namespace.",
            "tools": [{
                "type": "function",
                "name": "bcd",
                "description": "Long namespaced synthetic tool.",
                "parameters": {
                    "type": "object",
                    "properties": {"id": {"type": "string"}}
                }
            }]
        }]
    })
    .to_string();
    let overrides = BodyOverrides::new();
    let (canonical_options, public_options) = request_options(&overrides);
    let (snapshot, _, stream) = RequestSnapshot::parse_selected(
        body.as_bytes(),
        Protocol::OpenAiResponses,
        SELECTED_REQUEST_MAX_BYTES,
    )
    .expect("long namespace request parses");
    assert!(!stream);

    let ir = decode_request(Protocol::OpenAiResponses, &snapshot, stream)
        .expect("long namespace request decodes");
    assert_eq!(ir.tools.len(), 1);
    assert_eq!(ir.tools[0].name, alias);
    assert_eq!(ir.tool_names.len(), 1);
    assert_eq!(
        ir.tool_names.restore(&alias),
        Some((namespace.as_str(), "bcd"))
    );
    assert_eq!(ir.tool_names.alias(&namespace, "bcd"), Some(alias.as_str()));
    assert_eq!(ir.tool_choice, None);

    for target in [Protocol::OpenAiChat, Protocol::AnthropicMessages] {
        let converted = convert_request(
            Protocol::OpenAiResponses,
            target,
            &snapshot,
            &canonical_options,
        )
        .expect("long namespace request converts");
        assert_eq!(converted.tool_names.len(), 1);
        assert_eq!(
            converted.tool_names.restore(&alias),
            Some((namespace.as_str(), "bcd"))
        );
        let canonical_value: Value =
            serde_json::from_slice(&converted.body).expect("converted body is JSON");

        let mut public_out = Vec::new();
        let public_outcome = encode_public_request(
            Protocol::OpenAiResponses,
            target,
            &snapshot,
            &public_options,
            &mut public_out,
        )
        .expect("public request conversion succeeds");
        let public_value: Value = serde_json::from_slice(&public_out).expect("public body is JSON");
        assert_eq!(public_value, canonical_value, "{target:?} bytes");
        assert_eq!(public_outcome.tool_names, converted.tool_names);

        let view = RequestView::build(Protocol::OpenAiResponses, &snapshot)
            .expect("long namespace public view");
        let plan = view
            .prepare(target, &public_options)
            .expect("long namespace plan");
        assert!(prepare_public_request(
            Protocol::OpenAiResponses,
            target,
            &snapshot,
            &public_options
        )
        .is_ok());
        let mut view_out = Vec::new();
        let view_outcome = plan
            .encode_into(&mut view_out, CAP)
            .expect("view plan encodes");
        let view_value: Value = serde_json::from_slice(&view_out).expect("view body is JSON");
        assert_eq!(view_value, canonical_value, "{target:?} view bytes");
        assert_eq!(view_outcome.tool_names, converted.tool_names);

        match target {
            Protocol::OpenAiChat => {
                assert_eq!(canonical_value["tools"][0]["function"]["name"], alias);
            }
            Protocol::AnthropicMessages => {
                assert_eq!(canonical_value["tools"][0]["name"], alias);
            }
            other => panic!("unexpected target {other:?}"),
        }
    }
}

#[test]
fn short_namespace_alias_colliding_with_an_existing_tool_is_rejected() {
    let colliding = json!({
        "model": MODEL,
        "input": "Use a synthetic tool.",
        "tools": [
            {
                "type": "function",
                "name": "synthetic_namespace__lookup",
                "parameters": {"type": "object"}
            },
            {
                "type": "namespace",
                "name": "synthetic_namespace",
                "tools": [{
                    "type": "function",
                    "name": "lookup",
                    "parameters": {"type": "object"}
                }]
            }
        ]
    })
    .to_string();
    let overrides = BodyOverrides::new();
    let (canonical_options, public_options) = request_options(&overrides);

    for body in [colliding, {
        json!({
            "model": MODEL,
            "input": "Use a synthetic tool.",
            "tools": [
                {
                    "type": "namespace",
                    "name": "synthetic_namespace",
                    "tools": [{
                        "type": "function",
                        "name": "lookup",
                        "parameters": {"type": "object"}
                    }]
                },
                {
                    "type": "function",
                    "name": "synthetic_namespace__lookup",
                    "parameters": {"type": "object"}
                }
            ]
        })
        .to_string()
    }] {
        let (snapshot, _, _) = RequestSnapshot::parse_selected(
            body.as_bytes(),
            Protocol::OpenAiResponses,
            SELECTED_REQUEST_MAX_BYTES,
        )
        .expect("colliding request parses");

        let error = convert_request(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &snapshot,
            &canonical_options,
        )
        .expect_err("short namespace alias must not collide silently")
        .error;
        match &error {
            RequestConversionError::UnsupportedFeature {
                field_shaped: true,
                field: Some(field),
                detail,
            } => {
                assert_eq!(field, "tools");
                assert!(!detail.is_empty());
            }
            other => panic!("expected a field-shaped refusal, got {other:?}"),
        }

        let mut out = Vec::new();
        let public_error = encode_public_request(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &snapshot,
            &public_options,
            &mut out,
        )
        .expect_err("public path must reject the collision")
        .error;
        assert_eq!(public_error, error);
        assert!(out.is_empty(), "a refused conversion appends no bytes");
    }
}

#[test]
fn nonstreaming_response_round_trip_restores_the_long_namespace_pair() {
    let namespace = long_namespace();
    let alias = format!("{}__6fa401d15eecb7e8", long_prefix());
    let mut names = ToolNameMap::default();
    assert!(names.insert(alias.clone(), namespace.clone(), "bcd".to_owned()));

    let chat_response = json!({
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
                    "id": "call_long",
                    "type": "function",
                    "function": {
                        "name": alias,
                        "arguments": "{\"id\":\"r1\"}"
                    }
                }]
            },
            "finish_reason": "tool_calls"
        }],
        "usage": {
            "prompt_tokens": 7,
            "completion_tokens": 3,
            "total_tokens": 10
        }
    });
    let responses = translate_response_with_tool_names(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        &chat_response,
        &names,
    )
    .expect("Chat response converts to Responses");
    let output = responses["output"].as_array().expect("responses output");
    assert_eq!(output.len(), 1);
    assert_eq!(output[0]["type"], "function_call");
    assert_eq!(output[0]["name"], "bcd");
    assert_eq!(output[0]["namespace"], namespace);
    assert_eq!(output[0]["call_id"], "call_long");
    assert_eq!(output[0]["arguments"], "{\"id\":\"r1\"}");
    assert_eq!(responses["status"], "completed");
    assert!(
        !responses.to_string().contains(&alias),
        "the flat alias must not leak to the Responses client"
    );

    // The production non-stream encoder entry point carries the same map.
    let chat_raw = serde_json::to_vec(&chat_response).expect("chat response JSON");
    let events =
        decode_response_events(Protocol::OpenAiChat, &chat_raw).expect("strict Chat decode");
    let encoded =
        encode_response_events_with_tool_names(Protocol::OpenAiResponses, &events, &names)
            .expect("Responses encode with names");
    let encoded: Value = serde_json::from_slice(&encoded).expect("encoded response JSON");
    let output = encoded["output"].as_array().expect("encoded output");
    assert_eq!(output[0]["type"], "function_call");
    assert_eq!(output[0]["name"], "bcd");
    assert_eq!(output[0]["namespace"], namespace);
    assert_eq!(output[0]["call_id"], "call_long");

    let messages_response = json!({
        "id": "msg_synthetic",
        "type": "message",
        "role": "assistant",
        "model": MODEL,
        "content": [{
            "type": "tool_use",
            "id": "call_long",
            "name": alias,
            "input": {"id": "r1"}
        }],
        "stop_reason": "tool_use",
        "usage": {
            "input_tokens": 7,
            "output_tokens": 3
        }
    });
    let responses = translate_response_with_tool_names(
        Protocol::AnthropicMessages,
        Protocol::OpenAiResponses,
        &messages_response,
        &names,
    )
    .expect("Messages response converts to Responses");
    let output = responses["output"].as_array().expect("responses output");
    assert_eq!(output.len(), 1);
    assert_eq!(output[0]["type"], "function_call");
    assert_eq!(output[0]["name"], "bcd");
    assert_eq!(output[0]["namespace"], namespace);
    assert_eq!(output[0]["call_id"], "call_long");
    assert!(
        !responses.to_string().contains(&alias),
        "the flat alias must not leak to the Responses client"
    );
}

#[test]
fn next_request_replays_the_long_namespace_call_and_result_with_the_same_alias() {
    let namespace = long_namespace();
    let alias = format!("{}__6fa401d15eecb7e8", long_prefix());
    let body = json!({
        "model": MODEL,
        "input": [
            {"role": "user", "content": "Find the synthetic record."},
            {
                "type": "function_call",
                "call_id": "call_long",
                "namespace": namespace,
                "name": "bcd",
                "arguments": "{\"id\":\"r1\"}"
            },
            {
                "type": "function_call_output",
                "call_id": "call_long",
                "output": "found"
            },
            {"role": "user", "content": "Summarize."}
        ],
        "tool_choice": {
            "type": "function",
            "namespace": namespace,
            "name": "bcd"
        },
        "tools": [{
            "type": "namespace",
            "name": namespace,
            "description": "Synthetic namespace.",
            "tools": [{
                "type": "function",
                "name": "bcd",
                "description": "Long namespaced synthetic tool.",
                "parameters": {"type": "object"}
            }]
        }]
    })
    .to_string();
    let overrides = BodyOverrides::new();
    let (canonical_options, public_options) = request_options(&overrides);
    let (snapshot, _, stream) = RequestSnapshot::parse_selected(
        body.as_bytes(),
        Protocol::OpenAiResponses,
        SELECTED_REQUEST_MAX_BYTES,
    )
    .expect("replayed long namespace request parses");

    let ir = decode_request(Protocol::OpenAiResponses, &snapshot, stream)
        .expect("replayed long namespace request decodes");
    assert_eq!(ir.tool_choice, Some(RequestToolChoice::Tool(alias.clone())));
    let calls: Vec<_> = ir
        .messages
        .iter()
        .flat_map(|message| &message.parts)
        .filter_map(|part| match part {
            RequestPart::ToolCall(call) => Some(call),
            _ => None,
        })
        .collect();
    assert_eq!(calls.len(), 1);
    assert_eq!(calls[0].id, "call_long");
    assert_eq!(calls[0].name, alias);
    let results: Vec<_> = ir
        .messages
        .iter()
        .flat_map(|message| &message.parts)
        .filter_map(|part| match part {
            RequestPart::ToolResult(result) => Some(result),
            _ => None,
        })
        .collect();
    assert_eq!(results.len(), 1);
    assert_eq!(results[0].call_id, "call_long");

    for target in [Protocol::OpenAiChat, Protocol::AnthropicMessages] {
        let converted = convert_request(
            Protocol::OpenAiResponses,
            target,
            &snapshot,
            &canonical_options,
        )
        .expect("replayed long namespace request converts");
        assert_eq!(
            converted.tool_names.restore(&alias),
            Some((namespace.as_str(), "bcd"))
        );
        let value: Value = serde_json::from_slice(&converted.body).expect("converted JSON");

        let mut public_out = Vec::new();
        let public_outcome = encode_public_request(
            Protocol::OpenAiResponses,
            target,
            &snapshot,
            &public_options,
            &mut public_out,
        )
        .expect("public replay conversion succeeds");
        assert_eq!(
            serde_json::from_slice::<Value>(&public_out).expect("public JSON"),
            value
        );
        assert_eq!(public_outcome.tool_names, converted.tool_names);

        match target {
            Protocol::OpenAiChat => {
                assert_eq!(value["tools"][0]["function"]["name"], alias);
                assert_eq!(
                    value["tool_choice"],
                    json!({"type": "function", "function": {"name": alias}})
                );
                let messages = value["messages"].as_array().expect("chat messages");
                let assistant = messages
                    .iter()
                    .find(|message| message["role"] == "assistant")
                    .expect("assistant tool call message");
                assert_eq!(assistant["tool_calls"][0]["function"]["name"], alias);
                assert_eq!(
                    assistant["tool_calls"][0]["function"]["arguments"],
                    "{\"id\":\"r1\"}"
                );
                let tool = messages
                    .iter()
                    .find(|message| message["role"] == "tool")
                    .expect("tool result message");
                assert_eq!(tool["tool_call_id"], "call_long");
                assert_eq!(tool["content"], "found");
            }
            Protocol::AnthropicMessages => {
                assert_eq!(value["tools"][0]["name"], alias);
                assert_eq!(value["tool_choice"], json!({"type": "tool", "name": alias}));
                let blocks: Vec<&Value> = value["messages"]
                    .as_array()
                    .expect("messages array")
                    .iter()
                    .flat_map(|message| message["content"].as_array().expect("content array"))
                    .collect();
                let tool_use = blocks
                    .iter()
                    .find(|block| block["type"] == "tool_use")
                    .expect("tool_use block");
                assert_eq!(tool_use["id"], "call_long");
                assert_eq!(tool_use["name"], alias);
                let tool_result = blocks
                    .iter()
                    .find(|block| block["type"] == "tool_result")
                    .expect("tool_result block");
                assert_eq!(tool_result["tool_use_id"], "call_long");
            }
            other => panic!("unexpected target {other:?}"),
        }
    }
}

#[test]
fn long_namespace_custom_child_keeps_its_alias_and_custom_item() {
    let namespace = long_namespace();
    let alias = format!("{}__86f606e732a4c3d5", long_prefix());
    let body = json!({
        "model": MODEL,
        "input": "Synthetic question.",
        "tools": [{
            "type": "namespace",
            "name": namespace,
            "tools": [{
                "type": "custom",
                "name": "bcdef",
                "description": "Long namespaced custom child.",
                "format": {"type": "text"}
            }]
        }]
    })
    .to_string();
    let overrides = BodyOverrides::new();
    let (canonical_options, public_options) = request_options(&overrides);
    let (snapshot, _, _) = RequestSnapshot::parse_selected(
        body.as_bytes(),
        Protocol::OpenAiResponses,
        SELECTED_REQUEST_MAX_BYTES,
    )
    .expect("long custom namespace request parses");
    let converted = convert_request(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        &snapshot,
        &canonical_options,
    )
    .expect("long custom namespace request converts");
    let value: Value = serde_json::from_slice(&converted.body).expect("converted JSON");
    assert_eq!(value["tools"][0]["function"]["name"], alias);
    assert_eq!(
        converted.tool_names.restore_custom(&alias),
        Some((namespace.as_str(), "bcdef"))
    );
    let mut public_out = Vec::new();
    let public_outcome = encode_public_request(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        &snapshot,
        &public_options,
        &mut public_out,
    )
    .expect("public custom conversion succeeds");
    assert_eq!(
        serde_json::from_slice::<Value>(&public_out).expect("public JSON"),
        value
    );
    assert_eq!(public_outcome.tool_names, converted.tool_names);

    let chat_response = json!({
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
                    "function": {
                        "name": alias,
                        "arguments": "{\"input\":\"free form\"}"
                    }
                }]
            },
            "finish_reason": "tool_calls"
        }]
    });
    let responses = translate_response_with_tool_names(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        &chat_response,
        &converted.tool_names,
    )
    .expect("custom Chat response converts to Responses");
    let output = responses["output"].as_array().expect("responses output");
    assert_eq!(output.len(), 1);
    assert_eq!(output[0]["type"], "custom_tool_call");
    assert_eq!(output[0]["name"], "bcdef");
    assert_eq!(output[0]["namespace"], namespace);
    assert_eq!(output[0]["call_id"], "call_custom");
    assert_eq!(output[0]["input"], "free form");
    assert!(output[0].get("arguments").is_none());
    assert!(!responses.to_string().contains(&alias));
}
