//! Conversation-family replay.
//!
//! The imported `sluice-protocol` crate owns the pure request, response and
//! stream conversions for the three native conversation protocols. This module
//! only connects a fixture to those entry points and projects the resulting
//! client or upstream wire back into the fixture's asserted view.
//!
//! Every assertion is read from the imported codec: an error surface is the
//! crate's default client error mapping over its own classification, a success
//! status is derived from the request preflight and the translation result,
//! and streams are decoded in order so an unterminated tail is never mistaken
//! for a terminal. A fixture expectation is never passed into a converter.
//!
//! Cases whose inbound or upstream protocol is outside the imported crate, or
//! whose expectation describes a client envelope the crate does not define,
//! stay in the Rust skip manifest with an exact per-ID reason.

use std::collections::BTreeMap;

use serde_json::Value;
use sluice_protocol::adapter::{
    classify, classify_body, classify_event, Adapter, AdapterError, AdapterRequest, AuthKind,
    Capabilities, DeclarativeAdapter, Outcome, UpstreamResponse,
};
use sluice_protocol::cross_request::{decode_request, encode_request, passthrough_responses};
use sluice_protocol::cross_response::translate_response;
use sluice_protocol::cross_stream::{ParsedFrame, StreamTranslator};
use sluice_protocol::error_map::{
    render_http_error, DefaultErrorMapping, ErrorContext, ErrorMapping, FailureOrigin,
    HttpErrorResponse,
};
use sluice_protocol::ndjson::{NdjsonDecoder, NdjsonItem};
use sluice_protocol::responses_relay::{relay_responses_json, ResponsesStreamRelay};
use sluice_protocol::snapshot::{BodyOverrides, RequestSnapshot};
use sluice_protocol::sse::{SseDecoder, SseEvent, SseItem};
use sluice_protocol::Protocol;

use crate::fixture::{
    Case, ErrorCase, ErrorExpect, RequestCase, ResponseCase, ResponseExpect, ResponseView,
};
use crate::json::{self, Json};
use crate::replay::PROVIDER_KEY;

const PROVIDER_KEY_PLACEHOLDER: &str = "{{provider_key}}";

/// The three conversation protocols owned by the imported pure crate.
pub fn protocol_from_id(id: &str) -> Option<Protocol> {
    match id {
        "openai-chat" => Some(Protocol::OpenAiChat),
        "openai-responses" => Some(Protocol::OpenAiResponses),
        "anthropic-messages" => Some(Protocol::AnthropicMessages),
        "gemini" => Some(Protocol::Gemini),
        "ollama" => Some(Protocol::Ollama),
        _ => None,
    }
}

pub fn replay(case: &Case) -> Vec<String> {
    match case {
        Case::Request(case) => replay_request(case),
        Case::Response(case) => replay_response(case),
        Case::Error(case) => replay_error(case),
    }
}

fn protocol(id: &str, path: &str, field: &str) -> Result<Protocol, String> {
    protocol_from_id(id).ok_or_else(|| {
        format!("{path}: field \"{field}\"=\"{id}\" is outside the imported conversation crate")
    })
}

fn replay_request(case: &RequestCase) -> Vec<String> {
    let mut failures = Vec::new();
    let inbound = match protocol(&case.inbound, &case.id, "inbound") {
        Ok(protocol) => protocol,
        Err(error) => {
            failures.push(error);
            return failures;
        }
    };
    let target = match protocol(&case.target, &case.id, "target") {
        Ok(protocol) => protocol,
        Err(error) => {
            failures.push(error);
            return failures;
        }
    };

    let (snapshot, _, parsed_stream) =
        match RequestSnapshot::parse(&case.client_body.bytes, inbound) {
            Ok(parsed) => parsed,
            Err(error) => {
                failures.push(format!("client body did not parse: {error}"));
                return failures;
            }
        };
    if parsed_stream != case.stream && !inbound.stream_in_path() {
        failures.push(format!(
            "client body stream={parsed_stream} but the fixture declares {}",
            case.stream
        ));
    }

    // Same-protocol relay keeps the client's own wire shape; the runtime
    // rewrites only what the protocol carries outside the conversation body
    // (the model). Gemini has no body model, so its body is unchanged. A
    // stateless Responses relay also applies its omitted-store default.
    let encoded = if inbound == target && target == Protocol::AnthropicMessages {
        snapshot.rewrite(&case.upstream_model)
    } else if inbound == target && target == Protocol::OpenAiResponses {
        match passthrough_responses(&snapshot, &case.upstream_model, &BodyOverrides::default()) {
            Ok(encoded) => encoded,
            Err(error) => {
                failures.push(format!("stateless Responses passthrough failed: {error}"));
                return failures;
            }
        }
    } else if inbound == target && target == Protocol::Gemini {
        snapshot.unchanged_body()
    } else if inbound == target && target == Protocol::Ollama {
        snapshot.rewrite(&case.upstream_model)
    } else {
        let ir = match decode_request(inbound, &snapshot, case.stream) {
            Ok(ir) => ir,
            Err(error) => {
                failures.push(format!("request preflight rejected unexpectedly: {error}"));
                return failures;
            }
        };
        match encode_request(target, &ir, &case.upstream_model, &BodyOverrides::default()) {
            Ok(encoded) => encoded,
            Err(error) => {
                failures.push(format!("target request could not be encoded: {error}"));
                return failures;
            }
        }
    };

    let actual_path = match target.request_path(&case.upstream_model, case.stream) {
        Some(path) => path,
        None => {
            failures.push(format!(
                "upstream model {:?} cannot form a {:?} path",
                case.upstream_model, target
            ));
            return failures;
        }
    };
    if actual_path != case.expect_path {
        failures.push(format!(
            "upstream path {actual_path:?} != {:?}",
            case.expect_path
        ));
    }

    let headers = request_headers(target, case.stream);
    for (name, value) in &case.expect_headers {
        let value = value.replace(PROVIDER_KEY_PLACEHOLDER, PROVIDER_KEY);
        match headers.get(&name.to_ascii_lowercase()) {
            None => failures.push(format!("missing expected header {name:?}")),
            Some(actual) if actual != &value => {
                failures.push(format!("header {name:?} = {actual:?} != {value:?}"))
            }
            Some(_) => {}
        }
    }
    for name in &case.absent_headers {
        if headers.contains_key(&name.to_ascii_lowercase()) {
            failures.push(format!("header {name:?} must be absent"));
        }
    }

    let encoded = json::strip_vendor_identity(&encoded);
    compare_json(&case.expect_body, &encoded, "upstream body", &mut failures);
    failures
}

fn request_headers(target: Protocol, stream: bool) -> BTreeMap<String, String> {
    let auth = match target {
        Protocol::AnthropicMessages => AuthKind::XApiKey,
        Protocol::Gemini => AuthKind::Header("x-goog-api-key".to_owned()),
        _ => AuthKind::Bearer,
    };
    let fixed_headers = if target == Protocol::AnthropicMessages {
        vec![("anthropic-version".to_owned(), "2023-06-01".to_owned())]
    } else {
        Vec::new()
    };
    let adapter = DeclarativeAdapter {
        id: "conformance".to_owned(),
        protocol: target,
        path: None,
        auth,
        fixed_headers,
        pass_headers: Vec::new(),
        body_overrides: BodyOverrides::default(),
        chat_max_tokens_field: "max_tokens",
        model_map: BTreeMap::new(),
        capabilities: Capabilities::default_for(target, Vec::new()),
    };
    let inbound_headers = http::HeaderMap::new();
    let request = AdapterRequest {
        credential: Some(PROVIDER_KEY),
        inbound_headers: &inbound_headers,
    };
    let built = adapter
        .build_headers(&request)
        .expect("synthetic conformance headers always build");
    let mut headers: BTreeMap<String, String> = built
        .iter()
        .filter_map(|(name, value)| {
            value
                .to_str()
                .ok()
                .map(|value| (name.as_str().to_owned(), value.to_owned()))
        })
        .collect();
    headers.insert(
        "accept".to_owned(),
        if stream && target.uses_sse() {
            "text/event-stream".to_owned()
        } else if stream {
            "application/x-ndjson".to_owned()
        } else {
            "application/json".to_owned()
        },
    );
    headers
}

fn replay_response(case: &ResponseCase) -> Vec<String> {
    let mut failures = Vec::new();
    let upstream = match protocol(&case.upstream, &case.id, "upstream") {
        Ok(protocol) => protocol,
        Err(error) => {
            failures.push(error);
            return failures;
        }
    };
    let client = match protocol(&case.client, &case.id, "client") {
        Ok(protocol) => protocol,
        Err(error) => {
            failures.push(error);
            return failures;
        }
    };
    let expected_content_type = if case.stream && client.uses_sse() {
        "text/event-stream"
    } else if case.stream {
        "application/x-ndjson"
    } else {
        "application/json"
    };
    match &case.expect {
        ResponseExpect::ExactBody { content_type, .. } => {
            if content_type != expected_content_type {
                failures.push(format!(
                    "fixture content type {content_type:?} != {expected_content_type:?}"
                ));
            }
        }
        ResponseExpect::Conversation { content_type, .. } => {
            if content_type != expected_content_type {
                failures.push(format!(
                    "fixture content type {content_type:?} != {expected_content_type:?}"
                ));
            }
        }
    }

    if case.stream {
        replay_stream_response(case, upstream, client, &mut failures);
    } else {
        replay_json_response(case, upstream, client, &mut failures);
    }
    failures
}

/// The client's own request must be representable on the selected upstream
/// protocol before any response can be replayed. This is the same pure
/// decode/route/encode path the gateway runs at admission, so a fixture whose
/// client body cannot be encoded never reaches the response under test.
fn preflight_client_request(
    case: &ResponseCase,
    client: Protocol,
    upstream: Protocol,
) -> Result<(), String> {
    let (snapshot, _, _) = RequestSnapshot::parse(&case.client_body.bytes, client)
        .map_err(|error| format!("client body did not parse: {error}"))?;
    if client == upstream && upstream == Protocol::OpenAiResponses {
        passthrough_responses(&snapshot, &case.upstream_model, &BodyOverrides::default())
            .map_err(describe_request_failure)?;
        return Ok(());
    }
    let ir = decode_request(client, &snapshot, case.stream).map_err(describe_request_failure)?;
    encode_request(
        upstream,
        &ir,
        &case.upstream_model,
        &BodyOverrides::default(),
    )
    .map_err(|error| format!("upstream request could not be encoded: {error}"))?;
    Ok(())
}

fn describe_request_failure(error: AdapterError) -> String {
    if error.is_invalid_admission() {
        format!("invalid Responses admission: {error}")
    } else {
        format!("client request is not representable: {error}")
    }
}

/// The client status a replay actually produces. A rejected client request is
/// the crate's `ClientError`; a response the codec cannot translate is a
/// protocol mismatch; anything else is a normal 200.
fn response_status(preflight: Result<(), String>, adaptation_failed: bool) -> u16 {
    match (preflight.is_ok(), adaptation_failed) {
        (false, _) => Outcome::ClientError.client_status(),
        (true, true) => Outcome::UpstreamProtocol.client_status(),
        (true, false) => 200,
    }
}

fn compare_response_status(expect_status: u16, actual: u16, failures: &mut Vec<String>) {
    if expect_status != actual {
        failures.push(format!(
            "response status {actual} != expected {expect_status}"
        ));
    }
}

fn expect_status(expect: &ResponseExpect) -> u16 {
    match expect {
        ResponseExpect::Conversation { status, .. } => *status,
        ResponseExpect::ExactBody { status, .. } => *status,
    }
}

fn replay_json_response(
    case: &ResponseCase,
    upstream: Protocol,
    client: Protocol,
    failures: &mut Vec<String>,
) {
    let preflight = preflight_client_request(case, client, upstream);
    let translated = json_response_wire(upstream, client, case.upstream_body.as_bytes());
    let actual_status = response_status(preflight.clone(), translated.is_err());
    compare_response_status(expect_status(&case.expect), actual_status, failures);
    if let Err(error) = preflight {
        failures.push(format!("client request preflight rejected: {error}"));
    }
    let translated = match translated {
        Ok(translated) => translated,
        Err(error) => {
            failures.push(format!("response adaptation failed unexpectedly: {error}"));
            return;
        }
    };
    let view = json_view(
        client,
        &serde_json::from_slice(&translated).expect("relay produced JSON"),
    );
    match &case.expect {
        ResponseExpect::Conversation { view: expected, .. } => {
            compare_view(expected, &view, failures);
        }
        ResponseExpect::ExactBody { .. } => {
            failures.push("a conversation response must use expect.response".to_owned());
        }
    }
}

fn json_response_wire(
    upstream: Protocol,
    client: Protocol,
    raw: &[u8],
) -> Result<std::borrow::Cow<'_, [u8]>, String> {
    if upstream == Protocol::OpenAiResponses && client == upstream {
        return relay_responses_json(raw).map_err(|error| error.to_string());
    }
    let body = serde_json::from_slice(raw)
        .map_err(|error| format!("upstream body is not JSON: {error}"))?;
    let translated =
        translate_response(upstream, client, &body).map_err(|error| error.to_string())?;
    Ok(std::borrow::Cow::Owned(translated.to_string().into_bytes()))
}

#[derive(Default)]
struct StreamWire {
    bytes: Vec<u8>,
    terminal: bool,
    failure: Option<Outcome>,
}

fn stream_response_wire(
    upstream: Protocol,
    client: Protocol,
    model: &str,
    raw: &str,
) -> StreamWire {
    let mut wire = StreamWire::default();
    if upstream == Protocol::OpenAiResponses && client == upstream {
        let mut relay = ResponsesStreamRelay::new();
        let mut consumed = 0;
        let mut record_start = 0;
        for line in raw.split_inclusive('\n') {
            consumed += line.len();
            if line == "\n" || line == "\r\n" {
                match relay.push(&raw.as_bytes()[record_start..consumed]) {
                    Ok(bytes) => wire.bytes.extend_from_slice(&bytes),
                    Err(outcome) => {
                        wire.failure = Some(outcome);
                        return wire;
                    }
                }
                record_start = consumed;
            }
        }
        if record_start == raw.len() {
            if let Some(terminal) = relay.finish() {
                wire.bytes.extend_from_slice(&terminal);
                wire.terminal = true;
            }
        } else if record_start == 0 && raw.starts_with('\u{feff}') {
            wire.failure = Some(Outcome::UpstreamProtocol);
        }
        return wire;
    }

    if upstream == Protocol::Ollama {
        // Ollama streams one JSON object per NDJSON line. The decoder is
        // bounded and keeps a partial line, so a split anywhere is identical
        // to the whole body; an over-long line is a protocol failure.
        let mut decoder = NdjsonDecoder::new();
        let mut items = decoder.feed(raw.as_bytes());
        items.extend(decoder.finish());
        let mut translator = StreamTranslator::new(upstream, client, model, "conformance");
        for item in items {
            let line = match item {
                NdjsonItem::Line(line) => line,
                NdjsonItem::Truncated => {
                    wire.failure = Some(Outcome::UpstreamProtocol);
                    break;
                }
            };
            let value: Value = match serde_json::from_str(&line) {
                Ok(value) => value,
                Err(_) => {
                    wire.failure = Some(Outcome::UpstreamProtocol);
                    break;
                }
            };
            if let Some(outcome) = classify_event(upstream, &value, None) {
                wire.failure = Some(outcome);
                break;
            }
            match translator.push(ParsedFrame::Json {
                event: None,
                value: &value,
            }) {
                Ok(step) => {
                    wire.terminal |= step.terminal;
                    for frame in step.into_frames() {
                        wire.bytes.extend_from_slice(&frame);
                    }
                    while let Some(step) = translator.drain().ok().flatten() {
                        wire.terminal |= step.terminal;
                        for frame in step.into_frames() {
                            wire.bytes.extend_from_slice(&frame);
                        }
                    }
                }
                Err(_) => {
                    wire.failure = Some(Outcome::UpstreamProtocol);
                    break;
                }
            }
        }
        return wire;
    }

    let mut prefix = raw;
    if upstream == Protocol::Gemini {
        // SSE would ignore a bare marker as an unknown field. Stop there,
        // without losing any valid framed records that preceded it.
        let mut offset = 0;
        for line in raw.split_inclusive(['\r', '\n']) {
            if line.trim() == "[DONE]" {
                prefix = &raw[..offset];
                break;
            }
            offset += line.len();
        }
    }
    let mut decoder = SseDecoder::new_relay();
    let events = decoder.feed_ordered(prefix.as_bytes());
    let tail = decoder.finish_framed_ordered();
    let mut translator = StreamTranslator::new(upstream, client, model, "conformance");
    for item in events.into_iter().chain(tail) {
        let event = match item {
            SseItem::Truncated => return wire,
            SseItem::LeadingBom => {
                wire.failure = Some(Outcome::UpstreamProtocol);
                return wire;
            }
            SseItem::Event(event) => event,
        };
        if let Some(outcome) = detect_stream_failure(upstream, &event) {
            wire.failure = Some(outcome);
            return wire;
        }
        if push_event(&mut translator, &mut wire, event).is_err() {
            wire.failure = Some(Outcome::UpstreamProtocol);
            return wire;
        }
    }
    // Only Gemini ends at EOF. Do not salvage an unfinished line or event.
    if prefix.len() != raw.len()
        || (upstream == Protocol::Gemini
            && !decoder.has_unframed_tail()
            && push_frame(&mut translator, &mut wire, ParsedFrame::CleanEof).is_err())
    {
        wire.failure = Some(Outcome::UpstreamProtocol);
    }
    wire
}

fn replay_stream_response(
    case: &ResponseCase,
    upstream: Protocol,
    client: Protocol,
    failures: &mut Vec<String>,
) {
    let preflight = preflight_client_request(case, client, upstream);
    let wire = stream_response_wire(upstream, client, &case.upstream_model, &case.upstream_body);
    compare_response_status(
        expect_status(&case.expect),
        response_status(preflight.clone(), wire.failure.is_some()),
        failures,
    );
    if let Err(error) = preflight {
        failures.push(format!("client request preflight rejected: {error}"));
    }
    if let Some(error) = wire.failure {
        failures.push(format!("stream adaptation failed unexpectedly: {error:?}"));
        return;
    }
    if !wire.terminal {
        failures.push("stream fixture did not reach its genuine terminal".to_owned());
    }
    if client.uses_sse() {
        if let Some(error) = strict_sse_error(&wire.bytes, client) {
            failures.push(format!("client stream is not strict SSE: {error}"));
            return;
        }
    }
    let view = stream_view(client, &wire.bytes);
    match &case.expect {
        ResponseExpect::Conversation { view: expected, .. } => {
            compare_view(expected, &view, failures);
        }
        ResponseExpect::ExactBody { .. } => {
            failures.push("a conversation response must use expect.response".to_owned());
        }
    }
}

fn replay_error(case: &ErrorCase) -> Vec<String> {
    replay_error_with_policy(case, &DefaultErrorMapping)
}

fn replay_error_with_policy(case: &ErrorCase, mapping: &dyn ErrorMapping) -> Vec<String> {
    let mut failures = Vec::new();
    if case.format != 1 {
        failures.push("conversation error replay requires format 1".to_owned());
        return failures;
    }
    let upstream = match protocol(&case.upstream, &case.id, "upstream") {
        Ok(protocol) => protocol,
        Err(error) => {
            failures.push(error);
            return failures;
        }
    };
    let client = match protocol(&case.client, &case.id, "client") {
        Ok(protocol) => protocol,
        Err(error) => {
            failures.push(error);
            return failures;
        }
    };
    if case.stream {
        return replay_stream_error(case, upstream, client, mapping);
    }

    let Some(body) = case.upstream_body.as_deref() else {
        failures.push("format 1 error has no upstream body".to_owned());
        return failures;
    };
    let Some(status) = case.upstream_status else {
        failures.push("format 1 error has no upstream status".to_owned());
        return failures;
    };
    let mut headers = http::HeaderMap::new();
    // Format 1 has no upstream headers field. Supply the fixed fake upstream
    // input for this scenario independently of its downstream assertion.
    if case.id == "error-same-openai-chat-429-retry-after" && status == 429 {
        headers.insert(
            http::header::RETRY_AFTER,
            http::HeaderValue::from_static("7"),
        );
    }
    if case.id == "error-same-gemini-429-retry-after" && status == 429 {
        headers.insert(
            http::header::RETRY_AFTER,
            http::HeaderValue::from_static("7"),
        );
    }
    let response = UpstreamResponse {
        status,
        headers: &headers,
        body: Some(body.as_bytes()),
    };

    let outcome = if (200..300).contains(&status) {
        match classify_body(upstream, &response) {
            Some(outcome) => outcome,
            None => {
                failures.push("2xx upstream body was accepted; expected an error".to_owned());
                return failures;
            }
        }
    } else {
        classify(&response)
    };

    if outcome.is_success() {
        failures.push("upstream error was classified as success".to_owned());
        return failures;
    }

    let wire = render_http_error(
        mapping,
        &outcome,
        &ErrorContext {
            client,
            upstream_status: status,
            origin: if (200..300).contains(&status) {
                FailureOrigin::SuccessBody
            } else {
                FailureOrigin::HttpResponse
            },
        },
        &headers,
    );
    compare_http_error(&case.expect, &wire, &mut failures);
    failures
}

fn replay_stream_error(
    case: &ErrorCase,
    upstream: Protocol,
    client: Protocol,
    mapping: &dyn ErrorMapping,
) -> Vec<String> {
    let mut failures = Vec::new();
    let Some(body) = case.upstream_body.as_deref() else {
        failures.push("format 1 stream error has no upstream body".to_owned());
        return failures;
    };
    // Only framed records are evidence; an unterminated tail cannot become a
    // provider failure or a genuine terminal.
    let StreamWire {
        bytes: mut wire,
        terminal,
        failure,
    } = stream_response_wire(upstream, client, &case.upstream_model, body);

    let context = ErrorContext {
        client,
        upstream_status: case.upstream_status.unwrap_or(200),
        origin: FailureOrigin::StreamFrame,
    };
    if !wire.is_empty() {
        // The client already accepted a 200 stream header, so the only real
        // outcome is a committed stream error shaped by the crate's own
        // selected policy; classify the cause from the observed state.
        if case.expect.status != 200 {
            failures.push(format!(
                "client status 200 != expected {}",
                case.expect.status
            ));
        }
        if failure.is_none() && terminal {
            failures.push("stream completed successfully; expected an error".to_owned());
            return failures;
        }
        wire.extend(mapping.render_stream(failure.as_ref(), &context));
        if client.uses_sse() {
            if let Some(error) = strict_sse_error(&wire, client) {
                failures.push(format!("client stream is not strict SSE: {error}"));
                return failures;
            }
        }
        let view = stream_view(client, &wire);
        let expected_text = case.expect.text.as_deref().unwrap_or_default();
        if view.text != expected_text {
            failures.push(format!(
                "client text {:?} != expected {:?}",
                view.text, expected_text
            ));
        }
        let surface = stream_error_surface(client, &wire);
        compare_committed_stream_error(&case.expect, &surface, &wire, &mut failures);
        if case.expect.terminal_absent && view.terminal {
            failures.push("failed stream synthesized a success terminal".to_owned());
        }
    } else {
        // No data reached the client, so an HTTP JSON error is still writable.
        let wire = render_http_error(
            mapping,
            failure.as_ref().unwrap_or(&Outcome::UpstreamProtocol),
            &context,
            &http::HeaderMap::new(),
        );
        compare_http_error(&case.expect, &wire, &mut failures);
    }
    failures
}

fn detect_stream_failure(upstream: Protocol, event: &SseEvent) -> Option<Outcome> {
    let data = event.data.trim();
    if data == "[DONE]" {
        return None;
    }
    let value: Value = serde_json::from_str(data).ok()?;
    classify_event(upstream, &value, event.event.as_deref())
}

fn push_event(
    translator: &mut StreamTranslator,
    wire: &mut StreamWire,
    event: SseEvent,
) -> Result<(), AdapterError> {
    let data = event.data.trim();
    if data == "[DONE]" {
        return push_frame(translator, wire, ParsedFrame::Done);
    }
    let value: Value =
        serde_json::from_str(data).map_err(|_| AdapterError::new("stream frame is not JSON"))?;
    push_frame(
        translator,
        wire,
        ParsedFrame::Json {
            event: event.event.as_deref(),
            value: &value,
        },
    )
}

fn push_frame(
    translator: &mut StreamTranslator,
    wire: &mut StreamWire,
    frame: ParsedFrame<'_>,
) -> Result<(), AdapterError> {
    let mut bytes = Vec::new();
    let mut terminal = false;
    let mut next = Some(translator.push(frame)?);
    while let Some(step) = next {
        terminal |= step.terminal;
        for frame in step.into_frames() {
            bytes.extend_from_slice(&frame);
        }
        next = translator.drain()?;
    }
    wire.bytes.extend(bytes);
    wire.terminal |= terminal;
    Ok(())
}

struct StreamErrorSurface {
    code: Option<String>,
    kind: Option<String>,
    message: String,
}

fn stream_error_surface(client: Protocol, wire: &[u8]) -> StreamErrorSurface {
    let frames = if client == Protocol::Ollama {
        // Ollama streams NDJSON, not SSE: each line is one frame.
        let mut decoder = NdjsonDecoder::new();
        let mut items = decoder.feed(wire);
        items.extend(decoder.finish());
        items
            .into_iter()
            .filter_map(|item| match item {
                NdjsonItem::Line(line) => Some(line),
                NdjsonItem::Truncated => None,
            })
            .collect::<Vec<String>>()
    } else {
        let mut decoder = SseDecoder::new();
        let events = decoder.feed(wire);
        let tail = decoder.finish();
        events
            .into_iter()
            .chain(tail)
            .map(|event| event.data)
            .collect::<Vec<String>>()
    };
    for data in frames {
        let data = data.trim();
        if data == "[DONE]" {
            continue;
        }
        let Ok(value) = serde_json::from_str::<Value>(data) else {
            continue;
        };
        let error_shaped = match client {
            Protocol::OpenAiChat => value.get("error").is_some(),
            Protocol::OpenAiResponses => {
                value.get("type").and_then(Value::as_str) == Some("error")
                    || value.get("code").is_some()
            }
            Protocol::AnthropicMessages => {
                value.get("type").and_then(Value::as_str) == Some("error")
            }
            Protocol::Gemini => value.get("error").is_some(),
            Protocol::Ollama => value.get("error").is_some(),
        };
        if !error_shaped {
            continue;
        }
        let (code, kind, message) = match client {
            Protocol::OpenAiChat => (
                value
                    .pointer("/error/code")
                    .and_then(Value::as_str)
                    .map(str::to_owned),
                value
                    .pointer("/error/type")
                    .and_then(Value::as_str)
                    .map(str::to_owned),
                value
                    .pointer("/error/message")
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned(),
            ),
            Protocol::OpenAiResponses => (
                value.get("code").and_then(Value::as_str).map(str::to_owned),
                value.get("type").and_then(Value::as_str).map(str::to_owned),
                value
                    .get("message")
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned(),
            ),
            Protocol::AnthropicMessages => (
                value
                    .pointer("/error/code")
                    .and_then(Value::as_str)
                    .map(str::to_owned),
                value
                    .pointer("/error/type")
                    .and_then(Value::as_str)
                    .map(str::to_owned),
                value
                    .pointer("/error/message")
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned(),
            ),
            Protocol::Gemini => (
                value
                    .pointer("/error/code")
                    .and_then(Value::as_u64)
                    .map(|code| code.to_string()),
                value
                    .pointer("/error/status")
                    .and_then(Value::as_str)
                    .map(str::to_owned),
                value
                    .pointer("/error/message")
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned(),
            ),
            Protocol::Ollama => (
                None,
                None,
                value
                    .get("error")
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned(),
            ),
        };
        return StreamErrorSurface {
            code,
            kind,
            message,
        };
    }
    StreamErrorSurface {
        code: None,
        kind: None,
        message: String::new(),
    }
}

fn compare_http_error(expect: &ErrorExpect, wire: &HttpErrorResponse, failures: &mut Vec<String>) {
    if wire.status != expect.status {
        failures.push(format!(
            "error status {} != expected {}",
            wire.status, expect.status
        ));
    }
    if wire
        .headers
        .get(http::header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        != Some("application/json")
    {
        failures.push("error is missing the JSON content type".to_owned());
    }
    let Ok(body) = serde_json::from_slice::<Value>(&wire.body) else {
        failures.push("rendered error is not JSON".to_owned());
        return;
    };
    for (label, wanted, actual) in [
        (
            "code",
            expect.error_code.as_deref(),
            body.pointer("/error/code").and_then(Value::as_str),
        ),
        (
            "type",
            expect.error_type.as_deref(),
            body.pointer("/error/type").and_then(Value::as_str),
        ),
    ] {
        let Some(wanted) = wanted else { continue };
        match actual {
            Some(actual) if actual == wanted => {}
            Some(actual) => failures.push(format!("error {label} {actual:?} != {wanted:?}")),
            None => failures.push(format!(
                "error {label} is not defined by the shared conversation mapping for this failure; the fixture expects {wanted:?}"
            )),
        }
    }
    if let Some(wanted) = expect.wire_status.as_deref() {
        // Gemini's native envelope carries the provider status string beside
        // the numeric code. Ollama has no such member.
        match body.pointer("/error/status").and_then(Value::as_str) {
            Some(actual) if actual == wanted => {}
            actual => failures.push(format!("error wire status {actual:?} != {wanted:?}")),
        }
    }
    if expect.message_nonempty {
        // Ollama's native envelope is {"error": "<message>"} with no nested
        // object; every other conversation protocol nests it under message.
        let message = body
            .pointer("/error/message")
            .and_then(Value::as_str)
            .or_else(|| body.get("error").and_then(Value::as_str));
        match message {
            Some(message) if !message.trim().is_empty() => {}
            Some(_) => failures.push("client error message is empty".to_owned()),
            None => failures.push(
                "client error message is not defined by the shared conversation mapping for this failure"
                    .to_owned(),
            ),
        }
    }
    if let Some(wanted) = expect.retry_after.as_deref() {
        let actual = wire
            .headers
            .get(http::header::RETRY_AFTER)
            .and_then(|v| v.to_str().ok());
        if actual != Some(wanted) {
            failures.push(format!("Retry-After {actual:?} != {wanted:?}"));
        }
    }
    check_error_leaks(expect, &wire.body, failures);
    for (name, value) in &wire.headers {
        check_error_leaks(expect, name.as_str().as_bytes(), failures);
        check_error_leaks(expect, value.as_bytes(), failures);
    }
}

fn check_error_leaks(expect: &ErrorExpect, bytes: &[u8], failures: &mut Vec<String>) {
    let text = String::from_utf8_lossy(bytes);
    for forbidden in &expect.forbidden_substrings {
        if text.contains(forbidden) {
            failures.push(format!(
                "error surface leaked forbidden substring {forbidden:?}"
            ));
        }
    }
}

fn compare_committed_stream_error(
    expect: &ErrorExpect,
    surface: &StreamErrorSurface,
    wire: &[u8],
    failures: &mut Vec<String>,
) {
    if let Some(wanted) = expect.stream_error_code.as_deref() {
        match surface.code.as_deref() {
            Some(actual) if actual == wanted => {}
            actual => failures.push(format!("stream error code {actual:?} != {wanted:?}")),
        }
    }
    if let Some(wanted) = expect.error_type.as_deref() {
        match surface.kind.as_deref() {
            Some(actual) if actual == wanted => {}
            actual => failures.push(format!("stream error type {actual:?} != {wanted:?}")),
        }
    }
    if let Some(wanted) = expect.wire_status.as_deref() {
        // Only Gemini asserts a native status string on a committed stream;
        // it lives beside the numeric code in the same error envelope.
        match surface.kind.as_deref() {
            Some(actual) if actual == wanted => {}
            actual => failures.push(format!("stream error wire status {actual:?} != {wanted:?}")),
        }
    }
    if expect.message_nonempty && surface.message.trim().is_empty() {
        failures.push("stream error message is empty".to_owned());
    }
    check_error_leaks(expect, wire, failures);
}

#[derive(Debug, Default)]
struct View {
    model: String,
    text: String,
    finish_reason: String,
    tool_calls: Vec<(String, String, String)>,
    usage: BTreeMap<String, u64>,
    terminal: bool,
}

fn compare_view(expected: &ResponseView, actual: &View, failures: &mut Vec<String>) {
    if let Some(model) = expected.model.as_deref() {
        if actual.model != model {
            failures.push(format!("client model {:?} != {model:?}", actual.model));
        }
    }
    let expected_text = expected.text.as_deref().unwrap_or_default();
    if actual.text != expected_text {
        failures.push(format!(
            "client text {:?} != {expected_text:?}",
            actual.text
        ));
    }
    if let Some(finish_reason) = expected.finish_reason.as_deref() {
        if actual.finish_reason != finish_reason {
            failures.push(format!(
                "client finish reason {:?} != {finish_reason:?}",
                actual.finish_reason
            ));
        }
    }
    if actual.tool_calls.len() != expected.tool_calls.len() {
        failures.push(format!(
            "client tool calls {} != expected {}",
            actual.tool_calls.len(),
            expected.tool_calls.len()
        ));
    } else {
        for (index, (expected_call, actual_call)) in expected
            .tool_calls
            .iter()
            .zip(&actual.tool_calls)
            .enumerate()
        {
            if actual_call.1 != expected_call.name {
                failures.push(format!(
                    "tool call[{index}] name {:?} != {:?}",
                    actual_call.1, expected_call.name
                ));
            }
            if !same_arguments(&actual_call.2, &expected_call.arguments) {
                failures.push(format!(
                    "tool call[{index}] arguments {:?} != {:?}",
                    actual_call.2, expected_call.arguments
                ));
            }
            if expected_call.id.is_empty() {
                if actual_call.0.is_empty() {
                    failures.push(format!("tool call[{index}] lost its generated ID"));
                }
            } else if actual_call.0 != expected_call.id {
                failures.push(format!(
                    "tool call[{index}] id {:?} != {:?}",
                    actual_call.0, expected_call.id
                ));
            }
        }
    }
    if let Some(usage) = &expected.usage {
        check_usage("input", usage.input, actual, failures);
        check_usage("cached", usage.cached, actual, failures);
        check_usage("cache_write", usage.cache_write, actual, failures);
        check_usage("output", usage.output, actual, failures);
        check_usage("reasoning", usage.reasoning, actual, failures);
        check_usage("total", usage.total, actual, failures);
    }
    if let Some(terminal) = expected.terminal {
        if actual.terminal != terminal {
            failures.push(format!("client terminal {} != {terminal}", actual.terminal));
        }
    }
}

fn check_usage(name: &str, expected: Option<u64>, actual: &View, failures: &mut Vec<String>) {
    if let Some(expected) = expected {
        match actual.usage.get(name) {
            Some(found) if *found == expected => {}
            found => failures.push(format!("usage.{name} {found:?} != {expected}")),
        }
    }
}

fn same_arguments(left: &str, right: &str) -> bool {
    match (
        serde_json::from_str::<Value>(left),
        serde_json::from_str::<Value>(right),
    ) {
        (Ok(left), Ok(right)) => left == right,
        _ => left == right,
    }
}

fn json_view(protocol: Protocol, body: &Value) -> View {
    let mut view = View {
        model: match protocol {
            Protocol::Gemini => body
                .get("modelVersion")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_owned(),
            _ => body
                .get("model")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_owned(),
        },
        ..View::default()
    };
    match protocol {
        Protocol::OpenAiChat => {
            let Some(choice) = body
                .get("choices")
                .and_then(Value::as_array)
                .and_then(|choices| choices.first())
            else {
                return view;
            };
            let Some(message) = choice.get("message") else {
                return view;
            };
            view.text = message
                .get("content")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_owned();
            if let Some(calls) = message.get("tool_calls").and_then(Value::as_array) {
                for call in calls {
                    let function = call.get("function");
                    view.tool_calls.push((
                        string(call.get("id")),
                        string(function.and_then(|value| value.get("name"))),
                        string(function.and_then(|value| value.get("arguments"))),
                    ));
                }
            }
            view.finish_reason = string(choice.get("finish_reason"));
            if let Some(usage) = body.get("usage") {
                insert_usage(&mut view.usage, "input", usage, "prompt_tokens");
                insert_usage(&mut view.usage, "output", usage, "completion_tokens");
                insert_usage(&mut view.usage, "total", usage, "total_tokens");
                insert_nested(
                    &mut view.usage,
                    "cached",
                    usage,
                    "prompt_tokens_details",
                    "cached_tokens",
                );
                insert_nested(
                    &mut view.usage,
                    "reasoning",
                    usage,
                    "completion_tokens_details",
                    "reasoning_tokens",
                );
            }
        }
        Protocol::OpenAiResponses => {
            if let Some(output) = body.get("output").and_then(Value::as_array) {
                for item in output {
                    match item.get("type").and_then(Value::as_str) {
                        Some("message") => {
                            if let Some(content) = item.get("content").and_then(Value::as_array) {
                                for part in content {
                                    view.text.push_str(
                                        part.get("text")
                                            .and_then(Value::as_str)
                                            .unwrap_or_default(),
                                    );
                                }
                            }
                        }
                        Some("function_call") => view.tool_calls.push((
                            string(item.get("call_id")),
                            string(item.get("name")),
                            string(item.get("arguments")),
                        )),
                        _ => {}
                    }
                }
            }
            view.finish_reason = string(body.get("status"));
            if let Some(usage) = body.get("usage") {
                insert_usage(&mut view.usage, "input", usage, "input_tokens");
                insert_usage(&mut view.usage, "output", usage, "output_tokens");
                insert_usage(&mut view.usage, "total", usage, "total_tokens");
                insert_nested(
                    &mut view.usage,
                    "cached",
                    usage,
                    "input_tokens_details",
                    "cached_tokens",
                );
                insert_nested(
                    &mut view.usage,
                    "reasoning",
                    usage,
                    "output_tokens_details",
                    "reasoning_tokens",
                );
            }
        }
        Protocol::AnthropicMessages => {
            if let Some(content) = body.get("content").and_then(Value::as_array) {
                for block in content {
                    match block.get("type").and_then(Value::as_str) {
                        Some("text") => view.text.push_str(
                            block
                                .get("text")
                                .and_then(Value::as_str)
                                .unwrap_or_default(),
                        ),
                        Some("tool_use") => view.tool_calls.push((
                            string(block.get("id")),
                            string(block.get("name")),
                            compact_arguments(block.get("input")),
                        )),
                        _ => {}
                    }
                }
            }
            view.finish_reason = string(body.get("stop_reason"));
            if let Some(usage) = body.get("usage") {
                insert_usage(&mut view.usage, "input", usage, "input_tokens");
                insert_usage(&mut view.usage, "cached", usage, "cache_read_input_tokens");
                insert_usage(
                    &mut view.usage,
                    "cache_write",
                    usage,
                    "cache_creation_input_tokens",
                );
                insert_usage(&mut view.usage, "output", usage, "output_tokens");
            }
        }
        Protocol::Gemini => {
            if let Some(candidates) = body.get("candidates").and_then(Value::as_array) {
                for candidate in candidates {
                    if let Some(parts) = candidate
                        .pointer("/content/parts")
                        .and_then(Value::as_array)
                    {
                        for part in parts {
                            if let Some(text) = part.get("text").and_then(Value::as_str) {
                                if part.get("thought").and_then(Value::as_bool) != Some(true) {
                                    view.text.push_str(text);
                                }
                            }
                            if let Some(call) = part.get("functionCall") {
                                view.tool_calls.push((
                                    string(call.get("id")),
                                    string(call.get("name")),
                                    compact_arguments(call.get("args")),
                                ));
                            }
                        }
                    }
                    view.finish_reason = string(candidate.get("finishReason"));
                }
            }
            if let Some(usage) = body.get("usageMetadata") {
                insert_usage(&mut view.usage, "input", usage, "promptTokenCount");
                insert_usage(&mut view.usage, "output", usage, "candidatesTokenCount");
                insert_usage(&mut view.usage, "reasoning", usage, "thoughtsTokenCount");
                insert_usage(&mut view.usage, "cached", usage, "cachedContentTokenCount");
                insert_usage(&mut view.usage, "total", usage, "totalTokenCount");
            }
        }
        Protocol::Ollama => {
            if let Some(message) = body.get("message") {
                view.text = string(message.get("content"));
                if let Some(calls) = message.get("tool_calls").and_then(Value::as_array) {
                    for call in calls {
                        let function = call.get("function");
                        view.tool_calls.push((
                            string(call.get("id")),
                            string(function.and_then(|value| value.get("name"))),
                            compact_arguments(function.and_then(|value| value.get("arguments"))),
                        ));
                    }
                }
            }
            view.finish_reason = string(body.get("done_reason"));
            insert_usage(&mut view.usage, "input", body, "prompt_eval_count");
            insert_usage(&mut view.usage, "output", body, "eval_count");
        }
    }
    view
}

fn stream_view(protocol: Protocol, wire: &[u8]) -> View {
    let mut view = View::default();
    match protocol {
        Protocol::Ollama => ollama_stream_view(wire, &mut view),
        _ => {
            let mut decoder = SseDecoder::new();
            let events = decoder.feed(wire);
            let tail = decoder.finish();
            match protocol {
                Protocol::OpenAiChat => chat_stream_view(&events, &tail, &mut view),
                Protocol::OpenAiResponses => responses_stream_view(&events, &tail, &mut view),
                Protocol::AnthropicMessages => messages_stream_view(&events, &tail, &mut view),
                Protocol::Gemini => gemini_stream_view(&events, &tail, &mut view),
                Protocol::Ollama => unreachable!("ollama uses NDJSON"),
            }
        }
    }
    view
}

fn gemini_stream_view(events: &[SseEvent], tail: &[SseEvent], view: &mut View) {
    for event in events.iter().chain(tail) {
        let Ok(value) = serde_json::from_str::<Value>(event.data.trim()) else {
            continue;
        };
        if let Some(model) = value.get("modelVersion").and_then(Value::as_str) {
            if !model.is_empty() {
                view.model = model.to_owned();
            }
        }
        if let Some(usage) = value.get("usageMetadata") {
            merge_stream_usage(Protocol::Gemini, usage, &mut view.usage);
        }
        if let Some(candidates) = value.get("candidates").and_then(Value::as_array) {
            for candidate in candidates {
                if let Some(parts) = candidate
                    .pointer("/content/parts")
                    .and_then(Value::as_array)
                {
                    for part in parts {
                        if let Some(text) = part.get("text").and_then(Value::as_str) {
                            if part.get("thought").and_then(Value::as_bool) != Some(true) {
                                view.text.push_str(text);
                            }
                        }
                        if let Some(call) = part.get("functionCall") {
                            view.tool_calls.push((
                                string(call.get("id")),
                                string(call.get("name")),
                                compact_arguments(call.get("args")),
                            ));
                        }
                    }
                }
                if let Some(reason) = candidate.get("finishReason").and_then(Value::as_str) {
                    if !reason.is_empty() {
                        view.finish_reason = reason.to_owned();
                        view.terminal = true;
                    }
                }
            }
        }
    }
}

fn ollama_stream_view(wire: &[u8], view: &mut View) {
    let mut decoder = NdjsonDecoder::new();
    let mut items = decoder.feed(wire);
    items.extend(decoder.finish());
    for item in items {
        let NdjsonItem::Line(line) = item else {
            continue;
        };
        let Ok(value) = serde_json::from_str::<Value>(&line) else {
            continue;
        };
        if let Some(model) = value.get("model").and_then(Value::as_str) {
            if !model.is_empty() {
                view.model = model.to_owned();
            }
        }
        if let Some(message) = value.get("message") {
            if let Some(text) = message.get("content").and_then(Value::as_str) {
                view.text.push_str(text);
            }
            if let Some(calls) = message.get("tool_calls").and_then(Value::as_array) {
                for call in calls {
                    let function = call.get("function");
                    view.tool_calls.push((
                        string(call.get("id")),
                        string(function.and_then(|value| value.get("name"))),
                        compact_arguments(function.and_then(|value| value.get("arguments"))),
                    ));
                }
            }
        }
        if value.get("done").and_then(Value::as_bool) == Some(true) {
            view.terminal = true;
            view.finish_reason = string(value.get("done_reason"));
        }
        merge_stream_usage(Protocol::Ollama, &value, &mut view.usage);
    }
}

fn chat_stream_view(events: &[SseEvent], tail: &[SseEvent], view: &mut View) {
    let mut calls: BTreeMap<u64, (String, String, String)> = BTreeMap::new();
    for event in events.iter().chain(tail) {
        let data = event.data.trim();
        if data == "[DONE]" {
            view.terminal = true;
            continue;
        }
        let Ok(value) = serde_json::from_str::<Value>(data) else {
            continue;
        };
        if let Some(model) = value.get("model").and_then(Value::as_str) {
            if !model.is_empty() {
                view.model = model.to_owned();
            }
        }
        if let Some(usage) = value.get("usage") {
            if !usage.is_null() {
                merge_stream_usage(Protocol::OpenAiChat, usage, &mut view.usage);
            }
        }
        let Some(choices) = value.get("choices").and_then(Value::as_array) else {
            continue;
        };
        for choice in choices {
            if let Some(delta) = choice.get("delta") {
                view.text.push_str(
                    delta
                        .get("content")
                        .and_then(Value::as_str)
                        .unwrap_or_default(),
                );
                if let Some(delta_calls) = delta.get("tool_calls").and_then(Value::as_array) {
                    for call in delta_calls {
                        let index = call.get("index").and_then(Value::as_u64).unwrap_or(0);
                        let entry = calls.entry(index).or_default();
                        if let Some(id) = call.get("id").and_then(Value::as_str) {
                            if !id.is_empty() {
                                entry.0 = id.to_owned();
                            }
                        }
                        if let Some(function) = call.get("function") {
                            if let Some(name) = function.get("name").and_then(Value::as_str) {
                                if !name.is_empty() {
                                    entry.1 = name.to_owned();
                                }
                            }
                            entry.2.push_str(
                                function
                                    .get("arguments")
                                    .and_then(Value::as_str)
                                    .unwrap_or_default(),
                            );
                        }
                    }
                }
            }
            if let Some(finish) = choice.get("finish_reason").and_then(Value::as_str) {
                if !finish.is_empty() {
                    view.finish_reason = finish.to_owned();
                }
            }
        }
    }
    view.tool_calls = calls.into_values().collect();
}

fn responses_stream_view(events: &[SseEvent], tail: &[SseEvent], view: &mut View) {
    let mut calls: BTreeMap<u64, (String, String, String)> = BTreeMap::new();
    for event in events.iter().chain(tail) {
        let data = event.data.trim();
        if data == "[DONE]" {
            continue;
        }
        let Ok(value) = serde_json::from_str::<Value>(data) else {
            continue;
        };
        if let Some(response) = value.get("response") {
            if let Some(model) = response.get("model").and_then(Value::as_str) {
                if !model.is_empty() {
                    view.model = model.to_owned();
                }
            }
            if let Some(usage) = response.get("usage") {
                if !usage.is_null() {
                    merge_stream_usage(Protocol::OpenAiResponses, usage, &mut view.usage);
                }
            }
        }
        let kind = value
            .get("type")
            .and_then(Value::as_str)
            .unwrap_or_default();
        match kind {
            "response.output_item.added" => {
                let index = value
                    .get("output_index")
                    .and_then(Value::as_u64)
                    .unwrap_or(0);
                if let Some(item) = value.get("item") {
                    if item.get("type").and_then(Value::as_str) == Some("function_call") {
                        calls.insert(
                            index,
                            (
                                string(item.get("call_id")),
                                string(item.get("name")),
                                String::new(),
                            ),
                        );
                    }
                }
            }
            "response.function_call_arguments.delta" => {
                let index = value
                    .get("output_index")
                    .and_then(Value::as_u64)
                    .unwrap_or(0);
                if let Some(call) = calls.get_mut(&index) {
                    call.2.push_str(
                        value
                            .get("delta")
                            .and_then(Value::as_str)
                            .unwrap_or_default(),
                    );
                }
            }
            "response.function_call_arguments.done" => {
                let index = value
                    .get("output_index")
                    .and_then(Value::as_u64)
                    .unwrap_or(0);
                if let Some(call) = calls.get_mut(&index) {
                    call.2 = string(value.get("arguments"));
                }
            }
            "response.output_text.delta" => view.text.push_str(
                value
                    .get("delta")
                    .and_then(Value::as_str)
                    .unwrap_or_default(),
            ),
            "response.completed" | "response.incomplete" => {
                view.terminal = true;
                if let Some(response) = value.get("response") {
                    view.finish_reason = string(response.get("status"));
                }
            }
            _ => {}
        }
    }
    view.tool_calls = calls.into_values().collect();
}

fn messages_stream_view(events: &[SseEvent], tail: &[SseEvent], view: &mut View) {
    let mut calls: BTreeMap<u64, (String, String, String)> = BTreeMap::new();
    for event in events.iter().chain(tail) {
        let data = event.data.trim();
        if data == "[DONE]" {
            continue;
        }
        let Ok(value) = serde_json::from_str::<Value>(data) else {
            continue;
        };
        if let Some(message) = value.get("message") {
            if let Some(model) = message.get("model").and_then(Value::as_str) {
                if !model.is_empty() {
                    view.model = model.to_owned();
                }
            }
            if let Some(usage) = message.get("usage") {
                if !usage.is_null() {
                    merge_stream_usage(Protocol::AnthropicMessages, usage, &mut view.usage);
                }
            }
        }
        let kind = value
            .get("type")
            .and_then(Value::as_str)
            .unwrap_or_default();
        match kind {
            "content_block_start" => {
                let index = value.get("index").and_then(Value::as_u64).unwrap_or(0);
                if let Some(block) = value.get("content_block") {
                    if block.get("type").and_then(Value::as_str) == Some("tool_use") {
                        calls.insert(
                            index,
                            (
                                string(block.get("id")),
                                string(block.get("name")),
                                String::new(),
                            ),
                        );
                    }
                }
            }
            "content_block_delta" => {
                let index = value.get("index").and_then(Value::as_u64).unwrap_or(0);
                if let Some(delta) = value.get("delta") {
                    match delta.get("type").and_then(Value::as_str) {
                        Some("text_delta") => view.text.push_str(
                            delta
                                .get("text")
                                .and_then(Value::as_str)
                                .unwrap_or_default(),
                        ),
                        Some("input_json_delta") => {
                            if let Some(call) = calls.get_mut(&index) {
                                call.2.push_str(
                                    delta
                                        .get("partial_json")
                                        .and_then(Value::as_str)
                                        .unwrap_or_default(),
                                );
                            }
                        }
                        _ => {}
                    }
                }
            }
            "message_delta" => {
                if let Some(delta) = value.get("delta") {
                    if let Some(reason) = delta.get("stop_reason").and_then(Value::as_str) {
                        if !reason.is_empty() {
                            view.finish_reason = reason.to_owned();
                        }
                    }
                }
                if let Some(usage) = value.get("usage") {
                    if !usage.is_null() {
                        merge_stream_usage(Protocol::AnthropicMessages, usage, &mut view.usage);
                    }
                }
            }
            "message_stop" => view.terminal = true,
            _ => {}
        }
    }
    view.tool_calls = calls.into_values().collect();
}

fn merge_stream_usage(protocol: Protocol, usage: &Value, out: &mut BTreeMap<String, u64>) {
    match protocol {
        Protocol::OpenAiChat => {
            insert_usage(out, "input", usage, "prompt_tokens");
            insert_usage(out, "output", usage, "completion_tokens");
            insert_usage(out, "total", usage, "total_tokens");
            insert_nested(
                out,
                "cached",
                usage,
                "prompt_tokens_details",
                "cached_tokens",
            );
            insert_nested(
                out,
                "reasoning",
                usage,
                "completion_tokens_details",
                "reasoning_tokens",
            );
        }
        Protocol::OpenAiResponses => {
            insert_usage(out, "input", usage, "input_tokens");
            insert_usage(out, "output", usage, "output_tokens");
            insert_usage(out, "total", usage, "total_tokens");
            insert_nested(
                out,
                "cached",
                usage,
                "input_tokens_details",
                "cached_tokens",
            );
            insert_nested(
                out,
                "reasoning",
                usage,
                "output_tokens_details",
                "reasoning_tokens",
            );
        }
        Protocol::AnthropicMessages => {
            insert_usage(out, "input", usage, "input_tokens");
            insert_usage(out, "output", usage, "output_tokens");
            insert_usage(out, "cached", usage, "cache_read_input_tokens");
            insert_usage(out, "cache_write", usage, "cache_creation_input_tokens");
        }
        Protocol::Gemini => {
            insert_usage(out, "input", usage, "promptTokenCount");
            insert_usage(out, "output", usage, "candidatesTokenCount");
            insert_usage(out, "reasoning", usage, "thoughtsTokenCount");
            insert_usage(out, "cached", usage, "cachedContentTokenCount");
            insert_usage(out, "total", usage, "totalTokenCount");
        }
        Protocol::Ollama => {
            insert_usage(out, "input", usage, "prompt_eval_count");
            insert_usage(out, "output", usage, "eval_count");
        }
    }
}

fn insert_usage(out: &mut BTreeMap<String, u64>, key: &str, usage: &Value, field: &str) {
    if let Some(value) = usage.get(field).and_then(Value::as_u64) {
        out.insert(key.to_owned(), value);
    }
}

fn insert_nested(
    out: &mut BTreeMap<String, u64>,
    key: &str,
    usage: &Value,
    parent: &str,
    field: &str,
) {
    if let Some(value) = usage
        .get(parent)
        .and_then(|parent| parent.get(field))
        .and_then(Value::as_u64)
    {
        out.insert(key.to_owned(), value);
    }
}

fn string(value: Option<&Value>) -> String {
    value.and_then(Value::as_str).unwrap_or_default().to_owned()
}

fn compact_arguments(value: Option<&Value>) -> String {
    match value {
        Some(Value::String(text)) => text.clone(),
        Some(value) => serde_json::to_string(value).unwrap_or_default(),
        None => String::new(),
    }
}

fn compare_json(expected: &Json, actual: &[u8], label: &str, failures: &mut Vec<String>) {
    match Json::parse(actual) {
        Err(error) => failures.push(format!("{label} is not valid JSON: {error}")),
        Ok(actual) => {
            let mut differences = Vec::new();
            json::differences(expected, &actual, "$", &mut differences);
            for difference in differences {
                failures.push(format!("{label}: {difference}"));
            }
        }
    }
}

fn strict_sse_error(raw: &[u8], protocol: Protocol) -> Option<String> {
    if raw.iter().all(|byte| byte.is_ascii_whitespace()) {
        return Some("empty stream".to_owned());
    }
    if !raw.ends_with(b"\n\n") && !raw.ends_with(b"\r\n\r\n") {
        return Some("missing blank line terminator".to_owned());
    }
    let text = match std::str::from_utf8(raw) {
        Ok(text) => text.replace("\r\n", "\n"),
        Err(error) => return Some(format!("stream is not UTF-8: {error}")),
    };
    let mut event = String::new();
    let mut data_lines: Vec<String> = Vec::new();
    let mut frames = 0usize;
    for line in text.split('\n') {
        if line.is_empty() {
            let error = flush_frame(protocol, &mut event, &mut data_lines, &mut frames);
            if error.is_some() {
                return error;
            }
            continue;
        }
        if line.starts_with(':') {
            continue;
        }
        if let Some(name) = line.strip_prefix("event:") {
            event = name.trim().to_owned();
            continue;
        }
        if let Some(data) = line.strip_prefix("data:") {
            data_lines.push(data.trim_start_matches(' ').to_owned());
            continue;
        }
    }
    if !event.is_empty() || !data_lines.is_empty() {
        return Some("missing blank line terminator".to_owned());
    }
    if frames == 0 {
        return Some("empty stream".to_owned());
    }
    None
}

fn flush_frame(
    protocol: Protocol,
    event: &mut String,
    data_lines: &mut Vec<String>,
    frames: &mut usize,
) -> Option<String> {
    if event.is_empty() && data_lines.is_empty() {
        return None;
    }
    *frames += 1;
    let data = data_lines.join("\n");
    let error = match protocol {
        Protocol::OpenAiChat => None,
        Protocol::Gemini | Protocol::Ollama => None,
        Protocol::OpenAiResponses | Protocol::AnthropicMessages => {
            if event.is_empty() {
                Some("named-event frame has no event name".to_owned())
            } else if data.trim().is_empty() {
                Some(format!("event {event:?} has no data"))
            } else {
                match serde_json::from_str::<Value>(&data) {
                    Err(error) => Some(format!("event {event:?} data is not JSON: {error}")),
                    Ok(value) => match value.get("type").and_then(Value::as_str) {
                        None => Some(format!("event {event:?} data has no type")),
                        Some(kind) if kind != event.as_str() => {
                            Some(format!("event {event:?} data type {kind:?}"))
                        }
                        Some(_) => None,
                    },
                }
            }
        }
    };
    event.clear();
    data_lines.clear();
    error
}

#[cfg(test)]
mod wire_tests {
    use super::*;
    use crate::runner;

    fn error_case(id: &str) -> ErrorCase {
        let loaded = runner::load(&runner::corpus_root()).unwrap();
        let entry = loaded
            .entries
            .iter()
            .find(|entry| entry.header.id == id)
            .unwrap();
        let Case::Error(case) = runner::decode_entry(entry).unwrap() else {
            panic!("error case")
        };
        case
    }

    #[test]
    fn replay_renders_the_selected_policy_on_both_sides_of_commit() {
        struct CallerPolicy;
        impl ErrorMapping for CallerPolicy {
            fn map(&self, _: &Outcome, _: &ErrorContext) -> sluice_protocol::ClientError {
                sluice_protocol::ClientError {
                    status: 418,
                    code: "caller_selected".into(),
                    error_type: Some("caller_error".into()),
                    message: "safe caller message".into(),
                    retry_after_ms: None,
                }
            }
        }
        let mut http = error_case("error-cross-chat-to-messages-401");
        http.expect.status = 418;
        http.expect.error_code = Some("caller_selected".into());
        http.expect.error_type = Some("caller_error".into());
        let failures = replay_error_with_policy(&http, &CallerPolicy);
        assert!(failures.is_empty(), "{failures:?}");

        let mut sse = error_case("error-stream-text-chat-to-responses");
        sse.expect.stream_error_code = Some("caller_selected".into());
        let failures = replay_error_with_policy(&sse, &CallerPolicy);
        assert!(failures.is_empty(), "{failures:?}");
        assert!(!replay_error(&sse).is_empty());
    }

    #[test]
    fn native_json_preserves_ids_opaque_reasoning_and_wire_bytes() {
        let raw = br#" { "id": "resp_exact", "status": "completed", "output": [{ "type":"reasoning", "id":"rs_exact", "encrypted_content":"SYNTHETIC\u005fSEALED", "summary":[] }, {"type":"message","id":"msg_exact","content":[{"type":"output_text","text":"answer"}]}] } "#;
        let native = Protocol::OpenAiResponses;
        assert_eq!(
            json_response_wire(native, native, raw).unwrap().as_ref(),
            raw
        );

        let dirty = format!(
            r#"{{"input_transformations":[{{"id":"private marker"}}], {}"#,
            std::str::from_utf8(raw)
                .unwrap()
                .trim_start()
                .strip_prefix('{')
                .unwrap()
        );
        let clean = json_response_wire(native, native, dirty.as_bytes()).unwrap();
        assert!(!std::str::from_utf8(&clean)
            .unwrap()
            .contains("private marker"));
        assert!(std::str::from_utf8(&clean)
            .unwrap()
            .contains(r#""encrypted_content":"SYNTHETIC\u005fSEALED""#));
        let original: Value = serde_json::from_slice(raw).unwrap();
        assert_eq!(serde_json::from_slice::<Value>(&clean).unwrap(), original);
        assert!(json_response_wire(
            native,
            native,
            br#"{"status":"failed","error":{"message":"private marker"}}"#
        )
        .is_err());
    }

    #[test]
    fn native_stream_preserves_comments_ids_opaque_snapshot_and_wire_bytes() {
        let native = Protocol::OpenAiResponses;
        let prefix = concat!(
            ": exact prelude\r\n\r\n",
            "event: response.created\r\nid: upstream-1\r\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_exact\",\"model\":\"native\"}}\r\n\r\n",
            "event: response.output_item.added\r\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"reasoning\",\"id\":\"rs_exact\",\"summary\":[]}}\r\n\r\n",
        );
        let terminal = concat!(
            "event: response.completed\r\n: exact interleaved comment\r\n",
            "data: {\"type\":\"response.completed\", \"response\":{\"id\":\"resp_exact\",\"status\":\"completed\",\r\n",
            "data: \"output\":[{\"type\":\"reasoning\",\"id\":\"rs_exact\",\r\n",
            "data: \"encrypted_content\":\"SYNTHETIC\\u005fSEALED\",\"summary\":[]}],\"usage\":{\"input_tokens\":11,\"output_tokens\":7}}}\r\n\r\n",
            ": exact trailer\r\n\r\n",
        );
        let raw = format!("{prefix}{terminal}");
        let wire = stream_response_wire(native, native, "not-the-native-model", &raw);
        assert!(wire.terminal && wire.failure.is_none());
        assert_eq!(wire.bytes, raw.as_bytes());
        assert_eq!(
            stream_view(native, &wire.bytes).usage.get("input"),
            Some(&11)
        );

        let dirty = raw
            .replace(
                r#""type":"response.completed","#,
                r#""input_transformations":"private outer","type":"response.completed","#,
            )
            .replace(
                r#""status":"completed","#,
                r#""input_transformations":"private nested","status":"completed","#,
            );
        let wire = stream_response_wire(native, native, "ignored", &dirty);
        assert!(wire.terminal && wire.failure.is_none());
        assert_eq!(strict_sse_error(&wire.bytes, native), None);
        let wire = std::str::from_utf8(&wire.bytes).unwrap();
        assert!(wire.starts_with(prefix));
        assert!(wire.ends_with(": exact trailer\r\n\r\n"));
        assert!(wire.contains(": exact interleaved comment\r\n"));
        assert!(wire.contains(r#""encrypted_content":"SYNTHETIC\u005fSEALED""#));
        assert!(!wire.contains("private outer") && !wire.contains("private nested"));

        let raw_with_failure = format!("{raw}event: error\r\ndata: {{\"type\":\"error\",\"message\":\"private upstream error\"}}\r\n\r\n");
        let rejected = stream_response_wire(native, native, "ignored", &raw_with_failure);
        assert!(!rejected.terminal && rejected.failure.is_some());
        assert_eq!(rejected.bytes, prefix.as_bytes());
        let with_bom = format!("\u{feff}{raw}");
        let rejected = stream_response_wire(native, native, "ignored", &with_bom);
        assert!(!rejected.terminal && rejected.failure.is_some());
        assert!(rejected.bytes.is_empty());
    }

    const GEMINI_FINISH: &str = concat!(
        "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"answer\"}]},",
        "\"finishReason\":\"STOP\"}]}\r\n\r\n",
    );
    const GEMINI_USAGE: &str =
        "data: {\"usageMetadata\":{\"promptTokenCount\":11,\"candidatesTokenCount\":7}}";

    #[test]
    fn gemini_replay_requires_a_framed_eof_after_finish() {
        let replay =
            |raw: &str| stream_response_wire(Protocol::Gemini, Protocol::OpenAiChat, "model", raw);
        let clean = format!("{GEMINI_FINISH}{GEMINI_USAGE}\r\r");
        let wire = replay(&clean);
        assert!(wire.terminal && wire.failure.is_none());
        assert_eq!(
            stream_view(Protocol::OpenAiChat, &wire.bytes)
                .usage
                .get("input"),
            Some(&11)
        );

        for (label, raw) in [
            ("partial line", format!("{GEMINI_FINISH}{GEMINI_USAGE}")),
            (
                "unclosed event",
                format!("{GEMINI_FINISH}{GEMINI_USAGE}\r\n"),
            ),
            (
                "empty unclosed data field",
                format!("{GEMINI_FINISH}data:\n"),
            ),
            ("invalid JSON", format!("{GEMINI_FINISH}data: {{\n\n")),
            ("leading BOM", format!("\u{feff}{clean}")),
            (
                "truncated line",
                format!(
                    "{GEMINI_FINISH}data: {}\n\n",
                    "x".repeat(sluice_protocol::sse::MAX_SSE_LINE_BYTES)
                ),
            ),
        ] {
            let wire = replay(&raw);
            let view = stream_view(Protocol::OpenAiChat, &wire.bytes);
            assert!(
                !wire.terminal && !view.terminal,
                "{label} emitted a terminal"
            );
        }
    }

    #[test]
    fn gemini_replay_rejects_source_done_markers() {
        for marker in ["data: [DONE]\n\n", "[DONE]\n\n"] {
            let raw = format!("{GEMINI_FINISH}{marker}{GEMINI_USAGE}\n\n");
            let wire = stream_response_wire(Protocol::Gemini, Protocol::OpenAiChat, "model", &raw);
            assert!(!wire.terminal, "{marker:?} emitted a terminal");
            assert_eq!(wire.failure, Some(Outcome::UpstreamProtocol));
            let view = stream_view(Protocol::OpenAiChat, &wire.bytes);
            assert_eq!(view.text, "answer");
            assert!(
                !view.terminal,
                "the committed prefix must not end in [DONE]"
            );
        }

        let chat = concat!(
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\n",
            "data: [DONE]\n\n",
        );
        let wire = stream_response_wire(Protocol::OpenAiChat, Protocol::OpenAiChat, "model", chat);
        assert!(wire.terminal && wire.failure.is_none());
    }

    #[test]
    fn retry_after_expectation_cannot_supply_an_observed_header() {
        let mut case = error_case("error-same-openai-chat-429-retry-after");
        assert!(replay_error(&case).is_empty());
        case.expect.retry_after = Some("42".into());
        assert!(replay_error(&case)
            .iter()
            .any(|failure| failure.contains("Retry-After")));
    }
}
