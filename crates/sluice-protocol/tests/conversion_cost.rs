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

use sluice_protocol::cross_request::{
    decode_request, encode_request, encode_request_value, PublicRequestOptions, RequestOptions,
    RequestView,
};
use sluice_protocol::snapshot::{BodyOverrides, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::{Protocol, RequestSnapshot};
use support::alloc::{measure, AllocStats, CountingAlloc};
use support::cost::{
    assert_every_pair_converts, inspect_view, measure_request as request_cost,
    measure_source_decode, measure_source_events, measure_source_events_chunked,
    measure_stream as stream_cost, measure_stream_scopes as stream_scopes, override_options,
    public_override_options, public_request_two_targets, public_request_workflow,
    request_conversion, request_conversion_body, request_conversion_public,
    request_conversion_with_options, stream_conversion, warm_fixture, PublicInspection,
    SourceEventClass, REQUEST_OVERRIDE_PAIRS,
};
use support::cpu::thread_cpu_ns;
use support::fixture;

#[global_allocator]
static ALLOC: CountingAlloc = CountingAlloc;

const CPU_ROUNDS: usize = 7;
const EXTERNAL_CPU_ROUNDS: usize = 15;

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

fn request_cpu_us_for(body: &[u8], to: Protocol) -> Result<Option<f64>, String> {
    let Some(_) = thread_cpu_ns() else {
        return Ok(None);
    };
    let mut samples = Vec::with_capacity(CPU_ROUNDS);
    for _ in 0..CPU_ROUNDS {
        let started = thread_cpu_ns().expect("thread CPU clock is available");
        let out = request_conversion_body(body, Protocol::OpenAiChat, to)?;
        let finished = thread_cpu_ns().expect("thread CPU clock is available");
        black_box(&out);
        samples.push((finished.saturating_sub(started)) as f64 / 1_000.0);
    }
    samples.sort_by(f64::total_cmp);
    Ok(Some(samples[samples.len() / 2]))
}

fn request_override_cpu_us(
    body: &[u8],
    from: Protocol,
    to: Protocol,
    options: &RequestOptions<'_>,
) -> Result<Option<f64>, String> {
    let Some(_) = thread_cpu_ns() else {
        return Ok(None);
    };
    let mut samples = Vec::with_capacity(EXTERNAL_CPU_ROUNDS);
    for _ in 0..EXTERNAL_CPU_ROUNDS {
        let started = thread_cpu_ns().expect("thread CPU clock is available");
        let out = request_conversion_with_options(body, from, to, options)?;
        let finished = thread_cpu_ns().expect("thread CPU clock is available");
        black_box(&out);
        samples.push((finished.saturating_sub(started)) as f64 / 1_000.0);
    }
    samples.sort_by(f64::total_cmp);
    Ok(Some(samples[samples.len() / 2]))
}

fn request_public_ab_cpu_us(
    body: &[u8],
    from: Protocol,
    to: Protocol,
    general: &RequestOptions<'_>,
    public: &PublicRequestOptions<'_>,
) -> Result<(Option<f64>, Option<f64>), String> {
    let Some(_) = thread_cpu_ns() else {
        return Ok((None, None));
    };
    let mut general_samples = Vec::with_capacity(CPU_ROUNDS);
    let mut public_samples = Vec::with_capacity(CPU_ROUNDS);
    for round in 0..CPU_ROUNDS * 2 {
        let started = thread_cpu_ns().expect("thread CPU clock is available");
        if round % 2 == 0 {
            let out = request_conversion_with_options(body, from, to, general)?;
            black_box(&out);
        } else {
            let out = request_conversion_public(body, from, to, public)?;
            black_box(&out);
        }
        let finished = thread_cpu_ns().expect("thread CPU clock is available");
        let sample = (finished.saturating_sub(started)) as f64 / 1_000.0;
        if round % 2 == 0 {
            general_samples.push(sample);
        } else {
            public_samples.push(sample);
        }
    }
    Ok((
        Some(median_cpu(general_samples)),
        Some(median_cpu(public_samples)),
    ))
}

/// The honest external request workflow a consumer can run with the public
/// API: one caller snapshot parse, one source validation, its inspection
/// projection, frozen-policy preparation with an exact bound, and a write
/// capped at that bound into a new buffer. It is deliberately wider than
/// `request_conversion_public`, which measures the snapshot parse plus the
/// one-shot encoder only.
fn public_external_workflow(
    body: &[u8],
    from: Protocol,
    to: Protocol,
    options: &PublicRequestOptions<'_>,
) -> Result<(Vec<u8>, bool, PublicInspection), String> {
    public_request_workflow(body, from, to, options)
}

fn request_public_external_cpu_us(
    body: &[u8],
    from: Protocol,
    to: Protocol,
    options: &PublicRequestOptions<'_>,
) -> Result<Option<f64>, String> {
    let Some(_) = thread_cpu_ns() else {
        return Ok(None);
    };
    let mut samples = Vec::with_capacity(EXTERNAL_CPU_ROUNDS);
    for _ in 0..EXTERNAL_CPU_ROUNDS {
        let started = thread_cpu_ns().expect("thread CPU clock is available");
        let out = public_external_workflow(body, from, to, options)?;
        let finished = thread_cpu_ns().expect("thread CPU clock is available");
        black_box(&out);
        samples.push((finished.saturating_sub(started)) as f64 / 1_000.0);
    }
    Ok(Some(median_cpu(samples)))
}

/// Diagnostic view-only CPU: the snapshot parse is deliberately outside the
/// timed region. It mirrors the narrower after-snapshot measurement and is not
/// the acceptance scope for the full workflow.
fn request_public_view_cpu_us(
    body: &[u8],
    from: Protocol,
    to: Protocol,
    options: &PublicRequestOptions<'_>,
) -> Result<Option<f64>, String> {
    let Some(_) = thread_cpu_ns() else {
        return Ok(None);
    };
    let (snapshot, _, _) = RequestSnapshot::parse_selected(body, from, SELECTED_REQUEST_MAX_BYTES)
        .map_err(|error| format!("parse: {error}"))?;
    let mut samples = Vec::with_capacity(EXTERNAL_CPU_ROUNDS);
    for _ in 0..EXTERNAL_CPU_ROUNDS {
        let started = thread_cpu_ns().expect("thread CPU clock is available");
        let view = RequestView::build(from, &snapshot)
            .map_err(|failure| format!("view: {:?}", failure.error))?;
        let inspection = inspect_view(&view);
        let plan = view
            .prepare(to, options)
            .map_err(|failure| format!("prepare: {:?}", failure.error))?;
        let bound = plan.output_bound();
        let mut out = Vec::new();
        let outcome = plan
            .encode_into(&mut out, bound)
            .map_err(|failure| format!("encode: {:?}", failure.error))?;
        let finished = thread_cpu_ns().expect("thread CPU clock is available");
        if out.len() != bound {
            return Err(format!(
                "exact bound drifted: wrote {} of {bound}",
                out.len()
            ));
        }
        black_box((out, inspection, outcome.direct));
        samples.push((finished.saturating_sub(started)) as f64 / 1_000.0);
    }
    Ok(Some(median_cpu(samples)))
}

fn request_public_one_shot_cpu_us(
    body: &[u8],
    from: Protocol,
    to: Protocol,
    options: &PublicRequestOptions<'_>,
) -> Result<Option<f64>, String> {
    let Some(_) = thread_cpu_ns() else {
        return Ok(None);
    };
    let mut samples = Vec::with_capacity(EXTERNAL_CPU_ROUNDS);
    for _ in 0..EXTERNAL_CPU_ROUNDS {
        let started = thread_cpu_ns().expect("thread CPU clock is available");
        let out = request_conversion_public(body, from, to, options)?;
        let finished = thread_cpu_ns().expect("thread CPU clock is available");
        black_box(&out);
        samples.push((finished.saturating_sub(started)) as f64 / 1_000.0);
    }
    Ok(Some(median_cpu(samples)))
}

fn source_decode_cpu_us(body: &[u8], from: Protocol) -> Result<Option<f64>, String> {
    let (snapshot, _, stream) =
        RequestSnapshot::parse_selected(body, from, SELECTED_REQUEST_MAX_BYTES)
            .map_err(|error| format!("parse: {error}"))?;
    let Some(_) = thread_cpu_ns() else {
        return Ok(None);
    };
    let mut samples = Vec::with_capacity(EXTERNAL_CPU_ROUNDS);
    for _ in 0..EXTERNAL_CPU_ROUNDS {
        let started = thread_cpu_ns().expect("thread CPU clock is available");
        let decoded = decode_request(from, &snapshot, stream);
        let finished = thread_cpu_ns().expect("thread CPU clock is available");
        let decoded = decoded.map_err(|error| format!("decode: {error}"))?;
        black_box(&decoded);
        samples.push((finished.saturating_sub(started)) as f64 / 1_000.0);
    }
    Ok(Some(median_cpu(samples)))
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

fn per_output(numerator: u64, output_bytes: usize) -> String {
    if output_bytes == 0 {
        "NA".into()
    } else {
        format!("{:.2}", numerator as f64 / output_bytes as f64)
    }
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
fn fixture_matches_the_aggregate_agent_request_shape() {
    let body: serde_json::Value =
        serde_json::from_slice(fixture::chat_request_body()).expect("fixture is JSON");
    let messages = body["messages"].as_array().expect("messages");
    let mut assistants = 0;
    let mut results = 0;
    for message in messages {
        match message["role"].as_str().expect("role") {
            "assistant" => {
                assistants += 1;
                assert_eq!(message["content"].as_str(), Some(""));
                let calls = message["tool_calls"].as_array().expect("tool calls");
                assert_eq!(calls.len(), 1);
                let arguments = calls[0]["function"]["arguments"]
                    .as_str()
                    .expect("stringified arguments");
                assert_eq!(arguments.len(), 70);
                let parsed: serde_json::Value =
                    serde_json::from_str(arguments).expect("arguments are JSON");
                assert_eq!(parsed["path"].as_str().map(str::len), Some(42));
                assert_eq!(parsed["pattern"].as_str().map(str::len), Some(4));
            }
            "tool" => {
                let content = message["content"].as_str().expect("tool result");
                let expected = if results % 8 == 0 {
                    (694, 14)
                } else {
                    (664, 13)
                };
                assert_eq!(content.len(), expected.0);
                assert_eq!(content.matches('\n').count(), expected.1);
                results += 1;
            }
            _ => {}
        }
    }
    assert_eq!(assistants, fixture::TOOL_CALL_COUNT);
    assert_eq!(results, fixture::TOOL_CALL_COUNT);
}

#[test]
fn stream_increments_are_measured_after_lifecycle_setup() {
    for (from, to) in fixture::pairs() {
        let (start, count) = fixture::stream_delta_scope(from);
        assert_eq!(count, fixture::STREAM_DELTAS);
        let frames = fixture::stream_frames(from);
        assert!(start + count <= frames.len());
        let scopes = stream_scopes(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        assert_eq!(scopes.delta_events, fixture::STREAM_DELTAS);
        assert!(scopes.delta_input_bytes > 0);
        assert!(
            scopes.cold_frames > 0 && scopes.cold_wire_bytes > 0,
            "{}->{} cold stream produced no downstream output",
            from.as_str(),
            to.as_str()
        );
        assert!(
            scopes.delta_output_bytes > 0,
            "{}->{} produced no text output",
            from.as_str(),
            to.as_str()
        );
        assert_eq!(
            scopes.delta_zero_output_events,
            0,
            "{}->{}: {} of {} delta pushes emitted no wire output ({} returned no frame); each text delta must surface output, and intentional buffering must be reported explicitly",
            from.as_str(),
            to.as_str(),
            scopes.delta_zero_output_events,
            scopes.delta_events,
            scopes.delta_no_frame_events,
        );
        assert!(
            scopes.deltas.count > 0,
            "{}->{} recorded no per-event allocations",
            from.as_str(),
            to.as_str()
        );
        assert_eq!(
            scopes.cold_frames,
            scopes.prefix_frames + scopes.delta_output_frames + scopes.suffix_frames,
            "{}->{} scope frame totals must partition the cold stream",
            from.as_str(),
            to.as_str()
        );
        assert_eq!(
            scopes.cold_wire_bytes,
            scopes.prefix_wire_bytes + scopes.delta_output_bytes + scopes.suffix_wire_bytes,
            "{}->{} scope output bytes must partition the cold stream",
            from.as_str(),
            to.as_str()
        );
        assert_eq!(
            scopes.cold.bytes,
            scopes.prefix.bytes + scopes.deltas.bytes + scopes.suffix.bytes,
            "{}->{} setup/delta/suffix allocation bytes must partition the cold stream",
            from.as_str(),
            to.as_str()
        );
        assert_eq!(
            scopes.cold.count,
            scopes.prefix.count + scopes.deltas.count + scopes.suffix.count,
            "{}->{} setup/delta/suffix allocation operations must partition the cold stream",
            from.as_str(),
            to.as_str()
        );
    }
}

#[test]
fn source_event_ledger_partitions_the_cold_stream_for_every_pair() {
    for (from, to) in fixture::pairs() {
        let scopes = measure_source_events(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        let (cold, frames, wire) = stream_cost(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        assert_eq!(
            (scopes.cold, scopes.cold_frames, scopes.cold_wire_bytes),
            (cold, frames, wire),
            "{}->{} source-event ledger must partition the cold stream",
            from.as_str(),
            to.as_str()
        );
        let mut summed = scopes.setup;
        let mut lifecycle = 0;
        let mut text = 0;
        let mut terminal = 0;
        for event in &scopes.events {
            summed += event.total();
            match event.class {
                SourceEventClass::Lifecycle => lifecycle += 1,
                SourceEventClass::Text => text += 1,
                SourceEventClass::Terminal => terminal += 1,
            }
        }
        assert_eq!(summed, scopes.cold);
        assert_eq!(lifecycle, fixture::stream_lifecycle_frames(from));
        assert_eq!(text, fixture::STREAM_DELTAS);
        assert_eq!(terminal, fixture::stream_terminal_frames(from));
        assert_eq!(
            scopes.retained_after_drop,
            0,
            "{}->{} ledger left retained state after the translator dropped",
            from.as_str(),
            to.as_str()
        );
    }
}

#[test]
fn chunked_source_streams_keep_the_fixture_text_and_scope_shape() {
    let full_text_bytes = fixture::full_text().len();
    for (from, to) in fixture::pairs() {
        for chunk_bytes in [16usize, 96, 1_536, full_text_bytes] {
            let frames = fixture::stream_frames_chunked(from, chunk_bytes);
            let lifecycle = fixture::stream_lifecycle_frames(from);
            let terminal = fixture::stream_terminal_frames(from);
            assert_eq!(
                frames.len(),
                lifecycle + full_text_bytes.div_ceil(chunk_bytes) + terminal,
                "{}->{} {chunk_bytes}B split frame count",
                from.as_str(),
                to.as_str()
            );
            let text_bytes: usize = frames[lifecycle..frames.len() - terminal]
                .iter()
                .map(fixture::source_frame_bytes)
                .sum();
            assert!(
                text_bytes >= full_text_bytes,
                "{}->{} {chunk_bytes}B split lost reply text",
                from.as_str(),
                to.as_str()
            );
            let scopes =
                measure_source_events_chunked(from, to, chunk_bytes).unwrap_or_else(|error| {
                    panic!("{}->{} {chunk_bytes}B: {error}", from.as_str(), to.as_str())
                });
            assert_eq!(scopes.retained_after_drop, 0);
            assert_eq!(
                scopes
                    .events
                    .iter()
                    .filter(|event| event.class == SourceEventClass::Text)
                    .count(),
                full_text_bytes.div_ceil(chunk_bytes)
            );
        }
    }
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
    assert_eq!(first.id, "call_000000");
    assert_eq!(first.name, "read_file");
    assert_eq!(first.args_text.len(), 70);
    assert!(first
        .args_text
        .starts_with(r#"{"path":"crates/sluice-protocol/src/module_00000.rs","pattern":"p000"}"#));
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
    assert_eq!(last.call_id, "call_000219");
    assert_eq!(last.name, "edit_file");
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

fn class_scope(
    scopes: &support::cost::SourceEventScopeCost,
    class: SourceEventClass,
) -> (AllocStats, usize, usize, usize) {
    let mut stats = AllocStats::default();
    let mut input = 0;
    let mut output = 0;
    let mut events = 0;
    for event in scopes.events.iter().filter(|event| event.class == class) {
        stats += event.total();
        input += event.input_bytes;
        output += event.output_bytes;
        events += 1;
    }
    (stats, input, output, events)
}

fn class_split(
    scopes: &support::cost::SourceEventScopeCost,
    class: SourceEventClass,
) -> (AllocStats, AllocStats) {
    let mut push = AllocStats::default();
    let mut drain = AllocStats::default();
    for event in scopes.events.iter().filter(|event| event.class == class) {
        push += event.push;
        drain += event.drain;
    }
    (push, drain)
}

fn ratio(value: u64, denominator: usize) -> f64 {
    if denominator == 0 {
        0.0
    } else {
        value as f64 / denominator as f64
    }
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_source_event_cost() {
    warm_fixture();
    for (from, to) in fixture::pairs() {
        let scopes = measure_source_events(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        let cold = stream_cost(from, to).expect("cold stream");
        assert_eq!(
            (scopes.cold, scopes.cold_frames, scopes.cold_wire_bytes),
            cold,
            "{}->{} source-event ledger must partition the cold stream",
            from.as_str(),
            to.as_str()
        );
        for class in [
            SourceEventClass::Lifecycle,
            SourceEventClass::Text,
            SourceEventClass::Terminal,
        ] {
            let (stats, input, output, events) = class_scope(&scopes, class);
            let (push, drain) = class_split(&scopes, class);
            println!(
                "source_scope={}->{} class={} events={} input_bytes={} output_bytes={} alloc_bytes={} growth_bytes={} allocs={} alloc_ops={} realloc_ops={} push_bytes={} push_allocs={} drain_bytes={} drain_allocs={} x_input={:.2} x_output={:.2}",
                from.as_str(),
                to.as_str(),
                class.as_str(),
                events,
                input,
                output,
                stats.bytes,
                stats.growth_bytes,
                stats.count,
                stats.alloc_count,
                stats.realloc_count,
                push.bytes,
                push.count,
                drain.bytes,
                drain.count,
                ratio(stats.bytes, input),
                ratio(stats.bytes, output),
            );
        }
        let mut worst_output = (0.0f64, 0usize, 0u64, 0usize, 0usize);
        let mut worst_input = (0.0f64, 0usize, 0u64, 0usize);
        let mut over_output = 0usize;
        let mut over_ops = 0usize;
        let mut zero_output_events = 0usize;
        let mut zero_output_bytes = 0u64;
        let mut worst_zero_output = 0u64;
        for event in scopes
            .events
            .iter()
            .filter(|event| event.class == SourceEventClass::Text)
        {
            let total = event.total();
            let input_x = ratio(total.bytes, event.input_bytes);
            if input_x > worst_input.0 {
                worst_input = (input_x, event.index, total.bytes, event.input_bytes);
            }
            if event.output_bytes == 0 {
                zero_output_events += 1;
                zero_output_bytes += total.bytes;
                worst_zero_output = worst_zero_output.max(total.bytes);
            } else {
                let output_x = ratio(total.bytes, event.output_bytes);
                if output_x > worst_output.0 {
                    worst_output = (
                        output_x,
                        event.index,
                        total.bytes,
                        event.output_bytes,
                        event.input_bytes,
                    );
                }
                if total.bytes > 2 * event.output_bytes as u64 {
                    over_output += 1;
                }
            }
            if total.count > 5 {
                over_ops += 1;
            }
        }
        let text_total = class_scope(&scopes, SourceEventClass::Text).0;
        println!(
            "source_event={}->{} text_events={} text_output_bytes={} text_total_x_output={:.2} text_total_x_input={:.2} text_over_2x_output={} text_over_5_ops={} text_zero_output_events={} text_zero_output_total_bytes={} text_zero_output_worst_bytes={} worst_total_index={} worst_total_bytes={} worst_total_output_bytes={} worst_total_input_bytes={} worst_total_x_output={:.2} worst_total_x_input={:.2} worst_input_index={} worst_input_bytes={} worst_input_input_bytes={} worst_input_x_input={:.2} retained_peak={} retained_final={} retained_after_drop={}",
            from.as_str(),
            to.as_str(),
            scopes
                .events
                .iter()
                .filter(|event| event.class == SourceEventClass::Text)
                .count(),
            class_scope(&scopes, SourceEventClass::Text).2,
            ratio(
                text_total.bytes,
                class_scope(&scopes, SourceEventClass::Text).2
            ),
            ratio(
                text_total.bytes,
                class_scope(&scopes, SourceEventClass::Text).1
            ),
            over_output,
            over_ops,
            zero_output_events,
            zero_output_bytes,
            worst_zero_output,
            worst_output.1,
            worst_output.2,
            worst_output.3,
            worst_output.4,
            worst_output.0,
            ratio(worst_output.2, worst_output.4),
            worst_input.1,
            worst_input.2,
            worst_input.3,
            worst_input.0,
            scopes.retained_peak,
            scopes.retained_final,
            scopes.retained_after_drop,
        );
    }
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_request_override_cost() {
    let options = override_options(fixture::MODEL);
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let body = fixture::source_body(from);
        let (converted, stats) =
            measure(|| request_conversion_with_options(body, from, to, &options));
        let output = converted.expect("override conversion");
        let cpu = request_override_cpu_us(body, from, to, &options)
            .expect("override cpu")
            .map(|value| format!("{value:.1}"))
            .unwrap_or_else(|| "NA".into());
        println!(
            "request_override={}->{} input_bytes={} output_bytes={} alloc_bytes={} growth_bytes={} allocs={} alloc_ops={} realloc_ops={} growth_x_input={:.3} ops_target_le_100={} growth_target_le_1_5x={} cpu_us={}",
            from.as_str(),
            to.as_str(),
            body.len(),
            output.len(),
            stats.bytes,
            stats.growth_bytes,
            stats.count,
            stats.alloc_count,
            stats.realloc_count,
            stats.growth_bytes as f64 / body.len() as f64,
            stats.count <= 100,
            stats.growth_bytes <= body.len() as u64 * 3 / 2,
            cpu,
        );
        let decode = measure_source_decode(from).expect("source decode");
        println!(
            "request_source_decode={} input_bytes={} parse_bytes={} parse_growth={} parse_allocs={} decode_bytes={} decode_growth={} decode_allocs={}",
            from.as_str(),
            decode.input_bytes,
            decode.parse.bytes,
            decode.parse.growth_bytes,
            decode.parse.count,
            decode.decode.bytes,
            decode.decode.growth_bytes,
            decode.decode.count,
        );
    }
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_request_public_cost() {
    warm_fixture();
    let general_options = override_options(fixture::MODEL);
    let public_options = public_override_options(fixture::MODEL);
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let body = fixture::source_body(from);
        let (general, general_stats) =
            measure(|| request_conversion_with_options(body, from, to, &general_options));
        let general = general.expect("general conversion");
        let (public, public_stats) =
            measure(|| request_conversion_public(body, from, to, &public_options));
        let (public, direct) = public.expect("public conversion");
        let (general_cpu, public_cpu) =
            request_public_ab_cpu_us(body, from, to, &general_options, &public_options)
                .expect("public A/B cpu");
        println!(
            "request_public={}->{} input_bytes={} general_output_bytes={} public_output_bytes={} general_alloc_bytes={} general_growth_bytes={} general_allocs={} public_alloc_bytes={} public_growth_bytes={} public_allocs={} public_growth_x_input={:.3} public_ops_target_le_100={} public_growth_target_le_1_5x={} direct={} general_cpu_us={} public_cpu_us={}",
            from.as_str(),
            to.as_str(),
            body.len(),
            general.len(),
            public.len(),
            general_stats.bytes,
            general_stats.growth_bytes,
            general_stats.count,
            public_stats.bytes,
            public_stats.growth_bytes,
            public_stats.count,
            public_stats.growth_bytes as f64 / body.len() as f64,
            public_stats.count <= 100,
            public_stats.growth_bytes <= body.len() as u64 * 3 / 2,
            direct,
            general_cpu
                .map(|value| format!("{value:.1}"))
                .unwrap_or_else(|| "NA".into()),
            public_cpu
                .map(|value| format!("{value:.1}"))
                .unwrap_or_else(|| "NA".into()),
        );
    }
}

fn sum_stats(stats: &[AllocStats]) -> AllocStats {
    let mut total = AllocStats::default();
    for stat in stats {
        total += *stat;
    }
    total
}

#[test]
fn public_external_workflow_inspects_media_and_history_and_writes_the_exact_bound() {
    warm_fixture();
    let general_options = override_options(fixture::MODEL);
    let public_options = public_override_options(fixture::MODEL);
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let body = fixture::rich_source_body(from);
        let (workflow, _) = measure(|| public_external_workflow(body, from, to, &public_options));
        let (out, direct, inspection) = workflow.unwrap_or_else(|error| {
            panic!(
                "{}->{} external workflow: {error}",
                from.as_str(),
                to.as_str()
            )
        });
        assert!(
            direct,
            "{}->{} external workflow took the canonical fallback",
            from.as_str(),
            to.as_str()
        );
        assert_eq!(inspection.parts, inspection.images + inspection.thinking);
        assert!(
            inspection.images > 0 && inspection.thinking > 0,
            "{}->{} inspection saw {} images and {} thinking parts",
            from.as_str(),
            to.as_str(),
            inspection.images,
            inspection.thinking
        );
        assert!(
            inspection.bytes > 0,
            "{}->{} inspection read no part fields",
            from.as_str(),
            to.as_str()
        );
        let (general, _) =
            measure(|| request_conversion_with_options(body, from, to, &general_options));
        let general = general.unwrap_or_else(|error| {
            panic!(
                "{}->{} general conversion: {error}",
                from.as_str(),
                to.as_str()
            )
        });
        assert_eq!(
            serde_json::from_slice::<serde_json::Value>(&out).unwrap(),
            serde_json::from_slice::<serde_json::Value>(&general).unwrap(),
            "{}->{} external workflow drifted from the equal-override canonical body",
            from.as_str(),
            to.as_str()
        );
    }
}

/// The optional second target reuses the one validated view and is not part of
/// the primary per-direction workflow measurement.
#[test]
fn one_validated_view_serves_an_optional_second_target() {
    warm_fixture();
    let public_options = public_override_options(fixture::MODEL);
    let source = Protocol::AnthropicMessages;
    let first_target = Protocol::OpenAiChat;
    let second_target = Protocol::OpenAiResponses;
    let body = fixture::rich_source_body(source);
    let (both, _) = measure(|| {
        public_request_two_targets(body, source, first_target, second_target, &public_options)
    });
    let both =
        both.unwrap_or_else(|error| panic!("{} two-target workflow: {error}", source.as_str()));
    let two_inspection = both.inspection;
    let first = both.first;
    let second = both.second;
    assert_eq!(
        two_inspection.parts,
        two_inspection.images + two_inspection.thinking
    );
    assert!(two_inspection.images > 0 && two_inspection.thinking > 0);
    assert!(two_inspection.bytes > 0);
    black_box((first.direct, second.direct));

    let (first_reference, _, first_inspection) =
        public_external_workflow(body, source, first_target, &public_options)
            .expect("first target reference");
    let (second_reference, _, second_inspection) =
        public_external_workflow(body, source, second_target, &public_options)
            .expect("second target reference");
    assert_eq!(first.body, first_reference);
    assert_eq!(second.body, second_reference);
    assert_eq!(two_inspection, first_inspection);
    assert_eq!(two_inspection, second_inspection);
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_public_external_request_cost() {
    warm_fixture();
    let general_options = override_options(fixture::MODEL);
    let public_options = public_override_options(fixture::MODEL);
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let body = fixture::rich_source_body(from);
        let (workflow, full_stats) =
            measure(|| public_external_workflow(body, from, to, &public_options));
        let (out, direct, inspection) = workflow.expect("external workflow");
        assert!(
            direct,
            "{}->{} external workflow took the canonical fallback",
            from.as_str(),
            to.as_str()
        );
        assert_eq!(inspection.parts, inspection.images + inspection.thinking);
        assert!(inspection.images > 0 && inspection.thinking > 0);
        assert!(inspection.bytes > 0);

        let (general, general_stats) =
            measure(|| request_conversion_with_options(body, from, to, &general_options));
        let general = general.expect("general conversion");
        let (one_shot, one_shot_stats) =
            measure(|| request_conversion_public(body, from, to, &public_options));
        let (one_shot, one_shot_direct) = one_shot.expect("public one-shot conversion");
        assert!(one_shot_direct);

        // Each step is measured after the preceding value exists, mirroring
        // the external sequence. Their sum is checked against the single
        // full-workflow measurement below.
        let (parsed, parse_stats) =
            measure(|| RequestSnapshot::parse_selected(body, from, SELECTED_REQUEST_MAX_BYTES));
        let (snapshot, _, _) = parsed.expect("parse");
        let (view, build_stats) = measure(|| RequestView::build(from, &snapshot));
        let view = view.expect("view");
        let (step_inspection, inspect_stats) = measure(|| inspect_view(&view));
        let (plan, prepare_stats) = measure(|| view.prepare(to, &public_options));
        let plan = plan.expect("prepare");
        let (step_out, write_stats) = measure(|| {
            let mut out = Vec::new();
            let outcome = plan
                .encode_into(&mut out, plan.output_bound())
                .expect("encode");
            (out, outcome.direct)
        });
        assert_eq!(step_out.0.len(), plan.output_bound());
        assert!(step_out.1);
        assert_eq!(step_out.0, out);
        assert_eq!(step_inspection, inspection);
        let step_sum = sum_stats(&[
            parse_stats,
            build_stats,
            inspect_stats,
            prepare_stats,
            write_stats,
        ]);
        let steps_match = step_sum == full_stats;
        assert!(
            steps_match,
            "{}->{} step split drifted from the single workflow measurement: steps {step_sum:?}, full {full_stats:?}",
            from.as_str(),
            to.as_str()
        );
        let after_snapshot = sum_stats(&[build_stats, inspect_stats, prepare_stats, write_stats]);

        let workflow_cpu =
            request_public_external_cpu_us(body, from, to, &public_options).expect("external cpu");
        let view_cpu = request_public_view_cpu_us(body, from, to, &public_options)
            .expect("after-snapshot cpu");
        let one_shot_cpu =
            request_public_one_shot_cpu_us(body, from, to, &public_options).expect("one-shot cpu");
        let old_cpu = request_override_cpu_us(body, from, to, &general_options).expect("old cpu");
        println!(
            "public_external={}->{} input_bytes={} output_bytes={} exact_bound_bytes={} parts={} images={} thinking={} inspect_bytes={} direct={} full_alloc_bytes={} full_growth_bytes={} full_allocs={} growth_x_input={:.3} growth_target_le_1_5x={} ops_target_le_100={} after_snapshot_alloc_bytes={} after_snapshot_growth_bytes={} after_snapshot_allocs={} after_snapshot_diag=true encode_scope_alloc_bytes={} encode_scope_growth_bytes={} encode_scope_allocs={} old_alloc_bytes={} old_growth_bytes={} old_allocs={} old_growth_x_input={:.3} parse_alloc_bytes={} parse_growth_bytes={} parse_allocs={} build_alloc_bytes={} build_growth_bytes={} build_allocs={} inspect_alloc_bytes={} inspect_growth_bytes={} inspect_allocs={} prepare_alloc_bytes={} prepare_growth_bytes={} prepare_allocs={} write_alloc_bytes={} write_growth_bytes={} write_allocs={} step_sum_matches_full={} workflow_cpu_us={} after_snapshot_cpu_us_diag={} one_shot_cpu_us={} old_cpu_us={} cpu_target_982_us={}",
            from.as_str(),
            to.as_str(),
            body.len(),
            out.len(),
            out.len(),
            inspection.parts,
            inspection.images,
            inspection.thinking,
            inspection.bytes,
            direct,
            full_stats.bytes,
            full_stats.growth_bytes,
            full_stats.count,
            full_stats.growth_bytes as f64 / body.len() as f64,
            full_stats.growth_bytes <= body.len() as u64 * 3 / 2,
            full_stats.count <= 100,
            after_snapshot.bytes,
            after_snapshot.growth_bytes,
            after_snapshot.count,
            one_shot_stats.bytes,
            one_shot_stats.growth_bytes,
            one_shot_stats.count,
            general_stats.bytes,
            general_stats.growth_bytes,
            general_stats.count,
            general_stats.growth_bytes as f64 / body.len() as f64,
            parse_stats.bytes,
            parse_stats.growth_bytes,
            parse_stats.count,
            build_stats.bytes,
            build_stats.growth_bytes,
            build_stats.count,
            inspect_stats.bytes,
            inspect_stats.growth_bytes,
            inspect_stats.count,
            prepare_stats.bytes,
            prepare_stats.growth_bytes,
            prepare_stats.count,
            write_stats.bytes,
            write_stats.growth_bytes,
            write_stats.count,
            steps_match,
            workflow_cpu
                .map(|value| format!("{value:.1}"))
                .unwrap_or_else(|| "NA".into()),
            view_cpu
                .map(|value| format!("{value:.1}"))
                .unwrap_or_else(|| "NA".into()),
            one_shot_cpu
                .map(|value| format!("{value:.1}"))
                .unwrap_or_else(|| "NA".into()),
            old_cpu
                .map(|value| format!("{value:.1}"))
                .unwrap_or_else(|| "NA".into()),
            workflow_cpu
                .map(|value| (value < 982.0).to_string())
                .unwrap_or_else(|| "NA".into()),
        );
        assert!(
            full_stats.growth_bytes <= body.len() as u64 * 3 / 2,
            "{}->{} full workflow growth {} exceeds 1.5x input {}",
            from.as_str(),
            to.as_str(),
            full_stats.growth_bytes,
            body.len()
        );
        assert!(
            full_stats.count <= 100,
            "{}->{} full workflow used {} allocating operations, target <=100",
            from.as_str(),
            to.as_str(),
            full_stats.count
        );
        if let Some(cpu) = workflow_cpu {
            assert!(
                cpu < 982.0,
                "{}->{} full workflow {cpu:.1} us exceeds 982 us",
                from.as_str(),
                to.as_str()
            );
        }
        assert_eq!(
            general.len(),
            out.len(),
            "{}->{} equal-override canonical byte length",
            from.as_str(),
            to.as_str()
        );
        black_box(general);
        black_box(one_shot);

        if from == Protocol::AnthropicMessages {
            let (snapshot, _, stream) =
                RequestSnapshot::parse_selected(body, from, SELECTED_REQUEST_MAX_BYTES)
                    .expect("messages parse");
            let (decoded, decode_stats) = measure(|| decode_request(from, &snapshot, stream));
            decoded.expect("messages source decode");
            let decode_cpu = source_decode_cpu_us(body, from).expect("source decode cpu");
            println!(
                "rich_messages_source_decode input_bytes={} alloc_bytes={} growth_bytes={} allocs={} cpu_us={}",
                body.len(),
                decode_stats.bytes,
                decode_stats.growth_bytes,
                decode_stats.count,
                decode_cpu
                    .map(|value| format!("{value:.1}"))
                    .unwrap_or_else(|| "NA".into()),
            );
        }
    }

    // One input size and one validated view reused for a second target. This is
    // deliberately outside the per-direction full-workflow denominator.
    let source = Protocol::AnthropicMessages;
    let first_target = Protocol::OpenAiChat;
    let second_target = Protocol::OpenAiResponses;
    let body = fixture::rich_source_body(source);
    let (both, two_target_stats) = measure(|| {
        public_request_two_targets(body, source, first_target, second_target, &public_options)
    });
    let both = both.expect("two-target reuse");
    let two_inspection = both.inspection;
    let first = both.first;
    let second = both.second;
    assert_eq!(
        two_inspection.parts,
        two_inspection.images + two_inspection.thinking
    );
    assert!(two_inspection.images > 0 && two_inspection.thinking > 0);
    let (first_reference, _, first_inspection) =
        public_external_workflow(body, source, first_target, &public_options)
            .expect("first target reference");
    let (second_reference, _, second_inspection) =
        public_external_workflow(body, source, second_target, &public_options)
            .expect("second target reference");
    assert_eq!(first.body, first_reference);
    assert_eq!(second.body, second_reference);
    assert_eq!(two_inspection, first_inspection);
    assert_eq!(two_inspection, second_inspection);
    println!(
        "second_target_reuse={}->{}|{} input_bytes={} parts={} images={} thinking={} first_output_bytes={} first_direct={} second_output_bytes={} second_direct={} full_alloc_bytes={} full_growth_bytes={} full_allocs={} primary_denominator=false",
        source.as_str(),
        first_target.as_str(),
        second_target.as_str(),
        body.len(),
        two_inspection.parts,
        two_inspection.images,
        two_inspection.thinking,
        first.body.len(),
        first.direct,
        second.body.len(),
        second.direct,
        two_target_stats.bytes,
        two_target_stats.growth_bytes,
        two_target_stats.count,
    );
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_retained_text_live_memory() {
    warm_fixture();
    for (from, to) in fixture::pairs() {
        let default = measure_source_events(from, to).expect("default stream");
        print!(
            "retained={}->{} full_text_bytes={} default_peak={} default_final={} default_after_drop={}",
            from.as_str(),
            to.as_str(),
            fixture::STREAM_DELTAS * fixture::DELTA_BYTES,
            default.retained_peak,
            default.retained_final,
            default.retained_after_drop,
        );
        for chunk_bytes in [16usize, 48, 96, 384, 1536, 15_360] {
            let scoped = support::cost::measure_source_events_chunked(from, to, chunk_bytes)
                .expect("chunked stream");
            print!(
                " chunk_{chunk_bytes}_peak={} chunk_{chunk_bytes}_final={} chunk_{chunk_bytes}_after_drop={}",
                scoped.retained_peak, scoped.retained_final, scoped.retained_after_drop
            );
        }
        println!();
    }
}

fn padded_budget(stats: AllocStats) -> (u64, u64, u64) {
    (
        stats.bytes.saturating_mul(105).div_ceil(100),
        stats.growth_bytes.saturating_mul(105).div_ceil(100),
        stats.count.saturating_mul(105).div_ceil(100),
    )
}

fn padded_count(value: u64) -> u64 {
    value.saturating_mul(105).div_ceil(100)
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn print_round_three_budget_tables() {
    warm_fixture();
    println!("const SOURCE_EVENT_BUDGETS: &[(Protocol, Protocol, SourceEventBudget)] = &[");
    for (from, to) in fixture::pairs() {
        let scopes = measure_source_events(from, to).expect("source events");
        let mut tables = Vec::new();
        for class in [
            SourceEventClass::Lifecycle,
            SourceEventClass::Text,
            SourceEventClass::Terminal,
        ] {
            let (stats, _, _, _) = class_scope(&scopes, class);
            tables.push(padded_budget(stats));
        }
        println!(
            "    ({:?}, {:?}, SourceEventBudget {{ lifecycle: Budget {{ bytes: {}, growth_bytes: {}, ops: {} }}, text: Budget {{ bytes: {}, growth_bytes: {}, ops: {} }}, terminal: Budget {{ bytes: {}, growth_bytes: {}, ops: {} }}, retained_peak: {} }}),",
            from,
            to,
            tables[0].0,
            tables[0].1,
            tables[0].2,
            tables[1].0,
            tables[1].1,
            tables[1].2,
            tables[2].0,
            tables[2].1,
            tables[2].2,
            padded_count(scopes.retained_peak),
        );
    }
    println!("];");
    println!("const REQUEST_OVERRIDE_BUDGETS: &[(Protocol, Protocol, Budget)] = &[");
    let options = override_options(fixture::MODEL);
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let body = fixture::source_body(from);
        let (converted, stats) =
            measure(|| request_conversion_with_options(body, from, to, &options));
        converted.expect("override conversion");
        let (bytes, growth, ops) = padded_budget(stats);
        println!(
            "    ({:?}, {:?}, Budget {{ bytes: {}, growth_bytes: {}, ops: {} }}),",
            from, to, bytes, growth, ops
        );
    }
    println!("];");
    println!("const PUBLIC_REQUEST_BUDGETS: &[(Protocol, Protocol, Budget)] = &[");
    let public = public_override_options(fixture::MODEL);
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let body = fixture::source_body(from);
        let (converted, stats) = measure(|| request_conversion_public(body, from, to, &public));
        converted.expect("public conversion");
        let (bytes, growth, ops) = padded_budget(stats);
        println!(
            "    ({:?}, {:?}, Budget {{ bytes: {}, growth_bytes: {}, ops: {} }}),",
            from, to, bytes, growth, ops
        );
    }
    println!("];");
    println!("const PUBLIC_EXTERNAL_BUDGETS: &[(Protocol, Protocol, Budget)] = &[");
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let body = fixture::rich_source_body(from);
        let (workflow, stats) = measure(|| public_request_workflow(body, from, to, &public));
        workflow.expect("public external conversion");
        let (bytes, growth, ops) = padded_budget(stats);
        println!(
            "    ({:?}, {:?}, Budget {{ bytes: {}, growth_bytes: {}, ops: {} }}),",
            from, to, bytes, growth, ops
        );
    }
    println!("];");
    println!("const SOURCE_DECODE_BUDGETS: &[(Protocol, Budget, Budget)] = &[");
    for protocol in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
    ] {
        let decode = measure_source_decode(protocol).expect("decode");
        let (parse_bytes, parse_growth, parse_ops) = padded_budget(decode.parse);
        let (bytes, growth, ops) = padded_budget(decode.decode);
        println!(
            "    ({:?}, Budget {{ bytes: {}, growth_bytes: {}, ops: {} }}, Budget {{ bytes: {}, growth_bytes: {}, ops: {} }}),",
            protocol, parse_bytes, parse_growth, parse_ops, bytes, growth, ops
        );
    }
    println!("];");
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_directed_conversion_cost() {
    for (from, to) in fixture::pairs() {
        // Build the fixture bodies and warm every lazy path before counting.
        let _ = request_conversion(from, to);
        let _ = stream_conversion(from, to);
        let _ = stream_scopes(from, to);
    }
    let chat_bytes = fixture::chat_request_body().len();
    println!(
        "fixture chat_request_bytes={} messages={} tools={} tool_calls={} stream_deltas={} delta_bytes={} cpu_clock=thread alloc_mode=full_and_positive_growth",
        chat_bytes,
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
        let source_bytes = fixture::source_body(from).len();
        let source_denominator = source_bytes as f64;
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
        let stream_input: usize = fixture::stream_frames(from)
            .iter()
            .map(fixture::source_frame_bytes)
            .sum();
        let cold_x_wire = per_output(stream.bytes, wire_bytes);
        let cold_growth_x_wire = per_output(stream.growth_bytes, wire_bytes);
        request_total += request;
        stream_total += stream;
        println!(
            "pair={}->{} request_input_bytes={} request_alloc_bytes={} request_x_input={:.2} request_growth_bytes={} request_growth_x_input={:.2} request_allocs={} request_alloc_ops={} request_realloc_ops={} cpu_us={} phases_decode_full={}/{} value_full={}/{} serialize_full={}/{}",
            from.as_str(),
            to.as_str(),
            source_bytes,
            request.bytes,
            request.bytes as f64 / source_denominator,
            request.growth_bytes,
            request.growth_bytes as f64 / source_denominator,
            request.count,
            request.alloc_count,
            request.realloc_count,
            request_cpu,
            decode.bytes,
            decode.count,
            value.bytes,
            value.count,
            write.bytes,
            write.count,
        );
        println!(
            "stream={}->{} cold_alloc_bytes={} cold_growth_bytes={} cold_x_wire={} cold_growth_x_wire={} cold_allocs={} cold_alloc_ops={} cold_realloc_ops={} stream_cpu_us={} stream_frames={} stream_input_bytes={} cold_wire_bytes={}",
            from.as_str(),
            to.as_str(),
            stream.bytes,
            stream.growth_bytes,
            cold_x_wire,
            cold_growth_x_wire,
            stream.count,
            stream.alloc_count,
            stream.realloc_count,
            stream_cpu,
            frames,
            stream_input,
            wire_bytes,
        );
        let scopes = stream_scopes(from, to).expect("stream scopes");
        let delta_bytes_per_output = per_output(scopes.deltas.bytes, scopes.delta_output_bytes);
        let delta_growth_per_output =
            per_output(scopes.deltas.growth_bytes, scopes.delta_output_bytes);
        let max_event_per_output = if scopes.delta_output_events > 0 {
            format!("{:.2}", scopes.max_delta_bytes_per_output)
        } else {
            "NA".into()
        };
        let max_event_growth_per_output = if scopes.delta_output_events > 0 {
            format!("{:.2}", scopes.max_delta_growth_per_output)
        } else {
            "NA".into()
        };
        let mut event_allocs = scopes.delta_event_allocs.clone();
        event_allocs.sort_unstable();
        let mut event_bytes = scopes.delta_event_alloc_bytes.clone();
        event_bytes.sort_unstable();
        let median_allocs = event_allocs
            .get(event_allocs.len() / 2)
            .copied()
            .unwrap_or(0);
        let median_bytes = event_bytes.get(event_bytes.len() / 2).copied().unwrap_or(0);
        let first_allocs = scopes.delta_event_allocs.first().copied().unwrap_or(0);
        let first_bytes = scopes.delta_event_alloc_bytes.first().copied().unwrap_or(0);
        let first_growth = scopes
            .delta_event_growth_bytes
            .first()
            .copied()
            .unwrap_or(0);
        let first_frames = scopes
            .delta_event_output_frames
            .first()
            .copied()
            .unwrap_or(0);
        let first_output = scopes
            .delta_event_output_bytes
            .first()
            .copied()
            .unwrap_or(0);
        let first_x_output = per_output(first_bytes, first_output);
        let first_growth_x_output = per_output(first_growth, first_output);
        let steady_max_allocs = scopes
            .delta_event_allocs
            .iter()
            .skip(1)
            .copied()
            .max()
            .unwrap_or(0);
        let steady_max_alloc_bytes = scopes
            .delta_event_alloc_bytes
            .iter()
            .skip(1)
            .copied()
            .max()
            .unwrap_or(0);
        let (steady_max_x_output, steady_max_growth_x_output) = scopes
            .delta_event_alloc_bytes
            .iter()
            .zip(&scopes.delta_event_growth_bytes)
            .zip(&scopes.delta_event_output_bytes)
            .skip(1)
            .filter(|(_, output)| **output > 0)
            .fold(
                (0.0f64, 0.0f64),
                |(full, growth), ((bytes, grow), output)| {
                    (
                        full.max(*bytes as f64 / *output as f64),
                        growth.max(*grow as f64 / *output as f64),
                    )
                },
            );
        let peak_index = scopes
            .delta_event_alloc_bytes
            .iter()
            .enumerate()
            .max_by_key(|(_, bytes)| **bytes)
            .map(|(index, _)| index)
            .unwrap_or(0);
        let peak_alloc_bytes = scopes
            .delta_event_alloc_bytes
            .get(peak_index)
            .copied()
            .unwrap_or(0);
        let peak_alloc_output = scopes
            .delta_event_output_bytes
            .get(peak_index)
            .copied()
            .unwrap_or(0);
        let peak_alloc_x_output = per_output(peak_alloc_bytes, peak_alloc_output);
        let peak_growth_index = scopes
            .delta_event_growth_bytes
            .iter()
            .enumerate()
            .max_by_key(|(_, bytes)| **bytes)
            .map(|(index, _)| index)
            .unwrap_or(0);
        let peak_growth_bytes = scopes
            .delta_event_growth_bytes
            .get(peak_growth_index)
            .copied()
            .unwrap_or(0);
        let peak_growth_output = scopes
            .delta_event_output_bytes
            .get(peak_growth_index)
            .copied()
            .unwrap_or(0);
        let peak_growth_x_output = per_output(peak_growth_bytes, peak_growth_output);
        let over_5_allocs = scopes
            .delta_event_allocs
            .iter()
            .filter(|allocs| **allocs > 5)
            .count();
        let over_2x_output = scopes
            .delta_event_alloc_bytes
            .iter()
            .zip(&scopes.delta_event_output_bytes)
            .filter(|(bytes, output)| **bytes > 2 * **output as u64)
            .count();
        let over_2x_growth = scopes
            .delta_event_growth_bytes
            .iter()
            .zip(&scopes.delta_event_output_bytes)
            .filter(|(bytes, output)| **bytes > 2 * **output as u64)
            .count();
        let first_target_ok = first_allocs <= 5
            && first_bytes <= 2 * first_output as u64
            && first_growth <= 2 * first_output as u64;
        let steady_target_ok = steady_max_allocs <= 5
            && steady_max_x_output <= 2.0
            && steady_max_growth_x_output <= 2.0;
        let worst_target_ok = scopes.max_delta_allocs <= 5
            && scopes.max_delta_bytes_per_output <= 2.0
            && scopes.max_delta_growth_per_output <= 2.0;
        println!(
            "scope={}->{} delta_events={} delta_zero_output_events={} delta_no_frame_events={} delta_input_bytes={} delta_output_bytes={} delta_output_frames={} delta_output_events={} delta_alloc_bytes={} delta_growth_bytes={} delta_allocs={} delta_alloc_ops={} delta_realloc_ops={} delta_x_output={} delta_growth_x_output={} delta_median_allocs={} delta_median_alloc_bytes={} first_delta_allocs={} first_delta_alloc_bytes={} first_delta_growth_bytes={} first_delta_output_frames={} first_delta_output_bytes={} first_delta_x_output={} first_delta_growth_x_output={} max_event_alloc_bytes={} max_event_growth_bytes={} max_event_allocs={} max_event_x_output={} max_event_growth_x_output={} prefix_alloc_bytes={} prefix_growth_bytes={} prefix_allocs={} prefix_output_bytes={} suffix_alloc_bytes={} suffix_growth_bytes={} suffix_allocs={} suffix_output_bytes={} cold_total_alloc_bytes={} cold_total_growth_bytes={} cold_total_allocs={} steady_max_allocs={} steady_max_alloc_bytes={} steady_max_x_output={:.2} steady_max_growth_x_output={:.2} peak_alloc_bytes={} peak_alloc_output_bytes={} peak_alloc_x_output={} peak_growth_bytes={} peak_growth_output_bytes={} peak_growth_x_output={} delta_events_over_5_allocs={} delta_events_over_2x_output={} delta_events_over_2x_growth={} first_target_ok={} steady_target_ok={} worst_target_ok={} scope_note=delta_subset_of_cold",
            from.as_str(),
            to.as_str(),
            scopes.delta_events,
            scopes.delta_zero_output_events,
            scopes.delta_no_frame_events,
            scopes.delta_input_bytes,
            scopes.delta_output_bytes,
            scopes.delta_output_frames,
            scopes.delta_output_events,
            scopes.deltas.bytes,
            scopes.deltas.growth_bytes,
            scopes.deltas.count,
            scopes.deltas.alloc_count,
            scopes.deltas.realloc_count,
            delta_bytes_per_output,
            delta_growth_per_output,
            median_allocs,
            median_bytes,
            first_allocs,
            first_bytes,
            first_growth,
            first_frames,
            first_output,
            first_x_output,
            first_growth_x_output,
            scopes.max_delta_alloc_bytes,
            scopes.max_delta_alloc_growth_bytes,
            scopes.max_delta_allocs,
            max_event_per_output,
            max_event_growth_per_output,
            scopes.prefix.bytes,
            scopes.prefix.growth_bytes,
            scopes.prefix.count,
            scopes.prefix_wire_bytes,
            scopes.suffix.bytes,
            scopes.suffix.growth_bytes,
            scopes.suffix.count,
            scopes.suffix_wire_bytes,
            scopes.cold.bytes,
            scopes.cold.growth_bytes,
            scopes.cold.count,
            steady_max_allocs,
            steady_max_alloc_bytes,
            steady_max_x_output,
            steady_max_growth_x_output,
            peak_alloc_bytes,
            peak_alloc_output,
            peak_alloc_x_output,
            peak_growth_bytes,
            peak_growth_output,
            peak_growth_x_output,
            over_5_allocs,
            over_2x_output,
            over_2x_growth,
            first_target_ok,
            steady_target_ok,
            worst_target_ok,
        );
    }
    println!(
        "total request_alloc_bytes={} request_growth_bytes={} request_allocs={} request_alloc_ops={} request_realloc_ops={} stream_alloc_bytes={} stream_growth_bytes={} stream_allocs={} stream_alloc_ops={} stream_realloc_ops={}",
        request_total.bytes,
        request_total.growth_bytes,
        request_total.count,
        request_total.alloc_count,
        request_total.realloc_count,
        stream_total.bytes,
        stream_total.growth_bytes,
        stream_total.count,
        stream_total.alloc_count,
        stream_total.realloc_count,
    );
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_external_request_cost() {
    let Some(body) = fixture::external_request_body() else {
        println!("external_request=absent env=SLUICE_PROTOCOL_BENCH_REQUEST");
        return;
    };
    let body_bytes = body.len();
    println!(
        "external_request bytes={} source=openai-chat cpu_clock=thread alloc_mode=full_and_positive_growth",
        body_bytes
    );
    for to in [
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Protocol::Gemini,
        Protocol::Ollama,
    ] {
        let (result, stats) = measure(|| request_conversion_body(body, Protocol::OpenAiChat, to));
        let output = result.expect("external request converts");
        let cpu = request_cpu_us_for(body, to)
            .expect("external cpu")
            .map(|value| format!("{value:.1}"))
            .unwrap_or_else(|| "NA".into());
        println!(
            "external pair=openai-chat->{} output_bytes={} alloc_bytes={} alloc_x_input={:.2} growth_bytes={} growth_x_input={:.2} allocs={} alloc_ops={} realloc_ops={} cpu_us={}",
            to.as_str(),
            output.len(),
            stats.bytes,
            stats.bytes as f64 / body_bytes as f64,
            stats.growth_bytes,
            stats.growth_bytes as f64 / body_bytes as f64,
            stats.count,
            stats.alloc_count,
            stats.realloc_count,
            cpu,
        );
    }
}
