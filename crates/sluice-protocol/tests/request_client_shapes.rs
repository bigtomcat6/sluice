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
    RequestConversionError, RequestFormatKind, RequestIr, RequestLossCounts, RequestOptions,
    RequestPart, RequestReasoning, RequestToolChoice, RequestView,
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
    safety_identifier: Option<&'static str>,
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
    /// Exact counted observations for accepted targets. `None` keeps only the
    /// canonical/view equality check on an older fixture.
    losses: Option<RequestLossCounts>,
    /// Whether the public plan must stay on the borrowed direct lane. A C2
    /// shape outside the compact validators may take the canonical fallback;
    /// its wire output and counts must still equal the owned result.
    direct: bool,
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

/// Counts for the C2 drop categories, leaving the older thinking/hint counts
/// untouched unless a fixture explicitly names them.
fn counts(
    cache_control: u32,
    tool_error: u32,
    compaction: u32,
    prompt_cache_options: u32,
    prompt_cache_retention: u32,
) -> RequestLossCounts {
    RequestLossCounts {
        cache_control,
        tool_error,
        compaction,
        prompt_cache_options,
        prompt_cache_retention,
        ..RequestLossCounts::default()
    }
}

/// A non-OpenAI target drops each whole prompt-cache field. The typed category
/// is the observation; the legacy `hint_field` flag does not double-count it.
fn dropped_prompt_cache(
    prompt_cache_options: u32,
    prompt_cache_retention: u32,
) -> RequestLossCounts {
    RequestLossCounts {
        prompt_cache_options,
        prompt_cache_retention,
        ..RequestLossCounts::default()
    }
}

/// A Chat target keeps the prompt-cache field but omits non-portable members;
/// the field itself is not a hint loss.
fn omitted_prompt_cache_members(prompt_cache_options: u32) -> RequestLossCounts {
    RequestLossCounts {
        prompt_cache_options,
        ..RequestLossCounts::default()
    }
}

fn accepted_target(target: Protocol, probes: Vec<Probe>) -> TargetExpectation {
    TargetExpectation {
        target,
        outcome: TargetOutcome::Accept(probes),
        losses: None,
        direct: true,
    }
}

fn accepted_with_losses(
    target: Protocol,
    probes: Vec<Probe>,
    losses: RequestLossCounts,
) -> TargetExpectation {
    TargetExpectation {
        target,
        outcome: TargetOutcome::Accept(probes),
        losses: Some(losses),
        direct: true,
    }
}

/// A C2 shape accepted by the canonical decoder but outside the borrowed
/// compact validator. The public plan must still equal the owned conversion,
/// with the same counted losses; only the direct bit differs.
fn accepted_fallback_with_losses(
    target: Protocol,
    probes: Vec<Probe>,
    losses: RequestLossCounts,
) -> TargetExpectation {
    TargetExpectation {
        target,
        outcome: TargetOutcome::Accept(probes),
        losses: Some(losses),
        direct: false,
    }
}

fn unsupported_target(target: Protocol) -> TargetExpectation {
    TargetExpectation {
        target,
        outcome: TargetOutcome::Unsupported,
        losses: None,
        direct: false,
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
        // stop sequences; the C2 caching/metadata shapes below are accepted
        // with counted drops or a mapped target member.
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
                // Chat and Responses keep the failed result text but neither
                // wire has an `is_error` member. The flag is counted once.
                accepted_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("messages.2.role", json!("tool")),
                        probe("messages.2.tool_call_id", json!("call_wire_1")),
                        probe("messages.2.content", json!("not found")),
                        absent("is_error"),
                    ],
                    counts(0, 1, 0, 0, 0),
                ),
                accepted_with_losses(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("input.1.type", json!("function_call")),
                        probe("input.1.call_id", json!("call_wire_1")),
                        probe("input.2.type", json!("function_call_output")),
                        probe("input.2.call_id", json!("call_wire_1")),
                        probe("input.2.output", json!("not found")),
                        absent("input.2.is_error"),
                    ],
                    counts(0, 1, 0, 0, 0),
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
        // (`type` beside `name`/`schema`/`strict`). Both other wires get the
        // structured-output schema back in their own spelling.
        accepted(
            "codex/text-json-schema",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","stream":false,"input":"Synthetic question.","text":{"format":{"type":"json_schema","strict":true,"schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]},"name":"synthetic_result"}}}"#,
            SourceExpectation {
                response_format: Some(RequestFormatKind::JsonSchema),
                ..SourceExpectation::default()
            },
            vec![
                accepted_fallback_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("response_format.type", json!("json_schema")),
                        probe(
                            "response_format.json_schema.name",
                            json!("synthetic_result"),
                        ),
                        probe("response_format.json_schema.strict", json!(true)),
                        probe("response_format.json_schema.schema.type", json!("object")),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
                accepted_fallback_with_losses(
                    Protocol::AnthropicMessages,
                    vec![
                        probe("output_config.format.type", json!("json_schema")),
                        probe("output_config.format.schema.type", json!("object")),
                        absent("output_config.format.name"),
                        absent("output_config.format.strict"),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
            ],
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
                safety_identifier: Some("synthetic-safety"),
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
                // The preexisting Chat -> Messages writer rejects every
                // non-text response format. C2 therefore accepts the Anthropic
                // `output_config.format` mapping through the owned fallback;
                // this is a known N-S3 lane limitation, not a new refusal.
                accepted_fallback_with_losses(
                    Protocol::AnthropicMessages,
                    vec![
                        probe("output_config.format.type", json!("json_schema")),
                        probe("output_config.format.schema.type", json!("object")),
                        absent("output_config.format.name"),
                        absent("output_config.format.strict"),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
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
                safety_identifier: Some("synthetic-sdk-safety"),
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
        // Claude Code caching markers have no exact member on any other
        // conversation wire. The source is accepted and each marker is
        // counted, never silently forwarded.
        accepted(
            "claude-code/cache-control",
            Group::ClaudeCode,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"Synthetic question.","cache_control":{"type":"ephemeral"}}]}]}"#,
            SourceExpectation {
                max_tokens: Some(64),
                ..SourceExpectation::default()
            },
            vec![
                accepted_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("messages.0.role", json!("user")),
                        probe("messages.0.content", json!("Synthetic question.")),
                    ],
                    counts(1, 0, 0, 0, 0),
                ),
                accepted_with_losses(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("input.0.role", json!("user")),
                        probe("input.0.content.0.type", json!("input_text")),
                        probe("input.0.content.0.text", json!("Synthetic question.")),
                    ],
                    counts(1, 0, 0, 0, 0),
                ),
            ],
        ),
        // The official Messages metadata spelling carries a user identifier.
        // Both OpenAI wires spell the same control as `safety_identifier`; a
        // top-level overlay wins over the client metadata.
        accepted(
            "claude-code/metadata-user-id",
            Group::ClaudeCode,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":64,"metadata":{"user_id":"user-wire-1"},"messages":[{"role":"user","content":"Synthetic question."}]}"#,
            SourceExpectation {
                max_tokens: Some(64),
                safety_identifier: Some("user-wire-1"),
                ..SourceExpectation::default()
            },
            vec![
                accepted_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("messages.0.content", json!("Synthetic question.")),
                        probe("safety_identifier", json!("user-wire-1")),
                        absent("metadata"),
                        absent("user"),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
                accepted_with_losses(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("input.0.content.0.text", json!("Synthetic question.")),
                        probe("safety_identifier", json!("user-wire-1")),
                        absent("metadata"),
                        absent("user"),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
            ],
        ),
        // A mid-conversation Messages system entry stays a system entry at the
        // same turn boundary on both OpenAI wires.
        accepted(
            "claude-code/mid-conversation-system",
            Group::ClaudeCode,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":64,"messages":[{"role":"user","content":"Synthetic question."},{"role":"system","content":"Synthetic reminder."}]}"#,
            SourceExpectation {
                max_tokens: Some(64),
                ..SourceExpectation::default()
            },
            vec![
                accepted_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("messages.0.role", json!("user")),
                        probe("messages.1.role", json!("system")),
                        probe("messages.1.content", json!("Synthetic reminder.")),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
                accepted_with_losses(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("input.0.role", json!("user")),
                        probe("input.1.role", json!("system")),
                        probe("input.1.content.0.text", json!("Synthetic reminder.")),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
            ],
        ),
        // AI SDK Anthropic's output_config.format uses exactly
        // `{type:"json_schema", schema}`. The structured-output schema maps to
        // the Chat nested spelling and the Responses flat spelling.
        accepted(
            "ai-sdk-anthropic/output-config-format",
            Group::AnthropicSdk,
            Protocol::AnthropicMessages,
            r#"{"model":"wire","max_tokens":64,"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}},"messages":[{"role":"user","content":"Synthetic question."}]}"#,
            SourceExpectation {
                max_tokens: Some(64),
                response_format: Some(RequestFormatKind::JsonSchema),
                ..SourceExpectation::default()
            },
            vec![
                accepted_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("response_format.type", json!("json_schema")),
                        probe("response_format.json_schema.schema.type", json!("object")),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
                accepted_with_losses(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("text.format.type", json!("json_schema")),
                        probe("text.format.schema.type", json!("object")),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
            ],
        ),
        // Codex v0.134.0 declares a tool as a namespace wrapper around
        // function children, and replay history names both the namespace and
        // the child. The codec flattens the pair to one reversible wire alias.
        accepted(
            "codex/namespace-tool",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"function_call","call_id":"call_wire_1","namespace":"synthetic_namespace","name":"lookup","arguments":"{\"id\":\"r1\"}"},{"type":"function_call_output","call_id":"call_wire_1","output":"found"}],"tools":[{"type":"namespace","name":"synthetic_namespace","description":"Synthetic namespace.","tools":[{"type":"function","name":"lookup","description":"Look up a synthetic record.","parameters":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}}]}]}"#,
            SourceExpectation {
                max_tokens: None,
                tools: vec!["synthetic_namespace__lookup"],
                ..SourceExpectation::default()
            },
            vec![
                accepted_fallback_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("tools.0.type", json!("function")),
                        probe(
                            "tools.0.function.description",
                            json!("Look up a synthetic record."),
                        ),
                        probe("messages.0.role", json!("assistant")),
                        probe("messages.0.tool_calls.0.type", json!("function")),
                        probe("messages.0.tool_calls.0.id", json!("call_wire_1")),
                        probe("messages.1.role", json!("tool")),
                        probe("messages.1.tool_call_id", json!("call_wire_1")),
                        probe("messages.1.content", json!("found")),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
                accepted_fallback_with_losses(
                    Protocol::AnthropicMessages,
                    vec![
                        probe("tools.0.description", json!("Look up a synthetic record.")),
                        probe("tools.0.input_schema.type", json!("object")),
                        probe("messages.0.role", json!("assistant")),
                        probe("messages.0.content.0.type", json!("tool_use")),
                        probe("messages.0.content.0.id", json!("call_wire_1")),
                        probe("messages.1.role", json!("user")),
                        probe("messages.1.content.0.type", json!("tool_result")),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
            ],
        ),
        // A namespace may carry function and custom children. A custom child
        // becomes one Chat function whose only argument is the free-form input
        // string; its grammar format is a source-only control and is counted
        // as one dropped hint. Messages has no agreed custom spelling and keeps
        // refusing the target.
        accepted(
            "codex/namespace-custom-child",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":"Synthetic question.","tools":[{"type":"namespace","name":"synthetic_namespace","tools":[{"type":"custom","name":"synthetic_custom","description":"Synthetic custom tool.","format":{"type":"grammar","syntax":"lark","definition":"start: /[a-z]+/"}}]}]}"#,
            SourceExpectation {
                max_tokens: None,
                tools: vec!["synthetic_namespace__synthetic_custom"],
                ..SourceExpectation::default()
            },
            vec![
                accepted_fallback_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("tools.0.type", json!("function")),
                        probe(
                            "tools.0.function.name",
                            json!("synthetic_namespace__synthetic_custom"),
                        ),
                        probe(
                            "tools.0.function.description",
                            json!("Synthetic custom tool."),
                        ),
                        probe(
                            "tools.0.function.parameters",
                            json!({
                                "type": "object",
                                "properties": {"input": {"type": "string"}},
                                "required": ["input"],
                            }),
                        ),
                    ],
                    RequestLossCounts {
                        hint_field: 1,
                        ..RequestLossCounts::default()
                    },
                ),
                unsupported_target(Protocol::AnthropicMessages),
            ],
        ),
        refused(
            "codex/input-item-reference",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"item_reference","id":"synthetic-item"},{"role":"user","content":"Synthetic question."}]}"#,
            AdapterConversion::UnsupportedField,
            Some("item_reference"),
            true,
        ),
        refused(
            "codex/top-level-item-reference",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","item_reference":"synthetic-item","input":"Synthetic question."}"#,
            AdapterConversion::UnsupportedField,
            Some("item_reference"),
            true,
        ),
        // Foreign compaction is opaque server state. Dropping it is safe for
        // a stateless target but must be counted; the surrounding turn stays.
        accepted(
            "codex/compaction-input-item",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":[{"type":"compaction","encrypted_content":"synthetic-ciphertext"},{"role":"user","content":"Synthetic question."}]}"#,
            SourceExpectation {
                max_tokens: None,
                ..SourceExpectation::default()
            },
            vec![
                accepted_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("messages.0.role", json!("user")),
                        probe("messages.0.content", json!("Synthetic question.")),
                    ],
                    counts(0, 0, 1, 0, 0),
                ),
                accepted_with_losses(
                    Protocol::AnthropicMessages,
                    vec![
                        probe("max_tokens", json!(DEFAULT_MAX_TOKENS)),
                        probe("messages.0.content.0.text", json!("Synthetic question.")),
                    ],
                    counts(0, 0, 1, 0, 0),
                ),
            ],
        ),
        // Both OpenAI targets carry prompt-cache members they can spell. A
        // foreign destination drops them and counts each dropped member.
        accepted(
            "openai-node/prompt-cache-options",
            Group::OpenAiNode,
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"Synthetic question."}],"prompt_cache_options":{"mode":"explicit"}}"#,
            SourceExpectation::default(),
            vec![
                accepted_with_losses(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("prompt_cache_options.mode", json!("explicit")),
                        probe("input.0.content.0.text", json!("Synthetic question.")),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
                accepted_with_losses(
                    Protocol::AnthropicMessages,
                    vec![
                        probe("messages.0.content.0.text", json!("Synthetic question.")),
                        absent("prompt_cache_options"),
                    ],
                    dropped_prompt_cache(1, 0),
                ),
            ],
        ),
        // Chat keeps the wire-common mode and 30-minute TTL; the whole object
        // reaches Responses and a non-OpenAI target drops both members.
        accepted(
            "codex/prompt-cache-options",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":"Synthetic question.","prompt_cache_options":{"mode":"explicit","ttl":"30m"}}"#,
            SourceExpectation::default(),
            vec![
                accepted_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("prompt_cache_options.mode", json!("explicit")),
                        probe("prompt_cache_options.ttl", json!("30m")),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
                accepted_with_losses(
                    Protocol::AnthropicMessages,
                    vec![absent("prompt_cache_options")],
                    dropped_prompt_cache(2, 0),
                ),
            ],
        ),
        // Chat omits a Responses-only TTL value and counts that one drop.
        accepted(
            "codex/prompt-cache-options-ttl",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":"Synthetic question.","prompt_cache_options":{"mode":"explicit","ttl":"1h"}}"#,
            SourceExpectation::default(),
            vec![
                accepted_with_losses(
                    Protocol::OpenAiChat,
                    vec![
                        probe("prompt_cache_options.mode", json!("explicit")),
                        absent("prompt_cache_options.ttl"),
                    ],
                    omitted_prompt_cache_members(1),
                ),
                accepted_with_losses(
                    Protocol::AnthropicMessages,
                    vec![absent("prompt_cache_options")],
                    dropped_prompt_cache(2, 0),
                ),
            ],
        ),
        refused(
            "openai-node/web-search-options",
            Group::OpenAiNode,
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"Synthetic question."}],"web_search_options":{}}"#,
            AdapterConversion::UnsupportedField,
            Some("web_search_options"),
            false,
        ),
        accepted(
            "ai-sdk-openai/prompt-cache-retention",
            Group::OpenAiSdk,
            Protocol::OpenAiChat,
            r#"{"model":"wire","messages":[{"role":"user","content":"Synthetic question."}],"prompt_cache_retention":"24h"}"#,
            SourceExpectation::default(),
            vec![
                accepted_with_losses(
                    Protocol::OpenAiResponses,
                    vec![
                        probe("prompt_cache_retention", json!("24h")),
                        probe("input.0.content.0.text", json!("Synthetic question.")),
                    ],
                    counts(0, 0, 0, 0, 0),
                ),
                accepted_with_losses(
                    Protocol::AnthropicMessages,
                    vec![
                        probe("messages.0.content.0.text", json!("Synthetic question.")),
                        absent("prompt_cache_retention"),
                    ],
                    dropped_prompt_cache(0, 1),
                ),
            ],
        ),
        accepted(
            "codex/prompt-cache-retention",
            Group::Codex,
            Protocol::OpenAiResponses,
            r#"{"model":"wire","input":"Synthetic question.","prompt_cache_retention":"24h"}"#,
            SourceExpectation::default(),
            vec![
                accepted_with_losses(
                    Protocol::OpenAiChat,
                    vec![probe("prompt_cache_retention", json!("24h"))],
                    counts(0, 0, 0, 0, 0),
                ),
                accepted_with_losses(
                    Protocol::AnthropicMessages,
                    vec![absent("prompt_cache_retention")],
                    dropped_prompt_cache(0, 1),
                ),
            ],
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
        ir.safety_identifier.as_deref(),
        expected.safety_identifier,
        "{}: safety_identifier",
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
                    let actual = convert_outcome(
                        fixture.source,
                        target.target,
                        fixture.body,
                        intent.clone(),
                    );
                    match &target.outcome {
                        TargetOutcome::Accept(probes) => {
                            let converted = actual.unwrap_or_else(|error| {
                                panic!(
                                    "{} -> {} ({:?}) was refused: {error:?}",
                                    fixture.name,
                                    target.target.as_str(),
                                    fixture.group
                                )
                            });
                            if let Some(expected) = target.losses {
                                assert_eq!(
                                    converted.losses.counts(),
                                    expected,
                                    "{} -> {} ({:?}): counted losses",
                                    fixture.name,
                                    target.target.as_str(),
                                    fixture.group
                                );
                            }
                            let value: Value =
                                serde_json::from_slice(&converted.body).expect("converted JSON");
                            for probe in probes {
                                check_probe(fixture.name, target.target, &value, probe);
                            }
                        }
                        TargetOutcome::Unsupported => match actual.unwrap_err() {
                            RequestConversionError::UnsupportedFeature {
                                field_shaped: false,
                                field: None,
                                ..
                            } => {}
                            other => panic!(
                                "{} -> {} ({:?}): {other:?}",
                                fixture.name,
                                target.target.as_str(),
                                fixture.group
                            ),
                        },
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
fn chat_json_schema_round_trips_through_the_flat_responses_shape() {
    let chat = fixtures()
        .into_iter()
        .find(|fixture| fixture.name == "openai-node/json-schema")
        .expect("Chat JSON-schema fixture");
    let emitted = convert(chat.source, Protocol::OpenAiResponses, chat.body, None)
        .expect("Chat JSON-schema -> Responses");
    assert_eq!(emitted["text"]["format"]["type"], "json_schema");
    assert_eq!(emitted["text"]["format"]["name"], "synthetic_result");
    assert_eq!(emitted["text"]["format"]["strict"], true);

    let body = serde_json::to_string(&emitted).expect("emitted JSON");
    let decoded = decode(Protocol::OpenAiResponses, &body)
        .expect("the canonical Responses decoder accepts the flat text.format shape");
    assert_eq!(
        decoded.response_format.as_ref().map(|format| format.kind),
        Some(RequestFormatKind::JsonSchema)
    );

    let round_trip = convert(Protocol::OpenAiResponses, Protocol::OpenAiChat, &body, None)
        .expect("flat Responses text.format -> Chat");
    assert_eq!(round_trip["response_format"]["type"], "json_schema");
    assert_eq!(
        round_trip["response_format"]["json_schema"]["name"],
        "synthetic_result"
    );
    assert_eq!(round_trip["response_format"]["json_schema"]["strict"], true);
    assert_eq!(
        round_trip["response_format"]["json_schema"]["schema"]["type"],
        "object"
    );
}

#[test]
fn namespace_tools_flatten_to_one_reversible_alias() {
    let fixture = fixtures()
        .into_iter()
        .find(|fixture| fixture.name == "codex/namespace-tool")
        .expect("namespace fixture");
    let ir = decode(fixture.source, fixture.body).expect("namespace source");
    assert_eq!(ir.tools.len(), 1, "one flattened function tool");
    let alias = ir.tools[0].name.clone();
    assert!(!alias.is_empty());
    assert_ne!(alias, "lookup", "the child name must be namespaced");
    assert_eq!(ir.tool_names.len(), 1);
    assert_eq!(
        ir.tool_names.restore(&alias),
        Some(("synthetic_namespace", "lookup"))
    );
    let call = ir
        .messages
        .iter()
        .flat_map(|message| &message.parts)
        .find_map(|part| match part {
            RequestPart::ToolCall(call) if call.id == "call_wire_1" => Some(call),
            _ => None,
        })
        .expect("history call");
    assert_eq!(call.name, alias, "history reuses the declared alias");

    let chat = convert(fixture.source, Protocol::OpenAiChat, fixture.body, None)
        .expect("namespace -> Chat");
    assert_eq!(chat["tools"][0]["function"]["name"], alias);
    assert_eq!(
        chat["messages"][0]["tool_calls"][0]["function"]["name"],
        alias
    );

    let messages = convert(
        fixture.source,
        Protocol::AnthropicMessages,
        fixture.body,
        None,
    )
    .expect("namespace -> Messages");
    assert_eq!(messages["tools"][0]["name"], alias);
    assert_eq!(messages["messages"][0]["content"][0]["name"], alias);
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
        for target in &fixture.targets {
            let expected =
                convert_outcome(fixture.source, target.target, fixture.body, intent.clone());
            match view.prepare(target.target, &options) {
                Ok(plan) => {
                    assert!(
                        matches!(target.outcome, TargetOutcome::Accept(_)),
                        "{} -> {}: canonical target refused but view accepted",
                        fixture.name,
                        target.target.as_str()
                    );
                    let mut out = Vec::new();
                    let outcome = plan
                        .encode_into(&mut out, plan.output_bound())
                        .unwrap_or_else(|failure| {
                            panic!(
                                "{} -> {}: {failure:?}",
                                fixture.name,
                                target.target.as_str()
                            )
                        });
                    assert_eq!(
                        outcome.direct,
                        target.direct,
                        "{} -> {}: direct expectation drifted",
                        fixture.name,
                        target.target.as_str()
                    );
                    if let Some(counts) = target.losses {
                        assert_eq!(
                            outcome.losses.counts(),
                            counts,
                            "{} -> {}: public counted losses drifted",
                            fixture.name,
                            target.target.as_str()
                        );
                    }
                    let expected = expected.unwrap_or_else(|error| {
                        panic!(
                            "{} -> {}: canonical target refused but view accepted: {error:?}",
                            fixture.name,
                            target.target.as_str()
                        )
                    });
                    assert_eq!(
                        outcome.dropped_hints,
                        expected.dropped_hints,
                        "{} -> {}: dropped_hints drifted",
                        fixture.name,
                        target.target.as_str()
                    );
                    assert_eq!(
                        outcome.losses,
                        expected.losses,
                        "{} -> {}: loss metadata drifted",
                        fixture.name,
                        target.target.as_str()
                    );
                    assert_eq!(
                        serde_json::from_slice::<Value>(&out).unwrap(),
                        serde_json::from_slice::<Value>(&expected.body).unwrap(),
                        "{} -> {}: public view output drifted",
                        fixture.name,
                        target.target.as_str()
                    );
                }
                Err(failure) => {
                    let expected = expected.expect_err(&format!(
                        "{} -> {}: canonical target accepted but view refused: {:?}",
                        fixture.name,
                        target.target.as_str(),
                        failure.error
                    ));
                    assert_eq!(
                        failure.error,
                        expected,
                        "{} -> {}: refusal category drifted",
                        fixture.name,
                        target.target.as_str()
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
    assert!(
        fixtures.iter().any(|fixture| fixture.refusal.is_some()),
        "the table has no still-refused source"
    );
    assert!(
        fixtures
            .iter()
            .any(|fixture| fixture.targets.iter().any(|target| target
                .losses
                .is_some_and(|counts| counts != RequestLossCounts::default()))),
        "the table has no counted-loss conversion"
    );
}
