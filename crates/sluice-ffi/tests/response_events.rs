use std::ptr;

use serde_json::Value;
use sluice_ffi::response_events_codec::{
    decode_envelope, encode_envelope, sluice_response_events_encode_seeded_clock_v1,
    sluice_response_events_encode_seeded_v1, ResponseCodecIssue,
};
use sluice_ffi::{
    sluice_ffi_buffer_free, sluice_response_events_decode_v1, sluice_response_events_encode_v1,
    sluice_response_events_format_v1, SluiceResponseEventsOutput, STATUS_INVALID_ARGUMENT,
    STATUS_OK, STATUS_TOO_LARGE,
};
use sluice_protocol::response_events::{
    InputTransformation, RawResponsesBypass, ResponseArguments, ResponseEvents, ResponseFacts,
    ResponseFinish, ResponsePart, ResponsePartKind, ResponsePhase, ResponseUsage,
    RESPONSE_EVENT_MAX_BODY_BYTES,
};
use sluice_protocol::Protocol;

fn decode(source: &str, body: &[u8]) -> (u32, SluiceResponseEventsOutput, Vec<u8>) {
    let mut out = SluiceResponseEventsOutput {
        data: ptr::null_mut(),
        len: 0,
        code: 0,
        reserved: 0,
    };
    // SAFETY: the source and body are live for this call and `out` is writable.
    let status = unsafe {
        sluice_response_events_decode_v1(
            source.as_ptr(),
            source.len(),
            body.as_ptr(),
            body.len(),
            &mut out,
        )
    };
    let data = if out.data.is_null() || out.len == 0 {
        Vec::new()
    } else {
        // SAFETY: the export wrote this exact view; copy before freeing.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    (status, out, data)
}

fn encode(target: &str, blob: &[u8]) -> (u32, SluiceResponseEventsOutput, Vec<u8>) {
    let mut out = SluiceResponseEventsOutput {
        data: ptr::null_mut(),
        len: 0,
        code: 0,
        reserved: 0,
    };
    // SAFETY: the target and blob are live for this call and `out` is writable.
    let status = unsafe {
        sluice_response_events_encode_v1(
            target.as_ptr(),
            target.len(),
            blob.as_ptr(),
            blob.len(),
            &mut out,
        )
    };
    let data = if out.data.is_null() || out.len == 0 {
        Vec::new()
    } else {
        // SAFETY: the export wrote this exact view; copy before freeing.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    (status, out, data)
}

fn encode_seeded(
    target: &str,
    blob: &[u8],
    seed_hi: u64,
    seed_lo: u64,
) -> (u32, SluiceResponseEventsOutput, Vec<u8>) {
    let mut out = SluiceResponseEventsOutput {
        data: ptr::null_mut(),
        len: 0,
        code: 0,
        reserved: 0,
    };
    // SAFETY: the target and blob are live for this call and `out` is writable.
    let status = unsafe {
        sluice_response_events_encode_seeded_v1(
            target.as_ptr(),
            target.len(),
            blob.as_ptr(),
            blob.len(),
            seed_hi,
            seed_lo,
            &mut out,
        )
    };
    let data = if out.data.is_null() || out.len == 0 {
        Vec::new()
    } else {
        // SAFETY: the export wrote this exact view; copy before freeing.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    (status, out, data)
}

fn encode_seeded_clock(
    target: &str,
    blob: &[u8],
    seed_hi: u64,
    seed_lo: u64,
    created_at: &str,
) -> (u32, SluiceResponseEventsOutput, Vec<u8>) {
    let mut out = SluiceResponseEventsOutput {
        data: ptr::null_mut(),
        len: 0,
        code: 0,
        reserved: 0,
    };
    // SAFETY: the target, blob and clock are live for this call and `out` is
    // writable.
    let status = unsafe {
        sluice_response_events_encode_seeded_clock_v1(
            target.as_ptr(),
            target.len(),
            blob.as_ptr(),
            blob.len(),
            seed_hi,
            seed_lo,
            created_at.as_ptr(),
            created_at.len(),
            &mut out,
        )
    };
    let data = if out.data.is_null() || out.len == 0 {
        Vec::new()
    } else {
        // SAFETY: the export wrote this exact view; copy before freeing.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    (status, out, data)
}

fn release(out: &mut SluiceResponseEventsOutput) {
    if !out.data.is_null() {
        // SAFETY: the export wrote this exact pair and it is released once.
        unsafe { sluice_ffi_buffer_free(out.data, out.len) };
        out.data = ptr::null_mut();
        out.len = 0;
    }
}

fn minimal_events() -> ResponseEvents {
    ResponseEvents {
        facts: ResponseFacts {
            source: Protocol::OpenAiChat,
            id: "chat_1".into(),
            model: "wire".into(),
            finish: ResponseFinish::Stop,
            stop_sequence: None,
            usage: ResponseUsage::default(),
            input_transformations: Vec::new(),
        },
        parts: vec![ResponsePart {
            kind: ResponsePartKind::Text,
            index: 0,
            text: "abcdefghij".into(),
            ..ResponsePart::default()
        }],
        raw_responses: None,
    }
}

#[test]
fn format_version_is_independent() {
    assert_eq!(sluice_response_events_format_v1(), 1);
}

#[test]
fn image_parts_round_trip_through_the_envelope() {
    let mut events = minimal_events();
    events.parts.push(ResponsePart {
        kind: ResponsePartKind::Image,
        index: 1,
        text: "c3ludGhldGljLWltYWdlLWJ5dGVz".into(),
        name: "image/png".into(),
        ..ResponsePart::default()
    });
    events.parts.push(ResponsePart {
        kind: ResponsePartKind::Image,
        index: 2,
        id: "https://images.example.test/a.png".into(),
        ..ResponsePart::default()
    });
    events.parts.push(ResponsePart {
        kind: ResponsePartKind::Image,
        index: 3,
        ..ResponsePart::default()
    });
    let blob = encode_envelope(&events).expect("image envelope");
    let decoded = decode_envelope(&blob).expect("image envelope decodes");
    assert_eq!(decoded.parts[1].kind, ResponsePartKind::Image);
    assert_eq!(decoded.parts[1].text, "c3ludGhldGljLWltYWdlLWJ5dGVz");
    assert_eq!(decoded.parts[1].name, "image/png");
    assert!(decoded.parts[1].id.is_empty());
    assert_eq!(decoded.parts[2].kind, ResponsePartKind::Image);
    assert_eq!(decoded.parts[2].id, "https://images.example.test/a.png");
    assert!(decoded.parts[2].text.is_empty());
    assert!(decoded.parts[2].name.is_empty());
    assert_eq!(decoded.parts[3].kind, ResponsePartKind::Image);
    assert!(decoded.parts[3].text.is_empty());
    assert!(decoded.parts[3].name.is_empty());
    assert!(decoded.parts[3].id.is_empty());
}

#[test]
fn linked_decode_rewrite_encode_round_trips() {
    let body = br#"{
        "id":"chat_up","model":"wire-large",
        "choices":[{"index":0,"message":{
            "role":"assistant","reasoning_content":"plan","content":"hello",
            "tool_calls":[{"id":"call_a","type":"function",
                "function":{"name":"lookup","arguments":"{\"city\":\"A\"}"}}]
        },"finish_reason":"tool_calls"}],
        "usage":{"prompt_tokens":7,"completion_tokens":3}
    }"#;
    let (status, mut out, blob) = decode("openai-chat", body);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 0);
    assert!(!blob.is_empty());
    assert_eq!(u32::from_le_bytes(blob[0..4].try_into().unwrap()), 1);
    assert_eq!(u32::from_le_bytes(blob[4..8].try_into().unwrap()), 3);

    let mut events = decode_envelope(&blob).expect("envelope");
    events
        .parts
        .retain(|part| part.kind != ResponsePartKind::Thinking);
    let text = events
        .parts
        .iter_mut()
        .find(|part| part.kind == ResponsePartKind::Text)
        .expect("text part");
    text.text = "HELLO".into();
    let tool = events
        .parts
        .iter_mut()
        .find(|part| part.kind == ResponsePartKind::ToolCall)
        .expect("tool part");
    tool.arguments = ResponseArguments {
        text: Some(r#"{"city":"B"}"#.into()),
        json: Some(r#"{"city":"B"}"#.into()),
    };

    let rewritten = encode_envelope(&events).expect("rewritten envelope");
    let (status, mut encoded, messages) = encode("anthropic-messages", &rewritten);
    assert_eq!(status, STATUS_OK);
    assert_eq!(encoded.code, 0);
    let messages = String::from_utf8(messages).expect("UTF-8");
    assert!(messages.contains("HELLO"), "{messages}");
    assert!(messages.contains("\"tool_use\""), "{messages}");
    assert!(messages.contains("\"city\":\"B\""), "{messages}");

    release(&mut out);
    release(&mut encoded);
}

#[test]
fn gemini_out_of_range_argument_numbers_survive_decode_and_encode() {
    let args = r#"{"over":1e400,"negative":-1e400,"precise":9007199254740993}"#;
    let body = format!(
        r#"{{"candidates":[{{"content":{{"role":"model","parts":[{{"functionCall":{{"name":"lookup","args":{args}}}}}]}},"finishReason":"STOP"}}]}}"#
    );
    let (status, mut out, blob) = decode("gemini", body.as_bytes());
    assert_eq!(status, STATUS_OK);
    if out.code != 0 {
        panic!("diagnostic: {}", String::from_utf8_lossy(&blob));
    }
    let (status, mut encoded, wire) = encode("gemini", &blob);
    assert_eq!(status, STATUS_OK);
    assert_eq!(encoded.code, 0);
    let wire = String::from_utf8(wire).expect("UTF-8");
    assert!(
        wire.contains(&format!(r#""args":{args}"#)),
        "the encoded Gemini tool object lost its source number lexemes: {wire}"
    );

    release(&mut out);
    release(&mut encoded);
}

#[test]
fn raw_responses_bypass_is_projected_and_rewritten() {
    let body = br#"{
        "id":"resp_up","object":"response","status":"completed","model":"wire",
        "input_transformations":[{"id":"PRIVATE_MARKER","reason":"turn_boundary"}],
        "output":[
            {"type":"reasoning","id":"rs_1","encrypted_content":"SEALED","summary":[]},
            {"type":"message","id":"msg_1","phase":"commentary",
             "content":[{"type":"output_text","text":"answer"}]}
        ]
    }"#;
    let (status, mut out, blob) = decode("openai-responses", body);
    assert_eq!(status, STATUS_OK);
    if out.code != 0 {
        panic!("diagnostic: {}", String::from_utf8_lossy(&blob));
    }
    assert_eq!(out.code, 0);
    let events = decode_envelope(&blob).expect("envelope");
    let bypass = events.raw_responses.as_ref().expect("Responses bypass");
    let cleaned = bypass.cleaned_body.as_ref().expect("diagnostic rewrite");
    let cleaned_text = String::from_utf8(cleaned.clone()).expect("UTF-8");
    assert!(!cleaned_text.contains("PRIVATE_MARKER"), "{cleaned_text}");
    assert!(cleaned_text.contains("SEALED"), "{cleaned_text}");

    let rewritten = encode_envelope(&events).expect("rewritten envelope");
    let (status, mut encoded, body) = encode("openai-responses", &rewritten);
    assert_eq!(status, STATUS_OK);
    assert_eq!(encoded.code, 0);
    let body = String::from_utf8(body).expect("UTF-8");
    assert!(!body.contains("PRIVATE_MARKER"), "{body}");
    assert!(body.contains("\"phase\":\"commentary\""), "{body}");
    assert!(body.contains("\"encrypted_content\":\"SEALED\""), "{body}");

    release(&mut out);
    release(&mut encoded);
}

#[test]
fn malformed_headers_and_versions_are_typed() {
    let valid = encode_envelope(&minimal_events()).expect("valid envelope");

    let (status, mut out, diagnostic) = encode("openai-chat", &valid[..valid.len() - 1]);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 1, "truncated envelope");
    assert!(!diagnostic.is_empty());
    release(&mut out);

    let mut future = valid.clone();
    future[0..4].copy_from_slice(&2u32.to_le_bytes());
    let (status, mut out, _) = encode("openai-chat", &future);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 9, "future version");
    release(&mut out);

    let mut too_many = valid.clone();
    too_many[4..8].copy_from_slice(&4097u32.to_le_bytes());
    let (status, mut out, _) = encode("openai-chat", &too_many);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 3, "part count bound");
    release(&mut out);

    let mut overlap = valid.clone();
    let first_part = 112;
    overlap[first_part + 4..first_part + 6].copy_from_slice(&(1u16 | 32u16).to_le_bytes());
    overlap[first_part + 56..first_part + 60].copy_from_slice(&0u32.to_le_bytes());
    overlap[first_part + 60..first_part + 64].copy_from_slice(&10u32.to_le_bytes());
    let (status, mut out, diagnostic) = encode("openai-chat", &overlap);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 1, "overlapping strings");
    assert_eq!(
        String::from_utf8(diagnostic).expect("UTF-8 diagnostic"),
        "overlapping response string ranges exceed the string section"
    );
    release(&mut out);
}

#[test]
fn transformation_section_is_bounded_before_encoding() {
    let mut events = minimal_events();
    events.facts.id.clear();
    events.facts.model.clear();
    events.parts.clear();
    events.facts.input_transformations =
        vec![InputTransformation::Unknown; RESPONSE_EVENT_MAX_BODY_BYTES];
    let blob = encode_envelope(&events).expect("transformation section at its bound");
    assert_eq!(
        u32::from_le_bytes(blob[12..16].try_into().unwrap()) as usize,
        RESPONSE_EVENT_MAX_BODY_BYTES
    );
    drop(blob);

    events
        .facts
        .input_transformations
        .push(InputTransformation::Unknown);
    let error = encode_envelope(&events).expect_err("transformation section above its bound");
    assert_eq!(error.issue, ResponseCodecIssue::TooLarge);
}

#[test]
fn oversized_transformation_section_is_rejected_before_decoding() {
    let oversized = RESPONSE_EVENT_MAX_BODY_BYTES + 1;
    let mut blob = vec![0u8; 112 + oversized];
    blob[0..4].copy_from_slice(&1u32.to_le_bytes());
    blob[12..16].copy_from_slice(&(oversized as u32).to_le_bytes());
    let error = decode_envelope(&blob).expect_err("oversized transformation section");
    assert_eq!(error.issue, ResponseCodecIssue::TooLarge);

    blob.truncate(112 + RESPONSE_EVENT_MAX_BODY_BYTES);
    blob[12..16].copy_from_slice(&(RESPONSE_EVENT_MAX_BODY_BYTES as u32).to_le_bytes());
    let error = decode_envelope(&blob).expect_err("invalid source tag after the bound");
    assert_eq!(error.issue, ResponseCodecIssue::Malformed);
}

#[test]
fn usage_counters_are_limited_to_max_int64() {
    let mut events = minimal_events();
    events.facts.usage = ResponseUsage {
        input: Some(i64::MAX as u64),
        present: true,
        ..ResponseUsage::default()
    };
    let blob = encode_envelope(&events).expect("max int64 counter");
    assert_eq!(
        decode_envelope(&blob)
            .expect("max int64 parse")
            .facts
            .usage
            .input,
        Some(i64::MAX as u64)
    );

    let mut above = blob;
    above[56..64].copy_from_slice(&(i64::MAX as u64 + 1).to_le_bytes());
    let error = decode_envelope(&above).expect_err("counter above int64");
    assert_eq!(error.issue, ResponseCodecIssue::Malformed);
    assert_eq!(error.detail(), "response usage counter exceeds its range");

    let mut unrepresentable = minimal_events();
    unrepresentable.facts.usage = ResponseUsage {
        output: Some(i64::MAX as u64 + 1),
        present: true,
        ..ResponseUsage::default()
    };
    let error = encode_envelope(&unrepresentable).expect_err("encoder above int64");
    assert_eq!(error.issue, ResponseCodecIssue::Malformed);
    assert_eq!(error.detail(), "response usage counter exceeds its range");
}

#[test]
fn non_utf8_string_fields_are_rejected() {
    let mut events = minimal_events();
    events.facts.id.clear();
    events.facts.model.clear();
    let mut blob = encode_envelope(&events).expect("UTF-8 envelope");
    let strings = 112 + 128;
    blob[strings] = 0xff;
    let error = decode_envelope(&blob).expect_err("non-UTF-8 string");
    assert_eq!(error.issue, ResponseCodecIssue::Malformed);
    assert_eq!(error.detail(), "response string is not UTF-8");
}

#[test]
fn typed_codec_errors_and_null_output_are_safe() {
    // SAFETY: the test deliberately passes a null output; no output is written.
    let status = unsafe {
        sluice_response_events_decode_v1(
            b"openai-chat".as_ptr(),
            11,
            ptr::null(),
            0,
            ptr::null_mut(),
        )
    };
    assert_eq!(status, STATUS_INVALID_ARGUMENT);

    let (status, mut out, _) = decode("openai-chat", br#"{"choices":"#);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 1, "malformed body");
    release(&mut out);

    let (status, mut out, _) = decode(
        "openai-chat",
        br#"{"error":{"message":"private"},"choices":[]}"#,
    );
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 5, "recognized upstream failure");
    release(&mut out);

    let mut events = minimal_events();
    events.parts = vec![ResponsePart {
        kind: ResponsePartKind::GeminiOpaque,
        index: 0,
        gemini_raw: Some(r#"{"inlineData":{"data":"SYNTHETIC"}}"#.into()),
        ..ResponsePart::default()
    }];
    let blob = encode_envelope(&events).expect("opaque envelope");
    let (status, mut out, diagnostic) = encode("openai-chat", &blob);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 8, "opaque part crossed families");
    assert!(!diagnostic.is_empty());
    release(&mut out);
}

#[test]
fn envelope_round_trips_every_typed_fact() {
    let mut events = minimal_events();
    events.facts.source = Protocol::OpenAiResponses;
    events.facts.id = "chat_facts".into();
    events.facts.model = "wire-facts".into();
    events.facts.finish = ResponseFinish::Length;
    events.facts.stop_sequence = Some("END".into());
    events.facts.usage = ResponseUsage {
        input: Some(7),
        cached: Some(2),
        cache_write: Some(1),
        output: Some(3),
        reasoning: Some(1),
        present: true,
        invalid: false,
    };
    events.facts.input_transformations = vec![
        sluice_protocol::response_events::InputTransformation::TurnBoundary,
        sluice_protocol::response_events::InputTransformation::Unknown,
    ];
    events.raw_responses = Some(RawResponsesBypass {
        cleaned_body: Some(br#"{"id":"resp_clean"}"#.to_vec()),
    });
    events.parts = vec![
        ResponsePart {
            kind: ResponsePartKind::Text,
            index: 4,
            id: "msg_a".into(),
            text: "text".into(),
            phase: ResponsePhase::null(),
            ..ResponsePart::default()
        },
        ResponsePart {
            kind: ResponsePartKind::Thinking,
            index: 5,
            id: "rs_1".into(),
            text: "thought".into(),
            signature: "SIG".into(),
            origin: Some(Protocol::AnthropicMessages),
            ..ResponsePart::default()
        },
        ResponsePart {
            kind: ResponsePartKind::ToolCall,
            index: 6,
            id: "call_a".into(),
            name: "lookup".into(),
            arguments: ResponseArguments {
                text: None,
                json: Some(r#"{"city":"B"}"#.into()),
            },
            ..ResponsePart::default()
        },
    ];
    let blob = encode_envelope(&events).expect("facts envelope");
    let parsed = decode_envelope(&blob).expect("facts parse");
    assert_eq!(parsed, events);
}

#[test]
fn seeded_encode_is_deterministic_per_seed_and_preserves_semantic_ids() {
    let mut events = minimal_events();
    events.parts.push(ResponsePart {
        kind: ResponsePartKind::ToolCall,
        index: 1,
        id: "call_keep".into(),
        name: "lookup".into(),
        arguments: ResponseArguments {
            text: Some("{}".into()),
            json: Some("{}".into()),
        },
        ..ResponsePart::default()
    });
    let blob = encode_envelope(&events).expect("seeded envelope");

    let (status, mut first, first_body) = encode_seeded("openai-chat", &blob, 1, 2);
    assert_eq!(status, STATUS_OK);
    assert_eq!(first.code, 0);
    let (status, mut again, again_body) = encode_seeded("openai-chat", &blob, 1, 2);
    assert_eq!(status, STATUS_OK);
    assert_eq!(again.code, 0);
    assert_eq!(first_body, again_body, "same seed must be reproducible");

    let (status, mut other, other_body) = encode_seeded("openai-chat", &blob, 3, 4);
    assert_eq!(status, STATUS_OK);
    assert_eq!(other.code, 0);
    assert_ne!(
        first_body, other_body,
        "a different seed must generate different identities"
    );
    let text = String::from_utf8(first_body).expect("UTF-8 body");
    assert!(text.contains("\"call_keep\""), "{text}");

    release(&mut first);
    release(&mut again);
    release(&mut other);
}

#[test]
fn clocked_seeded_encode_carries_go_utc_clock_and_keeps_generated_ids() {
    let mut events = minimal_events();
    events.parts.push(ResponsePart {
        kind: ResponsePartKind::ToolCall,
        index: 1,
        id: String::new(),
        name: "lookup".into(),
        arguments: ResponseArguments {
            text: Some("{}".into()),
            json: Some("{}".into()),
        },
        ..ResponsePart::default()
    });
    let blob = encode_envelope(&events).expect("clocked envelope");

    let (status, mut fixture_out, fixture_body) = encode_seeded("ollama", &blob, 1, 2);
    assert_eq!(status, STATUS_OK);
    assert_eq!(fixture_out.code, 0);
    let (status, mut clocked_out, clocked_body) =
        encode_seeded_clock("ollama", &blob, 1, 2, "2026-12-07T10:46:08.423359Z");
    assert_eq!(status, STATUS_OK);
    assert_eq!(clocked_out.code, 0);

    let fixture: Value = serde_json::from_slice(&fixture_body).expect("fixture JSON");
    let clocked: Value = serde_json::from_slice(&clocked_body).expect("clocked JSON");
    assert_eq!(fixture["created_at"], "1970-01-01T00:00:00Z");
    assert_eq!(clocked["created_at"], "2026-12-07T10:46:08.423359Z");
    let fixture_id = fixture["message"]["tool_calls"][0]["id"]
        .as_str()
        .expect("fixture tool id");
    let clocked_id = clocked["message"]["tool_calls"][0]["id"]
        .as_str()
        .expect("clocked tool id");
    assert_eq!(
        fixture_id, clocked_id,
        "the clock must not affect identity generation"
    );
    assert_eq!(clocked_id.len(), 29, "{clocked_id}");
    assert!(clocked_id.starts_with("call_"), "{clocked_id}");

    let (status, mut empty, empty_body) = encode_seeded_clock("ollama", &blob, 1, 2, "");
    assert_eq!(status, STATUS_INVALID_ARGUMENT);
    assert!(empty_body.is_empty());

    let (status, mut oversized, oversized_body) =
        encode_seeded_clock("ollama", &blob, 1, 2, &"x".repeat(65));
    assert_eq!(status, STATUS_TOO_LARGE);
    assert!(oversized_body.is_empty());

    release(&mut fixture_out);
    release(&mut clocked_out);
    release(&mut empty);
    release(&mut oversized);
}

#[test]
fn linked_bridge_omits_plain_chat_reasoning_only_with_remaining_output() {
    // The existing v1 decode/encode ABI carries the plain-field marker through
    // its part record. A cross-family encode may omit the field only because
    // this same message keeps its text.
    let body = br#"{
        "id":"chat_up","model":"wire",
        "choices":[{"index":0,"message":{
            "role":"assistant","reasoning_content":"plan","content":"hello"
        },"finish_reason":"stop"}]
    }"#;
    let (status, mut decoded, blob) = decode("openai-chat", body);
    assert_eq!(status, STATUS_OK);
    assert_eq!(decoded.code, 0);
    release(&mut decoded);

    let (status, mut encoded, messages) = encode("anthropic-messages", &blob);
    assert_eq!(status, STATUS_OK);
    assert_eq!(encoded.code, 0);
    release(&mut encoded);
    let messages: Value = serde_json::from_slice(&messages).expect("Messages JSON");
    assert_eq!(messages["content"][0]["type"], "text");
    assert_eq!(messages["content"][0]["text"], "hello");
    assert!(
        !messages.to_string().contains("plan"),
        "the plain field must be omitted"
    );

    // The same ABI still refuses a reasoning-only message, so an omission can
    // never fabricate assistant output.
    let reasoning_only = br#"{
        "id":"chat_up","model":"wire",
        "choices":[{"index":0,"message":{
            "role":"assistant","reasoning_content":"plan","content":null
        },"finish_reason":"stop"}]
    }"#;
    let (status, mut decoded, blob) = decode("openai-chat", reasoning_only);
    assert_eq!(status, STATUS_OK);
    assert_eq!(decoded.code, 0);
    release(&mut decoded);

    let (status, mut encoded, diagnostic) = encode("anthropic-messages", &blob);
    assert_eq!(status, STATUS_OK);
    assert_ne!(encoded.code, 0, "reasoning-only must stay refused");
    assert!(!diagnostic.is_empty());
    release(&mut encoded);
}
