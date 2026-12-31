// SPDX-License-Identifier: Apache-2.0
//! Long ordinary Messages tool names (65–128 bytes) shortened for Chat and
//! Responses targets share one alias across declarations, a selected named
//! tool_choice and replayed tool_use history, and restore on the response
//! path. Every body here is synthetic: model `wire`, made-up names and plain
//! text.

use serde_json::{json, Value};
use sluice_protocol::cross_request::{
    convert_request, convert_request_legacy, decode_request, encode_public_request,
    encode_request_value, prepare_public_request, PublicRequestOptions, RequestConversionError,
    RequestOptions, RequestView,
};
use sluice_protocol::cross_response::translate_response_with_tool_names;
use sluice_protocol::cross_stream::{ParsedFrame, StreamTranslator};
use sluice_protocol::response_events::{
    decode_response_events, encode_response_events_with_tool_names,
};
use sluice_protocol::snapshot::{BodyOverrides, RequestSnapshot, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::tool_names::{
    plain_tool_name_needs_alias, shorten_plain_tool_name, valid_tool_name, ToolNameMap,
};
use sluice_protocol::Protocol;

const MODEL: &str = "wire";
const CAP: usize = SELECTED_REQUEST_MAX_BYTES;

fn long_name(len: usize) -> String {
    format!("{}z", "a".repeat(len - 1))
}

fn alias65() -> String {
    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa__71f3440944b8e33f".to_owned()
}

fn alias73() -> String {
    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa__a49d4dcc45867386".to_owned()
}

fn alias128() -> String {
    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa__a2d1f3fe71084117".to_owned()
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

fn parse_snapshot(body: &[u8], source: Protocol) -> RequestSnapshot<'static> {
    let bytes: &'static [u8] = Box::leak(body.to_vec().into_boxed_slice());
    RequestSnapshot::parse_selected(bytes, source, CAP)
        .expect("synthetic request parses")
        .0
}

#[test]
fn plain_vectors_and_predicate_boundaries_are_exact() {
    let prefix = "a".repeat(46);
    assert_eq!(shorten_plain_tool_name(&long_name(64)), None);
    assert!(!plain_tool_name_needs_alias(&long_name(64)));
    for (len, expected) in [(65, alias65()), (73, alias73()), (128, alias128())] {
        let name = long_name(len);
        assert!(plain_tool_name_needs_alias(&name));
        let alias = shorten_plain_tool_name(&name).expect("long valid ordinary name shortens");
        assert_eq!(alias, expected);
        assert_eq!(alias.len(), 64);
        assert_eq!(&alias[..46], prefix);
        assert!(valid_tool_name(&alias));
    }

    for name in [
        long_name(129),
        format!("{}.", "a".repeat(64)),
        "é".repeat(40),
        format!("{}é{}", "a".repeat(46), "é".repeat(20)),
    ] {
        assert!(!plain_tool_name_needs_alias(&name), "{}", name.len());
        assert_eq!(shorten_plain_tool_name(&name), None);
    }
}

#[test]
fn plain_alias_map_records_keep_namespaced_and_custom_records_unchanged() {
    let long = long_name(65);
    let alias = alias65();
    let mut map = ToolNameMap::default();
    assert!(map.insert(alias.clone(), String::new(), long.clone()));
    assert!(!map.insert(alias.clone(), String::new(), long.clone()));
    assert_eq!(map.alias("", &long), Some(alias.as_str()));
    assert_eq!(map.restore(&alias), Some(("", long.as_str())));
    assert_eq!(map.restore_plain(&alias), Some(long.as_str()));
    assert!(!map.is_custom(&alias));
    assert_eq!(map.restore_custom(&alias), None);

    assert!(map.insert(
        "synthetic_namespace__lookup".into(),
        "synthetic_namespace".into(),
        "lookup".into()
    ));
    assert_eq!(
        map.restore_plain("synthetic_namespace__lookup"),
        None,
        "a namespaced record is not a plain ordinary alias"
    );
    assert_eq!(
        map.restore("synthetic_namespace__lookup"),
        Some(("synthetic_namespace", "lookup"))
    );

    assert!(map.insert_custom(
        "synthetic_custom".into(),
        String::new(),
        "synthetic_custom".into()
    ));
    assert_eq!(map.restore_plain("synthetic_custom"), None);
    assert_eq!(
        map.restore_custom("synthetic_custom"),
        Some(("", "synthetic_custom"))
    );
    assert!(map.is_custom("synthetic_custom"));
}

fn long_history_body() -> Vec<u8> {
    let long65 = long_name(65);
    let long73 = long_name(73);
    let long128 = long_name(128);
    json!({
        "model": MODEL,
        "max_tokens": 64,
        "tools": [
            {"name": long65, "input_schema": {"type": "object"}},
            {"name": long73, "input_schema": {"type": "object"}},
            {"name": "plain_tool", "input_schema": {"type": "object"}}
        ],
        "tool_choice": {"type": "tool", "name": long65},
        "messages": [
            {"role": "user", "content": "Use the synthetic tools."},
            {"role": "assistant", "content": [
                {"type": "tool_use", "id": "call_long", "name": long65, "input": {"id": "r1"}}
            ]},
            {"role": "user", "content": [
                {"type": "tool_result", "tool_use_id": "call_long", "content": "first"}
            ]},
            {"role": "assistant", "content": [
                {"type": "tool_use", "id": "call_hist", "name": long128, "input": {}}
            ]},
            {"role": "user", "content": [
                {"type": "tool_result", "tool_use_id": "call_hist", "content": "second"}
            ]}
        ]
    })
    .to_string()
    .into_bytes()
}

#[test]
fn request_fronts_share_aliases_across_declaration_choice_and_history() {
    let long65 = long_name(65);
    let long73 = long_name(73);
    let long128 = long_name(128);
    let body = long_history_body();
    let overrides = BodyOverrides::new();
    let (canonical_options, public_options) = request_options(&overrides);
    let snapshot = parse_snapshot(&body, Protocol::AnthropicMessages);

    // Low-level decode/encode stay wire-only and do not invent aliases.
    let raw_ir = decode_request(Protocol::AnthropicMessages, &snapshot, false)
        .expect("Messages request decodes");
    assert_eq!(raw_ir.tools[0].name, long65);
    assert_eq!(raw_ir.tools[1].name, long73);
    assert!(raw_ir.tool_names.is_empty());
    let wire_only = encode_request_value(
        Protocol::OpenAiChat,
        &raw_ir,
        MODEL,
        &BodyOverrides::default(),
    )
    .expect("wire-only encode");
    assert_eq!(wire_only["tools"][0]["function"]["name"], long65);

    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let converted = convert_request(
            Protocol::AnthropicMessages,
            target,
            &snapshot,
            &canonical_options,
        )
        .expect("long Messages request converts");
        assert_eq!(converted.tool_names.len(), 3);
        assert_eq!(
            converted.tool_names.restore(&alias65()),
            Some(("", long65.as_str()))
        );
        assert_eq!(
            converted.tool_names.restore(&alias73()),
            Some(("", long73.as_str()))
        );
        assert_eq!(
            converted.tool_names.restore(&alias128()),
            Some(("", long128.as_str()))
        );
        assert_eq!(
            converted.tool_names.alias("", &long65),
            Some(alias65().as_str())
        );
        let value: Value = serde_json::from_slice(&converted.body).expect("target JSON");
        let text = serde_json::to_string(&value).expect("target text");
        assert!(!text.contains(&long65));
        assert!(!text.contains(&long73));
        assert!(!text.contains(&long128));

        let mut public_out = Vec::new();
        let public_outcome = encode_public_request(
            Protocol::AnthropicMessages,
            target,
            &snapshot,
            &public_options,
            &mut public_out,
        )
        .expect("public conversion succeeds");
        assert!(
            !public_outcome.direct,
            "long names take canonical alias pass"
        );
        let public_value: Value = serde_json::from_slice(&public_out).expect("public target JSON");
        assert_eq!(public_value, value);
        assert_eq!(public_outcome.tool_names, converted.tool_names);

        let plan = prepare_public_request(
            Protocol::AnthropicMessages,
            target,
            &snapshot,
            &public_options,
        )
        .expect("public plan succeeds");
        let mut plan_out = Vec::new();
        let plan_outcome = plan.encode_into(&mut plan_out, CAP).expect("plan encodes");
        assert_eq!(
            serde_json::from_slice::<Value>(&plan_out).expect("plan target JSON"),
            value
        );
        assert_eq!(plan_outcome.tool_names, converted.tool_names);

        let view =
            RequestView::build(Protocol::AnthropicMessages, &snapshot).expect("public view builds");
        let view_plan = view.prepare(target, &public_options).expect("view plan");
        let mut view_out = Vec::new();
        let view_outcome = view_plan
            .encode_into(&mut view_out, CAP)
            .expect("view plan encodes");
        assert_eq!(
            serde_json::from_slice::<Value>(&view_out).expect("view target JSON"),
            value
        );
        assert_eq!(view_outcome.tool_names, converted.tool_names);

        match target {
            Protocol::OpenAiChat => {
                assert_eq!(value["tools"][0]["function"]["name"], alias65());
                assert_eq!(value["tools"][1]["function"]["name"], alias73());
                assert_eq!(value["tools"][2]["function"]["name"], "plain_tool");
                assert_eq!(
                    value["tool_choice"],
                    json!({"type": "function", "function": {"name": alias65()}})
                );
                let messages = value["messages"].as_array().expect("chat messages");
                let first = messages
                    .iter()
                    .find(|message| message["role"] == "assistant")
                    .expect("first assistant call");
                assert_eq!(first["tool_calls"][0]["function"]["name"], alias65());
                let second = messages
                    .iter()
                    .filter(|message| message["role"] == "assistant")
                    .nth(1)
                    .expect("second assistant call");
                assert_eq!(second["tool_calls"][0]["function"]["name"], alias128());
                assert_eq!(messages[2]["tool_call_id"], "call_long");
                assert_eq!(messages[4]["tool_call_id"], "call_hist");
            }
            Protocol::OpenAiResponses => {
                assert_eq!(value["tools"][0]["name"], alias65());
                assert_eq!(value["tools"][1]["name"], alias73());
                assert_eq!(value["tools"][2]["name"], "plain_tool");
                assert_eq!(
                    value["tool_choice"],
                    json!({"type": "function", "name": alias65()})
                );
                let input = value["input"].as_array().expect("responses input");
                let calls: Vec<&Value> = input
                    .iter()
                    .filter(|item| item["type"] == "function_call")
                    .collect();
                assert_eq!(calls.len(), 2);
                assert_eq!(calls[0]["name"], alias65());
                assert_eq!(calls[0]["call_id"], "call_long");
                assert_eq!(calls[1]["name"], alias128());
                assert_eq!(calls[1]["call_id"], "call_hist");
                let outputs: Vec<&Value> = input
                    .iter()
                    .filter(|item| item["type"] == "function_call_output")
                    .collect();
                assert_eq!(outputs[0]["call_id"], "call_long");
                assert_eq!(outputs[1]["call_id"], "call_hist");
            }
            other => panic!("unexpected target {other:?}"),
        }
    }
}

#[test]
fn history_only_and_choice_only_long_names_use_the_same_alias() {
    let long65 = long_name(65);
    let long128 = long_name(128);
    let body = json!({
        "model": MODEL,
        "max_tokens": 64,
        "tool_choice": {"type": "tool", "name": long65},
        "messages": [
            {"role": "user", "content": "Use a replayed synthetic tool."},
            {"role": "assistant", "content": [
                {"type": "tool_use", "id": "call_hist", "name": long128, "input": {}}
            ]},
            {"role": "user", "content": [
                {"type": "tool_result", "tool_use_id": "call_hist", "content": "Synthetic result."}
            ]}
        ]
    })
    .to_string()
    .into_bytes();
    let overrides = BodyOverrides::new();
    let (options, public_options) = request_options(&overrides);
    let snapshot = parse_snapshot(&body, Protocol::AnthropicMessages);

    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let converted = convert_request(Protocol::AnthropicMessages, target, &snapshot, &options)
            .expect("history-only and choice-only long names convert");
        assert_eq!(converted.tool_names.len(), 2);
        assert_eq!(
            converted.tool_names.restore(&alias65()),
            Some(("", long65.as_str()))
        );
        assert_eq!(
            converted.tool_names.restore(&alias128()),
            Some(("", long128.as_str()))
        );
        let value: Value = serde_json::from_slice(&converted.body).expect("target JSON");
        let choice_name = match target {
            Protocol::OpenAiChat => &value["tool_choice"]["function"]["name"],
            Protocol::OpenAiResponses => &value["tool_choice"]["name"],
            other => panic!("unexpected target {other:?}"),
        };
        assert_eq!(choice_name, &json!(alias65()));
        let call_name = match target {
            Protocol::OpenAiChat => &value["messages"][1]["tool_calls"][0]["function"]["name"],
            Protocol::OpenAiResponses => value["input"]
                .as_array()
                .expect("responses input")
                .iter()
                .find(|item| item["type"] == "function_call")
                .map(|item| &item["name"])
                .expect("function call"),
            other => panic!("unexpected target {other:?}"),
        };
        assert_eq!(call_name, &json!(alias128()));

        let mut out = Vec::new();
        let outcome = encode_public_request(
            Protocol::AnthropicMessages,
            target,
            &snapshot,
            &public_options,
            &mut out,
        )
        .expect("public path aliases history-only and choice-only names");
        let public_value: Value = serde_json::from_slice(&out).expect("public JSON");
        assert_eq!(public_value, value);
        assert_eq!(outcome.tool_names, converted.tool_names);
    }
}

#[test]
fn legacy_request_variant_keeps_pre_patch_messages_names() {
    let long65 = long_name(65);
    let long128 = long_name(128);
    let body = long_history_body();
    let overrides = BodyOverrides::new();
    let (options, _) = request_options(&overrides);
    let snapshot = parse_snapshot(&body, Protocol::AnthropicMessages);

    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let legacy =
            convert_request_legacy(Protocol::AnthropicMessages, target, &snapshot, &options)
                .expect("legacy request still converts");
        assert!(legacy.tool_names.is_empty());
        let value: Value = serde_json::from_slice(&legacy.body).expect("legacy JSON");
        match target {
            Protocol::OpenAiChat => {
                assert_eq!(value["tools"][0]["function"]["name"], long65);
                assert_eq!(
                    value["tool_choice"],
                    json!({"type": "function", "function": {"name": long65}})
                );
                let messages = value["messages"].as_array().expect("legacy messages");
                let calls: Vec<&Value> = messages
                    .iter()
                    .filter(|message| message["role"] == "assistant")
                    .map(|message| &message["tool_calls"][0]["function"]["name"])
                    .collect();
                assert_eq!(calls[0], &json!(long_name(65)));
                assert_eq!(calls[1], &json!(long128));
            }
            Protocol::OpenAiResponses => {
                assert_eq!(value["tools"][0]["name"], long65);
                assert_eq!(
                    value["tool_choice"],
                    json!({"type": "function", "name": long65})
                );
                let calls: Vec<&Value> = value["input"]
                    .as_array()
                    .expect("legacy input")
                    .iter()
                    .filter(|item| item["type"] == "function_call")
                    .map(|item| &item["name"])
                    .collect();
                assert_eq!(calls[0], &json!(long_name(65)));
                assert_eq!(calls[1], &json!(long128));
            }
            other => panic!("unexpected target {other:?}"),
        }
    }

    // #98 Responses namespace aliasing stays present in the legacy variant.
    let namespaced = br#"{"model":"wire","input":"Synthetic question.","tools":[{"type":"namespace","name":"synthetic_namespace","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}]}"#;
    let responses_snapshot = parse_snapshot(namespaced, Protocol::OpenAiResponses);
    let legacy = convert_request_legacy(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        &responses_snapshot,
        &options,
    )
    .expect("legacy Responses namespace converts");
    assert_eq!(legacy.tool_names.len(), 1);
    assert_eq!(
        legacy.tool_names.restore("synthetic_namespace__lookup"),
        Some(("synthetic_namespace", "lookup"))
    );
    let value: Value = serde_json::from_slice(&legacy.body).expect("legacy namespace JSON");
    assert_eq!(
        value["tools"][0]["function"]["name"],
        "synthetic_namespace__lookup"
    );
}

fn collision_error(body: &[u8], target: Protocol) -> RequestConversionError {
    let overrides = BodyOverrides::new();
    let (options, public_options) = request_options(&overrides);
    let snapshot = parse_snapshot(body, Protocol::AnthropicMessages);
    let error = convert_request(Protocol::AnthropicMessages, target, &snapshot, &options)
        .expect_err("collision must be refused")
        .error;
    match &error {
        RequestConversionError::UnsupportedFeature {
            field_shaped: true,
            field: Some(field),
            detail,
        } => {
            assert_eq!(field, "tools");
            assert_eq!(detail, "long tool names collide with an existing tool name");
        }
        other => panic!("expected field-shaped collision refusal, got {other:?}"),
    }
    let mut out = b"prefix".to_vec();
    let public_error = encode_public_request(
        Protocol::AnthropicMessages,
        target,
        &snapshot,
        &public_options,
        &mut out,
    )
    .expect_err("public path must refuse collision")
    .error;
    assert_eq!(public_error, error);
    assert_eq!(out, b"prefix", "refused conversion appends no bytes");
    error
}

#[test]
fn generated_alias_collision_with_any_tool_identity_is_refused() {
    let long65 = long_name(65);
    let alias = alias65();
    let user = json!({"role": "user", "content": "Synthetic question."});
    let with_history = |name: &str| {
        json!([
            user,
            {"role": "assistant", "content": [
                {"type": "tool_use", "id": "call_hist", "name": name, "input": {}}
            ]},
            {"role": "user", "content": [
                {"type": "tool_result", "tool_use_id": "call_hist", "content": "Synthetic result."}
            ]}
        ])
    };
    let bodies = [
        json!({
            "model": MODEL, "max_tokens": 64,
            "messages": [user],
            "tools": [
                {"name": long65, "input_schema": {"type": "object"}},
                {"name": alias, "input_schema": {"type": "object"}}
            ]
        }),
        json!({
            "model": MODEL, "max_tokens": 64,
            "messages": [user],
            "tools": [
                {"name": alias, "input_schema": {"type": "object"}},
                {"name": long65, "input_schema": {"type": "object"}}
            ]
        }),
        json!({
            "model": MODEL, "max_tokens": 64,
            "messages": with_history(&alias),
            "tools": [{"name": long65, "input_schema": {"type": "object"}}]
        }),
        json!({
            "model": MODEL, "max_tokens": 64,
            "messages": [user],
            "tools": [{"name": long65, "input_schema": {"type": "object"}}],
            "tool_choice": {"type": "tool", "name": alias}
        }),
    ];
    for body in &bodies {
        let bytes = body.to_string().into_bytes();
        for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
            collision_error(&bytes, target);
        }
    }
}

#[test]
fn non_long_duplicate_declaration_keeps_existing_behavior() {
    let body = json!({
        "model": MODEL, "max_tokens": 64,
        "messages": [{"role": "user", "content": "Synthetic question."}],
        "tools": [
            {"name": "plain_tool", "input_schema": {"type": "object"}},
            {"name": "plain_tool", "input_schema": {"type": "object"}}
        ]
    })
    .to_string()
    .into_bytes();
    let overrides = BodyOverrides::new();
    let (options, _) = request_options(&overrides);
    let snapshot = parse_snapshot(&body, Protocol::AnthropicMessages);
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let converted = convert_request(Protocol::AnthropicMessages, target, &snapshot, &options)
            .expect("short duplicate declarations keep their existing decision");
        assert!(converted.tool_names.is_empty());
    }
}

#[test]
fn same_wire_gemini_and_invalid_or_unicode_names_stay_unchanged() {
    let long65 = long_name(65);
    let long73 = long_name(73);
    let long128 = long_name(128);
    let body = long_history_body();
    let overrides = BodyOverrides::new();
    let (options, _) = request_options(&overrides);
    let snapshot = parse_snapshot(&body, Protocol::AnthropicMessages);

    for target in [Protocol::AnthropicMessages, Protocol::Gemini] {
        let converted = convert_request(Protocol::AnthropicMessages, target, &snapshot, &options)
            .expect("unchanged target converts");
        assert!(converted.tool_names.is_empty());
        let text = String::from_utf8(converted.body).expect("target UTF-8");
        for original in [&long65, &long73, &long128] {
            assert!(
                text.contains(original.as_str()),
                "{target:?} kept {original}"
            );
        }
        for alias in [alias65(), alias73(), alias128()] {
            assert!(!text.contains(&alias), "{target:?} leaked {alias}");
        }
    }

    let unicode = "é".repeat(40);
    let invalid = format!("{}.", "a".repeat(64));
    let too_long = long_name(129);
    let body = json!({
        "model": MODEL, "max_tokens": 64,
        "messages": [{"role": "user", "content": "Synthetic question."}],
        "tools": [
            {"name": unicode, "input_schema": {"type": "object"}},
            {"name": invalid, "input_schema": {"type": "object"}},
            {"name": too_long, "input_schema": {"type": "object"}}
        ]
    })
    .to_string()
    .into_bytes();
    let snapshot = parse_snapshot(&body, Protocol::AnthropicMessages);
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let converted = convert_request(Protocol::AnthropicMessages, target, &snapshot, &options)
            .expect("invalid and unicode names remain accepted unchanged");
        assert!(converted.tool_names.is_empty());
        let value: Value = serde_json::from_slice(&converted.body).expect("target JSON");
        let names: Vec<&str> = match target {
            Protocol::OpenAiChat => value["tools"]
                .as_array()
                .expect("chat tools")
                .iter()
                .map(|tool| tool["function"]["name"].as_str().expect("name"))
                .collect(),
            Protocol::OpenAiResponses => value["tools"]
                .as_array()
                .expect("responses tools")
                .iter()
                .map(|tool| tool["name"].as_str().expect("name"))
                .collect(),
            other => panic!("unexpected target {other:?}"),
        };
        assert_eq!(
            names,
            [unicode.as_str(), invalid.as_str(), too_long.as_str()]
        );
    }

    // A long valid name alongside an unchanged unicode name takes the
    // canonical alias pass without changing or panicking on the unicode one.
    let mixed = json!({
        "model": MODEL, "max_tokens": 64,
        "messages": [{"role": "user", "content": "Synthetic question."}],
        "tools": [
            {"name": long65, "input_schema": {"type": "object"}},
            {"name": unicode, "input_schema": {"type": "object"}}
        ]
    })
    .to_string()
    .into_bytes();
    let snapshot = parse_snapshot(&mixed, Protocol::AnthropicMessages);
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let converted = convert_request(Protocol::AnthropicMessages, target, &snapshot, &options)
            .expect("mixed long and unicode names convert");
        assert_eq!(converted.tool_names.len(), 1);
        assert_eq!(
            converted.tool_names.restore(&alias65()),
            Some(("", long65.as_str()))
        );
        let value: Value = serde_json::from_slice(&converted.body).expect("mixed target JSON");
        let second = match target {
            Protocol::OpenAiChat => &value["tools"][1]["function"]["name"],
            Protocol::OpenAiResponses => &value["tools"][1]["name"],
            other => panic!("unexpected target {other:?}"),
        };
        assert_eq!(second, &json!(unicode));
    }

    // An escaped spelling of the same long ASCII name still takes the
    // reversible alias path on the borrowed front.
    let escaped = format!("\\u0061{}z", "a".repeat(63));
    let escaped_name = format!("{}z", "a".repeat(64));
    let body = format!(
        r#"{{"model":"wire","max_tokens":64,"messages":[{{"role":"user","content":"Synthetic question."}}],"tools":[{{"name":"{escaped}","input_schema":{{"type":"object"}}}}]}}"#
    )
    .into_bytes();
    let snapshot = parse_snapshot(&body, Protocol::AnthropicMessages);
    let converted = convert_request(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        &snapshot,
        &options,
    )
    .expect("escaped long name converts");
    assert_eq!(converted.tool_names.len(), 1);
    assert_eq!(
        converted.tool_names.restore(&alias65()),
        Some(("", escaped_name.as_str()))
    );
    let value: Value = serde_json::from_slice(&converted.body).expect("escaped target JSON");
    assert_eq!(value["tools"][0]["function"]["name"], alias65());
}

#[test]
fn rust_nonstream_messages_encoder_restores_plain_alias() {
    let long65 = long_name(65);
    let alias = alias65();
    let mut names = ToolNameMap::default();
    assert!(names.insert(alias.clone(), String::new(), long65.clone()));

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
                    "function": {"name": alias, "arguments": "{}"}
                }]
            },
            "finish_reason": "tool_calls"
        }],
        "usage": {"prompt_tokens": 3, "completion_tokens": 4}
    });
    let translated = translate_response_with_tool_names(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        &chat_response,
        &names,
    )
    .expect("Chat response converts to Messages");
    assert_eq!(translated["content"][0]["type"], "tool_use");
    assert_eq!(translated["content"][0]["name"], long65);
    assert!(!translated.to_string().contains(&alias));

    let responses_response = json!({
        "id": "resp_synthetic",
        "object": "response",
        "created_at": 1,
        "status": "completed",
        "model": MODEL,
        "output": [{
            "type": "function_call",
            "id": "fc_long",
            "call_id": "call_long",
            "name": alias,
            "arguments": "{}",
            "status": "completed"
        }],
        "usage": {"input_tokens": 3, "output_tokens": 4}
    });
    let translated = translate_response_with_tool_names(
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        &responses_response,
        &names,
    )
    .expect("Responses response converts to Messages");
    assert_eq!(translated["content"][0]["type"], "tool_use");
    assert_eq!(translated["content"][0]["name"], long65);
    assert!(!translated.to_string().contains(&alias));

    let raw = serde_json::to_vec(&chat_response).expect("Chat response JSON");
    let events = decode_response_events(Protocol::OpenAiChat, &raw).expect("strict Chat decode");
    let encoded =
        encode_response_events_with_tool_names(Protocol::AnthropicMessages, &events, &names)
            .expect("Messages encode restores names");
    let encoded: Value = serde_json::from_slice(&encoded).expect("encoded Messages JSON");
    assert_eq!(encoded["content"][0]["name"], long65);

    // A namespaced record is not turned into an ordinary Messages name.
    let mut namespaced = ToolNameMap::default();
    assert!(namespaced.insert(
        "synthetic_namespace__child".into(),
        "synthetic_namespace".into(),
        "child".into()
    ));
    let namespaced_chat = json!({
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
                    "id": "call_ns",
                    "type": "function",
                    "function": {"name": "synthetic_namespace__child", "arguments": "{}"}
                }]
            },
            "finish_reason": "tool_calls"
        }]
    });
    let translated = translate_response_with_tool_names(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        &namespaced_chat,
        &namespaced,
    )
    .expect("namespaced Chat response converts to Messages");
    assert_eq!(
        translated["content"][0]["name"],
        "synthetic_namespace__child"
    );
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
fn rust_stream_messages_encoder_restores_plain_alias() {
    let long65 = long_name(65);
    let alias = alias65();
    let mut names = ToolNameMap::default();
    assert!(names.insert(alias.clone(), String::new(), long65.clone()));
    let mut translator = StreamTranslator::new_with_tool_names(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        MODEL,
        "msg_synthetic",
        names,
    );
    let tool = encoded_step(
        &mut translator,
        &json!({
            "id": "chatcmpl_synthetic",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": MODEL,
            "choices": [{
                "index": 0,
                "delta": {"tool_calls": [{
                    "index": 0,
                    "id": "call_stream",
                    "type": "function",
                    "function": {"name": alias, "arguments": "{}"}
                }]},
                "finish_reason": null
            }]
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
    assert!(joined.contains("\"name\":\""), "{joined}");
    assert!(joined.contains(&long65), "restored name missing: {joined}");
    assert!(
        !joined.contains(&alias),
        "alias leaked to Messages: {joined}"
    );
    assert!(joined.contains("\"type\":\"tool_use\""), "{joined}");
}

#[test]
fn native_responses_namespace_skips_plain_alias_restore_on_messages() {
    let long65 = long_name(65);
    let alias = alias65();
    let mut names = ToolNameMap::default();
    assert!(names.insert(alias.clone(), String::new(), long65.clone()));
    let native = json!({
        "id": "resp_synthetic",
        "object": "response",
        "created_at": 1,
        "status": "completed",
        "model": MODEL,
        "output": [
            {
                "type": "function_call",
                "id": "fc_ns",
                "call_id": "call_ns",
                "namespace": "synthetic_ns",
                "name": alias,
                "arguments": "{}",
                "status": "completed"
            },
            {
                "type": "function_call",
                "id": "fc_plain",
                "call_id": "call_plain",
                "name": alias,
                "arguments": "{}",
                "status": "completed"
            }
        ],
        "usage": {"input_tokens": 3, "output_tokens": 4}
    });
    let translated = translate_response_with_tool_names(
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        &native,
        &names,
    )
    .expect("native Responses response converts to Messages");
    let content = translated["content"].as_array().expect("Messages content");
    assert_eq!(content.len(), 2);
    assert_eq!(content[0]["type"], "tool_use");
    assert_eq!(
        content[0]["name"], alias,
        "a nonempty native namespace keeps the exact wire name"
    );
    assert_eq!(
        content[1]["name"], long65,
        "a plain call restores the alias"
    );

    let raw = serde_json::to_vec(&native).expect("native response JSON");
    let events =
        decode_response_events(Protocol::OpenAiResponses, &raw).expect("strict Responses decode");
    let encoded =
        encode_response_events_with_tool_names(Protocol::AnthropicMessages, &events, &names)
            .expect("Messages event encode keeps native namespace guard");
    let encoded: Value = serde_json::from_slice(&encoded).expect("encoded Messages JSON");
    let content = encoded["content"].as_array().expect("encoded content");
    assert_eq!(content[0]["name"], alias);
    assert_eq!(content[1]["name"], long65);
}

fn push_response_value(
    translator: &mut StreamTranslator,
    event: &str,
    value: &Value,
) -> Vec<String> {
    let mut frames: Vec<String> = translator
        .push(ParsedFrame::Json {
            event: Some(event),
            value,
        })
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

#[test]
fn rust_stream_messages_encoder_keeps_native_namespace_call_exact() {
    let long65 = long_name(65);
    let alias = alias65();
    let mut names = ToolNameMap::default();
    assert!(names.insert(alias.clone(), String::new(), long65.clone()));
    let mut translator = StreamTranslator::new_with_tool_names(
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        MODEL,
        "msg_synthetic",
        names,
    );
    let created = json!({
        "type": "response.created",
        "response": {
            "id": "resp_stream",
            "object": "response",
            "model": MODEL,
            "status": "in_progress",
            "output": []
        }
    });
    let added_ns = json!({
        "type": "response.output_item.added",
        "output_index": 0,
        "item": {
            "type": "function_call",
            "id": "fc_ns",
            "call_id": "call_ns",
            "namespace": "synthetic_ns",
            "name": alias,
            "arguments": "",
            "status": "in_progress"
        }
    });
    let delta_ns = json!({
        "type": "response.function_call_arguments.delta",
        "item_id": "fc_ns",
        "output_index": 0,
        "delta": "{}"
    });
    let args_done_ns = json!({
        "type": "response.function_call_arguments.done",
        "item_id": "fc_ns",
        "output_index": 0,
        "arguments": "{}"
    });
    let done_ns = json!({
        "type": "function_call",
        "id": "fc_ns",
        "call_id": "call_ns",
        "namespace": "synthetic_ns",
        "name": alias,
        "arguments": "{}",
        "status": "completed"
    });
    let added_plain = json!({
        "type": "response.output_item.added",
        "output_index": 1,
        "item": {
            "type": "function_call",
            "id": "fc_plain",
            "call_id": "call_plain",
            "name": alias,
            "arguments": "",
            "status": "in_progress"
        }
    });
    let delta_plain = json!({
        "type": "response.function_call_arguments.delta",
        "item_id": "fc_plain",
        "output_index": 1,
        "delta": "{}"
    });
    let args_done_plain = json!({
        "type": "response.function_call_arguments.done",
        "item_id": "fc_plain",
        "output_index": 1,
        "arguments": "{}"
    });
    let done_plain = json!({
        "type": "function_call",
        "id": "fc_plain",
        "call_id": "call_plain",
        "name": alias,
        "arguments": "{}",
        "status": "completed"
    });
    let completed = json!({
        "type": "response.completed",
        "response": {
            "id": "resp_stream",
            "object": "response",
            "status": "completed",
            "model": MODEL,
            "output": [done_ns, done_plain]
        }
    });
    let mut frames = Vec::new();
    for (event, value) in [
        ("response.created", created),
        ("response.output_item.added", added_ns),
        ("response.function_call_arguments.delta", delta_ns),
        ("response.function_call_arguments.done", args_done_ns),
        (
            "response.output_item.done",
            json!({"type": "response.output_item.done", "item": done_ns}),
        ),
        ("response.output_item.added", added_plain),
        ("response.function_call_arguments.delta", delta_plain),
        ("response.function_call_arguments.done", args_done_plain),
        (
            "response.output_item.done",
            json!({"type": "response.output_item.done", "item": done_plain}),
        ),
        ("response.completed", completed),
    ] {
        frames.extend(push_response_value(&mut translator, event, &value));
    }
    let mut names_by_call = std::collections::BTreeMap::new();
    for frame in &frames {
        for line in frame.lines() {
            let Some(data) = line.strip_prefix("data: ") else {
                continue;
            };
            let value: Value = serde_json::from_str(data).expect("Messages stream JSON");
            if value["type"] == "content_block_start"
                && value["content_block"]["type"] == "tool_use"
            {
                names_by_call.insert(
                    value["content_block"]["id"]
                        .as_str()
                        .expect("tool id")
                        .to_owned(),
                    value["content_block"]["name"]
                        .as_str()
                        .expect("tool name")
                        .to_owned(),
                );
            }
        }
    }
    assert_eq!(
        names_by_call.get("call_ns").map(String::as_str),
        Some(alias.as_str()),
        "a native namespace keeps the wire name exact"
    );
    assert_eq!(
        names_by_call.get("call_plain").map(String::as_str),
        Some(long65.as_str()),
        "a plain function restores the alias"
    );
}

fn history_only_long_body(name: &str) -> Vec<u8> {
    json!({
        "model": MODEL,
        "max_tokens": 64,
        "messages": [
            {"role": "user", "content": "Use a replayed synthetic tool."},
            {"role": "assistant", "content": [
                {"type": "tool_use", "id": "call_hist", "name": name, "input": {}}
            ]},
            {"role": "user", "content": [
                {"type": "tool_result", "tool_use_id": "call_hist", "content": "Synthetic result."}
            ]}
        ]
    })
    .to_string()
    .into_bytes()
}

fn target_tools_default(target: Protocol, alias: &str) -> String {
    match target {
        Protocol::OpenAiChat => json!([{
            "type": "function",
            "function": {"name": alias, "parameters": {"type": "object"}}
        }])
        .to_string(),
        Protocol::OpenAiResponses => json!([{
            "type": "function",
            "name": alias,
            "parameters": {"type": "object"}
        }])
        .to_string(),
        other => panic!("unexpected target {other:?}"),
    }
}

fn target_tool_choice_default(target: Protocol, alias: &str) -> String {
    match target {
        Protocol::OpenAiChat => json!({
            "type": "function",
            "function": {"name": alias}
        })
        .to_string(),
        Protocol::OpenAiResponses => json!({
            "type": "function",
            "name": alias
        })
        .to_string(),
        other => panic!("unexpected target {other:?}"),
    }
}

fn assert_public_override_collision(body: &[u8], target: Protocol, overrides: &BodyOverrides) {
    let (_, public_options) = request_options(overrides);
    let snapshot = parse_snapshot(body, Protocol::AnthropicMessages);
    let mut out = b"prefix".to_vec();
    let error = encode_public_request(
        Protocol::AnthropicMessages,
        target,
        &snapshot,
        &public_options,
        &mut out,
    )
    .expect_err("an overridden literal tool identity must not collide")
    .error;
    match &error {
        RequestConversionError::UnsupportedFeature {
            field_shaped: true,
            field: Some(field),
            detail,
        } => {
            assert_eq!(field, "tools");
            assert_eq!(detail, "long tool names collide with an existing tool name");
        }
        other => panic!("expected field-shaped collision refusal, got {other:?}"),
    }
    assert_eq!(out, b"prefix", "a refused conversion appends no bytes");
    let prepare_error = match prepare_public_request(
        Protocol::AnthropicMessages,
        target,
        &snapshot,
        &public_options,
    ) {
        Ok(_) => panic!("plan must refuse the collision"),
        Err(failure) => failure.error,
    };
    assert_eq!(prepare_error, error);
    let view = RequestView::build(Protocol::AnthropicMessages, &snapshot).expect("public view");
    let view_error = match view.prepare(target, &public_options) {
        Ok(_) => panic!("view plan must refuse the collision"),
        Err(failure) => failure.error,
    };
    assert_eq!(view_error, error);
}

#[test]
fn public_override_or_default_tool_identity_collision_is_refused() {
    let long65 = long_name(65);
    let alias = alias65();
    let history_only = history_only_long_body(&long_name(128));
    let declaration = json!({
        "model": MODEL,
        "max_tokens": 64,
        "tools": [{"name": long65, "input_schema": {"type": "object"}}],
        "messages": [{"role": "user", "content": "Use the synthetic tool."}]
    })
    .to_string()
    .into_bytes();

    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let tools = target_tools_default(target, &alias128());
        let choice = target_tool_choice_default(target, &alias128());
        for (field, value) in [("tools", tools.clone()), ("tool_choice", choice.clone())] {
            for default in [true, false] {
                let mut overrides = BodyOverrides::new();
                if default {
                    overrides.insert_default(field, value.clone());
                } else {
                    overrides.insert(field, value.clone());
                }
                assert_public_override_collision(&history_only, target, &overrides);
            }
        }

        let declaration_choice = target_tool_choice_default(target, &alias);
        let mut overrides = BodyOverrides::new();
        overrides.insert_default("tool_choice", declaration_choice);
        assert_public_override_collision(&declaration, target, &overrides);

        // Overridden wire history names also collide with a declaration alias.
        let mut overrides = BodyOverrides::new();
        match target {
            Protocol::OpenAiChat => {
                overrides.insert(
                    "messages",
                    json!([
                        {"role": "user", "content": "Synthetic question."},
                        {"role": "assistant", "content": null, "tool_calls": [{
                            "id": "call_override",
                            "type": "function",
                            "function": {"name": alias, "arguments": "{}"}
                        }]}
                    ])
                    .to_string(),
                );
            }
            Protocol::OpenAiResponses => {
                overrides.insert(
                    "input",
                    json!([
                        {"role": "user", "content": "Synthetic question."},
                        {
                            "type": "function_call",
                            "call_id": "call_override",
                            "name": alias,
                            "arguments": "{}"
                        }
                    ])
                    .to_string(),
                );
            }
            other => panic!("unexpected target {other:?}"),
        }
        assert_public_override_collision(&declaration, target, &overrides);
    }

    // A request with no generated alias keeps the override/default behavior
    // exactly as before.
    let short = json!({
        "model": MODEL,
        "max_tokens": 64,
        "messages": [{"role": "user", "content": "Synthetic question."}]
    })
    .to_string()
    .into_bytes();
    let short_snapshot = parse_snapshot(&short, Protocol::AnthropicMessages);
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let mut overrides = BodyOverrides::new();
        overrides.insert_default("tools", target_tools_default(target, &alias65()));
        let (_, public_options) = request_options(&overrides);
        let mut out = Vec::new();
        encode_public_request(
            Protocol::AnthropicMessages,
            target,
            &short_snapshot,
            &public_options,
            &mut out,
        )
        .expect("no alias map keeps target defaults unchanged");
    }
}
