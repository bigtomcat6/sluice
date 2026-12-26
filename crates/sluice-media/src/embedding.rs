// SPDX-License-Identifier: Apache-2.0
//! Read a batch of embedding inputs and match every returned vector to it.

use std::{borrow::Cow, fmt, marker::PhantomData};

use serde::de::{Deserialize, Deserializer, SeqAccess, Visitor};
use serde_json::value::RawValue;

use crate::{Fields, MediaError, Problem};

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum Encoding {
    #[default]
    Float,
    /// Standard padded base64 of little-endian, 32-bit floating point values.
    Base64,
}

#[derive(Clone, PartialEq, Eq)]
pub struct EmbeddingRequest<'a> {
    pub model: Cow<'a, str>,
    pub input_count: usize,
    /// Total UTF-8 bytes after unescaping, zero for token IDs.
    pub input_bytes: u64,
    /// Total IDs across all sequences. Text has no known token count.
    pub token_count: Option<u64>,
    pub dimensions: Option<u32>,
    /// An absent format requests the default float array.
    pub encoding_format: Option<Encoding>,
}

impl fmt::Debug for EmbeddingRequest<'_> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("EmbeddingRequest")
            .field("input_count", &self.input_count)
            .field("input_bytes", &self.input_bytes)
            .field("token_count", &self.token_count)
            .field("dimensions", &self.dimensions)
            .field("encoding_format", &self.encoding_format)
            .finish_non_exhaustive()
    }
}

impl<'a> EmbeddingRequest<'a> {
    pub fn parse(body: &'a [u8]) -> Result<Self, MediaError> {
        let fields = Fields::parse(body)?;
        let model = fields.required_text("model")?;
        let input = required(&fields, "input")?;
        let dimensions = integer::<u32>(&fields, "dimensions")?;
        if dimensions == Some(0) {
            return Err(invalid("dimensions"));
        }
        let encoding_format = match fields.text("encoding_format")?.as_deref() {
            None => None,
            Some("float") => Some(Encoding::Float),
            Some("base64") => Some(Encoding::Base64),
            _ => return Err(invalid("encoding_format")),
        };
        let mut input_bytes = 0;
        let mut token_count = None;
        let mut text = |value: String| {
            if value.is_empty() {
                return Err(invalid("input"));
            }
            input_bytes += value.len() as u64;
            Ok(())
        };
        // The first item distinguishes a batch of texts, a batch of token
        // sequences and a single sequence. Check every item against that shape.
        let input_count = match input.get().strip_prefix('[').map(str::trim_start) {
            None => {
                text(serde_json::from_str(input.get()).map_err(|_| invalid("input"))?)?;
                1
            }
            Some(items) if items.starts_with('"') => each(input, "input", text)?,
            Some(items) if items.starts_with('[') => {
                let mut total = 0;
                let count = each(input, "input", |row| {
                    total += tokens(row)?;
                    Ok(())
                })?;
                token_count = Some(total);
                count
            }
            Some(_) => {
                token_count = Some(tokens(input)?);
                1
            }
        };
        Ok(Self {
            model,
            input_count,
            input_bytes,
            token_count,
            dimensions,
            encoding_format,
        })
    }
}

fn tokens(row: &RawValue) -> Result<u64, MediaError> {
    each(row, "input", |_: u32| Ok(())).map(|count| count as u64)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct EmbeddingUsage {
    pub prompt_tokens: Option<u64>,
    pub total_tokens: Option<u64>,
}

impl EmbeddingUsage {
    fn parse(usage: Fields<'_>) -> Result<Self, MediaError> {
        let prompt_tokens = integer(&usage, "prompt_tokens")?;
        let total_tokens = integer(&usage, "total_tokens")?;
        match (prompt_tokens, total_tokens) {
            (None, None) => Err(invalid("usage")),
            (Some(prompt), Some(total)) if total < prompt => {
                Err(MediaError::field(Problem::Conflict, "total_tokens"))
            }
            _ => Ok(Self {
                prompt_tokens,
                total_tokens,
            }),
        }
    }
}

pub struct EmbeddingResponse<'a> {
    /// Only the vector values, in input order, borrowed from the reply.
    pub vectors: Vec<&'a RawValue>,
    pub dimensions: u32,
    pub usage: Option<EmbeddingUsage>,
}

impl fmt::Debug for EmbeddingResponse<'_> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("EmbeddingResponse")
            .field("vector_count", &self.vectors.len())
            .field("dimensions", &self.dimensions)
            .field("usage", &self.usage)
            .finish_non_exhaustive()
    }
}

impl<'a> EmbeddingResponse<'a> {
    pub fn parse(body: &'a [u8], request: &EmbeddingRequest<'_>) -> Result<Self, MediaError> {
        let fields = Fields::parse(body)?;
        if fields.raw("error")?.is_some() {
            return Err(invalid("error"));
        }
        let usage = fields
            .object("usage")?
            .map(EmbeddingUsage::parse)
            .transpose()?;
        let data = required(&fields, "data")?;
        let mut dimensions = request.dimensions;
        // Allocate by received rows, never by an untrusted index or dimension.
        let mut rows = Vec::new();
        let count = each(data, "data", |item: &'a RawValue| {
            let row = Fields::parse(item.get().as_bytes())
                .map_err(|_| MediaError::field(Problem::WrongType, "data"))?;
            let index = integer::<usize>(&row, "index")?
                .ok_or(MediaError::field(Problem::Missing, "index"))?;
            if index >= request.input_count || rows.len() >= request.input_count {
                return Err(invalid("index"));
            }
            let value = required(&row, "embedding")?;
            let size = match request.encoding_format.unwrap_or_default() {
                Encoding::Float => each(value, "embedding", |component: f32| {
                    if !component.is_finite() {
                        return Err(invalid("embedding"));
                    }
                    Ok(())
                })?,
                Encoding::Base64 => binary_dimensions(&row.required_text("embedding")?)
                    .ok_or(invalid("embedding"))?,
            };
            let size = u32::try_from(size).map_err(|_| invalid("dimensions"))?;
            if *dimensions.get_or_insert(size) != size {
                return Err(MediaError::field(Problem::Conflict, "dimensions"));
            }
            rows.push((index, value));
            Ok(())
        })?;
        if count != request.input_count {
            return Err(invalid("data"));
        }
        rows.sort_unstable_by_key(|&(index, _)| index);
        if rows.iter().enumerate().any(|(i, &(index, _))| index != i) {
            return Err(MediaError::field(Problem::Repeated, "index"));
        }
        Ok(Self {
            vectors: rows.into_iter().map(|(_, value)| value).collect(),
            dimensions: dimensions.ok_or(invalid("data"))?,
            usage,
        })
    }
}

// Inspect each four-byte word without keeping a second copy of a large vector.
fn binary_dimensions(encoded: &str) -> Option<usize> {
    let digits = encoded.trim_end_matches('=');
    if digits.is_empty() || !encoded.len().is_multiple_of(4) || encoded.len() - digits.len() > 2 {
        return None;
    }
    let mut pending = 0u16;
    let mut bits = 0;
    let mut bytes = 0usize;
    let mut word = [0; 4];
    for digit in digits.bytes() {
        let value = match digit {
            b'A'..=b'Z' => digit - b'A',
            b'a'..=b'z' => digit - b'a' + 26,
            b'0'..=b'9' => digit - b'0' + 52,
            b'+' => 62,
            b'/' => 63,
            _ => return None,
        };
        pending = (pending << 6) | u16::from(value);
        bits += 6;
        if bits >= 8 {
            bits -= 8;
            word[bytes % 4] = (pending >> bits) as u8;
            pending &= (1 << bits) - 1;
            bytes += 1;
            if bytes.is_multiple_of(4) && !f32::from_le_bytes(word).is_finite() {
                return None;
            }
        }
    }
    // Unused bits in the final sextet must be zero.
    (bytes.is_multiple_of(4) && pending == 0).then_some(bytes / 4)
}

fn invalid(field: &'static str) -> MediaError {
    MediaError::field(Problem::InvalidValue, field)
}

fn required<'a>(fields: &Fields<'a>, name: &'static str) -> Result<&'a RawValue, MediaError> {
    fields
        .raw(name)?
        .ok_or(MediaError::field(Problem::Missing, name))
}

// IDs, indexes and counters must be exact integers, without decimal rounding.
fn integer<T: for<'a> Deserialize<'a>>(
    fields: &Fields<'_>,
    name: &'static str,
) -> Result<Option<T>, MediaError> {
    fields
        .raw(name)?
        .map(|raw| serde_json::from_str(raw.get()).map_err(|_| invalid(name)))
        .transpose()
}

// Read one element at a time. Neither a large batch nor a long vector needs
// intermediate arrays of strings, token IDs or floats.
fn each<'a, T: Deserialize<'a>>(
    raw: &'a RawValue,
    field: &'static str,
    mut check: impl FnMut(T) -> Result<(), MediaError>,
) -> Result<usize, MediaError> {
    struct Elements<F, T>(F, PhantomData<T>);
    impl<'de, T: Deserialize<'de>, F: FnMut(T) -> bool> Visitor<'de> for Elements<F, T> {
        type Value = usize;
        fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
            f.write_str("a nonempty array")
        }
        fn visit_seq<A: SeqAccess<'de>>(mut self, mut seq: A) -> Result<usize, A::Error> {
            let mut count = 0;
            while let Some(item) = seq.next_element()? {
                if !(self.0)(item) {
                    return Err(serde::de::Error::custom("invalid item"));
                }
                count += 1;
            }
            Ok(count)
        }
    }

    let mut error = MediaError::field(Problem::WrongType, field);
    let visit = |item| match check(item) {
        Ok(()) => true,
        Err(reason) => {
            error = reason;
            false
        }
    };
    let count = serde_json::Deserializer::from_str(raw.get())
        .deserialize_seq(Elements(visit, PhantomData))
        .map_err(|_| error)?;
    if count == 0 {
        return Err(invalid(field));
    }
    Ok(count)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn request(body: &str) -> EmbeddingRequest<'_> {
        EmbeddingRequest::parse(body.as_bytes()).unwrap()
    }

    #[test]
    fn text_is_counted_after_unescaping() {
        let one = request(r#"{"input":"\u0020","model":"7","dimensions":null}"#);
        assert_eq!(one.input_count, 1);
        assert_eq!(one.input_bytes, 1);
        assert_eq!(one.token_count, None);
        assert_eq!(one.dimensions, None);
        assert_eq!(one.encoding_format, None);

        let batch = request(
            r#"{"model":"7","input":[ "a", "字", "\n" ],"extra":true,"encoding_format":null}"#,
        );
        assert_eq!(batch.input_count, 3);
        assert_eq!(batch.input_bytes, 5);
        assert_eq!(batch.token_count, None);
    }

    #[test]
    fn distinguish_one_sequence_from_a_batch() {
        for (input, count) in [("[0,20,1]", 1), ("[ [0,20], [1] ]", 2)] {
            let body = format!(
                r#"{{"input":{input},"model":"7","encoding_format":"float","dimensions":2}}"#
            );
            let batch = request(&body);
            assert_eq!(batch.input_count, count);
            assert_eq!(batch.token_count, Some(3));
            assert_eq!(batch.input_bytes, 0);
            assert_eq!(batch.dimensions, Some(2));
            assert_eq!(batch.encoding_format, Some(Encoding::Float));
        }
    }

    #[test]
    fn reject_empty_mixed_or_ambiguous_inputs() {
        for input in [
            "null",
            "false",
            "{}",
            "[]",
            "1",
            r#""""#,
            r#"["a",""]"#,
            "[[]]",
            "[[1],[]]",
            "[[1], 2]",
            "[1, [2]]",
            r#"["a",1]"#,
            r#"[1,"2"]"#,
            r#"["a",null]"#,
            "[-1]",
            "[0.1]",
            "[4294967296]",
            "[[[1]]]",
            r#""\ud800""#,
        ] {
            let body = format!(r#"{{"model":"7","input":{input}}}"#);
            let err = EmbeddingRequest::parse(body.as_bytes()).unwrap_err();
            assert_eq!(err.field, Some("input"), "{input}");
        }
        for member in [
            r#""dimensions":0"#,
            r#""dimensions":-1"#,
            r#""dimensions":0.9999999"#,
            r#""encoding_format":"bad""#,
            r#""encoding_format":42"#,
            r#""mod\u0065l":null"#,
            r#""input":null"#,
            r#""dimensions":null,"dimensions":2"#,
            r#""encoding_format":"float","encoding_format":null"#,
        ] {
            let body = format!(r#"{{"model":"7","input":"x",{member}}}"#);
            assert!(
                EmbeddingRequest::parse(body.as_bytes()).is_err(),
                "{member}"
            );
        }
    }

    #[test]
    fn vectors_follow_input_order_and_exclude_extensions() {
        let batch = request(r#"{"model":"7","input":["a","b"]}"#);
        let body = br#"{"object":"list","data":[
            {"object":"embedding","index":1,"embedding":[0.2, -0.25],"extra":"x"},
            {"index":0,"embedding":[1e-3,0]}
        ],"usage":{"prompt_tokens":3,"total_tokens":3,"extra":"x"},"extra":"x"}"#;
        let reply = EmbeddingResponse::parse(body, &batch).unwrap();
        assert_eq!(reply.dimensions, 2);
        assert_eq!(reply.vectors[0].get(), "[1e-3,0]");
        assert_eq!(reply.vectors[1].get(), "[0.2, -0.25]");
        assert_eq!(
            reply.usage,
            Some(EmbeddingUsage {
                prompt_tokens: Some(3),
                total_tokens: Some(3),
            })
        );
    }

    #[test]
    fn every_index_once_and_same_width() {
        let batch = request(r#"{"model":"7","input":["a","b"]}"#);
        for rows in [
            "",
            r#"{"index":1,"embedding":[0]}"#,
            r#"{"index":0,"embedding":[0]},{"index":0,"embedding":[1]}"#,
            r#"{"index":1,"embedding":[0]},{"index":2,"embedding":[1]}"#,
            r#"{"index":1,"embedding":[0]},{"index":0,"embedding":[1,2]}"#,
            r#"{"index":1,"embedding":[0]},{"index":0,"embedding":[1]},{"index":1,"embedding":[2]}"#,
        ] {
            let body = format!(r#"{{"data":[{rows}]}}"#);
            assert!(
                EmbeddingResponse::parse(body.as_bytes(), &batch).is_err(),
                "{rows}"
            );
        }
    }

    #[test]
    fn malformed_success_envelopes_never_deliver() {
        let one = request(r#"{"model":"7","input":"x","dimensions":1}"#);
        for row in [
            r#"{"embedding":[0]}"#,
            r#"{"index":-1,"embedding":[0]}"#,
            r#"{"index":0,"index":0,"embedding":[0]}"#,
            r#"{"index":0,"embedding":[0],"embedding":null}"#,
            r#"{"index":0,"embedding":"AAAAAA=="}"#,
            r#"{"index":0,"embedding":[1,2]}"#,
            r#"{"index":0,"embedding":[1e100]}"#,
            r#"{"index":0,"embedding":[]}"#,
            r#"{"index":0,"embedding":[null]}"#,
            r#"{"index":0.9999999,"embedding":[0]}"#,
        ] {
            let body = format!(r#"{{"data":[{row}]}}"#);
            assert!(
                EmbeddingResponse::parse(body.as_bytes(), &one).is_err(),
                "{row}"
            );
        }
        for member in [
            r#""usage":{"prompt_tokens":2,"total_tokens":1}"#,
            r#""usage":{"prompt_tokens":1,"prompt_tokens":1}"#,
            r#""usage":{"prompt_tokens":null}"#,
            r#""usage":{"total_tokens":1.2}"#,
            r#""usage":null,"usage":null"#,
            r#""data":null"#,
            r#""error":{"message":"x"}"#,
        ] {
            let body = format!(r#"{{"data":[{{"index":0,"embedding":[0]}}],{member}}}"#);
            assert!(
                EmbeddingResponse::parse(body.as_bytes(), &one).is_err(),
                "{member}"
            );
        }
    }

    #[test]
    fn binary_vectors_are_complete_finite_little_endian_words() {
        let one = request(r#"{"input":"x","model":"7","encoding_format":"base64"}"#);
        let body = br#"{"data":[{"object":"embedding","embedding":"AACAPwAAIMA=","index":0}],"usage":null}"#;
        let reply = EmbeddingResponse::parse(body, &one).unwrap();
        assert_eq!(reply.dimensions, 2);
        assert_eq!(reply.usage, None);
        assert_eq!(binary_dimensions("AAAAAA=="), Some(1));
        assert_eq!(binary_dimensions("AACAPwAAAEAAAEBA"), Some(3));
        for value in [
            "",
            "AAAA",
            "AAAAA===",
            "AAAAAB==",
            "AAAAAA",
            "AAAAAA==AAAA",
            "AA AA===",
            "AADAfw==",
            "AACA/w==",
            "AAAAAA==\n",
            "ÄAAA==",
        ] {
            assert_eq!(binary_dimensions(value), None, "{value}");
        }
        assert!(
            EmbeddingResponse::parse(br#"{"data":[{"index":0,"embedding":[0]}]}"#, &one).is_err()
        );
    }

    #[test]
    fn large_binary_batches_borrow_each_vector_and_keep_it_out_of_debug() {
        let inputs = [r#""x""#; 128].join(",");
        let body = format!(
            r#"{{"model":"7","input":[{inputs}],"encoding_format":"base64","dimensions":1536}}"#
        );
        let batch = request(&body);
        let vector = "A".repeat(8192);
        let rows = (0..128)
            .map(|index| format!(r#"{{"index":{index},"embedding":"{vector}"}}"#))
            .collect::<Vec<_>>()
            .join(",");
        let body = format!(r#"{{"data":[{rows}]}}"#);
        assert!(body.len() > 1024 * 1024);
        let reply = EmbeddingResponse::parse(body.as_bytes(), &batch).unwrap();
        assert_eq!(reply.dimensions, 1536);
        assert_eq!(reply.vectors.len(), 128);
        let body_range = body.as_bytes().as_ptr_range();
        for item in &reply.vectors {
            assert!(body_range.contains(&item.get().as_ptr()));
        }
        assert!(!format!("{reply:?}").contains("AAAA"));
        assert!(!format!("{batch:?}").contains("model"));
    }

    #[test]
    fn broken_or_truncated_bodies_are_safe() {
        let body = br#"{"input":[[1],[2,3]],"model":"7","encoding_format":"base64"}"#;
        let batch = EmbeddingRequest::parse(body).unwrap();
        crate::damage::every(body, |bytes, cut| {
            let result = EmbeddingRequest::parse(bytes);
            assert!(cut == 0 || result.is_err());
        });
        let reply =
            br#"{"data":[{"index":1,"embedding":"AACAPw=="},{"index":0,"embedding":"AAAAAA=="}]}"#;
        crate::damage::every(reply, |bytes, cut| {
            let result = EmbeddingResponse::parse(bytes, &batch);
            assert!(cut == 0 || result.is_err());
        });
    }
}
