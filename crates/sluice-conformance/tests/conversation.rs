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
fn the_imported_conversation_error_and_hint_cases_are_replayed() {
    // These are the exact cases that were deferred only for the imported
    // conversation surface. The Gemini/Ollama protocol cases are asserted
    // separately below; media cases live in the multimodal test.
    let cleared = [
        "request-cross-openai-chat-to-openai-responses-hints",
        "request-cross-openai-responses-to-anthropic-messages-hints",
        "request-cross-openai-responses-to-openai-chat-hints",
        "request-same-openai-chat-hints",
        "request-same-openai-responses-encrypted-replay",
        "response-same-openai-responses-encrypted-usage",
        "error-same-openai-responses-sse-bom",
        "error-cross-chat-to-messages-401",
        "error-cross-messages-to-chat-401",
        "error-http200-error-envelope-chat",
        "error-same-anthropic-messages-400",
        "error-same-anthropic-messages-401",
        "error-same-anthropic-messages-500",
        "error-same-openai-chat-400",
        "error-same-openai-chat-401",
        "error-same-openai-chat-422",
        "error-same-openai-chat-429",
        "error-same-openai-chat-429-retry-after",
        "error-same-openai-chat-500",
        "error-same-openai-responses-401",
        "error-same-openai-responses-429",
        "error-same-openai-responses-500",
        "error-stream-error-chat-to-messages",
        // Gemini/Ollama text, tools, cache, response and error surface.
        "request-cross-gemini-to-openai-chat-text",
        "request-cross-ollama-to-openai-chat-text",
        "request-cross-openai-chat-to-gemini-text",
        "request-cross-openai-chat-to-ollama-text",
        "request-same-gemini-text-stream",
        "request-same-gemini-text",
        "request-same-gemini-tools",
        "request-same-ollama-text-stream",
        "request-same-ollama-text",
        "request-same-ollama-tools",
        "response-cache-up-gemini-same",
        "response-cache-up-gemini-to-openai-chat",
        "response-cross-up-gemini-to-openai-chat-text-stream",
        "response-cross-up-gemini-to-openai-chat-text",
        "response-cross-up-ollama-to-openai-chat-text-stream",
        "response-cross-up-ollama-to-openai-chat-text",
        "response-cross-up-openai-chat-to-gemini-text-stream",
        "response-cross-up-openai-chat-to-gemini-text",
        "response-cross-up-openai-chat-to-ollama-text-stream",
        "response-cross-up-openai-chat-to-ollama-text",
        "response-same-gemini-text-stream",
        "response-same-gemini-text",
        "response-same-gemini-tools-stream",
        "response-same-gemini-tools",
        "response-same-ollama-text-stream",
        "response-same-ollama-text",
        "response-same-ollama-tools-stream",
        "response-same-ollama-tools",
        "error-same-gemini-401",
        "error-same-gemini-429-retry-after",
        "error-same-gemini-429",
        "error-same-gemini-500",
        "error-same-ollama-401",
        "error-same-ollama-429",
        "error-same-ollama-500",
        "error-stream-text-chat-to-gemini",
        "error-stream-text-chat-to-ollama",
        "error-stream-text-gemini-to-chat",
        "error-stream-text-ollama-to-chat",
        "request-cross-gemini-to-ollama-thinking-history",
        "request-cross-openai-chat-to-ollama-reasoning-history",
        "request-cross-openai-responses-to-ollama-reasoning-history",
        // #66 cross-protocol historical reasoning: the sealed payload is
        // dropped and the text is kept only where the target has a field.
        "request-cross-openai-responses-to-openai-chat-reasoning-history",
        "request-cross-openai-responses-to-anthropic-messages-reasoning-history",
        "request-cross-anthropic-messages-to-openai-chat-thinking-history",
        "request-same-gemini-signed-thinking-history",
        "request-same-ollama-thinking-history",
    ];
    let loaded = runner::load(&runner::corpus_root()).expect("load the conformance corpus");
    let report = runner::replay_conversations(&loaded);
    assert!(
        report.failures.is_empty(),
        "the cleared cases must replay: {}",
        report.failures.join("\n")
    );
    for id in cleared {
        assert!(
            !loaded.rust_skip.contains_key(id),
            "{id} must no longer be deferred"
        );
        assert!(
            report.executed.iter().any(|executed| executed == id),
            "{id} must be replayed"
        );
    }
}

#[test]
fn the_imported_multimodal_cases_replay_from_the_shared_corpus() {
    // Images, documents, audio, video, tool-result image relocation and Chat
    // reasoning history are owned by the imported crate for all five protocols,
    // including Gemini's inline media and video metadata.
    let cleared = [
        "request-cross-anthropic-messages-to-openai-chat-image",
        "request-cross-anthropic-messages-to-openai-responses-image",
        "request-cross-anthropic-messages-to-openai-responses-image-url",
        "request-cross-openai-chat-to-anthropic-messages-image",
        "request-cross-openai-chat-to-anthropic-messages-image-url",
        "request-cross-openai-chat-to-openai-responses-image",
        "request-cross-openai-responses-to-anthropic-messages-image",
        "request-cross-openai-responses-to-openai-chat-image",
        "request-same-openai-chat-image-inline",
        "request-same-openai-chat-image-url",
        "request-same-openai-chat-reasoning-history",
        "request-same-openai-chat-tool-image",
        "request-same-openai-responses-image-inline",
        "request-same-openai-responses-image-url",
        "request-same-openai-chat-document-pdf",
        "request-same-openai-chat-audio-wav",
        "request-same-openai-chat-audio-mp3",
        "request-same-openai-chat-document-audio",
        "request-same-openai-responses-document-pdf",
        "request-same-openai-responses-document-text",
        "request-same-openai-responses-document-docx",
        "request-same-openai-responses-document-url",
        "request-cross-openai-chat-to-openai-responses-document-pdf",
        "request-cross-openai-responses-to-openai-chat-document-pdf",
        "request-cross-openai-chat-to-anthropic-messages-document-pdf",
        "request-cross-anthropic-messages-to-openai-chat-document-pdf",
        "request-cross-openai-responses-to-anthropic-messages-document-pdf",
        "request-cross-anthropic-messages-to-openai-responses-document-pdf",
        "request-cross-openai-responses-to-anthropic-messages-document-text",
        "request-cross-anthropic-messages-to-openai-responses-document-text",
        "request-cross-openai-responses-to-anthropic-messages-document-url",
        "request-cross-anthropic-messages-to-openai-responses-document-url",
        "request-cross-anthropic-messages-to-gemini-image",
        "request-cross-gemini-to-anthropic-messages-image",
        "request-cross-gemini-to-openai-chat-image",
        "request-cross-gemini-to-openai-responses-image",
        "request-cross-openai-chat-to-gemini-image",
        "request-cross-openai-responses-to-gemini-image",
        "request-same-gemini-image-inline",
        "request-same-gemini-document-pdf",
        "request-same-gemini-audio-wav",
        "request-same-gemini-audio-mp3",
        "request-same-gemini-audio-mpeg",
        "request-same-gemini-video-mp4",
        "request-cross-openai-chat-to-gemini-document-pdf",
        "request-cross-gemini-to-openai-chat-document-pdf",
        "request-cross-openai-responses-to-gemini-document-pdf",
        "request-cross-gemini-to-openai-responses-document-pdf",
        "request-cross-anthropic-messages-to-gemini-document-pdf",
        "request-cross-gemini-to-anthropic-messages-document-pdf",
    ];
    let loaded = runner::load(&runner::corpus_root()).expect("load the conformance corpus");
    let report = runner::replay_conversations(&loaded);
    assert!(
        report.failures.is_empty(),
        "the cleared multimodal cases must replay: {}",
        report.failures.join("\n")
    );
    for id in cleared {
        assert!(
            !loaded.rust_skip.contains_key(id),
            "{id} must no longer be deferred"
        );
        assert!(
            report.executed.iter().any(|executed| executed == id),
            "{id} must be replayed"
        );
    }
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
fn stateless_responses_include_and_reasoning_replay_through_passthrough() {
    // The stateless Responses client body keeps `include` and sealed
    // reasoning; the passthrough accepts it and the response replays.
    let id = "response-same-openai-responses-encrypted-usage";
    let case = response_case(id);
    assert!(
        replay(&case).is_empty(),
        "the untouched fixture must replay: {:?}",
        replay(&case)
    );

    // A genuine state reference is still refused before any response work.
    let mut stateful = case.clone();
    let mut body: serde_json::Value =
        serde_json::from_slice(&stateful.client_body.bytes).expect("client body is JSON");
    body["previous_response_id"] = serde_json::json!("resp_previous");
    stateful.client_body.bytes = serde_json::to_vec(&body).expect("client body serializes");
    let failures = replay(&stateful);
    assert!(
        failures
            .iter()
            .any(|failure| failure.contains("client request preflight rejected")),
        "the preflight must report the state reference: {failures:?}"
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
