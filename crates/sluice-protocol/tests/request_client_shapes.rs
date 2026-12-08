// SPDX-License-Identifier: Apache-2.0
//! Canonical request-shape oracle for representative official client bodies.
//!
//! Every body here is synthetic: model `wire`, made-up text and cache IDs.
//! The test pins the unchanged `decode_request` admission outcome and the
//! unchanged `convert_request` target outcome, and compares the public
//! `RequestView`/`prepare` path against that oracle. `fixtures()` is the
//! reusable table; the public path assertion is additive, not an oracle edit.
//!
//! Source refusals pin the admission category because the gateway admits a
//! body once before conversion. Accepted sources are then converted to both
//! other conversation protocols; a target that cannot spell a source control
//! is pinned as a typed target refusal, not as an invalid source.

use serde_json::{json, Value};
use sluice_protocol::adapter::AdapterConversion;
use sluice_protocol::cross_request::{
    convert_request, decode_request, ConvertedRequest, PublicRequestOptions,
    RequestConversionError, RequestFormatKind, RequestIr, RequestOptions, RequestPart,
    RequestReasoning, RequestToolChoice, RequestView,
};
use sluice_protocol::snapshot::{BodyOverrides, RequestSnapshot, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::Protocol;

const MODEL: &str = "wire";
const DEFAULT_MAX_TOKENS: i64 = 4096;
const HARD_CAP: usize = 1 << 20;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Group {
    ClaudeCode,
    AnthropicSdk,
    Codex,
    OpenAiNode,
    OpenAiSdk,
}

#[allow(dead_code)] // The table keeps the full vocabulary for later reuse.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum ExpectedReasoning {
    Adaptive,
    Budget(i64),
    Effort(&'static str),
    Disabled,
}

#[allow(dead_code)] // The table keeps the full vocabulary for later reuse.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum ExpectedChoice {
    Auto,
    None,
    Required,
    Tool(&'static str),
}

#[derive(Default)]
struct SourceExpectation {
    max_tokens: Option<i64>,
    reasoning: Option<ExpectedReasoning>,
    tools: Vec<&'static str>,
    tool_choice: Option<ExpectedChoice>,
    stop: Vec<&'static str>,
    prompt_cache_key: Option<&'static str>,
    client_metadata: bool,
    metadata: bool,
    response_format: Option<RequestFormatKind>,
    verbosity: Option<&'static str>,
    store: Option<bool>,
    include_encrypted: bool,
    user: Option<&'static str>,
    tool_error: Option<bool>,
}

struct Fixture {
    name: &'static str,
    group: Group,
    source: Protocol,
    body: &'static str,
    source_expect: SourceExpectation,
    refusal: Option<RefusalExpectation>,
    targets: Vec<TargetExpectation>,
}

struct RefusalExpectation {
    conversion: AdapterConversion,
    field: Option<&'static str>,
    invalid_admission: bool,
}

struct TargetExpectation {
    target: Protocol,
    outcome: TargetOutcome,
}

enum TargetOutcome {
    Accept(Vec<Probe>),
    Unsupported,
}

struct Probe {
    path: &'static str,
    expected: Option<Value>,
}

fn probe(path: &'static str, expected: Value) -> Probe {
    Probe {
        path,
        expected: Some(expected),
    }
}

fn absent(path: &'static str) -> Probe {
    Probe {
        path,
        expected: None,
    }
}

fn accepted_target(target: Protocol, probes: Vec<Probe>) -> TargetExpectation {
    TargetExpectation {
        target,
        outcome: TargetOutcome::Accept(probes),
    }
}

fn unsupported_target(target: Protocol) -> TargetExpectation {
    TargetExpectation {
        target,
        outcome: TargetOutcome::Unsupported,
    }
}

fn accepted(
    name: &'static str,
    group: Group,
    source: Protocol,
    body: &'static str,
    source_expect: SourceExpectation,
    targets: Vec<TargetExpectation>,
) -> Fixture {
    Fixture {
        name,
        group,
        source,
        body,
        source_expect,
        refusal: None,
        targets,
    }
}

fn refused(
    name: &'static str,
    group: Group,
    source: Protocol,
    body: &'static str,
    conversion: AdapterConversion,
    field: Option<&'static str>,
    invalid_admission: bool,
) -> Fixture {
    Fixture {
        name,
        group,
        source,
        body,
        source_expect: SourceExpectation::default(),
        refusal: Some(RefusalExpectation {
            conversion,
            field,
            invalid_admission,
        }),
        targets: Vec::new(),
    }
}

/// The reusable fixture table for a later direct/view integration test.
///
/// Keep the bodies and expectations here; copy or promote this table rather
/// than editing the public path's expectations into it.
fn fixtures() -> Vec<Fixture> {
    vec![
        // Claude Code sends the Anthropic Messages wire. The canonical codec
        // accepts adaptive effort, plain client tools, the tool-choice set and
        // stop sequences, but not the caching/user metadata shape below.
        accepted(
            "claude-code/adaptive-effort-tools",
            Group::ClaudeCode,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":true,"max_tokens":1024,"system":[{"type":"text","text":"Synthetic system."}],"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"tools":[{"name":"lookup","description":"Look up a synthetic record.","input_schema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}}],"tool_choice":{"type":"any"},"messages":[{"role":"user","content":[{"type":"text","text":"Synthetic question."}]}]}"#,
            SourceExpectation {
                max_tokens: Some(1024),
                reasoning: Some(ExpectedReasoning::Effort("high")),
                tools: vec!["lookup"],
                tool_choice: Some(ExpectedChoice::Required),
                ..SourceExpectation::default()
            },
            vec![
                accepted_target(
                    Protocol::OpenAiChat,
                    vec![
                        probe("messages.0.role", json!("system")),
                        probe("messages.0.content", json!("Synthetic system.")),
                        probe("messages.1.role", json!("user")),
                        probe("tools.0.function.name", json!("lookup")),
                        probe("tool_choice", json!("required")),
                        probe("max_tokens", json!(1024)),
                        probe("reasoning_effort", json!("high")),
                        probe("stream", json!(true)),
                        probe("stream_options.include_usage", json!(true)),
                    ],
                ),
                accepted_target(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("instructions", json!("Synthetic system.")),
                        probe("input.0.role", json!("user")),
                        probe("tools.0.name", json!("lookup")),
                        probe("tool_choice", json!("required")),
                        probe("max_output_tokens", json!(1024)),
                        probe("reasoning.effort", json!("high")),
                        probe("store", json!(false)),
                        probe("stream", json!(true)),
                    ],
                ),
            ],
        ),
        accepted(
            "claude-code/stop-sequences",
            Group::ClaudeCode,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":64,"stop_sequences":["END"],"messages":[{"role":"user","content":"Synthetic question."}]}"#,
            SourceExpectation {
                max_tokens: Some(64),
                stop: vec!["END"],
                ..SourceExpectation::default()
            },
            vec![
                accepted_target(
                    Protocol::OpenAiChat,
                    vec![
                        probe("stop", json!(["END"])),
                        probe("max_tokens", json!(64)),
                        probe("stream", json!(false)),
                    ],
                ),
                // Responses has no stop-sequence control: the source is valid,
                // but this target combination is unsupported.
                unsupported_target(Protocol::OpenAiResponses),
            ],
        ),
        accepted(
            "claude-code/tool-result-is-error",
            Group::ClaudeCode,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"Use the synthetic tool."},{"role":"assistant","content":[{"type":"tool_use","id":"call_wire_1","name":"lookup","input":{"id":"r1"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_wire_1","content":"not found","is_error":true}]}]}"#,
            SourceExpectation {
                max_tokens: Some(64),
                tools: Vec::new(),
                tool_error: Some(true),
                ..SourceExpectation::default()
            },
            vec![
                // Chat has no exact spelling for a failed tool result.
                unsupported_target(Protocol::OpenAiChat),
                // Responses keeps the result text but has no is_error member;
                // the canonical converter currently drops the flag.
                accepted_target(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("input.1.type", json!("function_call")),
                        probe("input.1.call_id", json!("call_wire_1")),
                        probe("input.2.type", json!("function_call_output")),
                        probe("input.2.call_id", json!("call_wire_1")),
                        probe("input.2.output", json!("not found")),
                        absent("input.2.is_error"),
                    ],
                ),
            ],
        ),
        // AI SDK Anthropic wrapper spellings: string system, adaptive effort,
        // auto choice with disable_parallel_tool_use=false.
        accepted(
            "ai-sdk-anthropic/adaptive-effort",
            Group::AnthropicSdk,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","stream":true,"max_tokens":2048,"system":"Synthetic system.","thinking":{"type":"adaptive"},"output_config":{"effort":"medium"},"tools":[{"name":"lookup","description":"Look up a synthetic record.","input_schema":{"type":"object","properties":{"id":{"type":"string"}}}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":false},"messages":[{"role":"user","content":[{"type":"text","text":"Synthetic question."}]}]}"#,
            SourceExpectation {
                max_tokens: Some(2048),
                reasoning: Some(ExpectedReasoning::Effort("medium")),
                tools: vec!["lookup"],
                tool_choice: Some(ExpectedChoice::Auto),
                ..SourceExpectation::default()
            },
            vec![
                accepted_target(
                    Protocol::OpenAiChat,
                    vec![
                        probe("messages.0.role", json!("system")),
                        probe("messages.0.content", json!("Synthetic system.")),
                        probe("tool_choice", json!("auto")),
                        probe("parallel_tool_calls", json!(true)),
                        probe("max_tokens", json!(2048)),
                        probe("reasoning_effort", json!("medium")),
                    ],
                ),
                accepted_target(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("instructions", json!("Synthetic system.")),
                        probe("tool_choice", json!("auto")),
                        probe("parallel_tool_calls", json!(true)),
                        probe("max_output_tokens", json!(2048)),
                        probe("reasoning.effort", json!("medium")),
                    ],
                ),
            ],
        ),
        // Codex rust-v0.134.0 function-tool request with its native metadata,
        // reasoning/include and text controls.
        accepted(
            "codex/function-tools-metadata",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":true,"instructions":"Synthetic system.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Synthetic question."}]},{"type":"function_call","call_id":"call_wire_1","name":"lookup","arguments":"{\"id\":\"r1\"}"},{"type":"function_call_output","call_id":"call_wire_1","output":"found"}],"tools":[{"type":"function","name":"lookup","description":"Look up a synthetic record.","parameters":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]},"strict":false}],"tool_choice":"auto","parallel_tool_calls":true,"reasoning":{"effort":"high","summary":"auto"},"include":["reasoning.encrypted_content"],"text":{"verbosity":"low"},"prompt_cache_key":"synthetic-cache","client_metadata":{"synthetic_client":"install-0001"},"store":false,"max_output_tokens":1024}"#,
            SourceExpectation {
                max_tokens: Some(1024),
                reasoning: Some(ExpectedReasoning::Effort("high")),
                tools: vec!["lookup"],
                tool_choice: Some(ExpectedChoice::Auto),
                prompt_cache_key: Some("synthetic-cache"),
                client_metadata: true,
                verbosity: Some("low"),
                store: Some(false),
                include_encrypted: true,
                ..SourceExpectation::default()
            },
            vec![
                accepted_target(
                    Protocol::OpenAiChat,
                    vec![
                        probe("messages.0.role", json!("system")),
                        probe("messages.0.content", json!("Synthetic system.")),
                        probe("tools.0.function.name", json!("lookup")),
                        probe("tool_choice", json!("auto")),
                        probe("parallel_tool_calls", json!(true)),
                        probe("max_tokens", json!(1024)),
                        probe("reasoning_effort", json!("high")),
                        probe("verbosity", json!("low")),
                        probe("prompt_cache_key", json!("synthetic-cache")),
                        probe("store", json!(false)),
                        probe("stream", json!(true)),
                        probe("stream_options.include_usage", json!(true)),
                        absent("client_metadata"),
                        absent("include"),
                        absent("reasoning.summary"),
                    ],
                ),
                accepted_target(
                    Protocol::AnthropicMessages,
                    vec![
                        probe("system", json!("Synthetic system.")),
                        probe("max_tokens", json!(1024)),
                        probe("thinking.type", json!("adaptive")),
                        probe("output_config.effort", json!("high")),
                        probe("tools.0.name", json!("lookup")),
                        probe("tool_choice.type", json!("auto")),
                        absent("prompt_cache_key"),
                        absent("client_metadata"),
                        absent("include"),
                        absent("reasoning.summary"),
                        absent("verbosity"),
                        probe("stream", json!(true)),
                    ],
                ),
            ],
        ),
        // Codex rust-v0.134.0 text.format uses the flat Responses spelling
        // (`type` beside `name`/`schema`/`strict`). The canonical decoder
        // currently accepts only the Chat-style nested spelling for
        // json_schema, so this official source shape is refused.
        refused(
            "codex/text-json-schema",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":"Synthetic question.","text":{"format":{"type":"json_schema","strict":true,"schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]},"name":"synthetic_result"}}}"#,
            AdapterConversion::Unsupported,
            None,
            false,
        ),
        // OpenAI Node v7.71.0 Chat request options accepted by the canonical
        // Chat source.
        accepted(
            "openai-node/chat-tools-metadata",
            Group::OpenAiNode,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"messages":[{"role":"system","content":"Synthetic system."},{"role":"user","content":"Synthetic question."}],"max_completion_tokens":512,"response_format":{"type":"text"},"tools":[{"type":"function","function":{"name":"lookup","description":"Look up a synthetic record.","parameters":{"type":"object","properties":{"id":{"type":"string"}}},"strict":false}}],"tool_choice":{"type":"function","function":{"name":"lookup"}},"parallel_tool_calls":true,"reasoning_effort":"high","verbosity":"low","prompt_cache_key":"synthetic-cache","safety_identifier":"synthetic-safety","user":"user-wire-1","metadata":{"synthetic":"value"},"service_tier":"flex","store":false}"#,
            SourceExpectation {
                max_tokens: Some(512),
                reasoning: Some(ExpectedReasoning::Effort("high")),
                tools: vec!["lookup"],
                tool_choice: Some(ExpectedChoice::Tool("lookup")),
                prompt_cache_key: Some("synthetic-cache"),
                metadata: true,
                response_format: Some(RequestFormatKind::Text),
                verbosity: Some("low"),
                store: Some(false),
                user: Some("user-wire-1"),
                ..SourceExpectation::default()
            },
            vec![
                accepted_target(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("instructions", json!("Synthetic system.")),
                        probe("tools.0.name", json!("lookup")),
                        probe("tool_choice.type", json!("function")),
                        probe("tool_choice.name", json!("lookup")),
                        probe("parallel_tool_calls", json!(true)),
                        probe("max_output_tokens", json!(512)),
                        probe("reasoning.effort", json!("high")),
                        probe("text.verbosity", json!("low")),
                        probe("text.format.type", json!("text")),
                        probe("prompt_cache_key", json!("synthetic-cache")),
                        probe("safety_identifier", json!("synthetic-safety")),
                        probe("user", json!("user-wire-1")),
                        probe("metadata.synthetic", json!("value")),
                        probe("service_tier", json!("flex")),
                        probe("store", json!(false)),
                    ],
                ),
                accepted_target(
                    Protocol::AnthropicMessages,
                    vec![
                        probe("system", json!("Synthetic system.")),
                        probe("max_tokens", json!(512)),
                        probe("tools.0.name", json!("lookup")),
                        probe("tool_choice.type", json!("tool")),
                        probe("tool_choice.name", json!("lookup")),
                        probe("thinking.type", json!("adaptive")),
                        probe("output_config.effort", json!("high")),
                        absent("metadata"),
                        absent("prompt_cache_key"),
                        absent("stream_options"),
                    ],
                ),
            ],
        ),
        accepted(
            "openai-node/json-schema",
            Group::OpenAiNode,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"messages":[{"role":"user","content":"Synthetic question."}],"response_format":{"type":"json_schema","json_schema":{"name":"synthetic_result","description":"Synthetic result.","schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]},"strict":true}}}"#,
            SourceExpectation {
                response_format: Some(RequestFormatKind::JsonSchema),
                ..SourceExpectation::default()
            },
            vec![
                accepted_target(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("text.format.type", json!("json_schema")),
                        probe("text.format.name", json!("synthetic_result")),
                        probe("text.format.strict", json!(true)),
                        probe("text.format.schema.type", json!("object")),
                    ],
                ),
                unsupported_target(Protocol::AnthropicMessages),
            ],
        ),
        accepted(
            "openai-node/stop",
            Group::OpenAiNode,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"Synthetic question."}],"stop":["END"]}"#,
            SourceExpectation {
                max_tokens: Some(64),
                stop: vec!["END"],
                ..SourceExpectation::default()
            },
            vec![
                accepted_target(
                    Protocol::AnthropicMessages,
                    vec![
                        probe("stop_sequences", json!(["END"])),
                        probe("max_tokens", json!(64)),
                    ],
                ),
                unsupported_target(Protocol::OpenAiResponses),
            ],
        ),
        // AI SDK OpenAI wrapper request options that fit the canonical Chat
        // subset. The wrapper's prompt-cache retention/options fields are
        // refused separately below.
        accepted(
            "ai-sdk-openai/chat-options",
            Group::OpenAiSdk,
            Protocol::OpenAiChat,
            r#"{"model":"wire","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"developer","content":"Synthetic system."},{"role":"user","content":"Synthetic question."}],"max_completion_tokens":256,"tools":[{"type":"function","function":{"name":"lookup","description":"Look up a synthetic record.","parameters":{"type":"object","properties":{"id":{"type":"string"}}}}}],"tool_choice":"auto","parallel_tool_calls":true,"metadata":{"synthetic":"sdk"},"reasoning_effort":"medium","verbosity":"medium","prompt_cache_key":"synthetic-sdk-cache","safety_identifier":"synthetic-sdk-safety","service_tier":"auto","store":false,"user":"user-wire-1"}"#,
            SourceExpectation {
                max_tokens: Some(256),
                reasoning: Some(ExpectedReasoning::Effort("medium")),
                tools: vec!["lookup"],
                tool_choice: Some(ExpectedChoice::Auto),
                prompt_cache_key: Some("synthetic-sdk-cache"),
                metadata: true,
                verbosity: Some("medium"),
                store: Some(false),
                user: Some("user-wire-1"),
                ..SourceExpectation::default()
            },
            vec![
                accepted_target(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("instructions", json!("Synthetic system.")),
                        probe("tools.0.name", json!("lookup")),
                        probe("tool_choice", json!("auto")),
                        probe("parallel_tool_calls", json!(true)),
                        probe("max_output_tokens", json!(256)),
                        probe("reasoning.effort", json!("medium")),
                        probe("text.verbosity", json!("medium")),
                        probe("prompt_cache_key", json!("synthetic-sdk-cache")),
                        probe("safety_identifier", json!("synthetic-sdk-safety")),
                        probe("user", json!("user-wire-1")),
                        probe("metadata.synthetic", json!("sdk")),
                        probe("service_tier", json!("auto")),
                        probe("store", json!(false)),
                        probe("stream", json!(true)),
                    ],
                ),
                accepted_target(
                    Protocol::AnthropicMessages,
                    vec![
                        probe("system", json!("Synthetic system.")),
                        probe("max_tokens", json!(256)),
                        probe("tools.0.name", json!("lookup")),
                        probe("tool_choice.type", json!("auto")),
                        probe("thinking.type", json!("adaptive")),
                        probe("output_config.effort", json!("medium")),
                        probe("stream", json!(true)),
                        absent("metadata"),
                        absent("prompt_cache_key"),
                        absent("safety_identifier"),
                        absent("user"),
                        absent("store"),
                    ],
                ),
            ],
        ),
        // Claude Code caching and user metadata are outside the canonical
        // Messages subset; the gateway rejects rather than forwarding lossy.
        refused(
            "claude-code/cache-control",
            Group::ClaudeCode,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"Synthetic question.","cache_control":{"type":"ephemeral"}}]}]}"#,
            AdapterConversion::Unsupported,
            None,
            false,
        ),
        refused(
            "claude-code/metadata-user-id",
            Group::ClaudeCode,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":64,"metadata":{"user_id":"user-wire-1"},"messages":[{"role":"user","content":"Synthetic question."}]}"#,
            AdapterConversion::Unsupported,
            None,
            false,
        ),
        refused(
            "claude-code/mid-conversation-system",
            Group::ClaudeCode,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":64,"messages":[{"role":"user","content":"Synthetic question."},{"role":"system","content":"Synthetic reminder."}]}"#,
            AdapterConversion::Unsupported,
            None,
            false,
        ),
        refused(
            "ai-sdk-anthropic/output-config-format",
            Group::AnthropicSdk,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":64,"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}},"messages":[{"role":"user","content":"Synthetic question."}]}"#,
            AdapterConversion::Unsupported,
            None,
            false,
        ),
        // Codex v0.134.0 can emit namespace tools and compaction/reference
        // items; the canonical stateless subset refuses them.
        refused(
            "codex/namespace-tool",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":"Synthetic question.","tools":[{"type":"namespace","name":"synthetic_namespace","description":"Synthetic namespace.","tools":[]}]}"#,
            AdapterConversion::UnsupportedField,
            Some("tools"),
            false,
        ),
        refused(
            "codex/input-item-reference",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"item_reference","id":"synthetic-item"},{"role":"user","content":"Synthetic question."}]}"#,
            AdapterConversion::Invalid,
            None,
            true,
        ),
        refused(
            "codex/top-level-item-reference",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","item_reference":"synthetic-item","input":"Synthetic question."}"#,
            AdapterConversion::Invalid,
            None,
            true,
        ),
        refused(
            "codex/namespace-input-item",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"namespace","name":"synthetic_namespace"},{"role":"user","content":"Synthetic question."}]}"#,
            AdapterConversion::Unsupported,
            None,
            true,
        ),
        refused(
            "codex/compaction-input-item",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"compaction","encrypted_content":"synthetic-ciphertext"},{"role":"user","content":"Synthetic question."}]}"#,
            AdapterConversion::Unsupported,
            None,
            true,
        ),
        // Fields emitted by the versioned OpenAI-compatible SDKs but outside
        // the canonical Chat subset. Unknown top-level keys stay anonymous.
        refused(
            "openai-node/prompt-cache-options",
            Group::OpenAiNode,
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"Synthetic question."}],"prompt_cache_options":{"mode":"explicit"}}"#,
            AdapterConversion::UnsupportedField,
            None,
            false,
        ),
        refused(
            "openai-node/web-search-options",
            Group::OpenAiNode,
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"Synthetic question."}],"web_search_options":{}}"#,
            AdapterConversion::UnsupportedField,
            None,
            false,
        ),
        refused(
            "ai-sdk-openai/prompt-cache-retention",
            Group::OpenAiSdk,
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"Synthetic question."}],"prompt_cache_retention":"24h"}"#,
            AdapterConversion::UnsupportedField,
            None,
            false,
        ),
    ]
}

fn snapshot<'a>(source: Protocol, body: &'a str) -> (RequestSnapshot<'a>, bool) {
    let (snapshot, _, stream) = RequestSnapshot::parse_selected(body.as_bytes(), source, HARD_CAP)
        .unwrap_or_else(|error| panic!("{source:?} fixture did not parse: {error}"));
    (snapshot, stream)
}

fn decode(source: Protocol, body: &str) -> Result<RequestIr, sluice_protocol::AdapterError> {
    let (snapshot, stream) = snapshot(source, body);
    decode_request(source, &snapshot, stream)
}

fn source_intent(expected: &SourceExpectation) -> Option<RequestReasoning> {
    match expected.reasoning? {
        ExpectedReasoning::Adaptive => Some(RequestReasoning::Adaptive),
        ExpectedReasoning::Budget(budget) => Some(RequestReasoning::Budget(budget)),
        ExpectedReasoning::Effort(effort) => Some(RequestReasoning::Effort(effort.to_owned())),
        ExpectedReasoning::Disabled => Some(RequestReasoning::Disabled),
    }
}

fn convert_outcome(
    source: Protocol,
    target: Protocol,
    body: &str,
    intent: Option<RequestReasoning>,
) -> Result<ConvertedRequest, RequestConversionError> {
    let (snapshot, stream) = snapshot(source, body);
    let options = RequestOptions {
        model: MODEL,
        stream,
        body_stream: stream,
        default_max_tokens: Some(DEFAULT_MAX_TOKENS),
        max_tokens_override: None,
        intent,
        allow_max_effort: false,
        strict: true,
        chat_reasoning_field: "",
        output_limit: None,
        hard_cap: HARD_CAP,
        carry: &[],
    };
    convert_request(source, target, &snapshot, &options).map_err(|failure| failure.error)
}

fn convert(
    source: Protocol,
    target: Protocol,
    body: &str,
    intent: Option<RequestReasoning>,
) -> Result<Value, RequestConversionError> {
    convert_outcome(source, target, body, intent)
        .map(|converted| serde_json::from_slice(&converted.body).expect("converted JSON"))
}

fn reasoning_matches(expected: ExpectedReasoning, actual: Option<&RequestReasoning>) -> bool {
    match (expected, actual) {
        (ExpectedReasoning::Adaptive, Some(RequestReasoning::Adaptive)) => true,
        (ExpectedReasoning::Budget(want), Some(RequestReasoning::Budget(got))) => want == *got,
        (ExpectedReasoning::Effort(want), Some(RequestReasoning::Effort(got))) => want == got,
        (ExpectedReasoning::Disabled, Some(RequestReasoning::Disabled)) => true,
        _ => false,
    }
}

fn choice_matches(expected: ExpectedChoice, actual: Option<&RequestToolChoice>) -> bool {
    match (expected, actual) {
        (ExpectedChoice::Auto, Some(RequestToolChoice::Auto)) => true,
        (ExpectedChoice::None, Some(RequestToolChoice::None)) => true,
        (ExpectedChoice::Required, Some(RequestToolChoice::Required)) => true,
        (ExpectedChoice::Tool(want), Some(RequestToolChoice::Tool(got))) => want == got,
        _ => false,
    }
}

fn check_source(fixture: &Fixture, ir: &RequestIr, stream: bool) {
    let expected = &fixture.source_expect;
    assert_eq!(ir.model, MODEL, "{}: model", fixture.name);
    assert_eq!(ir.stream, stream, "{}: stream", fixture.name);
    assert!(!ir.messages.is_empty(), "{}: no messages", fixture.name);
    assert_eq!(
        ir.max_tokens, expected.max_tokens,
        "{}: max_tokens",
        fixture.name
    );
    if let Some(reasoning) = expected.reasoning {
        assert!(
            reasoning_matches(reasoning, ir.reasoning.as_ref()),
            "{}: reasoning {:?}",
            fixture.name,
            ir.reasoning
        );
    }
    let tools: Vec<&str> = ir.tools.iter().map(|tool| tool.name.as_str()).collect();
    assert_eq!(tools, expected.tools, "{}: tools", fixture.name);
    if let Some(choice) = expected.tool_choice {
        assert!(
            choice_matches(choice, ir.tool_choice.as_ref()),
            "{}: tool choice {:?}",
            fixture.name,
            ir.tool_choice
        );
    }
    let stop: Vec<&str> = ir.stop.iter().map(String::as_str).collect();
    assert_eq!(stop, expected.stop, "{}: stop", fixture.name);
    assert_eq!(
        ir.prompt_cache_key.as_deref(),
        expected.prompt_cache_key,
        "{}: prompt_cache_key",
        fixture.name
    );
    assert_eq!(
        ir.client_metadata.is_some(),
        expected.client_metadata,
        "{}: client_metadata",
        fixture.name
    );
    assert_eq!(
        ir.metadata.is_some(),
        expected.metadata,
        "{}: metadata",
        fixture.name
    );
    assert_eq!(
        ir.response_format.as_ref().map(|format| format.kind),
        expected.response_format,
        "{}: response_format",
        fixture.name
    );
    assert_eq!(
        ir.verbosity.as_deref(),
        expected.verbosity,
        "{}: verbosity",
        fixture.name
    );
    assert_eq!(ir.store, expected.store, "{}: store", fixture.name);
    assert_eq!(
        ir.include_encrypted, expected.include_encrypted,
        "{}: include_encrypted",
        fixture.name
    );
    assert_eq!(ir.user.as_deref(), expected.user, "{}: user", fixture.name);
    if let Some(tool_error) = expected.tool_error {
        let found = ir.messages.iter().flat_map(|message| &message.parts).any(
            |part| matches!(part, RequestPart::ToolResult(result) if result.is_error == tool_error),
        );
        assert!(found, "{}: tool result is_error={tool_error}", fixture.name);
    }
}

fn resolve<'a>(value: &'a Value, path: &str) -> Option<&'a Value> {
    let mut current = value;
    for segment in path.split('.') {
        current = match current {
            Value::Object(map) => map.get(segment)?,
            Value::Array(items) => items.get(segment.parse::<usize>().ok()?)?,
            _ => return None,
        };
    }
    Some(current)
}

fn check_probe(fixture: &str, target: Protocol, value: &Value, probe: &Probe) {
    match &probe.expected {
        Some(expected) => assert_eq!(
            resolve(value, probe.path),
            Some(expected),
            "{} -> {}: {}",
            fixture,
            target.as_str(),
            probe.path
        ),
        None => assert!(
            resolve(value, probe.path).is_none(),
            "{} -> {}: {} must be absent",
            fixture,
            target.as_str(),
            probe.path
        ),
    }
}

#[test]
fn canonical_client_shapes_match_the_pinned_oracle() {
    for fixture in fixtures() {
        serde_json::from_str::<Value>(fixture.body)
            .unwrap_or_else(|error| panic!("{}: invalid fixture JSON: {error}", fixture.name));
        let decoded = decode(fixture.source, fixture.body);
        match fixture.refusal {
            Some(expected) => {
                assert!(
                    fixture.targets.is_empty(),
                    "{}: refused fixture has targets",
                    fixture.name
                );
                let error = match decoded {
                    Ok(ir) => panic!(
                        "{} ({:?}) was accepted as {:?}; expected a source refusal",
                        fixture.name, fixture.group, ir
                    ),
                    Err(error) => error,
                };
                assert_eq!(
                    error.conversion(),
                    expected.conversion,
                    "{}: admission category",
                    fixture.name
                );
                assert_eq!(
                    error.field(),
                    expected.field,
                    "{}: refusal field",
                    fixture.name
                );
                assert_eq!(
                    error.is_invalid_admission(),
                    expected.invalid_admission,
                    "{}: invalid_admission",
                    fixture.name
                );
            }
            None => {
                assert!(
                    !fixture.targets.is_empty(),
                    "{}: accepted fixture has no targets",
                    fixture.name
                );
                let ir = decoded.unwrap_or_else(|error| {
                    panic!(
                        "{} ({:?}) was refused: {error}",
                        fixture.name, fixture.group
                    )
                });
                let (_, stream) = snapshot(fixture.source, fixture.body);
                check_source(&fixture, &ir, stream);
                let intent = source_intent(&fixture.source_expect);
                for target in &fixture.targets {
                    assert_ne!(
                        target.target, fixture.source,
                        "{}: a source must target the other protocols",
                        fixture.name
                    );
                    let actual =
                        convert(fixture.source, target.target, fixture.body, intent.clone());
                    match &target.outcome {
                        TargetOutcome::Accept(probes) => {
                            let value = actual.unwrap_or_else(|error| {
                                panic!(
                                    "{} -> {} ({:?}) was refused: {error:?}",
                                    fixture.name,
                                    target.target.as_str(),
                                    fixture.group
                                )
                            });
                            for probe in probes {
                                check_probe(fixture.name, target.target, &value, probe);
                            }
                        }
                        TargetOutcome::Unsupported => assert_eq!(
                            actual.unwrap_err(),
                            RequestConversionError::UnsupportedFeature {
                                field_shaped: false,
                                field: None,
                                detail: String::new(),
                            },
                            "{} -> {} ({:?})",
                            fixture.name,
                            target.target.as_str(),
                            fixture.group
                        ),
                    }
                }
            }
        }
    }
}

fn other_conversation_protocols(source: Protocol) -> [Protocol; 2] {
    match source {
        Protocol::OpenAiChat => [Protocol::OpenAiResponses, Protocol::AnthropicMessages],
        Protocol::OpenAiResponses => [Protocol::OpenAiChat, Protocol::AnthropicMessages],
        Protocol::AnthropicMessages => [Protocol::OpenAiChat, Protocol::OpenAiResponses],
        Protocol::Gemini | Protocol::Ollama => {
            panic!("client-shape fixtures use only the three conversation protocols")
        }
    }
}

#[test]
fn refused_sources_never_convert_successfully() {
    for fixture in fixtures() {
        if fixture.refusal.is_none() {
            continue;
        }
        for target in other_conversation_protocols(fixture.source) {
            // Admission pins the exact category above. Conversion may
            // classify an already-admitted body differently, but it must stay
            // closed: a fallback cannot turn a refused source into success.
            let _ = convert(fixture.source, target, fixture.body, None).expect_err(&format!(
                "{} -> {}: a refused source converted successfully",
                fixture.name,
                target.as_str()
            ));
        }
    }
}

#[test]
fn chat_json_schema_output_reuses_the_refused_responses_text_shape() {
    let chat = fixtures()
        .into_iter()
        .find(|fixture| fixture.name == "openai-node/json-schema")
        .expect("Chat JSON-schema fixture");
    let emitted = convert(chat.source, Protocol::OpenAiResponses, chat.body, None)
        .expect("Chat JSON-schema -> Responses");
    assert_eq!(emitted["text"]["format"]["type"], "json_schema");
    assert_eq!(emitted["text"]["format"]["name"], "synthetic_result");

    let body = serde_json::to_string(&emitted).expect("emitted JSON");
    let error = decode(Protocol::OpenAiResponses, &body)
        .expect_err("the canonical Responses decoder refuses its own emitted text.format shape");
    assert_eq!(error.conversion(), AdapterConversion::Unsupported);
    assert_eq!(error.field(), None);
    assert!(!error.is_invalid_admission());
}

#[test]
fn public_view_matches_the_canonical_oracle() {
    let overrides = BodyOverrides::new();
    for fixture in fixtures() {
        let (snapshot, stream) = snapshot(fixture.source, fixture.body);
        let view = RequestView::build(fixture.source, &snapshot);
        if fixture.refusal.is_some() {
            assert!(
                view.is_err(),
                "{}: public view accepted a refused source",
                fixture.name
            );
            continue;
        }
        let view = view.unwrap_or_else(|failure| {
            panic!(
                "{}: public view refused an accepted source: {:?}",
                fixture.name, failure.error
            )
        });
        let intent = source_intent(&fixture.source_expect);
        let options = PublicRequestOptions {
            model: MODEL,
            stream,
            body_stream: stream,
            default_max_tokens: Some(DEFAULT_MAX_TOKENS),
            max_tokens_override: None,
            intent: intent.clone(),
            allow_max_effort: false,
            strict: true,
            chat_reasoning_field: "",
            output_limit: None,
            overrides: &overrides,
            removed: &[],
            carry: &[],
            hard_cap: SELECTED_REQUEST_MAX_BYTES,
        };
        for target in other_conversation_protocols(fixture.source) {
            let expected = convert_outcome(fixture.source, target, fixture.body, intent.clone());
            match view.prepare(target, &options) {
                Ok(plan) => {
                    let mut out = Vec::new();
                    let outcome = plan
                        .encode_into(&mut out, plan.output_bound())
                        .unwrap_or_else(|failure| {
                            panic!("{} -> {}: {failure:?}", fixture.name, target.as_str())
                        });
                    assert!(
                        outcome.direct,
                        "{} -> {}: accepted client shape used the canonical fallback",
                        fixture.name,
                        target.as_str()
                    );
                    let expected = expected.unwrap_or_else(|error| {
                        panic!(
                            "{} -> {}: canonical target refused but view accepted: {error:?}",
                            fixture.name,
                            target.as_str()
                        )
                    });
                    assert_eq!(
                        outcome.dropped_hints,
                        expected.dropped_hints,
                        "{} -> {}: dropped_hints drifted",
                        fixture.name,
                        target.as_str()
                    );
                    assert_eq!(
                        outcome.losses,
                        expected.losses,
                        "{} -> {}: loss metadata drifted",
                        fixture.name,
                        target.as_str()
                    );
                    assert_eq!(
                        serde_json::from_slice::<Value>(&out).unwrap(),
                        serde_json::from_slice::<Value>(&expected.body).unwrap(),
                        "{} -> {}: public view output drifted",
                        fixture.name,
                        target.as_str()
                    );
                }
                Err(failure) => {
                    let expected = expected.expect_err(&format!(
                        "{} -> {}: canonical target accepted but view refused: {:?}",
                        fixture.name,
                        target.as_str(),
                        failure.error
                    ));
                    assert_eq!(
                        failure.error,
                        expected,
                        "{} -> {}: refusal category drifted",
                        fixture.name,
                        target.as_str()
                    );
                }
            }
        }
    }
}

#[test]
fn every_required_client_group_is_represented() {
    let fixtures = fixtures();
    for group in [
        Group::ClaudeCode,
        Group::AnthropicSdk,
        Group::Codex,
        Group::OpenAiNode,
        Group::OpenAiSdk,
    ] {
        assert!(
            fixtures.iter().any(|fixture| fixture.group == group),
            "{group:?} has no fixture"
        );
        assert!(
            fixtures
                .iter()
                .any(|fixture| fixture.group == group && fixture.refusal.is_some()),
            "{group:?} has no refusal fixture"
        );
    }
    for source in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
    ] {
        assert!(
            fixtures.iter().any(|fixture| fixture.source == source),
            "{source:?} has no fixture"
        );
    }
}
