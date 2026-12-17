// SPDX-License-Identifier: Apache-2.0
use serde_json::{json, Value};
use sluice_protocol::cross_events::{
    DecodeOutcome, DecodedFrame, DecodedFrameFacts, DecodedPayload, DecodedTerminalReasoning,
    EncodeStep, EventCodecError, EventCodecIssue, EventEditMask, EventEdits, EventRecord,
    EventStream, EventUsage, IndexedRecord, EVENT_DETAIL_EDIT, EVENT_DETAIL_ERROR_EVENT,
    EVENT_DETAIL_EVENT, EVENT_DETAIL_FRAMING, EVENT_DETAIL_REFERENCE,
    EVENT_DETAIL_SCHEMA_CHAT_TOOL_TYPE, EVENT_DETAIL_TARGET, EVENT_DETAIL_UPSTREAM_ERROR,
    EVENT_DETAIL_UPSTREAM_FAILED, EVENT_STREAM_MAX_STEP_BYTES,
};
use sluice_protocol::response_events::{InputTransformation, ResponsePhase};
use sluice_protocol::usage::native::{
    NativeModelObservation, NativeUsage, NativeUsageObservation, NativeUsageState,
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
    let step = stream.decode_next(&body, true).expect("valid prefix");
    let DecodeOutcome::Frame(frame) = step.outcome else {
        panic!("no valid frame before truncation");
    };
    assert!(!frame.records.is_empty());
    let error = stream.decode_next(&[], true).unwrap_err();
    assert_eq!(error.issue, EventCodecIssue::Truncated);
}

// Exact replay of FuzzF2bStreamDifferential/b07933718040f37b after the source
// terminal is dropped: the response.created and output_item.added frames are
// complete, then the content_part.added frame is cut before its data line and
// EOF arrives. Go's Chat encoder has already written its role prefix at the
// start record; Rust must keep that same valid prefix and still report the
// truncation instead of inventing a success terminal.
#[test]
fn truncated_responses_stream_keeps_the_chat_role_prefix() {
    let body = concat!(
        "event: response.created\n",
        "data: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_fuzz\",\"object\":\"response\",\"model\":\"wire-large\",\"status\":\"in_progress\",\"output\":[]}}\n\n",
        "event: response.output_item.added\n",
        "data: {\"type\":\"response.output_item.added\",\"sequence_number\":1,\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_fuzz\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n",
        "event: response.content_part.added",
    );
    let mut stream = EventStream::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        "client-model",
        "resp",
    );
    let (frames, error) = decode_until_error(&mut stream, body.as_bytes());
    assert_eq!(
        error,
        EventCodecError::new(EventCodecIssue::Truncated, EVENT_DETAIL_FRAMING)
    );
    assert!(
        !frames.is_empty(),
        "the complete source prefix was not returned"
    );

    let mut output = Vec::new();
    let mut semantic = false;
    for frame in &frames {
        for indexed in &frame.records {
            let step = encode_record(&mut stream, indexed, None);
            assert!(!step.terminal, "a terminal escaped before end_output");
            semantic |= step.semantic;
            output.extend(step.frames);
        }
    }
    let text = String::from_utf8_lossy(&output.concat()).into_owned();
    assert_eq!(
        text.matches("\"object\":\"chat.completion.chunk\"").count(),
        1,
        "{text}"
    );
    assert!(text.contains("\"role\":\"assistant\""), "{text}");
    assert!(text.contains("\"content\":\"\""), "{text}");
    assert!(!semantic, "the role prefix is not content");
    assert!(!text.contains("[DONE]"), "{text}");

    let end = stream
        .end_output()
        .expect_err("a truncated source must not produce a clean end");
    assert_eq!(end, error);
}

#[test]
fn framing_failure_blocks_the_next_chunk() {
    // The linked stream chunk bound is 8 MiB while the adopted SSE line/event
    // bound is 16 MiB, so an over-bound line needs more than one bounded feed.
    let mut first_chunk = concat!(
        r#"data: {"choices":[{"index":0,"delta":{"content":"prefix-a"}}]}"#,
        "\n\n",
        r#"data: {"choices":[{"index":0,"delta":{"content":"prefix-b"}}]}"#,
        "\n\ndata: ",
    )
    .as_bytes()
    .to_vec();
    first_chunk.extend(std::iter::repeat_n(b'a', 7 * 1024 * 1024));
    let second_chunk = vec![b'a'; 7 * 1024 * 1024];
    let mut third_chunk = vec![b'a'; 7 * 1024 * 1024];
    third_chunk.extend_from_slice(b"\n\n");
    let next_chunk =
        b"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"after-error\"}}]}\n\n";
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");

    let first = stream.decode_next(&first_chunk, false).unwrap();
    assert_eq!(first.consumed, first_chunk.len());
    let DecodeOutcome::Frame(first) = first.outcome else {
        panic!("first prefix frame missing");
    };
    let second = stream.decode_next(&[], false).unwrap();
    assert_eq!(
        second.consumed, 0,
        "drain the prefix without reading new input"
    );
    let DecodeOutcome::Frame(second) = second.outcome else {
        panic!("second prefix frame missing");
    };

    let step = stream.decode_next(&second_chunk, false).unwrap();
    assert_eq!(step.consumed, second_chunk.len());
    assert!(matches!(step.outcome, DecodeOutcome::NeedInput));

    let error = EventCodecError::new(EventCodecIssue::Truncated, EVENT_DETAIL_FRAMING);
    assert_eq!(
        stream
            .decode_next(&third_chunk, false)
            .expect_err("the third bounded chunk crosses the line bound"),
        error
    );
    assert_eq!(
        stream
            .decode_next(next_chunk, false)
            .expect_err("a failed framing prefix must block the next chunk"),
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
        .decode_next(
            b"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":7}}]}\n\n",
            true,
        )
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
fn chat_named_done_ignores_the_event_name_before_the_sentinel() {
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
    // Chat frames are untyped. A provider event name is envelope metadata,
    // not content or a completion decision, so the sentinel still terminates.
    let step = stream
        .decode_next(b"event: message\ndata: [DONE]\n\n", false)
        .expect("a named Chat sentinel is still the terminal");
    let DecodeOutcome::Frame(frame) = step.outcome else {
        panic!("the done frame is missing");
    };
    assert!(frame.source_terminal);
}

#[test]
fn same_protocol_chat_named_done_is_rejected_before_the_sentinel() {
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::OpenAiChat, "m", "r");
    let error = decode_first_error(&mut stream, b"event: extension\ndata: [DONE]\n\n");
    assert_eq!(
        error,
        EventCodecError::new(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_EVENT),
        "a same-protocol named Chat sentinel is not accepted"
    );
}

#[test]
fn no_usable_content_carries_a_stable_schema_detail() {
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let error = decode_first_error(
        &mut stream,
        b"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"type\":\"future_tool\"}]},\"finish_reason\":\"tool_calls\"}]}\n\n",
    );
    assert_eq!(
        error,
        EventCodecError::new(
            EventCodecIssue::UnsupportedSource,
            EVENT_DETAIL_SCHEMA_CHAT_TOOL_TYPE
        ),
        "the numeric detail names the fixed schema position, not the input value"
    );
}

#[test]
fn same_protocol_event_stream_keeps_strict_source_gates() {
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::OpenAiChat, "m", "r");
    let error = decode_first_error(
        &mut stream,
        b"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"future\"}]}\n\n",
    );
    assert_eq!(
        error,
        EventCodecError::new(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_EVENT),
        "a same-protocol event codec keeps the old unknown-finish rejection"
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

fn native_usage(
    input: Option<i64>,
    cached_read: Option<i64>,
    output: Option<i64>,
    reasoning: Option<i64>,
) -> NativeUsage {
    NativeUsage {
        input,
        cached_read,
        output,
        reasoning,
    }
}

fn model(value: Option<&str>, invalid: bool) -> NativeModelObservation {
    NativeModelObservation {
        model: value.map(str::to_string),
        invalid,
    }
}

#[test]
fn chat_json_frame_carries_typed_model_usage_and_answer_facts() {
    let body = concat!(
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"he"},"finish_reason":null}],"usage":{"prompt_tokens":7,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":3}}}"#,
        "\n\n",
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}"#,
        "\n\n",
        "data: [DONE]\n\n",
    )
    .as_bytes();
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let frames = decode_all(&mut stream, body, 5);
    assert_eq!(frames.len(), 3, "content, finish and the Chat DONE frame");

    let frame = &frames[0];
    assert_eq!(frame.facts.payload, DecodedPayload::Json);
    assert_eq!(frame.facts.model, Some(model(Some("wire-a"), false)));
    assert_eq!(
        frame.facts.usage,
        Some(NativeUsageObservation {
            state: NativeUsageState::Complete,
            usage: native_usage(Some(7), Some(3), Some(2), None),
        })
    );
    assert_eq!(frame.facts.answer_branch, Some(0));
    assert!(!frame.facts.dropped_tool);
    assert!(frame.facts.terminal_reasoning.is_empty());
    assert!(frame.facts.recovered);
    // The existing convenience field and record identity are unchanged.
    assert_eq!(frame.observed_model.as_deref(), Some("wire-a"));
    assert_eq!(frame.frame_index, 0);
    assert!(frame
        .records
        .iter()
        .enumerate()
        .all(|(position, record)| record.index == position as u64));

    let done = &frames[2];
    assert!(done.source_terminal);
    assert_eq!(done.facts.payload, DecodedPayload::ChatDone);
    assert_eq!(done.facts.model, Some(NativeModelObservation::default()));
    assert_eq!(done.facts.usage, None, "Chat DONE has no usage channel");
    assert!(done.facts.recovered);
}

#[test]
fn invalid_and_absent_native_facts_are_not_zero() {
    let body = concat!(
        r#"data: {"id":"c1","choices":[{"index":0,"delta":{"content":"a"}}],"model":" padded "}"#,
        "\n\n",
        r#"data: {"id":"c1","choices":[{"index":0,"delta":{"content":"b"}}],"usage":{"prompt_tokens":2,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":3}}}"#,
        "\n\n",
        r#"data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}"#,
        "\n\ndata: [DONE]\n\n",
    )
    .as_bytes();
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let frames = decode_all(&mut stream, body, body.len());
    assert_eq!(frames.len(), 4);

    // A declaration the strict observation rejects is invalid, not absent.
    assert_eq!(frames[0].facts.model, Some(model(None, true)));
    assert_eq!(
        frames[0].facts.usage,
        Some(NativeUsageObservation::missing())
    );

    // An absent declaration and a malformed counter stay distinct.
    assert_eq!(frames[1].facts.model, Some(model(None, false)));
    assert_eq!(
        frames[1].facts.usage,
        Some(NativeUsageObservation::invalid())
    );

    // No usage member is an observed Missing report, never invalid or zero.
    assert_eq!(frames[2].facts.model, Some(model(None, false)));
    assert_eq!(
        frames[2].facts.usage,
        Some(NativeUsageObservation::missing())
    );

    assert_eq!(frames[3].facts.payload, DecodedPayload::ChatDone);
    assert_eq!(frames[3].facts.usage, None);
}

#[test]
fn chat_done_is_a_frame_while_synthetic_eof_carries_no_facts() {
    let body = chat_stream();
    let mut chat = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let frames = decode_all(&mut chat, &body, body.len());
    let done = frames.last().expect("Chat DONE frame");
    assert!(done.source_terminal);
    assert_eq!(done.facts.payload, DecodedPayload::ChatDone);
    assert_ne!(
        done.facts,
        DecodedFrameFacts::default(),
        "Chat DONE is an observed terminal payload, not the payloadless zero state"
    );
    assert_eq!(done.facts.model, Some(NativeModelObservation::default()));
    assert_eq!(done.facts.usage, None);
    assert!(done.facts.recovered);

    // Gemini accepts a bare framed EOF as its genuine terminal. That EOF is an
    // End outcome, not a synthetic Chat-DONE-like frame with invented facts.
    let gemini = concat!(
        r#"data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"index":0,"finishReason":"STOP"}],"modelVersion":"wire-g","usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"thoughtsTokenCount":1,"cachedContentTokenCount":3}}"#,
        "\n\n",
    )
    .as_bytes();
    let mut stream = EventStream::new(Protocol::Gemini, Protocol::OpenAiChat, "m", "r");
    let frames = decode_all(&mut stream, gemini, gemini.len());
    assert_eq!(frames.len(), 1, "EOF must not synthesize a source frame");
    assert!(!frames[0].source_terminal);
    assert_eq!(frames[0].facts.payload, DecodedPayload::Json);
    assert_eq!(frames[0].facts.model, Some(model(Some("wire-g"), false)));
    assert_eq!(
        frames[0].facts.usage,
        Some(NativeUsageObservation {
            state: NativeUsageState::Complete,
            usage: native_usage(Some(5), Some(3), Some(3), Some(1)),
        })
    );
    assert_eq!(frames[0].facts.answer_branch, Some(0));
}

#[test]
fn terminal_only_sealed_reasoning_is_owned_and_ordered() {
    let body = concat!(
        "event: response.created\n",
        r#"data: {"type":"response.created","response":{"id":"r1","object":"response","model":"wire-r","status":"in_progress","output":[]}}"#,
        "\n\n",
        "event: response.completed\n",
        r#"data: {"type":"response.completed","response":{"id":"r1","status":"completed","model":"wire-r","output":[{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"hi","annotations":[]}]},{"type":"reasoning","id":"rs_1","encrypted_content":"sealed-1","summary":[]},{"type":"reasoning","id":"rs_2","encrypted_content":"sealed-2","summary":[]}]}}"#,
        "\n\n",
    )
    .as_bytes();
    let mut stream = EventStream::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        "client-model",
        "resp",
    );
    let frames = decode_all(&mut stream, body, 13);
    assert_eq!(frames.len(), 2);
    assert!(frames[0].facts.terminal_reasoning.is_empty());

    let terminal = &frames[1];
    assert!(terminal.source_terminal);
    assert_eq!(
        terminal.facts.terminal_reasoning,
        vec![
            DecodedTerminalReasoning {
                id: "rs_1".to_string(),
                item_index: 1,
                encrypted_content: "sealed-1".to_string(),
                origin: Protocol::OpenAiResponses,
            },
            DecodedTerminalReasoning {
                id: "rs_2".to_string(),
                item_index: 2,
                encrypted_content: "sealed-2".to_string(),
                origin: Protocol::OpenAiResponses,
            },
        ]
    );
    assert!(terminal.facts.recovered);
    assert_eq!(terminal.facts.model, Some(model(Some("wire-r"), false)));
}

#[test]
fn raw_lexical_usage_keeps_negative_zero_as_integer_zero() {
    let body = concat!(
        r#"data: {"id":"c1","model":"wire-a","choices":[{"index":0,"delta":{"content":"hi"}}],"usage":{"prompt_tokens":-0,"completion_tokens":-0,"prompt_tokens_details":{"cached_tokens":-0}}}"#,
        "\n\n",
        r#"data: {"id":"c1","model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}"#,
        "\n\n",
        "data: [DONE]\n\n",
    )
    .as_bytes();
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let frames = decode_all(&mut stream, body, body.len());
    assert_eq!(
        frames[0].facts.usage,
        Some(NativeUsageObservation {
            state: NativeUsageState::Complete,
            usage: native_usage(Some(0), Some(0), Some(0), None),
        })
    );
}

#[test]
fn dropped_tool_facts_are_reported_per_source_frame() {
    let chat = concat!(
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":"{\"pa"}}]}}]}"#,
        "\n\n",
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}"#,
        "\n\ndata: [DONE]\n\n",
    )
    .as_bytes();
    let mut stream = EventStream::new(Protocol::OpenAiChat, Protocol::AnthropicMessages, "m", "r");
    let frames = decode_all(&mut stream, chat, chat.len());
    assert!(frames[0].facts.dropped_tool, "Chat tool call fragment");
    assert_eq!(frames[0].facts.answer_branch, Some(0));
    assert!(
        !frames[1].facts.dropped_tool,
        "the finish frame has no tool"
    );
    assert!(!frames[2].facts.dropped_tool, "Chat DONE has no tool shape");

    let messages = concat!(
        "event: message_start\n",
        r#"data: {"type":"message_start","message":{"id":"m1","model":"wire-b","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}"#,
        "\n\nevent: content_block_start\n",
        r#"data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}"#,
        "\n\nevent: content_block_delta\n",
        r#"data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"pa"}}"#,
        "\n\nevent: content_block_stop\n",
        r#"data: {"type":"content_block_stop","index":0}"#,
        "\n\nevent: message_delta\n",
        r#"data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}"#,
        "\n\nevent: message_stop\n",
        r#"data: {"type":"message_stop"}"#,
        "\n\n",
    )
    .as_bytes();
    let mut stream = EventStream::new(Protocol::AnthropicMessages, Protocol::OpenAiChat, "m", "r");
    let frames = decode_all(&mut stream, messages, 9);
    assert!(!frames[0].facts.dropped_tool, "message_start is not a tool");
    assert!(
        !frames[1].facts.dropped_tool,
        "tool_use start carries no fragment"
    );
    assert!(
        frames[2].facts.dropped_tool,
        "Messages input_json_delta fragment"
    );
    assert_eq!(frames[2].facts.answer_branch, Some(0));
    assert!(!frames[4].facts.dropped_tool);
}

#[test]
fn frame_facts_are_independent_of_read_partitioning_and_keep_indices() {
    let body = messages_stream();
    let mut whole = EventStream::new(Protocol::AnthropicMessages, Protocol::OpenAiChat, "m", "r");
    let whole_frames = decode_all(&mut whole, &body, body.len());
    let mut split = EventStream::new(Protocol::AnthropicMessages, Protocol::OpenAiChat, "m", "r");
    let split_frames = decode_all(&mut split, &body, 1);

    assert_eq!(
        whole_frames
            .iter()
            .map(|frame| frame.facts.clone())
            .collect::<Vec<_>>(),
        split_frames
            .iter()
            .map(|frame| frame.facts.clone())
            .collect::<Vec<_>>()
    );
    assert_eq!(
        split_frames
            .iter()
            .map(|frame| frame.frame_index)
            .collect::<Vec<_>>(),
        (0..split_frames.len() as u64).collect::<Vec<_>>()
    );
    let indices: Vec<u64> = split_frames
        .iter()
        .flat_map(|frame| frame.records.iter().map(|record| record.index))
        .collect();
    assert_eq!(
        indices,
        (0..indices.len() as u64).collect::<Vec<_>>(),
        "record identity stays contiguous and in source order"
    );
}

// encode_until_error encodes decoded records in stream order and returns the
// first typed encode failure with the bytes emitted before it.
fn encode_until_error(
    stream: &mut EventStream,
    frames: &[DecodedFrame],
) -> (Vec<u8>, Option<EventCodecError>) {
    let mut output = Vec::new();
    for frame in frames {
        for indexed in &frame.records {
            match stream.encode_one(indexed.index, None) {
                Ok(step) => output.extend(step.frames.concat()),
                Err(error) => return (output, Some(error)),
            }
        }
    }
    (output, None)
}

fn gemini_generated_body() -> String {
    concat!(
        "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"A0\"}]},\"index\":0}],\"modelVersion\":\"wire-large\"}\n\n",
        "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"think-0\",\"thought\":true}]},\"index\":0}],\"modelVersion\":\"wire-large\"}\n\n",
        "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"A1\"}]},\"index\":0}],\"modelVersion\":\"wire-large\"}\n\n",
        "data: {\"error\":{\"code\":500,\"status\":\"INTERNAL\",\"message\":\"synthetic generated upstream failure\"}}\n\n",
    )
    .to_string()
}

fn ollama_generated_body(with_later_text: bool) -> String {
    let mut body = String::from(concat!(
        "{\"model\":\"wire-large\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"A0\"},\"done\":false}\n",
        "{\"model\":\"wire-large\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"A1\"},\"done\":false}\n",
        "{\"model\":\"wire-large\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"\",\"tool_calls\":[{\"id\":\"call_fuzz\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":{\"pa\":\"th\"}}}]},\"done\":false}\n",
    ));
    if with_later_text {
        body.push_str(
            "{\"model\":\"wire-large\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"A2\"},\"done\":false}\n",
        );
        body.push_str(
            "{\"model\":\"wire-large\",\"created_at\":\"2026-01-01T00:00:00Z\",\"message\":{\"role\":\"assistant\",\"content\":\"\"},\"done\":true,\"done_reason\":\"stop\"}\n",
        );
    } else {
        body.push_str("{\"error\":\"synthetic generated upstream failure\"}\n");
    }
    body
}

#[test]
fn gemini_foreign_thinking_precedes_a_later_upstream_error() {
    // Go's Responses encoder rejects Gemini thinking before it opens or closes
    // any item. The later native error frame must not become the terminal fact,
    // and the valid text prefix must not gain a close frame.
    let body = gemini_generated_body();
    let mut stream = EventStream::new(
        Protocol::Gemini,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    let (frames, decode_error) = decode_until_error(&mut stream, body.as_bytes());
    assert_eq!(decode_error.issue, EventCodecIssue::UpstreamFailed);
    let (output, encode_error) = encode_until_error(&mut stream, &frames);
    assert_eq!(
        encode_error.expect("thinking must fail before the later upstream error"),
        EventCodecError::new(EventCodecIssue::UnsupportedSource, EVENT_DETAIL_TARGET)
    );
    let text = String::from_utf8_lossy(&output);
    assert!(
        text.contains("\"delta\":\"A0\""),
        "valid text prefix missing: {text}"
    );
    assert!(!text.contains("think-0"), "foreign thinking leaked: {text}");
    assert!(
        !text.contains("response.reasoning"),
        "reasoning item leaked: {text}"
    );
    assert!(
        !text.contains("response.output_text.done")
            && !text.contains("response.content_part.done")
            && !text.contains("response.output_item.done"),
        "a close frame escaped before the typed failure: {text}"
    );
    assert_eq!(
        stream.end_output().unwrap_err().issue,
        EventCodecIssue::UnsupportedSource
    );
}

#[test]
fn ollama_tool_call_waits_for_the_next_content_record_before_a_gemini_error() {
    // A Gemini target sends a function call only when a later content record
    // or end() flushes the buffered call. An upstream error after the call
    // must not emit a call frame Go would not send.
    let body = ollama_generated_body(false);
    let mut stream = EventStream::new(Protocol::Ollama, Protocol::Gemini, "client-model", "resp");
    let (frames, decode_error) = decode_until_error(&mut stream, body.as_bytes());
    assert_eq!(decode_error.issue, EventCodecIssue::UpstreamFailed);
    let (output, encode_error) = encode_until_error(&mut stream, &frames);
    assert!(encode_error.is_none(), "{encode_error:?}");
    let text = String::from_utf8_lossy(&output);
    assert!(
        text.contains("\"text\":\"A0\""),
        "prefix A0 missing: {text}"
    );
    assert!(
        text.contains("\"text\":\"A1\""),
        "prefix A1 missing: {text}"
    );
    assert!(
        !text.contains("functionCall"),
        "buffered tool call escaped before the upstream error: {text}"
    );
    assert_eq!(
        stream.end_output().unwrap_err().issue,
        EventCodecIssue::UpstreamFailed
    );

    // A valid later text record still flushes the buffered call before it.
    let body = ollama_generated_body(true);
    let mut stream = EventStream::new(Protocol::Ollama, Protocol::Gemini, "client-model", "resp");
    let frames = decode_all(&mut stream, body.as_bytes(), 5);
    let mut output = Vec::new();
    for frame in &frames {
        output.extend(encode_frame(&mut stream, frame, &[]).frames.concat());
    }
    let end = stream.end_output().expect("valid stream ends");
    output.extend(end.frames.concat());
    let text = String::from_utf8_lossy(&output);
    let call = text.find("functionCall").expect("call frame missing");
    let later = text.find("\"text\":\"A2\"").expect("later text missing");
    assert!(call < later, "call did not flush before later text: {text}");
    assert!(end.terminal);
}

#[test]
fn gemini_complete_tool_call_before_a_later_upstream_error_keeps_its_prefix() {
    // A complete Gemini functionCall closes the text block and opens a tool
    // block in the same source frame. Go's Messages target sends that close and
    // the tool start/arguments before the next frame's native error; the Rust
    // prefix must match, end with the typed upstream failure and invent no
    // success terminal.
    let body = concat!(
        "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"A0\"}]},\"index\":0}],\"modelVersion\":\"wire-large\"}\n\n",
        "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"A1\"}]},\"index\":0}],\"modelVersion\":\"wire-large\"}\n\n",
        "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"id\":\"call_fuzz\",\"name\":\"lookup\",\"args\":{\"pa\":\"th\"}}}]},\"index\":0}],\"modelVersion\":\"wire-large\"}\n\n",
        "data: {\"error\":{\"code\":500,\"status\":\"INTERNAL\",\"message\":\"synthetic generated upstream failure\"}}\n\n",
    );
    let mut stream = EventStream::new(
        Protocol::Gemini,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let (frames, decode_error) = decode_until_error(&mut stream, body.as_bytes());
    assert_eq!(decode_error.issue, EventCodecIssue::UpstreamFailed);
    assert!(!frames.is_empty(), "the valid prefix was not returned");

    let mut output = Vec::new();
    for frame in &frames {
        for indexed in &frame.records {
            let encoded = stream
                .encode_one(indexed.index, None)
                .unwrap_or_else(|error| {
                    panic!(
                        "prefix record {} failed: {error:?}; emitted={:?}",
                        indexed.index,
                        String::from_utf8_lossy(&output)
                    )
                });
            assert!(!encoded.terminal, "a terminal escaped before end_output");
            output.extend(encoded.frames.concat());
        }
    }
    let text = String::from_utf8_lossy(&output);
    let mut events = Vec::new();
    for frame in text.split("\n\n").filter(|frame| !frame.is_empty()) {
        let (header, body) = frame.split_once('\n').expect("SSE frame");
        let name = header.strip_prefix("event: ").expect("event name");
        let data = body.strip_prefix("data: ").expect("data line");
        events.push((
            name.to_string(),
            serde_json::from_str::<Value>(data).expect("event JSON"),
        ));
    }
    assert_eq!(
        events
            .iter()
            .map(|(name, _)| name.as_str())
            .collect::<Vec<_>>(),
        [
            "message_start",
            "content_block_start",
            "content_block_delta",
            "content_block_delta",
            "content_block_stop",
            "content_block_start",
            "content_block_delta",
        ],
        "{text}"
    );
    assert_eq!(events[1].1["content_block"]["type"], "text");
    assert_eq!(events[1].1["index"], 0);
    assert_eq!(events[2].1["index"], 0);
    assert_eq!(
        events[2].1["delta"],
        json!({"type": "text_delta", "text": "A0"})
    );
    assert_eq!(events[3].1["index"], 0);
    assert_eq!(
        events[3].1["delta"],
        json!({"type": "text_delta", "text": "A1"})
    );
    assert_eq!(events[4].1["index"], 0);
    assert_eq!(events[5].1["index"], 1);
    assert_eq!(events[5].1["content_block"]["type"], "tool_use");
    assert_eq!(events[5].1["content_block"]["id"], "call_fuzz");
    assert_eq!(events[5].1["content_block"]["name"], "lookup");
    assert_eq!(events[5].1["content_block"]["input"], json!({}));
    assert_eq!(events[6].1["index"], 1);
    assert_eq!(events[6].1["delta"]["type"], "input_json_delta");
    assert_eq!(events[6].1["delta"]["partial_json"], "{\"pa\":\"th\"}");
    assert!(
        !text.contains("message_delta") && !text.contains("message_stop"),
        "a synthetic finish escaped before the upstream error: {text}"
    );
    let end = stream.end_output().unwrap_err();
    assert_eq!(end.issue, EventCodecIssue::UpstreamFailed);
}

// ---------------------------------------------------------------------------
// Responses assistant-message phase and finite input transformations
// ---------------------------------------------------------------------------

fn responses_wire(events: &[(String, String)]) -> Vec<u8> {
    let mut body = String::new();
    for (event, data) in events {
        body.push_str("event: ");
        body.push_str(event);
        body.push_str("\ndata: ");
        body.push_str(data);
        body.push_str("\n\n");
    }
    body.into_bytes()
}

fn message_item(phase: Option<&Value>, text: &str, status: &str) -> Value {
    let mut item = json!({
        "type": "message",
        "id": "msg_1",
        "status": status,
        "role": "assistant",
        "content": [{"type": "output_text", "text": text, "annotations": []}],
    });
    if let Some(phase) = phase {
        item.as_object_mut()
            .expect("message item is an object")
            .insert("phase".to_string(), phase.clone());
    }
    item
}

/// One Responses stream whose first message can declare a phase at item add,
/// item done and the terminal snapshot independently. Each `Option<Value>` is
/// the exact `phase` member; `None` omits it.
fn responses_phase_body(
    added: Option<&Value>,
    done: Option<&Value>,
    finish: Option<&Value>,
) -> Vec<u8> {
    let mut added_item = message_item(added, "", "in_progress");
    added_item["content"] = json!([]);
    let events = vec![
        (
            "response.created".to_string(),
            json!({"type": "response.created", "response": {"id": "resp_up", "object": "response", "model": "wire-r", "status": "in_progress", "output": []}})
                .to_string(),
        ),
        (
            "response.output_item.added".to_string(),
            json!({"type": "response.output_item.added", "output_index": 0, "item": added_item})
                .to_string(),
        ),
        (
            "response.content_part.added".to_string(),
            json!({"type": "response.content_part.added", "item_id": "msg_1", "output_index": 0, "content_index": 0, "part": {"type": "output_text", "text": "", "annotations": []}})
                .to_string(),
        ),
        (
            "response.output_text.delta".to_string(),
            json!({"type": "response.output_text.delta", "item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": "Hi"})
                .to_string(),
        ),
        (
            "response.output_text.done".to_string(),
            json!({"type": "response.output_text.done", "item_id": "msg_1", "output_index": 0, "content_index": 0, "text": "Hi"})
                .to_string(),
        ),
        (
            "response.content_part.done".to_string(),
            json!({"type": "response.content_part.done", "item_id": "msg_1", "output_index": 0, "content_index": 0, "part": {"type": "output_text", "text": "Hi", "annotations": []}})
                .to_string(),
        ),
        (
            "response.output_item.done".to_string(),
            json!({"type": "response.output_item.done", "output_index": 0, "item": message_item(done, "Hi", "completed")})
                .to_string(),
        ),
        (
            "response.completed".to_string(),
            json!({"type": "response.completed", "response": {"id": "resp_up", "object": "response", "model": "wire-r", "status": "completed", "output": [message_item(finish, "Hi", "completed")]}})
                .to_string(),
        ),
    ];
    responses_wire(&events)
}

fn encoded_json(frames: &[Vec<u8>]) -> Vec<Value> {
    let mut values = Vec::new();
    for frame in frames {
        for line in String::from_utf8_lossy(frame).lines() {
            let Some(data) = line.strip_prefix("data: ") else {
                continue;
            };
            if let Ok(value) = serde_json::from_str::<Value>(data) {
                values.push(value);
            }
        }
    }
    values
}

fn typed_event<'a>(events: &'a [Value], kind: &str) -> &'a Value {
    events
        .iter()
        .find(|event| event.get("type").and_then(Value::as_str) == Some(kind))
        .expect("the encoded stream carries the event")
}

fn drive_responses_phase(
    added: Option<&Value>,
    done: Option<&Value>,
    finish: Option<&Value>,
) -> (Vec<DecodedFrame>, Vec<Value>) {
    let body = responses_phase_body(added, done, finish);
    let mut stream = EventStream::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    let frames = decode_all(&mut stream, &body, 13);
    let mut output = Vec::new();
    for frame in &frames {
        output.extend(encode_frame(&mut stream, frame, &[]).frames);
    }
    let end = stream.end_output().expect("valid Responses stream ends");
    assert!(end.terminal);
    output.extend(end.frames);
    (frames, encoded_json(&output))
}

fn phase_facts(
    frames: &[DecodedFrame],
) -> Vec<&sluice_protocol::cross_events::DecodedMessagePhase> {
    frames
        .iter()
        .flat_map(|frame| frame.facts.phases.iter())
        .collect()
}

fn first_text_block(frames: &[DecodedFrame]) -> u64 {
    frames
        .iter()
        .flat_map(|frame| &frame.records)
        .find_map(|indexed| match &indexed.record {
            EventRecord::Text { block, .. } => Some(*block),
            _ => None,
        })
        .expect("the stream carries one text record")
}

#[test]
fn responses_initial_phase_reaches_added_done_and_the_terminal_snapshot() {
    let phase = json!("commentary");
    let (frames, events) = drive_responses_phase(Some(&phase), Some(&phase), Some(&phase));

    let facts = phase_facts(&frames);
    assert_eq!(facts.len(), 1, "one first observation, no duplicate update");
    assert_eq!(facts[0].phase, ResponsePhase::value("commentary"));
    assert_eq!(facts[0].block, first_text_block(&frames));
    let block_start = frames
        .iter()
        .flat_map(|frame| &frame.records)
        .find(|indexed| matches!(indexed.record, EventRecord::BlockStart { .. }))
        .expect("the message block starts");
    assert_eq!(
        facts[0].before,
        Some(block_start.index),
        "the phase applies before the item's block starts"
    );

    let added = typed_event(&events, "response.output_item.added");
    assert_eq!(added["item"].get("phase"), Some(&phase));
    let done = typed_event(&events, "response.output_item.done");
    assert_eq!(done["item"].get("phase"), Some(&phase));
    let completed = typed_event(&events, "response.completed");
    assert_eq!(
        completed["response"]["output"][0].get("phase"),
        Some(&phase)
    );
}

#[test]
fn responses_absent_phase_writes_no_member() {
    let (frames, events) = drive_responses_phase(None, None, None);
    assert!(phase_facts(&frames).is_empty());
    for kind in ["response.output_item.added", "response.output_item.done"] {
        assert!(
            typed_event(&events, kind)["item"].get("phase").is_none(),
            "{kind} wrote an absent phase"
        );
    }
    let completed = typed_event(&events, "response.completed");
    assert!(completed["response"]["output"][0].get("phase").is_none());
}

#[test]
fn responses_late_phase_keeps_its_tri_state_at_the_terminal_snapshot() {
    struct Case {
        name: &'static str,
        done: Option<Value>,
        finish: Option<Value>,
        want: ResponsePhase,
    }
    let cases = [
        Case {
            name: "done string",
            done: Some(json!("final_answer")),
            finish: Some(json!("final_answer")),
            want: ResponsePhase::value("final_answer"),
        },
        Case {
            name: "done null",
            done: Some(json!(null)),
            finish: Some(json!(null)),
            want: ResponsePhase::null(),
        },
        Case {
            name: "final string",
            done: None,
            finish: Some(json!("commentary")),
            want: ResponsePhase::value("commentary"),
        },
        Case {
            name: "final null",
            done: None,
            finish: Some(json!(null)),
            want: ResponsePhase::null(),
        },
        Case {
            name: "final empty",
            done: None,
            finish: Some(json!("")),
            want: ResponsePhase::value(""),
        },
    ];
    for Case {
        name,
        done,
        finish,
        want,
    } in cases
    {
        let (frames, events) = drive_responses_phase(None, done.as_ref(), finish.as_ref());
        let facts = phase_facts(&frames);
        assert_eq!(facts.len(), 1, "{name}: exactly one phase observation");
        assert_eq!(facts[0].phase, want, "{name}: tri-state changed");
        assert_eq!(
            facts[0].block,
            first_text_block(&frames),
            "{name}: the phase follows the item identity, not a delta"
        );
        let snapshot = &typed_event(&events, "response.completed")["response"]["output"][0];
        assert_eq!(
            snapshot.get("phase"),
            finish.as_ref(),
            "{name}: terminal snapshot phase"
        );
        if done.is_some() {
            let closed = typed_event(&events, "response.output_item.done");
            assert_eq!(
                closed["item"].get("phase"),
                done.as_ref(),
                "{name}: a phase known at item close is replayed on that item"
            );
        }
    }
}

#[test]
fn responses_phase_after_item_done_is_replayed_before_the_next_item_closes_it() {
    let message = |id: &str, phase: Option<Value>, text: &str| {
        let mut item = json!({
            "type": "message",
            "id": id,
            "status": "completed",
            "role": "assistant",
            "content": [{"type": "output_text", "text": text, "annotations": []}],
        });
        if let Some(phase) = phase {
            item.as_object_mut()
                .unwrap()
                .insert("phase".to_string(), phase);
        }
        item
    };
    let events = vec![
        (
            "response.created".to_string(),
            json!({"type": "response.created", "response": {"id": "resp_up", "model": "wire-r", "status": "in_progress", "output": []}}).to_string(),
        ),
        (
            "response.output_item.added".to_string(),
            json!({"type": "response.output_item.added", "output_index": 0, "item": {"type": "message", "id": "msg_1", "status": "in_progress", "role": "assistant", "content": []}}).to_string(),
        ),
        (
            "response.output_text.delta".to_string(),
            json!({"type": "response.output_text.delta", "item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": "Hi"}).to_string(),
        ),
        (
            "response.output_item.done".to_string(),
            json!({"type": "response.output_item.done", "output_index": 0, "item": message("msg_1", Some(json!("commentary")), "Hi")}).to_string(),
        ),
        (
            "response.output_item.added".to_string(),
            json!({"type": "response.output_item.added", "output_index": 1, "item": {"type": "message", "id": "msg_2", "status": "in_progress", "role": "assistant", "content": []}}).to_string(),
        ),
        (
            "response.output_text.delta".to_string(),
            json!({"type": "response.output_text.delta", "item_id": "msg_2", "output_index": 1, "content_index": 0, "delta": "Yo"}).to_string(),
        ),
        (
            "response.completed".to_string(),
            json!({"type": "response.completed", "response": {"id": "resp_up", "model": "wire-r", "status": "completed", "output": [
                message("msg_1", Some(json!("commentary")), "Hi"),
                message("msg_2", None, "Yo"),
            ]}}).to_string(),
        ),
    ];
    let body = responses_wire(&events);
    let mut stream = EventStream::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    let frames = decode_all(&mut stream, &body, 9);
    let facts = phase_facts(&frames);
    assert_eq!(facts.len(), 1);
    // The update is attached to the record that ends the item, so the close
    // that follows carries it.
    let item_done_frame = frames
        .iter()
        .find(|frame| {
            frame.records.iter().any(|indexed| {
                matches!(indexed.record, EventRecord::BlockEnd { block } if block == facts[0].block)
            })
        })
        .expect("the first message closes");
    let block_end = item_done_frame
        .records
        .iter()
        .find(|indexed| matches!(indexed.record, EventRecord::BlockEnd { block } if block == facts[0].block))
        .expect("the block end record exists");
    assert_eq!(facts[0].before, Some(block_end.index));

    let mut output = Vec::new();
    for frame in &frames {
        output.extend(encode_frame(&mut stream, frame, &[]).frames);
    }
    output.extend(stream.end_output().expect("end output").frames);
    let encoded = encoded_json(&output);
    let done: Vec<&Value> = encoded
        .iter()
        .filter(|event| {
            event.get("type").and_then(Value::as_str) == Some("response.output_item.done")
        })
        .collect();
    assert_eq!(done.len(), 2);
    assert_eq!(done[0]["item"].get("phase"), Some(&json!("commentary")));
    assert!(done[1]["item"].get("phase").is_none());
}

#[test]
fn responses_input_transformations_keep_only_the_finite_reasons() {
    let terminal = json!({
        "type": "response.completed",
        "response": {
            "id": "resp_up",
            "model": "wire-r",
            "status": "completed",
            "output": [],
            "input_transformations": [
                {"id": "PRIVATE_MARKER", "action": "removed", "reason": "turn_boundary", "type": "reasoning"},
                {"id": "PRIVATE_MARKER", "reason": "organization_mismatch"},
                {"reason": "vendor_specific_private"},
                {"reason": ""},
                {"id": "PRIVATE_MARKER", "action": "removed"}
            ]
        }
    })
    .to_string();
    let events = vec![
        (
            "response.created".to_string(),
            json!({"type": "response.created", "response": {"id": "resp_up", "model": "wire-r", "status": "in_progress", "output": []}}).to_string(),
        ),
        ("response.completed".to_string(), terminal),
    ];
    let body = responses_wire(&events);
    let mut stream = EventStream::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    let frames = decode_all(&mut stream, &body, 5);
    assert_eq!(
        frames
            .last()
            .expect("terminal frame")
            .facts
            .input_transformations,
        vec![
            InputTransformation::TurnBoundary,
            InputTransformation::OrganizationMismatch,
            InputTransformation::Unknown,
        ]
    );

    let mut output = Vec::new();
    for frame in &frames {
        output.extend(encode_frame(&mut stream, frame, &[]).frames);
    }
    output.extend(stream.end_output().expect("end output").frames);
    let text = String::from_utf8_lossy(&output.concat()).into_owned();
    for private in [
        "PRIVATE_MARKER",
        "input_transformations",
        "turn_boundary",
        "vendor_specific_private",
    ] {
        assert!(
            !text.contains(private),
            "{private} leaked into the encoded stream: {text}"
        );
    }
}

#[test]
fn responses_malformed_phase_and_transformations_fail_at_their_frame() {
    for (name, terminal) in [
        (
            "phase is not a string or null",
            json!({"type": "response.completed", "response": {"id": "resp_up", "model": "wire-r", "status": "completed", "output": [{"type": "message", "id": "msg_1", "phase": 3, "content": []}]}}),
        ),
        (
            "transformations are not an array",
            json!({"type": "response.completed", "response": {"id": "resp_up", "model": "wire-r", "status": "completed", "output": [], "input_transformations": {}}}),
        ),
        (
            "transformation is not an object",
            json!({"type": "response.completed", "response": {"id": "resp_up", "model": "wire-r", "status": "completed", "output": [], "input_transformations": [5]}}),
        ),
        (
            "transformation reason is not a string",
            json!({"type": "response.completed", "response": {"id": "resp_up", "model": "wire-r", "status": "completed", "output": [], "input_transformations": [{"reason": 3}]}}),
        ),
    ] {
        let body = responses_phase_body(None, None, None);
        let mut stream = EventStream::new(
            Protocol::OpenAiResponses,
            Protocol::OpenAiResponses,
            "client-model",
            "resp",
        );
        // Replace the well-formed terminal with the malformed one so the
        // failure lands on the terminal frame.
        let mut body = String::from_utf8(body).expect("body is UTF-8");
        let (prefix, _) = body
            .rsplit_once("event: response.completed")
            .expect("the fixture has its terminal event");
        body = format!("{prefix}event: response.completed\ndata: {terminal}\n\n");
        let (frames, error) = decode_until_error(&mut stream, body.as_bytes());
        assert_eq!(
            error.issue,
            EventCodecIssue::UnsupportedSource,
            "{name}: {error:?}"
        );
        assert_eq!(error.detail, EVENT_DETAIL_EVENT, "{name}");
        // Every frame before the failure remains a valid, encodable prefix.
        let (output, encode_error) = encode_until_error(&mut stream, &frames);
        assert!(encode_error.is_none(), "{name}: {encode_error:?}");
        let text = String::from_utf8_lossy(&output);
        assert!(text.contains("\"delta\":\"Hi\""), "{name}: {text}");
        assert!(!text.contains("response.completed"), "{name}: {text}");
    }
}

// ---------------------------------------------------------------------------
// Session emission primitives: handle-local refs, split/drop, detached tails
// ---------------------------------------------------------------------------

// session_drive consumes one whole source body at transport EOF. Each returned
// frame must be consumed (and released) before the next frame is decoded, which
// is the retention bound the session API exists to enforce.
fn session_drive(
    stream: &mut EventStream,
    body: &[u8],
    mut consume: impl FnMut(&mut EventStream, &DecodedFrame),
) {
    let mut step = stream.decode_frame(body, true).expect("decode");
    assert_eq!(step.consumed, body.len(), "the body was not consumed");
    loop {
        match step.outcome {
            DecodeOutcome::Frame(frame) => {
                consume(stream, &frame);
                stream.finish_frame().expect("finish frame");
            }
            DecodeOutcome::NeedInput => panic!("the session decoder asked for input after EOF"),
            DecodeOutcome::End => return,
        }
        step = stream.decode_frame(&[], true).expect("decode queued frame");
        assert_eq!(step.consumed, 0, "a queued frame consumed input");
    }
}

fn emit_untouched(stream: &mut EventStream, indexed: &IndexedRecord) -> Vec<Vec<u8>> {
    let step = stream
        .emit(indexed.index, EventEditMask::NONE, EventEdits::default())
        .expect("untouched emit");
    assert!(!step.terminal, "a terminal escaped an emission");
    step.frames
}

#[test]
fn session_split_emits_one_ref_many_times_without_consuming_it() {
    let body = chat_stream();
    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let mut output = Vec::new();
    session_drive(&mut stream, &body, |stream, frame| {
        for indexed in &frame.records {
            match &indexed.record {
                EventRecord::Text { text, .. } if text == "he" => {
                    // One source record, two target deltas. The same handle ref
                    // stays live until the frame is finished.
                    for piece in ["HE", "Y"] {
                        let step = stream
                            .emit(
                                indexed.index,
                                EventEditMask::TEXT,
                                EventEdits {
                                    text: Some(piece.to_string()),
                                    ..EventEdits::default()
                                },
                            )
                            .expect("split emit");
                        assert!(!step.terminal);
                        output.extend(step.frames);
                    }
                }
                _ => output.extend(emit_untouched(stream, indexed)),
            }
        }
    });
    let end = stream.end_output().expect("end output");
    assert!(end.terminal);
    output.extend(end.frames);

    let text = String::from_utf8_lossy(&output.concat()).into_owned();
    let first = text.find("\"text\":\"HE\"").expect("first split piece");
    let second = text.find("\"text\":\"Y\"").expect("second split piece");
    assert!(first < second, "split pieces were reordered: {text}");
    assert!(
        !text.contains("\"text\":\"he\""),
        "the retained source copy was used instead of the split edits: {text}"
    );
    assert_eq!(
        text.matches("event: content_block_delta").count(),
        3,
        "{text}"
    );
}

fn responses_two_message_body() -> Vec<u8> {
    let message = |id: &str, text: &str| {
        json!({
            "type": "message",
            "id": id,
            "status": "completed",
            "role": "assistant",
            "content": [{"type": "output_text", "text": text, "annotations": []}],
        })
    };
    let events = vec![
        (
            "response.created".to_string(),
            json!({"type": "response.created", "response": {"id": "resp_up", "object": "response", "model": "wire-r", "status": "in_progress", "output": []}}).to_string(),
        ),
        (
            "response.output_item.added".to_string(),
            json!({"type": "response.output_item.added", "output_index": 0, "item": {"type": "message", "id": "msg_1", "status": "in_progress", "role": "assistant", "content": []}}).to_string(),
        ),
        (
            "response.content_part.added".to_string(),
            json!({"type": "response.content_part.added", "item_id": "msg_1", "output_index": 0, "content_index": 0, "part": {"type": "output_text", "text": "", "annotations": []}}).to_string(),
        ),
        (
            "response.output_text.delta".to_string(),
            json!({"type": "response.output_text.delta", "item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": "drop"}).to_string(),
        ),
        (
            "response.output_item.done".to_string(),
            json!({"type": "response.output_item.done", "output_index": 0, "item": message("msg_1", "drop")}).to_string(),
        ),
        (
            "response.output_item.added".to_string(),
            json!({"type": "response.output_item.added", "output_index": 1, "item": {"type": "message", "id": "msg_2", "status": "in_progress", "role": "assistant", "content": []}}).to_string(),
        ),
        (
            "response.content_part.added".to_string(),
            json!({"type": "response.content_part.added", "item_id": "msg_2", "output_index": 1, "content_index": 0, "part": {"type": "output_text", "text": "", "annotations": []}}).to_string(),
        ),
        (
            "response.output_text.delta".to_string(),
            json!({"type": "response.output_text.delta", "item_id": "msg_2", "output_index": 1, "content_index": 0, "delta": "keep"}).to_string(),
        ),
        (
            "response.output_item.done".to_string(),
            json!({"type": "response.output_item.done", "output_index": 1, "item": message("msg_2", "keep")}).to_string(),
        ),
        (
            "response.completed".to_string(),
            json!({"type": "response.completed", "response": {"id": "resp_up", "object": "response", "model": "wire-r", "status": "completed", "output": [message("msg_1", "drop"), message("msg_2", "keep")]}}).to_string(),
        ),
    ];
    responses_wire(&events)
}

#[test]
fn session_drop_emits_nothing_and_never_opens_that_item() {
    let body = responses_two_message_body();
    let mut stream = EventStream::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    let mut dropped = None;
    let mut output = Vec::new();
    session_drive(&mut stream, &body, |stream, frame| {
        for indexed in &frame.records {
            if dropped.is_none() {
                if let EventRecord::BlockStart { block, .. } = indexed.record {
                    dropped = Some(block);
                }
            }
            let in_dropped_item = match &indexed.record {
                EventRecord::BlockStart { block, .. }
                | EventRecord::Text { block, .. }
                | EventRecord::Thinking { block, .. }
                | EventRecord::Signature { block, .. }
                | EventRecord::Opaque { block, .. }
                | EventRecord::BlockEnd { block } => Some(*block) == dropped,
                _ => false,
            };
            if !in_dropped_item {
                output.extend(emit_untouched(stream, indexed));
            }
        }
    });
    let end = stream.end_output().expect("end output");
    assert!(end.terminal);
    output.extend(end.frames);

    let events = encoded_json(&output);
    let added: Vec<&Value> = events
        .iter()
        .filter(|event| {
            event.get("type").and_then(Value::as_str) == Some("response.output_item.added")
        })
        .collect();
    assert_eq!(added.len(), 1, "the dropped item was opened: {events:?}");
    let text = String::from_utf8_lossy(&output.concat()).into_owned();
    assert!(text.contains("\"text\":\"keep\""), "{text}");
    assert!(!text.contains("drop"), "the dropped item leaked: {text}");
    let completed = typed_event(&events, "response.completed");
    assert_eq!(
        completed["response"]["output"]
            .as_array()
            .expect("output array")
            .len(),
        1,
        "the dropped item reached the terminal snapshot: {completed}"
    );
}

#[test]
fn session_stale_and_out_of_range_refs_fail_typed() {
    let body = chat_stream();

    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let step = stream
        .decode_frame(&body, false)
        .expect("decode first frame");
    let DecodeOutcome::Frame(frame) = step.outcome else {
        panic!("no first frame");
    };
    let stale = frame.records[0].index;
    stream
        .emit(stale, EventEditMask::NONE, EventEdits::default())
        .expect("first emit");
    stream.finish_frame().expect("finish frame");
    assert_eq!(
        stream
            .emit(stale, EventEditMask::NONE, EventEdits::default())
            .unwrap_err(),
        EventCodecError::new(EventCodecIssue::Order, EVENT_DETAIL_REFERENCE),
        "a released ref must not be reusable"
    );

    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let step = stream
        .decode_frame(&body, false)
        .expect("decode first frame");
    let DecodeOutcome::Frame(frame) = step.outcome else {
        panic!("no first frame");
    };
    let beyond = frame.records.last().expect("records").index + 1;
    assert_eq!(
        stream
            .emit(beyond, EventEditMask::NONE, EventEdits::default())
            .unwrap_err(),
        EventCodecError::new(EventCodecIssue::Order, EVENT_DETAIL_REFERENCE),
        "a ref outside the live frame must not be emitted"
    );

    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    assert_eq!(
        stream
            .emit(0, EventEditMask::NONE, EventEdits::default())
            .unwrap_err(),
        EventCodecError::new(EventCodecIssue::Order, EVENT_DETAIL_REFERENCE),
        "an emit before any decoded frame must fail"
    );

    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    assert_eq!(
        stream.finish_frame().unwrap_err(),
        EventCodecError::new(EventCodecIssue::State, EVENT_DETAIL_REFERENCE),
        "a finish without a live frame must fail"
    );

    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let _ = stream
        .decode_frame(&body, false)
        .expect("decode first frame");
    assert_eq!(
        stream.emit_value(EventRecord::Start).unwrap_err(),
        EventCodecError::new(EventCodecIssue::Order, EVENT_DETAIL_REFERENCE),
        "a detached value must not overtake a live frame"
    );

    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let _ = stream
        .decode_frame(&body, false)
        .expect("decode first frame");
    assert_eq!(
        stream.decode_frame(&[], false).unwrap_err(),
        EventCodecError::new(EventCodecIssue::Order, EVENT_DETAIL_REFERENCE),
        "a second frame must not arrive before the first is finished"
    );
}

#[test]
fn session_rewrites_a_durable_tool_id_and_name() {
    let mut body = [
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_up","type":"function","function":{"name":"lookup_up","arguments":"{\"pa"}}]}}]}"#,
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
    let mut output = Vec::new();
    session_drive(&mut stream, &body, |stream, frame| {
        for indexed in &frame.records {
            if matches!(indexed.record, EventRecord::ToolStart { .. }) {
                let step = stream
                    .emit(
                        indexed.index,
                        EventEditMask::ID | EventEditMask::NAME,
                        EventEdits {
                            id: Some("call_durable".to_string()),
                            name: Some("lookup_durable".to_string()),
                            ..EventEdits::default()
                        },
                    )
                    .expect("durable tool rewrite");
                assert!(!step.terminal);
                output.extend(step.frames);
            } else {
                output.extend(emit_untouched(stream, indexed));
            }
        }
    });
    let end = stream.end_output().expect("end output");
    output.extend(end.frames);

    let text = String::from_utf8_lossy(&output.concat()).into_owned();
    assert!(text.contains("\"id\":\"call_durable\""), "{text}");
    assert!(text.contains("\"name\":\"lookup_durable\""), "{text}");
    assert!(!text.contains("call_up"), "the source id leaked: {text}");
    assert!(
        !text.contains("lookup_up"),
        "the source name leaked: {text}"
    );
}

fn chat_tool_stream_body() -> Vec<u8> {
    let mut body = [
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":"{\"pa"}}]}}]}"#,
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"x\"}"}}]}}]}"#,
        r#"data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}"#,
        "data: [DONE]",
    ]
    .join("\n\n")
    .into_bytes();
    body.extend_from_slice(b"\n\n");
    body
}

/// Decode session frames until one carries a record selected by `matcher`,
/// emit it once, then emit the same live reference again. Returns the first
/// emission and the rejection. Repeating a structural record must fail before
/// it can allocate a second identity or emit a second structural frame.
fn repeat_session_record(
    mut stream: EventStream,
    body: &[u8],
    matcher: impl Fn(&EventRecord) -> bool,
) -> (EncodeStep, EventCodecError) {
    let mut step = stream.decode_frame(body, true).expect("decode");
    loop {
        match step.outcome {
            DecodeOutcome::Frame(frame) => {
                if let Some(indexed) = frame
                    .records
                    .iter()
                    .find(|indexed| matcher(&indexed.record))
                {
                    let first = stream
                        .emit(indexed.index, EventEditMask::NONE, EventEdits::default())
                        .expect("the first structural emission is valid");
                    let error = stream
                        .emit(indexed.index, EventEditMask::NONE, EventEdits::default())
                        .expect_err("a repeated structural ref must fail");
                    return (first, error);
                }
                stream.finish_frame().expect("finish frame");
            }
            DecodeOutcome::NeedInput => panic!("the session decoder asked for input after EOF"),
            DecodeOutcome::End => panic!("the wanted record was never decoded"),
        }
        step = stream.decode_frame(&[], true).expect("decode queued frame");
    }
}

#[test]
fn session_repeat_rejects_structural_refs_and_allows_delta_splits() {
    type Matcher = fn(&EventRecord) -> bool;
    let body = chat_tool_stream_body();
    let structural: [(&str, Matcher); 4] = [
        ("start", |record| matches!(record, EventRecord::Start)),
        ("tool start", |record| {
            matches!(record, EventRecord::ToolStart { .. })
        }),
        ("block end", |record| {
            matches!(record, EventRecord::BlockEnd { .. })
        }),
        ("finish", |record| {
            matches!(record, EventRecord::Finish { .. })
        }),
    ];
    for (name, matcher) in structural {
        let stream = EventStream::new(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            "client-model",
            "resp",
        );
        let (first, error) = repeat_session_record(stream, &body, matcher);
        assert_eq!(
            error,
            EventCodecError::new(EventCodecIssue::Order, EVENT_DETAIL_REFERENCE),
            "{name}: a repeated structural ref is not a split delta"
        );
        if name == "tool start" {
            let events = encoded_json(&first.frames);
            assert_eq!(
                events
                    .iter()
                    .filter(|event| event["type"] == "response.output_item.added")
                    .count(),
                1,
                "{name}: the rejected repeat emitted a second tool identity: {events:?}"
            );
        }
    }

    // A delta record is the one repeatable kind: the same live ref still
    // becomes two target deltas, and neither call consumes it.
    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    let step = stream.decode_frame(&body, true).expect("decode");
    let DecodeOutcome::Frame(frame) = step.outcome else {
        panic!("no first frame");
    };
    let mut output = Vec::new();
    for indexed in &frame.records {
        match &indexed.record {
            EventRecord::Start | EventRecord::ToolStart { .. } => {
                let encoded = stream
                    .emit(indexed.index, EventEditMask::NONE, EventEdits::default())
                    .expect("structural record emitted once");
                output.extend(encoded.frames);
            }
            EventRecord::ToolArgs { .. } => {
                for piece in ["A", "B"] {
                    let encoded = stream
                        .emit(
                            indexed.index,
                            EventEditMask::TEXT,
                            EventEdits {
                                text: Some(piece.to_string()),
                                ..EventEdits::default()
                            },
                        )
                        .expect("split tool-argument delta");
                    assert!(!encoded.terminal);
                    output.extend(encoded.frames);
                }
            }
            _ => {}
        }
    }
    let events = encoded_json(&output);
    let deltas: Vec<&Value> = events
        .iter()
        .filter(|event| event["type"] == "response.function_call_arguments.delta")
        .collect();
    assert_eq!(deltas.len(), 2, "the delta ref was not split: {deltas:?}");
    assert_eq!(deltas[0]["delta"], "A");
    assert_eq!(deltas[1]["delta"], "B");
}

#[test]
fn session_clean_eof_emits_a_detached_tail_before_the_terminal() {
    let body = chat_stream();
    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        "client-model",
        "resp",
    );
    let mut output = Vec::new();
    session_drive(&mut stream, &body, |stream, frame| {
        for indexed in &frame.records {
            output.extend(emit_untouched(stream, indexed));
        }
    });
    let detached = stream
        .emit_value(EventRecord::Usage(EventUsage {
            input: Some(4),
            output: Some(9),
            ..EventUsage::default()
        }))
        .expect("detached usage tail");
    assert!(!detached.terminal, "a detached tail escaped a terminal");
    output.extend(detached.frames);
    let end = stream.end_output().expect("end output");
    assert!(end.terminal);
    output.extend(end.frames);

    let text = String::from_utf8_lossy(&output.concat()).into_owned();
    let usage = text.find("\"usage\"").expect("detached usage tail");
    let done = text.find("[DONE]").expect("terminal");
    assert!(
        usage < done,
        "the detached tail did not precede the terminal: {text}"
    );
}

#[test]
fn session_abort_does_not_flush_a_deferred_tail() {
    let body = concat!(
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}"#,
        "\n\n",
        r#"data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"wire-a","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}"#,
        "\n\n",
        "data: {\"error\":{\"message\":\"synthetic\",\"type\":\"api_error\"}}\n\n",
    )
    .as_bytes();
    let mut stream = EventStream::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let mut output = Vec::new();
    let mut step = stream.decode_frame(body, false).expect("decode");
    loop {
        match step.outcome {
            DecodeOutcome::Frame(frame) => {
                for indexed in &frame.records {
                    output.extend(emit_untouched(&mut stream, indexed));
                }
                stream.finish_frame().expect("finish frame");
            }
            DecodeOutcome::NeedInput => panic!("decoder asked for input"),
            DecodeOutcome::End => panic!("decoder ended without the upstream error"),
        }
        match stream.decode_frame(&[], false) {
            Ok(next) => step = next,
            Err(error) => {
                assert_eq!(error.issue, EventCodecIssue::UpstreamFailed);
                break;
            }
        }
    }

    let prefix = String::from_utf8_lossy(&output.concat()).into_owned();
    assert!(prefix.contains("content_block_delta"), "{prefix}");
    assert!(
        !prefix.contains("content_block_stop"),
        "the failure flushed a deferred close: {prefix}"
    );
    stream.abort();
    assert_eq!(
        stream.emit_value(EventRecord::Start).unwrap_err().issue,
        EventCodecIssue::UpstreamFailed
    );
    assert_eq!(
        stream.end_output().unwrap_err().issue,
        EventCodecIssue::UpstreamFailed
    );
    let after = String::from_utf8_lossy(&output.concat()).into_owned();
    assert!(
        !after.contains("content_block_stop"),
        "abort flushed a deferred close: {after}"
    );
}

fn responses_phase_tail_body() -> Vec<u8> {
    let message = |phase: &str| {
        json!({
            "type": "message",
            "id": "msg_1",
            "status": "completed",
            "role": "assistant",
            "phase": phase,
            "content": [{"type": "output_text", "text": "Hi", "annotations": []}],
        })
    };
    let events = vec![
        (
            "response.created".to_string(),
            json!({"type": "response.created", "response": {"id": "resp_up", "object": "response", "model": "wire-r", "status": "in_progress", "output": []}}).to_string(),
        ),
        (
            "response.output_item.added".to_string(),
            json!({"type": "response.output_item.added", "output_index": 0, "item": {"type": "message", "id": "msg_1", "status": "in_progress", "role": "assistant", "content": []}}).to_string(),
        ),
        (
            "response.output_text.delta".to_string(),
            json!({"type": "response.output_text.delta", "item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": "Hi"}).to_string(),
        ),
        (
            "response.output_item.done".to_string(),
            json!({"type": "response.output_item.done", "output_index": 0, "item": message("final_answer")}).to_string(),
        ),
        (
            "response.output_item.done".to_string(),
            json!({"type": "response.output_item.done", "output_index": 0, "item": message("commentary")}).to_string(),
        ),
        (
            "response.completed".to_string(),
            json!({"type": "response.completed", "response": {"id": "resp_up", "object": "response", "model": "wire-r", "status": "completed", "output": [message("commentary")]}}).to_string(),
        ),
    ];
    responses_wire(&events)
}

#[test]
fn session_late_phase_does_not_overtake_an_emitted_tail() {
    let body = responses_phase_tail_body();
    let mut stream = EventStream::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    let mut emitted = Vec::new();
    session_drive(&mut stream, &body, |stream, frame| {
        for indexed in &frame.records {
            emitted.extend(emit_untouched(stream, indexed));
        }
    });
    // The source's message text was emitted before the late phase. The native
    // done record is a terminal-owned tail and must not appear in this prefix.
    let prefix = String::from_utf8_lossy(&emitted.concat()).into_owned();
    assert!(prefix.contains("\"delta\":\"Hi\""), "{prefix}");
    assert!(
        !prefix.contains("response.output_item.done"),
        "the terminal-owned done tail was emitted early: {prefix}"
    );

    let end = stream.end_output().expect("end output");
    assert!(end.terminal);
    emitted.extend(end.frames);

    let events = encoded_json(&emitted);
    let done = typed_event(&events, "response.output_item.done");
    assert_eq!(
        done["item"].get("phase"),
        Some(&json!("commentary")),
        "the late phase did not reach the terminal-owned done tail"
    );
    let completed = typed_event(&events, "response.completed");
    assert_eq!(
        completed["response"]["output"][0].get("phase"),
        Some(&json!("commentary")),
        "the authoritative terminal snapshot lost the late phase"
    );

    let text = String::from_utf8_lossy(&emitted.concat()).into_owned();
    let delta = text.find("\"delta\":\"Hi\"").expect("emitted delta");
    let done = text
        .find("response.output_item.done")
        .expect("withheld done");
    let completed = text.find("response.completed").expect("terminal");
    assert!(
        delta < done && done < completed,
        "the late phase overtook prior output: {text}"
    );
}

fn push_sse_json(body: &mut Vec<u8>, event: &str, value: &Value) {
    body.extend_from_slice(b"event: ");
    body.extend_from_slice(event.as_bytes());
    body.extend_from_slice(b"\ndata: ");
    body.extend_from_slice(
        serde_json::to_string(value)
            .expect("a test event serializes")
            .as_bytes(),
    );
    body.extend_from_slice(b"\n\n");
}

/// Messages source with one tool block per argument string. Each argument is
/// split across small `input_json_delta` events so every source event stays
/// inside the existing SSE event bound; the target Responses encoder still
/// retains the complete arguments for its done record and terminal snapshot.
fn messages_tool_args_body(args: &[&str]) -> Vec<u8> {
    let mut body = Vec::new();
    push_sse_json(
        &mut body,
        "message_start",
        &json!({"type": "message_start", "message": {"id": "msg_tools", "model": "wire-m", "role": "assistant", "content": [], "usage": {}}}),
    );
    for (index, args) in args.iter().enumerate() {
        push_sse_json(
            &mut body,
            "content_block_start",
            &json!({"type": "content_block_start", "index": index, "content_block": {"type": "tool_use", "id": format!("call_{index}"), "name": "lookup", "input": {}}}),
        );
        for chunk in args.as_bytes().chunks(64 * 1024) {
            let partial = std::str::from_utf8(chunk).expect("the test argument is ASCII");
            push_sse_json(
                &mut body,
                "content_block_delta",
                &json!({"type": "content_block_delta", "index": index, "delta": {"type": "input_json_delta", "partial_json": partial}}),
            );
        }
        push_sse_json(
            &mut body,
            "content_block_stop",
            &json!({"type": "content_block_stop", "index": index}),
        );
    }
    push_sse_json(
        &mut body,
        "message_delta",
        &json!({"type": "message_delta", "delta": {"stop_reason": "tool_use"}, "usage": {"output_tokens": 1}}),
    );
    push_sse_json(&mut body, "message_stop", &json!({"type": "message_stop"}));
    body
}

/// EOF with several staged target done records and a terminal snapshot whose
/// combined size exceeds one 32 MiB step must drain in bounded steps instead of
/// failing the whole tail. Each piece is a valid step on its own; only the
/// accumulated tail crosses the cap. The success terminal flag belongs to the
/// last step, and no recorded frame may be dropped.
#[test]
fn end_output_splits_staged_done_records_from_a_large_terminal_snapshot() {
    // A raw backslash is two bytes on both JSON wires, so the complete
    // arguments retain 5 + 4 MiB while the done records and terminal snapshot
    // approach twice that size.
    let five_mib = "\\".repeat(5 * 1024 * 1024);
    let four_mib = "\\".repeat(4 * 1024 * 1024);
    let body = messages_tool_args_body(&[&five_mib, &four_mib]);
    let mut stream = EventStream::new(
        Protocol::AnthropicMessages,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    let frames = decode_all(&mut stream, &body, 1024 * 1024);
    let mut output = Vec::new();
    for frame in &frames {
        output.extend(encode_frame(&mut stream, frame, &[]).frames);
    }

    let mut end_steps = Vec::new();
    loop {
        let step = stream
            .end_output()
            .expect("a bounded final drain must not reject an independent valid step");
        assert!(
            step.envelope_len()
                .is_some_and(|len| len <= EVENT_STREAM_MAX_STEP_BYTES),
            "an end step exceeded the bounded envelope: {:?}",
            step.envelope_len()
        );
        let terminal = step.terminal;
        end_steps.push(step);
        if terminal {
            break;
        }
        assert!(end_steps.len() < 8, "end_output did not reach its terminal");
    }

    assert!(
        end_steps.len() > 1,
        "the staged tail must be split across bounded steps"
    );
    assert!(
        end_steps[..end_steps.len() - 1]
            .iter()
            .all(|step| !step.terminal),
        "the success terminal flag leaked onto a non-final step"
    );
    assert!(end_steps.last().expect("the final step").terminal);
    let end_bytes: usize = end_steps.iter().map(EncodeStep::wire_len).sum();
    assert!(
        end_bytes > EVENT_STREAM_MAX_STEP_BYTES,
        "the regression needs a combined tail above one step, got {end_bytes}"
    );
    assert!(
        end_steps[0].semantic,
        "staged done records are real downstream content"
    );

    for step in end_steps {
        output.extend(step.frames);
    }
    let events = encoded_json(&output);
    let completed = events.last().expect("the terminal snapshot is encoded");
    assert_eq!(completed["type"], "response.completed");
    let items = completed["response"]["output"]
        .as_array()
        .expect("the terminal snapshot carries its output array");
    assert_eq!(items.len(), 2, "an item was dropped from the terminal");
    assert!(
        items[0]["arguments"].as_str() == Some(five_mib.as_str()),
        "the first tool arguments changed"
    );
    assert!(
        items[1]["arguments"].as_str() == Some(four_mib.as_str()),
        "the second tool arguments changed"
    );

    let done: Vec<&Value> = events
        .iter()
        .filter(|event| event["type"] == "response.output_item.done")
        .collect();
    assert_eq!(
        done.len(),
        2,
        "each staged done record must appear exactly once"
    );
    assert_eq!(done[0]["output_index"], 0);
    assert_eq!(done[1]["output_index"], 1);
    assert!(
        String::from_utf8_lossy(&output.concat()).contains("response.function_call_arguments.done"),
        "the staged argument-complete records were dropped"
    );
}

#[test]
fn session_invalid_edit_masks_fail_before_emitting() {
    let cases: Vec<(&str, EventEditMask, EventEdits)> = vec![
        (
            "unknown mask bit",
            EventEditMask::from_bits(1 << 15),
            EventEdits::default(),
        ),
        (
            "field does not belong to the record",
            EventEditMask::ID,
            EventEdits::default(),
        ),
        (
            "set bit without a value",
            EventEditMask::TEXT,
            EventEdits::default(),
        ),
        (
            "value without its bit",
            EventEditMask::NONE,
            EventEdits {
                text: Some("x".to_string()),
                ..EventEdits::default()
            },
        ),
        (
            "both set and clear",
            EventEditMask::SIGNATURE | EventEditMask::SIGNATURE_CLEAR,
            EventEdits::default(),
        ),
    ];
    for (name, mask, edits) in cases {
        let body = chat_stream();
        let mut stream = EventStream::new(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            "client-model",
            "resp",
        );
        let step = stream.decode_frame(&body, false).expect("decode");
        let DecodeOutcome::Frame(frame) = step.outcome else {
            panic!("no frame");
        };
        let text = frame
            .records
            .iter()
            .find(|indexed| matches!(indexed.record, EventRecord::Text { .. }))
            .expect("text record");
        assert_eq!(
            stream.emit(text.index, mask, edits).unwrap_err(),
            EventCodecError::new(EventCodecIssue::State, EVENT_DETAIL_EDIT),
            "{name}"
        );
    }
}
