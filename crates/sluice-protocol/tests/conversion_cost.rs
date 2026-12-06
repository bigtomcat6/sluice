// SPDX-License-Identifier: Apache-2.0
//! Offline cost harness for directed protocol conversion.
//!
//! Run with:
//! `cargo test -p sluice-protocol --test conversion_cost -- --ignored --nocapture`
//!
//! Request cost covers the snapshot parse, decode into the shared
//! representation, encode, and serialization. Stream cost covers the
//! translator only: the harness supplies already-framed and already-parsed
//! events, which is the runtime boundary of `ParsedFrame`.

mod support;

use std::hint::black_box;
use std::time::Instant;

use sluice_protocol::cross_request::{decode_request, encode_request, encode_request_value};
use sluice_protocol::snapshot::BodyOverrides;
use sluice_protocol::{Protocol, RequestSnapshot};
use support::alloc::{measure, AllocStats, CountingAlloc};
use support::cost::{
    assert_every_pair_converts, measure_request as request_cost, measure_stream as stream_cost,
    request_conversion, stream_conversion,
};
use support::cpu::thread_cpu_ns;
use support::fixture;

#[global_allocator]
static ALLOC: CountingAlloc = CountingAlloc;

const CPU_ROUNDS: usize = 7;

fn request_cpu_us(from: Protocol, to: Protocol) -> Result<Option<f64>, String> {
    let Some(_) = thread_cpu_ns() else {
        return Ok(None);
    };
    let mut samples = Vec::with_capacity(CPU_ROUNDS);
    for _ in 0..CPU_ROUNDS {
        let started = thread_cpu_ns().expect("thread CPU clock is available");
        let out = request_conversion(from, to)?;
        let finished = thread_cpu_ns().expect("thread CPU clock is available");
        black_box(&out);
        samples.push((finished.saturating_sub(started)) as f64 / 1_000.0);
    }
    samples.sort_by(f64::total_cmp);
    Ok(Some(samples[samples.len() / 2]))
}

fn phase_costs(
    from: Protocol,
    to: Protocol,
) -> Result<(AllocStats, AllocStats, AllocStats), String> {
    let body = fixture::source_body(from);
    let (parsed, _) = measure(|| RequestSnapshot::parse(body, from));
    let (snapshot, _, stream) = parsed.map_err(|error| format!("parse: {error}"))?;
    let (decoded, decode_stats) = measure(|| decode_request(from, &snapshot, stream));
    let ir = decoded.map_err(|error| format!("decode: {error}"))?;
    let (value, value_stats) =
        measure(|| encode_request_value(to, &ir, fixture::MODEL, &BodyOverrides::default()));
    let value = value.map_err(|error| format!("encode: {error}"))?;
    let (out, write_stats) = measure(|| serde_json::to_vec(&value));
    out.map_err(|error| format!("serialize: {error}"))?;
    Ok((decode_stats, value_stats, write_stats))
}

fn median_cpu(mut samples: Vec<f64>) -> f64 {
    samples.sort_by(f64::total_cmp);
    samples[samples.len() / 2]
}

fn stream_cpu_us(from: Protocol, to: Protocol) -> Result<Option<f64>, String> {
    let Some(_) = thread_cpu_ns() else {
        return Ok(None);
    };
    let mut samples = Vec::with_capacity(CPU_ROUNDS);
    for _ in 0..CPU_ROUNDS {
        let started = thread_cpu_ns().expect("thread CPU clock is available");
        let result = stream_conversion(from, to);
        let finished = thread_cpu_ns().expect("thread CPU clock is available");
        result?;
        samples.push((finished.saturating_sub(started)) as f64 / 1_000.0);
    }
    Ok(Some(median_cpu(samples)))
}

#[test]
fn thread_cpu_clock_advances_for_running_work() {
    let Some(start) = thread_cpu_ns() else {
        return;
    };
    let deadline = start + 2_000_000;
    while thread_cpu_ns().is_some_and(|now| now < deadline) {
        std::hint::black_box(start);
    }
    assert!(thread_cpu_ns().is_some_and(|now| now > start));
}

#[test]
fn fixture_is_agent_shaped_and_every_directed_pair_converts() {
    let body = fixture::chat_request_body();
    assert_eq!(fixture::MESSAGE_COUNT, 442);
    assert_eq!(fixture::TOOL_COUNT, 4);
    assert_eq!(fixture::TOOL_CALL_COUNT, 220);
    assert_eq!(fixture::STREAM_DELTAS, 160);
    assert!(
        (205_000..=220_000).contains(&body.len()),
        "agent-shaped fixture drifted: {} bytes",
        body.len()
    );
    assert!(fixture::full_text().len() == fixture::STREAM_DELTAS * fixture::DELTA_BYTES);
    for from in fixture::protocols() {
        assert!(!fixture::source_body(from).is_empty());
    }
    fixture::assert_frozen_inputs();
    assert_every_pair_converts();
}

#[test]
fn direct_responses_encoding_matches_the_value_encoder() {
    for from in fixture::protocols() {
        let body = fixture::source_body(from);
        let (snapshot, _, stream) = RequestSnapshot::parse(body, from).expect("fixture parses");
        let ir = decode_request(from, &snapshot, stream).expect("fixture decodes");
        let direct = encode_request(
            Protocol::OpenAiResponses,
            &ir,
            fixture::MODEL,
            &BodyOverrides::default(),
        )
        .expect("direct Responses encode");
        let value = encode_request_value(
            Protocol::OpenAiResponses,
            &ir,
            fixture::MODEL,
            &BodyOverrides::default(),
        )
        .expect("value Responses encode");
        let value = serde_json::to_vec(&value).expect("value serializes");
        let direct: serde_json::Value = serde_json::from_slice(&direct).expect("direct JSON");
        let value: serde_json::Value = serde_json::from_slice(&value).expect("value JSON");
        assert_eq!(direct, value, "source {}", from.as_str());
    }
}

#[test]
fn chat_fast_path_decodes_the_agent_shape_and_falls_back_safely() {
    let body = fixture::chat_request_body();
    let (snapshot, _, stream) =
        RequestSnapshot::parse(body, Protocol::OpenAiChat).expect("fixture parses");
    let ir = decode_request(Protocol::OpenAiChat, &snapshot, stream).expect("fixture decodes");
    assert_eq!(ir.system.len(), 1);
    assert_eq!(ir.messages.len(), 441);
    let calls = ir
        .messages
        .iter()
        .flat_map(|message| message.parts.iter())
        .filter(|part| {
            matches!(
                part,
                sluice_protocol::cross_request::RequestPart::ToolCall(_)
            )
        })
        .count();
    let results = ir
        .messages
        .iter()
        .flat_map(|message| message.parts.iter())
        .filter(|part| {
            matches!(
                part,
                sluice_protocol::cross_request::RequestPart::ToolResult(_)
            )
        })
        .count();
    assert_eq!(calls, fixture::TOOL_CALL_COUNT);
    assert_eq!(results, fixture::TOOL_CALL_COUNT);
    let first = ir
        .messages
        .iter()
        .flat_map(|message| message.parts.iter())
        .find_map(|part| match part {
            sluice_protocol::cross_request::RequestPart::ToolCall(call) => Some(call),
            _ => None,
        })
        .expect("first tool call");
    assert_eq!(first.id, "call_000");
    assert_eq!(first.name, "read_file");
    assert!(first
        .args_text
        .starts_with(r#"{"path":"crates/core/src/module_000.rs""#));
    let last = ir
        .messages
        .iter()
        .flat_map(|message| message.parts.iter())
        .filter_map(|part| match part {
            sluice_protocol::cross_request::RequestPart::ToolResult(result) => Some(result),
            _ => None,
        })
        .next_back()
        .expect("last tool result");
    assert_eq!(last.call_id, "call_219");
    assert_eq!(last.name, "write_note");
    assert_eq!(last.content.len(), 1);

    // A duplicate key must never take the fast path and keep the last value.
    let duplicate =
        br#"{"model":"build","messages":[{"role":"user","role":"assistant","content":"Q"}]}"#;
    let (snapshot, _, stream) =
        RequestSnapshot::parse(duplicate, Protocol::OpenAiChat).expect("duplicate body parses");
    let error = decode_request(Protocol::OpenAiChat, &snapshot, stream)
        .expect_err("duplicate message keys must be refused");
    assert!(error.to_string().contains("repeats an object key"));

    // Array content is outside the fast subset and still decodes generally.
    let array =
        br#"{"model":"build","messages":[{"role":"user","content":[{"type":"text","text":"Q"}]}]}"#;
    let (snapshot, _, stream) =
        RequestSnapshot::parse(array, Protocol::OpenAiChat).expect("array body parses");
    let ir = decode_request(Protocol::OpenAiChat, &snapshot, stream).expect("array decodes");
    assert_eq!(ir.messages.len(), 1);

    // A field the fast shape does not own falls back instead of being dropped.
    let refusal =
        br#"{"model":"build","messages":[{"role":"assistant","content":null,"refusal":"no"}]}"#;
    let (snapshot, _, stream) =
        RequestSnapshot::parse(refusal, Protocol::OpenAiChat).expect("refusal body parses");
    let ir = decode_request(Protocol::OpenAiChat, &snapshot, stream).expect("refusal decodes");
    assert!(matches!(
        ir.messages[0].parts.as_slice(),
        [sluice_protocol::cross_request::RequestPart::Text { text, .. }] if text == "no"
    ));
}

#[test]
fn direct_responses_refuses_the_same_shapes_as_the_value_encoder() {
    use sluice_protocol::cross_request::{RequestIr, RequestMessage, RequestPart, RequestRole};

    let signed = RequestIr {
        messages: vec![RequestMessage {
            role: RequestRole::User,
            parts: vec![RequestPart::Text {
                text: "signed".into(),
                phase: None,
                signature: "sig".into(),
            }],
        }],
        ..RequestIr::default()
    };
    let direct = encode_request(
        Protocol::OpenAiResponses,
        &signed,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect_err("direct refuses a foreign signature");
    let value = encode_request_value(
        Protocol::OpenAiResponses,
        &signed,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect_err("value refuses a foreign signature");
    assert!(direct.to_string().contains("signature"));
    assert_eq!(direct.to_string(), value.to_string());

    let stopped = RequestIr {
        stop: vec!["STOP".into()],
        ..RequestIr::default()
    };
    let direct = encode_request(
        Protocol::OpenAiResponses,
        &stopped,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect_err("direct refuses stop sequences");
    let value = encode_request_value(
        Protocol::OpenAiResponses,
        &stopped,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect_err("value refuses stop sequences");
    assert_eq!(direct.to_string(), value.to_string());
}

#[test]
fn chat_fast_path_keeps_the_general_map_and_role_allowlist_refusals() {
    // Every body below is rejected by the general Chat decoder. The fast path
    // must never accept an array-shaped struct, a present-but-null role field,
    // or an extra sequence element that the general role allowlist rejects.
    let bodies: &[(&str, &[u8])] = &[
        (
            "array-shaped message",
            br#"{"model":"build","messages":[["user","Q",null,null]]}"#,
        ),
        (
            "array-shaped message with trailing element",
            br#"{"model":"build","messages":[["user","Q",null,null,"trailing"]]}"#,
        ),
        (
            "array-shaped tool call",
            br#"{"model":"build","messages":[{"role":"assistant","content":null,"tool_calls":[["call_0","function",["f","{}"]]]}]}"#,
        ),
        (
            "array-shaped tool function",
            br#"{"model":"build","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call_0","type":"function","function":["f","{}"]}]}]}"#,
        ),
        (
            "null tool_calls on user",
            br#"{"model":"build","messages":[{"role":"user","content":"Q","tool_calls":null}]}"#,
        ),
        (
            "null tool_call_id on assistant",
            br#"{"model":"build","messages":[{"role":"assistant","content":"Q","tool_call_id":null}]}"#,
        ),
        (
            "empty tool_call_id on assistant",
            br#"{"model":"build","messages":[{"role":"assistant","content":"Q","tool_call_id":""}]}"#,
        ),
        (
            "null tool_calls on system",
            br#"{"model":"build","messages":[{"role":"system","content":"S","tool_calls":null}]}"#,
        ),
        (
            "empty tool_calls on user",
            br#"{"model":"build","messages":[{"role":"user","content":"Q","tool_calls":[]}]}"#,
        ),
        (
            "null tool_call_id on user",
            br#"{"model":"build","messages":[{"role":"user","content":"Q","tool_call_id":null}]}"#,
        ),
        (
            "null tool_calls on tool",
            br#"{"model":"build","messages":[{"role":"tool","tool_call_id":"c","content":"R","tool_calls":null}]}"#,
        ),
        (
            "null role",
            br#"{"model":"build","messages":[{"role":null,"content":"Q"}]}"#,
        ),
        (
            "null role with trailing input",
            br#"{"model":"build","messages":[{"role":null,"content":"Q"}]} trailing"#,
        ),
    ];
    for (name, body) in bodies {
        let parsed = RequestSnapshot::parse(body, Protocol::OpenAiChat);
        let refused = match parsed {
            Ok((snapshot, _, stream)) => {
                decode_request(Protocol::OpenAiChat, &snapshot, stream).is_err()
            }
            Err(_) => true,
        };
        assert!(
            refused,
            "{name} must be refused: {}",
            String::from_utf8_lossy(body)
        );
    }

    // Controls: a plain message takes the fast path; an array content is a
    // general-path shape and must still decode; a null tool_calls on assistant
    // is present but its null value has no calls.
    for control in [
        br#"{"model":"build","messages":[{"role":"user","content":"Q"}]}"#.as_slice(),
        br#"{"model":"build","messages":[{"role":"user","content":[{"type":"text","text":"Q"}]}]}"#
            .as_slice(),
        br#"{"model":"build","messages":[{"role":"assistant","content":"Q","tool_calls":null}]}"#
            .as_slice(),
    ] {
        let (snapshot, _, stream) =
            RequestSnapshot::parse(control, Protocol::OpenAiChat).expect("control parses");
        assert!(
            decode_request(Protocol::OpenAiChat, &snapshot, stream).is_ok(),
            "control must decode: {}",
            String::from_utf8_lossy(control)
        );
    }
}

#[test]
fn direct_responses_uses_the_original_error_for_mixed_invalid_input() {
    use sluice_protocol::cross_request::{
        RequestIr, RequestMessage, RequestPart, RequestRole, ThinkingPart,
    };

    let mixed = RequestIr {
        messages: vec![RequestMessage {
            role: RequestRole::Assistant,
            parts: vec![RequestPart::Thinking(ThinkingPart {
                text: "visible plan".into(),
                id: String::new(),
                signature: String::new(),
                opaque: String::new(),
                origin: Some(Protocol::OpenAiChat),
            })],
        }],
        stop: vec!["STOP".into()],
        ..RequestIr::default()
    };
    let direct = encode_request(
        Protocol::OpenAiResponses,
        &mixed,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect_err("direct must refuse");
    let value = encode_request_value(
        Protocol::OpenAiResponses,
        &mixed,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect_err("value must refuse");
    // Foreign historical thinking text is dropped as a recorded loss instead
    // of refusing the conversion, so the later deterministic check is the
    // first failure both encoders agree on.
    assert_eq!(direct.to_string(), value.to_string());
    assert_eq!(direct.to_string(), "stop sequences cannot be represented");

    let mut mixed_tool = mixed.clone();
    mixed_tool.messages[0].parts = vec![RequestPart::ToolResult(
        sluice_protocol::cross_request::ToolResultPart {
            call_id: "call_0".into(),
            name: "f".into(),
            content: vec![RequestPart::Text {
                text: "x".into(),
                phase: None,
                signature: String::new(),
            }],
            is_error: false,
            content_is_array: false,
        },
    )];
    let direct = encode_request(
        Protocol::OpenAiResponses,
        &mixed_tool,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect_err("direct must refuse");
    let value = encode_request_value(
        Protocol::OpenAiResponses,
        &mixed_tool,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect_err("value must refuse");
    assert_eq!(direct.to_string(), value.to_string());
}

#[test]
fn direct_responses_matches_the_value_encoder_for_a_rich_transcript() {
    use sluice_protocol::cross_request::{
        RequestFormat, RequestFormatKind, RequestIr, RequestMessage, RequestPart, RequestRole,
        RequestTool, RequestToolChoice, ThinkingPart, ToolCallPart, ToolResultPart,
    };

    let ir = RequestIr {
        system: vec![RequestPart::Text {
            text: "system one".into(),
            phase: None,
            signature: String::new(),
        }],
        messages: vec![
            RequestMessage {
                role: RequestRole::User,
                parts: vec![RequestPart::Text {
                    text: "question".into(),
                    phase: None,
                    signature: String::new(),
                }],
            },
            RequestMessage {
                role: RequestRole::Assistant,
                parts: vec![
                    RequestPart::Thinking(ThinkingPart {
                        text: "summary".into(),
                        id: "rs_1".into(),
                        signature: String::new(),
                        opaque: "sealed".into(),
                        origin: Some(Protocol::OpenAiResponses),
                    }),
                    RequestPart::Text {
                        text: "answer".into(),
                        phase: None,
                        signature: String::new(),
                    },
                    RequestPart::ToolCall(ToolCallPart {
                        id: "call_1".into(),
                        name: "read_file".into(),
                        args: None,
                        args_text: r#"{"path":"a"}"#.into(),
                        signature: String::new(),
                    }),
                ],
            },
            RequestMessage {
                role: RequestRole::User,
                parts: vec![RequestPart::ToolResult(ToolResultPart {
                    call_id: "call_1".into(),
                    name: "read_file".into(),
                    content: vec![RequestPart::Text {
                        text: "file".into(),
                        phase: None,
                        signature: String::new(),
                    }],
                    is_error: false,
                    content_is_array: false,
                })],
            },
        ],
        tools: vec![RequestTool {
            name: "read_file".into(),
            description: "read".into(),
            parameters: serde_json::json!({"type":"object"}),
            strict: Some(true),
        }],
        tool_choice: Some(RequestToolChoice::Tool("read_file".into())),
        parallel_tool_calls: Some(true),
        max_tokens: Some(128),
        temperature: serde_json::Number::from_f64(0.2),
        top_p: serde_json::Number::from_f64(0.9),
        reasoning: Some(sluice_protocol::cross_request::RequestReasoning::Effort(
            "high".into(),
        )),
        reasoning_summary: Some("auto".into()),
        response_format: Some(RequestFormat {
            kind: RequestFormatKind::JsonSchema,
            name: "answer".into(),
            description: "answer schema".into(),
            schema: Some(serde_json::json!({"type":"object"})),
            strict: Some(true),
        }),
        verbosity: Some("low".into()),
        prompt_cache_key: Some("cache".into()),
        safety_identifier: Some("safe".into()),
        user: Some("user".into()),
        metadata: Some(serde_json::json!({"k":"v"})),
        client_metadata: Some(serde_json::json!({"c":1})),
        service_tier: Some("auto".into()),
        store: Some(true),
        include_encrypted: true,
        stream: true,
        ..RequestIr::default()
    };
    let direct = encode_request(
        Protocol::OpenAiResponses,
        &ir,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect("direct encodes a rich transcript");
    let value = encode_request_value(
        Protocol::OpenAiResponses,
        &ir,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect("value encodes a rich transcript");
    let direct: serde_json::Value = serde_json::from_slice(&direct).expect("direct JSON");
    let value: serde_json::Value =
        serde_json::from_slice(&serde_json::to_vec(&value).expect("value JSON")).expect("value");
    assert_eq!(direct, value);
}

#[test]
#[ignore = "profiling harness; run with --ignored"]
fn profile_request_conversion_loop() {
    for (from, to) in fixture::pairs() {
        let _ = request_conversion(from, to);
        let _ = stream_conversion(from, to);
    }
    let started = Instant::now();
    let mut rounds = 0u64;
    while started.elapsed().as_secs() < 15 {
        black_box(
            request_conversion(Protocol::OpenAiChat, Protocol::OpenAiResponses).expect("warm"),
        );
        rounds += 1;
    }
    black_box(rounds);
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn print_fixture_fingerprints() {
    for protocol in fixture::protocols() {
        let (len, hash) = fixture::source_fingerprint(protocol);
        println!(
            "{:?} len={} hash=0x{hash:016x} stream_frames={}",
            protocol,
            len,
            fixture::stream_frame_count(protocol)
        );
    }
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_request_decode_histogram() {
    use support::alloc::{histogram, HISTOGRAM_BUCKETS};
    let body = fixture::source_body(Protocol::OpenAiChat);
    let (snapshot, _, stream) = RequestSnapshot::parse(body, Protocol::OpenAiChat).expect("parse");
    let (decoded, stats) = measure(|| decode_request(Protocol::OpenAiChat, &snapshot, stream));
    let ir = decoded.expect("decode");
    println!(
        "decode openai-chat bytes={} count={}",
        stats.bytes, stats.count
    );
    let counts = histogram();
    for (index, count) in counts.iter().enumerate() {
        if *count > 0 {
            let upper = HISTOGRAM_BUCKETS[index];
            println!("size<={upper} count={count}");
        }
    }
    for (size, count) in support::alloc::sizes() {
        println!("exact size={size} count={count}");
    }
    let (encoded, stats) = measure(|| {
        encode_request_value(
            Protocol::OpenAiResponses,
            &ir,
            fixture::MODEL,
            &BodyOverrides::default(),
        )
    });
    encoded.expect("encode");
    println!(
        "encode openai-responses bytes={} count={}",
        stats.bytes, stats.count
    );
    let counts = histogram();
    for (index, count) in counts.iter().enumerate() {
        if *count > 0 {
            let upper = HISTOGRAM_BUCKETS[index];
            println!("size<={upper} count={count}");
        }
    }
    let direct = encode_request(
        Protocol::OpenAiResponses,
        &ir,
        fixture::MODEL,
        &BodyOverrides::default(),
    )
    .expect("direct encode");
    println!("direct openai-responses output_len={}", direct.len());
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_directed_conversion_cost() {
    for (from, to) in fixture::pairs() {
        // Build the fixture bodies and warm every lazy path before counting.
        let _ = request_conversion(from, to);
        let _ = stream_conversion(from, to);
    }
    let body_bytes = fixture::chat_request_body().len() as f64;
    println!(
        "fixture request_bytes={} messages={} tools={} tool_calls={} stream_deltas={} delta_bytes={} cpu_clock=thread",
        body_bytes,
        fixture::MESSAGE_COUNT,
        fixture::TOOL_COUNT,
        fixture::TOOL_CALL_COUNT,
        fixture::STREAM_DELTAS,
        fixture::DELTA_BYTES
    );
    let mut request_total = AllocStats::default();
    let mut stream_total = AllocStats::default();
    for (from, to) in fixture::pairs() {
        let request = request_cost(from, to).expect("request conversion");
        let request_cpu = request_cpu_us(from, to)
            .expect("request cpu")
            .map(|value| format!("{value:.1}"))
            .unwrap_or_else(|| "NA".into());
        let (decode, value, write) = phase_costs(from, to).expect("phase costs");
        let (stream, frames, wire_bytes) = stream_cost(from, to).expect("stream conversion");
        let stream_cpu = stream_cpu_us(from, to)
            .expect("stream cpu")
            .map(|value| format!("{value:.1}"))
            .unwrap_or_else(|| "NA".into());
        request_total.bytes += request.bytes;
        request_total.count += request.count;
        stream_total.bytes += stream.bytes;
        stream_total.count += stream.count;
        println!(
            "pair={}->{} request_bytes={} request_x={:.2} alloc_bytes={} alloc_count={} cpu_us={} phases_decode={}/{} value={}/{} serialize={}/{} stream_bytes={} stream_count={} stream_cpu_us={} stream_frames={} stream_wire_bytes={} stream_x={:.2}",
            from.as_str(),
            to.as_str(),
            body_bytes,
            request.bytes as f64 / body_bytes,
            request.bytes,
            request.count,
            request_cpu,
            decode.bytes,
            decode.count,
            value.bytes,
            value.count,
            write.bytes,
            write.count,
            stream.bytes,
            stream.count,
            stream_cpu,
            frames,
            wire_bytes,
            stream.bytes as f64 / wire_bytes.max(1) as f64,
        );
    }
    println!(
        "total request_alloc_bytes={} request_alloc_count={} stream_alloc_bytes={} stream_alloc_count={}",
        request_total.bytes, request_total.count, stream_total.bytes, stream_total.count
    );
}
