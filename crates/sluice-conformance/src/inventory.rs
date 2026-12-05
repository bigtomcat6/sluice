//! Corpus inventory, stable headers and the two language skip manifests.
//!
//! One implementation inventories format 1 and format 2 cases alike. Only the
//! stable header is read here: a deferred fixture may name a later version or
//! fields the current runner does not understand, but its header, file layout
//! and ID must still be valid. Strict case decoding happens after a manifest
//! decides that the executing language replays it.

use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::{Path, PathBuf};

use crate::json::Json;

pub const KINDS: [&str; 3] = ["request", "response", "error"];

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    Request,
    Response,
    Error,
}

impl Kind {
    pub fn from_dir(value: &str) -> Option<Self> {
        match value {
            "request" => Some(Self::Request),
            "response" => Some(Self::Response),
            "error" => Some(Self::Error),
            _ => None,
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Request => "request",
            Self::Response => "response",
            Self::Error => "error",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Header {
    pub format: u32,
    pub kind: Kind,
    pub id: String,
    pub description: String,
}

#[derive(Debug, Clone)]
pub struct Entry {
    pub path: PathBuf,
    pub directory_kind: Kind,
    pub header: Header,
    pub raw: Vec<u8>,
}

/// Read every direct `.json` file in the three fixture directories. Nested
/// directories stay ignored, exactly like the language-neutral layout says.
pub fn load(root: &Path) -> Result<Vec<Entry>, String> {
    let mut entries = Vec::new();
    for kind_name in KINDS {
        let kind = Kind::from_dir(kind_name).expect("known fixture kind");
        let directory = root.join(kind_name);
        let mut names = Vec::new();
        let listing = fs::read_dir(&directory)
            .map_err(|error| format!("read {}: {error}", directory.display()))?;
        for item in listing {
            let item = item.map_err(|error| format!("read {}: {error}", directory.display()))?;
            if !item
                .file_type()
                .map_err(|error| format!("stat {}: {error}", item.path().display()))?
                .is_file()
            {
                continue;
            }
            if item.path().extension().and_then(|value| value.to_str()) != Some("json") {
                continue;
            }
            names.push(item.file_name());
        }
        names.sort();
        for name in names {
            let path = directory.join(name);
            let raw =
                fs::read(&path).map_err(|error| format!("read {}: {error}", path.display()))?;
            let header = decode_header(&path, &raw)?;
            if header.kind != kind {
                return Err(format!(
                    "{}: kind=\"{}\" in the {} directory",
                    path.display(),
                    header.kind.as_str(),
                    kind.as_str()
                ));
            }
            entries.push(Entry {
                path,
                directory_kind: kind,
                header,
                raw,
            });
        }
    }
    if entries.is_empty() {
        return Err(format!("{}: no conformance fixtures found", root.display()));
    }

    let mut seen = BTreeMap::new();
    for entry in &entries {
        if let Some(previous) = seen.insert(entry.header.id.clone(), entry.path.clone()) {
            return Err(format!(
                "{}: duplicate id \"{}\" (already in {})",
                entry.path.display(),
                entry.header.id,
                previous.display()
            ));
        }
    }
    Ok(entries)
}

/// IDs are one lowercase token, never a path, prefix or wildcard.
pub fn valid_id(value: &str) -> bool {
    let bytes = value.as_bytes();
    if bytes.is_empty() || bytes.len() > 80 {
        return false;
    }
    if !bytes[0].is_ascii_lowercase() && !bytes[0].is_ascii_digit() {
        return false;
    }
    bytes[1..].iter().all(|byte| {
        byte.is_ascii_lowercase() || byte.is_ascii_digit() || matches!(byte, b'.' | b'_' | b'-')
    })
}

fn decode_header(path: &Path, raw: &[u8]) -> Result<Header, String> {
    let value = Json::parse(raw).map_err(|error| format!("{}: {error}", path.display()))?;
    let members = value
        .as_object()
        .ok_or_else(|| format!("{}: fixture must be a JSON object", path.display()))?;

    for key in members.keys() {
        for canonical in ["format", "kind", "id", "description"] {
            if key != canonical && key.eq_ignore_ascii_case(canonical) {
                return Err(format!(
                    "{}: header key \"{key}\" must be written exactly as \"{canonical}\"",
                    path.display()
                ));
            }
        }
    }

    let format = members
        .get("format")
        .ok_or_else(|| {
            format!(
                "{}: missing required header field \"format\"",
                path.display()
            )
        })?
        .as_u32()
        .ok_or_else(|| {
            format!(
                "{}: header \"format\" must be a positive integer",
                path.display()
            )
        })?;
    if format < 1 {
        return Err(format!(
            "{}: header format={format} must be positive",
            path.display()
        ));
    }
    let kind = members
        .get("kind")
        .ok_or_else(|| format!("{}: missing required header field \"kind\"", path.display()))?
        .as_str()
        .and_then(Kind::from_dir)
        .ok_or_else(|| {
            format!(
                "{}: header \"kind\" is not request, response or error",
                path.display()
            )
        })?;
    let id = members
        .get("id")
        .ok_or_else(|| format!("{}: missing required header field \"id\"", path.display()))?
        .as_str()
        .ok_or_else(|| format!("{}: header \"id\" must be a string", path.display()))?
        .to_owned();
    if !valid_id(&id) {
        return Err(format!("{}: invalid id \"{id}\"", path.display()));
    }
    let description = members
        .get("description")
        .ok_or_else(|| {
            format!(
                "{}: missing required header field \"description\"",
                path.display()
            )
        })?
        .as_str()
        .ok_or_else(|| {
            format!(
                "{}: header \"description\" must be a string",
                path.display()
            )
        })?;
    if description.trim().is_empty() {
        return Err(format!("{}: description is required", path.display()));
    }

    Ok(Header {
        format,
        kind,
        id,
        description: description.to_owned(),
    })
}

/// One language's exact skip list, keyed by fixture ID.
pub type SkipPlan = BTreeMap<String, String>;

/// Strictly decode one skip manifest. A `null` root, an empty file, an unknown
/// ID, a duplicate, a wildcard and a blank reason are all setup errors.
pub fn load_manifest(path: &Path, known: &BTreeSet<String>) -> Result<SkipPlan, String> {
    let raw = fs::read(path).map_err(|error| format!("read {}: {error}", path.display()))?;
    if raw.iter().all(|byte| byte.is_ascii_whitespace()) {
        return Err(format!("{}: skip manifest is empty", path.display()));
    }
    let value = Json::parse(&raw).map_err(|error| format!("{}: {error}", path.display()))?;
    let items = value
        .as_array()
        .ok_or_else(|| format!("{}: skip manifest must be a JSON array", path.display()))?;

    let mut plan = SkipPlan::new();
    for (index, item) in items.iter().enumerate() {
        let members = item
            .as_object()
            .ok_or_else(|| format!("{}: entry {index} must be an object", path.display()))?;
        for key in members.keys() {
            if key != "id" && key != "reason" {
                return Err(format!(
                    "{}: entry {index} has unknown field \"{key}\"",
                    path.display()
                ));
            }
        }
        let id = members
            .get("id")
            .ok_or_else(|| format!("{}: entry {index} is missing \"id\"", path.display()))?
            .as_str()
            .ok_or_else(|| format!("{}: entry {index} \"id\" must be a string", path.display()))?;
        if !valid_id(id) {
            return Err(format!(
                "{}: entry {index} id \"{id}\" must be one exact fixture id",
                path.display()
            ));
        }
        if !known.contains(id) {
            return Err(format!(
                "{}: entry {index} id \"{id}\" is not a conformance fixture",
                path.display()
            ));
        }
        let reason = members
            .get("reason")
            .ok_or_else(|| format!("{}: entry {index} is missing \"reason\"", path.display()))?
            .as_str()
            .ok_or_else(|| {
                format!(
                    "{}: entry {index} \"reason\" must be a string",
                    path.display()
                )
            })?;
        if reason.trim().is_empty() {
            return Err(format!(
                "{}: entry {index} ({id}) has a blank reason",
                path.display()
            ));
        }
        if plan.insert(id.to_owned(), reason.to_owned()).is_some() {
            return Err(format!(
                "{}: entry {index} repeats id \"{id}\"",
                path.display()
            ));
        }
    }
    Ok(plan)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicU64, Ordering};

    static NEXT: AtomicU64 = AtomicU64::new(0);

    fn temp_dir(name: &str) -> PathBuf {
        let id = NEXT.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "sluice-conformance-{name}-{}-{id}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn known(ids: &[&str]) -> BTreeSet<String> {
        ids.iter().map(|id| (*id).to_owned()).collect()
    }

    fn manifest(dir: &Path, body: &str) -> PathBuf {
        let path = dir.join("manifest.json");
        fs::write(&path, body).unwrap();
        path
    }

    #[test]
    fn accepts_exact_ids_and_reasons() {
        let dir = temp_dir("manifest-ok");
        let path = manifest(
            &dir,
            r#"[{"id":"request-a","reason":"not implemented yet"}]"#,
        );
        let plan = load_manifest(&path, &known(&["request-a"])).unwrap();
        assert_eq!(plan.get("request-a").unwrap(), "not implemented yet");
        fs::remove_dir_all(dir).ok();
    }

    #[test]
    fn rejects_unknown_duplicate_blank_and_wildcard_entries() {
        let dir = temp_dir("manifest-bad");
        for (name, body) in [
            ("unknown", r#"[{"id":"request-b","reason":"x"}]"#),
            (
                "duplicate",
                r#"[{"id":"request-a","reason":"x"},{"id":"request-a","reason":"y"}]"#,
            ),
            ("blank", r#"[{"id":"request-a","reason":"   "}]"#),
            ("wildcard", r#"[{"id":"request-*","reason":"x"}]"#),
            ("extra", r#"[{"id":"request-a","reason":"x","note":1}]"#),
            ("null", "null"),
            ("empty", ""),
        ] {
            let path = manifest(&dir, body);
            assert!(
                load_manifest(&path, &known(&["request-a"])).is_err(),
                "manifest case {name} should be rejected"
            );
        }
        fs::remove_dir_all(dir).ok();
    }

    #[test]
    fn inventory_rejects_duplicate_ids_and_case_aliased_headers() {
        let dir = temp_dir("inventory");
        let request = dir.join("request");
        fs::create_dir_all(&request).unwrap();
        fs::create_dir_all(dir.join("response")).unwrap();
        fs::create_dir_all(dir.join("error")).unwrap();
        let fixture = |id: &str, header: &str| {
            format!(r#"{{{header}"kind":"request","format":1,"id":"{id}","description":"d"}}"#)
        };
        fs::write(request.join("one.json"), fixture("same", "")).unwrap();
        fs::write(request.join("two.json"), fixture("same", "")).unwrap();
        assert!(load(&dir).is_err(), "duplicate ids must be rejected");

        fs::write(
            request.join("two.json"),
            fixture("other", r#""ID":"other","#),
        )
        .unwrap();
        assert!(
            load(&dir).is_err(),
            "case-aliased header keys must be rejected"
        );
        fs::remove_dir_all(dir).ok();
    }
}
