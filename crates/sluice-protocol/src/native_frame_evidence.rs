// SPDX-License-Identifier: Apache-2.0
//! Raw-derived facts for one validated native stream frame.
//!
//! The Go native stream adapter reads four facts from a frame after the
//! protocol decoder accepted it but before restoration or client encoding:
//!
//! - the answer branch that owns non-empty text on this frame;
//! - whether the frame carries tool/non-text output the decoder may drop;
//! - sealed reasoning carried only by a terminal Responses output snapshot;
//! - that the frame is a verified success, authorizing the caller's recovery
//!   evidence.
//!
//! This module ports only those payload reads. It never decodes events,
//! restores privacy, filters already-seen reasoning, injects events, decides
//! an answer-time window or maps a recovery class mask. Those remain caller
//! policy, so an event backend can add these facts without changing any Go
//! decision.
//!
//! The input value must be the exact JSON value that the strict native decoder
//! already validated, including its length bound, duplicate-key check and
//! UTF-8/escape check. Every projected string borrows from that value: there
//! is no second parse, no unseen-item synthesis and no allocation proportional
//! to anything except the already-bounded output items.
//!
//! Two facts intentionally stay unknown rather than becoming zero:
//!
//! - [`NativeFrameEvidence::answer_branch`] is `None` where the Go baseline
//!   returns `-1`. `Some(0)` is the known implicit branch zero.
//! - [`NativeFrameEvidence::terminal_reasoning`] is empty when the frame is
//!   not a terminal Responses snapshot or when the snapshot cannot be decoded
//!   as the Go baseline's typed struct. An item the client never saw is still
//!   reported here; the caller filters it and decides whether to inject.

use serde_json::{Map, Value};

use crate::protocol::Protocol;

/// Source context the decoder already established for one validated frame.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct NativeFrameContext<'a> {
    /// The frozen source protocol selected by saved provider configuration.
    pub protocol: Protocol,
    /// The SSE event name observed for the frame, when the transport carried
    /// one. Chat, Gemini and Ollama frames are untyped and normally have none.
    /// It is echoed unchanged; this module does not use it to choose a shape.
    pub event: Option<&'a str>,
    /// Whether the source decoder marked this frame terminal.
    pub terminal: bool,
}

/// One terminal-only sealed reasoning item, in source order.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct TerminalReasoning<'a> {
    /// The original Responses reasoning item id.
    pub id: &'a str,
    /// The item's zero-based index in the terminal output array.
    pub item_index: u64,
    /// The exact `encrypted_content` value.
    pub encrypted_content: &'a str,
    /// The protocol that owns the sealed value. Always
    /// [`Protocol::OpenAiResponses`] today.
    pub origin: Protocol,
}

/// Raw-derived facts for one validated frame.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct NativeFrameEvidence<'a> {
    /// The frozen source protocol, echoed from the context.
    pub protocol: Protocol,
    /// The source SSE event name, echoed unchanged from the context.
    pub event: Option<&'a str>,
    /// The payload's own event discriminator (`type`) for Messages and
    /// Responses. Chat, Gemini and Ollama frames are untyped, so this is
    /// `None`. The caller still decides the event shape.
    pub source_event: Option<&'a str>,
    /// The answer owner of this frame. `None` is unknown (the Go baseline's
    /// `-1`); `Some(0)` is the known implicit branch zero. Messages and Ollama
    /// are sequential segments of one answer, so they always return `Some(0)`.
    pub answer_branch: Option<i64>,
    /// Tool/non-text output that the native decoder may drop, including an
    /// empty tool-argument fragment. It is a conservative frame-level marker:
    /// the caller rejects the answer window even when no event carried it.
    pub dropped_tool: bool,
    /// Sealed reasoning carried only by a terminal Responses output snapshot.
    /// Items are not filtered against already-seen reasoning. The caller
    /// decides whether to synthesize an event for each, so an item the client
    /// never saw is never injected by this module.
    pub terminal_reasoning: Vec<TerminalReasoning<'a>>,
    /// The frame is one strict-decoder-verified success payload. The existing
    /// classifier's production rule set is empty, so the caller records its
    /// ordinary candidate coverage. Vendor rule overlays and the finite class
    /// mask remain caller policy; this module never invents them.
    pub recovered: bool,
}

/// Project the raw-derived facts of one validated native stream frame.
///
/// The caller must pass a value produced from a frame that its strict native
/// decoder already accepted. This function performs the same bounded member
/// reads as the Go facts adapter and never fails: a shape the baseline treats
/// as "no fact" yields the corresponding default (`None`, `false` or empty).
///
/// Do not call this for a decoder-synthesized EOF terminal frame that carries
/// no native payload. The Go facts adapter leaves such a frame at its zero
/// state (`Recovered` false, every answer branch unknown, no terminal
/// reasoning); there is no JSON value to project.
pub fn project_native_frame<'a>(
    value: &'a Value,
    context: NativeFrameContext<'a>,
) -> NativeFrameEvidence<'a> {
    NativeFrameEvidence {
        protocol: context.protocol,
        event: context.event,
        source_event: source_event(context.protocol, value),
        answer_branch: answer_branch(context.protocol, value),
        dropped_tool: dropped_tool(context.protocol, value),
        terminal_reasoning: terminal_reasoning(context.protocol, value, context.terminal),
        recovered: true,
    }
}

fn object(value: &Value) -> Option<&Map<String, Value>> {
    value.as_object()
}

fn string_member<'a>(object: &'a Map<String, Value>, key: &str) -> &'a str {
    object.get(key).and_then(Value::as_str).unwrap_or("")
}

fn non_null<'a>(object: &'a Map<String, Value>, key: &str) -> Option<&'a Value> {
    object.get(key).filter(|value| !value.is_null())
}

/// The Go baseline's `answerBranchIndex`: a missing member is the implicit
/// branch zero only when `omitted_zero` applies; an explicit null, a negative
/// index, a non-integer or any other type is unknown.
fn branch_index(raw: Option<&Value>, omitted_zero: bool) -> Option<i64> {
    match raw {
        None => omitted_zero.then_some(0),
        Some(Value::Null) => None,
        Some(Value::Number(number)) => number.as_i64().filter(|index| *index >= 0),
        Some(_) => None,
    }
}

/// Read the single Chat choice / Gemini candidate that owns this frame's
/// answer. The Go decode rejects a non-object array element, but every
/// outcome other than exactly one object is already unknown, so no allocation
/// or full-array validation is needed here.
fn chat_or_gemini_branch(top: &Map<String, Value>, key: &str) -> Option<i64> {
    let items = match top.get(key)? {
        Value::Array(items) => items,
        // An explicit null decodes as an empty slice; every other non-array
        // fails the Go decode. Both yield unknown.
        _ => return None,
    };
    if items.len() != 1 {
        return None;
    }
    // A null or non-object single element is not the one decoded map.
    let Value::Object(branch) = &items[0] else {
        return None;
    };
    branch_index(branch.get("index"), true)
}

fn answer_branch(protocol: Protocol, value: &Value) -> Option<i64> {
    match protocol {
        // Anthropic blocks and Ollama messages are sequential segments of one
        // answer, so the Go baseline names branch zero even for an unusable
        // shape.
        Protocol::AnthropicMessages | Protocol::Ollama => Some(0),
        Protocol::OpenAiChat => object(value).and_then(|top| chat_or_gemini_branch(top, "choices")),
        Protocol::Gemini => object(value).and_then(|top| chat_or_gemini_branch(top, "candidates")),
        Protocol::OpenAiResponses => {
            object(value).and_then(|top| branch_index(top.get("output_index"), false))
        }
    }
}

fn source_event(protocol: Protocol, value: &Value) -> Option<&str> {
    match protocol {
        Protocol::AnthropicMessages | Protocol::OpenAiResponses => object(value)
            .map(|top| string_member(top, "type"))
            .filter(|kind| !kind.is_empty()),
        // Chat, Gemini and Ollama streams are untyped; `object` is not an
        // event name and must not be projected as one.
        Protocol::OpenAiChat | Protocol::Gemini | Protocol::Ollama => None,
    }
}

fn chat_delta_has_non_text(delta: &Map<String, Value>) -> bool {
    if delta.get("audio").is_some_and(|value| !value.is_null()) {
        return true;
    }
    if delta
        .get("function_call")
        .is_some_and(|value| !value.is_null())
    {
        return true;
    }
    match non_null(delta, "tool_calls") {
        Some(Value::Array(calls)) => !calls.is_empty(),
        // A non-null `tool_calls` that is not an array fails the Go decode and
        // is therefore treated as an unsupported non-text shape.
        Some(_) => true,
        None => false,
    }
}

fn chat_dropped_tool(top: &Map<String, Value>) -> bool {
    let items = match top.get("choices") {
        Some(Value::Array(items)) => items,
        // Missing, explicit null or a non-array shape establishes nothing.
        _ => return false,
    };
    // The Go array decode fails as a whole before any choice is inspected, so
    // one bad element suppresses a tool marker in every other element.
    if items
        .iter()
        .any(|item| !matches!(item, Value::Object(_) | Value::Null))
    {
        return false;
    }
    for item in items {
        let Value::Object(choice) = item else {
            continue;
        };
        let Some(Value::Object(delta)) = choice.get("delta") else {
            // A missing/non-object delta fails the Go decode; an explicit null
            // decodes as an empty map and establishes nothing.
            continue;
        };
        if chat_delta_has_non_text(delta) {
            return true;
        }
    }
    false
}

fn messages_dropped_tool(top: &Map<String, Value>) -> bool {
    if string_member(top, "type") != "content_block_delta" {
        return false;
    }
    match top.get("delta") {
        Some(Value::Object(delta)) => string_member(delta, "type") == "input_json_delta",
        _ => false,
    }
}

/// The Go baseline's response-output item support check. Only known
/// text/reasoning items are supported, so a completed response that introduces
/// a new non-text type is still detected as dropped output.
fn responses_answer_item_supported(item: &Value) -> bool {
    let Some(item) = item.as_object() else {
        return false;
    };
    let kind = string_member(item, "type");
    if kind != "message" && kind != "reasoning" {
        return false;
    }
    for key in ["content", "summary"] {
        let Some(raw) = item.get(key) else {
            continue;
        };
        if raw.is_null() {
            return false;
        }
        let Some(parts) = raw.as_array() else {
            return false;
        };
        for part in parts {
            let Some(part) = part.as_object() else {
                return false;
            };
            let part_type = string_member(part, "type");
            let text_key = if kind == "message" {
                if part_type == "refusal" {
                    "refusal"
                } else if part_type == "output_text" {
                    "text"
                } else {
                    return false;
                }
            } else if matches!(part_type, "summary_text" | "reasoning_text" | "text") {
                "text"
            } else {
                return false;
            };
            let Some(text) = part.get(text_key) else {
                return false;
            };
            if !text.is_string() {
                return false;
            }
        }
    }
    true
}

fn responses_dropped_tool(top: &Map<String, Value>) -> bool {
    if string_member(top, "type").starts_with("response.function_call_arguments.") {
        return true;
    }
    if let Some(item) = top.get("item") {
        if !responses_answer_item_supported(item) {
            return true;
        }
    }
    if let Some(Value::Object(response)) = top.get("response") {
        if let Some(output) = response.get("output") {
            let Some(items) = output.as_array() else {
                return true;
            };
            for item in items {
                if !responses_answer_item_supported(item) {
                    return true;
                }
            }
        }
    }
    false
}

fn dropped_tool(protocol: Protocol, value: &Value) -> bool {
    let Some(top) = object(value) else {
        return false;
    };
    match protocol {
        Protocol::OpenAiChat => chat_dropped_tool(top),
        Protocol::AnthropicMessages => messages_dropped_tool(top),
        Protocol::OpenAiResponses => responses_dropped_tool(top),
        // Gemini and Ollama emit an event or reject each non-text envelope
        // themselves; the Go baseline has no dropped-tool raw fact for them.
        Protocol::Gemini | Protocol::Ollama => false,
    }
}

/// Decode one string-typed struct member the way Go unmarshals into a `string`
/// field: an absent member and an explicit null both leave it empty, while every
/// other non-string type fails the whole struct decode.
fn struct_string<'a>(object: &'a Map<String, Value>, key: &str) -> Result<&'a str, ()> {
    match object.get(key) {
        None | Some(Value::Null) => Ok(""),
        Some(Value::String(value)) => Ok(value),
        Some(_) => Err(()),
    }
}

fn terminal_reasoning<'a>(
    protocol: Protocol,
    value: &'a Value,
    terminal: bool,
) -> Vec<TerminalReasoning<'a>> {
    if !terminal || protocol != Protocol::OpenAiResponses {
        return Vec::new();
    }
    let Some(top) = value.as_object() else {
        return Vec::new();
    };
    let response = match top.get("response") {
        None | Some(Value::Null) => return Vec::new(),
        Some(Value::Object(response)) => response,
        Some(_) => return Vec::new(),
    };
    let items = match response.get("output") {
        None | Some(Value::Null) => return Vec::new(),
        Some(Value::Array(items)) => items,
        Some(_) => return Vec::new(),
    };
    let mut out = Vec::new();
    for (index, item) in items.iter().enumerate() {
        let item = match item {
            // A null entry decodes as the zero struct and is skipped.
            Value::Null => continue,
            Value::Object(item) => item,
            // A non-object entry fails the Go slice decode, so no partial
            // snapshot is accepted.
            _ => return Vec::new(),
        };
        let (Ok(kind), Ok(id), Ok(encrypted_content)) = (
            struct_string(item, "type"),
            struct_string(item, "id"),
            struct_string(item, "encrypted_content"),
        ) else {
            return Vec::new();
        };
        if kind != "reasoning" || id.is_empty() || encrypted_content.is_empty() {
            continue;
        }
        out.push(TerminalReasoning {
            id,
            item_index: index as u64,
            encrypted_content,
            origin: Protocol::OpenAiResponses,
        });
    }
    out
}
