// SPDX-License-Identifier: Apache-2.0
//! Parity tests for the native per-payload usage/model observation extraction.
//!
//! The extraction is private to a payload; these tests use only its public API.

use serde_json::value::RawValue;
use serde_json::Value;

use sluice_protocol::protocol::Protocol;
use sluice_protocol::usage::native::{
    model_observation, observe, usage_observation, usage_observation_raw, NativeModelObservation,
    NativePayload, NativeUsage, NativeUsageObservation, NativeUsageState, NATIVE_MAX_MODEL_BYTES,
};

fn json(raw: &str) -> Value {
    serde_json::from_str(raw).unwrap()
}

fn raw_json(raw: &str) -> &RawValue {
    serde_json::from_str(raw).unwrap()
}

fn usage(protocol: Protocol, raw: &str) -> NativeUsageObservation {
    usage_observation(protocol, &json(raw))
}

fn raw_usage(protocol: Protocol, raw: &str) -> NativeUsageObservation {
    usage_observation_raw(protocol, raw_json(raw))
}

fn model(protocol: Protocol, raw: &str) -> NativeModelObservation {
    model_observation(protocol, &json(raw))
}

fn counts(
    input: Option<i64>,
    cached_read: Option<i64>,
    output: Option<i64>,
    reasoning: Option<i64>,
) -> NativeUsage {
    NativeUsage {
        input,
        cached_read,
        output,
        reasoning,
    }
}

fn assert_invalid(report: NativeUsageObservation, context: &str) {
    assert_eq!(report.state, NativeUsageState::Invalid, "{context}");
    assert_eq!(report.usage, NativeUsage::default(), "{context}");
}

#[test]
fn chat_native_usage_keeps_cache_and_reasoning_scopes() {
    let complete = usage(
        Protocol::OpenAiChat,
        r#"{"usage":{"prompt_tokens":10,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":2}}}"#,
    );
    assert_eq!(complete.state, NativeUsageState::Complete);
    assert_eq!(complete.usage, counts(Some(10), Some(4), Some(3), Some(2)));

    let nested_wins = usage(
        Protocol::OpenAiChat,
        r#"{"usage":{"prompt_tokens":10,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":4},"prompt_cache_hit_tokens":7}}"#,
    );
    assert_eq!(nested_wins.usage.cached_read, Some(4));

    let flat = usage(
        Protocol::OpenAiChat,
        r#"{"usage":{"prompt_tokens":10,"completion_tokens":3,"prompt_cache_hit_tokens":7}}"#,
    );
    assert_eq!(flat.usage.cached_read, Some(7));
    assert_eq!(flat.state, NativeUsageState::Complete);

    // Native Chat ignores Anthropic-only cache fields; the replay
    // converter's different scope must not leak into native observation.
    let ignored = usage(
        Protocol::OpenAiChat,
        r#"{"usage":{"prompt_tokens":10,"completion_tokens":1,"cache_creation_input_tokens":5,"cache_read_input_tokens":6}}"#,
    );
    assert_eq!(ignored.state, NativeUsageState::Partial);
    assert_eq!(ignored.usage, counts(Some(10), None, Some(1), None));

    let absent_reasoning = usage(
        Protocol::OpenAiChat,
        r#"{"usage":{"prompt_tokens":10,"completion_tokens":1,"completion_tokens_details":{"reasoning_tokens":null}}}"#,
    );
    assert_eq!(absent_reasoning.usage.reasoning, None);
    assert!(!absent_reasoning.is_invalid());

    let null_details = usage(
        Protocol::OpenAiChat,
        r#"{"usage":{"prompt_tokens":10,"completion_tokens":1,"prompt_tokens_details":null,"completion_tokens_details":null}}"#,
    );
    assert_eq!(null_details.state, NativeUsageState::Partial);
    assert_eq!(null_details.usage.cached_read, None);

    // The native reader is stricter than the legacy Chat normalizer for the
    // reasoning count: a malformed value invalidates the whole report.
    assert_invalid(
        usage(
            Protocol::OpenAiChat,
            r#"{"usage":{"completion_tokens":1,"completion_tokens_details":{"reasoning_tokens":-1}}}"#,
        ),
        "chat negative reasoning",
    );
    assert_invalid(
        usage(
            Protocol::OpenAiChat,
            r#"{"usage":{"completion_tokens":1,"completion_tokens_details":[]}}"#,
        ),
        "chat reasoning details array",
    );
    assert_invalid(
        usage(
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens":2,"prompt_tokens_details":{"cached_tokens":3}}}"#,
        ),
        "chat cache over input",
    );
    // The flat cached counter is still parsed after the nested one, so a
    // malformed flat value invalidates even when the nested value won.
    assert_invalid(
        usage(
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":2},"prompt_cache_hit_tokens":"x"}}"#,
        ),
        "chat malformed flat cache",
    );
}

#[test]
fn chat_native_usage_accepts_the_usage_object_or_the_frame_itself() {
    let direct = usage(
        Protocol::OpenAiChat,
        r#"{"prompt_tokens":5,"completion_tokens":2}"#,
    );
    assert_eq!(direct.state, NativeUsageState::Partial);
    assert_eq!(direct.usage, counts(Some(5), None, Some(2), None));

    let flat_cached = usage(Protocol::OpenAiChat, r#"{"prompt_cache_hit_tokens":3}"#);
    assert_eq!(flat_cached.state, NativeUsageState::Partial);
    assert_eq!(flat_cached.usage.cached_read, Some(3));

    let null_with_siblings = usage(
        Protocol::OpenAiChat,
        r#"{"usage":null,"prompt_tokens":5,"completion_tokens":2}"#,
    );
    assert_eq!(
        null_with_siblings.usage,
        counts(Some(5), None, Some(2), None)
    );
    assert_eq!(
        usage(Protocol::OpenAiChat, r#"{"usage":null}"#).state,
        NativeUsageState::Missing
    );
    assert_eq!(
        usage(Protocol::OpenAiChat, r#"{"usage":{}}"#).state,
        NativeUsageState::Missing
    );

    // Details alone are not a counter channel for envelope detection.
    let details_only = usage(
        Protocol::OpenAiChat,
        r#"{"prompt_tokens_details":{"cached_tokens":4}}"#,
    );
    assert_eq!(details_only.state, NativeUsageState::Missing);

    assert_invalid(
        usage(Protocol::OpenAiChat, r#"{"usage":[]}"#),
        "chat usage array",
    );

    // A null counter does not arm the top-level fallback, so a malformed
    // details object next to it is not observed at all (the Go `hasCounters`
    // helper treats null as absent).
    let null_only = usage(
        Protocol::OpenAiChat,
        r#"{"prompt_tokens":null,"completion_tokens_details":[]}"#,
    );
    assert_eq!(null_only.state, NativeUsageState::Missing);
    let responses_null_only = usage(
        Protocol::OpenAiResponses,
        r#"{"input_tokens":null,"output_tokens_details":[]}"#,
    );
    assert_eq!(responses_null_only.state, NativeUsageState::Missing);
}

#[test]
fn native_usage_rejects_negative_fraction_string_bool_and_overflow() {
    let over_i64 = (i64::MAX as i128) + 1;
    let over_u64 = (u64::MAX as u128) + 1;
    let cases = [
        (
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens":-1}}"#.to_string(),
        ),
        (
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens":1.5}}"#.to_string(),
        ),
        (
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens":1e2}}"#.to_string(),
        ),
        (
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens":"1"}}"#.to_string(),
        ),
        (
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens":true}}"#.to_string(),
        ),
        (
            Protocol::OpenAiChat,
            format!(r#"{{"usage":{{"prompt_tokens":{over_i64}}}}}"#),
        ),
        (
            Protocol::OpenAiChat,
            format!(r#"{{"usage":{{"prompt_tokens":{over_u64}}}}}"#),
        ),
        (
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens_details":[]}}"#.to_string(),
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"usage":{"input_tokens":-1}}"#.to_string(),
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"usage":{"output_tokens_details":{"reasoning_tokens":-1}}}"#.to_string(),
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"usage":{"cache_read_input_tokens":-1}}"#.to_string(),
        ),
        (
            Protocol::Gemini,
            r#"{"usageMetadata":{"candidatesTokenCount":1.5}}"#.to_string(),
        ),
        (Protocol::Ollama, r#"{"eval_count":-1}"#.to_string()),
    ];
    for (protocol, raw) in cases {
        assert_invalid(usage(protocol, &raw), &raw);
    }

    let max = usage(
        Protocol::OpenAiChat,
        &format!(r#"{{"usage":{{"prompt_tokens":{max}}}}}"#, max = i64::MAX),
    );
    assert_eq!(max.usage.input, Some(i64::MAX));
    assert_eq!(max.state, NativeUsageState::Partial);

    // The typed Value path cannot retain the lexical token `-0`; the raw entry
    // below covers that spelling. The floating-point `-0.0` is invalid in both.
    assert_invalid(
        usage(Protocol::OpenAiChat, r#"{"usage":{"prompt_tokens":-0.0}}"#),
        "negative zero float",
    );
}

#[test]
fn native_usage_raw_accepts_minus_zero_for_every_protocol() {
    let chat = raw_usage(
        Protocol::OpenAiChat,
        r#"{"usage":{"prompt_tokens":-0,"completion_tokens":-0,"prompt_tokens_details":{"cached_tokens":-0},"completion_tokens_details":{"reasoning_tokens":-0}}}"#,
    );
    assert_eq!(chat.state, NativeUsageState::Complete);
    assert_eq!(chat.usage, counts(Some(0), Some(0), Some(0), Some(0)));

    let direct = raw_usage(
        Protocol::OpenAiChat,
        r#"{"prompt_tokens":-0,"completion_tokens":-0}"#,
    );
    assert_eq!(direct.usage, counts(Some(0), None, Some(0), None));

    let responses = raw_usage(
        Protocol::OpenAiResponses,
        r#"{"response":{"usage":{"input_tokens":-0,"output_tokens":-0,"input_tokens_details":{"cached_tokens":-0},"output_tokens_details":{"reasoning_tokens":-0}}}}"#,
    );
    assert_eq!(responses.usage, counts(Some(0), Some(0), Some(0), Some(0)));

    let anthropic = raw_usage(
        Protocol::AnthropicMessages,
        r#"{"message":{"usage":{"input_tokens":-0,"cache_creation_input_tokens":-0,"cache_read_input_tokens":-0,"output_tokens":-0}}}"#,
    );
    assert_eq!(anthropic.usage, counts(Some(0), Some(0), Some(0), None));

    let gemini = raw_usage(
        Protocol::Gemini,
        r#"{"usageMetadata":{"promptTokenCount":-0,"cachedContentTokenCount":-0,"candidatesTokenCount":-0,"thoughtsTokenCount":-0}}"#,
    );
    assert_eq!(gemini.usage, counts(Some(0), Some(0), Some(0), Some(0)));

    let ollama = raw_usage(
        Protocol::Ollama,
        r#"{"prompt_eval_count":-0,"eval_count":-0}"#,
    );
    assert_eq!(ollama.usage, counts(Some(0), None, Some(0), None));
}

#[test]
fn native_usage_raw_matches_go_integer_token_strictness() {
    let at_max = raw_usage(
        Protocol::OpenAiChat,
        &format!(r#"{{"usage":{{"prompt_tokens":{max}}}}}"#, max = i64::MAX),
    );
    assert_eq!(at_max.state, NativeUsageState::Partial);
    assert_eq!(at_max.usage.input, Some(i64::MAX));

    let over_i64 = (i64::MAX as i128) + 1;
    let u64_max = u64::MAX as i128;
    let over_u64 = (u64::MAX as i128) + 1;
    let below_i64 = (i64::MIN as i128) - 1;
    for token in [
        "-1".to_string(),
        "-0.0".to_string(),
        "1.0".to_string(),
        "1e2".to_string(),
        "-1e2".to_string(),
        "\"1\"".to_string(),
        "true".to_string(),
        over_i64.to_string(),
        u64_max.to_string(),
        over_u64.to_string(),
        below_i64.to_string(),
    ] {
        let raw = format!(r#"{{"usage":{{"prompt_tokens":{token}}}}}"#);
        assert_invalid(raw_usage(Protocol::OpenAiChat, &raw), &raw);
    }

    // A representable negative integer is still not a counter.
    let at_min = raw_usage(
        Protocol::OpenAiChat,
        &format!(r#"{{"usage":{{"prompt_tokens":{min}}}}}"#, min = i64::MIN),
    );
    assert_invalid(at_min, "i64 min");

    // An explicit null is absent, exactly as in the typed path.
    let absent = raw_usage(Protocol::OpenAiChat, r#"{"usage":{"prompt_tokens":null}}"#);
    assert_eq!(absent.state, NativeUsageState::Missing);
    assert_eq!(absent.usage.input, None);
}

#[test]
fn native_usage_raw_ignores_unrelated_numeric_tokens() {
    // None of these vendor numbers is a counter, so reading the known counters
    // must not decode or range-check them.
    let with_number = raw_usage(
        Protocol::OpenAiChat,
        r#"{"usage":{"prompt_tokens":5,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":1,"vendor_window":1e400},"total_tokens":1e400}}"#,
    );
    assert_eq!(with_number.state, NativeUsageState::Complete);
    assert_eq!(with_number.usage, counts(Some(5), Some(1), Some(2), None));

    let top_level_number = raw_usage(
        Protocol::OpenAiChat,
        r#"{"usage":{"prompt_tokens":5},"vendor":1e400}"#,
    );
    assert_eq!(top_level_number.usage.input, Some(5));

    let with_nested_array = raw_usage(
        Protocol::Gemini,
        r#"{"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2,"thoughtsTokenCount":1,"vendor":[1e400,{"n":1e400}]}}"#,
    );
    assert_eq!(
        with_nested_array.usage,
        counts(Some(4), None, Some(3), Some(1))
    );
    assert_eq!(with_nested_array.state, NativeUsageState::Partial);
}

#[test]
fn native_usage_raw_matches_the_typed_envelope_projection() {
    let cases = [
        (
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens":10,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":4}}}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens":10,"prompt_tokens_details":[]}}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"prompt_tokens":5,"completion_tokens":2}"#,
        ),
        (Protocol::OpenAiChat, r#"{"usage":null,"prompt_tokens":5}"#),
        (
            Protocol::OpenAiChat,
            r#"{"usage":{"prompt_tokens":null,"completion_tokens":1}}"#,
        ),
        (Protocol::OpenAiChat, r#"{"usage":[]}"#),
        (
            Protocol::OpenAiResponses,
            r#"{"response":{"usage":{"input_tokens":5,"output_tokens":0,"input_tokens_details":{"cached_tokens":0}}}}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"usage":{"output_tokens":1,"output_tokens_details":[]}}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"response":{"input_tokens":5,"output_tokens":2}}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"response":{},"usage":{"input_tokens":9}}"#,
        ),
        (Protocol::OpenAiResponses, r#"{"response":[]}"#),
        (
            Protocol::AnthropicMessages,
            r#"{"message":{"usage":{"input_tokens":3,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"output_tokens":2}}}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"message":{},"usage":{"input_tokens":5}}"#,
        ),
        (Protocol::AnthropicMessages, r#"{"message":[]}"#),
        (
            Protocol::Gemini,
            r#"{"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":2,"candidatesTokenCount":3,"thoughtsTokenCount":2}}"#,
        ),
        (
            Protocol::Gemini,
            r#"{"usageMetadata":{"promptTokenCount":2,"cachedContentTokenCount":3}}"#,
        ),
        (
            Protocol::Gemini,
            r#"{"usageMetadata":null,"promptTokenCount":4,"candidatesTokenCount":2,"thoughtsTokenCount":1}"#,
        ),
        (
            Protocol::Ollama,
            r#"{"prompt_eval_count":5,"eval_count":4}"#,
        ),
        (Protocol::OpenAiChat, r#"[]"#),
    ];
    for (protocol, raw) in cases {
        assert_eq!(
            raw_usage(protocol, raw),
            usage(protocol, raw),
            "{protocol:?} {raw}"
        );
    }
}

#[test]
fn responses_native_usage_uses_the_response_envelope_or_top_level() {
    let nested = usage(
        Protocol::OpenAiResponses,
        r#"{"type":"response.completed","response":{"usage":{"input_tokens":5,"output_tokens":0,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}}"#,
    );
    assert_eq!(nested.state, NativeUsageState::Complete);
    assert_eq!(nested.usage, counts(Some(5), Some(0), Some(0), Some(0)));

    let direct = usage(
        Protocol::OpenAiResponses,
        r#"{"response":{"input_tokens":5,"output_tokens":2}}"#,
    );
    assert_eq!(direct.state, NativeUsageState::Partial);
    assert_eq!(direct.usage, counts(Some(5), None, Some(2), None));

    let top = usage(
        Protocol::OpenAiResponses,
        r#"{"usage":{"input_tokens":5,"output_tokens":2,"input_tokens_details":{"cached_tokens":1}}}"#,
    );
    assert_eq!(top.state, NativeUsageState::Complete);
    assert_eq!(top.usage, counts(Some(5), Some(1), Some(2), None));

    let top_direct = usage(Protocol::OpenAiResponses, r#"{"input_tokens":4}"#);
    assert_eq!(top_direct.state, NativeUsageState::Partial);
    assert_eq!(top_direct.usage.input, Some(4));

    // A present response envelope owns the usage channel; a top-level
    // usage object is not consulted when that envelope has no report.
    let shadowed = usage(
        Protocol::OpenAiResponses,
        r#"{"response":{},"usage":{"input_tokens":9}}"#,
    );
    assert_eq!(shadowed.state, NativeUsageState::Missing);
    assert_eq!(shadowed.usage, NativeUsage::default());

    let null_response = usage(
        Protocol::OpenAiResponses,
        r#"{"response":null,"usage":{"input_tokens":9}}"#,
    );
    assert_eq!(null_response.state, NativeUsageState::Partial);
    assert_eq!(null_response.usage.input, Some(9));

    let null_nested_usage = usage(
        Protocol::OpenAiResponses,
        r#"{"response":{"usage":null,"input_tokens":4}}"#,
    );
    assert_eq!(null_nested_usage.usage.input, Some(4));

    assert_invalid(
        usage(Protocol::OpenAiResponses, r#"{"response":[]}"#),
        "response array",
    );
    assert_invalid(
        usage(Protocol::OpenAiResponses, r#"{"response":{"usage":[]}}"#),
        "nested usage array",
    );
}

#[test]
fn responses_native_usage_invalidates_cache_bounds_and_bad_reasoning() {
    assert_invalid(
        usage(
            Protocol::OpenAiResponses,
            r#"{"usage":{"input_tokens":2,"input_tokens_details":{"cached_tokens":3}}}"#,
        ),
        "responses cache over input",
    );
    assert_invalid(
        usage(
            Protocol::OpenAiResponses,
            r#"{"usage":{"output_tokens":1,"output_tokens_details":[]}}"#,
        ),
        "responses details array",
    );
    assert_invalid(
        usage(
            Protocol::OpenAiResponses,
            r#"{"usage":{"output_tokens":1,"output_tokens_details":{"reasoning_tokens":-1}}}"#,
        ),
        "responses negative reasoning",
    );
}

#[test]
fn anthropic_native_usage_sums_split_input_only_when_all_three_are_known() {
    let split = usage(
        Protocol::AnthropicMessages,
        r#"{"message":{"usage":{"input_tokens":3,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"output_tokens":2}}}"#,
    );
    assert_eq!(split.state, NativeUsageState::Complete);
    assert_eq!(split.usage, counts(Some(15), Some(7), Some(2), None));

    let missing_write = usage(
        Protocol::AnthropicMessages,
        r#"{"usage":{"input_tokens":3,"cache_read_input_tokens":7,"output_tokens":2}}"#,
    );
    assert_eq!(missing_write.state, NativeUsageState::Partial);
    assert_eq!(missing_write.usage, counts(None, Some(7), Some(2), None));

    let nested_shadows_top = usage(
        Protocol::AnthropicMessages,
        r#"{"message":{"usage":{"input_tokens":3,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":2}},"usage":{"input_tokens":99}}"#,
    );
    assert_eq!(
        nested_shadows_top.usage,
        counts(Some(3), Some(0), Some(2), None)
    );

    let empty_message_shadows = usage(
        Protocol::AnthropicMessages,
        r#"{"message":{},"usage":{"input_tokens":5}}"#,
    );
    assert_eq!(empty_message_shadows.state, NativeUsageState::Missing);

    let top_direct = usage(
        Protocol::AnthropicMessages,
        r#"{"input_tokens":1,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":4}"#,
    );
    assert_eq!(top_direct.usage, counts(Some(6), Some(3), Some(4), None));

    let null_message = usage(
        Protocol::AnthropicMessages,
        r#"{"message":null,"usage":{"input_tokens":5}}"#,
    );
    assert_eq!(null_message.state, NativeUsageState::Missing);

    assert_invalid(
        usage(Protocol::AnthropicMessages, r#"{"message":[]}"#),
        "message array",
    );
}

#[test]
fn anthropic_native_usage_rejects_split_overflow() {
    let raw = format!(
        r#"{{"usage":{{"input_tokens":1,"cache_creation_input_tokens":{max},"cache_read_input_tokens":1,"output_tokens":1}}}}"#,
        max = i64::MAX
    );
    assert_invalid(usage(Protocol::AnthropicMessages, &raw), "split overflow");
}

#[test]
fn gemini_native_usage_requires_candidates_and_thoughts_for_output() {
    let both = usage(
        Protocol::Gemini,
        r#"{"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":2,"candidatesTokenCount":3,"thoughtsTokenCount":2}}"#,
    );
    assert_eq!(both.state, NativeUsageState::Complete);
    assert_eq!(both.usage, counts(Some(10), Some(2), Some(5), Some(2)));

    let missing_thoughts = usage(
        Protocol::Gemini,
        r#"{"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":2,"candidatesTokenCount":3}}"#,
    );
    assert_eq!(missing_thoughts.state, NativeUsageState::Partial);
    assert_eq!(
        missing_thoughts.usage,
        counts(Some(10), Some(2), None, None)
    );

    let candidates_only = usage(
        Protocol::Gemini,
        r#"{"usageMetadata":{"candidatesTokenCount":3}}"#,
    );
    assert_eq!(candidates_only.state, NativeUsageState::Missing);
    assert_eq!(candidates_only.usage, NativeUsage::default());

    let thoughts_zero = usage(
        Protocol::Gemini,
        r#"{"usageMetadata":{"thoughtsTokenCount":0}}"#,
    );
    assert_eq!(thoughts_zero.state, NativeUsageState::Missing);
    assert_eq!(thoughts_zero.usage, counts(None, None, None, Some(0)));

    let null_metadata = usage(
        Protocol::Gemini,
        r#"{"usageMetadata":null,"promptTokenCount":4,"candidatesTokenCount":2,"thoughtsTokenCount":1}"#,
    );
    assert_eq!(null_metadata.usage, counts(Some(4), None, Some(3), Some(1)));
    assert_eq!(null_metadata.state, NativeUsageState::Partial);

    assert_invalid(
        usage(
            Protocol::Gemini,
            r#"{"usageMetadata":{"promptTokenCount":2,"cachedContentTokenCount":3}}"#,
        ),
        "gemini cache over input",
    );

    let over = format!(
        r#"{{"usageMetadata":{{"candidatesTokenCount":{max},"thoughtsTokenCount":1}}}}"#,
        max = i64::MAX
    );
    assert_invalid(usage(Protocol::Gemini, &over), "gemini output overflow");
}

#[test]
fn ollama_native_usage_is_top_level_only() {
    let done = usage(
        Protocol::Ollama,
        r#"{"model":"m","done":true,"prompt_eval_count":5,"eval_count":4}"#,
    );
    assert_eq!(done.state, NativeUsageState::Partial);
    assert_eq!(done.usage, counts(Some(5), None, Some(4), None));

    let wrapped = usage(
        Protocol::Ollama,
        r#"{"usage":{"prompt_eval_count":5,"eval_count":4}}"#,
    );
    assert_eq!(wrapped.state, NativeUsageState::Missing);

    let one = usage(Protocol::Ollama, r#"{"prompt_eval_count":5}"#);
    assert_eq!(one.state, NativeUsageState::Partial);
    assert_eq!(one.usage, counts(Some(5), None, None, None));

    let nulls = usage(
        Protocol::Ollama,
        r#"{"prompt_eval_count":null,"eval_count":null}"#,
    );
    assert_eq!(nulls.state, NativeUsageState::Missing);

    assert_invalid(
        usage(Protocol::Ollama, r#"{"eval_count":4.5}"#),
        "ollama fraction",
    );
}

#[test]
fn native_usage_missing_and_null_are_not_zero() {
    for protocol in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Protocol::Gemini,
        Protocol::Ollama,
    ] {
        let report = usage_observation(protocol, &Value::Null);
        assert_eq!(report.state, NativeUsageState::Missing, "{protocol:?}");
        assert_eq!(report.usage, NativeUsage::default(), "{protocol:?}");

        let report = usage_observation(protocol, &json("[]"));
        assert_eq!(report.state, NativeUsageState::Missing, "{protocol:?}");
        assert_eq!(report.usage, NativeUsage::default(), "{protocol:?}");
    }

    let zero = usage(
        Protocol::OpenAiChat,
        r#"{"usage":{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}}"#,
    );
    assert_eq!(zero.state, NativeUsageState::Complete);
    assert_eq!(zero.usage, counts(Some(0), Some(0), Some(0), None));
}

#[test]
fn model_observation_follows_each_protocol_declaration_channel() {
    assert_eq!(
        model(Protocol::OpenAiChat, r#"{"model":"m"}"#)
            .model
            .as_deref(),
        Some("m")
    );
    assert_eq!(
        model(Protocol::Ollama, r#"{"model":"m"}"#).model.as_deref(),
        Some("m")
    );
    assert_eq!(
        model(Protocol::Gemini, r#"{"modelVersion":"m"}"#)
            .model
            .as_deref(),
        Some("m")
    );

    let anthropic_nested = model(
        Protocol::AnthropicMessages,
        r#"{"type":"message_start","model":"outer","message":{"model":"m"}}"#,
    );
    assert_eq!(anthropic_nested.model.as_deref(), Some("m"));
    let anthropic_top = model(
        Protocol::AnthropicMessages,
        r#"{"type":"message","model":"m"}"#,
    );
    assert_eq!(anthropic_top.model.as_deref(), Some("m"));

    let responses_nested = model(
        Protocol::OpenAiResponses,
        r#"{"type":"response.created","model":"outer","response":{"model":"m"}}"#,
    );
    assert_eq!(responses_nested.model.as_deref(), Some("m"));
    let responses_top = model(
        Protocol::OpenAiResponses,
        r#"{"status":"completed","model":"m"}"#,
    );
    assert_eq!(responses_top.model.as_deref(), Some("m"));
}

#[test]
fn model_nested_object_owns_the_channel_without_falling_through() {
    let anthropic = model(
        Protocol::AnthropicMessages,
        r#"{"message":{},"model":"outer"}"#,
    );
    assert_eq!(anthropic, NativeModelObservation::default());
    let responses = model(
        Protocol::OpenAiResponses,
        r#"{"response":{},"model":"outer"}"#,
    );
    assert_eq!(responses, NativeModelObservation::default());

    let anthropic_wrong_type = model(Protocol::AnthropicMessages, r#"{"message":[],"model":"m"}"#);
    assert_eq!(anthropic_wrong_type.model.as_deref(), Some("m"));
    let responses_wrong_type = model(Protocol::OpenAiResponses, r#"{"response":[],"model":"m"}"#);
    assert_eq!(responses_wrong_type.model.as_deref(), Some("m"));
    let anthropic_null = model(
        Protocol::AnthropicMessages,
        r#"{"message":null,"model":"m"}"#,
    );
    assert_eq!(anthropic_null.model.as_deref(), Some("m"));
    let responses_null = model(
        Protocol::OpenAiResponses,
        r#"{"response":null,"model":"m"}"#,
    );
    assert_eq!(responses_null.model.as_deref(), Some("m"));
}

#[test]
fn model_observation_is_per_payload_and_does_not_accumulate() {
    let first = model(Protocol::OpenAiResponses, r#"{"model":"model-a"}"#);
    let second = model(Protocol::OpenAiResponses, r#"{"model":"model-b"}"#);
    assert_eq!(first.model.as_deref(), Some("model-a"));
    assert_eq!(second.model.as_deref(), Some("model-b"));
    assert!(!first.invalid);
    assert!(!second.invalid);
}

#[test]
fn model_error_envelopes_are_not_declarations() {
    for (protocol, raw) in [
        (
            Protocol::OpenAiChat,
            r#"{"error":{"message":"x"},"model":"m"}"#,
        ),
        (Protocol::Ollama, r#"{"error":"x","model":"m"}"#),
        (Protocol::Gemini, r#"{"error":"x","modelVersion":"m"}"#),
        (Protocol::OpenAiChat, r#"{"error":false,"model":"m"}"#),
    ] {
        assert_eq!(
            model(protocol, raw),
            NativeModelObservation::default(),
            "{raw}"
        );
    }
    assert_eq!(
        model(Protocol::OpenAiChat, r#"{"error":null,"model":"m"}"#)
            .model
            .as_deref(),
        Some("m")
    );

    assert_eq!(
        model(
            Protocol::AnthropicMessages,
            r#"{"type":"error","model":"m","error":{"type":"api_error"}}"#,
        ),
        NativeModelObservation::default()
    );
    assert_eq!(
        model(Protocol::OpenAiResponses, r#"{"type":"error","model":"m"}"#),
        NativeModelObservation::default()
    );
    assert_eq!(
        model(
            Protocol::OpenAiResponses,
            r#"{"type":"response.failed","response":{"model":"m"}}"#,
        ),
        NativeModelObservation::default()
    );
    assert_eq!(
        model(
            Protocol::OpenAiResponses,
            r#"{"status":"failed","model":"m"}"#,
        ),
        NativeModelObservation::default()
    );

    // Only the top-level type/status gate is the oracle; a failed nested
    // response inside a completed event still reports its model.
    let nested_failed = model(
        Protocol::OpenAiResponses,
        r#"{"type":"response.completed","response":{"status":"failed","model":"m"}}"#,
    );
    assert_eq!(nested_failed.model.as_deref(), Some("m"));
    let non_string = model(
        Protocol::OpenAiResponses,
        r#"{"type":1,"status":2,"model":"m"}"#,
    );
    assert_eq!(non_string.model.as_deref(), Some("m"));
}

#[test]
fn model_invalid_declarations_are_explicit_and_missing_is_not_invalid() {
    for (protocol, raw) in [
        (Protocol::OpenAiChat, r#"{"model":123}"#),
        (Protocol::OpenAiChat, r#"{"model":[]}"#),
        (Protocol::OpenAiChat, r#"{"model":{}}"#),
        (Protocol::OpenAiChat, r#"{"model":true}"#),
        (Protocol::OpenAiChat, r#"{"model":"   "}"#),
        (Protocol::OpenAiChat, r#"{"model":" m"}"#),
        (Protocol::OpenAiChat, r#"{"model":"m "}"#),
        (Protocol::OpenAiChat, r#"{"model":"bad\nname"}"#),
        (Protocol::Gemini, r#"{"modelVersion":"模型"}"#),
    ] {
        let observation = model(protocol, raw);
        assert!(observation.invalid, "{raw}");
        assert_eq!(observation.model, None, "{raw}");
    }

    for raw in [r#"{"model":null}"#, r#"{"model":""}"#, r#"{"id":"x"}"#] {
        assert_eq!(
            model(Protocol::OpenAiChat, raw),
            NativeModelObservation::default(),
            "{raw}"
        );
    }

    let at_limit = "x".repeat(NATIVE_MAX_MODEL_BYTES);
    let raw = format!(r#"{{"model":"{at_limit}"}}"#);
    let observation = model(Protocol::OpenAiChat, &raw);
    assert_eq!(observation.model.as_deref(), Some(at_limit.as_str()));
    assert!(!observation.invalid);

    let over = "x".repeat(NATIVE_MAX_MODEL_BYTES + 1);
    let raw = format!(r#"{{"model":"{over}"}}"#);
    let observation = model(Protocol::OpenAiChat, &raw);
    assert!(observation.invalid);
    assert_eq!(observation.model, None);

    let spaced = model(Protocol::OpenAiChat, r#"{"model":"m 1"}"#);
    assert_eq!(spaced.model.as_deref(), Some("m 1"));
    assert!(!spaced.invalid);
}

#[test]
fn chat_done_carries_no_usage_and_no_model_observation() {
    let done = observe(Protocol::OpenAiChat, NativePayload::ChatDone);
    assert_eq!(done.usage, None);
    assert_eq!(done.model, NativeModelObservation::default());

    let body = json(r#"{"model":"m","usage":{"prompt_tokens":1}}"#);
    let frame = observe(Protocol::OpenAiChat, NativePayload::Json(&body));
    assert_eq!(frame.model.model.as_deref(), Some("m"));
    assert_eq!(frame.usage.unwrap().usage.input, Some(1));
}

#[test]
fn caller_rejected_raw_payload_reports_invalid_usage_only() {
    let facts = observe(Protocol::OpenAiChat, NativePayload::Invalid);
    assert_eq!(facts.usage, Some(NativeUsageObservation::invalid()));
    assert_eq!(facts.model, NativeModelObservation::default());
}

#[test]
fn usage_invalidity_does_not_affect_model_observation() {
    let body = json(r#"{"model":"m","usage":{"prompt_tokens":-1}}"#);
    let facts = observe(Protocol::OpenAiChat, NativePayload::Json(&body));
    assert_eq!(facts.usage.unwrap().state, NativeUsageState::Invalid);
    assert_eq!(facts.model.model.as_deref(), Some("m"));
    assert!(!facts.model.invalid);
}

#[test]
fn usage_state_and_model_tags_are_fixed() {
    assert_eq!(NativeUsageState::Missing.tag(), 0);
    assert_eq!(NativeUsageState::Partial.tag(), 1);
    assert_eq!(NativeUsageState::Complete.tag(), 2);
    assert_eq!(NativeUsageState::Invalid.tag(), 3);

    assert_eq!(NativeModelObservation::default().tag(), 0);
    assert_eq!(
        NativeModelObservation {
            model: Some("m".to_string()),
            invalid: false,
        }
        .tag(),
        1
    );
    assert_eq!(
        NativeModelObservation {
            model: None,
            invalid: true,
        }
        .tag(),
        2
    );
}
