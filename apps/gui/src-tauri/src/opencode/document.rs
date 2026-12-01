use crate::error::Code;
use serde_json::{Map, Value};
use std::collections::BTreeSet;

const MAX_DEPTH: usize = 64;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Format {
    Json,
    Jsonc,
}

#[derive(Clone, Debug)]
pub struct Document {
    pub value: Value,
    pub root: Node,
}

#[derive(Clone, Debug)]
pub struct FieldChange {
    pub path: Vec<String>,
    pub value: Option<Value>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Kind {
    Object,
    Array,
    Scalar,
}

#[derive(Clone, Debug)]
pub struct Node {
    pub start: usize,
    pub end: usize,
    pub members: Vec<Member>,
    kind: Kind,
}

#[derive(Clone, Debug)]
pub struct Member {
    pub key: String,
    pub key_start: usize,
    pub key_end: usize,
    colon: usize,
    pub value: Node,
    comma: Option<usize>,
}

impl Node {
    #[cfg(test)]
    fn member_entry(&self, name: &str) -> Option<&Member> {
        self.members.iter().find(|member| member.key == name)
    }

    fn is_object(&self) -> bool {
        self.kind == Kind::Object
    }
}

struct Parser<'a> {
    raw: &'a [u8],
    pos: usize,
    format: Format,
}

fn whitespace(byte: u8) -> bool {
    matches!(byte, b' ' | b'\t' | b'\n' | b'\r')
}

impl Parser<'_> {
    fn ws(&mut self) -> Result<(), Code> {
        loop {
            while self.raw.get(self.pos).copied().is_some_and(whitespace) {
                self.pos += 1;
            }
            if self.format == Format::Json {
                return Ok(());
            }
            let rest = &self.raw[self.pos..];
            if rest.starts_with(b"//") {
                self.pos += 2;
                while self
                    .raw
                    .get(self.pos)
                    .is_some_and(|byte| !matches!(byte, b'\n' | b'\r'))
                {
                    self.pos += 1;
                }
            } else if rest.starts_with(b"/*") {
                self.pos += 2;
                loop {
                    let Some(&byte) = self.raw.get(self.pos) else {
                        return Err(Code::ConfigInvalid);
                    };
                    if byte == b'*' && self.raw.get(self.pos + 1) == Some(&b'/') {
                        self.pos += 2;
                        break;
                    }
                    self.pos += 1;
                }
            } else {
                return Ok(());
            }
        }
    }

    fn string(&mut self) -> Result<(String, usize, usize), Code> {
        self.ws()?;
        let start = self.pos;
        if self.raw.get(self.pos) != Some(&b'"') {
            return Err(Code::ConfigInvalid);
        }
        self.pos += 1;
        loop {
            match self.raw.get(self.pos).copied() {
                Some(b'\\') => {
                    if self.pos + 1 >= self.raw.len() {
                        return Err(Code::ConfigInvalid);
                    }
                    self.pos += 2;
                }
                Some(b'"') => {
                    self.pos += 1;
                    break;
                }
                Some(byte) if byte < 0x20 => return Err(Code::ConfigInvalid),
                Some(_) => self.pos += 1,
                None => return Err(Code::ConfigInvalid),
            }
        }
        let value =
            serde_json::from_slice(&self.raw[start..self.pos]).map_err(|_| Code::ConfigInvalid)?;
        Ok((value, start, self.pos))
    }

    fn node(&mut self, depth: usize) -> Result<Node, Code> {
        if depth > MAX_DEPTH {
            return Err(Code::ConfigInvalid);
        }
        self.ws()?;
        let start = self.pos;
        let (kind, members) = match self.raw.get(self.pos).copied() {
            Some(b'{') => {
                self.pos += 1;
                self.ws()?;
                let mut members = Vec::new();
                let mut keys = BTreeSet::new();
                if self.raw.get(self.pos) != Some(&b'}') {
                    loop {
                        let (key, key_start, key_end) = self.string()?;
                        if !keys.insert(key.clone()) {
                            return Err(Code::ConfigInvalid);
                        }
                        self.ws()?;
                        let colon = self.pos;
                        if self.raw.get(self.pos) != Some(&b':') {
                            return Err(Code::ConfigInvalid);
                        }
                        self.pos += 1;
                        let value = self.node(depth + 1)?;
                        self.ws()?;
                        let comma = if self.raw.get(self.pos) == Some(&b',') {
                            let comma = self.pos;
                            self.pos += 1;
                            self.ws()?;
                            Some(comma)
                        } else {
                            None
                        };
                        let at_close = self.raw.get(self.pos) == Some(&b'}');
                        if comma.is_some() && at_close && self.format == Format::Json {
                            return Err(Code::ConfigInvalid);
                        }
                        if comma.is_none() && !at_close {
                            return Err(Code::ConfigInvalid);
                        }
                        members.push(Member {
                            key,
                            key_start,
                            key_end,
                            colon,
                            value,
                            comma,
                        });
                        if at_close {
                            break;
                        }
                    }
                }
                if self.raw.get(self.pos) != Some(&b'}') {
                    return Err(Code::ConfigInvalid);
                }
                self.pos += 1;
                (Kind::Object, members)
            }
            Some(b'[') => {
                self.pos += 1;
                self.ws()?;
                if self.raw.get(self.pos) != Some(&b']') {
                    loop {
                        self.node(depth + 1)?;
                        self.ws()?;
                        let comma = if self.raw.get(self.pos) == Some(&b',') {
                            self.pos += 1;
                            self.ws()?;
                            true
                        } else {
                            false
                        };
                        let at_close = self.raw.get(self.pos) == Some(&b']');
                        if comma && at_close && self.format == Format::Json {
                            return Err(Code::ConfigInvalid);
                        }
                        if !comma && !at_close {
                            return Err(Code::ConfigInvalid);
                        }
                        if at_close {
                            break;
                        }
                    }
                }
                if self.raw.get(self.pos) != Some(&b']') {
                    return Err(Code::ConfigInvalid);
                }
                self.pos += 1;
                (Kind::Array, Vec::new())
            }
            Some(b'"') => {
                self.string()?;
                (Kind::Scalar, Vec::new())
            }
            Some(byte) if !matches!(byte, b',' | b']' | b'}' | b':') => {
                while let Some(&byte) = self.raw.get(self.pos) {
                    if whitespace(byte) || matches!(byte, b',' | b']' | b'}') {
                        break;
                    }
                    let rest = &self.raw[self.pos..];
                    if self.format == Format::Jsonc
                        && (rest.starts_with(b"//") || rest.starts_with(b"/*"))
                    {
                        break;
                    }
                    self.pos += 1;
                }
                if self.pos == start {
                    return Err(Code::ConfigInvalid);
                }
                (Kind::Scalar, Vec::new())
            }
            _ => return Err(Code::ConfigInvalid),
        };
        Ok(Node {
            start,
            end: self.pos,
            members,
            kind,
        })
    }
}

fn mask_jsonc(raw: &[u8]) -> Vec<u8> {
    let mut bytes = raw.to_vec();
    let mut pos = 0;
    while pos < bytes.len() {
        if bytes[pos] == b'"' {
            pos += 1;
            while pos < bytes.len() {
                match bytes[pos] {
                    b'\\' => pos = (pos + 2).min(bytes.len()),
                    b'"' => {
                        pos += 1;
                        break;
                    }
                    _ => pos += 1,
                }
            }
        } else if bytes[pos] == b'/' && bytes.get(pos + 1) == Some(&b'/') {
            while pos < bytes.len() && !matches!(bytes[pos], b'\n' | b'\r') {
                bytes[pos] = b' ';
                pos += 1;
            }
        } else if bytes[pos] == b'/' && bytes.get(pos + 1) == Some(&b'*') {
            bytes[pos] = b' ';
            bytes[pos + 1] = b' ';
            pos += 2;
            while pos + 1 < bytes.len() && !(bytes[pos] == b'*' && bytes[pos + 1] == b'/') {
                bytes[pos] = b' ';
                pos += 1;
            }
            if pos + 1 < bytes.len() {
                bytes[pos] = b' ';
                bytes[pos + 1] = b' ';
                pos += 2;
            } else {
                bytes[pos..].fill(b' ');
                pos = bytes.len();
            }
        } else {
            pos += 1;
        }
    }
    pos = 0;
    while pos < bytes.len() {
        if bytes[pos] == b'"' {
            pos += 1;
            while pos < bytes.len() {
                match bytes[pos] {
                    b'\\' => pos = (pos + 2).min(bytes.len()),
                    b'"' => {
                        pos += 1;
                        break;
                    }
                    _ => pos += 1,
                }
            }
        } else if bytes[pos] == b',' {
            let mut next = pos + 1;
            while bytes.get(next).copied().is_some_and(whitespace) {
                next += 1;
            }
            if bytes
                .get(next)
                .is_some_and(|byte| matches!(byte, b'}' | b']'))
            {
                bytes[pos] = b' ';
            }
            pos += 1;
        } else {
            pos += 1;
        }
    }
    bytes
}

pub fn parse(raw: &[u8], format: Format) -> Result<Document, Code> {
    if raw.len() > super::LIMIT {
        return Err(Code::TooLarge);
    }
    if raw.starts_with(&[0xEF, 0xBB, 0xBF]) {
        return Err(Code::ConfigInvalid);
    }
    let mut parser = Parser {
        raw,
        pos: 0,
        format,
    };
    let root = parser.node(0)?;
    parser.ws()?;
    if parser.pos != raw.len() || !root.is_object() {
        return Err(Code::ConfigInvalid);
    }
    let value: Value = match format {
        Format::Json => serde_json::from_slice(raw),
        Format::Jsonc => serde_json::from_slice(&mask_jsonc(raw)),
    }
    .map_err(|_| Code::ConfigInvalid)?;
    if !value.is_object() {
        return Err(Code::ConfigInvalid);
    }
    Ok(Document { value, root })
}

type Edit = (usize, usize, Vec<u8>);

pub fn apply(raw: &[u8], format: Format, changes: &[FieldChange]) -> Result<Vec<u8>, Code> {
    parse(raw, format)?;
    validate_changes(changes)?;
    let mut current = raw.to_vec();
    for change in changes {
        // Re-parse between changes so each edit is resolved against current
        // spans; path conflicts were rejected before any byte is touched.
        current = apply_one(&current, format, change)?;
    }
    Ok(current)
}

fn validate_changes(changes: &[FieldChange]) -> Result<(), Code> {
    if changes.iter().any(|change| change.path.is_empty()) {
        return Err(Code::ConfigInvalid);
    }
    for change in changes {
        // The patched value sits at this path depth; nested replacement values
        // must fit before any clone or serialization recursion can run.
        if change.path.len() > MAX_DEPTH {
            return Err(Code::ConfigInvalid);
        }
        if let Some(value) = &change.value {
            if !value_within_depth(value, MAX_DEPTH - change.path.len()) {
                return Err(Code::ConfigInvalid);
            }
        }
    }
    for (index, change) in changes.iter().enumerate() {
        for other in &changes[index + 1..] {
            if change.path.starts_with(&other.path) || other.path.starts_with(&change.path) {
                return Err(Code::ConfigInvalid);
            }
        }
    }
    Ok(())
}

// Iterative so an over-deep internal FieldChange is rejected without recursive
// cloning, comparison, or serialization.
fn value_within_depth(value: &Value, limit: usize) -> bool {
    let mut pending = vec![(value, 0usize)];
    while let Some((value, depth)) = pending.pop() {
        if depth > limit {
            return false;
        }
        match value {
            Value::Array(items) => {
                pending.extend(items.iter().map(|item| (item, depth + 1)));
            }
            Value::Object(members) => {
                pending.extend(members.values().map(|item| (item, depth + 1)));
            }
            _ => {}
        }
    }
    true
}

fn apply_one(raw: &[u8], format: Format, change: &FieldChange) -> Result<Vec<u8>, Code> {
    let document = parse(raw, format)?;
    let expected = expected_value(&document.value, change)?;
    let mut node = &document.root;
    let mut value = &document.value;
    for index in 0..change.path.len() {
        let key = &change.path[index];
        let Some(member_index) = node.members.iter().position(|member| &member.key == key) else {
            let Some(new) = &change.value else {
                return finish(raw, format, Vec::new(), expected);
            };
            if !node.is_object() {
                return Err(Code::ConfigInvalid);
            }
            let member = missing_member_text(&change.path[index..], new)?;
            let insert = node.end.checked_sub(1).ok_or(Code::ConfigInvalid)?;
            let mut replacement = Vec::new();
            if !node.members.is_empty()
                && node
                    .members
                    .last()
                    .and_then(|member| member.comma)
                    .is_none()
            {
                replacement.push(b',');
            }
            replacement.extend(member);
            return finish(raw, format, vec![(insert, insert, replacement)], expected);
        };
        let member = &node.members[member_index];
        let Some(current) = value.as_object().and_then(|object| object.get(key)) else {
            return Err(Code::ConfigInvalid);
        };
        if index + 1 == change.path.len() {
            let edits = if let Some(new) = &change.value {
                if current == new {
                    Vec::new()
                } else {
                    // A comment inside the replaced span has no safe position
                    // in a wholesale replacement; keep the file untouched.
                    if format == Format::Jsonc
                        && has_comment(raw, member.value.start, member.value.end)
                    {
                        return Err(Code::ConfigInvalid);
                    }
                    vec![(
                        member.value.start,
                        member.value.end,
                        serde_json::to_vec(new).map_err(|_| Code::ConfigInvalid)?,
                    )]
                }
            } else {
                deletion_edits(raw, node, member_index)?
            };
            return finish(raw, format, edits, expected);
        }
        node = &member.value;
        value = current;
        if !node.is_object() {
            return Err(Code::ConfigInvalid);
        }
    }
    Err(Code::ConfigInvalid)
}

// The managed config patch keeps plugin-array comments and unrelated entries
// byte-for-byte. These helpers operate on one top-level member only; callers
// still validate the resulting document through `finish`.
pub(super) fn member_value_bytes(
    raw: &[u8],
    format: Format,
    key: &str,
) -> Result<Option<Vec<u8>>, Code> {
    let document = parse(raw, format)?;
    let Some(member) = document
        .root
        .members
        .iter()
        .find(|member| member.key == key)
    else {
        return Ok(None);
    };
    Ok(Some(raw[member.value.start..member.value.end].to_vec()))
}

pub(super) fn replace_member_value_bytes(
    raw: &[u8],
    format: Format,
    key: &str,
    replacement: &[u8],
) -> Result<Vec<u8>, Code> {
    let document = parse(raw, format)?;
    let member = document
        .root
        .members
        .iter()
        .find(|member| member.key == key)
        .ok_or(Code::ConfigInvalid)?;
    let value: Value = match format {
        Format::Json => serde_json::from_slice(replacement),
        Format::Jsonc => serde_json::from_slice(&mask_jsonc(replacement)),
    }
    .map_err(|_| Code::ConfigInvalid)?;
    let mut expected = document.value.clone();
    expected
        .as_object_mut()
        .ok_or(Code::ConfigInvalid)?
        .insert(key.into(), value);
    finish(
        raw,
        format,
        vec![(member.value.start, member.value.end, replacement.to_vec())],
        expected,
    )
}

pub(super) fn remove_member_bytes(raw: &[u8], format: Format, key: &str) -> Result<Vec<u8>, Code> {
    let document = parse(raw, format)?;
    let index = document
        .root
        .members
        .iter()
        .position(|member| member.key == key)
        .ok_or(Code::ConfigInvalid)?;
    let mut expected = document.value.clone();
    expected
        .as_object_mut()
        .ok_or(Code::ConfigInvalid)?
        .remove(key);
    finish(
        raw,
        format,
        deletion_edits(raw, &document.root, index)?,
        expected,
    )
}

pub(super) fn append_array_entry(
    raw: &[u8],
    format: Format,
    key: &str,
    entry: &[u8],
) -> Result<Vec<u8>, Code> {
    let entry_value: Value = serde_json::from_slice(entry).map_err(|_| Code::ConfigInvalid)?;
    let document = parse(raw, format)?;
    let Some(member) = document
        .root
        .members
        .iter()
        .find(|member| member.key == key)
    else {
        let change = FieldChange {
            path: vec![key.into()],
            value: Some(Value::Array(vec![entry_value])),
        };
        return apply(raw, format, std::slice::from_ref(&change));
    };
    let array = &member.value;
    let mut expected = document.value.clone();
    expected[key]
        .as_array_mut()
        .ok_or(Code::ConfigInvalid)?
        .push(entry_value);
    let close = array.end.checked_sub(1).ok_or(Code::ConfigInvalid)?;
    let last = last_array_token(raw, array.start, array.end)?;
    let insert = match last {
        None => entry.to_vec(),
        Some(b',') => entry.to_vec(),
        Some(_) => {
            let mut bytes = Vec::with_capacity(entry.len() + 1);
            bytes.push(b',');
            bytes.extend_from_slice(entry);
            bytes
        }
    };
    finish(raw, format, vec![(close, close, insert)], expected)
}

fn last_array_token(raw: &[u8], start: usize, end: usize) -> Result<Option<u8>, Code> {
    if raw.get(start) != Some(&b'[') || end <= start + 1 || raw.get(end - 1) != Some(&b']') {
        return Err(Code::ConfigInvalid);
    }
    let mut pos = start + 1;
    let mut last = None;
    while pos < end - 1 {
        match raw[pos] {
            byte if whitespace(byte) => pos += 1,
            b'/' if raw.get(pos + 1) == Some(&b'/') => {
                pos += 2;
                while pos < end - 1 && !matches!(raw[pos], b'\n' | b'\r') {
                    pos += 1;
                }
            }
            b'/' if raw.get(pos + 1) == Some(&b'*') => {
                pos += 2;
                while pos + 1 < end - 1 && !(raw[pos] == b'*' && raw[pos + 1] == b'/') {
                    pos += 1;
                }
                pos = (pos + 2).min(end - 1);
            }
            b'"' => {
                pos += 1;
                while pos < end - 1 {
                    match raw[pos] {
                        b'\\' => pos = (pos + 2).min(end - 1),
                        b'"' => {
                            pos += 1;
                            break;
                        }
                        _ => pos += 1,
                    }
                }
                last = Some(b'"');
            }
            byte => {
                last = Some(byte);
                pos += 1;
            }
        }
    }
    Ok(last)
}

fn expected_value(old: &Value, change: &FieldChange) -> Result<Value, Code> {
    let mut output = old.clone();
    let mut current = &mut output;
    for key in &change.path[..change.path.len() - 1] {
        let object = current.as_object_mut().ok_or(Code::ConfigInvalid)?;
        if !object.contains_key(key) {
            if change.value.is_none() {
                return Ok(output);
            }
            object.insert(key.clone(), Value::Object(Map::new()));
        }
        current = object.get_mut(key).ok_or(Code::ConfigInvalid)?;
    }
    let object = current.as_object_mut().ok_or(Code::ConfigInvalid)?;
    let key = change.path.last().ok_or(Code::ConfigInvalid)?.clone();
    match &change.value {
        Some(value) => {
            object.insert(key, value.clone());
        }
        None => {
            object.remove(&key);
        }
    }
    Ok(output)
}

fn missing_member_text(path: &[String], value: &Value) -> Result<Vec<u8>, Code> {
    let mut nested = value.clone();
    for key in path[1..].iter().rev() {
        let mut object = Map::new();
        object.insert(key.clone(), nested);
        nested = Value::Object(object);
    }
    let mut text = serde_json::to_vec(&path[0]).map_err(|_| Code::ConfigInvalid)?;
    text.push(b':');
    text.extend(serde_json::to_vec(&nested).map_err(|_| Code::ConfigInvalid)?);
    Ok(text)
}

fn deletion_edits(raw: &[u8], node: &Node, index: usize) -> Result<Vec<Edit>, Code> {
    let member = &node.members[index];
    let comma = match member.comma {
        Some(comma) => Some(comma),
        None if index > 0 => Some(node.members[index - 1].comma.ok_or(Code::ConfigInvalid)?),
        None => None,
    };
    let mut edits = vec![
        (member.key_start, member.key_end, Vec::new()),
        (member.colon, member.colon + 1, Vec::new()),
    ];
    edits.extend(
        token_ranges(raw, member.value.start, member.value.end)
            .into_iter()
            .map(|(start, end)| (start, end, Vec::new())),
    );
    if let Some(comma) = comma {
        edits.push((comma, comma + 1, Vec::new()));
    }
    Ok(edits)
}

// Deletion removes syntax tokens but keeps every comment and whitespace byte
// inside and around the member.
fn token_ranges(raw: &[u8], start: usize, end: usize) -> Vec<(usize, usize)> {
    let mut ranges = Vec::new();
    let mut pos = start;
    while pos < end {
        match raw[pos] {
            byte if whitespace(byte) => pos += 1,
            b'/' if raw.get(pos + 1) == Some(&b'/') => {
                pos += 2;
                while pos < end && !matches!(raw[pos], b'\n' | b'\r') {
                    pos += 1;
                }
            }
            b'/' if raw.get(pos + 1) == Some(&b'*') => {
                pos += 2;
                while pos + 1 < end && !(raw[pos] == b'*' && raw[pos + 1] == b'/') {
                    pos += 1;
                }
                pos = if pos + 1 < end { pos + 2 } else { end };
            }
            b'"' => {
                let string = pos;
                pos += 1;
                while pos < end {
                    match raw[pos] {
                        b'\\' => pos = (pos + 2).min(end),
                        b'"' => {
                            pos += 1;
                            break;
                        }
                        _ => pos += 1,
                    }
                }
                ranges.push((string, pos));
            }
            _ => {
                ranges.push((pos, pos + 1));
                pos += 1;
            }
        }
    }
    ranges
}

fn finish(raw: &[u8], format: Format, edits: Vec<Edit>, expected: Value) -> Result<Vec<u8>, Code> {
    let mut edits = edits;
    edits.sort_by_key(|edit| edit.0);
    let mut normalized: Vec<Edit> = Vec::new();
    for (start, end, replacement) in edits {
        if start > end || end > raw.len() {
            return Err(Code::ConfigInvalid);
        }
        if let Some(previous) = normalized.last_mut() {
            if start < previous.1 {
                return Err(Code::ConfigInvalid);
            }
            if start == previous.1 && replacement.is_empty() && previous.2.is_empty() {
                previous.1 = end;
                continue;
            }
        }
        normalized.push((start, end, replacement));
    }
    // One pass over untouched slices and replacements; repeated suffix splices
    // would be quadratic for values with many separately deleted tokens.
    let mut output = Vec::with_capacity(raw.len());
    let mut cursor = 0;
    for (start, end, replacement) in normalized {
        output.extend_from_slice(&raw[cursor..start]);
        output.extend_from_slice(&replacement);
        cursor = end;
    }
    output.extend_from_slice(&raw[cursor..]);
    if output.len() > super::LIMIT {
        return Err(Code::TooLarge);
    }
    if parse(&output, format)?.value != expected {
        return Err(Code::ConfigInvalid);
    }
    Ok(output)
}

fn has_comment(raw: &[u8], start: usize, end: usize) -> bool {
    let mut pos = start;
    while pos < end {
        match raw[pos] {
            b'"' => {
                pos += 1;
                while pos < end {
                    match raw[pos] {
                        b'\\' => pos = (pos + 2).min(end),
                        b'"' => {
                            pos += 1;
                            break;
                        }
                        _ => pos += 1,
                    }
                }
            }
            b'/' if raw.get(pos + 1) == Some(&b'/') => return true,
            b'/' if raw.get(pos + 1) == Some(&b'*') => return true,
            _ => pos += 1,
        }
    }
    false
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn jsonc_byte_spans_and_escaped_duplicates() {
        let raw = concat!(
            "{ // top\r\n",
            "  /*before*/\"model\" /*mk*/ : \"openai/a\" /*after*/ ,\r\n",
            "  \"providers\" : {\"local-router\":{\"settings\":{\"baseURL\":\"http://127.0.0.1:19002/v1\"},\"models\":{\"build\":{}}},},\r\n",
            "  \"note\":\"// string /* not a comment */ and trailing comma ,\",\r\n",
            "  \"escaped\":{\"\\u006dodel\":1,\"tail\":true},\r\n",
            "  \"empty\":{},\r\n",
            "  \"尾\" : [1, 2,]\r\n",
            "}\r\n",
        )
        .as_bytes();
        let document = parse(raw, Format::Jsonc).unwrap();
        assert_eq!(document.value["model"], "openai/a");
        assert_eq!(document.value["escaped"]["model"], 1);
        assert_eq!(
            document.value["note"],
            "// string /* not a comment */ and trailing comma ,"
        );
        let member = document.root.member_entry("model").unwrap();
        assert_eq!(&raw[member.key_start..member.key_end], b"\"model\"");
        assert_eq!(&raw[member.value.start..member.value.end], b"\"openai/a\"");
        assert_eq!(
            document
                .root
                .member_entry("empty")
                .unwrap()
                .value
                .members
                .len(),
            0
        );

        for format in [Format::Json, Format::Jsonc] {
            assert_eq!(
                parse(br#"{"model":1,"\u006dodel":2}"#, format).unwrap_err(),
                Code::ConfigInvalid
            );
        }

        let expected = std::str::from_utf8(raw)
            .unwrap()
            .replace("\"openai/a\"", "\"local-router/build\"");
        let replaced = apply(
            raw,
            Format::Jsonc,
            &[FieldChange {
                path: vec!["model".into()],
                value: Some(Value::String("local-router/build".into())),
            }],
        )
        .unwrap();
        assert_eq!(replaced, expected.as_bytes());
        for comment in [
            b"/*before*/".as_slice(),
            b"/*mk*/".as_slice(),
            b"/*after*/".as_slice(),
        ] {
            assert!(replaced.windows(comment.len()).any(|w| w == comment));
        }

        let deleted = apply(
            raw,
            Format::Jsonc,
            &[FieldChange {
                path: vec!["model".into()],
                value: None,
            }],
        )
        .unwrap();
        let deleted_value = parse(&deleted, Format::Jsonc).unwrap().value;
        assert!(deleted_value.get("model").is_none());
        assert_eq!(deleted_value["providers"], document.value["providers"]);
        assert_eq!(deleted_value["note"], document.value["note"]);
        assert_eq!(deleted_value["尾"], document.value["尾"]);
        for comment in [
            b"/*before*/".as_slice(),
            b"/*mk*/".as_slice(),
            b"/*after*/".as_slice(),
        ] {
            assert!(deleted.windows(comment.len()).any(|w| w == comment));
        }

        let inserted = apply(
            raw,
            Format::Jsonc,
            &[FieldChange {
                path: vec!["agents".into(), "build".into(), "model".into()],
                value: Some(Value::String("local-router/build".into())),
            }],
        )
        .unwrap();
        let text = std::str::from_utf8(raw).unwrap();
        let close = text.rfind('}').unwrap();
        let expected = format!(
            "{},\"agents\":{{\"build\":{{\"model\":\"local-router/build\"}}}}{}",
            &text[..close],
            &text[close..]
        );
        assert_eq!(inserted, expected.as_bytes());
        assert_eq!(
            parse(&inserted, Format::Jsonc).unwrap().value["agents"]["build"]["model"],
            "local-router/build"
        );

        let siblings = apply(
            br#"{"keep":true}"#,
            Format::Jsonc,
            &[
                FieldChange {
                    path: vec!["agents".into(), "a".into(), "model".into()],
                    value: Some(Value::String("openai/a".into())),
                },
                FieldChange {
                    path: vec!["agents".into(), "b".into(), "model".into()],
                    value: Some(Value::String("openai/b".into())),
                },
            ],
        )
        .unwrap();
        assert_eq!(
            siblings,
            br#"{"keep":true,"agents":{"a":{"model":"openai/a"},"b":{"model":"openai/b"}}}"#
        );

        for (input, key, expected) in [
            (r#"{"a":1,"b":2,"c":3}"#, "a", r#"{"b":2,"c":3}"#),
            (r#"{"a":1,"b":2,"c":3}"#, "b", r#"{"a":1,"c":3}"#),
            (r#"{"a":1,"b":2,"c":3}"#, "c", r#"{"a":1,"b":2}"#),
            (r#"{"a":1}"#, "a", r#"{}"#),
            (r#"{"a":1,"b":2,}"#, "b", r#"{"a":1,}"#),
            (r#"{"a":1,}"#, "a", r#"{}"#),
        ] {
            let output = apply(
                input.as_bytes(),
                Format::Jsonc,
                &[FieldChange {
                    path: vec![key.into()],
                    value: None,
                }],
            )
            .unwrap_or_else(|error| panic!("{input}: {error:?}"));
            assert_eq!(output, expected.as_bytes(), "{input}");
        }

        for (input, expected) in [
            (r#"{"a":1,/*tail*/}"#, r#"{"a":1,/*tail*/"b":2}"#),
            (r#"{"a":1/*tail*/}"#, r#"{"a":1/*tail*/,"b":2}"#),
            (r#"{/*empty*/}"#, r#"{/*empty*/"b":2}"#),
        ] {
            let output = apply(
                input.as_bytes(),
                Format::Jsonc,
                &[FieldChange {
                    path: vec!["b".into()],
                    value: Some(Value::from(2)),
                }],
            )
            .unwrap();
            assert_eq!(output, expected.as_bytes(), "{input}");
        }

        let string_raw = br#"{"url":"https://example.test/a//b/*c*/","model":"openai/a"}"#;
        let output = apply(
            string_raw,
            Format::Jsonc,
            &[FieldChange {
                path: vec!["model".into()],
                value: None,
            }],
        )
        .unwrap();
        assert_eq!(output, br#"{"url":"https://example.test/a//b/*c*/"}"#);
    }

    #[test]
    fn strict_json_and_limits_reject_before_patch() {
        let change = [FieldChange {
            path: vec!["model".into()],
            value: Some(Value::String("openai/a".into())),
        }];
        for raw in [
            br#"{"a":1/*comment*/}"#.as_slice(),
            b"// leading\n{}",
            br#"{"a":1,}"#,
            b"\xEF\xBB\xBF{}",
            br#"{"a":1 /* unterminated"#,
            br#"{"a":1,"a":2}"#,
            br#"{"a":1,"\u0061":2}"#,
            b"[]",
            b"\"model\"",
        ] {
            assert_eq!(
                apply(raw, Format::Json, &change).unwrap_err(),
                Code::ConfigInvalid
            );
        }
        assert!(parse(br#"{/* comment */"a":1,}"#, Format::Jsonc).is_ok());
        assert!(parse(br#"{"a":1,"\u0061":2}"#, Format::Jsonc).is_err());
        assert!(parse(b"[]", Format::Jsonc).is_err());
        assert!(apply(b"\xEF\xBB\xBF{}", Format::Jsonc, &change).is_err());
        assert!(apply(br#"{"a":1 /* unterminated"#, Format::Jsonc, &change).is_err());

        let nested = |levels: usize| {
            format!("{{\"depth\":{}{}}}", "[".repeat(levels), "]".repeat(levels)).into_bytes()
        };
        assert!(apply(&nested(64), Format::Json, &change).is_ok());
        assert_eq!(
            apply(&nested(65), Format::Json, &change).unwrap_err(),
            Code::ConfigInvalid
        );

        let mut boundary = br#"{"model":"openai/a"}"#.to_vec();
        boundary.resize(super::super::LIMIT, b' ');
        assert!(parse(&boundary, Format::Json).is_ok());
        boundary.push(b' ');
        assert_eq!(
            apply(&boundary, Format::Json, &change).unwrap_err(),
            Code::TooLarge
        );

        for changes in [
            vec![
                FieldChange {
                    path: vec!["a".into()],
                    value: Some(Value::from(2)),
                },
                FieldChange {
                    path: vec!["a".into()],
                    value: None,
                },
            ],
            vec![
                FieldChange {
                    path: vec!["a".into()],
                    value: Some(Value::from(2)),
                },
                FieldChange {
                    path: vec!["a".into(), "b".into()],
                    value: Some(Value::from(3)),
                },
            ],
        ] {
            assert_eq!(
                apply(br#"{"a":1}"#, Format::Json, &changes).unwrap_err(),
                Code::ConfigInvalid
            );
        }
        assert_eq!(
            apply(br#"{"a":1}"#, Format::Json, &[]).unwrap(),
            br#"{"a":1}"#
        );
    }

    #[test]
    fn jsonc_commented_object_replacement_preserves_comment_or_fails_closed() {
        let raw = br#"{"model":{"providerID":"openai",/*keep*/"model":"a"},"x":1}"#;

        let nested = apply(
            raw,
            Format::Jsonc,
            &[FieldChange {
                path: vec!["model".into(), "model".into()],
                value: Some(Value::String("openai/b".into())),
            }],
        )
        .unwrap();
        assert_eq!(
            nested,
            br#"{"model":{"providerID":"openai",/*keep*/"model":"openai/b"},"x":1}"#
        );

        // The comment has no safe position if the whole object is replaced.
        assert_eq!(
            apply(
                raw,
                Format::Jsonc,
                &[FieldChange {
                    path: vec!["model".into()],
                    value: Some(Value::String("openai/b".into())),
                }],
            )
            .unwrap_err(),
            Code::ConfigInvalid
        );
    }

    #[test]
    fn jsonc_many_token_deletion_preserves_comments_and_suffix() {
        const ITEMS: usize = 50_000;
        let mut input = String::from("{\"model\": [");
        let mut expected = String::from("{ ");
        for index in 0..ITEMS {
            if index > 0 {
                input.push_str(" , ");
                expected.push_str("  ");
            }
            input.push('1');
        }
        input.push_str(" /*keep*/],\n \"suffix\": [1, 1],\n \"tail\": {/*t*/}}\n");
        expected.push_str(" /*keep*/\n \"suffix\": [1, 1],\n \"tail\": {/*t*/}}\n");
        assert!(input.len() < super::super::LIMIT);

        let output = apply(
            input.as_bytes(),
            Format::Jsonc,
            &[FieldChange {
                path: vec!["model".into()],
                value: None,
            }],
        )
        .unwrap();
        assert_eq!(output, expected.as_bytes());
    }

    #[test]
    fn patch_depth_limits_reject_before_recursive_work_and_accept_boundary() {
        fn nested(depth: usize) -> Value {
            let mut value = Value::from(0);
            for _ in 0..depth {
                value = Value::Array(vec![value]);
            }
            value
        }
        fn path(length: usize) -> Vec<String> {
            (0..length).map(|index| format!("k{index}")).collect()
        }

        let deep = path(64);
        let inserted = apply(
            br#"{"anchor":true}"#,
            Format::Json,
            &[FieldChange {
                path: deep.clone(),
                value: Some(Value::from(1)),
            }],
        )
        .unwrap();
        let parsed = parse(&inserted, Format::Json).unwrap().value;
        let mut current = &parsed;
        for key in &deep {
            current = current.get(key.as_str()).unwrap();
        }
        assert_eq!(current, &Value::from(1));
        assert!(apply(
            &inserted,
            Format::Json,
            &[FieldChange {
                path: deep,
                value: None,
            }],
        )
        .is_ok());

        assert_eq!(
            apply(
                br#"{"anchor":true}"#,
                Format::Json,
                &[FieldChange {
                    path: path(65),
                    value: Some(Value::from(1)),
                }],
            )
            .unwrap_err(),
            Code::ConfigInvalid
        );
        assert_eq!(
            apply(
                br#"{"anchor":true}"#,
                Format::Json,
                &[FieldChange {
                    path: path(65),
                    value: None,
                }],
            )
            .unwrap_err(),
            Code::ConfigInvalid
        );

        let model = vec!["model".to_string()];
        let replaced = apply(
            br#"{"model":"x"}"#,
            Format::Json,
            &[FieldChange {
                path: model.clone(),
                value: Some(nested(63)),
            }],
        )
        .unwrap();
        assert_eq!(
            parse(&replaced, Format::Json).unwrap().value["model"],
            nested(63)
        );
        assert_eq!(
            apply(
                br#"{"model":"x"}"#,
                Format::Json,
                &[FieldChange {
                    path: model,
                    value: Some(nested(64)),
                }],
            )
            .unwrap_err(),
            Code::ConfigInvalid
        );

        assert!(apply(
            br#"{}"#,
            Format::Json,
            &[FieldChange {
                path: path(63),
                value: Some(nested(1)),
            }],
        )
        .is_ok());
        assert_eq!(
            apply(
                br#"{}"#,
                Format::Json,
                &[FieldChange {
                    path: path(64),
                    value: Some(nested(1)),
                }],
            )
            .unwrap_err(),
            Code::ConfigInvalid
        );
    }

    #[test]
    fn jsonc_remove_preserves_adjacent_comments() {
        let raw = br#"{/*before*/"model":"openai/a"/*after*/,"x":1,}"#;
        let output = apply(
            raw,
            Format::Jsonc,
            &[FieldChange {
                path: vec!["model".into()],
                value: None,
            }],
        )
        .unwrap();
        assert_eq!(output, br#"{/*before*//*after*/"x":1,}"#);
        assert_eq!(
            parse(&output, Format::Jsonc).unwrap().value,
            serde_json::json!({"x":1})
        );

        for (input, key, expected) in [
            (
                br#"{/*before*/"model":"openai/a"/*after*/,"x":1,/*tail*/}"#.as_slice(),
                "model",
                br#"{/*before*//*after*/"x":1,/*tail*/}"#.as_slice(),
            ),
            (
                br#"{"a":1,"b":{"x":2 /*inner*/},"c":3}"#,
                "b",
                br#"{"a":1, /*inner*/"c":3}"#,
            ),
            (
                br#"{"a":1,"b"/*key*/:/*colon*/{"x":2},"c":3}"#,
                "b",
                br#"{"a":1,/*key*//*colon*/"c":3}"#,
            ),
            (
                b"{\"a\":1,\"b\":2//line\n,\"c\":3}",
                "b",
                b"{\"a\":1,//line\n\"c\":3}",
            ),
        ] {
            let output = apply(
                input,
                Format::Jsonc,
                &[FieldChange {
                    path: vec![key.into()],
                    value: None,
                }],
            )
            .unwrap();
            assert_eq!(output, expected, "{}", String::from_utf8_lossy(input));
        }
    }
}
