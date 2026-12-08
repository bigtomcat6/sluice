// SPDX-License-Identifier: Apache-2.0
//! Stream framing and incremental conversion regressions.
//!
//! The cost harness reports the modeled runtime boundary (`ParsedFrame`).
//! These tests add guards that the report alone does not provide:
//!
//! - SSE framing must not allocate one copy per line, including the direct
//!   relay consumer's one-record-per-push shape, and every line split must
//!   preserve the same event sequence.
//! - The text-delta fast paths are guarded per direction: `openai-chat ->
//!   openai-responses` and `anthropic-messages -> openai-chat` stay at or
//!   below five allocating operations per steady increment, `openai-chat ->
//!   anthropic-messages` at most eight on the first text increment and at most
//!   three on every steady increment, and `openai-responses -> openai-chat`
//!   at most four on a warmed steady window.
//!   The first increment owns target setup and is bounded separately. The
//!   Responses target retains message text as one contiguous string, so a
//!   capacity doubling can realloc and copy the retained prefix in one
//!   increment; the harness allows that bounded spike instead of requiring
//!   per-delta nodes. The Responses source also retains its full text for
//!   completion validation; the warmed steady guard covers per-delta work, and
//!   the retained expansion itself is deliberately left to a retained-state
//!   budget.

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
    output_frames: usize,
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
        let (output_frames, output_bytes, _) = result.expect("increment converts");
        increments.push(Increment {
            stats,
            output_frames,
            output_bytes,
        });
    }
    increments
}

fn median(values: &mut [u64]) -> u64 {
    values.sort_unstable();
    values.get(values.len() / 2).copied().unwrap_or(0)
}

/// A pinned `(frames, bytes)` mapping for one text increment position.
type FrameBytes = (usize, usize);

/// One retained-text fixture row: source, target, and the total, first and
/// last `(frames, bytes)` mappings that keep the measured workload from
/// shrinking.
type TextPair = (Protocol, Protocol, FrameBytes, FrameBytes, FrameBytes);

/// Every one of the 160 text source increments in each retained-text pair must
/// stay within twice the bytes it actually emits on the wire.
///
/// The scope is the whole `push` plus every `drain` of one source text event,
/// and the denominator is the exact sum of the emitted frame lengths, so a
/// `sequence_number` digit or an extra close frame is charged to the same
/// increment that pays for it. `stats.bytes` is the full allocating volume: it
/// counts every `alloc` and the complete `new_size` of every `realloc`, and it
/// is not reduced by frees, shrinking reallocations or a warmed capacity.
/// There is no first/lifecycle exemption: the first text increment and any
/// increment that crosses an item or part boundary are measured like the rest.
/// Lifecycle setup is fed before every measured scope, and terminal frames are
/// never part of the text denominator; neither lifecycle nor terminal fan-out
/// is required to meet this ratio.
///
/// The emitted totals below are pinned from `ea1f47f` so a later change cannot
/// shrink the measured workload by dropping an increment, a fan-out frame or a
/// byte of payload. On pristine `ea1f47f` every pair has nine violating
/// increments; the worst is increment 128 with 25,029 full bytes for 261
/// emitted wire bytes (`openai-chat -> openai-responses` and
/// `anthropic-messages -> openai-responses`) and 25,052 full bytes for 268
/// emitted wire bytes (`openai-responses -> openai-chat`).
#[test]
fn retained_text_increments_stay_within_twice_the_emitted_wire_bytes() {
    // (from, to, (frames, bytes), first (frames, bytes), last (frames, bytes))
    let pairs: [TextPair; 3] = [
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            (164, 42_511),
            (5, 1_112),
            (1, 261),
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            (160, 41_658),
            (1, 259),
            (1, 261),
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            (160, 42_880),
            (1, 268),
            (1, 268),
        ),
    ];

    let mut violation_count = 0usize;
    let mut details: Vec<String> = Vec::new();
    let mut worst: Option<(Protocol, Protocol, usize, u64, u64)> = None;
    for (from, to, (expected_frames, expected_bytes), first, last) in pairs {
        let increments = measure_text_increments(from, to);
        assert_eq!(
            increments.len(),
            fixture::STREAM_DELTAS,
            "{}->{} must measure every text increment",
            from.as_str(),
            to.as_str()
        );
        let frames: usize = increments.iter().map(|step| step.output_frames).sum();
        let bytes: usize = increments.iter().map(|step| step.output_bytes).sum();
        assert_eq!(
            (frames, bytes),
            (expected_frames, expected_bytes),
            "{}->{} emitted mapping changed from the ea1f47f totals",
            from.as_str(),
            to.as_str()
        );
        assert_eq!(
            (increments[0].output_frames, increments[0].output_bytes),
            first,
            "{}->{} first text increment mapping changed",
            from.as_str(),
            to.as_str()
        );
        assert_eq!(
            (
                increments[increments.len() - 1].output_frames,
                increments[increments.len() - 1].output_bytes,
            ),
            last,
            "{}->{} last text increment mapping changed",
            from.as_str(),
            to.as_str()
        );

        for (index, step) in increments.iter().enumerate() {
            let emitted = step.output_bytes as u64;
            let allocated = step.stats.bytes;
            if allocated <= 2 * emitted {
                continue;
            }
            violation_count += 1;
            // Keep the exact worst increment even when a later one is only
            // slightly smaller, and report the first few alongside it.
            let better = worst.is_none_or(|(_, _, _, worst_bytes, worst_output)| {
                allocated * worst_output > worst_bytes * emitted
            });
            if better {
                worst = Some((from, to, index, allocated, emitted));
            }
            if details.len() < 4 {
                details.push(format!(
                    "{}->{} increment {index}: {allocated} full bytes for {emitted} emitted bytes",
                    from.as_str(),
                    to.as_str()
                ));
            }
        }
    }

    let worst = match worst {
        Some((from, to, index, allocated, emitted)) => format!(
            "{}->{} increment {index}: {allocated} full bytes for {emitted} emitted bytes",
            from.as_str(),
            to.as_str()
        ),
        None => "none".to_string(),
    };
    assert_eq!(
        violation_count, 0,
        "text increments exceeded twice their emitted wire bytes; {violation_count} violations, \
         worst {worst}; first: {details:?}"
    );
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

/// The Messages target writes hot delta frames and block starts directly. They
/// must stay byte-identical to the sorted value encoder, including escaping and
/// the tool identity, so a client sees no framing change from the faster path.
#[test]
fn messages_target_direct_frames_match_sorted_json() {
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "build",
        "resp_fixture",
    );
    let mut frames = translated_frames(
        &mut translator,
        None,
        &serde_json::json!({"choices": [{"index": 0, "delta": {"role": "assistant"}, "finish_reason": null}]}),
    );
    let thinking = "pull \" quote \\ slash \n \t \u{1} \u{2603}";
    frames.extend(translated_frames(
        &mut translator,
        None,
        &serde_json::json!({"choices": [{"index": 0, "delta": {"reasoning_content": thinking}, "finish_reason": null}]}),
    ));
    let text = "push \" quote \\ slash \n \t \u{1} \u{2603}";
    frames.extend(translated_frames(
        &mut translator,
        None,
        &serde_json::json!({"choices": [{"index": 0, "delta": {"content": text}, "finish_reason": null}]}),
    ));
    frames.extend(translated_frames(
        &mut translator,
        None,
        &serde_json::json!({
            "choices": [{"index": 0, "delta": {"tool_calls": [{
                "index": 0,
                "id": "call_a",
                "type": "function",
                "function": {"name": "read", "arguments": "{\"x\":1}"},
            }]}, "finish_reason": null}],
        }),
    ));
    frames.extend(translated_frames(
        &mut translator,
        None,
        &serde_json::json!({"choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}]}),
    ));
    frames.extend(translated_frames(
        &mut translator,
        None,
        &serde_json::json!({"choices": [], "usage": {"prompt_tokens": 1, "completion_tokens": 2}}),
    ));

    for frame in &frames {
        if frame_body(frame) != "[DONE]" {
            let _: Value = serde_json::from_str(frame_body(frame)).expect("Messages frame is JSON");
        }
    }

    let expected = [
        "event: message_start\ndata: {\"message\":{\"content\":[],\"id\":\"resp_fixture\",\"model\":\"build\",\"role\":\"assistant\",\"stop_reason\":null,\"stop_sequence\":null,\"type\":\"message\",\"usage\":{}},\"type\":\"message_start\"}\n\n".to_string(),
        "event: content_block_start\ndata: {\"content_block\":{\"signature\":\"\",\"thinking\":\"\",\"type\":\"thinking\"},\"index\":0,\"type\":\"content_block_start\"}\n\n".to_string(),
        format!(
            "event: content_block_delta\ndata: {{\"delta\":{{\"thinking\":{},\"type\":\"thinking_delta\"}},\"index\":0,\"type\":\"content_block_delta\"}}\n\n",
            serde_json::to_string(thinking).expect("thinking JSON"),
        ),
        "event: content_block_start\ndata: {\"content_block\":{\"text\":\"\",\"type\":\"text\"},\"index\":1,\"type\":\"content_block_start\"}\n\n".to_string(),
        format!(
            "event: content_block_delta\ndata: {{\"delta\":{{\"text\":{},\"type\":\"text_delta\"}},\"index\":1,\"type\":\"content_block_delta\"}}\n\n",
            serde_json::to_string(text).expect("text JSON"),
        ),
        "event: content_block_start\ndata: {\"content_block\":{\"id\":\"call_a\",\"input\":{},\"name\":\"read\",\"type\":\"tool_use\"},\"index\":2,\"type\":\"content_block_start\"}\n\n".to_string(),
        format!(
            "event: content_block_delta\ndata: {{\"delta\":{{\"partial_json\":{},\"type\":\"input_json_delta\"}},\"index\":2,\"type\":\"content_block_delta\"}}\n\n",
            serde_json::to_string("{\"x\":1}").expect("arguments JSON"),
        ),
    ];
    for frame in expected {
        assert!(
            frames.iter().any(|actual| actual == frame.as_bytes()),
            "missing exact Messages frame {frame:?}"
        );
    }
}

/// The source role record emits `message_start`, and the first Chat text delta
/// keeps the block start and the delta in wire order. Direct writes and inline
/// block state must keep every byte of that fixed phase layout.
#[test]
fn messages_target_first_text_keeps_lifecycle_bytes_and_order() {
    let frames = fixture::stream_frames(Protocol::OpenAiChat);
    let (start, _) = fixture::stream_delta_scope(Protocol::OpenAiChat);
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        fixture::MODEL,
        "resp_fixture",
    );
    let mut actual = Vec::new();
    for frame in &frames[..start] {
        let fixture::Frame::Json(frame) = frame else {
            panic!("Chat lifecycle frame is JSON");
        };
        actual.extend(translated_frames(
            &mut translator,
            frame.event,
            &frame.value,
        ));
    }
    let fixture::Frame::Json(frame) = &frames[start] else {
        panic!("first text delta is a JSON frame");
    };
    let text = frame.value["choices"][0]["delta"]["content"]
        .as_str()
        .expect("fixture text delta carries content");
    actual.extend(translated_frames(
        &mut translator,
        frame.event,
        &frame.value,
    ));

    let message_start = format!(
        "event: message_start\ndata: {}\n\n",
        serde_json::to_string(&serde_json::json!({
            "type": "message_start",
            "message": {
                "id": "resp_fixture",
                "type": "message",
                "role": "assistant",
                "model": fixture::MODEL,
                "content": [],
                "stop_reason": null,
                "stop_sequence": null,
                "usage": {},
            }
        }))
        .expect("message start JSON"),
    );
    let block_start = format!(
        "event: content_block_start\ndata: {}\n\n",
        serde_json::to_string(&serde_json::json!({
            "type": "content_block_start",
            "index": 0,
            "content_block": {"type": "text", "text": ""},
        }))
        .expect("block start JSON"),
    );
    let text_delta = format!(
        "event: content_block_delta\ndata: {}\n\n",
        serde_json::to_string(&serde_json::json!({
            "type": "content_block_delta",
            "index": 0,
            "delta": {"type": "text_delta", "text": text},
        }))
        .expect("text delta JSON"),
    );
    assert_eq!(
        actual,
        vec![
            message_start.into_bytes(),
            block_start.into_bytes(),
            text_delta.into_bytes(),
        ]
    );
}

/// The Chat target writes thinking and tool chunks directly. Their identities
/// must not be cloned into a value tree, and their member order must stay the
/// sorted order the value encoder emitted.
#[test]
fn chat_target_direct_chunks_match_sorted_json() {
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        "build",
        "resp_fixture",
    );
    let mut frames = translated_frames(
        &mut translator,
        Some("response.created"),
        &serde_json::json!({"type": "response.created", "response": {"id": "r", "object": "response", "model": "build", "status": "in_progress", "output": []}}),
    );
    let thinking = "think \" quote \\ slash \n \t \u{1} \u{2603}";
    frames.extend(translated_frames(
        &mut translator,
        Some("response.output_item.added"),
        &serde_json::json!({"type": "response.output_item.added", "output_index": 0, "item": {"type": "reasoning", "id": "rs_1", "summary": [], "content": []}}),
    ));
    frames.extend(translated_frames(
        &mut translator,
        Some("response.reasoning_summary_text.delta"),
        &serde_json::json!({"type": "response.reasoning_summary_text.delta", "item_id": "rs_1", "output_index": 0, "summary_index": 0, "delta": thinking}),
    ));
    frames.extend(translated_frames(
        &mut translator,
        Some("response.output_item.done"),
        &serde_json::json!({"type": "response.output_item.done", "output_index": 0, "item": {"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": thinking}], "content": []}}),
    ));
    frames.extend(translated_frames(
        &mut translator,
        Some("response.output_item.added"),
        &serde_json::json!({"type": "response.output_item.added", "output_index": 1, "item": {"type": "function_call", "id": "fc_1", "call_id": "call_a", "name": "read", "arguments": ""}}),
    ));
    frames.extend(translated_frames(
        &mut translator,
        Some("response.function_call_arguments.delta"),
        &serde_json::json!({"type": "response.function_call_arguments.delta", "item_id": "fc_1", "output_index": 1, "delta": "{\"x\":1}"}),
    ));
    frames.extend(translated_frames(
        &mut translator,
        Some("response.function_call_arguments.done"),
        &serde_json::json!({"type": "response.function_call_arguments.done", "item_id": "fc_1", "output_index": 1, "arguments": "{\"x\":1}"}),
    ));
    frames.extend(translated_frames(
        &mut translator,
        Some("response.completed"),
        &serde_json::json!({"type": "response.completed", "response": {"id": "r", "object": "response", "model": "build", "status": "completed", "output": []}}),
    ));

    let created = serde_json::from_str::<Value>(frame_body(&frames[0])).expect("start JSON")
        ["created"]
        .as_i64()
        .expect("created");

    for frame in &frames {
        if frame_body(frame) != "[DONE]" {
            let _: Value = serde_json::from_str(frame_body(frame)).expect("Chat frame is JSON");
        }
    }

    let wrap = |delta: String, finish: &str| {
        format!(
            "data: {{\"choices\":[{{\"delta\":{delta},\"finish_reason\":{finish},\"index\":0}}],\"created\":{created},\"id\":\"resp_fixture\",\"model\":\"build\",\"object\":\"chat.completion.chunk\"}}\n\n"
        )
    };
    let expected = [
        wrap(
            format!(
                "{{\"reasoning_content\":{}}}",
                serde_json::to_string(thinking).expect("thinking JSON"),
            ),
            "null",
        ),
        wrap(
            "{\"tool_calls\":[{\"function\":{\"arguments\":\"\",\"name\":\"read\"},\"id\":\"call_a\",\"index\":0,\"type\":\"function\"}]}".to_string(),
            "null",
        ),
        wrap(
            format!(
                "{{\"tool_calls\":[{{\"function\":{{\"arguments\":{}}},\"index\":0}}]}}",
                serde_json::to_string("{\"x\":1}").expect("arguments JSON"),
            ),
            "null",
        ),
        wrap("{}".to_string(), "\"tool_calls\""),
    ];
    for frame in expected {
        assert!(
            frames.iter().any(|actual| actual == frame.as_bytes()),
            "missing exact Chat frame {frame:?}"
        );
    }
}

/// A first delta for a head block must keep the public step split: the source
/// role record installs `message_start` (not semantic), the first segment
/// `push` installs the block start (not semantic), and the next `drain` returns
/// the delta (semantic). The runtime commits on `semantic`, so folding the
/// delta into the push would change observable behavior even though the
/// concatenated wire bytes match.
#[test]
fn messages_target_first_segment_keeps_push_and_drain_boundaries() {
    for (key, block_type, delta_type, text) in [
        ("content", "text", "text_delta", "first text"),
        (
            "reasoning_content",
            "thinking",
            "thinking_delta",
            "first thought",
        ),
    ] {
        let mut translator = StreamTranslator::new(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            "build",
            "resp_fixture",
        );
        // The source role record installs the single `message_start`; it is a
        // lifecycle step and must not commit the stream.
        let started = translator
            .push(ParsedFrame::Json {
                event: None,
                value: &serde_json::json!({"choices": [{"index": 0, "delta": {"role": "assistant"}, "finish_reason": null}]}),
            })
            .expect("role segment converts");
        assert!(
            !started.semantic,
            "{key}: lifecycle start alone must not commit"
        );
        assert!(!started.terminal);
        let started_frames: Vec<Value> = started
            .into_frames()
            .map(|frame| serde_json::from_str(frame_body(&frame)).expect("Messages frame JSON"))
            .collect();
        assert_eq!(
            started_frames.len(),
            1,
            "{key}: the role push carries only message_start"
        );
        assert_eq!(started_frames[0]["type"], "message_start");
        assert!(
            translator.drain().expect("empty drain succeeds").is_none(),
            "{key}: the role push is the whole lifecycle step"
        );

        let mut delta = serde_json::Map::new();
        delta.insert(key.to_string(), Value::String(text.to_string()));
        let value = serde_json::json!({
            "choices": [{"index": 0, "delta": Value::Object(delta), "finish_reason": null}],
        });
        let pushed = translator
            .push(ParsedFrame::Json {
                event: None,
                value: &value,
            })
            .expect("first segment converts");
        assert!(!pushed.semantic, "{key}: block start alone must not commit");
        assert!(!pushed.terminal);
        let pushed_frames: Vec<Value> = pushed
            .into_frames()
            .map(|frame| serde_json::from_str(frame_body(&frame)).expect("Messages frame JSON"))
            .collect();
        assert_eq!(
            pushed_frames.len(),
            1,
            "{key}: push carries the block start"
        );
        assert_eq!(pushed_frames[0]["type"], "content_block_start");
        assert_eq!(pushed_frames[0]["content_block"]["type"], block_type);
        assert_eq!(pushed_frames[0]["index"], 0);

        let drained = translator
            .drain()
            .expect("drain succeeds")
            .expect("the first segment drains separately");
        assert!(drained.semantic, "{key}: the delta is the commit");
        assert!(!drained.terminal);
        let drained_frames: Vec<Value> = drained
            .into_frames()
            .map(|frame| serde_json::from_str(frame_body(&frame)).expect("Messages frame JSON"))
            .collect();
        assert_eq!(drained_frames.len(), 1, "{key}: one delta frame drains");
        assert_eq!(drained_frames[0]["type"], "content_block_delta");
        assert_eq!(drained_frames[0]["index"], 0);
        assert_eq!(drained_frames[0]["delta"]["type"], delta_type);
        assert_eq!(drained_frames[0]["delta"][block_type], text);
        assert!(
            translator.drain().expect("empty drain succeeds").is_none(),
            "{key}: the first segment is the last queued step"
        );
    }

    // A source frame that carries both the first text and the finish reason
    // without a prior role still exposes `message_start`, the block start, the
    // delta and the block close as separate steps: the start record is absent,
    // so the fixed phase layout installs `message_start` from the source start
    // event before the first block.
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "build",
        "resp_fixture",
    );
    let pushed = translator
        .push(ParsedFrame::Json {
            event: None,
            value: &serde_json::json!({
                "choices": [{
                    "index": 0,
                    "delta": {"content": "done"},
                    "finish_reason": "stop",
                }],
            }),
        })
        .expect("first text and finish convert");
    assert!(!pushed.semantic);
    let pushed: Vec<Value> = pushed
        .into_frames()
        .map(|frame| serde_json::from_str(frame_body(&frame)).expect("Messages frame JSON"))
        .collect();
    assert_eq!(pushed.len(), 1);
    assert_eq!(pushed[0]["type"], "message_start");
    let block = translator
        .drain()
        .expect("drain succeeds")
        .expect("the block start drains separately");
    assert!(!block.semantic);
    let block: Vec<Value> = block
        .into_frames()
        .map(|frame| serde_json::from_str(frame_body(&frame)).expect("Messages frame JSON"))
        .collect();
    assert_eq!(block.len(), 1);
    assert_eq!(block[0]["type"], "content_block_start");
    assert_eq!(block[0]["index"], 0);
    let delta = translator
        .drain()
        .expect("drain succeeds")
        .expect("the delta drains separately");
    assert!(delta.semantic);
    assert_eq!(delta.into_frames().count(), 1);
    let close = translator
        .drain()
        .expect("drain succeeds")
        .expect("the block close drains separately");
    assert!(!close.semantic);
    let close: Vec<Value> = close
        .into_frames()
        .map(|frame| serde_json::from_str(frame_body(&frame)).expect("Messages frame JSON"))
        .collect();
    assert_eq!(close.len(), 1);
    assert_eq!(close[0]["type"], "content_block_stop");
    assert_eq!(close[0]["index"], 0);
    assert!(
        translator.drain().expect("empty drain succeeds").is_none(),
        "the block close is the last queued step before the terminal"
    );
}

fn frame_body(frame: &[u8]) -> &str {
    std::str::from_utf8(frame)
        .expect("SSE frame is UTF-8")
        .split_once("data: ")
        .expect("SSE frame keeps its data field")
        .1
        .trim_end_matches('\n')
}

fn translated_frames(
    translator: &mut StreamTranslator,
    event: Option<&str>,
    value: &Value,
) -> Vec<Vec<u8>> {
    let step = translator
        .push(ParsedFrame::Json { event, value })
        .expect("source frame converts");
    let mut frames = step
        .into_frames()
        .map(|frame| frame.to_vec())
        .collect::<Vec<_>>();
    while let Some(step) = translator.drain().expect("translated step drains") {
        frames.extend(step.into_frames().map(|frame| frame.to_vec()));
    }
    frames
}

/// A steady `openai-responses -> openai-chat` text increment costs at most
/// four allocating operations.
///
/// The Responses decoder retains the complete output text to validate the
/// final `response.output_text.done` snapshot. A cold stream reallocates that
/// string when it doubles capacity; on the pinned Rust 1.94.0 fixture 8 of the
/// 160 text increments carry such a reallocation (5 operations instead of 4).
/// Those retained-text expansion spikes are state growth, not per-delta
/// framing, and this guard deliberately does not bound their bytes or absolute
/// compaction. Initialization is separate too: the first source text delta owns
/// the Chat target start and its first fan-out. This test warms both outside
/// every measured scope, then measures every fixture text delta, each of which
/// appends without growing capacity.
/// `stats.count` still includes alloc and realloc operations, so the window is
/// not made to pass by filtering reallocations, and the expected frame and byte
/// counts prevent shrinking the workload.
#[test]
fn responses_source_chat_target_steady_text_increments_stay_within_the_allocation_target() {
    const EXPECTED_FRAME_BYTES: usize = 268;
    const WARM_BYTES: usize = 64 * 1024;
    let frames = fixture::stream_frames(Protocol::OpenAiResponses);
    let (start, count) = fixture::stream_delta_scope(Protocol::OpenAiResponses);
    assert_eq!(count, fixture::STREAM_DELTAS);
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        fixture::MODEL,
        "resp_fixture",
    );
    feed_frames(&mut translator, &frames[..start]).expect("Responses lifecycle converts");

    // Both warm deltas are outside every measured scope. The first owns the
    // Chat start and fills the fresh retained string exactly; the one-byte
    // append then doubles its capacity, so the fixture reply below fits
    // without a reallocation.
    let warm = [
        responses_text_event(&"w".repeat(WARM_BYTES)),
        responses_text_event("w"),
    ];
    for frame in &warm {
        feed_one(&mut translator, frame).expect("warm text converts");
    }

    let mut increments = Vec::with_capacity(count);
    for frame in &frames[start..start + count] {
        let (result, stats) = measure(|| feed_one(&mut translator, frame));
        let (output_frames, output_bytes, _) = result.expect("steady text converts");
        increments.push(Increment {
            stats,
            output_frames,
            output_bytes,
        });
    }
    assert_eq!(
        increments.len(),
        fixture::STREAM_DELTAS,
        "every text event in the fixture must be measured"
    );
    assert_eq!(
        increments
            .iter()
            .map(|step| step.output_frames)
            .sum::<usize>(),
        fixture::STREAM_DELTAS,
        "each steady source text event emits one Chat chunk"
    );
    assert_eq!(
        increments
            .iter()
            .map(|step| step.output_bytes)
            .sum::<usize>(),
        fixture::STREAM_DELTAS * EXPECTED_FRAME_BYTES,
        "the steady window must emit every fixture delta byte"
    );
    for (index, step) in increments.iter().enumerate() {
        assert_eq!(
            step.output_bytes, EXPECTED_FRAME_BYTES,
            "increment {index} emitted {} bytes instead of {EXPECTED_FRAME_BYTES}",
            step.output_bytes
        );
        assert_eq!(
            step.stats.realloc_count, 0,
            "increment {index} reallocated; warming must leave retained capacity for the steady window"
        );
        assert!(
            step.stats.count <= 4,
            "increment {index} allocated {} operations",
            step.stats.count
        );
    }
}

fn responses_text_event(text: &str) -> fixture::Frame {
    fixture::Frame::Json(fixture::SourceFrame {
        event: Some("response.output_text.delta"),
        value: serde_json::json!({
            "type": "response.output_text.delta",
            "item_id": "msg_fixture",
            "output_index": 0,
            "content_index": 0,
            "delta": text,
        }),
    })
}

/// Every text increment to the Messages target keeps the exact downstream
/// frames and stays within the allocation target over the whole `push + drain`
/// of each source event: at most eight allocating operations on the first text
/// increment, at most three on every steady increment, and at most twice the
/// emitted wire bytes in growth mode.
///
/// The Messages encoder emits `message_start` from the source role record, so
/// the first measured text increment is `content_block_start` plus
/// `content_block_delta` (328 bytes) and every steady increment is exactly one
/// 211-byte text delta. `message_start` must be emitted exactly once, on the
/// role record, and never repeated by a text segment. The direct writer
/// measures 7/3 operations here; the generic per-delta path measures 36/17 and
/// must fail.
#[test]
fn messages_target_text_increments_stay_within_the_allocation_target() {
    // Pinned emitted sizes keep the fixture from shrinking the measured work:
    // `message_start` is 206 bytes, the first text increment carries the
    // 117-byte block start plus the first 211-byte delta, and every steady
    // increment carries one 96-byte source delta in its 211-byte frame.
    const MESSAGE_START_BYTES: usize = 206;
    const BLOCK_START_BYTES: usize = 117;
    const STEADY_INCREMENT_BYTES: usize = 211;
    const FIRST_TEXT_BYTES: usize = BLOCK_START_BYTES + STEADY_INCREMENT_BYTES;

    let frames = fixture::stream_frames(Protocol::OpenAiChat);
    let (start, count) = fixture::stream_delta_scope(Protocol::OpenAiChat);
    assert_eq!(
        count,
        fixture::STREAM_DELTAS,
        "every text event in the fixture must be measured"
    );

    // Build the exact frames the Messages target must emit. `message_start`
    // belongs to the role record; the first text segment starts the text block
    // and emits its first delta.
    let message_start = format!(
        "event: message_start\ndata: {}\n\n",
        serde_json::to_string(&serde_json::json!({
            "type": "message_start",
            "message": {
                "id": "resp_fixture",
                "type": "message",
                "role": "assistant",
                "model": fixture::MODEL,
                "content": [],
                "stop_reason": null,
                "stop_sequence": null,
                "usage": {},
            }
        }))
        .expect("message start JSON"),
    );
    let block_start = format!(
        "event: content_block_start\ndata: {}\n\n",
        serde_json::to_string(&serde_json::json!({
            "type": "content_block_start",
            "index": 0,
            "content_block": {"type": "text", "text": ""},
        }))
        .expect("block start JSON"),
    );
    let text_delta = |text: &str| {
        format!(
            "event: content_block_delta\ndata: {}\n\n",
            serde_json::to_string(&serde_json::json!({
                "type": "content_block_delta",
                "index": 0,
                "delta": {"type": "text_delta", "text": text},
            }))
            .expect("text delta JSON"),
        )
    };
    assert_eq!(
        message_start.len(),
        MESSAGE_START_BYTES,
        "message_start must keep its exact 206-byte frame"
    );
    assert_eq!(
        block_start.len(),
        BLOCK_START_BYTES,
        "the text block start must keep its exact 117-byte frame"
    );

    let fixture::Frame::Json(first) = &frames[start] else {
        panic!("first text delta is a JSON frame");
    };
    let first_text = first.value["choices"][0]["delta"]["content"]
        .as_str()
        .expect("fixture text delta carries content");
    let first_delta = text_delta(first_text);
    assert_eq!(
        first_delta.len(),
        STEADY_INCREMENT_BYTES,
        "the first text delta must keep its exact 211-byte frame"
    );

    // Replay the stream outside every measured scope to pin the ordered frame
    // sequence. This pass does not feed the allocation guard.
    let mut shape = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        fixture::MODEL,
        "resp_fixture",
    );
    let mut lifecycle = Vec::new();
    for frame in &frames[..start] {
        let fixture::Frame::Json(frame) = frame else {
            panic!("Chat lifecycle frame is JSON");
        };
        lifecycle.extend(translated_frames(&mut shape, frame.event, &frame.value));
    }
    assert_eq!(
        lifecycle,
        vec![message_start.clone().into_bytes()],
        "the Chat role record must emit exactly the single message_start frame"
    );
    let first_shape = translated_frames(&mut shape, first.event, &first.value);
    let expected_first = vec![block_start.into_bytes(), first_delta.clone().into_bytes()];
    assert_eq!(
        first_shape, expected_first,
        "the first text increment must emit exactly the pinned frame sequence"
    );
    let start_count = lifecycle
        .iter()
        .chain(first_shape.iter())
        .filter(|frame| frame.as_slice() == message_start.as_bytes())
        .count();
    assert_eq!(
        start_count, 1,
        "message_start must be emitted exactly once, on the role record"
    );

    // Every steady increment must be exactly one text delta frame. A shape
    // change is rejected here rather than being absorbed by the byte bound.
    for (offset, frame) in frames[start + 1..start + count].iter().enumerate() {
        let fixture::Frame::Json(frame) = frame else {
            panic!("Chat text delta is a JSON frame");
        };
        let text = frame.value["choices"][0]["delta"]["content"]
            .as_str()
            .expect("fixture text delta carries content");
        assert_eq!(
            translated_frames(&mut shape, frame.event, &frame.value),
            vec![text_delta(text).into_bytes()],
            "steady increment {offset} must emit exactly one text delta frame"
        );
    }

    // The guard still measures the whole push plus every drain for each source
    // text event; the shape replay above is not part of the measured scope.
    let increments = measure_text_increments(Protocol::OpenAiChat, Protocol::AnthropicMessages);
    assert_eq!(
        increments.len(),
        fixture::STREAM_DELTAS,
        "every text event in the fixture must be measured"
    );
    let first = &increments[0];
    assert_eq!(
        first.output_frames,
        expected_first.len(),
        "the measured first increment must consume the pinned frame count"
    );
    assert_eq!(
        first.output_bytes, FIRST_TEXT_BYTES,
        "first increment emitted {} bytes instead of {FIRST_TEXT_BYTES}",
        first.output_bytes
    );

    // Check both operation bounds together so a failing baseline reports its
    // real first and steady costs instead of stopping at the first one.
    let first_ops = first.stats.count;
    let steady_worst = increments[1..]
        .iter()
        .map(|step| step.stats.count)
        .max()
        .unwrap_or(0);
    assert!(
        first_ops <= 8 && steady_worst <= 3,
        "allocation target missed: first increment allocated {first_ops} operations \
         (limit 8), steady worst allocated {steady_worst} (limit 3)"
    );

    let mut growth = 0u64;
    let mut output = 0u64;
    for (index, step) in increments.iter().enumerate() {
        growth += step.stats.growth_bytes;
        output += step.output_bytes as u64;
        if index > 0 {
            assert_eq!(
                step.output_frames, 1,
                "increment {index} emitted {} frames instead of one text delta",
                step.output_frames
            );
            assert_eq!(
                step.output_bytes, STEADY_INCREMENT_BYTES,
                "increment {index} emitted {} bytes instead of {STEADY_INCREMENT_BYTES}",
                step.output_bytes
            );
        }
        assert!(
            step.stats.growth_bytes <= 2 * step.output_bytes as u64,
            "increment {index} grew {} bytes for {} output bytes",
            step.stats.growth_bytes,
            step.output_bytes
        );
    }
    assert!(
        growth <= 2 * output,
        "text increments grew {growth} bytes for {output} output bytes"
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

struct DrivenStep {
    frames: Vec<Vec<u8>>,
    semantic: bool,
    terminal: bool,
}

fn drive_step(
    translator: &mut StreamTranslator,
    frame: ParsedFrame<'_>,
) -> Result<DrivenStep, sluice_protocol::adapter::AdapterError> {
    let step = translator.push(frame)?;
    let mut semantic = step.semantic;
    let mut terminal = step.terminal;
    let mut frames = step
        .into_frames()
        .map(|frame| frame.to_vec())
        .collect::<Vec<_>>();
    while let Some(step) = translator.drain()? {
        semantic |= step.semantic;
        terminal |= step.terminal;
        frames.extend(step.into_frames().map(|frame| frame.to_vec()));
    }
    Ok(DrivenStep {
        frames,
        semantic,
        terminal,
    })
}

fn drive_json(
    translator: &mut StreamTranslator,
    event: Option<&str>,
    value: &Value,
) -> Result<DrivenStep, sluice_protocol::adapter::AdapterError> {
    drive_step(translator, ParsedFrame::Json { event, value })
}

/// A payload whose byte length crosses the 4096- and 8192-byte pages, with a
/// two-byte codepoint straddling each boundary. The first codepoint also
/// straddles the 96-byte page the retained-text storage uses, so a page split
/// can cut a UTF-8 sequence. The chunk helper splits at codepoint edges, so
/// every delta is valid UTF-8 while the retained prefix is not page-aligned.
fn page_crossing_payload(fill: char, first: char, second: char, tail: &str) -> String {
    let mut text = String::new();
    text.extend(std::iter::repeat_n(fill, 95));
    text.push(first);
    text.extend(std::iter::repeat_n(fill, 4095 - text.len()));
    text.push(second);
    text.extend(std::iter::repeat_n(fill, 8192 - text.len()));
    text.push(first);
    text.push_str(tail);
    text
}

fn page_crossing_chunks(text: &str) -> Vec<&str> {
    for boundary in [4095, 4097, 8192, 8194] {
        assert!(
            text.is_char_boundary(boundary),
            "probe split at {boundary} must be a UTF-8 boundary"
        );
    }
    vec![
        &text[..4095],
        &text[4095..4097],
        &text[4097..8192],
        &text[8192..8194],
        &text[8194..],
    ]
}

fn chat_delta_text(frames: &[Vec<u8>]) -> String {
    let mut text = String::new();
    for frame in frames {
        if !frame.starts_with(b"data: ") || frame_body(frame) == "[DONE]" {
            continue;
        }
        let value: Value =
            serde_json::from_str(frame_body(frame)).expect("Chat target frame is JSON");
        if let Some(delta) = value
            .pointer("/choices/0/delta/content")
            .and_then(Value::as_str)
        {
            text.push_str(delta);
        }
    }
    text
}

fn typed_frame_name(frame: &[u8]) -> &str {
    std::str::from_utf8(frame)
        .expect("SSE frame is UTF-8")
        .lines()
        .next()
        .and_then(|line| line.strip_prefix("event: "))
        .expect("target frame names its event")
}

fn typed_frames(frames: &[Vec<u8>]) -> Vec<(String, Value)> {
    frames
        .iter()
        .map(|frame| {
            let event = typed_frame_name(frame).to_string();
            let body = frame_body(frame);
            let value = if body == "[DONE]" {
                Value::Null
            } else {
                serde_json::from_str(body).expect("target frame is JSON")
            };
            (event, value)
        })
        .collect()
}

fn responses_message_prefix(
    translator: &mut StreamTranslator,
) -> Result<Vec<Vec<u8>>, sluice_protocol::adapter::AdapterError> {
    let mut frames = Vec::new();
    let start = drive_json(
        translator,
        Some("response.created"),
        &serde_json::json!({
            "type": "response.created",
            "response": {
                "id": "resp_page",
                "object": "response",
                "model": "wire-model",
                "status": "in_progress",
                "output": [],
            },
        }),
    )?;
    frames.extend(start.frames);
    let item = drive_json(
        translator,
        Some("response.output_item.added"),
        &serde_json::json!({
            "type": "response.output_item.added",
            "output_index": 0,
            "item": {
                "type": "message",
                "id": "msg_page",
                "status": "in_progress",
                "role": "assistant",
                "content": [],
            },
        }),
    )?;
    frames.extend(item.frames);
    let part = drive_json(
        translator,
        Some("response.content_part.added"),
        &serde_json::json!({
            "type": "response.content_part.added",
            "item_id": "msg_page",
            "output_index": 0,
            "content_index": 0,
            "part": {"type": "output_text", "text": "", "annotations": []},
        }),
    )?;
    frames.extend(part.frames);
    Ok(frames)
}

/// Drive a complete Responses text stream and compare its terminal text
/// snapshot to the accumulated page-crossing deltas. The exact snapshot must
/// pass; a mismatch in the final page must fail at `response.output_text.done`.
fn responses_text_done_frames(
    done_text: &str,
) -> Result<Vec<Vec<u8>>, sluice_protocol::adapter::AdapterError> {
    let text = page_crossing_payload('a', 'α', 'β', "-tail");
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        "wire-model",
        "resp_page",
    );
    let mut frames = responses_message_prefix(&mut translator)?;
    for chunk in page_crossing_chunks(&text) {
        let step = drive_json(
            &mut translator,
            Some("response.output_text.delta"),
            &serde_json::json!({
                "type": "response.output_text.delta",
                "item_id": "msg_page",
                "output_index": 0,
                "content_index": 0,
                "delta": chunk,
            }),
        )?;
        assert!(step.semantic, "each delta is content");
        assert!(!step.terminal);
        frames.extend(step.frames);
    }
    let done = drive_json(
        &mut translator,
        Some("response.output_text.done"),
        &serde_json::json!({
            "type": "response.output_text.done",
            "item_id": "msg_page",
            "output_index": 0,
            "content_index": 0,
            "text": done_text,
        }),
    )?;
    assert!(
        !done.semantic,
        "the done snapshot observes, it does not add"
    );
    frames.extend(done.frames);
    let part = drive_json(
        &mut translator,
        Some("response.content_part.done"),
        &serde_json::json!({
            "type": "response.content_part.done",
            "item_id": "msg_page",
            "output_index": 0,
            "content_index": 0,
            "part": {"type": "output_text", "text": done_text, "annotations": []},
        }),
    )?;
    frames.extend(part.frames);
    let item = drive_json(
        &mut translator,
        Some("response.output_item.done"),
        &serde_json::json!({
            "type": "response.output_item.done",
            "output_index": 0,
            "item": {
                "type": "message",
                "id": "msg_page",
                "status": "completed",
                "role": "assistant",
                "content": [{"type": "output_text", "text": done_text, "annotations": []}],
            },
        }),
    )?;
    frames.extend(item.frames);
    let completed = drive_json(
        &mut translator,
        Some("response.completed"),
        &serde_json::json!({
            "type": "response.completed",
            "response": {
                "id": "resp_page",
                "object": "response",
                "status": "completed",
                "model": "wire-model",
                "output": [{
                    "type": "message",
                    "id": "msg_page",
                    "status": "completed",
                    "role": "assistant",
                    "content": [{"type": "output_text", "text": done_text, "annotations": []}],
                }],
                "usage": {"input_tokens": 3, "output_tokens": 4},
            },
        }),
    )?;
    assert!(completed.terminal, "response.completed is the terminal");
    frames.extend(completed.frames);
    Ok(frames)
}

/// Page-crossing Responses deltas must validate against their exact terminal
/// snapshot and still reject a snapshot that differs only in the final page.
#[test]
fn responses_source_text_done_matches_or_rejects_page_crossing_deltas() {
    let text = page_crossing_payload('a', 'α', 'β', "-tail");
    let frames = responses_text_done_frames(&text).expect("the exact terminal snapshot matches");
    assert_eq!(
        chat_delta_text(&frames),
        text,
        "the Chat target must receive the exact page-crossing payload"
    );

    let mut mismatch = text.clone();
    let final_page = mismatch.len() - 4;
    assert!(mismatch.is_char_boundary(final_page));
    mismatch.replace_range(final_page.., "taiL");
    let error = responses_text_done_frames(&mismatch)
        .expect_err("a snapshot that differs in the final page must be rejected");
    assert!(
        error
            .to_string()
            .contains("complete text does not match its deltas"),
        "the mismatch must keep the exact-text diagnostic: {error}"
    );
}

/// The Responses target closes a page-crossing text or thinking item from its
/// exact assembled bytes. The close chain must still advance in phase order
/// (`output_text.done`, then `content_part.done`, then `output_item.done`) and
/// the terminal snapshot must carry the same payload.
#[test]
fn responses_target_close_keeps_exact_page_crossing_text_and_thinking(
) -> Result<(), sluice_protocol::adapter::AdapterError> {
    let text = page_crossing_payload('a', 'α', 'β', "-tail");
    let thinking = page_crossing_payload('t', 'γ', 'δ', "-thought");
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "wire-model",
        "resp_page",
    );
    let mut frames = drive_json(
        &mut translator,
        None,
        &serde_json::json!({
            "choices": [{"index": 0, "delta": {"role": "assistant"}, "finish_reason": null}],
        }),
    )?
    .frames;
    for chunk in page_crossing_chunks(&text) {
        let step = drive_json(
            &mut translator,
            None,
            &serde_json::json!({
                "choices": [{"index": 0, "delta": {"content": chunk}, "finish_reason": null}],
            }),
        )?;
        assert!(step.semantic, "each text delta is content");
        frames.extend(step.frames);
    }
    for chunk in page_crossing_chunks(&thinking) {
        let step = drive_json(
            &mut translator,
            None,
            &serde_json::json!({
                "choices": [{"index": 0, "delta": {"reasoning_content": chunk}, "finish_reason": null}],
            }),
        )?;
        assert!(step.semantic, "each thinking delta is content");
        frames.extend(step.frames);
    }
    let finish = drive_json(
        &mut translator,
        None,
        &serde_json::json!({
            "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
        }),
    )?;
    frames.extend(finish.frames);
    let terminal = drive_step(&mut translator, ParsedFrame::Done)?;
    assert!(
        terminal.terminal,
        "the Chat DONE must produce the target terminal"
    );
    frames.extend(terminal.frames);

    let typed = typed_frames(&frames);
    let text_done = typed
        .iter()
        .position(|(event, _)| event == "response.output_text.done")
        .expect("the message text close frame");
    let part_done = typed
        .iter()
        .position(|(event, _)| event == "response.content_part.done")
        .expect("the message part close frame");
    let item_done = typed
        .iter()
        .position(|(event, value)| {
            event == "response.output_item.done" && value["item"]["type"] == "message"
        })
        .expect("the message item close frame");
    assert!(
        text_done < part_done && part_done < item_done,
        "the message close phases must stay ordered"
    );
    assert_eq!(typed[text_done].1["text"], Value::String(text.clone()));
    assert_eq!(
        typed[part_done].1["part"]["text"],
        Value::String(text.clone())
    );
    assert_eq!(
        typed[item_done].1["item"]["content"][0]["text"],
        Value::String(text.clone())
    );

    let thinking_done = typed
        .iter()
        .position(|(event, _)| event == "response.reasoning_summary_text.done")
        .expect("the thinking summary close frame");
    assert_eq!(
        typed[thinking_done].1["text"],
        Value::String(thinking.clone())
    );

    let completed = typed
        .iter()
        .find(|(event, _)| event == "response.completed")
        .map(|(_, value)| value)
        .expect("the terminal snapshot");
    let output = completed["response"]["output"]
        .as_array()
        .expect("the terminal snapshot lists its output");
    let message = output
        .iter()
        .find(|item| item["type"] == "message")
        .expect("the message snapshot");
    assert_eq!(message["content"][0]["text"], Value::String(text));
    let reasoning = output
        .iter()
        .find(|item| item["type"] == "reasoning")
        .expect("the reasoning snapshot");
    assert_eq!(reasoning["summary"][0]["text"], Value::String(thinking));
    Ok(())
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
