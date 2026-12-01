//! Official OpenDesign activation links and the narrow system-opener boundary.
//!
//! The WebView may display the activation URL returned by Core, but only a user
//! action asks the native side to open it. Native independently re-validates the
//! URL against the exact reviewed origin, path, port and the two query fields;
//! no arbitrary URL or HTTP parameter is accepted. The opener receives one
//! argument and no shell is involved.

use crate::error::Code;

/// The only browser-openable activation URL.
const ACTIVATION_ORIGIN: &str = "https://open-design.ai";
const ACTIVATION_HOST: &str = "open-design.ai";
const ACTIVATION_PATH: &str = "/cloud/cli/activate";
/// Input bound matches the reviewed public projection limit for the URL.
const MAX_URL_BYTES: usize = 2048;
/// Reviewed field bounds from the Core protocol.
const MAX_DEVICE_ID: usize = 512;
const MAX_USER_CODE: usize = 256;

/// SystemOpen is the replaceable OS boundary. Tests inject a recorder so no test
/// ever launches a browser.
pub trait SystemOpen {
    fn open(&self, url: &str) -> Result<(), Code>;
}

/// NativeOpen is the production macOS opener.
pub struct NativeOpen;

#[cfg(target_os = "macos")]
const OPEN_BINARY: &str = "/usr/bin/open";

/// open_command builds the exact opener invocation for one validated URL. It is
/// separate from execution so tests can assert the program and its single
/// argument without launching anything.
#[cfg(target_os = "macos")]
pub(crate) fn open_command(url: &str) -> std::process::Command {
    let mut command = std::process::Command::new(OPEN_BINARY);
    command
        .arg(url)
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::null())
        .stderr(std::process::Stdio::null());
    command
}

impl SystemOpen for NativeOpen {
    fn open(&self, url: &str) -> Result<(), Code> {
        #[cfg(target_os = "macos")]
        {
            // A single argv entry: the URL never passes through a shell.
            let status = open_command(url)
                .status()
                .map_err(|_| Code::OpenUnavailable)?;
            if status.success() {
                Ok(())
            } else {
                Err(Code::OpenUnavailable)
            }
        }
        #[cfg(not(target_os = "macos"))]
        {
            let _ = url;
            // No reviewed system opener exists for this platform. Reporting an
            // explicit unavailable status is safer than guessing one.
            Err(Code::OpenUnavailable)
        }
    }
}

/// validate_activation_url accepts only the exact official HTTPS activation
/// origin, path, port (empty or 443) and exactly the two verified query fields.
/// It returns the canonical URL without userinfo, fragment, port, extra query or
/// duplicate parameters.
///
/// The ORIGINAL spelling is checked before any URL parser runs. A WHATWG parser
/// repairs an absent authority, resolves `.`/`..` segments, decodes a path
/// escape and tolerates a malformed percent escape, so every one of those inputs
/// would otherwise reach the opener under an approved-looking canonical URL.
pub(crate) fn validate_activation_url(raw: &str) -> Result<String, Code> {
    if raw.len() > MAX_URL_BYTES || raw.contains('#') || raw.contains('\\') {
        return Err(Code::OpenRejected);
    }
    let bytes = raw.as_bytes();
    if bytes.len() < 8 || !bytes[..8].eq_ignore_ascii_case(b"https://") {
        return Err(Code::OpenRejected);
    }
    let rest = &raw[8..];
    let Some(slash) = rest.find('/') else {
        return Err(Code::OpenRejected);
    };
    if !authority_is_official(&rest[..slash]) {
        return Err(Code::OpenRejected);
    }
    // The literal reviewed path: a dot segment, a doubled slash, an encoded
    // letter or a trailing slash differs from it and is rejected.
    let query = rest[slash..]
        .strip_prefix(ACTIVATION_PATH)
        .and_then(|tail| tail.strip_prefix('?'))
        .ok_or(Code::OpenRejected)?;
    if query.is_empty() {
        return Err(Code::OpenRejected);
    }
    let (device_id, user_code) = activation_fields(query)?;
    if !valid_field(&device_id, MAX_DEVICE_ID) || !valid_field(&user_code, MAX_USER_CODE) {
        return Err(Code::OpenRejected);
    }
    let mut canonical = reqwest::Url::parse(&format!("{ACTIVATION_ORIGIN}{ACTIVATION_PATH}"))
        .map_err(|_| Code::OpenRejected)?;
    canonical
        .query_pairs_mut()
        .append_pair("deviceId", &device_id)
        .append_pair("userCode", &user_code);
    Ok(canonical.into())
}

/// authority_is_official accepts exactly the reviewed host, optionally with the
/// explicit default port. Any userinfo, other port, other host or trailing dot
/// fails before a parser could normalize it.
fn authority_is_official(authority: &str) -> bool {
    let host = ACTIVATION_HOST.as_bytes();
    let value = authority.as_bytes();
    if value.len() == host.len() {
        return value.eq_ignore_ascii_case(host);
    }
    value.len() == host.len() + 4
        && value[..host.len()].eq_ignore_ascii_case(host)
        && value[host.len()..].eq_ignore_ascii_case(b":443")
}

/// activation_fields splits the raw query exactly as Go's `url.ParseQuery`
/// does: empty pairs are ignored, a raw `;` in a segment is an error, a name and
/// value are cut at the first `=` (a missing `=` means an empty value), and every
/// escape must be two hex digits decoding to UTF-8.
fn activation_fields(query: &str) -> Result<(String, String), Code> {
    let (mut device_id, mut user_code) = (None, None);
    let mut pairs = 0usize;
    for segment in query.split('&') {
        if segment.is_empty() {
            continue;
        }
        if segment.contains(';') {
            return Err(Code::OpenRejected);
        }
        let (name, value) = segment.split_once('=').unwrap_or((segment, ""));
        let name = decode_query_component(name)?;
        let value = decode_query_component(value)?;
        pairs += 1;
        match name.as_str() {
            "deviceId" if device_id.is_none() => device_id = Some(value),
            "userCode" if user_code.is_none() => user_code = Some(value),
            _ => return Err(Code::OpenRejected),
        }
    }
    match (pairs, device_id, user_code) {
        (2, Some(device_id), Some(user_code)) => Ok((device_id, user_code)),
        _ => Err(Code::OpenRejected),
    }
}

/// decode_query_component is a strict form decoder: `+` is a space, `%` must be
/// followed by two hex digits, and the decoded bytes must be UTF-8.
fn decode_query_component(raw: &str) -> Result<String, Code> {
    let bytes = raw.as_bytes();
    let mut decoded = Vec::with_capacity(bytes.len());
    let mut index = 0;
    while index < bytes.len() {
        match bytes[index] {
            b'+' => {
                decoded.push(b' ');
                index += 1;
            }
            b'%' => {
                let high = bytes.get(index + 1).and_then(hex_digit);
                let low = bytes.get(index + 2).and_then(hex_digit);
                match (high, low) {
                    (Some(high), Some(low)) => decoded.push(high << 4 | low),
                    _ => return Err(Code::OpenRejected),
                }
                index += 3;
            }
            byte => {
                decoded.push(byte);
                index += 1;
            }
        }
    }
    String::from_utf8(decoded).map_err(|_| Code::OpenRejected)
}

fn hex_digit(byte: &u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}

/// valid_field rejects empty, oversized, non-UTF-8 (impossible for a decoded
/// Rust string) and control-bearing values.
fn valid_field(value: &str, max: usize) -> bool {
    !value.is_empty() && value.len() <= max && !value.chars().any(|c| c.is_control())
}

/// open_validated validates first and only then hands the canonical URL to the
/// injectable opener. A rejected URL never reaches the operating system.
pub(crate) fn open_validated(opener: &dyn SystemOpen, raw: &str) -> Result<(), Code> {
    let canonical = validate_activation_url(raw)?;
    opener.open(&canonical)
}

/// quota_auth_open is the only IPC entrypoint that opens a page. It is
/// registered in both the debug and release handlers and takes no other input.
#[tauri::command]
pub fn quota_auth_open(url: String) -> Result<(), Code> {
    open_validated(&NativeOpen, &url)
}

#[cfg(test)]
mod tests;
