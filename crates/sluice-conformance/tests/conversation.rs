//! Focused regressions for the conversation replay adapter.
//!
//! These tests load real corpus fixtures and then mutate only the decoded,
//! in-memory case. The corpus files are never edited: one fixture must stay a
//! genuine pass while its altered copies must fail, which proves the assertion
//! under test reads the imported codec result instead of echoing the fixture.

use sluice_conformance::conversation;
use sluice_conformance::fixture::{Case, ResponseCase};
use sluice_conformance::runner;

fn response_case(id: &str) -> ResponseCase {
    let loaded = runner::load(&runner::corpus_root()).expect("load the conformance corpus");
    let entry = loaded
        .entries
        .iter()
        .find(|entry| entry.header.id == id)
        .unwrap_or_else(|| panic!("fixture {id} must exist"));
    match runner::decode_entry(entry).expect("decode the fixture") {
        Case::Response(case) => case,
        _ => panic!("fixture {id} must be a response"),
    }
}

fn replay(case: &ResponseCase) -> Vec<String> {
    conversation::replay(&Case::Response(case.clone()))
}

#[test]
fn success_status_comes_from_the_codec_not_the_expectation() {
    let id = "response-cross-up-openai-chat-to-openai-responses-text";
    let case = response_case(id);
    assert!(
        replay(&case).is_empty(),
        "the untouched fixture must replay: {:?}",
        replay(&case)
    );

    // A body the imported codec cannot decode must fail instead of silently
    // inheriting the fixture's expected 200.
    let mut broken_body = case.clone();
    broken_body.upstream_body = "{}".to_owned();
    let failures = replay(&broken_body);
    assert!(
        failures.iter().any(|failure| failure.contains("status")),
        "an undecodable upstream body must fail the status assertion: {failures:?}"
    );

    // A wrong expected status must fail even though the codec still succeeds,
    // so the comparison is live in both directions.
    let mut wrong_status = case.clone();
    if let sluice_conformance::fixture::ResponseExpect::Conversation { status, .. } =
        &mut wrong_status.expect
    {
        *status = 500;
    } else {
        panic!("conversation fixtures use expect.response");
    }
    let failures = replay(&wrong_status);
    assert!(
        failures
            .iter()
            .any(|failure| failure.contains("response status 200 != expected 500")),
        "a 500 expectation must fail against the real 200 outcome: {failures:?}"
    );
}

#[test]
fn unrepresentable_client_request_never_reaches_the_response() {
    // The imported crate rejects Responses `include` during request preflight,
    // so this response cannot be replayed even though its body decodes.
    let case = response_case("response-same-openai-responses-encrypted-usage");
    let failures = replay(&case);
    assert!(
        failures
            .iter()
            .any(|failure| failure.contains("client request preflight rejected")),
        "the preflight must report the unrepresentable client request: {failures:?}"
    );
}

#[test]
fn an_unterminated_tail_is_not_a_terminal_event() {
    let id = "response-same-openai-chat-text-stream";
    let case = response_case(id);
    assert!(
        replay(&case).is_empty(),
        "the untouched stream fixture must replay: {:?}",
        replay(&case)
    );

    // Drop the final blank line so the last event is an unterminated tail. Its
    // bytes are still valid SSE field lines and the old salvaging decoder would
    // dispatch them, turning the salvaged tail into a terminal. Ordered framed
    // decoding must leave it undelivered, so the terminal is genuinely absent.
    let mut truncated = case.clone();
    while truncated.upstream_body.ends_with('\n') {
        truncated.upstream_body.pop();
    }
    let failures = replay(&truncated);
    assert!(
        failures
            .iter()
            .any(|failure| failure.contains("did not reach its genuine terminal")),
        "an unterminated tail must not satisfy the terminal assertion: {failures:?}"
    );
}

#[test]
fn error_status_uses_the_imported_classification() {
    // A retained error fixture: the imported crate classifies a 429 as
    // RateLimited, so both the real status and its own code match the fixture.
    let id = "error-same-anthropic-messages-429";
    let loaded = runner::load(&runner::corpus_root()).expect("load the conformance corpus");
    let entry = loaded
        .entries
        .iter()
        .find(|entry| entry.header.id == id)
        .unwrap_or_else(|| panic!("fixture {id} must exist"));
    let case = match runner::decode_entry(entry).expect("decode the fixture") {
        Case::Error(case) => case,
        _ => panic!("fixture {id} must be an error"),
    };
    assert!(
        conversation::replay(&Case::Error(case.clone())).is_empty(),
        "the untouched fixture must replay: {:?}",
        conversation::replay(&Case::Error(case.clone()))
    );

    // Changing only the expected status must fail, proving the status is read
    // from the imported classification rather than from the expectation.
    let mut wrong_status = case;
    wrong_status.expect.status = 500;
    let failures = conversation::replay(&Case::Error(wrong_status));
    assert!(
        failures
            .iter()
            .any(|failure| failure.contains("error status 429 != expected 500")),
        "a 500 expectation must fail against the real 429 classification: {failures:?}"
    );
}
