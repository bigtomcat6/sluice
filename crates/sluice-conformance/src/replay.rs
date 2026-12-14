//! Decision-family replay. Each case reaches the pure codec through its typed
//! entry point; no fixture expectation is ever passed to the codec.
//!
//! Dispatch accounting is explicit: a preflight rejection is observed before a
//! send exists, so a format-2 case can only report zero sends. A case that
//! translated successfully counts one send and then consumes the upstream body.

use std::collections::BTreeMap;

use sluice_decision::{
    translate_error, translate_request, translate_response, Capabilities, CodecError, Protocol,
    TargetRoute,
};

use crate::fixture::{Case, ErrorExpect, RequestCase, ResponseCase, ResponseExpect};
use crate::json::{self, Json};
use crate::setup::Grants;

/// Synthetic credential; fixtures name it as `{{provider_key}}`.
pub const PROVIDER_KEY: &str = "sluice-conformance-provider-key";
const PROVIDER_KEY_PLACEHOLDER: &str = "{{provider_key}}";

pub fn replay(case: &Case, grants: &Grants) -> Vec<String> {
    match case {
        Case::Request(case) => replay_request(case, grants),
        Case::Response(case) => replay_response(case, grants),
        Case::Error(case) => replay_error(case, grants),
    }
}

fn route<'a>(protocol: Protocol, model: &'a str, grants: &Grants) -> TargetRoute<'a> {
    TargetRoute {
        protocol,
        model,
        capabilities: Capabilities {
            images: grants.images,
            structured: grants.structured,
            boxes: grants.boxes,
            exact_model: grants.gemini_serving_model.is_some(),
        },
    }
}

fn decision_protocol(id: &str) -> Protocol {
    Protocol::from_id(id).expect("a decision fixture carries a decision protocol")
}

fn check_pin(upstream: Protocol, model: &str, grants: &Grants, failures: &mut Vec<String>) {
    if let Some(pin) = &grants.gemini_serving_model {
        if upstream != Protocol::GeminiDecisions {
            failures.push(format!(
                "setup pins Gemini model \"{pin}\" for a {upstream:?} upstream"
            ));
        } else if pin != model {
            failures.push(format!(
                "setup pins Gemini model \"{pin}\" but the fixture configures \"{model}\""
            ));
        }
    }
}

fn replay_request(case: &RequestCase, grants: &Grants) -> Vec<String> {
    let mut failures = Vec::new();
    if case.stream {
        failures.push("decision requests are one complete JSON body, not a stream".to_owned());
        return failures;
    }
    let inbound = decision_protocol(&case.inbound);
    let selected = decision_protocol(&case.target);
    check_pin(selected, &case.upstream_model, grants, &mut failures);
    let target = route(selected, &case.upstream_model, grants);
    let translated = match translate_request(inbound, &case.client_body.bytes, &target) {
        Ok(translated) => translated,
        Err(error) => {
            failures.push(format!(
                "request preflight rejected unexpectedly: {} {}",
                error.status,
                error.code.as_str()
            ));
            return failures;
        }
    };

    let actual_path = target.protocol.wire_path();
    if actual_path != case.expect_path {
        failures.push(format!(
            "upstream path {actual_path:?} != {:?}",
            case.expect_path
        ));
    }

    let mut headers = base_headers(selected);
    if translated.danger_zone_images {
        headers.insert("typesafe-danger-zone-images".to_owned(), "true".to_owned());
    }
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

    let body = json::strip_vendor_identity(&translated.body);
    compare_body(&case.expect_body, &body, "upstream body", &mut failures);
    failures
}

fn replay_response(case: &ResponseCase, grants: &Grants) -> Vec<String> {
    let mut failures = Vec::new();
    if case.stream {
        failures.push("format 2 decision responses are non-streaming".to_owned());
        return failures;
    }
    let upstream = decision_protocol(&case.upstream);
    let client = decision_protocol(&case.client);
    check_pin(upstream, &case.upstream_model, grants, &mut failures);
    let target = route(upstream, &case.upstream_model, grants);

    // A response is only reached through a representable client request.
    if let Err(error) = translate_request(client, &case.client_body.bytes, &target) {
        failures.push(format!(
            "client request was rejected before any upstream send: {} {}",
            error.status,
            error.code.as_str()
        ));
        return failures;
    }

    let body = match &case.expect {
        ResponseExpect::Conversation { .. } => {
            failures.push(
                "conversation response replay is not implemented in this decision runner"
                    .to_owned(),
            );
            return failures;
        }
        ResponseExpect::ExactBody {
            status,
            content_type,
            body,
        } => {
            if *status != 200 || content_type != "application/json" {
                failures.push(format!(
                    "a decision success body is 200 application/json; fixture expects {status} {content_type:?}"
                ));
            }
            body
        }
    };

    let translated = match translate_response(
        upstream,
        case.upstream_body.as_bytes(),
        client,
        &case.client_body.bytes,
        &target,
    ) {
        Ok(translated) => translated,
        Err(error) => {
            failures.push(format!(
                "response adaptation failed unexpectedly: {} {}",
                error.status,
                error.code.as_str()
            ));
            return failures;
        }
    };
    compare_body(body, &translated.body, "client body", &mut failures);
    failures
}

fn replay_error(case: &crate::fixture::ErrorCase, grants: &Grants) -> Vec<String> {
    let mut failures = Vec::new();
    let upstream = decision_protocol(&case.upstream);
    let client = decision_protocol(&case.client);
    check_pin(upstream, &case.upstream_model, grants, &mut failures);
    let target = route(upstream, &case.upstream_model, grants);

    // Preflight is the actual selector outcome. A rejection here never reaches
    // the send counter; a success counts exactly one send before the upstream
    // body is classified.
    let preflight = translate_request(client, &case.client_body.bytes, &target);
    let mut sends = 0u32;
    match (case.format, &preflight) {
        (2, Err(error)) => {
            if case.expect.upstream_sends != Some(0) {
                failures.push("format 2 preflight case must declare upstream_sends: 0".to_owned());
            }
            compare_codec_error(&case.expect, error.clone(), &mut failures);
        }
        (2, Ok(_)) => {
            failures.push(
                "format 2 preflight case was accepted; it must reject before any send".to_owned(),
            );
        }
        (1, Err(error)) => {
            failures.push(format!(
                "client request was rejected before the upstream error: {} {}",
                error.status,
                error.code.as_str()
            ));
        }
        (1, Ok(_)) => {
            sends = 1;
            let upstream_status = case
                .upstream_status
                .expect("format 1 error has an upstream status");
            let upstream_body = case
                .upstream_body
                .as_deref()
                .expect("format 1 error has an upstream body");
            if (200..300).contains(&upstream_status) {
                match translate_response(
                    upstream,
                    upstream_body.as_bytes(),
                    client,
                    &case.client_body.bytes,
                    &target,
                ) {
                    Ok(_) => failures.push(format!(
                        "HTTP {upstream_status} upstream body was accepted; expected {} {}",
                        case.expect.status,
                        case.expect
                            .error_code
                            .as_deref()
                            .unwrap_or("<no error_code>")
                    )),
                    Err(error) => compare_codec_error(&case.expect, error, &mut failures),
                }
            } else {
                let error =
                    translate_error(upstream, client, upstream_status, upstream_body.as_bytes());
                compare_upstream_error(
                    &case.expect,
                    error.status,
                    error.code.as_str(),
                    &mut failures,
                );
            }
        }
        _ => failures.push(format!("unsupported error format {}", case.format)),
    }
    if sends != case.expect.upstream_sends.unwrap_or(1) {
        failures.push(format!(
            "observed {sends} upstream send(s), fixture declares {}",
            case.expect.upstream_sends.unwrap_or(1)
        ));
    }
    failures
}

fn compare_codec_error(expect: &ErrorExpect, error: CodecError, failures: &mut Vec<String>) {
    compare_upstream_error(expect, error.status, error.code.as_str(), failures);
    if let Some(wanted) = expect.error_message.as_deref() {
        match error.diagnostic.as_deref() {
            Some(actual) if actual == wanted => {}
            Some(actual) => {
                failures.push(format!("error diagnostic {actual:?} != {wanted:?}"));
            }
            None => failures.push(format!("missing error diagnostic {wanted:?}")),
        }
    }
}

fn compare_upstream_error(
    expect: &ErrorExpect,
    status: u16,
    code: &str,
    failures: &mut Vec<String>,
) {
    if expect.status != status {
        failures.push(format!(
            "error status {status} != expected {}",
            expect.status
        ));
    }
    match expect.error_code.as_deref() {
        Some(wanted) if wanted == code => {}
        Some(wanted) => failures.push(format!("error code {code:?} != {wanted:?}")),
        None => failures.push("decision error fixture does not name expect.error_code".to_owned()),
    }
    let surface = format!("{status} {code}");
    for forbidden in &expect.forbidden_substrings {
        if surface.contains(forbidden) {
            failures.push(format!(
                "error surface leaked forbidden substring {forbidden:?}"
            ));
        }
    }
}

fn base_headers(protocol: Protocol) -> BTreeMap<String, String> {
    let mut headers = BTreeMap::new();
    headers.insert("accept".to_owned(), "application/json".to_owned());
    headers.insert("content-type".to_owned(), "application/json".to_owned());
    match protocol {
        Protocol::SystemOne | Protocol::OpenAiDecisions | Protocol::OpenRouterDecisions => {
            headers.insert("authorization".to_owned(), format!("Bearer {PROVIDER_KEY}"));
        }
        Protocol::GeminiDecisions => {
            headers.insert("x-goog-api-key".to_owned(), PROVIDER_KEY.to_owned());
        }
    }
    headers
}

fn compare_body(expected: &Json, actual: &[u8], label: &str, failures: &mut Vec<String>) {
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
