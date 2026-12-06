// SPDX-License-Identifier: Apache-2.0
//! Cross-protocol translation of inbound requests.
//!
//! The codec follows the pinned Sluice request matrix for the three native
//! conversation protocols. It never re-reads the inbound body as a whole: the
//! caller already built one [`RequestSnapshot`], and only the top-level fields
//! this translation needs are decoded here. Nested conversation items are
//! decoded once into a compact [`RequestIr`]. The IR never retains the source
//! JSON document.
//!
//! Sluice's request conversion is strict: a value that the target protocol
//! cannot spell exactly is an error, not a silent drop. The shared OpenAI hint
//! fields are the exception: a target without the member drops the hint rather
//! than reinterpreting it, matching the gateway's recorded loss. This module
//! has no loss list, so the same unrepresentable cases return [`AdapterError`].

use serde_json::{json, Map, Number, Value};

use crate::adapter::AdapterError;
use crate::protocol::Protocol;
use crate::snapshot::{strict_json_value, BodyOverrides, RequestSnapshot, StrictJsonError};

/// One user or assistant turn in the shared request representation.
#[derive(Debug, Clone, PartialEq)]
pub struct RequestMessage {
    pub role: RequestRole,
    pub parts: Vec<RequestPart>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RequestRole {
    User,
    Assistant,
}

/// A conversation part. Media parts are deliberately outside this codec's
/// request scope; an unsupported media block is rejected rather than stripped.
#[derive(Debug, Clone, PartialEq)]
pub enum RequestPart {
    Text(String),
    Thinking(ThinkingPart),
    ToolCall(ToolCallPart),
    ToolResult(ToolResultPart),
}

#[derive(Debug, Clone, PartialEq)]
pub struct ThinkingPart {
    pub text: String,
    /// A provider item ID that only a Responses replay can carry.
    pub id: String,
    /// An opaque provider signature that may only return to its origin.
    pub signature: String,
    /// Sealed reasoning bytes that may only return to their origin.
    pub opaque: String,
    pub origin: Option<Protocol>,
}

#[derive(Debug, Clone, PartialEq)]
pub struct ToolCallPart {
    pub id: String,
    pub name: String,
    /// Parsed object arguments, when the source carried a JSON object.
    pub args: Option<Value>,
    /// The exact string a string-argument protocol supplied.
    pub args_text: String,
}

#[derive(Debug, Clone, PartialEq)]
pub struct ToolResultPart {
    pub call_id: String,
    pub name: String,
    pub content: Vec<RequestPart>,
    pub is_error: bool,
}

#[derive(Debug, Clone, PartialEq)]
pub struct RequestTool {
    pub name: String,
    pub description: String,
    pub parameters: Value,
    pub strict: Option<bool>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RequestToolChoice {
    Auto,
    None,
    Required,
    Tool(String),
}

/// The requested reasoning control, in the protocol-independent form Sluice
/// uses. `Effort("none")` is distinct from `Disabled` because Chat spells the
/// former `reasoning_effort` and Messages maps it to `thinking.disabled`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RequestReasoning {
    Disabled,
    Budget(i64),
    Effort(String),
    Adaptive,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RequestFormatKind {
    Text,
    JsonObject,
    JsonSchema,
}

#[derive(Debug, Clone, PartialEq)]
pub struct RequestFormat {
    pub kind: RequestFormatKind,
    pub name: String,
    pub description: String,
    pub schema: Option<Value>,
    pub strict: Option<bool>,
}

/// A decoded request in the shared representation. It contains only the
/// conversation and request controls a target encoder can use; it does not
/// retain any part of the original body.
#[derive(Debug, Clone, PartialEq, Default)]
pub struct RequestIr {
    pub model: String,
    pub stream: bool,
    pub system: Vec<RequestPart>,
    pub messages: Vec<RequestMessage>,
    pub tools: Vec<RequestTool>,
    pub tool_choice: Option<RequestToolChoice>,
    pub parallel_tool_calls: Option<bool>,
    pub max_tokens: Option<i64>,
    pub temperature: Option<Number>,
    pub top_p: Option<Number>,
    pub top_k: Option<i64>,
    pub stop: Vec<String>,
    pub seed: Option<i64>,
    pub presence_penalty: Option<Number>,
    pub frequency_penalty: Option<Number>,
    pub reasoning: Option<RequestReasoning>,
    /// A Responses reasoning summary. It has no exact Chat or Messages
    /// spelling, so a cross target drops it as a hint.
    pub reasoning_summary: Option<String>,
    pub response_format: Option<RequestFormat>,
    /// Chat/Responses verbosity hint.
    pub verbosity: Option<String>,
    /// Shared OpenAI hint fields. They are carried where the target spells
    /// them and dropped, never reinterpreted, where it has no member.
    pub prompt_cache_key: Option<String>,
    pub safety_identifier: Option<String>,
    pub user: Option<String>,
    pub metadata: Option<Value>,
    /// Codex Responses client metadata; only a Responses target can spell it.
    pub client_metadata: Option<Value>,
    pub service_tier: Option<String>,
    pub store: Option<bool>,
    /// The only Responses `include` member this codec accepts.
    pub include_encrypted: bool,
}

impl RequestIr {
    fn from_source(stream: bool, model: String) -> Self {
        Self {
            model,
            stream,
            ..Self::default()
        }
    }
}

/// Top-level members each source codec consumes. The pinned Sluice codecs
/// reject every other top-level member instead of dropping it, so an option
/// that cannot be carried is never silently accepted.
const CHAT_REQUEST_FIELDS: &[&str] = &[
    "model",
    "stream",
    "stream_options",
    "n",
    "messages",
    "tools",
    "tool_choice",
    "parallel_tool_calls",
    "max_tokens",
    "max_completion_tokens",
    "temperature",
    "top_p",
    "presence_penalty",
    "frequency_penalty",
    "top_k",
    "seed",
    "stop",
    "response_format",
    "reasoning_effort",
    "verbosity",
    "textVerbosity",
    "prompt_cache_key",
    "safety_identifier",
    "user",
    "metadata",
    "service_tier",
    "store",
];

const RESPONSES_REQUEST_FIELDS: &[&str] = &[
    "model",
    "stream",
    "previous_response_id",
    "conversation",
    "prompt",
    "item_reference",
    "store",
    "background",
    "include",
    "stream_options",
    "instructions",
    "input",
    "tools",
    "tool_choice",
    "parallel_tool_calls",
    "max_output_tokens",
    "temperature",
    "top_p",
    "reasoning",
    "text",
    "reasoning_effort",
    "verbosity",
    "textVerbosity",
    "prompt_cache_key",
    "safety_identifier",
    "user",
    "metadata",
    "client_metadata",
    "service_tier",
];

const MESSAGES_REQUEST_FIELDS: &[&str] = &[
    "model",
    "stream",
    "max_tokens",
    "system",
    "messages",
    "tools",
    "tool_choice",
    "thinking",
    "output_config",
    "temperature",
    "top_p",
    "top_k",
    "stop_sequences",
];

const GEMINI_REQUEST_FIELDS: &[&str] = &[
    "contents",
    "systemInstruction",
    "tools",
    "toolConfig",
    "generationConfig",
    "safetySettings",
];

const OLLAMA_REQUEST_FIELDS: &[&str] = &[
    "model", "stream", "messages", "tools", "format", "options", "think",
];

fn ensure_supported_top_level(
    from: Protocol,
    snapshot: &RequestSnapshot<'_>,
) -> Result<(), AdapterError> {
    let allowed = match from {
        Protocol::OpenAiChat => CHAT_REQUEST_FIELDS,
        Protocol::OpenAiResponses => RESPONSES_REQUEST_FIELDS,
        Protocol::AnthropicMessages => MESSAGES_REQUEST_FIELDS,
        Protocol::Gemini => GEMINI_REQUEST_FIELDS,
        Protocol::Ollama => OLLAMA_REQUEST_FIELDS,
    };
    for key in snapshot.field_names() {
        if !allowed.contains(&key) {
            return Err(AdapterError::new("request contains an unsupported field"));
        }
    }
    Ok(())
}

/// Decode one inbound conversation request from the caller's single snapshot.
///
/// `stream` is the effective mode selected by the caller. It is authoritative
/// for the IR, matching the way the gateway already admits a request once and
/// carries that decision through candidate selection.
pub fn decode_request(
    from: Protocol,
    snapshot: &RequestSnapshot<'_>,
    stream: bool,
) -> Result<RequestIr, AdapterError> {
    let model = snapshot.model().unwrap_or_default();
    let mut ir = RequestIr::from_source(stream, model);
    if from == Protocol::OpenAiResponses {
        validate_responses_profile(&|key| snapshot.raw_field(key), responses_stream(snapshot))
            .map_err(AdapterError::invalid_admission)?;
    }
    ensure_supported_top_level(from, snapshot)?;
    match from {
        Protocol::OpenAiChat => decode_chat(snapshot, &mut ir)?,
        Protocol::OpenAiResponses => decode_responses(snapshot, &mut ir)?,
        Protocol::AnthropicMessages => decode_messages(snapshot, &mut ir)?,
        Protocol::Gemini => decode_gemini(snapshot, &mut ir)?,
        Protocol::Ollama => decode_ollama(snapshot, &mut ir)?,
    }
    // Every source form is normalized here. Chat rejects a result that names
    // no earlier call, while the other protocols correlate by name/order.
    assign_tool_call_ids(&mut ir.messages)?;
    Ok(ir)
}

/// Encode the IR in one of the native conversation protocols.
///
/// The output is deterministic and is serialized as compact JSON. Declarative
/// body overrides are applied last; the model and the stream flag are
/// structural invariants of this codec and cannot be disabled by an override.
/// A Responses target defaults an omitted `store` to `false`, but an explicit
/// client value or override is a real retention control and is preserved. Chat
/// always forces `stream_options.include_usage` when streaming. The OpenAI hint
/// fields (`store` among them) have no Messages member and are omitted there.
pub fn encode_request(
    to: Protocol,
    ir: &RequestIr,
    model: &str,
    overrides: &BodyOverrides,
) -> Result<Vec<u8>, AdapterError> {
    serde_json::to_vec(&encode_request_value(to, ir, model, overrides)?)
        .map_err(|_| AdapterError::new("converted request could not be encoded"))
}

/// Encode a request for callers that must inspect the effective target
/// fields or bound the allocation before serializing it for upload.
pub fn encode_request_value(
    to: Protocol,
    ir: &RequestIr,
    model: &str,
    overrides: &BodyOverrides,
) -> Result<Value, AdapterError> {
    let value = match to {
        Protocol::OpenAiChat => encode_chat(ir, model)?,
        Protocol::OpenAiResponses => encode_responses(ir, model)?,
        Protocol::AnthropicMessages => encode_messages(ir, model, overrides)?,
        Protocol::Gemini => encode_gemini(ir)?,
        Protocol::Ollama => encode_ollama(ir, model)?,
    };
    finalize_body(value, to, ir.stream, model, overrides)
}

/// Build one same-protocol Responses body without decoding it into the shared
/// representation. The stateless profile is validated and the wire model plus
/// an omitted `store:false` default are applied; every other member keeps its
/// exact raw bytes, so sealed reasoning, item IDs, `include` and the shared
/// OpenAI hints are forwarded unchanged.
pub fn passthrough_responses(
    snapshot: &RequestSnapshot<'_>,
    upstream_model: &str,
    overrides: &BodyOverrides,
) -> Result<Vec<u8>, AdapterError> {
    let stream = responses_stream(snapshot);
    validate_responses_profile(&|key| snapshot.raw_field(key), stream)
        .map_err(AdapterError::invalid_admission)?;
    if upstream_model.is_empty() {
        return Err(AdapterError::new("upstream model is required").invalid_admission());
    }
    if !overrides.is_empty() {
        // Validate only entries that will be written, including native fields
        // without a cross-wire equivalent. They are raw JSON, not fragments.
        for (key, raw) in
            overrides
                .iter()
                .chain(overrides.defaults_iter().filter(|(key, _)| {
                    overrides.get(key).is_none() && snapshot.raw_field(key).is_none()
                }))
        {
            if key != "model" && strict_json_value(raw).is_err() {
                return Err(AdapterError::new("invalid Responses body overlay").invalid_admission());
            }
        }
        validate_responses_profile(
            &|key| {
                overrides
                    .get(key)
                    .or_else(|| snapshot.raw_field(key))
                    .or_else(|| overrides.default_value(key))
            },
            stream,
        )
        .map_err(AdapterError::invalid_admission)?;
    }

    let mut effective = overrides.clone();
    if effective.default_value("store").is_none() {
        effective.insert_default("store", "false".to_owned());
    }
    Ok(snapshot.rewrite_with(upstream_model, &effective))
}

fn responses_stream(snapshot: &RequestSnapshot<'_>) -> bool {
    // RequestSnapshot already validated the inbound stream flag.
    snapshot.raw_field("stream") == Some("true")
}

fn validate_responses_profile<'a>(
    field: &impl Fn(&str) -> Option<&'a str>,
    stream: bool,
) -> Result<(), AdapterError> {
    let read = |key| field(key).map(|raw| parse_json_value(raw, key)).transpose();
    for key in [
        "previous_response_id",
        "conversation",
        "prompt",
        "item_reference",
    ] {
        if field(key).is_some() {
            return Err(AdapterError::new(
                "stateful Responses requests cannot be passed through",
            ));
        }
    }
    if let Some(store) = read("store")? {
        as_bool(&store, "store")?;
    }
    if let Some(background) = read("background")? {
        if as_bool(&background, "background")? {
            return Err(AdapterError::new(
                "background Responses requests cannot be passed through",
            ));
        }
    }
    if let Some(include) = read("include")? {
        for entry in as_array(&include, "include")? {
            if as_str(entry, "include entry")? != "reasoning.encrypted_content" {
                return Err(AdapterError::new(
                    "include only supports reasoning.encrypted_content",
                ));
            }
        }
    }
    let actual_stream = read("stream")?
        .as_ref()
        .map(|value| as_bool(value, "stream"))
        .transpose()?
        .unwrap_or(false);
    if actual_stream != stream {
        return Err(AdapterError::new(
            "Responses stream mode does not match the frozen mode",
        ));
    }
    if let Some(options) = read("stream_options")? {
        let options = as_object(&options, "stream_options")?;
        ensure_only(options, &["include_obfuscation"], "stream_options")?;
        if let Some(value) = options.get("include_obfuscation") {
            as_bool(value, "stream_options include_obfuscation")?;
            if !stream {
                return Err(AdapterError::new("stream_options requires streaming"));
            }
        }
    }
    let input = read("input")?.ok_or_else(|| AdapterError::new("input is required"))?;
    validate_responses_turn(&input)
}

fn validate_responses_turn(input: &Value) -> Result<(), AdapterError> {
    if input.is_string() {
        return Ok(());
    }
    let items = as_array(input, "input")?;
    if items.is_empty() {
        return Err(AdapterError::new("input must not be empty"));
    }
    let mut seen = std::collections::BTreeSet::new();
    let mut pending = std::collections::BTreeSet::new();
    let unresolved = || AdapterError::new("tool results are unresolved");
    for item in items {
        let item = as_object(item, "input item")?;
        let kind = match member(item, "type") {
            Some(kind) => as_str(kind, "input item type")?,
            None => "",
        };
        match kind {
            "message" | "" if kind == "message" || item.contains_key("role") => {
                if !pending.is_empty() {
                    return Err(unresolved());
                }
                if !matches!(
                    item.get("role").and_then(Value::as_str),
                    Some("user" | "assistant" | "system" | "developer")
                ) {
                    return Err(AdapterError::new("message role is not supported"));
                }
                validate_native_responses_content(item.get("content"))?;
            }
            "reasoning" => {
                if !pending.is_empty() {
                    return Err(unresolved());
                }
            }
            "function_call" => {
                let id = item
                    .get("call_id")
                    .and_then(Value::as_str)
                    .filter(|id| !id.is_empty())
                    .ok_or_else(|| AdapterError::new("function call id is required"))?;
                if item
                    .get("name")
                    .and_then(Value::as_str)
                    .is_none_or(str::is_empty)
                    || !seen.insert(id)
                {
                    return Err(AdapterError::new(
                        "tool call requires a name and a unique id",
                    ));
                }
                if item
                    .get("arguments")
                    .is_some_and(|value| !value.is_string())
                {
                    return Err(AdapterError::new(
                        "function call arguments must be a string",
                    ));
                }
                pending.insert(id);
            }
            "function_call_output" => {
                if !item
                    .get("call_id")
                    .and_then(Value::as_str)
                    .is_some_and(|id| pending.remove(id))
                {
                    return Err(AdapterError::new(
                        "tool result matches no outstanding tool call",
                    ));
                }
                validate_native_responses_content(item.get("output"))?;
            }
            "item_reference" => {
                return Err(AdapterError::new(
                    "stateful Responses requests cannot be passed through",
                ))
            }
            _ => return Err(AdapterError::new("input contains an unsupported item type")),
        }
    }
    if !pending.is_empty() {
        return Err(unresolved());
    }
    Ok(())
}

fn validate_native_responses_content(content: Option<&Value>) -> Result<(), AdapterError> {
    if !content.is_some_and(|value| {
        value.is_string()
            || value.as_array().is_some_and(|parts| {
                parts.iter().all(|part| {
                    part.get("type")
                        .and_then(Value::as_str)
                        .is_some_and(|kind| !kind.is_empty())
                })
            })
    }) {
        return Err(AdapterError::new(
            "Responses content must be a string or an array of typed parts",
        ));
    }
    Ok(())
}

// ---------------------------------------------------------------------------
// Decoding

fn decode_chat(snapshot: &RequestSnapshot<'_>, ir: &mut RequestIr) -> Result<(), AdapterError> {
    if let Some(options) = json_field(snapshot, "stream_options")? {
        let options = as_object(&options, "stream_options")?;
        ensure_only(options, &["include_usage"], "stream_options")?;
        if let Some(raw) = member(options, "include_usage") {
            as_bool(raw, "stream_options include_usage")?;
        }
    }
    if let Some(n) = json_field(snapshot, "n")? {
        if as_i64(&n, "n")? != 1 {
            return Err(AdapterError::new("only a single choice can be converted"));
        }
    }

    let raw_messages = json_field(snapshot, "messages")?
        .ok_or_else(|| AdapterError::new("messages is required"))?;
    let messages = as_array(&raw_messages, "messages")?;
    if messages.is_empty() {
        return Err(AdapterError::new("messages must not be empty"));
    }
    let mut calls = std::collections::BTreeMap::<String, String>::new();
    let mut answered = std::collections::BTreeSet::<String>::new();
    for raw in messages {
        decode_chat_message(raw, ir, &mut calls, &mut answered)?;
    }

    if let Some(raw) = json_field(snapshot, "tools")? {
        ir.tools = decode_chat_tools(&raw)?;
    }
    if let Some(raw) = json_field(snapshot, "tool_choice")? {
        ir.tool_choice = Some(decode_openai_tool_choice(&raw, true)?);
    }
    ir.parallel_tool_calls = present_bool(snapshot, "parallel_tool_calls")?;

    let max_tokens = optional_i64(snapshot, "max_tokens")?;
    let max_completion = optional_i64(snapshot, "max_completion_tokens")?;
    if max_tokens.is_some() && max_completion.is_some() {
        return Err(AdapterError::new(
            "max_tokens and max_completion_tokens conflict",
        ));
    }
    ir.max_tokens = max_tokens.or(max_completion);
    if ir.max_tokens.is_some_and(|value| value < 0) {
        return Err(AdapterError::new("max_tokens must not be negative"));
    }

    ir.temperature = optional_number(snapshot, "temperature")?;
    ir.top_p = optional_number(snapshot, "top_p")?;
    ir.presence_penalty = optional_number(snapshot, "presence_penalty")?;
    ir.frequency_penalty = optional_number(snapshot, "frequency_penalty")?;
    ir.top_k = optional_i64(snapshot, "top_k")?;
    ir.seed = optional_i64(snapshot, "seed")?;
    if let Some(raw) = json_field(snapshot, "stop")? {
        ir.stop = decode_stop(&raw, "stop")?;
    }
    if let Some(raw) = json_field(snapshot, "response_format")? {
        ir.response_format = Some(decode_chat_response_format(&raw)?);
    }
    if let Some(raw) = json_field(snapshot, "reasoning_effort")? {
        let effort = normalize_effort(as_str(&raw, "reasoning_effort")?)?;
        ir.reasoning = Some(RequestReasoning::Effort(effort));
    }
    // opencode merges model variants into the body verbatim, so the same
    // verbosity hint can arrive under either spelling.
    ir.verbosity = optional_text(snapshot, "verbosity")?;
    if let Some(value) = optional_text(snapshot, "textVerbosity")? {
        if ir
            .verbosity
            .as_deref()
            .is_some_and(|current| current != value)
        {
            return Err(AdapterError::new("verbosity and textVerbosity conflict"));
        }
        ir.verbosity = Some(value);
    }
    ir.prompt_cache_key = optional_text(snapshot, "prompt_cache_key")?;
    ir.safety_identifier = optional_text(snapshot, "safety_identifier")?;
    ir.user = optional_text(snapshot, "user")?;
    ir.metadata = optional_object(snapshot, "metadata")?;
    ir.service_tier = optional_text(snapshot, "service_tier")?;
    ir.store = present_bool(snapshot, "store")?;
    Ok(())
}

fn decode_chat_message(
    raw: &Value,
    ir: &mut RequestIr,
    calls: &mut std::collections::BTreeMap<String, String>,
    answered: &mut std::collections::BTreeSet<String>,
) -> Result<(), AdapterError> {
    let message = as_object(raw, "message")?;
    let role = required_str(message, "role", "message role")?;
    let content = member(message, "content");
    match role.as_str() {
        "system" | "developer" => {
            ensure_only(message, &["role", "content"], "message")?;
            let content =
                content.ok_or_else(|| AdapterError::new("system message content is required"))?;
            if !ir.messages.is_empty() {
                return Err(AdapterError::new(
                    "system content after a conversation turn cannot be converted",
                ));
            }
            ir.system.extend(decode_chat_content(content)?);
        }
        "user" => {
            ensure_only(message, &["role", "content"], "message")?;
            let content =
                content.ok_or_else(|| AdapterError::new("user message content is required"))?;
            ir.messages.push(RequestMessage {
                role: RequestRole::User,
                parts: decode_chat_content(content)?,
            });
        }
        "assistant" => {
            ensure_only(
                message,
                &[
                    "role",
                    "content",
                    "reasoning_content",
                    "reasoning",
                    "refusal",
                    "tool_calls",
                ],
                "message",
            )?;
            let mut parts = Vec::new();
            let reasoning_content = member(message, "reasoning_content");
            let reasoning = member(message, "reasoning");
            if reasoning_content.is_some() && reasoning.is_some() {
                return Err(AdapterError::new(
                    "assistant message carries two reasoning fields",
                ));
            }
            if let Some(raw) = reasoning_content.or(reasoning) {
                let text = as_str(raw, "assistant reasoning")?;
                if !text.is_empty() {
                    parts.push(RequestPart::Thinking(ThinkingPart {
                        text: text.to_string(),
                        id: String::new(),
                        signature: String::new(),
                        opaque: String::new(),
                        origin: None,
                    }));
                }
            }
            if let Some(reasoning) = content {
                parts.extend(decode_chat_content(reasoning)?);
            }
            let refusal = optional_str(message, "refusal", "assistant refusal")?;
            if !refusal.is_empty() {
                parts.push(RequestPart::Text(refusal));
            }
            if let Some(raw_calls) = member(message, "tool_calls") {
                let calls_list = as_array(raw_calls, "tool_calls")?;
                for raw_call in calls_list {
                    let call = decode_chat_tool_call(raw_call)?;
                    if !call.id.is_empty()
                        && calls.insert(call.id.clone(), call.name.clone()).is_some()
                    {
                        return Err(AdapterError::new("tool call ID is duplicated"));
                    }
                    parts.push(RequestPart::ToolCall(call));
                }
            }
            if !parts.is_empty() {
                ir.messages.push(RequestMessage {
                    role: RequestRole::Assistant,
                    parts,
                });
            }
        }
        "tool" => {
            ensure_only(message, &["role", "content", "tool_call_id"], "message")?;
            let call_id = required_str(message, "tool_call_id", "tool_call_id")?;
            let name = calls
                .get(&call_id)
                .cloned()
                .ok_or_else(|| AdapterError::new("tool result matches no earlier tool call"))?;
            if call_id.is_empty() || !answered.insert(call_id.clone()) {
                return Err(AdapterError::new("tool call has no unique earlier call"));
            }
            let content = match content {
                Some(raw) => decode_chat_content(raw)?,
                None => Vec::new(),
            };
            let part = RequestPart::ToolResult(ToolResultPart {
                call_id,
                name,
                content,
                is_error: false,
            });
            append_tool_result(ir, part);
        }
        "function" => {
            return Err(AdapterError::new(
                "legacy function messages cannot be converted",
            ))
        }
        _ => return Err(AdapterError::new("message role is not recognized")),
    }
    Ok(())
}

fn decode_chat_content(raw: &Value) -> Result<Vec<RequestPart>, AdapterError> {
    if let Some(text) = raw.as_str() {
        return Ok(vec![RequestPart::Text(text.to_string())]);
    }
    let items = as_array(raw, "content")?;
    let mut parts = Vec::new();
    for raw_item in items {
        let item = as_object(raw_item, "content part")?;
        let kind = required_str(item, "type", "content part type")?;
        match kind.as_str() {
            "text" => {
                ensure_only(item, &["type", "text"], "content part")?;
                let text = required_str(item, "text", "text part")?;
                parts.push(RequestPart::Text(text));
            }
            "refusal" => {
                ensure_only(item, &["type", "refusal"], "content part")?;
                let text = required_str(item, "refusal", "refusal part")?;
                parts.push(RequestPart::Text(text));
            }
            "image_url" | "file" | "input_audio" => {
                return Err(AdapterError::new("multimodal content cannot be converted"))
            }
            _ => return Err(AdapterError::new("content part type is not supported")),
        }
    }
    Ok(parts)
}

fn decode_chat_tool_call(raw: &Value) -> Result<ToolCallPart, AdapterError> {
    let call = as_object(raw, "tool call")?;
    ensure_only(call, &["id", "type", "function"], "tool call")?;
    let kind = optional_str(call, "type", "tool call type")?;
    if !kind.is_empty() && kind != "function" {
        return Err(AdapterError::new(
            "only function tool calls can be converted",
        ));
    }
    let id = optional_str(call, "id", "tool call id")?;
    let raw_function = member(call, "function")
        .ok_or_else(|| AdapterError::new("tool call function is required"))?;
    let function = as_object(raw_function, "tool call function")?;
    ensure_only(function, &["name", "arguments"], "tool call function")?;
    let name = required_str(function, "name", "tool call name")?;
    if name.is_empty() {
        return Err(AdapterError::new("tool call name must not be empty"));
    }
    let arguments = optional_str(function, "arguments", "tool call arguments")?;
    Ok(ToolCallPart {
        id,
        name,
        args: None,
        args_text: arguments,
    })
}

fn decode_chat_tools(raw: &Value) -> Result<Vec<RequestTool>, AdapterError> {
    let tools = as_array(raw, "tools")?;
    let mut out = Vec::new();
    for raw_tool in tools {
        let tool = as_object(raw_tool, "tool")?;
        ensure_only(tool, &["type", "function"], "tool")?;
        let kind = required_str(tool, "type", "tool type")?;
        if kind != "function" {
            return Err(AdapterError::new(
                "only client function tools can be converted",
            ));
        }
        let raw_function = member(tool, "function")
            .ok_or_else(|| AdapterError::new("function tool requires function"))?;
        let function = as_object(raw_function, "tool function")?;
        ensure_only(
            function,
            &["name", "description", "parameters", "strict"],
            "tool function",
        )?;
        out.push(decode_tool_definition(function, "parameters")?);
    }
    Ok(out)
}

fn decode_tool_definition(
    function: &Map<String, Value>,
    schema_key: &str,
) -> Result<RequestTool, AdapterError> {
    let name = required_str(function, "name", "tool name")?;
    if name.is_empty() {
        return Err(AdapterError::new("tool name must not be empty"));
    }
    let description = optional_str(function, "description", "tool description")?;
    let parameters = match member(function, schema_key) {
        Some(raw) if !raw.is_object() => {
            return Err(AdapterError::new("tool parameters must be an object"))
        }
        Some(raw) => raw.clone(),
        None => empty_schema(),
    };
    let strict = optional_bool(function, "strict", "tool strict")?;
    Ok(RequestTool {
        name,
        description,
        parameters,
        strict,
    })
}

fn decode_openai_tool_choice(raw: &Value, nested: bool) -> Result<RequestToolChoice, AdapterError> {
    if let Some(mode) = raw.as_str() {
        return match mode {
            "auto" => Ok(RequestToolChoice::Auto),
            "none" => Ok(RequestToolChoice::None),
            "required" => Ok(RequestToolChoice::Required),
            _ => Err(AdapterError::new("tool_choice is not recognized")),
        };
    }
    let choice = as_object(raw, "tool_choice")?;
    if nested {
        ensure_only(choice, &["type", "function"], "tool_choice")?;
    } else {
        ensure_only(choice, &["type", "name"], "tool_choice")?;
    }
    let kind = required_str(choice, "type", "tool_choice type")?;
    if kind != "function" {
        return Err(AdapterError::new(
            "only a named function tool_choice can be converted",
        ));
    }
    let name = if nested {
        let function = member(choice, "function")
            .ok_or_else(|| AdapterError::new("tool_choice function is required"))?;
        let function = as_object(function, "tool_choice function")?;
        ensure_only(function, &["name"], "tool_choice function")?;
        required_str(function, "name", "tool_choice name")?
    } else {
        required_str(choice, "name", "tool_choice name")?
    };
    Ok(RequestToolChoice::Tool(name))
}

fn decode_stop(raw: &Value, what: &str) -> Result<Vec<String>, AdapterError> {
    if let Some(text) = raw.as_str() {
        return Ok(vec![text.to_string()]);
    }
    let items = as_array(raw, what)?;
    let mut out = Vec::new();
    for item in items {
        out.push(as_str(item, what)?.to_string());
    }
    Ok(out)
}

fn decode_chat_response_format(raw: &Value) -> Result<RequestFormat, AdapterError> {
    let format = as_object(raw, "response_format")?;
    let kind = required_str(format, "type", "response_format type")?;
    match kind.as_str() {
        "text" | "json_object" => {
            ensure_only(format, &["type"], "response_format")?;
            Ok(RequestFormat {
                kind: if kind == "text" {
                    RequestFormatKind::Text
                } else {
                    RequestFormatKind::JsonObject
                },
                name: String::new(),
                description: String::new(),
                schema: None,
                strict: None,
            })
        }
        "json_schema" => {
            ensure_only(format, &["type", "json_schema"], "response_format")?;
            let raw_schema = member(format, "json_schema").ok_or_else(|| {
                AdapterError::new("json_schema response format requires json_schema")
            })?;
            decode_schema_format(raw_schema)
        }
        _ => Err(AdapterError::new("response_format type is not recognized")),
    }
}

fn decode_responses(
    snapshot: &RequestSnapshot<'_>,
    ir: &mut RequestIr,
) -> Result<(), AdapterError> {
    for key in ["previous_response_id", "conversation", "prompt"] {
        if snapshot.raw_value(key).is_some() {
            return Err(AdapterError::new(
                "stateful Responses requests cannot be converted",
            ));
        }
    }
    if snapshot.raw_value("item_reference").is_some() {
        return Err(AdapterError::new(
            "stateful Responses requests cannot be converted",
        ));
    }
    if let Some(raw) = snapshot.raw_value("store") {
        // `store` is a retention control, not a state reference: an explicit
        // boolean converts, and the two OpenAI targets keep it exact while
        // Messages drops it with the other hints. Only `null` is invalid.
        if raw_is_null(raw) {
            return Err(AdapterError::new("store must be a boolean"));
        }
        ir.store = Some(as_bool(&json_from_raw(raw, "store")?, "store")?);
    }
    if let Some(raw) = snapshot.raw_value("background") {
        let background = if raw_is_null(raw) {
            false
        } else {
            as_bool(&json_from_raw(raw, "background")?, "background")?
        };
        if background || raw_is_null(raw) {
            return Err(AdapterError::new(
                "background Responses requests cannot be converted",
            ));
        }
    }
    if let Some(raw) = snapshot.raw_value("include") {
        if raw_is_null(raw) {
            return Err(AdapterError::new("include requests cannot be converted"));
        }
        let include = json_from_raw(raw, "include")?;
        for entry in as_array(&include, "include")? {
            let value = as_str(entry, "include entry")?;
            if value != "reasoning.encrypted_content" {
                return Err(AdapterError::new(
                    "include only supports reasoning.encrypted_content",
                ));
            }
            ir.include_encrypted = true;
        }
    }
    if let Some(raw) = snapshot.raw_value("stream_options") {
        if raw_is_null(raw) {
            return Err(AdapterError::new(
                "stream_options requests cannot be converted",
            ));
        }
        let options = json_from_raw(raw, "stream_options")?;
        if !as_object(&options, "stream_options")?.is_empty() {
            return Err(AdapterError::new(
                "stream_options requests cannot be converted",
            ));
        }
    }

    if let Some(raw) = json_field(snapshot, "instructions")? {
        let text = as_str(&raw, "instructions")?;
        if !text.is_empty() {
            ir.system.push(RequestPart::Text(text.to_string()));
        }
    }

    let raw_input =
        json_field(snapshot, "input")?.ok_or_else(|| AdapterError::new("input is required"))?;
    if let Some(text) = raw_input.as_str() {
        ir.messages.push(RequestMessage {
            role: RequestRole::User,
            parts: vec![RequestPart::Text(text.to_string())],
        });
    } else {
        let items = as_array(&raw_input, "input")?;
        for raw in items {
            decode_responses_item(raw, ir)?;
        }
    }
    if ir.messages.is_empty() {
        return Err(AdapterError::new("input must contain a conversation turn"));
    }

    if let Some(raw) = json_field(snapshot, "tools")? {
        ir.tools = decode_responses_tools(&raw)?;
    }
    if let Some(raw) = json_field(snapshot, "tool_choice")? {
        ir.tool_choice = Some(decode_openai_tool_choice(&raw, false)?);
    }
    if snapshot.raw_value("parallel_tool_calls").is_some() {
        ir.parallel_tool_calls = present_bool(snapshot, "parallel_tool_calls")?;
    }
    ir.max_tokens = optional_i64(snapshot, "max_output_tokens")?;
    if ir.max_tokens.is_some_and(|value| value < 0) {
        return Err(AdapterError::new("max_output_tokens must not be negative"));
    }
    ir.temperature = optional_number(snapshot, "temperature")?;
    ir.top_p = optional_number(snapshot, "top_p")?;
    if let Some(raw) = json_field(snapshot, "reasoning")? {
        let (reasoning, summary) = decode_responses_reasoning(&raw)?;
        ir.reasoning = reasoning;
        ir.reasoning_summary = summary;
    }
    if let Some(raw) = json_field(snapshot, "text")? {
        let (format, verbosity) = decode_responses_text(&raw)?;
        ir.response_format = format;
        ir.verbosity = verbosity;
    }
    // opencode's Responses builder can leave the equivalent Chat spellings
    // beside the native members. They describe the same two hints; a
    // disagreement is invalid rather than choosing one.
    if let Some(effort) = optional_text(snapshot, "reasoning_effort")? {
        let effort = normalize_effort(&effort)?;
        if let Some(RequestReasoning::Effort(current)) = &ir.reasoning {
            if current != &effort {
                return Err(AdapterError::new(
                    "reasoning.effort and reasoning_effort conflict",
                ));
            }
        }
        ir.reasoning = Some(RequestReasoning::Effort(effort));
    }
    if let Some(value) = optional_text(snapshot, "verbosity")? {
        if ir
            .verbosity
            .as_deref()
            .is_some_and(|current| current != value)
        {
            return Err(AdapterError::new("text.verbosity and verbosity conflict"));
        }
        ir.verbosity = Some(value);
    }
    if let Some(value) = optional_text(snapshot, "textVerbosity")? {
        if ir
            .verbosity
            .as_deref()
            .is_some_and(|current| current != value)
        {
            return Err(AdapterError::new(
                "text.verbosity and textVerbosity conflict",
            ));
        }
        ir.verbosity = Some(value);
    }
    ir.prompt_cache_key = optional_text(snapshot, "prompt_cache_key")?;
    ir.safety_identifier = optional_text(snapshot, "safety_identifier")?;
    ir.user = optional_text(snapshot, "user")?;
    ir.metadata = optional_object(snapshot, "metadata")?;
    ir.client_metadata = optional_object(snapshot, "client_metadata")?;
    ir.service_tier = optional_text(snapshot, "service_tier")?;
    Ok(())
}

fn decode_responses_item(raw: &Value, ir: &mut RequestIr) -> Result<(), AdapterError> {
    let item = as_object(raw, "input item")?;
    let mut kind = optional_str(item, "type", "input item type")?;
    if kind.is_empty() && member(item, "role").is_some() {
        kind = "message".to_string();
    }
    match kind.as_str() {
        "message" => decode_responses_message(item, ir),
        "function_call" => decode_responses_call(item, ir),
        "function_call_output" => decode_responses_call_output(item, ir),
        "reasoning" => {
            let part = decode_responses_reasoning_item(item)?;
            append_assistant_part(ir, part);
            Ok(())
        }
        "item_reference" => Err(AdapterError::new(
            "stateful Responses requests cannot be converted",
        )),
        _ => Err(AdapterError::new("input item type is not supported")),
    }
}

fn decode_responses_message(
    item: &Map<String, Value>,
    ir: &mut RequestIr,
) -> Result<(), AdapterError> {
    let role = required_str(item, "role", "message role")?;
    if role == "assistant" {
        ensure_only(
            item,
            &["type", "role", "content", "id", "status", "phase"],
            "message",
        )?;
        if let Some(status) = member(item, "status") {
            let status = as_str(status, "message status")?;
            if status != "completed" {
                return Err(AdapterError::new(
                    "assistant message status cannot be converted",
                ));
            }
        }
        // An id and phase are Responses replay bookkeeping. No cross target
        // in this matrix can consume either, and Sluice does not treat their
        // omission as loss; validate them and leave them out of the IR.
        if let Some(raw_id) = member(item, "id") {
            as_str(raw_id, "message id")?;
        }
        if let Some(raw_phase) = item.get("phase") {
            if !raw_phase.is_null() {
                as_str(raw_phase, "message phase")?;
            }
        }
    } else {
        ensure_only(item, &["type", "role", "content"], "message")?;
    }
    let raw_content =
        member(item, "content").ok_or_else(|| AdapterError::new("message content is required"))?;
    let parts = decode_responses_content(raw_content)?;
    match role.as_str() {
        "system" | "developer" => {
            if !ir.messages.is_empty() {
                return Err(AdapterError::new(
                    "system content after a conversation turn cannot be converted",
                ));
            }
            if parts
                .iter()
                .any(|part| !matches!(part, RequestPart::Text(_)))
            {
                return Err(AdapterError::new("system content must be text"));
            }
            ir.system.extend(parts);
        }
        "user" => ir.messages.push(RequestMessage {
            role: RequestRole::User,
            parts,
        }),
        "assistant" => append_assistant_parts(ir, parts),
        _ => return Err(AdapterError::new("message role is not recognized")),
    }
    Ok(())
}

fn decode_responses_content(raw: &Value) -> Result<Vec<RequestPart>, AdapterError> {
    if let Some(text) = raw.as_str() {
        return Ok(vec![RequestPart::Text(text.to_string())]);
    }
    let items = as_array(raw, "content")?;
    let mut parts = Vec::new();
    for raw_item in items {
        let item = as_object(raw_item, "content part")?;
        let kind = required_str(item, "type", "content part type")?;
        match kind.as_str() {
            "input_text" | "output_text" => {
                ensure_only(item, &["type", "text", "annotations"], "content part")?;
                if let Some(annotations) = member(item, "annotations") {
                    if !as_array(annotations, "annotations")?.is_empty() {
                        return Err(AdapterError::new("content citations cannot be converted"));
                    }
                }
                let text = required_str(item, "text", "text part")?;
                parts.push(RequestPart::Text(text));
            }
            "text" => {
                ensure_only(item, &["type", "text"], "content part")?;
                let text = required_str(item, "text", "text part")?;
                parts.push(RequestPart::Text(text));
            }
            "refusal" => {
                ensure_only(item, &["type", "refusal"], "content part")?;
                let text = required_str(item, "refusal", "refusal part")?;
                parts.push(RequestPart::Text(text));
            }
            "input_image" | "input_file" | "input_audio" => {
                return Err(AdapterError::new("multimodal content cannot be converted"))
            }
            _ => return Err(AdapterError::new("content part type is not supported")),
        }
    }
    Ok(parts)
}

fn decode_responses_call(
    item: &Map<String, Value>,
    ir: &mut RequestIr,
) -> Result<(), AdapterError> {
    ensure_only(
        item,
        &["type", "id", "call_id", "name", "arguments", "status"],
        "function call",
    )?;
    let call_id = required_str(item, "call_id", "function_call call_id")?;
    let name = required_str(item, "name", "function_call name")?;
    let arguments = optional_str(item, "arguments", "function_call arguments")?;
    append_assistant_part(
        ir,
        RequestPart::ToolCall(ToolCallPart {
            id: call_id,
            name,
            args: arguments.is_empty().then(|| json!({})),
            args_text: arguments,
        }),
    );
    Ok(())
}

fn decode_responses_call_output(
    item: &Map<String, Value>,
    ir: &mut RequestIr,
) -> Result<(), AdapterError> {
    ensure_only(
        item,
        &["type", "id", "call_id", "output", "status"],
        "function call output",
    )?;
    let call_id = required_str(item, "call_id", "function_call_output call_id")?;
    let output = member(item, "output")
        .ok_or_else(|| AdapterError::new("function_call_output output is required"))?;
    let content = decode_responses_content(output)?;
    let part = RequestPart::ToolResult(ToolResultPart {
        call_id,
        name: String::new(),
        content,
        is_error: false,
    });
    append_tool_result(ir, part);
    Ok(())
}

fn decode_responses_reasoning(
    raw: &Value,
) -> Result<(Option<RequestReasoning>, Option<String>), AdapterError> {
    let reasoning = as_object(raw, "reasoning")?;
    ensure_only(reasoning, &["effort", "summary"], "reasoning")?;
    let effort = match member(reasoning, "effort") {
        None => None,
        Some(Value::Null) => None,
        Some(raw_effort) => {
            let effort = as_str(raw_effort, "reasoning effort")?;
            if effort.is_empty() {
                None
            } else {
                Some(RequestReasoning::Effort(normalize_effort(effort)?))
            }
        }
    };
    let summary = match member(reasoning, "summary") {
        None => None,
        Some(Value::Null) => None,
        Some(raw_summary) => {
            let summary = as_str(raw_summary, "reasoning summary")?;
            (!summary.is_empty()).then(|| summary.to_owned())
        }
    };
    Ok((effort, summary))
}

fn decode_responses_reasoning_item(item: &Map<String, Value>) -> Result<RequestPart, AdapterError> {
    ensure_only(
        item,
        &[
            "type",
            "id",
            "summary",
            "content",
            "encrypted_content",
            "status",
        ],
        "reasoning item",
    )?;
    let id = optional_str(item, "id", "reasoning id")?;
    let opaque = optional_str(item, "encrypted_content", "reasoning encrypted_content")?;
    let summary = decode_responses_reasoning_text(item, "summary", "summary_text")?;
    let content = decode_responses_reasoning_text(item, "content", "reasoning_text")?;
    if summary.is_some() && content.is_some() && summary != content {
        return Err(AdapterError::new("reasoning summary and content conflict"));
    }
    let text = summary.or(content).unwrap_or_default();
    Ok(RequestPart::Thinking(ThinkingPart {
        text,
        id,
        signature: String::new(),
        opaque,
        origin: Some(Protocol::OpenAiResponses),
    }))
}

fn decode_responses_reasoning_text(
    item: &Map<String, Value>,
    key: &str,
    expected_kind: &str,
) -> Result<Option<String>, AdapterError> {
    let Some(raw) = member(item, key) else {
        return Ok(None);
    };
    let entries = as_array(raw, "reasoning entry")?;
    let mut text = Vec::new();
    for raw_entry in entries {
        let entry = as_object(raw_entry, "reasoning entry")?;
        ensure_only(entry, &["type", "text"], "reasoning entry")?;
        let kind = required_str(entry, "type", "reasoning part type")?;
        if kind != expected_kind {
            return Err(AdapterError::new("reasoning part type is not supported"));
        }
        let value = required_str(entry, "text", "reasoning text")?;
        text.push(RequestPart::Text(value));
    }
    Ok(Some(text_of(&text, "\n\n")))
}

fn decode_responses_tools(raw: &Value) -> Result<Vec<RequestTool>, AdapterError> {
    let tools = as_array(raw, "tools")?;
    let mut out = Vec::new();
    for raw_tool in tools {
        let tool = as_object(raw_tool, "tool")?;
        ensure_only(
            tool,
            &["type", "name", "description", "parameters", "strict"],
            "tool function",
        )?;
        let kind = required_str(tool, "type", "tool type")?;
        if kind != "function" {
            return Err(AdapterError::new(
                "only client function tools can be converted",
            ));
        }
        out.push(decode_tool_definition(tool, "parameters")?);
    }
    Ok(out)
}

fn decode_responses_text(
    raw: &Value,
) -> Result<(Option<RequestFormat>, Option<String>), AdapterError> {
    let text = as_object(raw, "text")?;
    ensure_only(text, &["format", "verbosity"], "text")?;
    let verbosity = match member(text, "verbosity") {
        None => None,
        Some(Value::Null) => None,
        Some(raw_verbosity) => {
            let verbosity = as_str(raw_verbosity, "text verbosity")?;
            (!verbosity.is_empty()).then(|| verbosity.to_owned())
        }
    };
    let Some(raw_format) = member(text, "format") else {
        return Ok((None, verbosity));
    };
    let format = as_object(raw_format, "text format")?;
    let kind = required_str(format, "type", "text format type")?;
    let format = match kind.as_str() {
        "text" | "json_object" => {
            ensure_only(format, &["type"], "text format")?;
            Some(RequestFormat {
                kind: if kind == "text" {
                    RequestFormatKind::Text
                } else {
                    RequestFormatKind::JsonObject
                },
                name: String::new(),
                description: String::new(),
                schema: None,
                strict: None,
            })
        }
        "json_schema" => Some(decode_schema_format(raw_format)?),
        _ => return Err(AdapterError::new("text format type is not recognized")),
    };
    Ok((format, verbosity))
}

fn decode_schema_format(raw: &Value) -> Result<RequestFormat, AdapterError> {
    let spec = as_object(raw, "response format")?;
    ensure_only(
        spec,
        &["name", "description", "schema", "strict"],
        "response format",
    )?;
    let name = optional_str(spec, "name", "response format name")?;
    let description = optional_str(spec, "description", "response format description")?;
    let schema = match member(spec, "schema") {
        Some(raw) if !raw.is_object() => {
            return Err(AdapterError::new(
                "response format schema must be an object",
            ))
        }
        Some(raw) => Some(raw.clone()),
        None => None,
    };
    let strict = optional_bool(spec, "strict", "response format strict")?;
    Ok(RequestFormat {
        kind: RequestFormatKind::JsonSchema,
        name,
        description,
        schema,
        strict,
    })
}

fn decode_messages(snapshot: &RequestSnapshot<'_>, ir: &mut RequestIr) -> Result<(), AdapterError> {
    let raw_max = json_field(snapshot, "max_tokens")?
        .ok_or_else(|| AdapterError::new("max_tokens is required"))?;
    let max_tokens = as_i64(&raw_max, "max_tokens")?;
    if max_tokens <= 0 {
        return Err(AdapterError::new("max_tokens must be a positive integer"));
    }
    ir.max_tokens = Some(max_tokens);

    if let Some(raw) = json_field(snapshot, "system")? {
        ir.system = decode_messages_system(&raw)?;
    }

    let raw_messages = json_field(snapshot, "messages")?
        .ok_or_else(|| AdapterError::new("messages is required"))?;
    let messages = as_array(&raw_messages, "messages")?;
    if messages.is_empty() {
        return Err(AdapterError::new("messages must not be empty"));
    }
    for raw in messages {
        let message = decode_messages_message(raw)?;
        if !message.parts.is_empty() {
            ir.messages.push(message);
        }
    }

    if let Some(raw) = json_field(snapshot, "tools")? {
        ir.tools = decode_messages_tools(&raw)?;
    }
    if let Some(raw) = json_field(snapshot, "tool_choice")? {
        decode_messages_tool_choice(&raw, ir)?;
    }
    if let Some(raw) = json_field(snapshot, "thinking")? {
        ir.reasoning = Some(decode_messages_thinking(&raw)?);
    }
    if let Some(raw) = json_field(snapshot, "output_config")? {
        decode_messages_output_config(&raw, ir)?;
    }
    ir.temperature = optional_number(snapshot, "temperature")?;
    ir.top_p = optional_number(snapshot, "top_p")?;
    ir.top_k = optional_i64(snapshot, "top_k")?;
    if let Some(raw) = json_field(snapshot, "stop_sequences")? {
        ir.stop = decode_stop(&raw, "stop_sequences")?;
    }
    Ok(())
}

fn decode_messages_system(raw: &Value) -> Result<Vec<RequestPart>, AdapterError> {
    if let Some(text) = raw.as_str() {
        return Ok(vec![RequestPart::Text(text.to_string())]);
    }
    let blocks = as_array(raw, "system")?;
    let mut parts = Vec::new();
    for raw_block in blocks {
        let block = as_object(raw_block, "system block")?;
        ensure_only(block, &["type", "text"], "system block")?;
        let kind = required_str(block, "type", "system block type")?;
        if kind != "text" {
            return Err(AdapterError::new("system blocks must be text"));
        }
        let text = required_str(block, "text", "system text")?;
        parts.push(RequestPart::Text(text));
    }
    Ok(parts)
}

fn decode_messages_message(raw: &Value) -> Result<RequestMessage, AdapterError> {
    let message = as_object(raw, "message")?;
    ensure_only(message, &["role", "content"], "message")?;
    let role = required_str(message, "role", "message role")?;
    let role = match role.as_str() {
        "user" => RequestRole::User,
        "assistant" => RequestRole::Assistant,
        _ => return Err(AdapterError::new("message role is not recognized")),
    };
    let raw_content = member(message, "content")
        .ok_or_else(|| AdapterError::new("message content is required"))?;
    let parts = decode_messages_content(raw_content)?;
    Ok(RequestMessage { role, parts })
}

fn decode_messages_content(raw: &Value) -> Result<Vec<RequestPart>, AdapterError> {
    if let Some(text) = raw.as_str() {
        return Ok(vec![RequestPart::Text(text.to_string())]);
    }
    let blocks = as_array(raw, "content")?;
    let mut parts = Vec::new();
    for raw_block in blocks {
        let part = decode_messages_block(raw_block)?;
        parts.push(part);
    }
    Ok(parts)
}

fn decode_messages_block(raw: &Value) -> Result<RequestPart, AdapterError> {
    let block = as_object(raw, "content block")?;
    let kind = required_str(block, "type", "content block type")?;
    match kind.as_str() {
        "text" => {
            ensure_only(block, &["type", "text"], "text block")?;
            Ok(RequestPart::Text(required_str(
                block,
                "text",
                "text block",
            )?))
        }
        "tool_use" => {
            ensure_only(block, &["type", "id", "name", "input"], "tool_use")?;
            let id = required_str(block, "id", "tool_use id")?;
            let name = required_str(block, "name", "tool_use name")?;
            let input = member(block, "input")
                .ok_or_else(|| AdapterError::new("tool_use input must be an object"))?;
            if !input.is_object() {
                return Err(AdapterError::new("tool_use input must be an object"));
            }
            Ok(RequestPart::ToolCall(ToolCallPart {
                id,
                name,
                args: Some(input.clone()),
                args_text: String::new(),
            }))
        }
        "tool_result" => {
            ensure_only(
                block,
                &["type", "tool_use_id", "content", "is_error"],
                "tool_result",
            )?;
            let call_id = required_str(block, "tool_use_id", "tool_result tool_use_id")?;
            let content = match member(block, "content") {
                Some(raw) => decode_messages_tool_content(raw)?,
                None => Vec::new(),
            };
            let is_error =
                optional_bool(block, "is_error", "tool_result is_error")?.unwrap_or(false);
            Ok(RequestPart::ToolResult(ToolResultPart {
                call_id,
                name: String::new(),
                content,
                is_error,
            }))
        }
        "thinking" => {
            ensure_only(block, &["type", "thinking", "signature"], "thinking block")?;
            let text = optional_str(block, "thinking", "thinking text")?;
            let signature = optional_str(block, "signature", "thinking signature")?;
            Ok(RequestPart::Thinking(ThinkingPart {
                text,
                id: String::new(),
                signature,
                opaque: String::new(),
                origin: Some(Protocol::AnthropicMessages),
            }))
        }
        "redacted_thinking" => {
            ensure_only(block, &["type", "data"], "redacted_thinking")?;
            let data = required_str(block, "data", "redacted_thinking data")?;
            Ok(RequestPart::Thinking(ThinkingPart {
                text: String::new(),
                id: String::new(),
                signature: String::new(),
                opaque: data,
                origin: Some(Protocol::AnthropicMessages),
            }))
        }
        "image" | "document" | "search_result" => {
            Err(AdapterError::new("multimodal content cannot be converted"))
        }
        _ => Err(AdapterError::new("content block type is not supported")),
    }
}

fn decode_messages_tool_content(raw: &Value) -> Result<Vec<RequestPart>, AdapterError> {
    if let Some(text) = raw.as_str() {
        return Ok(vec![RequestPart::Text(text.to_string())]);
    }
    let blocks = as_array(raw, "tool result content")?;
    let mut parts = Vec::new();
    for raw_block in blocks {
        let block = as_object(raw_block, "tool result block")?;
        ensure_only(block, &["type", "text"], "tool result block")?;
        let kind = required_str(block, "type", "tool result block type")?;
        if kind != "text" {
            return Err(AdapterError::new(
                "tool result content cannot be represented",
            ));
        }
        parts.push(RequestPart::Text(required_str(
            block,
            "text",
            "tool result text",
        )?));
    }
    Ok(parts)
}

fn decode_messages_tools(raw: &Value) -> Result<Vec<RequestTool>, AdapterError> {
    let tools = as_array(raw, "tools")?;
    let mut out = Vec::new();
    for raw_tool in tools {
        let tool = as_object(raw_tool, "tool")?;
        ensure_only(
            tool,
            &["type", "name", "description", "input_schema", "strict"],
            "tool function",
        )?;
        let kind = optional_str(tool, "type", "tool type")?;
        if !kind.is_empty() && kind != "custom" {
            return Err(AdapterError::new(
                "only client function tools can be converted",
            ));
        }
        out.push(decode_tool_definition(tool, "input_schema")?);
    }
    Ok(out)
}

fn decode_messages_tool_choice(raw: &Value, ir: &mut RequestIr) -> Result<(), AdapterError> {
    let choice = as_object(raw, "tool_choice")?;
    ensure_only(
        choice,
        &["type", "name", "disable_parallel_tool_use"],
        "tool_choice",
    )?;
    let kind = required_str(choice, "type", "tool_choice type")?;
    let decoded = match kind.as_str() {
        "auto" => RequestToolChoice::Auto,
        "any" => RequestToolChoice::Required,
        "none" => RequestToolChoice::None,
        "tool" => RequestToolChoice::Tool(required_str(choice, "name", "tool_choice name")?),
        _ => return Err(AdapterError::new("tool_choice type is not recognized")),
    };
    if kind != "tool" && member(choice, "name").is_some() {
        return Err(AdapterError::new("tool_choice name is not supported"));
    }
    if let Some(disable) = optional_bool(
        choice,
        "disable_parallel_tool_use",
        "disable_parallel_tool_use",
    )? {
        ir.parallel_tool_calls = Some(!disable);
    }
    ir.tool_choice = Some(decoded);
    Ok(())
}

fn decode_messages_thinking(raw: &Value) -> Result<RequestReasoning, AdapterError> {
    let thinking = as_object(raw, "thinking")?;
    let kind = required_str(thinking, "type", "thinking type")?;
    match kind.as_str() {
        "enabled" => {
            ensure_only(thinking, &["type", "budget_tokens"], "thinking")?;
            let budget = optional_member_i64(thinking, "budget_tokens", "thinking budget_tokens")?
                .ok_or_else(|| AdapterError::new("thinking budget_tokens must be positive"))?;
            if budget < 1 {
                return Err(AdapterError::new("thinking budget_tokens must be positive"));
            }
            Ok(RequestReasoning::Budget(budget))
        }
        "disabled" => {
            ensure_only(thinking, &["type"], "thinking")?;
            Ok(RequestReasoning::Disabled)
        }
        "adaptive" => {
            ensure_only(thinking, &["type"], "thinking")?;
            Ok(RequestReasoning::Adaptive)
        }
        _ => Err(AdapterError::new("thinking type is not recognized")),
    }
}

fn decode_messages_output_config(raw: &Value, ir: &mut RequestIr) -> Result<(), AdapterError> {
    let output = as_object(raw, "output_config")?;
    ensure_only(output, &["effort"], "output_config")?;
    let Some(raw_effort) = member(output, "effort") else {
        return Ok(());
    };
    let effort = as_str(raw_effort, "output_config effort")?.to_lowercase();
    if !matches!(effort.as_str(), "low" | "medium" | "high" | "xhigh" | "max") {
        return Err(AdapterError::new("output_config effort is not recognized"));
    }
    if matches!(
        ir.reasoning,
        Some(RequestReasoning::Disabled) | Some(RequestReasoning::Budget(_))
    ) {
        return Err(AdapterError::new(
            "thinking and output_config.effort conflict",
        ));
    }
    ir.reasoning = Some(RequestReasoning::Effort(effort));
    Ok(())
}

// ---------------------------------------------------------------------------
// Gemini

fn decode_gemini(snapshot: &RequestSnapshot<'_>, ir: &mut RequestIr) -> Result<(), AdapterError> {
    for key in ["model", "stream", "cachedContent"] {
        if snapshot.raw_value(key).is_some() {
            return Err(AdapterError::new(
                "Gemini request carries unsupported state",
            ));
        }
    }
    let raw_contents = json_field(snapshot, "contents")?
        .ok_or_else(|| AdapterError::new("contents is required"))?;
    let contents = as_array(&raw_contents, "contents")?;
    for raw in contents {
        let content = as_object(raw, "content")?;
        ensure_only(content, &["role", "parts"], "content")?;
        let role = optional_str(content, "role", "content role")?;
        let parts = decode_gemini_parts(
            member(content, "parts").ok_or_else(|| AdapterError::new("parts is required"))?,
        )?;
        if parts.is_empty() {
            continue;
        }
        match role.as_str() {
            "model" => append_assistant_parts(ir, parts),
            "user" | "" => ir.messages.push(RequestMessage {
                role: RequestRole::User,
                parts,
            }),
            _ => return Err(AdapterError::new("content role is not recognized")),
        }
    }
    if ir.messages.is_empty() {
        return Err(AdapterError::new(
            "contents must contain a conversation turn",
        ));
    }
    if let Some(raw) = json_field(snapshot, "systemInstruction")? {
        let system = as_object(&raw, "systemInstruction")?;
        ensure_only(system, &["parts"], "systemInstruction")?;
        let parts = decode_gemini_parts(
            member(system, "parts")
                .ok_or_else(|| AdapterError::new("systemInstruction parts is required"))?,
        )?;
        for part in parts {
            match part {
                RequestPart::Text(text) => ir.system.push(RequestPart::Text(text)),
                _ => return Err(AdapterError::new("systemInstruction must be text")),
            }
        }
    }
    if let Some(raw) = json_field(snapshot, "tools")? {
        ir.tools = decode_gemini_tools(&raw)?;
    }
    if let Some(raw) = json_field(snapshot, "toolConfig")? {
        decode_gemini_tool_config(&raw, ir)?;
    }
    if let Some(raw) = json_field(snapshot, "generationConfig")? {
        decode_gemini_generation(&raw, ir)?;
    }
    if let Some(raw) = json_field(snapshot, "safetySettings")? {
        if !as_array(&raw, "safetySettings")?.is_empty() {
            return Err(AdapterError::new("safety settings cannot be converted"));
        }
    }
    Ok(())
}

fn decode_gemini_parts(raw: &Value) -> Result<Vec<RequestPart>, AdapterError> {
    let items = as_array(raw, "parts")?;
    let mut parts = Vec::new();
    for raw_part in items {
        let part = as_object(raw_part, "part")?;
        if let Some(raw_text) = member(part, "text") {
            ensure_only(part, &["text", "thought", "thoughtSignature"], "part")?;
            let text = as_str(raw_text, "text")?.to_string();
            let thought = optional_bool(part, "thought", "thought")?.unwrap_or(false);
            let signature = optional_str(part, "thoughtSignature", "thoughtSignature")?;
            if thought || !signature.is_empty() {
                parts.push(RequestPart::Thinking(ThinkingPart {
                    text,
                    id: String::new(),
                    signature,
                    opaque: String::new(),
                    origin: Some(Protocol::Gemini),
                }));
            } else {
                parts.push(RequestPart::Text(text));
            }
            continue;
        }
        if let Some(raw_call) = member(part, "functionCall") {
            ensure_only(part, &["functionCall", "thoughtSignature"], "part")?;
            let call = as_object(raw_call, "functionCall")?;
            ensure_only(call, &["id", "name", "args"], "functionCall")?;
            if !optional_str(part, "thoughtSignature", "thoughtSignature")?.is_empty() {
                // ponytail: the IR has no tool-call signature slot yet. Task U
                // and R1 extend reasoning provenance; add it there with a
                // shared field instead of inventing a second one here.
                return Err(AdapterError::new("signed tool calls cannot be converted"));
            }
            let id = optional_str(call, "id", "functionCall id")?;
            let name = required_str(call, "name", "functionCall name")?;
            let args = match member(call, "args") {
                Some(raw) if raw.is_object() => Some(raw.clone()),
                Some(_) => return Err(AdapterError::new("functionCall args must be an object")),
                None => Some(json!({})),
            };
            parts.push(RequestPart::ToolCall(ToolCallPart {
                id,
                name,
                args,
                args_text: String::new(),
            }));
            continue;
        }
        if let Some(raw_result) = member(part, "functionResponse") {
            ensure_only(part, &["functionResponse", "thoughtSignature"], "part")?;
            if !optional_str(part, "thoughtSignature", "thoughtSignature")?.is_empty() {
                return Err(AdapterError::new("signed tool results cannot be converted"));
            }
            let result = as_object(raw_result, "functionResponse")?;
            ensure_only(result, &["id", "name", "response"], "functionResponse")?;
            let call_id = optional_str(result, "id", "functionResponse id")?;
            let name = required_str(result, "name", "functionResponse name")?;
            let (text, is_error) = match member(result, "response") {
                Some(raw) => gemini_response_text(raw)?,
                None => (String::new(), false),
            };
            parts.push(RequestPart::ToolResult(ToolResultPart {
                call_id,
                name,
                content: vec![RequestPart::Text(text)],
                is_error,
            }));
            continue;
        }
        if member(part, "inlineData").is_some() {
            return Err(AdapterError::new("multimodal content cannot be converted"));
        }
        return Err(AdapterError::new("part type is not supported"));
    }
    Ok(parts)
}

fn gemini_response_text(raw: &Value) -> Result<(String, bool), AdapterError> {
    let response = as_object(raw, "functionResponse response")?;
    if response.len() == 1 {
        for key in ["output", "result", "content", "error"] {
            if let Some(value) = response.get(key) {
                if let Some(text) = value.as_str() {
                    return Ok((text.to_string(), key == "error"));
                }
            }
        }
    }
    serde_json::to_string(raw)
        .map(|text| (text, false))
        .map_err(|_| AdapterError::new("functionResponse response must be an object"))
}

fn decode_gemini_tools(raw: &Value) -> Result<Vec<RequestTool>, AdapterError> {
    let items = as_array(raw, "tools")?;
    let mut tools = Vec::new();
    for raw_tool in items {
        let item = as_object(raw_tool, "tool")?;
        ensure_only(item, &["functionDeclarations"], "tool")?;
        let Some(raw_decls) = member(item, "functionDeclarations") else {
            continue;
        };
        if raw_decls.is_null() {
            continue;
        }
        for raw_decl in as_array(raw_decls, "functionDeclarations")? {
            let decl = as_object(raw_decl, "function declaration")?;
            ensure_only(
                decl,
                &["name", "description", "parameters", "parametersJsonSchema"],
                "function declaration",
            )?;
            let name = required_str(decl, "name", "function declaration name")?;
            let description =
                optional_str(decl, "description", "function declaration description")?;
            let parameters = match (
                member(decl, "parametersJsonSchema"),
                member(decl, "parameters"),
            ) {
                (Some(_), Some(_)) => {
                    return Err(AdapterError::new(
                        "function declaration carries two schemas",
                    ))
                }
                (Some(raw), None) => raw.clone(),
                (None, Some(raw)) => openapi_schema(raw)?,
                (None, None) => empty_schema(),
            };
            tools.push(RequestTool {
                name,
                description,
                parameters,
                strict: None,
            });
        }
    }
    Ok(tools)
}

fn decode_gemini_tool_config(raw: &Value, ir: &mut RequestIr) -> Result<(), AdapterError> {
    let config = as_object(raw, "toolConfig")?;
    ensure_only(config, &["functionCallingConfig"], "toolConfig")?;
    let Some(raw_calling) = member(config, "functionCallingConfig") else {
        return Ok(());
    };
    let calling = as_object(raw_calling, "functionCallingConfig")?;
    ensure_only(
        calling,
        &["mode", "allowedFunctionNames"],
        "functionCallingConfig",
    )?;
    let mode = required_str(calling, "mode", "functionCallingConfig mode")?;
    let names = match member(calling, "allowedFunctionNames") {
        Some(raw) => {
            let mut names = Vec::new();
            for name in as_array(raw, "allowedFunctionNames")? {
                names.push(as_str(name, "allowedFunctionNames")?.to_string());
            }
            names
        }
        None => Vec::new(),
    };
    ir.tool_choice = Some(match mode.as_str() {
        "AUTO" => RequestToolChoice::Auto,
        "NONE" => RequestToolChoice::None,
        "ANY" => match names.as_slice() {
            [] => RequestToolChoice::Required,
            [name] => RequestToolChoice::Tool(name.clone()),
            _ => return Err(AdapterError::new("ANY allows more than one function")),
        },
        "VALIDATED" => RequestToolChoice::Required,
        _ => {
            return Err(AdapterError::new(
                "functionCallingConfig mode is not recognized",
            ))
        }
    });
    Ok(())
}

fn decode_gemini_generation(raw: &Value, ir: &mut RequestIr) -> Result<(), AdapterError> {
    let config = as_object(raw, "generationConfig")?;
    ensure_only(
        config,
        &[
            "maxOutputTokens",
            "temperature",
            "topP",
            "topK",
            "seed",
            "presencePenalty",
            "frequencyPenalty",
            "stopSequences",
            "candidateCount",
            "responseMimeType",
            "responseSchema",
            "responseJsonSchema",
            "thinkingConfig",
            "responseModalities",
        ],
        "generationConfig",
    )?;
    ir.max_tokens = optional_member_i64(config, "maxOutputTokens", "maxOutputTokens")?;
    if ir.max_tokens.is_some_and(|value| value < 0) {
        return Err(AdapterError::new("maxOutputTokens must not be negative"));
    }
    ir.temperature = optional_member_number(config, "temperature", "temperature")?;
    ir.top_p = optional_member_number(config, "topP", "topP")?;
    ir.top_k = optional_member_i64(config, "topK", "topK")?;
    ir.seed = optional_member_i64(config, "seed", "seed")?;
    ir.presence_penalty = optional_member_number(config, "presencePenalty", "presencePenalty")?;
    ir.frequency_penalty = optional_member_number(config, "frequencyPenalty", "frequencyPenalty")?;
    if let Some(raw) = member(config, "stopSequences") {
        ir.stop = decode_stop(raw, "stopSequences")?;
    }
    if let Some(raw) = member(config, "candidateCount") {
        if as_i64(raw, "candidateCount")? != 1 {
            return Err(AdapterError::new(
                "only a single candidate can be converted",
            ));
        }
    }
    let mime = optional_str(config, "responseMimeType", "responseMimeType")?;
    let schema = match (
        member(config, "responseJsonSchema"),
        member(config, "responseSchema"),
    ) {
        (Some(_), Some(_)) => {
            return Err(AdapterError::new("generationConfig carries two schemas"))
        }
        (Some(raw), None) => Some(raw.clone()),
        (None, Some(raw)) => Some(openapi_schema(raw)?),
        (None, None) => None,
    };
    if !mime.is_empty() || schema.is_some() {
        let kind = match (mime.as_str(), schema.is_some()) {
            ("text/plain", false) | ("", false) => RequestFormatKind::Text,
            ("application/json", false) => RequestFormatKind::JsonObject,
            ("application/json", true) => RequestFormatKind::JsonSchema,
            _ => return Err(AdapterError::new("response format is not recognized")),
        };
        ir.response_format = Some(RequestFormat {
            kind,
            name: String::new(),
            description: String::new(),
            schema,
            strict: None,
        });
    }
    if let Some(raw) = member(config, "thinkingConfig") {
        let thinking = as_object(raw, "thinkingConfig")?;
        ensure_only(
            thinking,
            &["thinkingLevel", "thinkingBudget"],
            "thinkingConfig",
        )?;
        if let Some(level) = member(thinking, "thinkingLevel") {
            let level = as_str(level, "thinkingLevel")?.to_lowercase();
            if !matches!(level.as_str(), "low" | "medium" | "high") {
                return Err(AdapterError::new("thinkingLevel is not recognized"));
            }
            ir.reasoning = Some(RequestReasoning::Effort(level));
        } else if let Some(budget) = member(thinking, "thinkingBudget") {
            let budget = as_i64(budget, "thinkingBudget")?;
            ir.reasoning = Some(match budget {
                0 => RequestReasoning::Disabled,
                value if value < 0 => RequestReasoning::Adaptive,
                value => RequestReasoning::Budget(value),
            });
        }
    }
    if let Some(raw) = member(config, "responseModalities") {
        let modalities = as_array(raw, "responseModalities")?;
        if modalities.len() != 1 || modalities[0].as_str() != Some("TEXT") {
            return Err(AdapterError::new(
                "only text response modalities can be converted",
            ));
        }
    }
    Ok(())
}

fn encode_gemini(ir: &RequestIr) -> Result<Value, AdapterError> {
    let mut contents = Vec::new();
    for message in merge_turns(&ir.messages) {
        let role = match message.role {
            RequestRole::User => "user",
            RequestRole::Assistant => "model",
        };
        let mut parts = Vec::new();
        for part in &message.parts {
            match part {
                RequestPart::Text(text) => {
                    if !text.is_empty() {
                        parts.push(json!({"text": text}));
                    }
                }
                RequestPart::Thinking(thinking) => {
                    if thinking.origin == Some(Protocol::Gemini) {
                        let mut value = json!({"text": thinking.text, "thought": true});
                        if !thinking.signature.is_empty() {
                            value["thoughtSignature"] = Value::String(thinking.signature.clone());
                        }
                        parts.push(value);
                    } else if !thinking.signature.is_empty() || !thinking.opaque.is_empty() {
                        return Err(AdapterError::new("thinking signatures cannot be converted"));
                    } else if !thinking.text.is_empty() {
                        return Err(AdapterError::new("thinking history cannot be represented"));
                    }
                }
                RequestPart::ToolCall(call) => {
                    let mut function = Map::new();
                    if !call.id.is_empty() {
                        function.insert("id".into(), Value::String(call.id.clone()));
                    }
                    function.insert("name".into(), Value::String(call.name.clone()));
                    function.insert("args".into(), object_args(call)?);
                    parts.push(json!({"functionCall": function}));
                }
                RequestPart::ToolResult(result) => {
                    if result.name.is_empty() {
                        return Err(AdapterError::new("tool result names no tool call"));
                    }
                    let mut content = Vec::new();
                    for part in &result.content {
                        match part {
                            RequestPart::Text(text) => content.push(text.as_str()),
                            _ => {
                                return Err(AdapterError::new(
                                    "tool result content cannot be represented",
                                ))
                            }
                        }
                    }
                    let key = if result.is_error { "error" } else { "output" };
                    let mut response = Map::new();
                    response.insert(key.into(), Value::String(content.join("\n")));
                    let mut function = Map::new();
                    if !result.call_id.is_empty() {
                        function.insert("id".into(), Value::String(result.call_id.clone()));
                    }
                    function.insert("name".into(), Value::String(result.name.clone()));
                    function.insert("response".into(), Value::Object(response));
                    parts.push(json!({"functionResponse": function}));
                }
            }
        }
        if !parts.is_empty() {
            contents.push(json!({"role": role, "parts": parts}));
        }
    }
    let mut out = Map::new();
    out.insert("contents".into(), Value::Array(contents));
    if !ir.system.is_empty() {
        let mut text = Vec::new();
        for part in &ir.system {
            match part {
                RequestPart::Text(value) => text.push(value.as_str()),
                _ => return Err(AdapterError::new("system content cannot be represented")),
            }
        }
        out.insert(
            "systemInstruction".into(),
            json!({"parts": [{"text": text.join("\n\n")}]}),
        );
    }
    if !ir.tools.is_empty() {
        let mut declarations = Vec::new();
        for tool in &ir.tools {
            if tool.strict == Some(true) {
                return Err(AdapterError::new(
                    "tool strict has no exact Gemini spelling",
                ));
            }
            let mut decl = Map::new();
            decl.insert("name".into(), Value::String(tool.name.clone()));
            if !tool.description.is_empty() {
                decl.insert(
                    "description".into(),
                    Value::String(tool.description.clone()),
                );
            }
            decl.insert("parametersJsonSchema".into(), tool.parameters.clone());
            declarations.push(Value::Object(decl));
        }
        out.insert(
            "tools".into(),
            json!([{"functionDeclarations": declarations}]),
        );
    }
    if let Some(choice) = &ir.tool_choice {
        let mut calling = Map::new();
        match choice {
            RequestToolChoice::Auto => {
                calling.insert("mode".into(), Value::String("AUTO".into()));
            }
            RequestToolChoice::None => {
                calling.insert("mode".into(), Value::String("NONE".into()));
            }
            RequestToolChoice::Required => {
                calling.insert("mode".into(), Value::String("ANY".into()));
            }
            RequestToolChoice::Tool(name) => {
                calling.insert("mode".into(), Value::String("ANY".into()));
                calling.insert("allowedFunctionNames".into(), json!([name]));
            }
        }
        out.insert(
            "toolConfig".into(),
            json!({"functionCallingConfig": calling}),
        );
    }
    if ir.parallel_tool_calls == Some(false) {
        return Err(AdapterError::new(
            "parallel tool calls cannot be represented",
        ));
    }
    let mut generation = Map::new();
    if let Some(max) = ir.max_tokens {
        generation.insert("maxOutputTokens".into(), Value::from(max));
    }
    set_number(&mut generation, "temperature", &ir.temperature);
    set_number(&mut generation, "topP", &ir.top_p);
    if let Some(top_k) = ir.top_k {
        generation.insert("topK".into(), Value::from(top_k));
    }
    if !ir.stop.is_empty() {
        generation.insert("stopSequences".into(), json!(ir.stop));
    }
    if let Some(seed) = ir.seed {
        generation.insert("seed".into(), Value::from(seed));
    }
    set_number(&mut generation, "presencePenalty", &ir.presence_penalty);
    set_number(&mut generation, "frequencyPenalty", &ir.frequency_penalty);
    if let Some(format) = &ir.response_format {
        if format.kind != RequestFormatKind::Text {
            generation.insert(
                "responseMimeType".into(),
                Value::String("application/json".into()),
            );
            if let Some(schema) = &format.schema {
                generation.insert("responseJsonSchema".into(), schema.clone());
            }
        }
    }
    if let Some(reasoning) = &ir.reasoning {
        let mut thinking = Map::new();
        match reasoning {
            RequestReasoning::Disabled => {
                thinking.insert("thinkingBudget".into(), Value::from(0));
            }
            RequestReasoning::Budget(value) => {
                if *value < 0 {
                    return Err(AdapterError::new(
                        "thinking budget is not a non-negative integer",
                    ));
                }
                thinking.insert("thinkingBudget".into(), Value::from(*value));
            }
            RequestReasoning::Effort(effort) if effort == "none" => {
                thinking.insert("thinkingBudget".into(), Value::from(0));
            }
            RequestReasoning::Effort(effort) => {
                if !matches!(effort.as_str(), "low" | "medium" | "high") {
                    return Err(AdapterError::new(
                        "reasoning effort has no exact Gemini spelling",
                    ));
                }
                thinking.insert("thinkingLevel".into(), Value::String(effort.clone()));
            }
            RequestReasoning::Adaptive => {
                thinking.insert("thinkingBudget".into(), Value::from(-1));
            }
        }
        generation.insert("thinkingConfig".into(), Value::Object(thinking));
    }
    if !generation.is_empty() {
        out.insert("generationConfig".into(), Value::Object(generation));
    }
    Ok(Value::Object(out))
}

// ---------------------------------------------------------------------------
// Ollama

fn decode_ollama(snapshot: &RequestSnapshot<'_>, ir: &mut RequestIr) -> Result<(), AdapterError> {
    let raw_messages = json_field(snapshot, "messages")?
        .ok_or_else(|| AdapterError::new("messages is required"))?;
    let messages = as_array(&raw_messages, "messages")?;
    if messages.is_empty() {
        return Err(AdapterError::new("messages must not be empty"));
    }
    for raw in messages {
        decode_ollama_message(raw, ir)?;
    }
    if let Some(raw) = json_field(snapshot, "tools")? {
        ir.tools = decode_ollama_tools(&raw)?;
    }
    if let Some(raw) = json_field(snapshot, "format")? {
        if let Some(text) = raw.as_str() {
            if text != "json" {
                return Err(AdapterError::new("format is not recognized"));
            }
            ir.response_format = Some(RequestFormat {
                kind: RequestFormatKind::JsonObject,
                name: String::new(),
                description: String::new(),
                schema: None,
                strict: None,
            });
        } else if raw.is_object() {
            ir.response_format = Some(RequestFormat {
                kind: RequestFormatKind::JsonSchema,
                name: String::new(),
                description: String::new(),
                schema: Some(raw),
                strict: None,
            });
        } else {
            return Err(AdapterError::new(
                "format must be a string or a schema object",
            ));
        }
    }
    if let Some(raw) = json_field(snapshot, "options")? {
        let options = as_object(&raw, "options")?;
        ensure_only(
            options,
            &[
                "temperature",
                "top_p",
                "top_k",
                "num_predict",
                "stop",
                "seed",
                "presence_penalty",
                "frequency_penalty",
            ],
            "options",
        )?;
        ir.temperature = optional_member_number(options, "temperature", "temperature")?;
        ir.top_p = optional_member_number(options, "top_p", "top_p")?;
        ir.top_k = optional_member_i64(options, "top_k", "top_k")?;
        ir.max_tokens = optional_member_i64(options, "num_predict", "num_predict")?;
        if ir.max_tokens.is_some_and(|value| value < 0) {
            return Err(AdapterError::new("num_predict must not be negative"));
        }
        if let Some(raw) = member(options, "stop") {
            ir.stop = decode_stop(raw, "stop")?;
        }
        ir.seed = optional_member_i64(options, "seed", "seed")?;
        ir.presence_penalty =
            optional_member_number(options, "presence_penalty", "presence_penalty")?;
        ir.frequency_penalty =
            optional_member_number(options, "frequency_penalty", "frequency_penalty")?;
    }
    if let Some(raw) = json_field(snapshot, "think")? {
        ir.reasoning = Some(match raw {
            Value::Bool(true) => RequestReasoning::Adaptive,
            Value::Bool(false) => RequestReasoning::Disabled,
            Value::String(level) => {
                let level = level.to_lowercase();
                if !matches!(level.as_str(), "low" | "medium" | "high") {
                    return Err(AdapterError::new("think level is not recognized"));
                }
                RequestReasoning::Effort(level)
            }
            _ => return Err(AdapterError::new("think must be a boolean or a level")),
        });
    }
    Ok(())
}

fn decode_ollama_message(raw: &Value, ir: &mut RequestIr) -> Result<(), AdapterError> {
    let message = as_object(raw, "message")?;
    let role = required_str(message, "role", "message role")?;
    match role.as_str() {
        "system" => {
            ensure_only(message, &["role", "content"], "message")?;
            if !ir.messages.is_empty() {
                return Err(AdapterError::new(
                    "system content after a conversation turn cannot be converted",
                ));
            }
            let text = required_str(message, "content", "system content")?;
            ir.system.push(RequestPart::Text(text));
        }
        "user" => {
            ensure_only(message, &["role", "content", "images"], "message")?;
            if let Some(images) = member(message, "images") {
                if !as_array(images, "images")?.is_empty() {
                    return Err(AdapterError::new("multimodal content cannot be converted"));
                }
            }
            let text = required_str(message, "content", "user content")?;
            ir.messages.push(RequestMessage {
                role: RequestRole::User,
                parts: vec![RequestPart::Text(text)],
            });
        }
        "assistant" => {
            ensure_only(
                message,
                &["role", "content", "thinking", "tool_calls"],
                "message",
            )?;
            let mut parts = Vec::new();
            if let Some(raw) = member(message, "thinking") {
                let text = as_str(raw, "thinking")?;
                if !text.is_empty() {
                    parts.push(RequestPart::Thinking(ThinkingPart {
                        text: text.to_string(),
                        id: String::new(),
                        signature: String::new(),
                        opaque: String::new(),
                        origin: None,
                    }));
                }
            }
            if let Some(raw) = member(message, "content") {
                let text = as_str(raw, "assistant content")?;
                if !text.is_empty() {
                    parts.push(RequestPart::Text(text.to_string()));
                }
            }
            if let Some(raw_calls) = member(message, "tool_calls") {
                for raw_call in as_array(raw_calls, "tool_calls")? {
                    let call = as_object(raw_call, "tool call")?;
                    ensure_only(call, &["id", "function"], "tool call")?;
                    let id = optional_str(call, "id", "tool call id")?;
                    let function = as_object(
                        member(call, "function")
                            .ok_or_else(|| AdapterError::new("tool call function is required"))?,
                        "tool call function",
                    )?;
                    ensure_only(function, &["name", "arguments"], "tool call function")?;
                    let name = required_str(function, "name", "tool call name")?;
                    let arguments = member(function, "arguments");
                    let (args, args_text) = match arguments {
                        Some(Value::Object(_)) => (
                            arguments.cloned(),
                            arguments
                                .map(|value| serde_json::to_string(value).unwrap_or_default())
                                .unwrap_or_default(),
                        ),
                        Some(Value::String(text)) => (
                            strict_json_value(text).ok().filter(Value::is_object),
                            text.clone(),
                        ),
                        Some(_) => {
                            return Err(AdapterError::new("tool call arguments must be an object"))
                        }
                        None => (Some(json!({})), String::new()),
                    };
                    parts.push(RequestPart::ToolCall(ToolCallPart {
                        id,
                        name,
                        args,
                        args_text,
                    }));
                }
            }
            if !parts.is_empty() {
                ir.messages.push(RequestMessage {
                    role: RequestRole::Assistant,
                    parts,
                });
            }
        }
        "tool" => {
            ensure_only(
                message,
                &["role", "content", "tool_name", "tool_call_id"],
                "message",
            )?;
            let content = optional_str(message, "content", "tool content")?;
            let name = optional_str(message, "tool_name", "tool_name")?;
            let call_id = optional_str(message, "tool_call_id", "tool_call_id")?;
            append_tool_result(
                ir,
                RequestPart::ToolResult(ToolResultPart {
                    call_id,
                    name,
                    content: vec![RequestPart::Text(content)],
                    is_error: false,
                }),
            );
        }
        _ => return Err(AdapterError::new("message role is not recognized")),
    }
    Ok(())
}

fn decode_ollama_tools(raw: &Value) -> Result<Vec<RequestTool>, AdapterError> {
    let items = as_array(raw, "tools")?;
    let mut tools = Vec::new();
    for raw_tool in items {
        let item = as_object(raw_tool, "tool")?;
        ensure_only(item, &["type", "function"], "tool")?;
        if required_str(item, "type", "tool type")? != "function" {
            return Err(AdapterError::new(
                "only client function tools can be converted",
            ));
        }
        let function = as_object(
            member(item, "function")
                .ok_or_else(|| AdapterError::new("function tool requires function"))?,
            "tool function",
        )?;
        tools.push(decode_tool_definition(function, "parameters")?);
    }
    Ok(tools)
}

fn encode_ollama(ir: &RequestIr, model: &str) -> Result<Value, AdapterError> {
    let mut messages = Vec::new();
    if !ir.system.is_empty() {
        let mut text = Vec::new();
        for part in &ir.system {
            match part {
                RequestPart::Text(value) => text.push(value.as_str()),
                _ => return Err(AdapterError::new("system content cannot be represented")),
            }
        }
        messages.push(json!({"role": "system", "content": text.join("\n\n")}));
    }
    for message in &ir.messages {
        match message.role {
            RequestRole::User => {
                let mut text = Vec::new();
                for part in &message.parts {
                    match part {
                        RequestPart::Text(value) => text.push(value.clone()),
                        RequestPart::ToolResult(result) => {
                            let mut content = Vec::new();
                            for part in &result.content {
                                match part {
                                    RequestPart::Text(value) => content.push(value.as_str()),
                                    _ => {
                                        return Err(AdapterError::new(
                                            "tool result content cannot be represented",
                                        ))
                                    }
                                }
                            }
                            let mut tool = json!({"role": "tool", "content": content.join("\n")});
                            if !result.name.is_empty() {
                                tool["tool_name"] = Value::String(result.name.clone());
                            }
                            if !result.call_id.is_empty() {
                                tool["tool_call_id"] = Value::String(result.call_id.clone());
                            }
                            messages.push(tool);
                        }
                        _ => return Err(AdapterError::new("user content cannot be represented")),
                    }
                }
                if !text.is_empty() {
                    messages.push(json!({"role": "user", "content": text.join("\n\n")}));
                }
            }
            RequestRole::Assistant => {
                let mut text = Vec::new();
                let mut thinking = Vec::new();
                let mut calls = Vec::new();
                for part in &message.parts {
                    match part {
                        RequestPart::Text(value) => text.push(value.as_str()),
                        RequestPart::Thinking(reasoning) => {
                            if !reasoning.signature.is_empty() || !reasoning.opaque.is_empty() {
                                return Err(AdapterError::new(
                                    "thinking signatures cannot be converted",
                                ));
                            }
                            if !reasoning.text.is_empty() {
                                thinking.push(reasoning.text.as_str());
                            }
                        }
                        RequestPart::ToolCall(call) => {
                            calls.push(json!({
                                "id": call.id,
                                "function": {
                                    "name": call.name,
                                    "arguments": object_args(call)?,
                                }
                            }));
                        }
                        RequestPart::ToolResult(_) => {
                            return Err(AdapterError::new(
                                "assistant content cannot be represented",
                            ))
                        }
                    }
                }
                let mut assistant = Map::new();
                assistant.insert("role".into(), Value::String("assistant".into()));
                assistant.insert("content".into(), Value::String(text.concat()));
                if !thinking.is_empty() {
                    assistant.insert("thinking".into(), Value::String(thinking.join("\n\n")));
                }
                if !calls.is_empty() {
                    assistant.insert("tool_calls".into(), Value::Array(calls));
                }
                messages.push(Value::Object(assistant));
            }
        }
    }
    let mut out = Map::new();
    out.insert("model".into(), Value::String(model.to_string()));
    out.insert("messages".into(), Value::Array(messages));
    if !ir.tools.is_empty() {
        out.insert("tools".into(), Value::Array(chat_tools(&ir.tools)));
    }
    if let Some(format) = &ir.response_format {
        match format.kind {
            RequestFormatKind::Text => {}
            RequestFormatKind::JsonObject => {
                out.insert("format".into(), Value::String("json".into()));
            }
            RequestFormatKind::JsonSchema => {
                if let Some(schema) = &format.schema {
                    out.insert("format".into(), schema.clone());
                }
            }
        }
    }
    let mut options = Map::new();
    set_number(&mut options, "temperature", &ir.temperature);
    set_number(&mut options, "top_p", &ir.top_p);
    if let Some(top_k) = ir.top_k {
        options.insert("top_k".into(), Value::from(top_k));
    }
    if let Some(max) = ir.max_tokens {
        options.insert("num_predict".into(), Value::from(max));
    }
    if !ir.stop.is_empty() {
        options.insert("stop".into(), json!(ir.stop));
    }
    if let Some(seed) = ir.seed {
        options.insert("seed".into(), Value::from(seed));
    }
    set_number(&mut options, "presence_penalty", &ir.presence_penalty);
    set_number(&mut options, "frequency_penalty", &ir.frequency_penalty);
    if !options.is_empty() {
        out.insert("options".into(), Value::Object(options));
    }
    if let Some(reasoning) = &ir.reasoning {
        match reasoning {
            RequestReasoning::Disabled => {
                out.insert("think".into(), Value::Bool(false));
            }
            RequestReasoning::Budget(_) => {
                return Err(AdapterError::new(
                    "reasoning budget has no exact Ollama spelling",
                ))
            }
            RequestReasoning::Effort(effort) if effort == "none" => {
                out.insert("think".into(), Value::Bool(false));
            }
            RequestReasoning::Effort(effort) => {
                if !matches!(effort.as_str(), "low" | "medium" | "high") {
                    return Err(AdapterError::new(
                        "reasoning effort has no exact Ollama spelling",
                    ));
                }
                out.insert("think".into(), Value::String(effort.clone()));
            }
            RequestReasoning::Adaptive => {
                out.insert("think".into(), Value::Bool(true));
            }
        }
    }
    out.insert("stream".into(), Value::Bool(ir.stream));
    Ok(Value::Object(out))
}

// ---------------------------------------------------------------------------
// Encoding

fn encode_chat(ir: &RequestIr, model: &str) -> Result<Value, AdapterError> {
    let mut messages = Vec::new();
    if !ir.system.is_empty() {
        let mut system = Vec::new();
        for part in &ir.system {
            match part {
                RequestPart::Text(text) => system.push(RequestPart::Text(text.clone())),
                _ => return Err(AdapterError::new("system content cannot be represented")),
            }
        }
        messages.push(json!({
            "role": "system",
            "content": text_of(&system, "\n\n"),
        }));
    }

    for message in &ir.messages {
        match message.role {
            RequestRole::User => {
                let mut content = Vec::new();
                for part in &message.parts {
                    if let RequestPart::ToolResult(result) = part {
                        messages.push(chat_tool_message(result)?);
                    } else {
                        match part {
                            RequestPart::Text(text) => content.push(text.clone()),
                            _ => {
                                return Err(AdapterError::new("user content cannot be represented"))
                            }
                        }
                    }
                }
                if !content.is_empty() {
                    messages.push(json!({"role": "user", "content": content.concat()}));
                }
            }
            RequestRole::Assistant => {
                messages.push(chat_assistant_message(&message.parts)?);
            }
        }
    }

    let mut out = Map::new();
    out.insert("model".into(), Value::String(model.to_string()));
    out.insert("messages".into(), Value::Array(messages));
    if !ir.tools.is_empty() {
        out.insert("tools".into(), Value::Array(chat_tools(&ir.tools)));
    }
    if let Some(choice) = &ir.tool_choice {
        out.insert("tool_choice".into(), chat_tool_choice(choice));
    }
    if let Some(parallel) = ir.parallel_tool_calls {
        out.insert("parallel_tool_calls".into(), Value::Bool(parallel));
    }
    if let Some(max_tokens) = ir.max_tokens {
        out.insert("max_tokens".into(), Value::from(max_tokens));
    }
    set_number(&mut out, "temperature", &ir.temperature);
    set_number(&mut out, "top_p", &ir.top_p);
    if ir.top_k.is_some() {
        return Err(AdapterError::new("sampling cannot be represented"));
    }
    if !ir.stop.is_empty() {
        out.insert("stop".into(), json!(ir.stop));
    }
    if let Some(seed) = ir.seed {
        out.insert("seed".into(), Value::from(seed));
    }
    set_number(&mut out, "presence_penalty", &ir.presence_penalty);
    set_number(&mut out, "frequency_penalty", &ir.frequency_penalty);
    if let Some(format) = &ir.response_format {
        out.insert("response_format".into(), chat_format(format));
    }
    match &ir.reasoning {
        Some(RequestReasoning::Disabled) => {
            out.insert("reasoning_effort".into(), Value::String("none".into()));
        }
        Some(RequestReasoning::Effort(effort)) if effort == "none" => {
            out.insert("reasoning_effort".into(), Value::String("none".into()));
        }
        Some(RequestReasoning::Budget(_)) => {
            return Err(AdapterError::new(
                "reasoning budget has no exact Chat spelling",
            ))
        }
        Some(RequestReasoning::Effort(effort)) => {
            out.insert("reasoning_effort".into(), Value::String(effort.clone()));
        }
        Some(RequestReasoning::Adaptive) => {
            out.insert("thinking".into(), json!({"type": "enabled"}));
        }
        None => {}
    }
    if let Some(verbosity) = &ir.verbosity {
        out.insert("verbosity".into(), Value::String(verbosity.clone()));
    }
    if let Some(key) = &ir.prompt_cache_key {
        out.insert("prompt_cache_key".into(), Value::String(key.clone()));
    }
    if let Some(value) = &ir.safety_identifier {
        out.insert("safety_identifier".into(), Value::String(value.clone()));
    }
    if let Some(value) = &ir.user {
        out.insert("user".into(), Value::String(value.clone()));
    }
    if let Some(value) = &ir.metadata {
        out.insert("metadata".into(), value.clone());
    }
    if let Some(value) = &ir.service_tier {
        out.insert("service_tier".into(), Value::String(value.clone()));
    }
    if let Some(value) = ir.store {
        out.insert("store".into(), Value::Bool(value));
    }
    // `include`, a reasoning summary and Responses client metadata have no
    // Chat member; they stay hints for a Responses target and are dropped here.
    out.insert("stream".into(), Value::Bool(ir.stream));
    if ir.stream {
        out.insert("stream_options".into(), json!({"include_usage": true}));
    }
    Ok(Value::Object(out))
}

fn chat_assistant_message(parts: &[RequestPart]) -> Result<Value, AdapterError> {
    let mut text = Vec::new();
    let mut calls = Vec::new();
    for part in parts {
        match part {
            RequestPart::Text(value) => text.push(RequestPart::Text(value.clone())),
            RequestPart::Thinking(thinking) => {
                if !thinking.signature.is_empty() || !thinking.opaque.is_empty() {
                    return Err(AdapterError::new("thinking signatures cannot be converted"));
                }
                if !thinking.text.is_empty() {
                    return Err(AdapterError::new("thinking history cannot be represented"));
                }
            }
            RequestPart::ToolCall(call) => calls.push(chat_tool_call(call)),
            RequestPart::ToolResult(_) => {
                return Err(AdapterError::new("assistant content cannot be represented"))
            }
        }
    }
    let content = if !text.is_empty() || calls.is_empty() {
        Value::String(text_of(&text, ""))
    } else {
        Value::Null
    };
    let mut message = Map::new();
    message.insert("role".into(), Value::String("assistant".into()));
    message.insert("content".into(), content);
    if !calls.is_empty() {
        message.insert("tool_calls".into(), Value::Array(calls));
    }
    Ok(Value::Object(message))
}

fn chat_tool_message(result: &ToolResultPart) -> Result<Value, AdapterError> {
    if result.call_id.is_empty() {
        return Err(AdapterError::new("tool result has no call ID"));
    }
    if result
        .content
        .iter()
        .any(|part| !matches!(part, RequestPart::Text(_)))
    {
        return Err(AdapterError::new(
            "tool result content cannot be represented",
        ));
    }
    if result.is_error {
        return Err(AdapterError::new(
            "tool error flag has no exact Chat spelling",
        ));
    }
    Ok(json!({
        "role": "tool",
        "tool_call_id": result.call_id,
        "content": text_of(&result.content, "\n"),
    }))
}

fn chat_tool_call(call: &ToolCallPart) -> Value {
    json!({
        "id": call.id,
        "type": "function",
        "function": {
            "name": call.name,
            "arguments": chat_argument_text(call),
        },
    })
}

fn chat_argument_text(call: &ToolCallPart) -> String {
    if !call.args_text.is_empty() || call.args.is_none() {
        return call.args_text.clone();
    }
    call.args
        .as_ref()
        .map(|args| serde_json::to_string(args).unwrap_or_default())
        .unwrap_or_default()
}

fn chat_tools(tools: &[RequestTool]) -> Vec<Value> {
    tools
        .iter()
        .map(|tool| {
            let mut function = Map::new();
            function.insert("name".into(), Value::String(tool.name.clone()));
            if !tool.description.is_empty() {
                function.insert(
                    "description".into(),
                    Value::String(tool.description.clone()),
                );
            }
            function.insert("parameters".into(), tool.parameters.clone());
            if let Some(strict) = tool.strict {
                function.insert("strict".into(), Value::Bool(strict));
            }
            json!({"type": "function", "function": function})
        })
        .collect()
}

fn chat_tool_choice(choice: &RequestToolChoice) -> Value {
    match choice {
        RequestToolChoice::Auto => Value::String("auto".into()),
        RequestToolChoice::None => Value::String("none".into()),
        RequestToolChoice::Required => Value::String("required".into()),
        RequestToolChoice::Tool(name) => {
            json!({"type": "function", "function": {"name": name}})
        }
    }
}

fn chat_format(format: &RequestFormat) -> Value {
    let kind = match format.kind {
        RequestFormatKind::Text => "text",
        RequestFormatKind::JsonObject => "json_object",
        RequestFormatKind::JsonSchema => "json_schema",
    };
    let mut out = Map::new();
    out.insert("type".into(), Value::String(kind.into()));
    if format.kind == RequestFormatKind::JsonSchema {
        let mut spec = Map::new();
        spec.insert("name".into(), Value::String(schema_name(format)));
        if !format.description.is_empty() {
            spec.insert(
                "description".into(),
                Value::String(format.description.clone()),
            );
        }
        if let Some(schema) = &format.schema {
            spec.insert("schema".into(), schema.clone());
        }
        if let Some(strict) = format.strict {
            spec.insert("strict".into(), Value::Bool(strict));
        }
        out.insert("json_schema".into(), Value::Object(spec));
    }
    Value::Object(out)
}

fn encode_responses(ir: &RequestIr, model: &str) -> Result<Value, AdapterError> {
    let mut input = Vec::new();
    for message in &ir.messages {
        match message.role {
            RequestRole::User => responses_user_items(&mut input, &message.parts)?,
            RequestRole::Assistant => responses_assistant_items(&mut input, &message.parts)?,
        }
    }

    let mut out = Map::new();
    out.insert("model".into(), Value::String(model.to_string()));
    if !ir.system.is_empty() {
        if ir
            .system
            .iter()
            .any(|part| !matches!(part, RequestPart::Text(_)))
        {
            return Err(AdapterError::new("system content cannot be represented"));
        }
        out.insert(
            "instructions".into(),
            Value::String(text_of(&ir.system, "\n\n")),
        );
    }
    out.insert("input".into(), Value::Array(input));
    if !ir.tools.is_empty() {
        out.insert("tools".into(), Value::Array(responses_tools(&ir.tools)));
    }
    if let Some(choice) = &ir.tool_choice {
        out.insert("tool_choice".into(), responses_tool_choice(choice));
    }
    if let Some(parallel) = ir.parallel_tool_calls {
        out.insert("parallel_tool_calls".into(), Value::Bool(parallel));
    }
    if let Some(max_tokens) = ir.max_tokens {
        out.insert("max_output_tokens".into(), Value::from(max_tokens));
    }
    set_number(&mut out, "temperature", &ir.temperature);
    set_number(&mut out, "top_p", &ir.top_p);
    if !ir.stop.is_empty() {
        return Err(AdapterError::new("stop sequences cannot be represented"));
    }
    if ir.top_k.is_some()
        || ir.seed.is_some()
        || ir.presence_penalty.is_some()
        || ir.frequency_penalty.is_some()
    {
        return Err(AdapterError::new("sampling cannot be represented"));
    }
    if ir.reasoning.is_some() || ir.reasoning_summary.is_some() {
        let mut reasoning = Map::new();
        match &ir.reasoning {
            Some(RequestReasoning::Disabled) => {
                reasoning.insert("effort".into(), Value::String("none".into()));
            }
            Some(RequestReasoning::Effort(effort)) if effort == "none" => {
                reasoning.insert("effort".into(), Value::String("none".into()));
            }
            Some(RequestReasoning::Budget(_)) => {
                return Err(AdapterError::new(
                    "reasoning budget has no exact Responses spelling",
                ))
            }
            Some(RequestReasoning::Effort(effort)) => {
                if !matches!(
                    effort.as_str(),
                    "minimal" | "low" | "medium" | "high" | "xhigh"
                ) {
                    return Err(AdapterError::new(
                        "reasoning effort has no exact Responses spelling",
                    ));
                }
                reasoning.insert("effort".into(), Value::String(effort.clone()));
            }
            Some(RequestReasoning::Adaptive) => {
                return Err(AdapterError::new(
                    "Responses cannot express thinking without a level",
                ))
            }
            None => {}
        }
        if let Some(summary) = &ir.reasoning_summary {
            reasoning.insert("summary".into(), Value::String(summary.clone()));
        }
        out.insert("reasoning".into(), Value::Object(reasoning));
    }
    let mut text = Map::new();
    if let Some(format) = &ir.response_format {
        text.insert("format".into(), responses_format(format));
    }
    if let Some(verbosity) = &ir.verbosity {
        text.insert("verbosity".into(), Value::String(verbosity.clone()));
    }
    if !text.is_empty() {
        out.insert("text".into(), Value::Object(text));
    }
    if let Some(key) = &ir.prompt_cache_key {
        out.insert("prompt_cache_key".into(), Value::String(key.clone()));
    }
    if let Some(value) = &ir.safety_identifier {
        out.insert("safety_identifier".into(), Value::String(value.clone()));
    }
    if let Some(value) = &ir.user {
        out.insert("user".into(), Value::String(value.clone()));
    }
    if let Some(value) = &ir.metadata {
        out.insert("metadata".into(), value.clone());
    }
    if let Some(value) = &ir.client_metadata {
        out.insert("client_metadata".into(), value.clone());
    }
    if let Some(value) = &ir.service_tier {
        out.insert("service_tier".into(), Value::String(value.clone()));
    }
    if ir.include_encrypted {
        out.insert("include".into(), json!(["reasoning.encrypted_content"]));
    }
    out.insert("stream".into(), Value::Bool(ir.stream));
    out.insert("store".into(), Value::Bool(ir.store.unwrap_or(false)));
    Ok(Value::Object(out))
}

fn responses_user_items(input: &mut Vec<Value>, parts: &[RequestPart]) -> Result<(), AdapterError> {
    let mut content = Vec::new();
    for part in parts {
        match part {
            RequestPart::Text(text) => {
                content.push(json!({"type": "input_text", "text": text}));
            }
            RequestPart::ToolResult(result) => {
                if result
                    .content
                    .iter()
                    .any(|part| !matches!(part, RequestPart::Text(_)))
                {
                    return Err(AdapterError::new(
                        "tool result content cannot be represented",
                    ));
                }
                if !content.is_empty() {
                    input.push(json!({
                        "type": "message",
                        "role": "user",
                        "content": std::mem::take(&mut content),
                    }));
                }
                input.push(json!({
                    "type": "function_call_output",
                    "call_id": result.call_id,
                    "output": text_of(&result.content, "\n"),
                }));
            }
            _ => return Err(AdapterError::new("user content cannot be represented")),
        }
    }
    if !content.is_empty() {
        input.push(json!({"type": "message", "role": "user", "content": content}));
    }
    Ok(())
}

fn responses_assistant_items(
    input: &mut Vec<Value>,
    parts: &[RequestPart],
) -> Result<(), AdapterError> {
    let mut content = Vec::new();
    for part in parts {
        match part {
            RequestPart::Text(text) => {
                content.push(json!({"type": "output_text", "text": text}));
            }
            RequestPart::Thinking(thinking) => {
                if thinking.origin == Some(Protocol::OpenAiResponses) && !thinking.opaque.is_empty()
                {
                    if !thinking.signature.is_empty() {
                        return Err(AdapterError::new("signed thinking cannot be converted"));
                    }
                    if !content.is_empty() {
                        input.push(json!({
                            "type": "message",
                            "role": "assistant",
                            "content": std::mem::take(&mut content),
                        }));
                    }
                    let mut summary = Vec::new();
                    if !thinking.text.is_empty() {
                        summary.push(json!({"type": "summary_text", "text": thinking.text}));
                    }
                    let mut item = Map::new();
                    item.insert("type".into(), Value::String("reasoning".into()));
                    if !thinking.id.is_empty() {
                        item.insert("id".into(), Value::String(thinking.id.clone()));
                    }
                    item.insert("summary".into(), Value::Array(summary));
                    item.insert(
                        "encrypted_content".into(),
                        Value::String(thinking.opaque.clone()),
                    );
                    input.push(Value::Object(item));
                    continue;
                }
                if !thinking.signature.is_empty() || !thinking.opaque.is_empty() {
                    return Err(AdapterError::new("signed thinking cannot be converted"));
                }
                if !thinking.text.is_empty() {
                    return Err(AdapterError::new("thinking history cannot be represented"));
                }
            }
            RequestPart::ToolCall(call) => {
                if !content.is_empty() {
                    input.push(json!({
                        "type": "message",
                        "role": "assistant",
                        "content": std::mem::take(&mut content),
                    }));
                }
                input.push(json!({
                    "type": "function_call",
                    "call_id": call.id,
                    "name": call.name,
                    "arguments": responses_argument_text(call),
                }));
            }
            RequestPart::ToolResult(_) => {
                return Err(AdapterError::new("assistant content cannot be represented"))
            }
        }
    }
    if !content.is_empty() {
        input.push(json!({
            "type": "message",
            "role": "assistant",
            "content": content,
        }));
    }
    Ok(())
}

fn responses_argument_text(call: &ToolCallPart) -> String {
    if !call.args_text.is_empty() || call.args.is_none() {
        return call.args_text.clone();
    }
    call.args
        .as_ref()
        .map(|args| serde_json::to_string(args).unwrap_or_default())
        .unwrap_or_default()
}

fn responses_tools(tools: &[RequestTool]) -> Vec<Value> {
    tools
        .iter()
        .map(|tool| {
            let mut out = Map::new();
            out.insert("type".into(), Value::String("function".into()));
            out.insert("name".into(), Value::String(tool.name.clone()));
            if !tool.description.is_empty() {
                out.insert(
                    "description".into(),
                    Value::String(tool.description.clone()),
                );
            }
            out.insert("parameters".into(), tool.parameters.clone());
            if let Some(strict) = tool.strict {
                out.insert("strict".into(), Value::Bool(strict));
            }
            Value::Object(out)
        })
        .collect()
}

fn responses_tool_choice(choice: &RequestToolChoice) -> Value {
    match choice {
        RequestToolChoice::Auto => Value::String("auto".into()),
        RequestToolChoice::None => Value::String("none".into()),
        RequestToolChoice::Required => Value::String("required".into()),
        RequestToolChoice::Tool(name) => {
            json!({"type": "function", "name": name})
        }
    }
}

fn responses_format(format: &RequestFormat) -> Value {
    let kind = match format.kind {
        RequestFormatKind::Text => "text",
        RequestFormatKind::JsonObject => "json_object",
        RequestFormatKind::JsonSchema => "json_schema",
    };
    let mut out = Map::new();
    out.insert("type".into(), Value::String(kind.into()));
    if format.kind == RequestFormatKind::JsonSchema {
        out.insert("name".into(), Value::String(schema_name(format)));
        if !format.description.is_empty() {
            out.insert(
                "description".into(),
                Value::String(format.description.clone()),
            );
        }
        if let Some(schema) = &format.schema {
            out.insert("schema".into(), schema.clone());
        }
        if let Some(strict) = format.strict {
            out.insert("strict".into(), Value::Bool(strict));
        }
    }
    Value::Object(out)
}

fn encode_messages(
    ir: &RequestIr,
    model: &str,
    overrides: &BodyOverrides,
) -> Result<Value, AdapterError> {
    let max_tokens = resolve_messages_max_tokens(ir.max_tokens, overrides)?;
    if max_tokens <= 0 {
        return Err(AdapterError::new(
            "Anthropic Messages requires a positive output token limit",
        ));
    }

    let mut out = Map::new();
    out.insert("model".into(), Value::String(model.to_string()));
    out.insert("max_tokens".into(), Value::from(max_tokens));
    if !ir.system.is_empty() {
        if ir
            .system
            .iter()
            .any(|part| !matches!(part, RequestPart::Text(_)))
        {
            return Err(AdapterError::new("system content cannot be represented"));
        }
        out.insert("system".into(), Value::String(text_of(&ir.system, "\n\n")));
    }

    let mut messages = Vec::new();
    for message in merge_turns(&ir.messages) {
        let blocks = messages_blocks(&message)?;
        if !blocks.is_empty() {
            messages.push(json!({
                "role": match message.role {
                    RequestRole::User => "user",
                    RequestRole::Assistant => "assistant",
                },
                "content": blocks,
            }));
        }
    }
    out.insert("messages".into(), Value::Array(messages));

    if !ir.tools.is_empty() {
        let mut tools = Vec::new();
        for tool in &ir.tools {
            let mut item = Map::new();
            item.insert("name".into(), Value::String(tool.name.clone()));
            if !tool.description.is_empty() {
                item.insert(
                    "description".into(),
                    Value::String(tool.description.clone()),
                );
            }
            item.insert("input_schema".into(), tool.parameters.clone());
            if let Some(strict) = tool.strict {
                if strict {
                    return Err(AdapterError::new(
                        "tool strict has no exact Messages spelling",
                    ));
                }
            }
            tools.push(Value::Object(item));
        }
        out.insert("tools".into(), Value::Array(tools));
    }
    if let Some(choice) = messages_tool_choice(ir) {
        out.insert("tool_choice".into(), choice);
    }

    let mut thinking_on = false;
    match &ir.reasoning {
        Some(RequestReasoning::Disabled) => {
            out.insert("thinking".into(), json!({"type": "disabled"}));
        }
        Some(RequestReasoning::Effort(effort)) if effort == "none" => {
            out.insert("thinking".into(), json!({"type": "disabled"}));
        }
        Some(RequestReasoning::Budget(budget)) => {
            if *budget < 1024 {
                return Err(AdapterError::new(
                    "thinking budget is below the target minimum",
                ));
            }
            out.insert(
                "thinking".into(),
                json!({"type": "enabled", "budget_tokens": budget}),
            );
            thinking_on = true;
        }
        Some(RequestReasoning::Effort(effort)) => {
            if !matches!(effort.as_str(), "low" | "medium" | "high" | "xhigh" | "max") {
                return Err(AdapterError::new(
                    "reasoning effort has no exact Messages spelling",
                ));
            }
            out.insert("thinking".into(), json!({"type": "adaptive"}));
            out.insert("output_config".into(), json!({"effort": effort}));
            thinking_on = true;
        }
        Some(RequestReasoning::Adaptive) => {
            out.insert("thinking".into(), json!({"type": "adaptive"}));
            thinking_on = true;
        }
        None => {}
    }

    if thinking_on && (ir.temperature.is_some() || ir.top_p.is_some() || ir.top_k.is_some()) {
        return Err(AdapterError::new("sampling cannot be represented"));
    }
    set_number(&mut out, "temperature", &ir.temperature);
    set_number(&mut out, "top_p", &ir.top_p);
    if let Some(top_k) = ir.top_k {
        out.insert("top_k".into(), Value::from(top_k));
    }
    if !ir.stop.is_empty() {
        out.insert("stop_sequences".into(), json!(ir.stop));
    }
    if ir.seed.is_some() || ir.presence_penalty.is_some() || ir.frequency_penalty.is_some() {
        return Err(AdapterError::new("sampling cannot be represented"));
    }
    if let Some(format) = &ir.response_format {
        if format.kind != RequestFormatKind::Text {
            return Err(AdapterError::new("response format cannot be represented"));
        }
    }
    out.insert("stream".into(), Value::Bool(ir.stream));
    Ok(Value::Object(out))
}

fn resolve_messages_max_tokens(
    source: Option<i64>,
    overrides: &BodyOverrides,
) -> Result<i64, AdapterError> {
    if let Some(raw) = overrides.get("max_tokens") {
        return parse_optional_i64(raw).map(|value| value.unwrap_or(0));
    }
    if let Some(value) = source {
        return Ok(value);
    }
    if let Some(raw) = overrides.get_default("max_tokens") {
        return parse_optional_i64(raw).map(|value| value.unwrap_or(0));
    }
    Err(AdapterError::new(
        "Anthropic Messages requires an output token limit",
    ))
}

fn messages_tool_choice(ir: &RequestIr) -> Option<Value> {
    let mut choice = match &ir.tool_choice {
        Some(RequestToolChoice::Auto) => Some(json!({"type": "auto"})),
        Some(RequestToolChoice::None) => Some(json!({"type": "none"})),
        Some(RequestToolChoice::Required) => Some(json!({"type": "any"})),
        Some(RequestToolChoice::Tool(name)) => Some(json!({"type": "tool", "name": name})),
        None => None,
    };
    if ir.parallel_tool_calls == Some(false) && !ir.tools.is_empty() {
        let choice = choice.get_or_insert_with(|| json!({"type": "auto"}));
        if let Some(object) = choice.as_object_mut() {
            object.insert("disable_parallel_tool_use".into(), Value::Bool(true));
        }
    }
    choice
}

fn messages_blocks(message: &RequestMessage) -> Result<Vec<Value>, AdapterError> {
    let mut results = Vec::new();
    let mut blocks = Vec::new();
    for part in &message.parts {
        match part {
            RequestPart::Text(text) => {
                if !text.is_empty() {
                    blocks.push(json!({"type": "text", "text": text}));
                }
            }
            RequestPart::ToolResult(result) => {
                if result.call_id.is_empty() {
                    return Err(AdapterError::new("tool result has no call ID"));
                }
                if result
                    .content
                    .iter()
                    .any(|part| !matches!(part, RequestPart::Text(_)))
                {
                    return Err(AdapterError::new(
                        "tool result content cannot be represented",
                    ));
                }
                let mut block = Map::new();
                block.insert("type".into(), Value::String("tool_result".into()));
                block.insert(
                    "tool_use_id".into(),
                    Value::String(anthropic_tool_id(&result.call_id)),
                );
                block.insert(
                    "content".into(),
                    Value::String(text_of(&result.content, "\n")),
                );
                if result.is_error {
                    block.insert("is_error".into(), Value::Bool(true));
                }
                results.push(Value::Object(block));
            }
            RequestPart::ToolCall(call) => {
                let args = object_args(call)?;
                blocks.push(json!({
                    "type": "tool_use",
                    "id": anthropic_tool_id(&call.id),
                    "name": call.name,
                    "input": args,
                }));
            }
            RequestPart::Thinking(thinking) => {
                if thinking.origin == Some(Protocol::AnthropicMessages)
                    && !thinking.opaque.is_empty()
                {
                    blocks.push(json!({
                        "type": "redacted_thinking",
                        "data": thinking.opaque,
                    }));
                } else if thinking.origin == Some(Protocol::AnthropicMessages) {
                    blocks.push(json!({
                        "type": "thinking",
                        "thinking": thinking.text,
                        "signature": thinking.signature,
                    }));
                } else if !thinking.signature.is_empty() || !thinking.opaque.is_empty() {
                    return Err(AdapterError::new("thinking signatures cannot be converted"));
                } else if !thinking.text.is_empty() {
                    return Err(AdapterError::new("thinking history cannot be represented"));
                }
            }
        }
    }
    results.extend(blocks);
    Ok(results)
}

fn object_args(call: &ToolCallPart) -> Result<Value, AdapterError> {
    if let Some(args) = &call.args {
        if args.is_object() {
            return Ok(args.clone());
        }
        return Err(AdapterError::new(
            "tool call arguments must be one JSON object",
        ));
    }
    if call.args_text.trim().is_empty() {
        return Ok(json!({}));
    }
    match strict_json_value(&call.args_text) {
        Ok(value @ Value::Object(_)) => Ok(value),
        Err(StrictJsonError::DuplicateKey) => Err(AdapterError::new(
            "tool call arguments repeat an object key",
        )),
        _ => Err(AdapterError::new(
            "tool call arguments must be one JSON object",
        )),
    }
}

fn anthropic_tool_id(id: &str) -> String {
    let valid = !id.is_empty()
        && id
            .bytes()
            .all(|byte| byte == b'_' || byte == b'-' || byte.is_ascii_alphanumeric());
    if valid {
        return id.to_string();
    }
    let mut out = String::with_capacity(id.len());
    for byte in id.bytes() {
        out.push(
            if byte == b'_' || byte == b'-' || byte.is_ascii_alphanumeric() {
                char::from(byte)
            } else {
                '_'
            },
        );
    }
    if out.is_empty() {
        "toolu_empty".into()
    } else {
        out
    }
}

// ---------------------------------------------------------------------------
// Shared request mechanics and JSON helpers

fn assign_tool_call_ids(messages: &mut [RequestMessage]) -> Result<(), AdapterError> {
    let mut next_id = 0usize;
    let mut names = std::collections::BTreeMap::<String, String>::new();
    let mut open = Vec::<String>::new();
    for message in messages {
        for part in &mut message.parts {
            match part {
                RequestPart::ToolCall(call) => {
                    if call.id.is_empty() {
                        call.id = format!("call_{next_id}");
                    }
                    if names.insert(call.id.clone(), call.name.clone()).is_some() {
                        return Err(AdapterError::new("tool call ID is duplicated"));
                    }
                    next_id += 1;
                    open.push(call.id.clone());
                }
                RequestPart::ToolResult(result) => {
                    if result.call_id.is_empty() {
                        if result.name.is_empty() {
                            return Err(AdapterError::new(
                                "tool result matches no earlier tool call",
                            ));
                        }
                        let found = open
                            .iter()
                            .position(|id| names.get(id).is_some_and(|name| name == &result.name))
                            .ok_or_else(|| {
                                AdapterError::new("tool result matches no earlier tool call")
                            })?;
                        result.call_id = open.remove(found);
                        continue;
                    }
                    let found = open
                        .iter()
                        .position(|id| id == &result.call_id)
                        .ok_or_else(|| {
                            AdapterError::new("tool result matches no earlier tool call")
                        })?;
                    let call_name = names.get(&result.call_id).cloned().ok_or_else(|| {
                        AdapterError::new("tool result matches no earlier tool call")
                    })?;
                    if result.name.is_empty() {
                        result.name = call_name;
                    } else if result.name != call_name {
                        return Err(AdapterError::new(
                            "tool result conflicts with its tool call",
                        ));
                    }
                    open.remove(found);
                }
                _ => {}
            }
        }
    }
    Ok(())
}

fn append_assistant_part(ir: &mut RequestIr, part: RequestPart) {
    if let Some(last) = ir.messages.last_mut() {
        if last.role == RequestRole::Assistant {
            last.parts.push(part);
            return;
        }
    }
    ir.messages.push(RequestMessage {
        role: RequestRole::Assistant,
        parts: vec![part],
    });
}

fn append_assistant_parts(ir: &mut RequestIr, parts: Vec<RequestPart>) {
    if let Some(last) = ir.messages.last_mut() {
        if last.role == RequestRole::Assistant {
            last.parts.extend(parts);
            return;
        }
    }
    ir.messages.push(RequestMessage {
        role: RequestRole::Assistant,
        parts,
    });
}

fn append_tool_result(ir: &mut RequestIr, part: RequestPart) {
    if let Some(last) = ir.messages.last_mut() {
        if ends_with_tool_result(last) {
            last.parts.push(part);
            return;
        }
    }
    ir.messages.push(RequestMessage {
        role: RequestRole::User,
        parts: vec![part],
    });
}

fn ends_with_tool_result(message: &RequestMessage) -> bool {
    message.role == RequestRole::User
        && matches!(message.parts.last(), Some(RequestPart::ToolResult(_)))
}

fn merge_turns(messages: &[RequestMessage]) -> Vec<RequestMessage> {
    let mut out: Vec<RequestMessage> = Vec::new();
    for message in messages {
        if let Some(last) = out.last_mut() {
            if last.role == message.role {
                last.parts.extend(message.parts.clone());
                continue;
            }
        }
        out.push(message.clone());
    }
    out
}

fn text_of(parts: &[RequestPart], separator: &str) -> String {
    let mut out = String::new();
    let mut first = true;
    for part in parts {
        let RequestPart::Text(text) = part else {
            continue;
        };
        if !first {
            out.push_str(separator);
        }
        out.push_str(text);
        first = false;
    }
    out
}

fn openapi_schema(raw: &Value) -> Result<Value, AdapterError> {
    if !raw.is_object() {
        return Err(AdapterError::new("tool parameters must be an object"));
    }
    let mut value = raw.clone();
    lowercase_schema_types(&mut value);
    Ok(value)
}

fn lowercase_schema_types(value: &mut Value) {
    match value {
        Value::Object(members) => {
            if let Some(Value::String(kind)) = members.get_mut("type") {
                *kind = kind.to_ascii_lowercase();
            }
            for member in members.values_mut() {
                lowercase_schema_types(member);
            }
        }
        Value::Array(items) => {
            for item in items {
                lowercase_schema_types(item);
            }
        }
        _ => {}
    }
}

fn optional_member_number(
    object: &Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<Option<Number>, AdapterError> {
    member(object, key)
        .map(|value| as_number(value, what))
        .transpose()
}

fn empty_schema() -> Value {
    json!({"type": "object", "properties": {}})
}

fn schema_name(format: &RequestFormat) -> String {
    if format.name.is_empty() {
        "response".into()
    } else {
        format.name.clone()
    }
}

fn normalize_effort(effort: &str) -> Result<String, AdapterError> {
    let effort = effort.to_lowercase();
    if !matches!(
        effort.as_str(),
        "none" | "minimal" | "low" | "medium" | "high" | "xhigh"
    ) {
        return Err(AdapterError::new("reasoning effort is not recognized"));
    }
    Ok(effort)
}

fn set_number(out: &mut Map<String, Value>, key: &str, value: &Option<Number>) {
    if let Some(number) = value {
        out.insert(key.to_string(), Value::Number(number.clone()));
    }
}

fn json_field(snapshot: &RequestSnapshot<'_>, name: &str) -> Result<Option<Value>, AdapterError> {
    let Some(raw) = snapshot.raw_value(name) else {
        return Ok(None);
    };
    if raw.get().trim() == "null" {
        return Ok(None);
    }
    parse_json_value(raw.get(), name).map(Some)
}

fn json_from_raw(raw: &serde_json::value::RawValue, name: &str) -> Result<Value, AdapterError> {
    parse_json_value(raw.get(), name)
}

fn parse_json_value(raw: &str, name: &str) -> Result<Value, AdapterError> {
    strict_json_value(raw).map_err(|error| match error {
        StrictJsonError::DuplicateKey => AdapterError::new(format!("{name} repeats an object key")),
        StrictJsonError::Invalid => AdapterError::new(format!("{name} is not valid JSON")),
    })
}

fn raw_is_null(raw: &serde_json::value::RawValue) -> bool {
    raw.get().trim() == "null"
}

fn optional_text(
    snapshot: &RequestSnapshot<'_>,
    name: &str,
) -> Result<Option<String>, AdapterError> {
    json_field(snapshot, name)?
        .map(|value| as_str(&value, name).map(str::to_owned))
        .transpose()
}

fn optional_object(
    snapshot: &RequestSnapshot<'_>,
    name: &str,
) -> Result<Option<Value>, AdapterError> {
    match json_field(snapshot, name)? {
        Some(value) if value.is_object() => Ok(Some(value)),
        Some(_) => Err(AdapterError::new(format!("{name} must be an object"))),
        None => Ok(None),
    }
}

fn optional_i64(snapshot: &RequestSnapshot<'_>, name: &str) -> Result<Option<i64>, AdapterError> {
    json_field(snapshot, name)?
        .map(|value| as_i64(&value, name))
        .transpose()
}

fn optional_number(
    snapshot: &RequestSnapshot<'_>,
    name: &str,
) -> Result<Option<Number>, AdapterError> {
    json_field(snapshot, name)?
        .map(|value| as_number(&value, name))
        .transpose()
}

fn present_bool(snapshot: &RequestSnapshot<'_>, name: &str) -> Result<Option<bool>, AdapterError> {
    let Some(raw) = snapshot.raw_value(name) else {
        return Ok(None);
    };
    if raw_is_null(raw) {
        return Err(AdapterError::new(format!("{name} cannot be null")));
    }
    let value = json_from_raw(raw, name)?;
    Ok(Some(as_bool(&value, name)?))
}

fn parse_optional_i64(raw: &str) -> Result<Option<i64>, AdapterError> {
    let value: Value = serde_json::from_str(raw)
        .map_err(|_| AdapterError::new("body override is not valid JSON"))?;
    if value.is_null() {
        return Ok(None);
    }
    as_i64(&value, "body override").map(Some)
}

fn as_object<'a>(value: &'a Value, what: &str) -> Result<&'a Map<String, Value>, AdapterError> {
    value
        .as_object()
        .ok_or_else(|| AdapterError::new(format!("{what} must be an object")))
}

fn as_array<'a>(value: &'a Value, what: &str) -> Result<&'a Vec<Value>, AdapterError> {
    value
        .as_array()
        .ok_or_else(|| AdapterError::new(format!("{what} must be an array")))
}

fn as_str<'a>(value: &'a Value, what: &str) -> Result<&'a str, AdapterError> {
    value
        .as_str()
        .ok_or_else(|| AdapterError::new(format!("{what} must be a string")))
}

fn as_bool(value: &Value, what: &str) -> Result<bool, AdapterError> {
    value
        .as_bool()
        .ok_or_else(|| AdapterError::new(format!("{what} must be a boolean")))
}

fn as_i64(value: &Value, what: &str) -> Result<i64, AdapterError> {
    value
        .as_i64()
        .ok_or_else(|| AdapterError::new(format!("{what} must be an integer")))
}

fn as_number(value: &Value, what: &str) -> Result<Number, AdapterError> {
    value
        .as_number()
        .cloned()
        .ok_or_else(|| AdapterError::new(format!("{what} must be a number")))
}

fn member<'a>(object: &'a Map<String, Value>, key: &str) -> Option<&'a Value> {
    object.get(key).filter(|value| !value.is_null())
}

fn required_str(
    object: &Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<String, AdapterError> {
    let value =
        member(object, key).ok_or_else(|| AdapterError::new(format!("{what} is required")))?;
    Ok(as_str(value, what)?.to_string())
}

fn optional_str(
    object: &Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<String, AdapterError> {
    match member(object, key) {
        Some(value) if value.is_string() => Ok(as_str(value, what)?.to_string()),
        Some(_) => Err(AdapterError::new(format!("{what} must be a string"))),
        None => Ok(String::new()),
    }
}

fn optional_bool(
    object: &Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<Option<bool>, AdapterError> {
    member(object, key)
        .map(|value| as_bool(value, what))
        .transpose()
}

fn optional_member_i64(
    object: &Map<String, Value>,
    key: &str,
    what: &str,
) -> Result<Option<i64>, AdapterError> {
    member(object, key)
        .map(|value| as_i64(value, what))
        .transpose()
}

fn ensure_only(
    object: &Map<String, Value>,
    allowed: &[&str],
    what: &str,
) -> Result<(), AdapterError> {
    for key in object.keys() {
        if !allowed.contains(&key.as_str()) {
            return Err(AdapterError::new(format!(
                "{what} contains an unsupported field"
            )));
        }
    }
    Ok(())
}

// ---------------------------------------------------------------------------
// Final assembly and declarative overrides

const DEFAULT_FIELDS: &[&str] = &[
    "model",
    "stream",
    "stream_options",
    "store",
    "instructions",
    "system",
    "input",
    "messages",
    "tools",
    "tool_choice",
    "parallel_tool_calls",
    "max_tokens",
    "max_completion_tokens",
    "max_output_tokens",
    "temperature",
    "top_p",
    "top_k",
    "stop",
    "stop_sequences",
    "seed",
    "presence_penalty",
    "frequency_penalty",
    "response_format",
    "reasoning_effort",
    "reasoning",
    "thinking",
    "output_config",
    "text",
    "contents",
    "systemInstruction",
    "toolConfig",
    "generationConfig",
    "safetySettings",
    "options",
    "format",
    "think",
];

fn finalize_body(
    mut value: Value,
    to: Protocol,
    stream: bool,
    model: &str,
    overrides: &BodyOverrides,
) -> Result<Value, AdapterError> {
    {
        let map = value
            .as_object_mut()
            .ok_or_else(|| AdapterError::new("encoded request must be a JSON object"))?;
        for (key, raw) in overrides.iter() {
            let value: Value = serde_json::from_str(raw)
                .map_err(|_| AdapterError::new("body override is not valid JSON"))?;
            map.insert(key.to_string(), value);
        }
        for key in DEFAULT_FIELDS {
            if map.contains_key(*key) {
                continue;
            }
            let Some(raw) = overrides.get_default(key) else {
                continue;
            };
            let value: Value = serde_json::from_str(raw)
                .map_err(|_| AdapterError::new("body default is not valid JSON"))?;
            map.insert((*key).to_string(), value);
        }
        if to == Protocol::Gemini {
            // Gemini carries the model and streaming mode in the path; a body
            // copy would be a second, conflicting source of truth.
            map.remove("model");
            map.remove("stream");
        } else {
            map.insert("model".into(), Value::String(model.to_string()));
            map.insert("stream".into(), Value::Bool(stream));
        }
        match to {
            Protocol::OpenAiChat => {
                if stream {
                    match map.get_mut("stream_options") {
                        Some(Value::Object(options)) => {
                            options.insert("include_usage".into(), Value::Bool(true));
                        }
                        Some(_) => {
                            return Err(AdapterError::new(
                                "stream_options must be an object for Chat",
                            ))
                        }
                        None => {
                            map.insert("stream_options".into(), json!({"include_usage": true}));
                        }
                    }
                } else {
                    map.remove("stream_options");
                }
            }
            Protocol::OpenAiResponses => {
                // `store` is a real Responses control: an explicit client or
                // override value is preserved, and the encoder already wrote
                // the stateless false default when it was omitted.
                if !map.contains_key("store") {
                    map.insert("store".into(), Value::Bool(false));
                }
            }
            Protocol::AnthropicMessages => {
                let max_tokens = map
                    .get("max_tokens")
                    .and_then(Value::as_i64)
                    .ok_or_else(|| AdapterError::new("max_tokens must be an integer"))?;
                if max_tokens <= 0 {
                    return Err(AdapterError::new(
                        "Anthropic Messages requires a positive output token limit",
                    ));
                }
            }
            Protocol::Gemini | Protocol::Ollama => {}
        }
    }
    Ok(value)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn protocol(name: &str) -> Protocol {
        match name {
            "openai-chat" => Protocol::OpenAiChat,
            "openai-responses" => Protocol::OpenAiResponses,
            "anthropic-messages" => Protocol::AnthropicMessages,
            _ => panic!("unknown protocol {name}"),
        }
    }

    fn parse_snapshot(body: &Value, source: Protocol, _stream: bool) -> RequestSnapshot<'static> {
        // The fixtures are leaked in this test module so the snapshot can use
        // the borrowed RawValue form exactly as the production caller does.
        let bytes: &'static [u8] = Box::leak(
            serde_json::to_vec(body)
                .expect("fixture body is serializable")
                .into_boxed_slice(),
        );
        let (snapshot, _, _) =
            RequestSnapshot::parse(bytes, source).expect("fixture body must parse");
        assert!(snapshot.model().is_some(), "fixture model");
        snapshot
    }

    fn decode_fixture(raw: &str) -> (Value, RequestIr, Protocol, bool) {
        let fixture: Value = serde_json::from_str(raw).expect("fixture JSON");
        let source = protocol(fixture["inbound"].as_str().expect("inbound"));
        let target = protocol(fixture["target"].as_str().expect("target"));
        let stream = fixture["stream"].as_bool().expect("stream");
        let snapshot = parse_snapshot(&fixture["client_body"], source, stream);
        let ir = decode_request(source, &snapshot, stream).expect("fixture request decodes");
        (fixture, ir, target, stream)
    }

    fn convert(body: Value, source: Protocol, target: Protocol, stream: bool) -> Value {
        let snapshot = parse_snapshot(&body, source, stream);
        let ir = decode_request(source, &snapshot, stream).expect("source decodes");
        let encoded = encode_request(target, &ir, "wire-large", &BodyOverrides::default())
            .expect("target encodes");
        serde_json::from_slice(&encoded).expect("target body is JSON")
    }

    fn decode_raw(body: &str, source: Protocol, stream: bool) -> Result<RequestIr, AdapterError> {
        let bytes: &'static [u8] = Box::leak(body.as_bytes().to_vec().into_boxed_slice());
        let (snapshot, _, _) = RequestSnapshot::parse(bytes, source).map_err(AdapterError::new)?;
        decode_request(source, &snapshot, stream)
    }

    fn decode_value(
        body: Value,
        source: Protocol,
        stream: bool,
    ) -> Result<RequestIr, AdapterError> {
        let snapshot = parse_snapshot(&body, source, stream);
        decode_request(source, &snapshot, stream)
    }

    #[test]
    fn supported_cross_request_corpus_matches_pinned_fixtures() {
        let corpus = [
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-anthropic-messages-text.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-anthropic-messages-text-stream.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-anthropic-messages-tools.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-anthropic-messages-tool-history.json"),
            include_str!("../../../testdata/conformance/request/request-cross-anthropic-messages-to-openai-chat-text.json"),
            include_str!("../../../testdata/conformance/request/request-cross-anthropic-messages-to-openai-chat-text-stream.json"),
            include_str!("../../../testdata/conformance/request/request-cross-anthropic-messages-to-openai-chat-tools.json"),
            include_str!("../../../testdata/conformance/request/request-cross-anthropic-messages-to-openai-chat-tool-history.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-openai-responses-text.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-openai-responses-text-stream.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-openai-responses-tools.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-openai-responses-tool-history.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-openai-chat-text.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-openai-chat-text-stream.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-openai-chat-tools.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-openai-chat-tool-history.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-chat-to-openai-responses-hints.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-anthropic-messages-hints.json"),
            include_str!("../../../testdata/conformance/request/request-cross-openai-responses-to-openai-chat-hints.json"),
            include_str!("../../../testdata/conformance/request/request-same-openai-chat-hints.json"),
        ];
        for raw in corpus {
            let (fixture, ir, target, _) = decode_fixture(raw);
            let encoded = encode_request(target, &ir, "wire-large", &BodyOverrides::default())
                .unwrap_or_else(|error| panic!("{}: {error}", fixture["id"]));
            let actual: Value = serde_json::from_slice(&encoded).expect("encoded JSON");
            assert_eq!(actual, fixture["expect"]["body"], "{}", fixture["id"]);
        }
    }

    #[test]
    fn messages_to_responses_text_stream_preserves_limits_and_stream() {
        let body = json!({
            "model": "build",
            "max_tokens": 256,
            "stream": true,
            "system": [
                {"type": "text", "text": "system alpha"},
                {"type": "text", "text": "system tail"}
            ],
            "messages": [
                {"role": "user", "content": [{"type": "text", "text": "user beta"}]}
            ]
        });
        let target = convert(
            body,
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            true,
        );
        assert_eq!(
            target,
            json!({
                "model": "wire-large",
                "instructions": "system alpha\n\nsystem tail",
                "input": [{
                    "type": "message",
                    "role": "user",
                    "content": [{"type": "input_text", "text": "user beta"}]
                }],
                "max_output_tokens": 256,
                "stream": true,
                "store": false
            })
        );
    }

    #[test]
    fn messages_to_responses_tools_and_tool_history_pair_ids() {
        let body = json!({
            "model": "build",
            "max_tokens": 128,
            "system": "system alpha",
            "messages": [
                {"role": "user", "content": "use the tools"},
                {"role": "assistant", "content": [
                    {"type": "tool_use", "id": "call_a", "name": "read_file", "input": {"path": "alpha.txt"}},
                    {"type": "tool_use", "id": "call_b", "name": "list_dir", "input": {"path": "/"}}
                ]},
                {"role": "user", "content": [
                    {"type": "tool_result", "tool_use_id": "call_a", "content": "alpha file contents"},
                    {"type": "tool_result", "tool_use_id": "call_b", "content": "beta directory listing"},
                    {"type": "text", "text": "finish"}
                ]}
            ],
            "tools": [
                {"name": "read_file", "description": "Read a file", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}},
                {"name": "list_dir", "description": "List a directory", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}}
            ]
        });
        let target = convert(
            body,
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            false,
        );
        assert_eq!(
            target,
            json!({
                "model": "wire-large",
                "instructions": "system alpha",
                "input": [
                    {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "use the tools"}]},
                    {"type": "function_call", "call_id": "call_a", "name": "read_file", "arguments": "{\"path\":\"alpha.txt\"}"},
                    {"type": "function_call", "call_id": "call_b", "name": "list_dir", "arguments": "{\"path\":\"/\"}"},
                    {"type": "function_call_output", "call_id": "call_a", "output": "alpha file contents"},
                    {"type": "function_call_output", "call_id": "call_b", "output": "beta directory listing"},
                    {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "finish"}]}
                ],
                "tools": [
                    {"type": "function", "name": "read_file", "description": "Read a file", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}},
                    {"type": "function", "name": "list_dir", "description": "List a directory", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}
                ],
                "max_output_tokens": 128,
                "stream": false,
                "store": false
            })
        );
    }

    #[test]
    fn responses_to_messages_tool_history_keeps_distinct_calls_and_results() {
        let body = json!({
            "model": "build",
            "instructions": "system alpha",
            "max_output_tokens": 128,
            "input": [
                {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "use the tools"}]},
                {"type": "function_call", "call_id": "call_a", "name": "read_file", "arguments": "{\"path\":\"alpha.txt\"}"},
                {"type": "function_call", "call_id": "call_b", "name": "list_dir", "arguments": "{\"path\":\"/\"}"},
                {"type": "function_call_output", "call_id": "call_a", "output": "alpha file contents"},
                {"type": "function_call_output", "call_id": "call_b", "output": "beta directory listing"},
                {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "finish"}]}
            ],
            "tools": [
                {"type": "function", "name": "read_file", "description": "Read a file", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}},
                {"type": "function", "name": "list_dir", "description": "List a directory", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}
            ]
        });
        let target = convert(
            body,
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            false,
        );
        assert_eq!(
            target,
            json!({
                "model": "wire-large",
                "max_tokens": 128,
                "system": "system alpha",
                "messages": [
                    {"role": "user", "content": [{"type": "text", "text": "use the tools"}]},
                    {"role": "assistant", "content": [
                        {"type": "tool_use", "id": "call_a", "name": "read_file", "input": {"path": "alpha.txt"}},
                        {"type": "tool_use", "id": "call_b", "name": "list_dir", "input": {"path": "/"}}
                    ]},
                    {"role": "user", "content": [
                        {"type": "tool_result", "tool_use_id": "call_a", "content": "alpha file contents"},
                        {"type": "tool_result", "tool_use_id": "call_b", "content": "beta directory listing"},
                        {"type": "text", "text": "finish"}
                    ]}
                ],
                "tools": [
                    {"name": "read_file", "description": "Read a file", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}},
                    {"name": "list_dir", "description": "List a directory", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}}
                ],
                "stream": false
            })
        );
    }

    #[test]
    fn reasoning_effort_crosses_exactly_and_round_trips() {
        let chat = json!({
            "model": "build",
            "reasoning_effort": "high",
            "max_tokens": 128,
            "messages": [{"role": "user", "content": "Q"}]
        });
        let messages = convert(
            chat.clone(),
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            false,
        );
        assert_eq!(
            messages,
            json!({
                "model": "wire-large",
                "max_tokens": 128,
                "messages": [{"role": "user", "content": [{"type": "text", "text": "Q"}]}],
                "thinking": {"type": "adaptive"},
                "output_config": {"effort": "high"},
                "stream": false
            })
        );
    }

    #[test]
    fn reasoning_controls_follow_sluice_target_spellings() {
        let chat = json!({
            "model": "build",
            "reasoning_effort": "medium",
            "max_tokens": 128,
            "messages": [{"role": "user", "content": "Q"}]
        });
        let responses = convert(chat, Protocol::OpenAiChat, Protocol::OpenAiResponses, false);
        assert_eq!(responses["reasoning"], json!({"effort": "medium"}));
        assert_eq!(responses["store"], json!(false));

        let messages = json!({
            "model": "build",
            "max_tokens": 128,
            "thinking": {"type": "adaptive"},
            "output_config": {"effort": "low"},
            "messages": [{"role": "user", "content": "Q"}]
        });
        let chat = convert(
            messages,
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            false,
        );
        assert_eq!(chat["reasoning_effort"], json!("low"));

        let responses = json!({
            "model": "build",
            "reasoning": {"effort": "xhigh"},
            "max_output_tokens": 128,
            "input": "Q"
        });
        let messages = convert(
            responses,
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            false,
        );
        assert_eq!(messages["max_tokens"], json!(128));
        assert_eq!(messages["thinking"], json!({"type": "adaptive"}));
        assert_eq!(messages["output_config"], json!({"effort": "xhigh"}));
    }

    #[test]
    fn thinking_budget_and_foreign_thinking_history_are_not_approximated() {
        let messages = json!({
            "model": "build",
            "max_tokens": 128,
            "thinking": {"type": "enabled", "budget_tokens": 2048},
            "messages": [{"role": "user", "content": "Q"}]
        });
        let snapshot = parse_snapshot(&messages, Protocol::AnthropicMessages, false);
        let ir = decode_request(Protocol::AnthropicMessages, &snapshot, false).expect("decode");
        for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
            assert!(
                encode_request(target, &ir, "wire-large", &BodyOverrides::default()).is_err(),
                "budget must not be approximated for {target:?}"
            );
        }

        let signed = json!({
            "model": "build",
            "max_tokens": 128,
            "messages": [
                {"role": "assistant", "content": [
                    {"type": "thinking", "thinking": "secret", "signature": "sig"}
                ]},
                {"role": "user", "content": "Q"}
            ]
        });
        let snapshot = parse_snapshot(&signed, Protocol::AnthropicMessages, false);
        let ir = decode_request(Protocol::AnthropicMessages, &snapshot, false).expect("decode");
        for target in [Protocol::OpenAiChat, Protocol::OpenAiResponses] {
            assert!(
                encode_request(target, &ir, "wire-large", &BodyOverrides::default()).is_err(),
                "signed thinking must not cross to {target:?}"
            );
        }
    }

    #[test]
    fn chat_and_responses_thinking_controls_are_distinct_from_history() {
        let chat = json!({
            "model": "build",
            "reasoning_effort": "none",
            "max_tokens": 128,
            "messages": [{"role": "user", "content": "Q"}]
        });
        let messages = convert(
            chat.clone(),
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            false,
        );
        assert_eq!(messages["thinking"], json!({"type": "disabled"}));
        let responses = convert(chat, Protocol::OpenAiChat, Protocol::OpenAiResponses, false);
        assert_eq!(responses["reasoning"], json!({"effort": "none"}));

        let responses = json!({
            "model": "build",
            "reasoning": {"effort": "low"},
            "max_output_tokens": 128,
            "input": "Q"
        });
        let chat = convert(
            responses,
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            false,
        );
        assert_eq!(chat["reasoning_effort"], json!("low"));
    }

    #[test]
    fn overrides_apply_but_stream_and_model_shape_win() {
        let chat = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}]
        });
        let snapshot = parse_snapshot(&chat, Protocol::OpenAiChat, true);
        let ir = decode_request(Protocol::OpenAiChat, &snapshot, true).expect("decode");
        let mut overrides = BodyOverrides::new();
        overrides.insert("temperature", "0.4".into());
        overrides.insert(
            "stream_options",
            "{\"include_usage\":false,\"future\":1}".into(),
        );
        let encoded =
            encode_request(Protocol::OpenAiChat, &ir, "wire-large", &overrides).expect("encode");
        let value: Value = serde_json::from_slice(&encoded).expect("JSON");
        assert_eq!(value["temperature"], json!(0.4));
        assert_eq!(value["stream"], json!(true));
        assert_eq!(value["stream_options"]["include_usage"], json!(true));
        assert_eq!(value["stream_options"]["future"], json!(1));

        let responses = json!({
            "model": "build",
            "input": "Q",
            "max_output_tokens": 64
        });
        let snapshot = parse_snapshot(&responses, Protocol::OpenAiResponses, false);
        let ir = decode_request(Protocol::OpenAiResponses, &snapshot, false).expect("decode");
        let mut overrides = BodyOverrides::new();
        overrides.insert("store", "true".into());
        let encoded = encode_request(Protocol::OpenAiResponses, &ir, "wire-large", &overrides)
            .expect("encode");
        let value: Value = serde_json::from_slice(&encoded).expect("JSON");
        assert_eq!(
            value["store"],
            json!(true),
            "an explicit Responses store is a real control, not a structural default"
        );

        let encoded = encode_request(
            Protocol::OpenAiResponses,
            &ir,
            "wire-large",
            &BodyOverrides::default(),
        )
        .expect("encode");
        let value: Value = serde_json::from_slice(&encoded).expect("JSON");
        assert_eq!(value["store"], json!(false), "an omitted store stays false");
    }

    #[test]
    fn native_decode_rejects_repeated_snapshot_keys_after_decoding_escapes() {
        for (source, body, field) in [
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","messages":[{"role":"user","content":"Q"}],"temperature":0.2,"temperature":0.3}"#,
                "\"temperature\"",
            ),
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","messages":[{"role":"user","content":"Q"}],"temper\u0061ture":0.2,"temperature":0.3}"#,
                "\"temperature\"",
            ),
            (
                Protocol::OpenAiResponses,
                r#"{"model":"build","input":"Q","input":"Q2"}"#,
                "\"input\"",
            ),
            (
                Protocol::AnthropicMessages,
                r#"{"model":"build","max_tokens":8,"messages":[{"role":"user","content":"Q"}],"messages":[]}"#,
                "\"messages\"",
            ),
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","stream":true,"messages":[{"role":"user","content":"Q"}],"stream_options":{"include_usage":false,"include_\u0075sage":true}}"#,
                "stream_options.\"include_usage\"",
            ),
        ] {
            let error = RequestSnapshot::parse(body.as_bytes(), source)
                .expect_err("snapshot rejects duplicate keys");
            assert!(
                error.contains(&format!("duplicate field {field}")),
                "{source:?}: {body}: {error}"
            );
        }
    }

    #[test]
    fn string_tool_arguments_reject_duplicate_keys_only_for_object_target() {
        for (arguments, expected_object) in [
            (r#"{"x":1,"\u0078":2}"#, None),
            (r#"{ "x": 1, "\u0079": 2 }"#, Some(json!({"x": 1, "y": 2}))),
        ] {
            let chat = json!({
                "model": "build", "max_tokens": 8,
                "messages": [{"role": "assistant", "tool_calls": [
                    {"id": "call_a", "type": "function", "function": {"name": "f", "arguments": arguments}}
                ]}]
            });
            let responses = json!({
                "model": "build", "max_output_tokens": 8,
                "input": [
                    {"type": "function_call", "call_id": "call_a", "name": "f", "arguments": arguments},
                    {"type": "function_call_output", "call_id": "call_a", "output": "ok"}
                ]
            });
            for (body, source, string_target) in [
                (chat, Protocol::OpenAiChat, Protocol::OpenAiResponses),
                (responses, Protocol::OpenAiResponses, Protocol::OpenAiChat),
            ] {
                let ir = decode_value(body, source, false).expect("arguments stay opaque");
                let overrides = BodyOverrides::default();
                let out = encode_request(string_target, &ir, "wire-large", &overrides).unwrap();
                let out: Value = serde_json::from_slice(&out).unwrap();
                let kept = match string_target {
                    Protocol::OpenAiResponses => &out["input"][0]["arguments"],
                    Protocol::OpenAiChat => {
                        &out["messages"][0]["tool_calls"][0]["function"]["arguments"]
                    }
                    Protocol::AnthropicMessages => unreachable!(),
                    Protocol::Gemini | Protocol::Ollama => unreachable!(),
                };
                assert_eq!(kept.as_str(), Some(arguments), "{source:?}");

                let out =
                    encode_request(Protocol::AnthropicMessages, &ir, "wire-large", &overrides);
                if let Some(expected) = &expected_object {
                    let out: Value = serde_json::from_slice(&out.unwrap()).unwrap();
                    assert_eq!(
                        &out["messages"][0]["content"][0]["input"], expected,
                        "{source:?}"
                    );
                } else {
                    assert!(
                        out.unwrap_err()
                            .to_string()
                            .contains("repeat an object key"),
                        "{source:?}"
                    );
                }
            }
        }
    }

    #[test]
    fn rejects_nested_repeated_keys_on_field_decode() {
        for (source, body) in [
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","messages":[{"role":"user","r\u006fle":"assistant","content":"Q"}]}"#,
            ),
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","messages":[{"role":"user","content":"Q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","type":"object"}}}]}"#,
            ),
            (
                Protocol::OpenAiChat,
                r#"{"model":"build","messages":[{"role":"user","content":"Q"}],"stream_options":{"include_usage":false,"include_usage":true}}"#,
            ),
            (
                Protocol::OpenAiResponses,
                r#"{"model":"build","input":[{"type":"message","role":"user","content":"Q","role":"assistant"}]}"#,
            ),
            (
                Protocol::OpenAiResponses,
                r#"{"model":"build","reasoning":{"effort":"low","effort":"low"},"input":"Q"}"#,
            ),
            (
                Protocol::AnthropicMessages,
                r#"{"model":"build","max_tokens":8,"messages":[{"role":"user","content":[{"type":"text","type":"text","text":"Q"}]}]}"#,
            ),
        ] {
            let error = decode_raw(body, source, false).unwrap_err().to_string();
            assert!(
                error.contains("repeats an object key"),
                "{source:?}: {body}: {error}"
            );
        }
    }

    #[test]
    fn nested_escaped_keys_that_are_distinct_still_decode() {
        let body = r#"{"model":"build","messages":[{"role":"user","content":"Q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"m\u006fdel":{"type":"string"},"a":{"type":"number"}}}}}]}"#;
        assert!(decode_raw(body, Protocol::OpenAiChat, false).is_ok());
    }

    #[test]
    fn unsupported_top_level_options_are_rejected_for_every_protocol() {
        let chat = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}],
            "logprobs": true
        });
        assert!(decode_value(chat, Protocol::OpenAiChat, false).is_err());

        let responses = json!({
            "model": "build",
            "input": "Q",
            "logprobs": true
        });
        assert!(decode_value(responses, Protocol::OpenAiResponses, false).is_err());

        let messages = json!({
            "model": "build",
            "max_tokens": 8,
            "messages": [{"role": "user", "content": "Q"}],
            "metadata": {"trace": "x"}
        });
        assert!(decode_value(messages, Protocol::AnthropicMessages, false).is_err());
    }

    #[test]
    fn ignored_envelope_options_and_supported_options_are_accepted() {
        // Chat validates and ignores `n:1` and `stream_options`, and keeps the
        // supported sampling controls in the IR.
        let chat = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}],
            "n": 1,
            "stream_options": {"include_usage": false}
        });
        assert!(decode_value(chat, Protocol::OpenAiChat, false).is_ok());
        for body in [
            json!({
                "model": "build",
                "messages": [{"role": "user", "content": "Q"}],
                "n": 2
            }),
            json!({
                "model": "build",
                "messages": [{"role": "user", "content": "Q"}],
                "stream_options": {"unknown": true}
            }),
        ] {
            assert!(
                decode_value(body.clone(), Protocol::OpenAiChat, false).is_err(),
                "{body}"
            );
        }

        // Responses validates and ignores the stateless envelope; a truthy or
        // non-empty value is not ignorable.
        for body in [
            json!({"model": "build", "input": "Q", "store": false}),
            json!({"model": "build", "input": "Q", "background": false}),
            json!({"model": "build", "input": "Q", "include": []}),
            json!({"model": "build", "input": "Q",
                "include": ["reasoning.encrypted_content"]}),
            json!({"model": "build", "input": "Q", "stream_options": {}}),
        ] {
            assert!(
                decode_value(body.clone(), Protocol::OpenAiResponses, false).is_ok(),
                "{body}"
            );
        }

        for body in [
            json!({"model": "build", "input": "Q", "background": true}),
            json!({"model": "build", "input": "Q", "include": ["reasoning.summary"]}),
            json!({"model": "build", "input": "Q", "stream_options": {"include_usage": true}}),
        ] {
            assert!(
                decode_value(body.clone(), Protocol::OpenAiResponses, false).is_err(),
                "{body}"
            );
        }

        // Messages accepts the supported stop list and keeps it in the IR.
        let messages = json!({
            "model": "build",
            "max_tokens": 8,
            "messages": [{"role": "user", "content": "Q"}],
            "stop_sequences": ["END"]
        });
        let ir = decode_value(messages, Protocol::AnthropicMessages, false).expect("decode");
        assert_eq!(ir.stop, vec!["END"]);
    }

    #[test]
    fn accepted_chat_options_are_carried_into_the_ir() {
        let body = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}],
            "max_tokens": 64,
            "temperature": 0.2,
            "top_p": 0.9,
            "top_k": 5,
            "seed": 7,
            "stop": ["END"],
            "parallel_tool_calls": true
        });
        let ir = decode_value(body, Protocol::OpenAiChat, false).expect("accepted options decode");
        assert_eq!(ir.max_tokens, Some(64));
        assert!(ir.temperature.is_some());
        assert!(ir.top_p.is_some());
        assert_eq!(ir.top_k, Some(5));
        assert_eq!(ir.seed, Some(7));
        assert_eq!(ir.stop, vec!["END"]);
        assert_eq!(ir.parallel_tool_calls, Some(true));
    }

    #[test]
    fn responses_store_and_include_are_decoded_strictly() {
        for body in [
            json!({"model": "build", "store": null, "input": "Q"}),
            json!({"model": "build", "include": ["reasoning.summary"], "input": "Q"}),
            json!({"model": "build", "include": null, "input": "Q"}),
            json!({"model": "build", "previous_response_id": "r1", "input": "Q"}),
        ] {
            let bytes = serde_json::to_vec(&body).expect("JSON");
            let (snapshot, _, _) =
                RequestSnapshot::parse(&bytes, Protocol::OpenAiResponses).expect("snapshot");
            assert!(
                decode_request(Protocol::OpenAiResponses, &snapshot, false).is_err(),
                "{body}"
            );
        }

        // An explicit `store` is a retention control, not a state reference:
        // both OpenAI targets keep it and Messages drops it as a hint.
        let body = json!({
            "model": "build",
            "store": true,
            "max_output_tokens": 128,
            "input": "Q"
        });
        let ir = decode_value(body, Protocol::OpenAiResponses, false).expect("store true converts");
        assert_eq!(ir.store, Some(true));
        for (target, kept) in [
            (Protocol::OpenAiResponses, true),
            (Protocol::OpenAiChat, true),
            (Protocol::AnthropicMessages, false),
        ] {
            let encoded = encode_request(target, &ir, "wire-large", &BodyOverrides::default())
                .expect("hint target encodes");
            let value: Value = serde_json::from_slice(&encoded).expect("JSON");
            assert_eq!(
                value.get("store").is_some(),
                kept,
                "{target:?} must {} the store hint",
                if kept { "keep" } else { "omit" }
            );
            if kept {
                assert_eq!(value["store"], json!(true), "{target:?}");
            }
        }

        let body = json!({
            "model": "build",
            "include": ["reasoning.encrypted_content"],
            "input": "Q"
        });
        let ir = decode_value(body, Protocol::OpenAiResponses, false)
            .expect("the only supported include entry converts");
        assert!(ir.include_encrypted);
    }

    #[test]
    fn missing_messages_max_tokens_is_an_error_without_an_override() {
        let chat = json!({
            "model": "build",
            "messages": [{"role": "user", "content": "Q"}]
        });
        let snapshot = parse_snapshot(&chat, Protocol::OpenAiChat, false);
        let ir = decode_request(Protocol::OpenAiChat, &snapshot, false).expect("decode");
        assert!(encode_request(
            Protocol::AnthropicMessages,
            &ir,
            "wire-large",
            &BodyOverrides::default()
        )
        .is_err());

        let mut overrides = BodyOverrides::new();
        overrides.insert("max_tokens", "64".into());
        let encoded = encode_request(Protocol::AnthropicMessages, &ir, "wire-large", &overrides)
            .expect("override supplies the required limit");
        let value: Value = serde_json::from_slice(&encoded).expect("JSON");
        assert_eq!(value["max_tokens"], json!(64));
    }

    #[test]
    fn stateless_responses_passthrough_keeps_replay_fields_and_defaults_store() {
        let raw = include_str!(
            "../../../testdata/conformance/request/request-same-openai-responses-encrypted-replay.json"
        );
        let fixture: Value = serde_json::from_str(raw).expect("fixture JSON");
        let snapshot = parse_snapshot(&fixture["client_body"], Protocol::OpenAiResponses, true);
        let encoded = passthrough_responses(&snapshot, "wire-large", &BodyOverrides::default())
            .expect("a stateless Responses body passes through");
        let actual: Value = serde_json::from_slice(&encoded).expect("encoded JSON");
        assert_eq!(actual, fixture["expect"]["body"]);

        let body = json!({"model": "build", "input": "Q"});
        let snapshot = parse_snapshot(&body, Protocol::OpenAiResponses, false);
        let encoded = passthrough_responses(&snapshot, "wire-large", &BodyOverrides::default())
            .expect("an omitted store is a stateless default");
        let actual: Value = serde_json::from_slice(&encoded).expect("encoded JSON");
        assert_eq!(actual["store"], json!(false));
    }

    #[test]
    fn stateless_responses_validates_the_effective_turn_and_controls() {
        let raw = r#"{"model":"build","stream":true,"input":[ {"role":"user","content":[{"type":"input_image","image_url":"https://example.test/image.png"}]} ],"metadata":{ "id" : "keep" }}"#;
        let (snapshot, _, stream) =
            RequestSnapshot::parse(raw.as_bytes(), Protocol::OpenAiResponses).unwrap();
        for (field, value) in [
            ("input", "null"),
            ("input", "{}"),
            ("input", "[]"),
            ("input", "[1]"),
            ("input", r#"[{"role":"assistant","content":7}]"#),
            (
                "input",
                r#"[{"type":"function_call_output","call_id":"x","output":"orphan"}]"#,
            ),
            (
                "input",
                r#"[{"type":"item_reference","id":"account-bound"}]"#,
            ),
            ("previous_response_id", "null"),
            ("conversation", "null"),
            ("prompt", "null"),
            ("item_reference", "null"),
            ("store", "null"),
            ("background", "true"),
            ("include", r#"["reasoning.summary"]"#),
            ("stream", "false"),
            ("stream_options", r#"{"include_obfuscation":"yes"}"#),
            ("metadata", "not-json"),
        ] {
            let mut overrides = BodyOverrides::new();
            overrides.insert(field, value.into());
            assert!(
                passthrough_responses(&snapshot, "wire", &overrides).is_err(),
                "{field}={value}"
            );
        }
        let mut defaults = BodyOverrides::new();
        defaults.insert_default("background", "true".into());
        assert!(passthrough_responses(&snapshot, "wire", &defaults).is_err());

        let encoded = passthrough_responses(&snapshot, "wire", &BodyOverrides::new()).unwrap();
        let encoded = std::str::from_utf8(&encoded).unwrap();
        for field in ["input", "metadata"] {
            assert!(encoded.contains(snapshot.raw_field(field).unwrap()));
        }
        assert!(
            !decode_request(Protocol::OpenAiResponses, &snapshot, stream)
                .unwrap_err()
                .is_invalid_admission()
        );
        let (invalid, _, _) =
            RequestSnapshot::parse(br#"{"model":"build"}"#, Protocol::OpenAiResponses).unwrap();
        assert!(
            passthrough_responses(&invalid, "wire", &BodyOverrides::new())
                .unwrap_err()
                .is_invalid_admission()
        );
        assert!(decode_request(Protocol::OpenAiResponses, &invalid, false)
            .unwrap_err()
            .is_invalid_admission());
    }

    #[test]
    fn stateless_responses_passthrough_rejects_stateful_and_unsupported_members() {
        for body in [
            json!({"model": "build", "input": "Q", "previous_response_id": "r1"}),
            json!({"model": "build", "input": "Q", "conversation": "c1"}),
            json!({"model": "build", "input": "Q", "prompt": "p1"}),
            json!({"model": "build", "input": "Q", "background": true}),
            json!({"model": "build", "input": "Q", "store": null}),
            json!({"model": "build", "input": "Q", "include": ["reasoning.summary"]}),
            json!({"model": "build", "input": "Q", "include": null}),
            json!({"model": "build", "input": "Q", "item_reference": "i1"}),
            json!({"model": "build", "input": [
                {"type": "item_reference", "id": "i1"}
            ]}),
        ] {
            let snapshot = parse_snapshot(&body, Protocol::OpenAiResponses, false);
            assert!(
                passthrough_responses(&snapshot, "wire-large", &BodyOverrides::default()).is_err(),
                "{body}"
            );
        }
    }
}
