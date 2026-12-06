// SPDX-License-Identifier: Apache-2.0
//! The request body is parsed exactly once for the two path/NDJSON protocols.
//!
//! This lives in its own integration-test binary so the debug-only counter is
//! not disturbed by other tests running in parallel.

use sluice_protocol::cross_request::{decode_request, encode_request};
use sluice_protocol::snapshot::{parse_count, reset_parse_count, BodyOverrides, RequestSnapshot};
use sluice_protocol::Protocol;

#[test]
fn gemini_and_ollama_requests_parse_once() {
    reset_parse_count();
    let gemini = br#"{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":16}}"#;
    let (snapshot, _, _) = RequestSnapshot::parse(gemini, Protocol::Gemini).expect("parses");
    let ir = decode_request(Protocol::Gemini, &snapshot, false).expect("decodes");
    encode_request(
        Protocol::OpenAiChat,
        &ir,
        "wire-large",
        &BodyOverrides::default(),
    )
    .expect("encodes");
    assert_eq!(parse_count(), 1);

    // Gemini inline media, including video metadata, is decoded from the same
    // single snapshot. No second complete parse and no media sidecar exists.
    let gemini_media = br#"{"contents":[{"role":"user","parts":[{"text":"describe"},{"inlineData":{"mimeType":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}},{"inlineData":{"mimeType":"video/mp4","data":"AAAAIGZ0eXBpc29t"},"videoMetadata":{"startOffset":"1s","endOffset":"2.5s","fps":1.5}}]}],"generationConfig":{"maxOutputTokens":16}}"#;
    let (snapshot, _, _) = RequestSnapshot::parse(gemini_media, Protocol::Gemini).expect("parses");
    let ir = decode_request(Protocol::Gemini, &snapshot, false).expect("media decodes");
    encode_request(
        Protocol::Gemini,
        &ir,
        "wire-large",
        &BodyOverrides::default(),
    )
    .expect("encodes");
    assert_eq!(parse_count(), 2);

    let ollama = br#"{"model":"alias","messages":[{"role":"user","content":"hi"}],"options":{"num_predict":16}}"#;
    let (snapshot, _, stream) = RequestSnapshot::parse(ollama, Protocol::Ollama).expect("parses");
    assert!(
        stream,
        "Ollama defaults to streaming when the field is absent"
    );
    let ir = decode_request(Protocol::Ollama, &snapshot, stream).expect("decodes");
    encode_request(
        Protocol::Gemini,
        &ir,
        "wire-large",
        &BodyOverrides::default(),
    )
    .expect("encodes");
    assert_eq!(parse_count(), 3);
}
