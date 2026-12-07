// SPDX-License-Identifier: Apache-2.0
//! Stream framing and incremental conversion regressions.
//!
//! The cost harness reports the modeled runtime boundary (`ParsedFrame`).
//! These tests add two guards that the report alone does not provide:
//!
//! - SSE framing must not allocate one copy per line, including the direct
//!   relay consumer's one-record-per-push shape, and every line split must
//!   preserve the same event sequence.
//! - The text-delta fast paths for `openai-chat -> openai-responses` and
//!   `anthropic-messages -> openai-chat` must stay at or below five allocating
//!   operations per steady increment and linear amortized growth. The first
//!   increment owns target setup and is bounded separately. The Responses
//!   target retains message text as one contiguous string, so a capacity
//!   doubling can realloc and copy the retained prefix in one increment; the
//!   harness allows that bounded spike instead of requiring per-delta nodes.

mod support;

use serde_json::Value;
use sluice_protocol::cross_stream::{ParsedFrame, StreamTranslator};
use sluice_protocol::sse::{SseDecoder, SseEvent, SseItem};
use sluice_protocol::Protocol;
use support::alloc::{measure, AllocStats, CountingAlloc};
use support::fixture;

#[global_allocator]
static ALLOC: CountingAlloc = CountingAlloc;

fn feed_one(
    translator: &mut StreamTranslator,
    frame: &fixture::Frame,
) -> Result<(usize, usize, bool), String> {
    let step = match frame {
        fixture::Frame::Json(frame) => translator.push(ParsedFrame::Json {
            event: frame.event,
            value: &frame.value,
        }),
        fixture::Frame::Done => translator.push(ParsedFrame::Done),
        fixture::Frame::CleanEof => translator.push(ParsedFrame::CleanEof),
    }
    .map_err(|error| error.to_string())?;
    let mut frame_count = 0;
    let mut wire_bytes = 0;
    let mut terminal = step.terminal;
    wire_bytes += step.wire_len();
    frame_count += step.into_frames().count();
    while let Some(step) = translator.drain().map_err(|error| error.to_string())? {
        terminal |= step.terminal;
        wire_bytes += step.wire_len();
        frame_count += step.into_frames().count();
    }
    Ok((frame_count, wire_bytes, terminal))
}

fn feed_frames(
    translator: &mut StreamTranslator,
    frames: &[fixture::Frame],
) -> Result<(usize, usize, bool), String> {
    let mut frame_count = 0;
    let mut wire_bytes = 0;
    let mut terminal = false;
    for frame in frames {
        let (count, bytes, done) = feed_one(translator, frame)?;
        frame_count += count;
        wire_bytes += bytes;
        terminal |= done;
    }
    Ok((frame_count, wire_bytes, terminal))
}

struct Increment {
    stats: AllocStats,
    output_bytes: usize,
}

fn measure_text_increments(from: Protocol, to: Protocol) -> Vec<Increment> {
    let frames = fixture::stream_frames(from);
    let (start, count) = fixture::stream_delta_scope(from);
    let mut translator = StreamTranslator::new(from, to, fixture::MODEL, "resp_fixture");
    feed_frames(&mut translator, &frames[..start]).expect("prefix converts");
    let mut increments = Vec::with_capacity(count);
    for frame in &frames[start..start + count] {
        let (result, stats) = measure(|| feed_one(&mut translator, frame));
        let (_, output_bytes, _) = result.expect("increment converts");
        increments.push(Increment {
            stats,
            output_bytes,
        });
    }
    increments
}

fn median(values: &mut [u64]) -> u64 {
    values.sort_unstable();
    values.get(values.len() / 2).copied().unwrap_or(0)
}

#[test]
fn text_increments_stay_within_the_round_two_allocation_target() {
    for (from, to) in [
        (Protocol::OpenAiChat, Protocol::OpenAiResponses),
        (Protocol::AnthropicMessages, Protocol::OpenAiChat),
    ] {
        let increments = measure_text_increments(from, to);
        assert_eq!(
            increments.len(),
            fixture::STREAM_DELTAS,
            "{}->{} must measure every text increment",
            from.as_str(),
            to.as_str()
        );

        let mut counts: Vec<u64> = increments.iter().map(|step| step.stats.count).collect();
        assert!(
            median(&mut counts) <= 5,
            "{}->{} median allocations {} exceed 5",
            from.as_str(),
            to.as_str(),
            median(&mut counts)
        );

        let mut growth = 0u64;
        let mut output = 0u64;
        // The Responses target retains the complete message text and grows it
        // geometrically; a doubling reallocates the retained prefix, so its
        // worst increment is not bounded by twice that increment's own output.
        // One full payload copy (with amortized capacity under twice it) is the
        // remaining linear term. On Rust 1.94.0 this fixture measures 2.32x
        // aggregate growth with a 12,741-byte doubling spike.
        let retained = if to == Protocol::OpenAiResponses {
            2 * fixture::STREAM_DELTAS as u64 * fixture::DELTA_BYTES as u64
        } else {
            0
        };
        for (index, step) in increments.iter().enumerate() {
            growth += step.stats.growth_bytes;
            output += step.output_bytes as u64;
            if index == 0 {
                // The first increment also installs the target lifecycle.
                assert!(
                    step.stats.count <= 15,
                    "{}->{} first increment allocated {} operations",
                    from.as_str(),
                    to.as_str(),
                    step.stats.count
                );
                assert!(
                    step.stats.growth_bytes <= 3 * step.output_bytes as u64,
                    "{}->{} first increment growth {} exceeds 3x its {} output bytes",
                    from.as_str(),
                    to.as_str(),
                    step.stats.growth_bytes,
                    step.output_bytes
                );
                continue;
            }
            assert!(
                step.stats.count <= 5,
                "{}->{} increment {index} allocated {} operations",
                from.as_str(),
                to.as_str(),
                step.stats.count
            );
            if retained == 0 {
                assert!(
                    step.stats.growth_bytes <= 2 * step.output_bytes as u64,
                    "{}->{} increment {index} grew {} bytes for {} output bytes",
                    from.as_str(),
                    to.as_str(),
                    step.stats.growth_bytes,
                    step.output_bytes
                );
            }
        }
        assert!(
            growth <= 2 * output + retained,
            "{}->{} text increments grew {} bytes for {} output bytes (retained allowance {retained})",
            from.as_str(),
            to.as_str(),
            growth,
            output
        );
    }
}

fn relay_record(index: usize) -> String {
    format!("event: response.output_text.delta\ndata: {{\"index\":{index}}}\n\n")
}

#[test]
fn relay_framing_does_not_copy_every_line() {
    let records: Vec<String> = (0..64).map(relay_record).collect();
    let mut decoder = SseDecoder::new_relay();
    // The first push resolves the BOM prefix and establishes the reusable
    // pending buffer; both belong to stream setup, not per-record framing.
    let warm = decoder.feed_ordered(records[0].as_bytes());
    assert_eq!(warm.len(), 1);

    let (items, stats) = measure(|| {
        let mut items = Vec::with_capacity(records.len() - 1);
        for record in &records[1..] {
            items.extend(decoder.feed_ordered(record.as_bytes()));
        }
        items
    });
    assert_eq!(items.len(), records.len() - 1);
    assert!(items.iter().all(|item| matches!(item, SseItem::Event(_))));
    // A complete record now costs its event name, its retained data and the
    // returned item vector. Per-line copies or a full-record pending copy
    // would be a fourth and fifth allocation.
    assert!(
        stats.count <= 3 * (records.len() as u64 - 1) + 2,
        "relay framing allocated {} operations for {} complete records",
        stats.count,
        records.len() - 1
    );
}

fn events_after_split(wire: &[u8], split: usize) -> Vec<SseEvent> {
    let mut decoder = SseDecoder::new();
    let mut events = decoder.feed(&wire[..split]);
    events.extend(decoder.feed(&wire[split..]));
    events.extend(decoder.finish());
    events
}

#[test]
fn split_lines_and_crlf_keep_the_same_event_sequence() {
    let wire = b"event: alpha\r\ndata: one\r\ndata: two\r\n\r\ndata: three\n\n: comment\r\n\r\n\
data: {\"ok\":true}\r\ndata: tail"
        .to_vec();
    let expected = events_after_split(&wire, wire.len());
    assert_eq!(
        expected,
        vec![
            SseEvent {
                event: Some("alpha".into()),
                data: "one\ntwo".into(),
            },
            SseEvent {
                event: None,
                data: "three".into(),
            },
            SseEvent {
                event: None,
                data: "{\"ok\":true}\ntail".into(),
            },
        ]
    );
    for split in 0..=wire.len() {
        assert_eq!(
            events_after_split(&wire, split),
            expected,
            "split at byte {split} changed the framed events"
        );
    }
    // A trailing CR at EOF is a line ending, not half of a partial CRLF.
    let mut decoder = SseDecoder::new();
    let mut events = decoder.feed_ordered(b"data: final\r");
    events.extend(decoder.finish_ordered());
    assert_eq!(
        events,
        vec![SseItem::Event(SseEvent {
            event: None,
            data: "final".into(),
        })]
    );

    // It may also complete the blank line that frames an event.
    let mut decoder = SseDecoder::new();
    let mut events = decoder.feed_ordered(b"data: final\r\n\r");
    events.extend(decoder.finish_framed_ordered());
    assert_eq!(
        events,
        vec![SseItem::Event(SseEvent {
            event: None,
            data: "final".into(),
        })]
    );
}

fn chat_delta(content: Value) -> Value {
    serde_json::json!({
        "choices": [{
            "index": 0,
            "delta": {"content": content},
            "finish_reason": null,
        }],
    })
}

fn push_chat(
    translator: &mut StreamTranslator,
    value: Value,
) -> Result<(usize, usize, bool), sluice_protocol::adapter::AdapterError> {
    let step = translator.push(ParsedFrame::Json {
        event: None,
        value: &value,
    })?;
    let mut frames = step.into_frames().collect::<Vec<_>>();
    let mut terminal = false;
    while let Some(step) = translator.drain()? {
        terminal |= step.terminal;
        frames.extend(step.into_frames());
    }
    Ok((
        frames.len(),
        frames.iter().map(|frame| frame.len()).sum(),
        terminal,
    ))
}

#[test]
fn chat_text_fast_path_preserves_generic_validation() {
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "build",
        "resp",
    );
    push_chat(
        &mut translator,
        serde_json::json!({"choices": [{"index": 0, "delta": {"role": "assistant"}}]}),
    )
    .expect("role frame");
    push_chat(&mut translator, chat_delta("a".into())).expect("first text delta");

    // A duplicate key is resolved by the runtime's parsed `Value` before this
    // boundary; the fast path must use the parsed value rather than re-parse.
    let duplicate: Value =
        serde_json::from_str(r#"{"choices":[{"index":0,"delta":{"content":"first","content":"last"},"finish_reason":null}]}"#)
            .expect("duplicate JSON parses at the runtime boundary");
    push_chat(&mut translator, duplicate).expect("parsed duplicate delta");

    // Every non-fast-path shape still follows the general validator.
    let mut invalid_role = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "build",
        "resp",
    );
    push_chat(
        &mut invalid_role,
        serde_json::json!({"choices": [{"index": 0, "delta": {"role": "assistant"}}]}),
    )
    .expect("role frame");
    let error = push_chat(
        &mut invalid_role,
        serde_json::json!({"choices": [{"index": 0, "delta": {"content": "x", "role": "user"}}]}),
    )
    .expect_err("a wrong role must not take the fast path");
    assert!(error.to_string().contains("role is not assistant"));

    let mut wrong_type = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "build",
        "resp",
    );
    push_chat(
        &mut wrong_type,
        serde_json::json!({"choices": [{"index": 0, "delta": {"role": "assistant"}}]}),
    )
    .expect("role frame");
    let error = push_chat(&mut wrong_type, chat_delta(serde_json::json!(7)))
        .expect_err("non-string content must not take the fast path");
    assert!(error.to_string().contains("content must be a string"));

    // Usage on the delta frame must still be observed, and a described finish
    // must still be followed by the target terminal.
    let mut with_usage = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "build",
        "resp",
    );
    push_chat(
        &mut with_usage,
        serde_json::json!({"choices": [{"index": 0, "delta": {"role": "assistant"}}]}),
    )
    .expect("role frame");
    let usage_delta = serde_json::json!({
        "choices": [{"index": 0, "delta": {"content": "u"}, "finish_reason": null}],
        "usage": {"prompt_tokens": 1, "completion_tokens": 1},
    });
    push_chat(&mut with_usage, usage_delta).expect("usage delta");
    push_chat(
        &mut with_usage,
        serde_json::json!({"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]}),
    )
    .expect("finish");
    let translated = with_usage
        .push(ParsedFrame::Done)
        .expect("chat DONE terminal");
    let mut terminal_frames = translated.into_frames().collect::<Vec<_>>();
    while let Some(step) = with_usage.drain().expect("terminal drain") {
        terminal_frames.extend(step.into_frames());
    }
    let terminal = terminal_frames
        .iter()
        .find(|frame| frame.starts_with(b"event: response.completed\n"))
        .expect("target terminal");
    let terminal = String::from_utf8_lossy(terminal);
    let data = terminal
        .split_once("data: ")
        .expect("terminal frame keeps its SSE data field")
        .1
        .trim_end();
    let terminal: Value = serde_json::from_str(data).expect("terminal frame is JSON");
    assert_eq!(
        terminal.pointer("/response/usage/input_tokens"),
        Some(&Value::from(1))
    );
}

#[test]
fn escaped_text_matches_the_general_json_encoder() {
    let mut decoder = SseDecoder::new();
    let text = "quote \" slash \\ newline \n tab \t control \u{1} snowman \u{2603}";
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "build",
        "resp",
    );
    push_chat(
        &mut translator,
        serde_json::json!({"choices": [{"index": 0, "delta": {"role": "assistant"}}]}),
    )
    .expect("role frame");
    let step = translator
        .push(ParsedFrame::Json {
            event: None,
            value: &chat_delta(text.into()),
        })
        .expect("escaped delta");
    let mut frames = step.into_frames().collect::<Vec<_>>();
    while let Some(step) = translator.drain().expect("drain") {
        frames.extend(step.into_frames());
    }
    let mut value: Option<Value> = None;
    for frame in frames {
        for event in decoder.feed(&frame) {
            let parsed: Value = serde_json::from_str(&event.data).expect("delta JSON");
            if parsed.get("type").and_then(Value::as_str) == Some("response.output_text.delta") {
                value = Some(parsed);
            }
        }
    }
    assert_eq!(
        value
            .expect("text delta event")
            .get("delta")
            .and_then(Value::as_str),
        Some(text)
    );
}

/// The Responses target retains message text until it closes the item. That
/// ledger must charge the exact payload, so the accepted ceiling cannot depend
/// on how the source split the same text into deltas. Retaining delta-sized
/// chunks with per-fragment bookkeeping moved the 16 MiB ceiling with the
/// partition: 256 chat deltas of 65,500 bytes were refused even though the
/// payload was the same 16,768,000 bytes that a two-way split could retain.
#[test]
fn responses_text_retention_is_partition_independent() {
    // Mirrors `MAX_RETAINED_BYTES` in the encoder; this integration test only
    // observes the resulting ceiling through the public translator.
    const RETAINED_LIMIT: usize = 16 * 1024 * 1024;
    const CHUNK: usize = 65_500;
    const CHUNKS: usize = 256;
    const FINE_CHUNK: usize = CHUNK / 2;
    // 16,768,000 payload bytes: the shape that used to stop at delta 256 only
    // because the ledger charged 40 bytes per retained fragment.
    const PAYLOAD: usize = CHUNK * CHUNKS;

    let mut coarse = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "build",
        "resp",
    );
    for index in 0..CHUNKS {
        push_chat(&mut coarse, chat_delta("x".repeat(CHUNK).into())).unwrap_or_else(|error| {
            panic!("coarse delta {index} of {CHUNKS} was refused before the cap: {error}")
        });
    }

    let mut fine = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "build",
        "resp",
    );
    for index in 0..(PAYLOAD / FINE_CHUNK) {
        push_chat(&mut fine, chat_delta("x".repeat(FINE_CHUNK).into())).unwrap_or_else(|error| {
            panic!(
                "fine delta {index} of {} was refused before the cap: {error}",
                PAYLOAD / FINE_CHUNK
            )
        });
    }

    // Both translators have retained the same payload. One-byte deltas now
    // walk them to the exact ceiling; the delta that crosses it must still
    // report the retained-state refusal, and the accepted byte count must not
    // depend on the earlier partition.
    let fill_until_refused = |translator: &mut StreamTranslator| {
        let mut accepted = 0usize;
        loop {
            match push_chat(translator, chat_delta("x".into())) {
                Ok(_) => accepted += 1,
                Err(error) => {
                    assert!(
                        error.to_string().contains("stream retained too much state"),
                        "the first delta over the cap must keep the old diagnostic: {error}"
                    );
                    return accepted;
                }
            }
        }
    };
    let coarse_extra = fill_until_refused(&mut coarse);
    let fine_extra = fill_until_refused(&mut fine);
    assert!(
        coarse_extra > 0,
        "the payload must leave room below the cap"
    );
    assert_eq!(
        coarse_extra, fine_extra,
        "the accepted ceiling moved with the delta partition"
    );
    let gap = RETAINED_LIMIT
        .checked_sub(PAYLOAD + coarse_extra)
        .expect("every accepted byte stays under the cap");
    assert!(
        gap <= 256,
        "the fill must stop only at the fixed per-item charge, not per delta; {gap} bytes stayed free"
    );
}

#[test]
fn messages_text_fast_path_preserves_generic_validation() {
    let start = serde_json::json!({"type": "message_start", "message": {"id": "m", "usage": {}}});
    let block = serde_json::json!({"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}});
    let text_delta = |text: Value| serde_json::json!({"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": text}});
    let mut translator = StreamTranslator::new(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        "build",
        "resp",
    );
    let push = |translator: &mut StreamTranslator, value: Value| {
        translator
            .push(ParsedFrame::Json {
                event: value.get("type").and_then(Value::as_str),
                value: &value,
            })
            .map(|_| ())
    };
    push(&mut translator, start).expect("message start");
    push(&mut translator, block).expect("block start");
    let step = translator
        .push(ParsedFrame::Json {
            event: Some("content_block_delta"),
            value: &text_delta("ok".into()),
        })
        .expect("text delta");
    let mut frames = step.into_frames().collect::<Vec<_>>();
    while let Some(step) = translator.drain().expect("drain") {
        frames.extend(step.into_frames());
    }
    let mut sse = SseDecoder::new();
    let mut text = String::new();
    for frame in frames {
        for event in sse.feed(&frame) {
            let value: Value = serde_json::from_str(&event.data).expect("chat JSON");
            if let Some(content) = value
                .pointer("/choices/0/delta/content")
                .and_then(Value::as_str)
            {
                text.push_str(content);
            }
        }
    }
    assert_eq!(text, "ok", "the fast path must forward the message text");

    let mut wrong_type = StreamTranslator::new(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        "build",
        "resp",
    );
    push(
        &mut wrong_type,
        serde_json::json!({"type": "message_start", "message": {"id": "m", "usage": {}}}),
    )
    .expect("message start");
    push(&mut wrong_type, serde_json::json!({"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}})).expect("block start");
    let error = push(&mut wrong_type, text_delta(serde_json::json!(1)))
        .expect_err("non-string text must not take the fast path");
    assert!(error.to_string().contains("text must be a string"));

    let mut wrong_index = StreamTranslator::new(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        "build",
        "resp",
    );
    push(
        &mut wrong_index,
        serde_json::json!({"type": "message_start", "message": {"id": "m", "usage": {}}}),
    )
    .expect("message start");
    push(&mut wrong_index, serde_json::json!({"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}})).expect("block start");
    let error = push(
        &mut wrong_index,
        serde_json::json!({"type": "content_block_delta", "index": 9, "delta": {"type": "text_delta", "text": "x"}}),
    )
    .expect_err("an unknown block index must not take the fast path");
    assert!(error.to_string().contains("not open"));
}

#[test]
fn split_sse_lines_feed_the_same_translator_events() {
    let wire = concat!(
        "event: response.created\n",
        "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"in_progress\",\"output\":[]}}\n\n",
        "event: response.output_item.added\n",
        "data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg\",\"role\":\"assistant\",\"content\":[]}}\n\n",
        "event: response.content_part.added\n",
        "data: {\"type\":\"response.content_part.added\",\"item_id\":\"msg\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[]}}\n\n",
        "event: response.output_text.delta\n",
        "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg\",\"output_index\":0,\"content_index\":0,\"delta\":\"split text\"}\n\n"
    );
    let collected = |split: usize| {
        let mut decoder = SseDecoder::new();
        let mut decoder_events = decoder.feed(&wire.as_bytes()[..split]);
        decoder_events.extend(decoder.feed(&wire.as_bytes()[split..]));
        decoder_events.extend(decoder.finish());
        let mut translator =
            StreamTranslator::new(Protocol::OpenAiResponses, Protocol::OpenAiChat, "m", "r");
        let mut out = Vec::new();
        for event in decoder_events {
            let value: Value = serde_json::from_str(&event.data).expect("event JSON");
            let step = translator
                .push(ParsedFrame::Json {
                    event: event.event.as_deref(),
                    value: &value,
                })
                .expect("split frame converts");
            out.extend(step.into_frames());
            while let Some(step) = translator.drain().expect("split drain") {
                out.extend(step.into_frames());
            }
        }
        out
    };
    let expected = collected(wire.len());
    let expected: Vec<Vec<u8>> = expected
        .iter()
        .map(|frame| normalize_time_fields(frame))
        .collect();
    for split in 0..=wire.len() {
        let actual: Vec<Vec<u8>> = collected(split)
            .iter()
            .map(|frame| normalize_time_fields(frame))
            .collect();
        assert_eq!(actual, expected, "split at byte {split}");
    }
}

/// A translator reads `created` from the system clock when it is constructed,
/// so two split results can observe adjacent seconds. Normalize only those
/// wall-clock decimals; every other byte of a frame still compares exactly.
fn normalize_time_fields(frame: &[u8]) -> Vec<u8> {
    const TIME_KEYS: [&[u8]; 2] = [b"\"created\":", b"\"created_at\":"];
    let mut out = Vec::with_capacity(frame.len());
    let mut index = 0;
    while index < frame.len() {
        let Some(key) = TIME_KEYS
            .iter()
            .find(|key| frame[index..].starts_with(key) && !is_escaped(frame, index))
        else {
            out.push(frame[index]);
            index += 1;
            continue;
        };
        out.extend_from_slice(key);
        index += key.len();
        let digits = frame[index..]
            .iter()
            .take_while(|byte| byte.is_ascii_digit())
            .count();
        if digits > 0 {
            out.push(b'0');
            index += digits;
        }
    }
    out
}

fn is_escaped(frame: &[u8], index: usize) -> bool {
    let mut backslashes = 0;
    let mut cursor = index;
    while cursor > 0 && frame[cursor - 1] == b'\\' {
        backslashes += 1;
        cursor -= 1;
    }
    backslashes % 2 == 1
}
