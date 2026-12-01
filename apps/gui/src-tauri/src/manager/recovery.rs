//! Strict native mirror of the Go-owned manager recovery-selection DTO.
//!
//! `internal/supervisor` owns the selection decision. This module only decodes
//! the frozen envelope, re-validates the identity relations the two owners
//! already define, and wraps errors with the original operation ID once a
//! complete binding has been learned. It performs no recovery arbitration and
//! never reads the manager journal.

use super::{
    bootstrap::Candidate, decode_frame, exact_object, required, sha256_hex, Build, Code,
    ManagerError, OperationId, Revision,
};
use std::path::Path;

/// Attach the originating operation ID at the first boundary that has learned
/// it. Unlike a query envelope ID, this overwrites the ID carried by a rejected
/// `operation_result` frozen reply, but the caller must only ever retry the
/// original accepted operation.
/// `current_status` and `frozen_reply` are preserved byte-for-byte.
pub(crate) fn bind_operation_error(mut error: ManagerError, id: &OperationId) -> ManagerError {
    error.request_id = Some(id.clone());
    error
}

pub(crate) const SCHEMA_VERSION: u64 = 1;
pub(crate) const KIND: &str = "manager_recovery_selection";

/// The frozen durable handoff a successor start must present. Review input only:
/// it is never lock, claim or process authority.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct HandoffBinding {
    pub operation_id: OperationId,
    pub request_digest: String,
    pub accepted_revision: Revision,
    pub successor_build: Build,
    pub manifest_sha256: String,
}

impl HandoffBinding {
    pub fn validate(&self) -> Result<(), Code> {
        if self.successor_build.validate().is_err()
            || !sha256_hex(&self.request_digest)
            || !sha256_hex(&self.manifest_sha256)
        {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }
}

/// One Go-owned recovery selection. `candidate` is the existing candidate
/// identity; `handoff` is the frozen binding when the durable journal still has
/// an accepted or claimed handoff.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ManagerRecoverySelection {
    pub schema_version: u64,
    pub kind: String,
    pub candidate: Candidate,
    pub handoff: Option<HandoffBinding>,
}

impl ManagerRecoverySelection {
    /// Envelope, candidate layout and binding relations. Eligibility of the
    /// private copy itself is rechecked by the bootstrap owner.
    pub fn validate(&self) -> Result<(), ManagerError> {
        let invalid = || ManagerError::new(Code::InvalidRequest);
        if self.schema_version != SCHEMA_VERSION
            || self.kind != KIND
            || self.candidate.validate_layout().is_err()
            || self.candidate.build.validate().is_err()
            || self.candidate.formats.validate().is_err()
        {
            return Err(invalid());
        }
        if let Some(binding) = &self.handoff {
            binding.validate().map_err(ManagerError::from)?;
            if binding.successor_build != self.candidate.build {
                return Err(invalid());
            }
        }
        Ok(())
    }

    fn finish(self) -> Result<Self, ManagerError> {
        let operation_id = self
            .handoff
            .as_ref()
            .map(|binding| binding.operation_id.clone());
        match self.validate() {
            Ok(()) => Ok(self),
            Err(error) => Err(match operation_id {
                Some(id) => bind_operation_error(error, &id),
                None => error,
            }),
        }
    }
}

/// Strict reader for the shared selection fixture and the real CLI output.
///
/// The envelope and binding are checked before the candidate so a complete
/// frozen binding is learned as early as possible: every later decode failure
/// then carries its original operation ID. Only a frame with no complete valid
/// binding may produce an ID-less error.
pub(crate) fn decode_manager_recovery(
    raw: &[u8],
) -> Result<ManagerRecoverySelection, ManagerError> {
    if !valid_unicode_escapes(raw) {
        return Err(ManagerError::new(Code::InvalidRequest));
    }
    let value = decode_frame(raw).map_err(ManagerError::from)?;
    let object = exact_object(
        &value,
        &["schema_version", "kind", "candidate", "handoff"],
        &[],
    )
    .map_err(ManagerError::from)?;
    let schema_version = required(object, "schema_version")
        .map_err(ManagerError::from)?
        .as_u64()
        .ok_or_else(|| ManagerError::new(Code::InvalidRequest))?;
    let kind = required(object, "kind")
        .map_err(ManagerError::from)?
        .as_str()
        .ok_or_else(|| ManagerError::new(Code::InvalidRequest))?;
    if schema_version != SCHEMA_VERSION || kind != KIND {
        return Err(Code::InvalidRequest.into());
    }
    let handoff_value = required(object, "handoff").map_err(ManagerError::from)?;

    // The binding is learned before the candidate. Its own failure is ID-less;
    // every later failure carries this ID.
    let handoff = if handoff_value.is_null() {
        None
    } else {
        match decode_handoff_binding(handoff_value) {
            Ok(binding) => Some(binding),
            Err(code) => return Err(ManagerError::new(code)),
        }
    };
    let bind = |error: ManagerError| match &handoff {
        Some(binding) => bind_operation_error(error, &binding.operation_id),
        None => error,
    };
    let candidate_value = match required(object, "candidate") {
        Ok(value) => value,
        Err(code) => return Err(bind(ManagerError::new(code))),
    };
    let candidate = match decode_candidate(candidate_value) {
        Ok(candidate) => candidate,
        Err(code) => return Err(bind(ManagerError::new(code))),
    };
    ManagerRecoverySelection {
        schema_version,
        kind: kind.to_owned(),
        candidate,
        handoff,
    }
    .finish()
}

fn decode_handoff_binding(value: &serde_json::Value) -> Result<HandoffBinding, Code> {
    let object = exact_object(
        value,
        &[
            "operation_id",
            "request_digest",
            "accepted_revision",
            "successor_build",
            "manifest_sha256",
        ],
        &[],
    )?;
    for key in [
        "operation_id",
        "request_digest",
        "accepted_revision",
        "manifest_sha256",
    ] {
        if required(object, key)?.as_str().is_none() {
            return Err(Code::InvalidRequest);
        }
    }
    let successor_build: Build =
        serde_json::from_value(required(object, "successor_build")?.clone())
            .map_err(|_| Code::InvalidRequest)?;
    let binding = HandoffBinding {
        operation_id: OperationId::parse(
            required(object, "operation_id")?
                .as_str()
                .ok_or(Code::InvalidRequest)?,
        )?,
        request_digest: sha_text(object, "request_digest")?,
        accepted_revision: Revision::parse(
            required(object, "accepted_revision")?
                .as_str()
                .ok_or(Code::InvalidRequest)?,
        )?,
        successor_build,
        manifest_sha256: sha_text(object, "manifest_sha256")?,
    };
    binding.validate()?;
    Ok(binding)
}

fn decode_candidate(value: &serde_json::Value) -> Result<Candidate, Code> {
    let object = exact_object(
        value,
        &[
            "candidate_id",
            "path",
            "manifest_path",
            "build",
            "formats",
            "auto_eligible",
        ],
        &["settings_revision"],
    )?;
    let settings_revision = match object.get("settings_revision") {
        None => None,
        Some(serde_json::Value::Null) => return Err(Code::InvalidRequest),
        Some(value) => Some(value.as_str().ok_or(Code::InvalidRequest)?.to_owned()),
    };
    let build: Build = serde_json::from_value(required(object, "build")?.clone())
        .map_err(|_| Code::InvalidRequest)?;
    let formats: super::coordination::FormatSet =
        serde_json::from_value(required(object, "formats")?.clone())
            .map_err(|_| Code::InvalidRequest)?;
    let candidate = Candidate {
        candidate_id: text(object, "candidate_id")?.to_owned(),
        path: text(object, "path")?.into(),
        manifest_path: text(object, "manifest_path")?.into(),
        build,
        formats,
        auto_eligible: required(object, "auto_eligible")?
            .as_bool()
            .ok_or(Code::InvalidRequest)?,
        settings_revision,
    };
    candidate.validate_layout()?;
    build_validate(&candidate)?;
    Ok(candidate)
}

fn build_validate(candidate: &Candidate) -> Result<(), Code> {
    if candidate.build.validate().is_err() || candidate.formats.validate().is_err() {
        return Err(Code::InvalidRequest);
    }
    Ok(())
}

fn text<'a>(
    object: &'a serde_json::Map<String, serde_json::Value>,
    key: &str,
) -> Result<&'a str, Code> {
    required(object, key)?.as_str().ok_or(Code::InvalidRequest)
}

fn sha_text(
    object: &serde_json::Map<String, serde_json::Value>,
    key: &str,
) -> Result<String, Code> {
    let value = text(object, key)?;
    if !sha256_hex(value) {
        return Err(Code::InvalidRequest);
    }
    Ok(value.to_owned())
}

/// Reject a path that is not already the canonical absolute form the Go owner
/// accepts. `std::path::Path` cleaning would hide a non-canonical frame, so the
/// raw string is checked for empty, `.` or `..` segments before comparison.
fn canonical_absolute(path: &str) -> bool {
    if path.is_empty()
        || !path.starts_with('/')
        || path.ends_with('/')
        || path
            .split('/')
            .skip(1)
            .any(|part| part.is_empty() || part == "." || part == "..")
        || path.chars().any(|character| character.is_control())
    {
        return false;
    }
    true
}

fn layout_file(path: &str, name: &str) -> Option<std::path::PathBuf> {
    if !canonical_absolute(path) {
        return None;
    }
    let value = Path::new(path);
    if value.file_name()?.to_str()? != name {
        return None;
    }
    Some(value.to_path_buf())
}

impl Candidate {
    /// The fixed lexical `<versions>/<build-id>/<core-name>` layout the Go
    /// selector returns. A copy staged before the rename may still be named
    /// `router`; new copies are `sluice`. Private modes and digests are
    /// verified by the bootstrap owner.
    pub(crate) fn validate_layout(&self) -> Result<(), Code> {
        let raw = self.path.to_str().ok_or(Code::InvalidRequest)?;
        let router = layout_file(raw, crate::paths::CORE_EXECUTABLE_NAME)
            .or_else(|| layout_file(raw, crate::paths::LEGACY_CORE_EXECUTABLE_NAME))
            .ok_or(Code::InvalidRequest)?;
        let version_dir = router.parent().ok_or(Code::InvalidRequest)?;
        if version_dir.file_name().and_then(|name| name.to_str())
            != Some(self.build.build_id.as_str())
            || version_dir
                .parent()
                .and_then(Path::file_name)
                .and_then(|name| name.to_str())
                != Some("versions")
        {
            return Err(Code::InvalidRequest);
        }
        let manifest = layout_file(
            self.manifest_path.to_str().ok_or(Code::InvalidRequest)?,
            "runtime-manifest.json",
        )
        .ok_or(Code::InvalidRequest)?;
        if manifest.parent() != Some(version_dir)
            || self.candidate_id.is_empty()
            || self.candidate_id != self.build.build_id
        {
            return Err(Code::InvalidRequest);
        }
        Ok(())
    }
}

/// Validate that every JSON string uses well-formed Unicode escapes. The
/// standard decoder replaces an unpaired UTF-16 surrogate with U+FFFD, which
/// would silently change path bytes; the Go owner rejects those frames and this
/// mirror must too.
fn valid_unicode_escapes(raw: &[u8]) -> bool {
    let text = match std::str::from_utf8(raw) {
        Ok(value) => value,
        Err(_) => return false,
    };
    let bytes = text.as_bytes();
    let mut index = 0;
    while index < bytes.len() {
        if bytes[index] != b'"' {
            index += 1;
            continue;
        }
        index += 1;
        while index < bytes.len() {
            match bytes[index] {
                b'"' => {
                    index += 1;
                    break;
                }
                b'\\' => {
                    index += 1;
                    let Some(escape) = bytes.get(index) else {
                        return false;
                    };
                    match escape {
                        b'u' => {
                            let Some(unit) = hex_unit(bytes, index + 1) else {
                                return false;
                            };
                            index += 5;
                            if (0xD800..=0xDBFF).contains(&unit) {
                                if bytes.get(index) != Some(&b'\\')
                                    || bytes.get(index + 1) != Some(&b'u')
                                {
                                    return false;
                                }
                                let Some(low) = hex_unit(bytes, index + 2) else {
                                    return false;
                                };
                                if !(0xDC00..=0xDFFF).contains(&low) {
                                    return false;
                                }
                                index += 6;
                            } else if (0xDC00..=0xDFFF).contains(&unit) {
                                return false;
                            }
                        }
                        b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => index += 1,
                        _ => return false,
                    }
                }
                byte if byte < 0x20 => return false,
                _ => index += 1,
            }
        }
    }
    true
}

fn hex_unit(bytes: &[u8], start: usize) -> Option<u16> {
    let digits = bytes.get(start..start + 4)?;
    let mut value = 0u16;
    for digit in digits {
        value = value.checked_mul(16)?;
        value = value.checked_add(match digit {
            b'0'..=b'9' => (digit - b'0') as u16,
            b'a'..=b'f' => (digit - b'a' + 10) as u16,
            b'A'..=b'F' => (digit - b'A' + 10) as u16,
            _ => return None,
        })?;
    }
    Some(value)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn unpaired_surrogates_are_not_lossy_unicode() {
        assert!(valid_unicode_escapes(br#""\ud83d\ude00""#));
        assert!(valid_unicode_escapes(br#""\uFFFD""#));
        assert!(!valid_unicode_escapes(br#""\ud83d""#));
        assert!(!valid_unicode_escapes(br#""\ude00""#));
        assert!(!valid_unicode_escapes(br#""\ud83dx""#));
    }
}
