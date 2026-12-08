// SPDX-License-Identifier: Apache-2.0
//! Index the selected body while charging every JSON token, even in fields
//! the codec won't read. The standalone snapshot keeps its serde raw visitor.

use std::collections::HashSet;

use serde_json::{Map, Number, Value};

use super::{Cow, Fields, IndexedValue, StrictJsonError};

const MAX_DEPTH: usize = 64;
const MAX_MEMBERS: usize = 2_097_152;
const MAX_TOKENS: usize = 8_388_608;
// Match the historical serde_json limit for a standalone configured value.
pub(crate) const BODY_OVERRIDE_MAX_DEPTH: usize = 127;

pub(crate) enum NumberTokenSource {
    SelectedBody,
    BodyOverride,
}

pub(super) fn index(body: &[u8]) -> Result<Fields<'_>, ()> {
    let mut scan = Scanner {
        rest: std::str::from_utf8(body).map_err(|_| ())?,
        members: MAX_MEMBERS,
        tokens: MAX_TOKENS,
    };
    let mut fields = Fields::new();
    scan.token()?;
    scan.take(b'{')?;
    scan.object(1, |name, key, value| {
        if fields
            .insert(name, (key, IndexedValue::Span(value)))
            .is_some()
        {
            return Err(());
        }
        Ok(())
    })?;
    scan.space();
    if !scan.rest.is_empty() {
        return Err(());
    }
    Ok(fields)
}

struct Scanner<'a> {
    rest: &'a str,
    members: usize,
    tokens: usize,
}

/// Materialize one codec field, embedded argument string, or configured value.
/// The caller supplies the representation for a validated numeric token.
pub(crate) fn decode_number_tokens(
    input: &str,
    source: NumberTokenSource,
    mut number: impl FnMut(&str) -> Number,
) -> Result<Value, StrictJsonError> {
    let (max_depth, members, tokens) = match source {
        NumberTokenSource::SelectedBody => (MAX_DEPTH, MAX_MEMBERS, MAX_TOKENS),
        NumberTokenSource::BodyOverride => (BODY_OVERRIDE_MAX_DEPTH, usize::MAX, usize::MAX),
    };
    let mut scan = Scanner {
        rest: input,
        members,
        tokens,
    };
    let mut duplicate = false;
    let value = scan
        .decoded_value(max_depth, &mut number, &mut duplicate)
        .map_err(|()| {
            if duplicate {
                StrictJsonError::DuplicateKey
            } else {
                StrictJsonError::Invalid
            }
        })?;
    scan.space();
    if !scan.rest.is_empty() {
        return Err(StrictJsonError::Invalid);
    }
    Ok(value)
}

impl<'a> Scanner<'a> {
    fn space(&mut self) {
        self.rest = self.rest.trim_start_matches([' ', '\r', '\n', '\t']);
    }

    fn peek(&self) -> Option<u8> {
        self.rest.as_bytes().first().copied()
    }

    fn eat(&mut self, byte: u8) -> bool {
        if self.peek() == Some(byte) {
            self.rest = &self.rest[1..];
            true
        } else {
            false
        }
    }

    fn take(&mut self, byte: u8) -> Result<(), ()> {
        self.eat(byte).then_some(()).ok_or(())
    }

    fn token(&mut self) -> Result<(), ()> {
        self.tokens = self.tokens.checked_sub(1).ok_or(())?;
        self.space();
        Ok(())
    }

    fn value(&mut self, depth: usize) -> Result<&'a str, ()> {
        self.token()?;
        let start = self.rest;
        match self.peek().ok_or(())? {
            b'{' if depth <= MAX_DEPTH => {
                self.take(b'{')?;
                // Most repeated message objects have only a few borrowed keys.
                let mut inline = [const { Cow::Borrowed("") }; 8];
                let mut n = 0;
                let mut spill = None::<HashSet<Cow<'a, str>>>;
                self.object(depth, |name, _, _| {
                    if let Some(seen) = &mut spill {
                        return seen.insert(name).then_some(()).ok_or(());
                    }
                    if inline[..n].contains(&name) {
                        return Err(());
                    }
                    if n < inline.len() {
                        inline[n] = name;
                        n += 1;
                    } else {
                        let mut seen = HashSet::with_capacity(16);
                        seen.extend(inline.iter_mut().map(std::mem::take));
                        seen.insert(name);
                        spill = Some(seen);
                    }
                    Ok(())
                })?;
            }
            b'[' if depth <= MAX_DEPTH => {
                self.take(b'[')?;
                self.container(b']', |scan| scan.value(depth + 1).map(drop))?;
            }
            b'"' => {
                self.string()?;
            }
            b't' => self.literal("true")?,
            b'f' => self.literal("false")?,
            b'n' => self.literal("null")?,
            b'-' | b'0'..=b'9' => self.number()?,
            _ => return Err(()),
        }
        Ok(&start[..start.len() - self.rest.len()])
    }

    fn container(
        &mut self,
        end: u8,
        mut element: impl FnMut(&mut Self) -> Result<(), ()>,
    ) -> Result<(), ()> {
        self.space();
        if self.peek() != Some(end) {
            loop {
                element(self)?;
                self.space();
                if !self.eat(b',') {
                    break;
                }
            }
        }
        self.token()?;
        self.take(end)
    }

    fn object(
        &mut self,
        depth: usize,
        mut member: impl FnMut(Cow<'a, str>, &'a str, &'a str) -> Result<(), ()>,
    ) -> Result<(), ()> {
        self.container(b'}', |scan| {
            let (name, key) = scan.member_key()?;
            let value = scan.value(depth + 1)?;
            member(name, key, value)
        })
    }

    fn member_key(&mut self) -> Result<(Cow<'a, str>, &'a str), ()> {
        self.token()?;
        self.members = self.members.checked_sub(1).ok_or(())?;
        let (key, escaped) = self.string()?;
        let name = if escaped {
            Cow::Owned(serde_json::from_str(key).map_err(|_| ())?)
        } else {
            Cow::Borrowed(&key[1..key.len() - 1])
        };
        self.space();
        self.take(b':')?;
        Ok((name, key))
    }

    fn decoded_value(
        &mut self,
        depth_left: usize,
        number: &mut impl FnMut(&str) -> Number,
        duplicate: &mut bool,
    ) -> Result<Value, ()> {
        self.space();
        match self.peek().ok_or(())? {
            b'{' if depth_left > 0 => {
                self.token()?;
                self.take(b'{')?;
                let mut members = Map::new();
                self.container(b'}', |scan| {
                    let (key, _) = scan.member_key()?;
                    if members.contains_key(key.as_ref()) {
                        *duplicate = true;
                        return Err(());
                    }
                    members.insert(
                        key.into_owned(),
                        scan.decoded_value(depth_left - 1, number, duplicate)?,
                    );
                    Ok(())
                })?;
                Ok(Value::Object(members))
            }
            b'[' if depth_left > 0 => {
                self.token()?;
                self.take(b'[')?;
                let mut items = Vec::new();
                self.container(b']', |scan| {
                    items.push(scan.decoded_value(depth_left - 1, number, duplicate)?);
                    Ok(())
                })?;
                Ok(Value::Array(items))
            }
            b'{' | b'[' => Err(()),
            first => {
                let raw = self.value(1)?; // Scalars don't consume a level.
                match first {
                    b'-' | b'0'..=b'9' => Ok(Value::Number(number(raw))),
                    b'"' => decode_string(raw).map(Value::String),
                    b't' => Ok(Value::Bool(true)),
                    b'f' => Ok(Value::Bool(false)),
                    b'n' => Ok(Value::Null),
                    _ => Err(()),
                }
            }
        }
    }

    fn string(&mut self) -> Result<(&'a str, bool), ()> {
        let start = self.rest;
        self.take(b'"')?;
        let bytes = self.rest.as_bytes();
        let mut i = 0;
        let mut escaped = false;
        while let Some(&byte) = bytes.get(i) {
            i += 1;
            match byte {
                b'"' => {
                    self.rest = &self.rest[i..];
                    return Ok((&start[..i + 1], escaped));
                }
                b'\\' => {
                    escaped = true;
                    match bytes.get(i).ok_or(())? {
                        b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => i += 1,
                        b'u' if bytes
                            .get(i + 1..i + 5)
                            .is_some_and(|hex| hex.iter().all(u8::is_ascii_hexdigit)) =>
                        {
                            i += 5
                        }
                        _ => return Err(()),
                    }
                }
                0..=0x1f => return Err(()),
                _ => {}
            }
        }
        Err(())
    }

    fn literal(&mut self, word: &str) -> Result<(), ()> {
        self.rest = self.rest.strip_prefix(word).ok_or(())?;
        Ok(())
    }

    fn number(&mut self) -> Result<(), ()> {
        self.eat(b'-');
        if !self.eat(b'0') {
            self.digits()?;
        }
        if self.eat(b'.') {
            self.digits()?;
        }
        if self.eat(b'e') || self.eat(b'E') {
            if !self.eat(b'+') {
                self.eat(b'-');
            }
            self.digits()?;
        }
        Ok(())
    }

    fn digits(&mut self) -> Result<(), ()> {
        let end = self.rest.bytes().take_while(u8::is_ascii_digit).count();
        if end == 0 {
            return Err(());
        }
        self.rest = &self.rest[end..];
        Ok(())
    }
}

// `Scanner::string` validated the escape syntax. Decode to the final string
// without allocating a temporary escape buffer for each transcript entry.
fn decode_string(raw: &str) -> Result<String, ()> {
    let mut rest = &raw[1..raw.len() - 1];
    let Some(mut slash) = rest.find('\\') else {
        return Ok(rest.to_owned());
    };
    let mut decoded = String::with_capacity(rest.len());
    loop {
        decoded.push_str(&rest[..slash]);
        let escape = rest.as_bytes()[slash + 1];
        rest = &rest[slash + 2..];
        decoded.push(match escape {
            b'"' | b'\\' | b'/' => char::from(escape),
            b'b' => '\u{8}',
            b'f' => '\u{c}',
            b'n' => '\n',
            b'r' => '\r',
            b't' => '\t',
            b'u' => {
                let first = take_hex4(&mut rest)?;
                if (0xd800..=0xdbff).contains(&first) {
                    rest = rest.strip_prefix("\\u").ok_or(())?;
                    let second = take_hex4(&mut rest)?;
                    if !(0xdc00..=0xdfff).contains(&second) {
                        return Err(());
                    }
                    char::decode_utf16([first, second])
                        .next()
                        .ok_or(())?
                        .map_err(|_| ())?
                } else {
                    char::from_u32(u32::from(first)).ok_or(())?
                }
            }
            _ => return Err(()),
        });
        match rest.find('\\') {
            Some(next) => slash = next,
            None => break,
        }
    }
    decoded.push_str(rest);
    Ok(decoded)
}

fn take_hex4(rest: &mut &str) -> Result<u16, ()> {
    let digits = rest.get(..4).ok_or(())?;
    let code = u16::from_str_radix(digits, 16).map_err(|_| ())?;
    *rest = &rest[4..];
    Ok(code)
}

#[cfg(test)]
mod tests {
    use super::{decode_number_tokens, NumberTokenSource, MAX_DEPTH, MAX_MEMBERS, MAX_TOKENS};
    use crate::snapshot::{RequestSnapshot, SELECTED_REQUEST_MAX_BYTES};
    use crate::Protocol;

    fn selected(body: &str) -> bool {
        RequestSnapshot::parse_selected(body.as_bytes(), Protocol::OpenAiChat, body.len()).is_ok()
    }

    #[test]
    fn selected_counts_skipped_container_depth() {
        let input = |depth| {
            format!(
                "{{\"model\":\"a\",\"ignored\":{}0{}}}",
                "[".repeat(depth),
                "]".repeat(depth)
            )
        };
        assert!(selected(&input(MAX_DEPTH - 1)));
        assert!(!selected(&input(MAX_DEPTH)));
    }

    #[test]
    fn selected_counts_all_members_in_skipped_content() {
        let mut input = String::from(r#"{"model":"a","ignored":["#);
        // The two root members count too; reuse a short key in distinct objects.
        input.push_str(&r#"{"a":0,"b":0},"#.repeat((MAX_MEMBERS - 2) / 2 - 1));
        input.push_str(r#"{"a":0,"b":0}]}"#);
        assert!(selected(&input));
        input.insert_str(input.len() - 2, r#",{"a":0}"#);
        assert!(!selected(&input));
    }

    #[test]
    fn selected_counts_all_tokens_in_skipped_content() {
        let mut input = String::from(r#"{"model":"a","ignored":["#);
        // Root and array delimiters, two keys, and the model string: 7 tokens.
        input.push_str(&"0,".repeat(MAX_TOKENS - 8));
        input.push_str("0]}");
        assert!(selected(&input));
        input.insert_str(input.len() - 2, ",0");
        assert!(!selected(&input));
    }

    #[test]
    fn selected_checks_syntax_and_duplicate_keys_in_skipped_content() {
        let input = |value| format!(r#"{{"model":"a","ignored":{value}}}"#);
        for raw in [
            r#"{"a":1,"\u0061":2}"#,
            "[0,]",
            "[01]",
            "[1.e0]",
            r#""\u000z""#,
        ] {
            assert!(!selected(&input(raw)));
        }
        assert!(selected(&input(
            r#"[{"a":[-0,0.01,1e-1000,"é"]},{"\u0061":0}]"#
        )));
    }

    #[test]
    fn selected_requires_an_effective_hard_cap() {
        let body = br#"{"model":"a"}"#;
        for limit in [0, body.len() - 1, SELECTED_REQUEST_MAX_BYTES + 1] {
            assert!(RequestSnapshot::parse_selected(body, Protocol::OpenAiChat, limit).is_err());
        }
        assert!(RequestSnapshot::parse_selected(body, Protocol::OpenAiChat, body.len()).is_ok());
    }

    #[test]
    fn selected_value_decoding_preserves_escaped_text() {
        for raw in [
            r#""é\/\"\\\b\f\t\r\n\u0000\uD83D\uDE80""#,
            r#""\ud83d""#,
            r#""\ude80""#,
        ] {
            assert_eq!(
                decode_number_tokens(raw, NumberTokenSource::SelectedBody, |_| unreachable!()).ok(),
                serde_json::from_str::<serde_json::Value>(raw).ok(),
            );
        }
    }
}
