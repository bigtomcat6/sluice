// SPDX-License-Identifier: Apache-2.0
//! Validated, same-wire Responses relay. No target encoder is involved.

use std::{borrow::Cow, collections::BTreeMap};

use serde_json::value::RawValue;

use crate::adapter::{classify_event, AdapterError, Outcome};
use crate::cross_response::validate_native_responses;
use crate::cross_stream::ResponsesDecoder;
use crate::snapshot::strict_json_value;
use crate::sse::{SseDecoder, SseItem, MAX_SSE_EVENT_BYTES, MAX_SSE_LINE_BYTES};
use crate::Protocol;

const MAX_PENDING_BYTES: usize = 32 << 20;
const DIAGNOSTIC: &str = "input_transformations";

/// Validate a native success response before relaying it. If no private
/// transformation diagnostics need removal, the result borrows the exact
/// input bytes. For observation, interpret the original native representation.
pub fn relay_responses_json(raw: &[u8]) -> Result<Cow<'_, [u8]>, AdapterError> {
    let invalid = || AdapterError::new("invalid native Responses body");
    if raw.len() > MAX_PENDING_BYTES {
        return Err(invalid());
    }
    let text = std::str::from_utf8(raw).map_err(|_| invalid())?;
    let value = strict_json_value(text).map_err(|_| invalid())?;
    validate_native_responses(&value)?;
    Ok(if value.get(DIAGNOSTIC).is_some() {
        Cow::Owned(without_diagnostics(raw, false).ok_or_else(invalid)?)
    } else {
        Cow::Borrowed(raw)
    })
}

/// Native SSE validation over complete upstream records, including their blank
/// line. Successful output is copied from those records, not re-encoded.
/// Comments cannot commit by themselves. The terminal and following non-data
/// records are held until clean EOF so trailing data cannot masquerade as success.
pub struct ResponsesStreamRelay {
    framing: SseDecoder,
    decoder: ResponsesDecoder,
    pending: Vec<u8>,
    terminal: bool,
    failed: bool,
}

impl Default for ResponsesStreamRelay {
    fn default() -> Self {
        Self::new()
    }
}

impl ResponsesStreamRelay {
    pub fn new() -> Self {
        Self {
            framing: SseDecoder::new_relay(),
            decoder: ResponsesDecoder::new(),
            pending: Vec::new(),
            terminal: false,
            failed: false,
        }
    }

    /// Validate one complete raw LF/CRLF-delimited SSE record. `Err` supplies
    /// only a classified cause, never the upstream data; discard the relay.
    pub fn push<'a>(&mut self, raw: &'a [u8]) -> Result<Cow<'a, [u8]>, Outcome> {
        if self.failed {
            return Err(Outcome::UpstreamProtocol);
        }
        let result = self.push_record(raw);
        if result.is_err() {
            self.failed = true;
            self.pending.clear();
        }
        result
    }

    fn push_record<'a>(&mut self, raw: &'a [u8]) -> Result<Cow<'a, [u8]>, Outcome> {
        let mismatch = Outcome::UpstreamProtocol;
        let text = std::str::from_utf8(raw).map_err(|_| mismatch.clone())?;
        if raw.len() > MAX_SSE_EVENT_BYTES || !text.ends_with('\n') {
            return Err(mismatch);
        }
        let mut lines = text.lines().peekable();
        let mut data = false;
        let mut event_field = false;
        let mut framed = false;
        while let Some(line) = lines.next() {
            if line.contains('\r') || line.len() > MAX_SSE_LINE_BYTES {
                return Err(mismatch);
            }
            if line.is_empty() {
                framed = lines.peek().is_none();
                break;
            }
            let field = line.split(':').next().unwrap_or_default();
            data |= field == "data";
            event_field |= field == "event";
        }
        if !framed {
            return Err(mismatch);
        }
        let items = self.framing.feed_ordered(raw);
        let wire = match items.as_slice() {
            [] if !data && !event_field => {
                self.hold(raw)?;
                return Ok(Cow::Borrowed(&[]));
            }
            [SseItem::Event(event)] if !self.terminal => {
                let name = event.event.as_deref().ok_or_else(|| mismatch.clone())?;
                let value = strict_json_value(&event.data).map_err(|_| mismatch.clone())?;
                if value.get("type").and_then(serde_json::Value::as_str) != Some(name) {
                    return Err(mismatch);
                }
                if let Some(outcome) = classify_event(Protocol::OpenAiResponses, &value, Some(name))
                {
                    return Err(outcome);
                }
                if matches!(name, "response.created" | "response.in_progress") {
                    let response = value
                        .get("response")
                        .and_then(serde_json::Value::as_object)
                        .ok_or_else(|| mismatch.clone())?;
                    if ["id", "model"].iter().any(|key| {
                        response
                            .get(*key)
                            .is_some_and(|value| !value.is_string() && !value.is_null())
                    }) {
                        return Err(mismatch);
                    }
                }
                self.terminal = self
                    .decoder
                    .validate_native(name, &value)
                    .map_err(|_| mismatch.clone())?;
                if value.get(DIAGNOSTIC).is_some()
                    || value
                        .get("response")
                        .and_then(|response| response.get(DIAGNOSTIC))
                        .is_some()
                {
                    let mut clean = without_diagnostics(event.data.as_bytes(), true)
                        .ok_or_else(|| mismatch.clone())?;
                    // A RawValue can retain JSON's insignificant line breaks.
                    // Valid JSON strings contain no literal CR/LF, so flatten
                    // only those breaks before writing one SSE data line.
                    for byte in &mut clean {
                        if matches!(*byte, b'\r' | b'\n') {
                            *byte = b' ';
                        }
                    }
                    let rewritten = replace_data_lines(text, &clean);
                    if rewritten.len() > MAX_SSE_EVENT_BYTES || clean.len() + 6 > MAX_SSE_LINE_BYTES
                    {
                        return Err(mismatch);
                    }
                    Cow::Owned(rewritten)
                } else {
                    Cow::Borrowed(raw)
                }
            }
            _ => return Err(mismatch),
        };
        if self.terminal || !self.pending.is_empty() {
            self.hold(&wire)?;
            if self.terminal {
                return Ok(Cow::Borrowed(&[]));
            }
            return Ok(Cow::Owned(std::mem::take(&mut self.pending)));
        }
        Ok(wire)
    }

    fn hold(&mut self, raw: &[u8]) -> Result<(), Outcome> {
        if self.pending.len() + raw.len() > MAX_PENDING_BYTES {
            return Err(Outcome::UpstreamProtocol);
        }
        self.pending.extend_from_slice(raw);
        Ok(())
    }

    /// Release the genuine terminal only after clean EOF. `None` means a
    /// failed or truncated stream. The caller must not call this on read error.
    pub fn finish(self) -> Option<Vec<u8>> {
        (self.terminal && !self.failed).then_some(self.pending)
    }
}

type RawObject = BTreeMap<String, Box<RawValue>>;

fn without_diagnostics(raw: &[u8], stream: bool) -> Option<Vec<u8>> {
    // The strict parser has already rejected duplicate keys. Preserve other
    // members as raw JSON, including encrypted reasoning and opaque IDs.
    let mut top: RawObject = serde_json::from_slice(raw).ok()?;
    top.remove(DIAGNOSTIC);
    if stream {
        if let Some(raw_response) = top.get_mut("response") {
            if let Ok(mut response) = serde_json::from_str::<RawObject>(raw_response.get()) {
                if response.remove(DIAGNOSTIC).is_some() {
                    *raw_response = serde_json::value::to_raw_value(&response).ok()?;
                }
            }
        }
    }
    serde_json::to_vec(&top).ok()
}

fn replace_data_lines(raw: &str, data: &[u8]) -> Vec<u8> {
    let mut out = Vec::new();
    let mut replaced = false;
    for line in raw.split_inclusive('\n') {
        let text = line.trim_end_matches(['\r', '\n']);
        if text == "data" || text.starts_with("data:") {
            if !replaced {
                out.extend_from_slice(b"data: ");
                out.extend_from_slice(data);
                out.extend_from_slice(&line.as_bytes()[text.len()..]);
                replaced = true;
            }
        } else {
            out.extend_from_slice(line.as_bytes());
        }
    }
    out
}
