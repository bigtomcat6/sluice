// SPDX-License-Identifier: Apache-2.0
//! Native per-payload usage and model observation.
//!
//! This module is the Rust extraction half of the Go oracle
//! `protocol.ReadUsage` + `usage.NormalizeNative` and
//! `responsemodel.Observation.ObserveNative`. It returns immutable facts for
//! exactly one accepted payload; merging, answer timing, thinking policy and
//! persistence remain Go responsibilities.
//!
//! The caller supplies either a validated [`serde_json::Value`] through the typed
//! entry points or the exact accepted raw JSON to [`usage_observation_raw`].
//! The raw-only boundary checks the Go oracle repeats (the 32 MiB response
//! bound, UTF-8 and escaped-surrogate validity, duplicate object keys)
//! therefore stay at the caller's parse boundary for both forms. A caller that
//! detected an invalid raw payload should pass [`NativePayload::Invalid`]; the
//! exact Chat `[DONE]` marker is not JSON and is passed as
//! [`NativePayload::ChatDone`].
//!
//! Numeric parity: exact integer tokens in the `i64` range stay exact; values
//! above `i64::MAX`, negatives, fractions and exponents are invalid, and the
//! protocol aggregate sums are checked. [`usage_observation_raw`] keeps each
//! number token, so the JSON token `-0` is integer zero exactly as Go's
//! `int64` decoder sees it. [`usage_observation`] takes an already-decoded
//! [`serde_json::Value`], which cannot retain that lexical form; callers that need
//! the Go integer vocabulary use the raw entry. The raw reader never interprets
//! a numeric token it does not use as a counter, so an unrelated large number
//! does not erase valid counters.
//!
//! Duplicate keys are collapsed by the parser; a caller that needs the Go
//! strict boundary must detect them before parsing. The observation path then
//! receives [`NativePayload::Invalid`], and the raw entry assumes the accepted
//! payload was duplicate-free. The typed parser may also refuse a numeric
//! literal outside its own range before this module sees a value; that is
//! likewise the caller's parse-boundary policy, not a usage fact this module
//! can recover.

use std::collections::BTreeMap;

use serde_json::value::RawValue;
use serde_json::{Map, Value};

use crate::protocol::Protocol;

/// Largest accepted model declaration, in bytes. Mirrors
/// `responsemodel.MaxModelBytes`.
pub const NATIVE_MAX_MODEL_BYTES: usize = 256;

/// Stable FFI tags for a native usage state. The numeric values are the
/// contract; do not renumber them.
pub const NATIVE_USAGE_STATE_MISSING: u8 = 0;
pub const NATIVE_USAGE_STATE_PARTIAL: u8 = 1;
pub const NATIVE_USAGE_STATE_COMPLETE: u8 = 2;
pub const NATIVE_USAGE_STATE_INVALID: u8 = 3;

/// Stable FFI tags for one native model observation. The numeric values are the
/// contract; do not renumber them.
pub const NATIVE_MODEL_ABSENT: u8 = 0;
pub const NATIVE_MODEL_DECLARED: u8 = 1;
pub const NATIVE_MODEL_INVALID: u8 = 2;

/// Persisted state of one normalized native usage report.
#[repr(u8)]
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum NativeUsageState {
    /// No recognized counter was present. This is not zero.
    #[default]
    Missing = NATIVE_USAGE_STATE_MISSING,
    /// A subset of the counters was present and valid.
    Partial = NATIVE_USAGE_STATE_PARTIAL,
    /// Prompt, cached and output counters were all present and valid.
    Complete = NATIVE_USAGE_STATE_COMPLETE,
    /// The usage object or one counter was malformed. No counts survive.
    Invalid = NATIVE_USAGE_STATE_INVALID,
}

impl NativeUsageState {
    pub const fn tag(self) -> u8 {
        self as u8
    }
}

/// The normalized three-counter usage projection plus the reasoning count.
///
/// `None` is unknown, never zero. `input` is the whole prompt (cache reads and
/// writes included); `output` already includes `reasoning`, matching
/// `internal/usage.Usage`.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct NativeUsage {
    pub input: Option<i64>,
    pub cached_read: Option<i64>,
    pub output: Option<i64>,
    pub reasoning: Option<i64>,
}

/// One native usage report, matching `usage.Observation`.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct NativeUsageObservation {
    pub state: NativeUsageState,
    pub usage: NativeUsage,
}

impl NativeUsageObservation {
    pub const fn missing() -> Self {
        Self {
            state: NativeUsageState::Missing,
            usage: NativeUsage {
                input: None,
                cached_read: None,
                output: None,
                reasoning: None,
            },
        }
    }

    pub const fn invalid() -> Self {
        Self {
            state: NativeUsageState::Invalid,
            usage: NativeUsage {
                input: None,
                cached_read: None,
                output: None,
                reasoning: None,
            },
        }
    }

    pub const fn is_invalid(self) -> bool {
        matches!(self.state, NativeUsageState::Invalid)
    }
}

/// One native model declaration observed in one payload.
///
/// The first-model/first-conflict accumulator stays in Go. A payload can supply
/// at most one declaration; `model` is `None` when the payload had no usable
/// declaration, and `invalid` records that a declaration was present but
/// unusable. An absent, null or empty declaration is not invalid and must not
/// erase an earlier model.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct NativeModelObservation {
    pub model: Option<String>,
    pub invalid: bool,
}

impl NativeModelObservation {
    pub fn tag(&self) -> u8 {
        if self.invalid {
            NATIVE_MODEL_INVALID
        } else if self.model.is_some() {
            NATIVE_MODEL_DECLARED
        } else {
            NATIVE_MODEL_ABSENT
        }
    }
}

/// The payload shape the caller already established.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum NativePayload<'a> {
    /// One validated JSON payload, such as a complete body or one stream frame.
    /// A decoded `Value` cannot retain the lexical token `-0`; a caller that
    /// needs the Go integer vocabulary passes the payload to
    /// [`usage_observation_raw`] instead.
    Json(&'a Value),
    /// The caller's raw boundary rejected this payload (for example duplicate
    /// keys or an over-bound body). Usage is reported invalid and no model is
    /// observed.
    Invalid,
    /// The exact Chat stream terminal marker `[DONE]`. It carries no usage
    /// report and no model declaration. This variant is only meaningful for
    /// [`Protocol::OpenAiChat`].
    ChatDone,
}

/// Both observation channels for one payload.
///
/// `usage` is `None` only for [`NativePayload::ChatDone`]. Every JSON payload
/// yields `Some(report)`, whose state may be `Missing`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct NativeObservation {
    pub usage: Option<NativeUsageObservation>,
    pub model: NativeModelObservation,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum UsageMember<'a> {
    Absent,
    Invalid,
    Fields(&'a Map<String, Value>),
}

/// One usage object decoded without interpreting any of its values.
type RawObject = BTreeMap<String, Box<RawValue>>;

/// The usage object a raw payload names. It may borrow the accepted top-level
/// object or own a nested object decoded from one of its members.
#[derive(Debug)]
enum RawFields<'a> {
    Top(&'a RawObject),
    Nested(RawObject),
}

impl RawFields<'_> {
    fn object(&self) -> &RawObject {
        match self {
            Self::Top(object) => object,
            Self::Nested(object) => object,
        }
    }
}

#[derive(Debug)]
enum RawUsageMember<'a> {
    Absent,
    Invalid,
    Fields(RawFields<'a>),
}

impl<'a> RawUsageMember<'a> {
    fn nested(raw: &RawValue) -> Self {
        match raw_object(raw) {
            Ok(fields) => Self::Fields(RawFields::Nested(fields)),
            Err(()) => Self::Invalid,
        }
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
struct RawUsage {
    input: Option<i64>,
    cached_read: Option<i64>,
    output: Option<i64>,
    reasoning: Option<i64>,
}

impl RawUsage {
    /// Reject the internally inconsistent `cached > whole input` pair, exactly
    /// like `checkedUsage` before the Go projection.
    fn checked(self) -> Result<Self, ()> {
        if let (Some(input), Some(cached_read)) = (self.input, self.cached_read) {
            if cached_read > input {
                return Err(());
            }
        }
        Ok(self)
    }
}

/// Extract the normalized usage report of one validated payload.
///
/// This is `protocol.ReadUsage` followed by the counter projection in
/// `usage.NormalizeNative`. A non-object payload is unknown usage, not invalid.
pub fn usage_observation(protocol: Protocol, value: &Value) -> NativeUsageObservation {
    let Some(top) = value.as_object() else {
        return NativeUsageObservation::missing();
    };
    let fields = match usage_member(protocol, top) {
        UsageMember::Absent => return NativeUsageObservation::missing(),
        UsageMember::Invalid => return NativeUsageObservation::invalid(),
        UsageMember::Fields(fields) => fields,
    };
    match read_usage(protocol, |path| counter(fields, path)) {
        Ok(raw) => normalize_usage(raw),
        Err(()) => NativeUsageObservation::invalid(),
    }
}

/// Extract the normalized usage report from the exact raw JSON payload the
/// caller already accepted.
///
/// This is the lexical-faithful form of `protocol.ReadUsage`: number tokens are
/// read as Go's `int64` decoder reads them. In particular `-0` is the integer
/// zero, while fractions, exponents, strings, booleans and values outside the
/// `i64` range remain invalid. Numeric tokens in unrelated fields are left
/// uninterpreted, so a payload with an out-of-range vendor number still keeps
/// its valid counters.
///
/// The caller owns the raw-only boundary: the response size bound, UTF-8 and
/// escaped-surrogate validity, and duplicate-key detection must have happened
/// before this call. `raw` must be exactly that accepted payload; this function
/// does not repeat those checks and cannot recover a violation the accepted
/// `RawValue` no longer carries. A payload that failed that boundary belongs to
/// [`NativePayload::Invalid`] instead.
///
/// A non-object top-level payload is unknown usage, matching the Go `firstByte`
/// check; a present non-object `usage` member is invalid.
pub fn usage_observation_raw(protocol: Protocol, raw: &RawValue) -> NativeUsageObservation {
    if !raw.get().trim_start().starts_with('{') {
        return NativeUsageObservation::missing();
    }
    let top: RawObject = match serde_json::from_str(raw.get()) {
        Ok(top) => top,
        Err(_) => return NativeUsageObservation::invalid(),
    };
    match raw_usage_member(protocol, &top) {
        RawUsageMember::Absent => NativeUsageObservation::missing(),
        RawUsageMember::Invalid => NativeUsageObservation::invalid(),
        RawUsageMember::Fields(fields) => {
            match read_usage(protocol, |path| raw_counter(fields.object(), path)) {
                Ok(raw) => normalize_usage(raw),
                Err(()) => NativeUsageObservation::invalid(),
            }
        }
    }
}

/// Extract this payload's model declaration, if any.
///
/// This is one `responsemodel.Observation.ObserveNative` application. The
/// first-model/first-conflict state is intentionally not accumulated here.
pub fn model_observation(protocol: Protocol, value: &Value) -> NativeModelObservation {
    let Some(top) = value.as_object() else {
        return NativeModelObservation::default();
    };
    if non_null(top, "error").is_some() {
        return NativeModelObservation::default();
    }
    match protocol {
        Protocol::OpenAiChat | Protocol::Ollama => observe_model(non_null(top, "model")),
        Protocol::Gemini => observe_model(non_null(top, "modelVersion")),
        Protocol::AnthropicMessages => {
            if top.get("type").and_then(Value::as_str) == Some("error") {
                return NativeModelObservation::default();
            }
            if let Some(message) = top.get("message").and_then(Value::as_object) {
                return observe_model(non_null(message, "model"));
            }
            observe_model(non_null(top, "model"))
        }
        Protocol::OpenAiResponses => {
            let failed = top
                .get("type")
                .and_then(Value::as_str)
                .is_some_and(|kind| kind == "error" || kind == "response.failed")
                || top.get("status").and_then(Value::as_str) == Some("failed");
            if failed {
                return NativeModelObservation::default();
            }
            if let Some(response) = top.get("response").and_then(Value::as_object) {
                return observe_model(non_null(response, "model"));
            }
            observe_model(non_null(top, "model"))
        }
    }
}

/// Apply both extraction channels to one payload shape.
pub fn observe(protocol: Protocol, payload: NativePayload<'_>) -> NativeObservation {
    match payload {
        NativePayload::Json(value) => NativeObservation {
            usage: Some(usage_observation(protocol, value)),
            model: model_observation(protocol, value),
        },
        NativePayload::Invalid => NativeObservation {
            usage: Some(NativeUsageObservation::invalid()),
            model: NativeModelObservation::default(),
        },
        NativePayload::ChatDone => NativeObservation::default(),
    }
}

/// Locate the usage object exactly as `usageMember` does for each envelope.
fn usage_member<'a>(protocol: Protocol, top: &'a Map<String, Value>) -> UsageMember<'a> {
    match protocol {
        Protocol::OpenAiChat => {
            if let Some(raw) = non_null(top, "usage") {
                return usage_fields(raw);
            }
            if has_any(
                top,
                &[
                    "prompt_tokens",
                    "completion_tokens",
                    "prompt_cache_hit_tokens",
                ],
            ) {
                return UsageMember::Fields(top);
            }
        }
        Protocol::OpenAiResponses => {
            if let Some(response) = non_null(top, "response") {
                let Some(envelope) = response.as_object() else {
                    return UsageMember::Invalid;
                };
                if let Some(raw) = non_null(envelope, "usage") {
                    return usage_fields(raw);
                }
                if has_any(envelope, &["input_tokens", "output_tokens"]) {
                    return UsageMember::Fields(envelope);
                }
                return UsageMember::Absent;
            }
            if let Some(raw) = non_null(top, "usage") {
                return usage_fields(raw);
            }
            if has_any(top, &["input_tokens", "output_tokens"]) {
                return UsageMember::Fields(top);
            }
        }
        Protocol::AnthropicMessages => {
            if let Some(message) = non_null(top, "message") {
                let Some(envelope) = message.as_object() else {
                    return UsageMember::Invalid;
                };
                if let Some(raw) = non_null(envelope, "usage") {
                    return usage_fields(raw);
                }
                return UsageMember::Absent;
            }
            if let Some(raw) = non_null(top, "usage") {
                return usage_fields(raw);
            }
            if has_any(
                top,
                &[
                    "input_tokens",
                    "cache_creation_input_tokens",
                    "cache_read_input_tokens",
                    "output_tokens",
                ],
            ) {
                return UsageMember::Fields(top);
            }
        }
        Protocol::Gemini => {
            if let Some(raw) = non_null(top, "usageMetadata") {
                return usage_fields(raw);
            }
            if has_any(
                top,
                &[
                    "promptTokenCount",
                    "candidatesTokenCount",
                    "thoughtsTokenCount",
                    "cachedContentTokenCount",
                ],
            ) {
                return UsageMember::Fields(top);
            }
        }
        Protocol::Ollama => {
            if has_any(top, &["prompt_eval_count", "eval_count"]) {
                return UsageMember::Fields(top);
            }
        }
    }
    UsageMember::Absent
}

fn usage_fields(value: &Value) -> UsageMember<'_> {
    match value.as_object() {
        Some(fields) => UsageMember::Fields(fields),
        None => UsageMember::Invalid,
    }
}

/// Locate the usage object in a raw payload without interpreting any value.
///
/// This mirrors [`usage_member`] and the Go `usageMember` envelope rules. A
/// member that is present but not an object is invalid; a null member is
/// absent, exactly as the Go `object.get` treats it.
fn raw_usage_member<'a>(protocol: Protocol, top: &'a RawObject) -> RawUsageMember<'a> {
    match protocol {
        Protocol::OpenAiChat => {
            if let Some(raw) = raw_non_null(top, "usage") {
                return RawUsageMember::nested(raw);
            }
            if raw_has_any(
                top,
                &[
                    "prompt_tokens",
                    "completion_tokens",
                    "prompt_cache_hit_tokens",
                ],
            ) {
                return RawUsageMember::Fields(RawFields::Top(top));
            }
        }
        Protocol::OpenAiResponses => {
            if let Some(raw) = raw_non_null(top, "response") {
                let Ok(envelope) = raw_object(raw) else {
                    return RawUsageMember::Invalid;
                };
                if let Some(raw) = raw_non_null(&envelope, "usage") {
                    return RawUsageMember::nested(raw);
                }
                if raw_has_any(&envelope, &["input_tokens", "output_tokens"]) {
                    return RawUsageMember::Fields(RawFields::Nested(envelope));
                }
                return RawUsageMember::Absent;
            }
            if let Some(raw) = raw_non_null(top, "usage") {
                return RawUsageMember::nested(raw);
            }
            if raw_has_any(top, &["input_tokens", "output_tokens"]) {
                return RawUsageMember::Fields(RawFields::Top(top));
            }
        }
        Protocol::AnthropicMessages => {
            if let Some(raw) = raw_non_null(top, "message") {
                let Ok(envelope) = raw_object(raw) else {
                    return RawUsageMember::Invalid;
                };
                if let Some(raw) = raw_non_null(&envelope, "usage") {
                    return RawUsageMember::nested(raw);
                }
                return RawUsageMember::Absent;
            }
            if let Some(raw) = raw_non_null(top, "usage") {
                return RawUsageMember::nested(raw);
            }
            if raw_has_any(
                top,
                &[
                    "input_tokens",
                    "cache_creation_input_tokens",
                    "cache_read_input_tokens",
                    "output_tokens",
                ],
            ) {
                return RawUsageMember::Fields(RawFields::Top(top));
            }
        }
        Protocol::Gemini => {
            if let Some(raw) = raw_non_null(top, "usageMetadata") {
                return RawUsageMember::nested(raw);
            }
            if raw_has_any(
                top,
                &[
                    "promptTokenCount",
                    "candidatesTokenCount",
                    "thoughtsTokenCount",
                    "cachedContentTokenCount",
                ],
            ) {
                return RawUsageMember::Fields(RawFields::Top(top));
            }
        }
        Protocol::Ollama => {
            if raw_has_any(top, &["prompt_eval_count", "eval_count"]) {
                return RawUsageMember::Fields(RawFields::Top(top));
            }
        }
    }
    RawUsageMember::Absent
}

/// Read the protocol's counters. Any malformed counter, details object or
/// aggregate makes the whole report invalid, matching `readUsageFields`.
fn read_usage<F>(protocol: Protocol, mut read_counter: F) -> Result<RawUsage, ()>
where
    F: FnMut(&[&str]) -> Result<Option<i64>, ()>,
{
    match protocol {
        Protocol::OpenAiChat => {
            let input = read_counter(&["prompt_tokens"])?;
            let output = read_counter(&["completion_tokens"])?;
            let nested_cached = read_counter(&["prompt_tokens_details", "cached_tokens"])?;
            let flat_cached = read_counter(&["prompt_cache_hit_tokens"])?;
            let reasoning = read_counter(&["completion_tokens_details", "reasoning_tokens"])?;
            RawUsage {
                input,
                cached_read: nested_cached.or(flat_cached),
                output,
                reasoning,
            }
            .checked()
        }
        Protocol::OpenAiResponses => {
            let input = read_counter(&["input_tokens"])?;
            let output = read_counter(&["output_tokens"])?;
            let cached_read = read_counter(&["input_tokens_details", "cached_tokens"])?;
            let reasoning = read_counter(&["output_tokens_details", "reasoning_tokens"])?;
            RawUsage {
                input,
                cached_read,
                output,
                reasoning,
            }
            .checked()
        }
        Protocol::AnthropicMessages => {
            let uncached = read_counter(&["input_tokens"])?;
            let cache_write = read_counter(&["cache_creation_input_tokens"])?;
            let cached_read = read_counter(&["cache_read_input_tokens"])?;
            let output = read_counter(&["output_tokens"])?;
            let input = match (uncached, cache_write, cached_read) {
                (Some(uncached), Some(cache_write), Some(cache_read)) => Some(
                    uncached
                        .checked_add(cache_write)
                        .and_then(|sum| sum.checked_add(cache_read))
                        .ok_or(())?,
                ),
                _ => None,
            };
            RawUsage {
                input,
                cached_read,
                output,
                reasoning: None,
            }
            .checked()
        }
        Protocol::Gemini => {
            let input = read_counter(&["promptTokenCount"])?;
            let candidates = read_counter(&["candidatesTokenCount"])?;
            let reasoning = read_counter(&["thoughtsTokenCount"])?;
            let cached_read = read_counter(&["cachedContentTokenCount"])?;
            let output = match (candidates, reasoning) {
                (Some(candidates), Some(thoughts)) => {
                    Some(candidates.checked_add(thoughts).ok_or(())?)
                }
                _ => None,
            };
            RawUsage {
                input,
                cached_read,
                output,
                reasoning,
            }
            .checked()
        }
        Protocol::Ollama => {
            let input = read_counter(&["prompt_eval_count"])?;
            let output = read_counter(&["eval_count"])?;
            RawUsage {
                input,
                cached_read: None,
                output,
                reasoning: None,
            }
            .checked()
        }
    }
}

/// Project the protocol counters exactly like `NormalizeNative`: invalid clears
/// all counts, a lone reasoning count keeps `Missing`, and the legacy state
/// still needs prompt, cached and output together for `Complete`.
fn normalize_usage(raw: RawUsage) -> NativeUsageObservation {
    let usage = NativeUsage {
        input: raw.input,
        cached_read: raw.cached_read,
        output: raw.output,
        reasoning: raw.reasoning,
    };
    if usage.input.is_none() && usage.cached_read.is_none() && usage.output.is_none() {
        return NativeUsageObservation {
            state: NativeUsageState::Missing,
            usage,
        };
    }
    if let (Some(input), Some(cached_read)) = (usage.input, usage.cached_read) {
        if cached_read > input {
            return NativeUsageObservation::invalid();
        }
    }
    let state = if usage.input.is_some() && usage.cached_read.is_some() && usage.output.is_some() {
        NativeUsageState::Complete
    } else {
        NativeUsageState::Partial
    };
    NativeUsageObservation { state, usage }
}

fn counter(object: &Map<String, Value>, path: &[&str]) -> Result<Option<i64>, ()> {
    let mut current = object;
    for (index, key) in path.iter().enumerate() {
        let Some(raw) = non_null(current, key) else {
            return Ok(None);
        };
        if index + 1 == path.len() {
            return match raw.as_i64() {
                Some(value) if value >= 0 => Ok(Some(value)),
                _ => Err(()),
            };
        }
        current = raw.as_object().ok_or(())?;
    }
    Ok(None)
}

/// Read an exact counter from a raw object. Values are decoded only along the
/// counter path; an unrelated number is never interpreted and cannot erase a
/// valid counter.
fn raw_counter(object: &RawObject, path: &[&str]) -> Result<Option<i64>, ()> {
    let Some((key, rest)) = path.split_first() else {
        return Ok(None);
    };
    let Some(raw) = raw_non_null(object, key) else {
        return Ok(None);
    };
    if rest.is_empty() {
        return match integral_i64(raw) {
            Some(value) if value >= 0 => Ok(Some(value)),
            _ => Err(()),
        };
    }
    let details = raw_object(raw)?;
    raw_counter(&details, rest)
}

fn raw_object(raw: &RawValue) -> Result<RawObject, ()> {
    serde_json::from_str(raw.get()).map_err(|_| ())
}

fn raw_non_null<'a>(object: &'a RawObject, key: &str) -> Option<&'a RawValue> {
    object
        .get(key)
        .map(Box::as_ref)
        .filter(|raw| !raw_is_null(raw))
}

/// `hasCounters` for a raw object: only a present, non-null member arms the
/// envelope's top-level usage-object fallback.
fn raw_has_any(object: &RawObject, keys: &[&str]) -> bool {
    keys.iter().any(|key| raw_non_null(object, key).is_some())
}

fn raw_is_null(raw: &RawValue) -> bool {
    raw.get().trim() == "null"
}

/// Go's integer decode: an integral JSON number token only. Unlike a floating
/// parse, `-0` is the integer zero; fractions, exponents, strings and `null`
/// do not count.
fn integral_i64(raw: &RawValue) -> Option<i64> {
    let text = raw.get().trim();
    let digits = text.strip_prefix('-').unwrap_or(text);
    if digits.is_empty() || !digits.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    text.parse().ok()
}

fn non_null<'a>(object: &'a Map<String, Value>, key: &str) -> Option<&'a Value> {
    object.get(key).filter(|value| !value.is_null())
}

/// `hasCounters` in the Go oracle: only a present, non-null counter arms the
/// envelope's top-level usage-object fallback.
fn has_any(object: &Map<String, Value>, keys: &[&str]) -> bool {
    keys.iter().any(|key| non_null(object, key).is_some())
}

fn observe_model(raw: Option<&Value>) -> NativeModelObservation {
    let Some(raw) = raw else {
        return NativeModelObservation::default();
    };
    if raw.is_null() {
        return NativeModelObservation::default();
    }
    let Some(model) = raw.as_str() else {
        return NativeModelObservation {
            model: None,
            invalid: true,
        };
    };
    if model.is_empty() {
        return NativeModelObservation::default();
    }
    if !valid_model(model) {
        return NativeModelObservation {
            model: None,
            invalid: true,
        };
    }
    NativeModelObservation {
        model: Some(model.to_string()),
        invalid: false,
    }
}

/// Mirrors `responsemodel.validModel`: printable ASCII, at most 256 bytes and
/// no leading or trailing whitespace.
fn valid_model(model: &str) -> bool {
    model.len() <= NATIVE_MAX_MODEL_BYTES
        && model.trim() == model
        && model.bytes().all(|byte| (0x20..=0x7e).contains(&byte))
}
