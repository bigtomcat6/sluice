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
pub(crate) const IMAGE_GIF: &str = "image/gif";
pub(crate) const IMAGE_WEBP: &str = "image/webp";
pub(crate) const DOCUMENT_PDF: &str = "application/pdf";
pub(crate) const DOCUMENT_TEXT: &str = "text/plain";
pub(crate) const AUDIO_WAV: &str = "audio/wav";
pub(crate) const AUDIO_MP3: &str = "audio/mp3";
pub(crate) const AUDIO_MPEG: &str = "audio/mpeg";
pub(crate) const AUDIO_FORMAT_WAV: &str = "wav";
pub(crate) const AUDIO_FORMAT_MP3: &str = "mp3";
pub(crate) const VIDEO_MP4: &str = "video/mp4";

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

/// One user video source. Only inline MP4 bytes are carried; the audited
/// Gemini `videoMetadata` offsets and FPS keep their original spelling.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct VideoPart {
    pub media_type: String,
    pub data: String,
    pub start_offset: String,
    pub end_offset: String,
    pub fps: String,
}

impl ImagePart {
    pub fn validate(&self) -> Result<(), AdapterError> {
        validate_image_values(&self.media_type, &self.data, &self.url, &self.detail)
    }

    /// Validate one image source with the broader Chat/Responses/Messages
    /// tolerance: GIF and the `image/jpg` alias are admitted, and a supported
    /// declaration may differ from the actual JPEG/PNG/GIF/WebP header.
    pub fn validate_cross(&self) -> Result<(), AdapterError> {
        validate_cross_image_values(&self.media_type, &self.data, &self.url, &self.detail)
    }
}

impl DocumentPart {
    pub fn validate(&self) -> Result<(), AdapterError> {
        validate_document_values(
            &self.media_type,
            &self.data,
            &self.url,
            &self.filename,
            &self.title,
            &self.context,
            &self.detail,
            self.citations_enabled,
        )
    }
}

impl AudioPart {
    pub fn validate(&self) -> Result<(), AdapterError> {
        validate_audio_values(&self.media_type, &self.data, &self.format)
    }
}

impl VideoPart {
    pub fn validate(&self) -> Result<(), AdapterError> {
        validate_video_values(
            &self.media_type,
            &self.data,
            &self.start_offset,
            &self.end_offset,
            &self.fps,
        )
    }
}

pub(crate) fn validate_image_values(
    media_type: &str,
    data: &str,
    url: &str,
    detail: &str,
) -> Result<(), AdapterError> {
    validate_image_source(media_type, data, url, detail, validate_inline_image)
}

pub(crate) fn validate_cross_image_values(
    media_type: &str,
    data: &str,
    url: &str,
    detail: &str,
) -> Result<(), AdapterError> {
    validate_image_source(media_type, data, url, detail, validate_cross_inline_image)
}

fn validate_image_source(
    media_type: &str,
    data: &str,
    url: &str,
    detail: &str,
    inline: fn(&str, &str) -> Result<(), AdapterError>,
) -> Result<(), AdapterError> {
    if !detail.is_empty() && !valid_image_detail(detail) {
        return Err(unsupported("image detail is not supported"));
    }
    if !url.is_empty() {
        if !data.is_empty() || !media_type.is_empty() {
            return Err(error("image part names more than one source"));
        }
        return validate_media_reference(url);
    }
    if data.is_empty() || media_type.is_empty() {
        return Err(error(
            "image part must name a URL or inline data with a media type",
        ));
    }
    inline(media_type, data)
}

#[allow(clippy::too_many_arguments)]
pub(crate) fn validate_document_values(
    media_type: &str,
    data: &str,
    url: &str,
    filename: &str,
    title: &str,
    context: &str,
    detail: &str,
    citations_enabled: Option<bool>,
) -> Result<(), AdapterError> {
    if !url.is_empty() {
        if !data.is_empty() || !media_type.is_empty() {
            return Err(error("document names more than one source"));
        }
        validate_media_reference(url)?;
    } else {
        if data.is_empty() || media_type.is_empty() {
            return Err(error(
                "document must name a URL or inline data with a media type",
            ));
        }
        validate_document_media_type(media_type)?;
        validate_inline_document(media_type, data)?;
    }
    validate_filename(filename)?;
    for (field, value) in [("title", title), ("context", context)] {
        if value.contains('\0') {
            return Err(error(format!("document {field} contains a null character")));
        }
    }
    if !detail.is_empty() {
        if !valid_image_detail(detail) {
            return Err(unsupported("document detail is not supported"));
        }
        if url.is_empty() && media_type != DOCUMENT_PDF {
            return Err(unsupported("document detail applies only to PDF"));
        }
    }
    if let Some(enabled) = citations_enabled {
        if enabled {
            // Inline PDF and plain-text documents may carry enabled citations
            // across Chat or Responses; the decoder keeps the flag so those
            // targets can ignore it. Same-wire Messages and every other
            // media/target keep the old refusal.
            if !(url.is_empty() && (media_type == DOCUMENT_PDF || media_type == DOCUMENT_TEXT)) {
                return Err(unsupported("document citations cannot be enabled"));
            }
        } else if url.is_empty() && media_type != DOCUMENT_PDF && media_type != DOCUMENT_TEXT {
            return Err(unsupported(
                "document citations are not supported for this media type",
            ));
        }
    }
    Ok(())
}

pub(crate) fn validate_audio_values(
    media_type: &str,
    data: &str,
    format: &str,
) -> Result<(), AdapterError> {
    if data.is_empty() {
        return Err(error("audio data is required"));
    }
    if format.is_empty() == media_type.is_empty() {
        return Err(error("audio must name exactly one native wire label"));
    }
    let media_type = if format.is_empty() {
        match media_type {
            AUDIO_WAV | AUDIO_MP3 | AUDIO_MPEG => media_type,
            _ => return Err(unsupported("audio media type is not supported")),
        }
    } else {
        match format {
            AUDIO_FORMAT_WAV => AUDIO_WAV,
            AUDIO_FORMAT_MP3 => AUDIO_MP3,
            _ => return Err(unsupported("audio format is not supported")),
        }
    };
    if data.starts_with("data:") {
        return Err(unsupported("inline audio data must be bare base64"));
    }
    let need = audio_header_bytes(media_type);
    let header = decode_base64_prefix(data, need)?;
    if !audio_header_matches(media_type, &header) {
        return Err(error("audio data does not match its format"));
    }
    Ok(())
}

pub(crate) fn validate_video_values(
    media_type: &str,
    data: &str,
    start_offset: &str,
    end_offset: &str,
    fps: &str,
) -> Result<(), AdapterError> {
    if media_type != VIDEO_MP4 {
        return Err(unsupported("video media type is not supported"));
    }
    if data.is_empty() {
        return Err(error("video data is required"));
    }
    if data.starts_with("data:") {
        return Err(unsupported("inline video data must be bare base64"));
    }
    let header = decode_base64_prefix(data, 8)?;
    if header.len() < 8 || &header[4..8] != b"ftyp" {
        return Err(error("video data does not match its media type"));
    }
    let start = video_offset(start_offset, "start")?;
    let end = video_offset(end_offset, "end")?;
    if let (Some(start), Some(end)) = (start, end) {
        if end.before(start) {
            return Err(error("video end offset precedes its start offset"));
        }
    }
    if !fps.is_empty() {
        let Ok(value) = fps.parse::<f64>() else {
            return Err(error("video fps must be a finite number"));
        };
        if !value.is_finite() {
            return Err(error("video fps must be a finite number"));
        }
        if value <= 0.0 || value > 24.0 {
            return Err(error("video fps is out of range"));
        }
    }
    Ok(())
}

#[derive(Clone, Copy)]
struct VideoDuration {
    seconds: i64,
    nanos: i32,
}

impl VideoDuration {
    fn before(self, other: Self) -> bool {
        self.seconds < other.seconds || (self.seconds == other.seconds && self.nanos < other.nanos)
    }
}

/// Parse the non-negative protobuf JSON duration form used by
/// `videoMetadata`: decimal seconds with a trailing `s` and at most nine
/// fractional digits. The original bytes stay in the IR.
fn video_offset(value: &str, which: &str) -> Result<Option<VideoDuration>, AdapterError> {
    if value.is_empty() {
        return Ok(None);
    }
    let Some(body) = value.strip_suffix('s') else {
        return Err(error(format!("video {which} offset is not a duration")));
    };
    if body.is_empty() {
        return Err(error(format!("video {which} offset is not a duration")));
    }
    let (whole, fraction) = match body.split_once('.') {
        Some((whole, fraction)) => (whole, Some(fraction)),
        None => (body, None),
    };
    let invalid = || error(format!("video {which} offset is not a duration"));
    if whole.is_empty()
        || (whole.len() > 1 && whole.starts_with('0'))
        || !whole.bytes().all(|byte| byte.is_ascii_digit())
    {
        return Err(invalid());
    }
    if let Some(fraction) = fraction {
        if fraction.is_empty()
            || fraction.len() > 9
            || !fraction.bytes().all(|byte| byte.is_ascii_digit())
        {
            return Err(invalid());
        }
    }
    let seconds: i64 = whole
        .parse()
        .map_err(|_| error(format!("video {which} offset is out of range")))?;
    if seconds > 315_576_000_000 {
        return Err(error(format!("video {which} offset is out of range")));
    }
    let nanos = match fraction {
        None => 0,
        Some(fraction) => {
            let mut padded = fraction.to_owned();
            while padded.len() < 9 {
                padded.push('0');
            }
            padded
                .parse::<i32>()
                .map_err(|_| error(format!("video {which} offset is out of range")))?
        }
    };
    Ok(Some(VideoDuration { seconds, nanos }))
}

/// Owned cross-protocol image source: a data URL is unwrapped in place so the
/// payload is moved, not copied, into the IR, and the actual header chooses the
/// canonical MIME.
pub(crate) fn cross_image_from_wire_source_owned(
    mut reference: String,
    detail: String,
    strict_error: &mut Option<AdapterError>,
) -> Result<ImagePart, AdapterError> {
    let part = if reference.starts_with("data:") {
        if strict_error.is_none() {
            *strict_error = validate_strict_image_wire_source(&reference, &detail).err();
        }
        let (declared, data) = parse_image_data_url_owned(&mut reference)?;
        let media_type = canonical_image_media_type(&declared, &data)?.to_owned();
        ImagePart {
            media_type,
            data,
            url: String::new(),
            detail,
        }
    } else {
        ImagePart {
            media_type: String::new(),
            data: String::new(),
            url: reference,
            detail,
        }
    };
    part.validate_cross()?;
    Ok(part)
}

pub(crate) fn document_from_wire_data_owned(
    mut reference: String,
    filename: String,
    detail: String,
    allow_bare_pdf: bool,
) -> Result<DocumentPart, AdapterError> {
    let mut part = DocumentPart {
        filename,
        detail,
        ..DocumentPart::default()
    };
    if reference.starts_with("data:") {
        let (media_type, payload) = parse_document_data_url_owned(&mut reference)?;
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
        part.data = reference;
    } else {
        return Err(error("document data URL is not recognized"));
    }
    part.validate()?;
    Ok(part)
}

pub(crate) fn audio_from_chat_owned(
    data: String,
    format: String,
) -> Result<AudioPart, AdapterError> {
    let part = AudioPart {
        media_type: String::new(),
        data,
        format,
    };
    part.validate()?;
    Ok(part)
}

/// Validate one cross-protocol image wire source without materializing an IR
/// part. GIF, `image/jpg` and a differing supported header are accepted here;
/// the same-protocol and Gemini paths keep the strict validator.
pub(crate) fn validate_cross_image_wire_source(
    reference: &str,
    detail: &str,
) -> Result<(), AdapterError> {
    if reference.starts_with("data:") {
        let (media_type, data) = parse_image_data_url(reference)?;
        validate_cross_image_values(media_type, data, "", detail)
    } else {
        validate_cross_image_values("", "", reference, detail)
    }
}

/// Decode one Chat assistant output image. `None` is the fixed notice for a
/// well-formed HTTP(S) reference or an unsupported inline image format. URL
/// and payload bytes for a notice are discarded, never fetched or forwarded.
pub(crate) fn chat_response_image_from_wire_source_owned(
    reference: String,
) -> Result<Option<ImagePart>, AdapterError> {
    let Some(rest) = reference.strip_prefix("data:") else {
        validate_http_media_reference(&reference, true)?;
        return Ok(None);
    };
    if unsupported_inline_image_notice(rest) {
        return Ok(None);
    }
    cross_image_from_wire_source_owned(reference, String::new(), &mut None).map(Some)
}

fn unsupported_inline_image_notice(rest: &str) -> bool {
    let Some((meta, payload)) = rest.split_once(',') else {
        return false;
    };
    // Match the image parser's parameter-free data-URL grammar.
    let Some(media_type) = meta.strip_suffix(";base64") else {
        return false;
    };
    let Some(subtype) = media_type.strip_prefix("image/") else {
        return false;
    };
    if subtype.is_empty()
        || !subtype.bytes().all(|byte| {
            byte.is_ascii_alphanumeric()
                || matches!(
                    byte,
                    b'!' | b'#' | b'$' | b'&' | b'^' | b'_' | b'.' | b'+' | b'-'
                )
        })
        || declared_image_media_type(media_type).is_some()
    {
        return false;
    }
    // Validate the whole standard-base64 syntax without decoding the payload.
    validate_base64(payload).is_ok()
}

/// Validate one document wire source without materializing an IR part.
pub(crate) fn validate_document_wire_data(
    reference: &str,
    filename: &str,
    detail: &str,
    allow_bare_pdf: bool,
) -> Result<(), AdapterError> {
    if reference.starts_with("data:") {
        let (media_type, payload) = parse_document_data_url(reference)?;
        if media_type == DOCUMENT_TEXT {
            let raw = decode_base64_all(payload)?;
            let data = std::str::from_utf8(&raw)
                .map_err(|_| error("inline document text is not valid UTF-8"))?;
            validate_document_values(media_type, data, "", filename, "", "", detail, None)
        } else {
            validate_document_values(media_type, payload, "", filename, "", "", detail, None)
        }
    } else if allow_bare_pdf {
        validate_document_values(DOCUMENT_PDF, reference, "", filename, "", "", detail, None)
    } else {
        Err(error("document data URL is not recognized"))
    }
}

/// The media type a document data URL declares, without decoding its payload.
pub(crate) fn document_wire_media_type(reference: &str) -> Result<Option<&str>, AdapterError> {
    if !reference.starts_with("data:") {
        return Ok(None);
    }
    let (media_type, _) = parse_document_data_url(reference)?;
    Ok(Some(media_type))
}

fn parse_image_data_url_owned(raw: &mut String) -> Result<(String, String), AdapterError> {
    let comma = data_url_comma(raw, "image")?;
    let media_type = match &raw["data:".len()..comma] {
        "image/jpeg;base64" | "image/jpg;base64" => IMAGE_JPEG,
        "image/png;base64" => IMAGE_PNG,
        "image/gif;base64" => IMAGE_GIF,
        "image/webp;base64" => IMAGE_WEBP,
        _ => {
            return Err(unsupported(
                "image data URL media type or encoding is not supported",
            ))
        }
    }
    .to_owned();
    raw.drain(..=comma);
    Ok((media_type, std::mem::take(raw)))
}

fn parse_document_data_url_owned(raw: &mut String) -> Result<(String, String), AdapterError> {
    let comma = data_url_comma(raw, "document")?;
    let Some(media_type) = raw["data:".len()..comma].strip_suffix(";base64") else {
        return Err(unsupported("document data URL encoding is not supported"));
    };
    validate_document_media_type(media_type)?;
    let media_type = media_type.to_owned();
    raw.drain(..=comma);
    Ok((media_type, std::mem::take(raw)))
}

fn data_url_comma(raw: &str, what: &str) -> Result<usize, AdapterError> {
    let rest = raw
        .strip_prefix("data:")
        .ok_or_else(|| error(format!("{what} data URL is not recognized")))?;
    rest.find(',')
        .map(|comma| comma + "data:".len())
        .ok_or_else(|| error(format!("{what} data URL has no payload")))
}

/// Validate one ordinary absolute HTTPS media reference. The string is never
/// normalized or fetched; the caller keeps the original bytes for sending.
pub(crate) fn validate_media_reference(reference: &str) -> Result<(), AdapterError> {
    validate_http_media_reference(reference, false)
}

/// Validate one absolute HTTP(S) reference without normalizing or fetching it.
/// Notices allow HTTP and don't need the provider-file forwarding check.
fn validate_http_media_reference(reference: &str, notice: bool) -> Result<(), AdapterError> {
    if reference.is_empty() {
        return Err(error("media URL must not be empty"));
    }
    if reference
        .bytes()
        .any(|byte| byte <= 0x20 || byte == 0x7f || byte == b'\\')
    {
        return Err(error("media URL contains an invalid character"));
    }
    let Some((scheme, rest)) = reference.split_once(':') else {
        return Err(error("media URL must be absolute"));
    };
    if scheme.is_empty() || scheme.contains('/') {
        return Err(error("media URL must be absolute"));
    }
    let https = scheme.eq_ignore_ascii_case("https");
    if !https && !(notice && scheme.eq_ignore_ascii_case("http")) {
        return Err(unsupported("media URL scheme is not supported"));
    }
    let Some(rest) = rest.strip_prefix("//") else {
        return Err(error("media URL must be absolute"));
    };
    if rest.contains('#') {
        return Err(error(
            "media URL must be absolute HTTPS without userinfo or fragment",
        ));
    }
    let authority_end = rest.find(['/', '?']).unwrap_or(rest.len());
    let authority = &rest[..authority_end];
    if authority.contains('@') {
        return Err(error(
            "media URL must be absolute HTTPS without userinfo or fragment",
        ));
    }
    let host = authority_host(authority)?;
    if notice && !valid_notice_host(host, authority.starts_with('[')) {
        return Err(error("media URL authority is not valid"));
    }
    // Go validates path escapes but leaves the raw (possibly signed) query alone.
    let path = rest[authority_end..].split('?').next().unwrap_or_default();
    if path.split('%').skip(1).any(|tail| {
        !tail
            .as_bytes()
            .get(..2)
            .is_some_and(|hex| hex.iter().all(u8::is_ascii_hexdigit))
    }) {
        return Err(error("media URL contains an invalid path escape"));
    }
    if !notice && provider_file_url(host, path) {
        return Err(unsupported("media URL names a provider file resource"));
    }
    Ok(())
}

fn authority_host(authority: &str) -> Result<&str, AdapterError> {
    let (host, port) = if let Some(after) = authority.strip_prefix('[') {
        let (host, rest) = after.split_once(']').ok_or_else(|| {
            error("media URL must be absolute HTTPS without userinfo or fragment")
        })?;
        if rest.is_empty() {
            (host, "")
        } else if let Some(port) = rest.strip_prefix(':') {
            (host, port)
        } else {
            return Err(error(
                "media URL must be absolute HTTPS without userinfo or fragment",
            ));
        }
    } else {
        authority.split_once(':').unwrap_or((authority, ""))
    };
    if host.is_empty() {
        return Err(error(
            "media URL must be absolute HTTPS without userinfo or fragment",
        ));
    }
    if !port.bytes().all(|byte| byte.is_ascii_digit()) {
        return Err(error("media URL port is not numeric"));
    }
    Ok(host)
}

// Match Go's host escape rules for response notices without changing the
// request validator. In bracketed hosts `%25` starts an IPv6 zone identifier.
fn valid_notice_host(host: &str, bracketed: bool) -> bool {
    let mut bytes = host.bytes();
    let mut zone = false;
    while let Some(byte) = bytes.next() {
        if byte == b'%' {
            let (Some(high), Some(low)) = (
                bytes.next().and_then(hex_value),
                bytes.next().and_then(hex_value),
            ) else {
                return false;
            };
            let escaped = (high << 4) | low;
            if escaped == b'%' {
                zone |= bracketed;
            } else if zone {
                if escaped != b' ' && (!escaped.is_ascii() || !valid_notice_host_byte(escaped)) {
                    return false;
                }
            } else if escaped.is_ascii() {
                return false;
            }
        } else if byte.is_ascii() && !valid_notice_host_byte(byte) {
            return false;
        }
    }
    true
}

fn valid_notice_host_byte(byte: u8) -> bool {
    byte.is_ascii_alphanumeric() || b"-._~!$&'()*+,;=:[]<>\"".contains(&byte)
}

/// A path on a known provider host that addresses a Files API resource is not
/// an ordinary public URL. Classification decodes the path twice but never
/// normalizes the reference the caller sends.
fn provider_file_url(host: &str, raw_path: &str) -> bool {
    let host = host.trim_end_matches('.').to_ascii_lowercase();
    let known = matches!(
        host.as_str(),
        "api.openai.com" | "api.anthropic.com" | "generativelanguage.googleapis.com"
    );
    if !known {
        return false;
    }
    let Some(decoded) = percent_decode(raw_path) else {
        return true;
    };
    if percent_decode(&decoded).as_deref() != Some(decoded.as_str()) {
        return true;
    }
    if decoded
        .bytes()
        .any(|byte| byte <= 0x20 || byte == 0x7f || byte == b'\\' || byte == b';')
    {
        return true;
    }
    if !path_is_clean(&decoded) {
        return true;
    }
    let files = |path: &str| path == "/v1/files" || path.starts_with("/v1/files/");
    match host.as_str() {
        "api.openai.com" | "api.anthropic.com" => files(&decoded),
        "generativelanguage.googleapis.com" => {
            files(&decoded)
                || decoded == "/v1beta/files"
                || decoded.starts_with("/v1beta/files/")
                || decoded.starts_with("/upload/")
        }
        _ => false,
    }
}

/// Decode `%HH` escapes once. `None` means the path is not unambiguously
/// classifiable and must be refused on a known provider host.
fn percent_decode(path: &str) -> Option<String> {
    let bytes = path.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut index = 0;
    while index < bytes.len() {
        if bytes[index] == b'%' {
            let high = hex_value(*bytes.get(index + 1)?)?;
            let low = hex_value(*bytes.get(index + 2)?)?;
            out.push((high << 4) | low);
            index += 3;
        } else {
            out.push(bytes[index]);
            index += 1;
        }
    }
    String::from_utf8(out).ok()
}

fn hex_value(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}

fn path_is_clean(path: &str) -> bool {
    if path == "/" {
        return true;
    }
    if path.is_empty() || path.ends_with('/') {
        return false;
    }
    let mut components = path.split('/');
    if path.starts_with('/') {
        components.next();
    }
    components.all(|component| !component.is_empty() && component != "." && component != "..")
}

pub(crate) fn valid_image_detail(detail: &str) -> bool {
    matches!(detail, "auto" | "low" | "high")
}

/// The canonical media type a supported image wire declaration names. The
/// `image/jpg` alias normalizes to `image/jpeg`.
fn declared_image_media_type(media_type: &str) -> Option<&'static str> {
    match media_type {
        IMAGE_JPEG | "image/jpg" => Some(IMAGE_JPEG),
        IMAGE_PNG => Some(IMAGE_PNG),
        IMAGE_GIF => Some(IMAGE_GIF),
        IMAGE_WEBP => Some(IMAGE_WEBP),
        _ => None,
    }
}

fn sniff_image_media_type(header: &[u8]) -> Option<&'static str> {
    if header.len() >= 3 && header[0] == 0xff && header[1] == 0xd8 && header[2] == 0xff {
        Some(IMAGE_JPEG)
    } else if header.len() >= PNG_SIGNATURE.len() && &header[..PNG_SIGNATURE.len()] == PNG_SIGNATURE
    {
        Some(IMAGE_PNG)
    } else if header.len() >= 6 && (&header[..6] == b"GIF87a" || &header[..6] == b"GIF89a") {
        Some(IMAGE_GIF)
    } else if header.len() >= 12 && &header[..4] == b"RIFF" && &header[8..12] == b"WEBP" {
        Some(IMAGE_WEBP)
    } else {
        None
    }
}

/// Resolve one inline image source to the media type its bytes actually name.
/// A supported declaration (including the `image/jpg` alias) is required, then
/// the leading header wins when it names another supported image so a
/// cross-protocol target never pairs mismatched bytes and label. A header
/// outside JPEG, PNG, GIF and WebP is still refused.
pub(crate) fn canonical_image_media_type(
    media_type: &str,
    data: &str,
) -> Result<&'static str, AdapterError> {
    declared_image_media_type(media_type)
        .ok_or_else(|| unsupported("image media type is not supported"))?;
    if data.starts_with("data:") {
        return Err(unsupported("inline image data must be bare base64"));
    }
    let header = decode_base64_prefix(data, 12)?;
    sniff_image_media_type(&header).ok_or_else(|| error("image data does not match its media type"))
}

fn validate_inline_image(media_type: &str, data: &str) -> Result<(), AdapterError> {
    validate_strict_inline_image(media_type, data)
}

fn validate_cross_inline_image(media_type: &str, data: &str) -> Result<(), AdapterError> {
    canonical_image_media_type(media_type, data).map(|_| ())
}

/// Validate one image wire source with the original same-protocol Responses
/// grammar: JPEG, PNG or WebP with a declaration that matches its header. The
/// cross-protocol GIF and `image/jpg` tolerance is deliberately not applied to
/// this path.
pub(crate) fn validate_strict_image_wire_source(
    reference: &str,
    detail: &str,
) -> Result<(), AdapterError> {
    if reference.starts_with("data:") {
        if !detail.is_empty() && !valid_image_detail(detail) {
            return Err(unsupported("image detail is not supported"));
        }
        let (media_type, data) = parse_strict_image_data_url(reference)?;
        return validate_strict_inline_image(media_type, data);
    }
    validate_image_values("", "", reference, detail)
}

fn parse_strict_image_data_url(raw: &str) -> Result<(&'static str, &str), AdapterError> {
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
            return Err(unsupported(
                "image data URL media type or encoding is not supported",
            ))
        }
    };
    Ok((media_type, &payload[1..]))
}

fn validate_strict_inline_image(media_type: &str, data: &str) -> Result<(), AdapterError> {
    let need = match media_type {
        IMAGE_JPEG => 3,
        IMAGE_PNG => PNG_SIGNATURE.len(),
        IMAGE_WEBP => 12,
        _ => return Err(unsupported("image media type is not supported")),
    };
    if data.starts_with("data:") {
        return Err(unsupported("inline image data must be bare base64"));
    }
    let header = decode_base64_prefix(data, need)?;
    if !strict_image_header_matches(media_type, &header) {
        return Err(error("image data does not match its media type"));
    }
    Ok(())
}

fn strict_image_header_matches(media_type: &str, raw: &[u8]) -> bool {
    match media_type {
        IMAGE_JPEG => raw.len() >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff,
        IMAGE_PNG => {
            raw.len() >= PNG_SIGNATURE.len() && &raw[..PNG_SIGNATURE.len()] == PNG_SIGNATURE
        }
        IMAGE_WEBP => raw.len() >= 12 && &raw[..4] == b"RIFF" && &raw[8..12] == b"WEBP",
        _ => false,
    }
}

fn parse_image_data_url(raw: &str) -> Result<(&'static str, &str), AdapterError> {
    let rest = raw
        .strip_prefix("data:")
        .ok_or_else(|| error("image data URL is not recognized"))?;
    let comma = rest
        .find(',')
        .ok_or_else(|| error("image data URL has no payload"))?;
    let (meta, payload) = rest.split_at(comma);
    let media_type = match meta {
        "image/jpeg;base64" | "image/jpg;base64" => IMAGE_JPEG,
        "image/png;base64" => IMAGE_PNG,
        "image/gif;base64" => IMAGE_GIF,
        "image/webp;base64" => IMAGE_WEBP,
        _ => {
            return Err(unsupported(
                "image data URL media type or encoding is not supported",
            ))
        }
    };
    Ok((media_type, &payload[1..]))
}

fn parse_document_data_url(raw: &str) -> Result<(&str, &str), AdapterError> {
    let rest = raw
        .strip_prefix("data:")
        .ok_or_else(|| error("document data URL is not recognized"))?;
    let comma = rest
        .find(',')
        .ok_or_else(|| error("document data URL has no payload"))?;
    let (meta, payload) = rest.split_at(comma);
    let Some(media_type) = meta.strip_suffix(";base64") else {
        return Err(unsupported("document data URL encoding is not supported"));
    };
    validate_document_media_type(media_type)?;
    Ok((media_type, &payload[1..]))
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
        "image" | "audio" | "video" => Err(unsupported("document media type is not supported")),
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
        return Err(unsupported("inline document data must be bare base64"));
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

fn unsupported(message: impl Into<String>) -> AdapterError {
    AdapterError::new(message).unsupported_media()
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
    fn strict_and_cross_image_validation_are_scoped() {
        let jpeg = "/9j/4A==";
        let png = "iVBORw0KGgo=";
        let gif = "R0lGODlh";
        for (media_type, data) in [
            ("image/png", jpeg),
            ("image/jpeg", png),
            ("image/gif", gif),
            ("image/jpg", jpeg),
        ] {
            let strict = ImagePart {
                media_type: media_type.into(),
                data: data.into(),
                ..ImagePart::default()
            };
            assert!(
                strict.validate().is_err(),
                "strict grammar accepted {media_type}"
            );
            assert!(
                strict.validate_cross().is_ok(),
                "cross grammar rejected {media_type}"
            );
        }
        let unknown = ImagePart {
            media_type: "image/png".into(),
            data: "AAAA".into(),
            ..ImagePart::default()
        };
        assert!(unknown.validate().is_err());
        assert!(unknown.validate_cross().is_err());
    }

    #[test]
    fn rejects_provider_file_references_but_keeps_signed_urls() {
        assert!(validate_media_reference("https://api.openai.com/v1/files/file-1").is_err());
        assert!(validate_media_reference("https://api.openai.com/v1/%66iles/file-1").is_err());
        assert!(validate_media_reference("https://api.openai.com/v1/files%2Ffile-1").is_err());
        assert!(validate_media_reference("https://api.openai.com/v1/%2566iles/file-1").is_err());
        assert!(validate_media_reference("https://api.openai.com/v1/other").is_ok());
        assert!(
            validate_media_reference("https://files.example.test/report.pdf?sig=synthetic").is_ok()
        );
        assert!(validate_media_reference(
            "https://images.example.test/synthetic.png?sig=user@example.test"
        )
        .is_ok());
        assert!(
            validate_media_reference("https://user@images.example.test/synthetic.png").is_err()
        );
        assert!(validate_media_reference("http://files.example.test/report.pdf").is_err());
    }

    #[test]
    fn media_reference_checks_https_ports_and_path_escapes_but_not_signed_queries() {
        for url in [
            "HTTPS://images.example.test:443/a%2Fb.png?sig=user@local.test%zz",
            "hTtPs://[::1]:9/image%FF.png",
        ] {
            assert!(validate_media_reference(url).is_ok(), "{url}");
        }
        for url in [
            "https://images.example.test:abc/image.png",
            "https://[::1]:9a/image.png",
            "https://images.example.test/bad%XZ.png",
            "https://images.example.test/bad%A?sig=22",
        ] {
            let error = validate_media_reference(url).unwrap_err();
            assert!(!error.is_unsupported_media(), "{url}: {error}");
        }
        let error =
            validate_media_reference("HTTPS://API.OPENAI.COM.:443/v1/%66iles/file-1").unwrap_err();
        assert!(error.is_unsupported_media(), "{error}");
    }
}
