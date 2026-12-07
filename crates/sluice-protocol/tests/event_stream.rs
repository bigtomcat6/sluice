// SPDX-License-Identifier: Apache-2.0
use sluice_protocol::cross_events::{
    DecodeOutcome, DecodedFrame, EncodeStep, EventCodecError, EventCodecIssue, EventRecord,
    EventStream, IndexedRecord, EVENT_DETAIL_ERROR_EVENT, EVENT_DETAIL_EVENT, EVENT_DETAIL_FRAMING,
    EVENT_DETAIL_UPSTREAM_ERROR, EVENT_DETAIL_UPSTREAM_FAILED, EVENT_STREAM_MAX_STEP_BYTES,
};
use sluice_protocol::Protocol;

fn chat_stream() -> Vec<u8> {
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

fn messages_stream() -> Vec<u8> {
    let mut body = [
        "event: message_start",
        r#"data: {"type":"message_start","message":{"id":"m1","model":"wire-b","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}"#,
        "event: content_block_start",
        r#"data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}"#,
        "event: content_block_delta",
        r#"data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}"#,
        "event: content_block_stop",
        r#"data: {"type":"content_block_stop","index":0}"#,
        "event: message_delta",
        r#"data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}"#,
        "event: message_stop",
        r#"data: {"type":"message_stop"}"#,
    ]
    .join("\n\n")
    .into_bytes();
    body.extend_from_slice(b"\n\n");
    body
}

fn decode_all(stream: &mut EventStream, body: &[u8], split: usize) -> Vec<DecodedFrame> {
    let mut frames = Vec::new();
    let mut offset = 0usize;
    let mut eof = body.is_empty();
    loop {
        let end = if eof {
            body.len()
        } else {
            (offset + split).min(body.len())
        };
        let chunk = &body[offset..end];
        if end == body.len() {
            eof = true;
        }
        let step = stream.decode_next(chunk, eof).expect("decode");
        offset += step.consumed;
        assert!(offset <= body.len(), "consumed past the body");
        match step.outcome {
            DecodeOutcome::Frame(frame) => frames.push(frame),
            DecodeOutcome::NeedInput => {}
            DecodeOutcome::End => {
                assert_eq!(offset, body.len(), "ended before consuming the body");
                return frames;
            }
        }
    }
}

// decode_until_error feeds the whole body once, then drains queued frames until
// the decoder reports its first typed failure.
fn decode_until_error(
    stream: &mut EventStream,
    body: &[u8],
) -> (Vec<DecodedFrame>, EventCodecError) {
    let mut frames = Vec::new();
    let mut first = true;
    loop {
        let result = stream.decode_next(if first { body } else { &[] }, true);
        first = false;
        match result {
            Ok(step) => match step.outcome {
                DecodeOutcome::Frame(frame) => frames.push(frame),
                DecodeOutcome::NeedInput => panic!("decoder asked for input after EOF"),
                DecodeOutcome::End => panic!("decoder ended without the upstream error"),
            },
            Err(error) => return (frames, error),
        }
    }
}

fn decode_first_error(stream: &mut EventStream, body: &[u8]) -> EventCodecError {
    decode_until_error(stream, body).1
}

fn encode_record(
    stream: &mut EventStream,
    indexed: &IndexedRecord,
    materialized: Option<EventRecord>,
) -> EncodeStep {
    let encoded = stream
        .encode_one(indexed.index, materialized)
        .expect("encode");
    assert!(!encoded.terminal, "terminal escaped before end_output");
    encoded
}

fn encode_frame(
    stream: &mut EventStream,
    frame: &DecodedFrame,
    rewrites: &[(u64, EventRecord)],
) -> EncodeStep {
    let mut step = EncodeStep::default();
    for indexed in &frame.records {
        let materialized = rewrites
            .iter()
            .find(|(index, _)| *index == indexed.index)
            .map(|(_, record)| record.clone());
        let encoded = encode_record(stream, indexed, materialized);
        step.frames.extend(encoded.frames);
        step.semantic |= encoded.semantic;
    }
    step
}

#[test]
fn chat_to_messages_rewrites_one_record_and_keeps_terminal_for_end_output() {
    let body = chat_stream();
    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let frames = decode_all(&mut stream, &body, 7);
    assert_eq!(
        frames.iter().map(|f| f.records.len()).sum::<usize>(),
        6,
        "start, block start, two text records, block end and finish"
    );
    assert_eq!(frames[0].observed_model.as_deref(), Some("wire-a"));

    let mut output = EncodeStep::default();
    let mut rewrites = Vec::new();
    for frame in &frames {
        for indexed in &frame.records {
            if let EventRecord::Text { text, block, .. } = &indexed.record {
                if text == "llo" && rewrites.is_empty() {
                    rewrites.push((
                        indexed.index,
                        EventRecord::Text {
                            block: *block,
                            text: "LLO".to_string(),
                            signature: None,
                        },
                    ));
                }
            }
        }
        let step = encode_frame(&mut stream, frame, &rewrites);
        output.frames.extend(step.frames);
        output.semantic |= step.semantic;
        assert!(output.frames.iter().all(|frame| {
            !frame
                .windows(b"message_stop".len())
                .any(|window| window == b"message_stop")
        }));
    }
    assert_eq!(rewrites.len(), 1, "the rewrite did not happen");
    assert!(!output.terminal);
    let text = String::from_utf8_lossy(&output.frames.concat()).into_owned();
    assert!(text.contains("LLO"), "rewritten text missing: {text}");
    assert!(!text.contains("\"llo\""), "retained copy was used: {text}");

    let end = stream.end_output().expect("end output");
    assert!(end.terminal);
    let tail = String::from_utf8_lossy(&end.frames.concat()).into_owned();
    assert!(tail.contains("message_stop"), "{tail}");
    assert!(tail.contains("end_turn"), "{tail}");
}

#[test]
fn messages_to_chat_continues_across_every_split_and_observes_the_model() {
    let body = messages_stream();
    let mut whole = EventStream::new(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        "client-model",
        "resp",
    );
    let whole_frames = decode_all(&mut whole, &body, body.len());
    let mut split = EventStream::new(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        "client-model",
        "resp",
    );
    let split_frames = decode_all(&mut split, &body, 1);
    assert_eq!(whole_frames.len(), split_frames.len());
    assert_eq!(
        whole_frames
            .iter()
            .flat_map(|frame| frame.records.iter().map(|r| r.record.clone()))
            .collect::<Vec<_>>(),
        split_frames
            .iter()
            .flat_map(|frame| frame.records.iter().map(|r| r.record.clone()))
            .collect::<Vec<_>>()
    );
    assert_eq!(
        split_frames
            .iter()
            .find_map(|frame| frame.observed_model.clone())
            .as_deref(),
        Some("wire-b")
    );

    let mut output = Vec::new();
    for frame in &split_frames {
        output.extend(encode_frame(&mut split, frame, &[]).frames);
    }
    let before = String::from_utf8_lossy(&output.concat()).into_owned();
    assert!(before.contains("\"content\":\"hi\""), "{before}");
    assert!(!before.contains("[DONE]"), "{before}");
    let end = split.end_output().expect("end output");
    assert!(end.terminal);
    assert!(end
        .frames
        .concat()
        .windows(b"[DONE]".len())
        .any(|window| window == b"[DONE]"));
}

#[test]
fn malformed_truncated_order_and_state_are_typed() {
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let malformed = stream
        .decode_next(b"data: {not json}\n\n", false)
        .unwrap_err();
    assert_eq!(malformed.issue, EventCodecIssue::Malformed);

    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let truncated = stream
        .decode_next(br#"data: {"choices":[]}"#, true)
        .unwrap_err();
    assert_eq!(truncated.issue, EventCodecIssue::Truncated);

    let body = chat_stream();
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let step = stream.decode_next(&body[..body.len() / 2], false).unwrap();
    assert!(step.consumed > 0);
    let early = stream.end_output().unwrap_err();
    assert_eq!(early.issue, EventCodecIssue::State);

    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let frames = decode_all(&mut stream, &body, body.len());
    let first = frames[0].records[0].index;
    let error = stream.encode_one(first + 1, None).unwrap_err();
    assert_eq!(error.issue, EventCodecIssue::Order);
}

#[test]
fn chat_tool_arguments_stream_into_messages_input_json_deltas() {
    let mut body = [
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":"{\"pa"}}]}}]}"#,
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"x\"}"}}]}}]}"#,
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}"#,
        "data: [DONE]",
    ]
    .join("\n\n")
    .into_bytes();
    body.extend_from_slice(b"\n\n");
    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let frames = decode_all(&mut stream, &body, 3);
    let mut output = Vec::new();
    for frame in &frames {
        output.extend(encode_frame(&mut stream, frame, &[]).frames);
    }
    let text = String::from_utf8_lossy(&output.concat()).into_owned();
    assert!(text.contains("\"type\":\"tool_use\""), "{text}");
    assert!(text.contains("input_json_delta"), "{text}");
    assert!(text.contains("{\\\"pa"), "{text}");
    assert!(text.contains("th\\\":\\\"x\\\"}"), "{text}");
    let end = stream.end_output().expect("end output");
    assert!(end.terminal);
    assert!(String::from_utf8_lossy(&end.frames.concat()).contains("tool_use"));
}

#[test]
fn teardown_mid_stream_drops_retained_state() {
    let body = chat_stream();
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let _ = decode_all(&mut stream, &body, 11);
    drop(stream);
}

#[test]
fn truncated_tail_keeps_the_ordered_valid_prefix() {
    let mut body =
        b"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n".to_vec();
    body.extend_from_slice(b"data: ");
    body.extend(std::iter::repeat_n(b'a', 300 * 1024));
    body.push(b'\n');
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let step = stream.decode_next(&body, false).expect("valid prefix");
    let DecodeOutcome::Frame(frame) = step.outcome else {
        panic!("no valid frame before truncation");
    };
    assert!(!frame.records.is_empty());
    let error = stream.decode_next(&[], false).unwrap_err();
    assert_eq!(error.issue, EventCodecIssue::Truncated);
}

#[test]
fn queued_framing_failure_precedes_the_next_chunk() {
    let mut first_chunk = concat!(
        r#"data: {"choices":[{"index":0,"delta":{"content":"prefix-a"}}]}"#,
        "\n\n",
        r#"data: {"choices":[{"index":0,"delta":{"content":"prefix-b"}}]}"#,
        "\n\ndata: ",
    )
    .as_bytes()
    .to_vec();
    first_chunk.extend(std::iter::repeat_n(b'a', 300 * 1024));
    first_chunk.extend_from_slice(b"\n\n");
    let second_chunk =
        b"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"after-error\"}}]}\n\n";
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");

    let first = stream.decode_next(&first_chunk, false).unwrap();
    assert_eq!(first.consumed, first_chunk.len());
    let DecodeOutcome::Frame(first) = first.outcome else {
        panic!("first prefix frame missing");
    };
    let second = stream.decode_next(second_chunk, false).unwrap();
    assert_eq!(
        second.consumed, 0,
        "drain the prefix without reading new input"
    );
    let DecodeOutcome::Frame(second) = second.outcome else {
        panic!("second prefix frame missing");
    };

    let error = EventCodecError::new(EventCodecIssue::Truncated, EVENT_DETAIL_FRAMING);
    assert_eq!(
        stream
            .decode_next(second_chunk, false)
            .expect_err("queued truncation must precede the second chunk"),
        error
    );
    let mut output = encode_frame(&mut stream, &first, &[]).frames;
    output.extend(encode_frame(&mut stream, &second, &[]).frames);
    let output = String::from_utf8(output.concat()).unwrap();
    let a = output
        .find("prefix-a")
        .expect("first prefix content missing");
    let b = output
        .find("prefix-b")
        .expect("second prefix content missing");
    assert!(a < b, "prefix content out of order: {output}");
    assert!(
        !output.contains("after-error"),
        "later content leaked: {output}"
    );
    assert!(
        !output.contains("message_stop"),
        "success terminal leaked: {output}"
    );
    let next_index = second.records.last().unwrap().index + 1;
    assert_eq!(stream.encode_one(next_index, None).unwrap_err(), error);
    assert_eq!(stream.decode_next(&[], true).unwrap_err(), error);
    assert_eq!(stream.end_output().unwrap_err(), error);
}

#[test]
fn recognized_upstream_error_frames_are_typed_not_unsupported() {
    let cases: &[(&str, Protocol, &str, u16)] = &[
        (
            "chat error member",
            Protocol::OpenAiChat,
            concat!(
                r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}"#,
                "\n\ndata: {\"error\":{\"message\":\"synthetic\",\"type\":\"api_error\"}}\n\n"
            ),
            EVENT_DETAIL_UPSTREAM_ERROR,
        ),
        (
            "responses failed terminal",
            Protocol::OpenAiResponses,
            concat!(
                r#"event: response.created
data: {"type":"response.created","response":{"id":"r1","model":"wire-b"}}"#,
                "\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"r1\",\"status\":\"failed\",\"error\":{\"message\":\"synthetic\"}}}\n\n"
            ),
            EVENT_DETAIL_UPSTREAM_FAILED,
        ),
        (
            "responses error event",
            Protocol::OpenAiResponses,
            concat!(
                r#"event: response.created
data: {"type":"response.created","response":{"id":"r1","model":"wire-b"}}"#,
                "\n\nevent: error\ndata: {\"type\":\"error\",\"message\":\"synthetic\"}\n\n"
            ),
            EVENT_DETAIL_ERROR_EVENT,
        ),
        (
            "messages error event",
            Protocol::AnthropicMessages,
            "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"synthetic\"}}\n\n",
            EVENT_DETAIL_ERROR_EVENT,
        ),
        (
            "gemini error member",
            Protocol::Gemini,
            "data: {\"error\":{\"code\":500,\"message\":\"synthetic\",\"status\":\"INTERNAL\"}}\n\n",
            EVENT_DETAIL_UPSTREAM_ERROR,
        ),
        (
            "ollama error member",
            Protocol::Ollama,
            "{\"error\":\"synthetic\"}\n",
            EVENT_DETAIL_UPSTREAM_ERROR,
        ),
    ];
    for (name, source, body, detail) in cases {
        let mut stream = EventStream::new(*source, Protocol::OpenAiChat, "client-model", "resp");
        let error = decode_first_error(&mut stream, body.as_bytes());
        assert_eq!(
            error,
            EventCodecError::new(EventCodecIssue::UpstreamFailed, *detail),
            "{name}"
        );
    }
}

#[test]
fn unsupported_source_is_not_an_upstream_failure() {
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let error = stream
        .decode_next(b"event: unexpected\ndata: {\"choices\":[]}\n\n", true)
        .unwrap_err();
    assert_eq!(error.issue, EventCodecIssue::UnsupportedSource);
}

#[test]
fn ollama_ndjson_to_chat_uses_the_same_record_pipeline() {
    let body = concat!(
        "{\"model\":\"wire-ollama\",\"message\":{\"role\":\"assistant\",\"content\":\"hi\"},\"done\":false}\n",
        "{\"model\":\"wire-ollama\",\"message\":{\"role\":\"assistant\",\"content\":\"\"},\"done\":true,\"done_reason\":\"stop\",\"prompt_eval_count\":3,\"eval_count\":1}\n",
    )
    .as_bytes();
    let mut stream = EventStream::new(
        Protocol::Ollama,
        Protocol::OpenAiChat,
        "client-model",
        "resp",
    );
    let frames = decode_all(&mut stream, body, 5);
    assert_eq!(
        frames
            .iter()
            .find_map(|frame| frame.observed_model.clone())
            .as_deref(),
        Some("wire-ollama")
    );
    let mut output = Vec::new();
    for frame in &frames {
        output.extend(encode_frame(&mut stream, frame, &[]).frames);
    }
    assert!(String::from_utf8_lossy(&output.concat()).contains("\"content\":\"hi\""));
    let end = stream.end_output().expect("end output");
    assert!(end.terminal);
    assert!(end
        .frames
        .concat()
        .windows(b"[DONE]".len())
        .any(|window| window == b"[DONE]"));
}

#[test]
fn chat_named_done_is_rejected_before_the_sentinel() {
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let step = stream
        .decode_next(
            b"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
            false,
        )
        .expect("valid finish before the sentinel");
    let DecodeOutcome::Frame(frame) = step.outcome else {
        panic!("finish frame missing");
    };
    assert!(frame
        .records
        .iter()
        .any(|indexed| matches!(indexed.record, EventRecord::Finish { .. })));
    let error = stream
        .decode_next(b"event: message\ndata: [DONE]\n\n", false)
        .unwrap_err();
    assert_eq!(
        error,
        EventCodecError::new(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_EVENT),
        "a named Chat frame is not the terminal sentinel"
    );
}

#[test]
fn a_later_upstream_error_keeps_the_valid_prefix_encodable() {
    let body = concat!(
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}"#,
        "\n\ndata: {\"error\":{\"message\":\"synthetic\",\"type\":\"api_error\"}}\n\n"
    );
    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let (frames, error) = decode_until_error(&mut stream, body.as_bytes());
    assert_eq!(error.issue, EventCodecIssue::UpstreamFailed);
    assert!(!frames.is_empty(), "the valid prefix was not returned");

    let mut output = Vec::new();
    for frame in &frames {
        output.extend(encode_frame(&mut stream, frame, &[]).frames);
    }
    let text = String::from_utf8_lossy(&output.concat()).into_owned();
    assert!(text.contains("ok"), "prefix content missing: {text}");
    assert!(
        !text.contains("message_stop"),
        "the prefix escaped a success terminal: {text}"
    );

    let end = stream.end_output().unwrap_err();
    assert_eq!(end.issue, EventCodecIssue::UpstreamFailed);
    let after = stream.decode_next(&[], false).unwrap_err();
    assert_eq!(after.issue, EventCodecIssue::UpstreamFailed);
}

#[test]
fn output_step_bound_counts_the_header_and_frame_prefixes() {
    let mut step = EncodeStep::default();
    let prefix_bytes = 2 * 4;
    let payload = EVENT_STREAM_MAX_STEP_BYTES - 16 - prefix_bytes;
    step.frames = vec![vec![0u8; payload / 2], vec![0u8; payload - payload / 2]];
    assert_eq!(step.wire_len(), payload);
    assert_eq!(step.envelope_len(), Some(EVENT_STREAM_MAX_STEP_BYTES));
    step.frames[1].push(0);
    assert_eq!(step.envelope_len(), Some(EVENT_STREAM_MAX_STEP_BYTES + 1));
}
