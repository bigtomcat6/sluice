// SPDX-License-Identifier: Apache-2.0
use std::borrow::Cow;
use std::collections::HashSet;
use std::io::{self, Write};

use crate::snapshot::BODY_OVERRIDE_MAX_DEPTH;

use super::super::{
    simple_string_value, validate_json_strings, RawJsonCursor, INLINE_OBJECT_MEMBERS,
};

pub(super) fn string(raw: &str) -> Option<Cow<'_, str>> {
    match simple_string_value(raw) {
        Some(value) => Some(Cow::Borrowed(value)),
        None => serde_json::from_str::<String>(raw).ok().map(Cow::Owned),
    }
}

// Unlike the direct-lane object iterator, handle escaped and wide objects.
pub(in crate::cross_request) fn members<'a>(
    raw: &'a str,
    mut visit: impl FnMut(Cow<'a, str>, &'a str) -> Option<()>,
) -> Option<()> {
    let mut cursor = RawJsonCursor::new(raw);
    object(&mut cursor, |key, cursor| visit(key, cursor.parse_value()?))?;
    cursor.at_end().then_some(())
}

fn object<'a>(
    cursor: &mut RawJsonCursor<'a>,
    mut visit: impl FnMut(Cow<'a, str>, &mut RawJsonCursor<'a>) -> Option<()>,
) -> Option<()> {
    cursor.skip_space();
    cursor.expect(b'{')?;
    cursor.skip_space();
    if cursor.eat(b'}') {
        return Some(());
    }
    loop {
        let key = string(cursor.take_string()?)?;
        cursor.skip_space();
        cursor.expect(b':')?;
        visit(key, cursor)?;
        cursor.skip_space();
        if !cursor.eat(b',') {
            return cursor.expect(b'}');
        }
    }
}

pub(in crate::cross_request) fn valid_override(raw: &str) -> bool {
    let mut cursor = RawJsonCursor::new(raw);
    valid_value(&mut cursor, 0).is_some() && cursor.at_end()
}

/// Stringify already validated tool arguments without a JSON value tree.
pub(in crate::cross_request) fn write_tool_arguments(
    out: &mut impl Write,
    raw: &str,
) -> Option<()> {
    // Detect unsupported spellings (wide objects) before
    // writing the opening quote, so a caller that falls back to the canonical
    // encoder on `None` never sees a partial string in its buffer.
    let mut scan = RawJsonCursor::new(raw);
    compact(&mut std::io::sink(), &mut scan)?;
    scan.at_end().then_some(())?;
    out.write_all(b"\"").ok()?;
    let mut cursor = RawJsonCursor::new(raw);
    compact(&mut Quoted(out), &mut cursor)?;
    cursor.at_end().then_some(())?;
    out.write_all(b"\"").ok()
}

/// Write one already validated raw JSON value in canonical compact form.
pub(in crate::cross_request) fn write_compact_value(out: &mut impl Write, raw: &str) -> Option<()> {
    let mut cursor = RawJsonCursor::new(raw);
    compact(out, &mut cursor)?;
    cursor.at_end().then_some(())
}

fn compact(out: &mut impl Write, cursor: &mut RawJsonCursor<'_>) -> Option<()> {
    cursor.skip_space();
    match cursor.peek()? {
        b'{' => {
            cursor.expect(b'{')?;
            let mut fields = [const { (Cow::Borrowed(""), "") }; INLINE_OBJECT_MEMBERS];
            let mut count = 0;
            cursor.skip_space();
            if !cursor.eat(b'}') {
                loop {
                    let key = string(cursor.take_string()?)?;
                    cursor.skip_space();
                    cursor.expect(b':')?;
                    *fields.get_mut(count)? = (key, cursor.parse_value()?);
                    count += 1;
                    cursor.skip_space();
                    if !cursor.eat(b',') {
                        cursor.expect(b'}')?;
                        break;
                    }
                }
            }
            let fields = &mut fields[..count];
            fields.sort_unstable_by(|(left, _), (right, _)| left.cmp(right));
            out.write_all(b"{").ok()?;
            for (index, (key, value)) in fields.iter().enumerate() {
                if index != 0 {
                    out.write_all(b",").ok()?;
                }
                serde_json::to_writer(&mut *out, key).ok()?;
                out.write_all(b":").ok()?;
                compact(out, &mut RawJsonCursor::new(value))?;
            }
            out.write_all(b"}").ok()
        }
        b'[' => {
            cursor.expect(b'[')?;
            out.write_all(b"[").ok()?;
            cursor.skip_space();
            if !cursor.eat(b']') {
                loop {
                    compact(out, cursor)?;
                    cursor.skip_space();
                    if !cursor.eat(b',') {
                        cursor.expect(b']')?;
                        break;
                    }
                    out.write_all(b",").ok()?;
                }
            }
            out.write_all(b"]").ok()
        }
        b'"' => {
            let raw = cursor.take_string()?;
            if raw.contains('\\') {
                serde_json::to_writer(out, &string(raw)?).ok()
            } else {
                out.write_all(raw.as_bytes()).ok()
            }
        }
        _ => out.write_all(cursor.parse_value()?.as_bytes()).ok(),
    }
}

struct Quoted<'a, W>(&'a mut W);

impl<W: Write> Write for Quoted<'_, W> {
    fn write(&mut self, bytes: &[u8]) -> io::Result<usize> {
        let mut start = 0;
        for (index, &byte) in bytes.iter().enumerate() {
            if byte == b'"' || byte == b'\\' {
                self.0.write_all(&bytes[start..index])?;
                self.0.write_all(&[b'\\', byte])?;
                start = index + 1;
            }
        }
        self.0.write_all(&bytes[start..])?;
        Ok(bytes.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        self.0.flush()
    }
}

fn valid_value(cursor: &mut RawJsonCursor<'_>, depth: usize) -> Option<()> {
    cursor.skip_space();
    match cursor.peek()? {
        b'{' | b'[' if depth >= BODY_OVERRIDE_MAX_DEPTH => None,
        b'{' => {
            let mut inline = [""; 8];
            let mut len = 0;
            let mut overflow = HashSet::new();
            object(cursor, |key, cursor| {
                if inline[..len].contains(&key.as_ref()) {
                    return None;
                }
                if let Cow::Borrowed(key) = key {
                    if len < inline.len() && overflow.is_empty() {
                        inline[len] = key;
                        len += 1;
                    } else if !overflow.insert(Cow::Borrowed(key)) {
                        return None;
                    }
                } else if !overflow.insert(key) {
                    return None;
                }
                valid_value(cursor, depth + 1)
            })
        }
        b'[' => {
            cursor.expect(b'[')?;
            cursor.skip_space();
            if cursor.eat(b']') {
                return Some(());
            }
            loop {
                valid_value(cursor, depth + 1)?;
                cursor.skip_space();
                if !cursor.eat(b',') {
                    return cursor.expect(b']');
                }
            }
        }
        _ => validate_json_strings(cursor.parse_value()?).then_some(()),
    }
}
