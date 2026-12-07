use std::ptr;

use sluice_ffi::chat_response_events_codec::{
    decode_event, decode_shape_diagnostic, encode_event, ChatEventIssue, ChatResponseEvent,
    CHAT_EVENT_FORMAT_VERSION, CHAT_EVENT_HEADER_BYTES, CHAT_EVENT_MAX_OCCURRENCES,
    CHAT_EVENT_OCCURRENCE_BYTES,
};
use sluice_ffi::{
    sluice_chat_response_format_v1, sluice_chat_response_project_v1,
    sluice_chat_response_stream_free_v1, sluice_chat_response_stream_new_v1,
    sluice_chat_response_stream_project_v1, sluice_ffi_buffer_free, SluiceChatResponseOutput,
    SluiceChatResponseStream, STATUS_INVALID_ARGUMENT, STATUS_OK, STATUS_TOO_LARGE,
};
use sluice_protocol::cross_stream::chat_response_events::{
    ChatAnswerFacts, ChatAnswerKind, ChatContainerKind, ChatErrorFacts, ChatFinishClass,
    ChatFinishFacts, ChatModelFact, ChatOccurrence, ChatOccurrenceField, ChatOccurrenceKind,
    ChatOutput, ChatSemanticFacts, ChatShapeIssue, ChatToolOrderFacts, ChatToolOrderField,
    ChatUsageFacts, ChatUsageState, CHAT_BODY_LIMIT, CHAT_STREAM_DATA_LIMIT,
};

fn project(
    stream: bool,
    reasoning_field: &str,
    data: &[u8],
) -> (u32, SluiceChatResponseOutput, Vec<u8>) {
    let mut out = SluiceChatResponseOutput {
        data: ptr::null_mut(),
        len: 0,
        code: 0,
        reserved: 0,
    };
    // SAFETY: every range is live for this call and `out` is writable.
    let status = unsafe {
        sluice_chat_response_project_v1(
            u32::from(stream),
            reasoning_field.as_ptr(),
            reasoning_field.len(),
            data.as_ptr(),
            data.len(),
            &mut out,
        )
    };
    let bytes = if out.data.is_null() || out.len == 0 {
        Vec::new()
    } else {
        // SAFETY: the export wrote this exact view; copy before freeing.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    (status, out, bytes)
}

fn release(out: &mut SluiceChatResponseOutput) {
    if !out.data.is_null() {
        // SAFETY: the export wrote this exact pair and it is released once.
        unsafe { sluice_ffi_buffer_free(out.data, out.len) };
        out.data = ptr::null_mut();
        out.len = 0;
    }
}

fn stream_project(
    handle: *mut SluiceChatResponseStream,
    data: &[u8],
) -> (u32, SluiceChatResponseOutput, Vec<u8>) {
    let mut out = SluiceChatResponseOutput {
        data: ptr::null_mut(),
        len: 0,
        code: 0,
        reserved: 0,
    };
    // SAFETY: the handle is live for this call, the range is live, and `out`
    // is writable.
    let status = unsafe {
        sluice_chat_response_stream_project_v1(handle, data.as_ptr(), data.len(), &mut out)
    };
    let bytes = if out.data.is_null() || out.len == 0 {
        Vec::new()
    } else {
        // SAFETY: the export wrote this exact view; copy before freeing.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    (status, out, bytes)
}

fn read_u32(blob: &[u8], at: usize) -> u32 {
    u32::from_le_bytes(blob[at..at + 4].try_into().unwrap())
}

fn complete_event() -> ChatResponseEvent {
    ChatResponseEvent {
        model: ChatModelFact::Declared("wire".into()),
        usage: ChatUsageFacts {
            present: true,
            null: false,
            state: ChatUsageState::Complete,
            input: Some(7),
            output: Some(3),
            cached_read: Some(2),
            reasoning: Some(1),
        },
        error: ChatErrorFacts {
            present: true,
            null: false,
            object: true,
            status: Some(429),
        },
        occurrences: vec![
            ChatOccurrence {
                kind: ChatOccurrenceKind::Text,
                field: ChatOccurrenceField::Content,
                field_name: "content".into(),
                container: ChatContainerKind::Message,
                choice: 0,
                tool: None,
                call: None,
                value: "visible".into(),
            },
            ChatOccurrence {
                kind: ChatOccurrenceKind::Refusal,
                field: ChatOccurrenceField::Refusal,
                field_name: "refusal".into(),
                container: ChatContainerKind::Message,
                choice: 0,
                tool: None,
                call: None,
                value: "refused".into(),
            },
            ChatOccurrence {
                kind: ChatOccurrenceKind::Thinking,
                field: ChatOccurrenceField::ReasoningContent,
                field_name: "reasoning_content".into(),
                container: ChatContainerKind::Delta,
                choice: 0,
                tool: None,
                call: None,
                value: "plan".into(),
            },
            ChatOccurrence {
                kind: ChatOccurrenceKind::ToolArguments,
                field: ChatOccurrenceField::ToolArguments,
                field_name: "arguments".into(),
                container: ChatContainerKind::Delta,
                choice: 0,
                tool: Some(2),
                call: Some(0),
                value: r#"{"city":"A"}"#.into(),
            },
        ],
        semantic: ChatSemanticFacts {
            content: true,
            reasoning: true,
            tool: true,
            refusal: true,
        },
        answer: ChatAnswerFacts {
            kind: ChatAnswerKind::Text,
            text: true,
            branch: Some(0),
        },
        finish: Some(ChatFinishFacts {
            choice: 0,
            value: "stop".into(),
            class: Some(ChatFinishClass::Stop),
        }),
        tool_order: ChatToolOrderFacts {
            finish: Some(ChatFinishClass::ToolCalls),
            tool_field: Some(ChatToolOrderField::Arguments),
        },
        usage_only: false,
        choice: Some(0),
        output: ChatOutput::Rewritten(br#"{"ok":true}"#.to_vec()),
    }
}

#[test]
fn format_version_is_independent() {
    assert_eq!(sluice_chat_response_format_v1(), 1);
    assert_eq!(sluice_chat_response_format_v1(), CHAT_EVENT_FORMAT_VERSION);
}

#[test]
fn plain_body_projects_typed_facts_and_passthrough() {
    let body = br#"{
        "id":"chat_1","object":"chat.completion","model":"wire",
        "choices":[{"index":0,"message":{"role":"assistant","content":"hello"},
            "finish_reason":"stop"}],
        "usage":{"prompt_tokens":7,"completion_tokens":3,
            "prompt_tokens_details":{"cached_tokens":2},
            "completion_tokens_details":{"reasoning_tokens":1}}
    }"#;
    let (status, mut out, blob) = project(false, "", body);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 0);
    let event = decode_event(&blob).expect("envelope");
    assert_eq!(event.model, ChatModelFact::Declared("wire".into()));
    assert!(event.usage.present && !event.usage.null);
    assert_eq!(event.usage.state, ChatUsageState::Complete);
    assert_eq!(event.usage.input, Some(7));
    assert_eq!(event.usage.output, Some(3));
    assert_eq!(event.usage.cached_read, Some(2));
    assert_eq!(event.usage.reasoning, Some(1));
    assert_eq!(
        event.finish,
        Some(ChatFinishFacts {
            choice: 0,
            value: "stop".into(),
            class: Some(ChatFinishClass::Stop),
        })
    );
    assert_eq!(event.choice, Some(0));
    assert_eq!(event.answer.kind, ChatAnswerKind::Text);
    assert_eq!(event.answer.branch, Some(0));
    assert!(event.semantic.content && !event.semantic.reasoning);
    assert_eq!(event.occurrences.len(), 1);
    assert_eq!(event.occurrences[0].kind, ChatOccurrenceKind::Text);
    assert_eq!(event.occurrences[0].value, "hello");
    assert_eq!(event.output, ChatOutput::Unchanged);
    release(&mut out);
}

#[test]
fn changed_parts_carry_rust_encoded_payload() {
    let body = br#"{"choices":[{"index":0,"message":{"role":"assistant",
        "content":[{"type":"thinking","thinking":"plan"},
            {"type":"text","text":"answer"}]},"finish_reason":"stop"}]}"#;
    let (status, mut out, blob) = project(false, "", body);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 0);
    let event = decode_event(&blob).expect("envelope");
    let ChatOutput::Rewritten(rewritten) = &event.output else {
        panic!("normalization must be rewritten");
    };
    let rewritten = std::str::from_utf8(rewritten).expect("UTF-8");
    assert!(
        rewritten.contains(r#""reasoning_content":"plan""#),
        "{rewritten}"
    );
    assert!(rewritten.contains(r#""content":"answer""#), "{rewritten}");
    assert!(!rewritten.contains(r#""thinking""#), "{rewritten}");
    assert_eq!(
        event
            .occurrences
            .iter()
            .map(|occurrence| occurrence.kind)
            .collect::<Vec<_>>(),
        vec![ChatOccurrenceKind::Text, ChatOccurrenceKind::Thinking,]
    );
    assert_eq!(event.occurrences[1].value, "plan");
    assert_eq!(event.occurrences[1].field_name, "reasoning_content");
    release(&mut out);
}

#[test]
fn stream_frame_carries_answer_and_tool_order() {
    let frame = br#"{"id":"chunk","object":"chat.completion.chunk","model":"wire",
        "choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"id":"call_a",
            "type":"function","function":{"name":"lookup",
                "arguments":"{\"city\":\"A\"}"}}]},"finish_reason":null}]}"#;
    let (status, mut out, blob) = project(true, "", frame);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 0);
    let event = decode_event(&blob).expect("envelope");
    assert_eq!(event.answer.kind, ChatAnswerKind::Tool);
    assert_eq!(event.answer.branch, Some(0));
    assert_eq!(event.tool_order.tool_field, Some(ChatToolOrderField::Id));
    assert_eq!(event.tool_order.finish, None);
    assert_eq!(event.occurrences.len(), 1);
    let occurrence = &event.occurrences[0];
    assert_eq!(occurrence.kind, ChatOccurrenceKind::ToolArguments);
    assert_eq!(occurrence.tool, Some(2));
    assert_eq!(occurrence.call, Some(0));
    assert_eq!(occurrence.value, r#"{"city":"A"}"#);
    assert_eq!(event.output, ChatOutput::Unchanged);
    release(&mut out);
}

#[test]
fn usage_only_frame_has_no_choice() {
    let frame = br#"{"id":"chunk","model":"wire","choices":[],
        "usage":{"prompt_tokens":1,"completion_tokens":2}}"#;
    let (status, mut out, blob) = project(true, "", frame);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 0);
    let event = decode_event(&blob).expect("envelope");
    assert!(event.usage_only);
    assert_eq!(event.choice, None);
    assert_eq!(event.answer.branch, None);
    assert!(event.occurrences.is_empty());
    assert_eq!(event.usage.input, Some(1));
    assert_eq!(event.usage.output, Some(2));
    assert_eq!(event.usage.state, ChatUsageState::Partial);
    release(&mut out);
}

#[test]
fn shape_diagnostics_are_bounded() {
    let (status, mut out, diagnostic) = project(false, "", br#"{"choices":"#);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, ChatEventIssue::Shape.code());
    let shape = decode_shape_diagnostic(&diagnostic).expect("diagnostic");
    assert_eq!(shape.shape, ChatShapeIssue::InvalidJson);
    assert_eq!(shape.choice_index, None);
    release(&mut out);

    let body = br#"{"choices":[{"index":0,"message":{"role":"assistant",
        "content":[{"type":"image"}]},"finish_reason":"stop"}]}"#;
    let (status, mut out, diagnostic) = project(false, "", body);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, ChatEventIssue::Shape.code());
    let shape = decode_shape_diagnostic(&diagnostic).expect("diagnostic");
    assert_eq!(shape.shape, ChatShapeIssue::ContentInvalid);
    assert_eq!(
        shape.content,
        Some(
            sluice_protocol::cross_stream::chat_response_events::ChatContentIssue::UnsupportedPartType
        )
    );
    assert_eq!(shape.field.as_deref(), Some("content"));
    assert!(shape.field_present);
    release(&mut out);
}

#[test]
fn reasoning_collision_is_typed() {
    let body = br#"{"choices":[{"index":0,"message":{"role":"assistant",
        "content":"x","thinking":"a","reasoning_content":"b"},"finish_reason":"stop"}]}"#;
    let (status, mut out, diagnostic) = project(false, "thinking", body);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, ChatEventIssue::ReasoningCollision.code());
    assert_eq!(
        String::from_utf8(diagnostic).expect("UTF-8"),
        "configured reasoning field collided with an existing member"
    );
    release(&mut out);
}

#[test]
fn bounds_and_invalid_arguments_are_rejected_before_slicing() {
    let oversized = vec![b' '; CHAT_BODY_LIMIT + 1];
    let (status, _, _) = project(false, "", &oversized);
    assert_eq!(status, STATUS_TOO_LARGE);

    let oversized_stream = vec![b' '; CHAT_STREAM_DATA_LIMIT + 1];
    let (status, _, _) = project(true, "", &oversized_stream);
    assert_eq!(status, STATUS_TOO_LARGE);

    let reasoning = "x".repeat(1_025);
    let (status, _, _) = project(false, &reasoning, b"{}");
    assert_eq!(status, STATUS_TOO_LARGE);

    // SAFETY: the test passes a null output deliberately; nothing is written.
    let status = unsafe {
        sluice_chat_response_project_v1(0, ptr::null(), 0, b"{}".as_ptr(), 2, ptr::null_mut())
    };
    assert_eq!(status, STATUS_INVALID_ARGUMENT);

    let mut out = SluiceChatResponseOutput {
        data: ptr::null_mut(),
        len: 0,
        code: 0,
        reserved: 0,
    };
    // SAFETY: the ranges are live and `out` is writable.
    let status =
        unsafe { sluice_chat_response_project_v1(2, ptr::null(), 0, b"{}".as_ptr(), 2, &mut out) };
    assert_eq!(status, STATUS_INVALID_ARGUMENT);
}

#[test]
fn envelope_round_trips_every_section() {
    let event = complete_event();
    let blob = encode_event(&event).expect("envelope");
    assert_eq!(read_u32(&blob, 0), CHAT_EVENT_FORMAT_VERSION);
    assert_eq!(decode_event(&blob).expect("decode"), event);

    let occurrence_start = CHAT_EVENT_HEADER_BYTES;
    for index in 0..event.occurrences.len() {
        assert_eq!(
            read_u32(
                &blob,
                occurrence_start + index * CHAT_EVENT_OCCURRENCE_BYTES
            ),
            index as u32
        );
    }
}

#[test]
fn streaming_handle_preserves_tool_identity() {
    let mut handle: *mut SluiceChatResponseStream = ptr::null_mut();
    // SAFETY: the output pointer is writable and the reasoning range is empty.
    let status = unsafe { sluice_chat_response_stream_new_v1(ptr::null(), 0, &mut handle) };
    assert_eq!(status, STATUS_OK);
    assert!(!handle.is_null());

    let first = br#"{"id":"chunk","choices":[{"index":0,"delta":{"tool_calls":[
        {"index":0,"id":"a","type":"function",
         "function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":null}]}"#;
    let (status, mut out, blob) = stream_project(handle, first);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 0);
    assert!(decode_event(&blob).is_ok());
    release(&mut out);

    // The same tool index with a changed id must be rejected across frames.
    let changed = br#"{"id":"chunk","choices":[{"index":0,"delta":{"tool_calls":[
        {"index":0,"id":"b","type":"function",
         "function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":null}]}"#;
    let (status, mut out, diagnostic) = stream_project(handle, changed);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, ChatEventIssue::Shape.code());
    let shape = decode_shape_diagnostic(&diagnostic).expect("diagnostic");
    assert_eq!(shape.shape, ChatShapeIssue::ToolIdentityIdConflict);
    assert_eq!(shape.tool_index, Some(0));
    release(&mut out);

    // Repeating the first identity is still accepted.
    let (status, mut out, blob) = stream_project(handle, first);
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.code, 0);
    assert!(decode_event(&blob).is_ok());
    release(&mut out);

    // SAFETY: the handle came from the matching constructor and is freed once.
    unsafe { sluice_chat_response_stream_free_v1(handle) };
}

#[test]
fn streaming_handle_rejects_null_arguments() {
    // SAFETY: the test deliberately passes null where the contract allows a
    // null output pointer to be rejected.
    let status = unsafe { sluice_chat_response_stream_new_v1(ptr::null(), 0, ptr::null_mut()) };
    assert_eq!(status, STATUS_INVALID_ARGUMENT);

    let mut out = SluiceChatResponseOutput {
        data: ptr::null_mut(),
        len: 0,
        code: 0,
        reserved: 0,
    };
    // SAFETY: the output pointer is writable; the handle is null and rejected.
    let status = unsafe {
        sluice_chat_response_stream_project_v1(ptr::null_mut(), b"{}".as_ptr(), 2, &mut out)
    };
    assert_eq!(status, STATUS_INVALID_ARGUMENT);
    assert!(out.data.is_null());
    assert_eq!(out.len, 0);

    // SAFETY: a null handle is a no-op.
    unsafe { sluice_chat_response_stream_free_v1(ptr::null_mut()) };
}

#[test]
fn envelope_rejects_versions_bounds_and_reserved_bytes() {
    let blob = encode_event(&complete_event()).expect("envelope");

    let mut future = blob.clone();
    future[0..4].copy_from_slice(&2u32.to_le_bytes());
    assert_eq!(
        decode_event(&future).expect_err("future version").issue,
        ChatEventIssue::Version
    );

    let mut flags = blob.clone();
    flags[4..8].copy_from_slice(&8u32.to_le_bytes());
    assert_eq!(
        decode_event(&flags).expect_err("unknown flags").issue,
        ChatEventIssue::Malformed
    );

    let mut too_many = blob.clone();
    too_many[8..12].copy_from_slice(&(CHAT_EVENT_MAX_OCCURRENCES as u32 + 1).to_le_bytes());
    assert_eq!(
        decode_event(&too_many).expect_err("occurrence bound").issue,
        ChatEventIssue::TooLarge
    );

    let truncated = &blob[..CHAT_EVENT_HEADER_BYTES - 1];
    assert_eq!(
        decode_event(truncated).expect_err("truncated").issue,
        ChatEventIssue::Malformed
    );

    let mut reserved = blob;
    reserved[20] = 1;
    assert_eq!(
        decode_event(&reserved).expect_err("reserved").issue,
        ChatEventIssue::Malformed
    );

    let mut occurrence_id = encode_event(&complete_event()).expect("envelope");
    occurrence_id[CHAT_EVENT_HEADER_BYTES..CHAT_EVENT_HEADER_BYTES + 4]
        .copy_from_slice(&1u32.to_le_bytes());
    assert_eq!(
        decode_event(&occurrence_id)
            .expect_err("occurrence id")
            .issue,
        ChatEventIssue::Malformed
    );
}

#[test]
fn envelope_rejects_overlapping_and_non_utf8_strings() {
    let blob = encode_event(&complete_event()).expect("envelope");
    let occurrence_start = CHAT_EVENT_HEADER_BYTES;
    let string_bytes = read_u32(&blob, 12) as u32;
    let mut overlap = blob.clone();
    for index in 0..2 {
        let at = occurrence_start + index * CHAT_EVENT_OCCURRENCE_BYTES;
        overlap[at + 8..at + 12].copy_from_slice(&0u32.to_le_bytes());
        overlap[at + 12..at + 16].copy_from_slice(&string_bytes.to_le_bytes());
    }
    assert_eq!(
        decode_event(&overlap)
            .expect_err("overlapping strings")
            .issue,
        ChatEventIssue::Malformed
    );

    let strings_start = occurrence_start + 4 * CHAT_EVENT_OCCURRENCE_BYTES;
    let mut invalid_utf8 = blob;
    invalid_utf8[strings_start] = 0xff;
    assert_eq!(
        decode_event(&invalid_utf8)
            .expect_err("non-UTF-8 string")
            .issue,
        ChatEventIssue::Malformed
    );
}

#[test]
fn envelope_rejects_usage_and_output_invariants() {
    let blob = encode_event(&complete_event()).expect("envelope");
    let mut usage = blob.clone();
    usage[88..96].copy_from_slice(&(i64::MAX as u64 + 1).to_le_bytes());
    assert_eq!(
        decode_event(&usage).expect_err("counter above int64").issue,
        ChatEventIssue::Malformed
    );

    let mut absent_usage = complete_event();
    absent_usage.usage.present = false;
    assert_eq!(
        encode_event(&absent_usage)
            .expect_err("absent usage carried counters")
            .issue,
        ChatEventIssue::Malformed
    );

    let mut absent_usage_blob = blob.clone();
    absent_usage_blob[80] = 0;
    assert_eq!(
        decode_event(&absent_usage_blob)
            .expect_err("absent usage carried counters")
            .issue,
        ChatEventIssue::Malformed
    );

    let mut absent_status = blob.clone();
    absent_status[123] = 0;
    absent_status[124..126].copy_from_slice(&1u16.to_le_bytes());
    assert_eq!(
        decode_event(&absent_status)
            .expect_err("absent error carried a status")
            .issue,
        ChatEventIssue::Malformed
    );

    let mut unchanged_with_payload = blob.clone();
    let mut flags = read_u32(&unchanged_with_payload, 4);
    flags |= 1;
    unchanged_with_payload[4..8].copy_from_slice(&flags.to_le_bytes());
    assert_eq!(
        decode_event(&unchanged_with_payload)
            .expect_err("unchanged output with bytes")
            .issue,
        ChatEventIssue::Malformed
    );

    let mut unchanged = encode_event(&ChatResponseEvent {
        output: ChatOutput::Unchanged,
        ..complete_event()
    })
    .expect("unchanged envelope");
    let mut flags = read_u32(&unchanged, 4);
    flags &= !1;
    unchanged[4..8].copy_from_slice(&flags.to_le_bytes());
    assert_eq!(
        decode_event(&unchanged)
            .expect_err("changed output without bytes")
            .issue,
        ChatEventIssue::Malformed
    );
}
