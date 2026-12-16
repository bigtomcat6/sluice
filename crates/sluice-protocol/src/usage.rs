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

/// Maximum number of cache-write TTL buckets retained by
/// [`CacheWriteBreakdown`]. Both documented provider layouts carry at most two
/// buckets; four leaves room for tolerant parsing without growing `Usage`.
pub const MAX_CACHE_WRITE_DURATIONS: usize = 4;

/// One cache-write TTL bucket: the TTL in whole seconds and the tokens written
/// under it.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct CacheWriteDuration {
    pub seconds: u64,
    pub tokens: u64,
}

/// Fixed-size, heap-free cache-write TTL breakdown.
///
/// Entries keep the order in which their fields are parsed. A provider that
/// names more than [`MAX_CACHE_WRITE_DURATIONS`] distinct durations keeps the
/// first ones; an unknown duration or a malformed token count is ignored and
/// never invalidates the rest of [`Usage`].
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct CacheWriteBreakdown {
    entries: [CacheWriteDuration; MAX_CACHE_WRITE_DURATIONS],
    len: u8,
}

impl CacheWriteBreakdown {
    pub fn iter(&self) -> impl Iterator<Item = CacheWriteDuration> + '_ {
        self.entries[..usize::from(self.len)].iter().copied()
    }

    pub fn is_empty(&self) -> bool {
        self.len == 0
    }

    pub fn len(&self) -> usize {
        usize::from(self.len)
    }

    /// Replace the bucket for an already-known duration, or append a new one
    /// while a slot is free. A cumulative snapshot therefore supersedes only
    /// the durations it repeats.
    fn merge_entry(&mut self, entry: CacheWriteDuration) {
        let len = usize::from(self.len);
        if let Some(existing) = self.entries[..len]
            .iter_mut()
            .find(|existing| existing.seconds == entry.seconds)
        {
            existing.tokens = entry.tokens;
        } else if len < MAX_CACHE_WRITE_DURATIONS {
            self.entries[len] = entry;
            self.len += 1;
        }
    }

    fn merge(&mut self, from: CacheWriteBreakdown) {
        for entry in from.iter() {
            self.merge_entry(entry);
        }
    }
}

#[derive(Default, Clone, Copy, Debug, PartialEq, Eq)]
pub struct Usage {
    pub input: Option<u64>,
    pub output: Option<u64>,
    pub cached_read: Option<u64>,
    pub cache_write: Option<u64>,
    /// Tokens written to cache, split by provider-declared TTL. Empty when the
    /// provider supplied no breakdown; malformed or unknown entries are
    /// ignored rather than making the whole usage invalid.
    pub cache_write_breakdown: CacheWriteBreakdown,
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
            && self.cache_write_breakdown.is_empty()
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
        self.cache_write_breakdown.merge(from.cache_write_breakdown);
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
    let mut nested_cached = Parsed::Absent;
    let mut nested_cache_write_creation = Parsed::Absent;
    let mut nested_cache_write = Parsed::Absent;
    if let Some(details) = usage.get("prompt_tokens_details") {
        nested_cached = usage_u64(details, "cached_tokens");
        nested_cache_write_creation = usage_u64(details, "cache_creation_input_tokens");
        nested_cache_write = usage_u64(details, "cache_write_tokens");
    }
    // OpenAI-compatible servers occasionally surface the Anthropic cache fields
    // on Chat bodies, sometimes at the top level and sometimes under
    // `prompt_tokens_details`; prompt_tokens is inclusive there too, so these
    // are only reported as separate counters. The explicit top-level field wins
    // and aliases are never summed.
    let cache_write = select_alias(
        usage_u64(usage, "cache_creation_input_tokens"),
        &[nested_cache_write_creation, nested_cache_write],
    );
    let direct_cached = usage_u64(usage, "cache_read_input_tokens");
    let cached = select_alias(nested_cached, &[direct_cached]);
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
        ..Usage::default()
    })
}

/// The first non-absent alias in priority order. A malformed alias anywhere in
/// the chain is invalid, matching the existing cached-counter precedence, so a
/// redundant alias cannot hide malformed data or be summed twice.
fn select_alias(primary: Parsed, aliases: &[Parsed]) -> Parsed {
    if primary.is_invalid() || aliases.iter().any(|alias| alias.is_invalid()) {
        return Parsed::Invalid;
    }
    std::iter::once(primary)
        .chain(aliases.iter().copied())
        .find(|parsed| !parsed.is_absent())
        .unwrap_or(Parsed::Absent)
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
    let cache_write_breakdown = messages_cache_write_breakdown(usage);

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
        && cache_write_breakdown.is_empty()
        && !invalid.any()
    {
        return None;
    }
    Some(Usage {
        input,
        output: output.value(),
        cached_read: cache_read.value(),
        cache_write: cache_write.value(),
        cache_write_breakdown,
        invalid,
        suspect: false,
        missing: false,
    })
}

/// Anthropic's `cache_creation` member splits the cache-write total by
/// ephemeral TTL. Keys are `ephemeral_<digits><m|h|d>_input_tokens`; unknown
/// durations and malformed counts are ignored rather than invalidating usage.
fn messages_cache_write_breakdown(usage: &Value) -> CacheWriteBreakdown {
    let mut breakdown = CacheWriteBreakdown::default();
    let Some(fields) = usage.get("cache_creation").and_then(Value::as_object) else {
        return breakdown;
    };
    for (key, value) in fields {
        let Some(seconds) = key
            .strip_prefix("ephemeral_")
            .and_then(|rest| rest.strip_suffix("_input_tokens"))
            .and_then(duration_seconds)
        else {
            continue;
        };
        let Some(tokens) = value.as_u64() else {
            continue;
        };
        breakdown.merge_entry(CacheWriteDuration { seconds, tokens });
    }
    breakdown
}

fn parse_responses_usage(value: &Value) -> Option<Usage> {
    let usage = value.get("usage")?;
    if usage.is_null() {
        return None;
    }
    let input = usage_u64(usage, "input_tokens");
    let output = usage_u64(usage, "output_tokens");
    let mut nested_cached = Parsed::Absent;
    let mut cache_write = Parsed::Absent;
    let mut cache_write_breakdown = CacheWriteBreakdown::default();
    if let Some(details) = usage.get("input_tokens_details") {
        nested_cached = usage_u64(details, "cached_tokens");
        cache_write = usage_u64(details, "cache_write_tokens");
        cache_write_breakdown = responses_cache_write_breakdown(details);
    }
    let invalid = UsageInvalid {
        input: input.is_invalid(),
        output: output.is_invalid(),
        cached_read: nested_cached.is_invalid(),
        cache_write: cache_write.is_invalid(),
    };
    if input.is_absent()
        && output.is_absent()
        && nested_cached.is_absent()
        && cache_write.is_absent()
        && cache_write_breakdown.is_empty()
        && !invalid.any()
    {
        return None;
    }
    Some(Usage {
        input: input.value(),
        output: output.value(),
        cached_read: nested_cached.value(),
        cache_write: cache_write.value(),
        cache_write_breakdown,
        invalid,
        suspect: false,
        missing: false,
    })
}

/// Responses splits the cache-write total by TTL under
/// `cache_write_tokens_details`; keys are `ttl_<digits><m|h|d>_tokens`.
/// Unknown durations and malformed counts are ignored rather than invalidating
/// usage.
fn responses_cache_write_breakdown(details: &Value) -> CacheWriteBreakdown {
    let mut breakdown = CacheWriteBreakdown::default();
    let Some(fields) = details
        .get("cache_write_tokens_details")
        .and_then(Value::as_object)
    else {
        return breakdown;
    };
    for (key, value) in fields {
        let Some(seconds) = key
            .strip_prefix("ttl_")
            .and_then(|rest| rest.strip_suffix("_tokens"))
            .and_then(duration_seconds)
        else {
            continue;
        };
        let Some(tokens) = value.as_u64() else {
            continue;
        };
        breakdown.merge_entry(CacheWriteDuration { seconds, tokens });
    }
    breakdown
}

/// Parse a provider TTL token such as `5m`, `1h` or `7d` into whole seconds.
/// Only a non-empty run of ASCII digits followed by one lowercase unit is
/// recognized; everything else is unknown.
fn duration_seconds(raw: &str) -> Option<u64> {
    let (digits, multiplier) = if let Some(digits) = raw.strip_suffix('m') {
        (digits, 60)
    } else if let Some(digits) = raw.strip_suffix('h') {
        (digits, 60 * 60)
    } else {
        let digits = raw.strip_suffix('d')?;
        (digits, 60 * 60 * 24)
    };
    if digits.is_empty() || !digits.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    digits.parse::<u64>().ok()?.checked_mul(multiplier)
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
        ..Usage::default()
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

/// `message_delta.usage` normally carries the cumulative output count, with
/// input coming from the earlier `message_start`. A cache-aware delta (one that
/// restates cache-write fields, as a cross-protocol conversion does) also
/// carries the raw split input counters. Reconstruct the inclusive input only
/// from a complete split; a sparse split leaves the total unknown so merging
/// cannot replace a complete `message_start` total with a partial sum.
fn messages_delta_usage(usage: &Value) -> Option<Usage> {
    if usage.is_null() {
        return None;
    }
    let output = usage_u64(usage, "output_tokens");
    if !messages_delta_is_cache_aware(usage) {
        return Some(Usage {
            invalid: UsageInvalid {
                output: !usage.is_object() || output.is_invalid(),
                ..UsageInvalid::default()
            },
            output: output.value(),
            ..Usage::default()
        });
    }
    let direct = usage_u64(usage, "input_tokens");
    let cache_read = usage_u64(usage, "cache_read_input_tokens");
    let cache_write = usage_u64(usage, "cache_creation_input_tokens");
    let mut invalid = UsageInvalid {
        input: direct.is_invalid() || cache_read.is_invalid() || cache_write.is_invalid(),
        output: !usage.is_object() || output.is_invalid(),
        cached_read: cache_read.is_invalid(),
        cache_write: cache_write.is_invalid(),
    };
    let input = if invalid.input {
        None
    } else {
        match (direct.value(), cache_read.value(), cache_write.value()) {
            (Some(direct), Some(read), Some(write)) => {
                let total = direct
                    .checked_add(read)
                    .and_then(|sum| sum.checked_add(write));
                invalid.input = total.is_none();
                total
            }
            _ => None,
        }
    };
    Some(Usage {
        input,
        output: output.value(),
        cached_read: cache_read.value(),
        cache_write: cache_write.value(),
        cache_write_breakdown: messages_cache_write_breakdown(usage),
        invalid,
        suspect: false,
        missing: false,
    })
}

/// A delta keeps its historical output-only meaning unless it actually restates
/// a cache-write field. Legacy deltas that only mention `input_tokens` or
/// `cache_read_input_tokens` must not start contributing those counters.
fn messages_delta_is_cache_aware(usage: &Value) -> bool {
    usage
        .get("cache_creation_input_tokens")
        .is_some_and(|value| !value.is_null())
        || usage
            .get("cache_creation")
            .is_some_and(|value| !value.is_null())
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

    fn responses(s: &str) -> Option<Usage> {
        let value: Value = serde_json::from_str(s).unwrap();
        usage_from_value(Protocol::OpenAiResponses, &value)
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

    #[test]
    fn responses_usage_reads_the_cache_write_counter() {
        let usage = responses(
            r#"{"usage":{"input_tokens":100,"output_tokens":50,"input_tokens_details":{"cached_tokens":25,"cache_write_tokens":40}}}"#,
        )
        .unwrap();
        assert_eq!(usage.input, Some(100));
        assert_eq!(usage.output, Some(50));
        assert_eq!(usage.cached_read, Some(25));
        assert_eq!(usage.cache_write, Some(40));
        assert!(!usage.has_invalid());
    }

    #[test]
    fn responses_invalid_cache_write_is_invalid_not_absent() {
        let usage = responses(
            r#"{"usage":{"input_tokens":100,"input_tokens_details":{"cache_write_tokens":"bad"}}}"#,
        )
        .unwrap();
        assert_eq!(usage.cache_write, None);
        assert!(usage.invalid.cache_write);
    }

    #[test]
    fn chat_cache_write_aliases_keep_the_explicit_field_first() {
        let top_level = chat(
            r#"{"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cache_creation_input_tokens":7,"cache_write_tokens":9},"cache_creation_input_tokens":12}}"#,
        )
        .unwrap();
        assert_eq!(top_level.cache_write, Some(12), "the top-level field wins");

        let nested_primary = chat(
            r#"{"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cache_creation_input_tokens":7,"cache_write_tokens":9}}}"#,
        )
        .unwrap();
        assert_eq!(nested_primary.cache_write, Some(7));

        let nested_alias = chat(
            r#"{"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cache_write_tokens":9}}}"#,
        )
        .unwrap();
        assert_eq!(nested_alias.cache_write, Some(9));
    }

    #[test]
    fn chat_invalid_cache_write_alias_does_not_fall_through_to_another_alias() {
        let usage = chat(
            r#"{"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cache_creation_input_tokens":"bad","cache_write_tokens":9}}}"#,
        )
        .unwrap();
        assert_eq!(usage.cache_write, None);
        assert!(usage.invalid.cache_write);
    }

    fn sorted_breakdown(usage: Usage) -> Vec<(u64, u64)> {
        let mut entries: Vec<(u64, u64)> = usage
            .cache_write_breakdown
            .iter()
            .map(|entry| (entry.seconds, entry.tokens))
            .collect();
        entries.sort_unstable();
        entries
    }

    #[test]
    fn messages_usage_reads_the_cache_creation_ttl_breakdown() {
        let usage = messages(
            r#"{"usage":{"input_tokens":10,"cache_creation_input_tokens":100,"cache_read_input_tokens":50,"cache_creation":{"ephemeral_5m_input_tokens":60,"ephemeral_1h_input_tokens":40},"output_tokens":5}}"#,
        )
        .unwrap();
        assert_eq!(usage.input, Some(160));
        assert_eq!(usage.cache_write, Some(100));
        assert_eq!(usage.output, Some(5));
        assert_eq!(usage.cache_write_breakdown.len(), 2);
        assert_eq!(sorted_breakdown(usage), vec![(300, 60), (3600, 40)]);
        assert!(!usage.has_invalid());
    }

    #[test]
    fn cache_creation_breakdown_ignores_unknown_and_malformed_entries() {
        let usage = messages(
            r#"{"usage":{"input_tokens":1,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":4,"cache_creation":{"ephemeral_30m_input_tokens":2,"ephemeral_2h_input_tokens":1,"ephemeral_7d_input_tokens":3,"ephemeral_0m_input_tokens":0,"ephemeral_5x_input_tokens":9,"ephemeral__input_tokens":9,"ephemeral_5m_input_tokens":"bad","ephemeral_999999999999999999999m_input_tokens":9,"other":7}}}"#,
        )
        .unwrap();
        assert_eq!(usage.cache_write, Some(2));
        assert_eq!(
            sorted_breakdown(usage),
            vec![(0, 0), (1800, 2), (7200, 1), (604800, 3)]
        );
        assert!(
            !usage.has_invalid(),
            "the TTL breakdown never invalidates usage"
        );
    }

    #[test]
    fn responses_usage_reads_the_cache_write_ttl_breakdown() {
        let usage = responses(
            r#"{"usage":{"input_tokens":100,"output_tokens":50,"input_tokens_details":{"cached_tokens":25,"cache_write_tokens":40,"cache_write_tokens_details":{"ttl_5m_tokens":30,"ttl_1h_tokens":10}}}}"#,
        )
        .unwrap();
        assert_eq!(usage.cache_write, Some(40));
        assert_eq!(sorted_breakdown(usage), vec![(300, 30), (3600, 10)]);
        assert!(!usage.has_invalid());
    }

    #[test]
    fn responses_cache_write_breakdown_ignores_unknown_and_malformed_entries() {
        let usage = responses(
            r#"{"usage":{"input_tokens":10,"output_tokens":1,"input_tokens_details":{"cache_write_tokens":6,"cache_write_tokens_details":{"ttl_30m_tokens":2,"ttl_2h_tokens":1,"ttl_5x_tokens":9,"ttl__tokens":9,"ttl_5m_tokens":"bad","ttl_999999999999999999999m_tokens":9}}}}"#,
        )
        .unwrap();
        assert_eq!(usage.cache_write, Some(6));
        assert_eq!(sorted_breakdown(usage), vec![(1800, 2), (7200, 1)]);
        assert!(!usage.has_invalid());
    }

    #[test]
    fn cache_write_breakdown_keeps_at_most_four_distinct_durations() {
        let usage = messages(
            r#"{"usage":{"input_tokens":1,"cache_creation_input_tokens":10,"output_tokens":1,"cache_creation":{"ephemeral_1m_input_tokens":1,"ephemeral_2m_input_tokens":2,"ephemeral_3m_input_tokens":3,"ephemeral_4m_input_tokens":4,"ephemeral_5m_input_tokens":5,"ephemeral_6m_input_tokens":6}}}"#,
        )
        .unwrap();
        assert_eq!(usage.cache_write_breakdown.len(), 4);
        assert_eq!(
            usage
                .cache_write_breakdown
                .iter()
                .map(|entry| entry.tokens)
                .collect::<Vec<_>>()
                .len(),
            4
        );
        assert_eq!(usage.cache_write, Some(10));
        assert!(!usage.has_invalid());
    }

    #[test]
    fn cumulative_cache_write_breakdown_replaces_repeated_durations() {
        let mut merged = messages(
            r#"{"usage":{"input_tokens":1,"cache_creation_input_tokens":3,"output_tokens":1,"cache_creation":{"ephemeral_5m_input_tokens":1,"ephemeral_1h_input_tokens":2}}}"#,
        )
        .unwrap();
        let next = messages(
            r#"{"usage":{"output_tokens":2,"cache_creation":{"ephemeral_5m_input_tokens":7,"ephemeral_1d_input_tokens":4}}}"#,
        )
        .unwrap();
        merged.merge(next);
        assert_eq!(merged.cache_write, Some(3), "an absent total is not erased");
        assert_eq!(merged.output, Some(2));
        assert_eq!(
            sorted_breakdown(merged),
            vec![(300, 7), (3600, 2), (86400, 4)],
            "a repeated duration is replaced and a new duration is appended"
        );
    }

    #[test]
    fn cache_write_total_without_breakdown_leaves_breakdown_empty() {
        let messages = messages(
            r#"{"usage":{"input_tokens":1,"cache_creation_input_tokens":10,"output_tokens":1}}"#,
        )
        .unwrap();
        assert_eq!(messages.cache_write, Some(10));
        assert!(messages.cache_write_breakdown.is_empty());

        let responses = responses(
            r#"{"usage":{"input_tokens":10,"output_tokens":1,"input_tokens_details":{"cache_write_tokens":7}}}"#,
        )
        .unwrap();
        assert_eq!(responses.cache_write, Some(7));
        assert!(responses.cache_write_breakdown.is_empty());
    }

    #[test]
    fn usage_without_cache_write_breakdown_stays_exactly_as_before() {
        assert_eq!(
            messages(
                r#"{"usage":{"input_tokens":2,"cache_read_input_tokens":3,"output_tokens":4}}"#
            )
            .unwrap(),
            Usage {
                input: Some(5),
                output: Some(4),
                cached_read: Some(3),
                ..Usage::default()
            }
        );
        assert_eq!(
            responses(
                r#"{"usage":{"input_tokens":100,"output_tokens":50,"input_tokens_details":{"cached_tokens":25}}}"#
            )
            .unwrap(),
            Usage {
                input: Some(100),
                output: Some(50),
                cached_read: Some(25),
                ..Usage::default()
            }
        );
        assert_eq!(
            chat(r#"{"usage":{"prompt_tokens":120,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":40}}}"#)
                .unwrap(),
            Usage {
                input: Some(120),
                output: Some(8),
                cached_read: Some(40),
                ..Usage::default()
            }
        );
    }
}
