// SPDX-License-Identifier: Apache-2.0
//! One measured conversion, shared by the cost report and the regression guard.

use sluice_protocol::cross_request::{convert_request, RequestOptions};
use sluice_protocol::cross_stream::{ParsedFrame, StreamTranslator};
use sluice_protocol::snapshot::SELECTED_REQUEST_MAX_BYTES;
use sluice_protocol::{Protocol, RequestSnapshot};

use super::alloc::{measure, AllocStats};
use super::fixture;

pub fn request_conversion(from: Protocol, to: Protocol) -> Result<Vec<u8>, String> {
    request_conversion_body(fixture::source_body(from), from, to)
}

pub fn request_conversion_body(
    body: &[u8],
    from: Protocol,
    to: Protocol,
) -> Result<Vec<u8>, String> {
    let (snapshot, _, stream) =
        RequestSnapshot::parse_selected(body, from, SELECTED_REQUEST_MAX_BYTES)
            .map_err(|error| format!("parse: {error}"))?;
    convert_request(
        from,
        to,
        &snapshot,
        &RequestOptions {
            model: fixture::MODEL,
            stream,
            body_stream: stream,
            default_max_tokens: Some(4096),
            max_tokens_override: None,
            intent: None,
            allow_max_effort: false,
            strict: true,
            chat_reasoning_field: "",
            output_limit: None,
            hard_cap: SELECTED_REQUEST_MAX_BYTES,
            carry: &[],
        },
    )
    .map(|result| result.body)
    .map_err(|failure| format!("convert: {:?}", failure.error))
}

pub fn stream_conversion(from: Protocol, to: Protocol) -> Result<(usize, usize, bool), String> {
    let mut translator = StreamTranslator::new(from, to, fixture::MODEL, "resp_fixture");
    let (frame_count, wire_bytes, terminal) =
        feed_frames(&mut translator, fixture::stream_frames(from))?;
    if !terminal {
        return Err("source did not reach its terminal".into());
    }
    Ok((frame_count, wire_bytes, terminal))
}

/// Push one source frame and drain every resulting step.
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
    .map_err(|error| format!("{error}"))?;
    let mut frame_count = 0;
    let mut wire_bytes = 0;
    let mut terminal = step.terminal;
    wire_bytes += step.wire_len();
    frame_count += step.into_frames().count();
    while let Some(step) = translator.drain().map_err(|error| format!("{error}"))? {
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

/// Allocation and output ownership split at the text-delta scope. `cold` is the
/// whole stream from translator construction; `prefix` includes translator
/// construction and lifecycle setup; `suffix` is the terminal/usage portion;
/// `deltas` is the sum of per-event measurements after setup, so it is a subset
/// of `cold`, not an additional stream.
#[derive(Debug, Default)]
pub struct StreamScopeCost {
    pub cold: AllocStats,
    pub prefix: AllocStats,
    pub deltas: AllocStats,
    pub suffix: AllocStats,
    pub cold_frames: usize,
    pub cold_wire_bytes: usize,
    pub prefix_frames: usize,
    pub prefix_wire_bytes: usize,
    pub suffix_frames: usize,
    pub suffix_wire_bytes: usize,
    pub delta_events: usize,
    pub delta_input_bytes: usize,
    pub delta_output_bytes: usize,
    pub delta_output_frames: usize,
    pub delta_output_events: usize,
    /// Delta pushes whose drain emitted no downstream frame at all. A text
    /// delta should surface output; this is reported and guarded so a silent
    /// skip cannot make the per-push ratios look complete.
    pub delta_no_frame_events: usize,
    pub delta_zero_output_events: usize,
    pub delta_event_allocs: Vec<u64>,
    pub delta_event_alloc_bytes: Vec<u64>,
    pub delta_event_growth_bytes: Vec<u64>,
    pub delta_event_output_frames: Vec<usize>,
    pub delta_event_output_bytes: Vec<usize>,
    pub max_delta_alloc_bytes: u64,
    pub max_delta_alloc_growth_bytes: u64,
    pub max_delta_allocs: u64,
    pub max_delta_bytes_per_output: f64,
    pub max_delta_growth_per_output: f64,
}

pub fn measure_stream_scopes(from: Protocol, to: Protocol) -> Result<StreamScopeCost, String> {
    let frames = fixture::stream_frames(from);
    let (start, count) = fixture::stream_delta_scope(from);
    let delta_end = start + count;
    let mut out = StreamScopeCost {
        delta_events: count,
        ..StreamScopeCost::default()
    };

    let (startup, prefix_stats) = measure(|| {
        let mut translator = StreamTranslator::new(from, to, fixture::MODEL, "resp_fixture");
        let prefix = feed_frames(&mut translator, &frames[..start]);
        (translator, prefix)
    });
    let (mut translator, prefix) = startup;
    let (prefix_frames, prefix_wire, _) = prefix?;
    out.prefix = prefix_stats;
    out.prefix_frames = prefix_frames;
    out.prefix_wire_bytes = prefix_wire;

    for frame in &frames[start..delta_end] {
        out.delta_input_bytes += fixture::source_frame_bytes(frame);
        let (result, stats) = measure(|| feed_one(&mut translator, frame));
        let (frames, wire, _) = result?;
        out.deltas += stats;
        out.delta_output_frames += frames;
        out.delta_output_bytes += wire;
        out.delta_event_allocs.push(stats.count);
        out.delta_event_alloc_bytes.push(stats.bytes);
        out.delta_event_growth_bytes.push(stats.growth_bytes);
        out.delta_event_output_frames.push(frames);
        out.delta_event_output_bytes.push(wire);
        if wire > 0 {
            out.delta_output_events += 1;
            let bytes_per_output = stats.bytes as f64 / wire as f64;
            let growth_per_output = stats.growth_bytes as f64 / wire as f64;
            out.max_delta_bytes_per_output = out.max_delta_bytes_per_output.max(bytes_per_output);
            out.max_delta_growth_per_output =
                out.max_delta_growth_per_output.max(growth_per_output);
        } else {
            out.delta_zero_output_events += 1;
        }
        if frames == 0 {
            out.delta_no_frame_events += 1;
        }
        out.max_delta_alloc_bytes = out.max_delta_alloc_bytes.max(stats.bytes);
        out.max_delta_alloc_growth_bytes = out.max_delta_alloc_growth_bytes.max(stats.growth_bytes);
        out.max_delta_allocs = out.max_delta_allocs.max(stats.count);
    }

    let (suffix, suffix_stats) = measure(|| feed_frames(&mut translator, &frames[delta_end..]));
    let (suffix_frames, suffix_wire, _) = suffix?;
    out.suffix = suffix_stats;
    out.suffix_frames = suffix_frames;
    out.suffix_wire_bytes = suffix_wire;

    let (cold, cold_frames, cold_wire) = measure_stream(from, to)?;
    out.cold = cold;
    out.cold_frames = cold_frames;
    out.cold_wire_bytes = cold_wire;
    Ok(out)
}

pub fn measure_request(from: Protocol, to: Protocol) -> Result<AllocStats, String> {
    let (result, stats) = measure(|| request_conversion(from, to));
    result.map(|bytes| {
        std::hint::black_box(&bytes);
        stats
    })
}

pub fn measure_stream(from: Protocol, to: Protocol) -> Result<(AllocStats, usize, usize), String> {
    let (result, stats) = measure(|| stream_conversion(from, to));
    let (frame_count, wire_bytes, _) = result?;
    Ok((stats, frame_count, wire_bytes))
}

pub fn assert_every_pair_converts() {
    for (from, to) in fixture::pairs() {
        request_conversion(from, to)
            .unwrap_or_else(|error| panic!("{}->{} request: {error}", from.as_str(), to.as_str()));
        stream_conversion(from, to)
            .unwrap_or_else(|error| panic!("{}->{} stream: {error}", from.as_str(), to.as_str()));
    }
}

/// Build every fixture body and event sequence before a measured loop. The
/// per-protocol source bodies are encoded lazily from the canonical Chat body.
pub fn warm_fixture() {
    for protocol in fixture::protocols() {
        let _ = fixture::source_body(protocol);
        let _ = fixture::stream_frames(protocol);
    }
}
