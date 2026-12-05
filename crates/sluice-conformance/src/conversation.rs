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
    classify, classify_body, classify_event, Adapter, AdapterRequest, AuthKind, Capabilities,
    DeclarativeAdapter, Outcome, UpstreamResponse,
};
use sluice_protocol::cross_request::{decode_request, encode_request, passthrough_responses};
use sluice_protocol::cross_response::translate_response;
use sluice_protocol::cross_stream::{stream_error_frame, ParsedFrame, StreamTranslator};
use sluice_protocol::error_map::{
    ClientError, DefaultErrorMapping, ErrorContext, ErrorMapping, FailureOrigin,
};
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
    if parsed_stream != case.stream {
        failures.push(format!(
            "client body stream={parsed_stream} but the fixture declares {}",
            case.stream
        ));
    }

    // Same-protocol requests keep the client's own wire shape; the runtime
    // rewrites only the model (and a stateless Responses default). The cross
    // codec deliberately canonicalizes content, which is not the native wire.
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

    let actual_path = target.endpoint();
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

    compare_json(&case.expect_body, &encoded, "upstream body", &mut failures);
    failures
}

fn request_headers(target: Protocol, stream: bool) -> BTreeMap<String, String> {
    let auth = if target == Protocol::AnthropicMessages {
        AuthKind::XApiKey
    } else {
        AuthKind::Bearer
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
        if stream {
            "text/event-stream".to_owned()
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
    let expected_content_type = if case.stream {
        "text/event-stream"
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
            .map_err(|error| format!("client request is not representable: {error}"))?;
        return Ok(());
    }
    let ir = decode_request(client, &snapshot, case.stream)
        .map_err(|error| format!("client request is not representable: {error}"))?;
    encode_request(
        upstream,
        &ir,
        &case.upstream_model,
        &BodyOverrides::default(),
    )
    .map_err(|error| format!("upstream request could not be encoded: {error}"))?;
    Ok(())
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
    let body = match serde_json::from_str::<Value>(&case.upstream_body) {
        Ok(body) => body,
        Err(error) => {
            failures.push(format!("upstream body is not JSON: {error}"));
            return;
        }
    };
    let preflight = preflight_client_request(case, client, upstream);
    let translated = translate_response(upstream, client, &body);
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
    let view = json_view(client, &translated);
    match &case.expect {
        ResponseExpect::Conversation { view: expected, .. } => {
            compare_view(expected, &view, failures);
        }
        ResponseExpect::ExactBody { .. } => {
            failures.push("a conversation response must use expect.response".to_owned());
        }
    }
}

fn replay_stream_response(
    case: &ResponseCase,
    upstream: Protocol,
    client: Protocol,
    failures: &mut Vec<String>,
) {
    let preflight = preflight_client_request(case, client, upstream);
    let mut decoder = SseDecoder::new_relay();
    let events = decoder.feed_ordered(case.upstream_body.as_bytes());
    let tail = decoder.finish_framed_ordered();
    let mut translator =
        StreamTranslator::new(upstream, client, &case.upstream_model, "conformance");
    let mut frames = Vec::new();
    let mut terminal = false;
    let mut adaptation_error = None;
    for item in events.into_iter().chain(tail) {
        match item {
            SseItem::Truncated => {
                failures.push("upstream stream was truncated; cannot verify terminal".to_owned());
                return;
            }
            SseItem::LeadingBom => {
                failures.push(
                    "upstream stream began with a byte-order mark; no frame is forwarded"
                        .to_owned(),
                );
                return;
            }
            SseItem::Event(event) => match push_event(&mut translator, event) {
                Ok((mut step_frames, step_terminal)) => {
                    frames.append(&mut step_frames);
                    terminal |= step_terminal;
                }
                Err(error) => {
                    adaptation_error = Some(error);
                    break;
                }
            },
        }
    }
    compare_response_status(
        expect_status(&case.expect),
        response_status(preflight.clone(), adaptation_error.is_some()),
        failures,
    );
    if let Err(error) = preflight {
        failures.push(format!("client request preflight rejected: {error}"));
    }
    if let Some(error) = adaptation_error {
        failures.push(format!("stream adaptation failed unexpectedly: {error}"));
        return;
    }
    if !terminal {
        failures.push("stream fixture did not reach its genuine terminal".to_owned());
    }
    let wire = concatenate(&frames);
    if let Some(error) = strict_sse_error(&wire, client) {
        failures.push(format!("client stream is not strict SSE: {error}"));
        return;
    }
    let view = stream_view(client, &wire);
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
        return replay_stream_error(case, upstream, client);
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
    if status == 429 {
        if let Some(retry_after) = &case.expect.retry_after {
            if let Ok(value) = http::HeaderValue::from_str(retry_after) {
                headers.insert(http::header::RETRY_AFTER, value);
            }
        }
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

    let surface = mapping_surface(
        &outcome,
        ErrorContext {
            client,
            upstream_status: status,
            origin: if (200..300).contains(&status) {
                FailureOrigin::SuccessBody
            } else {
                FailureOrigin::HttpResponse
            },
        },
    );
    compare_surface(&case.expect, &surface, &mut failures);
    failures
}

fn replay_stream_error(case: &ErrorCase, upstream: Protocol, client: Protocol) -> Vec<String> {
    let mut failures = Vec::new();
    let Some(body) = case.upstream_body.as_deref() else {
        failures.push("format 1 stream error has no upstream body".to_owned());
        return failures;
    };
    let mut decoder = SseDecoder::new_relay();
    let events = decoder.feed_ordered(body.as_bytes());
    // Only framed events are evidence. A salvaged unterminated tail must not
    // become a real failing frame, exactly as it cannot become a terminal in a
    // success stream.
    let tail = decoder.finish_framed_ordered();
    let mut translator =
        StreamTranslator::new(upstream, client, &case.upstream_model, "conformance");
    let mut frames = Vec::new();
    let mut semantic = false;
    let mut terminal = false;
    let mut failure: Option<Outcome> = None;
    for item in events.into_iter().chain(tail) {
        let event = match item {
            // A truncated tail is not a terminal event: stop before it so the
            // precommit/truncated branch below is chosen from real output.
            SseItem::Truncated => break,
            // A leading byte-order mark is rejected before any frame can be
            // forwarded; it is a protocol failure, not an upstream error frame.
            SseItem::LeadingBom => {
                failure = Some(Outcome::UpstreamProtocol);
                break;
            }
            SseItem::Event(event) => event,
        };
        if let Some(outcome) = detect_stream_failure(upstream, &event) {
            failure = Some(outcome);
            break;
        }
        match push_event(&mut translator, event) {
            Ok((mut step_frames, step_terminal)) => {
                if !step_frames.is_empty() {
                    semantic = true;
                }
                frames.append(&mut step_frames);
                terminal |= step_terminal;
            }
            Err(_) => break,
        }
    }

    if semantic {
        // The client already accepted a 200 stream header, so the only real
        // outcome is a committed stream error shaped by the crate's own
        // `stream_error_frame`; classify the cause from the observed state.
        if case.expect.status != 200 {
            failures.push(format!(
                "client status 200 != expected {}",
                case.expect.status
            ));
        }
        let code = if failure.is_some() {
            "stream_failed"
        } else if !terminal {
            "stream_truncated"
        } else {
            failures.push("stream completed successfully; expected an error".to_owned());
            return failures;
        };
        frames.push(stream_error_frame(
            client,
            code,
            if code == "stream_truncated" {
                "stream truncated"
            } else {
                "stream failed"
            },
        ));
        let wire = concatenate(&frames);
        if let Some(error) = strict_sse_error(&wire, client) {
            failures.push(format!("client stream is not strict SSE: {error}"));
            return failures;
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
        compare_committed_stream_error(&case.expect, &surface, &mut failures);
        if case.expect.terminal_absent && view.terminal {
            failures.push("failed stream synthesized a success terminal".to_owned());
        }
    } else {
        // Nothing reached the client, so the outcome is the crate's
        // classification of the failing frame mapped by the shared policy. A
        // read, truncation or adaptation failure has no imported outcome and
        // therefore no status.
        let surface = match &failure {
            Some(outcome) => mapping_surface(
                outcome,
                ErrorContext {
                    client,
                    upstream_status: case.upstream_status.unwrap_or(200),
                    origin: FailureOrigin::StreamFrame,
                },
            ),
            None => Surface::unclassified(),
        };
        compare_surface(&case.expect, &surface, &mut failures);
        if case.expect.terminal_absent && !frames.is_empty() {
            failures.push("precommit failure emitted client data".to_owned());
        }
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
    event: SseEvent,
) -> Result<(Vec<Vec<u8>>, bool), String> {
    let data = event.data.trim();
    let mut frames = Vec::new();
    let mut terminal = false;
    if data == "[DONE]" {
        let step = translator
            .push(ParsedFrame::Done)
            .map_err(|error| error.to_string())?;
        terminal |= step.terminal;
        frames.extend(step.into_frames().map(|frame| frame.to_vec()));
    } else {
        let value: Value = serde_json::from_str(data)
            .map_err(|error| format!("stream frame is not JSON: {error}"))?;
        let step = translator
            .push(ParsedFrame::Json {
                event: event.event.as_deref(),
                value: &value,
            })
            .map_err(|error| error.to_string())?;
        terminal |= step.terminal;
        frames.extend(step.into_frames().map(|frame| frame.to_vec()));
    }
    while let Some(step) = translator.drain().map_err(|error| error.to_string())? {
        terminal |= step.terminal;
        frames.extend(step.into_frames().map(|frame| frame.to_vec()));
    }
    Ok((frames, terminal))
}

/// The client-visible error the crate's shared mapping defines for a
/// classified upstream outcome. Every value comes from the mapping; nothing
/// here re-states the gateway envelope.
struct Surface {
    status: Option<u16>,
    code: Option<String>,
    error_type: Option<String>,
    message: Option<String>,
    retry_after: Option<String>,
}

impl Surface {
    fn from_client_error(error: &ClientError) -> Self {
        Self {
            status: Some(error.status),
            code: Some(error.code.clone()),
            error_type: error.error_type.clone(),
            message: Some(error.message.clone()),
            retry_after: error
                .retry_after_ms
                .map(|milliseconds| (milliseconds / 1_000).to_string()),
        }
    }

    /// A failure with no imported classification (an unreadable stream, an
    /// adaptation error) has no client status, code or message of its own.
    fn unclassified() -> Self {
        Self {
            status: None,
            code: None,
            error_type: None,
            message: None,
            retry_after: None,
        }
    }
}

fn mapping_surface(outcome: &Outcome, context: ErrorContext) -> Surface {
    Surface::from_client_error(&DefaultErrorMapping.map(outcome, &context))
}

struct StreamErrorSurface {
    code: Option<String>,
    kind: Option<String>,
    message: String,
}

fn stream_error_surface(client: Protocol, wire: &[u8]) -> StreamErrorSurface {
    let mut decoder = SseDecoder::new();
    let events = decoder.feed(wire);
    let tail = decoder.finish();
    for event in events.into_iter().chain(tail) {
        let data = event.data.trim();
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

fn compare_surface(expect: &ErrorExpect, surface: &Surface, failures: &mut Vec<String>) {
    match surface.status {
        Some(actual) if actual == expect.status => {}
        Some(actual) => failures.push(format!("error status {actual} != expected {}", expect.status)),
        None => failures.push(format!(
            "error status is not defined by the imported conversation crate for this failure; the fixture expects {}",
            expect.status
        )),
    }
    // The shared mapping names the stable code and, where the protocol uses
    // one, a separate native error type. A fixture asserts exactly the member
    // its client protocol exposes.
    for (label, wanted, actual) in [
        (
            "code",
            expect.error_code.as_deref(),
            surface.code.as_deref(),
        ),
        (
            "type",
            expect.error_type.as_deref(),
            surface.error_type.as_deref(),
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
        failures.push(format!(
            "error wire status {wanted:?} is not conversation-owned"
        ));
    }
    if expect.message_nonempty {
        match surface.message.as_deref() {
            Some(message) if !message.trim().is_empty() => {}
            Some(_) => failures.push("client error message is empty".to_owned()),
            None => failures.push(
                "client error message is not defined by the shared conversation mapping for this failure"
                    .to_owned(),
            ),
        }
    }
    if let Some(wanted) = expect.retry_after.as_deref() {
        if surface.retry_after.as_deref() != Some(wanted) {
            failures.push(format!(
                "Retry-After {:?} != {wanted:?}",
                surface.retry_after
            ));
        }
    }
    let text = format!(
        "{} {} {}",
        surface
            .status
            .map(|status| status.to_string())
            .unwrap_or_default(),
        surface.code.as_deref().unwrap_or_default(),
        surface.message.as_deref().unwrap_or_default()
    );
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
    if expect.message_nonempty && surface.message.trim().is_empty() {
        failures.push("stream error message is empty".to_owned());
    }
    let text = format!(
        "{} {} {}",
        surface.code.as_deref().unwrap_or_default(),
        surface.kind.as_deref().unwrap_or_default(),
        surface.message
    );
    for forbidden in &expect.forbidden_substrings {
        if text.contains(forbidden) {
            failures.push(format!(
                "stream error leaked forbidden substring {forbidden:?}"
            ));
        }
    }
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
        model: body
            .get("model")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned(),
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
    }
    view
}

fn stream_view(protocol: Protocol, wire: &[u8]) -> View {
    let mut decoder = SseDecoder::new();
    let events = decoder.feed(wire);
    let tail = decoder.finish();
    let mut view = View::default();
    match protocol {
        Protocol::OpenAiChat => chat_stream_view(&events, &tail, &mut view),
        Protocol::OpenAiResponses => responses_stream_view(&events, &tail, &mut view),
        Protocol::AnthropicMessages => messages_stream_view(&events, &tail, &mut view),
    }
    view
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

fn concatenate(frames: &[Vec<u8>]) -> Vec<u8> {
    let mut wire = Vec::new();
    for frame in frames {
        wire.extend_from_slice(frame);
    }
    wire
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
