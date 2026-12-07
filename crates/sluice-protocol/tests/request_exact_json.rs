// SPDX-License-Identifier: Apache-2.0

use serde_json::value::RawValue;
use sluice_protocol::cross_request::{convert_request, RequestConversionError, RequestOptions};
use sluice_protocol::{Protocol, RequestSnapshot};

fn convert(
    source: Protocol,
    target: Protocol,
    body: &str,
) -> Result<String, RequestConversionError> {
    let hard_cap = 1 << 20;
    let (snapshot, _, body_stream) =
        RequestSnapshot::parse_selected(body.as_bytes(), source, hard_cap).unwrap();
    let options = RequestOptions {
        model: "wire",
        stream: body_stream,
        body_stream,
        default_max_tokens: Some(32),
        max_tokens_override: None,
        intent: None,
        allow_max_effort: false,
        strict: true,
        chat_reasoning_field: "",
        output_limit: None,
        hard_cap,
        carry: &[],
    };
    convert_request(source, target, &snapshot, &options)
        .map(|out| String::from_utf8(out.body).unwrap())
        .map_err(|failure| failure.error)
}

fn raw_at<'a>(body: &'a str, path: &[&str]) -> &'a str {
    let mut raw = body;
    for member in path {
        raw = if raw.trim_start().starts_with('[') {
            serde_json::from_str::<Vec<&RawValue>>(raw).unwrap()[member.parse::<usize>().unwrap()]
                .get()
        } else {
            serde_json::from_str::<std::collections::BTreeMap<String, &RawValue>>(raw).unwrap()
                [*member]
                .get()
        };
    }
    raw
}

const INTEGER: &str = "1234567890123456789012345";
const DECIMAL: &str = "0.1000000000000000000001";

#[test]
fn chat_string_arguments_and_decimal_sampling_reach_an_object_target_exactly() {
    let input = r#"{"model":"a","temperature":0.1000000000000000000001,"messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"n\":1234567890123456789012345,\"d\":0.1000000000000000000001}"}}]},{"role":"tool","tool_call_id":"c","content":"ok"}]}"#;
    let out = convert(Protocol::OpenAiChat, Protocol::AnthropicMessages, input).unwrap();
    let arguments = raw_at(&out, &["messages", "0", "content", "0", "input"]);
    assert_eq!(raw_at(arguments, &["n"]), INTEGER);
    assert_eq!(raw_at(arguments, &["d"]), DECIMAL);
    assert_eq!(raw_at(&out, &["temperature"]), DECIMAL);
}

#[test]
fn object_arguments_reach_a_string_target_and_a_second_object_target_exactly() {
    let input = r#"{"model":"a","max_tokens":32,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"f","input":{"n":1234567890123456789012345,"d":0.1000000000000000000001}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"ok"}]}]}"#;
    let out = convert(
        Protocol::AnthropicMessages,
        Protocol::OpenAiResponses,
        input,
    )
    .unwrap();
    let arguments: String =
        serde_json::from_str(raw_at(&out, &["input", "0", "arguments"])).unwrap();
    assert_eq!(raw_at(&arguments, &["n"]), INTEGER);
    assert_eq!(raw_at(&arguments, &["d"]), DECIMAL);
    let out = convert(Protocol::AnthropicMessages, Protocol::Gemini, input).unwrap();
    let arguments = raw_at(
        &out,
        &["contents", "0", "parts", "0", "functionCall", "args"],
    );
    assert_eq!(raw_at(arguments, &["n"]), INTEGER);
    assert_eq!(raw_at(arguments, &["d"]), DECIMAL);
}

#[test]
fn openai_tool_and_response_schemas_and_metadata_keep_numeric_tokens() {
    let input = r#"{"model":"a","messages":[{"role":"user","content":"x"}],"top_p":1.00000e-900,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"n":{"minimum":1234567890123456789012345}}}}}],"response_format":{"type":"json_schema","json_schema":{"name":"result","schema":{"type":"object","properties":{"d":{"minimum":0.1000000000000000000001}}}}},"metadata":{"n":1234567890123456789012345,"d":0.1000000000000000000001}}"#;
    let out = convert(Protocol::OpenAiChat, Protocol::OpenAiResponses, input).unwrap();
    assert_eq!(raw_at(&out, &["top_p"]), "1.00000e-900");
    assert_eq!(
        raw_at(
            &out,
            &["tools", "0", "parameters", "properties", "n", "minimum"]
        ),
        INTEGER
    );
    assert_eq!(
        raw_at(
            &out,
            &["text", "format", "schema", "properties", "d", "minimum"]
        ),
        DECIMAL
    );
    assert_eq!(raw_at(&out, &["metadata", "n"]), INTEGER);
    assert_eq!(raw_at(&out, &["metadata", "d"]), DECIMAL);
}

#[test]
fn gemini_normalizes_openapi_types_without_rounding_schema_or_sampling() {
    let input = r#"{"contents":[{"parts":[{"text":"x"}]}],"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"OBJECT","properties":{"n":{"type":"INTEGER","minimum":1234567890123456789012345}}}}]}],"generationConfig":{"temperature":0.1000000000000000000001,"responseMimeType":"application/json","responseSchema":{"type":"OBJECT","properties":{"d":{"type":"NUMBER","minimum":0.1000000000000000000001}}}}}"#;
    let out = convert(Protocol::Gemini, Protocol::OpenAiChat, input).unwrap();
    let tool = raw_at(
        &out,
        &["tools", "0", "function", "parameters", "properties", "n"],
    );
    let format = raw_at(
        &out,
        &[
            "response_format",
            "json_schema",
            "schema",
            "properties",
            "d",
        ],
    );
    assert_eq!(raw_at(tool, &["type"]), r#""integer""#);
    assert_eq!(raw_at(tool, &["minimum"]), INTEGER);
    assert_eq!(raw_at(format, &["type"]), r#""number""#);
    assert_eq!(raw_at(format, &["minimum"]), DECIMAL);
    assert_eq!(raw_at(&out, &["temperature"]), DECIMAL);
}

#[test]
fn exact_number_support_does_not_relax_integer_fields() {
    for value in [INTEGER, "3.0", "3e0", r#""3""#] {
        let input = format!(
            r#"{{"model":"a","messages":[{{"role":"user","content":"x"}}],"max_tokens":{value}}}"#
        );
        assert_eq!(
            convert(Protocol::OpenAiChat, Protocol::OpenAiResponses, &input),
            Err(RequestConversionError::InvalidBody)
        );
    }
}

#[test]
fn real_large_unsigned_tokens_cannot_collide_with_numeric_handles() {
    let input = r#"{"model":"a","temperature":-0,"messages":[{"role":"user","content":"x"}],"metadata":{"numbers":[9223372036854775808,18446744073709551615,1e+1000,-0]}}"#;
    let out = convert(Protocol::OpenAiChat, Protocol::OpenAiResponses, input).unwrap();
    let metadata = raw_at(&out, &["metadata", "numbers"]);
    for (index, token) in [
        "9223372036854775808",
        "18446744073709551615",
        "1e+1000",
        "-0",
    ]
    .into_iter()
    .enumerate()
    {
        assert_eq!(raw_at(metadata, &[&index.to_string()]), token);
    }
    assert_eq!(raw_at(&out, &["temperature"]), "-0");
}

#[test]
fn ollama_object_and_string_arguments_preserve_their_tokens() {
    for args in [
        r#"{"n":1234567890123456789012345,"d":0.1000000000000000000001}"#,
        r#""  {\"n\":1234567890123456789012345, \"d\":0.1000000000000000000001}  ""#,
    ] {
        let input = format!(
            r#"{{"model":"a","stream":false,"options":{{"seed":-0,"temperature":{DECIMAL}}},"messages":[{{"role":"assistant","tool_calls":[{{"id":"c","function":{{"name":"f","arguments":{args}}}}}]}},{{"role":"tool","tool_call_id":"c","content":"ok"}}]}}"#
        );
        let out = convert(Protocol::Ollama, Protocol::OpenAiChat, &input).unwrap();
        let text: String = serde_json::from_str(raw_at(
            &out,
            &["messages", "0", "tool_calls", "0", "function", "arguments"],
        ))
        .unwrap();
        if args.starts_with('"') {
            assert_eq!(text, serde_json::from_str::<String>(args).unwrap());
        }
        assert_eq!(raw_at(&text, &["n"]), INTEGER);
        assert_eq!(raw_at(&text, &["d"]), DECIMAL);
        assert_eq!(raw_at(&out, &["seed"]), "0");
        assert_eq!(raw_at(&out, &["temperature"]), DECIMAL);
    }
}
