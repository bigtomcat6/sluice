//! Exact fixture-ID setup for decision routes.
//!
//! The corpus deliberately carries no trusted capabilities of its own. This
//! manifest is the only place a target may gain an image capability, structured
//! state/instructions/criteria, box support, or an exact Gemini serving pin. It
//! is keyed by complete fixture ID, never by family, directory or pattern, and
//! is validated against the complete inventory so a removed fixture leaves a
//! dead entry instead of silently applying to something else.

use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::Path;

use crate::inventory::valid_id;
use crate::json::Json;

pub const SETUP_FORMAT: u32 = 1;

/// Capabilities the runner grants to one fixture's selected target route.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Grants {
    pub images: bool,
    pub structured: bool,
    pub boxes: bool,
    pub gemini_serving_model: Option<String>,
}

impl Grants {
    pub fn exact_model(&self) -> bool {
        self.gemini_serving_model.is_some()
    }

    pub fn is_empty(&self) -> bool {
        !self.images && !self.structured && !self.boxes && self.gemini_serving_model.is_none()
    }
}

#[derive(Debug, Clone, Default)]
pub struct Setup {
    entries: BTreeMap<String, Grants>,
}

impl Setup {
    pub fn grants(&self, id: &str) -> Grants {
        self.entries.get(id).cloned().unwrap_or_default()
    }

    pub fn ids(&self) -> impl Iterator<Item = &String> {
        self.entries.keys()
    }
}

pub fn load(path: &Path, known: &BTreeSet<String>) -> Result<Setup, String> {
    let raw = fs::read(path).map_err(|error| format!("read {}: {error}", path.display()))?;
    let value = Json::parse(&raw).map_err(|error| format!("{}: {error}", path.display()))?;
    let members = value
        .as_object()
        .ok_or_else(|| format!("{}: setup must be a JSON object", path.display()))?;
    for key in members.keys() {
        if key != "format" && key != "fixtures" {
            return Err(format!(
                "{}: unknown top-level field \"{key}\"",
                path.display()
            ));
        }
    }
    let format = members
        .get("format")
        .ok_or_else(|| format!("{}: format is required", path.display()))?
        .as_u32()
        .ok_or_else(|| format!("{}: format must be a positive integer", path.display()))?;
    if format != SETUP_FORMAT {
        return Err(format!(
            "{}: format={format}, want {SETUP_FORMAT}",
            path.display()
        ));
    }
    let fixtures = members
        .get("fixtures")
        .ok_or_else(|| format!("{}: fixtures is required", path.display()))?
        .as_object()
        .ok_or_else(|| format!("{}: fixtures must be an object", path.display()))?;

    let mut entries = BTreeMap::new();
    for (id, value) in fixtures {
        if !valid_id(id) {
            return Err(format!(
                "{}: fixture key \"{id}\" is not one exact fixture id",
                path.display()
            ));
        }
        if !known.contains(id) {
            return Err(format!(
                "{}: fixture \"{id}\" is not a conformance fixture",
                path.display()
            ));
        }
        let members = value
            .as_object()
            .ok_or_else(|| format!("{}: fixture \"{id}\" must be an object", path.display()))?;
        for key in members.keys() {
            if !matches!(
                key.as_str(),
                "images" | "structured" | "boxes" | "gemini_serving_model"
            ) {
                return Err(format!(
                    "{}: fixture \"{id}\" has unknown field \"{key}\"",
                    path.display()
                ));
            }
        }
        let flag = |name: &str| -> Result<bool, String> {
            match members.get(name) {
                None => Ok(false),
                Some(value) => value.as_bool().ok_or_else(|| {
                    format!(
                        "{}: fixture \"{id}\" field \"{name}\" must be a boolean",
                        path.display()
                    )
                }),
            }
        };
        let gemini_serving_model = match members.get("gemini_serving_model") {
            None => None,
            Some(value) => {
                let model = value.as_str().ok_or_else(|| {
                    format!(
                        "{}: fixture \"{id}\" field \"gemini_serving_model\" must be a string",
                        path.display()
                    )
                })?;
                if model.trim().is_empty() {
                    return Err(format!(
                        "{}: fixture \"{id}\" field \"gemini_serving_model\" is blank",
                        path.display()
                    ));
                }
                Some(model.to_owned())
            }
        };
        let grants = Grants {
            images: flag("images")?,
            structured: flag("structured")?,
            boxes: flag("boxes")?,
            gemini_serving_model,
        };
        if grants.is_empty() {
            return Err(format!(
                "{}: fixture \"{id}\" grants nothing; remove the dead entry",
                path.display()
            ));
        }
        entries.insert(id.clone(), grants);
    }
    Ok(Setup { entries })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn known(ids: &[&str]) -> BTreeSet<String> {
        ids.iter().map(|id| (*id).to_owned()).collect()
    }

    fn write(name: &str, body: &str) -> std::path::PathBuf {
        let path = std::env::temp_dir().join(format!(
            "sluice-conformance-setup-{}-{name}.json",
            std::process::id()
        ));
        std::fs::write(&path, body).unwrap();
        path
    }

    #[test]
    fn parses_exact_grants() {
        let path = write(
            "ok",
            r#"{"format":1,"fixtures":{"a":{"images":true,"gemini_serving_model":"gemini-decision-1"}}}"#,
        );
        let setup = load(&path, &known(&["a"])).unwrap();
        let grants = setup.grants("a");
        assert!(grants.images);
        assert!(grants.exact_model());
        assert_eq!(
            grants.gemini_serving_model.as_deref(),
            Some("gemini-decision-1")
        );
        std::fs::remove_file(path).ok();
    }

    #[test]
    fn rejects_unknown_and_empty_entries() {
        let path = write(
            "unknown",
            r#"{"format":1,"fixtures":{"a":{"images":true}}}"#,
        );
        assert!(load(&path, &known(&["b"])).is_err());
        std::fs::remove_file(path).ok();
        let path = write("empty", r#"{"format":1,"fixtures":{"a":{}}}"#);
        assert!(load(&path, &known(&["a"])).is_err());
        std::fs::remove_file(path).ok();
    }
}
