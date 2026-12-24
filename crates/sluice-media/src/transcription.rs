// SPDX-License-Identifier: Apache-2.0
//! OpenAI speech to text.

use crate::{Fields, Form, MediaError, Micros, Problem};

/// The audio of a request. The data itself stays in the request body.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct UploadedFile<'a> {
    pub filename: Option<&'a str>,
    pub content_type: Option<&'a str>,
    pub bytes: usize,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ResponseFormat<'a> {
    /// Not sent: the service answers with JSON.
    Unset,
    Json,
    VerboseJson,
    Text,
    Srt,
    Vtt,
    DiarizedJson,
    Other(&'a str),
}

impl<'a> ResponseFormat<'a> {
    fn named(name: &'a str) -> Self {
        match name {
            "json" => Self::Json,
            "verbose_json" => Self::VerboseJson,
            "text" => Self::Text,
            "srt" => Self::Srt,
            "vtt" => Self::Vtt,
            "diarized_json" => Self::DiarizedJson,
            other => Self::Other(other),
        }
    }

    /// True when the reply is plain text, which can never carry usage.
    pub fn hides_usage(&self) -> bool {
        matches!(self, Self::Text | Self::Srt | Self::Vtt)
    }
}

/// What one `POST /audio/transcriptions` form asks for.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TranscriptionRequest<'a> {
    pub model: &'a str,
    pub file: UploadedFile<'a>,
    pub response_format: ResponseFormat<'a>,
    pub stream: bool,
}

impl<'a> TranscriptionRequest<'a> {
    pub fn parse(form: &Form<'a>) -> Result<Self, MediaError> {
        let model = form.required_text("model")?;
        let file = form
            .one("file")?
            .filter(|part| !part.data.is_empty())
            .ok_or(MediaError::field(Problem::Missing, "file"))?;
        let response_format = form
            .text("response_format")?
            .map_or(ResponseFormat::Unset, ResponseFormat::named);
        let stream = match form.text("stream")? {
            None | Some("false") => false,
            Some("true") => true,
            Some(_) => return Err(MediaError::field(Problem::InvalidValue, "stream")),
        };
        Ok(Self {
            model,
            file: UploadedFile {
                filename: file.filename,
                content_type: file.content_type,
                bytes: file.data.len(),
            },
            response_format,
            stream,
        })
    }
}

/// The `usage` object of a reply. A service reports one of the two kinds.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TranscriptionUsage {
    Duration {
        seconds: Micros,
    },
    Tokens {
        input: Option<u64>,
        output: Option<u64>,
        total: Option<u64>,
        input_text: Option<u64>,
        input_audio: Option<u64>,
    },
}

impl TranscriptionUsage {
    fn read(usage: &Fields<'_>) -> Result<Self, MediaError> {
        match usage.required_text("type")?.as_ref() {
            "duration" => Ok(Self::Duration {
                seconds: usage
                    .decimal("seconds")?
                    .ok_or(MediaError::field(Problem::Missing, "seconds"))?,
            }),
            "tokens" => {
                let input = usage.count("input_tokens")?;
                let output = usage.count("output_tokens")?;
                let total = usage.count("total_tokens")?;
                if input.or(output).or(total).is_none() {
                    return Err(MediaError::field(Problem::InvalidValue, "usage"));
                }
                let details = usage.object("input_token_details")?;
                let detail = |name| details.as_ref().map_or(Ok(None), |d| d.count(name));
                Ok(Self::Tokens {
                    input,
                    output,
                    total,
                    input_text: detail("text_tokens")?,
                    input_audio: detail("audio_tokens")?,
                })
            }
            _ => Err(MediaError::field(Problem::InvalidValue, "type")),
        }
    }
}

/// What a JSON reply, or the `transcript.text.done` event, says was used.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct TranscriptionReply {
    pub usage: Option<TranscriptionUsage>,
    /// The audio length that verbose and diarized replies state outside `usage`.
    pub duration: Option<Micros>,
}

impl TranscriptionReply {
    pub fn parse(body: &[u8]) -> Result<Self, MediaError> {
        let fields = Fields::parse(body)?;
        let usage = fields
            .object("usage")?
            .map(|usage| TranscriptionUsage::read(&usage))
            .transpose()?;
        Ok(Self {
            usage,
            duration: duration(&fields)?,
        })
    }
}

/// `duration` is documented as a number. Older verbose replies sent the same
/// number inside a string, so both are read.
fn duration(fields: &Fields<'_>) -> Result<Option<Micros>, MediaError> {
    match fields.raw("duration")? {
        Some(raw) if raw.get().starts_with('"') => fields
            .text("duration")?
            .and_then(|text| Micros::parse(&text))
            .map(Some)
            .ok_or(MediaError::field(Problem::InvalidValue, "duration")),
        _ => fields.decimal("duration"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const CONTENT_TYPE: &str = "multipart/form-data; boundary=XbOuNdArY123";

    /// A form whose `file` part gets a file name and a type.
    fn form_body(parts: &[(&str, &[u8])]) -> Vec<u8> {
        let mut body = Vec::new();
        for (name, data) in parts {
            body.extend_from_slice(b"--XbOuNdArY123\r\nContent-Disposition: form-data; name=\"");
            body.extend_from_slice(name.as_bytes());
            body.push(b'"');
            if *name == "file" {
                body.extend_from_slice(b"; filename=\"a.wav\"\r\nContent-Type: audio/wav");
            }
            body.extend_from_slice(b"\r\n\r\n");
            body.extend_from_slice(data);
            body.extend_from_slice(b"\r\n");
        }
        body.extend_from_slice(b"--XbOuNdArY123--\r\n");
        body
    }

    const MODEL: (&str, &[u8]) = ("model", b"speech-model");
    const FILE: (&str, &[u8]) = ("file", b"RIFF");

    fn read<T>(
        parts: &[(&str, &[u8])],
        check: impl FnOnce(Result<TranscriptionRequest<'_>, MediaError>) -> T,
    ) -> T {
        let body = form_body(parts);
        let form = Form::parse(CONTENT_TYPE, &body).unwrap();
        check(TranscriptionRequest::parse(&form))
    }

    #[test]
    fn audio_that_looks_like_a_boundary_is_counted_whole() {
        let audio: &[u8] = b"RIFF\r\n--XbOuNdArY12\r\n--\r\n\r\n\x00\xff--XbOuNdArY123--\r\n-";
        let mut body = b"preamble\r\n--XbOuNdArY123\r\n\
            Content-Disposition: form-data; name=\"stream\"\r\n\r\ntrue\r\n\
            --XbOuNdArY123\r\n\
            Content-Type: audio/wav\r\n\
            Content-Disposition: form-data; filename=\"talk.wav\"; name=\"file\"\r\n\r\n"
            .to_vec();
        body.extend_from_slice(audio);
        body.extend_from_slice(
            b"\r\n--XbOuNdArY123\r\n\
            Content-Disposition: form-data; name=\"include[]\"\r\n\r\nlogprobs\r\n\
            --XbOuNdArY123\r\n\
            Content-Disposition: form-data; name=\"include[]\"\r\n\r\nfuture\r\n\
            --XbOuNdArY123\r\n\
            Content-Disposition: form-data; name=\"future\"\r\n\r\n{}\r\n\
            --XbOuNdArY123\r\n\
            Content-Disposition: form-data; name=\"response_format\"\r\n\r\njson\r\n\
            --XbOuNdArY123\r\n\
            Content-Disposition: form-data; name=\"model\"\r\n\r\nspeech-model\r\n\
            --XbOuNdArY123--\r\nepilogue",
        );
        let form = Form::parse(CONTENT_TYPE, &body).unwrap();
        assert_eq!(
            TranscriptionRequest::parse(&form),
            Ok(TranscriptionRequest {
                model: "speech-model",
                file: UploadedFile {
                    filename: Some("talk.wav"),
                    content_type: Some("audio/wav"),
                    bytes: audio.len(),
                },
                response_format: ResponseFormat::Json,
                stream: true,
            })
        );
    }

    #[test]
    fn a_file_without_name_or_type_is_still_a_file() {
        let body = b"--XbOuNdArY123\r\n\
            Content-Disposition: form-data; name=\"file\"\r\n\r\nx\r\n\
            --XbOuNdArY123\r\n\
            Content-Disposition: form-data; name=\"model\"\r\n\r\nspeech-model\r\n\
            --XbOuNdArY123--";
        let form = Form::parse(CONTENT_TYPE, body).unwrap();
        let read = TranscriptionRequest::parse(&form).unwrap();
        assert_eq!(
            read.file,
            UploadedFile {
                filename: None,
                content_type: None,
                bytes: 1
            }
        );
        assert_eq!(read.response_format, ResponseFormat::Unset);
        assert!(!read.stream);
    }

    #[test]
    fn a_bad_form_names_the_field() {
        use Problem::{InvalidValue, Missing, Repeated, WrongType};
        type Case<'a> = (&'a [(&'a str, &'a [u8])], Problem, &'static str);
        let cases: &[Case<'_>] = &[
            (&[MODEL], Missing, "file"),
            (&[MODEL, ("file", b"")], Missing, "file"),
            (&[MODEL, FILE, FILE], Repeated, "file"),
            (&[FILE], Missing, "model"),
            (&[FILE, ("model", b"")], Missing, "model"),
            (&[FILE, ("model", b"\xff")], WrongType, "model"),
            (&[FILE, MODEL, MODEL], Repeated, "model"),
            (&[FILE, MODEL, ("stream", b"True")], InvalidValue, "stream"),
            (&[FILE, MODEL, ("stream", b"1")], InvalidValue, "stream"),
            (&[FILE, MODEL, ("stream", b"")], InvalidValue, "stream"),
            (
                &[FILE, MODEL, ("stream", b"true"), ("stream", b"false")],
                Repeated,
                "stream",
            ),
            (
                &[
                    FILE,
                    MODEL,
                    ("response_format", b"json"),
                    ("response_format", b"text"),
                ],
                Repeated,
                "response_format",
            ),
        ];
        for (parts, problem, field) in cases {
            read(parts, |result| {
                assert_eq!(result, Err(MediaError::field(*problem, field)), "{parts:?}");
            });
        }
    }

    #[test]
    fn stream_is_read_from_text() {
        for (text, stream) in [(&b"true"[..], true), (b"false", false)] {
            read(&[FILE, MODEL, ("stream", text)], |result| {
                assert_eq!(result.unwrap().stream, stream);
            });
        }
    }

    #[test]
    fn only_plain_text_formats_hide_usage() {
        use ResponseFormat::*;
        for (name, format, hides) in [
            ("json", Json, false),
            ("verbose_json", VerboseJson, false),
            ("diarized_json", DiarizedJson, false),
            ("text", Text, true),
            ("srt", Srt, true),
            ("vtt", Vtt, true),
            ("new-format", Other("new-format"), false),
        ] {
            let parts = [FILE, MODEL, ("response_format", name.as_bytes())];
            read(&parts, |result| {
                let read = result.unwrap().response_format;
                assert_eq!(read, format);
                assert_eq!(read.hides_usage(), hides, "{name}");
            });
        }
        assert!(!Unset.hides_usage());
    }

    fn reply(body: &str) -> Result<TranscriptionReply, MediaError> {
        TranscriptionReply::parse(body.as_bytes())
    }

    fn seconds(micros: u64) -> Option<TranscriptionUsage> {
        Some(TranscriptionUsage::Duration {
            seconds: Micros::from_micros(micros),
        })
    }

    const TOKENS: &str = r#"{"type":"transcript.text.done","text":"hi","new":[1],"usage":{"type":"tokens","input_tokens":14,"input_token_details":{"text_tokens":4,"audio_tokens":10,"new":1},"output_tokens":45,"total_tokens":59,"new":{}}}"#;
    const VERBOSE: &str = r#"{"language":"english","duration":8.470000267028809,"text":"hi","words":[],"usage":{"type":"duration","seconds":9}}"#;

    #[test]
    fn duration_usage_stays_exact() {
        for (number, micros) in [("9", 9_000_000), ("12.3456", 12_345_600), ("0", 0)] {
            let body = format!(r#"{{"usage":{{"seconds":{number},"type":"duration","new":1}}}}"#);
            assert_eq!(
                reply(&body),
                Ok(TranscriptionReply {
                    usage: seconds(micros),
                    duration: None
                })
            );
        }
    }

    #[test]
    fn verbose_duration_is_apart_from_usage() {
        assert_eq!(
            reply(VERBOSE),
            Ok(TranscriptionReply {
                usage: seconds(9_000_000),
                duration: Some(Micros::from_micros(8_470_001)),
            })
        );
        // The older string form, and a diarized reply without usage.
        for body in [r#"{"duration":"7.5"}"#, r#"{"duration":7.5,"segments":[]}"#] {
            assert_eq!(
                reply(body),
                Ok(TranscriptionReply {
                    usage: None,
                    duration: Some(Micros::from_micros(7_500_000)),
                }),
                "{body}"
            );
        }
    }

    #[test]
    fn token_usage_is_reported_as_sent() {
        assert_eq!(
            reply(TOKENS).unwrap().usage,
            Some(TranscriptionUsage::Tokens {
                input: Some(14),
                output: Some(45),
                total: Some(59),
                input_text: Some(4),
                input_audio: Some(10),
            })
        );
        // Nothing is added up or filled with zero.
        assert_eq!(
            reply(r#"{"usage":{"type":"tokens","output_tokens":0,"input_token_details":null}}"#)
                .unwrap()
                .usage,
            Some(TranscriptionUsage::Tokens {
                input: None,
                output: Some(0),
                total: None,
                input_text: None,
                input_audio: None,
            })
        );
    }

    #[test]
    fn no_usage_is_not_zero() {
        for body in [
            r#"{"text":"hi"}"#,
            r#"{"text":"hi","usage":null,"duration":null}"#,
            r#"{"type":"transcript.text.done","text":"hi"}"#,
            "{}",
        ] {
            assert_eq!(
                reply(body),
                Ok(TranscriptionReply {
                    usage: None,
                    duration: None
                }),
                "{body}"
            );
        }
    }

    #[test]
    fn unreadable_usage_is_an_error() {
        use Problem::{InvalidValue, Missing, Repeated, WrongType};
        for (usage, problem, field) in [
            (r#"{"type":"characters","count":5}"#, InvalidValue, "type"),
            (r#"{"seconds":5}"#, Missing, "type"),
            ("{}", Missing, "type"),
            (r#"{"type":5}"#, WrongType, "type"),
            (r#"{"type":"duration"}"#, Missing, "seconds"),
            (r#"{"type":"duration","seconds":null}"#, Missing, "seconds"),
            (r#"{"type":"duration","seconds":"5"}"#, WrongType, "seconds"),
            (
                r#"{"type":"duration","seconds":-5}"#,
                InvalidValue,
                "seconds",
            ),
            (
                r#"{"type":"duration","seconds":1,"seconds":2}"#,
                Repeated,
                "seconds",
            ),
            (r#"{"type":"tokens"}"#, InvalidValue, "usage"),
            (
                r#"{"type":"tokens","total_tokens":1.5}"#,
                InvalidValue,
                "total_tokens",
            ),
            (
                r#"{"type":"tokens","input_tokens":1,"input_token_details":[]}"#,
                WrongType,
                "input_token_details",
            ),
            (
                r#"{"type":"tokens","input_tokens":1,"input_token_details":{"audio_tokens":"1"}}"#,
                WrongType,
                "audio_tokens",
            ),
            ("5", WrongType, "usage"),
        ] {
            assert_eq!(
                reply(&format!(r#"{{"usage":{usage}}}"#)),
                Err(MediaError::field(problem, field)),
                "{usage}"
            );
        }
        for (value, problem) in [
            (r#""soon""#, InvalidValue),
            (r#""""#, InvalidValue),
            ("-1", InvalidValue),
            ("true", WrongType),
        ] {
            assert_eq!(
                reply(&format!(r#"{{"duration":{value}}}"#)),
                Err(MediaError::field(problem, "duration")),
                "{value}"
            );
        }
    }

    #[test]
    fn damaged_forms_never_panic_and_cut_ones_never_pass() {
        let body = form_body(&[
            MODEL,
            ("file", b"a\r\n--XbOuNdArY1"),
            ("stream", b"true"),
            ("response_format", b"srt"),
        ]);
        crate::damage::every(&body, |bytes, cut| {
            let read = Form::parse(CONTENT_TYPE, bytes).and_then(|form| {
                let request = TranscriptionRequest::parse(&form)?;
                assert!(request.file.bytes <= bytes.len());
                Ok(())
            });
            // Only the line end after the closing delimiter is optional.
            if cut > 2 {
                assert!(read.is_err(), "cut by {cut}");
            }
        });
        crate::damage::every(CONTENT_TYPE.as_bytes(), |bytes, _| {
            if let Ok(content_type) = std::str::from_utf8(bytes) {
                let _ = Form::parse(content_type, &body).map(|form| {
                    let _ = TranscriptionRequest::parse(&form);
                });
            }
        });
    }

    #[test]
    fn damaged_replies_never_panic_and_cut_ones_never_pass() {
        for body in [TOKENS, VERBOSE, r#"{"duration":"7.5e0"}"#] {
            crate::damage::every(body.as_bytes(), |bytes, cut| {
                let read = TranscriptionReply::parse(bytes);
                if cut > 0 {
                    assert!(read.is_err(), "cut by {cut}");
                }
            });
        }
    }
}
