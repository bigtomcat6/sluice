// SPDX-License-Identifier: Apache-2.0
//! One JSON object read without copying its values. Unknown members stay
//! available as raw text.

use std::borrow::Cow;
use std::fmt;

use serde::de::{Deserializer, MapAccess, Visitor};
use serde::Deserialize;
use serde_json::value::RawValue;

use crate::{MediaError, Micros, Problem};

/// A setting whose absence and automatic choice are not a value.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Hash)]
pub enum Setting<T> {
    /// Not sent, or sent as null: the model's own default applies.
    #[default]
    Unset,
    /// Explicitly left to the model. The caller does not know the result yet.
    Auto,
    Value(T),
}

impl<T> Setting<T> {
    pub fn value(&self) -> Option<&T> {
        match self {
            Setting::Value(value) => Some(value),
            _ => None,
        }
    }
}

/// The members of one JSON object, in order, with raw values.
#[derive(Debug, Clone)]
pub struct Fields<'a> {
    members: Vec<(Cow<'a, str>, &'a RawValue)>,
}

impl<'a> Fields<'a> {
    pub fn parse(body: &'a [u8]) -> Result<Self, MediaError> {
        serde_json::from_slice(body).map_err(|_| MediaError::body(Problem::InvalidJson))
    }

    /// Every member in its original order, known or not.
    pub fn iter(&self) -> impl Iterator<Item = (&str, &'a RawValue)> + '_ {
        self.members.iter().map(|(name, raw)| (name.as_ref(), *raw))
    }

    /// The raw value of `name`. Null reads as absent. A repeated name is an
    /// error, because readers disagree on which copy wins.
    pub fn raw(&self, name: &'static str) -> Result<Option<&'a RawValue>, MediaError> {
        let mut found = self.members.iter().filter(|(key, _)| key == name);
        let first = found.next();
        if found.next().is_some() {
            return Err(MediaError::field(Problem::Repeated, name));
        }
        Ok(first.map(|(_, raw)| *raw).filter(|raw| raw.get() != "null"))
    }

    fn read<T: Deserialize<'a>>(&self, name: &'static str) -> Result<Option<T>, MediaError> {
        self.raw(name)?
            .map(|raw| {
                serde_json::from_str(raw.get())
                    .map_err(|_| MediaError::field(Problem::WrongType, name))
            })
            .transpose()
    }

    pub fn text(&self, name: &'static str) -> Result<Option<Cow<'a, str>>, MediaError> {
        Ok(self.read::<Text<'a>>(name)?.map(|text| text.0))
    }

    /// A required, non-empty string.
    pub fn required_text(&self, name: &'static str) -> Result<Cow<'a, str>, MediaError> {
        self.text(name)?
            .filter(|text| !text.is_empty())
            .ok_or(MediaError::field(Problem::Missing, name))
    }

    /// A string where `"auto"` means the model chooses.
    pub fn auto_text(&self, name: &'static str) -> Result<Setting<Cow<'a, str>>, MediaError> {
        Ok(match self.text(name)? {
            None => Setting::Unset,
            Some(text) if text == "auto" => Setting::Auto,
            Some(text) if text.is_empty() => {
                return Err(MediaError::field(Problem::InvalidValue, name))
            }
            Some(text) => Setting::Value(text),
        })
    }

    pub fn boolean(&self, name: &'static str) -> Result<Option<bool>, MediaError> {
        self.read(name)
    }

    /// A non-negative number, exact to six decimals.
    pub fn decimal(&self, name: &'static str) -> Result<Option<Micros>, MediaError> {
        self.raw(name)?
            .map(|raw| {
                let text = raw.get();
                if !text.starts_with(|c: char| c == '-' || c.is_ascii_digit()) {
                    return Err(MediaError::field(Problem::WrongType, name));
                }
                Micros::parse(text).ok_or(MediaError::field(Problem::InvalidValue, name))
            })
            .transpose()
    }

    /// A non-negative integer. `5.0` is accepted, `5.5` is not.
    pub fn count(&self, name: &'static str) -> Result<Option<u64>, MediaError> {
        self.decimal(name)?
            .map(|value| {
                value
                    .whole()
                    .ok_or(MediaError::field(Problem::InvalidValue, name))
            })
            .transpose()
    }

    /// A nested object.
    pub fn object(&self, name: &'static str) -> Result<Option<Fields<'a>>, MediaError> {
        self.read(name)
    }

    /// The raw items of an array.
    pub fn array(&self, name: &'static str) -> Result<Option<Vec<&'a RawValue>>, MediaError> {
        self.read(name)
    }
}

struct Text<'a>(Cow<'a, str>);

impl<'de> Deserialize<'de> for Text<'de> {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        struct TextVisitor;
        impl<'de> Visitor<'de> for TextVisitor {
            type Value = Text<'de>;
            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a string")
            }
            fn visit_borrowed_str<E>(self, value: &'de str) -> Result<Self::Value, E> {
                Ok(Text(Cow::Borrowed(value)))
            }
            fn visit_str<E>(self, value: &str) -> Result<Self::Value, E> {
                Ok(Text(Cow::Owned(value.to_owned())))
            }
        }
        deserializer.deserialize_str(TextVisitor)
    }
}

impl<'de> Deserialize<'de> for Fields<'de> {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        struct FieldsVisitor;
        impl<'de> Visitor<'de> for FieldsVisitor {
            type Value = Fields<'de>;
            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON object")
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut members = Vec::new();
                while let Some(name) = map.next_key::<Text<'de>>()? {
                    members.push((name.0, map.next_value::<&'de RawValue>()?));
                }
                Ok(Fields { members })
            }
        }
        deserializer.deserialize_map(FieldsVisitor)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn unknown_members_survive_and_values_are_not_copied() {
        let body = br#"{"model":"m","future":{"a":[1, 2]},"n":2}"#;
        let fields = Fields::parse(body).unwrap();
        let raw: Vec<_> = fields.iter().map(|(name, raw)| (name, raw.get())).collect();
        assert_eq!(
            raw,
            [
                ("model", r#""m""#),
                ("future", r#"{"a":[1, 2]}"#),
                ("n", "2")
            ]
        );
        let range = body.as_ptr_range();
        assert!(range.contains(&fields.raw("future").unwrap().unwrap().get().as_ptr()));
    }

    #[test]
    fn null_is_absent_and_a_repeated_known_name_is_an_error() {
        let fields = Fields::parse(br#"{"n":null,"q":"a","q":"b","n2":1}"#).unwrap();
        assert_eq!(fields.count("n"), Ok(None));
        assert_eq!(
            fields.text("q"),
            Err(MediaError::field(Problem::Repeated, "q"))
        );
        assert_eq!(fields.count("n2"), Ok(Some(1)));
    }

    #[test]
    fn a_name_written_with_escapes_is_the_same_name() {
        let fields = Fields::parse(br#"{"n":1,"\u006e":10}"#).unwrap();
        assert_eq!(
            fields.count("n"),
            Err(MediaError::field(Problem::Repeated, "n"))
        );
    }

    #[test]
    fn settings_keep_absent_auto_and_value_apart() {
        let fields = Fields::parse(br#"{"a":"auto","b":"high","c":"","d":3}"#).unwrap();
        assert_eq!(fields.auto_text("a"), Ok(Setting::Auto));
        assert_eq!(fields.auto_text("b"), Ok(Setting::Value("high".into())));
        assert_eq!(fields.auto_text("none"), Ok(Setting::Unset));
        assert_eq!(
            fields.auto_text("c"),
            Err(MediaError::field(Problem::InvalidValue, "c"))
        );
        assert_eq!(
            fields.auto_text("d"),
            Err(MediaError::field(Problem::WrongType, "d"))
        );
    }

    #[test]
    fn numbers_reject_strings_fractions_and_negatives_by_name() {
        let fields = Fields::parse(br#"{"s":"1","f":1.5,"neg":-1,"ok":4.0}"#).unwrap();
        assert_eq!(
            fields.count("s"),
            Err(MediaError::field(Problem::WrongType, "s"))
        );
        assert_eq!(
            fields.count("f"),
            Err(MediaError::field(Problem::InvalidValue, "f"))
        );
        assert_eq!(
            fields.count("neg"),
            Err(MediaError::field(Problem::InvalidValue, "neg"))
        );
        assert_eq!(fields.count("ok"), Ok(Some(4)));
    }

    #[test]
    fn only_a_complete_object_is_a_body() {
        for body in [&b""[..], b"[]", b"1", b"{", b"{} x", b"\xff"] {
            assert_eq!(
                Fields::parse(body).unwrap_err(),
                MediaError::body(Problem::InvalidJson)
            );
        }
    }
}
