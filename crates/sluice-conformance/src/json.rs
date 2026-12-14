//! Strict, dependency-free JSON values for the conformance loader.
//!
//! The fixture corpus needs three properties the standard library does not
//! give us: duplicate-key rejection after unescaping, exact numeric value
//! comparison without floating-point loss, and exact object/array type
//! comparisons. This module parses once into a typed tree, keeps each number's
//! original spelling for re-emission, and compares numeric values by their
//! canonical decimal form (`1`, `1.0` and `1e0` are the same value, as are
//! `0` and `-0`).
//!
//! It deliberately rejects duplicate keys at every object depth; a fixture is
//! never allowed to hide a second member behind the first.

use std::collections::BTreeMap;

const MAX_DEPTH: usize = 128;
const MAX_NODES: usize = 2_000_000;

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Json {
    Null,
    Bool(bool),
    Number(Number),
    String(String),
    Array(Vec<Json>),
    Object(BTreeMap<String, Json>),
}

/// A JSON number kept as its original spelling plus a canonical comparison
/// form. Two numbers are equal exactly when their decimal values are equal.
#[derive(Debug, Clone)]
pub struct Number {
    raw: String,
    negative: bool,
    digits: String,
    exponent: i64,
}

impl PartialEq for Number {
    fn eq(&self, other: &Self) -> bool {
        self.negative == other.negative
            && self.digits == other.digits
            && self.exponent == other.exponent
    }
}

impl Eq for Number {}

impl Number {
    pub fn raw(&self) -> &str {
        &self.raw
    }

    fn parse(raw: &str) -> Result<Self, String> {
        let bytes = raw.as_bytes();
        let mut index = 0;
        let negative = bytes.first() == Some(&b'-');
        if negative {
            index += 1;
        }
        let int_start = index;
        while index < bytes.len() && bytes[index].is_ascii_digit() {
            index += 1;
        }
        if index == int_start {
            return Err("number has no integer part".to_owned());
        }
        let mut digits = raw[int_start..index].to_owned();
        let mut exponent = 0i64;
        if index < bytes.len() && bytes[index] == b'.' {
            index += 1;
            let frac_start = index;
            while index < bytes.len() && bytes[index].is_ascii_digit() {
                index += 1;
            }
            if index == frac_start {
                return Err("number has an empty fraction".to_owned());
            }
            digits.push_str(&raw[frac_start..index]);
            let fraction_digits = i64::try_from(index - frac_start)
                .map_err(|_| "number exponent is out of range".to_owned())?;
            exponent = exponent
                .checked_sub(fraction_digits)
                .ok_or_else(|| "number exponent is out of range".to_owned())?;
        }
        if index < bytes.len() && (bytes[index] == b'e' || bytes[index] == b'E') {
            index += 1;
            let mut exponent_negative = false;
            if index < bytes.len() && (bytes[index] == b'+' || bytes[index] == b'-') {
                exponent_negative = bytes[index] == b'-';
                index += 1;
            }
            let exp_start = index;
            while index < bytes.len() && bytes[index].is_ascii_digit() {
                index += 1;
            }
            if index == exp_start {
                return Err("number has an empty exponent".to_owned());
            }
            let parsed: i64 = raw[exp_start..index]
                .parse()
                .map_err(|_| "number exponent is out of range".to_owned())?;
            let adjustment = if exponent_negative {
                parsed
                    .checked_neg()
                    .ok_or_else(|| "number exponent is out of range".to_owned())?
            } else {
                parsed
            };
            exponent = exponent
                .checked_add(adjustment)
                .ok_or_else(|| "number exponent is out of range".to_owned())?;
        }
        if index != bytes.len() {
            return Err("number has trailing characters".to_owned());
        }

        let first_nonzero = digits.as_bytes().iter().position(|byte| *byte != b'0');
        match first_nonzero {
            None => {
                // Zero, including -0 and 0.000e10.
                return Ok(Self {
                    raw: raw.to_owned(),
                    negative: false,
                    digits: "0".to_owned(),
                    exponent: 0,
                });
            }
            Some(position) => {
                digits.drain(..position);
            }
        }
        while digits.len() > 1 && digits.ends_with('0') {
            digits.pop();
            exponent = exponent
                .checked_add(1)
                .ok_or_else(|| "number exponent is out of range".to_owned())?;
        }
        Ok(Self {
            raw: raw.to_owned(),
            negative,
            digits,
            exponent,
        })
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct JsonError {
    pub message: String,
    pub offset: usize,
}

impl std::fmt::Display for JsonError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{} at byte {}", self.message, self.offset)
    }
}

impl std::error::Error for JsonError {}

/// Remove the standalone identity hints before comparing a vendor wire body.
/// Standalone Sluice has no trusted replacement scope for these fields, so
/// request replay models the same final egress as the Go preparation path.
pub fn strip_vendor_identity(encoded: &[u8]) -> Vec<u8> {
    let Ok(mut value) = Json::parse(encoded) else {
        return encoded.to_vec();
    };
    let Json::Object(top) = &mut value else {
        return encoded.to_vec();
    };
    for key in ["prompt_cache_key", "safety_identifier", "user"] {
        top.remove(key);
    }
    if let Some(Json::Object(metadata)) = top.get_mut("metadata") {
        metadata.remove("user_id");
    }
    value.to_bytes()
}

impl Json {
    pub fn parse(input: &[u8]) -> Result<Self, JsonError> {
        let mut parser = Parser {
            input,
            pos: 0,
            depth: 0,
            nodes: 0,
        };
        parser.skip_whitespace();
        let value = parser.parse_value()?;
        parser.skip_whitespace();
        if parser.pos != input.len() {
            return Err(parser.error("trailing data"));
        }
        Ok(value)
    }

    pub fn as_object(&self) -> Option<&BTreeMap<String, Json>> {
        match self {
            Json::Object(members) => Some(members),
            _ => None,
        }
    }

    pub fn as_array(&self) -> Option<&[Json]> {
        match self {
            Json::Array(items) => Some(items),
            _ => None,
        }
    }

    pub fn as_str(&self) -> Option<&str> {
        match self {
            Json::String(value) => Some(value),
            _ => None,
        }
    }

    pub fn as_bool(&self) -> Option<bool> {
        match self {
            Json::Bool(value) => Some(*value),
            _ => None,
        }
    }

    pub fn as_u32(&self) -> Option<u32> {
        match self {
            Json::Number(number) if !number.raw.contains(['.', 'e', 'E']) => {
                number.raw.parse::<u32>().ok()
            }
            _ => None,
        }
    }

    pub fn as_u64(&self) -> Option<u64> {
        match self {
            Json::Number(number) if !number.raw.contains(['.', 'e', 'E']) => {
                number.raw.parse::<u64>().ok()
            }
            _ => None,
        }
    }

    pub fn get(&self, key: &str) -> Option<&Json> {
        self.as_object().and_then(|members| members.get(key))
    }

    /// Compact deterministic JSON, preserving each number's original text.
    pub fn to_bytes(&self) -> Vec<u8> {
        let mut out = Vec::new();
        self.write(&mut out);
        out
    }

    fn write(&self, out: &mut Vec<u8>) {
        match self {
            Json::Null => out.extend_from_slice(b"null"),
            Json::Bool(true) => out.extend_from_slice(b"true"),
            Json::Bool(false) => out.extend_from_slice(b"false"),
            Json::Number(number) => out.extend_from_slice(number.raw.as_bytes()),
            Json::String(value) => write_string(out, value),
            Json::Array(items) => {
                out.push(b'[');
                for (index, item) in items.iter().enumerate() {
                    if index > 0 {
                        out.push(b',');
                    }
                    item.write(out);
                }
                out.push(b']');
            }
            Json::Object(members) => {
                out.push(b'{');
                for (index, (name, value)) in members.iter().enumerate() {
                    if index > 0 {
                        out.push(b',');
                    }
                    write_string(out, name);
                    out.push(b':');
                    value.write(out);
                }
                out.push(b'}');
            }
        }
    }
}

/// Structural equality: object member order is insignificant, array order is
/// significant, JSON types must match exactly, and numbers compare by value.
pub fn equal(expected: &Json, actual: &Json) -> bool {
    match (expected, actual) {
        (Json::Null, Json::Null) => true,
        (Json::Bool(left), Json::Bool(right)) => left == right,
        (Json::Number(left), Json::Number(right)) => left == right,
        (Json::String(left), Json::String(right)) => left == right,
        (Json::Array(left), Json::Array(right)) => {
            left.len() == right.len() && left.iter().zip(right.iter()).all(|(l, r)| equal(l, r))
        }
        (Json::Object(left), Json::Object(right)) => {
            left.len() == right.len()
                && left
                    .iter()
                    .all(|(key, value)| right.get(key).is_some_and(|other| equal(value, other)))
        }
        _ => false,
    }
}

/// Collect every mismatch with a stable path so a failing fixture reports all
/// deviations at once instead of stopping at the first one.
pub fn differences(expected: &Json, actual: &Json, path: &str, out: &mut Vec<String>) {
    match (expected, actual) {
        (Json::Null, Json::Null) => {}
        (Json::Bool(left), Json::Bool(right)) if left == right => {}
        (Json::Number(left), Json::Number(right)) if left == right => {}
        (Json::String(left), Json::String(right)) if left == right => {}
        (Json::Array(left), Json::Array(right)) => {
            if left.len() != right.len() {
                out.push(format!(
                    "{path}: array length {} != {}",
                    right.len(),
                    left.len()
                ));
            }
            for (index, (left, right)) in left.iter().zip(right.iter()).enumerate() {
                differences(left, right, &format!("{path}[{index}]"), out);
            }
        }
        (Json::Object(left), Json::Object(right)) => {
            for (key, value) in left {
                match right.get(key) {
                    Some(other) => differences(value, other, &format!("{path}.{key}"), out),
                    None => out.push(format!("{path}: missing member {key:?}")),
                }
            }
            for key in right.keys() {
                if !left.contains_key(key) {
                    out.push(format!("{path}: unexpected member {key:?}"));
                }
            }
        }
        (expected, actual) => out.push(format!(
            "{path}: expected {} but found {}",
            kind(expected),
            kind(actual)
        )),
    }
}

pub fn kind(value: &Json) -> &'static str {
    match value {
        Json::Null => "null",
        Json::Bool(_) => "boolean",
        Json::Number(_) => "number",
        Json::String(_) => "string",
        Json::Array(_) => "array",
        Json::Object(_) => "object",
    }
}

fn write_string(out: &mut Vec<u8>, value: &str) {
    out.push(b'"');
    for character in value.chars() {
        match character {
            '"' => out.extend_from_slice(b"\\\""),
            '\\' => out.extend_from_slice(b"\\\\"),
            '\u{8}' => out.extend_from_slice(b"\\b"),
            '\u{c}' => out.extend_from_slice(b"\\f"),
            '\n' => out.extend_from_slice(b"\\n"),
            '\r' => out.extend_from_slice(b"\\r"),
            '\t' => out.extend_from_slice(b"\\t"),
            character if (character as u32) < 0x20 => {
                const HEX: &[u8; 16] = b"0123456789abcdef";
                let code = character as u32;
                out.extend_from_slice(b"\\u00");
                out.push(HEX[((code >> 4) & 0xF) as usize]);
                out.push(HEX[(code & 0xF) as usize]);
            }
            character => {
                let mut buffer = [0u8; 4];
                out.extend_from_slice(character.encode_utf8(&mut buffer).as_bytes());
            }
        }
    }
    out.push(b'"');
}

struct Parser<'a> {
    input: &'a [u8],
    pos: usize,
    depth: usize,
    nodes: usize,
}

impl<'a> Parser<'a> {
    fn error(&self, message: &str) -> JsonError {
        JsonError {
            message: message.to_owned(),
            offset: self.pos,
        }
    }

    fn parse_value(&mut self) -> Result<Json, JsonError> {
        self.nodes += 1;
        if self.nodes > MAX_NODES {
            return Err(self.error("document has too many values"));
        }
        match self.peek() {
            Some(b'n') => {
                self.expect_literal(b"null")?;
                Ok(Json::Null)
            }
            Some(b't') => {
                self.expect_literal(b"true")?;
                Ok(Json::Bool(true))
            }
            Some(b'f') => {
                self.expect_literal(b"false")?;
                Ok(Json::Bool(false))
            }
            Some(b'"') => Ok(Json::String(self.parse_string()?)),
            Some(b'[') => self.parse_array(),
            Some(b'{') => self.parse_object(),
            Some(b'-' | b'0'..=b'9') => {
                let start = self.pos;
                self.parse_number()?;
                let raw = std::str::from_utf8(&self.input[start..self.pos])
                    .map_err(|_| self.error("number is not ASCII"))?;
                Ok(Json::Number(Number::parse(raw).map_err(|message| {
                    JsonError {
                        message,
                        offset: start,
                    }
                })?))
            }
            _ => Err(self.error("unexpected character")),
        }
    }

    fn parse_array(&mut self) -> Result<Json, JsonError> {
        self.enter()?;
        self.pos += 1;
        self.skip_whitespace();
        let mut items = Vec::new();
        if self.peek() == Some(b']') {
            self.pos += 1;
            self.leave();
            return Ok(Json::Array(items));
        }
        loop {
            self.skip_whitespace();
            items.push(self.parse_value()?);
            self.skip_whitespace();
            match self.peek() {
                Some(b',') => {
                    self.pos += 1;
                }
                Some(b']') => {
                    self.pos += 1;
                    self.leave();
                    return Ok(Json::Array(items));
                }
                _ => return Err(self.error("expected ',' or ']'")),
            }
        }
    }

    fn parse_object(&mut self) -> Result<Json, JsonError> {
        self.enter()?;
        self.pos += 1;
        self.skip_whitespace();
        let mut members = BTreeMap::new();
        if self.peek() == Some(b'}') {
            self.pos += 1;
            self.leave();
            return Ok(Json::Object(members));
        }
        loop {
            self.skip_whitespace();
            if self.peek() != Some(b'"') {
                return Err(self.error("object key must be a string"));
            }
            let name = self.parse_string()?;
            if members.contains_key(&name) {
                return Err(self.error("duplicate object key"));
            }
            self.skip_whitespace();
            if self.peek() != Some(b':') {
                return Err(self.error("expected ':'"));
            }
            self.pos += 1;
            self.skip_whitespace();
            let value = self.parse_value()?;
            members.insert(name, value);
            self.skip_whitespace();
            match self.peek() {
                Some(b',') => {
                    self.pos += 1;
                }
                Some(b'}') => {
                    self.pos += 1;
                    self.leave();
                    return Ok(Json::Object(members));
                }
                _ => return Err(self.error("expected ',' or '}'")),
            }
        }
    }

    fn parse_string(&mut self) -> Result<String, JsonError> {
        self.pos += 1;
        let mut out = String::new();
        let mut chunk_start = self.pos;
        loop {
            match self.peek() {
                Some(b'"') => {
                    let chunk = &self.input[chunk_start..self.pos];
                    out.push_str(
                        std::str::from_utf8(chunk).map_err(|_| self.error("invalid UTF-8"))?,
                    );
                    self.pos += 1;
                    return Ok(out);
                }
                Some(b'\\') => {
                    let chunk = &self.input[chunk_start..self.pos];
                    out.push_str(
                        std::str::from_utf8(chunk).map_err(|_| self.error("invalid UTF-8"))?,
                    );
                    self.pos += 1;
                    match self
                        .next()
                        .ok_or_else(|| self.error("unterminated escape"))?
                    {
                        b'"' => out.push('"'),
                        b'\\' => out.push('\\'),
                        b'/' => out.push('/'),
                        b'b' => out.push('\u{8}'),
                        b'f' => out.push('\u{c}'),
                        b'n' => out.push('\n'),
                        b'r' => out.push('\r'),
                        b't' => out.push('\t'),
                        b'u' => self.parse_unicode_escape(&mut out)?,
                        _ => return Err(self.error("invalid escape")),
                    }
                    chunk_start = self.pos;
                }
                Some(byte) if byte < 0x20 => return Err(self.error("control character in string")),
                Some(_) => self.pos += 1,
                None => return Err(self.error("unterminated string")),
            }
        }
    }

    fn parse_unicode_escape(&mut self, out: &mut String) -> Result<(), JsonError> {
        let first = self.parse_hex4()?;
        let value = if (0xD800..=0xDBFF).contains(&first) {
            if self.next() != Some(b'\\') || self.next() != Some(b'u') {
                return Err(self.error("unpaired surrogate"));
            }
            let second = self.parse_hex4()?;
            if !(0xDC00..=0xDFFF).contains(&second) {
                return Err(self.error("invalid low surrogate"));
            }
            0x10000 + (((first - 0xD800) as u32) << 10) + (second - 0xDC00) as u32
        } else if (0xDC00..=0xDFFF).contains(&first) {
            return Err(self.error("unpaired surrogate"));
        } else {
            first as u32
        };
        out.push(char::from_u32(value).ok_or_else(|| self.error("invalid code point"))?);
        Ok(())
    }

    fn parse_hex4(&mut self) -> Result<u16, JsonError> {
        let mut value = 0u16;
        for _ in 0..4 {
            let byte = self
                .next()
                .ok_or_else(|| self.error("short unicode escape"))?;
            let digit = match byte {
                b'0'..=b'9' => (byte - b'0') as u16,
                b'a'..=b'f' => (byte - b'a' + 10) as u16,
                b'A'..=b'F' => (byte - b'A' + 10) as u16,
                _ => return Err(self.error("invalid unicode escape")),
            };
            value = (value << 4) | digit;
        }
        Ok(value)
    }

    fn parse_number(&mut self) -> Result<(), JsonError> {
        if self.peek() == Some(b'-') {
            self.pos += 1;
        }
        match self.peek() {
            Some(b'0') => self.pos += 1,
            Some(b'1'..=b'9') => {
                self.pos += 1;
                while matches!(self.peek(), Some(b'0'..=b'9')) {
                    self.pos += 1;
                }
            }
            _ => return Err(self.error("invalid number")),
        }
        if self.peek() == Some(b'.') {
            self.pos += 1;
            let start = self.pos;
            while matches!(self.peek(), Some(b'0'..=b'9')) {
                self.pos += 1;
            }
            if self.pos == start {
                return Err(self.error("empty fraction"));
            }
        }
        if matches!(self.peek(), Some(b'e' | b'E')) {
            self.pos += 1;
            if matches!(self.peek(), Some(b'+' | b'-')) {
                self.pos += 1;
            }
            let start = self.pos;
            while matches!(self.peek(), Some(b'0'..=b'9')) {
                self.pos += 1;
            }
            if self.pos == start {
                return Err(self.error("empty exponent"));
            }
        }
        Ok(())
    }

    fn expect_literal(&mut self, literal: &[u8]) -> Result<(), JsonError> {
        if self.input.get(self.pos..self.pos + literal.len()) != Some(literal) {
            return Err(self.error("invalid literal"));
        }
        self.pos += literal.len();
        Ok(())
    }

    fn enter(&mut self) -> Result<(), JsonError> {
        self.depth += 1;
        if self.depth > MAX_DEPTH {
            return Err(self.error("document is too deeply nested"));
        }
        Ok(())
    }

    fn leave(&mut self) {
        self.depth -= 1;
    }

    fn skip_whitespace(&mut self) {
        while matches!(self.peek(), Some(b' ' | b'\t' | b'\n' | b'\r')) {
            self.pos += 1;
        }
    }

    fn peek(&self) -> Option<u8> {
        self.input.get(self.pos).copied()
    }

    fn next(&mut self) -> Option<u8> {
        let byte = self.peek()?;
        self.pos += 1;
        Some(byte)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn parse(raw: &str) -> Json {
        Json::parse(raw.as_bytes()).unwrap()
    }

    #[test]
    fn rejects_duplicate_keys_after_unescaping() {
        assert!(Json::parse(br#"{"a":1,"a":2}"#).is_err());
        assert!(Json::parse(br#"{"damaged":1,"damag\u0065d":2}"#).is_err());
    }

    #[test]
    fn rejects_trailing_data_and_invalid_utf8() {
        assert!(Json::parse(br#"{} {}"#).is_err());
        assert!(Json::parse(b"\"\xff\"").is_err());
    }

    #[test]
    fn numbers_compare_by_decimal_value() {
        assert_eq!(parse("1"), parse("1.0"));
        assert_eq!(parse("1"), parse("1e0"));
        assert_eq!(parse("0"), parse("-0"));
        assert_eq!(parse("0.001"), parse("1e-3"));
        assert_eq!(parse("100"), parse("1.00e2"));
        assert_ne!(parse("1"), Json::String("1".to_owned()));
        assert_ne!(parse("0.1"), parse("0.10000000000000001"));
    }

    #[test]
    fn rejects_positive_exponent_normalization_overflow() {
        // Valid JSON whose canonical form would need i64::MAX + 1.
        assert!(Json::parse(b"10e9223372036854775807").is_err());
        assert!(Json::parse(b"100e9223372036854775806").is_err());
        // The exponent itself is already outside i64.
        assert!(Json::parse(b"1e9223372036854775808").is_err());
    }

    #[test]
    fn rejects_negative_exponent_normalization_underflow() {
        // The fraction adjustment plus the exponent would pass i64::MIN.
        assert!(Json::parse(b"1.00e-9223372036854775807").is_err());
        // The negative exponent is already outside i64.
        assert!(Json::parse(b"10e-9223372036854775808").is_err());
    }

    #[test]
    fn object_order_is_insignificant_but_members_are_exact() {
        let left = parse(r#"{"a":1,"b":[true,null]}"#);
        let right = parse(r#"{"b":[true,null],"a":1.0}"#);
        assert!(equal(&left, &right));
        let mut out = Vec::new();
        differences(
            &parse(r#"{"a":1}"#),
            &parse(r#"{"a":1,"b":2}"#),
            "$",
            &mut out,
        );
        assert_eq!(out.len(), 1);
        assert!(out[0].contains("unexpected member"));
    }

    #[test]
    fn to_bytes_preserves_number_spelling() {
        let value = parse(r#"{"n":1.00e2,"s":"a\u0041\"b"}"#);
        let bytes = value.to_bytes();
        let reparsed = Json::parse(&bytes).unwrap();
        assert_eq!(value, reparsed);
        assert!(String::from_utf8(bytes).unwrap().contains("1.00e2"));
    }
}
