// SPDX-License-Identifier: Apache-2.0
//! Cross-protocol translation of complete (non-stream) responses.
//!
//! The codec decodes one successful source-protocol response into a small
//! semantic response (ordered output blocks, finish reason and usage), then
//! encodes it in the target protocol's wire shape. Upstream error
//! classification and client identity normalization stay with the runtime:
//! this module never invents an error envelope and only carries the source
//! `id`/`model` as ordinary fields for the later normalizer.

use serde_json::{json, Map, Value};

use crate::adapter::AdapterError;
use crate::protocol::Protocol;

/// Translate one complete successful response body between the three
/// conversational wire protocols.
///
/// `from` and `to` may be the same protocol; the body always goes through the
/// same semantic path so a same-protocol conversion cannot bypass validation.
/// An upstream error envelope, an incomplete/failed Responses object, a
/// missing finish reason, an unknown finish reason, unsupported output
/// content, or invalid tool arguments is returned as an [`AdapterError`]. The
/// runtime classifies source errors before calling this function.
pub fn translate_response(
    from: Protocol,
    to: Protocol,
    body: &Value,
) -> Result<Value, AdapterError> {
    let response = decode_response(from, body)?;
    encode_response(to, &response)
}

#[derive(Debug, Clone, PartialEq)]
struct SemanticResponse {
    id: Option<String>,
    model: Option<String>,
    blocks: Vec<Block>,
    finish: Finish,
    stop_sequence: Option<String>,
    usage: Usage,
}

#[derive(Debug, Clone, PartialEq)]
enum Block {
    Text {
        text: String,
        /// A Gemini `thoughtSignature` attached to this visible part. Only
        /// Gemini can carry it, so a cross target refuses rather than dropping
        /// or reclassifying the text.
        signature: Option<String>,
    },
    Reasoning(Reasoning),
    ToolCall(ToolCall),
}

impl Block {
    fn text(text: impl Into<String>) -> Self {
        Self::Text {
            text: text.into(),
            signature: None,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Default)]
struct Reasoning {
    id: Option<String>,
    text: String,
    signature: Option<String>,
    opaque: Option<String>,
    origin: ReasoningOrigin,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
enum ReasoningOrigin {
    /// Chat carries plain reasoning text with no replayable provenance.
    #[default]
    Plain,
    /// An OpenAI Responses reasoning item.
    Responses,
    /// An Anthropic Messages thinking or redacted-thinking block.
    Messages,
    /// A Gemini thought part carrying its own signature domain.
    Gemini,
}

#[derive(Debug, Clone, PartialEq)]
struct ToolCall {
    id: String,
    name: String,
    arguments: ToolArguments,
    /// A Gemini `thoughtSignature` attached to this function-call part.
    signature: Option<String>,
}

#[derive(Debug, Clone, PartialEq)]
enum ToolArguments {
    /// Chat's argument member is a JSON-encoded string. Same-protocol output
    /// preserves it byte for byte, including an empty string.
    Chat(String),
    /// Responses' argument member is also a JSON-encoded string, but its
    /// encoder treats an empty string as the empty object when crossing
    /// protocols.
    ArgText(String),
    /// Messages' tool_use input is already a JSON object.
    Json(Value),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Finish {
    Stop,
    Length,
    ToolCalls,
    ContentFilter,
    Refusal,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
struct Usage {
    input: Option<u64>,
    output: Option<u64>,
    cached: Option<u64>,
    cache_write: Option<u64>,
    reasoning: Option<u64>,
}

impl Usage {
    fn is_known(self) -> bool {
        self.input.is_some()
            || self.output.is_some()
            || self.cached.is_some()
            || self.cache_write.is_some()
            || self.reasoning.is_some()
    }
}

fn decode_response(protocol: Protocol, body: &Value) -> Result<SemanticResponse, AdapterError> {
    match protocol {
        Protocol::OpenAiChat => decode_chat(body),
        Protocol::OpenAiResponses => decode_responses(body),
        Protocol::AnthropicMessages => decode_messages(body),
        Protocol::Gemini => decode_gemini(body),
        Protocol::Ollama => decode_ollama(body),
    }
}

fn encode_response(protocol: Protocol, response: &SemanticResponse) -> Result<Value, AdapterError> {
    match protocol {
        Protocol::OpenAiChat => encode_chat(response),
        Protocol::OpenAiResponses => encode_responses(response),
        Protocol::AnthropicMessages => encode_messages(response),
        Protocol::Gemini => encode_gemini(response),
        Protocol::Ollama => encode_ollama(response),
    }
}

// ---------------------------------------------------------------------------
// Chat Completions
// ---------------------------------------------------------------------------

fn decode_chat(body: &Value) -> Result<SemanticResponse, AdapterError> {
    let top = as_object(body, "response must be an object")?;
    if member(top, "error").is_some() {
        return Err(AdapterError::new("upstream reported an error"));
    }
    let id = optional_string(top, "id", "response id must be a string")?;
    let model = optional_string(top, "model", "response model must be a string")?;
    let choices = top
        .get("choices")
        .and_then(Value::as_array)
        .ok_or_else(|| AdapterError::new("choices must be an array"))?;
    if choices.len() != 1 {
        return Err(AdapterError::new("only a single choice can be converted"));
    }
    let choice = as_object(&choices[0], "choice must be an object")?;
    let message = choice
        .get("message")
        .ok_or_else(|| AdapterError::new("choice message is required"))
        .and_then(|message| as_object(message, "choice message must be an object"))?;
    if let Some(role) = optional_string(message, "role", "message role must be a string")? {
        if role != "assistant" {
            return Err(AdapterError::new("message role is not recognized"));
        }
    }
    if message.get("function_call").is_some() {
        return Err(AdapterError::new(
            "legacy function calls cannot be converted",
        ));
    }
    if let Some(annotations) = member(message, "annotations") {
        if !annotations.as_array().is_some_and(Vec::is_empty) {
            return Err(AdapterError::new("message citations cannot be converted"));
        }
    }

    let mut content_text = String::new();
    let mut content_reasoning = String::new();
    if let Some(content) = member(message, "content") {
        let decoded = decode_chat_content(content)?;
        content_text = decoded.0;
        content_reasoning = decoded.1;
    }
    let reasoning_field = match (
        member(message, "reasoning_content"),
        member(message, "reasoning"),
    ) {
        (Some(_), Some(_)) => {
            return Err(AdapterError::new("message carries two reasoning fields"));
        }
        (Some(value), None) | (None, Some(value)) => {
            Some(string_value(value, "message reasoning must be a string")?)
        }
        (None, None) => None,
    };
    let reasoning = merge_reasoning(content_reasoning, reasoning_field.unwrap_or_default())?;

    let mut blocks = Vec::new();
    if !reasoning.is_empty() {
        blocks.push(Block::Reasoning(Reasoning {
            text: reasoning,
            ..Reasoning::default()
        }));
    }
    if !content_text.is_empty() {
        blocks.push(Block::text(content_text));
    }
    let refusal = optional_string(message, "refusal", "message refusal must be a string")?;
    if let Some(refusal) = refusal.as_deref().filter(|text| !text.is_empty()) {
        blocks.push(Block::text(refusal.to_string()));
    }
    if let Some(calls) = member(message, "tool_calls") {
        let calls = calls
            .as_array()
            .ok_or_else(|| AdapterError::new("tool_calls must be an array"))?;
        let mut ids = CallIds::default();
        for call in calls {
            let call = as_object(call, "tool call must be an object")?;
            let id = ids.assign(optional_string(
                call,
                "id",
                "tool call id must be a string",
            )?)?;
            if let Some(kind) = optional_string(call, "type", "tool call type must be a string")? {
                if kind != "function" {
                    return Err(AdapterError::new(
                        "only function tool calls can be converted",
                    ));
                }
            }
            let function = call
                .get("function")
                .ok_or_else(|| AdapterError::new("tool call function is required"))
                .and_then(|function| as_object(function, "tool call function must be an object"))?;
            let name = required_string(function, "name", "tool call name is required")?;
            if name.is_empty() {
                return Err(AdapterError::new("tool call name must not be empty"));
            }
            let arguments = optional_string(
                function,
                "arguments",
                "tool call arguments must be a string",
            )?
            .unwrap_or_default();
            blocks.push(Block::ToolCall(ToolCall {
                id,
                name,
                arguments: ToolArguments::Chat(arguments),
                signature: None,
            }));
        }
    }

    let reason = optional_string(choice, "finish_reason", "finish_reason must be a string")?
        .unwrap_or_default();
    let mut finish = chat_finish(&reason)?;
    if refusal.as_deref().is_some_and(|text| !text.is_empty()) && finish == Finish::Stop {
        finish = Finish::Refusal;
    }
    let usage = decode_usage(Protocol::OpenAiChat, top);
    Ok(SemanticResponse {
        id,
        model,
        blocks,
        finish,
        stop_sequence: None,
        usage,
    })
}

fn decode_chat_content(value: &Value) -> Result<(String, String), AdapterError> {
    if let Some(text) = value.as_str() {
        return Ok((text.to_string(), String::new()));
    }
    let parts = value
        .as_array()
        .ok_or_else(|| AdapterError::new("content must be a string or an array"))?;
    let mut text = String::new();
    let mut thinking = String::new();
    for part in parts {
        let part = as_object(part, "content part must be an object")?;
        let kind = required_string(part, "type", "content part type is required")?;
        match kind.as_str() {
            "text" => {
                if let Some(annotations) = member(part, "annotations") {
                    if !annotations.as_array().is_some_and(Vec::is_empty) {
                        return Err(AdapterError::new("content citations cannot be converted"));
                    }
                }
                text.push_str(&required_string(part, "text", "text part is required")?);
            }
            "refusal" => {
                text.push_str(&required_string(
                    part,
                    "refusal",
                    "refusal part is required",
                )?);
            }
            "thinking" => {
                thinking.push_str(&decode_chat_thinking(part)?);
            }
            _ => return Err(AdapterError::new("content part type is not supported")),
        }
    }
    Ok((text, thinking))
}

fn decode_chat_thinking(part: &Map<String, Value>) -> Result<String, AdapterError> {
    let thinking =
        member(part, "thinking").ok_or_else(|| AdapterError::new("thinking part is required"))?;
    if let Some(text) = thinking.as_str() {
        return Ok(text.to_string());
    }
    let chunks = thinking
        .as_array()
        .ok_or_else(|| AdapterError::new("thinking must be a string or an array"))?;
    let mut text = String::new();
    for chunk in chunks {
        let chunk = as_object(chunk, "thinking part must be an object")?;
        let kind = required_string(chunk, "type", "thinking part type is required")?;
        if kind != "text" {
            return Err(AdapterError::new("thinking part type is not supported"));
        }
        text.push_str(&required_string(
            chunk,
            "text",
            "thinking part text is required",
        )?);
    }
    Ok(text)
}

fn merge_reasoning(from_parts: String, from_field: String) -> Result<String, AdapterError> {
    match (from_parts.is_empty(), from_field.is_empty()) {
        (true, _) => Ok(from_field),
        (_, true) => Ok(from_parts),
        (false, false) if from_parts == from_field => Ok(from_parts),
        (false, false) => Err(AdapterError::new(
            "message thinking conflicts with its reasoning field",
        )),
    }
}

fn chat_finish(reason: &str) -> Result<Finish, AdapterError> {
    match reason {
        "stop" => Ok(Finish::Stop),
        "length" => Ok(Finish::Length),
        "tool_calls" | "function_call" => Ok(Finish::ToolCalls),
        "content_filter" => Ok(Finish::ContentFilter),
        "" => Err(AdapterError::new("response has no finish reason")),
        _ => Err(AdapterError::new("finish reason is not recognized")),
    }
}

fn encode_chat(response: &SemanticResponse) -> Result<Value, AdapterError> {
    let mut text = String::new();
    let mut has_text = false;
    let mut thinking = Vec::new();
    let mut calls = Vec::new();
    for block in &response.blocks {
        match block {
            Block::Text {
                text: value,
                signature,
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini text signatures cannot be represented in openai-chat",
                    ));
                }
                text.push_str(value);
                has_text = true;
            }
            Block::Reasoning(reasoning) => {
                if has_signature(reasoning) {
                    return Err(AdapterError::new("thinking signatures cannot be converted"));
                }
                if !reasoning.text.is_empty() {
                    thinking.push(reasoning.text.as_str());
                }
            }
            Block::ToolCall(call) => {
                if call.signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini tool signatures cannot be represented in openai-chat",
                    ));
                }
                calls.push(json!({
                    "id": call.id,
                    "type": "function",
                    "function": {
                        "name": call.name,
                        "arguments": chat_arguments(&call.arguments),
                    }
                }));
            }
        }
    }

    let mut message = Map::new();
    message.insert("role".into(), Value::String("assistant".into()));
    if has_text || calls.is_empty() {
        message.insert("content".into(), Value::String(text));
    } else {
        message.insert("content".into(), Value::Null);
    }
    if !thinking.is_empty() {
        message.insert(
            "reasoning_content".into(),
            Value::String(thinking.join("\n\n")),
        );
    }
    if !calls.is_empty() {
        message.insert("tool_calls".into(), Value::Array(calls));
    }

    let choice = json!({
        "index": 0,
        "message": Value::Object(message),
        "finish_reason": chat_finish_reason(response.finish),
        "logprobs": Value::Null,
    });
    let mut out = Map::new();
    out.insert(
        "id".into(),
        Value::String(
            response
                .id
                .clone()
                .unwrap_or_else(|| "chatcmpl_cross".into()),
        ),
    );
    out.insert("object".into(), Value::String("chat.completion".into()));
    out.insert("created".into(), Value::from(0));
    out.insert(
        "model".into(),
        Value::String(response.model.clone().unwrap_or_default()),
    );
    out.insert("choices".into(), Value::Array(vec![choice]));
    if response.usage.is_known() {
        out.insert("usage".into(), chat_usage(response.usage));
    }
    Ok(Value::Object(out))
}

fn chat_finish_reason(finish: Finish) -> &'static str {
    match finish {
        Finish::Length => "length",
        Finish::ToolCalls => "tool_calls",
        Finish::ContentFilter | Finish::Refusal => "content_filter",
        Finish::Stop => "stop",
    }
}

fn chat_arguments(arguments: &ToolArguments) -> String {
    match arguments {
        ToolArguments::Chat(text) => text.clone(),
        ToolArguments::ArgText(text) => {
            if text.is_empty() {
                "{}".into()
            } else {
                text.clone()
            }
        }
        ToolArguments::Json(value) => value.to_string(),
    }
}

fn chat_usage(usage: Usage) -> Value {
    let mut out = Map::new();
    if let Some(input) = usage.input {
        out.insert("prompt_tokens".into(), Value::from(input));
    }
    if let Some(output) = usage.output {
        out.insert("completion_tokens".into(), Value::from(output));
    }
    if let (Some(input), Some(output)) = (usage.input, usage.output) {
        if let Some(total) = input.checked_add(output) {
            out.insert("total_tokens".into(), Value::from(total));
        }
    }
    if let Some(cached) = usage.cached {
        out.insert(
            "prompt_tokens_details".into(),
            json!({"cached_tokens": cached}),
        );
    }
    if let Some(reasoning) = usage.reasoning {
        out.insert(
            "completion_tokens_details".into(),
            json!({"reasoning_tokens": reasoning}),
        );
    }
    Value::Object(out)
}

// ---------------------------------------------------------------------------
// OpenAI Responses
// ---------------------------------------------------------------------------

pub(crate) fn validate_native_responses(body: &Value) -> Result<(), AdapterError> {
    decode_responses(body).map(|_| ())
}

fn decode_responses(body: &Value) -> Result<SemanticResponse, AdapterError> {
    let top = as_object(body, "response must be an object")?;
    if member(top, "error").is_some() {
        return Err(AdapterError::new("upstream reported an error"));
    }
    if let Some(object) = optional_string(top, "object", "response object must be a string")? {
        if object != "response" {
            return Err(AdapterError::new("response object is not recognized"));
        }
    }
    let id = optional_string(top, "id", "response id must be a string")?;
    let model = optional_string(top, "model", "response model must be a string")?;
    let status = required_string(top, "status", "response status is required")?;

    let mut blocks = Vec::new();
    let mut has_refusal = false;
    if let Some(output) = member(top, "output") {
        let output = output
            .as_array()
            .ok_or_else(|| AdapterError::new("output must be an array"))?;
        let mut ids = CallIds::default();
        for item in output {
            let item = as_object(item, "output item must be an object")?;
            let kind = required_string(item, "type", "output item type is required")?;
            match kind.as_str() {
                "message" => {
                    if let Some(role) =
                        optional_string(item, "role", "message role must be a string")?
                    {
                        if role != "assistant" {
                            return Err(AdapterError::new("message role is not recognized"));
                        }
                    }
                    if let Some(content) = member(item, "content") {
                        let content = content
                            .as_array()
                            .ok_or_else(|| AdapterError::new("message content must be an array"))?;
                        for part in content {
                            let part = as_object(part, "content part must be an object")?;
                            let part_kind =
                                required_string(part, "type", "content part type is required")?;
                            match part_kind.as_str() {
                                "output_text" | "text" => {
                                    if let Some(annotations) = member(part, "annotations") {
                                        if !annotations.as_array().is_some_and(Vec::is_empty) {
                                            return Err(AdapterError::new(
                                                "content citations cannot be converted",
                                            ));
                                        }
                                    }
                                    if let Some(logprobs) = member(part, "logprobs") {
                                        if !logprobs.as_array().is_some_and(Vec::is_empty) {
                                            return Err(AdapterError::new(
                                                "content logprobs cannot be converted",
                                            ));
                                        }
                                    }
                                    blocks.push(Block::text(required_string(
                                        part,
                                        "text",
                                        "output_text text is required",
                                    )?));
                                }
                                "refusal" => {
                                    has_refusal = true;
                                    blocks.push(Block::text(required_string(
                                        part,
                                        "refusal",
                                        "refusal text is required",
                                    )?));
                                }
                                _ => {
                                    return Err(AdapterError::new(
                                        "output content cannot be converted",
                                    ))
                                }
                            }
                        }
                    }
                }
                "function_call" => {
                    check_responses_call_metadata(item)?;
                    let call_id =
                        required_string(item, "call_id", "function_call call_id is required")?;
                    let name = required_string(item, "name", "function_call name is required")?;
                    let arguments = optional_string(
                        item,
                        "arguments",
                        "function_call arguments must be a string",
                    )?
                    .unwrap_or_default();
                    blocks.push(Block::ToolCall(ToolCall {
                        id: ids.assign(Some(call_id))?,
                        name,
                        arguments: ToolArguments::ArgText(arguments),
                        signature: None,
                    }));
                }
                "reasoning" => {
                    let id = optional_string(item, "id", "reasoning id must be a string")?;
                    let summary = responses_reasoning_text(item, "summary", "summary_text")?;
                    let content = responses_reasoning_text(item, "content", "reasoning_text")?;
                    if let (Some(summary), Some(content)) = (&summary, &content) {
                        if summary != content {
                            return Err(AdapterError::new(
                                "reasoning summary and content conflict",
                            ));
                        }
                    }
                    let text = summary.or(content).unwrap_or_default();
                    let opaque = optional_string(
                        item,
                        "encrypted_content",
                        "reasoning encrypted_content must be a string",
                    )?;
                    blocks.push(Block::Reasoning(Reasoning {
                        id,
                        text,
                        signature: None,
                        opaque,
                        origin: ReasoningOrigin::Responses,
                    }));
                }
                _ => return Err(AdapterError::new("output item type is not supported")),
            }
        }
    }
    let has_tool_calls = response_has_tool_calls(&blocks);
    let finish = responses_finish(&status, top, has_tool_calls, has_refusal)?;
    let usage = decode_usage(Protocol::OpenAiResponses, top);
    Ok(SemanticResponse {
        id,
        model,
        blocks,
        finish,
        stop_sequence: None,
        usage,
    })
}

/// Accepts only the synchronous direct-caller bookkeeping the reference relay
/// converts. An asynchronous call has no exact counterpart in any target.
fn check_responses_call_metadata(item: &Map<String, Value>) -> Result<(), AdapterError> {
    if let Some(raw) = item.get("async") {
        let asynchronous = raw
            .as_bool()
            .ok_or_else(|| AdapterError::new("function_call async must be a boolean"))?;
        if asynchronous {
            return Err(AdapterError::new(
                "asynchronous function calls cannot be converted",
            ));
        }
    }
    if let Some(raw) = item.get("caller") {
        let caller = as_object(raw, "function_call caller must be an object")?;
        if caller.keys().any(|key| key != "type") {
            return Err(AdapterError::new(
                "function call caller contains an unsupported field",
            ));
        }
        if required_string(caller, "type", "function_call caller type is required")? != "direct" {
            return Err(AdapterError::new(
                "only a direct function call caller can be converted",
            ));
        }
    }
    Ok(())
}

fn responses_reasoning_text(
    item: &Map<String, Value>,
    key: &str,
    expected_type: &str,
) -> Result<Option<String>, AdapterError> {
    let Some(raw) = member(item, key) else {
        return Ok(None);
    };
    let entries = raw
        .as_array()
        .ok_or_else(|| AdapterError::new("reasoning text must be an array"))?;
    let mut text = Vec::new();
    for entry in entries {
        let entry = as_object(entry, "reasoning entry must be an object")?;
        let kind = required_string(entry, "type", "reasoning part type is required")?;
        if kind != expected_type {
            return Err(AdapterError::new("reasoning part type is not supported"));
        }
        text.push(required_string(
            entry,
            "text",
            "reasoning text is required",
        )?);
    }
    Ok(Some(text.join("\n\n")))
}

fn responses_finish(
    status: &str,
    top: &Map<String, Value>,
    has_tool_calls: bool,
    has_refusal: bool,
) -> Result<Finish, AdapterError> {
    match status {
        "completed" => {
            if has_tool_calls {
                Ok(Finish::ToolCalls)
            } else if has_refusal {
                Ok(Finish::Refusal)
            } else {
                Ok(Finish::Stop)
            }
        }
        "incomplete" => {
            let reason = top
                .get("incomplete_details")
                .filter(|value| !value.is_null())
                .map(|value| as_object(value, "incomplete_details must be an object"))
                .transpose()?
                .and_then(|details| details.get("reason"))
                .and_then(Value::as_str)
                .unwrap_or_default();
            match reason {
                "max_output_tokens" => Ok(Finish::Length),
                "content_filter" => Ok(Finish::ContentFilter),
                _ => Err(AdapterError::new("incomplete reason is not recognized")),
            }
        }
        "failed" => Err(AdapterError::new("upstream response failed")),
        _ => Err(AdapterError::new("upstream response is not complete")),
    }
}

fn encode_responses(response: &SemanticResponse) -> Result<Value, AdapterError> {
    let mut output = Vec::new();
    let mut text = Vec::new();
    let mut reasoning_index = 0u64;
    let mut call_index = 0u64;
    let mut message_index = 0u64;
    for block in &response.blocks {
        match block {
            Block::Text {
                text: value,
                signature,
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini text signatures cannot be represented in openai-responses",
                    ));
                }
                text.push(value.clone());
            }
            Block::Reasoning(reasoning) => {
                flush_responses_message(
                    &mut output,
                    &mut text,
                    response.finish,
                    &mut message_index,
                );
                if let Some(item) = responses_reasoning_item(reasoning, &mut reasoning_index)? {
                    output.push(item);
                }
            }
            Block::ToolCall(call) => {
                if call.signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini tool signatures cannot be represented in openai-responses",
                    ));
                }
                flush_responses_message(
                    &mut output,
                    &mut text,
                    response.finish,
                    &mut message_index,
                );
                output.push(json!({
                    "type": "function_call",
                    "id": format!("fc_cross_{call_index}"),
                    "call_id": call.id,
                    "name": call.name,
                    "arguments": chat_arguments(&call.arguments),
                    "status": "completed",
                }));
                call_index += 1;
            }
        }
    }
    flush_responses_message(&mut output, &mut text, response.finish, &mut message_index);

    let (status, reason) = match response.finish {
        Finish::Length => ("incomplete", Some("max_output_tokens")),
        Finish::ContentFilter => ("incomplete", Some("content_filter")),
        Finish::Stop | Finish::ToolCalls | Finish::Refusal => ("completed", None),
    };
    let mut out = Map::new();
    out.insert(
        "id".into(),
        Value::String(response.id.clone().unwrap_or_else(|| "resp_cross".into())),
    );
    out.insert("object".into(), Value::String("response".into()));
    out.insert("created_at".into(), Value::from(0));
    out.insert("status".into(), Value::String(status.into()));
    out.insert(
        "model".into(),
        Value::String(response.model.clone().unwrap_or_default()),
    );
    out.insert("output".into(), Value::Array(output));
    if response.usage.is_known() {
        out.insert("usage".into(), responses_usage(response.usage));
    }
    out.insert(
        "incomplete_details".into(),
        reason.map_or(Value::Null, |reason| json!({"reason": reason})),
    );
    out.insert("error".into(), Value::Null);
    Ok(Value::Object(out))
}

fn flush_responses_message(
    output: &mut Vec<Value>,
    text: &mut Vec<String>,
    finish: Finish,
    message_index: &mut u64,
) {
    if text.is_empty() {
        return;
    }
    let id = format!("msg_cross_{message_index}");
    *message_index += 1;
    let content: Vec<Value> = std::mem::take(text)
        .into_iter()
        .map(|value| {
            if finish == Finish::Refusal {
                json!({"type": "refusal", "refusal": value})
            } else {
                json!({"type": "output_text", "text": value, "annotations": []})
            }
        })
        .collect();
    output.push(json!({
        "type": "message",
        "id": id,
        "status": "completed",
        "role": "assistant",
        "content": content,
    }));
}

fn responses_reasoning_item(
    reasoning: &Reasoning,
    index: &mut u64,
) -> Result<Option<Value>, AdapterError> {
    if reasoning
        .signature
        .as_deref()
        .is_some_and(|signature| !signature.is_empty())
    {
        return Err(AdapterError::new(
            "thinking signatures cannot be represented in Responses",
        ));
    }
    if reasoning
        .opaque
        .as_deref()
        .is_some_and(|opaque| !opaque.is_empty())
    {
        if reasoning.origin != ReasoningOrigin::Responses {
            return Err(AdapterError::new("sealed reasoning cannot be converted"));
        }
    } else if reasoning.origin != ReasoningOrigin::Responses {
        // Foreign plain reasoning has no exact Responses spelling. Strict
        // conversion refuses to drop its text instead of reporting a loss.
        if !reasoning.text.is_empty() {
            return Err(AdapterError::new(
                "thinking cannot be represented in Responses",
            ));
        }
        return Ok(None);
    }
    if reasoning.text.is_empty() && reasoning.opaque.as_deref().unwrap_or_default().is_empty() {
        return Ok(None);
    }
    let id = reasoning
        .id
        .clone()
        .unwrap_or_else(|| format!("rs_cross_{index}"));
    *index += 1;
    let summary = if reasoning.text.is_empty() {
        Vec::new()
    } else {
        vec![json!({"type": "summary_text", "text": reasoning.text})]
    };
    let mut item = Map::new();
    item.insert("type".into(), Value::String("reasoning".into()));
    item.insert("id".into(), Value::String(id));
    item.insert("summary".into(), Value::Array(summary));
    if let Some(opaque) = reasoning
        .opaque
        .as_deref()
        .filter(|opaque| !opaque.is_empty())
    {
        item.insert("encrypted_content".into(), Value::String(opaque.into()));
    }
    Ok(Some(Value::Object(item)))
}

fn responses_usage(usage: Usage) -> Value {
    let mut out = Map::new();
    if let Some(input) = usage.input {
        out.insert("input_tokens".into(), Value::from(input));
    }
    if let Some(cached) = usage.cached {
        out.insert(
            "input_tokens_details".into(),
            json!({"cached_tokens": cached}),
        );
    }
    if let Some(output) = usage.output {
        out.insert("output_tokens".into(), Value::from(output));
    }
    if let Some(reasoning) = usage.reasoning {
        out.insert(
            "output_tokens_details".into(),
            json!({"reasoning_tokens": reasoning}),
        );
    }
    if let (Some(input), Some(output)) = (usage.input, usage.output) {
        if let Some(total) = input.checked_add(output) {
            out.insert("total_tokens".into(), Value::from(total));
        }
    }
    Value::Object(out)
}

// ---------------------------------------------------------------------------
// Gemini
// ---------------------------------------------------------------------------

fn decode_gemini(body: &Value) -> Result<SemanticResponse, AdapterError> {
    let top = as_object(body, "response must be an object")?;
    if member(top, "error").is_some() {
        return Err(AdapterError::new("upstream reported an error"));
    }
    let id = optional_string(top, "responseId", "responseId must be a string")?;
    let model = optional_string(top, "modelVersion", "modelVersion must be a string")?;
    let mut blocks = Vec::new();
    let mut finish = Finish::ContentFilter;
    if let Some(raw_candidates) = member(top, "candidates") {
        let candidates = raw_candidates
            .as_array()
            .ok_or_else(|| AdapterError::new("candidates must be an array"))?;
        if candidates.len() > 1 {
            return Err(AdapterError::new(
                "only a single candidate can be converted",
            ));
        }
        if let Some(raw) = candidates.first() {
            let candidate = as_object(raw, "candidate must be an object")?;
            for unsupported in ["citationMetadata", "groundingMetadata"] {
                if candidate.get(unsupported).is_some() {
                    return Err(AdapterError::new(format!(
                        "response {unsupported} cannot be converted"
                    )));
                }
            }
            if let Some(content) = member(candidate, "content") {
                let content = as_object(content, "candidate content must be an object")?;
                if let Some(role) =
                    optional_string(content, "role", "content role must be a string")?
                {
                    if !role.is_empty() && role != "model" {
                        return Err(AdapterError::new("content role is not recognized"));
                    }
                }
                if let Some(raw_parts) = member(content, "parts") {
                    let mut ids = CallIds::default();
                    for raw_part in raw_parts
                        .as_array()
                        .ok_or_else(|| AdapterError::new("parts must be an array"))?
                    {
                        blocks.push(decode_gemini_part(&mut ids, raw_part)?);
                    }
                }
            }
            let reason =
                optional_string(candidate, "finishReason", "finishReason must be a string")?
                    .unwrap_or_default();
            finish = gemini_finish(&reason, response_has_tool_calls(&blocks))?;
        }
    } else if let Some(raw_feedback) = member(top, "promptFeedback") {
        let feedback = as_object(raw_feedback, "promptFeedback must be an object")?;
        if optional_string(feedback, "blockReason", "blockReason must be a string")?
            .is_some_and(|reason| !reason.is_empty())
        {
            finish = Finish::ContentFilter;
        } else {
            return Err(AdapterError::new("response has no finish reason"));
        }
    } else {
        return Err(AdapterError::new("response has no finish reason"));
    }
    let usage = decode_usage(Protocol::Gemini, top);
    Ok(SemanticResponse {
        id,
        model,
        blocks,
        finish,
        stop_sequence: None,
        usage,
    })
}

fn decode_gemini_part(ids: &mut CallIds, raw: &Value) -> Result<Block, AdapterError> {
    let part = as_object(raw, "part must be an object")?;
    if let Some(raw_text) = member(part, "text") {
        let text = required_string(part, "text", "text is required")?.to_string();
        let thought =
            optional_member_bool(part, "thought", "thought must be a boolean")?.unwrap_or(false);
        let signature = optional_string(
            part,
            "thoughtSignature",
            "thoughtSignature must be a string",
        )?;
        if thought {
            return Ok(Block::Reasoning(Reasoning {
                text,
                signature,
                origin: ReasoningOrigin::Gemini,
                ..Reasoning::default()
            }));
        }
        let _ = raw_text;
        return Ok(Block::Text {
            text,
            signature: signature.filter(|signature| !signature.is_empty()),
        });
    }
    if let Some(raw_call) = member(part, "functionCall") {
        let signature = optional_string(
            part,
            "thoughtSignature",
            "thoughtSignature must be a string",
        )?
        .filter(|signature| !signature.is_empty());
        let call = as_object(raw_call, "functionCall must be an object")?;
        let id = ids.assign(optional_string(
            call,
            "id",
            "functionCall id must be a string",
        )?)?;
        let name = required_string(call, "name", "functionCall name is required")?;
        let arguments = match member(call, "args") {
            Some(raw) if raw.is_object() => ToolArguments::Json(raw.clone()),
            Some(_) => return Err(AdapterError::new("functionCall args must be an object")),
            None => ToolArguments::Json(json!({})),
        };
        return Ok(Block::ToolCall(ToolCall {
            id,
            name,
            arguments,
            signature,
        }));
    }
    if member(part, "functionResponse").is_some()
        || member(part, "inlineData").is_some()
        || member(part, "fileData").is_some()
    {
        return Err(AdapterError::new(
            "response content is not assistant output",
        ));
    }
    Err(AdapterError::new("part type is not supported"))
}

fn gemini_finish(reason: &str, tool_calls: bool) -> Result<Finish, AdapterError> {
    match reason {
        "STOP" => Ok(if tool_calls {
            Finish::ToolCalls
        } else {
            Finish::Stop
        }),
        "MAX_TOKENS" => Ok(Finish::Length),
        "SAFETY"
        | "RECITATION"
        | "BLOCKLIST"
        | "PROHIBITED_CONTENT"
        | "SPII"
        | "IMAGE_SAFETY"
        | "IMAGE_PROHIBITED_CONTENT"
        | "IMAGE_RECITATION" => Ok(Finish::ContentFilter),
        "" => Err(AdapterError::new("response has no finish reason")),
        _ => Err(AdapterError::new("finish reason is not recognized")),
    }
}

fn encode_gemini(response: &SemanticResponse) -> Result<Value, AdapterError> {
    let mut parts = Vec::new();
    for block in &response.blocks {
        match block {
            Block::Text {
                text: value,
                signature,
            } => {
                if !value.is_empty() || signature.is_some() {
                    let mut part = json!({"text": value});
                    if let Some(signature) = signature
                        .as_deref()
                        .filter(|signature| !signature.is_empty())
                    {
                        part["thoughtSignature"] = Value::String(signature.into());
                    }
                    parts.push(part);
                }
            }
            Block::Reasoning(reasoning) => {
                if reasoning.origin != ReasoningOrigin::Gemini {
                    if has_signature(reasoning) {
                        return Err(AdapterError::new("thinking signatures cannot be converted"));
                    }
                    if !reasoning.text.is_empty() {
                        return Err(AdapterError::new(
                            "thinking cannot be represented in Gemini",
                        ));
                    }
                    continue;
                }
                let mut part = json!({"text": reasoning.text, "thought": true});
                if let Some(signature) = reasoning
                    .signature
                    .as_deref()
                    .filter(|signature| !signature.is_empty())
                {
                    part["thoughtSignature"] = Value::String(signature.into());
                }
                parts.push(part);
            }
            Block::ToolCall(call) => {
                let mut function = Map::new();
                if !call.id.is_empty() {
                    function.insert("id".into(), Value::String(call.id.clone()));
                }
                function.insert("name".into(), Value::String(call.name.clone()));
                function.insert("args".into(), object_arguments(&call.arguments)?);
                let mut part = json!({"functionCall": function});
                if let Some(signature) = call
                    .signature
                    .as_deref()
                    .filter(|signature| !signature.is_empty())
                {
                    part["thoughtSignature"] = Value::String(signature.into());
                }
                parts.push(part);
            }
        }
    }
    if parts.is_empty() {
        parts.push(json!({"text": ""}));
    }
    let candidate = json!({
        "content": {"role": "model", "parts": parts},
        "finishReason": gemini_finish_reason(response.finish),
        "index": 0,
    });
    let mut out = Map::new();
    out.insert("candidates".into(), Value::Array(vec![candidate]));
    if response.usage.is_known() {
        out.insert("usageMetadata".into(), gemini_usage(response.usage));
    }
    if let Some(model) = &response.model {
        if !model.is_empty() {
            out.insert("modelVersion".into(), Value::String(model.clone()));
        }
    }
    out.insert(
        "responseId".into(),
        Value::String(response.id.clone().unwrap_or_else(|| "gemini_cross".into())),
    );
    Ok(Value::Object(out))
}

fn gemini_finish_reason(finish: Finish) -> &'static str {
    match finish {
        Finish::Length => "MAX_TOKENS",
        Finish::ContentFilter | Finish::Refusal => "SAFETY",
        Finish::Stop | Finish::ToolCalls => "STOP",
    }
}

fn gemini_usage(usage: Usage) -> Value {
    let mut out = Map::new();
    if let Some(input) = usage.input {
        out.insert("promptTokenCount".into(), Value::from(input));
    }
    if let Some(output) = usage.output {
        let reasoning = usage.reasoning.unwrap_or(0);
        out.insert(
            "candidatesTokenCount".into(),
            Value::from(output.saturating_sub(reasoning)),
        );
    }
    if let Some(reasoning) = usage.reasoning {
        out.insert("thoughtsTokenCount".into(), Value::from(reasoning));
    }
    if let Some(cached) = usage.cached {
        out.insert("cachedContentTokenCount".into(), Value::from(cached));
    }
    if let (Some(input), Some(output)) = (usage.input, usage.output) {
        if let Some(total) = input.checked_add(output) {
            out.insert("totalTokenCount".into(), Value::from(total));
        }
    }
    Value::Object(out)
}

fn gemini_usage_fields(usage: &Map<String, Value>) -> Result<Usage, ()> {
    let input = counter(usage, "promptTokenCount")?;
    let candidates = counter(usage, "candidatesTokenCount")?;
    let reasoning = counter(usage, "thoughtsTokenCount")?;
    let output = match (candidates, reasoning) {
        (Some(candidates), Some(reasoning)) => Some(candidates.checked_add(reasoning).ok_or(())?),
        _ => None,
    };
    Ok(Usage {
        input,
        output,
        cached: counter(usage, "cachedContentTokenCount")?,
        cache_write: None,
        reasoning,
    })
}

// ---------------------------------------------------------------------------
// Ollama
// ---------------------------------------------------------------------------

fn decode_ollama(body: &Value) -> Result<SemanticResponse, AdapterError> {
    let top = as_object(body, "response must be an object")?;
    if member(top, "error").is_some() {
        return Err(AdapterError::new("upstream reported an error"));
    }
    let done = optional_member_bool(top, "done", "done must be a boolean")?.unwrap_or(false);
    if !done {
        return Err(AdapterError::new("response is not complete"));
    }
    let model = optional_string(top, "model", "response model must be a string")?;
    let mut blocks = Vec::new();
    if let Some(raw_message) = member(top, "message") {
        let message = as_object(raw_message, "response message must be an object")?;
        if let Some(role) = optional_string(message, "role", "message role must be a string")? {
            if !role.is_empty() && role != "assistant" {
                return Err(AdapterError::new("message role is not recognized"));
            }
        }
        let thinking = optional_string(message, "thinking", "thinking must be a string")?;
        if let Some(text) = thinking.filter(|text| !text.is_empty()) {
            blocks.push(Block::Reasoning(Reasoning {
                text,
                ..Reasoning::default()
            }));
        }
        let content = optional_string(message, "content", "content must be a string")?;
        if let Some(text) = content.filter(|text| !text.is_empty()) {
            blocks.push(Block::text(text));
        }
        if let Some(raw_calls) = member(message, "tool_calls") {
            let mut ids = CallIds::default();
            for raw_call in raw_calls
                .as_array()
                .ok_or_else(|| AdapterError::new("tool_calls must be an array"))?
            {
                let call = as_object(raw_call, "tool call must be an object")?;
                let id = ids.assign(optional_string(
                    call,
                    "id",
                    "tool call id must be a string",
                )?)?;
                let function = as_object(
                    member(call, "function")
                        .ok_or_else(|| AdapterError::new("tool call function is required"))?,
                    "tool call function must be an object",
                )?;
                let name = required_string(function, "name", "tool call name is required")?;
                let arguments = match member(function, "arguments") {
                    Some(Value::String(text)) => ToolArguments::ArgText(text.clone()),
                    Some(raw) if raw.is_object() => ToolArguments::Json(raw.clone()),
                    Some(_) => {
                        return Err(AdapterError::new("tool call arguments must be an object"))
                    }
                    None => ToolArguments::Json(json!({})),
                };
                blocks.push(Block::ToolCall(ToolCall {
                    id,
                    name,
                    arguments,
                    signature: None,
                }));
            }
        }
    }
    let reason =
        optional_string(top, "done_reason", "done_reason must be a string")?.unwrap_or_default();
    let finish = ollama_finish(&reason, response_has_tool_calls(&blocks))?;
    let usage = usage_from_ollama_top(top);
    Ok(SemanticResponse {
        id: None,
        model,
        blocks,
        finish,
        stop_sequence: None,
        usage,
    })
}

fn ollama_finish(reason: &str, tool_calls: bool) -> Result<Finish, AdapterError> {
    match reason {
        "stop" | "" => Ok(if tool_calls {
            Finish::ToolCalls
        } else {
            Finish::Stop
        }),
        "length" => Ok(Finish::Length),
        _ => Err(AdapterError::new("done reason is not recognized")),
    }
}

fn ollama_done_reason(finish: Finish) -> Result<&'static str, AdapterError> {
    match finish {
        Finish::Length => Ok("length"),
        Finish::Stop | Finish::ToolCalls => Ok("stop"),
        Finish::ContentFilter | Finish::Refusal => {
            Err(AdapterError::new("finish reason cannot be represented"))
        }
    }
}

fn encode_ollama(response: &SemanticResponse) -> Result<Value, AdapterError> {
    let done_reason = ollama_done_reason(response.finish)?;
    let mut text = String::new();
    let mut thinking = Vec::new();
    let mut calls = Vec::new();
    for block in &response.blocks {
        match block {
            Block::Text {
                text: value,
                signature,
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini text signatures cannot be represented in ollama",
                    ));
                }
                text.push_str(value);
            }
            Block::Reasoning(reasoning) => {
                if has_signature(reasoning) {
                    return Err(AdapterError::new("thinking signatures cannot be converted"));
                }
                if !reasoning.text.is_empty() {
                    thinking.push(reasoning.text.as_str());
                }
            }
            Block::ToolCall(call) => {
                if call.signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini tool signatures cannot be represented in ollama",
                    ));
                }
                calls.push(json!({
                    "id": call.id,
                    "function": {
                        "name": call.name,
                        "arguments": object_arguments(&call.arguments)?,
                    }
                }));
            }
        }
    }
    let mut message = Map::new();
    message.insert("role".into(), Value::String("assistant".into()));
    message.insert("content".into(), Value::String(text));
    if !thinking.is_empty() {
        message.insert("thinking".into(), Value::String(thinking.join("\n\n")));
    }
    if !calls.is_empty() {
        message.insert("tool_calls".into(), Value::Array(calls));
    }
    let mut out = Map::new();
    out.insert(
        "model".into(),
        Value::String(response.model.clone().unwrap_or_default()),
    );
    out.insert("created_at".into(), Value::String(String::new()));
    out.insert("message".into(), Value::Object(message));
    out.insert("done".into(), Value::Bool(true));
    out.insert("done_reason".into(), Value::String(done_reason.into()));
    if let Some(input) = response.usage.input {
        out.insert("prompt_eval_count".into(), Value::from(input));
    }
    if let Some(output) = response.usage.output {
        out.insert("eval_count".into(), Value::from(output));
    }
    Ok(Value::Object(out))
}

fn usage_from_ollama_top(top: &Map<String, Value>) -> Usage {
    Usage {
        input: counter(top, "prompt_eval_count").ok().flatten(),
        output: counter(top, "eval_count").ok().flatten(),
        ..Usage::default()
    }
}

fn ollama_usage_fields(usage: &Map<String, Value>) -> Result<Usage, ()> {
    Ok(Usage {
        input: counter(usage, "prompt_eval_count")?,
        output: counter(usage, "eval_count")?,
        ..Usage::default()
    })
}

// ---------------------------------------------------------------------------
// Anthropic Messages
// ---------------------------------------------------------------------------

fn decode_messages(body: &Value) -> Result<SemanticResponse, AdapterError> {
    let top = as_object(body, "response must be an object")?;
    if let Some(kind) = optional_string(top, "type", "response type must be a string")? {
        if kind == "error" {
            return Err(AdapterError::new("upstream returned an error"));
        }
        if kind != "message" {
            return Err(AdapterError::new("response type is not supported"));
        }
    }
    let id = optional_string(top, "id", "response id must be a string")?;
    let model = optional_string(top, "model", "response model must be a string")?;
    let content = member(top, "content").ok_or_else(|| AdapterError::new("content is required"))?;
    let blocks = decode_messages_content(content)?;
    let reason =
        optional_string(top, "stop_reason", "stop_reason must be a string")?.unwrap_or_default();
    let finish = messages_finish(&reason)?;
    let stop_sequence = optional_string(top, "stop_sequence", "stop_sequence must be a string")?;
    let usage = decode_usage(Protocol::AnthropicMessages, top);
    Ok(SemanticResponse {
        id,
        model,
        blocks,
        finish,
        stop_sequence,
        usage,
    })
}

fn decode_messages_content(value: &Value) -> Result<Vec<Block>, AdapterError> {
    if let Some(text) = value.as_str() {
        return Ok(vec![Block::text(text.to_string())]);
    }
    let blocks = value
        .as_array()
        .ok_or_else(|| AdapterError::new("content must be a string or an array"))?;
    let mut out = Vec::new();
    let mut ids = CallIds::default();
    for block in blocks {
        let block = as_object(block, "content block must be an object")?;
        let kind = required_string(block, "type", "content block type is required")?;
        match kind.as_str() {
            "text" => {
                if let Some(citations) = member(block, "citations") {
                    if !citations.as_array().is_some_and(Vec::is_empty) {
                        return Err(AdapterError::new("text citations cannot be converted"));
                    }
                }
                out.push(Block::text(required_string(
                    block,
                    "text",
                    "text block is required",
                )?))
            }
            "tool_use" => {
                let id = ids.assign(optional_string(
                    block,
                    "id",
                    "tool_use id must be a string",
                )?)?;
                let name = required_string(block, "name", "tool_use name is required")?;
                let input = member(block, "input")
                    .ok_or_else(|| AdapterError::new("tool_use input must be an object"))?;
                if !input.is_object() {
                    return Err(AdapterError::new("tool_use input must be an object"));
                }
                out.push(Block::ToolCall(ToolCall {
                    id,
                    name,
                    arguments: ToolArguments::Json(input.clone()),
                    signature: None,
                }));
            }
            "thinking" => out.push(Block::Reasoning(Reasoning {
                text: optional_string(block, "thinking", "thinking text must be a string")?
                    .unwrap_or_default(),
                signature: optional_string(
                    block,
                    "signature",
                    "thinking signature must be a string",
                )?,
                origin: ReasoningOrigin::Messages,
                ..Reasoning::default()
            })),
            "redacted_thinking" => out.push(Block::Reasoning(Reasoning {
                opaque: Some(required_string(
                    block,
                    "data",
                    "redacted_thinking data is required",
                )?),
                origin: ReasoningOrigin::Messages,
                ..Reasoning::default()
            })),
            _ => return Err(AdapterError::new("content block type is not supported")),
        }
    }
    Ok(out)
}

fn messages_finish(reason: &str) -> Result<Finish, AdapterError> {
    match reason {
        "end_turn" | "stop_sequence" => Ok(Finish::Stop),
        "max_tokens" | "model_context_window_exceeded" => Ok(Finish::Length),
        "tool_use" => Ok(Finish::ToolCalls),
        "refusal" => Ok(Finish::Refusal),
        "" => Err(AdapterError::new("response has no stop reason")),
        _ => Err(AdapterError::new("stop reason is not recognized")),
    }
}

fn encode_messages(response: &SemanticResponse) -> Result<Value, AdapterError> {
    let mut content = Vec::new();
    for block in &response.blocks {
        match block {
            Block::Text { text, signature } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini text signatures cannot be represented in anthropic-messages",
                    ));
                }
                if !text.is_empty() {
                    content.push(json!({"type": "text", "text": text}));
                }
            }
            Block::Reasoning(reasoning) => {
                if reasoning.origin == ReasoningOrigin::Messages {
                    let opaque = reasoning
                        .opaque
                        .as_deref()
                        .filter(|opaque| !opaque.is_empty());
                    let signature = reasoning
                        .signature
                        .as_deref()
                        .filter(|signature| !signature.is_empty());
                    match (signature, opaque) {
                        (Some(_), Some(_)) => {
                            return Err(AdapterError::new(
                                "thinking signatures cannot be converted",
                            ))
                        }
                        (None, Some(opaque)) => {
                            content.push(json!({"type": "redacted_thinking", "data": opaque}));
                        }
                        (signature, None) => {
                            content.push(json!({
                                "type": "thinking",
                                "thinking": reasoning.text,
                                "signature": signature.unwrap_or_default(),
                            }));
                        }
                    }
                } else {
                    if has_signature(reasoning) {
                        return Err(AdapterError::new("thinking signatures cannot be converted"));
                    }
                    // Foreign plain reasoning has no exact Messages spelling.
                    // Strict conversion refuses to drop its text instead of
                    // reporting a loss.
                    if !reasoning.text.is_empty() {
                        return Err(AdapterError::new(
                            "thinking cannot be represented in Messages",
                        ));
                    }
                }
            }
            Block::ToolCall(call) => {
                if call.signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini tool signatures cannot be represented in anthropic-messages",
                    ));
                }
                content.push(json!({
                    "type": "tool_use",
                    "id": call.id,
                    "name": call.name,
                    "input": object_arguments(&call.arguments)?,
                }));
            }
        }
    }
    let stop_sequence = response
        .stop_sequence
        .as_ref()
        .map_or(Value::Null, |sequence| Value::String(sequence.clone()));
    let mut out = Map::new();
    out.insert(
        "id".into(),
        Value::String(response.id.clone().unwrap_or_else(|| "msg_cross".into())),
    );
    out.insert("type".into(), Value::String("message".into()));
    out.insert("role".into(), Value::String("assistant".into()));
    out.insert(
        "model".into(),
        Value::String(response.model.clone().unwrap_or_default()),
    );
    out.insert("content".into(), Value::Array(content));
    out.insert(
        "stop_reason".into(),
        Value::String(
            messages_stop_reason(response.finish, response.stop_sequence.as_deref()).to_string(),
        ),
    );
    out.insert("stop_sequence".into(), stop_sequence);
    out.insert("usage".into(), messages_usage(response.usage));
    Ok(Value::Object(out))
}

fn messages_stop_reason(finish: Finish, stop_sequence: Option<&str>) -> &'static str {
    match finish {
        Finish::Length => "max_tokens",
        Finish::ToolCalls => "tool_use",
        Finish::ContentFilter | Finish::Refusal => "refusal",
        Finish::Stop => {
            if stop_sequence.is_some_and(|sequence| !sequence.is_empty()) {
                "stop_sequence"
            } else {
                "end_turn"
            }
        }
    }
}

fn messages_usage(usage: Usage) -> Value {
    let mut out = Map::new();
    if let Some(input) = usage.input {
        let uncached = input
            .saturating_sub(usage.cached.unwrap_or(0))
            .saturating_sub(usage.cache_write.unwrap_or(0));
        out.insert("input_tokens".into(), Value::from(uncached));
    }
    if let Some(cache_write) = usage.cache_write {
        out.insert(
            "cache_creation_input_tokens".into(),
            Value::from(cache_write),
        );
    }
    if let Some(cached) = usage.cached {
        out.insert("cache_read_input_tokens".into(), Value::from(cached));
    }
    if let Some(output) = usage.output {
        out.insert("output_tokens".into(), Value::from(output));
    }
    Value::Object(out)
}

// ---------------------------------------------------------------------------
// Shared decoding helpers
// ---------------------------------------------------------------------------

fn decode_usage(protocol: Protocol, top: &Map<String, Value>) -> Usage {
    let usage = match protocol {
        Protocol::Ollama => top,
        Protocol::Gemini => {
            let Some(usage) = member(top, "usageMetadata").and_then(Value::as_object) else {
                return Usage::default();
            };
            usage
        }
        _ => {
            let Some(usage) = member(top, "usage").and_then(Value::as_object) else {
                return Usage::default();
            };
            usage
        }
    };
    let parsed = match protocol {
        Protocol::OpenAiChat => chat_usage_fields(usage),
        Protocol::OpenAiResponses => responses_usage_fields(usage),
        Protocol::AnthropicMessages => messages_usage_fields(usage),
        Protocol::Gemini => gemini_usage_fields(usage),
        Protocol::Ollama => ollama_usage_fields(usage),
    };
    parsed
        .ok()
        .filter(|usage| {
            !matches!(
                (usage.input, usage.cached),
                (Some(input), Some(cached)) if cached > input
            )
        })
        .unwrap_or_default()
}

fn chat_usage_fields(usage: &Map<String, Value>) -> Result<Usage, ()> {
    // The reference relay prefers prompt_tokens_details.cached_tokens and only
    // falls back to DeepSeek's prompt_cache_hit_tokens when that primary
    // counter is absent or null. A valid zero primary wins; invalid primary
    // data is never masked by the fallback.
    let mut cached = detail_counter(usage, "prompt_tokens_details", "cached_tokens")?;
    if cached.is_none() {
        cached = counter(usage, "prompt_cache_hit_tokens")?;
    }
    Ok(Usage {
        input: counter(usage, "prompt_tokens")?,
        output: counter(usage, "completion_tokens")?,
        cached,
        cache_write: None,
        reasoning: detail_counter(usage, "completion_tokens_details", "reasoning_tokens")?,
    })
}

fn responses_usage_fields(usage: &Map<String, Value>) -> Result<Usage, ()> {
    Ok(Usage {
        input: counter(usage, "input_tokens")?,
        output: counter(usage, "output_tokens")?,
        cached: detail_counter(usage, "input_tokens_details", "cached_tokens")?,
        cache_write: None,
        reasoning: detail_counter(usage, "output_tokens_details", "reasoning_tokens")?,
    })
}

fn messages_usage_fields(usage: &Map<String, Value>) -> Result<Usage, ()> {
    let direct = counter(usage, "input_tokens")?;
    let cached = counter(usage, "cache_read_input_tokens")?;
    let cache_write = counter(usage, "cache_creation_input_tokens")?;
    let output = counter(usage, "output_tokens")?;
    let input = match (direct, cached, cache_write) {
        (Some(direct), Some(cached), Some(cache_write)) => Some(
            direct
                .checked_add(cached)
                .and_then(|sum| sum.checked_add(cache_write))
                .ok_or(())?,
        ),
        _ => None,
    };
    Ok(Usage {
        input,
        output,
        cached,
        cache_write,
        reasoning: None,
    })
}

fn counter(usage: &Map<String, Value>, key: &str) -> Result<Option<u64>, ()> {
    match usage.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(value) => value
            .as_u64()
            .filter(|value| *value <= i64::MAX as u64)
            .map(Some)
            .ok_or(()),
    }
}

fn detail_counter(
    usage: &Map<String, Value>,
    details_key: &str,
    key: &str,
) -> Result<Option<u64>, ()> {
    match usage.get(details_key) {
        None | Some(Value::Null) => Ok(None),
        Some(value) => {
            let details = value.as_object().ok_or(())?;
            counter(details, key)
        }
    }
}

fn object_arguments(arguments: &ToolArguments) -> Result<Value, AdapterError> {
    match arguments {
        ToolArguments::Json(value) => Ok(value.clone()),
        ToolArguments::Chat(text) => parse_arguments_text(text),
        ToolArguments::ArgText(text) => parse_arguments_text(text),
    }
}

fn parse_arguments_text(text: &str) -> Result<Value, AdapterError> {
    let text = text.trim();
    if text.is_empty() {
        return Ok(json!({}));
    }
    let value: Value = serde_json::from_str(text)
        .map_err(|_| AdapterError::new("tool call arguments must be one JSON object"))?;
    if value.is_object() {
        Ok(value)
    } else {
        Err(AdapterError::new(
            "tool call arguments must be one JSON object",
        ))
    }
}

fn response_has_tool_calls(blocks: &[Block]) -> bool {
    blocks
        .iter()
        .any(|block| matches!(block, Block::ToolCall(_)))
}

fn has_signature(reasoning: &Reasoning) -> bool {
    reasoning
        .signature
        .as_deref()
        .is_some_and(|signature| !signature.is_empty())
        || reasoning
            .opaque
            .as_deref()
            .is_some_and(|opaque| !opaque.is_empty())
}

fn as_object<'a>(
    value: &'a Value,
    message: &'static str,
) -> Result<&'a Map<String, Value>, AdapterError> {
    value.as_object().ok_or_else(|| AdapterError::new(message))
}

fn member<'a>(object: &'a Map<String, Value>, key: &str) -> Option<&'a Value> {
    object.get(key).filter(|value| !value.is_null())
}

fn string_value(value: &Value, message: &'static str) -> Result<String, AdapterError> {
    value
        .as_str()
        .map(str::to_string)
        .ok_or_else(|| AdapterError::new(message))
}

fn optional_member_bool(
    object: &Map<String, Value>,
    key: &str,
    message: &'static str,
) -> Result<Option<bool>, AdapterError> {
    member(object, key)
        .map(|value| value.as_bool().ok_or_else(|| AdapterError::new(message)))
        .transpose()
}

fn optional_string(
    object: &Map<String, Value>,
    key: &str,
    message: &'static str,
) -> Result<Option<String>, AdapterError> {
    member(object, key)
        .map(|value| string_value(value, message))
        .transpose()
}

fn required_string(
    object: &Map<String, Value>,
    key: &str,
    message: &'static str,
) -> Result<String, AdapterError> {
    member(object, key)
        .ok_or_else(|| AdapterError::new(message))
        .and_then(|value| string_value(value, message))
}

#[derive(Default)]
struct CallIds {
    used: std::collections::HashSet<String>,
    next: u64,
}

impl CallIds {
    fn assign(&mut self, id: Option<String>) -> Result<String, AdapterError> {
        if let Some(id) = id.filter(|id| !id.is_empty()) {
            if self.used.insert(id.clone()) {
                return Ok(id);
            }
            return Err(AdapterError::new("tool call ID is duplicated"));
        }
        loop {
            let candidate = format!("call_{}", self.next);
            self.next += 1;
            if self.used.insert(candidate.clone()) {
                return Ok(candidate);
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const CHAT_TO_MESSAGES_TEXT: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-chat-to-anthropic-messages-text.json"
    );
    const CHAT_TO_MESSAGES_TOOLS: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-chat-to-anthropic-messages-tools.json"
    );
    const CHAT_TO_RESPONSES_TEXT: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-chat-to-openai-responses-text.json"
    );
    const CHAT_TO_RESPONSES_TOOLS: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-chat-to-openai-responses-tools.json"
    );
    const MESSAGES_TO_CHAT_TEXT: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-anthropic-messages-to-openai-chat-text.json"
    );
    const MESSAGES_TO_CHAT_TOOLS: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-anthropic-messages-to-openai-chat-tools.json"
    );
    const RESPONSES_TO_CHAT_TEXT: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-responses-to-openai-chat-text.json"
    );
    const RESPONSES_TO_CHAT_TOOLS: &str = include_str!(
        "../../../testdata/conformance/response/response-cross-up-openai-responses-to-openai-chat-tools.json"
    );
    const CACHE_MESSAGES_TO_CHAT: &str = include_str!(
        "../../../testdata/conformance/response/response-cache-up-anthropic-messages-to-openai-chat.json"
    );
    const CACHE_CHAT_TO_MESSAGES: &str = include_str!(
        "../../../testdata/conformance/response/response-cache-up-openai-chat-to-anthropic-messages.json"
    );
    const CACHE_MESSAGES_SAME: &str = include_str!(
        "../../../testdata/conformance/response/response-cache-up-anthropic-messages-same.json"
    );
    const HTTP_200_ERROR_ENVELOPE: &str =
        include_str!("../../../testdata/conformance/error/error-http200-error-envelope-chat.json");
    const UNMAPPED_FINISH: &str =
        include_str!("../../../testdata/conformance/error/error-unmapped-finish-messages.json");

    #[derive(Debug, PartialEq)]
    struct View {
        model: String,
        text: String,
        finish_reason: String,
        tool_calls: Vec<(String, String, String)>,
        usage: std::collections::BTreeMap<String, u64>,
    }

    #[test]
    fn cross_protocol_response_fixtures_match_the_client_wire_semantics() {
        let cases = [
            (
                Protocol::OpenAiChat,
                Protocol::AnthropicMessages,
                CHAT_TO_MESSAGES_TEXT,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::AnthropicMessages,
                CHAT_TO_MESSAGES_TOOLS,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiResponses,
                CHAT_TO_RESPONSES_TEXT,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::OpenAiResponses,
                CHAT_TO_RESPONSES_TOOLS,
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::OpenAiChat,
                MESSAGES_TO_CHAT_TEXT,
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::OpenAiChat,
                MESSAGES_TO_CHAT_TOOLS,
            ),
            (
                Protocol::OpenAiResponses,
                Protocol::OpenAiChat,
                RESPONSES_TO_CHAT_TEXT,
            ),
            (
                Protocol::OpenAiResponses,
                Protocol::OpenAiChat,
                RESPONSES_TO_CHAT_TOOLS,
            ),
            (
                Protocol::AnthropicMessages,
                Protocol::OpenAiChat,
                CACHE_MESSAGES_TO_CHAT,
            ),
            (
                Protocol::OpenAiChat,
                Protocol::AnthropicMessages,
                CACHE_CHAT_TO_MESSAGES,
            ),
        ];
        for (from, to, fixture) in cases {
            let case: Value = serde_json::from_str(fixture).expect("fixture JSON");
            let body: Value =
                serde_json::from_str(case["upstream_body"].as_str().expect("upstream body"))
                    .expect("upstream JSON");
            let translated = translate_response(from, to, &body).expect("translation succeeds");
            let mut actual = response_view(to, &translated);
            let mut expected = expected_view(&case);
            for (index, expected_call) in expected.tool_calls.iter_mut().enumerate() {
                if expected_call.0.is_empty() {
                    assert!(
                        !actual.tool_calls[index].0.is_empty(),
                        "generated tool call ID is empty"
                    );
                    expected_call.0 = actual.tool_calls[index].0.clone();
                }
            }
            // The fixture asserts the counters it names; a protocol may carry
            // an additional total the fixture does not spell out.
            actual
                .usage
                .retain(|key, _| expected.usage.contains_key(key));
            assert_eq!(
                actual,
                expected,
                "{} ({from:?} -> {to:?})",
                case["id"].as_str().unwrap_or_default()
            );
        }
    }

    #[test]
    fn focused_text_tools_and_reasoning_convert() {
        let chat = json!({
            "id": "chat-1",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "done",
                    "tool_calls": [{
                        "id": "call_a",
                        "type": "function",
                        "function": {"name": "read", "arguments": "{\"path\":\"a\"}"}
                    }]
                },
                "finish_reason": "tool_calls"
            }],
            "usage": {
                "prompt_tokens": 10,
                "completion_tokens": 4,
                "prompt_tokens_details": {"cached_tokens": 2},
                "completion_tokens_details": {"reasoning_tokens": 1}
            }
        });
        let messages =
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat).unwrap();
        assert_eq!(messages["content"][0]["type"], "text");
        assert_eq!(messages["content"][0]["text"], "done");
        assert_eq!(messages["content"][1]["type"], "tool_use");
        assert_eq!(messages["content"][1]["id"], "call_a");
        assert_eq!(messages["content"][1]["input"], json!({"path": "a"}));
        assert_eq!(messages["stop_reason"], "tool_use");
        assert_eq!(messages["usage"]["input_tokens"], 8);
        assert_eq!(messages["usage"]["cache_read_input_tokens"], 2);
        assert_eq!(messages["usage"]["output_tokens"], 4);

        let responses =
            translate_response(Protocol::OpenAiChat, Protocol::OpenAiResponses, &chat).unwrap();
        let output = responses["output"].as_array().unwrap();
        assert_eq!(output[0]["type"], "message");
        assert_eq!(output[0]["content"][0]["text"], "done");
        assert_eq!(output[1]["type"], "function_call");
        assert_eq!(output[1]["call_id"], "call_a");
        assert_eq!(responses["status"], "completed");
        assert_eq!(responses["usage"]["input_tokens"], 10);
        assert_eq!(responses["usage"]["output_tokens"], 4);
        assert_eq!(responses["usage"]["total_tokens"], 14);
        assert_eq!(
            responses["usage"]["output_tokens_details"]["reasoning_tokens"],
            1
        );

        let messages_reasoning = json!({
            "id": "msg-1",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "thinking", "thinking": "plan", "signature": "sig"},
                {"type": "text", "text": "done"}
            ],
            "stop_reason": "end_turn",
            "usage": {"input_tokens": 3, "cache_creation_input_tokens": 1, "cache_read_input_tokens": 1, "output_tokens": 2}
        });
        assert!(
            translate_response(
                Protocol::AnthropicMessages,
                Protocol::OpenAiResponses,
                &messages_reasoning
            )
            .is_err(),
            "a foreign thinking signature must not be stripped into Responses"
        );

        let messages_own = translate_response(
            Protocol::AnthropicMessages,
            Protocol::AnthropicMessages,
            &messages_reasoning,
        )
        .unwrap();
        assert_eq!(messages_own["content"][0]["type"], "thinking");
        assert_eq!(messages_own["content"][0]["signature"], "sig");

        let responses_reasoning = json!({
            "id": "resp-1",
            "object": "response",
            "status": "completed",
            "model": "m",
            "output": [
                {"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "plan"}]},
                {"type": "message", "id": "msg_1", "status": "completed", "role": "assistant",
                 "content": [{"type": "output_text", "text": "done", "annotations": []}]}
            ],
            "usage": {"input_tokens": 3, "output_tokens": 2}
        });
        let responses_to_chat = translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &responses_reasoning,
        )
        .unwrap();
        assert_eq!(
            responses_to_chat["choices"][0]["message"]["reasoning_content"],
            "plan"
        );
        assert_eq!(
            responses_to_chat["choices"][0]["message"]["content"],
            "done"
        );

        let responses_to_messages = translate_response(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &responses_reasoning,
        );
        assert!(
            responses_to_messages.is_err(),
            "a Responses summary has no exact Anthropic thinking spelling"
        );

        let sealed = json!({
            "id": "resp-2",
            "object": "response",
            "status": "completed",
            "model": "m",
            "output": [{"type": "reasoning", "summary": [], "encrypted_content": "ENC"}]
        });
        let sealed_same = translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiResponses,
            &sealed,
        )
        .unwrap();
        assert_eq!(sealed_same["output"][0]["type"], "reasoning");
        assert_eq!(sealed_same["output"][0]["encrypted_content"], "ENC");
        assert!(
            translate_response(
                Protocol::OpenAiResponses,
                Protocol::AnthropicMessages,
                &sealed
            )
            .is_err(),
            "sealed foreign reasoning must not be converted into Messages"
        );
    }

    #[test]
    fn strict_conversion_rejects_foreign_plain_reasoning() {
        let chat = json!({
            "id": "chat-reasoning",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "reasoning_content": "plan", "content": "done"},
                "finish_reason": "stop"
            }]
        });
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat).is_err(),
            "Chat reasoning text has no exact Anthropic thinking spelling"
        );
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::OpenAiResponses, &chat).is_err(),
            "Chat reasoning text has no exact Responses reasoning spelling"
        );
        let chat_same =
            translate_response(Protocol::OpenAiChat, Protocol::OpenAiChat, &chat).unwrap();
        assert_eq!(
            chat_same["choices"][0]["message"]["reasoning_content"],
            "plan"
        );

        let messages = json!({
            "id": "msg-unsigned",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "thinking", "thinking": "unsigned plan"},
                {"type": "text", "text": "done"}
            ],
            "stop_reason": "end_turn"
        });
        assert!(
            translate_response(
                Protocol::AnthropicMessages,
                Protocol::OpenAiResponses,
                &messages
            )
            .is_err(),
            "unsigned Anthropic thinking must not be stripped into Responses"
        );

        let empty_messages = json!({
            "id": "msg-empty-thinking",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "thinking", "thinking": ""},
                {"type": "text", "text": "done"}
            ],
            "stop_reason": "end_turn"
        });
        let responses = translate_response(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &empty_messages,
        )
        .unwrap();
        assert_eq!(
            responses["output"],
            json!([{
                "type": "message",
                "id": "msg_cross_0",
                "status": "completed",
                "role": "assistant",
                "content": [{"type": "output_text", "text": "done", "annotations": []}]
            }])
        );
    }

    #[test]
    fn legacy_chat_function_call_is_rejected() {
        let chat = json!({
            "id": "chat-legacy",
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": null,
                    "function_call": {"name": "read", "arguments": "{}"}
                },
                "finish_reason": "function_call"
            }]
        });
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat).is_err(),
            "the legacy single function_call has no equivalent tool list"
        );
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::OpenAiResponses, &chat).is_err(),
            "the legacy single function_call has no equivalent tool list"
        );
    }

    #[test]
    fn responses_async_and_non_direct_calls_are_rejected() {
        let response = |extra: Value| {
            let mut item = json!({
                "type": "function_call",
                "id": "fc_1",
                "call_id": "call_1",
                "name": "read",
                "arguments": "{}",
                "status": "completed"
            });
            item.as_object_mut()
                .unwrap()
                .extend(extra.as_object().unwrap().clone());
            json!({
                "id": "resp-1",
                "object": "response",
                "status": "completed",
                "model": "m",
                "output": [item]
            })
        };

        for extra in [
            json!({"async": true}),
            json!({"async": "yes"}),
            json!({"async": null}),
            json!({"caller": {"type": "external"}}),
            json!({"caller": {"type": "direct", "extra": 1}}),
            json!({"caller": null}),
        ] {
            assert!(
                translate_response(
                    Protocol::OpenAiResponses,
                    Protocol::OpenAiChat,
                    &response(extra.clone())
                )
                .is_err(),
                "unsupported call metadata must be rejected: {extra}"
            );
        }

        let synchronous = translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &response(json!({"async": false, "caller": {"type": "direct"}})),
        )
        .unwrap();
        assert_eq!(synchronous["choices"][0]["finish_reason"], "tool_calls");
        assert_eq!(
            synchronous["choices"][0]["message"]["tool_calls"][0]["id"],
            "call_1"
        );
    }

    #[test]
    fn unsupported_citations_and_logprobs_are_rejected() {
        let responses_text = |part: Value| {
            json!({
                "id": "resp-1",
                "object": "response",
                "status": "completed",
                "model": "m",
                "output": [{
                    "type": "message",
                    "role": "assistant",
                    "content": [part]
                }]
            })
        };
        assert!(
            translate_response(
                Protocol::OpenAiResponses,
                Protocol::OpenAiChat,
                &responses_text(json!({
                    "type": "output_text",
                    "text": "x",
                    "annotations": [{"type": "url_citation"}]
                }))
            )
            .is_err(),
            "nonempty Responses citations are not convertible"
        );
        assert!(
            translate_response(
                Protocol::OpenAiResponses,
                Protocol::OpenAiChat,
                &responses_text(json!({
                    "type": "output_text",
                    "text": "x",
                    "logprobs": [{"token": "x"}]
                }))
            )
            .is_err(),
            "nonempty Responses logprobs are not convertible"
        );
        translate_response(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &responses_text(json!({
                "type": "output_text",
                "text": "x",
                "annotations": [],
                "logprobs": null
            })),
        )
        .unwrap();

        let chat = json!({
            "model": "m",
            "choices": [{
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "x",
                    "annotations": [{"type": "url_citation"}]
                },
                "finish_reason": "stop"
            }]
        });
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat).is_err(),
            "nonempty Chat message citations are not convertible"
        );

        let messages = json!({
            "id": "msg-1",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [{
                "type": "text",
                "text": "x",
                "citations": [{"type": "char_location"}]
            }],
            "stop_reason": "end_turn"
        });
        assert!(
            translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &messages)
                .is_err(),
            "nonempty Anthropic text citations are not convertible"
        );
    }

    #[test]
    fn responses_text_items_around_tools_have_distinct_ids() {
        let messages = json!({
            "id": "msg-1",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "text", "text": "before"},
                {"type": "tool_use", "id": "call_a", "name": "read", "input": {}},
                {"type": "text", "text": "after"}
            ],
            "stop_reason": "tool_use"
        });
        let responses = translate_response(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &messages,
        )
        .unwrap();
        let output = responses["output"].as_array().unwrap();
        assert_eq!(output.len(), 3);
        assert_eq!(output[0]["type"], "message");
        assert_eq!(output[0]["content"][0]["text"], "before");
        assert_eq!(output[1]["type"], "function_call");
        assert_eq!(output[2]["type"], "message");
        assert_eq!(output[2]["content"][0]["text"], "after");
        let first = output[0]["id"].as_str().unwrap();
        let second = output[2]["id"].as_str().unwrap();
        assert!(!first.is_empty() && !second.is_empty());
        assert_ne!(
            first, second,
            "text items separated by a tool call must not share an item ID"
        );
    }

    #[test]
    fn chat_usage_accepts_the_prompt_cache_hit_alias() {
        let chat = |usage: Value| {
            json!({
                "id": "chat-cache",
                "model": "m",
                "choices": [{
                    "index": 0,
                    "message": {"role": "assistant", "content": "x"},
                    "finish_reason": "stop"
                }],
                "usage": usage
            })
        };
        let alias_only = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat(json!({
                "prompt_tokens": 10,
                "completion_tokens": 2,
                "prompt_cache_hit_tokens": 4
            })),
        )
        .unwrap();
        assert_eq!(
            alias_only["usage"]["input_tokens_details"]["cached_tokens"],
            4
        );
        assert_eq!(alias_only["usage"]["input_tokens"], 10);

        let primary_zero_wins = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiChat,
            &chat(json!({
                "prompt_tokens": 10,
                "completion_tokens": 2,
                "prompt_tokens_details": {"cached_tokens": 0},
                "prompt_cache_hit_tokens": 4
            })),
        )
        .unwrap();
        assert_eq!(
            primary_zero_wins["usage"]["prompt_tokens_details"]["cached_tokens"],
            0
        );

        let unknown_alias = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat(json!({
                "prompt_tokens": 10,
                "completion_tokens": 2,
                "prompt_cache_hit_tokens": null
            })),
        )
        .unwrap();
        assert_eq!(unknown_alias["usage"]["input_tokens"], 10);
        assert!(unknown_alias["usage"].get("input_tokens_details").is_none());

        let invalid_primary = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat(json!({
                "prompt_tokens": 10,
                "completion_tokens": 2,
                "prompt_tokens_details": {"cached_tokens": "bad"},
                "prompt_cache_hit_tokens": 4
            })),
        )
        .unwrap();
        assert!(
            invalid_primary.get("usage").is_none(),
            "invalid primary cache data must not be masked by the alias"
        );

        let alias_exceeds_input = translate_response(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat(json!({
                "prompt_tokens": 10,
                "completion_tokens": 2,
                "prompt_cache_hit_tokens": 11
            })),
        )
        .unwrap();
        assert!(
            alias_exceeds_input.get("usage").is_none(),
            "an inconsistent cache counter keeps usage unknown, never zero"
        );
    }

    #[test]
    fn messages_and_responses_exchange_text_and_tools() {
        let messages = json!({
            "id": "msg-1",
            "type": "message",
            "role": "assistant",
            "model": "m",
            "content": [
                {"type": "text", "text": "done"},
                {"type": "tool_use", "id": "call_a", "name": "read", "input": {"path": "a"}}
            ],
            "stop_reason": "tool_use",
            "stop_sequence": null,
            "usage": {"input_tokens": 2, "cache_creation_input_tokens": 1, "cache_read_input_tokens": 1, "output_tokens": 2}
        });
        let responses = translate_response(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &messages,
        )
        .unwrap();
        let output = responses["output"].as_array().unwrap();
        assert_eq!(output[0]["type"], "message");
        assert_eq!(output[0]["content"][0]["type"], "output_text");
        assert_eq!(output[0]["content"][0]["text"], "done");
        assert_eq!(output[1]["type"], "function_call");
        assert_eq!(output[1]["call_id"], "call_a");
        assert_eq!(output[1]["name"], "read");
        assert_eq!(output[1]["arguments"], "{\"path\":\"a\"}");
        assert_eq!(responses["status"], "completed");
        assert_eq!(responses["usage"]["input_tokens"], 4);
        assert_eq!(
            responses["usage"]["input_tokens_details"]["cached_tokens"],
            1
        );
        assert_eq!(responses["usage"]["total_tokens"], 6);

        let messages = translate_response(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &responses,
        )
        .unwrap();
        assert_eq!(messages["content"][0]["type"], "text");
        assert_eq!(messages["content"][1]["type"], "tool_use");
        assert_eq!(messages["content"][1]["id"], "call_a");
        assert_eq!(messages["content"][1]["name"], "read");
        assert_eq!(messages["content"][1]["input"], json!({"path": "a"}));
        assert_eq!(messages["stop_reason"], "tool_use");
    }

    #[test]
    fn unknown_finish_reasons_are_errors() {
        let messages: Value = serde_json::from_str(UNMAPPED_FINISH).unwrap();
        let body: Value =
            serde_json::from_str(messages["upstream_body"].as_str().unwrap()).unwrap();
        assert!(
            translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &body).is_err()
        );

        let chat = json!({
            "model": "m",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "x"}, "finish_reason": "sparkle"}]
        });
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat).is_err()
        );

        let responses = json!({
            "id": "r",
            "object": "response",
            "status": "incomplete",
            "incomplete_details": {"reason": "wat"},
            "model": "m",
            "output": []
        });
        assert!(
            translate_response(Protocol::OpenAiResponses, Protocol::OpenAiChat, &responses)
                .is_err()
        );
    }

    #[test]
    fn cache_usage_crosses_as_inclusive_input() {
        let source: Value = serde_json::from_str(CACHE_MESSAGES_SAME).unwrap();
        let body: Value = serde_json::from_str(source["upstream_body"].as_str().unwrap()).unwrap();
        let chat =
            translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &body).unwrap();
        assert_eq!(chat["usage"]["prompt_tokens"], 20);
        assert_eq!(chat["usage"]["prompt_tokens_details"]["cached_tokens"], 5);
        assert_eq!(chat["usage"]["completion_tokens"], 9);
        assert_eq!(chat["usage"]["total_tokens"], 29);

        let responses = translate_response(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &body,
        )
        .unwrap();
        assert_eq!(responses["usage"]["input_tokens"], 20);
        assert_eq!(
            responses["usage"]["input_tokens_details"]["cached_tokens"],
            5
        );
        assert_eq!(responses["usage"]["output_tokens"], 9);
        assert_eq!(responses["usage"]["total_tokens"], 29);

        let messages = translate_response(
            Protocol::AnthropicMessages,
            Protocol::AnthropicMessages,
            &body,
        )
        .unwrap();
        assert_eq!(messages["usage"]["input_tokens"], 12);
        assert_eq!(messages["usage"]["cache_creation_input_tokens"], 3);
        assert_eq!(messages["usage"]["cache_read_input_tokens"], 5);
        assert_eq!(messages["usage"]["output_tokens"], 9);
    }

    #[test]
    fn finish_reasons_map_to_each_target_wire() {
        let chat_length = json!({
            "model": "m",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "x"}, "finish_reason": "length"}]
        });
        let messages = translate_response(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &chat_length,
        )
        .unwrap();
        assert_eq!(messages["stop_reason"], "max_tokens");

        let responses = translate_response(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &messages,
        )
        .unwrap();
        assert_eq!(responses["status"], "incomplete");
        assert_eq!(
            responses["incomplete_details"]["reason"],
            "max_output_tokens"
        );

        let chat_filter = json!({
            "model": "m",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "x"}, "finish_reason": "content_filter"}]
        });
        let messages = translate_response(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &chat_filter,
        )
        .unwrap();
        assert_eq!(messages["stop_reason"], "refusal");

        let chat = translate_response(Protocol::AnthropicMessages, Protocol::OpenAiChat, &messages)
            .unwrap();
        assert_eq!(chat["choices"][0]["finish_reason"], "content_filter");
    }

    #[test]
    fn upstream_error_envelopes_are_not_successes() {
        let case: Value = serde_json::from_str(HTTP_200_ERROR_ENVELOPE).unwrap();
        let body: Value = serde_json::from_str(case["upstream_body"].as_str().unwrap()).unwrap();
        assert!(
            translate_response(Protocol::OpenAiChat, Protocol::AnthropicMessages, &body).is_err()
        );
    }

    fn expected_view(case: &Value) -> View {
        let expected = &case["expect"]["response"];
        let usage = expected["usage"]
            .as_object()
            .map(|usage| {
                usage
                    .iter()
                    .filter_map(|(key, value)| value.as_u64().map(|value| (key.clone(), value)))
                    .collect()
            })
            .unwrap_or_default();
        let tool_calls = expected["tool_calls"]
            .as_array()
            .map(|calls| {
                calls
                    .iter()
                    .map(|call| {
                        (
                            call["id"].as_str().unwrap_or_default().to_string(),
                            call["name"].as_str().unwrap_or_default().to_string(),
                            compact_arguments(&call["arguments"]),
                        )
                    })
                    .collect()
            })
            .unwrap_or_default();
        View {
            model: expected["model"].as_str().unwrap_or_default().to_string(),
            text: expected["text"].as_str().unwrap_or_default().to_string(),
            finish_reason: expected["finish_reason"]
                .as_str()
                .unwrap_or_default()
                .to_string(),
            tool_calls,
            usage,
        }
    }

    fn response_view(protocol: Protocol, body: &Value) -> View {
        let mut view = View {
            model: body["model"].as_str().unwrap_or_default().to_string(),
            text: String::new(),
            finish_reason: String::new(),
            tool_calls: Vec::new(),
            usage: std::collections::BTreeMap::new(),
        };
        match protocol {
            Protocol::OpenAiChat => {
                let choice = &body["choices"][0];
                let message = &choice["message"];
                view.text = message["content"].as_str().unwrap_or_default().to_string();
                if let Some(calls) = message["tool_calls"].as_array() {
                    view.tool_calls = calls
                        .iter()
                        .map(|call| {
                            (
                                call["id"].as_str().unwrap_or_default().to_string(),
                                call["function"]["name"]
                                    .as_str()
                                    .unwrap_or_default()
                                    .to_string(),
                                call["function"]["arguments"]
                                    .as_str()
                                    .unwrap_or_default()
                                    .to_string(),
                            )
                        })
                        .collect();
                }
                view.finish_reason = choice["finish_reason"]
                    .as_str()
                    .unwrap_or_default()
                    .to_string();
                let usage = &body["usage"];
                insert_count(&mut view.usage, "input", &usage["prompt_tokens"]);
                insert_count(
                    &mut view.usage,
                    "cached",
                    &usage["prompt_tokens_details"]["cached_tokens"],
                );
                insert_count(&mut view.usage, "output", &usage["completion_tokens"]);
                insert_count(
                    &mut view.usage,
                    "reasoning",
                    &usage["completion_tokens_details"]["reasoning_tokens"],
                );
                insert_count(&mut view.usage, "total", &usage["total_tokens"]);
            }
            Protocol::OpenAiResponses => {
                if let Some(output) = body["output"].as_array() {
                    for item in output {
                        match item["type"].as_str() {
                            Some("message") => {
                                if let Some(content) = item["content"].as_array() {
                                    for part in content {
                                        view.text
                                            .push_str(part["text"].as_str().unwrap_or_default());
                                        if part["type"] == "refusal" {
                                            view.text.push_str(
                                                part["refusal"].as_str().unwrap_or_default(),
                                            );
                                        }
                                    }
                                }
                            }
                            Some("function_call") => {
                                view.tool_calls.push((
                                    item["call_id"].as_str().unwrap_or_default().to_string(),
                                    item["name"].as_str().unwrap_or_default().to_string(),
                                    item["arguments"].as_str().unwrap_or_default().to_string(),
                                ));
                            }
                            _ => {}
                        }
                    }
                }
                view.finish_reason = body["status"].as_str().unwrap_or_default().to_string();
                let usage = &body["usage"];
                insert_count(&mut view.usage, "input", &usage["input_tokens"]);
                insert_count(
                    &mut view.usage,
                    "cached",
                    &usage["input_tokens_details"]["cached_tokens"],
                );
                insert_count(&mut view.usage, "output", &usage["output_tokens"]);
                insert_count(
                    &mut view.usage,
                    "reasoning",
                    &usage["output_tokens_details"]["reasoning_tokens"],
                );
                insert_count(&mut view.usage, "total", &usage["total_tokens"]);
            }
            Protocol::AnthropicMessages => {
                if let Some(content) = body["content"].as_array() {
                    for block in content {
                        match block["type"].as_str() {
                            Some("text") => {
                                view.text
                                    .push_str(block["text"].as_str().unwrap_or_default());
                            }
                            Some("tool_use") => {
                                view.tool_calls.push((
                                    block["id"].as_str().unwrap_or_default().to_string(),
                                    block["name"].as_str().unwrap_or_default().to_string(),
                                    compact_arguments(&block["input"]),
                                ));
                            }
                            _ => {}
                        }
                    }
                }
                view.finish_reason = body["stop_reason"].as_str().unwrap_or_default().to_string();
                let usage = &body["usage"];
                insert_count(&mut view.usage, "input", &usage["input_tokens"]);
                insert_count(&mut view.usage, "cached", &usage["cache_read_input_tokens"]);
                insert_count(
                    &mut view.usage,
                    "cache_write",
                    &usage["cache_creation_input_tokens"],
                );
                insert_count(&mut view.usage, "output", &usage["output_tokens"]);
            }
            Protocol::Gemini | Protocol::Ollama => unreachable!(),
        }
        view
    }

    fn insert_count(
        target: &mut std::collections::BTreeMap<String, u64>,
        key: &str,
        value: &Value,
    ) {
        if let Some(value) = value.as_u64() {
            target.insert(key.to_string(), value);
        }
    }

    fn compact_arguments(value: &Value) -> String {
        match value {
            Value::String(text) => text.clone(),
            other => other.to_string(),
        }
    }

    fn gemini_body(parts: Value) -> Value {
        json!({
            "candidates": [{
                "content": {"role": "model", "parts": parts},
                "finishReason": "STOP",
            }],
            "usageMetadata": {
                "promptTokenCount": 1,
                "candidatesTokenCount": 1,
                "thoughtsTokenCount": 0,
            },
        })
    }

    #[test]
    fn gemini_signatures_stay_on_their_visible_or_tool_part() {
        let visible = gemini_body(json!([
            {"text": "visible", "thoughtSignature": "TEXT_SIG"},
        ]));
        let converted = translate_response(Protocol::Gemini, Protocol::Gemini, &visible).unwrap();
        assert_eq!(
            converted["candidates"][0]["content"]["parts"][0],
            json!({"text": "visible", "thoughtSignature": "TEXT_SIG"})
        );

        let tool = gemini_body(json!([{
            "functionCall": {"id": "call_1", "name": "echo", "args": {"text": "hi"}},
            "thoughtSignature": "CALL_SIG",
        }]));
        let converted = translate_response(Protocol::Gemini, Protocol::Gemini, &tool).unwrap();
        let part = &converted["candidates"][0]["content"]["parts"][0];
        assert_eq!(part["functionCall"]["name"], "echo");
        assert_eq!(part["thoughtSignature"], "CALL_SIG");

        let thinking = gemini_body(json!([
            {"text": "hidden", "thought": true, "thoughtSignature": "THINK_SIG"},
        ]));
        let converted = translate_response(Protocol::Gemini, Protocol::Gemini, &thinking).unwrap();
        assert_eq!(
            converted["candidates"][0]["content"]["parts"][0],
            json!({"text": "hidden", "thought": true, "thoughtSignature": "THINK_SIG"})
        );

        for target in [
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            Protocol::Ollama,
        ] {
            let text_error =
                translate_response(Protocol::Gemini, target, &visible).expect_err("text signature");
            assert!(
                text_error.to_string().contains("signature")
                    && text_error.to_string().contains("text"),
                "{target:?}: {text_error}"
            );
            let tool_error =
                translate_response(Protocol::Gemini, target, &tool).expect_err("tool signature");
            assert!(
                tool_error.to_string().contains("signature")
                    && tool_error.to_string().contains("tool"),
                "{target:?}: {tool_error}"
            );
        }
    }
}
