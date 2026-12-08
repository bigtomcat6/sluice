// SPDX-License-Identifier: Apache-2.0
//! One measured conversion, shared by the cost report and the regression guard.

use std::sync::OnceLock;

use sluice_protocol::cross_request::{
    convert_request, decode_request, encode_public_request, BorrowedRequestPart,
    PublicRequestOptions, PublicRequestPlan, RequestOptions, RequestReasoning, RequestView,
};
use sluice_protocol::cross_stream::{ParsedFrame, StreamStep, StreamTranslator};
use sluice_protocol::snapshot::{BodyOverrides, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::{Protocol, RequestSnapshot};

use super::alloc::{measure, start_live, AllocStats};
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

/// The three ~200 KiB request directions exercised with a group of frozen
/// policy overrides. The override group deliberately includes every option that
/// disables the narrow borrowed encoder, so the measurement covers the general
/// conversion path until the public snapshot API lands.
pub const REQUEST_OVERRIDE_PAIRS: [(Protocol, Protocol); 3] = [
    (Protocol::OpenAiChat, Protocol::OpenAiResponses),
    (Protocol::AnthropicMessages, Protocol::OpenAiChat),
    (Protocol::OpenAiResponses, Protocol::OpenAiChat),
];

/// Frozen group of request overrides: an exact token override, a reasoning
/// intent, an output ceiling, the official max-effort allowance and a Chat
/// reasoning field. They are built once and reused across measured rounds so
/// only the conversion allocates.
pub fn override_options(model: &'static str) -> RequestOptions<'static> {
    RequestOptions {
        model,
        stream: true,
        body_stream: true,
        default_max_tokens: Some(4096),
        max_tokens_override: Some(8192),
        intent: Some(RequestReasoning::Effort("high".into())),
        allow_max_effort: true,
        strict: true,
        chat_reasoning_field: "reasoning_content",
        output_limit: Some(16_384),
        hard_cap: SELECTED_REQUEST_MAX_BYTES,
        carry: &[],
    }
}

pub fn request_conversion_with_options(
    body: &[u8],
    from: Protocol,
    to: Protocol,
    options: &RequestOptions<'_>,
) -> Result<Vec<u8>, String> {
    let (snapshot, _, _) = RequestSnapshot::parse_selected(body, from, SELECTED_REQUEST_MAX_BYTES)
        .map_err(|error| format!("parse: {error}"))?;
    convert_request(from, to, &snapshot, options)
        .map(|result| result.body)
        .map_err(|failure| format!("convert: {:?}", failure.error))
}

/// The public full-request entry with the same frozen override group. It
/// appends to a caller-owned buffer and reports whether a borrowed writer
/// served the request.
pub fn public_override_options(model: &'static str) -> PublicRequestOptions<'static> {
    static OVERRIDES: OnceLock<BodyOverrides> = OnceLock::new();
    PublicRequestOptions {
        model,
        stream: true,
        body_stream: true,
        default_max_tokens: Some(4096),
        max_tokens_override: Some(8192),
        intent: Some(RequestReasoning::Effort("high".into())),
        allow_max_effort: true,
        strict: true,
        chat_reasoning_field: "reasoning_content",
        output_limit: Some(16_384),
        overrides: OVERRIDES.get_or_init(BodyOverrides::new),
        removed: &[],
        carry: &[],
        hard_cap: SELECTED_REQUEST_MAX_BYTES,
    }
}

pub fn request_conversion_public(
    body: &[u8],
    from: Protocol,
    to: Protocol,
    options: &PublicRequestOptions<'_>,
) -> Result<(Vec<u8>, bool), String> {
    let (snapshot, _, _) = RequestSnapshot::parse_selected(body, from, SELECTED_REQUEST_MAX_BYTES)
        .map_err(|error| format!("parse: {error}"))?;
    let mut out = Vec::new();
    let outcome = encode_public_request(from, to, &snapshot, options, &mut out)
        .map_err(|failure| format!("public: {:?}", failure.error))?;
    Ok((out, outcome.direct))
}

/// What the public view exposes for inspection, with a field-byte count so a
/// measured projection cannot be optimized away.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct PublicInspection {
    pub parts: usize,
    pub images: usize,
    pub thinking: usize,
    pub bytes: usize,
}

/// Read every inspected part field on the validated view. This is the
/// inspection step of the public workflow; it does not re-validate or decode.
pub fn inspect_view(view: &RequestView<'_>) -> PublicInspection {
    let mut inspection = PublicInspection::default();
    for part in view.parts() {
        inspection.parts += 1;
        inspection.bytes = inspection.bytes.saturating_add(match part {
            BorrowedRequestPart::Image(image) => {
                inspection.images += 1;
                image.media_type.len() + image.data.len() + image.url.len() + image.detail.len()
            }
            BorrowedRequestPart::Thinking(history) => {
                inspection.thinking += 1;
                history.text.len()
                    + history.id.len()
                    + history.signature.len()
                    + history.opaque.len()
            }
        });
    }
    std::hint::black_box(inspection.bytes);
    inspection
}

/// One plan's written body and whether a borrowed writer served it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PublicTargetOutput {
    pub body: Vec<u8>,
    pub direct: bool,
}

/// One view prepared for two targets, plus its shared inspection projection.
#[derive(Debug)]
pub struct PublicTwoTargetOutput {
    pub first: PublicTargetOutput,
    pub second: PublicTargetOutput,
    pub inspection: PublicInspection,
}

fn encode_view_plan(plan: PublicRequestPlan<'_>) -> Result<PublicTargetOutput, String> {
    let bound = plan.output_bound();
    let mut out = Vec::new();
    let outcome = plan
        .encode_into(&mut out, bound)
        .map_err(|failure| format!("encode: {:?}", failure.error))?;
    if out.len() != bound {
        return Err(format!(
            "exact bound drifted: wrote {} of {bound}",
            out.len()
        ));
    }
    Ok(PublicTargetOutput {
        body: out,
        direct: outcome.direct,
    })
}

/// The full public rich workflow a consumer runs: one admitted snapshot parse,
/// one source validation, its inspection projection, one target plan, the
/// exact bound and a capped write into an empty caller buffer. Every step,
/// including the empty output `Vec`, is inside this function so one `measure`
/// covers the whole workflow.
pub fn public_request_workflow(
    body: &[u8],
    from: Protocol,
    to: Protocol,
    options: &PublicRequestOptions<'_>,
) -> Result<(Vec<u8>, bool, PublicInspection), String> {
    let (snapshot, _, _) = RequestSnapshot::parse_selected(body, from, SELECTED_REQUEST_MAX_BYTES)
        .map_err(|error| format!("parse: {error}"))?;
    let view = RequestView::build(from, &snapshot)
        .map_err(|failure| format!("view: {:?}", failure.error))?;
    let inspection = inspect_view(&view);
    let plan = view
        .prepare(to, options)
        .map_err(|failure| format!("prepare: {:?}", failure.error))?;
    let output = encode_view_plan(plan)?;
    Ok((output.body, output.direct, inspection))
}

/// One parse and one validated view serving two targets. The second plan is a
/// reuse diagnostic, not part of the primary per-direction workflow cost.
pub fn public_request_two_targets(
    body: &[u8],
    from: Protocol,
    first: Protocol,
    second: Protocol,
    options: &PublicRequestOptions<'_>,
) -> Result<PublicTwoTargetOutput, String> {
    let (snapshot, _, _) = RequestSnapshot::parse_selected(body, from, SELECTED_REQUEST_MAX_BYTES)
        .map_err(|error| format!("parse: {error}"))?;
    let view = RequestView::build(from, &snapshot)
        .map_err(|failure| format!("view: {:?}", failure.error))?;
    let inspection = inspect_view(&view);
    let first = view
        .prepare(first, options)
        .map_err(|failure| format!("first prepare: {:?}", failure.error))
        .and_then(encode_view_plan)?;
    let second = view
        .prepare(second, options)
        .map_err(|failure| format!("second prepare: {:?}", failure.error))
        .and_then(encode_view_plan)?;
    Ok(PublicTwoTargetOutput {
        first,
        second,
        inspection,
    })
}

pub fn measure_public_request(
    from: Protocol,
    to: Protocol,
) -> Result<(AllocStats, bool, usize), String> {
    let body = fixture::source_body(from);
    let options = public_override_options(fixture::MODEL);
    let (result, stats) = measure(|| request_conversion_public(body, from, to, &options));
    let (out, direct) = result?;
    Ok((stats, direct, out.len()))
}

/// Parse and decode one source body without encoding a target. Reported
/// separately because the Messages source decode dominates Messages -> Chat even
/// when the target writer is cheap.
#[derive(Debug, Default, Clone, Copy)]
pub struct SourceDecodeCost {
    pub input_bytes: usize,
    pub parse: AllocStats,
    pub decode: AllocStats,
}

pub fn measure_source_decode(protocol: Protocol) -> Result<SourceDecodeCost, String> {
    let body = fixture::source_body(protocol);
    let (parsed, parse) =
        measure(|| RequestSnapshot::parse_selected(body, protocol, SELECTED_REQUEST_MAX_BYTES));
    let (snapshot, _, stream) = parsed.map_err(|error| format!("parse: {error}"))?;
    let (decoded, decode) = measure(|| decode_request(protocol, &snapshot, stream));
    decoded.map_err(|error| format!("decode: {error}"))?;
    Ok(SourceDecodeCost {
        input_bytes: body.len(),
        parse,
        decode,
    })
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

/// Where one source event sits in the stream lifecycle.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SourceEventClass {
    /// Frames before the first text delta: stream start, message/item/part
    /// starts and other setup. They do not repeat with stream length.
    Lifecycle,
    /// A text-carrying delta inside the measured reply burst.
    Text,
    /// Frames after the last text delta: finish, usage, terminal snapshot and
    /// the wire terminator.
    Terminal,
}

impl SourceEventClass {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Lifecycle => "lifecycle",
            Self::Text => "text",
            Self::Terminal => "terminal",
        }
    }
}

/// Allocation and output ownership for exactly one source event.
#[derive(Clone, Debug)]
pub struct SourceEventCost {
    pub index: usize,
    pub class: SourceEventClass,
    /// Compact source JSON bytes plus the SSE event line, excluding framing.
    pub input_bytes: usize,
    /// Allocation from `push` alone (source decode and retained state).
    pub push: AllocStats,
    /// Allocation from the push's immediate drains plus every later drain until
    /// the translator has no queued step.
    pub drain: AllocStats,
    pub output_frames: usize,
    pub output_bytes: usize,
    pub terminal: bool,
    /// Net retained bytes on the measuring thread after every output frame from
    /// this event has been consumed.
    pub retained_after_drain: u64,
}

impl SourceEventCost {
    pub fn total(&self) -> AllocStats {
        let mut total = self.push;
        total += self.drain;
        total
    }
}

/// One cold stream partitioned by source event.
#[derive(Debug, Default)]
pub struct SourceEventScopeCost {
    /// Translator construction, before the first source event.
    pub setup: AllocStats,
    pub events: Vec<SourceEventCost>,
    /// Setup plus every event. Asserted to equal the cold stream budget.
    pub cold: AllocStats,
    pub cold_frames: usize,
    pub cold_wire_bytes: usize,
    /// Largest sampled retained value after a drain.
    pub retained_peak: u64,
    /// Retained value after the last source event, before the translator drops.
    pub retained_final: u64,
    /// Retained value after the translator has been dropped. A stream that
    /// releases all of its state returns to zero; a nonzero value is a leak
    /// signal, not an optimization target.
    pub retained_after_drop: u64,
    pub lifecycle: AllocStats,
    pub text: AllocStats,
    pub terminal: AllocStats,
}

fn push_source_frame(
    translator: &mut StreamTranslator,
    frame: &fixture::Frame,
) -> Result<StreamStep, String> {
    match frame {
        fixture::Frame::Json(frame) => translator.push(ParsedFrame::Json {
            event: frame.event,
            value: &frame.value,
        }),
        fixture::Frame::Done => translator.push(ParsedFrame::Done),
        fixture::Frame::CleanEof => translator.push(ParsedFrame::CleanEof),
    }
    .map_err(|error| format!("{error}"))
}

fn consume_step(step: StreamStep) -> (bool, usize, usize) {
    let terminal = step.terminal;
    let wire_bytes = step.wire_len();
    let frames = step.into_frames().count();
    (terminal, frames, wire_bytes)
}

fn drain_all(translator: &mut StreamTranslator) -> Result<(bool, usize, usize), String> {
    let mut terminal = false;
    let mut frames = 0;
    let mut wire_bytes = 0;
    while let Some(step) = translator.drain().map_err(|error| format!("{error}"))? {
        terminal |= step.terminal;
        wire_bytes += step.wire_len();
        frames += step.into_frames().count();
    }
    Ok((terminal, frames, wire_bytes))
}

/// Measure every source event in one cold stream.
///
/// Push and all following drains are measured separately, and the event is
/// classified as lifecycle, text or terminal by its position relative to the
/// protocol's text burst. The returned `cold` is the sum of setup and every
/// event, so a caller can compare it with the undivided cold-stream budget.
pub fn measure_source_events(from: Protocol, to: Protocol) -> Result<SourceEventScopeCost, String> {
    measure_source_events_for(
        from,
        to,
        fixture::stream_frames(from),
        fixture::stream_lifecycle_frames(from),
        fixture::stream_terminal_frames(from),
    )
}

/// The same ledger for a stream whose reply text was repartitioned. Lifecycle
/// and terminal frame counts stay fixed; every frame between them is text.
pub fn measure_source_events_chunked(
    from: Protocol,
    to: Protocol,
    chunk_bytes: usize,
) -> Result<SourceEventScopeCost, String> {
    let frames = fixture::stream_frames_chunked(from, chunk_bytes);
    measure_source_events_for(
        from,
        to,
        &frames,
        fixture::stream_lifecycle_frames(from),
        fixture::stream_terminal_frames(from),
    )
}

fn measure_source_events_for(
    from: Protocol,
    to: Protocol,
    frames: &[fixture::Frame],
    lifecycle_frames: usize,
    terminal_frames: usize,
) -> Result<SourceEventScopeCost, String> {
    let text_end = frames.len() - terminal_frames;
    // Reserve the ledger before live accounting starts; this is harness
    // bookkeeping, not translator state.
    let events = Vec::with_capacity(frames.len());
    let live = start_live();
    let (setup, setup_stats) =
        measure(|| StreamTranslator::new(from, to, fixture::MODEL, "resp_fixture"));
    let mut translator = setup;
    let mut out = SourceEventScopeCost {
        setup: setup_stats,
        cold: setup_stats,
        events,
        ..SourceEventScopeCost::default()
    };
    let mut terminal_seen = false;
    for (index, frame) in frames.iter().enumerate() {
        let class = if index < lifecycle_frames {
            SourceEventClass::Lifecycle
        } else if index < text_end {
            SourceEventClass::Text
        } else {
            SourceEventClass::Terminal
        };
        let (pushed, push_stats) = measure(|| {
            let step = push_source_frame(&mut translator, frame)?;
            Ok::<_, String>(consume_step(step))
        });
        let (push_terminal, push_frames, push_wire) = pushed?;
        let (drained, drain_stats) = measure(|| drain_all(&mut translator));
        let (drain_terminal, drain_frames, drain_wire) = drained?;
        let retained = live.sample();
        let event = SourceEventCost {
            index,
            class,
            input_bytes: fixture::source_frame_bytes(frame),
            push: push_stats,
            drain: drain_stats,
            output_frames: push_frames + drain_frames,
            output_bytes: push_wire + drain_wire,
            terminal: push_terminal || drain_terminal,
            retained_after_drain: retained,
        };
        terminal_seen |= event.terminal;
        out.cold += event.total();
        out.cold_frames += event.output_frames;
        out.cold_wire_bytes += event.output_bytes;
        match class {
            SourceEventClass::Lifecycle => out.lifecycle += event.total(),
            SourceEventClass::Text => out.text += event.total(),
            SourceEventClass::Terminal => out.terminal += event.total(),
        }
        out.events.push(event);
    }
    if !terminal_seen {
        return Err("source did not reach its terminal".into());
    }
    out.retained_peak = live.peak();
    out.retained_final = live.sample();
    drop(translator);
    out.retained_after_drop = live.sample();
    Ok(out)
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
