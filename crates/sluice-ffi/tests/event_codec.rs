use std::ptr;

use sluice_ffi::{
    sluice_event_codec_format_v1, sluice_event_decode_next_v1, sluice_event_encode_one_v1,
    sluice_event_end_output_v1, sluice_event_stream_free_v1, sluice_event_stream_new_v1,
    SluiceEventDecodeOutput, SluiceEventEncodeOutput, SluiceEventStream, EVENT_DECODE_END,
    EVENT_DECODE_FRAME, STATUS_INVALID_ARGUMENT,
};

fn new_stream() -> *mut SluiceEventStream {
    let source = b"openai-chat";
    let target = b"anthropic-messages";
    let model = b"wire";
    let response = b"resp";
    let mut stream = ptr::null_mut();
    // SAFETY: all pointers are live and the output is writable.
    let status = unsafe {
        sluice_event_stream_new_v1(
            source.as_ptr(),
            source.len(),
            target.as_ptr(),
            target.len(),
            model.as_ptr(),
            model.len(),
            response.as_ptr(),
            response.len(),
            &mut stream,
        )
    };
    assert_eq!(status, 0);
    assert!(!stream.is_null());
    stream
}

fn decode(
    stream: *mut SluiceEventStream,
    chunk: &[u8],
    eof: bool,
) -> (u32, u32, SluiceEventDecodeOutput, Vec<u8>) {
    let mut out = SluiceEventDecodeOutput {
        data: ptr::null_mut(),
        len: 0,
        frame_index: 0,
        consumed: 0,
        state: 0,
        reserved: 0,
        code: 0,
        detail: 0,
        flags: 0,
    };
    // SAFETY: the handle is live, the chunk is readable for this call, and the
    // output struct is writable.
    let status = unsafe {
        sluice_event_decode_next_v1(stream, chunk.as_ptr(), chunk.len(), eof as u32, &mut out)
    };
    let blob = if out.data.is_null() || out.len == 0 {
        Vec::new()
    } else {
        // SAFETY: the export wrote this exact view; copy before the next call.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    let state = out.state as u32;
    (status, state, out, blob)
}

fn encode(stream: *mut SluiceEventStream, index: u64) -> (u32, SluiceEventEncodeOutput, Vec<u8>) {
    let mut out = SluiceEventEncodeOutput {
        data: ptr::null_mut(),
        len: 0,
        flags: 0,
        code: 0,
        detail: 0,
        reserved: 0,
    };
    // SAFETY: the handle is live and the output is writable; no materialized
    // record is supplied.
    let status = unsafe { sluice_event_encode_one_v1(stream, index, ptr::null(), 0, &mut out) };
    let blob = if out.data.is_null() || out.len == 0 {
        Vec::new()
    } else {
        // SAFETY: the export wrote this exact view; copy before the next call.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    (status, out, blob)
}

fn text_envelope(block: u64, text: &str) -> Vec<u8> {
    const HEADER: usize = 24;
    const RECORD: usize = 112;
    let mut blob = vec![0u8; HEADER + RECORD + text.len()];
    blob[0..4].copy_from_slice(&1u32.to_le_bytes());
    blob[4..8].copy_from_slice(&1u32.to_le_bytes());
    blob[8..12].copy_from_slice(&(text.len() as u32).to_le_bytes());
    let record = &mut blob[HEADER..HEADER + RECORD];
    record[0] = 3; // Text
    record[4..6].copy_from_slice(&1u16.to_le_bytes()); // text present
    record[8..16].copy_from_slice(&block.to_le_bytes());
    record[72..76].copy_from_slice(&0u32.to_le_bytes());
    record[76..80].copy_from_slice(&(text.len() as u32).to_le_bytes());
    blob[HEADER + RECORD..].copy_from_slice(text.as_bytes());
    blob
}

#[test]
fn format_version_is_independent() {
    assert_eq!(sluice_event_codec_format_v1(), 1);
}

#[test]
fn chat_to_messages_uses_retained_and_materialized_records() {
    let stream = new_stream();
    let mut body = [
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"he"},"finish_reason":null}]}"#,
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"content":"llo"},"finish_reason":null}]}"#,
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}"#,
        "data: [DONE]",
    ]
    .join("\n\n")
    .into_bytes();
    body.extend_from_slice(b"\n\n");

    let mut output = Vec::new();
    let mut index = 0u64;
    let mut first = true;
    loop {
        let chunk: &[u8] = if first { &body } else { &[] };
        first = false;
        let (status, state, out, blob) = decode(stream, chunk, true);
        assert_eq!(status, 0);
        assert_eq!(out.code, 0);
        if state == EVENT_DECODE_END as u32 {
            break;
        }
        assert_eq!(state, EVENT_DECODE_FRAME as u32, "state {state}");
        assert!(!blob.is_empty());
        let count = u32::from_le_bytes([blob[4], blob[5], blob[6], blob[7]]) as u64;
        for offset in 0..count {
            let record = index + offset;
            let (status, encoded, frames) = if record == 3 {
                let envelope = text_envelope(0, "ZZ");
                let mut out = SluiceEventEncodeOutput {
                    data: ptr::null_mut(),
                    len: 0,
                    flags: 0,
                    code: 0,
                    detail: 0,
                    reserved: 0,
                };
                // SAFETY: live handle, live envelope, writable output.
                let status = unsafe {
                    sluice_event_encode_one_v1(
                        stream,
                        record,
                        envelope.as_ptr(),
                        envelope.len(),
                        &mut out,
                    )
                };
                let body = if out.data.is_null() || out.len == 0 {
                    Vec::new()
                } else {
                    // SAFETY: exact view from the export; copied immediately.
                    unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
                };
                (status, out, body)
            } else {
                encode(stream, record)
            };
            assert_eq!(status, 0);
            assert_eq!(encoded.code, 0);
            assert_eq!(encoded.flags & 2, 0, "terminal escaped before end_output");
            output.extend_from_slice(&frames);
        }
        index += count;
    }
    assert_eq!(index, 6, "Chat record count");
    let text = String::from_utf8_lossy(&output).into_owned();
    assert!(text.contains("ZZ"), "{text}");
    assert!(!text.contains("\"llo\""), "{text}");

    let mut end = SluiceEventEncodeOutput {
        data: ptr::null_mut(),
        len: 0,
        flags: 0,
        code: 0,
        detail: 0,
        reserved: 0,
    };
    // SAFETY: live handle and writable output.
    let status = unsafe { sluice_event_end_output_v1(stream, &mut end) };
    assert_eq!(status, 0);
    assert_eq!(end.code, 0);
    assert_ne!(end.flags & 2, 0);
    let tail = if end.data.is_null() || end.len == 0 {
        Vec::new()
    } else {
        // SAFETY: exact view from the export; copied before free.
        unsafe { std::slice::from_raw_parts(end.data, end.len).to_vec() }
    };
    assert!(String::from_utf8_lossy(&tail).contains("message_stop"));
    // SAFETY: the handle came from the matching new call and is freed once.
    unsafe { sluice_event_stream_free_v1(stream) };
}

#[test]
fn malformed_input_is_typed() {
    let stream = new_stream();
    let (status, state, out, _) = decode(stream, b"data: {not json}\n\n", false);
    assert_eq!(status, 0);
    assert_eq!(state, 0);
    assert_eq!(out.code, 1, "malformed code");
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

#[test]
fn recognized_upstream_error_is_a_fixed_typed_code() {
    let stream = new_stream();
    let body = concat!(
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}"#,
        "\n\ndata: {\"error\":{\"message\":\"synthetic\",\"type\":\"api_error\"}}\n\n"
    );
    let mut first = true;
    let error = loop {
        // SAFETY: the handle is live; an empty follow-up chunk drains the
        // already queued frames.
        let (status, state, out, _) =
            decode(stream, if first { body.as_bytes() } else { &[] }, true);
        first = false;
        assert_eq!(status, 0);
        if out.code != 0 {
            assert_eq!(state, 0, "a typed error still reported a state");
            break out;
        }
        assert_eq!(state, EVENT_DECODE_FRAME as u32);
    };
    assert_eq!(error.code, 9, "upstream-failed code");
    assert_eq!(error.detail, 10, "upstream error-member shape");
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

fn materialized_envelope(records: &[[u8; 112]]) -> Vec<u8> {
    const HEADER: usize = 24;
    let mut blob = vec![0u8; HEADER + records.len() * 112];
    blob[0..4].copy_from_slice(&1u32.to_le_bytes());
    blob[4..8].copy_from_slice(&(records.len() as u32).to_le_bytes());
    for (position, record) in records.iter().enumerate() {
        let base = HEADER + position * 112;
        blob[base..base + 112].copy_from_slice(record);
    }
    blob
}

fn encode_materialized(
    stream: *mut SluiceEventStream,
    index: u64,
    envelope: &[u8],
) -> (u32, SluiceEventEncodeOutput) {
    let mut out = SluiceEventEncodeOutput {
        data: ptr::null_mut(),
        len: 0,
        flags: 0,
        code: 0,
        detail: 0,
        reserved: 0,
    };
    // SAFETY: the handle is live, the envelope is readable for this call, and
    // the output struct is writable.
    let status = unsafe {
        sluice_event_encode_one_v1(stream, index, envelope.as_ptr(), envelope.len(), &mut out)
    };
    (status, out)
}

#[test]
fn materialized_record_count_must_be_exactly_one_before_parsing() {
    let stream = new_stream();
    let mut first = [0u8; 112]; // Start
    first[0] = 1;
    let mut second = [0u8; 112];
    second[0] = 0xff; // malformed tag that must never be inspected
    let envelope = materialized_envelope(&[first, second]);
    let (status, out) = encode_materialized(stream, 0, &envelope);
    assert_eq!(
        status, STATUS_INVALID_ARGUMENT,
        "a multi-record envelope is an invalid argument, not a parsed record error"
    );
    assert_eq!(out.code, 0);
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

#[test]
fn overlapping_materialized_strings_are_bounded_by_the_string_section() {
    let stream = new_stream();
    const HEADER: usize = 24;
    const RECORD: usize = 112;
    let section = b"abcdefghijklmnop";
    let mut blob = vec![0u8; HEADER + RECORD + section.len()];
    blob[0..4].copy_from_slice(&1u32.to_le_bytes());
    blob[4..8].copy_from_slice(&1u32.to_le_bytes());
    blob[8..12].copy_from_slice(&(section.len() as u32).to_le_bytes());
    let record = &mut blob[HEADER..HEADER + RECORD];
    record[0] = 3; // Text
    record[4..6].copy_from_slice(&3u16.to_le_bytes()); // text + signature
    record[72..76].copy_from_slice(&0u32.to_le_bytes());
    record[76..80].copy_from_slice(&(section.len() as u32).to_le_bytes());
    record[80..84].copy_from_slice(&0u32.to_le_bytes());
    record[84..88].copy_from_slice(&(section.len() as u32).to_le_bytes());
    blob[HEADER + RECORD..].copy_from_slice(section);
    let (status, out) = encode_materialized(stream, 0, &blob);
    assert_eq!(status, 0);
    assert_eq!(
        out.code, 1,
        "overlapping ranges would copy more bytes than the envelope holds"
    );
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

#[test]
fn empty_observed_model_is_encoded_at_the_string_origin() {
    let stream = new_stream();
    let body = concat!(
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}"#,
        "\n\n"
    );
    let (status, state, out, blob) = decode(stream, body.as_bytes(), false);
    assert_eq!(status, 0);
    assert_eq!(out.code, 0);
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    assert!(blob.len() >= 24);
    let model_offset = u32::from_le_bytes([blob[12], blob[13], blob[14], blob[15]]);
    let model_len = u32::from_le_bytes([blob[16], blob[17], blob[18], blob[19]]);
    assert_eq!(model_offset, 0, "an empty model has no string offset");
    assert_eq!(model_len, 0, "an empty model has no string length");
    assert!(
        u32::from_le_bytes([blob[8], blob[9], blob[10], blob[11]]) >= 2,
        "the text string is still present"
    );
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}
