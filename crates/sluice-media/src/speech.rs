// SPDX-License-Identifier: Apache-2.0
//! OpenAI text to speech.

use std::borrow::Cow;

use crate::{Fields, MediaError, Micros, Problem};

/// What one `POST /audio/speech` body asks for. `voice` changes no quantity, so
/// it is left in the body unread.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SpeechRequest<'a> {
    pub model: Cow<'a, str>,
    /// Unicode scalar values in `input`, not bytes: a Chinese character is one.
    pub characters: u64,
    pub instructions_characters: u64,
    pub response_format: Option<Cow<'a, str>>,
    /// Only an `sse` reply reports usage; a plain audio reply has nowhere to.
    pub stream_format: Option<Cow<'a, str>>,
    pub speed: Option<Micros>,
}

impl<'a> SpeechRequest<'a> {
    pub fn parse(body: &'a [u8]) -> Result<Self, MediaError> {
        let fields = Fields::parse(body)?;
        let model = fields.required_text("model")?;
        let input = fields.required_text("input")?;
        let instructions = fields.text("instructions")?;
        let speed = fields.decimal("speed")?;
        // No length of audio corresponds to speed zero. The documented range is
        // left to the service, which may widen it.
        if speed == Some(Micros::default()) {
            return Err(MediaError::field(Problem::InvalidValue, "speed"));
        }
        Ok(Self {
            model,
            characters: characters(&input),
            instructions_characters: instructions.as_deref().map_or(0, characters),
            response_format: fields.text("response_format")?,
            stream_format: fields.text("stream_format")?,
            speed,
        })
    }
}

fn characters(text: &str) -> u64 {
    text.chars().count() as u64
}

/// Token counters of a finished streamed synthesis.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SpeechUsage {
    pub input_tokens: Option<u64>,
    pub output_tokens: Option<u64>,
    pub total_tokens: Option<u64>,
}

impl SpeechUsage {
    /// Read the `speech.audio.done` event. `Ok(None)` means it reports no usage.
    pub fn done_event(body: &[u8]) -> Result<Option<Self>, MediaError> {
        let Some(usage) = Fields::parse(body)?.object("usage")? else {
            return Ok(None);
        };
        let usage = Self {
            input_tokens: usage.count("input_tokens")?,
            output_tokens: usage.count("output_tokens")?,
            total_tokens: usage.count("total_tokens")?,
        };
        // Usage without a single known counter was sent but cannot be read,
        // which the caller must not confuse with no usage.
        match usage {
            Self {
                input_tokens: None,
                output_tokens: None,
                total_tokens: None,
            } => Err(MediaError::field(Problem::InvalidValue, "usage")),
            _ => Ok(Some(usage)),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn request(members: &str) -> String {
        format!(r#"{{"model":"speech-model",{members}}}"#)
    }

    fn characters_of(input: &str) -> u64 {
        let body = request(&format!(r#""input":"{input}""#));
        SpeechRequest::parse(body.as_bytes()).unwrap().characters
    }

    fn error(body: &str) -> MediaError {
        SpeechRequest::parse(body.as_bytes()).unwrap_err()
    }

    #[test]
    fn characters_are_what_the_text_says_not_how_it_is_written() {
        for (input, characters) in [
            ("hello", 5),
            ("你好，世界", 5),
            (r"\u4f60\u597d", 2),
            ("a😀b", 3),
            (r"a\ud83d\ude00b", 3),
            (r"one\ntwo", 7),
            (r#"\"\\\/\t\r\b\f"#, 7),
            // A letter and its combining accent are two scalar values.
            (r"e\u0301", 2),
            (" ", 1),
        ] {
            assert_eq!(characters_of(input), characters, "{input}");
        }
    }

    #[test]
    fn half_a_surrogate_pair_is_not_counted_as_text() {
        let body = request(r#""input":"a\ud83d""#);
        assert_eq!(error(&body).field, Some("input"));
    }

    #[test]
    fn a_full_request_is_read_and_unknown_things_are_kept() {
        let body = br#"{"future":{"a":[1]},"speed":1.25,"stream_format":"new-stream",
            "response_format":"new-format","voice":"new-voice","instructions":"\u6162 slow",
            "input":"hi","model":"speech-model"}"#;
        assert_eq!(
            SpeechRequest::parse(body).unwrap(),
            SpeechRequest {
                model: "speech-model".into(),
                characters: 2,
                instructions_characters: 6,
                response_format: Some("new-format".into()),
                stream_format: Some("new-stream".into()),
                speed: Some(Micros::from_micros(1_250_000)),
            }
        );
    }

    #[test]
    fn optional_fields_may_be_absent_or_null() {
        for members in [
            r#""input":"hi""#,
            r#""input":"hi","instructions":null,"response_format":null,"stream_format":null,"speed":null,"voice":null"#,
            r#""input":"hi","instructions":"""#,
        ] {
            let body = request(members);
            let read = SpeechRequest::parse(body.as_bytes()).unwrap();
            assert_eq!(read.instructions_characters, 0);
            assert_eq!(read.response_format, None);
            assert_eq!(read.stream_format, None);
            assert_eq!(read.speed, None);
        }
    }

    #[test]
    fn any_shape_of_voice_is_accepted() {
        for voice in [r#","voice":"alloy""#, r#","voice":{"id":"voice_1234"}"#, ""] {
            let body = request(&format!(r#""input":"hi"{voice}"#));
            let read = SpeechRequest::parse(body.as_bytes()).unwrap();
            assert_eq!(read.characters, 2, "{voice}");
        }
    }

    #[test]
    fn a_bad_quantity_field_is_named() {
        use Problem::{InvalidValue, Missing, Repeated, WrongType};
        for (members, problem, field) in [
            (r#""voice":"v""#, Missing, "input"),
            (r#""input":null"#, Missing, "input"),
            (r#""input":"""#, Missing, "input"),
            (r#""input":5"#, WrongType, "input"),
            (r#""input":["a","b"]"#, WrongType, "input"),
            (r#""input":"a","input":"bb""#, Repeated, "input"),
            (r#""input":"a","instructions":1"#, WrongType, "instructions"),
            (
                r#""input":"a","instructions":"x","instructions":"y""#,
                Repeated,
                "instructions",
            ),
            (r#""input":"a","speed":"2""#, WrongType, "speed"),
            (r#""input":"a","speed":-1"#, InvalidValue, "speed"),
            (r#""input":"a","speed":0"#, InvalidValue, "speed"),
            (r#""input":"a","speed":1e99"#, InvalidValue, "speed"),
            (r#""input":"a","speed":1,"speed":4"#, Repeated, "speed"),
            (r#""input":"a","model":"other""#, Repeated, "model"),
            (
                r#""input":"a","stream_format":true"#,
                WrongType,
                "stream_format",
            ),
        ] {
            assert_eq!(
                error(&request(members)),
                MediaError::field(problem, field),
                "{members}"
            );
        }
        for (body, problem) in [
            (r#"{"input":"a"}"#, Missing),
            (r#"{"input":"a","model":""}"#, Missing),
            (r#"{"input":"a","model":7}"#, WrongType),
        ] {
            assert_eq!(error(body), MediaError::field(problem, "model"), "{body}");
        }
    }

    fn done(body: &str) -> Result<Option<SpeechUsage>, MediaError> {
        SpeechUsage::done_event(body.as_bytes())
    }

    const DONE: &str = r#"{"type":"speech.audio.done","new":1,"usage":{"input_tokens":14,"output_tokens":101,"total_tokens":115,"new":{}}}"#;

    #[test]
    fn done_event_usage_is_reported_as_sent() {
        assert_eq!(
            done(DONE),
            Ok(Some(SpeechUsage {
                input_tokens: Some(14),
                output_tokens: Some(101),
                total_tokens: Some(115),
            }))
        );
        // Nothing is added up or filled with zero.
        assert_eq!(
            done(r#"{"usage":{"input_tokens":3,"output_tokens":0}}"#),
            Ok(Some(SpeechUsage {
                input_tokens: Some(3),
                output_tokens: Some(0),
                total_tokens: None,
            }))
        );
    }

    #[test]
    fn no_usage_and_unreadable_usage_differ() {
        assert_eq!(done(r#"{"type":"speech.audio.done"}"#), Ok(None));
        assert_eq!(done(r#"{"usage":null}"#), Ok(None));
        use Problem::{InvalidValue, Repeated, WrongType};
        for (body, problem, field) in [
            (r#"{"usage":{}}"#, InvalidValue, "usage"),
            (r#"{"usage":{"seconds":3}}"#, InvalidValue, "usage"),
            (r#"{"usage":7}"#, WrongType, "usage"),
            (r#"{"usage":{},"usage":{}}"#, Repeated, "usage"),
            (
                r#"{"usage":{"input_tokens":"14"}}"#,
                WrongType,
                "input_tokens",
            ),
            (
                r#"{"usage":{"output_tokens":1.5}}"#,
                InvalidValue,
                "output_tokens",
            ),
        ] {
            assert_eq!(done(body), Err(MediaError::field(problem, field)), "{body}");
        }
    }

    #[test]
    fn damaged_bodies_never_panic_and_truncated_ones_never_pass() {
        let body = request(
            r#""input":"a\ud83d\ude00\n好","speed":1.5e0,"voice":{"id":"v"},"instructions":"x""#,
        );
        for body in [body.as_str(), DONE] {
            crate::damage::every(body.as_bytes(), |bytes, cut| {
                let request = SpeechRequest::parse(bytes);
                let usage = SpeechUsage::done_event(bytes);
                if cut > 0 {
                    assert!(request.is_err() && usage.is_err());
                } else if let Ok(request) = request {
                    assert!(request.characters <= bytes.len() as u64);
                }
            });
        }
    }
}
