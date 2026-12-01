//! Cryptographic verification of the Tauri updater artifact file against an
//! explicitly trusted public key.
//!
//! This module is deliberately not declared in `main.rs`: it exposes no Tauri
//! command, IPC, launcher or WebView entry and is compiled only by the
//! dedicated `tests/update_signature.rs` fixture target. A later slice calls it
//! before any extraction or directory exchange.
//!
//! The trusted key is never read from release metadata, a URL or the WebView:
//! the native caller supplies it explicitly. A production caller must pass the
//! public key pinned inside this binary. Tests use a disposable offline
//! fixture whose private key is never embedded here.
//!
//! Formats are the ones `tauri-plugin-updater` 2.10.0 verifies: the `.sig`
//! asset and the configured public key are standard base64 of UTF-8 minisign
//! boxes, decoded with `minisign_verify::{Signature,PublicKey}::decode`. The
//! exact `.app.tar.gz` bytes are streamed from the caller's private, seekable
//! descriptor against the same one-gigabyte ceiling as the download, so
//! verification never buffers the archive. `minisign_verify`'s stream verifier
//! hashes through EOF and checks the global signature that also covers the
//! trusted comment. Unlike the plugin's in-memory `allow_legacy = true` call,
//! a legacy (`Ed`) non-prehashed box is refused before the artifact is read:
//! `tauri-cli` 2.12.3 emits the prehashed (`ED`) form.
//!
//! An authentic Tauri trusted comment also names its target, for example
//! `timestamp:1795425784\tfile:Sluice-0.1.30-macos-arm64.app.tar.gz\tversion:0.1.30`.
//! After the global signature verifies, this module requires exactly one
//! `file:` and one `version:` field and binds both to the caller's pinned
//! release identity. The comment never supplies that identity on its own.
//!
//! A successful check rewinds the descriptor and returns it in
//! `VerifiedArchive`, so extraction consumes the exact bytes that were hashed
//! without reopening a path. A failed check drops the descriptor without
//! rewinding.

use crate::error::Code;
use base64::{engine::general_purpose::STANDARD, Engine};
use minisign_verify::{Error as MinisignError, PublicKey, Signature};
use std::{
    error::Error,
    fmt,
    fs::File,
    io::{self, Read, Seek, SeekFrom},
};

/// The same ceiling as the pinned-asset download in `update::github`.
pub(crate) const MAX_ARTIFACT_BYTES: usize = 1024 * 1024 * 1024;
/// A minisign public key box is 114 bytes, or 152 base64 characters.
pub(crate) const MAX_TRUSTED_KEY_BYTES: usize = 1024;
/// A minisign signature box is normally 341 bytes, or 456 base64 characters.
pub(crate) const MAX_SIGNATURE_BYTES: usize = 4096;
/// Longest pinned version or archive name this module will bind.
pub(crate) const MAX_RELEASE_IDENTITY_BYTES: usize = 255;
/// Bounds the working set of the streaming hash; never the artifact size.
const READ_CHUNK_BYTES: usize = 64 * 1024;

const UNTRUSTED_COMMENT: &str = "untrusted comment: ";
const TRUSTED_COMMENT: &str = "trusted comment: ";

const KEY_INVALID: &str = "trusted key is not a minisign public key box";
const KEY_TOO_LARGE: &str = "trusted key exceeds its encoded bound";
const SIGNATURE_INVALID: &str = "signature is not a minisign signature box";
const SIGNATURE_TOO_LARGE: &str = "signature exceeds its encoded bound";
const SIGNATURE_LEGACY: &str = "signature does not use the prehashed minisign algorithm";
const ARTIFACT_TOO_LARGE: &str = "artifact exceeds its verification bound";
const ARTIFACT_UNVERIFIED: &str = "artifact signature does not verify";
const ARTIFACT_UNREADABLE: &str = "artifact could not be read";
const ARTIFACT_SEEK: &str = "artifact is not a seekable stream at its start";
const RELEASE_IDENTITY_INVALID: &str = "expected release identity is invalid";
const COMMENT_INVALID: &str = "signed trusted comment is not a Tauri file and version form";
const COMMENT_MISSING_VERSION: &str = "signed trusted comment has no version";
const COMMENT_DUPLICATE_VERSION: &str = "signed trusted comment has more than one version";
const COMMENT_MISSING_FILE: &str = "signed trusted comment has no file name";
const COMMENT_DUPLICATE_FILE: &str = "signed trusted comment has more than one file name";
const COMMENT_VERSION_MISMATCH: &str =
    "signed trusted comment version does not match the expected release";
const COMMENT_FILE_MISMATCH: &str =
    "signed trusted comment file name does not match the expected archive";

/// A local error with the repository's shared error vocabulary and a fixed,
/// non-sensitive explanation. No signature, comment or key material enters
/// this type.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct SignatureError {
    code: Code,
    detail: &'static str,
}

impl SignatureError {
    fn new(code: Code, detail: &'static str) -> Self {
        Self { code, detail }
    }

    pub(crate) fn code(self) -> Code {
        self.code
    }
}

impl fmt::Display for SignatureError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(formatter, "{}: {}", self.code, self.detail)
    }
}

impl Error for SignatureError {}

/// The single explicit key an update artifact must be signed with.
///
/// There is no constructor from release metadata, an environment variable or
/// a downloaded key: obtaining a `TrustedKey` requires the caller to hand over
/// the encoded key itself.
pub(crate) struct TrustedKey {
    key: PublicKey,
}

impl TrustedKey {
    /// Decode the caller-supplied standard base64 minisign public key box.
    pub(crate) fn from_base64(encoded: &str) -> Result<Self, SignatureError> {
        let text = decode_envelope(
            encoded.as_bytes(),
            MAX_TRUSTED_KEY_BYTES,
            KEY_INVALID,
            KEY_TOO_LARGE,
        )?;
        let lines = strict_lines(&text, 2, KEY_INVALID)?;
        if lines[0].contains('\t') || !has_comment(lines[0], UNTRUSTED_COMMENT) {
            return Err(SignatureError::new(Code::SignatureInvalid, KEY_INVALID));
        }
        let key = PublicKey::decode(&text)
            .map_err(|_| SignatureError::new(Code::SignatureInvalid, KEY_INVALID))?;
        Ok(Self { key })
    }

    /// Verify the exact artifact behind `file` against the `.sig` asset bytes
    /// downloaded next to it.
    ///
    /// `file` must be the caller's private, seekable staged descriptor and
    /// must still be positioned at its first byte. The verifier reads the
    /// bytes once through EOF, bounded by `MAX_ARTIFACT_BYTES`, checks the
    /// prehashed minisign signature and its global trusted comment, binds the
    /// comment's `file:` and `version:` to `expected`, and only then rewinds
    /// the descriptor and returns it in `VerifiedArchive`.
    ///
    /// Every failure, including an unreadable or truncated artifact, consumes
    /// the descriptor without rewinding so unverified bytes cannot flow into
    /// the extractor.
    pub(crate) fn verify_archive(
        &self,
        file: File,
        signature: &[u8],
        expected: &ExpectedArchive<'_>,
    ) -> Result<VerifiedArchive, SignatureError> {
        self.verify_archive_limited(file, signature, expected, MAX_ARTIFACT_BYTES as u64)
    }

    /// Same streaming check with an injected byte ceiling, so boundary tests
    /// can cover the exact limit without reading or allocating a gibibyte.
    #[cfg(test)]
    pub(crate) fn verify_archive_with_limit(
        &self,
        file: File,
        signature: &[u8],
        expected: &ExpectedArchive<'_>,
        limit: u64,
    ) -> Result<VerifiedArchive, SignatureError> {
        self.verify_archive_limited(file, signature, expected, limit)
    }

    fn verify_archive_limited(
        &self,
        mut file: File,
        signature: &[u8],
        expected: &ExpectedArchive<'_>,
        limit: u64,
    ) -> Result<VerifiedArchive, SignatureError> {
        let signature = decode_signature(signature)?;
        // `verify_stream` rejects a legacy (`Ed`) box and a foreign key id
        // before the artifact is touched.
        let mut verifier = self
            .key
            .verify_stream(&signature)
            .map_err(|error| match error {
                MinisignError::UnsupportedLegacyMode => {
                    SignatureError::new(Code::SignatureInvalid, SIGNATURE_LEGACY)
                }
                _ => SignatureError::new(Code::SignatureInvalid, ARTIFACT_UNVERIFIED),
            })?;
        if file
            .stream_position()
            .map_err(|_| SignatureError::new(Code::Io, ARTIFACT_SEEK))?
            != 0
        {
            return Err(SignatureError::new(Code::Io, ARTIFACT_SEEK));
        }
        let declared = file
            .metadata()
            .map_err(|_| SignatureError::new(Code::Io, ARTIFACT_UNREADABLE))?
            .len();
        if declared > limit {
            return Err(SignatureError::new(Code::TooLarge, ARTIFACT_TOO_LARGE));
        }

        let mut length = 0_u64;
        let mut buffer = [0_u8; READ_CHUNK_BYTES];
        loop {
            let count = loop {
                match file.read(&mut buffer) {
                    Ok(count) => break count,
                    Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
                    Err(_) => return Err(SignatureError::new(Code::Io, ARTIFACT_UNREADABLE)),
                }
            };
            if count == 0 {
                break;
            }
            length += count as u64;
            if length > limit {
                return Err(SignatureError::new(Code::TooLarge, ARTIFACT_TOO_LARGE));
            }
            verifier.update(&buffer[..count]);
        }

        verifier
            .finalize()
            .map_err(|_| SignatureError::new(Code::SignatureInvalid, ARTIFACT_UNVERIFIED))?;
        bind_trusted_comment(signature.trusted_comment(), expected)?;
        file.seek(SeekFrom::Start(0))
            .map_err(|_| SignatureError::new(Code::Io, ARTIFACT_SEEK))?;
        Ok(VerifiedArchive { file, length })
    }
}

/// The pinned release identity that an authentic Tauri trusted comment must
/// repeat: the archive file name and the release version.
pub(crate) struct ExpectedArchive<'a> {
    version: &'a str,
    file_name: &'a str,
}

impl<'a> ExpectedArchive<'a> {
    /// Validate a pinned version and archive name before the artifact is read.
    /// Both are compared byte-for-byte with the signed trusted comment.
    pub(crate) fn new(version: &'a str, file_name: &'a str) -> Result<Self, SignatureError> {
        if !release_identity_is_valid(version) || !release_identity_is_valid(file_name) {
            return Err(SignatureError::new(
                Code::SignatureInvalid,
                RELEASE_IDENTITY_INVALID,
            ));
        }
        Ok(Self { version, file_name })
    }
}

/// Artifact bytes that passed signature verification, together with the same
/// descriptor that was hashed and rewound to its first byte.
///
/// Fields are private and the only constructor is a successful
/// `TrustedKey::verify_archive`, so an extractor cannot obtain this wrapper by
/// reopening a path: it reads exactly the authenticated bytes.
pub(crate) struct VerifiedArchive {
    file: File,
    length: u64,
}

impl VerifiedArchive {
    /// The verified descriptor, positioned at the first byte. `File`
    /// implements `Read` and `Seek` through a shared reference.
    pub(crate) fn file(&self) -> &File {
        &self.file
    }

    /// Number of bytes hashed and authenticated, ending at EOF.
    pub(crate) fn len(&self) -> u64 {
        self.length
    }

    /// Consume the wrapper for an extractor that needs descriptor ownership.
    pub(crate) fn into_file(self) -> File {
        self.file
    }
}

/// Standard base64 -> UTF-8, with the encoded size bounded before decoding.
/// Tauri's `base64_to_string` rejects whitespace and padding variants in the
/// same way; this adds only the bound.
fn decode_envelope(
    encoded: &[u8],
    limit: usize,
    invalid: &'static str,
    too_large: &'static str,
) -> Result<String, SignatureError> {
    if encoded.len() > limit {
        return Err(SignatureError::new(Code::TooLarge, too_large));
    }
    if encoded.is_empty() {
        return Err(SignatureError::new(Code::SignatureInvalid, invalid));
    }
    let decoded = STANDARD
        .decode(encoded)
        .map_err(|_| SignatureError::new(Code::SignatureInvalid, invalid))?;
    let text = std::str::from_utf8(&decoded)
        .map_err(|_| SignatureError::new(Code::SignatureInvalid, invalid))?;
    Ok(text.to_owned())
}

/// Decode the four-line minisign box exactly, then require the prehashed
/// algorithm marker at stream-verifier setup.
fn decode_signature(encoded: &[u8]) -> Result<Signature, SignatureError> {
    let text = decode_envelope(
        encoded,
        MAX_SIGNATURE_BYTES,
        SIGNATURE_INVALID,
        SIGNATURE_TOO_LARGE,
    )?;
    let lines = strict_lines(&text, 4, SIGNATURE_INVALID)?;
    if lines[0].contains('\t')
        || lines[1].contains('\t')
        || lines[3].contains('\t')
        || !has_comment(lines[0], UNTRUSTED_COMMENT)
        || !has_comment(lines[2], TRUSTED_COMMENT)
    {
        return Err(SignatureError::new(
            Code::SignatureInvalid,
            SIGNATURE_INVALID,
        ));
    }
    Signature::decode(&text)
        .map_err(|_| SignatureError::new(Code::SignatureInvalid, SIGNATURE_INVALID))
}

/// Bind the already globally signed Tauri trusted comment to the pinned
/// release identity. Only called after `StreamVerifier::finalize` verified the
/// global signature that covers this comment.
fn bind_trusted_comment(
    comment: &str,
    expected: &ExpectedArchive<'_>,
) -> Result<(), SignatureError> {
    if !comment.is_ascii()
        || comment
            .bytes()
            .any(|byte| (byte < 0x20 && byte != b'\t') || byte == 0x7f)
    {
        return Err(SignatureError::new(Code::SignatureInvalid, COMMENT_INVALID));
    }
    let mut file: Option<&str> = None;
    let mut version: Option<&str> = None;
    for field in comment.split('\t') {
        let Some((name, value)) = field.split_once(':') else {
            return Err(SignatureError::new(Code::SignatureInvalid, COMMENT_INVALID));
        };
        if name.is_empty() || value.is_empty() {
            return Err(SignatureError::new(Code::SignatureInvalid, COMMENT_INVALID));
        }
        match name {
            "file" => {
                if file.replace(value).is_some() {
                    return Err(SignatureError::new(
                        Code::SignatureInvalid,
                        COMMENT_DUPLICATE_FILE,
                    ));
                }
            }
            "version" => {
                if version.replace(value).is_some() {
                    return Err(SignatureError::new(
                        Code::SignatureInvalid,
                        COMMENT_DUPLICATE_VERSION,
                    ));
                }
            }
            // Other fields are already covered by the global signature and are
            // not part of the binding this client requires.
            _ => {}
        }
    }
    let Some(version) = version else {
        return Err(SignatureError::new(
            Code::SignatureInvalid,
            COMMENT_MISSING_VERSION,
        ));
    };
    let Some(file) = file else {
        return Err(SignatureError::new(
            Code::SignatureInvalid,
            COMMENT_MISSING_FILE,
        ));
    };
    if version != expected.version {
        return Err(SignatureError::new(
            Code::SignatureInvalid,
            COMMENT_VERSION_MISMATCH,
        ));
    }
    if file != expected.file_name {
        return Err(SignatureError::new(
            Code::SignatureInvalid,
            COMMENT_FILE_MISMATCH,
        ));
    }
    Ok(())
}

/// Exercise the comment binder in isolation; production reaches it only after
/// the global signature check.
#[cfg(test)]
pub(crate) fn bind_trusted_comment_for_test(
    comment: &str,
    expected: &ExpectedArchive<'_>,
) -> Result<(), SignatureError> {
    bind_trusted_comment(comment, expected)
}

fn release_identity_is_valid(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= MAX_RELEASE_IDENTITY_BYTES
        && value.is_ascii()
        && !value.bytes().any(|byte| byte < 0x20 || byte == 0x7f)
}

/// Require exactly `expected_lines` non-empty LF-separated lines, allowing one
/// optional trailing LF. CR, other control bytes, and extra lines are refused
/// instead of being silently ignored or normalized by the minisign library.
fn strict_lines<'a>(
    text: &'a str,
    expected_lines: usize,
    invalid: &'static str,
) -> Result<Vec<&'a str>, SignatureError> {
    if !text.is_ascii() {
        return Err(SignatureError::new(Code::SignatureInvalid, invalid));
    }
    let body = text.strip_suffix('\n').unwrap_or(text);
    if body.is_empty() || body.ends_with('\n') {
        return Err(SignatureError::new(Code::SignatureInvalid, invalid));
    }
    let lines: Vec<&str> = body.split('\n').collect();
    if lines.len() != expected_lines {
        return Err(SignatureError::new(Code::SignatureInvalid, invalid));
    }
    if lines.iter().any(|line| {
        line.is_empty()
            || line
                .bytes()
                .any(|byte| (byte < 0x20 && byte != b'\t') || byte == 0x7f)
    }) {
        return Err(SignatureError::new(Code::SignatureInvalid, invalid));
    }
    Ok(lines)
}

fn has_comment(line: &str, prefix: &'static str) -> bool {
    line.strip_prefix(prefix)
        .is_some_and(|comment| !comment.is_empty())
}
