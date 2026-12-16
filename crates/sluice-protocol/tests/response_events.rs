// SPDX-License-Identifier: Apache-2.0
//! Public event-level non-stream response primitives.
//!
//! These tests pin the boundary the later FFI/Go adapter will consume: one
//! strict bounded decode into owned, ordered, mutable response parts plus
//! separate original facts, and an encoder that consumes that representation
//! (never raw body bytes) for every conversation protocol.

use std::fmt::Write as _;
use std::fs;
use std::path::PathBuf;

use serde_json::{json, Value};
use sluice_protocol::response_events::{
    decode_response_events, encode_response_events, encode_response_events_counted,
    encode_response_events_with_context, InputTransformation, RawResponsesBypass,
    ResponseArguments, ResponseEncodeContext, ResponseEventIssue, ResponseEvents, ResponseFinish,
    ResponseLoss, ResponsePart, ResponsePartKind, ResponsePhase,
};
use sluice_protocol::Protocol;

fn protocol(id: &str) -> Protocol {
    Protocol::from_id(id).unwrap_or_else(|| panic!("unknown conversation protocol {id}"))
}

fn decoded(source: &str, body: &str) -> ResponseEvents {
    decode_response_events(protocol(source), body.as_bytes()).expect("strict decode")
}

fn encoded(target: &str, events: &ResponseEvents) -> Value {
    let bytes = encode_response_events(protocol(target), events).expect("event encode");
    serde_json::from_slice(&bytes).expect("encoded response is JSON")
}

fn encoded_with_context(
    target: &str,
    events: &ResponseEvents,
    context: &ResponseEncodeContext,
) -> Value {
    let bytes = encode_response_events_with_context(protocol(target), events, context)
        .expect("event encode");
    serde_json::from_slice(&bytes).expect("encoded response is JSON")
}

fn text_parts(events: &ResponseEvents) -> Vec<&ResponsePart> {
    events
        .parts
        .iter()
        .filter(|part| part.kind == ResponsePartKind::Text)
        .collect()
}

/// Assert one Go-shaped generated identity: `prefix` plus 24 lowercase hex
/// digits. Go's `newID` uses exactly this shape for every generated value.
fn assert_generated_id(value: &Value, prefix: &str) -> String {
    let id = value.as_str().expect("generated identity is a string");
    let suffix = id
        .strip_prefix(prefix)
        .unwrap_or_else(|| panic!("{id:?} does not carry prefix {prefix:?}"));
    assert_eq!(suffix.len(), 24, "{id:?} is not prefix plus 24 hex digits");
    assert!(
        suffix
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte)),
        "{id:?} is not lowercase 24-digit hex"
    );
    id.to_string()
}

#[test]
fn parts_are_owned_ordered_and_mutable() {
    let mut events = decoded(
        "openai-chat",
        r#"{
            "id":"chat_1","model":"wire-model",
            "choices":[{"index":0,"message":{
                "role":"assistant","reasoning_content":"plan","content":"answer",
                "tool_calls":[{"id":"call_a","type":"function",
                    "function":{"name":"lookup","arguments":"{\"city\":\"A\"}"}}]
            },"finish_reason":"tool_calls"}],
            "usage":{"prompt_tokens":7,"completion_tokens":3}
        }"#,
    );

    assert_eq!(events.facts.id, "chat_1");
    assert_eq!(events.facts.model, "wire-model");
    assert_eq!(events.facts.finish, ResponseFinish::ToolCalls);
    assert_eq!(events.facts.usage.input, Some(7));
    assert!(events.facts.usage.present);
    assert!(!events.facts.usage.invalid);

    assert_eq!(events.parts.len(), 3);
    assert_eq!(events.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(events.parts[0].text, "plan");
    assert_eq!(events.parts[1].kind, ResponsePartKind::Text);
    assert_eq!(events.parts[1].text, "answer");
    assert_eq!(events.parts[2].kind, ResponsePartKind::ToolCall);
    assert_eq!(events.parts[2].id, "call_a");
    assert_eq!(events.parts[2].name, "lookup");
    assert_eq!(
        events.parts[2].arguments.text.as_deref(),
        Some(r#"{"city":"A"}"#)
    );
    assert_eq!(
        events.parts[2].arguments.json.as_deref(),
        Some(r#"{"city":"A"}"#)
    );
    assert_eq!(events.parts[2].index, 2);

    // Suppress the thinking event and rewrite the tool arguments. Encoding
    // consumes the owned events, not the source body.
    events
        .parts
        .retain(|part| part.kind != ResponsePartKind::Thinking);
    let tool = events
        .parts
        .iter_mut()
        .find(|part| part.kind == ResponsePartKind::ToolCall)
        .expect("tool call");
    tool.arguments = ResponseArguments::from_text(r#"{"city":"B"}"#);
    let chat = encoded("openai-chat", &events);
    assert!(chat["choices"][0]["message"]
        .get("reasoning_content")
        .is_none());
    assert_eq!(chat["choices"][0]["message"]["content"], "answer");
    assert_eq!(
        chat["choices"][0]["message"]["tool_calls"][0]["function"]["arguments"],
        r#"{"city":"B"}"#
    );

    // Suppressing every text part leaves a tool-only Chat answer with null
    // content, matching a native Chat completion.
    events
        .parts
        .retain(|part| part.kind != ResponsePartKind::Text);
    let chat = encoded("openai-chat", &events);
    assert_eq!(chat["choices"][0]["message"]["content"], Value::Null);
    assert_eq!(chat["choices"][0]["finish_reason"], "tool_calls");
}

#[test]
fn responses_phase_and_late_reasoning_fields_round_trip() {
    let events = decoded(
        "openai-responses",
        r#"{
            "id":"resp_1","object":"response","status":"completed","model":"m1",
            "input_transformations":[
                {"id":"private_1","reason":"organization_mismatch"},
                {"id":"private_2","reason":"turn_boundary"},
                {"id":"private_3","reason":"not-a-known-reason"}
            ],
            "output":[
                {"type":"reasoning","id":"rs_1","summary":[]},
                {"type":"message","id":"msg_a","status":"completed","role":"assistant",
                 "phase":"commentary","content":[{"type":"output_text","text":"a","annotations":[]}]},
                {"type":"message","id":"msg_b","status":"completed","role":"assistant",
                 "phase":null,"content":[{"type":"output_text","text":"b","annotations":[]}]},
                {"type":"message","id":"msg_c","status":"completed","role":"assistant",
                 "content":[{"type":"output_text","text":"c","annotations":[]}]},
                {"type":"message","id":"msg_d","status":"completed","role":"assistant",
                 "phase":"","content":[{"type":"output_text","text":"d","annotations":[]}]},
                {"type":"reasoning","id":"rs_late",
                 "content":[{"type":"reasoning_text","text":"late field"}],
                 "encrypted_content":"SEALED_LATE"}
            ],
            "usage":{"input_tokens":4,"output_tokens":2}
        }"#,
    );

    let texts = text_parts(&events);
    assert_eq!(texts.len(), 4);
    assert_eq!(texts[0].phase, ResponsePhase::value("commentary"));
    assert_eq!(texts[1].phase, ResponsePhase::null());
    assert_eq!(texts[2].phase, ResponsePhase::absent());
    assert_eq!(texts[3].phase, ResponsePhase::value(""));

    let reasoning = events
        .parts
        .iter()
        .find(|part| part.text == "late field")
        .expect("reasoning content field");
    assert_eq!(reasoning.kind, ResponsePartKind::Thinking);
    assert_eq!(reasoning.id, "rs_late");
    assert_eq!(reasoning.opaque, "SEALED_LATE");
    assert_eq!(reasoning.origin, Some(Protocol::OpenAiResponses));

    assert_eq!(events.facts.input_transformations.len(), 3);
    assert_eq!(
        events.facts.input_transformations[0],
        InputTransformation::OrganizationMismatch
    );
    assert_eq!(
        events.facts.input_transformations[1],
        InputTransformation::TurnBoundary
    );
    assert_eq!(
        events.facts.input_transformations[2],
        InputTransformation::Unknown
    );

    let responses = encoded("openai-responses", &events);
    assert_generated_id(&responses["id"], "resp_");
    let output = responses["output"].as_array().expect("output array");
    let messages: Vec<&Value> = output
        .iter()
        .filter(|item| item["type"] == "message")
        .collect();
    assert_eq!(messages.len(), 4);
    let generated: Vec<String> = messages
        .iter()
        .map(|message| assert_generated_id(&message["id"], "msg_"))
        .collect();
    for (index, id) in generated.iter().enumerate() {
        assert!(
            !generated[..index].contains(id),
            "generated message identity was reused: {id}"
        );
    }
    for (message, id) in messages.iter().zip(["msg_a", "msg_b", "msg_c", "msg_d"]) {
        assert_ne!(message["id"], id, "a source message identity was reused");
    }
    assert_eq!(messages[0]["phase"], "commentary");
    assert_eq!(messages[1]["phase"], Value::Null);
    assert!(
        messages[2].get("phase").is_none(),
        "absent phase became present"
    );
    assert_eq!(messages[3]["phase"], "");

    let sealed = output
        .iter()
        .find(|item| item["id"] == "rs_late")
        .expect("sealed reasoning item");
    assert_eq!(sealed["summary"][0]["text"], "late field");
    assert_eq!(sealed["encrypted_content"], "SEALED_LATE");
    assert!(
        responses.get("input_transformations").is_none(),
        "finite diagnostics must not be re-emitted"
    );
}

#[test]
fn sealed_and_signed_reasoning_only_crosses_its_own_family() {
    let responses = decoded(
        "openai-responses",
        r#"{
            "id":"r","object":"response","status":"completed","model":"m",
            "output":[
                {"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"why"}],
                 "encrypted_content":"ENC"},
                {"type":"message","id":"msg_1","content":[{"type":"output_text","text":"ok"}]}
            ]
        }"#,
    );
    let own = encoded("openai-responses", &responses);
    assert_eq!(own["output"][0]["encrypted_content"], "ENC");
    assert_eq!(own["output"][0]["summary"][0]["text"], "why");
    let error =
        encode_response_events(Protocol::OpenAiChat, &responses).expect_err("sealed to chat");
    assert!(error.detail().contains("sealed") || error.detail().contains("signature"));

    let messages = decoded(
        "anthropic-messages",
        r#"{
            "id":"msg_1","type":"message","role":"assistant","model":"m",
            "content":[
                {"type":"thinking","thinking":"plan","signature":"SIG"},
                {"type":"redacted_thinking","data":"REDACTED"},
                {"type":"text","text":"ok"}
            ],
            "stop_reason":"end_turn"
        }"#,
    );
    let own = encoded("anthropic-messages", &messages);
    assert_eq!(own["content"][0]["signature"], "SIG");
    assert_eq!(own["content"][1]["data"], "REDACTED");
    let error = encode_response_events(Protocol::OpenAiResponses, &messages)
        .expect_err("messages sig to responses");
    assert!(error.detail().contains("signature") || error.detail().contains("sealed"));

    let gemini = decoded(
        "gemini",
        r#"{"candidates":[{"content":{"role":"model","parts":[
            {"text":"visible","thoughtSignature":"TEXT_SIG"},
            {"text":"hidden","thought":true,"thoughtSignature":"THINK_SIG"},
            {"functionCall":{"id":"call_1","name":"echo","args":{"text":"hi"}},
             "thoughtSignature":"CALL_SIG"}
        ]},"finishReason":"STOP"}],"modelVersion":"m"}"#,
    );
    let own = encoded("gemini", &gemini);
    let parts = own["candidates"][0]["content"]["parts"]
        .as_array()
        .expect("parts");
    assert_eq!(parts[0]["thoughtSignature"], "TEXT_SIG");
    assert_eq!(parts[1]["thoughtSignature"], "THINK_SIG");
    assert_eq!(parts[2]["thoughtSignature"], "CALL_SIG");
    for target in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Protocol::Ollama,
    ] {
        let error = encode_response_events(target, &gemini)
            .expect_err("Gemini signatures must not cross families");
        assert!(
            error.detail().contains("signature") || error.detail().contains("sealed"),
            "{target:?}: {error}"
        );
    }
}

#[test]
fn tool_argument_string_and_object_forms_keep_their_wire_shape() {
    let chat = decoded(
        "openai-chat",
        r#"{
            "model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,
             "tool_calls":[
               {"id":"call_a","type":"function","function":{"name":"a","arguments":"{\"z\":1, \"n\":9007199254740993}"}},
               {"id":"call_b","type":"function","function":{"name":"b","arguments":""}}
             ]},"finish_reason":"tool_calls"}]
        }"#,
    );
    assert_eq!(
        chat.parts[0].arguments.text.as_deref(),
        Some(r#"{"z":1, "n":9007199254740993}"#)
    );
    assert_eq!(
        chat.parts[0].arguments.json.as_deref(),
        Some(r#"{"z":1, "n":9007199254740993}"#)
    );
    assert_eq!(chat.parts[1].arguments.text.as_deref(), Some(""));
    assert_eq!(chat.parts[1].arguments.json, None);

    // Same-wire Chat keeps an intentionally empty argument string and an exact
    // non-empty string byte for byte.
    let own_bytes = encode_response_events(Protocol::OpenAiChat, &chat).expect("chat encode");
    let own = String::from_utf8(own_bytes).expect("UTF-8");
    assert!(own.contains(r#""arguments":"{\"z\":1, \"n\":9007199254740993}""#));
    assert!(own.contains(r#""arguments":"""#));

    // A target with an object member receives one JSON object for a non-empty
    // argument string, and `{}` for the parameterless call. Go writes a
    // json.RawMessage through encoding/json, which drops insignificant
    // whitespace while retaining every string and number lexeme.
    let messages = encoded("anthropic-messages", &chat);
    assert_eq!(
        messages["content"][0]["input"],
        json!({"z":1,"n":9007199254740993u64})
    );
    assert_eq!(messages["content"][1]["input"], json!({}));

    let anthropic = decoded(
        "anthropic-messages",
        r#"{"id":"msg","type":"message","role":"assistant","model":"m",
            "content":[{"type":"tool_use","id":"call_a","name":"a",
              "input":{"z":1,   "n":9007199254740993}}],
            "stop_reason":"tool_use"}"#,
    );
    let own_bytes =
        encode_response_events(Protocol::AnthropicMessages, &anthropic).expect("messages encode");
    let own = String::from_utf8(own_bytes).expect("UTF-8");
    assert!(
        own.contains(r#""input":{"z":1,"n":9007199254740993}"#),
        "object JSON did not match Go's compaction: {own}"
    );

    let mut rewritten = anthropic.clone();
    rewritten.parts[0].arguments = ResponseArguments::from_object_json(r#"{"city":"B"}"#);
    let gemini = encoded("gemini", &rewritten);
    assert_eq!(
        gemini["candidates"][0]["content"]["parts"][0]["functionCall"]["args"],
        json!({"city":"B"})
    );

    let responses = decoded(
        "openai-responses",
        r#"{"id":"r","status":"completed","model":"m","output":[
            {"type":"function_call","call_id":"call_a","name":"a","arguments":""}
        ]}"#,
    );
    assert_eq!(responses.parts[0].arguments.json.as_deref(), Some("{}"));
    let own = encoded("openai-responses", &responses);
    assert_eq!(own["output"][0]["arguments"], "{}");
    let messages = encoded("anthropic-messages", &responses);
    assert_eq!(messages["content"][0]["input"], json!({}));
}

#[test]
fn gemini_nonstream_rejects_parts_outside_the_go_output_boundary() {
    // The Go strict decoder accepts only text, thinking and function calls in
    // assistant output. Known media/server-tool parts are rejected rather than
    // retained as an opaque passthrough, and an empty part is not a valid
    // Gemini output part.
    for part in [
        r#"{}"#,
        r#"{"inlineData":{"mimeType":"image/png","data":"SYNTHETIC"}}"#,
        r#"{"inlineData":null}"#,
        r#"{"fileData":{"mimeType":"image/png","fileUri":"https://relay-a.example/x"}}"#,
        r#"{"executableCode":{"language":"python","code":"print(1)"}}"#,
        r#"{"codeExecutionResult":{"outcome":"OUTCOME_OK"}}"#,
        r#"{"media_resolution":{"width":1,"height":1}}"#,
        r#"{"functionResponse":{"name":"lookup"}}"#,
        r#"{"text":null}"#,
        r#"{"thought":true}"#,
    ] {
        let body = format!(
            r#"{{"candidates":[{{"content":{{"role":"model","parts":[{part}]}},"finishReason":"STOP"}}],"modelVersion":"m"}}"#
        );
        let error = decode_response_events(Protocol::Gemini, body.as_bytes())
            .expect_err(&format!("Gemini output part was accepted: {part}"));
        assert_eq!(error.issue, ResponseEventIssue::Unsupported, "{part}");
    }
}

#[test]
fn gemini_thought_only_signature_is_a_visible_text_part() {
    // Go keeps a part that has only thoughtSignature as an empty visible text
    // part; the thought flag is not interpreted without text or a call.
    let events = decoded(
        "gemini",
        r#"{"candidates":[{"content":{"role":"model","parts":[
            {"thought":true,"thoughtSignature":"SIG_ONLY"},
            {"text":"visible","thoughtSignature":"TEXT_SIG"}
        ]},"finishReason":"STOP"}],"modelVersion":"m"}"#,
    );
    assert_eq!(events.parts.len(), 2);
    assert_eq!(events.parts[0].kind, ResponsePartKind::Text);
    assert_eq!(events.parts[0].text, "");
    assert_eq!(events.parts[0].signature, "SIG_ONLY");
    assert_eq!(events.parts[1].kind, ResponsePartKind::Text);
    assert_eq!(events.parts[1].signature, "TEXT_SIG");

    let own = encoded("gemini", &events);
    assert_eq!(
        own["candidates"][0]["content"]["parts"][0],
        json!({"text": "", "thoughtSignature": "SIG_ONLY"})
    );
}

#[test]
fn gemini_nonstream_preserves_accepted_part_order_and_signature_shapes() {
    let events = decoded(
        "gemini",
        r#"{"candidates":[{"content":{"role":"model","parts":[
            {"text":"first"},
            {"text":""},
            {"text":"plan","thought":true,"thoughtSignature":"THINK_SIG"},
            {"thoughtSignature":"SIG_ONLY"},
            {"functionCall":{"id":"call_wire","name":"lookup",
             "args":{"z":1, "n":9007199254740993}}},
            {"functionCall":{"name":"generate","args":{}}}
        ]},"finishReason":"STOP"}],"modelVersion":"wire-model"}"#,
    );
    assert_eq!(events.parts.len(), 6);
    assert_eq!(
        events
            .parts
            .iter()
            .map(|part| part.kind)
            .collect::<Vec<_>>(),
        vec![
            ResponsePartKind::Text,
            ResponsePartKind::Text,
            ResponsePartKind::Thinking,
            ResponsePartKind::Text,
            ResponsePartKind::ToolCall,
            ResponsePartKind::ToolCall,
        ]
    );
    assert_eq!(events.parts[1].text, "");
    assert_eq!(events.parts[1].signature, "");
    assert_eq!(events.parts[2].text, "plan");
    assert_eq!(events.parts[2].signature, "THINK_SIG");
    assert_eq!(events.parts[2].origin, Some(Protocol::Gemini));
    assert_eq!(events.parts[3].text, "");
    assert_eq!(events.parts[3].signature, "SIG_ONLY");
    assert_eq!(events.parts[3].origin, Some(Protocol::Gemini));
    assert_eq!(events.parts[4].id, "call_wire");
    assert_eq!(
        events.parts[4].arguments.json.as_deref(),
        Some(r#"{"z":1, "n":9007199254740993}"#)
    );
    assert_eq!(events.parts[5].id, "");

    // An empty text part without a signature is not a Gemini output part: Go
    // skips it, while an explicit signature-only part is a visible empty text
    // part. The accepted source order is otherwise retained.
    let output = encoded("gemini", &events);
    let parts = output["candidates"][0]["content"]["parts"]
        .as_array()
        .expect("parts");
    assert_eq!(parts.len(), 5);
    assert_eq!(parts[0], json!({"text":"first"}));
    assert_eq!(
        parts[1],
        json!({"text":"plan","thought":true,"thoughtSignature":"THINK_SIG"})
    );
    assert_eq!(parts[2], json!({"text":"","thoughtSignature":"SIG_ONLY"}));
    assert_eq!(parts[3]["functionCall"]["id"], "call_wire");
    assert_eq!(parts[3]["functionCall"]["name"], "lookup");
    assert_eq!(
        parts[3]["functionCall"]["args"],
        json!({"z":1,"n":9007199254740993u64})
    );
    assert_generated_id(&parts[4]["functionCall"]["id"], "call_");
    assert_eq!(parts[4]["functionCall"]["args"], json!({}));
}

#[test]
fn gemini_missing_and_empty_parts_follow_the_go_output_shape() {
    for body in [
        r#"{"candidates":[{"content":{"role":"model"},"finishReason":"STOP"}],"modelVersion":"m"}"#,
        r#"{"candidates":[{"content":{"role":"model","parts":null},"finishReason":"STOP"}],"modelVersion":"m"}"#,
        r#"{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}],"modelVersion":"m"}"#,
        r#"{"candidates":[{"content":null,"finishReason":"STOP"}],"modelVersion":"m"}"#,
        r#"{"candidates":[{"finishReason":"STOP"}],"modelVersion":"m"}"#,
    ] {
        let events = decoded("gemini", body);
        assert!(events.parts.is_empty(), "{body}");
        let output = encoded("gemini", &events);
        assert_eq!(
            output["candidates"][0]["content"]["parts"],
            json!([{"text":""}]),
            "{body}"
        );
    }

    // A source with only an empty text part and no signature is likewise the
    // same single empty text part Go writes for an otherwise empty response.
    let events = decoded(
        "gemini",
        r#"{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"modelVersion":"m"}"#,
    );
    assert_eq!(events.parts.len(), 1);
    assert_eq!(events.parts[0].kind, ResponsePartKind::Text);
    assert_eq!(
        encoded("gemini", &events)["candidates"][0]["content"]["parts"],
        json!([{"text":""}])
    );
}

#[test]
fn gemini_signature_origin_is_native_only_and_covers_its_own_part() {
    let events = decoded(
        "gemini",
        r#"{"candidates":[{"content":{"role":"model","parts":[
            {"text":"visible","thoughtSignature":"TEXT_SIG"},
            {"text":"hidden","thought":true,"thoughtSignature":"THINK_SIG"},
            {"functionCall":{"id":"call_signed","name":"echo","args":{"x":1}},
             "thoughtSignature":"CALL_SIG"}
        ]},"finishReason":"STOP"}],"modelVersion":"m"}"#,
    );
    for (index, signature) in ["TEXT_SIG", "THINK_SIG", "CALL_SIG"].iter().enumerate() {
        assert_eq!(events.parts[index].signature, *signature);
        assert_eq!(events.parts[index].origin, Some(Protocol::Gemini));
    }
    let own = encoded("gemini", &events);
    let own = serde_json::to_string(&own).expect("encoded Gemini JSON");
    for signature in ["TEXT_SIG", "THINK_SIG", "CALL_SIG"] {
        assert!(own.contains(signature), "{own}");
    }

    // Signatures never migrate to another protocol family.
    for target in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Protocol::Ollama,
    ] {
        let error = encode_response_events(target, &events).expect_err("signature crossed");
        assert_eq!(error.issue, ResponseEventIssue::Unsupported, "{target:?}");
    }

    // A signature is valid only while its event keeps the producing family.
    for origin in [None, Some(Protocol::AnthropicMessages)] {
        let mut foreign = events.clone();
        foreign.parts[0].origin = origin;
        let error = encode_response_events(Protocol::Gemini, &foreign)
            .expect_err("foreign signature reached Gemini");
        assert_eq!(error.issue, ResponseEventIssue::Unsupported);
    }
}

#[test]
fn gemini_object_arguments_follow_go_compaction_and_keep_lexemes() {
    let source_args = r#"{"z":1,   "n":9007199254740993, "s":"a\u2028b", "h":"<&>"}"#;
    let body = format!(
        r#"{{"candidates":[{{"content":{{"role":"model","parts":[
            {{"functionCall":{{"id":"call_wire","name":"lookup","args":{source_args}}}}}
        ]}},"finishReason":"STOP"}}],"modelVersion":"m"}}"#
    );
    let mut events = decoded("gemini", &body);
    assert_eq!(events.parts[0].arguments.text, None);
    assert_eq!(
        events.parts[0].arguments.json.as_deref(),
        Some(source_args),
        "the decoded event keeps the exact source object"
    );

    // object-member targets compact a raw object exactly like Go's
    // encoding/json writes a json.RawMessage.
    let compacted = r#"{"z":1,"n":9007199254740993,"s":"a\u2028b","h":"<&>"}"#;
    let gemini = String::from_utf8(encode_response_events(Protocol::Gemini, &events).unwrap())
        .expect("UTF-8 Gemini");
    assert!(
        gemini.contains(&format!(r#""args":{compacted}"#)),
        "Gemini object arguments did not match Go: {gemini}"
    );
    let messages =
        String::from_utf8(encode_response_events(Protocol::AnthropicMessages, &events).unwrap())
            .expect("UTF-8 Messages");
    assert!(
        messages.contains(&format!(r#""input":{compacted}"#)),
        "Messages object arguments did not match Go: {messages}"
    );
    let ollama = String::from_utf8(encode_response_events(Protocol::Ollama, &events).unwrap())
        .expect("UTF-8 Ollama");
    assert!(
        ollama.contains(&format!(r#""arguments":{compacted}"#)),
        "Ollama object arguments did not match Go: {ollama}"
    );

    // String-member targets keep the exact source text, including spaces and
    // the source's escape lexeme. Go only compacts when the target takes an
    // object member.
    let chat = encoded("openai-chat", &events);
    assert_eq!(
        chat["choices"][0]["message"]["tool_calls"][0]["function"]["arguments"],
        source_args
    );
    let responses = encoded("openai-responses", &events);
    assert_eq!(responses["output"][0]["arguments"], source_args);

    // A restoration rewrites both forms; the object target still compacts the
    // restored object rather than emitting either stale whitespace or a stale
    // pre-restoration value.
    let restored = r#"{"z":1,   "n":9007199254740993, "city":"B"}"#;
    events.parts[0].arguments = ResponseArguments {
        text: Some(restored.into()),
        json: Some(restored.into()),
    };
    let gemini = String::from_utf8(encode_response_events(Protocol::Gemini, &events).unwrap())
        .expect("UTF-8 Gemini");
    assert!(
        gemini.contains(r#""args":{"z":1,"n":9007199254740993,"city":"B"}"#),
        "restored Gemini arguments did not match Go: {gemini}"
    );
    let chat = encoded("openai-chat", &events);
    assert_eq!(
        chat["choices"][0]["message"]["tool_calls"][0]["function"]["arguments"],
        restored
    );
}

#[test]
fn gemini_object_arguments_keep_out_of_range_number_lexemes() {
    let huge_integer = "9".repeat(400);
    let source_args = format!(
        r#"{{"over":1e400,"negative":-1e400,"precise":1.7976931348623157e309,"under":1e-400,"huge":{huge_integer}}}"#
    );
    let body = format!(
        r#"{{"candidates":[{{"content":{{"role":"model","parts":[
            {{"functionCall":{{"id":"call_wire","name":"lookup","args":{source_args}}}}}
        ]}},"finishReason":"STOP"}}],"modelVersion":"m"}}"#
    );
    let events = decoded("gemini", &body);
    assert_eq!(events.parts[0].arguments.text, None);
    assert_eq!(
        events.parts[0].arguments.json.as_deref(),
        Some(source_args.as_str()),
        "the decoded event keeps the exact source object"
    );

    let gemini = String::from_utf8(encode_response_events(Protocol::Gemini, &events).unwrap())
        .expect("UTF-8 Gemini");
    assert!(
        gemini.contains(&format!(r#""args":{source_args}"#)),
        "Gemini object arguments did not keep the Go lexemes: {gemini}"
    );
    let messages =
        String::from_utf8(encode_response_events(Protocol::AnthropicMessages, &events).unwrap())
            .expect("UTF-8 Messages");
    assert!(
        messages.contains(&format!(r#""input":{source_args}"#)),
        "Messages object arguments did not keep the Go lexemes: {messages}"
    );
    let chat = encoded("openai-chat", &events);
    assert_eq!(
        chat["choices"][0]["message"]["tool_calls"][0]["function"]["arguments"],
        source_args.as_str()
    );

    // The number fallback must still enforce the native strict boundary.
    for (args, issue) in [
        (
            r#"{"n":1e400,"\u006e":2}"#,
            ResponseEventIssue::DuplicateKey,
        ),
        (r#"{"n":1e400,"s":"\uD800"}"#, ResponseEventIssue::Malformed),
        (r#"{"n":1e400,}"#, ResponseEventIssue::Malformed),
        (r#"{"n":1e400.5}"#, ResponseEventIssue::Malformed),
        (r#"{"n":01}"#, ResponseEventIssue::Malformed),
        (r#"{"n":1e}"#, ResponseEventIssue::Malformed),
        (r#"{"n":1e400"#, ResponseEventIssue::Malformed),
    ] {
        let body = format!(
            r#"{{"candidates":[{{"content":{{"role":"model","parts":[
                {{"functionCall":{{"name":"lookup","args":{args}}}}}
            ]}},"finishReason":"STOP"}}]}}"#
        );
        assert_eq!(
            decode_response_events(Protocol::Gemini, body.as_bytes())
                .unwrap_err()
                .issue,
            issue,
            "{args}"
        );
    }
}

#[test]
fn ollama_to_chat_rejects_adjacent_numbers_in_string_arguments() {
    for arguments in [r#"{"x":1-1e400}"#, r#"{"x":01e400}"#, r#"{"x":1-2.5}"#] {
        let body = json!({
            "model": "m",
            "message": {"role": "assistant", "tool_calls": [{
                "function": {"name": "lookup", "arguments": arguments}
            }]},
            "done": true,
            "done_reason": "stop"
        });
        let result = decode_response_events(Protocol::Ollama, body.to_string().as_bytes())
            .and_then(|events| encode_response_events(Protocol::OpenAiChat, &events))
            .map(|bytes| String::from_utf8(bytes).expect("UTF-8 Chat"));
        assert_eq!(
            result
                .expect_err("invalid Ollama arguments reached Chat")
                .issue,
            ResponseEventIssue::Malformed,
            "{arguments}"
        );
    }
}

#[test]
fn gemini_wire_strings_escape_line_separators_but_not_html() {
    let text = "a\u{2028}b\u{2029}c<&>";
    let body = json!({
        "candidates": [{
            "content": {"role": "model", "parts": [{
                "text": text,
                "thoughtSignature": text,
            }]},
            "finishReason": "STOP",
        }],
        "modelVersion": "m",
    })
    .to_string();
    let events = decoded("gemini", &body);
    let wire =
        String::from_utf8(encode_response_events(Protocol::Gemini, &events).unwrap()).unwrap();
    assert!(wire.contains(r"\u2028"), "{wire}");
    assert!(wire.contains(r"\u2029"), "{wire}");
    assert!(!wire.contains('\u{2028}'), "{wire}");
    assert!(!wire.contains('\u{2029}'), "{wire}");
    assert!(wire.contains("<&>"), "{wire}");
    assert!(!wire.contains(r"\u003c"), "{wire}");

    // The same Go string escaping applies to every target's text member.
    let unsigned = decoded(
        "gemini",
        &json!({
            "candidates": [{
                "content": {"role": "model", "parts": [{"text": text}]},
                "finishReason": "STOP",
            }],
            "modelVersion": "m",
        })
        .to_string(),
    );
    for target in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Protocol::Ollama,
    ] {
        let wire = String::from_utf8(encode_response_events(target, &unsigned).unwrap())
            .expect("UTF-8 target");
        assert!(wire.contains(r"\u2028"), "{target:?}: {wire}");
        assert!(wire.contains(r"\u2029"), "{target:?}: {wire}");
        assert!(!wire.contains('\u{2028}'), "{target:?}: {wire}");
        assert!(!wire.contains('\u{2029}'), "{target:?}: {wire}");
    }
}

#[test]
fn gemini_same_wire_ids_are_preserved_and_missing_ids_are_generated() {
    let body = r#"{"candidates":[{"content":{"role":"model","parts":[
        {"functionCall":{"id":"call_keep","name":"lookup","args":{}}},
        {"functionCall":{"id":"","name":"fresh","args":{}}}
    ]},"finishReason":"STOP"}],"modelVersion":"m"}"#;
    let events = decoded("gemini", body);
    assert_eq!(events.parts[0].id, "call_keep");
    assert_eq!(events.parts[1].id, "");
    for target in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Protocol::Gemini,
        Protocol::Ollama,
    ] {
        let wire =
            String::from_utf8(encode_response_events(target, &events).expect("encode target"))
                .expect("UTF-8 target");
        assert!(wire.contains("call_keep"), "{target:?}: {wire}");
        let generated = wire.match_indices("call_").any(|(start, _)| {
            wire.get(start + "call_".len()..start + "call_".len() + 24)
                .is_some_and(|suffix| {
                    suffix
                        .bytes()
                        .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
                })
        });
        assert!(
            generated,
            "missing generated call id for {target:?}: {wire}"
        );
    }
}

#[test]
fn gemini_nonstream_failures_match_the_strict_oracle() {
    for (body, issue) in [
        (
            r#"{"error":{"code":500,"message":"private"}}"#,
            ResponseEventIssue::UpstreamFailed,
        ),
        (
            r#"{"candidates":[{"content":{"role":"model","parts":[{"text":"x"}]}}],"modelVersion":"m"}"#,
            ResponseEventIssue::UpstreamFailed,
        ),
        (
            r#"{"candidates":[{"content":{"role":"model","parts":[{"text":"x"}]},"finishReason":"OTHER"}],"modelVersion":"m"}"#,
            ResponseEventIssue::UnmappedFinish,
        ),
        (
            r#"{"candidates":[{"content":{"parts":[{"text":"a"}]},"finishReason":"STOP"},{"content":{"parts":[{"text":"b"}]},"finishReason":"STOP"}]}"#,
            ResponseEventIssue::Unsupported,
        ),
        (
            r#"{"candidates":[{"content":{"parts":[{"functionResponse":{"name":"f"}}]},"finishReason":"STOP"}]}"#,
            ResponseEventIssue::Unsupported,
        ),
        (
            r#"{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"SYNTHETIC"}}]},"finishReason":"STOP"}]}"#,
            ResponseEventIssue::Unsupported,
        ),
        (
            r#"{"candidates":[{"content":{"parts":[{}]},"finishReason":"STOP"}]}"#,
            ResponseEventIssue::Unsupported,
        ),
        (
            r#"{"candidates":[{"content":{"parts":[{"text":"x","extra":1}]},"finishReason":"STOP"}]}"#,
            ResponseEventIssue::Unsupported,
        ),
        (
            r#"{"candidates":[],"modelVersion":"m"}"#,
            ResponseEventIssue::UpstreamFailed,
        ),
        // A null error is absent for Go's object getter, but "error" is still
        // not one of the five members the strict Gemini response admits.
        (
            r#"{"error":null,"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"modelVersion":"m"}"#,
            ResponseEventIssue::Unsupported,
        ),
    ] {
        let error = decode_response_events(Protocol::Gemini, body.as_bytes())
            .expect_err(&format!("Gemini failure was accepted: {body}"));
        assert_eq!(error.issue, issue, "{body}");
    }

    // A prompt-level block is a content-filter terminal without candidates.
    let blocked = decoded(
        "gemini",
        r#"{"promptFeedback":{"blockReason":"SAFETY"},"modelVersion":"m"}"#,
    );
    assert_eq!(blocked.facts.finish, ResponseFinish::ContentFilter);
    assert_eq!(
        encoded("gemini", &blocked)["candidates"][0]["finishReason"],
        "SAFETY"
    );
}

#[test]
fn usage_presence_invalid_zero_and_stop_are_original_facts() {
    let absent = decoded(
        "openai-chat",
        r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}"#,
    );
    assert!(!absent.facts.usage.present);
    assert!(!absent.facts.usage.invalid);
    assert!(!absent.facts.usage.is_known());

    let zero = decoded(
        "openai-chat",
        r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}],
            "usage":{"prompt_tokens":0,"completion_tokens":0,
             "prompt_tokens_details":{"cached_tokens":0},
             "completion_tokens_details":{"reasoning_tokens":0}}}"#,
    );
    assert!(zero.facts.usage.present);
    assert!(!zero.facts.usage.invalid);
    assert_eq!(zero.facts.usage.input, Some(0));
    assert_eq!(zero.facts.usage.output, Some(0));
    assert_eq!(zero.facts.usage.cached, Some(0));
    assert_eq!(zero.facts.usage.reasoning, Some(0));
    assert!(zero.facts.usage.is_known());

    let invalid = decoded(
        "openai-chat",
        r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}],
            "usage":{"prompt_tokens":-1,"completion_tokens":2}}"#,
    );
    assert!(invalid.facts.usage.present);
    assert!(invalid.facts.usage.invalid);
    assert!(!invalid.facts.usage.is_known());
    assert_eq!(invalid.facts.usage.input, None);
    assert_eq!(invalid.facts.usage.output, None);

    let messages = decoded(
        "anthropic-messages",
        r#"{"id":"msg","type":"message","role":"assistant","model":"m",
            "content":[{"type":"text","text":"x"}],
            "stop_reason":"stop_sequence","stop_sequence":"END",
            "usage":{"input_tokens":3,"cache_creation_input_tokens":1,"cache_read_input_tokens":2,"output_tokens":4}}"#,
    );
    assert_eq!(messages.facts.finish, ResponseFinish::Stop);
    assert_eq!(messages.facts.stop_sequence.as_deref(), Some("END"));
    assert_eq!(messages.facts.usage.input, Some(6));
    assert_eq!(messages.facts.usage.cache_write, Some(1));
    assert_eq!(messages.facts.usage.cached, Some(2));
    let own = encoded("anthropic-messages", &messages);
    assert_eq!(own["stop_reason"], "stop_sequence");
    assert_eq!(own["stop_sequence"], "END");
    assert_eq!(own["usage"]["input_tokens"], 3);
    assert_eq!(own["usage"]["cache_creation_input_tokens"], 1);
    assert_eq!(own["usage"]["cache_read_input_tokens"], 2);
}

#[test]
fn malformed_duplicate_too_large_and_unmapped_bodies_fail_typed() {
    assert_eq!(
        decode_response_events(
            Protocol::OpenAiChat,
            format!(
                "{{{}",
                "x".repeat(sluice_protocol::response_events::RESPONSE_EVENT_MAX_BODY_BYTES)
            )
            .as_bytes()
        )
        .unwrap_err()
        .issue,
        ResponseEventIssue::TooLarge
    );

    assert_eq!(
        decode_response_events(Protocol::OpenAiChat, br#"{"choices":"#)
            .unwrap_err()
            .issue,
        ResponseEventIssue::Malformed
    );
    assert_eq!(
        decode_response_events(Protocol::OpenAiChat, br#"{"choices":[],"choices":[]}"#)
            .unwrap_err()
            .issue,
        ResponseEventIssue::DuplicateKey
    );
    assert_eq!(
        decode_response_events(Protocol::OpenAiChat, br#"{"error":{"message":"private"}}"#)
            .unwrap_err()
            .issue,
        ResponseEventIssue::UpstreamFailed
    );
    assert_eq!(
        decode_response_events(
            Protocol::OpenAiChat,
            br#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"sparkle"}]}"#
        )
        .unwrap_err()
        .issue,
        ResponseEventIssue::UnmappedFinish
    );
    assert_eq!(
        decode_response_events(
            Protocol::OpenAiResponses,
            br#"{"id":"r","status":"failed","model":"m","error":{"message":"private"}}"#
        )
        .unwrap_err()
        .issue,
        ResponseEventIssue::UpstreamFailed
    );

    // Text array parts collapse into one event, so tool calls (one event each)
    // exercise the semantic part bound.
    let mut calls = String::from("[");
    for index in 0..=sluice_protocol::response_events::RESPONSE_EVENT_MAX_PARTS {
        if index > 0 {
            calls.push(',');
        }
        calls.push_str(r#"{"type":"function","function":{"name":"f","arguments":"{}"}}"#);
    }
    calls.push(']');
    let body = format!(
        r#"{{"model":"m","choices":[{{"index":0,"message":{{"role":"assistant","content":null,"tool_calls":{calls}}},"finish_reason":"tool_calls"}}]}}"#
    );
    assert_eq!(
        decode_response_events(Protocol::OpenAiChat, body.as_bytes())
            .unwrap_err()
            .issue,
        ResponseEventIssue::TooLarge
    );
}

#[test]
fn raw_responses_bypass_is_validated_and_strips_only_private_diagnostics() {
    let exact = br#" { "id":"resp_exact", "status":"completed", "output":[
        {"type":"reasoning","id":"rs_exact","encrypted_content":"SEALED","summary":[]},
        {"type":"message","id":"msg_exact","content":[{"type":"output_text","text":"answer"}]}
    ] } "#;
    let events = decode_response_events(Protocol::OpenAiResponses, exact).expect("native response");
    let RawResponsesBypass { cleaned_body } = events.raw_responses.expect("Responses bypass");
    assert!(
        cleaned_body.is_none(),
        "clean input must be reusable exactly"
    );

    let dirty = format!(
        r#"{{"input_transformations":[{{"id":"PRIVATE_MARKER","reason":"turn_boundary"}}], {}"#,
        std::str::from_utf8(exact)
            .unwrap()
            .trim_start()
            .strip_prefix('{')
            .unwrap()
    );
    let events = decode_response_events(Protocol::OpenAiResponses, dirty.as_bytes())
        .expect("dirty response");
    assert_eq!(
        events.facts.input_transformations,
        vec![InputTransformation::TurnBoundary]
    );
    let RawResponsesBypass { cleaned_body } = events.raw_responses.expect("Responses bypass");
    let cleaned = String::from_utf8(cleaned_body.expect("diagnostics require a rewrite")).unwrap();
    assert!(!cleaned.contains("PRIVATE_MARKER"));
    assert!(cleaned.contains("SEALED"));
    let cleaned_value: Value = serde_json::from_str(&cleaned).expect("clean JSON");
    let original: Value = serde_json::from_slice(exact).expect("original JSON");
    assert_eq!(cleaned_value, original);

    assert!(decoded(
        "openai-chat",
        r#"{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}]}"#
    )
    .raw_responses
    .is_none());
}

#[test]
fn every_conversation_source_encodes_to_every_target() {
    let cases = [
        (
            "openai-chat",
            include_str!(
                "../../../testdata/conformance/response/response-same-openai-chat-text.json"
            ),
        ),
        (
            "openai-responses",
            include_str!(
                "../../../testdata/conformance/response/response-same-openai-responses-text.json"
            ),
        ),
        (
            "anthropic-messages",
            include_str!(
                "../../../testdata/conformance/response/response-same-anthropic-messages-text.json"
            ),
        ),
        (
            "gemini",
            include_str!("../../../testdata/conformance/response/response-same-gemini-text.json"),
        ),
        (
            "ollama",
            include_str!("../../../testdata/conformance/response/response-same-ollama-text.json"),
        ),
    ];
    let targets = [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Protocol::Gemini,
        Protocol::Ollama,
    ];
    for (source, fixture) in cases {
        let fixture: Value = serde_json::from_str(fixture).expect("fixture JSON");
        let body = fixture["upstream_body"].as_str().expect("upstream body");
        let events = decoded(source, body);
        for target in targets {
            let bytes = encode_response_events(target, &events)
                .unwrap_or_else(|error| panic!("{source} -> {target:?}: {error}"));
            let output: Value = serde_json::from_slice(&bytes).expect("output JSON");
            assert_eq!(
                output["model"]
                    .as_str()
                    .or_else(|| output["modelVersion"].as_str()),
                Some("wire-large")
            );
        }
    }
}

#[test]
fn ollama_created_at_is_a_valid_wire_timestamp_without_caller_context() {
    let events = decoded(
        "openai-chat",
        r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}"#,
    );
    let ollama = encoded("ollama", &events);
    assert_eq!(ollama["created_at"], "1970-01-01T00:00:00Z");
}

#[test]
fn source_envelope_identity_is_never_reused_without_a_context_override() {
    let chat = decoded(
        "openai-chat",
        r#"{"id":"chat_up","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}]}"#,
    );
    assert_generated_id(&encoded("openai-chat", &chat)["id"], "chatcmpl-");
    assert_generated_id(&encoded("openai-responses", &chat)["id"], "resp_");
    assert_generated_id(&encoded("anthropic-messages", &chat)["id"], "msg_");
    assert_generated_id(&encoded("gemini", &chat)["responseId"], "");

    let responses = decoded(
        "openai-responses",
        r#"{"id":"resp_up","status":"completed","model":"m","output":[]}"#,
    );
    assert_generated_id(&encoded("openai-responses", &responses)["id"], "resp_");

    let messages = decoded(
        "anthropic-messages",
        r#"{"id":"msg_up","type":"message","role":"assistant","model":"m","content":[],"stop_reason":"end_turn"}"#,
    );
    assert_generated_id(&encoded("anthropic-messages", &messages)["id"], "msg_");

    let gemini = decoded(
        "gemini",
        r#"{"candidates":[{"content":{"role":"model","parts":[{"text":"x"}]},"finishReason":"STOP"}],"responseId":"gem_up"}"#,
    );
    assert_generated_id(&encoded("gemini", &gemini)["responseId"], "");
}

#[test]
fn caller_context_supplies_generated_identities_and_the_clock() {
    let events = decoded(
        "openai-responses",
        r#"{"id":"resp_source","status":"completed","model":"m","output":[
            {"type":"message","content":[{"type":"output_text","text":"done"}]},
            {"type":"function_call","call_id":"","name":"lookup","arguments":"{}"}
        ]}"#,
    );
    let context = ResponseEncodeContext {
        response_id: "resp_context".into(),
        created_unix: 1_735_689_600,
        created_at: "2026-01-01T00:00:00Z".into(),
        id_seed: "seed".into(),
    };

    let responses = encoded_with_context("openai-responses", &events, &context);
    assert_eq!(responses["id"], "resp_context");
    assert_eq!(responses["created_at"], 1_735_689_600);
    assert_generated_id(&responses["output"][0]["id"], "msg_");
    assert_generated_id(&responses["output"][1]["id"], "fc_");
    assert_generated_id(&responses["output"][1]["call_id"], "call_");

    let chat = encoded_with_context("openai-chat", &events, &context);
    assert_eq!(chat["id"], "resp_context");
    assert_eq!(chat["created"], 1_735_689_600);
    assert_generated_id(
        &chat["choices"][0]["message"]["tool_calls"][0]["id"],
        "call_",
    );

    let messages = encoded_with_context("anthropic-messages", &events, &context);
    assert_eq!(messages["id"], "resp_context");
    assert_generated_id(&messages["content"][1]["id"], "call_");

    let gemini = encoded_with_context("gemini", &events, &context);
    assert_eq!(gemini["responseId"], "resp_context");
    assert_generated_id(
        &gemini["candidates"][0]["content"]["parts"][1]["functionCall"]["id"],
        "call_",
    );

    let ollama = encoded_with_context("ollama", &events, &context);
    assert_eq!(ollama["created_at"], "2026-01-01T00:00:00Z");
    assert_generated_id(&ollama["message"]["tool_calls"][0]["id"], "call_");

    // A Responses reasoning item without a source id uses the same seed.
    let reasoning = decoded(
        "openai-responses",
        r#"{"id":"resp_source","status":"completed","model":"m","output":[
            {"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}]}
        ]}"#,
    );
    let responses = encoded_with_context("openai-responses", &reasoning, &context);
    assert_generated_id(&responses["output"][0]["id"], "rs_");
}

#[test]
fn duplicate_tool_call_ids_follow_each_native_sources_rule() {
    let chat = r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,
        "tool_calls":[
            {"id":"call_dup","type":"function","function":{"name":"a","arguments":"{}"}},
            {"id":"call_dup","type":"function","function":{"name":"b","arguments":"{}"}}
        ]},"finish_reason":"tool_calls"}]}"#;
    assert_eq!(
        decode_response_events(Protocol::OpenAiChat, chat.as_bytes())
            .unwrap_err()
            .issue,
        ResponseEventIssue::InvalidToolCallId
    );

    let messages = decoded(
        "anthropic-messages",
        r#"{"id":"msg","type":"message","role":"assistant","model":"m","content":[
            {"type":"tool_use","id":"call_dup","name":"a","input":{}},
            {"type":"tool_use","id":"call_dup","name":"b","input":{}}
        ],"stop_reason":"tool_use"}"#,
    );
    assert_eq!(messages.parts[0].id, "call_dup");
    assert_eq!(messages.parts[1].id, "call_dup");
    let own = encoded("anthropic-messages", &messages);
    assert_eq!(own["content"][0]["id"], "call_dup");
    assert_eq!(own["content"][1]["id"], "call_dup");

    let gemini = decoded(
        "gemini",
        r#"{"candidates":[{"content":{"role":"model","parts":[
            {"functionCall":{"id":"call_dup","name":"a","args":{}}},
            {"functionCall":{"id":"call_dup","name":"b","args":{}}}
        ]},"finishReason":"STOP"}],"modelVersion":"m"}"#,
    );
    assert_eq!(gemini.parts[0].id, "call_dup");
    assert_eq!(gemini.parts[1].id, "call_dup");
    let own = encoded("gemini", &gemini);
    assert_eq!(
        own["candidates"][0]["content"]["parts"][0]["functionCall"]["id"],
        "call_dup"
    );
    assert_eq!(
        own["candidates"][0]["content"]["parts"][1]["functionCall"]["id"],
        "call_dup"
    );

    let ollama = decoded(
        "ollama",
        r#"{"model":"m","done":true,"done_reason":"stop","message":{"role":"assistant","content":"",
            "tool_calls":[
                {"id":"call_dup","function":{"name":"a","arguments":{}}},
                {"id":"call_dup","function":{"name":"b","arguments":{}}}
            ]}}"#,
    );
    assert_eq!(ollama.parts[0].id, "call_dup");
    assert_eq!(ollama.parts[1].id, "call_dup");
    let own = encoded("ollama", &ollama);
    assert_eq!(own["message"]["tool_calls"][0]["id"], "call_dup");
    assert_eq!(own["message"]["tool_calls"][1]["id"], "call_dup");

    let responses = decoded(
        "openai-responses",
        r#"{"id":"resp","status":"completed","model":"m","output":[
            {"type":"function_call","call_id":"call_dup","name":"a","arguments":"{}"},
            {"type":"function_call","call_id":"call_dup","name":"b","arguments":"{}"}
        ]}"#,
    );
    assert_eq!(responses.parts[0].id, "call_dup");
    assert_eq!(responses.parts[1].id, "call_dup");
    let own = encoded("openai-responses", &responses);
    assert_eq!(own["output"][0]["call_id"], "call_dup");
    assert_eq!(own["output"][1]["call_id"], "call_dup");
}

#[test]
fn anthropic_tool_ids_are_sanitized_for_the_messages_wire() {
    let messages = decoded(
        "anthropic-messages",
        r#"{"id":"msg","type":"message","role":"assistant","model":"m","content":[
            {"type":"tool_use","id":"bad id!","name":"lookup","input":{}}
        ],"stop_reason":"tool_use"}"#,
    );
    assert_eq!(messages.parts[0].id, "bad id!");
    let own = encoded("anthropic-messages", &messages);
    assert_eq!(own["content"][0]["id"], "bad_id_");
    assert_eq!(
        encoded("openai-chat", &messages)["choices"][0]["message"]["tool_calls"][0]["id"],
        "bad id!"
    );
}

#[test]
fn missing_tool_ids_are_generated_at_encode_from_the_caller_context() {
    let cases = [
        (
            "openai-chat",
            r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,
                "tool_calls":[{"id":"","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
                "finish_reason":"tool_calls"}]}"#,
        ),
        (
            "openai-responses",
            r#"{"id":"resp","status":"completed","model":"m","output":[
                {"type":"function_call","call_id":"","name":"lookup","arguments":"{}"}
            ]}"#,
        ),
        (
            "anthropic-messages",
            r#"{"id":"msg","type":"message","role":"assistant","model":"m","content":[
                {"type":"tool_use","id":"","name":"lookup","input":{}}
            ],"stop_reason":"tool_use"}"#,
        ),
        (
            "gemini",
            r#"{"candidates":[{"content":{"role":"model","parts":[
                {"functionCall":{"id":null,"name":"lookup","args":{}}}
            ]},"finishReason":"STOP"}],"modelVersion":"m"}"#,
        ),
        (
            "ollama",
            r#"{"model":"m","done":true,"done_reason":"stop","message":{"role":"assistant","content":"",
                "tool_calls":[{"id":null,"function":{"name":"lookup","arguments":{}}}]}}"#,
        ),
    ];
    let context = ResponseEncodeContext {
        id_seed: "seed".into(),
        ..ResponseEncodeContext::default()
    };
    for (source, body) in cases {
        let events = decoded(source, body);
        assert_eq!(
            events.parts[0].id, "",
            "{source} generated a missing ID during decode"
        );
        let chat = encoded_with_context("openai-chat", &events, &context);
        assert_generated_id(
            &chat["choices"][0]["message"]["tool_calls"][0]["id"],
            "call_",
        );
    }
}

#[test]
fn generated_identities_are_deterministic_per_seed_and_distinct_within_one_response() {
    let events = decoded(
        "openai-chat",
        r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,
            "tool_calls":[
                {"id":"","type":"function","function":{"name":"a","arguments":"{}"}},
                {"id":"","type":"function","function":{"name":"b","arguments":"{}"}}
            ]},"finish_reason":"tool_calls"}]}"#,
    );
    let context = ResponseEncodeContext {
        id_seed: "seed".into(),
        ..ResponseEncodeContext::default()
    };
    let first = encoded_with_context("openai-chat", &events, &context);
    let again = encoded_with_context("openai-chat", &events, &context);
    assert_eq!(first, again, "same context must be reproducible");
    let calls = first["choices"][0]["message"]["tool_calls"]
        .as_array()
        .expect("tool calls");
    assert_eq!(calls.len(), 2);
    let first_id = assert_generated_id(&calls[0]["id"], "call_");
    let second_id = assert_generated_id(&calls[1]["id"], "call_");
    assert_ne!(first_id, second_id, "generated identities must be distinct");

    let other = ResponseEncodeContext {
        id_seed: "other".into(),
        ..ResponseEncodeContext::default()
    };
    let different = encoded_with_context("openai-chat", &events, &other);
    assert_ne!(
        calls[0]["id"], different["choices"][0]["message"]["tool_calls"][0]["id"],
        "a different seed must produce different identities"
    );
}

#[test]
fn an_empty_messages_tool_id_is_generated_only_at_encode() {
    let messages = decoded(
        "anthropic-messages",
        r#"{"id":"msg","type":"message","role":"assistant","model":"m","content":[
            {"type":"tool_use","id":"","name":"lookup","input":{}}
        ],"stop_reason":"tool_use"}"#,
    );
    assert_eq!(messages.parts[0].id, "");
    assert_generated_id(
        &encoded("anthropic-messages", &messages)["content"][0]["id"],
        "call_",
    );
    assert_generated_id(
        &encoded("openai-chat", &messages)["choices"][0]["message"]["tool_calls"][0]["id"],
        "call_",
    );
}

#[test]
fn foreign_plain_reasoning_is_strictly_refused_or_kept_by_its_own_target() {
    let chat = decoded(
        "openai-chat",
        r#"{"id":"chat_1","model":"m","choices":[{"index":0,
            "message":{"role":"assistant","reasoning_content":"plan","content":"done"},
            "finish_reason":"stop"}]}"#,
    );
    assert_eq!(chat.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(chat.parts[0].origin, Some(Protocol::OpenAiChat));
    for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
        let encoded = encode_response_events_counted(target, &chat).expect("plain field omitted");
        assert_eq!(encoded.losses.count(ResponseLoss::ChatReasoningContent), 1);
        let wire: Value = serde_json::from_slice(&encoded.body).expect("encoded JSON");
        assert!(
            !wire.to_string().contains("plan"),
            "{target:?} kept the plain reasoning text"
        );
    }
    let gemini_error = encode_response_events(Protocol::Gemini, &chat)
        .expect_err("plain reasoning has no Gemini spelling");
    assert_eq!(
        gemini_error.issue,
        ResponseEventIssue::Unrepresentable,
        "Gemini"
    );
    assert_eq!(
        encoded("openai-chat", &chat)["choices"][0]["message"]["reasoning_content"],
        "plan"
    );
    assert_eq!(encoded("ollama", &chat)["message"]["thinking"], "plan");

    let messages = decoded(
        "anthropic-messages",
        r#"{"id":"msg","type":"message","role":"assistant","model":"m","content":[
            {"type":"thinking","thinking":"plan"},
            {"type":"text","text":"done"}
        ],"stop_reason":"end_turn"}"#,
    );
    for target in [Protocol::OpenAiResponses, Protocol::Gemini] {
        let error =
            encode_response_events(target, &messages).expect_err("unsigned thinking crossed");
        assert_eq!(
            error.issue,
            ResponseEventIssue::Unrepresentable,
            "{target:?}"
        );
    }
    assert_eq!(
        encoded("anthropic-messages", &messages)["content"][0]["signature"],
        ""
    );
    assert_eq!(
        encoded("openai-chat", &messages)["choices"][0]["message"]["reasoning_content"],
        "plan"
    );
    assert_eq!(encoded("ollama", &messages)["message"]["thinking"], "plan");

    let responses = decoded(
        "openai-responses",
        r#"{"id":"resp","status":"completed","model":"m","output":[
            {"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}]},
            {"type":"message","content":[{"type":"output_text","text":"done"}]}
        ]}"#,
    );
    for target in [Protocol::AnthropicMessages, Protocol::Gemini] {
        let error = encode_response_events(target, &responses).expect_err("summary crossed");
        assert_eq!(
            error.issue,
            ResponseEventIssue::Unrepresentable,
            "{target:?}"
        );
    }
    assert_eq!(
        encoded("openai-chat", &responses)["choices"][0]["message"]["reasoning_content"],
        "plan"
    );
    assert_eq!(encoded("ollama", &responses)["message"]["thinking"], "plan");
}

#[test]
fn plain_chat_reasoning_keeps_the_exact_loss_only_with_same_message_output() {
    assert_eq!(
        ResponseLoss::ChatReasoningContent.label(),
        "reasoning_content"
    );
    for (name, message) in [
        ("text", r#""reasoning_content":"plan","content":"answer""#),
        (
            "refusal",
            r#""reasoning_content":"plan","content":null,"refusal":"blocked""#,
        ),
        (
            "tool call",
            r#""reasoning_content":"plan","content":null,"tool_calls":[
                {"id":"call_a","type":"function",
                 "function":{"name":"lookup","arguments":"{}"}}]"#,
        ),
    ] {
        let body = format!(
            r#"{{"id":"chat_1","model":"m","choices":[{{"index":0,
                "message":{{"role":"assistant",{message}}},"finish_reason":"stop"}}]}}"#
        );
        let events = decoded("openai-chat", &body);
        let thinking = events
            .parts
            .iter()
            .find(|part| part.kind == ResponsePartKind::Thinking)
            .expect("decoded plain reasoning");
        assert_eq!(thinking.text, "plan", "{name}");
        assert_eq!(thinking.origin, Some(Protocol::OpenAiChat), "{name}");

        for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
            let encoded = encode_response_events_counted(target, &events)
                .expect("companion output allows omission");
            assert_eq!(
                encoded.losses.count(ResponseLoss::ChatReasoningContent),
                1,
                "{name} -> {target:?}"
            );
            assert_eq!(encoded.losses.counts().chat_reasoning_content, 1);
            assert_eq!(
                encoded.losses.iter().collect::<Vec<_>>(),
                vec![(ResponseLoss::ChatReasoningContent, 1)]
            );
            let wire: Value = serde_json::from_slice(&encoded.body).expect("encoded JSON");
            assert!(
                !wire.to_string().contains("plan"),
                "{name} -> {target:?} kept plain reasoning"
            );
            // The historical entry point stays byte-identical and only the
            // counted entry adds the observation.
            assert_eq!(
                encode_response_events(target, &events).expect("uncounted encode"),
                encoded.body,
                "{name} -> {target:?}"
            );
        }

        let chat = encode_response_events_counted(Protocol::OpenAiChat, &events)
            .expect("same-wire Chat encode");
        assert!(chat.losses.is_empty(), "{name}");
        let chat: Value = serde_json::from_slice(&chat.body).expect("Chat JSON");
        assert_eq!(
            chat["choices"][0]["message"]["reasoning_content"], "plan",
            "{name}"
        );

        if name != "refusal" {
            let ollama = encode_response_events_counted(Protocol::Ollama, &events)
                .expect("Ollama thinking passthrough");
            assert!(ollama.losses.is_empty(), "{name}");
            let ollama: Value = serde_json::from_slice(&ollama.body).expect("Ollama JSON");
            assert_eq!(ollama["message"]["thinking"], "plan", "{name}");
        }

        assert_eq!(
            encode_response_events(Protocol::Gemini, &events)
                .expect_err("Gemini has no plain reasoning member")
                .issue,
            ResponseEventIssue::Unrepresentable,
            "{name}"
        );
    }
}

#[test]
fn plain_chat_reasoning_without_output_stays_a_typed_error() {
    for (name, content) in [
        ("absent", None),
        ("null", Some(Value::Null)),
        ("empty string", Some(json!(""))),
    ] {
        let mut message = json!({"role": "assistant", "reasoning_content": "plan"});
        if let Some(content) = content {
            message["content"] = content;
        }
        let body = json!({
            "id": "chat_1",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": message,
                "finish_reason": "stop"
            }]
        })
        .to_string();
        let events = decoded("openai-chat", &body);
        assert_eq!(events.parts.len(), 1, "{name}: {events:?}");
        assert_eq!(events.parts[0].kind, ResponsePartKind::Thinking, "{name}");
        assert_eq!(events.parts[0].origin, Some(Protocol::OpenAiChat), "{name}");
        for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
            let error = encode_response_events_counted(target, &events)
                .expect_err("reasoning-only has no safe omission");
            assert_eq!(
                error.issue,
                ResponseEventIssue::Unrepresentable,
                "{name} -> {target:?}"
            );
        }
        let chat: Value =
            serde_json::from_slice(&encode_response_events(Protocol::OpenAiChat, &events).unwrap())
                .unwrap();
        assert_eq!(
            chat["choices"][0]["message"]["reasoning_content"], "plan",
            "{name}"
        );
    }

    assert_eq!(
        decode_response_events(
            Protocol::OpenAiChat,
            br#"{"model":"m","choices":[{"index":0,
                "message":{"role":"assistant","reasoning_content":42,"content":"answer"},
                "finish_reason":"stop"}]}"#,
        )
        .expect_err("non-string reasoning_content is invalid")
        .issue,
        ResponseEventIssue::Malformed
    );
}

#[test]
fn chat_reasoning_alias_takes_the_plain_loss_but_structured_thinking_stays_strict() {
    let alias = decoded(
        "openai-chat",
        r#"{"id":"chat_1","model":"m","choices":[{"index":0,
            "message":{"role":"assistant","reasoning":"plan","content":"answer"},
            "finish_reason":"stop"}]}"#,
    );
    assert_eq!(alias.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(
        alias.parts[0].origin,
        Some(Protocol::OpenAiChat),
        "the legacy alias is the same plain Chat reasoning member"
    );
    for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
        let encoded = encode_response_events_counted(target, &alias)
            .expect("the alias uses the existing plain-field omission");
        assert_eq!(
            encoded
                .losses
                .count(sluice_protocol::response_events::ResponseLoss::ChatReasoningContent),
            1,
            "{target:?}"
        );
        let wire: Value = serde_json::from_slice(&encoded.body).expect("wire JSON");
        assert!(!wire.to_string().contains("plan"), "{target:?}");
    }
    assert_eq!(
        encoded("openai-chat", &alias)["choices"][0]["message"]["reasoning_content"],
        "plan"
    );

    let structured = decoded(
        "openai-chat",
        r#"{"id":"chat_1","model":"m","choices":[{"index":0,
            "message":{"role":"assistant","content":[
                {"type":"thinking","thinking":"plan"},
                {"type":"text","text":"answer"}]},
            "finish_reason":"stop"}]}"#,
    );
    assert_eq!(structured.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(
        structured.parts[0].origin, None,
        "structured thinking is not the plain field"
    );
    for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
        let error = encode_response_events_counted(target, &structured)
            .expect_err("structured Chat thinking has no cross-family spelling");
        assert_eq!(
            error.issue,
            ResponseEventIssue::Unrepresentable,
            "{target:?}"
        );
    }

    // A plain field equal to a structured thinking block is still structured:
    // the normalized value has two sources, so it must not take the plain-field
    // omission and silently drop the thinking block.
    let equal_values = decoded(
        "openai-chat",
        r#"{"id":"chat_1","model":"m","choices":[{"index":0,
            "message":{"role":"assistant","reasoning_content":"plan","content":[
                {"type":"thinking","thinking":"plan"},
                {"type":"text","text":"answer"}]},
            "finish_reason":"stop"}]}"#,
    );
    assert_eq!(equal_values.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(equal_values.parts[0].text, "plan");
    assert_eq!(
        equal_values.parts[0].origin, None,
        "equal structured thinking must not be marked as the plain field"
    );
    for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
        let error = encode_response_events_counted(target, &equal_values)
            .expect_err("equal structured thinking must not be silently dropped");
        assert_eq!(
            error.issue,
            ResponseEventIssue::Unrepresentable,
            "{target:?}"
        );
    }

    let empty_field = decoded(
        "openai-chat",
        r#"{"id":"chat_1","model":"m","choices":[{"index":0,
            "message":{"role":"assistant","reasoning_content":"","content":[
                {"type":"thinking","thinking":"plan"},
                {"type":"text","text":"answer"}]},
            "finish_reason":"stop"}]}"#,
    );
    assert_eq!(empty_field.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(
        empty_field.parts[0].origin, None,
        "an empty plain field does not mark joined structured reasoning"
    );
    for target in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
        assert_eq!(
            encode_response_events_counted(target, &empty_field)
                .expect_err("empty field leaves structured thinking")
                .issue,
            ResponseEventIssue::Unrepresentable,
            "{target:?}"
        );
    }

    // A structured thinking block stays structured even when it joins to empty
    // text, including a signed empty block. The normalized reasoning keeps the
    // pre-C4 foreign-target rejection instead of taking the plain-field
    // omission merely because the join was empty.
    for block in [
        r#"{"type":"thinking","thinking":""}"#,
        r#"{"type":"thinking","thinking":[]}"#,
        r#"{"type":"thinking","thinking":"","signature":"sig"}"#,
    ] {
        let body = format!(
            r#"{{"id":"chat_1","model":"m","choices":[{{"index":0,
                "message":{{"role":"assistant","reasoning_content":"plan","content":[
                    {{"type":"text","text":"done"}},{block}]}},
                "finish_reason":"stop"}}]}}"#
        );
        let events = decoded("openai-chat", &body);
        assert_eq!(events.parts.len(), 2, "{block}: {events:?}");
        assert_eq!(events.parts[0].kind, ResponsePartKind::Thinking, "{block}");
        assert_eq!(events.parts[0].text, "plan", "{block}");
        assert_eq!(
            events.parts[0].origin, None,
            "an empty structured thinking block must not mark the plain field: {block}"
        );
        for (target, detail) in [
            (
                Protocol::AnthropicMessages,
                "thinking cannot be represented in Messages",
            ),
            (
                Protocol::OpenAiResponses,
                "thinking cannot be represented in Responses",
            ),
        ] {
            let error = encode_response_events_counted(target, &events)
                .expect_err("empty structured thinking must not be silently dropped");
            assert_eq!(
                error.issue,
                ResponseEventIssue::Unrepresentable,
                "{block} -> {target:?}"
            );
            assert_eq!(error.detail(), detail, "{block} -> {target:?}");
            assert_eq!(
                encode_response_events(target, &events)
                    .expect_err("historical encode keeps the same rejection"),
                error,
                "{block} -> {target:?}"
            );
        }
    }

    // A differing nonempty structured block keeps the pre-C4 source conflict
    // and its exact native diagnostic.
    let conflict = decode_response_events(
        Protocol::OpenAiChat,
        br#"{"id":"chat_1","model":"m","choices":[{"index":0,
            "message":{"role":"assistant","reasoning_content":"plan","content":[
                {"type":"text","text":"done"},
                {"type":"thinking","thinking":"other","signature":"sig"}]},
            "finish_reason":"stop"}]}"#,
    )
    .unwrap_err();
    assert_eq!(conflict.issue, ResponseEventIssue::Unsupported);
    assert_eq!(
        conflict.detail(),
        "message thinking conflicts with its reasoning field"
    );
}

#[test]
fn non_chat_null_members_keep_the_native_absent_shape() {
    assert_eq!(
        decode_response_events(
            Protocol::AnthropicMessages,
            br#"{"id":"msg","type":"message","role":"assistant","model":"m","content":[
                {"type":"tool_use","id":null,"name":"lookup","input":{}}
            ],"stop_reason":"tool_use"}"#,
        )
        .unwrap_err()
        .issue,
        ResponseEventIssue::Malformed
    );

    let messages = decoded(
        "anthropic-messages",
        r#"{"id":"msg","type":"message","role":"assistant","model":"m","content":[
            {"type":"thinking","thinking":"plan","signature":null}
        ],"stop_reason":"end_turn","stop_sequence":null}"#,
    );
    assert_eq!(messages.parts[0].signature, "");
    let own = encoded("anthropic-messages", &messages);
    assert_eq!(own["content"][0]["signature"], "");
    assert_eq!(own["stop_sequence"], Value::Null);

    let gemini = decoded(
        "gemini",
        r#"{"candidates":[{"content":{"role":"model","parts":[
            {"functionCall":{"id":null,"name":"lookup","args":null}}
        ]},"finishReason":"STOP"}],"modelVersion":"m"}"#,
    );
    assert_eq!(gemini.parts[0].id, "");
    let own = encoded("gemini", &gemini);
    assert_generated_id(
        &own["candidates"][0]["content"]["parts"][0]["functionCall"]["id"],
        "call_",
    );
    assert_eq!(
        own["candidates"][0]["content"]["parts"][0]["functionCall"]["args"],
        json!({})
    );

    let ollama = decoded(
        "ollama",
        r#"{"model":"m","done":true,"done_reason":"stop","message":{"role":"assistant","content":"",
            "tool_calls":[{"id":null,"function":{"name":"lookup","arguments":null}}]}}"#,
    );
    assert_eq!(ollama.parts[0].id, "");
    let own = encoded("ollama", &ollama);
    assert_generated_id(&own["message"]["tool_calls"][0]["id"], "call_");
    assert_eq!(
        own["message"]["tool_calls"][0]["function"]["arguments"],
        json!({})
    );
    assert_eq!(
        encoded("openai-chat", &ollama)["choices"][0]["message"]["tool_calls"][0]["function"]
            ["arguments"],
        "{}"
    );
    assert_eq!(
        encoded("openai-responses", &ollama)["output"][0]["arguments"],
        "{}"
    );

    assert_eq!(
        decode_response_events(
            Protocol::Ollama,
            br#"{"model":"m","done":null,"message":{"role":"assistant","content":"x"}}"#,
        )
        .unwrap_err()
        .issue,
        ResponseEventIssue::UpstreamFailed
    );

    let responses = decoded(
        "openai-responses",
        r#"{"id":"resp","status":"completed","model":"m","output":[
            {"type":"function_call","call_id":"call_a","name":"lookup","arguments":null}
        ]}"#,
    );
    assert_eq!(
        encoded("openai-responses", &responses)["output"][0]["arguments"],
        "{}"
    );
}

#[test]
fn chat_content_arrays_join_text_and_thinking_like_the_strict_decoder() {
    let events = decoded(
        "openai-chat",
        r#"{"id":"chatcmpl-1","object":"chat.completion","model":"wire",
            "choices":[{"index":0,"message":{"role":"assistant","content":[
                {"type":"thinking","closed":true,"signature":"synthetic-signature",
                 "thinking":[{"type":"text","text":"plan "},{"type":"text","text":"carefully"}]},
                {"type":"text","text":"answer "},
                {"type":"text","text":"now"}]},"finish_reason":"stop"}],
            "usage":{"prompt_tokens":3,"completion_tokens":4}}"#,
    );
    assert_eq!(events.parts.len(), 2);
    assert_eq!(events.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(events.parts[0].text, "plan carefully");
    assert!(events.parts[0].signature.is_empty());
    assert!(events.parts[0].opaque.is_empty());
    assert_eq!(events.parts[1].kind, ResponsePartKind::Text);
    assert_eq!(events.parts[1].text, "answer now");

    let chat = encoded("openai-chat", &events);
    assert_eq!(chat["choices"][0]["message"]["content"], "answer now");
    assert_eq!(
        chat["choices"][0]["message"]["reasoning_content"],
        "plan carefully"
    );
    let chat_text = chat.to_string();
    for dropped in ["\"thinking\"", "\"closed\"", "\"signature\""] {
        assert!(
            !chat_text.contains(dropped),
            "normalized output retained {dropped}: {chat_text}"
        );
    }

    let ollama = encoded("ollama", &events);
    assert_eq!(ollama["message"]["content"], "answer now");
    assert_eq!(ollama["message"]["thinking"], "plan carefully");
}

#[test]
fn chat_content_arrays_accept_empty_annotations_and_plain_thinking() {
    let events = decoded(
        "openai-chat",
        r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":[
            {"type":"thinking","thinking":"plan "},
            {"type":"thinking","thinking":[{"type":"text","text":"care"},
              {"type":"text","text":"fully"}]},
            {"type":"text","text":"x","annotations":[]},
            {"type":"text","text":"x","annotations":null}
        ]},"finish_reason":"stop"}]}"#,
    );
    assert_eq!(events.parts.len(), 2);
    assert_eq!(events.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(events.parts[0].text, "plan carefully");
    assert_eq!(events.parts[1].kind, ResponsePartKind::Text);
    assert_eq!(events.parts[1].text, "xx");
}

#[test]
fn chat_content_array_thinking_reconciles_with_message_reasoning_aliases() {
    for reasoning in [
        r#""reasoning_content":"thought""#,
        r#""reasoning_content":null"#,
        r#""reasoning_content":"""#,
        r#""reasoning":"thought""#,
        r#""reasoning_content":null,"reasoning":"thought""#,
    ] {
        let body = format!(
            r#"{{"model":"m","choices":[{{"index":0,"message":{{"role":"assistant",{reasoning},
                "content":[{{"type":"thinking","thinking":"thought"}},
                  {{"type":"text","text":"answer"}}]}},"finish_reason":"stop"}}]}}"#
        );
        let events = decoded("openai-chat", &body);
        assert_eq!(events.parts.len(), 2, "{reasoning}: {events:?}");
        assert_eq!(events.parts[0].kind, ResponsePartKind::Thinking);
        assert_eq!(events.parts[0].text, "thought", "{reasoning}");
        assert_eq!(events.parts[1].kind, ResponsePartKind::Text);
        assert_eq!(events.parts[1].text, "answer", "{reasoning}");
    }

    // Text-only arrays keep an existing reasoning value while joining text.
    let events = decoded(
        "openai-chat",
        r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant",
            "reasoning_content":"keep","content":[
            {"type":"text","text":"a"},{"type":"text","text":"b"}]},
            "finish_reason":"stop"}]}"#,
    );
    assert_eq!(events.parts.len(), 2);
    assert_eq!(events.parts[0].kind, ResponsePartKind::Thinking);
    assert_eq!(events.parts[0].text, "keep");
    assert_eq!(events.parts[1].text, "ab");
    assert_eq!(
        encoded("openai-chat", &events)["choices"][0]["message"]["reasoning_content"],
        "keep"
    );
}

#[test]
fn chat_content_arrays_keep_native_rejections_for_unsupported_parts() {
    for (name, body, expected) in [
        (
            "differing reasoning is a conflict",
            r#"{"choices":[{"index":0,"message":{"role":"assistant",
                "reasoning_content":"different","content":[
                {"type":"thinking","thinking":"thought"}]},"finish_reason":"stop"}]}"#,
            ResponseEventIssue::Unsupported,
        ),
        (
            "two reasoning fields stay a collision",
            r#"{"choices":[{"index":0,"message":{"role":"assistant",
                "reasoning_content":"same","reasoning":"same","content":[
                {"type":"thinking","thinking":"same"}]},"finish_reason":"stop"}]}"#,
            ResponseEventIssue::Unsupported,
        ),
        (
            "non-string existing reasoning is rejected",
            r#"{"choices":[{"index":0,"message":{"role":"assistant",
                "reasoning_content":42,"content":[
                {"type":"thinking","thinking":"thought"}]},"finish_reason":"stop"}]}"#,
            ResponseEventIssue::Malformed,
        ),
        (
            "non-empty text annotations are citations",
            r#"{"choices":[{"index":0,"message":{"role":"assistant","content":[
                {"type":"text","text":"x","annotations":[{"type":"url_citation"}]}]},
                "finish_reason":"stop"}]}"#,
            ResponseEventIssue::Unsupported,
        ),
        (
            "unknown part types stay unsupported",
            r#"{"choices":[{"index":0,"message":{"role":"assistant","content":[
                {"type":"image_url","image_url":{"url":"https://relay-a.example/x"}}]},
                "finish_reason":"stop"}]}"#,
            ResponseEventIssue::Unsupported,
        ),
        (
            "malformed thinking chunks stay rejected",
            r#"{"choices":[{"index":0,"message":{"role":"assistant","content":[
                {"type":"thinking","thinking":[{"type":"text","text":42}]}]},
                "finish_reason":"stop"}]}"#,
            ResponseEventIssue::Malformed,
        ),
    ] {
        let error = decode_response_events(Protocol::OpenAiChat, body.as_bytes()).unwrap_err();
        assert_eq!(error.issue, expected, "{name}: {error:?}");
    }

    // A legacy refusal array keeps its strict request-decoder shape: thinking
    // parts are not admitted once normalization falls back.
    let error = decode_response_events(
        Protocol::OpenAiChat,
        br#"{"choices":[{"index":0,"message":{"role":"assistant","content":[
            {"type":"refusal","refusal":"no"},{"type":"thinking","thinking":"x"}]},
            "finish_reason":"stop"}]}"#,
    )
    .unwrap_err();
    assert_eq!(error.issue, ResponseEventIssue::Unsupported);
}

#[test]
fn chat_content_legacy_refusal_arrays_keep_separate_text_parts() {
    let events = decoded(
        "openai-chat",
        r#"{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":[
            {"type":"text","text":"Sorry: "},
            {"type":"refusal","refusal":"cannot do that"},
            {"type":"text","text":"."}]},"finish_reason":"stop"}]}"#,
    );
    assert_eq!(events.parts.len(), 3);
    assert!(events
        .parts
        .iter()
        .all(|part| part.kind == ResponsePartKind::Text));
    assert_eq!(events.facts.finish, ResponseFinish::Stop);
    assert_eq!(
        encoded("openai-chat", &events)["choices"][0]["message"]["content"],
        "Sorry: cannot do that."
    );
    assert_eq!(
        encoded("ollama", &events)["message"]["content"],
        "Sorry: cannot do that."
    );
}

#[test]
fn existing_nonstream_response_fixtures_decode_and_encode() {
    let root = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../..")
        .join("testdata/conformance/response");
    let mut checked = 0;
    for entry in fs::read_dir(&root).expect("response fixture directory") {
        let path = entry.expect("fixture entry").path();
        if path.extension().and_then(|ext| ext.to_str()) != Some("json") {
            continue;
        }
        let text = fs::read_to_string(&path).expect("fixture text");
        let fixture: Value = serde_json::from_str(&text).expect("fixture JSON");
        if fixture["kind"] != "response" || fixture["stream"] != false {
            continue;
        }
        if fixture["expect"]["status"].as_u64() != Some(200) {
            continue;
        }
        let Some(upstream) = fixture["upstream"].as_str().and_then(Protocol::from_id) else {
            continue;
        };
        let Some(client) = fixture["client"].as_str().and_then(Protocol::from_id) else {
            continue;
        };
        let Some(body) = fixture["upstream_body"].as_str() else {
            continue;
        };
        let events = decode_response_events(upstream, body.as_bytes())
            .unwrap_or_else(|error| panic!("{}: decode {upstream:?}: {error}", fixture["id"]));
        encode_response_events(client, &events)
            .unwrap_or_else(|error| panic!("{}: encode {client:?}: {error}", fixture["id"]));
        checked += 1;
    }
    assert!(checked >= 20, "checked only {checked} non-stream fixtures");
}

#[test]
fn chat_and_ollama_treat_empty_optional_role_and_type_as_absent() {
    let chat = decoded(
        "openai-chat",
        r#"{"model":"m","choices":[{"index":0,"message":{"role":"","content":null,
            "tool_calls":[{"id":"call_a","type":"","function":{"name":"lookup","arguments":"{}"}}]},
            "finish_reason":"tool_calls"}]}"#,
    );
    assert_eq!(chat.parts.len(), 1);
    assert_eq!(chat.parts[0].kind, ResponsePartKind::ToolCall);

    let ollama = decoded(
        "ollama",
        r#"{"model":"m","done":true,"done_reason":"stop","message":{"role":"assistant","content":"",
            "tool_calls":[{"id":"call_a","type":"","function":{"name":"lookup","arguments":{}}}]}}"#,
    );
    assert_eq!(ollama.parts.len(), 1);
    assert_eq!(ollama.parts[0].kind, ResponsePartKind::ToolCall);

    // Anything non-empty that does not name the accepted value stays strict.
    for (source, body) in [
        (
            "openai-chat",
            r#"{"model":"m","choices":[{"index":0,"message":{"role":"user","content":"x"},
                "finish_reason":"stop"}]}"#,
        ),
        (
            "openai-chat",
            r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,
                "tool_calls":[{"id":"call_a","type":"other",
                  "function":{"name":"lookup","arguments":"{}"}}]},
                "finish_reason":"tool_calls"}]}"#,
        ),
        (
            "ollama",
            r#"{"model":"m","done":true,"done_reason":"stop","message":{"role":"assistant","content":"",
                "tool_calls":[{"id":"call_a","type":"other",
                  "function":{"name":"lookup","arguments":{}}}]}}"#,
        ),
    ] {
        let error = decode_response_events(protocol(source), body.as_bytes()).unwrap_err();
        assert_eq!(error.issue, ResponseEventIssue::Unsupported, "{source}");
    }
}

fn part_limit_body(source: &str, count: usize) -> String {
    match source {
        "openai-chat" => {
            let calls =
                vec![r#"{"type":"function","function":{"name":"f","arguments":"{}"}}"#; count]
                    .join(",");
            format!(
                r#"{{"model":"m","choices":[{{"index":0,"message":{{"role":"assistant","content":null,"tool_calls":[{calls}]}},"finish_reason":"tool_calls"}}]}}"#
            )
        }
        "openai-responses" => {
            let items =
                vec![r#"{"type":"message","content":[{"type":"output_text","text":"x"}]}"#; count]
                    .join(",");
            format!(r#"{{"id":"r","status":"completed","model":"m","output":[{items}]}}"#)
        }
        "anthropic-messages" => {
            let blocks = vec![r#"{"type":"text","text":"x"}"#; count].join(",");
            format!(
                r#"{{"id":"msg","type":"message","role":"assistant","model":"m","content":[{blocks}],"stop_reason":"end_turn"}}"#
            )
        }
        "gemini" => {
            let parts = vec![r#"{"text":"x"}"#; count].join(",");
            format!(
                r#"{{"candidates":[{{"content":{{"role":"model","parts":[{parts}]}},"finishReason":"STOP"}}],"modelVersion":"m"}}"#
            )
        }
        "ollama" => {
            let calls =
                vec![r#"{"type":"function","function":{"name":"f","arguments":{}}}"#; count]
                    .join(",");
            format!(
                r#"{{"model":"m","done":true,"done_reason":"stop","message":{{"role":"assistant","content":"","tool_calls":[{calls}]}}}}"#
            )
        }
        other => panic!("unhandled source {other}"),
    }
}

#[test]
fn every_part_producing_array_stops_at_the_part_limit_while_reading() {
    let limit = sluice_protocol::response_events::RESPONSE_EVENT_MAX_PARTS;
    for source in [
        "openai-chat",
        "openai-responses",
        "anthropic-messages",
        "gemini",
        "ollama",
    ] {
        let body = part_limit_body(source, limit);
        decode_response_events(protocol(source), body.as_bytes())
            .unwrap_or_else(|error| panic!("{source} rejected the limit: {error}"));
        let body = part_limit_body(source, limit + 1);
        assert_eq!(
            decode_response_events(protocol(source), body.as_bytes())
                .unwrap_err()
                .issue,
            ResponseEventIssue::TooLarge,
            "{source}"
        );
    }
}

#[test]
fn wide_objects_exhaust_the_member_budget_before_projection() {
    // Both placements are valid Responses bodies and well below the byte cap.
    // Neither top-level metadata nor ignored nested metadata is exempt.
    let mut members = String::new();
    for index in 0..262_143 {
        write!(members, "\"k{index}\":0,").unwrap();
    }
    let at_limit = format!(r#"{{{members}"status":"completed"}}"#);
    let _ = decoded("openai-responses", &at_limit);
    members.push_str(r#""extra":0,"#);
    for body in [
        format!(r#"{{{members}"status":"completed"}}"#),
        format!(
            r#"{{"status":"completed","metadata":{{{}}}}}"#,
            members.trim_end_matches(',')
        ),
    ] {
        assert!(body.len() < sluice_protocol::response_events::RESPONSE_EVENT_MAX_BODY_BYTES);
        assert_eq!(
            decode_response_events(Protocol::OpenAiResponses, body.as_bytes())
                .err()
                .map(|error| error.issue),
            Some(ResponseEventIssue::TooLarge)
        );
    }
}

#[test]
fn argument_form_disagreement_is_refused_before_a_target_can_emit_stale_args() {
    let original = decoded(
        "openai-chat",
        r#"{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,
            "tool_calls":[{"id":"call_a","type":"function",
              "function":{"name":"lookup","arguments":"{\"city\":\"A\"}"}}]},
            "finish_reason":"tool_calls"}]}"#,
    );
    assert_eq!(
        original.parts[0].arguments.text.as_deref(),
        Some(r#"{"city":"A"}"#)
    );
    assert_eq!(
        original.parts[0].arguments.json.as_deref(),
        Some(r#"{"city":"A"}"#)
    );

    // A privacy rewrite that changes only one exact form is refused rather
    // than letting the other target spelling keep the old value.
    let mut text_changed = original.clone();
    text_changed.parts[0].arguments.text = Some(r#"{"city":"B"}"#.into());
    let mut json_changed = original.clone();
    json_changed.parts[0].arguments.json = Some(r#"{"city":"C"}"#.into());
    for events in [&text_changed, &json_changed] {
        for target in [Protocol::OpenAiChat, Protocol::AnthropicMessages] {
            let error = encode_response_events(target, events).unwrap_err();
            assert_eq!(error.issue, ResponseEventIssue::Malformed, "{target:?}");
            assert!(
                error.detail().contains("argument forms disagree"),
                "{target:?}: {error}"
            );
        }
    }

    // Semantically equal JSON with different spelling is not a conflict, and
    // each target keeps the exact form it owns.
    let mut equivalent = original.clone();
    equivalent.parts[0].arguments = ResponseArguments {
        text: Some(r#"{ "city" : "B" }"#.into()),
        json: Some(r#"{"city":"B"}"#.into()),
    };
    assert_eq!(
        encoded("openai-chat", &equivalent)["choices"][0]["message"]["tool_calls"][0]["function"]
            ["arguments"],
        r#"{ "city" : "B" }"#
    );
    assert_eq!(
        encoded("anthropic-messages", &equivalent)["content"][0]["input"],
        json!({"city":"B"})
    );

    // An intentionally empty string and `{}` are the same parameterless call.
    let mut empty_object = original;
    empty_object.parts[0].arguments = ResponseArguments::from_text_with_empty_object("");
    assert_eq!(
        encoded("openai-chat", &empty_object)["choices"][0]["message"]["tool_calls"][0]["function"]
            ["arguments"],
        "{}"
    );
    assert_eq!(
        encoded("anthropic-messages", &empty_object)["content"][0]["input"],
        json!({})
    );
}

#[test]
fn argument_rewrite_cannot_hide_a_stale_duplicate_inside_the_string_form() {
    let old = r#"{"nested":[{"field":"old","f\u0069eld":"new"}]}"#;
    let body = json!({
        "status": "completed",
        "output": [{"type": "function_call", "call_id": "call_a", "name": "lookup",
                    "arguments": old}]
    });
    let mut events = decoded("openai-responses", &body.to_string());
    // Keeping the argument as opaque text is still supported when there is no
    // rewritten object form that could conflict with it.
    assert_eq!(
        encoded("openai-responses", &events)["output"][0]["arguments"],
        old
    );
    events.parts[0].arguments.json = Some(r#"{"nested":[{"field":"new"}]}"#.into());
    assert!(encode_response_events(Protocol::OpenAiChat, &events).is_err());
}

#[test]
fn argument_rewrite_cannot_hide_distinct_numbers_behind_float_rounding() {
    let mut events = decoded(
        "openai-responses",
        r#"{"status":"completed","output":[{"type":"function_call","call_id":"call_a",
            "name":"lookup","arguments":"{\"n\":1.00000000000000000001}"}]}"#,
    );
    events.parts[0].arguments.json = Some(r#"{"n":1.00000000000000000002}"#.into());
    assert!(encode_response_events(Protocol::OpenAiChat, &events).is_err());
}

#[test]
fn responses_adjacent_message_items_keep_their_id_boundary_on_rewrite() {
    let events = decoded(
        "openai-responses",
        r#"{"id":"r","status":"completed","model":"m","output":[
            {"type":"message","id":"msg_a","role":"assistant","phase":"commentary","content":[
                {"type":"output_text","text":"a1"},{"type":"output_text","text":"a2"}]},
            {"type":"message","id":"msg_b","role":"assistant","phase":"commentary","content":[
                {"type":"output_text","text":"b"}]},
            {"type":"message","id":"msg_c","role":"assistant","phase":"commentary","content":[
                {"type":"output_text","text":"c"}]}
        ]}"#,
    );
    assert_eq!(text_parts(&events).len(), 4);

    let responses = encoded("openai-responses", &events);
    let output = responses["output"].as_array().expect("output array");
    assert_eq!(output.len(), 3);
    let ids: Vec<String> = output
        .iter()
        .map(|item| assert_generated_id(&item["id"], "msg_"))
        .collect();
    assert_ne!(ids[0], ids[1]);
    assert_ne!(ids[1], ids[2]);
    assert_eq!(output[0]["phase"], "commentary");
    assert_eq!(output[0]["content"].as_array().expect("content").len(), 2);

    // A source item without an id is still a different item from the next
    // named one, so the named item must not absorb the earlier text. Every
    // emitted message gets its own generated identity.
    let mixed = decoded(
        "openai-responses",
        r#"{"id":"r","status":"completed","model":"m","output":[
            {"type":"message","role":"assistant","phase":"commentary","content":[
                {"type":"output_text","text":"first"}]},
            {"type":"message","id":"msg_named","role":"assistant","phase":"commentary","content":[
                {"type":"output_text","text":"second"}]}
        ]}"#,
    );
    let responses = encoded("openai-responses", &mixed);
    let output = responses["output"].as_array().expect("output array");
    assert_eq!(output.len(), 2);
    let first = assert_generated_id(&output[0]["id"], "msg_");
    let second = assert_generated_id(&output[1]["id"], "msg_");
    assert_ne!(first, "msg_named");
    assert_ne!(second, "msg_named");
    assert_ne!(first, second);
    assert_eq!(output[0]["content"][0]["text"], "first");
    assert_eq!(output[1]["content"][0]["text"], "second");
}

#[test]
fn responses_message_ids_are_generated_per_item_and_never_source_ids() {
    let events = decoded(
        "openai-responses",
        r#"{"status":"completed","output":[
            {"type":"message","role":"assistant","content":[{"type":"output_text","text":"a"}]},
            {"type":"message","role":"assistant","id":"msg_seed_0",
                "content":[{"type":"output_text","text":"b"}]},
            {"type":"message","role":"assistant","id":"msg_seed_1",
                "content":[{"type":"output_text","text":"c"}]},
            {"type":"message","role":"assistant","content":[{"type":"output_text","text":"d"}]}
        ]}"#,
    );
    let context = ResponseEncodeContext {
        id_seed: "seed".into(),
        ..ResponseEncodeContext::default()
    };
    let wire = encoded_with_context("openai-responses", &events, &context);
    let items = wire["output"].as_array().unwrap();
    assert_eq!(items.len(), 4);
    let ids: Vec<String> = items
        .iter()
        .map(|item| assert_generated_id(&item["id"], "msg_"))
        .collect();
    assert_ne!(ids[0], "msg_seed_0");
    assert_ne!(ids[1], "msg_seed_0");
    assert_ne!(ids[2], "msg_seed_1");
    assert_ne!(ids[3], "msg_seed_0");
    for (index, id) in ids.iter().enumerate() {
        assert!(
            !ids[..index].contains(id),
            "generated message identity was reused: {id}"
        );
    }
}

#[test]
fn fragment_writer_keeps_the_exact_json_string_escaping() {
    let text = "a\"b\\c\n\tΩ\u{1}second";
    let body = json!({
        "model": "m",
        "choices": [{
            "index": 0,
            "message": {"role": "assistant", "content": text},
            "finish_reason": "stop"
        }]
    })
    .to_string();
    let events = decoded("openai-chat", &body);
    let bytes = encode_response_events(Protocol::OpenAiChat, &events).expect("chat encode");
    let rendered = String::from_utf8(bytes).expect("UTF-8");
    let expected = serde_json::to_string(text).expect("JSON string");
    assert!(
        rendered.contains(&format!("\"content\":{expected}")),
        "fragment escaping differs: {rendered}"
    );
    assert_eq!(
        encoded("openai-chat", &events)["choices"][0]["message"]["content"],
        text
    );
}

#[test]
fn large_generated_id_seed_is_hashed_not_copied_into_the_output() {
    let events = decoded(
        "openai-responses",
        r#"{"id":"r","status":"completed","model":"m","output":[
            {"type":"function_call","call_id":"","name":"lookup","arguments":"{}"}]}"#,
    );
    let seed = "s".repeat(sluice_protocol::response_events::RESPONSE_EVENT_MAX_ENCODED_BYTES + 1);
    let context = ResponseEncodeContext {
        id_seed: seed.clone(),
        ..ResponseEncodeContext::default()
    };
    let bytes =
        encode_response_events_with_context(Protocol::OpenAiChat, &events, &context).unwrap();
    assert!(
        !bytes
            .windows(seed.len())
            .any(|window| window == seed.as_bytes()),
        "caller seed was copied into the encoded response"
    );
    let chat = encoded_with_context("openai-chat", &events, &context);
    assert_generated_id(
        &chat["choices"][0]["message"]["tool_calls"][0]["id"],
        "call_",
    );
}
