//! A small strict JSON reader and writer.
//!
//! The decision codecs need three things the standard library does not offer:
//! duplicate-key detection after unescaping, exact raw slices for opaque values
//! (notably System One `state`), and a single structural pass over the request.
//! This module is intentionally dependency-free so the crate stays cheap for the
//! shared workspace and never needs a lockfile change just to parse decisions.

use std::fmt;

const MAX_DEPTH: usize = 128;
const MAX_NODES: usize = 1_000_000;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum JsonError {
    Invalid,
    DuplicateKey,
}

impl fmt::Display for JsonError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            JsonError::Invalid => "invalid JSON",
            JsonError::DuplicateKey => "duplicate JSON key",
        })
    }
}

#[cfg(test)]
thread_local! {
    pub(crate) static PARSE_COUNT: std::cell::Cell<usize> = const {
        std::cell::Cell::new(0)
    };
}

#[derive(Debug)]
pub(crate) struct JsonDoc<'a> {
    input: &'a [u8],
    root: Node,
}

#[derive(Debug, Clone)]
pub(crate) struct Node {
    kind: NodeKind,
    start: usize,
    end: usize,
}

#[derive(Debug, Clone)]
pub(crate) enum NodeKind {
    Null,
    Bool(bool),
    Number,
    String(String),
    Array(Vec<Node>),
    Object(Vec<(String, Node)>),
}

impl<'a> JsonDoc<'a> {
    pub(crate) fn parse(input: &'a [u8]) -> Result<Self, JsonError> {
        #[cfg(test)]
        PARSE_COUNT.with(|count| count.set(count.get() + 1));
        let mut parser = Parser {
            input,
            pos: 0,
            depth: 0,
            nodes: 0,
        };
        parser.skip_ws();
        let root = parser.parse_value()?;
        parser.skip_ws();
        if parser.pos != input.len() {
            return Err(JsonError::Invalid);
        }
        Ok(Self { input, root })
    }

    pub(crate) fn root(&self) -> &Node {
        &self.root
    }

    pub(crate) fn raw(&self, node: &Node) -> &'a [u8] {
        &self.input[node.start..node.end]
    }
}

impl Node {
    pub(crate) fn kind(&self) -> &NodeKind {
        &self.kind
    }

    pub(crate) fn as_str(&self) -> Option<&str> {
        match &self.kind {
            NodeKind::String(value) => Some(value),
            _ => None,
        }
    }

    pub(crate) fn as_array(&self) -> Option<&[Node]> {
        match &self.kind {
            NodeKind::Array(items) => Some(items),
            _ => None,
        }
    }

    pub(crate) fn as_object(&self) -> Option<&[(String, Node)]> {
        match &self.kind {
            NodeKind::Object(members) => Some(members),
            _ => None,
        }
    }

    pub(crate) fn is_null(&self) -> bool {
        matches!(self.kind, NodeKind::Null)
    }

    pub(crate) fn is_number(&self) -> bool {
        matches!(self.kind, NodeKind::Number)
    }

    pub(crate) fn get(&self, key: &str) -> Option<&Node> {
        match &self.kind {
            NodeKind::Object(members) => members
                .iter()
                .find_map(|(name, value)| (name == key).then_some(value)),
            _ => None,
        }
    }

    pub(crate) fn contains(&self, key: &str) -> bool {
        self.get(key).is_some()
    }

    pub(crate) fn entries(&self) -> Option<&[(String, Node)]> {
        self.as_object()
    }
}

struct Parser<'a> {
    input: &'a [u8],
    pos: usize,
    depth: usize,
    nodes: usize,
}

impl<'a> Parser<'a> {
    fn parse_value(&mut self) -> Result<Node, JsonError> {
        self.nodes += 1;
        if self.nodes > MAX_NODES {
            return Err(JsonError::Invalid);
        }
        let start = self.pos;
        let kind = match self.peek() {
            Some(b'n') => {
                self.expect_literal(b"null")?;
                NodeKind::Null
            }
            Some(b't') => {
                self.expect_literal(b"true")?;
                NodeKind::Bool(true)
            }
            Some(b'f') => {
                self.expect_literal(b"false")?;
                NodeKind::Bool(false)
            }
            Some(b'"') => NodeKind::String(self.parse_string()?),
            Some(b'[') => self.parse_array()?,
            Some(b'{') => self.parse_object()?,
            Some(b'-' | b'0'..=b'9') => {
                self.parse_number()?;
                NodeKind::Number
            }
            _ => return Err(JsonError::Invalid),
        };
        Ok(Node {
            kind,
            start,
            end: self.pos,
        })
    }

    fn parse_array(&mut self) -> Result<NodeKind, JsonError> {
        self.enter()?;
        self.pos += 1; // '['
        self.skip_ws();
        let mut items = Vec::new();
        if self.peek() == Some(b']') {
            self.pos += 1;
            self.leave();
            return Ok(NodeKind::Array(items));
        }
        loop {
            self.skip_ws();
            items.push(self.parse_value()?);
            self.skip_ws();
            match self.peek() {
                Some(b',') => {
                    self.pos += 1;
                }
                Some(b']') => {
                    self.pos += 1;
                    self.leave();
                    return Ok(NodeKind::Array(items));
                }
                _ => return Err(JsonError::Invalid),
            }
        }
    }

    fn parse_object(&mut self) -> Result<NodeKind, JsonError> {
        self.enter()?;
        self.pos += 1; // '{'
        self.skip_ws();
        let mut members: Vec<(String, Node)> = Vec::new();
        if self.peek() == Some(b'}') {
            self.pos += 1;
            self.leave();
            return Ok(NodeKind::Object(members));
        }
        loop {
            self.skip_ws();
            if self.peek() != Some(b'"') {
                return Err(JsonError::Invalid);
            }
            let name = self.parse_string()?;
            if members.iter().any(|(existing, _)| existing == &name) {
                return Err(JsonError::DuplicateKey);
            }
            self.skip_ws();
            if self.peek() != Some(b':') {
                return Err(JsonError::Invalid);
            }
            self.pos += 1;
            self.skip_ws();
            let value = self.parse_value()?;
            members.push((name, value));
            self.skip_ws();
            match self.peek() {
                Some(b',') => {
                    self.pos += 1;
                }
                Some(b'}') => {
                    self.pos += 1;
                    self.leave();
                    return Ok(NodeKind::Object(members));
                }
                _ => return Err(JsonError::Invalid),
            }
        }
    }

    fn parse_string(&mut self) -> Result<String, JsonError> {
        self.pos += 1; // opening quote
        let mut out = String::new();
        let mut chunk_start = self.pos;
        loop {
            match self.peek() {
                Some(b'"') => {
                    let chunk = &self.input[chunk_start..self.pos];
                    let text = std::str::from_utf8(chunk).map_err(|_| JsonError::Invalid)?;
                    out.push_str(text);
                    self.pos += 1;
                    return Ok(out);
                }
                Some(b'\\') => {
                    let chunk = &self.input[chunk_start..self.pos];
                    let text = std::str::from_utf8(chunk).map_err(|_| JsonError::Invalid)?;
                    out.push_str(text);
                    self.pos += 1;
                    let escape = self.next().ok_or(JsonError::Invalid)?;
                    match escape {
                        b'"' => out.push('"'),
                        b'\\' => out.push('\\'),
                        b'/' => out.push('/'),
                        b'b' => out.push('\u{8}'),
                        b'f' => out.push('\u{c}'),
                        b'n' => out.push('\n'),
                        b'r' => out.push('\r'),
                        b't' => out.push('\t'),
                        b'u' => self.parse_unicode_escape(&mut out)?,
                        _ => return Err(JsonError::Invalid),
                    }
                    chunk_start = self.pos;
                }
                Some(byte) if byte < 0x20 => return Err(JsonError::Invalid),
                Some(_) => self.pos += 1,
                None => return Err(JsonError::Invalid),
            }
        }
    }

    fn parse_unicode_escape(&mut self, out: &mut String) -> Result<(), JsonError> {
        let first = self.parse_hex4()?;
        let value = if (0xD800..=0xDBFF).contains(&first) {
            if self.next() != Some(b'\\') || self.next() != Some(b'u') {
                return Err(JsonError::Invalid);
            }
            let second = self.parse_hex4()?;
            if !(0xDC00..=0xDFFF).contains(&second) {
                return Err(JsonError::Invalid);
            }
            0x10000 + (((first - 0xD800) as u32) << 10) + (second - 0xDC00) as u32
        } else if (0xDC00..=0xDFFF).contains(&first) {
            return Err(JsonError::Invalid);
        } else {
            first as u32
        };
        out.push(char::from_u32(value).ok_or(JsonError::Invalid)?);
        Ok(())
    }

    fn parse_hex4(&mut self) -> Result<u16, JsonError> {
        let mut value = 0u16;
        for _ in 0..4 {
            let byte = self.next().ok_or(JsonError::Invalid)?;
            let digit = match byte {
                b'0'..=b'9' => (byte - b'0') as u16,
                b'a'..=b'f' => (byte - b'a' + 10) as u16,
                b'A'..=b'F' => (byte - b'A' + 10) as u16,
                _ => return Err(JsonError::Invalid),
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
            Some(b'0') => {
                self.pos += 1;
            }
            Some(b'1'..=b'9') => {
                self.pos += 1;
                while matches!(self.peek(), Some(b'0'..=b'9')) {
                    self.pos += 1;
                }
            }
            _ => return Err(JsonError::Invalid),
        }
        if self.peek() == Some(b'.') {
            self.pos += 1;
            let start = self.pos;
            while matches!(self.peek(), Some(b'0'..=b'9')) {
                self.pos += 1;
            }
            if self.pos == start {
                return Err(JsonError::Invalid);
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
                return Err(JsonError::Invalid);
            }
        }
        Ok(())
    }

    fn expect_literal(&mut self, literal: &[u8]) -> Result<(), JsonError> {
        if self.input.get(self.pos..self.pos + literal.len()) != Some(literal) {
            return Err(JsonError::Invalid);
        }
        self.pos += literal.len();
        Ok(())
    }

    fn enter(&mut self) -> Result<(), JsonError> {
        self.depth += 1;
        if self.depth > MAX_DEPTH {
            return Err(JsonError::Invalid);
        }
        Ok(())
    }

    fn leave(&mut self) {
        self.depth -= 1;
    }

    fn skip_ws(&mut self) {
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

/// A JSON output fragment. Opaque values are written from their original bytes
/// so no number, whitespace or escape spelling is accidentally rewritten.
pub(crate) enum Out<'a> {
    OwnedRaw(Vec<u8>),
    Str(&'a str),
    OwnedStr(String),
    Number(String),
    Bool(bool),
    Null,
    Array(Vec<Out<'a>>),
    Object(Vec<(String, Out<'a>)>),
}

impl<'a> Out<'a> {
    pub(crate) fn to_bytes(&self) -> Vec<u8> {
        let mut out = Vec::new();
        self.write(&mut out);
        out
    }

    fn write(&self, out: &mut Vec<u8>) {
        match self {
            Out::OwnedRaw(raw) => {
                if crate::budget::take(raw.len()) {
                    out.extend_from_slice(raw);
                }
            }
            Out::Str(value) => Self::write_string(out, value),
            Out::OwnedStr(value) => Self::write_string(out, value),
            Out::Number(value) => {
                if crate::budget::take(value.len()) {
                    out.extend_from_slice(value.as_bytes());
                }
            }
            Out::Bool(true) => Self::write_literal(out, b"true"),
            Out::Bool(false) => Self::write_literal(out, b"false"),
            Out::Null => Self::write_literal(out, b"null"),
            Out::Array(items) => {
                Self::write_literal(out, b"[");
                for (index, item) in items.iter().enumerate() {
                    if index > 0 {
                        Self::write_literal(out, b",");
                    }
                    item.write(out);
                }
                Self::write_literal(out, b"]");
            }
            Out::Object(members) => {
                Self::write_literal(out, b"{");
                for (index, (name, value)) in members.iter().enumerate() {
                    if index > 0 {
                        Self::write_literal(out, b",");
                    }
                    Self::write_string(out, name);
                    Self::write_literal(out, b":");
                    value.write(out);
                }
                Self::write_literal(out, b"}");
            }
        }
    }

    fn write_literal(out: &mut Vec<u8>, bytes: &[u8]) {
        if crate::budget::take(bytes.len()) {
            out.extend_from_slice(bytes);
        }
    }

    fn write_string(out: &mut Vec<u8>, value: &str) {
        // Charge the encoded size before appending, including the quotes and
        // any escapes, so the budget covers the actual bytes a client sees.
        let mut encoded = Vec::new();
        write_string(&mut encoded, value);
        if crate::budget::take(encoded.len()) {
            out.extend_from_slice(&encoded);
        }
    }
}

fn write_string(out: &mut Vec<u8>, value: &str) {
    out.push(b'"');
    for ch in value.chars() {
        match ch {
            '"' => out.extend_from_slice(b"\\\""),
            '\\' => out.extend_from_slice(b"\\\\"),
            '\u{8}' => out.extend_from_slice(b"\\b"),
            '\u{c}' => out.extend_from_slice(b"\\f"),
            '\n' => out.extend_from_slice(b"\\n"),
            '\r' => out.extend_from_slice(b"\\r"),
            '\t' => out.extend_from_slice(b"\\t"),
            ch if (ch as u32) < 0x20 => {
                let code = ch as u32;
                const HEX: &[u8; 16] = b"0123456789abcdef";
                out.extend_from_slice(b"\\u00");
                out.push(HEX[((code >> 4) & 0xF) as usize]);
                out.push(HEX[(code & 0xF) as usize]);
            }
            ch => {
                let mut buf = [0u8; 4];
                out.extend_from_slice(ch.encode_utf8(&mut buf).as_bytes());
            }
        }
    }
    out.push(b'"');
}

pub(crate) fn number_text(raw: &[u8]) -> String {
    // The parser only produces valid JSON numbers; keep the original spelling.
    String::from_utf8_lossy(raw).into_owned()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn output_budget_stops_writing_at_the_limit() {
        let value = Out::Array(vec![
            Out::OwnedRaw(vec![b'a'; 16]),
            Out::OwnedRaw(vec![b'b'; 16]),
        ]);
        let budget = crate::budget::limit_output(10);
        let bytes = value.to_bytes();
        assert!(budget.exceeded());
        assert!(bytes.len() < 34);
        drop(budget);
        assert_eq!(value.to_bytes(), b"[aaaaaaaaaaaaaaaa,bbbbbbbbbbbbbbbb]");
    }

    #[test]
    fn rejects_duplicate_keys_after_unescape() {
        let err = JsonDoc::parse(br#"{"a":1,"a":2}"#).unwrap_err();
        assert_eq!(err, JsonError::DuplicateKey);
        let err = JsonDoc::parse(br#"{"damaged":1,"damag\u0065d":2}"#).unwrap_err();
        assert_eq!(err, JsonError::DuplicateKey);
    }

    #[test]
    fn keeps_raw_spans() {
        let doc = JsonDoc::parse(br#"{"state":  {"a" : 1e+02 } ,"x":null}"#).unwrap();
        let state = doc.root().get("state").unwrap();
        assert_eq!(doc.raw(state), br#"{"a" : 1e+02 }"#);
    }

    #[test]
    fn parses_unicode_surrogates() {
        let doc = JsonDoc::parse(br#""\ud83d\ude00""#).unwrap();
        assert_eq!(doc.root().as_str(), Some("\u{1f600}"));
    }
}
