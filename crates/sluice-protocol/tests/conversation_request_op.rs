use serde_json::Value;
use sluice_protocol::cross_request::{
    convert_request, CarryItem, CarryRecord, RequestConversionError, RequestLosses, RequestOptions,
    RequestPhase, RequestReasoning,
};
use sluice_protocol::snapshot::RequestSnapshot;
use sluice_protocol::Protocol;

fn base_options<'a>(model: &'a str, stream: bool, carry: &'a [CarryRecord]) -> RequestOptions<'a> {
    RequestOptions {
        model,
        stream,
        body_stream: stream,
        default_max_tokens: None,
        max_tokens_override: None,
        intent: None,
        allow_max_effort: false,
        strict: true,
        chat_reasoning_field: "",
        output_limit: None,
        hard_cap: 1 << 20,
        carry,
    }
}

#[test]
fn late_responses_refusal_takes_priority_over_the_byte_bound() {
    let raw = br#"{"model":"a","messages":[{"role":"user","content":"hello"}]}"#;
    let (snapshot, _, _) = RequestSnapshot::parse(raw, Protocol::OpenAiChat).unwrap();
    let mut options = base_options("wire", false, &[]);
    options.hard_cap = raw.len();
    options.intent = Some(RequestReasoning::Adaptive);
    let error = convert_request(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        &snapshot,
        &options,
    )
    .unwrap_err();
    assert!(matches!(
        error.error,
        RequestConversionError::UnsupportedFeature { .. }
    ));
}

#[test]
fn selected_responses_bound_is_exact_with_and_without_direct_encoding() {
    let raw = br#"{"model":"a","messages":[{"role":"user","content":"hello"}]}"#;
    let source = Protocol::OpenAiChat;
    let target = Protocol::OpenAiResponses;
    let (snapshot, _, _) = RequestSnapshot::parse_selected(raw, source, raw.len()).unwrap();
    for intent in [None, Some(RequestReasoning::Effort("max".to_owned()))] {
        let mut options = base_options("wire", false, &[]);
        options.allow_max_effort = intent.is_some();
        options.intent = intent;
        let expected = convert_request(source, target, &snapshot, &options).unwrap();
        if options.allow_max_effort {
            let json: Value = serde_json::from_slice(&expected.body).unwrap();
            assert_eq!(json["reasoning"]["effort"], "max");
        }
        options.hard_cap = expected.body.len();
        assert_eq!(
            convert_request(source, target, &snapshot, &options).unwrap(),
            expected
        );
        options.hard_cap -= 1;
        assert_eq!(
            convert_request(source, target, &snapshot, &options)
                .unwrap_err()
                .error,
            RequestConversionError::TooLarge
        );
    }
}

fn convert(
    source: Protocol,
    target: Protocol,
    body: &[u8],
    options: &RequestOptions<'_>,
) -> Result<Value, RequestConversionError> {
    let (snapshot, _, parsed_stream) = RequestSnapshot::parse(body, source).expect("body parses");
    let mut options = options.clone();
    options.body_stream = parsed_stream;
    convert_request(source, target, &snapshot, &options)
        .map(|converted| serde_json::from_slice(&converted.body).expect("encoded JSON"))
        .map_err(|failure| failure.error)
}

#[test]
fn ollama_tool_calls_accept_the_function_type_member() {
    let body = br#"{"model":"a","stream":false,"messages":[{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"ok"}]}"#;
    let output = convert(
        Protocol::Ollama,
        Protocol::OpenAiResponses,
        body,
        &base_options("wire", false, &[]),
    )
    .expect("typed tool call decodes");
    assert_eq!(output["input"][0]["type"], "function_call");
    assert_eq!(output["input"][0]["call_id"], "c1");
}

#[test]
fn ollama_empty_user_text_is_dropped_and_empty_messages_are_null() {
    let body = br#"{"model":"a","stream":false,"messages":[{"role":"user","content":""}]}"#;
    let output = convert(
        Protocol::Ollama,
        Protocol::Ollama,
        body,
        &base_options("wire", false, &[]),
    )
    .expect("empty user text converts");
    assert!(output["messages"].is_null());
}

#[test]
fn empty_target_arrays_stay_null_like_the_go_encoders() {
    for (source, target, body) in [
        (
            Protocol::Ollama,
            Protocol::OpenAiChat,
            br#"{"model":"a","stream":false,"messages":[{"role":"user","content":""}]}"#.as_slice(),
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            br#"{"model":"a","max_tokens":10,"messages":[{"role":"user","content":[]}]}"#
                .as_slice(),
        ),
        (
            Protocol::OpenAiChat,
            Protocol::Gemini,
            br#"{"model":"a","messages":[{"role":"user","content":[]}]}"#.as_slice(),
        ),
    ] {
        let output = convert(source, target, body, &base_options("wire", false, &[]))
            .expect("empty arrays convert");
        match target {
            Protocol::OpenAiChat => assert!(output["messages"].is_null(), "{output}"),
            Protocol::OpenAiResponses => assert!(output["input"].is_null(), "{output}"),
            Protocol::Gemini => assert!(output["contents"].is_null(), "{output}"),
            _ => unreachable!(),
        }
    }
}

#[test]
fn a_long_top_level_key_is_stripped_without_an_invalid_body() {
    // The snapshot must not apply a 256-byte key cap. A long unknown top-level
    // member is stripped and reported like any other unknown sibling, and the
    // usable message still converts.
    let key = "0".repeat(257);
    let body = format!(r#"{{"model":"a","{key}":0,"messages":[{{"role":"user","content":"x"}}]}}"#);
    let (snapshot, _, parsed_stream) =
        RequestSnapshot::parse(body.as_bytes(), Protocol::Ollama).expect("body parses");
    let mut options = base_options("wire", false, &[]);
    options.stream = parsed_stream;
    options.body_stream = parsed_stream;
    let converted = convert_request(Protocol::Ollama, Protocol::OpenAiChat, &snapshot, &options)
        .expect("the long unknown key is stripped");
    let value: Value = serde_json::from_slice(&converted.body).unwrap();
    assert_eq!(value["messages"][0]["content"], "x");
    assert!(!serde_json::to_string(&value).unwrap().contains(&key));
    assert_eq!(
        converted
            .losses
            .count(sluice_protocol::cross_request::RequestLoss::UnknownField),
        1
    );
}

fn carry_record() -> CarryRecord {
    CarryRecord {
        replacement: "router_replace_aaa".to_owned(),
        original: "call_original".to_owned(),
        round: "round-1".to_owned(),
        before_call: 0,
        has_text: true,
        sealed: true,
        phase: Some(RequestPhase::Value("final".to_owned())),
        items: vec![
            CarryItem {
                id: "rs_two".to_owned(),
                summary: "second".to_owned(),
                ciphertext: "cipher-two".to_owned(),
            },
            CarryItem {
                id: "rs_one".to_owned(),
                summary: "first".to_owned(),
                ciphertext: "cipher-one".to_owned(),
            },
        ],
    }
}

#[test]
fn carry_restore_inserts_ordered_reasoning_text_phase_and_original_ids() {
    let body = br#"{"model":"link-a","messages":[{"role":"user","content":"start"},{"role":"assistant","content":"visible","tool_calls":[{"id":"router_replace_aaa","type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"router_replace_aaa","content":"ok"}]}"#;
    let records = [carry_record()];
    let output = convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        body,
        &base_options("gpt-6.1-terra", false, &records),
    )
    .expect("carry restores");
    let input = output["input"].as_array().expect("input array");
    assert_eq!(input[0]["type"], "message");
    assert_eq!(input[0]["role"], "user");
    assert_eq!(input[1]["type"], "reasoning");
    assert_eq!(input[1]["id"], "rs_two");
    assert_eq!(input[2]["type"], "reasoning");
    assert_eq!(input[2]["id"], "rs_one");
    let message = &input[3];
    assert_eq!(message["type"], "message");
    assert_eq!(message["phase"], "final");
    assert_eq!(message["content"][0]["text"], "visible");
    assert_eq!(input[4]["type"], "function_call");
    assert_eq!(input[4]["call_id"], "call_original");
    assert_eq!(input[5]["type"], "function_call_output");
    assert_eq!(input[5]["call_id"], "call_original");
}

#[test]
fn carry_position_or_record_mismatch_is_typed_and_produces_no_body() {
    let body = br#"{"model":"link-a","messages":[{"role":"user","content":"start"},{"role":"assistant","content":"visible","tool_calls":[{"id":"router_replace_aaa","type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"router_replace_aaa","content":"ok"}]}"#;
    let mut wrong = carry_record();
    wrong.before_call = 1;
    let error = convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        body,
        &base_options("gpt-6.1-terra", false, &[wrong]),
    )
    .expect_err("position mismatch");
    assert_eq!(error, RequestConversionError::CarryState);

    let missing = convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        body,
        &base_options("gpt-6.1-terra", false, &[carry_record(), carry_record()]),
    )
    .expect_err("duplicate record");
    assert_eq!(missing, RequestConversionError::CarryState);
}

#[test]
fn missing_tool_type_stays_invalid_body_before_an_unknown_member() {
    // The Go Responses and Ollama decoders require `type` before they inspect
    // the remaining member set. A malformed tool with both a missing type and
    // an unknown key must keep the Go invalid_body classification.
    let responses = br#"{"model":"a","input":[{"role":"user","content":[]}],"tools":[{"0":{}}]}"#;
    let error = convert(
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        responses,
        &base_options("wire", false, &[]),
    )
    .expect_err("missing Responses tool type");
    assert_eq!(error, RequestConversionError::InvalidBody);

    let ollama = br#"{"model":"a","stream":false,"messages":[{"role":"user","content":"x"}],"tools":[{"0":{}}]}"#;
    let error = convert(
        Protocol::Ollama,
        Protocol::OpenAiChat,
        ollama,
        &base_options("wire", false, &[]),
    )
    .expect_err("missing Ollama tool type");
    assert_eq!(error, RequestConversionError::InvalidBody);
}

#[test]
fn non_function_tool_type_keeps_ollama_strict_and_skips_conversation_variants() {
    let ollama = br#"{"model":"a","stream":false,"messages":[{"role":"user","content":""}],"tools":[{"type":""}]}"#;
    let error = convert(
        Protocol::Ollama,
        Protocol::AnthropicMessages,
        ollama,
        &base_options("wire", false, &[]),
    )
    .expect_err("Ollama keeps its explicit non-function tool refusal");
    assert!(
        matches!(
            error,
            RequestConversionError::UnsupportedFeature {
                field_shaped: false,
                ..
            }
        ),
        "{error:?}"
    );

    for (source, target, body) in [
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            br#"{"model":"a","messages":[{"role":"user","content":"q"}],"tools":[{"type":"x"}]}"#
                .as_slice(),
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            br#"{"model":"a","max_tokens":64,"messages":[{"role":"user","content":"q"}],"tools":[{"type":"x"}]}"#
                .as_slice(),
        ),
    ] {
        let output = convert(source, target, body, &base_options("wire", false, &[]))
            .expect("future tool type is skipped beside a usable user turn");
        assert!(
            !serde_json::to_string(&output).unwrap().contains("\"x\""),
            "{source:?}: {output}"
        );
    }
}

#[test]
fn unknown_top_level_field_is_reported_after_the_body_shape_is_decoded() {
    let error = convert(
        Protocol::Ollama,
        Protocol::OpenAiResponses,
        br#"{"model":"a","stream":false,"unknown":1,"messages":[{"role":"user"}]}"#,
        &base_options("wire", false, &[]),
    )
    .expect_err("missing user content must be reported first");
    assert_eq!(error, RequestConversionError::InvalidBody);
}

#[test]
fn intent_override_replaces_a_decoded_value() {
    let mut options = base_options("wire", false, &[]);
    options.default_max_tokens = Some(10);
    options.intent = Some(RequestReasoning::Effort("high".to_owned()));
    let output = convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        br#"{"model":"a","messages":[{"role":"user","content":"x"}],"reasoning_effort":"low"}"#,
        &options,
    )
    .expect("intent override converts");
    assert_eq!(output["reasoning_effort"], "high");
}

#[test]
fn messages_budget_thinking_keeps_the_go_member_order() {
    let mut options = base_options("wire", false, &[]);
    options.default_max_tokens = Some(32768);
    options.intent = Some(RequestReasoning::Budget(4096));
    let (snapshot, _, parsed_stream) = RequestSnapshot::parse(
        br#"{"model":"a","messages":[{"role":"user","content":"x"}]}"#,
        Protocol::OpenAiChat,
    )
    .expect("body parses");
    options.body_stream = parsed_stream;
    let converted = convert_request(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        &snapshot,
        &options,
    )
    .expect("budget converts");
    let body = std::str::from_utf8(&converted.body).expect("encoded JSON is UTF-8");
    assert!(
        body.contains(r#""thinking":{"type":"enabled","budget_tokens":4096}"#),
        "{body}"
    );
}

#[test]
fn output_limit_override_and_bound_keep_the_go_errors() {
    let mut options = base_options("wire", false, &[]);
    options.max_tokens_override = Some(0);
    let error = convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        br#"{"model":"a","messages":[{"role":"user","content":"x"}]}"#,
        &options,
    )
    .expect_err("zero override");
    assert_eq!(error, RequestConversionError::MissingMaxTokens);

    let mut options = base_options("wire", false, &[]);
    options.output_limit = Some(10);
    let error = convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        br#"{"model":"a","messages":[{"role":"user","content":"x"}],"max_tokens":11}"#,
        &options,
    )
    .expect_err("over bound");
    assert_eq!(error, RequestConversionError::MissingMaxTokens);
}

#[test]
fn hint_drop_is_reported_only_for_targets_without_the_member() {
    let body = br#"{"model":"a","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high","prompt_cache_key":"key"}"#;
    let mut options = base_options("wire", false, &[]);
    options.default_max_tokens = Some(10);
    options.intent = Some(RequestReasoning::Effort("high".to_owned()));
    let (snapshot, _, parsed_stream) =
        RequestSnapshot::parse(body, Protocol::OpenAiChat).expect("parse");
    let mut options = options.clone();
    options.body_stream = parsed_stream;
    let converted = convert_request(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        &snapshot,
        &options,
    )
    .expect("messages target drops hints");
    assert!(converted.dropped_hints);
    let converted = convert_request(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        &snapshot,
        &options,
    )
    .expect("chat target keeps hints");
    assert!(!converted.dropped_hints);
}

fn foreign_carry_record() -> CarryRecord {
    let mut record = carry_record();
    record.sealed = false;
    record.original = String::new();
    for item in &mut record.items {
        item.ciphertext = String::new();
    }
    record
}

#[test]
fn foreign_carry_keeps_summaries_and_replacement_ids_only() {
    let body = br#"{"model":"link-a","messages":[{"role":"user","content":"start"},{"role":"assistant","content":"visible","tool_calls":[{"id":"router_replace_aaa","type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"router_replace_aaa","content":"ok"}]}"#;
    let records = [foreign_carry_record()];
    let (snapshot, _, parsed_stream) =
        RequestSnapshot::parse(body, Protocol::OpenAiChat).expect("body parses");
    let mut options = base_options("wire-ollama", false, &records);
    options.body_stream = parsed_stream;
    options.default_max_tokens = Some(32);
    let converted = convert_request(Protocol::OpenAiChat, Protocol::Ollama, &snapshot, &options)
        .expect("a foreign record keeps summaries only");
    // Only the summaries reach the target's own thinking member; the sealed
    // ciphertext and the original call IDs never do.
    let text = std::str::from_utf8(&converted.body).expect("encoded JSON is UTF-8");
    assert!(
        !text.contains("cipher-one") && !text.contains("cipher-two"),
        "{text}"
    );
    assert!(!text.contains("call_original"), "{text}");
    assert!(text.contains(r#""thinking":"second\n\nfirst""#), "{text}");
    assert!(text.contains(r#""id":"router_replace_aaa""#), "{text}");
    assert!(
        text.contains(r#""tool_call_id":"router_replace_aaa""#),
        "{text}"
    );
    assert!(converted.losses.thinking_signature);
    assert!(!converted.losses.thinking);
}

#[test]
fn foreign_carry_text_dropped_on_chat_reports_both_losses() {
    let body = br#"{"model":"link-a","messages":[{"role":"user","content":"start"},{"role":"assistant","content":"visible","tool_calls":[{"id":"router_replace_aaa","type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"router_replace_aaa","content":"ok"}]}"#;
    let records = [foreign_carry_record()];
    let converted = convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        body,
        &base_options("wire-chat", false, &records),
    )
    .expect("ordinary Chat drops foreign history");
    assert!(converted["messages"][1].get("reasoning_content").is_none());
    let (snapshot, _, parsed_stream) =
        RequestSnapshot::parse(body, Protocol::OpenAiChat).expect("body parses");
    let mut options = base_options("wire-chat", false, &records);
    options.body_stream = parsed_stream;
    let converted = convert_request(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        &snapshot,
        &options,
    )
    .expect("ordinary Chat drops foreign history");
    assert!(converted.losses.thinking);
    assert!(converted.losses.thinking_signature);
}

#[test]
fn foreign_carry_without_items_reports_no_loss() {
    let body = br#"{"model":"link-a","messages":[{"role":"user","content":"start"},{"role":"assistant","content":"visible","tool_calls":[{"id":"router_replace_aaa","type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"router_replace_aaa","content":"ok"}]}"#;
    let mut record = foreign_carry_record();
    record.items.clear();
    let (snapshot, _, parsed_stream) =
        RequestSnapshot::parse(body, Protocol::OpenAiChat).expect("body parses");
    let mut options = base_options("wire-ollama", false, std::slice::from_ref(&record));
    options.body_stream = parsed_stream;
    options.default_max_tokens = Some(32);
    let converted = convert_request(Protocol::OpenAiChat, Protocol::Ollama, &snapshot, &options)
        .expect("an empty item group restores nothing");
    assert!(!converted.losses.thinking_signature);
    assert!(!converted.losses.thinking);
}

#[test]
fn restore_failure_publishes_no_restore_losses() {
    let body = br#"{"model":"link-a","messages":[{"role":"user","content":"start"},{"role":"assistant","content":"visible","tool_calls":[{"id":"router_replace_aaa","type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"router_replace_aaa","content":"ok"}]}"#;
    let mut record = foreign_carry_record();
    record.before_call = 1;
    let (snapshot, _, parsed_stream) =
        RequestSnapshot::parse(body, Protocol::OpenAiChat).expect("body parses");
    let mut options = base_options("wire-ollama", false, std::slice::from_ref(&record));
    options.body_stream = parsed_stream;
    let failure = convert_request(Protocol::OpenAiChat, Protocol::Ollama, &snapshot, &options)
        .expect_err("position mismatch fails the restore");
    assert_eq!(failure.error, RequestConversionError::CarryState);
    assert_eq!(failure.restore_losses, RequestLosses::default());
}

#[test]
fn later_bound_failure_keeps_completed_restore_losses() {
    let body = br#"{"model":"link-a","messages":[{"role":"user","content":"start"},{"role":"assistant","content":"visible","tool_calls":[{"id":"router_replace_aaa","type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"router_replace_aaa","content":"ok"}]}"#;
    let records = [foreign_carry_record()];
    let (snapshot, _, parsed_stream) =
        RequestSnapshot::parse(body, Protocol::OpenAiChat).expect("body parses");
    let mut options = base_options("wire-ollama", false, &records);
    options.body_stream = parsed_stream;
    options.max_tokens_override = Some(0);
    let failure = convert_request(Protocol::OpenAiChat, Protocol::Ollama, &snapshot, &options)
        .expect_err("a zero effective output bound fails after the restore");
    assert_eq!(failure.error, RequestConversionError::MissingMaxTokens);
    assert!(failure.restore_losses.thinking_signature);
}

#[test]
fn later_size_failure_keeps_restore_losses_only() {
    let body = br#"{"model":"link-a","messages":[{"role":"user","content":"start"},{"role":"assistant","content":"visible","tool_calls":[{"id":"router_replace_aaa","type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"router_replace_aaa","content":"ok"}]}"#;
    let records = [foreign_carry_record()];
    let (snapshot, _, parsed_stream) =
        RequestSnapshot::parse(body, Protocol::OpenAiChat).expect("body parses");
    let mut options = base_options("wire-ollama", false, &records);
    options.body_stream = parsed_stream;
    options.default_max_tokens = Some(32);
    options.hard_cap = 8;
    let failure = convert_request(Protocol::OpenAiChat, Protocol::Ollama, &snapshot, &options)
        .expect_err("the output cannot fit the admitted bound");
    assert_eq!(failure.error, RequestConversionError::TooLarge);
    assert!(failure.restore_losses.thinking_signature);
    assert!(!failure.restore_losses.thinking);
}
