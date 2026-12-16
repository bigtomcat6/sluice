// SPDX-License-Identifier: Apache-2.0
//! Gemini and Ollama request tolerance for unknown, null and future members.
//!
//! Every body is synthetic: model `wire`, made-up text, tool names and IDs.
//! No captured request, account, endpoint or provider data is used.

use serde_json::{json, Value};
use sluice_protocol::adapter::AdapterConversion;
use sluice_protocol::cross_request::{
    convert_request, decode_request, encode_public_request, PublicRequestOptions,
    RequestConversionError, RequestIr, RequestLoss, RequestOptions, RequestView, UnknownField,
};
use sluice_protocol::snapshot::{BodyOverrides, RequestSnapshot};
use sluice_protocol::Protocol;

const MODEL: &str = "wire";
const CAP: usize = 1 << 20;

fn snapshot(source: Protocol, body: &str) -> (RequestSnapshot<'static>, bool) {
    let bytes: &'static [u8] = Box::leak(body.as_bytes().to_vec().into_boxed_slice());
    let (snapshot, _, stream) = RequestSnapshot::parse_selected(bytes, source, CAP).unwrap();
    (snapshot, stream)
}

fn decode(source: Protocol, body: &str) -> RequestIr {
    let (snapshot, stream) = snapshot(source, body);
    decode_request(source, &snapshot, stream).expect("unknown siblings are tolerated")
}

fn options<'a>(
    stream: bool,
    overrides: &'a BodyOverrides,
) -> (RequestOptions<'a>, PublicRequestOptions<'a>) {
    (
        RequestOptions {
            model: MODEL,
            stream,
            body_stream: stream,
            default_max_tokens: Some(4096),
            max_tokens_override: None,
            intent: None,
            allow_max_effort: false,
            strict: true,
            chat_reasoning_field: "",
            output_limit: None,
            hard_cap: CAP,
            carry: &[],
        },
        PublicRequestOptions {
            model: MODEL,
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
            hard_cap: CAP,
        },
    )
}

fn convert(
    source: Protocol,
    target: Protocol,
    body: &str,
) -> sluice_protocol::cross_request::ConvertedRequest {
    let (snapshot, stream) = snapshot(source, body);
    let overrides = BodyOverrides::new();
    let (request, _) = options(stream, &overrides);
    convert_request(source, target, &snapshot, &request).expect("conversion accepts the body")
}

fn public_outcome(
    source: Protocol,
    target: Protocol,
    body: &str,
) -> (Value, sluice_protocol::cross_request::PublicRequestOutcome) {
    let (snapshot, stream) = snapshot(source, body);
    let overrides = BodyOverrides::new();
    let (_, public) = options(stream, &overrides);
    let view = RequestView::build(source, &snapshot).expect("view accepts the body");
    let plan = view.prepare(target, &public).expect("plan");
    let mut out = Vec::new();
    let outcome = plan.encode_into(&mut out, CAP).expect("encode");
    (serde_json::from_slice(&out).unwrap(), outcome)
}

fn one_shot_outcome(
    source: Protocol,
    target: Protocol,
    body: &str,
) -> (Value, sluice_protocol::cross_request::PublicRequestOutcome) {
    let (snapshot, stream) = snapshot(source, body);
    let overrides = BodyOverrides::new();
    let (_, public) = options(stream, &overrides);
    let mut out = Vec::new();
    let outcome = encode_public_request(source, target, &snapshot, &public, &mut out).unwrap();
    (serde_json::from_slice(&out).unwrap(), outcome)
}

fn paths(ir: &RequestIr) -> Vec<String> {
    ir.unknown_fields()
        .iter()
        .map(|field| field.path.clone())
        .collect()
}

fn assert_sorted_unique(fields: &[UnknownField]) {
    let mut paths: Vec<&str> = fields.iter().map(|field| field.path.as_str()).collect();
    let sorted = paths.clone();
    paths.sort_unstable();
    paths.dedup();
    assert_eq!(sorted, paths, "paths must be sorted and unique");
}

fn assert_unknown_parity(source: Protocol, target: Protocol, body: &str, expected: &[&str]) {
    let ir = decode(source, body);
    let decoded = paths(&ir);
    assert_eq!(decoded, expected, "{source:?} decode paths");
    assert_sorted_unique(ir.unknown_fields());

    let converted = convert(source, target, body);
    assert_eq!(converted.unknown_fields, ir.unknown_fields());
    assert_eq!(
        converted.losses.count(RequestLoss::UnknownField),
        expected.len() as u32,
        "{source:?} exact loss count"
    );
    let canonical: Value = serde_json::from_slice(&converted.body).unwrap();

    let (view_value, view_outcome) = public_outcome(source, target, body);
    assert_eq!(view_value, canonical, "{source:?} view bytes");
    assert!(
        !view_outcome.direct,
        "{source:?} unknown fields force canonical"
    );
    assert_eq!(view_outcome.unknown_fields, ir.unknown_fields());
    assert_eq!(
        view_outcome.losses.count(RequestLoss::UnknownField),
        expected.len() as u32
    );

    let (one_shot_value, one_shot) = one_shot_outcome(source, target, body);
    assert_eq!(one_shot_value, canonical, "{source:?} one-shot bytes");
    assert!(!one_shot.direct, "{source:?} one-shot canonical");
    assert_eq!(one_shot.unknown_fields, ir.unknown_fields());
    assert_eq!(
        one_shot.losses.count(RequestLoss::UnknownField),
        expected.len() as u32
    );
}

#[test]
fn gemini_strips_unknown_members_at_every_protocol_level() {
    assert_unknown_parity(
        Protocol::Gemini,
        Protocol::Gemini,
        r#"{
            "contents":[
                {"role":"user","parts":[{"text":"q","x_part":1}],"x_content":2}
            ],
            "systemInstruction":{"parts":[{"text":"s","x_sys":3}],"x_system":4},
            "tools":[{"functionDeclarations":[
                {"name":"f","parametersJsonSchema":{"type":"object"},"x_decl":5}
            ],"x_tool":6}],
            "toolConfig":{"functionCallingConfig":{"mode":"AUTO","x_mode":7},"x_config":8},
            "generationConfig":{"maxOutputTokens":8,"x_gen":9,
                "thinkingConfig":{"thinkingBudget":16,"x_think":10}},
            "x_top":11
        }"#,
        &[
            "/contents/0/parts/0/x_part",
            "/contents/0/x_content",
            "/generationConfig/thinkingConfig/x_think",
            "/generationConfig/x_gen",
            "/systemInstruction/parts/0/x_sys",
            "/systemInstruction/x_system",
            "/toolConfig/functionCallingConfig/x_mode",
            "/toolConfig/x_config",
            "/tools/0/functionDeclarations/0/x_decl",
            "/tools/0/x_tool",
            "/x_top",
        ],
    );
}

#[test]
fn ollama_strips_unknown_members_at_every_protocol_level() {
    assert_unknown_parity(
        Protocol::Ollama,
        Protocol::OpenAiChat,
        r#"{
            "model":"wire","stream":false,
            "messages":[
                {"role":"system","content":"s","x_sys":1},
                {"role":"user","content":"q","images":[],"x_user":2},
                {"role":"assistant","content":"a","thinking":"t","tool_calls":[
                    {"id":"c","type":"function",
                     "function":{"name":"f","arguments":"{}","x_fn":3},"x_call":4}
                ],"x_asst":5},
                {"role":"tool","content":"ok","tool_name":"f","tool_call_id":"c","x_toolmsg":6}
            ],
            "tools":[{"type":"function",
                "function":{"name":"f","parameters":{"type":"object"},"x_tool_fn":7},"x_tool":8}],
            "options":{"temperature":0.2,"x_opt":9},
            "x_top":10
        }"#,
        &[
            "/messages/0/x_sys",
            "/messages/1/x_user",
            "/messages/2/tool_calls/0/function/x_fn",
            "/messages/2/tool_calls/0/x_call",
            "/messages/2/x_asst",
            "/messages/3/x_toolmsg",
            "/options/x_opt",
            "/tools/0/function/x_tool_fn",
            "/tools/0/x_tool",
            "/x_top",
        ],
    );
}

fn canonical(
    source: Protocol,
    target: Protocol,
    body: &str,
) -> (Value, sluice_protocol::cross_request::RequestLossCounts) {
    let converted = convert(source, target, body);
    let value = serde_json::from_slice(&converted.body).unwrap();
    (value, converted.losses.counts())
}

fn assert_same_conversion(source: Protocol, target: Protocol, left: &str, right: &str) {
    let (left_value, left_counts) = canonical(source, target, left);
    let (right_value, right_counts) = canonical(source, target, right);
    assert_eq!(left_value, right_value, "{source:?}->{target:?}");
    assert_eq!(left_counts, right_counts, "{source:?}->{target:?} losses");
    assert_eq!(
        left_counts.unknown_field, 0,
        "{source:?}->{target:?} no unknown loss"
    );

    let (left_public, _) = public_outcome(source, target, left);
    let (right_public, _) = public_outcome(source, target, right);
    assert_eq!(left_public, left_value, "{source:?}->{target:?} view");
    assert_eq!(right_public, right_value, "{source:?}->{target:?} view");
    let (left_one_shot, _) = one_shot_outcome(source, target, left);
    let (right_one_shot, _) = one_shot_outcome(source, target, right);
    assert_eq!(left_one_shot, left_value, "{source:?}->{target:?} one-shot");
    assert_eq!(
        right_one_shot, right_value,
        "{source:?}->{target:?} one-shot"
    );
}

#[test]
fn gemini_null_members_match_omitted_members() {
    assert_same_conversion(
        Protocol::Gemini,
        Protocol::OpenAiChat,
        r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}]}"#,
        r#"{
            "cachedContent":null,
            "contents":[null,{"role":null,"parts":[null,{"text":"q"}]}],
            "systemInstruction":null,
            "tools":null,
            "toolConfig":null,
            "generationConfig":null,
            "safetySettings":[null]
        }"#,
    );
}

#[test]
fn ollama_null_members_match_omitted_members() {
    assert_same_conversion(
        Protocol::Ollama,
        Protocol::OpenAiChat,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}]}"#,
        r#"{
            "model":"wire","stream":false,
            "messages":[null,{"role":"user","content":"q","images":null}],
            "tools":null,
            "format":null,
            "options":null,
            "think":null
        }"#,
    );
}

#[test]
fn gemini_future_variants_keep_usable_siblings_and_use_defaults() {
    let baseline = r#"{"contents":[{"role":"user","parts":[{"text":"keep"}]}]}"#;

    assert_same_conversion(
        Protocol::Gemini,
        Protocol::OpenAiChat,
        baseline,
        r#"{"contents":[{"role":"future","parts":[{"text":"skip"}]},{"role":"user","parts":[{"text":"keep"}]}]}"#,
    );
    assert_same_conversion(
        Protocol::Gemini,
        Protocol::OpenAiChat,
        baseline,
        r#"{"contents":[{"role":"user","parts":[{"futurePart":{"text":"skip"}},{"text":"keep"}]}]}"#,
    );
    assert_same_conversion(
        Protocol::Gemini,
        Protocol::OpenAiChat,
        r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}],"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}"#,
        r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}],"toolConfig":{"functionCallingConfig":{"mode":"FUTURE"}}}"#,
    );
    assert_same_conversion(
        Protocol::Gemini,
        Protocol::OpenAiChat,
        baseline,
        r#"{"contents":[{"role":"user","parts":[{"text":"keep"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"future"}}}"#,
    );
    // A future level does not hide a usable budget sibling.
    assert_same_conversion(
        Protocol::Gemini,
        Protocol::Gemini,
        r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":16}}}"#,
        r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"future","thinkingBudget":16}}}"#,
    );
    assert_same_conversion(
        Protocol::Gemini,
        Protocol::OpenAiChat,
        baseline,
        r#"{"contents":[{"role":"user","parts":[{"text":"keep"}]}],"generationConfig":{"responseMimeType":"application/x-future"}}"#,
    );
    assert_same_conversion(
        Protocol::Gemini,
        Protocol::OpenAiChat,
        baseline,
        r#"{"contents":[{"role":"user","parts":[{"text":"keep"}]}],"generationConfig":{"responseModalities":["FUTURE"]}}"#,
    );
}

#[test]
fn ollama_future_variants_keep_usable_siblings_and_use_defaults() {
    let chat_baseline = r#"{"model":"wire","stream":false,"messages":[
        {"role":"user","content":"keep"},
        {"role":"assistant","content":"a","tool_calls":[
            {"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}
        ]},
        {"role":"tool","tool_name":"f","tool_call_id":"c","content":"ok"}
    ],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}"#;

    assert_same_conversion(
        Protocol::Ollama,
        Protocol::OpenAiChat,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"keep"}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"future","content":"skip"},{"role":"user","content":"keep"}]}"#,
    );
    assert_same_conversion(
        Protocol::Ollama,
        Protocol::OpenAiChat,
        chat_baseline,
        r#"{"model":"wire","stream":false,"messages":[
            {"role":"user","content":"keep"},
            {"role":"assistant","content":"a","tool_calls":[
                {"id":"x","type":"future","function":{"name":"skip"}},
                {"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}
            ]},
            {"role":"tool","tool_name":"f","tool_call_id":"c","content":"ok"}
        ],"tools":[
            {"type":"future","function":{"name":"skip"}},
            {"type":"function","function":{"name":"f","parameters":{"type":"object"}}}
        ]}"#,
    );
    assert_same_conversion(
        Protocol::Ollama,
        Protocol::OpenAiChat,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"think":"future"}"#,
    );
    assert_same_conversion(
        Protocol::Ollama,
        Protocol::OpenAiChat,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"format":"yaml"}"#,
    );
}

#[test]
fn future_only_gemini_and_ollama_payloads_fail_with_static_paths() {
    for (source, body, path) in [
        (
            Protocol::Gemini,
            r#"{"contents":[{"role":"SECRET_ROLE","parts":[{"text":"q"}]}]}"#,
            "contents[].role",
        ),
        (
            Protocol::Gemini,
            r#"{"contents":[{"role":"user","parts":[{"SECRET_PART":{"x_SECRET":"SECRET_VALUE"}}]}]}"#,
            "contents[].parts[]",
        ),
        (
            Protocol::Ollama,
            r#"{"model":"wire","stream":false,"messages":[{"role":"SECRET_ROLE","content":"q"}]}"#,
            "messages[].role",
        ),
    ] {
        let (snapshot, stream) = snapshot(source, body);
        let error = decode_request(source, &snapshot, stream).unwrap_err();
        assert_eq!(
            error.conversion(),
            AdapterConversion::Unsupported,
            "{source:?}"
        );
        assert!(
            error.detail().contains(path),
            "{source:?} error must name {path}: {}",
            error.detail()
        );
        for secret in ["SECRET_ROLE", "SECRET_PART", "x_SECRET", "SECRET_VALUE"] {
            assert!(
                !error.detail().contains(secret),
                "{source:?}: {}",
                error.detail()
            );
        }

        let overrides = BodyOverrides::new();
        let (request, _) = options(stream, &overrides);
        let failure =
            convert_request(source, Protocol::OpenAiChat, &snapshot, &request).unwrap_err();
        match failure.error {
            RequestConversionError::UnsupportedFeature {
                field_shaped: false,
                detail,
                ..
            } => {
                assert!(detail.contains(path), "{source:?}: {detail}");
                for secret in ["SECRET_ROLE", "SECRET_PART", "x_SECRET", "SECRET_VALUE"] {
                    assert!(!detail.contains(secret), "{source:?}: {detail}");
                }
            }
            other => panic!("{source:?}: {other:?}"),
        }
    }
}

/// Deterministic unknown-member injection across every Gemini and Ollama
/// structured request layer. Each iteration must produce the baseline body.
#[test]
fn deterministic_future_member_injection_keeps_target_bytes() {
    struct Lcg(u64);
    impl Lcg {
        fn next(&mut self) -> usize {
            self.0 = self
                .0
                .wrapping_mul(6_364_136_223_846_793_005)
                .wrapping_add(1_442_695_040_888_963_407);
            (self.0 >> 33) as usize
        }
    }

    fn insert(value: &mut Value, path: &[&str], key: &str, future: Value) {
        let mut node = value;
        for segment in path {
            node = match segment.parse::<usize>() {
                Ok(index) => &mut node[index],
                Err(_) => &mut node[*segment],
            };
        }
        node.as_object_mut()
            .expect("injection path is an object")
            .insert(key.to_owned(), future);
    }

    let gemini = r#"{"contents":[
        {"role":"user","parts":[{"text":"q"}]},
        {"role":"model","parts":[{"functionCall":{"id":"c","name":"f","args":{}}}]},
        {"role":"user","parts":[{"functionResponse":{"id":"c","name":"f","response":{"output":"ok"}}}]}
    ],"systemInstruction":{"parts":[{"text":"s"}]},"tools":[{"functionDeclarations":[{"name":"f","parametersJsonSchema":{"type":"object"}}]}],"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}},"generationConfig":{"maxOutputTokens":8,"thinkingConfig":{"thinkingBudget":16}}}"#;
    let ollama = r#"{"model":"wire","stream":false,"messages":[
        {"role":"system","content":"s"},
        {"role":"user","content":"q"},
        {"role":"assistant","content":"a","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":{}}}]},
        {"role":"tool","content":"ok","tool_name":"f","tool_call_id":"c"}
    ],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"options":{"temperature":0.2,"num_predict":8},"think":"high"}"#;

    let cases: &[(Protocol, Protocol, &str, &[&[&str]])] = &[
        (
            Protocol::Gemini,
            Protocol::Gemini,
            gemini,
            &[
                &[],
                &["contents", "0"],
                &["contents", "0", "parts", "0"],
                &["contents", "1"],
                &["contents", "1", "parts", "0"],
                &["contents", "1", "parts", "0", "functionCall"],
                &["contents", "2"],
                &["contents", "2", "parts", "0"],
                &["contents", "2", "parts", "0", "functionResponse"],
                &["systemInstruction"],
                &["systemInstruction", "parts", "0"],
                &["tools", "0"],
                &["tools", "0", "functionDeclarations", "0"],
                &["toolConfig"],
                &["toolConfig", "functionCallingConfig"],
                &["generationConfig"],
                &["generationConfig", "thinkingConfig"],
            ],
        ),
        (
            Protocol::Ollama,
            Protocol::OpenAiChat,
            ollama,
            &[
                &[],
                &["messages", "0"],
                &["messages", "1"],
                &["messages", "2"],
                &["messages", "2", "tool_calls", "0"],
                &["messages", "2", "tool_calls", "0", "function"],
                &["messages", "3"],
                &["tools", "0"],
                &["tools", "0", "function"],
                &["options"],
            ],
        ),
    ];

    let futures = [json!("future"), json!(1), json!(true), json!(null)];
    let mut random = Lcg(0x5eed_f00d_1234_5678);
    for (source, target, body, paths) in cases {
        let baseline = canonical(*source, *target, body).0;
        for round in 0..24 {
            let path = paths[random.next() % paths.len()];
            let future = futures[random.next() % futures.len()].clone();
            let mut injected: Value = serde_json::from_str(body).unwrap();
            insert(&mut injected, path, &format!("x_future_{round}"), future);
            let (actual, counts) = canonical(*source, *target, &injected.to_string());
            assert_eq!(actual, baseline, "{source:?}->{target:?} at {path:?}");
            assert_eq!(
                counts.unknown_field, 1,
                "{source:?}->{target:?} at {path:?}"
            );
        }
    }
}

#[test]
fn known_gemini_and_ollama_feature_guards_stay() {
    for (source, body) in [
        (
            Protocol::Gemini,
            r#"{"model":"wire","contents":[{"role":"user","parts":[{"text":"q"}]}]}"#,
        ),
        (
            Protocol::Gemini,
            r#"{"cachedContent":"c1","contents":[{"role":"user","parts":[{"text":"q"}]}]}"#,
        ),
        (
            Protocol::Gemini,
            r#"{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"image/png","fileUri":"https://relay-a.example/a.png"}}]}]}"#,
        ),
        (
            Protocol::Gemini,
            r#"{"contents":[{"role":"user","parts":[{"executableCode":{"code":"x"}}]}]}"#,
        ),
        (
            Protocol::Gemini,
            r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}],"tools":[{"googleSearch":{}}]}"#,
        ),
        (
            Protocol::Gemini,
            r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}],"safetySettings":[{}]}"#,
        ),
        (
            Protocol::Gemini,
            r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}],"generationConfig":{"responseModalities":["IMAGE"]}}"#,
        ),
        (
            Protocol::Gemini,
            r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}],"messages":[]}"#,
        ),
        (
            Protocol::Ollama,
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q","images":["AA"]}]}"#,
        ),
        (
            Protocol::Ollama,
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"tools":[{"type":"web_search"}]}"#,
        ),
        (
            Protocol::Ollama,
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"tools":[{"type":""}]}"#,
        ),
        (
            Protocol::Ollama,
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"contents":[]}"#,
        ),
    ] {
        let (snapshot, stream) = snapshot(source, body);
        assert!(
            decode_request(source, &snapshot, stream).is_err(),
            "{source:?} accepted a known guard: {body}"
        );
    }
}

#[test]
fn malformed_known_gemini_and_ollama_shapes_stay_strict() {
    for body in [
        r#"{"contents":[{"role":"user","parts":7}]}"#,
        r#"{"contents":[{"role":"user","parts":[{"text":7}]}]}"#,
        r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}],"tools":[{"functionDeclarations":[{"name":"f","parameters":[]}]}]}"#,
        r#"{"contents":[{"role":"user","parts":[{"text":"q"}]}],"generationConfig":{"maxOutputTokens":"many"}}"#,
    ] {
        let (snapshot, stream) = snapshot(Protocol::Gemini, body);
        assert!(
            decode_request(Protocol::Gemini, &snapshot, stream).is_err(),
            "Gemini accepted a malformed known member: {body}"
        );
    }
    for body in [
        r#"{"model":"wire","stream":false,"messages":[{"role":"user"}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":7}]}"#,
        r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"q"}],"tools":[{"function":{"name":"f"}}]}"#,
    ] {
        let (snapshot, stream) = snapshot(Protocol::Ollama, body);
        assert!(
            decode_request(Protocol::Ollama, &snapshot, stream).is_err(),
            "Ollama accepted a malformed known member: {body}"
        );
    }
}
