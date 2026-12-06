// SPDX-License-Identifier: Apache-2.0
//! Shared media values and their wire-source validators.
//!
//! The request IR carries only the source forms a target can re-spell exactly:
//! inline bytes with an explicit media type, an ordinary absolute HTTPS URL, or
//! the protocol-native audio label. A data URL is a wire form only; it is
//! unwrapped here into bare base64 (or raw text for `text/plain`) without
//! re-encoding the payload. Validation reads only the header bytes of a large
//! payload, so inline media never becomes a second full decoded copy.

use crate::adapter::AdapterError;

pub(crate) const IMAGE_JPEG: &str = "image/jpeg";
pub(crate) const IMAGE_PNG: &str = "image/png";
pub(crate) const IMAGE_WEBP: &str = "image/webp";
pub(crate) const DOCUMENT_PDF: &str = "application/pdf";
pub(crate) const DOCUMENT_TEXT: &str = "text/plain";
pub(crate) const AUDIO_WAV: &str = "audio/wav";
pub(crate) const AUDIO_MP3: &str = "audio/mp3";
pub(crate) const AUDIO_MPEG: &str = "audio/mpeg";
pub(crate) const AUDIO_FORMAT_WAV: &str = "wav";
pub(crate) const AUDIO_FORMAT_MP3: &str = "mp3";

const PDF_SIGNATURE: &[u8] = b"%PDF-";
const PNG_SIGNATURE: &[u8] = &[0x89, b'P', b'N', b'G', 0x0d, 0x0a, 0x1a, 0x0a];

/// One user image in the shared representation. Exactly one source is named:
/// bare base64 `data` with `media_type`, or an ordinary HTTPS `url`.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct ImagePart {
    pub media_type: String,
    pub data: String,
    pub url: String,
    pub detail: String,
}

/// One user document. `data` is bare base64 except for `text/plain`, whose
/// source form is the text itself. `url` is an ordinary HTTPS reference.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct DocumentPart {
    pub media_type: String,
    pub data: String,
    pub url: String,
    pub filename: String,
    pub title: String,
    pub context: String,
    pub detail: String,
    pub citations_enabled: Option<bool>,
}

/// One user audio source. Exactly one native wire label is set: Chat's
/// `format` or another protocol's `media_type`.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct AudioPart {
    pub media_type: String,
    pub data: String,
    pub format: String,
}

impl ImagePart {
    pub fn validate(&self) -> Result<(), AdapterError> {
        if !self.detail.is_empty() && !valid_image_detail(&self.detail) {
            return Err(error("image detail is not supported"));
        }
        if !self.url.is_empty() {
            if !self.data.is_empty() || !self.media_type.is_empty() {
                return Err(error("image part names more than one source"));
            }
            return validate_media_reference(&self.url);
        }
        if self.data.is_empty() || self.media_type.is_empty() {
            return Err(error(
                "image part must name a URL or inline data with a media type",
            ));
        }
        validate_inline_image(&self.media_type, &self.data)
    }
}

impl DocumentPart {
    pub fn validate(&self) -> Result<(), AdapterError> {
        if !self.url.is_empty() {
            if !self.data.is_empty() || !self.media_type.is_empty() {
                return Err(error("document names more than one source"));
            }
            validate_media_reference(&self.url)?;
        } else {
            if self.data.is_empty() || self.media_type.is_empty() {
                return Err(error(
                    "document must name a URL or inline data with a media type",
                ));
            }
            validate_document_media_type(&self.media_type)?;
            validate_inline_document(&self.media_type, &self.data)?;
        }
        validate_filename(&self.filename)?;
        for (field, value) in [("title", &self.title), ("context", &self.context)] {
            if value.contains('\0') {
                return Err(error(format!("document {field} contains a null character")));
            }
        }
        if !self.detail.is_empty() {
            if !valid_image_detail(&self.detail) {
                return Err(error("document detail is not supported"));
            }
            if self.url.is_empty() && self.media_type != DOCUMENT_PDF {
                return Err(error("document detail applies only to PDF"));
            }
        }
        if let Some(enabled) = self.citations_enabled {
            if enabled {
                return Err(error("document citations cannot be enabled"));
            }
            if self.url.is_empty()
                && self.media_type != DOCUMENT_PDF
                && self.media_type != DOCUMENT_TEXT
            {
                return Err(error(
                    "document citations are not supported for this media type",
                ));
            }
        }
        Ok(())
    }
}

impl AudioPart {
    pub fn validate(&self) -> Result<(), AdapterError> {
        if self.data.is_empty() {
            return Err(error("audio data is required"));
        }
        if self.format.is_empty() == self.media_type.is_empty() {
            return Err(error("audio must name exactly one native wire label"));
        }
        let media_type = if self.format.is_empty() {
            match self.media_type.as_str() {
                AUDIO_WAV | AUDIO_MP3 | AUDIO_MPEG => self.media_type.as_str(),
                _ => return Err(error("audio media type is not supported")),
            }
        } else {
            match self.format.as_str() {
                AUDIO_FORMAT_WAV => AUDIO_WAV,
                AUDIO_FORMAT_MP3 => AUDIO_MP3,
                _ => return Err(error("audio format is not supported")),
            }
        };
        if self.data.starts_with("data:") {
            return Err(error("inline audio data must be bare base64"));
        }
        let need = audio_header_bytes(media_type);
        let header = decode_base64_prefix(&self.data, need)?;
        if !audio_header_matches(media_type, &header) {
            return Err(error("audio data does not match its format"));
        }
        Ok(())
    }
}

/// Map one image wire source to exactly one IR source. A data URL is unwrapped
/// without re-encoding; any other string stays the original URL.
pub(crate) fn image_from_wire_source(
    reference: &str,
    detail: &str,
) -> Result<ImagePart, AdapterError> {
    let part = if reference.starts_with("data:") {
        let (media_type, data) = parse_image_data_url(reference)?;
        ImagePart {
            media_type,
            data,
            url: String::new(),
            detail: detail.to_owned(),
        }
    } else {
        ImagePart {
            media_type: String::new(),
            data: String::new(),
            url: reference.to_owned(),
            detail: detail.to_owned(),
        }
    };
    part.validate()?;
    Ok(part)
}

/// Map one document data URL (or a bare PDF string when the source protocol
/// allows it) to exactly one IR source. `text/plain` is decoded to raw text
/// because that is the IR's explicit text form.
pub(crate) fn document_from_wire_data(
    reference: &str,
    filename: &str,
    detail: &str,
    allow_bare_pdf: bool,
) -> Result<DocumentPart, AdapterError> {
    let mut part = DocumentPart {
        filename: filename.to_owned(),
        detail: detail.to_owned(),
        ..DocumentPart::default()
    };
    if reference.starts_with("data:") {
        let (media_type, payload) = parse_document_data_url(reference)?;
        if media_type == DOCUMENT_TEXT {
            let raw = decode_base64_all(&payload)?;
            part.media_type = media_type;
            part.data = String::from_utf8(raw)
                .map_err(|_| error("inline document text is not valid UTF-8"))?;
        } else {
            part.media_type = media_type;
            part.data = payload;
        }
    } else if allow_bare_pdf {
        part.media_type = DOCUMENT_PDF.to_owned();
        part.data = reference.to_owned();
    } else {
        return Err(error("document data URL is not recognized"));
    }
    part.validate()?;
    Ok(part)
}

pub(crate) fn audio_from_chat(data: &str, format: &str) -> Result<AudioPart, AdapterError> {
    let part = AudioPart {
        media_type: String::new(),
        data: data.to_owned(),
        format: format.to_owned(),
    };
    part.validate()?;
    Ok(part)
}

/// Validate one ordinary absolute HTTPS media reference. The string is never
/// normalized or fetched; the caller keeps the original bytes for sending.
pub(crate) fn validate_media_reference(reference: &str) -> Result<(), AdapterError> {
    if reference.is_empty() {
        return Err(error("media URL must not be empty"));
    }
    if reference
        .bytes()
        .any(|byte| byte <= 0x20 || byte == 0x7f || byte == b'\\')
    {
        return Err(error("media URL contains an invalid character"));
    }
    let Some(rest) = reference.strip_prefix("https://") else {
        if reference.contains(':') {
            return Err(error("media URL scheme is not supported"));
        }
        return Err(error("media URL must be absolute"));
    };
    if rest.contains('#') || rest.contains('@') {
        return Err(error(
            "media URL must be absolute HTTPS without userinfo or fragment",
        ));
    }
    let authority_end = rest.find(['/', '?']).unwrap_or(rest.len());
    let authority = &rest[..authority_end];
    let host = if let Some(after) = authority.strip_prefix('[') {
        after
            .split_once(']')
            .map(|(host, _)| host)
            .ok_or_else(|| error("media URL must be absolute HTTPS without userinfo or fragment"))?
    } else {
        authority.split(':').next().unwrap_or_default()
    };
    if host.is_empty() {
        return Err(error(
            "media URL must be absolute HTTPS without userinfo or fragment",
        ));
    }
    if provider_file_url(host, &rest[authority_end..]) {
        return Err(error("media URL names a provider file resource"));
    }
    Ok(())
}

/// A path on a known provider host that addresses a Files API resource is not
/// an ordinary public URL. Classification never decodes or normalizes the path.
fn provider_file_url(host: &str, rest: &str) -> bool {
    let host = host.trim_end_matches('.').to_ascii_lowercase();
    let path = rest.split('?').next().unwrap_or_default();
    let files = |path: &str| path == "/v1/files" || path.starts_with("/v1/files/");
    match host.as_str() {
        "api.openai.com" | "api.anthropic.com" => files(path),
        "generativelanguage.googleapis.com" => {
            files(path)
                || path == "/v1beta/files"
                || path.starts_with("/v1beta/files/")
                || path.starts_with("/upload/")
        }
        _ => false,
    }
}

pub(crate) fn valid_image_detail(detail: &str) -> bool {
    matches!(detail, "auto" | "low" | "high")
}

fn validate_inline_image(media_type: &str, data: &str) -> Result<(), AdapterError> {
    let need = image_header_bytes(media_type)?;
    if data.starts_with("data:") {
        return Err(error("inline image data must be bare base64"));
    }
    let header = decode_base64_prefix(data, need)?;
    if !image_header_matches(media_type, &header) {
        return Err(error("image data does not match its media type"));
    }
    Ok(())
}

fn image_header_bytes(media_type: &str) -> Result<usize, AdapterError> {
    match media_type {
        IMAGE_JPEG => Ok(3),
        IMAGE_PNG => Ok(PNG_SIGNATURE.len()),
        IMAGE_WEBP => Ok(12),
        _ => Err(error("image media type is not supported")),
    }
}

fn image_header_matches(media_type: &str, raw: &[u8]) -> bool {
    match media_type {
        IMAGE_JPEG => raw.len() >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff,
        IMAGE_PNG => {
            raw.len() >= PNG_SIGNATURE.len() && &raw[..PNG_SIGNATURE.len()] == PNG_SIGNATURE
        }
        IMAGE_WEBP => raw.len() >= 12 && &raw[..4] == b"RIFF" && &raw[8..12] == b"WEBP",
        _ => false,
    }
}

fn parse_image_data_url(raw: &str) -> Result<(String, String), AdapterError> {
    let rest = raw
        .strip_prefix("data:")
        .ok_or_else(|| error("image data URL is not recognized"))?;
    let comma = rest
        .find(',')
        .ok_or_else(|| error("image data URL has no payload"))?;
    let (meta, payload) = rest.split_at(comma);
    let media_type = match meta {
        "image/jpeg;base64" => IMAGE_JPEG,
        "image/png;base64" => IMAGE_PNG,
        "image/webp;base64" => IMAGE_WEBP,
        _ => {
            return Err(error(
                "image data URL media type or encoding is not supported",
            ))
        }
    };
    Ok((media_type.to_owned(), payload[1..].to_owned()))
}

fn parse_document_data_url(raw: &str) -> Result<(String, String), AdapterError> {
    let rest = raw
        .strip_prefix("data:")
        .ok_or_else(|| error("document data URL is not recognized"))?;
    let comma = rest
        .find(',')
        .ok_or_else(|| error("document data URL has no payload"))?;
    let (meta, payload) = rest.split_at(comma);
    let Some(media_type) = meta.strip_suffix(";base64") else {
        return Err(error("document data URL encoding is not supported"));
    };
    validate_document_media_type(media_type)?;
    Ok((media_type.to_owned(), payload[1..].to_owned()))
}

fn validate_document_media_type(media_type: &str) -> Result<(), AdapterError> {
    let Some((kind, subtype)) = media_type.split_once('/') else {
        return Err(error("document media type is not valid"));
    };
    if kind.is_empty()
        || subtype.is_empty()
        || subtype.contains('/')
        || !media_token(kind)
        || !media_token(subtype)
    {
        return Err(error("document media type is not valid"));
    }
    match kind {
        "image" | "audio" | "video" => Err(error("document media type is not supported")),
        _ => Ok(()),
    }
}

fn media_token(token: &str) -> bool {
    !token.is_empty()
        && token.bytes().all(|byte| {
            byte.is_ascii_lowercase()
                || byte.is_ascii_digit()
                || matches!(
                    byte,
                    b'!' | b'#' | b'$' | b'&' | b'^' | b'_' | b'.' | b'+' | b'-'
                )
        })
}

fn validate_inline_document(media_type: &str, data: &str) -> Result<(), AdapterError> {
    if data.is_empty() {
        return Err(error("inline document data is empty"));
    }
    if media_type == DOCUMENT_TEXT {
        if data.contains('\0') {
            return Err(error("inline document text contains a null character"));
        }
        return Ok(());
    }
    if data.starts_with("data:") {
        return Err(error("inline document data must be bare base64"));
    }
    let need = if media_type == DOCUMENT_PDF {
        PDF_SIGNATURE.len()
    } else {
        1
    };
    let header = decode_base64_prefix(data, need)?;
    if media_type == DOCUMENT_PDF && !header.starts_with(PDF_SIGNATURE) {
        return Err(error("document data does not match its media type"));
    }
    Ok(())
}

fn validate_filename(name: &str) -> Result<(), AdapterError> {
    if name.bytes().any(|byte| byte < 0x20 || byte == 0x7f) {
        return Err(error("document filename contains a control character"));
    }
    Ok(())
}

fn audio_header_bytes(media_type: &str) -> usize {
    match media_type {
        AUDIO_WAV => 12,
        AUDIO_MP3 | AUDIO_MPEG => 3,
        _ => 0,
    }
}

fn audio_header_matches(media_type: &str, raw: &[u8]) -> bool {
    match media_type {
        AUDIO_WAV => raw.len() >= 12 && &raw[..4] == b"RIFF" && &raw[8..12] == b"WAVE",
        AUDIO_MP3 | AUDIO_MPEG => {
            (raw.len() >= 3 && &raw[..3] == b"ID3")
                || (raw.len() >= 2 && raw[0] == 0xff && raw[1] & 0xe0 == 0xe0)
        }
        _ => false,
    }
}

/// Strictly validate padded standard base64 and decode at most `need` bytes.
/// Padding bits must be zero, so a non-canonical encoding is refused.
fn decode_base64_prefix(data: &str, need: usize) -> Result<Vec<u8>, AdapterError> {
    validate_base64(data)?;
    let take = need.div_ceil(3) * 4;
    let take = take.min(data.len());
    base64_decode_valid(&data[..take]).map_err(|_| error("inline media data is not valid base64"))
}

fn decode_base64_all(data: &str) -> Result<Vec<u8>, AdapterError> {
    validate_base64(data)?;
    base64_decode_valid(data).map_err(|_| error("inline media data is not valid base64"))
}

fn validate_base64(data: &str) -> Result<(), AdapterError> {
    if data.is_empty() {
        return Err(error("inline media data is empty"));
    }
    if data.len() % 4 != 0 {
        return Err(error("inline media data is not valid base64"));
    }
    let bytes = data.as_bytes();
    let mut padding = 0usize;
    for (index, byte) in bytes.iter().copied().enumerate() {
        if byte == b'=' {
            if index < bytes.len().saturating_sub(2) {
                return Err(error("inline media data is not valid base64"));
            }
            padding += 1;
            if padding > 2 {
                return Err(error("inline media data is not valid base64"));
            }
            continue;
        }
        if padding > 0 || base64_value(byte).is_none() {
            return Err(error("inline media data is not valid base64"));
        }
    }
    if padding == 2 {
        if base64_value(bytes[bytes.len() - 3]).unwrap_or(0xff) & 0x0f != 0 {
            return Err(error("inline media data is not valid base64"));
        }
    } else if padding == 1 && base64_value(bytes[bytes.len() - 2]).unwrap_or(0xff) & 0x03 != 0 {
        return Err(error("inline media data is not valid base64"));
    }
    Ok(())
}

/// Decode already-validated padded base64.
fn base64_decode_valid(data: &str) -> Result<Vec<u8>, ()> {
    let bytes = data.as_bytes();
    let mut out = Vec::with_capacity(bytes.len() / 4 * 3);
    for chunk in bytes.chunks_exact(4) {
        let a = base64_value(chunk[0]).ok_or(())? as u32;
        let b = base64_value(chunk[1]).ok_or(())? as u32;
        let c = if chunk[2] == b'=' {
            0
        } else {
            base64_value(chunk[2]).ok_or(())? as u32
        };
        let d = if chunk[3] == b'=' {
            0
        } else {
            base64_value(chunk[3]).ok_or(())? as u32
        };
        out.push(((a << 2) | (b >> 4)) as u8);
        if chunk[2] != b'=' {
            out.push(((b << 4) | (c >> 2)) as u8);
        }
        if chunk[3] != b'=' {
            out.push(((c << 6) | d) as u8);
        }
    }
    Ok(out)
}

pub(crate) fn base64_encode(data: &[u8]) -> String {
    const ALPHABET: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::with_capacity(data.len().div_ceil(3) * 4);
    for chunk in data.chunks(3) {
        let a = chunk[0] as u32;
        let b = chunk.get(1).copied().unwrap_or(0) as u32;
        let c = chunk.get(2).copied().unwrap_or(0) as u32;
        out.push(ALPHABET[(a >> 2) as usize] as char);
        out.push(ALPHABET[(((a & 0x03) << 4) | (b >> 4)) as usize] as char);
        if chunk.len() > 1 {
            out.push(ALPHABET[(((b & 0x0f) << 2) | (c >> 6)) as usize] as char);
        } else {
            out.push('=');
        }
        if chunk.len() > 2 {
            out.push(ALPHABET[(c & 0x3f) as usize] as char);
        } else {
            out.push('=');
        }
    }
    out
}

fn base64_value(byte: u8) -> Option<u8> {
    match byte {
        b'A'..=b'Z' => Some(byte - b'A'),
        b'a'..=b'z' => Some(byte - b'a' + 26),
        b'0'..=b'9' => Some(byte - b'0' + 52),
        b'+' => Some(62),
        b'/' => Some(63),
        _ => None,
    }
}

fn error(message: impl Into<String>) -> AdapterError {
    AdapterError::new(message)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn base64_round_trips_padded_inputs() {
        for raw in [b"a".as_slice(), b"ab", b"abc", b"abcd"] {
            let encoded = base64_encode(raw);
            assert_eq!(decode_base64_all(&encoded).unwrap(), raw);
        }
    }

    #[test]
    fn rejects_noncanonical_base64_padding_bits() {
        assert!(decode_base64_all("AB==").is_err());
        assert!(decode_base64_all("AAB=").is_err());
    }

    #[test]
    fn rejects_provider_file_references_but_keeps_signed_urls() {
        assert!(validate_media_reference("https://api.openai.com/v1/files/file-1").is_err());
        assert!(
            validate_media_reference("https://files.example.test/report.pdf?sig=synthetic").is_ok()
        );
        assert!(validate_media_reference("http://files.example.test/report.pdf").is_err());
    }
}
