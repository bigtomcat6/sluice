// Dedicated integration test binary: the debug-only parse counter is global, so
// this assertion must not share a process with other tests that parse bodies.

use sluice_protocol::cross_request::{convert_request, RequestOptions, RequestReasoning};
use sluice_protocol::snapshot::{parse_count, reset_parse_count, RequestSnapshot};
use sluice_protocol::Protocol;

#[test]
fn conversion_parses_the_inbound_body_exactly_once() {
    let body = br#"{"model":"a","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}"#;
    let options = RequestOptions {
        model: "wire",
        stream: false,
        body_stream: false,
        default_max_tokens: None,
        max_tokens_override: None,
        intent: Some(RequestReasoning::Effort("high".to_owned())),
        allow_max_effort: false,
        strict: true,
        chat_reasoning_field: "",
        output_limit: None,
        hard_cap: 1 << 20,
        carry: &[],
    };
    reset_parse_count();
    let (snapshot, _, parsed_stream) =
        RequestSnapshot::parse_selected(body, Protocol::OpenAiChat, 1 << 20).expect("parse");
    let options = RequestOptions {
        body_stream: parsed_stream,
        ..options
    };
    let converted = convert_request(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        &snapshot,
        &options,
    )
    .expect("converts");
    assert!(!converted.body.is_empty());
    assert_eq!(
        parse_count(),
        1,
        "the body is parsed once before conversion and never again"
    );
}
