// SPDX-License-Identifier: Apache-2.0
//! C4 request compatibility regressions.
//!
//! Every body here is synthetic: model `wire`, made-up tool names, IDs and
//! text. No captured request, account, endpoint or provider data is used.

use serde_json::{json, Value};
use sluice_protocol::cross_request::{
    convert_request, decode_request, encode_public_request, PublicRequestOptions,
    RequestConversionError, RequestLossCounts, RequestOptions, RequestReasoning, RequestView,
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

fn options<'a>(
    stream: bool,
    intent: Option<RequestReasoning>,
    overrides: &'a BodyOverrides,
) -> (RequestOptions<'a>, PublicRequestOptions<'a>) {
    (
        RequestOptions {
            model: MODEL,
            stream,
            body_stream: stream,
            default_max_tokens: Some(4096),
            max_tokens_override: None,
            intent: intent.clone(),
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
            intent,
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

fn public_view(
    source: Protocol,
    target: Protocol,
    body: &str,
    request: &PublicRequestOptions<'_>,
) -> (Value, sluice_protocol::cross_request::PublicRequestOutcome) {
    let (snapshot, _) = snapshot(source, body);
    let view = RequestView::build(source, &snapshot).unwrap();
    let plan = view.prepare(target, request).unwrap();
    let mut out = Vec::new();
    let outcome = plan.encode_into(&mut out, CAP).unwrap();
    (serde_json::from_slice(&out).unwrap(), outcome)
}

fn public_encoded(
    source: Protocol,
    target: Protocol,
    body: &str,
    request: &PublicRequestOptions<'_>,
) -> (Value, sluice_protocol::cross_request::PublicRequestOutcome) {
    let (snapshot, _) = snapshot(source, body);
    let mut out = Vec::new();
    let outcome = encode_public_request(source, target, &snapshot, request, &mut out).unwrap();
    (serde_json::from_slice(&out).unwrap(), outcome)
}

/// Compare the canonical encoder with both public entry points: the view-plan
/// path and the one-shot encoder. Target bytes, counted losses and tool aliases
/// must all agree exactly.
fn assert_target(
    source: Protocol,
    target: Protocol,
    body: &str,
    intent: Option<RequestReasoning>,
    expected: RequestLossCounts,
) -> (Value, sluice_protocol::cross_request::PublicRequestOutcome) {
    let overrides = BodyOverrides::new();
    let (request, public_options) = options(false, intent, &overrides);
    let converted = convert(source, target, body, &request);
    let canonical_value: Value = serde_json::from_slice(&converted.body).unwrap();
    assert_eq!(
        converted.losses.counts(),
        expected,
        "{source:?}->{target:?} canonical losses"
    );

    let (view_value, view_outcome) = public_view(source, target, body, &public_options);
    assert_eq!(
        canonical_value, view_value,
        "{source:?}->{target:?} view bytes"
    );
    assert_eq!(
        view_outcome.losses.counts(),
        expected,
        "{source:?}->{target:?} view losses"
    );
    assert_eq!(converted.tool_names, view_outcome.tool_names);

    let (one_shot_value, one_shot_outcome) = public_encoded(source, target, body, &public_options);
    assert_eq!(
        canonical_value, one_shot_value,
        "{source:?}->{target:?} one-shot bytes"
    );
    assert_eq!(one_shot_outcome.losses.counts(), expected);
    assert_eq!(view_outcome.losses, one_shot_outcome.losses);
    (canonical_value, view_outcome)
}

fn tool_names(value: &Value) -> Vec<String> {
    value["tools"]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(|tool| {
            tool["name"]
                .as_str()
                .or_else(|| tool["function"]["name"].as_str())
                .map(str::to_owned)
        })
        .collect()
}

#[test]
fn messages_tool_defer_loading_sends_the_tool_and_counts_the_hint() {
    let body = r#"{"model":"wire","max_tokens":64,"tools":[{"name":"lookup","description":"Look up a record.","input_schema":{"type":"object"},"defer_loading":true},{"name":"plain","input_schema":{"type":"object"},"defer_loading":false}],"messages":[{"role":"user","content":"q"}]}"#;
    let expected = RequestLossCounts {
        tool_defer_loading: 1,
        ..RequestLossCounts::default()
    };
    for target in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
    ] {
        let (value, outcome) =
            assert_target(Protocol::AnthropicMessages, target, body, None, expected);
        assert!(outcome.dropped_hints);
        assert_eq!(tool_names(&value), ["lookup", "plain"]);
        let raw = serde_json::to_string(&value).unwrap();
        assert!(!raw.contains("defer_loading"));
    }
    let (decode_snapshot, stream) = snapshot(Protocol::AnthropicMessages, body);
    let ir = decode_request(Protocol::AnthropicMessages, &decode_snapshot, stream).unwrap();
    assert_eq!(ir.tools.len(), 2);
    assert_eq!(ir.tools[0].name, "lookup");
}

#[test]
fn messages_thinking_display_drops_and_counts_with_adaptive_effort() {
    let body = r#"{"model":"wire","max_tokens":64,"thinking":{"type":"adaptive","display":"omitted"},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"q"}]}"#;
    let expected = RequestLossCounts {
        thinking_display: 1,
        ..RequestLossCounts::default()
    };
    let intent = Some(RequestReasoning::Effort("high".into()));
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let (value, outcome) = assert_target(
            Protocol::AnthropicMessages,
            target,
            body,
            intent.clone(),
            expected,
        );
        assert!(outcome.dropped_hints);
        assert!(value.get("thinking").is_none());
        if target == Protocol::OpenAiChat {
            assert_eq!(value["reasoning_effort"], "high");
        } else {
            assert_eq!(value["reasoning"]["effort"], "high");
        }
    }
    let (messages, _) = assert_target(
        Protocol::AnthropicMessages,
        Protocol::AnthropicMessages,
        body,
        intent,
        expected,
    );
    assert_eq!(messages["thinking"], json!({"type": "adaptive"}));
    assert_eq!(messages["output_config"]["effort"], "high");
    assert!(!messages.to_string().contains("display"));
}

#[test]
fn messages_context_management_is_preserved_or_counted_by_target() {
    let body = r#"{"model":"wire","max_tokens":64,"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"},{"type":"clear_tool_uses_20250919","keep":{"type":"tool_uses","value":2}}]},"messages":[{"role":"user","content":"q"}]}"#;
    let foreign = RequestLossCounts {
        context_management: 2,
        ..RequestLossCounts::default()
    };
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let (value, outcome) =
            assert_target(Protocol::AnthropicMessages, target, body, None, foreign);
        assert!(outcome.dropped_hints);
        assert!(value.get("context_management").is_none());
    }
    let (messages, _) = assert_target(
        Protocol::AnthropicMessages,
        Protocol::AnthropicMessages,
        body,
        None,
        RequestLossCounts::default(),
    );
    assert_eq!(
        messages["context_management"],
        json!({"edits": [
            {"type": "clear_thinking_20251015", "keep": "all"},
            {"type": "clear_tool_uses_20250919", "keep": {"type": "tool_uses", "value": 2}}
        ]})
    );
}

#[test]
fn responses_leading_additional_tools_merge_without_placement_loss() {
    let body = r#"{"model":"wire","max_output_tokens":64,"input":[{"type":"additional_tools","role":"developer","id":"at_01","tools":[{"type":"function","name":"extra","description":"An extra tool.","parameters":{"type":"object"}},{"type":"namespace","name":"repo","description":"Repository tools.","tools":[{"type":"function","name":"status","description":"Report status.","parameters":{"type":"object"}}]}]},{"role":"user","content":"q"},{"type":"function_call","call_id":"call_1","namespace":"repo","name":"status","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"clean"}]}"#;
    let expected = RequestLossCounts::default();
    for target in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
    ] {
        let (value, outcome) =
            assert_target(Protocol::OpenAiResponses, target, body, None, expected);
        // A declaration before the first conversation item merges at the
        // request start, so no position is lost and no hint flag is set.
        assert!(!outcome.dropped_hints);
        assert_eq!(tool_names(&value), ["extra", "repo__status"]);
        assert_eq!(outcome.tool_names.len(), 1);
        assert_eq!(
            outcome.tool_names.restore("repo__status"),
            Some(("repo", "status"))
        );
        let raw = serde_json::to_string(&value).unwrap();
        assert!(!raw.contains("additional_tools"));
        assert!(raw.contains("repo__status"));
    }
    let (decode_snapshot, stream) = snapshot(Protocol::OpenAiResponses, body);
    let ir = decode_request(Protocol::OpenAiResponses, &decode_snapshot, stream).unwrap();
    assert_eq!(ir.tools.len(), 2);
    assert_eq!(ir.tool_names.len(), 1);
    assert!(ir
        .messages
        .iter()
        .flat_map(|message| &message.parts)
        .any(|part| matches!(
            part,
            sluice_protocol::cross_request::RequestPart::ToolCall(call)
                if call.name == "repo__status"
        )));
}

#[test]
fn responses_message_ids_are_validated_and_dropped_without_loss() {
    let body = r#"{"model":"wire","max_output_tokens":64,"input":[{"type":"message","role":"developer","id":"msg_dev","content":"Synthetic instructions."},{"type":"message","role":"system","id":"msg_sys","content":"Synthetic system."},{"type":"message","role":"user","id":"msg_user","content":"q"},{"type":"message","role":"assistant","id":"msg_asst","content":"a"},{"type":"message","role":"user","id":"msg_user2","content":"q2"}]}"#;
    for target in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
    ] {
        let (value, _) = assert_target(
            Protocol::OpenAiResponses,
            target,
            body,
            None,
            RequestLossCounts::default(),
        );
        let raw = serde_json::to_string(&value).unwrap();
        assert!(!raw.contains("msg_user"));
        assert!(!raw.contains("msg_asst"));
        assert!(!raw.contains("msg_dev"));
        assert!(!raw.contains("msg_sys"));
    }
}

#[test]
fn responses_reasoning_context_is_preserved_or_counted_by_target() {
    let body = r#"{"model":"wire","max_output_tokens":64,"reasoning":{"effort":"high","context":"all_turns"},"input":"q"}"#;
    let expected = RequestLossCounts {
        reasoning_context: 1,
        ..RequestLossCounts::default()
    };
    let intent = Some(RequestReasoning::Effort("high".into()));
    for target in [Protocol::OpenAiChat, Protocol::AnthropicMessages] {
        let (value, outcome) = assert_target(
            Protocol::OpenAiResponses,
            target,
            body,
            intent.clone(),
            expected,
        );
        assert!(outcome.dropped_hints);
        assert!(value.get("reasoning").is_none() || value["reasoning"].get("context").is_none());
    }
    let (responses, _) = assert_target(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        body,
        intent,
        RequestLossCounts::default(),
    );
    assert_eq!(responses["reasoning"]["effort"], "high");
    assert_eq!(responses["reasoning"]["context"], "all_turns");
}

#[test]
fn synthetic_claude_code_request_keeps_its_conversation_and_counts_c4_drops() {
    let body = r#"{"model":"wire","max_tokens":2048,"system":[{"type":"text","text":"You are a synthetic coding assistant."}],"thinking":{"type":"adaptive","display":"omitted"},"output_config":{"effort":"medium"},"tools":[{"name":"lookup","description":"Look up a synthetic record.","input_schema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]},"defer_loading":true},{"name":"summarize","description":"Summarize synthetic text.","input_schema":{"type":"object"}}],"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":{"type":"thinking_turns","value":2}},{"type":"clear_tool_uses_20250919","trigger":{"type":"input_tokens","value":50000},"keep":{"type":"tool_uses","value":3}}]},"messages":[{"role":"user","content":[{"type":"text","text":"Find synthetic record A-1."}]},{"role":"assistant","content":[{"type":"text","text":"Looking it up."},{"type":"tool_use","id":"call_01","name":"lookup","input":{"id":"A-1"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_01","content":[{"type":"text","text":"Synthetic record A-1."}]}]}]}"#;
    let normal = Some(RequestReasoning::Effort("medium".into()));
    for intent in [None, normal.clone()] {
        for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
            let expected = RequestLossCounts {
                tool_defer_loading: 1,
                thinking_display: 1,
                context_management: 2,
                ..RequestLossCounts::default()
            };
            let (value, outcome) = assert_target(
                Protocol::AnthropicMessages,
                target,
                body,
                intent.clone(),
                expected,
            );
            assert!(outcome.dropped_hints);
            assert_eq!(tool_names(&value), ["lookup", "summarize"]);
            assert!(value.get("context_management").is_none());
            let raw = serde_json::to_string(&value).unwrap();
            assert!(raw.contains("Synthetic record A-1."));
            assert!(!raw.contains("defer_loading"));
        }
        let (messages, _) = assert_target(
            Protocol::AnthropicMessages,
            Protocol::AnthropicMessages,
            body,
            intent,
            RequestLossCounts {
                tool_defer_loading: 1,
                thinking_display: 1,
                ..RequestLossCounts::default()
            },
        );
        assert!(messages.get("context_management").is_some());
    }
}

#[test]
fn synthetic_codex_request_merges_late_tools_and_replays_history_through_aliases() {
    let body = r#"{"model":"wire","instructions":"You are a synthetic coding agent.","reasoning":{"effort":"high","context":"all_turns"},"input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"Synthetic instructions."}]},{"type":"additional_tools","role":"developer","id":"at_02","tools":[{"type":"namespace","name":"repo","description":"Synthetic repository tools.","tools":[{"type":"function","name":"status","description":"Report status.","parameters":{"type":"object","properties":{}}},{"type":"function","name":"diff","description":"Show a diff.","parameters":{"type":"object","properties":{}}}]}]},{"type":"message","role":"user","id":"msg_u1","content":"Inspect the synthetic workspace."},{"type":"reasoning","id":"rs_01"},{"type":"function_call","id":"fc_01","call_id":"call_02","namespace":"repo","name":"status","arguments":"{}"},{"type":"function_call_output","id":"fco_01","call_id":"call_02","output":"clean"},{"type":"message","role":"user","id":"msg_u2","content":"Summarize."}]}"#;
    let normal = Some(RequestReasoning::Effort("high".into()));
    let expected = RequestLossCounts {
        additional_tools: 1,
        reasoning_context: 1,
        ..RequestLossCounts::default()
    };
    for intent in [None, normal.clone()] {
        for target in [Protocol::OpenAiChat, Protocol::AnthropicMessages] {
            let (value, outcome) = assert_target(
                Protocol::OpenAiResponses,
                target,
                body,
                intent.clone(),
                expected,
            );
            // The additional-tools position loss stays exact-only; the
            // reasoning-context drop sets the generic request hint flag.
            assert!(outcome.dropped_hints);
            assert_eq!(tool_names(&value), ["repo__status", "repo__diff"]);
            assert_eq!(outcome.tool_names.len(), 2);
            assert_eq!(
                outcome.tool_names.restore("repo__status"),
                Some(("repo", "status"))
            );
            let raw = serde_json::to_string(&value).unwrap();
            assert!(raw.contains("repo__status"));
            assert!(raw.contains("Inspect the synthetic workspace."));
            assert!(raw.contains("clean"));
            assert!(!raw.contains("additional_tools"));
            assert!(!raw.contains("msg_u1"));
            assert!(!raw.contains("fc_01"));
        }
        let (responses, outcome) = assert_target(
            Protocol::OpenAiResponses,
            Protocol::OpenAiResponses,
            body,
            intent.clone(),
            RequestLossCounts {
                additional_tools: 1,
                ..RequestLossCounts::default()
            },
        );
        // Canonical Responses encoding moves the late declaration to request
        // tools, so the position loss is counted even on the same wire; only
        // the raw passthrough keeps the original item.
        assert_eq!(responses["reasoning"]["context"], "all_turns");
        assert_eq!(outcome.tool_names.len(), 2);
        assert_eq!(tool_names(&responses), ["repo__status", "repo__diff"]);
        if intent.is_some() {
            assert_eq!(responses["reasoning"]["effort"], "high");
        } else {
            assert!(responses["reasoning"].get("effort").is_none());
        }
    }
}

#[test]
fn ordinary_borrowed_requests_stay_direct() {
    let overrides = BodyOverrides::new();
    let (request, public_options) = options(false, None, &overrides);

    let messages = r#"{"model":"wire","max_tokens":64,"system":"Synthetic.","tools":[{"name":"lookup","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"q"}]}"#;
    let (_, outcome) = public_encoded(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        messages,
        &public_options,
    );
    assert!(outcome.direct);
    let _ = &request;

    let responses = r#"{"model":"wire","max_output_tokens":64,"instructions":"Synthetic.","input":[{"role":"user","content":"q"}]}"#;
    let (_, outcome) = public_encoded(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        responses,
        &public_options,
    );
    assert!(outcome.direct);
}

#[test]
fn c4_new_shapes_stay_typed_and_do_not_admit_unknown_members() {
    let overrides = BodyOverrides::new();
    let (request, _) = options(false, None, &overrides);
    let invalid_defer = r#"{"model":"wire","max_tokens":64,"tools":[{"name":"lookup","input_schema":{"type":"object"},"defer_loading":"yes"}],"messages":[{"role":"user","content":"q"}]}"#;
    let (defer_snapshot, _) = snapshot(Protocol::AnthropicMessages, invalid_defer);
    let error = decode_request(Protocol::AnthropicMessages, &defer_snapshot, false).unwrap_err();
    assert_eq!(
        error.conversion(),
        sluice_protocol::adapter::AdapterConversion::Invalid
    );
    let (convert_snapshot, _) = snapshot(Protocol::AnthropicMessages, invalid_defer);
    let failure = convert_request(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        &convert_snapshot,
        &request,
    )
    .unwrap_err();
    assert_eq!(failure.error, RequestConversionError::InvalidBody);

    // A future display label is presentation only: it is treated as the
    // omitted form while the adaptive intent stays usable.
    let future_display = r#"{"model":"wire","max_tokens":64,"thinking":{"type":"adaptive","display":"loud"},"messages":[{"role":"user","content":"q"}]}"#;
    let (display_snapshot, _) = snapshot(Protocol::AnthropicMessages, future_display);
    decode_request(Protocol::AnthropicMessages, &display_snapshot, false)
        .expect("future display defaults to omitted");

    // A future reasoning context keeps the request on the target default.
    let future_context = r#"{"model":"wire","max_output_tokens":64,"reasoning":{"context":"sometimes"},"input":"q"}"#;
    let (context_snapshot, _) = snapshot(Protocol::OpenAiResponses, future_context);
    decode_request(Protocol::OpenAiResponses, &context_snapshot, false)
        .expect("future context defaults to the target default");

    let invalid_additional = r#"{"model":"wire","max_output_tokens":64,"input":[{"type":"additional_tools","role":"user","tools":[]},{"role":"user","content":"q"}]}"#;
    let (additional_snapshot, _) = snapshot(Protocol::OpenAiResponses, invalid_additional);
    assert!(decode_request(Protocol::OpenAiResponses, &additional_snapshot, false).is_err());

    let invalid_id = r#"{"model":"wire","max_output_tokens":64,"input":[{"type":"message","role":"user","id":7,"content":"q"}]}"#;
    let (id_snapshot, _) = snapshot(Protocol::OpenAiResponses, invalid_id);
    assert!(decode_request(Protocol::OpenAiResponses, &id_snapshot, false).is_err());
}

#[test]
fn c4_sources_are_accepted_by_the_request_view() {
    let overrides = BodyOverrides::new();
    let (_, public_options) = options(false, None, &overrides);
    let bodies = [
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":64,"thinking":{"type":"adaptive","display":"omitted"},"tools":[{"name":"lookup","input_schema":{"type":"object"},"defer_loading":true}],"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","max_output_tokens":64,"reasoning":{"context":"all_turns"},"input":[{"type":"message","role":"user","id":"msg_1","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","max_output_tokens":64,"input":[{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"extra","parameters":{"type":"object"}}]},{"role":"user","content":"q"}]}"#,
        ),
    ];
    for (source, body) in bodies {
        let (snapshot, _) = snapshot(source, body);
        let view = RequestView::build(source, &snapshot).unwrap();
        let target = if source == Protocol::OpenAiResponses {
            Protocol::OpenAiChat
        } else {
            Protocol::OpenAiResponses
        };
        let plan = view.prepare(target, &public_options).unwrap();
        let mut out = Vec::new();
        plan.encode_into(&mut out, CAP).unwrap();
    }
}
