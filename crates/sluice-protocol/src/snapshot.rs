// SPDX-License-Identifier: Apache-2.0
//! One immutable, bounded index into the inbound request body.
//!
//! Top-level fields are parsed exactly once. Every later stage (adapter
//! rewrites, validation, future metering) reuses this snapshot and never
//! re-parses the request body. Nested values such as `messages` stay as
//! `RawValue` bytes all the way to the upstream.

use std::borrow::Cow;
use std::cell::Cell;
use std::collections::BTreeMap;
use std::fmt;
use std::io::{self, Write};
#[cfg(debug_assertions)]
use std::sync::atomic::{AtomicU64, Ordering};

use serde::de::{self, DeserializeSeed, MapAccess, SeqAccess, Visitor};
use serde::Deserializer;
use serde_json::value::RawValue;
use serde_json::{Map, Number, Value};

use crate::protocol::Protocol;

mod selected;
pub(crate) use selected::{decode_number_tokens, NumberTokenSource, BODY_OVERRIDE_MAX_DEPTH};

const MAX_REQUEST_FIELDS: usize = 512;
const MAX_OPTION_FIELDS: usize = 16;
const MAX_ALIAS_BYTES: usize = 1024;
/// Absolute input/output ceiling for the selected conversation operation.
pub const SELECTED_REQUEST_MAX_BYTES: usize = 512 << 20;

/// Test-only observation counter, compiled only when debug assertions are on
/// (the test profile). Production release builds pay nothing; the parse-once
/// test asserts that one client request increments it exactly once between
/// entry and upstream dispatch. A dedicated integration test binary keeps the
/// counter free of unrelated concurrent requests.
#[cfg(debug_assertions)]
static PARSE_COUNT: AtomicU64 = AtomicU64::new(0);

#[cfg(debug_assertions)]
pub fn parse_count() -> u64 {
    PARSE_COUNT.load(Ordering::SeqCst)
}

#[cfg(debug_assertions)]
pub fn reset_parse_count() {
    PARSE_COUNT.store(0, Ordering::SeqCst);
}

type Fields<'a> = BTreeMap<Cow<'a, str>, (&'a str, IndexedValue<'a>)>;

#[derive(Debug)]
enum IndexedValue<'a> {
    Raw(&'a RawValue),
    Span(&'a str),
}

impl<'a> IndexedValue<'a> {
    fn get(&self) -> &'a str {
        match self {
            Self::Raw(raw) => raw.get(),
            Self::Span(span) => span,
        }
    }
}

/// Top-level body fields an adapter may replace or add. Values are already
/// serialized JSON, so applying them never requires a second parse of the
/// client body.
#[derive(Debug, Clone, Default)]
pub struct BodyOverrides {
    overrides: BTreeMap<String, String>,
    defaults: BTreeMap<String, String>,
}

impl BodyOverrides {
    pub fn new() -> Self {
        Self::default()
    }

    /// Replace or add a field unconditionally.
    pub fn insert(&mut self, key: impl Into<String>, raw_json: String) {
        self.overrides.insert(key.into(), raw_json);
    }

    /// Alias for `insert`, to make the intent explicit at call sites.
    pub fn insert_override(&mut self, key: impl Into<String>, raw_json: String) {
        self.insert(key, raw_json);
    }

    /// Add a field only when the client body did not contain it.
    pub fn insert_default(&mut self, key: impl Into<String>, raw_json: String) {
        self.defaults.insert(key.into(), raw_json);
    }

    pub fn is_empty(&self) -> bool {
        self.overrides.is_empty() && self.defaults.is_empty()
    }

    pub fn get(&self, key: &str) -> Option<&str> {
        self.overrides.get(key).map(String::as_str)
    }

    /// Upper bound on the bytes these fields add to a rewritten body. Keys are
    /// serialized the same way the rewrite serializes them, so a quoted or
    /// escaped adapter key cannot make this understate the allocation.
    pub fn size_bound(&self) -> Option<usize> {
        let mut total = 0usize;
        for (key, value) in self.overrides.iter() {
            let key_bytes = serde_json::to_string(key).ok()?.len();
            total = total
                .checked_add(key_bytes)?
                .checked_add(value.len())?
                .checked_add(2)?;
        }
        for (key, value) in self.defaults_iter() {
            let key_bytes = serde_json::to_string(key).ok()?.len();
            total = total
                .checked_add(key_bytes)?
                .checked_add(value.len())?
                .checked_add(2)?;
        }
        Some(total)
    }

    /// Default value applied only when the client body omits the field.
    pub fn default_value(&self, key: &str) -> Option<&str> {
        self.defaults.get(key).map(String::as_str)
    }

    /// Alias used by the scheduler when reading an effective adapter default.
    pub fn get_default(&self, key: &str) -> Option<&str> {
        self.default_value(key)
    }

    pub fn iter(&self) -> impl Iterator<Item = (&str, &str)> {
        self.overrides.iter().map(|(k, v)| (k.as_str(), v.as_str()))
    }

    pub(crate) fn defaults_iter(&self) -> impl Iterator<Item = (&str, &str)> {
        self.defaults.iter().map(|(k, v)| (k.as_str(), v.as_str()))
    }
}

/// A bounded index into the inbound body, not a copy of its JSON values.
#[derive(Debug)]
pub struct RequestSnapshot<'a> {
    fields: Fields<'a>,
    chat_options: Option<Fields<'a>>,
    body_len: usize,
}

impl<'a> RequestSnapshot<'a> {
    /// Parse the body exactly once. Errors are client-safe strings; a duplicate
    /// decoded top-level key names the exact field, including an escaped alias
    /// such as `"m\u006fdel"` colliding with `"model"`.
    pub fn parse(body: &'a [u8], protocol: Protocol) -> Result<(Self, String, bool), String> {
        #[cfg(debug_assertions)]
        PARSE_COUNT.fetch_add(1, Ordering::SeqCst);
        let fields = parse_object(body, MAX_REQUEST_FIELDS, "").map_err(|error| {
            if error.contains("duplicate field") {
                error
            } else {
                "the request body must be a JSON object with at most 512 fields".to_string()
            }
        })?;
        Self::from_fields(body.len(), protocol, fields, true)
    }

    /// Index a gateway-selected request under the admitted byte cap and Go's
    /// structural limits. The standalone rewrite's local field limits do not
    /// apply: the selected codec decides whether a valid field is supported.
    pub fn parse_selected(
        body: &'a [u8],
        protocol: Protocol,
        hard_cap: usize,
    ) -> Result<(Self, String, bool), String> {
        if hard_cap == 0 || hard_cap > SELECTED_REQUEST_MAX_BYTES || body.len() > hard_cap {
            return Err("request exceeds the selected byte limit".to_owned());
        }
        #[cfg(debug_assertions)]
        PARSE_COUNT.fetch_add(1, Ordering::SeqCst);
        let fields =
            selected::index(body).map_err(|_| "invalid selected request JSON".to_owned())?;
        Self::from_fields(body.len(), protocol, fields, false)
    }

    fn from_fields(
        body_len: usize,
        protocol: Protocol,
        fields: Fields<'a>,
        rewrite_options: bool,
    ) -> Result<(Self, String, bool), String> {
        let model = match fields.get("model") {
            Some((_, raw)) => serde_json::from_str::<String>(raw.get())
                .ok()
                .filter(|model| !model.is_empty() && raw.get().len() <= MAX_ALIAS_BYTES + 2)
                .ok_or_else(|| {
                    "model must be a non-empty string of at most 1024 encoded bytes".to_string()
                })?,
            // Gemini takes the model from the request path; the body has none.
            None if protocol.model_in_path() => String::new(),
            None => {
                return Err(
                    "model must be a non-empty string of at most 1024 encoded bytes".to_string(),
                )
            }
        };
        let stream = match fields.get("stream") {
            Some((_, raw)) => serde_json::from_str::<bool>(raw.get())
                .map_err(|_| "stream must be a boolean".to_string())?,
            None => protocol.default_stream(),
        };
        let chat_options = if rewrite_options && protocol == Protocol::OpenAiChat && stream {
            Some(match fields.get("stream_options") {
                Some((_, raw)) if raw.get() != "null" => {
                    parse_object(raw.get().as_bytes(), MAX_OPTION_FIELDS, "stream_options.")
                        .map_err(|error| {
                            if error.contains("duplicate field") {
                                error
                            } else {
                                "stream_options must be an object with at most 16 fields"
                                    .to_string()
                            }
                        })?
                }
                _ => Fields::new(),
            })
        } else {
            None
        };
        Ok((
            Self {
                fields,
                chat_options,
                body_len,
            },
            model,
            stream,
        ))
    }

    /// Rewrite only the model, preserving every other field byte for byte.
    pub fn rewrite(&self, upstream_model: &str) -> Vec<u8> {
        self.rewrite_with(upstream_model, &BodyOverrides::default())
    }

    /// Copy the indexed top-level fields back out without adding a model.
    /// Gemini carries the model in the path, so the same-protocol relay must
    /// not invent a body field the client never sent. Nested values stay
    /// byte-for-byte raw; only the top-level object is re-framed.
    pub fn unchanged_body(&self) -> Vec<u8> {
        let mut out = Vec::with_capacity(self.body_len);
        out.push(b'{');
        for (index, (_, (raw_key, value))) in self.fields.iter().enumerate() {
            if index > 0 {
                out.push(b',');
            }
            out.extend_from_slice(raw_key.as_bytes());
            out.push(b':');
            out.extend_from_slice(value.get().as_bytes());
        }
        out.push(b'}');
        out
    }

    /// Rewrite the model and apply declarative adapter overrides. Keys and
    /// values that are not overridden are copied verbatim, so no nested value
    /// is ever deserialized here.
    pub fn rewrite_with(&self, upstream_model: &str, overrides: &BodyOverrides) -> Vec<u8> {
        self.rewrite_with_layers(upstream_model, overrides, &BodyOverrides::default(), &[])
    }

    /// One-pass rewrite with a final, highest-priority layer of enforced fields
    /// and a set of client fields to drop. The quota validator uses this to put
    /// the exact reserved output cap on the wire and to remove a conflicting
    /// dialect alias, without parsing or buffering the body a second time.
    pub fn rewrite_with_layers(
        &self,
        upstream_model: &str,
        overrides: &BodyOverrides,
        enforced: &BodyOverrides,
        removed: &[&str],
    ) -> Vec<u8> {
        let capacity = self
            .rewrite_size_bound(upstream_model, overrides, enforced, removed)
            .expect("rewrite size must fit in usize");
        let mut out = Vec::with_capacity(capacity);
        self.write_rewrite(&mut out, upstream_model, overrides, enforced, removed)
            .expect("writing JSON to Vec cannot fail");
        out
    }

    fn write_rewrite(
        &self,
        out: &mut impl Write,
        upstream_model: &str,
        overrides: &BodyOverrides,
        enforced: &BodyOverrides,
        removed: &[&str],
    ) -> io::Result<()> {
        out.write_all(b"{\"model\":")?;
        serde_json::to_writer(&mut *out, upstream_model)?;
        let chat_options_suppressed =
            overrides.get("stream_options").is_some() || enforced.get("stream_options").is_some();
        let chat_options = self
            .chat_options
            .as_ref()
            .filter(|_| !chat_options_suppressed);
        for (key, (raw_key, value)) in &self.fields {
            if key == "model"
                || overrides.get(key).is_some()
                || enforced.get(key).is_some()
                || removed.iter().any(|removed| *removed == key.as_ref())
            {
                continue;
            }
            if key == "stream_options" && self.chat_options.is_some() {
                continue;
            }
            write_field(out, raw_key, value.get())?;
        }
        for (key, raw) in overrides
            .iter()
            .filter(|(key, _)| enforced.get(key).is_none())
            .chain(enforced.iter())
        {
            if key != "model" {
                write_named_raw(out, key, raw)?;
            }
        }
        let default_applies = |key: &str| {
            key != "model"
                && !(key == "stream_options" && chat_options.is_some())
                && !self.fields.contains_key(key)
                && overrides.get(key).is_none()
                && enforced.get(key).is_none()
        };
        for (key, raw) in overrides.defaults_iter() {
            if default_applies(key) && enforced.default_value(key).is_none() {
                write_named_raw(out, key, raw)?;
            }
        }
        for (key, raw) in enforced.defaults_iter() {
            if default_applies(key) {
                write_named_raw(out, key, raw)?;
            }
        }
        if let Some(options) = chat_options {
            out.write_all(b",\"stream_options\":{\"include_usage\":true")?;
            for (key, (raw_key, value)) in options {
                if key != "include_usage" {
                    write_field(out, raw_key, value.get())?;
                }
            }
            out.write_all(b"}")?;
        }
        out.write_all(b"}")
    }

    /// Checked encoded size for [`RequestSnapshot::rewrite_with_layers`].
    /// Count the same writes without allocating or reading raw field values.
    pub fn rewrite_size_bound(
        &self,
        upstream_model: &str,
        overrides: &BodyOverrides,
        enforced: &BodyOverrides,
        removed: &[&str],
    ) -> Option<usize> {
        let mut count = CountBytes(0);
        self.write_rewrite(&mut count, upstream_model, overrides, enforced, removed)
            .ok()?;
        Some(count.0)
    }

    pub fn model(&self) -> Option<String> {
        self.fields
            .get("model")
            .map(|(_, raw)| raw.get())
            .and_then(|raw| serde_json::from_str::<String>(raw).ok())
    }

    /// Raw JSON for one top-level client field, exactly as it appeared in the
    /// body. Quota validation reads cost-amplifying fields from this bounded
    /// index instead of deserializing the whole request again.
    pub fn raw_field(&self, key: &str) -> Option<&str> {
        self.fields.get(key).map(|(_, raw)| raw.get())
    }

    /// Borrowed raw JSON value for metadata fields the scheduler inspects
    /// without walking nested `messages`.
    pub fn raw_value(&self, name: &str) -> Option<&'a serde_json::value::RawValue> {
        match &self.fields.get(name)?.1 {
            IndexedValue::Raw(raw) => Some(raw),
            // The selected codec uses `raw_field` to consume its indexed spans.
            IndexedValue::Span(span) => serde_json::from_str(span).ok(),
        }
    }

    /// Resolve the field value a downstream adapter will actually send:
    /// an unconditional adapter override wins over the client value, which
    /// wins over a `body_defaults` entry. This mirrors `rewrite_with` for
    /// top-level fields without re-reading the request body.
    pub fn effective_raw_field<'s>(
        &'s self,
        adapter: &'s dyn crate::adapter::Adapter,
        key: &str,
    ) -> Option<&'s str> {
        if let Some(value) = adapter.body_overrides().get(key) {
            return Some(value);
        }
        if let Some(value) = self.raw_field(key) {
            return Some(value);
        }
        adapter.body_overrides().default_value(key)
    }

    /// Byte length of the original request body. The scheduler uses it for a
    /// conservative context-window estimate; it is not a token count.
    pub fn body_len(&self) -> usize {
        self.body_len
    }

    /// Names of the top-level fields in the snapshot. The cross-request codec
    /// uses this to reject options the pinned Sluice policy does not admit.
    pub(crate) fn field_names(&self) -> impl Iterator<Item = &str> + '_ {
        self.fields.keys().map(|key| key.as_ref())
    }

    /// Whether a top-level field is present and has a non-empty value. `null`,
    /// `[]` and `{}` count as empty for capability filters.
    pub fn has_nonempty_field(&self, name: &str) -> bool {
        self.raw_field(name).is_some_and(|raw| {
            let value = raw.trim();
            value != "null" && value != "[]" && value != "{}"
        })
    }

    /// Effective upper bound on output tokens requested by the client. Chat
    /// uses `max_completion_tokens` (falling back to legacy `max_tokens`),
    /// Responses uses `max_output_tokens`, and Messages uses `max_tokens`.
    /// Invalid or non-integer values are ignored here; strict request-field
    /// validation belongs to the quota layer.
    pub fn requested_output_tokens(&self) -> Option<u64> {
        ["max_output_tokens", "max_completion_tokens", "max_tokens"]
            .iter()
            .filter_map(|name| self.raw_field(name))
            .find_map(|raw| serde_json::from_str::<u64>(raw).ok())
    }

    /// Conservative input-size estimate for capability/context filtering.
    /// Four bytes per token is the usual rule of thumb; rounding up keeps the
    /// estimate from under-counting a request that is near a window boundary.
    /// It is deliberately an estimate: exact tokenization is model-specific.
    pub fn estimated_input_tokens(&self) -> u64 {
        (self.body_len as u64).div_ceil(4).max(1)
    }

    /// Cheap scan for image-bearing message content, used only by the
    /// capability hard filter. It deliberately does not deserialize nested
    /// values: the one request snapshot is reused and never parsed again.
    /// False positives can only over-constrain a candidate that explicitly
    /// declares `vision = false`; the protocol defaults allow vision.
    pub fn may_reference_images(&self) -> bool {
        let has_image_marker = |raw: &IndexedValue<'_>| {
            let bytes = raw.get().as_bytes();
            bytes.windows(11).any(|w| w == b"\"image_url\"")
                || bytes.windows(13).any(|w| w == b"\"input_image\"")
                || contains_json_pair(bytes, b"\"type\"", b"\"image\"")
        };
        ["messages", "input", "system"]
            .iter()
            .filter_map(|name| self.fields.get(*name).map(|(_, raw)| raw))
            .any(has_image_marker)
    }
}

/// Find a JSON object member `"key" : "value"`, allowing arbitrary whitespace
/// around the colon. Both needles include their quotes, so plain text cannot
/// accidentally look like a typed content block.
fn contains_json_pair(haystack: &[u8], key: &[u8], value: &[u8]) -> bool {
    let mut offset = 0;
    while let Some(found) = haystack[offset..]
        .windows(key.len())
        .position(|window| window == key)
    {
        let mut index = offset + found + key.len();
        while haystack.get(index).is_some_and(u8::is_ascii_whitespace) {
            index += 1;
        }
        if haystack.get(index) != Some(&b':') {
            offset = offset + found + 1;
            continue;
        }
        index += 1;
        while haystack.get(index).is_some_and(u8::is_ascii_whitespace) {
            index += 1;
        }
        if haystack
            .get(index..index + value.len())
            .is_some_and(|slice| slice == value)
        {
            return true;
        }
        offset = offset + found + 1;
    }
    false
}

struct CountBytes(usize);

impl Write for CountBytes {
    fn write(&mut self, bytes: &[u8]) -> io::Result<usize> {
        self.0 = self
            .0
            .checked_add(bytes.len())
            .ok_or_else(|| io::Error::other("rewrite size overflow"))?;
        Ok(bytes.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

fn write_field(out: &mut impl Write, key: &str, value: &str) -> io::Result<()> {
    out.write_all(b",")?;
    out.write_all(key.as_bytes())?;
    out.write_all(b":")?;
    out.write_all(value.as_bytes())
}

fn write_named_raw(out: &mut impl Write, key: &str, raw: &str) -> io::Result<()> {
    out.write_all(b",")?;
    serde_json::to_writer(&mut *out, key)?;
    out.write_all(b":")?;
    out.write_all(raw.as_bytes())
}

fn parse_object<'a>(
    input: &'a [u8],
    max_fields: usize,
    context: &'static str,
) -> Result<Fields<'a>, String> {
    struct ObjectVisitor(usize, &'static str);

    impl<'a> Visitor<'a> for ObjectVisitor {
        type Value = Fields<'a>;

        fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
            f.write_str("a JSON object")
        }

        fn visit_map<M: MapAccess<'a>>(self, mut map: M) -> Result<Self::Value, M::Error> {
            let mut fields = Fields::new();
            let mut count = 0;
            while let Some(raw_key) = map.next_key::<&RawValue>()? {
                count += 1;
                if count > self.0 {
                    return Err(de::Error::custom("too many object fields"));
                }
                let quoted = raw_key.get();
                let key = &quoted[1..quoted.len() - 1];
                // Keys stay borrowed from the admitted body. Go applies only
                // the body bound and the field-count bound, so a per-key byte
                // cap would reject input Go accepts. An escaped key allocates
                // at most its decoded form, still bounded by that body.
                let name = if key.contains('\\') {
                    Cow::Owned(serde_json::from_str(quoted).map_err(de::Error::custom)?)
                } else {
                    Cow::Borrowed(key)
                };
                // Any duplicate decoded key is refused, including an escaped
                // alias that decodes to the same name. The error names the
                // decoded field and the nesting context.
                if fields.contains_key(name.as_ref()) {
                    return Err(de::Error::custom(format!(
                        "duplicate field {}{:?}",
                        self.1, name
                    )));
                }
                fields.insert(name, (quoted, IndexedValue::Raw(map.next_value()?)));
            }
            Ok(fields)
        }
    }

    let mut de = serde_json::Deserializer::from_slice(input);
    let fields = de
        .deserialize_map(ObjectVisitor(max_fields, context))
        .map_err(|error| error.to_string())?;
    de.end().map_err(|error| error.to_string())?;
    Ok(fields)
}

/// Whether strict decoding failed because one object repeated a key or because
/// the value was otherwise malformed. Callers map both to a request error, but
/// keeping them apart lets the cross-request codec report the reason Sluice
/// reports without echoing the key.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum StrictJsonError {
    Invalid,
    DuplicateKey,
}

/// Decode one JSON value while rejecting a repeated object key at any
/// depth. Duplicate tracking happens inside the same deserialization that
/// builds the [`Value`], so a supported field is not walked twice.
pub(crate) fn strict_json_value(input: &str) -> Result<Value, StrictJsonError> {
    struct StrictValueSeed<'a>(&'a Cell<bool>);

    impl<'de, 'a> DeserializeSeed<'de> for StrictValueSeed<'a> {
        type Value = Value;

        fn deserialize<D>(self, deserializer: D) -> Result<Self::Value, D::Error>
        where
            D: Deserializer<'de>,
        {
            deserializer.deserialize_any(StrictValueVisitor { duplicate: self.0 })
        }
    }

    struct StrictValueVisitor<'a> {
        duplicate: &'a Cell<bool>,
    }

    impl<'de, 'a> Visitor<'de> for StrictValueVisitor<'a> {
        type Value = Value;

        fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
            formatter.write_str("a JSON value without repeated object keys")
        }

        fn visit_bool<E>(self, value: bool) -> Result<Self::Value, E> {
            Ok(Value::Bool(value))
        }

        fn visit_i64<E>(self, value: i64) -> Result<Self::Value, E> {
            Ok(Value::Number(value.into()))
        }

        fn visit_u64<E>(self, value: u64) -> Result<Self::Value, E> {
            Ok(Value::Number(value.into()))
        }

        fn visit_f64<E>(self, value: f64) -> Result<Self::Value, E> {
            Ok(Number::from_f64(value).map_or(Value::Null, Value::Number))
        }

        fn visit_str<E>(self, value: &str) -> Result<Self::Value, E>
        where
            E: de::Error,
        {
            Ok(Value::String(value.to_owned()))
        }

        fn visit_string<E>(self, value: String) -> Result<Self::Value, E> {
            Ok(Value::String(value))
        }

        fn visit_none<E>(self) -> Result<Self::Value, E> {
            Ok(Value::Null)
        }

        fn visit_some<D>(self, deserializer: D) -> Result<Self::Value, D::Error>
        where
            D: Deserializer<'de>,
        {
            StrictValueSeed(self.duplicate).deserialize(deserializer)
        }

        fn visit_unit<E>(self) -> Result<Self::Value, E> {
            Ok(Value::Null)
        }

        fn visit_seq<A>(self, mut sequence: A) -> Result<Self::Value, A::Error>
        where
            A: SeqAccess<'de>,
        {
            let mut values = Vec::new();
            while let Some(value) = sequence.next_element_seed(StrictValueSeed(self.duplicate))? {
                values.push(value);
            }
            Ok(Value::Array(values))
        }

        fn visit_map<A>(self, mut object: A) -> Result<Self::Value, A::Error>
        where
            A: MapAccess<'de>,
        {
            let mut values = Map::new();
            while let Some(key) = object.next_key::<String>()? {
                if values.contains_key(&key) {
                    self.duplicate.set(true);
                    return Err(de::Error::custom("duplicate object key"));
                }
                let value = object.next_value_seed(StrictValueSeed(self.duplicate))?;
                values.insert(key, value);
            }
            Ok(Value::Object(values))
        }
    }

    let duplicate = Cell::new(false);
    let mut deserializer = serde_json::Deserializer::from_str(input);
    let value = StrictValueSeed(&duplicate)
        .deserialize(&mut deserializer)
        .map_err(|_| {
            if duplicate.get() {
                StrictJsonError::DuplicateKey
            } else {
                StrictJsonError::Invalid
            }
        })?;
    deserializer.end().map_err(|_| StrictJsonError::Invalid)?;
    Ok(value)
}

#[cfg(test)]
mod tests {
    use std::fmt::Write as _;

    use super::*;

    #[test]
    fn strict_json_value_rejects_nested_duplicates_in_one_walk() {
        for body in [
            r#"{"role":"user","role":"assistant"}"#,
            r#"{"r\u006fle":"user","role":"assistant"}"#,
            r#"{"content":[{"type":"text","type":"refusal"}]}"#,
            r#"{"schema":{"type":"object","type":"array"}}"#,
        ] {
            assert_eq!(
                strict_json_value(body),
                Err(StrictJsonError::DuplicateKey),
                "{body}"
            );
        }
        assert_eq!(
            strict_json_value(r#"{"r\u006fle":"user","type":"text"}"#),
            Ok(serde_json::json!({"role": "user", "type": "text"}))
        );
    }

    #[test]
    fn bounds_top_level_fields_including_duplicates() {
        let mut body = String::from(r#"{"model":"alias""#);
        for i in 0..511 {
            write!(body, ",\"f{i}\":0").unwrap();
        }
        body.push('}');
        assert!(RequestSnapshot::parse(body.as_bytes(), Protocol::OpenAiChat).is_ok());
        body.insert_str(body.len() - 1, r#", "model":"alias""#);
        assert!(RequestSnapshot::parse(body.as_bytes(), Protocol::OpenAiChat).is_err());
    }

    #[test]
    fn long_keys_are_indexed_instead_of_refused_before_decode() {
        // Go's admission has no per-key byte limit; only the body bound and
        // the field count apply. The snapshot must reach the same decoder
        // decision instead of failing as an invalid body first.
        let body = |key: &str| format!(r#"{{"model":"alias","{key}":0}}"#);
        for key in ["x".repeat(257), r"\u0078".repeat(43)] {
            assert!(RequestSnapshot::parse(body(&key).as_bytes(), Protocol::OpenAiChat).is_ok());
        }
    }

    #[test]
    fn bounds_only_the_stream_options_object_it_rewrites() {
        let options = (0..17)
            .map(|i| format!(r#""f{i}":0"#))
            .collect::<Vec<_>>()
            .join(",");
        let body = format!(r#"{{"model":"alias","stream":true,"stream_options":{{{options}}}}}"#);
        assert!(RequestSnapshot::parse(body.as_bytes(), Protocol::OpenAiChat).is_err());
        let (parsed, _, _) =
            RequestSnapshot::parse(body.as_bytes(), Protocol::OpenAiResponses).unwrap();
        assert!(String::from_utf8(parsed.rewrite("real"))
            .unwrap()
            .contains(&options));
    }

    #[test]
    fn rewrites_escaped_names_and_preserves_opaque_raw_values() {
        let body = br#"{"mod\u0065l":"alias","stream":true,"stream_options":{"include_usage":false,"future":{ "stats": [1e+002, "\u0061"] }},"u\u006eknown":[ {"large":900719925474099312345} ]}"#;
        let (parsed, alias, stream) = RequestSnapshot::parse(body, Protocol::OpenAiChat).unwrap();
        assert_eq!(alias, "alias");
        assert!(stream);
        assert_eq!(
            parsed.rewrite("provider/\"model"),
            br#"{"model":"provider/\"model","stream":true,"u\u006eknown":[ {"large":900719925474099312345} ],"stream_options":{"include_usage":true,"future":{ "stats": [1e+002, "\u0061"] }}}"#
        );
    }

    #[test]
    fn duplicate_decoded_top_level_keys_are_rejected_with_the_field_name() {
        for body in [
            r#"{"model":"alias","model":"alias2"}"#,
            // An escaped alias decodes to the same key as the plain one.
            r#"{"model":"alias","m\u006fdel":"alias2"}"#,
            r#"{"model":"alias","stream":true,"stream_options":{"include_usage":true,"include_\u0075sage":false}}"#,
        ] {
            let error = RequestSnapshot::parse(body.as_bytes(), Protocol::OpenAiChat)
                .expect_err("duplicate keys are refused");
            assert!(
                error.contains("duplicate field"),
                "unexpected error for {body}: {error}"
            );
        }
        let error = RequestSnapshot::parse(
            br#"{"model":"alias","model":"alias2"}"#.as_slice(),
            Protocol::OpenAiChat,
        )
        .unwrap_err();
        assert!(error.contains("\"model\""), "{error}");
    }

    #[test]
    fn passes_a_near_limit_nested_object_without_indexing_its_members() {
        let members = r#""k":0,"#.repeat(170_000);
        let input = format!(r#"{{"model":"alias","messages":{{{members}"end":1}}}}"#);
        let (parsed, _, _) =
            RequestSnapshot::parse(input.as_bytes(), Protocol::OpenAiChat).unwrap();
        let expected = format!(r#"{{"model":"real","messages":{{{members}"end":1}}}}"#);
        assert_eq!(parsed.rewrite("real"), expected.as_bytes());
    }

    #[test]
    fn creates_options_when_missing_or_null() {
        for body in [
            r#"{"model":"alias","stream":true}"#,
            r#"{"model":"alias","stream_options":null,"stream":true}"#,
        ] {
            let (parsed, _, _) =
                RequestSnapshot::parse(body.as_bytes(), Protocol::OpenAiChat).unwrap();
            assert_eq!(
                parsed.rewrite("real"),
                br#"{"model":"real","stream":true,"stream_options":{"include_usage":true}}"#
            );
        }
    }

    #[test]
    fn rejects_non_objects_malformed_json_and_bad_control_fields() {
        for body in [
            r#"[]"#,
            r#"{"model":"alias","messages":[0,]}"#,
            r#"{"model":"alias"}{}"#,
            r#"{"model":""}"#,
            r#"{"model":"alias","stream":1}"#,
            r#"{"model":"alias","stream":true,"stream_options":7}"#,
        ] {
            assert!(RequestSnapshot::parse(body.as_bytes(), Protocol::OpenAiChat).is_err());
        }
        let long_model = format!(r#"{{"model":"{}"}}"#, "x".repeat(1025));
        assert!(RequestSnapshot::parse(long_model.as_bytes(), Protocol::OpenAiChat).is_err());
    }

    #[test]
    fn defaults_fill_only_missing_fields() {
        let body = br#"{"model":"alias","temperature":0.2,"messages":[]}"#;
        let (parsed, _, _) = RequestSnapshot::parse(body, Protocol::OpenAiChat).unwrap();
        let mut overrides = BodyOverrides::new();
        overrides.insert_default("temperature", "0.9".into());
        overrides.insert_default("top_k", "42".into());
        let rewritten = String::from_utf8(parsed.rewrite_with("real", &overrides)).unwrap();
        assert!(rewritten.contains(r#""temperature":0.2"#), "{rewritten}");
        assert!(rewritten.contains(r#""top_k":42"#), "{rewritten}");
        assert!(!rewritten.contains(r#""temperature":0.9"#), "{rewritten}");
    }

    #[test]
    fn layered_rewrite_only_emits_winning_values_for_absent_client_fields() {
        let (parsed, _, _) =
            RequestSnapshot::parse(br#"{"model":"alias"}"#, Protocol::OpenAiChat).unwrap();
        let mut adapter = BodyOverrides::new();
        adapter.insert_override("n", "2".into());
        adapter.insert_default("n", "8".into());
        adapter.insert_default("thinking", r#"{"budget_tokens":100}"#.into());
        adapter.insert_default("max_tokens", "50".into());
        let mut enforced = BodyOverrides::new();
        enforced.insert_override("max_tokens", "10".into());
        enforced.insert_default("n", "16".into());
        enforced.insert_default("thinking", r#"{"budget_tokens":80}"#.into());

        let wire = parsed.rewrite_with_layers("real", &adapter, &enforced, &[]);
        assert_eq!(
            wire,
            br#"{"model":"real","n":2,"max_tokens":10,"thinking":{"budget_tokens":80}}"#
        );
        assert_eq!(
            parsed.rewrite_size_bound("real", &adapter, &enforced, &[]),
            Some(wire.len())
        );

        adapter.insert_override("thinking", r#"{"budget_tokens":40}"#.into());
        let wire = parsed.rewrite_with_layers("real", &adapter, &enforced, &[]);
        assert_eq!(
            wire,
            br#"{"model":"real","n":2,"thinking":{"budget_tokens":40},"max_tokens":10}"#
        );
        assert_eq!(
            parsed.rewrite_size_bound("real", &adapter, &enforced, &[]),
            Some(wire.len())
        );
    }

    #[test]
    fn capability_metadata_is_read_from_the_one_snapshot() {
        let body = br#"{"model":"alias","max_tokens":256,"max_output_tokens":1024,"tools":[{"type":"function"}],"messages":[{"role":"user","content":"describe this"}]}"#;
        let (parsed, _, _) = RequestSnapshot::parse(body, Protocol::OpenAiChat).unwrap();
        assert!(parsed.has_nonempty_field("tools"));
        assert!(!parsed.has_nonempty_field("tool_choice"));
        assert_eq!(parsed.requested_output_tokens(), Some(1024));
        assert!(!parsed.may_reference_images());
        assert_eq!(
            parsed.estimated_input_tokens(),
            (body.len() as u64).div_ceil(4)
        );
        assert_eq!(parsed.body_len(), body.len());

        // An empty array is not a tools requirement.
        let (empty, _, _) =
            RequestSnapshot::parse(br#"{"model":"alias","tools":[]}"#, Protocol::OpenAiChat)
                .unwrap();
        assert!(!empty.has_nonempty_field("tools"));
    }

    #[test]
    fn image_detection_handles_each_protocol_shape_without_nested_parsing() {
        for body in [
            r#"{"model":"alias","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}"#,
            r#"{"model":"alias","input":[{"type":"input_image","image_url":"x"}]}"#,
            r#"{"model":"alias","messages":[{"role":"user","content":[{"type" : "image","source":{"data":"x"}}]}]}"#,
            r#"{"model":"alias","system":[{"type":"image","source":{"data":"x"}}]}"#,
        ] {
            let (parsed, _, _) =
                RequestSnapshot::parse(body.as_bytes(), Protocol::OpenAiChat).unwrap();
            assert!(parsed.may_reference_images(), "{body}");
        }
        // A text mention of the word image is not a typed image block.
        let (text, _, _) = RequestSnapshot::parse(
            br#"{"model":"alias","messages":[{"role":"user","content":"draw an image"}]}"#,
            Protocol::OpenAiChat,
        )
        .unwrap();
        assert!(!text.may_reference_images());
    }

    #[test]
    fn overrides_replace_top_level_fields_without_reparsing() {
        let body =
            br#"{"model":"alias","temperature":0.2,"messages":[{"role":"user","content":"hi"}]}"#;
        let (parsed, _, _) = RequestSnapshot::parse(body, Protocol::OpenAiChat).unwrap();
        let mut overrides = BodyOverrides::new();
        overrides.insert_override("temperature", "0.9".into());
        overrides.insert_override("top_k", "42".into());
        let rewritten = String::from_utf8(parsed.rewrite_with("real", &overrides)).unwrap();
        assert!(rewritten.contains(r#""temperature":0.9"#), "{rewritten}");
        assert!(rewritten.contains(r#""top_k":42"#), "{rewritten}");
        assert!(!rewritten.contains(r#""temperature":0.2"#), "{rewritten}");
        assert!(rewritten.contains(r#""messages":[{"role":"user","content":"hi"}]"#));
    }
}
