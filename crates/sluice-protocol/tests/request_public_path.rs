// SPDX-License-Identifier: Apache-2.0
//! Public request writer: functional, caller-buffer, and N-S3 performance
//! acceptance tests. Synthetic inputs only.

mod support;

use std::hint::black_box;

use sluice_protocol::cross_request::{
    convert_request, decode_request, encode_public_request, encode_request_value,
    inspect_public_request, prepare_public_request, BorrowedRequestPart, PublicRequestOptions,
    RequestConversionError, RequestOptions, RequestReasoning, RequestView,
};
use sluice_protocol::snapshot::{BodyOverrides, RequestSnapshot, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::Protocol;
use support::alloc::{measure, CountingAlloc};
use support::cpu::thread_cpu_ns;
use support::fixture;

#[global_allocator]
static ALLOC: CountingAlloc = CountingAlloc;

const MODEL: &str = "wire-large";

#[test]
fn original_image_admission_is_kept_for_strict_targets() {
    let overrides = BodyOverrides::new();
    let options = options(MODEL, false, &overrides);
    let legacy = reference_options(MODEL, false, None);
    for (mime, data) in [
        ("image/gif", "R0lGODlhAQABAAAAACw="),
        ("image/jpg", "/9j/"),
        ("image/jpeg", "iVBORw0KGgo="),
    ] {
        let url = format!("data:{mime};base64,{data}");
        for (source, body) in [
            (
                Protocol::OpenAiChat,
                serde_json::json!({"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":url}}]}]}),
            ),
            (
                Protocol::OpenAiResponses,
                serde_json::json!({"model":"m","input":[{"role":"user","content":[{"type":"input_image","image_url":url}]}]}),
            ),
            (
                Protocol::AnthropicMessages,
                serde_json::json!({"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":mime,"data":data}}]}]}),
            ),
        ] {
            let body = serde_json::to_vec(&body).unwrap();
            let (snapshot, _, _) =
                RequestSnapshot::parse_selected(&body, source, options.hard_cap).unwrap();
            let view = RequestView::build(source, &snapshot).unwrap();
            for target in [
                Protocol::OpenAiResponses,
                Protocol::Gemini,
                Protocol::Ollama,
            ] {
                if target == Protocol::OpenAiResponses && source != target {
                    continue;
                }
                let mut out = b"prefix".to_vec();
                let error = encode_public_request(source, target, &snapshot, &options, &mut out)
                    .expect_err("strict target accepted an originally invalid image");
                assert_eq!(out, b"prefix");
                assert!(prepare_public_request(source, target, &snapshot, &options).is_err());
                assert!(view.prepare(target, &options).is_err());
                assert_eq!(
                    convert_request(source, target, &snapshot, &legacy)
                        .unwrap_err()
                        .error,
                    error.error
                );
            }
        }
    }
}

fn options<'a>(
    model: &'a str,
    stream: bool,
    overrides: &'a BodyOverrides,
) -> PublicRequestOptions<'a> {
    PublicRequestOptions {
        model,
        stream,
        body_stream: stream,
        default_max_tokens: Some(4096),
        max_tokens_override: None,
        intent: None,
        allow_max_effort: false,
        strict: true,
        chat_reasoning_field: "",
        output_limit: None,
        overrides,
        removed: &[],
        carry: &[],
        hard_cap: SELECTED_REQUEST_MAX_BYTES,
    }
}

fn public_convert(
    source: Protocol,
    target: Protocol,
    body: &[u8],
    options: &PublicRequestOptions<'_>,
) -> Result<(Vec<u8>, bool), RequestConversionError> {
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES)
            .map_err(|_| RequestConversionError::InvalidBody)?;
    let mut out = Vec::new();
    let outcome = encode_public_request(source, target, &snapshot, options, &mut out)
        .map_err(|failure| failure.error)?;
    Ok((out, outcome.direct))
}

#[allow(clippy::too_many_arguments)]
fn reference_value(
    source: Protocol,
    target: Protocol,
    body: &[u8],
    model: &str,
    stream: bool,
    max_tokens_override: Option<i64>,
    intent: Option<RequestReasoning>,
    overrides: &BodyOverrides,
    removed: &[&str],
) -> Result<serde_json::Value, RequestConversionError> {
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES)
            .map_err(|_| RequestConversionError::InvalidBody)?;
    let mut ir = decode_request(source, &snapshot, stream)
        .map_err(|_| RequestConversionError::InvalidBody)?;
    if let Some(max_tokens) = max_tokens_override {
        ir.max_tokens = Some(max_tokens);
    }
    ir.reasoning = intent;
    let mut value = encode_request_value(target, &ir, model, overrides)
        .map_err(|_| RequestConversionError::InvalidBody)?;
    if let Some(object) = value.as_object_mut() {
        for key in removed {
            if *key != "model" && *key != "stream" {
                object.remove(*key);
            }
        }
    }
    Ok(serde_json::to_value(value).expect("reference value is JSON"))
}

fn reference(
    source: Protocol,
    target: Protocol,
    body: &[u8],
    options: &RequestOptions<'_>,
) -> Result<Vec<u8>, RequestConversionError> {
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES)
            .map_err(|_| RequestConversionError::InvalidBody)?;
    convert_request(source, target, &snapshot, options)
        .map(|converted| converted.body)
        .map_err(|failure| failure.error)
}

fn reference_options<'a>(
    model: &'a str,
    stream: bool,
    intent: Option<RequestReasoning>,
) -> RequestOptions<'a> {
    RequestOptions {
        model,
        stream,
        body_stream: stream,
        default_max_tokens: Some(4096),
        max_tokens_override: None,
        intent,
        allow_max_effort: false,
        strict: true,
        chat_reasoning_field: "",
        output_limit: None,
        hard_cap: SELECTED_REQUEST_MAX_BYTES,
        carry: &[],
    }
}

#[test]
fn direct_lane_coverage_is_explicit_for_every_pair() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, true, &overrides);
    for source in fixture::protocols() {
        let body = fixture::source_body(source);
        for target in fixture::protocols() {
            let (_, direct) =
                public_convert(source, target, body, &public).unwrap_or_else(|error| {
                    panic!(
                        "{}->{} public encode failed: {error:?}",
                        source.as_str(),
                        target.as_str()
                    )
                });
            let measured = matches!(
                (source, target),
                (Protocol::OpenAiChat, Protocol::OpenAiResponses)
                    | (Protocol::OpenAiChat, Protocol::AnthropicMessages)
                    | (Protocol::AnthropicMessages, Protocol::OpenAiChat)
                    | (Protocol::AnthropicMessages, Protocol::OpenAiResponses)
                    | (Protocol::OpenAiResponses, Protocol::OpenAiChat)
                    | (Protocol::OpenAiResponses, Protocol::AnthropicMessages)
            );
            assert_eq!(
                direct,
                measured,
                "{}->{} direct={direct}; the six directed conversation lanes are borrowed; \
                 every other pair and every same-protocol pair must report the canonical fallback",
                source.as_str(),
                target.as_str()
            );
        }
    }
}

#[test]
fn every_public_pair_matches_the_canonical_converter() {
    let overrides = BodyOverrides::new();
    for source in fixture::protocols() {
        let body = fixture::source_body(source);
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
        for target in fixture::protocols() {
            let public = options(MODEL, true, &overrides);
            let (actual, _) =
                public_convert(source, target, body, &public).unwrap_or_else(|error| {
                    panic!(
                        "{}->{} public encode failed: {error:?}",
                        source.as_str(),
                        target.as_str()
                    )
                });
            let plan = prepare_public_request(source, target, &snapshot, &public).unwrap();
            let mut planned = Vec::new();
            plan.encode_into(&mut planned, plan.output_bound()).unwrap();
            assert_eq!(planned, actual, "{source:?} -> {target:?} plan drifted");
            let expected = reference_value(
                source,
                target,
                body,
                MODEL,
                true,
                None,
                None,
                &BodyOverrides::new(),
                &[],
            )
            .unwrap_or_else(|error| {
                panic!(
                    "{}->{} reference failed: {error:?}",
                    source.as_str(),
                    target.as_str()
                )
            });
            let actual: serde_json::Value =
                serde_json::from_slice(&actual).expect("public body is JSON");
            assert_eq!(
                actual,
                expected,
                "{}->{} public output drifted",
                source.as_str(),
                target.as_str()
            );
        }
    }
}

#[test]
fn override_group_uses_the_direct_lane_for_the_six_conversation_pairs() {
    let overrides = BodyOverrides::new();
    for (source, target) in [
        (Protocol::OpenAiChat, Protocol::OpenAiResponses),
        (Protocol::OpenAiChat, Protocol::AnthropicMessages),
        (Protocol::AnthropicMessages, Protocol::OpenAiChat),
        (Protocol::AnthropicMessages, Protocol::OpenAiResponses),
        (Protocol::OpenAiResponses, Protocol::OpenAiChat),
        (Protocol::OpenAiResponses, Protocol::AnthropicMessages),
    ] {
        let body = fixture::source_body(source);
        // A Messages target refuses a reasoning control beside the fixture's
        // temperature, so this test keeps the intent on the targets that can
        // spell it and exercises the token/output/chat-field overrides for the
        // remaining pair. The source-intent reasoning spellings are covered by
        // the client-shape oracle.
        let intent = (target != Protocol::AnthropicMessages)
            .then(|| RequestReasoning::Effort("high".into()));
        let mut public = options(MODEL, true, &overrides);
        public.max_tokens_override = Some(8192);
        public.intent = intent.clone();
        public.allow_max_effort = true;
        public.chat_reasoning_field = "reasoning_content";
        public.output_limit = Some(16_384);
        let (actual, direct) = public_convert(source, target, body, &public).unwrap();
        assert!(
            direct,
            "{}->{} should use the borrowed lane",
            source.as_str(),
            target.as_str()
        );
        let expected = reference_value(
            source,
            target,
            body,
            MODEL,
            true,
            Some(8192),
            intent,
            &BodyOverrides::new(),
            &[],
        )
        .unwrap();
        let actual: serde_json::Value = serde_json::from_slice(&actual).unwrap();
        assert_eq!(
            actual,
            expected,
            "{}->{} override output drifted",
            source.as_str(),
            target.as_str()
        );
    }
}

#[test]
fn reasoning_and_token_overrides_stay_direct_on_all_six_conversation_pairs() {
    let overrides = BodyOverrides::new();
    let bodies: &[(Protocol, &[u8])] = &[
        (
            Protocol::OpenAiChat,
            br#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            br#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            br#"{"model":"wire","stream":false,"input":[{"role":"user","content":"q"}]}"#,
        ),
    ];
    for (source, target) in [
        (Protocol::OpenAiChat, Protocol::OpenAiResponses),
        (Protocol::OpenAiChat, Protocol::AnthropicMessages),
        (Protocol::AnthropicMessages, Protocol::OpenAiChat),
        (Protocol::AnthropicMessages, Protocol::OpenAiResponses),
        (Protocol::OpenAiResponses, Protocol::OpenAiChat),
        (Protocol::OpenAiResponses, Protocol::AnthropicMessages),
    ] {
        let body = bodies
            .iter()
            .find_map(|(protocol, body)| (*protocol == source).then_some(*body))
            .expect("source body");
        let mut public = options(MODEL, false, &overrides);
        public.max_tokens_override = Some(8192);
        public.intent = Some(RequestReasoning::Effort("high".into()));
        public.allow_max_effort = true;
        public.chat_reasoning_field = "reasoning_content";
        public.output_limit = Some(16_384);
        let (actual, direct) = public_convert(source, target, body, &public).unwrap();
        assert!(
            direct,
            "{}->{} should use the borrowed lane",
            source.as_str(),
            target.as_str()
        );
        let expected = reference_value(
            source,
            target,
            body,
            MODEL,
            false,
            Some(8192),
            Some(RequestReasoning::Effort("high".into())),
            &BodyOverrides::new(),
            &[],
        )
        .unwrap();
        assert_eq!(
            value_of(&actual),
            expected,
            "{}->{} override output drifted",
            source.as_str(),
            target.as_str()
        );
    }
}

#[test]
fn extras_and_removals_follow_the_target_merge_semantics() {
    let mut overrides = BodyOverrides::new();
    overrides.insert_override("prompt_cache_key", "\"synthetic-cache\"".into());
    overrides.insert_override("safety_identifier", "\"synthetic-safety\"".into());
    overrides.insert_default("top_k", "7".into());
    let mut public = options(MODEL, false, &overrides);
    public.removed = &["store", "verbosity"];
    for (source, target) in [
        (Protocol::OpenAiChat, Protocol::OpenAiResponses),
        (Protocol::AnthropicMessages, Protocol::OpenAiChat),
        (Protocol::OpenAiResponses, Protocol::OpenAiChat),
        (Protocol::OpenAiChat, Protocol::OpenAiChat),
    ] {
        let body = fixture::source_body(source);
        let (actual, _) = public_convert(source, target, body, &public).unwrap();
        let value: serde_json::Value = serde_json::from_slice(&actual).unwrap();
        assert_eq!(
            value
                .get("prompt_cache_key")
                .and_then(|value| value.as_str()),
            Some("synthetic-cache"),
            "{}->{} cache key set",
            source.as_str(),
            target.as_str()
        );
        assert_eq!(
            value
                .get("safety_identifier")
                .and_then(|value| value.as_str()),
            Some("synthetic-safety"),
            "{}->{} safety set",
            source.as_str(),
            target.as_str()
        );
        assert!(
            value.get("store").is_none(),
            "{}->{} store removal",
            source.as_str(),
            target.as_str()
        );
        if target == Protocol::OpenAiChat {
            assert_eq!(
                value.get("top_k").and_then(|value| value.as_u64()),
                Some(7),
                "{}->{} default",
                source.as_str(),
                target.as_str()
            );
        }
        let expected = reference_value(
            source,
            target,
            body,
            MODEL,
            false,
            None,
            None,
            &overrides,
            public.removed,
        )
        .unwrap();
        assert_eq!(
            value,
            expected,
            "{}->{} extras/removals drifted",
            source.as_str(),
            target.as_str()
        );
    }
}

#[test]
fn removed_override_wins_and_defaults_only_fill_missing_fields() {
    let mut overrides = BodyOverrides::new();
    overrides.insert_override("prompt_cache_key", "\"kept\"".into());
    overrides.insert_default("top_k", "7".into());
    let body = fixture::source_body(Protocol::OpenAiChat);
    let mut public = options(MODEL, false, &overrides);
    public.removed = &["prompt_cache_key"];
    let (actual, _) = public_convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        body,
        &public,
    )
    .unwrap();
    let value: serde_json::Value = serde_json::from_slice(&actual).unwrap();
    assert_eq!(
        value.get("prompt_cache_key").and_then(|v| v.as_str()),
        Some("kept")
    );

    let mut present = BodyOverrides::new();
    present.insert_default("max_output_tokens", "1".into());
    let body = br#"{"model":"wire","stream":false,"max_output_tokens":9,"input":"q"}"#;
    let mut public = options(MODEL, false, &present);
    public.default_max_tokens = None;
    let (actual, _) = public_convert(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        body,
        &public,
    )
    .unwrap();
    let value: serde_json::Value = serde_json::from_slice(&actual).unwrap();
    assert_eq!(value.get("max_tokens").and_then(|v| v.as_u64()), Some(9));
}

#[test]
fn messages_target_max_is_resolved_once_for_direct_and_fallback_plans() {
    let source = Protocol::OpenAiChat;
    let target = Protocol::AnthropicMessages;
    let body = br#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}]}"#;
    let fallback_body = br#"{"model":"wire","stream":false,"max_tokens":128,"messages":[
        {"role":"system","content":[{"type":"text","text":"system"}]},
        {"role":"user","content":"q"}
    ]}"#;

    // A raw override supplies the Messages limit even without a typed default.
    let mut raw = BodyOverrides::new();
    raw.insert_override("max_tokens", "64".into());
    let mut public = options(MODEL, false, &raw);
    public.default_max_tokens = None;
    public.output_limit = Some(100);
    for (body, expected_direct) in [(body.as_slice(), true), (fallback_body.as_slice(), false)] {
        let (out, direct) = public_convert(source, target, body, &public).unwrap();
        let value = value_of(&out);
        assert_eq!(value["max_tokens"], serde_json::json!(64));
        assert_eq!(
            direct, expected_direct,
            "system content parts use the canonical writer"
        );
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
        let plan = prepare_public_request(source, target, &snapshot, &public).unwrap();
        let mut planned = Vec::new();
        plan.encode_into(&mut planned, plan.output_bound()).unwrap();
        assert_eq!(planned, out);
    }

    // A raw override above the admitted bound is refused in both public entry
    // points, including the canonical fallback and the one-shot writer.
    let mut over = BodyOverrides::new();
    over.insert_override("max_tokens", "101".into());
    let mut over_public = options(MODEL, false, &over);
    over_public.default_max_tokens = Some(64);
    over_public.output_limit = Some(100);
    for body in [body.as_slice(), fallback_body.as_slice()] {
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
        let plan_error = prepare_public_request(source, target, &snapshot, &over_public)
            .err()
            .unwrap_or_else(|| panic!("raw override above output_limit"))
            .error;
        assert_eq!(plan_error, RequestConversionError::MissingMaxTokens);
        let mut out = Vec::new();
        let one_shot_error =
            encode_public_request(source, target, &snapshot, &over_public, &mut out)
                .expect_err("raw override above output_limit")
                .error;
        assert_eq!(one_shot_error, plan_error);
        assert!(out.is_empty());
    }
    // The legacy API has no raw override layer and keeps its previous result.
    let legacy = reference_options(MODEL, false, None);
    let legacy_body = reference(source, target, body, &legacy).unwrap();
    assert_eq!(
        value_of(&legacy_body)["max_tokens"],
        serde_json::json!(4096)
    );

    // A raw override wins over the typed account override and removal.
    let mut precedence = BodyOverrides::new();
    precedence.insert_override("max_tokens", "64".into());
    let mut precedence_public = options(MODEL, false, &precedence);
    precedence_public.max_tokens_override = Some(8192);
    precedence_public.removed = &["max_tokens"];
    let (out, _) = public_convert(source, target, body, &precedence_public).unwrap();
    assert_eq!(value_of(&out)["max_tokens"], serde_json::json!(64));

    // A bare removal leaves Messages without its required limit.
    let empty = BodyOverrides::new();
    let mut removed = options(MODEL, false, &empty);
    removed.removed = &["max_tokens"];
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    assert_eq!(
        prepare_public_request(source, target, &snapshot, &removed)
            .err()
            .unwrap_or_else(|| panic!("removed Messages limit"))
            .error,
        RequestConversionError::InvalidBody
    );
}

#[test]
fn bounded_public_limits_validate_all_emitted_spellings() {
    let source = Protocol::AnthropicMessages;
    let body = br#"{"model":"wire","max_tokens":64,"messages":[{"role":"user","content":"q"}]}"#;
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    let view = RequestView::build(source, &snapshot).unwrap();
    for (target, key) in [
        (Protocol::OpenAiChat, "max_completion_tokens"),
        (Protocol::OpenAiResponses, "max_output_tokens"),
    ] {
        for spelling in [
            "101",
            "9223372036854775808",
            "18446744073709551616",
            "100.01",
            "1e100",
        ] {
            for default in [false, true] {
                let mut overrides = BodyOverrides::new();
                if default {
                    overrides.insert_default(key, spelling.into());
                } else {
                    overrides.insert_override(key, spelling.into());
                }
                let mut public = options(MODEL, false, &overrides);
                public.output_limit = Some(100);
                // The primary Responses default is shadowed by the source's 64.
                if target == Protocol::OpenAiResponses && default {
                    let mut out = Vec::new();
                    let plan = view.prepare(target, &public).unwrap();
                    plan.encode_into(&mut out, plan.output_bound()).unwrap();
                    assert_eq!(value_of(&out)[key], 64);
                    continue;
                }
                let mut out = b"prefix".to_vec();
                assert!(view.prepare(target, &public).is_err(), "{key}={spelling}");
                assert!(prepare_public_request(source, target, &snapshot, &public).is_err());
                assert!(
                    encode_public_request(source, target, &snapshot, &public, &mut out).is_err()
                );
                assert_eq!(out, b"prefix");
            }
        }
    }

    let target = Protocol::OpenAiChat;
    let alias = "max_completion_tokens";
    let mut overrides = BodyOverrides::new();
    overrides.insert_default(alias, "101".into());
    let mut public = options(MODEL, false, &overrides);
    public.output_limit = Some(100);
    public.removed = &["max_completion_tokens"];
    let (out, direct) = public_convert(source, target, body, &public).unwrap();
    assert!(direct);
    assert!(value_of(&out).get(alias).is_none());

    overrides.insert_override(alias, "96".into());
    let mut public = options(MODEL, false, &overrides);
    public.output_limit = Some(100);
    public.removed = &["max_tokens", "max_completion_tokens"];
    let plan = view.prepare(target, &public).unwrap();
    let mut out = Vec::new();
    assert!(
        plan.encode_into(&mut out, plan.output_bound())
            .unwrap()
            .direct
    );
    let value = value_of(&out);
    assert_eq!(value[alias], 96);
    assert!(value.get("max_tokens").is_none());
}

#[test]
fn canonical_targets_check_max_inside_the_final_override_object() {
    let source = Protocol::OpenAiChat;
    let body = br#"{"model":"wire","max_tokens":128,"messages":[{"role":"user","content":"q"}]}"#;
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    let view = RequestView::build(source, &snapshot).unwrap();
    for (target, outer, key) in [
        (Protocol::Gemini, "generationConfig", "maxOutputTokens"),
        (Protocol::Ollama, "options", "num_predict"),
    ] {
        for (raw, allowed) in [("64", true), ("101", false), ("9223372036854775808", false)] {
            let mut overrides = BodyOverrides::new();
            overrides.insert_override(outer, format!(r#"{{"{key}":{raw}}}"#));
            let mut public = options(MODEL, false, &overrides);
            public.output_limit = Some(100);
            let plan = view.prepare(target, &public);
            let mut out = Vec::new();
            let outcome = encode_public_request(source, target, &snapshot, &public, &mut out);
            assert_eq!(plan.is_ok(), allowed, "{key}={raw}");
            assert_eq!(outcome.is_ok(), allowed, "{key}={raw}");
            if let Ok(plan) = plan {
                let mut planned = Vec::new();
                plan.encode_into(&mut planned, plan.output_bound()).unwrap();
                assert_eq!(out, planned);
                assert_eq!(value_of(&out)[outer][key], 64);
            } else {
                assert!(out.is_empty());
            }
        }
    }
}

#[test]
fn chat_and_responses_targets_validate_raw_max_override_against_the_bound() {
    let source = Protocol::OpenAiChat;
    let body = br#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}]}"#;
    for (target, key) in [
        (Protocol::OpenAiChat, "max_tokens"),
        (Protocol::OpenAiResponses, "max_output_tokens"),
    ] {
        let mut overrides = BodyOverrides::new();
        overrides.insert_override(key, "101".into());
        let mut public = options(MODEL, false, &overrides);
        public.default_max_tokens = Some(64);
        public.output_limit = Some(100);
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
        assert_eq!(
            prepare_public_request(source, target, &snapshot, &public)
                .err()
                .unwrap_or_else(|| panic!("raw target limit above output_limit"))
                .error,
            RequestConversionError::MissingMaxTokens,
            "{} prepare",
            target.as_str()
        );
        let mut out = Vec::new();
        assert_eq!(
            encode_public_request(source, target, &snapshot, &public, &mut out)
                .err()
                .unwrap_or_else(|| panic!("raw target limit above output_limit"))
                .error,
            RequestConversionError::MissingMaxTokens,
            "{} one-shot",
            target.as_str()
        );
        assert!(out.is_empty());

        let mut allowed = BodyOverrides::new();
        allowed.insert_override(key, "64".into());
        let mut public = options(MODEL, false, &allowed);
        public.default_max_tokens = Some(64);
        public.output_limit = Some(100);
        let (output, _) = public_convert(source, target, body, &public).unwrap();
        assert_eq!(
            value_of(&output)[key],
            serde_json::json!(64),
            "{} raw limit inside the bound",
            target.as_str()
        );
    }
}

#[test]
fn carried_replay_keeps_the_canonical_path_observable() {
    use sluice_protocol::cross_request::CarryRecord;

    let overrides = BodyOverrides::new();
    let mut public = options(MODEL, false, &overrides);
    let carry = [CarryRecord {
        replacement: "client-call".into(),
        original: "upstream-call".into(),
        round: "round-1".into(),
        before_call: 0,
        has_text: false,
        sealed: true,
        phase: None,
        items: Vec::new(),
    }];
    public.carry = &carry;
    let body = br#"{"model":"wire","stream":false,"input":[{"type":"function_call","call_id":"client-call","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"client-call","output":"ok"}]}"#;
    let (actual, direct) = public_convert(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        body,
        &public,
    )
    .unwrap();
    assert!(!direct, "a carry replay must use the canonical converter");
    let expected = reference(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        body,
        &RequestOptions {
            model: MODEL,
            stream: false,
            body_stream: false,
            default_max_tokens: Some(4096),
            max_tokens_override: None,
            intent: None,
            allow_max_effort: false,
            strict: true,
            chat_reasoning_field: "",
            output_limit: None,
            hard_cap: SELECTED_REQUEST_MAX_BYTES,
            carry: &carry,
        },
    )
    .unwrap();
    assert_eq!(
        serde_json::from_slice::<serde_json::Value>(&actual).unwrap(),
        serde_json::from_slice::<serde_json::Value>(&expected).unwrap()
    );
    assert!(std::str::from_utf8(&actual)
        .unwrap()
        .contains("upstream-call"));

    let (snapshot, _, _) = RequestSnapshot::parse_selected(
        body,
        Protocol::OpenAiResponses,
        SELECTED_REQUEST_MAX_BYTES,
    )
    .unwrap();
    let view = RequestView::build(Protocol::OpenAiResponses, &snapshot).expect("Responses view");
    let plan = view
        .prepare(Protocol::OpenAiChat, &public)
        .expect("matched carry plan");
    let mut planned = Vec::new();
    let outcome = plan
        .encode_into(&mut planned, plan.output_bound())
        .expect("matched carry plan encode");
    assert!(
        !outcome.direct,
        "a matched Responses->Chat carry must use the canonical pre-writer restore"
    );
    assert_eq!(planned, actual, "carry plan and one-shot output drifted");
}

#[test]
fn plan_carry_replay_restores_call_ids_on_direct_shape_sources() {
    use sluice_protocol::cross_request::CarryRecord;

    let overrides = BodyOverrides::new();
    let carry = [CarryRecord {
        replacement: "client-call".into(),
        original: "upstream-call".into(),
        round: "round-1".into(),
        before_call: 0,
        has_text: false,
        sealed: true,
        phase: None,
        items: Vec::new(),
    }];
    let mut public = options(MODEL, false, &overrides);
    public.carry = &carry;
    let body = br#"{"model":"wire","stream":false,"messages":[
        {"role":"user","content":"q"},
        {"role":"assistant","content":null,"tool_calls":[
            {"id":"client-call","type":"function","function":{"name":"f","arguments":"{}"}}
        ]},
        {"role":"tool","tool_call_id":"client-call","content":"ok"}
    ]}"#;
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, Protocol::OpenAiChat, SELECTED_REQUEST_MAX_BYTES)
            .unwrap();
    let view = RequestView::build(Protocol::OpenAiChat, &snapshot).expect("Chat view");
    let plan = view
        .prepare(Protocol::OpenAiResponses, &public)
        .expect("carry plan");
    let mut planned = Vec::new();
    let outcome = plan
        .encode_into(&mut planned, plan.output_bound())
        .expect("carry plan encode");
    assert!(
        !outcome.direct,
        "a nonempty carry must use the canonical pre-writer restore"
    );
    let mut one_shot = Vec::new();
    let one_shot_outcome = encode_public_request(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        &snapshot,
        &public,
        &mut one_shot,
    )
    .expect("carry one-shot");
    assert!(!one_shot_outcome.direct);
    assert_eq!(planned, one_shot, "plan and one-shot carry output drifted");
    let value = value_of(&planned);
    assert_eq!(
        value["input"][1]["call_id"],
        serde_json::json!("upstream-call")
    );
    assert_eq!(
        value["input"][2]["call_id"],
        serde_json::json!("upstream-call")
    );
}

#[test]
fn plan_carry_replay_rejects_unmatched_records_on_direct_lane_targets() {
    use sluice_protocol::cross_request::CarryRecord;

    let overrides = BodyOverrides::new();
    let carry = [CarryRecord {
        replacement: "not-in-body".into(),
        original: "upstream-call".into(),
        round: "round-1".into(),
        before_call: 0,
        has_text: false,
        sealed: true,
        phase: None,
        items: Vec::new(),
    }];
    let mut public = options(MODEL, false, &overrides);
    public.carry = &carry;
    let body = br#"{"model":"wire","stream":false,"max_output_tokens":64,"input":[
        {"type":"function_call","call_id":"client-call","name":"f","arguments":"{}"},
        {"type":"function_call_output","call_id":"client-call","output":"ok"}
    ]}"#;
    let (snapshot, _, _) = RequestSnapshot::parse_selected(
        body,
        Protocol::OpenAiResponses,
        SELECTED_REQUEST_MAX_BYTES,
    )
    .unwrap();
    let view = RequestView::build(Protocol::OpenAiResponses, &snapshot).expect("Responses view");
    let plan_error = view
        .prepare(Protocol::AnthropicMessages, &public)
        .err()
        .unwrap_or_else(|| panic!("unmatched carry must fail the plan"))
        .error;
    assert_eq!(plan_error, RequestConversionError::CarryState);
    let mut out = Vec::new();
    let one_shot_error = encode_public_request(
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        &snapshot,
        &public,
        &mut out,
    )
    .expect_err("unmatched carry must fail the one-shot")
    .error;
    assert_eq!(one_shot_error, RequestConversionError::CarryState);
    assert!(out.is_empty(), "a failed carry leaves no partial bytes");
}

#[test]
fn invalid_media_and_signature_errors_match_the_canonical_refusal() {
    use sluice_protocol::cross_request::decode_request;

    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let cases: &[(Protocol, Protocol, &[u8])] = &[
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            br#"{"model":"wire","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://insecure.example.test/a.png"}}]}]}"#,
        ),
        (
            Protocol::Gemini,
            Protocol::OpenAiChat,
            br#"{"contents":[{"role":"user","parts":[{"text":"hi","thoughtSignature":"foreign"}]}]}"#,
        ),
    ];
    for (source, target, body) in cases {
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(body, *source, SELECTED_REQUEST_MAX_BYTES).unwrap();
        let mut out = Vec::new();
        let direct_error = encode_public_request(*source, *target, &snapshot, &public, &mut out)
            .expect_err("invalid media/signature must refuse");
        assert!(out.is_empty());
        let canonical_error = decode_request(*source, &snapshot, false)
            .and_then(|ir| encode_request_value(*target, &ir, MODEL, &BodyOverrides::new()))
            .expect_err("canonical refusal");
        let mapped = match canonical_error.conversion() {
            sluice_protocol::adapter::AdapterConversion::Unsupported => {
                RequestConversionError::UnsupportedFeature {
                    field_shaped: false,
                    field: None,
                    detail: canonical_error.detail().to_owned(),
                }
            }
            sluice_protocol::adapter::AdapterConversion::UnsupportedField => {
                RequestConversionError::UnsupportedFeature {
                    field_shaped: true,
                    field: canonical_error.field().map(str::to_owned),
                    detail: canonical_error.detail().to_owned(),
                }
            }
            sluice_protocol::adapter::AdapterConversion::InvalidToolCallId => {
                RequestConversionError::InvalidToolCallId
            }
            sluice_protocol::adapter::AdapterConversion::MissingMaxTokens => {
                RequestConversionError::MissingMaxTokens
            }
            sluice_protocol::adapter::AdapterConversion::Invalid => {
                RequestConversionError::InvalidBody
            }
        };
        assert_eq!(
            direct_error.error,
            mapped,
            "{}->{} refusal category",
            source.as_str(),
            target.as_str()
        );
    }
}

#[test]
fn responses_empty_content_shapes_match_the_canonical_converter() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    for body in [
        br#"{"model":"wire","stream":false,"input":[{"type":"message","role":"system","content":[]},{"type":"message","role":"user","content":[]},{"type":"message","role":"user","content":"q"},{"type":"message","role":"assistant","content":[]},{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":[]}]}"#.as_slice(),
        br#"{"model":"wire","stream":false,"input":[{"type":"message","role":"user","content":[]}]}"#.as_slice(),
    ] {
        let (actual, direct) = public_convert(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            body,
            &public,
        )
        .unwrap();
        assert!(direct);
        let expected = reference_value(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            body,
            MODEL,
            false,
            None,
            None,
            &BodyOverrides::new(),
            &[],
        )
        .unwrap();
        assert_eq!(
            serde_json::from_slice::<serde_json::Value>(&actual).unwrap(),
            expected
        );
    }
}

#[test]
fn unmatched_responses_tool_output_keeps_the_canonical_tool_id_refusal() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let body = br#"{"model":"wire","stream":false,"input":[{"type":"function_call_output","call_id":"missing","output":"x"}]}"#;
    let (snapshot, _, _) = RequestSnapshot::parse_selected(
        body,
        Protocol::OpenAiResponses,
        SELECTED_REQUEST_MAX_BYTES,
    )
    .unwrap();
    let mut out = Vec::new();
    let error = encode_public_request(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        &snapshot,
        &public,
        &mut out,
    )
    .expect_err("an unmatched tool output must refuse");
    assert!(out.is_empty());
    assert_eq!(error.error, RequestConversionError::InvalidToolCallId);
    let canonical = reference(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        body,
        &reference_options(MODEL, false, None),
    )
    .expect_err("canonical refusal");
    assert_eq!(canonical, RequestConversionError::InvalidToolCallId);
}

#[test]
fn null_control_fields_match_the_canonical_converter() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let cases: &[(Protocol, Protocol, &[u8])] = &[
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            br#"{"model":"wire","max_tokens":7,"system":null,"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            br#"{"model":"wire","max_tokens":7,"messages":[{"role":"user","content":"q"}],"tools":null}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            br#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":null}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            br#"{"model":"wire","stream":false,"input":"q","instructions":null}"#,
        ),
    ];
    for (source, target, body) in cases {
        let public_result = public_convert(*source, *target, body, &public);
        let canonical = reference(
            *source,
            *target,
            body,
            &reference_options(MODEL, false, None),
        );
        match (public_result, canonical) {
            (Ok((actual, _)), Ok(expected)) => assert_eq!(
                serde_json::from_slice::<serde_json::Value>(&actual).unwrap(),
                serde_json::from_slice::<serde_json::Value>(&expected).unwrap(),
                "{}->{} null output",
                source.as_str(),
                target.as_str()
            ),
            (Err(actual), Err(expected)) => assert_eq!(
                actual,
                expected,
                "{}->{} null refusal",
                source.as_str(),
                target.as_str()
            ),
            (actual, expected) => panic!(
                "{}->{} null outcome differs: public={actual:?} canonical={expected:?}",
                source.as_str(),
                target.as_str()
            ),
        }
    }
}

#[test]
fn canonical_fallback_also_rolls_back_and_enforces_the_cap() {
    let body = fixture::source_body(Protocol::OpenAiChat);
    let overrides = BodyOverrides::new();
    let public = options(MODEL, true, &overrides);
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, Protocol::OpenAiChat, SELECTED_REQUEST_MAX_BYTES)
            .unwrap();
    let mut exact = Vec::new();
    encode_public_request(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        &snapshot,
        &public,
        &mut exact,
    )
    .expect("same-protocol fallback");
    let mut limited = Vec::new();
    let mut capped = options(MODEL, true, &overrides);
    capped.hard_cap = exact.len() - 1;
    assert!(encode_public_request(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        &snapshot,
        &capped,
        &mut limited
    )
    .is_err());
    assert!(limited.is_empty());
}

#[test]
fn caller_buffer_is_appended_atomically_and_hard_capped() {
    let body = fixture::source_body(Protocol::OpenAiChat);
    let overrides = BodyOverrides::new();
    let public = options(MODEL, true, &overrides);
    let mut out = b"prefix:".to_vec();
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, Protocol::OpenAiChat, SELECTED_REQUEST_MAX_BYTES)
            .unwrap();
    let outcome = encode_public_request(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        &snapshot,
        &public,
        &mut out,
    )
    .expect("public encode");
    assert!(outcome.direct);
    assert!(out.starts_with(b"prefix:"));
    let appended = out.len() - b"prefix:".len();
    assert!(appended > 0);

    let mut limited = Vec::new();
    let mut capped = options(MODEL, true, &overrides);
    capped.hard_cap = appended - 1;
    assert!(
        encode_public_request(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &snapshot,
            &capped,
            &mut limited
        )
        .is_err(),
        "one byte under the exact output must stay TooLarge"
    );
    assert!(limited.is_empty(), "a failed encode must roll back");

    let mut exact = Vec::new();
    let mut exact_options = options(MODEL, true, &overrides);
    exact_options.hard_cap = appended;
    encode_public_request(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        &snapshot,
        &exact_options,
        &mut exact,
    )
    .expect("exact cap succeeds");
    assert_eq!(exact.len(), appended);
}

#[test]
fn frozen_request_bound_matches_the_bytes_including_policy_and_fallback() {
    let mut overrides = BodyOverrides::new();
    overrides.insert("synthetic_extra", r#"{"row":"x\n", "active":true}"#.into());
    let mut public = options("quoted \" model", false, &overrides);
    public.intent = Some(RequestReasoning::Effort("high".into()));
    public.removed = &["store"];
    let source = Protocol::OpenAiChat;
    let (snapshot, _, _) = RequestSnapshot::parse_selected(
        br#"{"model":"wire","messages":[{"role":"user","content":"a\nq"}]}"#,
        source,
        SELECTED_REQUEST_MAX_BYTES,
    )
    .unwrap();
    for (target, direct) in [(Protocol::OpenAiResponses, true), (source, false)] {
        let plan = prepare_public_request(source, target, &snapshot, &public).unwrap();
        let mut out = b"prefix".to_vec();
        let n = plan.output_bound();
        assert_eq!(
            plan.encode_into(&mut out, n - 1).unwrap_err().error,
            RequestConversionError::TooLarge
        );
        assert_eq!(out, b"prefix");
        let outcome = plan.encode_into(&mut out, n).unwrap();
        assert_eq!(out.len(), 6 + n);
        assert_eq!(outcome.direct, direct);
        let mut one_shot = Vec::new();
        encode_public_request(source, target, &snapshot, &public, &mut one_shot).unwrap();
        assert_eq!(&out[6..], one_shot);
    }
}

#[test]
fn direct_raw_extras_escape_keys_and_normalize_stream_usage() {
    let mut overrides = BodyOverrides::new();
    overrides.insert("synthetic\"extra", "7".into());
    overrides.insert(
        "stream_options",
        r#"{"include_us\u0061ge":false,"tag":"kept"}"#.into(),
    );
    let public = options(MODEL, true, &overrides);
    let (out, direct) = public_convert(Protocol::AnthropicMessages, Protocol::OpenAiChat,
        br#"{"model":"wire","stream":true,"max_tokens":7,"messages":[{"role":"user","content":"q"}]}"#, &public).unwrap();
    assert!(direct);
    let out: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(out["synthetic\"extra"], 7);
    assert_eq!(
        out["stream_options"],
        serde_json::json!({"include_usage": true, "tag": "kept"})
    );
}

#[test]
fn direct_messages_arguments_keep_exact_sorted_compact_json_without_canonical_fallback() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let source = Protocol::AnthropicMessages;
    let body = br#"{"model":"wire","max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"find","input":{"z":"\u0061", "a" : [ 1.0e2, -0, { "q":true } ]}}]}]}"#;
    let (out, direct) = public_convert(source, Protocol::OpenAiChat, body, &public).unwrap();
    assert!(direct);
    let out: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(
        out["messages"][0]["tool_calls"][0]["function"]["arguments"],
        r#"{"a":[1.0e2,-0,{"q":true}],"z":"a"}"#
    );
}

#[test]
fn responses_messages_sampling_beside_frozen_reasoning_matches_the_canonical_refusal() {
    let overrides = BodyOverrides::new();
    let mut public = options(MODEL, false, &overrides);
    public.intent = Some(RequestReasoning::Effort("high".into()));
    let body =
        br#"{"model":"wire","stream":false,"max_output_tokens":64,"temperature":0.25,"input":"q"}"#;
    let expected = RequestConversionError::UnsupportedFeature {
        field_shaped: false,
        field: None,
        detail: "sampling cannot be represented".to_owned(),
    };
    let one_shot = public_convert(
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        body,
        &public,
    )
    .expect_err("Chat-style sampling beside adaptive thinking is not representable");
    assert_eq!(one_shot, expected);

    let (snapshot, _, _) = RequestSnapshot::parse_selected(
        body,
        Protocol::OpenAiResponses,
        SELECTED_REQUEST_MAX_BYTES,
    )
    .unwrap();
    let view = RequestView::build(Protocol::OpenAiResponses, &snapshot).expect("Responses view");
    let plan_error = view
        .prepare(Protocol::AnthropicMessages, &public)
        .err()
        .unwrap_or_else(|| panic!("the plan must reuse the Messages sampling policy"))
        .error;
    assert_eq!(plan_error, expected);

    let reference_error = reference(
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        body,
        &RequestOptions {
            intent: Some(RequestReasoning::Effort("high".into())),
            ..reference_options(MODEL, false, None)
        },
    )
    .expect_err("the canonical converter refuses the same shape");
    assert_eq!(reference_error, expected);
}

#[test]
fn direct_messages_to_responses_arguments_keep_raw_sorted_spans_and_chunks() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let source = Protocol::AnthropicMessages;
    let target = Protocol::OpenAiResponses;
    let body = br#"{"model":"wire","max_tokens":7,"messages":[
        {"role":"assistant","content":[{"type":"tool_use","id":"c","name":"find","input":{"z":1,"a":[2.0e1,{"q":true,"p":"\u0061"},[]],"nested":{"b":1,"a":2}}}]}
    ]}"#;
    let (out, direct) = public_convert(source, target, body, &public).unwrap();
    assert!(
        direct,
        "the unsorted object must stay on the borrowed writer"
    );
    let value = value_of(&out);
    assert_eq!(
        value["input"][0]["arguments"],
        serde_json::json!(r#"{"a":[2.0e1,{"p":"a","q":true},[]],"nested":{"a":2,"b":1},"z":1}"#)
    );
    let expected = reference(source, target, body, &reference_options(MODEL, false, None))
        .expect("canonical Responses reference");
    assert_eq!(out, expected, "raw validated spans drifted from canonical");
}

#[test]
fn direct_messages_to_chat_pretty_tool_input_is_compacted_not_forwarded_raw() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let source = Protocol::AnthropicMessages;
    let target = Protocol::OpenAiChat;
    let body = br#"{"model":"wire","max_tokens":7,"messages":[
        {"role":"assistant","content":[{"type":"tool_use","id":"c","name":"find","input":{
            "z": 1,
            "a": [ 2.0e1, {"q": true, "p": "\u0061"} ]
        }}]}
    ]}"#;
    let (out, direct) = public_convert(source, target, body, &public).unwrap();
    assert!(
        direct,
        "pretty object whitespace must stay on the borrowed lane"
    );
    let value = value_of(&out);
    assert_eq!(
        value["messages"][0]["tool_calls"][0]["function"]["arguments"],
        serde_json::json!(r#"{"a":[2.0e1,{"p":"a","q":true}],"z":1}"#)
    );
    let expected = reference(source, target, body, &reference_options(MODEL, false, None))
        .expect("canonical Chat reference");
    assert_eq!(
        value_of(&expected),
        value,
        "pretty tool input must compact identically in both entry points"
    );
}

#[test]
fn direct_messages_picture_and_thinking_preserve_target_loss_rules() {
    let overrides = BodyOverrides::new();
    let mut public = options(MODEL, false, &overrides);
    public.chat_reasoning_field = "reasoning_content";
    let source = Protocol::AnthropicMessages;
    let target = Protocol::OpenAiChat;
    let body = br#"{"model":"wire","max_tokens":7,"messages":[
      {"role":"assistant","content":[{"type":"thinking","thinking":"plan\nnext","signature":"sealed-sig"},{"type":"redacted_thinking","data":"opaque-replay"}]},
      {"role":"user","content":[{"type":"text","text":"q"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}"#;
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    let plan = prepare_public_request(source, target, &snapshot, &public).unwrap();
    let mut out = Vec::new();
    let outcome = plan.encode_into(&mut out, plan.output_bound()).unwrap();
    assert!(outcome.direct);
    assert!(outcome.losses.thinking_signature);
    assert!(!outcome.losses.thinking);
    let out: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(
        out["messages"],
        serde_json::json!([
            {"role":"assistant", "content":"", "reasoning_content":"plan\nnext"},
            {"role":"user", "content":[{"type":"text", "text":"q"},{"type":"image_url", "image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]},
        ])
    );
}

#[test]
fn direct_openai_picture_and_thinking_preserve_target_loss_rules() {
    let overrides = BodyOverrides::new();
    let mut public = options(MODEL, false, &overrides);
    public.chat_reasoning_field = "reasoning_content";
    for (source, target, body, sealed) in [
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"text","text":"q"},{"type":"image_url","image_url":{"url":"https://media.example.test/a.png","detail":"low"}}]},{"role":"assistant","content":"a","reasoning_content":"plan"}]}"#,
            false,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","input":[{"role":"user","content":[{"type":"input_text","text":"q"},{"type":"input_image","image_url":"https://media.example.test/a.png","detail":"low"}]},{"type":"reasoning","encrypted_content":"sealed","summary":[{"type":"summary_text","text":"plan"}]},{"role":"assistant","content":"a"}]}"#,
            true,
        ),
    ] {
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(body.as_bytes(), source, SELECTED_REQUEST_MAX_BYTES)
                .unwrap();
        let plan = prepare_public_request(source, target, &snapshot, &public).unwrap();
        let mut out = Vec::new();
        let outcome = plan.encode_into(&mut out, plan.output_bound()).unwrap();
        assert!(outcome.direct, "{source:?} -> {target:?}");
        assert_eq!(outcome.losses.thinking_signature, sealed);
        assert_eq!(outcome.losses.thinking, !sealed);
        let out: serde_json::Value = serde_json::from_slice(&out).unwrap();
        let decoded = decode_request(source, &snapshot, false).unwrap();
        if source == Protocol::OpenAiChat {
            assert_eq!(
                out,
                encode_request_value(target, &decoded, MODEL, &overrides).unwrap()
            );
        } else {
            assert_eq!(
                out["messages"],
                serde_json::json!([
                    {"role":"user", "content":[{"type":"text", "text":"q"},{"type":"image_url", "image_url":{"url":"https://media.example.test/a.png","detail":"low"}}]},
                    {"role":"assistant", "content":"a", "reasoning_content":"plan"},
                ])
            );
        }
    }
}

#[test]
fn inspection_borrows_media_and_history_only_after_source_validation() {
    let body = br#"{"model":"wire","max_tokens":7,"messages":[
        {"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://media.example.test/a.png"}}]},
        {"role":"assistant","content":[{"type":"thinking","thinking":"plan\nnext","signature":"sealed-sig"},{"type":"redacted_thinking","data":"sealed-data"}]}]}"#;
    let source = Protocol::AnthropicMessages;
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    let history = inspect_public_request(source, &snapshot).unwrap();
    let [BorrowedRequestPart::Image(image), BorrowedRequestPart::Thinking(thinking), BorrowedRequestPart::Thinking(redacted)] =
        history.as_slice()
    else {
        panic!("expected image, thinking, and redacted thinking in wire order");
    };
    assert_eq!(image.origin, source);
    assert_eq!(image.url, "https://media.example.test/a.png");
    assert!(
        matches!(image.url, std::borrow::Cow::Borrowed(url) if body.as_ptr_range().contains(&url.as_ptr()))
    );
    assert_eq!(thinking.origin, Some(source));
    assert_eq!(thinking.text, "plan\nnext");
    assert!(matches!(
        thinking.signature,
        std::borrow::Cow::Borrowed("sealed-sig")
    ));
    assert!(thinking.opaque.is_empty());
    assert!(matches!(
        redacted.opaque,
        std::borrow::Cow::Borrowed("sealed-data")
    ));

    let invalid = br#"{"model":"wire","max_tokens":7,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"http://media.example.test/a.png"}}]}]}"#;
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(invalid, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    assert!(inspect_public_request(source, &snapshot).is_err());
}

#[test]
fn broadened_client_shapes_take_the_direct_lane() {
    let overrides = BodyOverrides::new();
    let cases: &[(Protocol, Protocol, &str, bool)] = &[
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"q"}],"metadata":{"n":1},"tool_choice":"auto","parallel_tool_calls":true,"response_format":{"type":"text"},"user":"user-1"}"#,
            false,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"q"}],"metadata":{"n":1},"tool_choice":"auto","parallel_tool_calls":true,"response_format":{"type":"text"},"user":"user-1"}"#,
            false,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"assistant","content":null,"refusal":"no"},{"role":"user","content":"q"}]}"#,
            false,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"assistant","content":null,"refusal":"no"},{"role":"user","content":"q"}]}"#,
            false,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERi0="}}]}]}"#,
            false,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,JVBERi0="}}]}]}"#,
            false,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_tokens":64,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"tool_choice":{"type":"auto"},"stop_sequences":["END"],"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}]}"#,
            false,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"max_tokens":64,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}]}"#,
            false,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_output_tokens":64,"input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"a"},{"type":"summary_text","text":"b"}]},{"role":"user","content":"q"}]}"#,
            false,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_output_tokens":64,"input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"a"},{"type":"summary_text","text":"b"}]},{"role":"user","content":"q"}]}"#,
            false,
        ),
    ];
    for &(source, target, body, reasoning_field) in cases {
        let mut public = options(MODEL, false, &overrides);
        if reasoning_field {
            public.chat_reasoning_field = "reasoning_content";
        }
        let (actual, direct) = public_convert(source, target, body.as_bytes(), &public)
            .unwrap_or_else(|error| {
                panic!(
                    "{}->{} failed: {error:?}: {body}",
                    source.as_str(),
                    target.as_str()
                )
            });
        assert!(
            direct,
            "{}->{} should use the borrowed lane",
            source.as_str(),
            target.as_str()
        );
        let expected = reference_value(
            source,
            target,
            body.as_bytes(),
            MODEL,
            false,
            None,
            None,
            &BodyOverrides::new(),
            &[],
        )
        .unwrap_or_else(|error| {
            panic!(
                "{}->{} reference failed: {error:?}: {body}",
                source.as_str(),
                target.as_str()
            )
        });
        assert_eq!(
            value_of(&actual),
            expected,
            "{}->{} broadened shape drifted",
            source.as_str(),
            target.as_str()
        );
    }
}

#[test]
fn multi_summary_responses_history_is_direct() {
    let body = br#"{"model":"wire","stream":false,"max_output_tokens":64,"input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"a"},{"type":"summary_text","text":"b"}]},{"role":"user","content":"q"}]}"#;
    let overrides = BodyOverrides::new();
    let mut public = options(MODEL, false, &overrides);
    public.chat_reasoning_field = "reasoning_content";
    let (chat, direct) = public_convert(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        body,
        &public,
    )
    .unwrap();
    assert!(direct);
    let chat = value_of(&chat);
    assert_eq!(chat["messages"][0]["reasoning_content"], "a\n\nb");

    let (messages, direct) = public_convert(
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        body,
        &public,
    )
    .unwrap();
    assert!(direct);
    assert!(value_of(&messages)["messages"][0]
        .get("reasoning_content")
        .is_none());
}

#[test]
fn media_and_thinking_shapes_preserve_the_canonical_body() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let bodies: &[(Protocol, Protocol, &str)] = &[
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"synthetic"} ]},{"role":"user","content":"q"}]}"#,
        ),
    ];
    for (source, target, body) in bodies {
        let (actual, direct) = public_convert(*source, *target, body.as_bytes(), &public).unwrap();
        assert!(direct);
        let expected = reference_value(
            *source,
            *target,
            body.as_bytes(),
            MODEL,
            false,
            None,
            None,
            &BodyOverrides::new(),
            &[],
        )
        .unwrap();
        let actual: serde_json::Value = serde_json::from_slice(&actual).unwrap();
        assert_eq!(actual, expected);
    }
}

#[test]
fn cross_protocol_request_media_is_valid_json_and_matches_the_canonical_ir() {
    const PNG: &str = "iVBORw0KGgo=";
    const PDF: &str = "JVBERi0xLjQK";
    fn text(source: Protocol, text: &str) -> String {
        match source {
            Protocol::OpenAiResponses => {
                format!(r#"{{"type":"input_text","text":"{text}"}}"#)
            }
            _ => format!(r#"{{"type":"text","text":"{text}"}}"#),
        }
    }
    fn image(source: Protocol) -> String {
        match source {
            Protocol::OpenAiChat => format!(
                r#"{{"type":"image_url","image_url":{{"url":"data:image/png;base64,{PNG}"}}}}"#
            ),
            Protocol::OpenAiResponses => {
                format!(r#"{{"type":"input_image","image_url":"data:image/png;base64,{PNG}"}}"#)
            }
            Protocol::AnthropicMessages => format!(
                r#"{{"type":"image","source":{{"type":"base64","media_type":"image/png","data":"{PNG}"}}}}"#
            ),
            _ => unreachable!(),
        }
    }
    fn pdf(source: Protocol) -> String {
        match source {
            Protocol::OpenAiChat => format!(
                r#"{{"type":"file","file":{{"file_data":"data:application/pdf;base64,{PDF}","filename":"report.pdf"}}}}"#
            ),
            Protocol::OpenAiResponses => format!(
                r#"{{"type":"input_file","file_data":"data:application/pdf;base64,{PDF}","filename":"report.pdf"}}"#
            ),
            Protocol::AnthropicMessages => format!(
                r#"{{"type":"document","source":{{"type":"base64","media_type":"application/pdf","data":"{PDF}"}}}}"#
            ),
            _ => unreachable!(),
        }
    }
    fn body(source: Protocol, stream: bool, parts: &[String]) -> Vec<u8> {
        let content = parts.join(",");
        let body = match source {
            Protocol::OpenAiChat => format!(
                r#"{{"model":"wire","stream":{stream},"max_tokens":64,"messages":[{{"role":"user","content":[{content}]}}]}}"#
            ),
            Protocol::OpenAiResponses => format!(
                r#"{{"model":"wire","stream":{stream},"max_output_tokens":64,"input":[{{"role":"user","content":[{content}]}}]}}"#
            ),
            Protocol::AnthropicMessages => format!(
                r#"{{"model":"wire","stream":{stream},"max_tokens":64,"messages":[{{"role":"user","content":[{content}]}}]}}"#
            ),
            _ => unreachable!(),
        };
        body.into_bytes()
    }

    let sources = [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
    ];
    let matrix = |source: Protocol, shape: usize| -> Vec<String> {
        match shape {
            0 => vec![text(source, "a"), text(source, "b")],
            1 => vec![text(source, "look"), image(source)],
            2 => vec![image(source), text(source, "middle"), pdf(source)],
            _ => vec![text(source, "before"), text(source, ""), image(source)],
        }
    };
    let names = [
        "text+text",
        "text+image",
        "image+text+pdf",
        "empty-text-middle",
    ];
    let overrides = BodyOverrides::new();
    for stream in [false, true] {
        for source in sources {
            for (shape, name) in names.iter().enumerate() {
                let body = body(source, stream, &matrix(source, shape));
                for target in sources {
                    if target == source {
                        continue;
                    }
                    let public = options(MODEL, stream, &overrides);
                    let (actual, direct) = public_convert(source, target, &body, &public)
                        .unwrap_or_else(|error| {
                            panic!(
                                "{}->{} {} stream={stream} public encode failed: {error:?}",
                                source.as_str(),
                                target.as_str(),
                                name
                            )
                        });
                    assert!(
                        direct,
                        "{}->{} {} stream={stream} should use the borrowed lane",
                        source.as_str(),
                        target.as_str(),
                        name
                    );
                    let value: serde_json::Value =
                        serde_json::from_slice(&actual).unwrap_or_else(|error| {
                            panic!(
                                "{}->{} {} stream={stream} is not valid JSON: {error}\n{}",
                                source.as_str(),
                                target.as_str(),
                                name,
                                String::from_utf8_lossy(&actual)
                            )
                        });
                    assert!(
                        value.is_object(),
                        "{}->{} {} stream={stream} is not a JSON object",
                        source.as_str(),
                        target.as_str(),
                        name
                    );
                    let expected = reference_value(
                        source,
                        target,
                        &body,
                        MODEL,
                        stream,
                        None,
                        None,
                        &BodyOverrides::new(),
                        &[],
                    )
                    .unwrap_or_else(|error| {
                        panic!(
                            "{}->{} {} stream={stream} canonical reference failed: {error:?}",
                            source.as_str(),
                            target.as_str(),
                            name
                        )
                    });
                    assert_eq!(
                        value,
                        expected,
                        "{}->{} {} stream={stream} direct output drifted from the canonical IR",
                        source.as_str(),
                        target.as_str(),
                        name
                    );
                }
            }
        }
    }
}

#[test]
fn messages_pdf_metadata_and_plain_text_documents_reach_chat() {
    const PDF: &str = "JVBERi0xLjQK";
    const PNG: &str = "iVBORw0KGgo=";
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let messages_pdf = format!(
        r#"{{"model":"wire","stream":false,"max_tokens":64,"messages":[{{"role":"user","content":[
            {{"type":"document","source":{{"type":"base64","media_type":"application/pdf","data":"{PDF}"}},
             "title":"Quarterly report","context":"Use the tables.","citations":{{"enabled":false}}}}]}}]}}"#
    );
    let (out, _) = public_convert(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        messages_pdf.as_bytes(),
        &public,
    )
    .expect("Messages PDF metadata converts to Chat");
    let value: serde_json::Value = serde_json::from_slice(&out).expect("valid JSON");
    let content = &value["messages"][0]["content"];
    assert_eq!(
        content[0],
        serde_json::json!({"type":"text","text":"Use the tables."})
    );
    assert_eq!(content[1]["type"], "file");
    assert_eq!(
        content[1]["file"]["file_data"],
        format!("data:application/pdf;base64,{PDF}")
    );
    assert_eq!(content[1]["file"]["filename"], "Quarterly report.pdf");
    assert!(content[1]["file"].get("citations").is_none());

    let titled_pdf = format!(
        r#"{{"model":"wire","stream":false,"max_tokens":64,"messages":[{{"role":"user","content":[
            {{"type":"document","source":{{"type":"base64","media_type":"application/pdf","data":"{PDF}"}},"title":"Report.PDF"}}]}}]}}"#
    );
    let (out, _) = public_convert(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        titled_pdf.as_bytes(),
        &public,
    )
    .unwrap();
    let value: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(
        value["messages"][0]["content"][0]["file"]["filename"],
        "Report.PDF"
    );

    let responses_pdf = format!(
        r#"{{"model":"wire","stream":false,"max_output_tokens":64,"input":[{{"role":"user","content":[
            {{"type":"input_file","file_data":"data:application/pdf;base64,{PDF}"}}]}}]}}"#
    );
    let (out, _) = public_convert(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        responses_pdf.as_bytes(),
        &public,
    )
    .unwrap();
    let value: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(
        value["messages"][0]["content"][0]["file"],
        serde_json::json!({
            "file_data": format!("data:application/pdf;base64,{PDF}"),
            "filename": "document.pdf",
        })
    );

    let messages_text = r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":[
        {"type":"document","source":{"type":"text","media_type":"text/plain","data":"plain body"},"title":"notes"}]}]}"#;
    let (out, _) = public_convert(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        messages_text.as_bytes(),
        &public,
    )
    .unwrap();
    let value: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(
        value["messages"][0]["content"],
        serde_json::json!([{"type":"text","text":"notes\nplain body"}])
    );

    let responses_text = r#"{"model":"wire","stream":false,"max_output_tokens":64,"input":[{"role":"user","content":[
        {"type":"input_file","file_data":"data:text/plain;base64,SGVsbG8=","filename":"a.txt"}]}]}"#;
    let (out, _) = public_convert(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        responses_text.as_bytes(),
        &public,
    )
    .unwrap();
    let value: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(
        value["messages"][0]["content"],
        serde_json::json!([{"type":"text","text":"a.txt\nHello"}])
    );

    let chat_file = r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":[
            {"type":"file","file":{"file_data":"data:text/plain;base64,SGVsbG8=","filename":"a.txt"}}]}]}"#;
    let (out, _) = public_convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        chat_file.as_bytes(),
        &public,
    )
    .unwrap();
    let value: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(
        value["messages"][0]["content"],
        serde_json::json!([{"type":"text","text":"a.txt\nHello"}])
    );

    let chat_bare_pdf = format!(
        r#"{{"model":"wire","stream":false,"max_tokens":64,"messages":[{{"role":"user","content":[
            {{"type":"file","file":{{"file_data":"{PDF}"}}}}]}}]}}"#
    );
    let (out, _) = public_convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiChat,
        chat_bare_pdf.as_bytes(),
        &public,
    )
    .unwrap();
    let value: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(
        value["messages"][0]["content"][0]["file"],
        serde_json::json!({
            "file_data": format!("data:application/pdf;base64,{PDF}"),
            "filename": "document.pdf",
        })
    );

    let chat_pdf = format!(
        r#"{{"model":"wire","stream":false,"max_tokens":64,"messages":[{{"role":"user","content":[
            {{"type":"file","file":{{"file_data":"data:application/pdf;base64,{PDF}","filename":"report.pdf"}}}}]}}]}}"#
    );
    let (out, direct) = public_convert(
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        chat_pdf.as_bytes(),
        &public,
    )
    .unwrap();
    assert!(
        direct,
        "Chat PDF with a filename stays on the borrowed lane"
    );
    let value: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(value["messages"][0]["content"][0]["title"], "report.pdf");

    let image_pdf = format!(
        r#"{{"model":"wire","stream":false,"max_output_tokens":64,"input":[{{"role":"user","content":[
            {{"type":"input_image","image_url":"data:image/png;base64,{PNG}"}},
            {{"type":"input_file","file_data":"data:application/pdf;base64,{PDF}","filename":"a.pdf"}}]}}]}}"#
    );
    let (out, direct) = public_convert(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        image_pdf.as_bytes(),
        &public,
    )
    .unwrap();
    assert!(direct, "Responses media keeps its borrowed lane");
    let value: serde_json::Value = serde_json::from_slice(&out).unwrap();
    assert_eq!(
        value["messages"][0]["content"][1]["file"],
        serde_json::json!({
            "file_data": format!("data:application/pdf;base64,{PDF}"),
            "filename": "a.pdf",
        })
    );
}

#[test]
fn inline_messages_citations_are_ignored_only_for_chat_and_responses() {
    const PDF: &str = "JVBERi0xLjQK";
    let overrides = BodyOverrides::new();
    for citations in ["true", "false"] {
        for stream in [false, true] {
            let body = format!(
                r#"{{"model":"wire","stream":{stream},"max_tokens":64,"messages":[{{"role":"user","content":[
                    {{"type":"document","source":{{"type":"base64","media_type":"application/pdf","data":"{PDF}"}},
                     "title":"Quarterly report","context":"Use the tables.","citations":{{"enabled":{citations}}}}}]}}]}}"#
            );
            for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
                let public = options(MODEL, stream, &overrides);
                let (out, direct) = public_convert(
                    Protocol::AnthropicMessages,
                    target,
                    body.as_bytes(),
                    &public,
                )
                .unwrap_or_else(|error| {
                    panic!(
                        "citations={citations} stream={stream} target={} failed: {error:?}",
                        target.as_str()
                    )
                });
                assert!(
                    !direct,
                    "citations={citations} stream={stream} target={} took the direct lane; document metadata uses canonical IR",
                    target.as_str()
                );
                let value: serde_json::Value = serde_json::from_slice(&out).expect("valid JSON");
                assert!(
                    !value.to_string().contains("citations"),
                    "citations={citations} stream={stream} target={} carried citations",
                    target.as_str()
                );
                let expected = reference_value(
                    Protocol::AnthropicMessages,
                    target,
                    body.as_bytes(),
                    MODEL,
                    stream,
                    None,
                    None,
                    &BodyOverrides::new(),
                    &[],
                )
                .unwrap();
                assert_eq!(
                    value,
                    expected,
                    "citations={citations} stream={stream} target={} drifted",
                    target.as_str()
                );
                if target == Protocol::OpenAiChat {
                    assert_eq!(
                        value["messages"][0]["content"][0]["text"],
                        "Use the tables."
                    );
                    assert_eq!(
                        value["messages"][0]["content"][1]["file"]["filename"],
                        "Quarterly report.pdf"
                    );
                } else {
                    assert_eq!(value["input"][0]["content"][0]["text"], "Use the tables.");
                    assert_eq!(
                        value["input"][0]["content"][1]["filename"],
                        "Quarterly report.pdf"
                    );
                }
            }
        }
    }

    // Same-wire Messages keeps its old refusal for enabled citations.
    let enabled = format!(
        r#"{{"model":"wire","stream":false,"max_tokens":64,"messages":[{{"role":"user","content":[
            {{"type":"document","source":{{"type":"base64","media_type":"application/pdf","data":"{PDF}"}},
             "citations":{{"enabled":true}}}}]}}]}}"#
    );
    let public = options(MODEL, false, &overrides);
    assert!(
        public_convert(
            Protocol::AnthropicMessages,
            Protocol::AnthropicMessages,
            enabled.as_bytes(),
            &public
        )
        .is_err(),
        "same-wire Messages must still refuse enabled citations"
    );
    let disabled = enabled.replace("\"enabled\":true", "\"enabled\":false");
    assert!(
        public_convert(
            Protocol::AnthropicMessages,
            Protocol::AnthropicMessages,
            disabled.as_bytes(),
            &public
        )
        .is_ok(),
        "same-wire Messages still preserves citations false"
    );

    // Inline text documents drop the citations hint on the same Chat and
    // Responses targets, keeping context and title mapping by target.
    for citations in ["true", "false"] {
        for stream in [false, true] {
            let text = format!(
                r#"{{"model":"wire","stream":{stream},"max_tokens":64,"messages":[{{"role":"user","content":[
                    {{"type":"document","source":{{"type":"text","media_type":"text/plain","data":"plain body"}},
                     "title":"notes","context":"Read this.","citations":{{"enabled":{citations}}}}}]}}]}}"#
            );
            for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
                let public = options(MODEL, stream, &overrides);
                let (out, direct) = public_convert(
                    Protocol::AnthropicMessages,
                    target,
                    text.as_bytes(),
                    &public,
                )
                .unwrap_or_else(|error| {
                    panic!(
                        "text citations={citations} stream={stream} target={} failed: {error:?}",
                        target.as_str()
                    )
                });
                assert!(
                    !direct,
                    "text citations={citations} stream={stream} target={} took the direct lane; document metadata uses canonical IR",
                    target.as_str()
                );
                let value: serde_json::Value = serde_json::from_slice(&out).expect("valid JSON");
                assert!(
                    !value.to_string().contains("citations"),
                    "text citations={citations} stream={stream} target={} carried citations",
                    target.as_str()
                );
                let expected = reference_value(
                    Protocol::AnthropicMessages,
                    target,
                    text.as_bytes(),
                    MODEL,
                    stream,
                    None,
                    None,
                    &BodyOverrides::new(),
                    &[],
                )
                .unwrap();
                assert_eq!(
                    value,
                    expected,
                    "text citations={citations} stream={stream} target={} drifted",
                    target.as_str()
                );
                if target == Protocol::OpenAiChat {
                    assert_eq!(value["messages"][0]["content"][0]["text"], "Read this.");
                    assert_eq!(
                        value["messages"][0]["content"][1]["text"],
                        "notes\nplain body"
                    );
                } else {
                    assert_eq!(value["input"][0]["content"][0]["text"], "Read this.");
                    assert_eq!(
                        value["input"][0]["content"][1]["file_data"],
                        "data:text/plain;base64,cGxhaW4gYm9keQ=="
                    );
                    assert_eq!(value["input"][0]["content"][1]["filename"], "notes");
                }
            }
        }
    }

    // The new inline text-citation path refuses explicit null title/context
    // like the Go decoder. Previously admitted source forms keep the historical
    // null-as-absent behavior.
    for field in ["title", "context"] {
        for citations in ["true", "false"] {
            let body = format!(
                r#"{{"model":"wire","stream":false,"max_tokens":64,"messages":[{{"role":"user","content":[
                    {{"type":"document","source":{{"type":"text","media_type":"text/plain","data":"plain body"}},
                     "{field}":null,"citations":{{"enabled":{citations}}}}}]}}]}}"#
            );
            for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
                let public = options(MODEL, false, &overrides);
                assert!(
                    public_convert(
                        Protocol::AnthropicMessages,
                        target,
                        body.as_bytes(),
                        &public
                    )
                    .is_err(),
                    "text {field}=null citations={citations} must be refused for {}",
                    target.as_str()
                );
            }
        }
    }

    let pdf_null = format!(
        r#"{{"model":"wire","stream":false,"max_tokens":64,"messages":[{{"role":"user","content":[
            {{"type":"document","source":{{"type":"base64","media_type":"application/pdf","data":"{PDF}"}},
             "title":null,"context":null}}]}}]}}"#
    );
    for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
        let public = options(MODEL, false, &overrides);
        public_convert(
            Protocol::AnthropicMessages,
            target,
            pdf_null.as_bytes(),
            &public,
        )
        .unwrap_or_else(|error| {
            panic!(
                "previously admitted PDF null metadata changed for {}: {error:?}",
                target.as_str()
            )
        });
    }

    // PDF URL metadata keeps the old cross-protocol guards.
    let messages_url = r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":[
        {"type":"document","source":{"type":"url","url":"https://example.test/a.pdf"},
         "title":"Doc","context":"Notes","citations":{"enabled":false}}]}]}"#;
    assert!(
        public_convert(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            messages_url.as_bytes(),
            &public
        )
        .is_err(),
        "Messages URL metadata crossed to Responses"
    );
    // Same-wire Messages still carries its own URL title/context/citations.
    let (same, _) = public_convert(
        Protocol::AnthropicMessages,
        Protocol::AnthropicMessages,
        messages_url.as_bytes(),
        &public,
    )
    .expect("same-wire Messages URL metadata stays supported");
    let same: serde_json::Value = serde_json::from_slice(&same).unwrap();
    assert_eq!(same["messages"][0]["content"][0]["title"], "Doc");
    assert_eq!(same["messages"][0]["content"][0]["context"], "Notes");
    assert_eq!(
        same["messages"][0]["content"][0]["citations"],
        serde_json::json!({"enabled":false})
    );

    let responses_url = r#"{"model":"wire","stream":false,"max_output_tokens":64,"input":[{"role":"user","content":[
        {"type":"input_file","file_url":"https://example.test/a.pdf","filename":"report.pdf"}]}]}"#;
    assert!(
        public_convert(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            responses_url.as_bytes(),
            &public
        )
        .is_err(),
        "Responses URL filename crossed to Messages"
    );
}

#[test]
fn override_directions_stay_within_the_n_s3_allocation_bound() {
    let overrides = BodyOverrides::new();
    let mut public = options(MODEL, true, &overrides);
    public.max_tokens_override = Some(8192);
    public.intent = Some(RequestReasoning::Effort("high".into()));
    public.allow_max_effort = true;
    public.chat_reasoning_field = "reasoning_content";
    public.output_limit = Some(16_384);
    for (source, target) in [
        (Protocol::OpenAiChat, Protocol::OpenAiResponses),
        (Protocol::AnthropicMessages, Protocol::OpenAiChat),
        (Protocol::OpenAiResponses, Protocol::OpenAiChat),
    ] {
        let body = fixture::source_body(source);
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
        let (result, stats) = measure(|| {
            let mut out = Vec::new();
            let outcome = encode_public_request(source, target, &snapshot, &public, &mut out)
                .expect("public encode");
            (out, outcome.direct)
        });
        let (out, direct) = result;
        assert!(
            direct,
            "{}->{} must not mask a fallback",
            source.as_str(),
            target.as_str()
        );
        assert!(
            stats.growth_bytes <= body.len() as u64 * 3 / 2,
            "{}->{} growth {} exceeds 1.5x input {}",
            source.as_str(),
            target.as_str(),
            stats.growth_bytes,
            body.len()
        );
        assert!(
            stats.count <= 100,
            "{}->{} used {} allocating operations, target <=100",
            source.as_str(),
            target.as_str(),
            stats.count
        );
        black_box(out);
    }
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_public_default_cost() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, true, &overrides);
    let general = reference_options(MODEL, true, None);
    for (source, target) in [
        (Protocol::OpenAiChat, Protocol::OpenAiResponses),
        (Protocol::AnthropicMessages, Protocol::OpenAiChat),
        (Protocol::OpenAiResponses, Protocol::OpenAiChat),
    ] {
        let body = fixture::source_body(source);
        let (public_bytes, public_stats) =
            measure(|| public_convert(source, target, body, &public).unwrap());
        let (general_bytes, general_stats) =
            measure(|| reference(source, target, body, &general).unwrap());
        let mut public_samples = Vec::new();
        let mut general_samples = Vec::new();
        let Some(_) = thread_cpu_ns() else {
            continue;
        };
        for _ in 0..7 {
            let start = thread_cpu_ns().unwrap();
            let _ = public_convert(source, target, body, &public).unwrap();
            public_samples.push((thread_cpu_ns().unwrap() - start) as f64 / 1000.0);
            let start = thread_cpu_ns().unwrap();
            let _ = reference(source, target, body, &general).unwrap();
            general_samples.push((thread_cpu_ns().unwrap() - start) as f64 / 1000.0);
        }
        public_samples.sort_by(f64::total_cmp);
        general_samples.sort_by(f64::total_cmp);
        let public_cpu = public_samples[public_samples.len() / 2];
        let general_cpu = general_samples[general_samples.len() / 2];
        println!(
            "public_default={}->{} input_bytes={} public_output_bytes={} public_growth_bytes={} public_ops={} public_direct={} general_output_bytes={} general_growth_bytes={} general_ops={} public_cpu_us={:.1} general_cpu_us={:.1} cpu_ratio={:.3}",
            source.as_str(),
            target.as_str(),
            body.len(),
            public_bytes.0.len(),
            public_stats.growth_bytes,
            public_stats.count,
            public_bytes.1,
            general_bytes.len(),
            general_stats.growth_bytes,
            general_stats.count,
            public_cpu,
            general_cpu,
            public_cpu / general_cpu,
        );
    }
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_public_request_cost() {
    let overrides = BodyOverrides::new();
    let mut public = options(MODEL, true, &overrides);
    public.max_tokens_override = Some(8192);
    public.intent = Some(RequestReasoning::Effort("high".into()));
    public.allow_max_effort = true;
    public.chat_reasoning_field = "reasoning_content";
    public.output_limit = Some(16_384);
    let mut canonical =
        reference_options(MODEL, true, Some(RequestReasoning::Effort("high".into())));
    canonical.max_tokens_override = Some(8192);
    canonical.allow_max_effort = true;
    canonical.chat_reasoning_field = "reasoning_content";
    canonical.output_limit = Some(16_384);

    for (source, target) in [
        (Protocol::OpenAiChat, Protocol::OpenAiResponses),
        (Protocol::AnthropicMessages, Protocol::OpenAiChat),
        (Protocol::OpenAiResponses, Protocol::OpenAiChat),
    ] {
        let body = fixture::source_body(source);
        let (public_bytes, stats) =
            measure(|| public_convert(source, target, body, &public).unwrap());
        let (canonical_bytes, canonical_stats) =
            measure(|| reference(source, target, body, &canonical).unwrap());
        let mut public_samples = Vec::new();
        let mut canonical_samples = Vec::new();
        let Some(_) = thread_cpu_ns() else {
            continue;
        };
        for _ in 0..7 {
            let start = thread_cpu_ns().unwrap();
            let _ = public_convert(source, target, body, &public).unwrap();
            public_samples.push((thread_cpu_ns().unwrap() - start) as f64 / 1000.0);
            let start = thread_cpu_ns().unwrap();
            let _ = reference(source, target, body, &canonical).unwrap();
            canonical_samples.push((thread_cpu_ns().unwrap() - start) as f64 / 1000.0);
        }
        public_samples.sort_by(f64::total_cmp);
        canonical_samples.sort_by(f64::total_cmp);
        let public_cpu = public_samples[public_samples.len() / 2];
        let canonical_cpu = canonical_samples[canonical_samples.len() / 2];
        println!(
            "public={}->{} input_bytes={} output_bytes={} growth_bytes={} ops={} canonical_growth_bytes={} canonical_ops={} public_cpu_us={:.1} canonical_cpu_us={:.1} cpu_ratio={:.3}",
            source.as_str(),
            target.as_str(),
            body.len(),
            public_bytes.0.len(),
            stats.growth_bytes,
            stats.count,
            canonical_stats.growth_bytes,
            canonical_stats.count,
            public_cpu,
            canonical_cpu,
            public_cpu / canonical_cpu,
        );
        black_box(public_bytes);
        black_box(canonical_bytes);
    }
}

fn rich_body(source: Protocol) -> Vec<u8> {
    use serde_json::{json, Value};
    let mut value: Value = serde_json::from_slice(fixture::source_body(source)).unwrap();
    let data = format!("iVBORw0KGgo{}=", "A".repeat(4096));
    let url = format!("data:image/png;base64,{data}");
    let thought = "Synthetic planning history with no user data. ".repeat(24);
    let (key, user, assistant) = match source {
        Protocol::OpenAiChat => (
            "messages",
            json!({"role":"user","content":[{"type":"text","text":"Inspect test image"},{"type":"image_url","image_url":{"url":url}}]}),
            json!({"role":"assistant","content":"synthetic output","reasoning_content":thought}),
        ),
        Protocol::AnthropicMessages => (
            "messages",
            json!({"role":"user","content":[{"type":"text","text":"Inspect test image"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":data}}]}),
            json!({"role":"assistant","content":[{"type":"thinking","thinking":thought,"signature":"test-only"},{"type":"text","text":"synthetic output"}]}),
        ),
        Protocol::OpenAiResponses => (
            "input",
            json!({"role":"user","content":[{"type":"input_text","text":"Inspect test image"},{"type":"input_image","image_url":url}]}),
            json!({"type":"reasoning","summary":[{"type":"summary_text","text":thought}],"encrypted_content":"test-only"}),
        ),
        _ => unreachable!(),
    };
    let turns = value[key].as_array_mut().unwrap();
    turns.push(user);
    turns.push(assistant);
    serde_json::to_vec(&value).unwrap()
}

fn rich_cost(report: bool) {
    let mut overrides = BodyOverrides::new();
    overrides.insert("prompt_cache_key", "\"synthetic-cache\"".into());
    overrides.insert("synthetic_extra", r#"{"mode":"test"}"#.into());
    let mut public = options(MODEL, true, &overrides);
    public.removed = &["store"];
    public.max_tokens_override = Some(8192);
    public.intent = Some(RequestReasoning::Effort("high".into()));
    public.allow_max_effort = true;
    public.chat_reasoning_field = "reasoning_content";
    public.output_limit = Some(16_384);

    for (source, target) in [
        (Protocol::OpenAiChat, Protocol::OpenAiResponses),
        (Protocol::AnthropicMessages, Protocol::OpenAiChat),
        (Protocol::OpenAiResponses, Protocol::OpenAiChat),
    ] {
        let body = rich_body(source);
        let (result, stats) = measure(|| public_convert(source, target, &body, &public).unwrap());
        assert!(result.1, "{source:?} -> {target:?} took canonical fallback");
        assert!(stats.count <= 100, "{source:?}: {stats:?}");
        assert!(
            stats.growth_bytes <= (body.len() as u64 * 3 / 2),
            "{source:?}: {stats:?}"
        );
        if !report || thread_cpu_ns().is_none() {
            continue;
        }

        fn median(mut run: impl FnMut()) -> f64 {
            let mut us = [0.0; 15];
            for sample in &mut us {
                let start = thread_cpu_ns().unwrap();
                run();
                *sample = (thread_cpu_ns().unwrap() - start) as f64 / 1000.0;
            }
            us.sort_unstable_by(f64::total_cmp);
            us[us.len() / 2]
        }
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(&body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
        let cpu = median(|| {
            black_box(public_convert(source, target, &body, &public).unwrap());
        });
        let bound_and_encode = median(|| {
            let plan = prepare_public_request(source, target, &snapshot, &public).unwrap();
            let mut out = Vec::new();
            assert!(
                plan.encode_into(&mut out, plan.output_bound())
                    .unwrap()
                    .direct
            );
            black_box(out);
        });
        println!("rich={}->{} bytes={} growth={} ops={} cpu_parse_encode_us={cpu:.1} cpu_bound_encode_after_snapshot_us={bound_and_encode:.1}",
            source.as_str(), target.as_str(), body.len(), stats.growth_bytes, stats.count);
        if source == Protocol::AnthropicMessages {
            let (_, stats) = measure(|| decode_request(source, &snapshot, true).unwrap());
            let cpu = median(|| {
                black_box(decode_request(source, &snapshot, true).unwrap());
            });
            println!(
                "rich_messages_source_decode growth={} ops={} cpu_after_snapshot_us={cpu:.1}",
                stats.growth_bytes, stats.count
            );
        }
    }
}

#[test]
fn rich_override_requests_stay_within_allocation_budget() {
    rich_cost(false);
}

#[test]
fn direct_string_scanning_keeps_unicode_and_escapes_at_chunk_edges() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    for prefix in 0..24 {
        let text = format!("{}🖼\"\\\nsecond line", "a".repeat(prefix));
        let body = serde_json::to_vec(&serde_json::json!({
            "model":"wire", "max_tokens":7, "messages":[{"role":"user","content":text}],
        }))
        .unwrap();
        let (out, direct) = public_convert(
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            &body,
            &public,
        )
        .unwrap();
        assert!(direct);
        let out: serde_json::Value = serde_json::from_slice(&out).unwrap();
        assert_eq!(out["messages"][0]["content"], text);
    }
}

#[test]
#[ignore = "measurement harness; run with --ignored --nocapture"]
fn report_rich_public_request_cost() {
    rich_cost(true);
}

fn value_of(bytes: &[u8]) -> serde_json::Value {
    serde_json::from_slice(bytes).expect("converted request is JSON")
}

#[test]
fn responses_absent_tool_arguments_normalize_to_an_empty_object_and_chat_keeps_its_spelling() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);

    let responses_body = br#"{"model":"wire","stream":false,"input":[{"type":"function_call","call_id":"c","name":"f"},{"type":"function_call_output","call_id":"c","output":"ok"}]}"#;
    let (actual, direct) = public_convert(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        responses_body,
        &public,
    )
    .unwrap();
    assert!(
        direct,
        "the Responses -> Chat borrowed lane should cover this shape"
    );
    let actual = value_of(&actual);
    assert_eq!(
        actual["messages"][0]["tool_calls"][0]["function"]["arguments"],
        "{}"
    );
    assert_eq!(
        actual,
        reference_value(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            responses_body,
            MODEL,
            false,
            None,
            None,
            &BodyOverrides::new(),
            &[],
        )
        .unwrap()
    );

    let chat_body = br#"{"model":"wire","stream":false,"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f"}},{"id":"d","type":"function","function":{"name":"g","arguments":""}}]},{"role":"tool","tool_call_id":"c","content":"one"},{"role":"tool","tool_call_id":"d","content":"two"}]}"#;
    let (actual, direct) = public_convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        chat_body,
        &public,
    )
    .unwrap();
    assert!(
        direct,
        "the Chat -> Responses borrowed lane should cover empty arguments"
    );
    let actual = value_of(&actual);
    let calls = actual["input"].as_array().unwrap();
    assert_eq!(calls[0]["arguments"], "");
    assert_eq!(calls[1]["arguments"], "");
    assert_eq!(
        actual,
        reference_value(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            chat_body,
            MODEL,
            false,
            None,
            None,
            &BodyOverrides::new(),
            &[],
        )
        .unwrap()
    );
}

#[test]
fn direct_responses_chat_falls_back_for_ignored_surrogates() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let cases: &[&[u8]] = &[
        br#"{"model":"wire","stream":false,"input":[{"type":"function_call","id":"fc\ud800","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"ok"}]}"#,
        br#"{"model":"wire","stream":false,"input":[{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","id":"fco\ud800","call_id":"c","output":"ok"}]}"#,
    ];
    for body in cases {
        let (snapshot, _, _) = RequestSnapshot::parse_selected(
            body,
            Protocol::OpenAiResponses,
            SELECTED_REQUEST_MAX_BYTES,
        )
        .unwrap();
        let public_error = encode_public_request(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &snapshot,
            &public,
            &mut Vec::new(),
        )
        .map(|_| ())
        .unwrap_err()
        .error;
        let legacy_error = convert_request(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &snapshot,
            &reference_options(MODEL, false, None),
        )
        .map(|_| ())
        .unwrap_err()
        .error;
        assert_eq!(
            public_error,
            legacy_error,
            "the direct lane must not accept a shape the canonical converter refuses: {}",
            std::str::from_utf8(body).unwrap()
        );
    }
}

#[test]
fn exact_override_numbers_and_depth_match_on_direct_and_fallback() {
    let nested = format!("{}1.0e2{}", "[".repeat(65), "]".repeat(65));
    let mut overrides = BodyOverrides::new();
    overrides.insert("max_output_tokens", "9223372036854775808".into());
    overrides.insert("synthetic_extra", nested.clone());
    overrides.insert_default("top_k", nested.clone());

    let direct_body = br#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"temperature":0.25}"#;
    // A metadata object wider than the borrowed scanner forces fallback with
    // an exact-number table that already holds `0.25`.
    let fallback_body = br#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"temperature":0.25,"metadata":{"a0":0,"a1":1,"a2":2,"a3":3,"a4":4,"a5":5,"a6":6,"a7":7,"a8":8,"a9":9,"a10":10,"a11":11,"a12":12,"a13":13,"a14":14,"a15":15,"a16":16}}"#;
    let source = Protocol::OpenAiChat;
    let target = Protocol::OpenAiResponses;
    let legacy = reference_value(
        source,
        target,
        fallback_body,
        MODEL,
        false,
        None,
        None,
        &overrides,
        &[],
    )
    .expect("legacy merge accepts 65 levels in configured values");
    let public = options(MODEL, false, &overrides);
    for (body, expected_direct) in [
        (direct_body.as_slice(), true),
        (fallback_body.as_slice(), false),
    ] {
        let (output, direct) =
            public_convert(source, target, body, &public).unwrap_or_else(|error| {
                panic!("65-level override with direct={expected_direct}: {error:?}")
            });
        assert_eq!(direct, expected_direct);
        let text = std::str::from_utf8(&output).unwrap();
        assert!(text.contains("\"max_output_tokens\":9223372036854775808"));
        let value = value_of(&output);
        assert_eq!(value["temperature"].as_f64(), Some(0.25));
        for field in ["synthetic_extra", "top_k"] {
            assert!(
                text.contains(&format!("\"{field}\":{nested}")),
                "{field} must keep its exact number token"
            );
            assert_eq!(value[field], legacy[field]);
        }
    }
}

#[test]
fn typed_reasoning_refusal_precedes_overrides_and_removals() {
    let body = br#"{"model":"wire","messages":[{"role":"user","content":"q"}]}"#;
    let empty = BodyOverrides::new();
    let mut base = options(MODEL, false, &empty);
    base.intent = Some(RequestReasoning::Effort("max".into()));
    base.allow_max_effort = false;

    let mut override_reasoning = BodyOverrides::new();
    override_reasoning.insert("reasoning", r#"{"effort":"max"}"#.into());
    let with_override = PublicRequestOptions {
        overrides: &override_reasoning,
        ..base.clone()
    };
    let override_error = public_convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        body,
        &with_override,
    )
    .unwrap_err();
    assert_eq!(
        override_error,
        RequestConversionError::UnsupportedFeature {
            field_shaped: false,
            field: None,
            detail: "reasoning effort has no exact Responses spelling".to_owned(),
        }
    );

    let with_removal = PublicRequestOptions {
        removed: &["reasoning"],
        ..base.clone()
    };
    let removal_error = public_convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        body,
        &with_removal,
    )
    .unwrap_err();
    assert_eq!(removal_error, override_error);

    let with_permission = PublicRequestOptions {
        allow_max_effort: true,
        overrides: &override_reasoning,
        ..base
    };
    let (allowed, direct) = public_convert(
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        body,
        &with_permission,
    )
    .unwrap();
    assert!(direct, "an admitted max effort keeps the borrowed lane");
    assert_eq!(
        value_of(&allowed)["reasoning"]["effort"],
        serde_json::json!("max")
    );

    let responses_body = br#"{"model":"wire","stream":false,"input":"q"}"#;
    let empty = BodyOverrides::new();
    let mut budget = options(MODEL, false, &empty);
    budget.intent = Some(RequestReasoning::Budget(2048));
    let mut override_effort = BodyOverrides::new();
    override_effort.insert("reasoning_effort", "\"high\"".into());
    let with_effort = PublicRequestOptions {
        overrides: &override_effort,
        ..budget
    };
    let budget_error = public_convert(
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        responses_body,
        &with_effort,
    )
    .unwrap_err();
    match budget_error {
        RequestConversionError::UnsupportedFeature {
            field_shaped: false,
            field: None,
            detail,
        } => assert!(!detail.is_empty(), "fixed diagnostic is retained"),
        other => panic!("{other:?}"),
    }
}

#[test]
fn direct_messages_tool_arguments_sort_by_decoded_name_including_escapes() {
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let body = br#"{"model":"wire","max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"find","input":{"a!":1,"a":2,"z":{"b!":3,"b":4}}}]}]}"#;
    let (actual, direct) = public_convert(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        body,
        &public,
    )
    .unwrap();
    assert!(direct);
    let actual = value_of(&actual);
    assert_eq!(
        actual["messages"][0]["tool_calls"][0]["function"]["arguments"],
        r#"{"a":2,"a!":1,"z":{"b":4,"b!":3}}"#
    );

    let escaped = br#"{"model":"wire","max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"find","input":{"\u0062":1,"a":2}}]}]}"#;
    let (actual, direct) = public_convert(
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        escaped,
        &public,
    )
    .unwrap();
    assert!(direct, "an escaped member name keeps the borrowed writer");
    assert_eq!(
        value_of(&actual),
        reference_value(
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            escaped,
            MODEL,
            false,
            None,
            None,
            &BodyOverrides::new(),
            &[],
        )
        .unwrap()
    );
}

#[test]
fn chat_assistant_text_part_arrays_keep_both_direct_writers() {
    let source = Protocol::OpenAiChat;
    let body = br#"{"model":"wire","max_tokens":128,"messages":[{"role":"user","content":"q"},
        {"role":"assistant","content":[{"type":"text","text":"a"},{"type":"text","text":""},{"type":"text","text":"b\n"}],"refusal":"c"}]}"#;
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    let view = RequestView::build(source, &snapshot).unwrap();
    for (target, key) in [
        (Protocol::OpenAiResponses, "max_output_tokens"),
        (Protocol::AnthropicMessages, "max_tokens"),
    ] {
        let mut overrides = BodyOverrides::new();
        overrides.insert_override(key, "64".into());
        let mut public = options(MODEL, false, &overrides);
        public.output_limit = Some(100);
        let (out, direct) = public_convert(source, target, body, &public).unwrap();
        assert!(direct);
        let plan = view.prepare(target, &public).unwrap();
        let mut planned = Vec::new();
        assert!(
            plan.encode_into(&mut planned, plan.output_bound())
                .unwrap()
                .direct
        );
        assert_eq!(out, planned);
        let actual = value_of(&out);
        assert_eq!(actual[key], 64);
        assert_eq!(
            actual,
            reference_value(
                source,
                target,
                body,
                MODEL,
                false,
                None,
                None,
                &overrides,
                &[]
            )
            .unwrap()
        );
    }
}

fn snapshot_stream(snapshot: &RequestSnapshot<'_>, source: Protocol) -> bool {
    match snapshot.raw_field("stream") {
        Some("true") => true,
        Some("false") => false,
        _ => source.default_stream(),
    }
}

fn protocol_named(name: &str) -> Option<Protocol> {
    Some(match name {
        "openai-chat" => Protocol::OpenAiChat,
        "openai-responses" => Protocol::OpenAiResponses,
        "anthropic-messages" => Protocol::AnthropicMessages,
        "gemini" => Protocol::Gemini,
        "ollama" => Protocol::Ollama,
        _ => return None,
    })
}

fn check_view_acceptance(body: &[u8], source: Protocol) {
    let Ok((snapshot, _, _)) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES)
    else {
        return;
    };
    let stream = snapshot_stream(&snapshot, source);
    let canonical = decode_request(source, &snapshot, stream).is_ok();
    let view = RequestView::build(source, &snapshot).is_ok();
    assert_eq!(
        view,
        canonical,
        "{} view/canonical source acceptance drifted for {}",
        source.as_str(),
        String::from_utf8_lossy(body)
    );
}

#[test]
fn source_admission_parity_for_reviewed_shapes() {
    let cases: &[(Protocol, &[u8], RequestConversionError)] = &[
        (
            Protocol::OpenAiChat,
            br#"{"model":"wire","max_tokens":-0,"messages":[{"role":"user","content":"q"}]}"#,
            RequestConversionError::InvalidBody,
        ),
        (
            Protocol::OpenAiChat,
            br#"{"model":"wire","temperature":1e999,"messages":[{"role":"user","content":"q"}]}"#,
            RequestConversionError::InvalidBody,
        ),
        (
            Protocol::AnthropicMessages,
            br#"{"model":"wire","max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{"n":1e999}}]}]}"#,
            RequestConversionError::InvalidBody,
        ),
        (
            Protocol::OpenAiResponses,
            br#"{"model":"wire","stream":false,"input":[{"type":"function_call","call_id":"c","name":"f","arguments":"{}"}]}"#,
            RequestConversionError::InvalidToolCallId,
        ),
        (
            Protocol::OpenAiResponses,
            br#"{"model":"wire","stream":false,"include":["reasoning.encrypted_content"],"input":[{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"reasoning","summary":[{"type":"summary_text","text":"x"}]},{"type":"function_call_output","call_id":"c","output":"ok"}]}"#,
            RequestConversionError::InvalidToolCallId,
        ),
        (
            Protocol::OpenAiResponses,
            br#"{"model":"wire","stream":false,"input":[{"type":"function_call","call_id":"c","name":"","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"ok"}]}"#,
            RequestConversionError::InvalidToolCallId,
        ),
    ];
    for (source, body, expected) in cases {
        let (snapshot, _, stream) =
            RequestSnapshot::parse_selected(body, *source, SELECTED_REQUEST_MAX_BYTES)
                .expect("source snapshot");
        assert!(
            decode_request(*source, &snapshot, stream).is_err(),
            "canonical decoder accepted the reviewed shape: {}",
            String::from_utf8_lossy(body)
        );
        let failure = RequestView::build(*source, &snapshot)
            .err()
            .unwrap_or_else(|| {
                panic!(
                    "view accepted the reviewed shape: {}",
                    String::from_utf8_lossy(body)
                )
            });
        assert_eq!(
            failure.error,
            *expected,
            "source refusal category: {}",
            String::from_utf8_lossy(body)
        );

        let overrides = BodyOverrides::new();
        let public = options(MODEL, false, &overrides);
        let target = match source {
            Protocol::OpenAiChat => Protocol::OpenAiResponses,
            Protocol::AnthropicMessages => Protocol::OpenAiChat,
            Protocol::OpenAiResponses => Protocol::OpenAiChat,
            Protocol::Gemini | Protocol::Ollama => unreachable!(),
        };
        let mut out = Vec::new();
        let fallback = encode_public_request(*source, target, &snapshot, &public, &mut out)
            .expect_err("compatibility entry accepted the reviewed source");
        assert_eq!(
            fallback.error,
            *expected,
            "compatibility source refusal category: {}",
            String::from_utf8_lossy(body)
        );
        assert!(out.is_empty());
    }
}

#[test]
fn view_validation_matches_the_canonical_source_decoder() {
    for source in fixture::protocols() {
        check_view_acceptance(fixture::source_body(source), source);
    }

    let directory =
        std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("../../testdata/conformance/request");
    let mut corpus = 0usize;
    for entry in std::fs::read_dir(&directory).expect("request conformance corpus") {
        let entry = entry.expect("corpus entry");
        if entry.path().extension().and_then(|value| value.to_str()) != Some("json") {
            continue;
        }
        let text = std::fs::read(entry.path()).expect("corpus file");
        let fixture: serde_json::Value = serde_json::from_slice(&text).expect("corpus JSON");
        let Some(source) = fixture["inbound"].as_str().and_then(protocol_named) else {
            continue;
        };
        let body = serde_json::to_vec(&fixture["client_body"]).expect("client body");
        check_view_acceptance(&body, source);
        corpus += 1;
    }
    assert!(
        corpus >= 100,
        "only {corpus} request corpus files were read"
    );

    let targets = [
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"g","arguments":"{}"}}]}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"tool","tool_call_id":"c","content":"x"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"},{"role":"system","content":"late"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"function","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f","parameters":[]}}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"\ud800"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":[{"type":"text","text":"q"}]}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"metadata":{"n":1},"tool_choice":"auto"}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"r\u006fle":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"n":1},"properties":{}}}}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"messages":[{"role":"assistant","content":"a","reasoning_content":"x","reasoning":"y"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"messages":[{"role":"assistant","content":"a","reasoning_content":1}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"messages":[{"role":"assistant","content":[],"tool_calls":null}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"messages":[{"role":"tool","tool_call_id":"c","content":1}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":0,"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"system","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"x"}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"x","is_error":true}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"\ud800"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{"x":1,"x":2}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"x","data":"y"}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"x","signature":"y"}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":1}]}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"role":"user","content":[{"type":"text","text":"x","annotations":[]}]}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"type":"function_call","id":"fc\ud800","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"ok"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"type":"function_call_output","call_id":"missing","output":"x"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"x","extra":1}]},{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"type":"function_call","call_id":"c","name":"f","arguments":{}},{"type":"function_call_output","call_id":"c","output":"ok"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"a"}],"content":[{"type":"reasoning_text","text":"b"}]},{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"role":"user","content":[{"type":"input_text","text":"q"},{"type":"refusal","refusal":"no"}]}]}"#,
        ),
        // Plain accepted client shapes: metadata, tool controls, formats,
        // refusal, PDF, adaptive thinking, effort, stop, escaped tool input,
        // encrypted include, text format/verbosity and multi-summary history.
        // The view must accept every shape the canonical source decoder
        // accepts even when no direct writer covers it.
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"metadata":{"n":1},"tool_choice":"auto","parallel_tool_calls":true,"response_format":{"type":"text"}}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"assistant","content":null,"refusal":"no"},{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERi0="}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"tool_choice":{"type":"auto"},"stop_sequences":["x"],"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{"\u0061":1,"payload":"synthetic"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"ok"}]}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"role":"user","content":"q"}],"tool_choice":"auto","reasoning":{"effort":"high","summary":"auto"},"include":["reasoning.encrypted_content"],"text":{"format":{"type":"text"},"verbosity":"low"},"store":false,"prompt_cache_key":"k","client_metadata":{"x":"y"}}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"max_output_tokens":64,"input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"a"},{"type":"summary_text","text":"b"}]},{"role":"user","content":"q"}]}"#,
        ),
        // C2 accepted drops/maps: cache markers, user metadata, a
        // mid-conversation system entry and a foreign compaction item. The
        // validated view and the canonical decoder must agree on every one.
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral"}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"metadata":{"user_id":"u"},"messages":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"user","content":"q"},{"role":"system","content":"late"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"type":"compaction","encrypted_content":"synthetic"},{"role":"user","content":"q"}]}"#,
        ),
        // Canonical source refusals. None of these may be widened or stripped
        // by a borrowed validator; a fallback still ends in the old refusal.
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"type":"custom","name":"c"},{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"item_reference":"ref","input":[{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":[{"type":"item_reference","id":"ref"},{"role":"user","content":"q"}]}"#,
        ),
    ];
    for (source, body) in targets {
        check_view_acceptance(body.as_bytes(), source);
    }
}

#[test]
fn one_validated_view_serves_multiple_targets_and_override_sets() {
    let source = Protocol::AnthropicMessages;
    let body = rich_body(source);
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(&body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    let view = RequestView::build(source, &snapshot).expect("source view");
    let images = view
        .parts()
        .iter()
        .filter(|part| matches!(part, BorrowedRequestPart::Image(_)))
        .count();
    let thinking = view
        .parts()
        .iter()
        .filter(|part| matches!(part, BorrowedRequestPart::Thinking(_)))
        .count();
    assert!(images > 0 && thinking > 0, "the view keeps inspection data");

    let mut first = BodyOverrides::new();
    first.insert_override("prompt_cache_key", "\"cache-one\"".into());
    first.insert_default("top_k", "7".into());
    let mut first_options = options(MODEL, false, &first);
    first_options.removed = &["store"];

    let mut second = BodyOverrides::new();
    second.insert_override("prompt_cache_key", "\"cache-two\"".into());
    second.insert_override("synthetic_extra", r#"{"row":2}"#.into());
    let mut second_options = options(MODEL, false, &second);
    second_options.max_tokens_override = Some(2048);
    second_options.removed = &["verbosity"];

    for (target, options, overrides, removed) in [
        (Protocol::OpenAiChat, &first_options, &first, &["store"][..]),
        (
            Protocol::OpenAiChat,
            &second_options,
            &second,
            &["verbosity"][..],
        ),
        (
            Protocol::AnthropicMessages,
            &first_options,
            &first,
            &["store"][..],
        ),
    ] {
        let plan = view
            .prepare(target, options)
            .unwrap_or_else(|failure| panic!("{}: {:?}", target.as_str(), failure.error));
        let bound = plan.output_bound();
        let mut out = Vec::new();
        let outcome = plan.encode_into(&mut out, bound).expect("encode");
        assert_eq!(out.len(), bound, "{} exact bound", target.as_str());
        let expected = reference_value(
            source,
            target,
            &body,
            MODEL,
            false,
            options.max_tokens_override,
            None,
            overrides,
            removed,
        )
        .unwrap_or_else(|error| panic!("{} reference: {error:?}", target.as_str()));
        assert_eq!(
            value_of(&out),
            expected,
            "{} plan drifted from the canonical converter",
            target.as_str()
        );
        assert!(
            outcome.direct == (target == Protocol::OpenAiChat),
            "{} direct flag",
            target.as_str()
        );
    }
}

fn median(mut run: impl FnMut()) -> f64 {
    let mut us = [0.0; 15];
    for sample in &mut us {
        let Some(start) = thread_cpu_ns() else {
            return f64::NAN;
        };
        run();
        *sample = (thread_cpu_ns().unwrap() - start) as f64 / 1000.0;
    }
    us.sort_unstable_by(f64::total_cmp);
    us[us.len() / 2]
}

fn view_steps(
    snapshot: &RequestSnapshot<'_>,
    source: Protocol,
    target: Protocol,
    options: &PublicRequestOptions<'_>,
) -> (Vec<u8>, bool, usize, usize) {
    let view = RequestView::build(source, snapshot).expect("view");
    let mut inspected = 0usize;
    let mut parts = 0usize;
    for part in view.parts() {
        parts += 1;
        inspected = inspected.saturating_add(match part {
            BorrowedRequestPart::Image(image) => {
                image.media_type.len() + image.data.len() + image.url.len() + image.detail.len()
            }
            BorrowedRequestPart::Thinking(history) => {
                history.text.len()
                    + history.id.len()
                    + history.signature.len()
                    + history.opaque.len()
            }
        });
    }
    black_box(inspected);
    let plan = view.prepare(target, options).expect("plan");
    let bound = plan.output_bound();
    let mut out = Vec::new();
    let outcome = plan.encode_into(&mut out, bound).expect("encode");
    assert_eq!(out.len(), bound);
    (out, outcome.direct, parts, bound)
}

fn view_cost(report: bool) {
    for protocol in fixture::protocols() {
        let _ = fixture::source_body(protocol);
    }
    let mut overrides = BodyOverrides::new();
    overrides.insert("prompt_cache_key", "\"synthetic-cache\"".into());
    overrides.insert("synthetic_extra", r#"{"mode":"test"}"#.into());
    let mut public = options(MODEL, true, &overrides);
    public.removed = &["store"];
    public.max_tokens_override = Some(8192);
    public.intent = Some(RequestReasoning::Effort("high".into()));
    public.allow_max_effort = true;
    public.chat_reasoning_field = "reasoning_content";
    public.output_limit = Some(16_384);

    for (source, target) in [
        (Protocol::OpenAiChat, Protocol::OpenAiResponses),
        (Protocol::AnthropicMessages, Protocol::OpenAiChat),
        (Protocol::OpenAiResponses, Protocol::OpenAiChat),
    ] {
        let body = rich_body(source);
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(&body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
        let (result, stats) = measure(|| view_steps(&snapshot, source, target, &public));
        let (out, direct, parts, bound) = result;
        assert!(
            direct,
            "{}->{} took the canonical fallback",
            source.as_str(),
            target.as_str()
        );
        assert_eq!(out.len(), bound);
        assert!(
            stats.growth_bytes <= body.len() as u64 * 3 / 2,
            "{}->{} view growth {} exceeds 1.5x input {}",
            source.as_str(),
            target.as_str(),
            stats.growth_bytes,
            body.len()
        );
        assert!(
            stats.count <= 100,
            "{}->{} used {} allocating operations, target <=100",
            source.as_str(),
            target.as_str(),
            stats.count
        );
        if !report || thread_cpu_ns().is_none() {
            black_box((out, parts));
            continue;
        }
        let view_cpu = median(|| {
            black_box(RequestView::build(source, &snapshot).expect("view"));
        });
        let workflow_cpu = median(|| {
            black_box(view_steps(&snapshot, source, target, &public));
        });
        println!(
            "view_workflow={}->{} input_bytes={} output_bytes={} parts={} growth_bytes={} growth_x={:.3} ops={} view_cpu_us={view_cpu:.1} workflow_cpu_us={workflow_cpu:.1} cpu_target_982_us={}",
            source.as_str(),
            target.as_str(),
            body.len(),
            out.len(),
            parts,
            stats.growth_bytes,
            stats.growth_bytes as f64 / body.len() as f64,
            stats.count,
            workflow_cpu < 982.0,
        );
        assert!(
            workflow_cpu < 982.0,
            "{}->{} view workflow {:.1} us exceeds 982 us",
            source.as_str(),
            target.as_str(),
            workflow_cpu
        );
    }
}

#[test]
fn rich_view_workflow_stays_within_the_allocation_budget() {
    view_cost(false);
}

#[test]
#[ignore = "measurement harness; run with --release --ignored --nocapture"]
fn report_rich_view_request_cost() {
    view_cost(true);
}

#[test]
#[ignore = "measurement harness; run with --release --ignored --nocapture"]
fn report_rich_six_full_scope_cost() {
    let mut overrides = BodyOverrides::new();
    overrides.insert("prompt_cache_key", "\"synthetic-cache\"".into());
    overrides.insert("synthetic_extra", r#"{"mode":"test"}"#.into());
    for (source, target) in [
        (Protocol::OpenAiChat, Protocol::OpenAiResponses),
        (Protocol::OpenAiChat, Protocol::AnthropicMessages),
        (Protocol::AnthropicMessages, Protocol::OpenAiChat),
        (Protocol::AnthropicMessages, Protocol::OpenAiResponses),
        (Protocol::OpenAiResponses, Protocol::OpenAiChat),
        (Protocol::OpenAiResponses, Protocol::AnthropicMessages),
    ] {
        let body = rich_body(source);
        let mut public = options(MODEL, true, &overrides);
        public.removed = &["store"];
        public.max_tokens_override = Some(8192);
        if target != Protocol::AnthropicMessages {
            public.intent = Some(RequestReasoning::Effort("high".into()));
            public.allow_max_effort = true;
        }
        public.chat_reasoning_field = "reasoning_content";
        public.output_limit = Some(16_384);
        let run = || {
            let (snapshot, _, _) =
                RequestSnapshot::parse_selected(&body, source, SELECTED_REQUEST_MAX_BYTES)
                    .expect("snapshot");
            let view = RequestView::build(source, &snapshot).expect("view");
            let mut parts = 0usize;
            for part in view.parts() {
                parts += 1;
                black_box(part);
            }
            let plan = view.prepare(target, &public).expect("plan");
            let bound = plan.output_bound();
            let mut out = Vec::new();
            let outcome = plan.encode_into(&mut out, bound).expect("encode");
            assert_eq!(out.len(), bound);
            assert!(outcome.direct, "{}->{}", source.as_str(), target.as_str());
            (snapshot.body_len(), out.len(), parts, outcome.direct)
        };
        let (result, stats) = measure(run);
        let samples = if thread_cpu_ns().is_some() {
            let mut values = Vec::with_capacity(15);
            for _ in 0..15 {
                let start = thread_cpu_ns().unwrap();
                let _ = run();
                values.push((thread_cpu_ns().unwrap() - start) as f64 / 1000.0);
            }
            values.sort_by(f64::total_cmp);
            Some(values[values.len() / 2])
        } else {
            None
        };
        println!(
            "full_scope={}->{} input_bytes={} output_bytes={} parts={} growth_bytes={} ops={} direct={} full_cpu_us={}",
            source.as_str(),
            target.as_str(),
            result.0,
            result.1,
            result.2,
            stats.growth_bytes,
            stats.count,
            result.3,
            samples.map_or("nan".to_owned(), |us| format!("{us:.1}")),
        );
        assert!(
            stats.growth_bytes <= body.len() as u64 * 3 / 2,
            "{}->{} growth {} exceeds 1.5x input {}",
            source.as_str(),
            target.as_str(),
            stats.growth_bytes,
            body.len()
        );
    }
}

#[test]
fn accepted_plain_client_shapes_are_source_valid_and_keep_canonical_output() {
    let overrides = BodyOverrides::new();
    let cases: &[(Protocol, Protocol, &str)] = &[
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"metadata":{"n":1},"tool_choice":"auto","parallel_tool_calls":true,"response_format":{"type":"text"}}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"assistant","content":null,"refusal":"no"},{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERi0="}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_tokens":7,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"stop_sequences":["x"],"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}]}"#,
        ),
        (
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_tokens":7,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{"\u0061":1,"payload":"synthetic"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"ok"}]}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"input":[{"role":"user","content":"q"}],"tool_choice":"auto","reasoning":{"effort":"high","summary":"auto"},"include":["reasoning.encrypted_content"],"text":{"format":{"type":"text"},"verbosity":"low"},"store":false,"prompt_cache_key":"k","client_metadata":{"x":"y"}}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_output_tokens":64,"input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"a"},{"type":"summary_text","text":"b"}]},{"role":"user","content":"q"}]}"#,
        ),
        (
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"input":[{"role":"user","content":[{"type":"input_text","text":"q"},{"type":"refusal","refusal":"no"}]}]}"#,
        ),
    ];
    for &(source, target, body) in cases {
        let (snapshot, _, _) =
            RequestSnapshot::parse_selected(body.as_bytes(), source, SELECTED_REQUEST_MAX_BYTES)
                .expect("source snapshot");
        let view = RequestView::build(source, &snapshot).unwrap_or_else(|failure| {
            panic!(
                "{} source view refused an accepted plain shape: {:?}",
                source.as_str(),
                failure.error
            )
        });
        let mut public = options(MODEL, false, &overrides);
        public.removed = &[];
        let reference = reference(
            source,
            target,
            body.as_bytes(),
            &reference_options(MODEL, false, None),
        );
        match (view.prepare(target, &public), reference) {
            (Ok(plan), Ok(expected)) => {
                let mut out = Vec::new();
                plan.encode_into(&mut out, plan.output_bound()).unwrap();
                assert_eq!(
                    value_of(&out),
                    value_of(&expected),
                    "{}->{} accepted plain shape drifted",
                    source.as_str(),
                    target.as_str()
                );
            }
            (Err(actual), Err(expected)) => assert_eq!(
                actual.error,
                expected,
                "{}->{} accepted plain shape refusal drifted",
                source.as_str(),
                target.as_str()
            ),
            (actual, expected) => panic!(
                "{}->{} accepted plain shape outcome differs: view_ok={} canonical={expected:?}",
                source.as_str(),
                target.as_str(),
                actual.is_ok()
            ),
        }
    }
}

#[test]
fn view_plan_appends_atomically_at_the_exact_bound() {
    let source = Protocol::OpenAiChat;
    let body = rich_body(source);
    let overrides = BodyOverrides::new();
    let public = options(MODEL, true, &overrides);
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(&body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    let view = RequestView::build(source, &snapshot).expect("view");
    let plan = view
        .prepare(Protocol::OpenAiResponses, &public)
        .expect("plan");
    let bound = plan.output_bound();
    let mut out = b"prefix".to_vec();
    assert_eq!(
        plan.encode_into(&mut out, bound - 1).unwrap_err().error,
        RequestConversionError::TooLarge
    );
    assert_eq!(out, b"prefix");
    let outcome = plan.encode_into(&mut out, bound).expect("exact cap");
    assert!(outcome.direct);
    assert_eq!(out.len(), b"prefix".len() + bound);
    assert_eq!(
        value_of(&out[b"prefix".len()..]),
        reference_value(
            source,
            Protocol::OpenAiResponses,
            &body,
            MODEL,
            true,
            None,
            None,
            &overrides,
            &[],
        )
        .unwrap()
    );
}

#[test]
fn canonical_fallback_view_keeps_inspection_and_one_source_validation() {
    let source = Protocol::OpenAiChat;
    let body = br#"{"model":"wire","stream":false,"messages":[
        {"role":"user","content":[{"type":"text","text":"q"},{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]},
        {"role":"assistant","content":"a","reasoning_content":"plan"}
    ],"metadata":{"n":1},"tool_choice":"auto"}"#;
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    let view = RequestView::build(source, &snapshot).expect("canonical fallback view");
    let [BorrowedRequestPart::Image(image), BorrowedRequestPart::Thinking(history)] = view.parts()
    else {
        panic!("canonical fallback inspection lost media or reasoning history");
    };
    assert_eq!(image.origin, source);
    assert_eq!(image.url, "https://media.example.test/a.png");
    assert_eq!(history.origin, Some(source));
    assert_eq!(history.text, "plan");
    assert_eq!(
        inspect_public_request(source, &snapshot).unwrap().len(),
        view.parts().len()
    );

    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    let plan = view
        .prepare(Protocol::OpenAiResponses, &public)
        .expect("canonical fallback plan");
    let mut out = Vec::new();
    plan.encode_into(&mut out, plan.output_bound()).unwrap();
    let expected = reference(
        source,
        Protocol::OpenAiResponses,
        body,
        &reference_options(MODEL, false, None),
    )
    .unwrap();
    assert_eq!(value_of(&out), value_of(&expected));
}

#[test]
fn canonical_fallback_plans_keep_exact_source_numbers_across_targets() {
    let source = Protocol::OpenAiChat;
    let body = br#"{"model":"wire","stream":false,"max_tokens":64,"temperature":0.123456789012345678901234567890,"messages":[
        {"role":"user","content":"q"},
        {"role":"assistant","content":[{"type":"text","text":"part one"},{"type":"text","text":"part two"}]}
    ],"metadata":{"a0":0,"a1":1,"a2":2,"a3":3,"a4":4,"a5":5,"a6":6,"a7":7,"a8":8,"a9":9,"a10":10,"a11":11,"a12":12,"a13":13,"a14":14,"a15":15,"a16":16}}"#;
    let (snapshot, _, _) =
        RequestSnapshot::parse_selected(body, source, SELECTED_REQUEST_MAX_BYTES).unwrap();
    let view = RequestView::build(source, &snapshot).expect("canonical fallback view");
    let overrides = BodyOverrides::new();
    let public = options(MODEL, false, &overrides);
    for target in [Protocol::OpenAiResponses, Protocol::AnthropicMessages] {
        let expected = reference(source, target, body, &reference_options(MODEL, false, None))
            .expect("canonical reference");
        let plan = view
            .prepare(target, &public)
            .expect("fallback plan with exact numbers");
        let mut out = Vec::new();
        let outcome = plan
            .encode_into(&mut out, plan.output_bound())
            .expect("fallback plan encode");
        assert!(!outcome.direct, "wide metadata uses the canonical path");
        assert!(
            std::str::from_utf8(&out)
                .unwrap()
                .contains("0.123456789012345678901234567890"),
            "{} plan rounded the source number token",
            target.as_str()
        );
        assert_eq!(
            value_of(&out),
            value_of(&expected),
            "{} plan drifted",
            target.as_str()
        );

        // A second plan over the same view must reuse the exact token table
        // rather than consuming or re-decoding it.
        let again = view
            .prepare(target, &public)
            .expect("subsequent fallback plan");
        let mut second = Vec::new();
        again
            .encode_into(&mut second, again.output_bound())
            .expect("subsequent fallback encode");
        assert_eq!(second, out, "{} subsequent plan drifted", target.as_str());
    }

    let mut changed = public.clone();
    changed.intent = Some(RequestReasoning::Effort("high".into()));
    changed.max_tokens_override = Some(32);
    changed.output_limit = Some(40);
    let plan = view.prepare(Protocol::OpenAiResponses, &changed).unwrap();
    let mut out = Vec::new();
    plan.encode_into(&mut out, plan.output_bound()).unwrap();
    assert!(std::str::from_utf8(&out)
        .unwrap()
        .contains("0.123456789012345678901234567890"));
    let value = value_of(&out);
    assert_eq!(value["max_output_tokens"], 32);
    assert_eq!(value["reasoning"]["effort"], "high");
}
