use std::ptr;

use sluice_ffi::{
    sluice_decision_translate_error, sluice_decision_translate_request,
    sluice_decision_translate_response, sluice_ffi_abi_version, sluice_ffi_buffer_free,
    SluiceOutput, MAX_IO_BYTES, STATUS_OK, STATUS_TOO_LARGE,
};

fn take(out: &mut SluiceOutput) -> Vec<u8> {
    let body = if out.data.is_null() {
        Vec::new()
    } else {
        // SAFETY: the export wrote this exact boxed slice; copying it before
        // releasing is the documented caller contract.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    // SAFETY: same exact pointer/length pair, released once.
    unsafe { sluice_ffi_buffer_free(out.data, out.len) };
    out.data = ptr::null_mut();
    out.len = 0;
    body
}

#[test]
fn abi_version_is_one() {
    assert_eq!(sluice_ffi_abi_version(), 1);
}

#[test]
fn translates_a_request_and_releases_the_body() {
    let source = b"system-one";
    let target = b"openai-decisions";
    let model = b"gpt-6-luna";
    let body =
        br#"{"model":"build","state":"x","questions":{"q":{"type":"noul","instructions":"?"}}}"#;
    let mut out = SluiceOutput {
        data: ptr::null_mut(),
        len: 0,
        status: 0,
        code: 0,
        upstream_status: 0,
        flags: 0,
        usage_present: 0,
        input_tokens: -1,
        output_tokens: -1,
        total_tokens: -1,
        cached_tokens: -1,
        cache_write_tokens: -1,
        reasoning_tokens: -1,
    };
    // SAFETY: every pointer refers to a live byte slice for this call.
    let status = unsafe {
        sluice_decision_translate_request(
            source.as_ptr(),
            source.len(),
            target.as_ptr(),
            target.len(),
            model.as_ptr(),
            model.len(),
            body.as_ptr(),
            body.len(),
            0,
            &mut out,
        )
    };
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.status, 200);
    assert_eq!(out.code, 0);
    let translated = take(&mut out);
    assert!(translated
        .windows(model.len())
        .any(|window| window == model));
    assert!(translated.windows(9).any(|window| window == b"predicate"));
}

#[test]
fn a_codec_error_carries_the_diagnostic_in_the_data_pair() {
    let source = b"system-one";
    let target = b"openai-decisions";
    let model = b"gpt-6-luna";
    let body = br#"{"model":"build","state":"x","questions":{"team":{"type":"choice","instructions":"?","criteria":{"only":"One"}}}}"#;
    let mut out = SluiceOutput {
        data: ptr::null_mut(),
        len: 0,
        status: 0,
        code: 0,
        upstream_status: 0,
        flags: 0,
        usage_present: 0,
        input_tokens: -1,
        output_tokens: -1,
        total_tokens: -1,
        cached_tokens: -1,
        cache_write_tokens: -1,
        reasoning_tokens: -1,
    };
    // SAFETY: every pointer refers to a live byte slice for this call.
    let status = unsafe {
        sluice_decision_translate_request(
            source.as_ptr(),
            source.len(),
            target.as_ptr(),
            target.len(),
            model.as_ptr(),
            model.len(),
            body.as_ptr(),
            body.len(),
            0,
            &mut out,
        )
    };
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.status, 400);
    assert_eq!(out.code, 3);
    let diagnostic = take(&mut out);
    assert_eq!(
        String::from_utf8(diagnostic).unwrap(),
        "question \"team\" field \"choices\" must have 2-255 entries (got 1)"
    );
}

#[test]
fn a_gemini_safety_rejection_is_content_blocked() {
    let upstream = b"gemini-decisions";
    let client = b"system-one";
    let body = br#"{"error":{"code":"safety","message":"blocked"}}"#;
    let mut out = SluiceOutput {
        data: ptr::null_mut(),
        len: 0,
        status: 0,
        code: 0,
        upstream_status: 0,
        flags: 0,
        usage_present: 0,
        input_tokens: -1,
        output_tokens: -1,
        total_tokens: -1,
        cached_tokens: -1,
        cache_write_tokens: -1,
        reasoning_tokens: -1,
    };
    // SAFETY: pointers refer to live byte slices.
    let status = unsafe {
        sluice_decision_translate_error(
            upstream.as_ptr(),
            upstream.len(),
            client.as_ptr(),
            client.len(),
            400,
            body.as_ptr(),
            body.len(),
            &mut out,
        )
    };
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.status, 400);
    assert_eq!(out.code, 5);
}

#[test]
fn translates_a_same_wire_response_and_reports_usage() {
    let upstream = b"openai-decisions";
    let client = b"openai-decisions";
    let model = b"gpt-6-luna";
    let client_body =
        br#"{"model":"build","questions":[{"type":"predicate","name":"q","instructions":"?"}]}"#;
    let upstream_body = br#"{"model":"gpt-6-luna","answers":[{"type":"predicate","name":"q","probability":0.5}],"usage":{"input_tokens":3,"output_tokens":4,"total_tokens":7}}"#;
    let mut out = SluiceOutput {
        data: ptr::null_mut(),
        len: 0,
        status: 0,
        code: 0,
        upstream_status: 0,
        flags: 0,
        usage_present: 0,
        input_tokens: -1,
        output_tokens: -1,
        total_tokens: -1,
        cached_tokens: -1,
        cache_write_tokens: -1,
        reasoning_tokens: -1,
    };
    // SAFETY: pointers refer to live byte slices.
    let status = unsafe {
        sluice_decision_translate_response(
            upstream.as_ptr(),
            upstream.len(),
            client.as_ptr(),
            client.len(),
            model.as_ptr(),
            model.len(),
            client_body.as_ptr(),
            client_body.len(),
            upstream_body.as_ptr(),
            upstream_body.len(),
            0,
            &mut out,
        )
    };
    assert_eq!(status, STATUS_OK);
    assert_eq!(out.status, 200);
    assert_eq!(out.usage_present, 1);
    assert_eq!(out.input_tokens, 3);
    assert_eq!(out.output_tokens, 4);
    let body = take(&mut out);
    assert_eq!(body, upstream_body.to_vec());
}

#[test]
fn rejects_an_aggregate_input_over_the_bound_without_copying() {
    let source = b"system-one";
    let target = b"openai-decisions";
    let model = b"m";
    let body = vec![b' '; MAX_IO_BYTES + 1];
    let mut out = SluiceOutput {
        data: ptr::null_mut(),
        len: 0,
        status: 0,
        code: 0,
        upstream_status: 0,
        flags: 0,
        usage_present: 0,
        input_tokens: -1,
        output_tokens: -1,
        total_tokens: -1,
        cached_tokens: -1,
        cache_write_tokens: -1,
        reasoning_tokens: -1,
    };
    // SAFETY: the declared body length matches the live vector.
    let status = unsafe {
        sluice_decision_translate_request(
            source.as_ptr(),
            source.len(),
            target.as_ptr(),
            target.len(),
            model.as_ptr(),
            model.len(),
            body.as_ptr(),
            body.len(),
            0,
            &mut out,
        )
    };
    assert_eq!(status, STATUS_TOO_LARGE);
    assert!(out.data.is_null());
}

#[test]
fn accepts_a_near_limit_request() {
    let source = b"system-one";
    let target = b"openai-decisions";
    let model = b"gpt-6-luna";
    let padding = "a".repeat(MAX_IO_BYTES - 4096);
    let body = format!(
        r#"{{"model":"build","state":"{padding}","questions":{{"q":{{"type":"noul","instructions":"?"}}}}}}"#
    );
    assert!(body.len() <= MAX_IO_BYTES);
    let mut out = SluiceOutput {
        data: ptr::null_mut(),
        len: 0,
        status: 0,
        code: 0,
        upstream_status: 0,
        flags: 0,
        usage_present: 0,
        input_tokens: -1,
        output_tokens: -1,
        total_tokens: -1,
        cached_tokens: -1,
        cache_write_tokens: -1,
        reasoning_tokens: -1,
    };
    // SAFETY: the declared body length matches the live string.
    let status = unsafe {
        sluice_decision_translate_request(
            source.as_ptr(),
            source.len(),
            target.as_ptr(),
            target.len(),
            model.as_ptr(),
            model.len(),
            body.as_ptr(),
            body.len(),
            0,
            &mut out,
        )
    };
    assert_eq!(status, STATUS_OK, "near-limit input is valid");
    assert_eq!(out.status, 200);
    let translated = take(&mut out);
    assert!(translated.len() <= MAX_IO_BYTES);
}
