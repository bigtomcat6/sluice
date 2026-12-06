//! Typed, strictly-shaped format 1 and format 2 fixture cases.
//!
//! The inventory reads only the stable header. This module decodes one fixture
//! that the executing language has decided to replay. Unknown fields, wrong
//! JSON types, missing required fields and format-specific contradictions are
//! rejected before any conversion runs, so a malformed case can never be
//! mistaken for a passing conversion.

use std::collections::BTreeMap;

use crate::inventory::{Entry, Kind};
use crate::json::Json;

#[derive(Debug, Clone)]
pub enum Case {
    Request(RequestCase),
    Response(ResponseCase),
    Error(ErrorCase),
}

impl Case {
    pub fn id(&self) -> &str {
        match self {
            Self::Request(case) => &case.id,
            Self::Response(case) => &case.id,
            Self::Error(case) => &case.id,
        }
    }

    pub fn format(&self) -> u32 {
        match self {
            Self::Request(case) => case.format,
            Self::Response(case) => case.format,
            Self::Error(case) => case.format,
        }
    }

    pub fn protocols(&self) -> Vec<String> {
        match self {
            Self::Request(case) => vec![case.inbound.clone(), case.target.clone()],
            Self::Response(case) => vec![case.upstream.clone(), case.client.clone()],
            Self::Error(case) => vec![case.upstream.clone(), case.client.clone()],
        }
    }
}

#[derive(Debug, Clone)]
pub struct ClientBody {
    /// Bytes handed to the pure converter. An object is re-emitted compactly;
    /// a format-2 error string contributes its decoded bytes, never a JSON
    /// string wrapper.
    pub bytes: Vec<u8>,
    pub value: Option<Json>,
}

#[derive(Debug, Clone)]
pub struct RequestCase {
    pub format: u32,
    pub id: String,
    pub inbound: String,
    pub target: String,
    pub upstream_model: String,
    pub stream: bool,
    pub client_body: ClientBody,
    pub expect_path: String,
    pub expect_headers: Vec<(String, String)>,
    pub absent_headers: Vec<String>,
    pub expect_body: Json,
}

#[derive(Debug, Clone)]
pub struct ResponseCase {
    pub format: u32,
    pub id: String,
    pub upstream: String,
    pub client: String,
    pub upstream_model: String,
    pub stream: bool,
    pub client_body: ClientBody,
    pub upstream_body: String,
    pub expect: ResponseExpect,
}

#[derive(Debug, Clone)]
pub enum ResponseExpect {
    /// Format 1 conversation semantics. The decision runner never replays this
    /// shape; it exists so the same loader inventories both formats.
    Conversation {
        status: u16,
        content_type: String,
        view: ResponseView,
    },
    /// Format 2: one complete client JSON object, compared structurally.
    ExactBody {
        status: u16,
        content_type: String,
        body: Json,
    },
}

#[derive(Debug, Clone, Default)]
pub struct ResponseView {
    pub model: Option<String>,
    pub text: Option<String>,
    pub finish_reason: Option<String>,
    pub tool_calls: Vec<ToolCall>,
    pub usage: Option<UsageExpect>,
    pub terminal: Option<bool>,
}

#[derive(Debug, Clone)]
pub struct ToolCall {
    pub id: String,
    pub name: String,
    pub arguments: String,
}

#[derive(Debug, Clone, Default)]
pub struct UsageExpect {
    pub input: Option<u64>,
    pub cached: Option<u64>,
    pub cache_write: Option<u64>,
    pub output: Option<u64>,
    pub reasoning: Option<u64>,
    pub total: Option<u64>,
}

#[derive(Debug, Clone)]
pub struct ErrorCase {
    pub format: u32,
    pub id: String,
    pub upstream: String,
    pub client: String,
    pub upstream_model: String,
    pub stream: bool,
    pub client_body: ClientBody,
    pub upstream_status: Option<u16>,
    pub upstream_body: Option<String>,
    pub expect: ErrorExpect,
}

#[derive(Debug, Clone)]
pub struct ErrorExpect {
    pub status: u16,
    pub error_code: Option<String>,
    pub error_type: Option<String>,
    pub wire_status: Option<String>,
    pub message_nonempty: bool,
    /// Client-visible prefix delivered before a committed stream failure.
    pub text: Option<String>,
    pub retry_after: Option<String>,
    pub forbidden_substrings: Vec<String>,
    pub stream_error_code: Option<String>,
    pub allow_read_error: bool,
    pub terminal_absent: bool,
    /// Present only on format-2 preflight cases; must be exactly zero.
    pub upstream_sends: Option<u32>,
    /// Exact public diagnostic rendered in the client error envelope.
    pub error_message: Option<String>,
}

pub fn decode(entry: &Entry) -> Result<Case, String> {
    let path = entry.path.display().to_string();
    let value = Json::parse(&entry.raw).map_err(|error| format!("{path}: {error}"))?;
    let members = value
        .as_object()
        .ok_or_else(|| format!("{path}: fixture must be a JSON object"))?;
    let format = require_u32(members, "format", &path)?;
    if format != entry.header.format {
        return Err(format!(
            "{path}: format={format} but the header says {}",
            entry.header.format
        ));
    }
    match entry.header.kind {
        Kind::Request => Ok(Case::Request(decode_request(
            members,
            &entry.header,
            &path,
        )?)),
        Kind::Response => Ok(Case::Response(decode_response(
            members,
            &entry.header,
            &path,
            format,
        )?)),
        Kind::Error => Ok(Case::Error(decode_error(
            members,
            &entry.header,
            &path,
            format,
        )?)),
    }
}

fn decode_request(
    members: &BTreeMap<String, Json>,
    header: &crate::inventory::Header,
    path: &str,
) -> Result<RequestCase, String> {
    check_allowed(
        members,
        &[
            "format",
            "kind",
            "id",
            "description",
            "inbound",
            "target",
            "upstream_model",
            "stream",
            "client_body",
            "expect",
        ],
        path,
    )?;
    check_common(members, header, path)?;
    if header.format != 1 {
        return Err(format!(
            "{path}: request fixtures use format 1, found {}",
            header.format
        ));
    }
    let inbound = require_protocol(members, "inbound", path)?;
    let target = require_protocol(members, "target", path)?;
    let upstream_model = require_nonblank_string(members, "upstream_model", path)?;
    let stream = require_bool(members, "stream", path)?;
    let client_body = decode_client_body(require(members, "client_body", path)?, path, false)?;
    let expect = object(
        require(members, "expect", path)?,
        &format!("{path}: expect"),
        &["path", "headers", "absent_headers", "body"],
    )?;
    let expect_path = require_nonblank_string(expect, "path", &format!("{path}: expect"))?;
    validate_path(&expect_path, path)?;
    let headers_value = require(expect, "headers", &format!("{path}: expect"))?
        .as_object()
        .ok_or_else(|| format!("{path}: expect.headers must be a JSON object"))?;
    if headers_value.is_empty() {
        return Err(format!(
            "{path}: expect.headers must name the important request headers"
        ));
    }
    let mut expect_headers = Vec::new();
    for (name, value) in headers_value {
        validate_header_name(name, path)?;
        let value = value
            .as_str()
            .ok_or_else(|| format!("{path}: header \"{name}\" value must be a string"))?;
        validate_header_value(value, path)?;
        expect_headers.push((name.clone(), value.to_owned()));
    }
    let absent_headers = match expect.get("absent_headers") {
        None => Vec::new(),
        Some(value) => {
            let items = value
                .as_array()
                .ok_or_else(|| format!("{path}: expect.absent_headers must be an array"))?;
            let mut names = Vec::new();
            for item in items {
                let name = item.as_str().ok_or_else(|| {
                    format!("{path}: expect.absent_headers entries must be strings")
                })?;
                validate_header_name(name, path)?;
                names.push(name.to_owned());
            }
            names
        }
    };
    validate_absent_headers(&expect_headers, &absent_headers, path)?;
    let expect_body = decode_body(
        require(expect, "body", &format!("{path}: expect"))?,
        &format!("{path}: expect.body"),
    )?;

    Ok(RequestCase {
        format: header.format,
        id: header.id.clone(),
        inbound,
        target,
        upstream_model,
        stream,
        client_body,
        expect_path,
        expect_headers,
        absent_headers,
        expect_body,
    })
}

fn decode_response(
    members: &BTreeMap<String, Json>,
    header: &crate::inventory::Header,
    path: &str,
    format: u32,
) -> Result<ResponseCase, String> {
    check_allowed(
        members,
        &[
            "format",
            "kind",
            "id",
            "description",
            "upstream",
            "client",
            "upstream_model",
            "stream",
            "client_body",
            "upstream_body",
            "expect",
        ],
        path,
    )?;
    check_common(members, header, path)?;
    if format != 1 && format != 2 {
        return Err(format!("{path}: response format={format} is not 1 or 2"));
    }
    let upstream = require_protocol(members, "upstream", path)?;
    let client = require_protocol(members, "client", path)?;
    let upstream_model = require_nonblank_string(members, "upstream_model", path)?;
    let stream = require_bool(members, "stream", path)?;
    let client_body = decode_client_body(require(members, "client_body", path)?, path, false)?;
    let upstream_body = require_nonblank_string(members, "upstream_body", path)?;
    let expect = object(
        require(members, "expect", path)?,
        &format!("{path}: expect"),
        match format {
            1 => &["status", "content_type", "response", "body"],
            _ => &["status", "content_type", "body", "response"],
        },
    )?;
    let status = require_status(expect, "status", path)?;
    let content_type = require_nonblank_string(expect, "content_type", path)?;

    let expect = if format == 1 {
        if expect.contains_key("body") {
            return Err(format!(
                "{path}: format 1 responses use expect.response, not expect.body"
            ));
        }
        let view = decode_response_view(
            require(expect, "response", &format!("{path}: expect"))?,
            path,
            stream,
        )?;
        ResponseExpect::Conversation {
            status,
            content_type,
            view,
        }
    } else {
        if expect.contains_key("response") {
            return Err(format!(
                "{path}: format 2 responses use expect.body, not expect.response"
            ));
        }
        if stream {
            return Err(format!("{path}: format 2 responses must be non-streaming"));
        }
        let body = require(expect, "body", &format!("{path}: expect"))?
            .as_object()
            .ok_or_else(|| format!("{path}: format 2 expect.body must be a JSON object"))?;
        ResponseExpect::ExactBody {
            status,
            content_type,
            body: Json::Object(body.clone()),
        }
    };

    Ok(ResponseCase {
        format,
        id: header.id.clone(),
        upstream,
        client,
        upstream_model,
        stream,
        client_body,
        upstream_body,
        expect,
    })
}

fn decode_response_view(value: &Json, path: &str, stream: bool) -> Result<ResponseView, String> {
    let members = object(
        value,
        &format!("{path}: expect.response"),
        &[
            "model",
            "text",
            "finish_reason",
            "tool_calls",
            "usage",
            "terminal",
        ],
    )?;
    let model = optional_string(members, "model", path)?;
    let text = optional_string(members, "text", path)?;
    let finish_reason = optional_string(members, "finish_reason", path)?;
    let tool_calls = match members.get("tool_calls") {
        None => Vec::new(),
        Some(value) => {
            let items = value
                .as_array()
                .ok_or_else(|| format!("{path}: expect.response.tool_calls must be an array"))?;
            let mut calls = Vec::new();
            for (index, item) in items.iter().enumerate() {
                let call = object(
                    item,
                    &format!("{path}: expect.response.tool_calls[{index}]"),
                    &["id", "name", "arguments"],
                )?;
                let id = optional_string(call, "id", path)?.unwrap_or_default();
                let name = require_nonblank_string(call, "name", path)?;
                let arguments = require_string(call, "arguments", path)?;
                if !arguments.is_empty() {
                    Json::parse(arguments.as_bytes()).map_err(|error| {
                        format!(
                            "{path}: expect.response.tool_calls[{index}].arguments must be JSON text: {error}"
                        )
                    })?;
                }
                calls.push(ToolCall {
                    id,
                    name,
                    arguments,
                });
            }
            calls
        }
    };
    let usage = match members.get("usage") {
        None => None,
        Some(value) => Some(decode_usage(value, path)?),
    };
    let terminal = match members.get("terminal") {
        None => None,
        Some(value) => Some(
            value
                .as_bool()
                .ok_or_else(|| format!("{path}: expect.response.terminal must be a boolean"))?,
        ),
    };
    if stream && terminal.is_none() {
        return Err(format!(
            "{path}: streaming responses require expect.response.terminal"
        ));
    }
    if !stream && terminal.is_some() {
        return Err(format!(
            "{path}: non-stream responses must not set expect.response.terminal"
        ));
    }
    Ok(ResponseView {
        model,
        text,
        finish_reason,
        tool_calls,
        usage,
        terminal,
    })
}

fn decode_usage(value: &Json, path: &str) -> Result<UsageExpect, String> {
    let members = object(
        value,
        &format!("{path}: expect.response.usage"),
        &[
            "input",
            "cached",
            "cache_write",
            "output",
            "reasoning",
            "total",
        ],
    )?;
    let field = |name: &str| -> Result<Option<u64>, String> {
        match members.get(name) {
            None => Ok(None),
            Some(value) => value.as_u64().map(Some).ok_or_else(|| {
                format!("{path}: expect.response.usage.{name} must be a non-negative integer")
            }),
        }
    };
    Ok(UsageExpect {
        input: field("input")?,
        cached: field("cached")?,
        cache_write: field("cache_write")?,
        output: field("output")?,
        reasoning: field("reasoning")?,
        total: field("total")?,
    })
}

fn decode_error(
    members: &BTreeMap<String, Json>,
    header: &crate::inventory::Header,
    path: &str,
    format: u32,
) -> Result<ErrorCase, String> {
    check_common(members, header, path)?;
    if format != 1 && format != 2 {
        return Err(format!("{path}: error format={format} is not 1 or 2"));
    }
    if format == 1 {
        check_allowed(
            members,
            &[
                "format",
                "kind",
                "id",
                "description",
                "upstream",
                "client",
                "upstream_model",
                "stream",
                "upstream_status",
                "client_body",
                "upstream_body",
                "expect",
            ],
            path,
        )?;
    } else {
        check_allowed(
            members,
            &[
                "format",
                "kind",
                "id",
                "description",
                "upstream",
                "client",
                "upstream_model",
                "stream",
                "client_body",
                "expect",
            ],
            path,
        )?;
        if members.contains_key("upstream_status") || members.contains_key("upstream_body") {
            return Err(format!(
                "{path}: a format 2 preflight case omits upstream_status and upstream_body"
            ));
        }
    }

    let upstream = require_protocol(members, "upstream", path)?;
    let client = require_protocol(members, "client", path)?;
    let upstream_model = require_nonblank_string(members, "upstream_model", path)?;
    let stream = require_bool(members, "stream", path)?;
    let client_body =
        decode_client_body(require(members, "client_body", path)?, path, format == 2)?;
    let (upstream_status, upstream_body) = if format == 1 {
        let status = require(members, "upstream_status", path)?
            .as_u32()
            .ok_or_else(|| format!("{path}: upstream_status must be an integer"))?;
        if !(100..=599).contains(&status) {
            return Err(format!(
                "{path}: upstream_status={status} is not an HTTP status"
            ));
        }
        let body = require_nonblank_string(members, "upstream_body", path)?;
        (Some(status as u16), Some(body))
    } else {
        if stream {
            return Err(format!(
                "{path}: format 2 preflight cases must be non-streaming"
            ));
        }
        (None, None)
    };

    let (allowed, require_exact) = if format == 1 {
        (
            vec![
                "status",
                "text",
                "error_code",
                "error_type",
                "wire_status",
                "message_nonempty",
                "retry_after",
                "forbidden_substrings",
                "stream_error_code",
                "allow_read_error",
                "terminal_absent",
                "upstream_sends",
                "error_message",
            ],
            false,
        )
    } else {
        (
            vec!["status", "error_code", "upstream_sends", "error_message"],
            true,
        )
    };
    let expect = object(
        require(members, "expect", path)?,
        &format!("{path}: expect"),
        &allowed,
    )?;
    let status = require_status(expect, "status", path)?;
    let error_code = optional_string(expect, "error_code", path)?;
    let upstream_sends = match expect.get("upstream_sends") {
        None => None,
        Some(value) => Some(
            value
                .as_u32()
                .ok_or_else(|| format!("{path}: expect.upstream_sends must be an integer"))?,
        ),
    };
    if require_exact {
        let code = error_code.as_deref().ok_or_else(|| {
            format!("{path}: a format 2 preflight case requires expect.error_code")
        })?;
        if code.trim().is_empty() {
            return Err(format!("{path}: expect.error_code must not be blank"));
        }
        if upstream_sends != Some(0) {
            return Err(format!(
                "{path}: a format 2 preflight case requires expect.upstream_sends: 0"
            ));
        }
    } else if upstream_sends.is_some() {
        return Err(format!(
            "{path}: expect.upstream_sends is only valid for a format 2 preflight case"
        ));
    }

    let forbidden_substrings = match expect.get("forbidden_substrings") {
        None => Vec::new(),
        Some(value) => {
            let items = value
                .as_array()
                .ok_or_else(|| format!("{path}: expect.forbidden_substrings must be an array"))?;
            let mut values = Vec::new();
            for item in items {
                let text = item.as_str().ok_or_else(|| {
                    format!("{path}: expect.forbidden_substrings entries must be strings")
                })?;
                if text.is_empty() {
                    return Err(format!(
                        "{path}: expect.forbidden_substrings must not contain an empty string"
                    ));
                }
                values.push(text.to_owned());
            }
            values
        }
    };
    let error_message = optional_string(expect, "error_message", path)?;
    if error_message
        .as_deref()
        .is_some_and(|message| message.trim().is_empty())
    {
        return Err(format!("{path}: expect.error_message must not be blank"));
    }
    let text = optional_string(expect, "text", path)?;
    let allow_read_error = optional_bool(expect, "allow_read_error", path)?.unwrap_or(false);
    if text.is_some() && (!stream || status != 200) {
        return Err(format!(
            "{path}: expect.text requires a committed 200 stream"
        ));
    }
    if allow_read_error && !stream {
        return Err(format!(
            "{path}: allow_read_error is only valid for a committed stream"
        ));
    }
    let message_nonempty = optional_bool(expect, "message_nonempty", path)?.unwrap_or(false);
    let error_type = optional_string(expect, "error_type", path)?;
    let wire_status = optional_string(expect, "wire_status", path)?;
    let stream_error_code = optional_string(expect, "stream_error_code", path)?;
    if (200..300).contains(&status)
        && stream_error_code.is_none()
        && error_type.is_none()
        && wire_status.is_none()
        && !message_nonempty
    {
        return Err(format!(
            "{path}: a 2xx error expectation requires a native stream error assertion"
        ));
    }

    Ok(ErrorCase {
        format,
        id: header.id.clone(),
        upstream,
        client,
        upstream_model,
        stream,
        client_body,
        upstream_status,
        upstream_body,
        expect: ErrorExpect {
            status,
            error_code,
            error_type,
            wire_status,
            message_nonempty,
            text,
            retry_after: optional_string(expect, "retry_after", path)?,
            forbidden_substrings,
            stream_error_code,
            allow_read_error,
            terminal_absent: optional_bool(expect, "terminal_absent", path)?.unwrap_or(false),
            upstream_sends,
            error_message,
        },
    })
}

fn check_common(
    members: &BTreeMap<String, Json>,
    header: &crate::inventory::Header,
    path: &str,
) -> Result<(), String> {
    let kind = require_string(members, "kind", path)?;
    if kind != header.kind.as_str() {
        return Err(format!(
            "{path}: kind=\"{kind}\" but the directory says {}",
            header.kind.as_str()
        ));
    }
    let id = require_string(members, "id", path)?;
    if id != header.id {
        return Err(format!("{path}: id=\"{id}\" differs from the header"));
    }
    let description = require_string(members, "description", path)?;
    if description.trim().is_empty() {
        return Err(format!("{path}: description is required"));
    }
    Ok(())
}

fn check_allowed(
    members: &BTreeMap<String, Json>,
    allowed: &[&str],
    path: &str,
) -> Result<(), String> {
    for key in members.keys() {
        if !allowed.contains(&key.as_str()) {
            return Err(format!("{path}: unknown field \"{key}\""));
        }
    }
    Ok(())
}

fn object<'a>(
    value: &'a Json,
    context: &str,
    allowed: &[&str],
) -> Result<&'a BTreeMap<String, Json>, String> {
    let members = value
        .as_object()
        .ok_or_else(|| format!("{context} must be a JSON object"))?;
    for key in members.keys() {
        if !allowed.contains(&key.as_str()) {
            return Err(format!("{context}: unknown field \"{key}\""));
        }
    }
    Ok(members)
}

fn require<'a>(
    members: &'a BTreeMap<String, Json>,
    key: &str,
    path: &str,
) -> Result<&'a Json, String> {
    members
        .get(key)
        .ok_or_else(|| format!("{path}: missing required field \"{key}\""))
}

fn require_string(
    members: &BTreeMap<String, Json>,
    key: &str,
    path: &str,
) -> Result<String, String> {
    require(members, key, path)?
        .as_str()
        .map(|value| value.to_owned())
        .ok_or_else(|| format!("{path}: field \"{key}\" must be a string"))
}

fn require_nonblank_string(
    members: &BTreeMap<String, Json>,
    key: &str,
    path: &str,
) -> Result<String, String> {
    let value = require_string(members, key, path)?;
    if value.trim().is_empty() {
        return Err(format!("{path}: field \"{key}\" must not be blank"));
    }
    Ok(value)
}

fn optional_string(
    members: &BTreeMap<String, Json>,
    key: &str,
    path: &str,
) -> Result<Option<String>, String> {
    match members.get(key) {
        None => Ok(None),
        Some(value) => value
            .as_str()
            .map(|text| Some(text.to_owned()))
            .ok_or_else(|| format!("{path}: field \"{key}\" must be a string")),
    }
}

fn require_bool(members: &BTreeMap<String, Json>, key: &str, path: &str) -> Result<bool, String> {
    require(members, key, path)?
        .as_bool()
        .ok_or_else(|| format!("{path}: field \"{key}\" must be a boolean"))
}

fn optional_bool(
    members: &BTreeMap<String, Json>,
    key: &str,
    path: &str,
) -> Result<Option<bool>, String> {
    match members.get(key) {
        None => Ok(None),
        Some(value) => value
            .as_bool()
            .map(Some)
            .ok_or_else(|| format!("{path}: field \"{key}\" must be a boolean")),
    }
}

fn require_u32(members: &BTreeMap<String, Json>, key: &str, path: &str) -> Result<u32, String> {
    require(members, key, path)?
        .as_u32()
        .ok_or_else(|| format!("{path}: field \"{key}\" must be a positive integer"))
}

fn require_status(members: &BTreeMap<String, Json>, key: &str, path: &str) -> Result<u16, String> {
    let status = require_u32(members, key, path)?;
    if !(100..=599).contains(&status) {
        return Err(format!(
            "{path}: field \"{key}\"={status} is not an HTTP status"
        ));
    }
    Ok(status as u16)
}

fn require_protocol(
    members: &BTreeMap<String, Json>,
    key: &str,
    path: &str,
) -> Result<String, String> {
    let id = require_string(members, key, path)?;
    if crate::conversation::protocol_from_id(&id).is_some()
        || sluice_decision::Protocol::from_id(&id).is_some()
    {
        return Ok(id);
    }
    Err(format!(
        "{path}: field \"{key}\"=\"{id}\" is not a fixture protocol"
    ))
}

fn decode_client_body(
    value: &Json,
    path: &str,
    allow_raw_string: bool,
) -> Result<ClientBody, String> {
    match value {
        Json::Object(_) | Json::Array(_) => Ok(ClientBody {
            bytes: value.to_bytes(),
            value: Some(value.clone()),
        }),
        Json::String(text) if allow_raw_string => Ok(ClientBody {
            bytes: text.as_bytes().to_vec(),
            value: None,
        }),
        Json::String(_) => Err(format!(
            "{path}: client_body may be a string only in a format 2 preflight case"
        )),
        _ => Err(format!(
            "{path}: client_body must be a JSON object, array, or preflight string"
        )),
    }
}

fn decode_body(value: &Json, context: &str) -> Result<Json, String> {
    match value {
        Json::Object(_) | Json::Array(_) => Ok(value.clone()),
        _ => Err(format!("{context} must be a JSON object or array")),
    }
}

fn validate_path(path_value: &str, path: &str) -> Result<(), String> {
    if !path_value.starts_with('/')
        || path_value.starts_with("//")
        || path_value.contains("://")
        || path_value.contains(['\r', '\n', '\0'])
    {
        return Err(format!(
            "{path}: expect.path=\"{path_value}\" is not a safe relative path"
        ));
    }
    Ok(())
}

fn validate_header_name(name: &str, path: &str) -> Result<(), String> {
    if name.is_empty()
        || !name
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || byte == b'-')
    {
        return Err(format!("{path}: invalid header name \"{name}\""));
    }
    Ok(())
}

fn validate_header_value(value: &str, path: &str) -> Result<(), String> {
    if value.contains(['\r', '\n', '\0']) {
        return Err(format!("{path}: header value contains a control character"));
    }
    if value.contains("://") || value.starts_with("//") {
        return Err(format!("{path}: header value may not contain a URL"));
    }
    Ok(())
}

fn validate_absent_headers(
    present: &[(String, String)],
    absent: &[String],
    path: &str,
) -> Result<(), String> {
    let mut seen = std::collections::BTreeSet::new();
    for name in absent {
        let lower = name.to_ascii_lowercase();
        if !seen.insert(lower.clone()) {
            return Err(format!("{path}: duplicate absent header \"{name}\""));
        }
        if present
            .iter()
            .any(|(present_name, _)| present_name.eq_ignore_ascii_case(name))
        {
            return Err(format!(
                "{path}: header \"{name}\" is both expected and absent"
            ));
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::inventory::{Header, Kind};
    use std::path::PathBuf;

    fn entry(raw: &str, format: u32, kind: Kind, id: &str) -> Entry {
        Entry {
            path: PathBuf::from(format!("{id}.json")),
            directory_kind: kind,
            header: Header {
                format,
                kind,
                id: id.to_owned(),
                description: "test".to_owned(),
            },
            raw: raw.as_bytes().to_vec(),
        }
    }

    #[test]
    fn rejects_unknown_fields_and_missing_shape() {
        let raw = r#"{"format":1,"kind":"request","id":"a","description":"d","inbound":"system-one","target":"system-one","upstream_model":"m","stream":false,"client_body":{},"expect":{"path":"/v1/systemone","headers":{"A":"b"},"body":{}},"extra":1}"#;
        let error = decode(&entry(raw, 1, Kind::Request, "a")).unwrap_err();
        assert!(error.contains("unknown field \"extra\""));
    }

    #[test]
    fn format_two_preflight_requires_zero_sends() {
        let raw = r#"{"format":2,"kind":"error","id":"a","description":"d","upstream":"system-one","client":"openai-decisions","upstream_model":"m","stream":false,"client_body":{},"expect":{"status":400,"error_code":"invalid_body","upstream_sends":1}}"#;
        let error = decode(&entry(raw, 2, Kind::Error, "a")).unwrap_err();
        assert!(error.contains("upstream_sends"));
    }
}
