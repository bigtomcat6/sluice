// SPDX-License-Identifier: Apache-2.0
//! `multipart/form-data` read in place. Parts are slices of the original body:
//! an uploaded file is never copied, only located.

use crate::{MediaError, Problem};

const MAX_PARTS: usize = 256;
const MAX_HEADER_BYTES: usize = 16 * 1024;
const MAX_BOUNDARY_BYTES: usize = 70;
const INVALID: MediaError = MediaError::body(Problem::InvalidMultipart);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Part<'a> {
    pub name: &'a str,
    pub filename: Option<&'a str>,
    pub content_type: Option<&'a str>,
    pub data: &'a [u8],
}

#[derive(Debug, Clone)]
pub struct Form<'a> {
    parts: Vec<Part<'a>>,
}

impl<'a> Form<'a> {
    /// Locate the parts of `body`. `content_type` is the request header that
    /// carries the boundary.
    pub fn parse(content_type: &str, body: &'a [u8]) -> Result<Self, MediaError> {
        let boundary = boundary(content_type).ok_or(INVALID)?;
        let open = format!("--{boundary}");
        let delimiter = format!("\r\n{open}");
        // A preamble is allowed before the first delimiter.
        let mut rest = if body.starts_with(open.as_bytes()) {
            &body[open.len()..]
        } else {
            let at = find(body, delimiter.as_bytes()).ok_or(INVALID)?;
            &body[at + delimiter.len()..]
        };
        let mut parts = Vec::new();
        loop {
            if rest.starts_with(b"--") {
                return Ok(Self { parts });
            }
            // Transport padding is allowed between the delimiter and its line end.
            let padding = rest
                .iter()
                .take_while(|byte| matches!(byte, b' ' | b'\t'))
                .count();
            rest = rest[padding..].strip_prefix(b"\r\n").ok_or(INVALID)?;
            if parts.len() == MAX_PARTS {
                return Err(INVALID);
            }
            let end = find(rest, delimiter.as_bytes()).ok_or(INVALID)?;
            parts.push(part(&rest[..end])?);
            rest = &rest[end + delimiter.len()..];
        }
    }

    pub fn parts(&self) -> &[Part<'a>] {
        &self.parts
    }

    /// Every part called `name`, in order.
    pub fn all<'f>(&'f self, name: &'f str) -> impl Iterator<Item = &'f Part<'a>> + 'f {
        self.parts.iter().filter(move |part| part.name == name)
    }

    /// The only part called `name`.
    pub fn one(&self, name: &'static str) -> Result<Option<&Part<'a>>, MediaError> {
        let mut found = self.all(name);
        let first = found.next();
        if found.next().is_some() {
            return Err(MediaError::field(Problem::Repeated, name));
        }
        Ok(first)
    }

    /// The text of the only part called `name`.
    pub fn text(&self, name: &'static str) -> Result<Option<&'a str>, MediaError> {
        self.one(name)?
            .map(|part| {
                std::str::from_utf8(part.data)
                    .map_err(|_| MediaError::field(Problem::WrongType, name))
            })
            .transpose()
    }

    /// A required, non-empty text part.
    pub fn required_text(&self, name: &'static str) -> Result<&'a str, MediaError> {
        self.text(name)?
            .filter(|text| !text.is_empty())
            .ok_or(MediaError::field(Problem::Missing, name))
    }
}

fn find(haystack: &[u8], needle: &[u8]) -> Option<usize> {
    let first = *needle.first()?;
    let mut from = 0;
    loop {
        let at = from + haystack[from..].iter().position(|byte| *byte == first)?;
        if haystack[at..].starts_with(needle) {
            return Some(at);
        }
        from = at + 1;
    }
}

fn boundary(content_type: &str) -> Option<&str> {
    let (kind, parameters) = content_type.split_once(';')?;
    if !kind.trim().eq_ignore_ascii_case("multipart/form-data") {
        return None;
    }
    let value = parameter(parameters, "boundary").ok()??;
    (!value.is_empty() && value.len() <= MAX_BOUNDARY_BYTES && value.is_ascii()).then_some(value)
}

/// The value of one `; name=value` parameter. A repeated parameter is an error.
/// A quoted value is returned without its quotes and with escapes untouched.
fn parameter<'a>(mut rest: &'a str, wanted: &str) -> Result<Option<&'a str>, MediaError> {
    let mut found = None;
    loop {
        rest = rest.trim_start_matches([' ', '\t', ';']);
        if rest.is_empty() {
            return Ok(found);
        }
        let equals = rest.find('=').ok_or(INVALID)?;
        let name = rest[..equals].trim();
        let after = rest[equals + 1..].trim_start();
        let value;
        if let Some(quoted) = after.strip_prefix('"') {
            let mut escaped = false;
            let end = quoted
                .bytes()
                .position(|byte| {
                    let close = byte == b'"' && !escaped;
                    escaped = byte == b'\\' && !escaped;
                    close
                })
                .ok_or(INVALID)?;
            value = &quoted[..end];
            rest = &quoted[end + 1..];
        } else {
            let end = after.find(';').unwrap_or(after.len());
            value = after[..end].trim_end();
            rest = &after[end..];
        }
        if name.eq_ignore_ascii_case(wanted) && found.replace(value).is_some() {
            return Err(INVALID);
        }
    }
}

fn part(raw: &[u8]) -> Result<Part<'_>, MediaError> {
    let window = &raw[..raw.len().min(MAX_HEADER_BYTES)];
    let end = find(window, b"\r\n\r\n").ok_or(INVALID)?;
    let headers = std::str::from_utf8(&raw[..end]).map_err(|_| INVALID)?;
    let mut disposition = None;
    let mut content_type = None;
    for line in headers.split("\r\n") {
        let (name, value) = line.split_once(':').ok_or(INVALID)?;
        let slot = if name.eq_ignore_ascii_case("content-disposition") {
            &mut disposition
        } else if name.eq_ignore_ascii_case("content-type") {
            &mut content_type
        } else {
            continue;
        };
        if slot.replace(value.trim()).is_some() {
            return Err(INVALID);
        }
    }
    let (kind, parameters) = disposition
        .and_then(|value| value.split_once(';'))
        .ok_or(INVALID)?;
    if !kind.trim().eq_ignore_ascii_case("form-data") {
        return Err(INVALID);
    }
    Ok(Part {
        name: parameter(parameters, "name")?.ok_or(INVALID)?,
        filename: parameter(parameters, "filename")?,
        content_type,
        data: &raw[end + 4..],
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    const TYPE: &str = "multipart/form-data; boundary=cut";

    fn names(body: &[u8]) -> Result<Vec<String>, MediaError> {
        Form::parse(TYPE, body).map(|form| {
            form.parts()
                .iter()
                .map(|part| format!("{}={}", part.name, part.data.escape_ascii()))
                .collect()
        })
    }

    #[test]
    fn parts_are_slices_of_the_body() {
        let body = b"--cut\r\nContent-Disposition: form-data; name=\"f\"; filename=\"a;b.png\"\r\ncontent-type: image/png\r\n\r\nPNG\r\n--cu\r\n--cu t\r\n--cut--\r\n";
        let form = Form::parse(TYPE, body).unwrap();
        let part = form.one("f").unwrap().unwrap();
        assert_eq!(part.filename, Some("a;b.png"));
        assert_eq!(part.content_type, Some("image/png"));
        assert_eq!(part.data, b"PNG\r\n--cu\r\n--cu t");
        assert!(body.as_ptr_range().contains(&part.data.as_ptr()));
    }

    #[test]
    fn harmless_variations_are_accepted() {
        for body in [
            // Text before the first delimiter, and padding after a delimiter.
            &b"preamble\r\n--cut \t\r\nContent-Disposition: form-data; name=a\r\n\r\n1\r\n--cut--trailer"[..],
            b"--cut\r\nX-Other: 1\r\nCONTENT-DISPOSITION:form-data ; NAME = \"a\"\r\n\r\n1\r\n--cut--",
        ] {
            assert_eq!(names(body), Ok(vec!["a=1".to_owned()]));
        }
        assert_eq!(names(b"--cut--"), Ok(vec![]));
        let empty = b"--cut\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n\r\n--cut--";
        assert_eq!(names(empty), Ok(vec!["a=".to_owned()]));
    }

    #[test]
    fn boundaries_are_read_in_every_documented_form() {
        for (content_type, want) in [
            ("multipart/form-data; boundary=cut", Some("cut")),
            (
                "Multipart/Form-Data;charset=utf-8; Boundary=\"c t\"",
                Some("c t"),
            ),
            ("multipart/form-data", None),
            ("multipart/form-data; boundary=", None),
            ("multipart/form-data; boundary=a; boundary=b", None),
            ("application/json; boundary=cut", None),
        ] {
            assert_eq!(boundary(content_type), want, "{content_type}");
        }
        let long = format!("multipart/form-data; boundary={}", "x".repeat(71));
        assert_eq!(boundary(&long), None);
    }

    #[test]
    fn a_form_that_could_be_read_two_ways_is_refused() {
        for body in [
            // No name, two names, two dispositions, no headers, no end.
            &b"--cut\r\nContent-Disposition: form-data\r\n\r\n1\r\n--cut--"[..],
            b"--cut\r\nContent-Disposition: form-data; name=a; name=b\r\n\r\n1\r\n--cut--",
            b"--cut\r\nContent-Disposition: form-data; name=a\r\nContent-Disposition: form-data; name=b\r\n\r\n1\r\n--cut--",
            b"--cut\r\n\r\n1\r\n--cut--",
            b"--cut\r\nContent-Disposition: form-data; name=a\r\n\r\n1",
            b"",
        ] {
            assert_eq!(names(body), Err(INVALID), "{}", body.escape_ascii());
        }
        let body = b"--cut\r\nContent-Disposition: form-data; name=a\r\n\r\n1\r\n--cut\r\nContent-Disposition: form-data; name=a\r\n\r\n9\r\n--cut--";
        let form = Form::parse(TYPE, body).unwrap();
        assert_eq!(
            form.text("a"),
            Err(MediaError::field(Problem::Repeated, "a"))
        );
    }

    #[test]
    fn near_misses_of_the_boundary_stay_in_the_file() {
        let file = b"\r\n--cu".repeat(1_000_000);
        let mut body = b"--cut\r\nContent-Disposition: form-data; name=f\r\n\r\n".to_vec();
        body.extend_from_slice(&file);
        body.extend_from_slice(b"\r\n--cut--");
        let form = Form::parse(TYPE, &body).unwrap();
        assert!(form.parts()[0].data == file);
    }
}
