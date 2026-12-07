// SPDX-License-Identifier: Apache-2.0
//! Protocol-aware usage extraction from upstream JSON and stream events.
//!
//! Only exact, non-negative JSON integers are measurements. A field that was
//! absent stays absent; a field the provider supplied with a negative, fractional,
//! string, boolean or out-of-range value is marked `invalid`, so merging cannot
//! turn "the provider said something unusable" into "the provider said nothing".
//! Settlement treats both as not billable and falls back to the attempt estimate,
//! but the audit can tell which happened.

use serde_json::Value;

use crate::protocol::Protocol;

pub mod native;

/// Per-field validity flags. A field may be absent (`false` here and `None` in
/// [`Usage`]), valid (`Some` here and a value in [`Usage`]), or invalid (`true`
/// here and no usable value).
#[derive(Default, Clone, Copy, Debug, PartialEq, Eq)]
pub struct UsageInvalid {
    pub input: bool,
    pub output: bool,
    pub cached_read: bool,
    pub cache_write: bool,
}

impl UsageInvalid {
    pub fn any(self) -> bool {
        self.input || self.output || self.cached_read || self.cache_write
    }
}

#[derive(Default, Clone, Copy, Debug, PartialEq, Eq)]
pub struct Usage {
    pub input: Option<u64>,
    pub output: Option<u64>,
    pub cached_read: Option<u64>,
    pub cache_write: Option<u64>,
    /// Fields the upstream supplied but that were not exact non-negative
    /// integers (or whose aggregate overflowed). Kept separate from absence so
    /// a later merge cannot erase the invalidity.
    pub invalid: UsageInvalid,
    /// Set when an upstream measurement was implausible (over the attempt
    /// bound, nonsensical cache counters, or impossible zero) and the ledger
    /// fell back to an estimate. The charged values then come from the
    /// estimate; the flag survives merging so a stream cannot hide an earlier
    /// suspicion.
    pub suspect: bool,
    /// Set by [`AttemptSettlement`](crate::AttemptSettlement)'s fallback when
    /// the provider supplied no usable final measurement. The audit records
    /// this as pending review instead of silently billing an estimate as if it
    /// were measured.
    pub missing: bool,
}

impl Usage {
    pub fn is_empty(&self) -> bool {
        self.input.is_none()
            && self.output.is_none()
            && self.cached_read.is_none()
            && self.cache_write.is_none()
            && !self.invalid.any()
    }

    /// Both billable fields are present, exact and valid. Cache counters do not
    /// affect the billable total (`input` already includes them), but an
    /// invalid cache counter means the measurement cannot be trusted.
    pub fn is_valid_complete(&self) -> bool {
        self.input.is_some() && self.output.is_some() && !self.invalid.any()
    }

    pub fn has_invalid(&self) -> bool {
        self.invalid.any()
    }

    /// Mark every present measurement as suspect and return it unchanged, so
    /// the caller can settle an estimate while keeping the upstream numbers
    /// for diagnostics.
    pub fn suspect(mut self) -> Self {
        self.suspect = true;
        self
    }

    /// Merge fields present in `from` over `self`. A missing value never erases
    /// a known one or an invalid marker. A later valid value replaces an
    /// earlier invalid marker for the same field, which is how a cumulative
    /// `message_delta` supersedes a provisional `message_start` reading.
    pub fn merge(&mut self, from: Usage) {
        merge_field(
            &mut self.input,
            &mut self.invalid.input,
            from.input,
            from.invalid.input,
        );
        merge_field(
            &mut self.output,
            &mut self.invalid.output,
            from.output,
            from.invalid.output,
        );
        merge_field(
            &mut self.cached_read,
            &mut self.invalid.cached_read,
            from.cached_read,
            from.invalid.cached_read,
        );
        merge_field(
            &mut self.cache_write,
            &mut self.invalid.cache_write,
            from.cache_write,
            from.invalid.cache_write,
        );
        self.suspect |= from.suspect;
        self.missing |= from.missing;
    }
}

fn merge_field(
    current: &mut Option<u64>,
    current_invalid: &mut bool,
    incoming: Option<u64>,
    incoming_invalid: bool,
) {
    if incoming_invalid {
        *current = None;
        *current_invalid = true;
    } else if let Some(value) = incoming {
        *current = Some(value);
        *current_invalid = false;
    }
}

/// One parsed counter. `Absent` and `Invalid` are deliberately distinct.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Parsed {
    Absent,
    Invalid,
    Valid(u64),
}

impl Parsed {
    fn value(self) -> Option<u64> {
        match self {
            Parsed::Valid(value) => Some(value),
            _ => None,
        }
    }

    fn is_invalid(self) -> bool {
        matches!(self, Parsed::Invalid)
    }

    fn is_absent(self) -> bool {
        matches!(self, Parsed::Absent)
    }
}

/// Usage carried by one non-stream body.
pub fn usage_from_value(protocol: Protocol, value: &Value) -> Option<Usage> {
    match protocol {
        Protocol::OpenAiChat => parse_chat_usage(value),
        Protocol::AnthropicMessages => parse_messages_usage(value),
        Protocol::OpenAiResponses => parse_responses_usage(value),
        Protocol::Gemini => parse_gemini_usage(value),
        Protocol::Ollama => parse_ollama_usage(value),
    }
}

/// Usage carried by one SSE event.
pub fn usage_from_event(protocol: Protocol, value: &Value, event: Option<&str>) -> Option<Usage> {
    match protocol {
        Protocol::AnthropicMessages => {
            let kind = event_kind(event, value);
            match kind.as_str() {
                "message_start" => parse_messages_usage(value),
                "message_delta" => value.get("usage").and_then(messages_delta_usage),
                _ => None,
            }
        }
        Protocol::OpenAiResponses => {
            let kind = event_kind(event, value);
            if matches!(
                kind.as_str(),
                "response.completed" | "response.incomplete" | "response.failed"
            ) {
                value
                    .get("response")
                    .and_then(parse_responses_usage)
                    .or_else(|| parse_responses_usage(value))
            } else {
                None
            }
        }
        Protocol::OpenAiChat => parse_chat_usage(value),
        Protocol::Gemini => parse_gemini_usage(value),
        Protocol::Ollama => None,
    }
}

fn event_kind(event: Option<&str>, value: &Value) -> String {
    event
        .map(str::to_string)
        .or_else(|| {
            value
                .get("type")
                .and_then(Value::as_str)
                .map(str::to_string)
        })
        .unwrap_or_default()
}

fn parse_chat_usage(value: &Value) -> Option<Usage> {
    let usage = value.get("usage")?;
    if usage.is_null() {
        return None;
    }
    let prompt = usage_u64(usage, "prompt_tokens");
    let completion = usage_u64(usage, "completion_tokens");
    let nested_cached = usage
        .get("prompt_tokens_details")
        .map(|details| usage_u64(details, "cached_tokens"))
        .unwrap_or(Parsed::Absent);
    // OpenAI-compatible servers occasionally surface the Anthropic cache fields
    // on Chat bodies; prompt_tokens is inclusive there too, so these are only
    // reported as separate counters.
    let cache_write = usage_u64(usage, "cache_creation_input_tokens");
    let direct_cached = usage_u64(usage, "cache_read_input_tokens");
    let cached = match (nested_cached, direct_cached) {
        (Parsed::Invalid, _) | (_, Parsed::Invalid) => Parsed::Invalid,
        (Parsed::Absent, flat) => flat,
        (nested, _) => nested,
    };
    let invalid = UsageInvalid {
        input: !usage.is_object() || prompt.is_invalid(),
        output: !usage.is_object() || completion.is_invalid(),
        cached_read: cached.is_invalid(),
        cache_write: cache_write.is_invalid(),
    };
    Some(Usage {
        input: prompt.value(),
        output: completion.value(),
        cached_read: cached.value(),
        cache_write: cache_write.value(),
        invalid,
        suspect: false,
        missing: false,
    })
}

fn parse_messages_usage(value: &Value) -> Option<Usage> {
    let usage = value
        .get("usage")
        .or_else(|| value.get("message").and_then(|m| m.get("usage")))?;
    if usage.is_null() {
        return None;
    }
    messages_usage(usage)
}

/// Anthropic reports `input_tokens` *excluding* cache reads/writes, so the
/// inclusive input is their sum. Output is cumulative across `message_delta`.
fn messages_usage(usage: &Value) -> Option<Usage> {
    let direct = usage_u64(usage, "input_tokens");
    let cache_read = usage_u64(usage, "cache_read_input_tokens");
    let cache_write = usage_u64(usage, "cache_creation_input_tokens");
    let output = usage_u64(usage, "output_tokens");

    let mut invalid = UsageInvalid {
        input: direct.is_invalid() || cache_read.is_invalid() || cache_write.is_invalid(),
        output: output.is_invalid(),
        cached_read: cache_read.is_invalid(),
        cache_write: cache_write.is_invalid(),
    };

    let parts = [direct, cache_read, cache_write];
    let input = if invalid.input || parts.iter().all(|part| part.is_absent()) {
        None
    } else {
        let total = parts
            .into_iter()
            .filter_map(Parsed::value)
            .try_fold(0u64, u64::checked_add);
        invalid.input = total.is_none();
        total
    };

    if direct.is_absent()
        && cache_read.is_absent()
        && cache_write.is_absent()
        && output.is_absent()
        && !invalid.any()
    {
        return None;
    }
    Some(Usage {
        input,
        output: output.value(),
        cached_read: cache_read.value(),
        cache_write: cache_write.value(),
        invalid,
        suspect: false,
        missing: false,
    })
}

fn parse_responses_usage(value: &Value) -> Option<Usage> {
    let usage = value.get("usage")?;
    if usage.is_null() {
        return None;
    }
    let input = usage_u64(usage, "input_tokens");
    let output = usage_u64(usage, "output_tokens");
    let nested_cached = usage
        .get("input_tokens_details")
        .map(|details| usage_u64(details, "cached_tokens"))
        .unwrap_or(Parsed::Absent);
    let invalid = UsageInvalid {
        input: input.is_invalid(),
        output: output.is_invalid(),
        cached_read: nested_cached.is_invalid(),
        cache_write: false,
    };
    if input.is_absent() && output.is_absent() && nested_cached.is_absent() && !invalid.any() {
        return None;
    }
    Some(Usage {
        input: input.value(),
        output: output.value(),
        cached_read: nested_cached.value(),
        cache_write: None,
        invalid,
        suspect: false,
        missing: false,
    })
}

/// Gemini reports candidate tokens without thoughts; the billable output is
/// their sum and is unknown unless both counters are present.
fn parse_gemini_usage(value: &Value) -> Option<Usage> {
    let usage = value.get("usageMetadata")?;
    if usage.is_null() {
        return None;
    }
    let input = usage_u64(usage, "promptTokenCount");
    let candidates = usage_u64(usage, "candidatesTokenCount");
    let reasoning = usage_u64(usage, "thoughtsTokenCount");
    let cached = usage_u64(usage, "cachedContentTokenCount");
    let output = match (candidates.value(), reasoning.value()) {
        (Some(candidates), Some(reasoning)) => candidates.checked_add(reasoning),
        _ => None,
    };
    let invalid = UsageInvalid {
        input: input.is_invalid(),
        output: candidates.is_invalid()
            || reasoning.is_invalid()
            || (candidates.value().is_some() && reasoning.value().is_some() && output.is_none()),
        cached_read: cached.is_invalid(),
        cache_write: false,
    };
    if input.is_absent()
        && candidates.is_absent()
        && reasoning.is_absent()
        && cached.is_absent()
        && !invalid.any()
    {
        return None;
    }
    Some(Usage {
        input: input.value(),
        output,
        cached_read: cached.value(),
        cache_write: None,
        invalid,
        suspect: false,
        missing: false,
    })
}

fn parse_ollama_usage(value: &Value) -> Option<Usage> {
    let input = usage_u64(value, "prompt_eval_count");
    let output = usage_u64(value, "eval_count");
    let invalid = UsageInvalid {
        input: input.is_invalid(),
        output: output.is_invalid(),
        ..UsageInvalid::default()
    };
    if input.is_absent() && output.is_absent() && !invalid.any() {
        return None;
    }
    Some(Usage {
        input: input.value(),
        output: output.value(),
        invalid,
        ..Usage::default()
    })
}

/// Exact JSON integers only. Fractions, exponents, strings, booleans and
/// negative or out-of-range numbers are `Invalid`, never rounded or clamped.
fn usage_u64(value: &Value, key: &str) -> Parsed {
    let Some(raw) = value.get(key) else {
        return Parsed::Absent;
    };
    if raw.is_null() {
        return Parsed::Absent;
    }
    match raw {
        Value::Number(number) => match number.as_u64() {
            Some(value) => Parsed::Valid(value),
            None => Parsed::Invalid,
        },
        _ => Parsed::Invalid,
    }
}

/// `message_delta.usage` only carries output (and is cumulative); input comes
/// from the earlier `message_start`. An interrupted stream therefore has an
/// initial, non-final output count until a delta arrives.
fn messages_delta_usage(usage: &Value) -> Option<Usage> {
    if usage.is_null() {
        return None;
    }
    let output = usage_u64(usage, "output_tokens");
    Some(Usage {
        invalid: UsageInvalid {
            output: !usage.is_object() || output.is_invalid(),
            ..UsageInvalid::default()
        },
        output: output.value(),
        ..Usage::default()
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn chat(s: &str) -> Option<Usage> {
        let value: Value = serde_json::from_str(s).unwrap();
        usage_from_value(Protocol::OpenAiChat, &value)
    }

    fn messages(s: &str) -> Option<Usage> {
        let value: Value = serde_json::from_str(s).unwrap();
        usage_from_value(Protocol::AnthropicMessages, &value)
    }

    #[test]
    fn exact_integers_only_and_invalid_is_not_absent() {
        assert_eq!(
            chat(r#"{"usage":{"prompt_tokens":4,"completion_tokens":2}}"#).unwrap(),
            Usage {
                input: Some(4),
                output: Some(2),
                ..Usage::default()
            }
        );
        // Fractions, exponents, strings, booleans and negatives are invalid,
        // not silently rounded or treated as absent.
        for body in [
            r#"{"usage":{"prompt_tokens":4.5,"completion_tokens":2}}"#,
            r#"{"usage":{"prompt_tokens":4e2,"completion_tokens":2}}"#,
            r#"{"usage":{"prompt_tokens":"4","completion_tokens":2}}"#,
            r#"{"usage":{"prompt_tokens":true,"completion_tokens":2}}"#,
            r#"{"usage":{"prompt_tokens":-4,"completion_tokens":2}}"#,
            r#"{"usage":{"prompt_tokens":18446744073709551616,"completion_tokens":2}}"#,
        ] {
            let usage = chat(body).expect("invalid fields still produce a usage record");
            assert_eq!(usage.input, None, "{body}");
            assert!(usage.invalid.input, "{body}");
            assert_eq!(usage.output, Some(2), "{body}");
        }
        // A null sub-field is genuinely absent, not invalid.
        let absent = chat(r#"{"usage":{"prompt_tokens":4,"completion_tokens":null}}"#).unwrap();
        assert_eq!(absent.input, Some(4));
        assert_eq!(absent.output, None);
        assert!(!absent.invalid.output);
    }

    #[test]
    fn merging_keeps_absent_and_invalid_distinct() {
        let invalid = chat(r#"{"usage":{"prompt_tokens":1.5,"completion_tokens":2}}"#).unwrap();
        let absent = chat(r#"{"usage":{"completion_tokens":3}}"#).unwrap();
        let mut merged = invalid;
        merged.merge(absent);
        assert_eq!(merged.input, None);
        assert!(
            merged.invalid.input,
            "an absent field cannot erase invalidity"
        );
        assert_eq!(merged.output, Some(3));

        // A later exact cumulative value supersedes the marker.
        let valid = chat(r#"{"usage":{"prompt_tokens":7}}"#).unwrap();
        merged.merge(valid);
        assert_eq!(merged.input, Some(7));
        assert!(!merged.invalid.input);
    }

    #[test]
    fn anthropic_input_sum_is_checked_instead_of_saturating() {
        let usage = messages(
            r#"{"usage":{"input_tokens":18446744073709551615,"cache_read_input_tokens":1,"cache_creation_input_tokens":1,"output_tokens":1}}"#,
        )
        .unwrap();
        assert_eq!(usage.input, None);
        assert!(
            usage.invalid.input,
            "overflow must invalidate, not saturate"
        );
        assert_eq!(usage.output, Some(1));

        let ok = messages(
            r#"{"usage":{"input_tokens":2,"cache_read_input_tokens":3,"cache_creation_input_tokens":4,"output_tokens":5}}"#,
        )
        .unwrap();
        assert_eq!(ok.input, Some(9));
        assert_eq!(ok.output, Some(5));
        assert!(!ok.has_invalid());
    }

    #[test]
    fn invalid_input_component_does_not_become_a_partial_measurement() {
        let invalid = messages(
            r#"{"usage":{"input_tokens":2,"cache_read_input_tokens":3,"cache_creation_input_tokens":0.5,"output_tokens":5}}"#,
        )
        .unwrap();
        assert!(invalid.invalid.input);
        assert_eq!(invalid.input, None);
        let mut merged = Usage::default();
        merged.merge(invalid);
        assert!(merged.invalid.input);
        assert_eq!(merged.input, None);
        assert_eq!(merged.output, Some(5));
    }

    #[test]
    fn invalidity_wins_over_a_same_frame_value_during_merge() {
        let mut merged = Usage::default();
        merged.merge(Usage {
            input: Some(7),
            invalid: UsageInvalid {
                input: true,
                ..UsageInvalid::default()
            },
            ..Usage::default()
        });
        assert!(merged.invalid.input);
        assert_eq!(merged.input, None);
    }

    #[test]
    fn message_delta_output_is_the_final_cumulative_count() {
        let start: Value = serde_json::from_str(
            r#"{"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":1}}}"#,
        )
        .unwrap();
        let start_usage =
            usage_from_event(Protocol::AnthropicMessages, &start, Some("message_start")).unwrap();
        assert_eq!(start_usage.output, Some(1));

        let delta: Value =
            serde_json::from_str(r#"{"type":"message_delta","usage":{"output_tokens":8}}"#)
                .unwrap();
        let delta_usage =
            usage_from_event(Protocol::AnthropicMessages, &delta, Some("message_delta")).unwrap();
        assert_eq!(delta_usage.output, Some(8));
    }
}
