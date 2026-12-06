// SPDX-License-Identifier: Apache-2.0
//! One measured conversion, shared by the cost report and the regression guard.

use sluice_protocol::cross_request::{convert_request, RequestOptions};
use sluice_protocol::cross_stream::{ParsedFrame, StreamTranslator};
use sluice_protocol::snapshot::SELECTED_REQUEST_MAX_BYTES;
use sluice_protocol::{Protocol, RequestSnapshot};

use super::alloc::{measure, AllocStats};
use super::fixture;

pub fn request_conversion(from: Protocol, to: Protocol) -> Result<Vec<u8>, String> {
    let body = fixture::source_body(from);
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
            default_max_tokens: None,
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
    let frames = fixture::stream_frames(from);
    let mut translator = StreamTranslator::new(from, to, fixture::MODEL, "resp_fixture");
    let mut frame_count = 0;
    let mut wire_bytes = 0;
    let mut terminal = false;
    for frame in frames {
        let step = match frame {
            fixture::Frame::Json(frame) => translator.push(ParsedFrame::Json {
                event: frame.event,
                value: &frame.value,
            }),
            fixture::Frame::Done => translator.push(ParsedFrame::Done),
            fixture::Frame::CleanEof => translator.push(ParsedFrame::CleanEof),
        }
        .map_err(|error| format!("{error}"))?;
        let step_terminal = step.terminal;
        let step_wire = step.wire_len();
        frame_count += step.into_frames().count();
        wire_bytes += step_wire;
        terminal |= step_terminal;
        while let Some(step) = translator.drain().map_err(|error| format!("{error}"))? {
            let step_terminal = step.terminal;
            let step_wire = step.wire_len();
            frame_count += step.into_frames().count();
            wire_bytes += step_wire;
            terminal |= step_terminal;
        }
    }
    if !terminal {
        return Err("source did not reach its terminal".into());
    }
    Ok((frame_count, wire_bytes, terminal))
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
