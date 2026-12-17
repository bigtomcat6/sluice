// SPDX-License-Identifier: Apache-2.0
//! Large raw-SSE regressions for the 16 MiB line/event bounds.
//!
//! One 5 MiB assistant image is about 7 MiB as bare base64 inside one SSE data
//! line. These tests feed raw wire through the public incremental decoder with
//! realistic 64 KiB reads and awkward splits, then through both image-capable
//! target encoders. They also prove that an oversized line or a cumulatively
//! oversized event is reported as truncation without dispatching a partial
//! event, including when the event never receives its terminating blank line.

use std::sync::OnceLock;

use serde_json::{json, Value};
use sluice_protocol::cross_stream::{ParsedFrame, StreamStep, StreamTranslator};
use sluice_protocol::sse::{SseDecoder, SseItem, MAX_SSE_EVENT_BYTES, MAX_SSE_LINE_BYTES};
use sluice_protocol::Protocol;

const PNG_SIGNATURE: [u8; 8] = [0x89, b'P', b'N', b'G', 0x0d, 0x0a, 0x1a, 0x0a];
const NOTICE: &str = "An image was generated, but this interface cannot return it.";

fn base64_png(byte_len: usize) -> String {
    const ALPHABET: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut raw = vec![0u8; byte_len];
    raw[..PNG_SIGNATURE.len()].copy_from_slice(&PNG_SIGNATURE);
    let mut out = String::with_capacity(raw.len().div_ceil(3) * 4);
    for chunk in raw.chunks(3) {
        let first = u32::from(chunk[0]);
        let second = u32::from(chunk.get(1).copied().unwrap_or(0));
        let third = u32::from(chunk.get(2).copied().unwrap_or(0));
        let bits = (first << 16) | (second << 8) | third;
        out.push(char::from(ALPHABET[((bits >> 18) & 0x3f) as usize]));
        out.push(char::from(ALPHABET[((bits >> 12) & 0x3f) as usize]));
        out.push(if chunk.len() > 1 {
            char::from(ALPHABET[((bits >> 6) & 0x3f) as usize])
        } else {
            '='
        });
        out.push(if chunk.len() > 2 {
            char::from(ALPHABET[(bits & 0x3f) as usize])
        } else {
            '='
        });
    }
    out
}

fn five_mib_png() -> &'static str {
    static PAYLOAD: OnceLock<String> = OnceLock::new();
    PAYLOAD.get_or_init(|| base64_png(5 * 1024 * 1024))
}

fn chat_image_json(payload: &str) -> String {
    let mut json = String::with_capacity(payload.len() + 256);
    json.push_str(
        "{\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\
         \"model\":\"wire-a\",\"choices\":[{\"index\":0,\"delta\":{\"images\":[\
         {\"type\":\"image_url\",\"image_url\":{\"url\":\"data:image/png;base64,",
    );
    json.push_str(payload);
    json.push_str("\"}}]},\"finish_reason\":null}]}");
    json
}

fn sse_data(json: &str) -> Vec<u8> {
    let mut wire = Vec::with_capacity(json.len() + 8);
    wire.extend_from_slice(b"data: ");
    wire.extend_from_slice(json.as_bytes());
    wire.extend_from_slice(b"\n\n");
    wire
}

fn feed_chunks(wire: &[u8], chunk: usize) -> (Vec<SseItem>, u64) {
    let mut decoder = SseDecoder::new();
    let mut items = Vec::new();
    for part in wire.chunks(chunk) {
        items.extend(decoder.feed_ordered(part));
    }
    (items, decoder.truncated_events())
}

fn feed_pattern(wire: &[u8], pattern: &[usize]) -> (Vec<SseItem>, u64) {
    let mut decoder = SseDecoder::new();
    let mut items = Vec::new();
    let mut offset = 0;
    let mut index = 0;
    while offset < wire.len() {
        let take = pattern[index % pattern.len()].min(wire.len() - offset);
        items.extend(decoder.feed_ordered(&wire[offset..offset + take]));
        offset += take;
        index += 1;
    }
    (items, decoder.truncated_events())
}

fn collect_step(step: StreamStep, out: &mut Vec<Value>) {
    for frame in step.into_frames() {
        let text = std::str::from_utf8(&frame).expect("target frame is UTF-8");
        for line in text.lines() {
            if let Some(data) = line.strip_prefix("data: ") {
                out.push(serde_json::from_str(data).expect("target frame JSON"));
            }
        }
    }
}

fn push_frame(translator: &mut StreamTranslator, value: &Value, out: &mut Vec<Value>) {
    let step = translator
        .push(ParsedFrame::Json { event: None, value })
        .expect("source frame converts");
    collect_step(step, out);
    while let Some(step) = translator.drain().expect("drain target frames") {
        collect_step(step, out);
    }
}

fn chat_delta(payload: &str) -> Value {
    json!({
        "id": "c1", "object": "chat.completion.chunk", "created": 1, "model": "wire-a",
        "choices": [{
            "index": 0,
            "delta": {"images": [{
                "type": "image_url",
                "image_url": {"url": format!("data:image/png;base64,{payload}")},
            }]},
            "finish_reason": null,
        }],
    })
}

#[test]
fn large_sse_bounds_match_the_stream_retained_budget() {
    assert_eq!(MAX_SSE_LINE_BYTES, 16 * 1024 * 1024);
    assert_eq!(MAX_SSE_EVENT_BYTES, 16 * 1024 * 1024);
    assert!(
        MAX_SSE_LINE_BYTES > five_mib_png().len(),
        "one 5 MiB image must fit a single data line"
    );
}

#[test]
fn five_mib_image_event_survives_gateway_reads_and_awkward_splits() {
    let payload = five_mib_png();
    let json = chat_image_json(payload);
    let wire = sse_data(&json);

    for (label, items, truncated) in [
        {
            let (items, truncated) = feed_chunks(&wire, 64 * 1024);
            ("64 KiB reads", items, truncated)
        },
        {
            let (items, truncated) = feed_pattern(&wire, &[1, 3, 8191, 64 * 1024, 7, 65_000]);
            ("awkward splits", items, truncated)
        },
    ] {
        assert_eq!(truncated, 0, "{label}");
        assert_eq!(items.len(), 1, "{label}");
        assert_eq!(
            items,
            vec![SseItem::Event(sluice_protocol::sse::SseEvent {
                event: None,
                data: json.clone(),
            })],
            "{label}"
        );
    }
}

#[test]
fn five_mib_image_reaches_responses_as_the_exact_bare_payload() {
    let payload = five_mib_png();
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        "client-model",
        "resp",
    );
    let mut events = Vec::new();
    push_frame(
        &mut translator,
        &json!({
            "id": "c1", "object": "chat.completion.chunk", "created": 1, "model": "wire-a",
            "choices": [{"index": 0, "delta": {"role": "assistant", "content": ""}, "finish_reason": null}],
        }),
        &mut events,
    );
    push_frame(&mut translator, &chat_delta(payload), &mut events);
    push_frame(
        &mut translator,
        &json!({
            "id": "c1", "object": "chat.completion.chunk", "created": 1, "model": "wire-a",
            "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
        }),
        &mut events,
    );
    let step = translator
        .push(ParsedFrame::Done)
        .expect("Chat terminal marker");
    collect_step(step, &mut events);
    while let Some(step) = translator.drain().expect("drain terminal") {
        collect_step(step, &mut events);
    }

    let done = events
        .iter()
        .find(|event| {
            event["type"] == "response.output_item.done"
                && event["item"]["type"] == "image_generation_call"
        })
        .expect("image output_item.done");
    assert_eq!(done["item"]["result"].as_str(), Some(payload));
    assert!(!done["item"]["result"]
        .as_str()
        .unwrap()
        .starts_with("data:"));
    assert!(
        events
            .iter()
            .any(|event| event["type"] == "response.output_item.added"),
        "image added must precede its done"
    );
}

#[test]
fn five_mib_image_becomes_one_messages_notice_without_the_payload() {
    let payload = five_mib_png();
    let mut translator = StreamTranslator::new(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        "client-model",
        "resp",
    );
    let mut events = Vec::new();
    push_frame(
        &mut translator,
        &json!({
            "id": "c1", "object": "chat.completion.chunk", "created": 1, "model": "wire-a",
            "choices": [{"index": 0, "delta": {"role": "assistant", "content": ""}, "finish_reason": null}],
        }),
        &mut events,
    );
    push_frame(&mut translator, &chat_delta(payload), &mut events);
    push_frame(
        &mut translator,
        &json!({
            "id": "c1", "object": "chat.completion.chunk", "created": 1, "model": "wire-a",
            "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
        }),
        &mut events,
    );
    let step = translator
        .push(ParsedFrame::Done)
        .expect("Chat terminal marker");
    collect_step(step, &mut events);
    while let Some(step) = translator.drain().expect("drain terminal") {
        collect_step(step, &mut events);
    }

    let text: String = events
        .iter()
        .filter(|event| event["type"] == "content_block_delta")
        .filter_map(|event| event["delta"]["text"].as_str())
        .collect();
    assert_eq!(text, NOTICE);
    assert!(!events
        .iter()
        .any(|event| event.to_string().contains(payload)));
}

#[test]
fn oversized_line_is_reported_between_valid_events() {
    let mut wire = sse_data("{\"ok\":1}");
    wire.extend_from_slice(b"data: ");
    wire.extend(std::iter::repeat_n(b'x', MAX_SSE_LINE_BYTES + 1));
    wire.extend_from_slice(b"\n\n");
    wire.extend(sse_data("{\"ok\":2}"));

    let (items, truncated) = feed_chunks(&wire, 64 * 1024);
    assert_eq!(truncated, 1);
    assert_eq!(items.len(), 3);
    assert!(matches!(&items[0], SseItem::Event(event) if event.data == "{\"ok\":1}"));
    assert_eq!(items[1], SseItem::Truncated);
    assert!(matches!(&items[2], SseItem::Event(event) if event.data == "{\"ok\":2}"));
}

#[test]
fn oversized_line_keeps_a_trailing_cr_across_reads() {
    let mut line = b"data: ".to_vec();
    line.resize(MAX_SSE_LINE_BYTES + 1, b'x');
    line.push(b'\r');

    for separator in [b"\r".as_slice(), b"\n\r\n"] {
        let mut decoder = SseDecoder::new();
        assert!(decoder.feed_ordered(&line).is_empty());
        let mut next = separator.to_vec();
        next.extend(sse_data("{\"ok\":2}"));
        assert_eq!(
            decoder.feed_ordered(&next),
            vec![
                SseItem::Truncated,
                SseItem::Event(sluice_protocol::sse::SseEvent {
                    event: None,
                    data: "{\"ok\":2}".to_owned(),
                }),
            ],
            "separator {separator:?}"
        );
    }
}

#[test]
fn oversized_line_partitions_keep_crlf_split_recovery_and_eof() {
    let mut wire = sse_data("{\"ok\":1}");
    let line_start = wire.len() + b"data: ".len();
    wire.extend_from_slice(b"data: ");
    wire.extend(std::iter::repeat_n(b'x', MAX_SSE_LINE_BYTES + 1));
    let line_end = line_start + MAX_SSE_LINE_BYTES + 1;
    assert_eq!(wire.len(), line_end);
    wire.extend_from_slice(b"\r\n\r\n");
    wire.extend(sse_data("{\"ok\":2}"));
    wire.extend_from_slice(b"data: eof\r");

    let expected = {
        let mut decoder = SseDecoder::new();
        let mut items = decoder.feed_ordered(&wire);
        items.extend(decoder.finish_ordered());
        assert_eq!(decoder.truncated_events(), 1);
        items
    };
    assert_eq!(expected.len(), 4);
    assert!(matches!(&expected[0], SseItem::Event(event) if event.data == "{\"ok\":1}"));
    assert_eq!(expected[1], SseItem::Truncated);
    assert!(matches!(&expected[2], SseItem::Event(event) if event.data == "{\"ok\":2}"));
    assert!(matches!(&expected[3], SseItem::Event(event) if event.data == "eof"));

    let partitions = [
        vec![64 * 1024],
        vec![MAX_SSE_LINE_BYTES],
        vec![line_end, 1, wire.len() - line_end - 1],
        vec![line_end + 1, 1, wire.len() - line_end - 2],
        vec![1, 8191, 64 * 1024, 7],
    ];
    for pattern in partitions {
        let mut decoder = SseDecoder::new();
        let mut items = Vec::new();
        let mut offset = 0;
        let mut index = 0;
        while offset < wire.len() {
            let take = pattern[index % pattern.len()].min(wire.len() - offset);
            items.extend(decoder.feed_ordered(&wire[offset..offset + take]));
            offset += take;
            index += 1;
        }
        items.extend(decoder.finish_ordered());
        assert_eq!(decoder.truncated_events(), 1, "pattern {pattern:?}");
        assert_eq!(items, expected, "pattern {pattern:?}");
    }
}

#[test]
fn unterminated_oversized_line_reports_one_truncation_at_eof() {
    let mut line = b"data: ".to_vec();
    line.extend(std::iter::repeat_n(b'x', MAX_SSE_LINE_BYTES + 1));
    for trailing_cr in [false, true] {
        let mut wire = line.clone();
        if trailing_cr {
            wire.push(b'\r');
        }
        for chunk in [64 * 1024, wire.len()] {
            let mut decoder = SseDecoder::new();
            let mut items = Vec::new();
            let mut offset = 0;
            while offset < wire.len() {
                let take = chunk.min(wire.len() - offset);
                items.extend(decoder.feed_ordered(&wire[offset..offset + take]));
                offset += take;
            }
            assert!(
                items.is_empty(),
                "trailing CR {trailing_cr}, chunk {chunk}: the over-bound line must not dispatch"
            );
            assert!(decoder.finish_framed_ordered().is_empty());
            assert!(
                decoder.has_unframed_tail(),
                "trailing CR {trailing_cr}, chunk {chunk}: an unclosed over-bound line is not a framed EOF"
            );
            items.extend(decoder.finish_ordered());
            assert_eq!(decoder.truncated_events(), 1);
            assert_eq!(
                items,
                vec![SseItem::Truncated],
                "trailing CR {trailing_cr}, chunk {chunk}"
            );
        }
    }
}

#[test]
fn invalid_utf8_cannot_expand_a_decoded_event_past_the_bound() {
    let mut wire = b"data: ".to_vec();
    // Lossy decoding would replace each byte with a three-byte U+FFFD.
    wire.extend(std::iter::repeat_n(0xff, MAX_SSE_EVENT_BYTES / 3 + 1));
    wire.extend_from_slice(b"\n\n");
    wire.extend(sse_data("{\"ok\":2}"));

    let (items, truncated) = feed_chunks(&wire, wire.len());
    assert_eq!(truncated, 1);
    assert_eq!(items.len(), 2);
    assert_eq!(items[0], SseItem::Truncated);
    assert!(matches!(&items[1], SseItem::Event(event) if event.data == "{\"ok\":2}"));
}

#[test]
fn oversized_line_discards_its_usage_suffix_before_the_blank_separator() {
    for line_prefix in [b"data: ".as_slice(), b": ".as_slice()] {
        let mut wire = Vec::new();
        wire.extend_from_slice(line_prefix);
        wire.extend(std::iter::repeat_n(b'x', MAX_SSE_LINE_BYTES + 1));
        wire.push(b'\n');
        // This suffix belongs to the same wire event. Neither the ordered nor
        // the event-only API may translate it, even when it only carries usage.
        wire.extend_from_slice(b"data: {\"usage\":{\"total_tokens\":1}}\n\n");
        wire.extend(sse_data("{\"ok\":2}"));

        let (items, truncated) = feed_chunks(&wire, 64 * 1024);
        assert_eq!(truncated, 1);
        assert_eq!(
            items,
            vec![
                SseItem::Truncated,
                SseItem::Event(sluice_protocol::sse::SseEvent {
                    event: None,
                    data: "{\"ok\":2}".to_owned(),
                }),
            ],
            "prefix {line_prefix:?}"
        );

        let mut decoder = SseDecoder::new();
        let mut events = Vec::new();
        for chunk in wire.chunks(64 * 1024) {
            events.extend(decoder.feed(chunk));
        }
        assert_eq!(
            events,
            vec![sluice_protocol::sse::SseEvent {
                event: None,
                data: "{\"ok\":2}".to_owned(),
            }],
            "event-only prefix {line_prefix:?}"
        );
        assert_eq!(decoder.truncated_events(), 1);
    }
}

#[test]
fn cumulative_comments_and_ignored_fields_reach_the_event_bound() {
    let part = "x".repeat(MAX_SSE_EVENT_BYTES / 4);
    let mut wire = Vec::new();
    for line in [
        format!(": {part}\n"),
        format!("x-ignored: {part}\n"),
        format!(": {part}\n"),
        format!("x-ignored: {part}\n"),
        // The same wire event's usage-only suffix must not survive truncation.
        "data: {\"usage\":{\"total_tokens\":1}}\n".to_owned(),
        "\n".to_owned(),
    ] {
        wire.extend_from_slice(line.as_bytes());
    }
    wire.extend(sse_data("{\"ok\":2}"));

    let (items, truncated) = feed_chunks(&wire, 64 * 1024);
    assert_eq!(truncated, 1);
    assert_eq!(
        items,
        vec![
            SseItem::Truncated,
            SseItem::Event(sluice_protocol::sse::SseEvent {
                event: None,
                data: "{\"ok\":2}".to_owned(),
            }),
        ]
    );

    let mut decoder = SseDecoder::new();
    let mut events = Vec::new();
    for chunk in wire.chunks(64 * 1024) {
        events.extend(decoder.feed(chunk));
    }
    assert_eq!(
        events,
        vec![sluice_protocol::sse::SseEvent {
            event: None,
            data: "{\"ok\":2}".to_owned(),
        }]
    );
    assert_eq!(decoder.truncated_events(), 1);
}

#[test]
fn cumulative_event_over_bound_is_reported_without_a_partial_payload() {
    let line = "x".repeat(6 * 1024 * 1024);
    let mut wire = sse_data("{\"ok\":1}");
    for _ in 0..3 {
        wire.extend_from_slice(b"data: ");
        wire.extend_from_slice(line.as_bytes());
        wire.push(b'\n');
    }
    wire.push(b'\n');
    wire.extend(sse_data("{\"ok\":2}"));

    let (items, truncated) = feed_chunks(&wire, 64 * 1024);
    assert_eq!(truncated, 1);
    assert_eq!(items.len(), 3);
    assert!(matches!(&items[0], SseItem::Event(event) if event.data == "{\"ok\":1}"));
    assert_eq!(items[1], SseItem::Truncated);
    assert!(matches!(&items[2], SseItem::Event(event) if event.data == "{\"ok\":2}"));
    assert!(!items.iter().any(|item| matches!(
        item,
        SseItem::Event(event) if event.data.len() > MAX_SSE_EVENT_BYTES
    )));
}

#[test]
fn unterminated_cumulative_event_still_reports_its_truncation_at_eof() {
    let line = "x".repeat(6 * 1024 * 1024);
    let mut decoder = SseDecoder::new();
    let mut items = Vec::new();
    for _ in 0..3 {
        let mut part = b"data: ".to_vec();
        part.extend_from_slice(line.as_bytes());
        part.push(b'\n');
        for chunk in part.chunks(64 * 1024) {
            items.extend(decoder.feed_ordered(chunk));
        }
    }
    assert!(items.is_empty(), "the over-bound event must not dispatch");
    assert!(decoder.finish_framed_ordered().is_empty());
    assert!(
        decoder.has_unframed_tail(),
        "the unclosed over-bound event is not a framed EOF"
    );
    items.extend(decoder.finish_ordered());
    assert_eq!(items, vec![SseItem::Truncated]);
}
