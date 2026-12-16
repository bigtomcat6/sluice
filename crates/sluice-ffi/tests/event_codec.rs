use std::ptr;

use sluice_ffi::{
    sluice_event_codec_format_v1, sluice_event_decode_frame_v1, sluice_event_decode_next_v1,
    sluice_event_emit_v1, sluice_event_emit_value_v1, sluice_event_encode_one_v1,
    sluice_event_end_output_v1, sluice_event_finish_frame_v1, sluice_event_stream_free_v1,
    sluice_event_stream_new_v1, SluiceEventDecodeOutput, SluiceEventEncodeOutput,
    SluiceEventFrameStatus, SluiceEventStream, EVENT_DECODE_END, EVENT_DECODE_FRAME,
    STATUS_INVALID_ARGUMENT,
};

fn new_stream() -> *mut SluiceEventStream {
    new_stream_for(b"openai-chat", b"anthropic-messages")
}

fn new_stream_for(source: &[u8], target: &[u8]) -> *mut SluiceEventStream {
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
    const HEADER: usize = 32;
    const RECORD: usize = 112;
    const FACTS: usize = 64;
    let mut blob = vec![0u8; HEADER + RECORD + FACTS + text.len()];
    blob[0..4].copy_from_slice(&3u32.to_le_bytes());
    blob[4..8].copy_from_slice(&1u32.to_le_bytes());
    blob[8..12].copy_from_slice(&(text.len() as u32).to_le_bytes());
    blob[20..24].copy_from_slice(&((HEADER + RECORD) as u32).to_le_bytes());
    blob[24..28].copy_from_slice(&(FACTS as u32).to_le_bytes());
    let record = &mut blob[HEADER..HEADER + RECORD];
    record[0] = 3; // Text
    record[4..6].copy_from_slice(&1u16.to_le_bytes()); // text present
    record[8..16].copy_from_slice(&block.to_le_bytes());
    record[72..76].copy_from_slice(&0u32.to_le_bytes());
    record[76..80].copy_from_slice(&(text.len() as u32).to_le_bytes());
    blob[HEADER + RECORD + FACTS..].copy_from_slice(text.as_bytes());
    blob
}

#[test]
fn format_version_is_independent() {
    assert_eq!(sluice_event_codec_format_v1(), 3);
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

#[test]
fn no_usable_content_reports_the_schema_detail_numerically() {
    let stream = new_stream();
    let body = b"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"type\":\"future_tool\"}]},\"finish_reason\":\"tool_calls\"}]}\n\n";
    let mut first = true;
    let error = loop {
        // SAFETY: the handle is live; an empty follow-up chunk drains queued
        // frames.
        let (status, state, out, _) = decode(stream, if first { body } else { &[] }, true);
        first = false;
        assert_eq!(status, 0);
        if out.code != 0 {
            assert_eq!(state, 0, "a typed error still reported a state");
            break out;
        }
        assert_eq!(state, EVENT_DECODE_FRAME as u32);
    };
    assert_eq!(error.code, 3, "unsupported-source code");
    assert_eq!(
        error.detail, 15,
        "the chat tool-type schema path: fixed and numeric, never the input value"
    );
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

fn materialized_envelope(records: &[[u8; 112]]) -> Vec<u8> {
    const HEADER: usize = 32;
    const FACTS: usize = 64;
    let mut blob = vec![0u8; HEADER + records.len() * 112 + FACTS];
    blob[0..4].copy_from_slice(&3u32.to_le_bytes());
    blob[4..8].copy_from_slice(&(records.len() as u32).to_le_bytes());
    blob[20..24].copy_from_slice(&((HEADER + records.len() * 112) as u32).to_le_bytes());
    blob[24..28].copy_from_slice(&(FACTS as u32).to_le_bytes());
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
    const HEADER: usize = 32;
    const RECORD: usize = 112;
    const FACTS: usize = 64;
    let section = b"abcdefghijklmnop";
    let mut blob = vec![0u8; HEADER + RECORD + FACTS + section.len()];
    blob[0..4].copy_from_slice(&3u32.to_le_bytes());
    blob[4..8].copy_from_slice(&1u32.to_le_bytes());
    blob[8..12].copy_from_slice(&(section.len() as u32).to_le_bytes());
    blob[20..24].copy_from_slice(&((HEADER + RECORD) as u32).to_le_bytes());
    blob[24..28].copy_from_slice(&(FACTS as u32).to_le_bytes());
    let record = &mut blob[HEADER..HEADER + RECORD];
    record[0] = 3; // Text
    record[4..6].copy_from_slice(&3u16.to_le_bytes()); // text + signature
    record[72..76].copy_from_slice(&0u32.to_le_bytes());
    record[76..80].copy_from_slice(&(section.len() as u32).to_le_bytes());
    record[80..84].copy_from_slice(&0u32.to_le_bytes());
    record[84..88].copy_from_slice(&(section.len() as u32).to_le_bytes());
    blob[HEADER + RECORD + FACTS..].copy_from_slice(section);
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
    assert!(blob.len() >= 32);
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

fn read_u32(blob: &[u8], at: usize) -> u32 {
    u32::from_le_bytes([blob[at], blob[at + 1], blob[at + 2], blob[at + 3]])
}

fn read_u64(blob: &[u8], at: usize) -> u64 {
    u64::from_le_bytes([
        blob[at],
        blob[at + 1],
        blob[at + 2],
        blob[at + 3],
        blob[at + 4],
        blob[at + 5],
        blob[at + 6],
        blob[at + 7],
    ])
}

fn fact_string(blob: &[u8], facts_len: usize, offset: u32, len: u32) -> String {
    let facts_offset = read_u32(blob, 20) as usize;
    let strings = &blob[facts_offset + facts_len..];
    let start = offset as usize;
    let end = start + len as usize;
    std::str::from_utf8(&strings[start..end])
        .unwrap()
        .to_string()
}

#[test]
fn decoded_envelope_carries_typed_frame_facts() {
    let stream = new_stream();
    let body = concat!(
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}],"usage":{"prompt_tokens":7,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":3}}}"#,
        "\n\n"
    );
    let (status, state, out, blob) = decode(stream, body.as_bytes(), false);
    assert_eq!(status, 0);
    assert_eq!(out.code, 0);
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    assert_eq!(read_u32(&blob, 0), 3, "stream format version");
    let facts_offset = read_u32(&blob, 20) as usize;
    let facts_len = read_u32(&blob, 24) as usize;
    assert_eq!(facts_len, 64);
    let facts = &blob[facts_offset..facts_offset + facts_len];
    assert_eq!(u16::from_le_bytes([facts[0], facts[1]]), 23);
    assert_eq!(facts[2], 1, "JSON payload");
    assert_eq!(facts[3], 1, "declared model");
    assert_eq!(facts[4], 2, "complete usage");
    assert_eq!(facts[5], 7, "input, cached and output counters");
    assert_eq!(read_u64(facts, 8), 0, "implicit answer branch zero");
    assert_eq!(read_u64(facts, 16), 7);
    assert_eq!(read_u64(facts, 24), 3);
    assert_eq!(read_u64(facts, 32), 2);
    assert_eq!(read_u64(facts, 40), 0);
    assert_eq!(read_u32(facts, 56), 0, "no terminal sealed records");
    assert_eq!(
        fact_string(&blob, facts_len, read_u32(facts, 48), read_u32(facts, 52)),
        "wire-a"
    );
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

#[test]
fn chat_done_envelope_carries_its_typed_terminal_facts() {
    let stream = new_stream();
    let start = br#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}"#;
    let mut start_body = start.to_vec();
    start_body.extend_from_slice(b"\n\n");
    let (status, state, out, _) = decode(stream, &start_body, false);
    assert_eq!(status, 0);
    assert_eq!(out.code, 0);
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    let finish = br#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}"#;
    let mut finish_body = finish.to_vec();
    finish_body.extend_from_slice(b"\n\n");
    let (status, state, out, _) = decode(stream, &finish_body, false);
    assert_eq!(status, 0);
    assert_eq!(out.code, 0);
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    let (status, state, out, blob) = decode(stream, b"data: [DONE]\n\n", false);
    assert_eq!(status, 0);
    assert_eq!(out.code, 0);
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    assert_eq!(read_u32(&blob, 4), 0, "Chat DONE has no records");
    let facts_offset = read_u32(&blob, 20) as usize;
    let facts_len = read_u32(&blob, 24) as usize;
    let facts = &blob[facts_offset..facts_offset + facts_len];
    assert_eq!(facts[2], 2, "Chat DONE payload");
    assert_eq!(u16::from_le_bytes([facts[0], facts[1]]), 17);
    assert_eq!(facts[3], 0, "no model declaration");
    assert_eq!(facts[4], 0, "no usage channel");
    assert_eq!(facts[5], 0);
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

#[test]
fn terminal_reasoning_records_keep_order_id_index_and_origin() {
    let stream = new_stream_for(b"openai-responses", b"openai-chat");
    let created = concat!(
        "event: response.created\n",
        r#"data: {"type":"response.created","response":{"id":"r1","object":"response","model":"wire-r","status":"in_progress","output":[]}}"#,
        "\n\n"
    );
    let (status, state, out, _) = decode(stream, created.as_bytes(), false);
    assert_eq!(status, 0);
    assert_eq!(out.code, 0);
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    let body = concat!(
        "event: response.completed\n",
        r#"data: {"type":"response.completed","response":{"id":"r1","status":"completed","model":"wire-r","output":[{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"hi","annotations":[]}]},{"type":"reasoning","id":"rs_1","encrypted_content":"sealed-1","summary":[]},{"type":"reasoning","id":"rs_2","encrypted_content":"sealed-2","summary":[]}]}}"#,
        "\n\n"
    );
    let (status, state, out, blob) = decode(stream, body.as_bytes(), false);
    assert_eq!(status, 0);
    assert_eq!(out.code, 0);
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    let facts_offset = read_u32(&blob, 20) as usize;
    let facts_len = read_u32(&blob, 24) as usize;
    let facts = &blob[facts_offset..facts_offset + facts_len];
    assert_eq!(read_u32(facts, 56), 2);
    for (position, (id, encrypted, index)) in
        [("rs_1", "sealed-1", 1u64), ("rs_2", "sealed-2", 2u64)]
            .into_iter()
            .enumerate()
    {
        let terminal = &facts[64 + position * 32..64 + (position + 1) * 32];
        assert_eq!(read_u64(terminal, 16), index);
        assert_eq!(terminal[24], 2, "Responses origin");
        assert_eq!(
            fact_string(
                &blob,
                facts_len,
                read_u32(terminal, 0),
                read_u32(terminal, 4)
            ),
            id
        );
        assert_eq!(
            fact_string(
                &blob,
                facts_len,
                read_u32(terminal, 8),
                read_u32(terminal, 12)
            ),
            encrypted
        );
    }
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

// ---------------------------------------------------------------------------
// Session emission: live refs, split/drop, structural repeats and finite edits
// ---------------------------------------------------------------------------

fn decode_session(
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
        sluice_event_decode_frame_v1(stream, chunk.as_ptr(), chunk.len(), eof as u32, &mut out)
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

fn edit_envelope(selected: &[(u16, &str)]) -> Vec<u8> {
    const HEADER: usize = 48;
    let mut blob = vec![0u8; HEADER];
    blob[0..4].copy_from_slice(&3u32.to_le_bytes());
    let mut strings = Vec::new();
    let mut presence = 0u16;
    for (bit, value) in selected {
        presence |= *bit;
        let slot = match bit {
            1 => 8,
            2 => 16,
            4 => 24,
            8 => 32,
            16 => 40,
            _ => panic!("not a value presence bit: {bit}"),
        };
        blob[slot..slot + 4].copy_from_slice(&(strings.len() as u32).to_le_bytes());
        blob[slot + 4..slot + 8].copy_from_slice(&(value.len() as u32).to_le_bytes());
        strings.extend_from_slice(value.as_bytes());
    }
    blob[4..6].copy_from_slice(&presence.to_le_bytes());
    blob.extend_from_slice(&strings);
    blob
}

fn emit(
    stream: *mut SluiceEventStream,
    reference: u64,
    mask: u32,
    edits: Option<&[u8]>,
) -> (u32, SluiceEventEncodeOutput, Vec<u8>) {
    let mut out = SluiceEventEncodeOutput {
        data: ptr::null_mut(),
        len: 0,
        flags: 0,
        code: 0,
        detail: 0,
        reserved: 0,
    };
    let (pointer, len) = edits.map_or((ptr::null(), 0), |blob| (blob.as_ptr(), blob.len()));
    // SAFETY: live handle, readable edits (or null with zero length), writable
    // output.
    let status = unsafe { sluice_event_emit_v1(stream, reference, mask, pointer, len, &mut out) };
    let frames = if out.data.is_null() || out.len == 0 {
        Vec::new()
    } else {
        // SAFETY: exact view from the export; copied immediately.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    (status, out, frames)
}

fn emit_value(
    stream: *mut SluiceEventStream,
    records: &[u8],
) -> (u32, SluiceEventEncodeOutput, Vec<u8>) {
    let mut out = SluiceEventEncodeOutput {
        data: ptr::null_mut(),
        len: 0,
        flags: 0,
        code: 0,
        detail: 0,
        reserved: 0,
    };
    // SAFETY: live handle, readable envelope, writable output.
    let status =
        unsafe { sluice_event_emit_value_v1(stream, records.as_ptr(), records.len(), &mut out) };
    let frames = if out.data.is_null() || out.len == 0 {
        Vec::new()
    } else {
        // SAFETY: exact view from the export; copied immediately.
        unsafe { std::slice::from_raw_parts(out.data, out.len).to_vec() }
    };
    (status, out, frames)
}

fn finish_frame(stream: *mut SluiceEventStream) -> (u32, u32, u32) {
    let mut out = SluiceEventFrameStatus {
        code: 0,
        detail: 0,
        reserved: 0,
    };
    // SAFETY: live handle and writable output.
    let status = unsafe { sluice_event_finish_frame_v1(stream, &mut out) };
    (status, out.code, out.detail)
}

fn session_record(blob: &[u8], position: u32) -> (u8, u64) {
    let base = 32 + position as usize * 112;
    (blob[base], read_u64(blob, base + 16))
}

fn session_chat_body() -> Vec<u8> {
    let mut body = [
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"he"},"finish_reason":null}]}"#,
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"content":"llo"},"finish_reason":null}]}"#,
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}"#,
        "data: [DONE]",
    ]
    .join("\n\n")
    .into_bytes();
    body.extend_from_slice(b"\n\n");
    body
}

fn session_tool_body() -> Vec<u8> {
    let mut body = [
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}]}"#,
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}"#,
        "data: [DONE]",
    ]
    .join("\n\n")
    .into_bytes();
    body.extend_from_slice(b"\n\n");
    body
}

#[test]
fn session_split_and_drop_keep_live_refs_bounded() {
    let body = session_chat_body();
    let stream = new_stream_for(b"openai-chat", b"anthropic-messages");
    let mut step = decode_session(stream, &body, true);
    let mut output = Vec::new();
    let mut frame_no = 0;
    loop {
        let (status, state, out, blob) = step;
        assert_eq!(status, 0);
        assert_eq!(out.code, 0);
        if state == EVENT_DECODE_END as u32 {
            break;
        }
        assert_eq!(state, EVENT_DECODE_FRAME as u32, "state {state}");
        frame_no += 1;
        let count = read_u32(&blob, 4);
        for position in 0..count {
            let (tag, index) = session_record(&blob, position);
            if frame_no == 1 && tag == 3 {
                // One source text record becomes two target deltas. The ref is
                // not consumed between calls.
                for piece in ["HE", "Y"] {
                    let edits = edit_envelope(&[(1, piece)]);
                    let (status, encoded, frames) = emit(stream, index, 1, Some(&edits));
                    assert_eq!(status, 0);
                    assert_eq!(encoded.code, 0);
                    assert_eq!(encoded.flags & 2, 0, "terminal escaped a split emit");
                    output.extend(frames);
                }
            } else if frame_no == 2 && tag == 3 {
                // Drop this delta by never emitting its live ref.
            } else {
                let (status, encoded, frames) = emit(stream, index, 0, None);
                assert_eq!(status, 0);
                assert_eq!(encoded.code, 0);
                assert_eq!(encoded.flags & 2, 0, "terminal escaped an emit");
                output.extend(frames);
            }
        }
        let (status, code, detail) = finish_frame(stream);
        assert_eq!((status, code, detail), (0, 0, 0));
        step = decode_session(stream, &[], true);
    }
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
    assert_ne!(end.flags & 2, 0, "end_output did not report the terminal");
    output.extend_from_slice(if end.data.is_null() || end.len == 0 {
        &[]
    } else {
        // SAFETY: exact view from the export; copied before free.
        unsafe { std::slice::from_raw_parts(end.data, end.len) }
    });
    let text = String::from_utf8_lossy(&output).into_owned();
    assert!(text.contains("\"text\":\"HE\""), "{text}");
    assert!(text.contains("\"text\":\"Y\""), "{text}");
    assert!(!text.contains("llo"), "the dropped ref was emitted: {text}");
    assert_eq!(
        text.matches("event: content_block_delta").count(),
        2,
        "{text}"
    );
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

#[test]
fn session_repeated_structural_refs_and_stale_refs_fail_typed() {
    let tool_body = session_tool_body();
    let stream = new_stream_for(b"openai-chat", b"openai-responses");
    let (status, state, out, blob) = decode_session(stream, &tool_body, false);
    assert_eq!((status, out.code), (0, 0));
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    let mut found = None;
    for position in 0..read_u32(&blob, 4) {
        let (tag, index) = session_record(&blob, position);
        if tag == 7 {
            found = Some(index);
        }
    }
    let index = found.expect("the tool start record");
    let (status, first, _) = emit(stream, index, 0, None);
    assert_eq!((status, first.code), (0, 0));
    let (status, repeat, frames) = emit(stream, index, 0, None);
    assert_eq!(status, 0);
    assert_eq!(repeat.code, 5, "a structural repeat is an order failure");
    assert_eq!(repeat.detail, 13, "the repeat names the live reference");
    assert!(frames.is_empty(), "the rejected repeat emitted bytes");
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };

    // A released reference is stale, and a second frame may not overtake the
    // live one. Each case uses a fresh handle because a typed rejection is
    // sticky.
    let stream = new_stream_for(b"openai-chat", b"anthropic-messages");
    let body = session_chat_body();
    let (_, state, _, blob) = decode_session(stream, &body, false);
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    let stale = session_record(&blob, 0).1;
    assert_eq!(finish_frame(stream), (0, 0, 0));
    let (status, error, frames) = emit(stream, stale, 0, None);
    assert_eq!(status, 0);
    assert_eq!((error.code, error.detail), (5, 13));
    assert!(frames.is_empty());
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };

    let stream = new_stream_for(b"openai-chat", b"anthropic-messages");
    let body = session_chat_body();
    let (_, state, _, _) = decode_session(stream, &body, false);
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    let (status, state, out, _) = decode_session(stream, &[], false);
    assert_eq!(status, 0);
    assert_eq!(state, 0);
    assert_eq!((out.code, out.detail), (5, 13));
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

#[test]
fn session_invalid_edits_are_typed_before_emitting() {
    let body = session_chat_body();
    let cases: [(&str, u32, Option<Vec<u8>>); 4] = [
        ("unknown mask bit", 1 << 15, None),
        ("set bit without its value", 1, None),
        ("value without its bit", 0, Some(edit_envelope(&[(1, "x")]))),
        (
            "field does not belong to the record",
            8,
            Some(edit_envelope(&[(8, "call_x")])),
        ),
    ];
    for (name, mask, edits) in cases {
        let stream = new_stream_for(b"openai-chat", b"anthropic-messages");
        let (_, state, _, blob) = decode_session(stream, &body, false);
        assert_eq!(state, EVENT_DECODE_FRAME as u32);
        let mut text = None;
        for position in 0..read_u32(&blob, 4) {
            let (tag, index) = session_record(&blob, position);
            if tag == 3 {
                text = Some(index);
            }
        }
        let text = text.expect("a text record");
        let (status, error, frames) = emit(stream, text, mask, edits.as_deref());
        assert_eq!(status, 0, "{name}");
        assert_eq!((error.code, error.detail), (6, 14), "{name}");
        assert!(frames.is_empty(), "{name}: an invalid edit emitted bytes");
        // SAFETY: one matching free.
        unsafe { sluice_event_stream_free_v1(stream) };
    }
}

#[test]
fn session_emit_value_requires_a_finished_frame_and_precedes_the_terminal() {
    let body = session_chat_body();
    let mut usage = [0u8; 112];
    usage[0] = 10; // Usage
    usage[4..6].copy_from_slice(&32u16.to_le_bytes()); // input present
    usage[32..40].copy_from_slice(&4u64.to_le_bytes());
    let envelope = materialized_envelope(&[usage]);

    let stream = new_stream_for(b"openai-chat", b"openai-chat");
    let (_, state, _, _) = decode_session(stream, &body, true);
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    let (status, error, frames) = emit_value(stream, &envelope);
    assert_eq!(status, 0);
    assert_eq!((error.code, error.detail), (5, 13));
    assert!(frames.is_empty());
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };

    // Emit the ordinary frames, then put the detached value immediately before
    // the terminal so its ordering is observable.
    let stream = new_stream_for(b"openai-chat", b"openai-chat");
    let mut output = Vec::new();
    let mut step = decode_session(stream, &body, true);
    loop {
        let (status, state, out, blob) = step;
        assert_eq!(status, 0);
        assert_eq!(out.code, 0);
        if state == EVENT_DECODE_END as u32 {
            break;
        }
        assert_eq!(state, EVENT_DECODE_FRAME as u32);
        for position in 0..read_u32(&blob, 4) {
            let (_, index) = session_record(&blob, position);
            let (status, encoded, frames) = emit(stream, index, 0, None);
            assert_eq!(status, 0);
            assert_eq!(encoded.code, 0);
            output.extend(frames);
        }
        assert_eq!(finish_frame(stream), (0, 0, 0));
        step = decode_session(stream, &[], true);
    }
    let (status, detached, frames) = emit_value(stream, &envelope);
    assert_eq!(status, 0);
    assert_eq!(detached.code, 0);
    assert_eq!(detached.flags & 2, 0, "a detached tail is never terminal");
    output.extend(frames);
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
    if !end.data.is_null() && end.len != 0 {
        // SAFETY: exact view from the export; copied before free.
        output.extend_from_slice(unsafe { std::slice::from_raw_parts(end.data, end.len) });
    }
    let text = String::from_utf8_lossy(&output).into_owned();
    let usage = text.find("\"usage\"").expect("detached usage tail");
    let done = text.find("[DONE]").expect("terminal");
    assert!(
        usage < done,
        "the detached tail overtook the terminal: {text}"
    );
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}

#[test]
fn decoded_v3_facts_carry_message_phase_and_input_transformations() {
    let stream = new_stream_for(b"openai-responses", b"openai-responses");
    let created = concat!(
        "event: response.created\n",
        r#"data: {"type":"response.created","response":{"id":"r1","object":"response","model":"wire-r","status":"in_progress","output":[]}}"#,
        "\n\n"
    );
    let (status, state, out, _) = decode(stream, created.as_bytes(), false);
    assert_eq!((status, out.code), (0, 0));
    assert_eq!(state, EVENT_DECODE_FRAME as u32);

    let added = concat!(
        "event: response.output_item.added\n",
        r#"data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","status":"in_progress","role":"assistant","phase":null,"content":[]}}"#,
        "\n\n"
    );
    let (status, state, out, blob) = decode(stream, added.as_bytes(), false);
    assert_eq!((status, out.code), (0, 0));
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    let facts_offset = read_u32(&blob, 20) as usize;
    let facts_len = read_u32(&blob, 24) as usize;
    let facts = &blob[facts_offset..facts_offset + facts_len];
    assert_eq!(facts_len, 64 + 32, "one phase fact");
    assert_eq!(u16::from_le_bytes([facts[6], facts[7]]), 1, "phase count");
    assert_eq!(read_u32(facts, 60), 0, "no transformations yet");
    let phase = &facts[64..96];
    assert_eq!(phase[24], 1, "explicit null phase");
    assert_eq!(phase[25], 1, "the phase applies before a record");

    let completed = concat!(
        "event: response.completed\n",
        r#"data: {"type":"response.completed","response":{"id":"r1","status":"completed","model":"wire-r","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"hi","annotations":[]}]}],"input_transformations":[{"reason":"organization_mismatch","id":"private"},{"reason":"not_a_known_reason","id":"private"},{"reason":"turn_boundary","id":"private"}]}}"#,
        "\n\n"
    );
    let (status, state, out, blob) = decode(stream, completed.as_bytes(), false);
    assert_eq!((status, out.code), (0, 0));
    assert_eq!(state, EVENT_DECODE_FRAME as u32);
    let facts_offset = read_u32(&blob, 20) as usize;
    let facts_len = read_u32(&blob, 24) as usize;
    let facts = &blob[facts_offset..facts_offset + facts_len];
    assert_eq!(read_u32(facts, 60), 3, "three finite reasons");
    assert_eq!(
        &facts[facts_len - 3..],
        &[1, 6, 5],
        "known, unknown and known reason tags stay in order"
    );
    // SAFETY: one matching free.
    unsafe { sluice_event_stream_free_v1(stream) };
}
