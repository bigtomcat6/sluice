use std::ptr;

use sluice_ffi::failure_codec::{
    EVENT_ERROR, EVENT_NONE, EVENT_RESPONSE_FAILED, FLAG_AMBIGUOUS_403, FLAG_CHAT_STATUS_CANDIDATE,
    FLAG_CONTEXT_OVERFLOW, FLAG_DECLARED, FLAG_IMAGE_REFUSAL_VETO, FLAG_INSUFFICIENT_CREDITS_SHAPE,
    FLAG_INVALID_ENCRYPTED_CONTENT, FLAG_PROVISIONAL, FLAG_QUOTA_SIGNAL, FLAG_RATE_LIMIT_SIGNAL,
    FLAG_REQUEST_BODY_TOO_LARGE, FLAG_UNKNOWN_MESSAGE_INDEX, MAX_UNIT_BYTES, ORIGIN_HTTP_RESPONSE,
    ORIGIN_STREAM_FRAME, ORIGIN_SUCCESS_BODY,
};
use sluice_ffi::{
    sluice_failure_evidence_format_v1, sluice_failure_project_v1, sluice_ffi_buffer_free,
    SluiceFailureOutput, STATUS_INVALID_ARGUMENT, STATUS_OK, STATUS_TOO_LARGE,
};

struct Projected {
    status: u32,
    class: u8,
    evidence: u8,
    flags: u32,
    chat_status_candidate: u16,
    unknown_field: u8,
    unknown_location: u8,
    message_index: u64,
    message: Vec<u8>,
    usage: Vec<u8>,
}

fn project(
    protocol: &[u8],
    origin: u32,
    status: u16,
    event: u32,
    provisional: u32,
    body: &[u8],
) -> Projected {
    let mut out = SluiceFailureOutput {
        message: ptr::null_mut(),
        message_len: 0,
        usage: ptr::null_mut(),
        usage_len: 0,
        failure_class: 0,
        evidence: 0,
        unknown_field: 0,
        unknown_location: 0,
        chat_status_candidate: 0,
        flags: 0,
        message_index: 0,
        reserved: 0,
    };
    // SAFETY: every pointer is live for this call and the output is writable.
    let transport = unsafe {
        sluice_failure_project_v1(
            protocol.as_ptr(),
            protocol.len(),
            origin,
            status,
            event,
            provisional,
            body.as_ptr(),
            body.len(),
            &mut out,
        )
    };
    let copy = |pointer: *mut u8, len: usize| {
        if pointer.is_null() || len == 0 {
            Vec::new()
        } else {
            // SAFETY: the export wrote this exact owned range; copy it before
            // the pair is freed.
            unsafe { std::slice::from_raw_parts(pointer, len).to_vec() }
        }
    };
    let projected = Projected {
        status: transport,
        class: out.failure_class,
        evidence: out.evidence,
        flags: out.flags,
        chat_status_candidate: out.chat_status_candidate,
        unknown_field: out.unknown_field,
        unknown_location: out.unknown_location,
        message_index: out.message_index,
        message: copy(out.message, out.message_len),
        usage: copy(out.usage, out.usage_len),
    };
    // SAFETY: each non-null pair is the exact output pair and is freed once.
    unsafe {
        if !out.message.is_null() {
            sluice_ffi_buffer_free(out.message, out.message_len);
        }
        if !out.usage.is_null() {
            sluice_ffi_buffer_free(out.usage, out.usage_len);
        }
    }
    projected
}

fn http(protocol: &[u8], status: u16, body: &str) -> Projected {
    project(
        protocol,
        ORIGIN_HTTP_RESPONSE,
        status,
        EVENT_NONE,
        0,
        body.as_bytes(),
    )
}

fn success_body(protocol: &[u8], body: &str) -> Projected {
    project(
        protocol,
        ORIGIN_SUCCESS_BODY,
        200,
        EVENT_NONE,
        0,
        body.as_bytes(),
    )
}

fn frame(protocol: &[u8], event: u32, body: &str) -> Projected {
    project(
        protocol,
        ORIGIN_STREAM_FRAME,
        200,
        event,
        0,
        body.as_bytes(),
    )
}

fn assert_class(projected: &Projected, class: u8, evidence: u8) {
    assert_eq!(projected.status, STATUS_OK);
    assert_eq!((projected.class, projected.evidence), (class, evidence));
}

#[test]
fn format_version_is_independent() {
    assert_eq!(sluice_failure_evidence_format_v1(), 3);
}

#[test]
fn http_status_matrix_matches_the_go_baseline() {
    let body = r#"{"error":{"message":"synthetic unrelated"}}"#;
    for (status, class, evidence) in [
        (400, 0, 0),
        (401, 4, 1),
        (402, 5, 1),
        (403, 6, 1),
        (404, 7, 1),
        (408, 8, 1),
        (409, 0, 0),
        (422, 0, 0),
        (429, 9, 1),
        (500, 8, 1),
        (529, 8, 1),
        (599, 8, 1),
    ] {
        let projected = http(b"openai-chat", status, body);
        assert_class(&projected, class, evidence);
        assert_eq!(
            projected.flags & FLAG_AMBIGUOUS_403 != 0,
            status == 403,
            "only an actual 403 is ambiguous: {status}"
        );
        assert_eq!(projected.message, b"synthetic unrelated");
        assert!(projected.usage.is_empty());
    }
}

#[test]
fn native_success_bodies_project_finite_evidence() {
    let responses = success_body(
        b"openai-responses",
        r#"{"type":"error","sequence_number":0,"code":"server_error","message":"synthetic"}"#,
    );
    assert_class(&responses, 8, 3);
    assert_eq!(responses.flags & FLAG_DECLARED, FLAG_DECLARED);
    assert_eq!(responses.message, b"synthetic");

    let messages = success_body(
        b"anthropic-messages",
        r#"{"type":"error","error":{"type":"overloaded_error","message":"synthetic"}}"#,
    );
    assert_class(&messages, 8, 3);

    let gemini = success_body(
        b"gemini",
        r#"{"error":{"code":503,"status":"UNAVAILABLE","message":"synthetic"}}"#,
    );
    assert_class(&gemini, 8, 3);

    let ollama = success_body(b"ollama", r#"{"error":"synthetic"}"#);
    assert_class(&ollama, 0, 0);
    assert_eq!(ollama.flags & FLAG_DECLARED, FLAG_DECLARED);
}

#[test]
fn chat_stream_frame_keeps_candidate_and_source_facts() {
    let projected = project(
        b"openai-chat",
        ORIGIN_STREAM_FRAME,
        200,
        EVENT_ERROR,
        1,
        br#"{"error":{"code":429,"message":"synthetic"}}"#,
    );
    assert_class(&projected, 9, 2);
    assert_eq!(
        projected.flags & (FLAG_DECLARED | FLAG_PROVISIONAL | FLAG_CHAT_STATUS_CANDIDATE),
        FLAG_DECLARED | FLAG_PROVISIONAL | FLAG_CHAT_STATUS_CANDIDATE
    );
    assert_eq!(projected.chat_status_candidate, 429);

    let non_error_event = frame(
        b"openai-chat",
        EVENT_RESPONSE_FAILED,
        r#"{"type":"response.failed","response":{"error":{"code":"server_error"}}}"#,
    );
    assert_eq!(non_error_event.flags & FLAG_DECLARED, 0);

    let failed = frame(
        b"openai-responses",
        EVENT_RESPONSE_FAILED,
        r#"{"type":"response.failed","response":{"error":{"code":"server_error"}}}"#,
    );
    assert_class(&failed, 8, 3);
    assert_eq!(failed.flags & FLAG_DECLARED, FLAG_DECLARED);
}

#[test]
fn usage_is_null_aware_and_http_only() {
    let absent = http(b"openai-chat", 429, r#"{"error":{"message":"synthetic"}}"#);
    assert!(absent.usage.is_empty());

    let null = http(
        b"openai-chat",
        429,
        r#"{"error":{"message":"synthetic"},"usage":null}"#,
    );
    assert_eq!(null.usage, b"null");

    let raw = http(
        b"openai-chat",
        429,
        r#"{"error":{"message":"synthetic"},"usage":{"input_tokens":1e400,"output_tokens": 2}}"#,
    );
    assert_eq!(raw.usage, br#"{"input_tokens":1e400,"output_tokens": 2}"#);

    let frame = frame(
        b"openai-chat",
        EVENT_ERROR,
        r#"{"error":{"code":429},"usage":{"input_tokens":1}}"#,
    );
    assert!(frame.usage.is_empty());
}

#[test]
fn truncation_and_bounds_keep_the_existing_fallbacks() {
    let truncated = http(b"openai-chat", 500, r#"{"error":"#);
    assert_class(&truncated, 8, 1);
    assert!(truncated.message.is_empty());
    assert!(truncated.usage.is_empty());

    let exact = project(
        b"openai-chat",
        ORIGIN_HTTP_RESPONSE,
        500,
        EVENT_NONE,
        0,
        &vec![b' '; MAX_UNIT_BYTES],
    );
    assert_class(&exact, 8, 1);

    let oversized = project(
        b"openai-chat",
        ORIGIN_HTTP_RESPONSE,
        500,
        EVENT_NONE,
        0,
        &vec![b' '; MAX_UNIT_BYTES + 1],
    );
    assert_eq!(oversized.status, STATUS_TOO_LARGE);
    assert!(oversized.message.is_empty());
    assert!(oversized.usage.is_empty());
}

#[test]
fn unknown_field_keeps_only_the_allowlisted_location() {
    let top = http(
        b"openai-chat",
        400,
        r#"{"error":{"type":"extra_forbidden","loc":["body","prompt_cache_key"]}}"#,
    );
    assert_eq!((top.unknown_field, top.unknown_location), (1, 1));
    assert_eq!(top.flags & FLAG_UNKNOWN_MESSAGE_INDEX, 0);

    let nested = http(
        b"openai-chat",
        400,
        r#"{"error":{"type":"extra_forbidden","loc":["body","messages",2,"reasoning_content"]}}"#,
    );
    assert_eq!((nested.unknown_field, nested.unknown_location), (11, 2));
    assert_eq!(nested.message_index, 2);
    assert_eq!(
        nested.flags & FLAG_UNKNOWN_MESSAGE_INDEX,
        FLAG_UNKNOWN_MESSAGE_INDEX
    );

    let negative_zero = http(
        b"openai-chat",
        400,
        r#"{"error":{"type":"extra_forbidden","loc":["body","messages",-0,"reasoning_content"]}}"#,
    );
    assert_eq!(
        (negative_zero.unknown_field, negative_zero.unknown_location),
        (11, 2)
    );
    assert_eq!(negative_zero.message_index, 0);
    assert_eq!(
        negative_zero.flags & FLAG_UNKNOWN_MESSAGE_INDEX,
        FLAG_UNKNOWN_MESSAGE_INDEX,
        "declared index zero survives the bridge"
    );

    let bare = frame(
        b"openai-chat",
        EVENT_ERROR,
        r#"{"type":"error","error":{"type":"unsupported_parameter","param":"store"}}"#,
    );
    assert_eq!((bare.unknown_field, bare.unknown_location), (3, 3));
}

#[test]
fn signal_flags_are_projected_without_class_changes() {
    let context = http(
        b"openai-chat",
        413,
        r#"{"error":{"message":"maximum context length synthetic"}}"#,
    );
    assert_class(&context, 0, 0);
    assert_eq!(context.flags & FLAG_CONTEXT_OVERFLOW, FLAG_CONTEXT_OVERFLOW);

    // Invalid UTF-8 is still legible to Go's byte-level raw-text fallback, but
    // a syntactically valid JSON object with malformed Unicode never is.
    let raw_invalid_utf8 = project(
        b"openai-chat",
        ORIGIN_HTTP_RESPONSE,
        413,
        EVENT_NONE,
        0,
        b"maximum context length \xff",
    );
    assert_class(&raw_invalid_utf8, 0, 0);
    assert_eq!(
        raw_invalid_utf8.flags & FLAG_CONTEXT_OVERFLOW,
        FLAG_CONTEXT_OVERFLOW
    );
    let object_invalid_utf8 = project(
        b"openai-chat",
        ORIGIN_HTTP_RESPONSE,
        413,
        EVENT_NONE,
        0,
        b"{\"error\":{\"message\":\"maximum context length \xff\"}}",
    );
    assert_class(&object_invalid_utf8, 0, 0);
    assert_eq!(object_invalid_utf8.flags & FLAG_CONTEXT_OVERFLOW, 0);

    let rate = http(
        b"openai-chat",
        429,
        r#"{"error":{"code":"rate_limit_exceeded","message":"synthetic"}}"#,
    );
    assert_class(&rate, 9, 1);
    assert_eq!(rate.flags & FLAG_RATE_LIMIT_SIGNAL, FLAG_RATE_LIMIT_SIGNAL);

    let quota = http(
        b"openai-chat",
        429,
        r#"{"error":{"code":"insufficient_quota","message":"synthetic"}}"#,
    );
    assert_eq!(quota.flags & FLAG_QUOTA_SIGNAL, FLAG_QUOTA_SIGNAL);

    let image = http(
        b"openai-chat",
        400,
        r#"{"error":{"code":"content_policy_violation","message":"synthetic"}}"#,
    );
    assert_eq!(
        image.flags & FLAG_IMAGE_REFUSAL_VETO,
        FLAG_IMAGE_REFUSAL_VETO
    );
    assert_eq!(image.flags & FLAG_REQUEST_BODY_TOO_LARGE, 0);

    let body_size = http(
        b"openai-chat",
        400,
        r#"{"error":{"code":"request_too_large","message":"synthetic"}}"#,
    );
    assert_eq!(
        body_size.flags & FLAG_REQUEST_BODY_TOO_LARGE,
        FLAG_REQUEST_BODY_TOO_LARGE
    );

    let invalid = http(
        b"openai-chat",
        400,
        r#"{"error":{"code":"invalid_encrypted_content","message":"synthetic"}}"#,
    );
    assert_eq!(
        invalid.flags & FLAG_INVALID_ENCRYPTED_CONTENT,
        FLAG_INVALID_ENCRYPTED_CONTENT
    );
}

#[test]
fn insufficient_credits_shape_is_payload_only() {
    let exact = r#"{"code":"BAD_REQUEST","type":"invalid_request_error","message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service."}"#;
    let top = http(b"openai-chat", 400, exact);
    assert_class(&top, 0, 0);
    assert_eq!(
        top.flags & FLAG_INSUFFICIENT_CREDITS_SHAPE,
        FLAG_INSUFFICIENT_CREDITS_SHAPE
    );

    let nested = http(
        b"openai-chat",
        400,
        r#"{"error":{"code":"BAD_REQUEST","type":"invalid_request_error","message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service."}}"#,
    );
    assert_eq!(
        nested.flags & FLAG_INSUFFICIENT_CREDITS_SHAPE,
        FLAG_INSUFFICIENT_CREDITS_SHAPE
    );

    for body in [
        r#"{"code":"BAD_REQUEST","type":"invalid_request_error","error":{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service."}}"#,
        r#"{"code":"BAD_REQUEST","type":"invalid_request_error","message":"other"}"#,
        r#"{"code":"INVALID","type":"invalid_request_error","message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service."}"#,
    ] {
        let split = http(b"openai-chat", 400, body);
        assert_eq!(split.flags & FLAG_INSUFFICIENT_CREDITS_SHAPE, 0, "{body}");
    }

    // The shape is still payload evidence on another actual status; only the
    // caller's provider/status/class gates may accept it.
    let rate = http(b"openai-chat", 429, exact);
    assert_eq!(
        rate.flags & FLAG_INSUFFICIENT_CREDITS_SHAPE,
        FLAG_INSUFFICIENT_CREDITS_SHAPE
    );

    let success = success_body(b"openai-chat", exact);
    assert_eq!(success.flags & FLAG_INSUFFICIENT_CREDITS_SHAPE, 0);
    let frame = frame(b"openai-chat", EVENT_ERROR, exact);
    assert_eq!(frame.flags & FLAG_INSUFFICIENT_CREDITS_SHAPE, 0);
}

#[test]
fn invalid_arguments_are_rejected_before_projection() {
    for (origin, event, provisional) in [(3, EVENT_NONE, 0), (0, 3, 0), (0, 0, 2)] {
        let projected = project(
            b"openai-chat",
            origin,
            500,
            event,
            provisional,
            br#"{"error":{"message":"synthetic"}}"#,
        );
        assert_eq!(projected.status, STATUS_INVALID_ARGUMENT);
    }

    let unknown_protocol = project(
        b"not-a-protocol",
        ORIGIN_HTTP_RESPONSE,
        500,
        EVENT_NONE,
        0,
        br#"{"error":{"message":"synthetic"}}"#,
    );
    assert_eq!(unknown_protocol.status, STATUS_INVALID_ARGUMENT);

    // SAFETY: deliberately null output pointer.
    let transport = unsafe {
        sluice_failure_project_v1(
            b"openai-chat".as_ptr(),
            b"openai-chat".len(),
            ORIGIN_HTTP_RESPONSE,
            500,
            EVENT_NONE,
            0,
            ptr::null(),
            0,
            ptr::null_mut(),
        )
    };
    assert_eq!(transport, STATUS_INVALID_ARGUMENT);
}
