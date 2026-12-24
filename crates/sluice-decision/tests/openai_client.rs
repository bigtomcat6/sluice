//! An OpenAI Decisions client served by the three other wires.
//!
//! Every reply below has the shape the vendor really sends. A request that was
//! accepted and paid for must not fail on the way back because the reply lacks
//! an OpenAI counter or carries metadata OpenAI has no slot for.

use sluice_decision::{
    translate_request, translate_response, Capabilities, ErrorCode, Protocol, TargetRoute,
};

const CLIENT: Protocol = Protocol::OpenAiDecisions;

const MIXED: &str = r#"{"model":"build","input":"The page is blank after I click Pay.","questions":[{"type":"score","name":"urgency","instructions":"How urgent?","levels":[{"label":"later"},{"label":"now"}]},{"type":"predicate","name":"is_bug","instructions":"Is it a bug?"},{"type":"choice","name":"team","instructions":"Which team?","choices":[{"value":"payments","description":"Checkout"},{"value":"frontend"}]}]}"#;

const PREDICATE: &str = r#"{"model":"build","input":"text","questions":[{"type":"predicate","name":"is_bug","instructions":"Is it a bug?"}]}"#;

const MIXED_ANSWERS: &str = r#""answers":[{"type":"score","name":"urgency","score":0.9,"confidence":0.8,"probabilities":[{"value":0,"label":"later","probability":0.1},{"value":1,"label":"now","probability":0.9}]},{"type":"predicate","name":"is_bug","probability":0.96},{"type":"choice","name":"team","choice":"payments","confidence":0.75,"probabilities":[{"value":"frontend","probability":0.16},{"value":"payments","probability":0.84}]}]"#;

fn usage(input: u64, cached: u64, output: u64, total: u64) -> String {
    format!(
        r#""usage":{{"input_tokens":{input},"input_tokens_details":{{"cached_tokens":{cached},"cache_write_tokens":0}},"output_tokens":{output},"output_tokens_details":{{"reasoning_tokens":0}},"total_tokens":{total}}}"#
    )
}

/// Send `client_body` to `upstream` and translate `reply` back.
fn reply(upstream: Protocol, client_body: &str, reply: &str) -> Result<String, ErrorCode> {
    let target = TargetRoute::new(upstream, "wire-model");
    translate_request(CLIENT, client_body.as_bytes(), &target)
        .unwrap_or_else(|err| panic!("{upstream:?} request: {err:?}"));
    translate_response(
        upstream,
        reply.as_bytes(),
        CLIENT,
        client_body.as_bytes(),
        &target,
    )
    .map(|out| String::from_utf8(out.body).unwrap())
    .map_err(|err| {
        assert_eq!(err.status, 502);
        err.code
    })
}

#[test]
fn every_other_wire_accepts_an_openai_request() {
    let map = r#""questions":{"is_bug":{"type":"noul","instructions":"Is it a bug?"}}}"#;
    for (upstream, field) in [
        (Protocol::SystemOne, "state"),
        (Protocol::OpenRouterDecisions, "state"),
        (Protocol::GeminiDecisions, "input"),
    ] {
        let target = TargetRoute::new(upstream, "wire-model");
        let sent = translate_request(CLIENT, PREDICATE.as_bytes(), &target).unwrap();
        assert_eq!(
            String::from_utf8(sent.body).unwrap(),
            format!(r#"{{"model":"wire-model","{field}":"text",{map}"#)
        );
    }
}

#[test]
fn system_one_mixed_reply_reaches_the_client() {
    let body = r#"{"model":"jev-1.14.0","answers":{"is_bug":{"type":"noul","noul":0.96},"team":{"type":"choice","choice":"payments","confidence":0.75,"probabilities":{"frontend":0.16,"payments":0.84}},"urgency":{"type":"score","score":0.9,"confidence":0.8,"legend":{"0":"later","1":"now"},"probabilities":{"0":0.1,"1":0.9}}},"usage":{"input_tokens":476,"output_tokens":70}}"#;
    assert_eq!(
        reply(Protocol::SystemOne, MIXED, body).unwrap(),
        format!(
            r#"{{"model":"jev-1.14.0",{MIXED_ANSWERS},{}}}"#,
            usage(476, 0, 70, 546)
        )
    );
}

#[test]
fn openrouter_reply_with_its_own_metadata_reaches_the_client() {
    // `legend` is optional on this wire, and `id`, `provider`, `annotations`
    // and `cost` accompany ordinary replies.
    let body = r#"{"id":"gen-dec-1","provider":"TypeSafe","model":"typesafe/jev-1.14","annotations":[],"answers":{"is_bug":{"type":"noul","noul":0.96,"confidence":0.9},"team":{"type":"choice","choice":"payments","confidence":0.75,"probabilities":{"frontend":0.16,"payments":0.84}},"urgency":{"type":"score","score":0.9,"confidence":0.8,"probabilities":{"0":0.1,"1":0.9}}},"usage":{"input_tokens":476,"output_tokens":70,"input_tokens_details":{"cached_tokens":400},"cost":0.00002,"is_byok":false}}"#;
    let out = reply(Protocol::OpenRouterDecisions, MIXED, body).unwrap();
    assert_eq!(
        out,
        format!(
            r#"{{"model":"typesafe/jev-1.14",{MIXED_ANSWERS},{}}}"#,
            usage(476, 400, 70, 546)
        )
    );
}

#[test]
fn gemini_reply_without_a_model_reaches_the_client() {
    let body = r#"{"answers":{"is_bug":{"type":"noul","noul":0.99,"confidence":0.99}},"usage":{"total_input_tokens":100,"input_tokens_by_modality":[{"modality":"text","tokens":100}],"total_output_tokens":0,"total_tokens":107}}"#;
    // The reported total wins over the sum: it can include unlisted tokens.
    assert_eq!(
        reply(Protocol::GeminiDecisions, PREDICATE, body).unwrap(),
        format!(
            r#"{{"model":"wire-model","answers":[{{"type":"predicate","name":"is_bug","probability":0.99}}],{}}}"#,
            usage(100, 0, 0, 107)
        )
    );
}

#[test]
fn measured_usage_is_reported_as_measured() {
    // The zeros shown to the client must not look like upstream measurements to
    // the caller that settles the request.
    let target = TargetRoute::new(Protocol::SystemOne, "wire-model");
    let out = translate_response(
        Protocol::SystemOne,
        br#"{"model":"m","answers":{"is_bug":{"type":"noul","noul":0.5}},"usage":{"input_tokens":3,"output_tokens":4}}"#,
        CLIENT,
        PREDICATE.as_bytes(),
        &target,
    )
    .unwrap();
    let usage = out.usage.unwrap();
    assert_eq!(
        (usage.input_tokens, usage.output_tokens),
        (Some(3), Some(4))
    );
    assert_eq!(
        (
            usage.total_tokens,
            usage.cached_tokens,
            usage.cache_write_tokens,
            usage.reasoning_tokens
        ),
        (None, None, None, None)
    );
}

#[test]
fn a_reply_without_input_or_output_tokens_still_fails() {
    for usage in [
        "",
        r#","usage":{}"#,
        r#","usage":{"input_tokens":3}"#,
        r#","usage":{"output_tokens":3}"#,
        r#","usage":{"input_tokens":18446744073709551615,"output_tokens":1}"#,
    ] {
        let body = format!(
            r#"{{"model":"m","answers":{{"is_bug":{{"type":"noul","noul":0.5}}}}{usage}}}"#
        );
        assert_eq!(
            reply(Protocol::SystemOne, PREDICATE, &body),
            Err(ErrorCode::UpstreamFailed),
            "{usage}"
        );
    }
}

#[test]
fn a_missing_distribution_is_never_invented() {
    let client = r#"{"model":"build","input":"text","questions":[{"type":"choice","name":"team","instructions":"Which?","choices":[{"value":"a"},{"value":"b"}]}]}"#;
    let body = r#"{"model":"m","answers":{"team":{"type":"choice","choice":"a"}},"usage":{"input_tokens":3,"output_tokens":4}}"#;
    assert_eq!(
        reply(Protocol::OpenRouterDecisions, client, body),
        Err(ErrorCode::UpstreamFailed)
    );
}

#[test]
fn features_the_target_lacks_are_still_refused_before_sending() {
    for (field, body) in [
        (
            "level description",
            r#"{"model":"b","input":"t","questions":[{"type":"score","name":"s","instructions":"?","levels":[{"label":"a","description":"x"},{"label":"b"}]}]}"#,
        ),
        (
            "boolean choice",
            r#"{"model":"b","input":"t","questions":[{"type":"choice","name":"s","instructions":"?","choices":[{"value":true},{"value":false}]}]}"#,
        ),
        (
            "image",
            r#"{"model":"b","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="}]}],"questions":[{"type":"predicate","name":"s","instructions":"?"}]}"#,
        ),
    ] {
        for upstream in [
            Protocol::SystemOne,
            Protocol::GeminiDecisions,
            Protocol::OpenRouterDecisions,
        ] {
            let target =
                TargetRoute::new(upstream, "wire-model").with_capabilities(Capabilities::TEXT);
            let err = translate_request(CLIENT, body.as_bytes(), &target).unwrap_err();
            assert_eq!(err.status, 400, "{upstream:?} {field}");
        }
    }
}
